package provisioner

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	ext "sigs.k8s.io/sig-storage-lib-external-provisioner/v10/controller"

	localagent "github.com/p10node/local-rwx/internal/agent"
	localmetrics "github.com/p10node/local-rwx/internal/metrics"
	nodeselect "github.com/p10node/local-rwx/internal/node"
)

const (
	ProvisionerName          = "local-rwx.p10node.io/provisioner"
	AnnotationPrefix         = "local-rwx.p10node.io/"
	AnnotationProvisioner    = AnnotationPrefix + "provisioner"
	AnnotationServiceIP      = AnnotationPrefix + "service-cluster-ip"
	AnnotationNode           = AnnotationPrefix + "node"
	AnnotationRootPath       = AnnotationPrefix + "root-path"
	AnnotationPVCUID         = AnnotationPrefix + "pvc-uid"
	AnnotationClaimNamespace = AnnotationPrefix + "claim-namespace"
	AnnotationClaimName      = AnnotationPrefix + "claim-name"
	AnnotationArchive        = AnnotationPrefix + "archive-on-delete"
	AnnotationRootSquash     = AnnotationPrefix + "root-squash"
	AnnotationMode           = AnnotationPrefix + "mode"
	AnnotationFSID           = AnnotationPrefix + "fsid"
)

type ServerEnsurer interface {
	Ensure(context.Context, string, string, bool) (string, error)
	Validate(context.Context, string, string, bool, string) error
}

type dedicatedServerEnsurer interface {
	EnsureDedicated(context.Context, string, string, bool, string) (string, uint16, error)
	DeleteDedicated(context.Context, string) error
}

type DirectoryManager interface {
	Ensure(context.Context, string, string, string, string) error
	Delete(context.Context, string, string, string, string, string, bool) error
}

type modeDirectoryManager interface {
	EnsureMode(context.Context, string, string, string, string, string, uint32, int64, int64) error
	DeleteMode(context.Context, string, string, string, string, string, string, bool) error
}

type Provisioner struct {
	client           kubernetes.Interface
	servers          ServerEnsurer
	directories      DirectoryManager
	recorder         record.EventRecorder
	now              func() time.Time
	dedicatedEnabled bool
	reportNamespace  string
}

func New(client kubernetes.Interface, servers ServerEnsurer, directories DirectoryManager, recorder record.EventRecorder) *Provisioner {
	return &Provisioner{client: client, servers: servers, directories: directories, recorder: recorder, now: time.Now, reportNamespace: localagent.ReportNamespace}
}

// EnableDedicated opts this controller into provisioning dedicated-mode volumes.
// Dedicated mode is experimental: standard NetworkPolicy around an in-tree NFS
// ClusterIP cannot portably distinguish an authorized kernel mount from arbitrary
// pod TCP after Service NAT, so per-volume network isolation is not guaranteed.
// Deletion and cleanup of existing dedicated volumes stay available regardless,
// so disabling the flag never strands a provisioned volume.
func (p *Provisioner) EnableDedicated() {
	p.dedicatedEnabled = true
}

// SetReportNamespace points node selection at the namespace holding the agent
// free-space leases. It must match the namespace the agent DaemonSet runs in.
func (p *Provisioner) SetReportNamespace(namespace string) {
	if namespace != "" {
		p.reportNamespace = namespace
	}
}

func (p *Provisioner) InitializeMetrics(ctx context.Context) error {
	volumes, err := p.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list PVs to initialize metrics: %w", err)
	}
	states := make(map[string]string)
	for _, pv := range volumes.Items {
		if pv.Annotations[AnnotationProvisioner] != ProvisionerName {
			continue
		}
		state := "available"
		if pv.DeletionTimestamp != nil {
			state = "deleting"
		}
		states[pv.Name] = state
	}
	localmetrics.ReplaceVolumeStates(states)
	return nil
}

