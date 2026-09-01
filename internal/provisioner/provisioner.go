package provisioner

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	ext "sigs.k8s.io/sig-storage-lib-external-provisioner/v10/controller"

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
)

type ServerEnsurer interface {
	Ensure(context.Context, string, string, bool) (string, error)
	Validate(context.Context, string, string, bool, string) error
}

type DirectoryManager interface {
	Ensure(context.Context, string, string, string, string) error
	Delete(context.Context, string, string, string, string, string, bool) error
}

type Provisioner struct {
	client      kubernetes.Interface
	servers     ServerEnsurer
	directories DirectoryManager
	recorder    record.EventRecorder
	now         func() time.Time
}

func New(client kubernetes.Interface, servers ServerEnsurer, directories DirectoryManager, recorder record.EventRecorder) *Provisioner {
	return &Provisioner{client: client, servers: servers, directories: directories, recorder: recorder, now: time.Now}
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

func (p *Provisioner) Provision(ctx context.Context, options ext.ProvisionOptions) (*corev1.PersistentVolume, ext.ProvisioningState, error) {
	started := time.Now()
	defer func() { localmetrics.ProvisionLatency.Observe(time.Since(started).Seconds()) }()
	if options.PVC == nil || options.StorageClass == nil {
		return nil, ext.ProvisioningFinished, fmt.Errorf("PVC and StorageClass are required; retry after Kubernetes supplies the claim and class")
	}
	params, err := ParseParameters(options.StorageClass.Parameters)
	if err != nil {
		return p.provisionFailure(options.PVC, "InvalidStorageClass", err)
	}
	if !containsAccessMode(options.PVC.Spec.AccessModes, corev1.ReadWriteMany) {
		return p.provisionFailure(options.PVC, "UnsupportedAccessMode", fmt.Errorf("local-rwx shared mode requires ReadWriteMany; add ReadWriteMany to the PVC accessModes"))
	}
	nodes, err := p.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return p.provisionFailure(options.PVC, "NodeDiscoveryFailed", fmt.Errorf("cannot list storage nodes; grant the controller permission to list nodes: %w", err))
	}
	counts, endpoints, err := p.volumeInventory(ctx)
	if err != nil {
		return p.provisionFailure(options.PVC, "VolumeDiscoveryFailed", fmt.Errorf("cannot list existing volumes to select the least-used node; verify API access and retry: %w", err))
	}
	chosen, err := nodeselect.Select(nodes.Items, options.PVC, options.StorageClass.Parameters, counts)
	if err != nil {
		return p.provisionFailure(options.PVC, "NoStorageNode", err)
	}
	clusterIP := ""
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
	}
	if err != nil {
		return p.provisionFailure(options.PVC, "ServerUnavailable", fmt.Errorf("cannot prepare the NFS server on node %s: %w", chosen.Name, err))
	}
	_, exportPath, err := VolumePaths(params.Path, options.PVC.UID)
	if err != nil {
		return p.provisionFailure(options.PVC, "InvalidVolumePath", err)
	}
	if err := p.directories.Ensure(ctx, options.PVName, chosen.Name, params.Path, string(options.PVC.UID)); err != nil {
		return p.provisionFailure(options.PVC, "DirectoryCreateFailed", fmt.Errorf("cannot create the backing directory on node %s; check that path %s is writable by Kubernetes hostPath workloads: %w", chosen.Name, params.Path, err))
	}
	capacity := options.PVC.Spec.Resources.Requests[corev1.ResourceStorage]
	volumeMode := corev1.PersistentVolumeFilesystem
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: options.PVName, Annotations: map[string]string{
		AnnotationProvisioner: ProvisionerName, AnnotationServiceIP: clusterIP, AnnotationNode: chosen.Name,
		AnnotationRootPath: params.Path, AnnotationPVCUID: string(options.PVC.UID), AnnotationClaimNamespace: options.PVC.Namespace,
		AnnotationClaimName: options.PVC.Name, AnnotationArchive: strconv.FormatBool(params.ArchiveOnDelete), AnnotationRootSquash: strconv.FormatBool(params.RootSquash),
	}}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete, AccessModes: append([]corev1.PersistentVolumeAccessMode(nil), options.PVC.Spec.AccessModes...), Capacity: corev1.ResourceList{corev1.ResourceStorage: capacity}, VolumeMode: &volumeMode, MountOptions: []string{"vers=4.1", "proto=tcp", "port=2049"}, PersistentVolumeSource: corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: clusterIP, Path: exportPath}}}}
	p.recorder.Eventf(options.PVC, corev1.EventTypeNormal, "Provisioned", "Shared volume is ready on storage node %s through Service ClusterIP %s", chosen.Name, clusterIP)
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
	annotations := pv.Annotations
	archive, err := strconv.ParseBool(annotations[AnnotationArchive])
	if err != nil {
		return p.deleteFailure(pv, "InvalidDeleteMetadata", fmt.Errorf("PV archive metadata is invalid; set annotation %s to true or false before retrying deletion", AnnotationArchive))
	}
	archiveName := ""
	if archive {
		archiveName = ArchiveName(annotations[AnnotationClaimNamespace], annotations[AnnotationClaimName], p.now())
	}
	if err := p.directories.Delete(ctx, pv.Name, annotations[AnnotationNode], annotations[AnnotationRootPath], annotations[AnnotationPVCUID], archiveName, archive); err != nil {
		return p.deleteFailure(pv, "DirectoryDeleteFailed", fmt.Errorf("cannot %s data on node %s; restore node access and retry PV deletion: %w", map[bool]string{true: "archive", false: "remove"}[archive], annotations[AnnotationNode], err))
	}
	p.recorder.Eventf(claimObject(pv), corev1.EventTypeNormal, "VolumeDataHandled", "Backing data was %s on storage node %s", map[bool]string{true: "archived", false: "removed"}[archive], annotations[AnnotationNode])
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
		if pv.Annotations[AnnotationProvisioner] == ProvisionerName {
			counts[pv.Annotations[AnnotationNode]]++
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