func (p *Provisioner) Provision(ctx context.Context, options ext.ProvisionOptions) (pv *corev1.PersistentVolume, state ext.ProvisioningState, resultErr error) {
	started := time.Now()
	defer func() { localmetrics.ProvisionLatency.Observe(time.Since(started).Seconds()) }()
	var preparedDedicated dedicatedServerEnsurer
	defer func() {
		if resultErr == nil || preparedDedicated == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, err := p.client.CoreV1().PersistentVolumes().Get(cleanupCtx, options.PVName, metav1.GetOptions{}); err == nil {
			return
		} else if !apierrors.IsNotFound(err) {
			resultErr = errors.Join(resultErr, fmt.Errorf("fence dedicated endpoint cleanup on PV %s: %w", options.PVName, err))
			return
		}
		if err := preparedDedicated.DeleteDedicated(cleanupCtx, options.PVName); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("rollback dedicated endpoint after provisioning failure: %w", err))
		}
	}()
	if options.PVC == nil || options.StorageClass == nil {
		return nil, ext.ProvisioningFinished, fmt.Errorf("PVC and StorageClass are required; retry after Kubernetes supplies the claim and class")
	}
	params, err := ParseParameters(options.StorageClass.Parameters)
	if err != nil {
		return p.provisionFailure(options.PVC, "InvalidStorageClass", err)
	}
	if params.Mode == "hostpath" {
		if len(options.PVC.Spec.AccessModes) != 1 || !containsAccessMode(options.PVC.Spec.AccessModes, corev1.ReadWriteOnce) {
			return p.provisionFailure(options.PVC, "UnsupportedAccessMode", fmt.Errorf("local-rwx hostpath mode requires ReadWriteOnce; set the PVC accessModes to ReadWriteOnce"))
		}
	} else if !containsAccessMode(options.PVC.Spec.AccessModes, corev1.ReadWriteMany) {
		return p.provisionFailure(options.PVC, "UnsupportedAccessMode", fmt.Errorf("local-rwx %s mode requires ReadWriteMany; add ReadWriteMany to the PVC accessModes", params.Mode))
	}
	mountOptions, err := safeMountOptions(options.StorageClass.MountOptions)
	if err != nil && params.Mode != "hostpath" {
		return p.provisionFailure(options.PVC, "UnsafeMountOptions", err)
	}
	if params.Mode != "hostpath" && knownDatabase(options.PVC.Labels["app.kubernetes.io/name"]) {
		p.recorder.Eventf(options.PVC, corev1.EventTypeWarning, "DatabaseOnNFS", "Database %s is unsafe on NFS; use StorageClass local-rwx-hostpath (ReadWriteOnce) instead. This is an advisory hint; provisioning continues.", options.PVC.Labels["app.kubernetes.io/name"])
	}
	nodes, err := p.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return p.provisionFailure(options.PVC, "NodeDiscoveryFailed", fmt.Errorf("cannot list storage nodes; grant the controller permission to list nodes: %w", err))
	}
	leases, err := p.client.CoordinationV1().Leases(p.reportNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return p.provisionFailure(options.PVC, "NodeDiscoveryFailed", fmt.Errorf("cannot list agent free-space leases in namespace %s; grant the controller permission to list leases there: %w", p.reportNamespace, err))
	}
	counts, endpoints, err := p.volumeInventory(ctx)
	if err != nil {
		return p.provisionFailure(options.PVC, "VolumeDiscoveryFailed", fmt.Errorf("cannot list existing volumes to select the least-used node; verify API access and retry: %w", err))
	}
	chosen, err := nodeselect.Select(nodes.Items, nodeselect.ReportsFromLeases(leases.Items), options.PVC, options.StorageClass.Parameters, counts)
	if err != nil {
		return p.provisionFailure(options.PVC, "NoStorageNode", err)
	}

	clusterIP := ""
	fsid := uint16(0)
	switch params.Mode {
	case "shared":
		if endpoint, found := endpoints[chosen.Name]; found {
			if endpoint.rootPath != params.Path || endpoint.rootSquash != params.RootSquash {
				return p.provisionFailure(options.PVC, "ServerUnavailable", fmt.Errorf("existing NFS endpoint on node %s uses path %s and rootSquash=%t; use matching immutable shared settings", chosen.Name, endpoint.rootPath, endpoint.rootSquash))
			}
			if err := p.servers.Validate(ctx, chosen.Name, params.Path, params.RootSquash, endpoint.clusterIP); err != nil {
				return p.provisionFailure(options.PVC, "ServerUnavailable", fmt.Errorf("cannot validate immutable NFS endpoint on node %s: %w", chosen.Name, err))
			}
			clusterIP = endpoint.clusterIP
		} else {
			clusterIP, err = p.servers.Ensure(ctx, chosen.Name, params.Path, params.RootSquash)
			if err != nil {
				return p.provisionFailure(options.PVC, "ServerUnavailable", fmt.Errorf("cannot prepare the NFS server on node %s: %w", chosen.Name, err))
			}
		}
	case "dedicated":
		if !p.dedicatedEnabled {
			return p.provisionFailure(options.PVC, "ModeNotEnabled", fmt.Errorf("dedicated mode is experimental and disabled in this release because its per-volume network isolation is not portable; use a StorageClass with mode: shared, or start the controller with --enable-dedicated to accept that limitation"))
		}
		dedicated, ok := p.servers.(dedicatedServerEnsurer)
		if !ok {
			return p.provisionFailure(options.PVC, "ServerUnavailable", fmt.Errorf("controller does not support dedicated servers; upgrade local-rwx and retry"))
		}
		clusterIP, fsid, err = dedicated.EnsureDedicated(ctx, chosen.Name, params.Path, params.RootSquash, options.PVName)
		if err != nil {
			return p.provisionFailure(options.PVC, "ServerUnavailable", fmt.Errorf("cannot prepare dedicated NFS server on node %s: %w", chosen.Name, err))
		}
		preparedDedicated = dedicated
	}

	hostPath, exportPath, err := ModeVolumePaths(params.Path, params.Mode, options.PVC.UID)
	if err != nil {
		return p.provisionFailure(options.PVC, "InvalidVolumePath", err)
	}
	if manager, ok := p.directories.(modeDirectoryManager); ok {
		err = manager.EnsureMode(ctx, options.PVName, chosen.Name, params.Path, string(options.PVC.UID), params.Mode, params.DirMode, params.UID, params.GID)
	} else {
		err = p.directories.Ensure(ctx, options.PVName, chosen.Name, params.Path, string(options.PVC.UID))
	}
	if err != nil {
		return p.provisionFailure(options.PVC, "DirectoryCreateFailed", fmt.Errorf("cannot create the backing directory on node %s; check that path %s is writable by Kubernetes hostPath workloads: %w", chosen.Name, params.Path, err))
	}

	capacity := options.PVC.Spec.Resources.Requests[corev1.ResourceStorage]
	volumeMode := corev1.PersistentVolumeFilesystem
	pv = &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: options.PVName, Annotations: map[string]string{
		AnnotationProvisioner: ProvisionerName, AnnotationServiceIP: clusterIP, AnnotationNode: chosen.Name, AnnotationRootPath: params.Path,
		AnnotationPVCUID: string(options.PVC.UID), AnnotationClaimNamespace: options.PVC.Namespace, AnnotationClaimName: options.PVC.Name,
		AnnotationArchive: strconv.FormatBool(params.ArchiveOnDelete), AnnotationRootSquash: strconv.FormatBool(params.RootSquash), AnnotationMode: params.Mode,
	}}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete, AccessModes: append([]corev1.PersistentVolumeAccessMode(nil), options.PVC.Spec.AccessModes...), Capacity: corev1.ResourceList{corev1.ResourceStorage: capacity}, VolumeMode: &volumeMode}}
	if params.Mode == "hostpath" {
		typeDir := corev1.HostPathDirectoryOrCreate
		pv.Spec.HostPath = &corev1.HostPathVolumeSource{Path: hostPath, Type: &typeDir}
		pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{chosen.Name}}}}}}}
	} else {
		pv.Spec.MountOptions = mountOptions
		pv.Spec.NFS = &corev1.NFSVolumeSource{Server: clusterIP, Path: exportPath}
		if fsid != 0 {
			pv.Annotations[AnnotationFSID] = strconv.FormatUint(uint64(fsid), 10)
		}
	}
	p.recorder.Eventf(options.PVC, corev1.EventTypeNormal, "Provisioned", "%s volume is ready on storage node %s", params.Mode, chosen.Name)
	localmetrics.SetVolumeState(options.PVName, "available")
	return pv, ext.ProvisioningFinished, nil
}

func (p *Provisioner) Delete(ctx context.Context, pv *corev1.PersistentVolume) error {
	if pv == nil || pv.Annotations[AnnotationProvisioner] != ProvisionerName {
		return &ext.IgnoredError{Reason: "PV was not created by local-rwx"}
	}
	started := time.Now()
	defer func() { localmetrics.DeleteLatency.Observe(time.Since(started).Seconds()) }()
	localmetrics.SetVolumeState(pv.Name, "deleting")
	a := pv.Annotations
	archive, err := strconv.ParseBool(a[AnnotationArchive])
	if err != nil {
		return p.deleteFailure(pv, "InvalidDeleteMetadata", fmt.Errorf("PV archive metadata is invalid; set annotation %s to true or false before retrying deletion", AnnotationArchive))
	}
	archiveName := ""
	if archive {
		archiveName = ArchiveName(a[AnnotationClaimNamespace], a[AnnotationClaimName], p.now())
	}
	mode := a[AnnotationMode]
	if mode == "" {
		mode = "shared"
	}
	if manager, ok := p.directories.(modeDirectoryManager); ok {
		err = manager.DeleteMode(ctx, pv.Name, a[AnnotationNode], a[AnnotationRootPath], a[AnnotationPVCUID], mode, archiveName, archive)
	} else {
		err = p.directories.Delete(ctx, pv.Name, a[AnnotationNode], a[AnnotationRootPath], a[AnnotationPVCUID], archiveName, archive)
	}
	if err != nil {
		return p.deleteFailure(pv, "DirectoryDeleteFailed", fmt.Errorf("cannot handle data on node %s; restore node access and retry PV deletion: %w", a[AnnotationNode], err))
	}
	if mode == "dedicated" {
		dedicated, ok := p.servers.(dedicatedServerEnsurer)
		if !ok {
			return p.deleteFailure(pv, "ServerDeleteFailed", fmt.Errorf("controller does not support dedicated endpoint cleanup; upgrade local-rwx and retry PV deletion"))
		}
		if err := dedicated.DeleteDedicated(ctx, pv.Name); err != nil {
			return p.deleteFailure(pv, "ServerDeleteFailed", fmt.Errorf("cannot remove dedicated NFS endpoint; retry PV deletion: %w", err))
		}
	}
	p.recorder.Eventf(claimObject(pv), corev1.EventTypeNormal, "VolumeDataHandled", "Backing data was handled on storage node %s", a[AnnotationNode])
	localmetrics.ForgetVolume(pv.Name)
	return nil
}

func (p *Provisioner) provisionFailure(pvc *corev1.PersistentVolumeClaim, reason string, err error) (*corev1.PersistentVolume, ext.ProvisioningState, error) {
	localmetrics.ReconcileErrors.WithLabelValues("provision").Inc()
	p.recorder.Eventf(pvc, corev1.EventTypeWarning, reason, "%s", err.Error())
	return nil, ext.ProvisioningFinished, err
}
func (p *Provisioner) deleteFailure(pv *corev1.PersistentVolume, reason string, err error) error {
	localmetrics.SetVolumeState(pv.Name, "error")
	localmetrics.ReconcileErrors.WithLabelValues("delete").Inc()
	p.recorder.Eventf(claimObject(pv), corev1.EventTypeWarning, reason, "%s", err.Error())
	return err
}
func claimObject(pv *corev1.PersistentVolume) *corev1.PersistentVolumeClaim {
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: pv.Annotations[AnnotationClaimName], Namespace: pv.Annotations[AnnotationClaimNamespace]}}
	if pv.Spec.ClaimRef != nil {
		claim.UID = pv.Spec.ClaimRef.UID
	}
	return claim
}

func (p *Provisioner) volumeInventory(ctx context.Context) (map[string]int, map[string]recoveryRecord, error) {
	counts := map[string]int{}
	endpoints := map[string]recoveryRecord{}
	volumes, err := p.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	for _, pv := range volumes.Items {
		if pv.Annotations[AnnotationProvisioner] != ProvisionerName {
			continue
		}
		counts[pv.Annotations[AnnotationNode]]++
		mode := pv.Annotations[AnnotationMode]
		if mode == "" {
			mode = "shared"
		}
		if mode != "shared" {
			continue
		}
		record, err := recoveryRecordFromPV(pv.Name, pv.Annotations, pv.Spec.NFS == nil, func() string {
			if pv.Spec.NFS == nil {
				return ""
			}
			return pv.Spec.NFS.Server
		}())
		if err != nil {
			return nil, nil, err
		}
		if existing, found := endpoints[record.node]; found && existing != record {
			return nil, nil, fmt.Errorf("PVs for node %s contain conflicting immutable endpoint metadata; restore consistency before provisioning", record.node)
		}
		endpoints[record.node] = record
	}
	return counts, endpoints, nil
}
func containsAccessMode(values []corev1.PersistentVolumeAccessMode, wanted corev1.PersistentVolumeAccessMode) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
func knownDatabase(name string) bool {
	switch strings.ToLower(name) {
	case "mongodb", "redis", "postgresql", "postgres", "mysql", "mariadb", "etcd", "sqlite", "kafka":
		return true
	}
	return false
}

func safeMountOptions(configured []string) ([]string, error) {
	if len(configured) == 0 {
		return []string{"nfsvers=4.1", "hard", "noatime", "nodiratime"}, nil
	}
	result := append([]string(nil), configured...)
	hasNFS41 := false
	hasHard := false
	for _, entry := range result {
		for _, option := range strings.Split(entry, ",") {
			normalized := strings.ToLower(strings.TrimSpace(option))
			key, value, hasValue := strings.Cut(normalized, "=")
			switch {
			case normalized == "soft" || normalized == "softerr":
				return nil, fmt.Errorf("NFS mount option %s has unsafe soft-failure semantics across server restarts and can corrupt data; remove it and use hard", normalized)
			case normalized == "hard":
				hasHard = true
			case (key == "vers" || key == "nfsvers") && hasValue:
				if value != "4.1" {
					return nil, fmt.Errorf("local-rwx servers support only NFSv4.1; replace %s with nfsvers=4.1", normalized)
				}
				hasNFS41 = true
			case normalized == "udp" || (key == "proto" && hasValue && value == "udp") || (key == "mountproto" && hasValue && value == "udp"):
				return nil, fmt.Errorf("local-rwx NFSv4.1 endpoints support TCP only; remove mount option %s", normalized)
			}
		}
	}
	if !hasNFS41 {
		return nil, fmt.Errorf("custom NFS mountOptions must include nfsvers=4.1 because local-rwx endpoints support only NFSv4.1")
	}
	if !hasHard {
		return nil, fmt.Errorf("custom NFS mountOptions must include hard; soft-failure semantics can corrupt data across server restarts")
	}
	return result, nil
}
