package provisioner

import (
	"context"
	"fmt"
	"sort"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/p10node/local-rwx/internal/nfs"
)

// ServerRecoverer restores a load-bearing NFS endpoint at the immutable
// ClusterIP already recorded in its PVs.
type ServerRecoverer interface {
	Recover(context.Context, string, string, bool, string) (string, error)
}

type recoveryRecord struct {
	node       string
	rootPath   string
	rootSquash bool
	clusterIP  string
}

// RecoverServers recreates missing shared server resources from PV annotations.
// Conflicting records fail closed because choosing either value could strand a PV.
func RecoverServers(ctx context.Context, client kubernetes.Interface, servers ServerRecoverer) error {
	volumes, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list local-rwx PVs for recovery: %w", err)
	}

	records := map[string]recoveryRecord{}
	for i := range volumes.Items {
		pv := &volumes.Items[i]
		if pv.Annotations[AnnotationProvisioner] != ProvisionerName {
			continue
		}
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
			return err
		}
		if existing, found := records[record.node]; found && existing != record {
			return fmt.Errorf("PVs for node %s contain conflicting immutable recovery metadata; restore consistent local-rwx annotations before --recover", record.node)
		}
		records[record.node] = record
	}

	nodes := make([]string, 0, len(records))
	for node := range records {
		nodes = append(nodes, node)
	}
	sort.Strings(nodes)
	for _, node := range nodes {
		record := records[node]
		if _, err := servers.Recover(ctx, record.node, record.rootPath, record.rootSquash, record.clusterIP); err != nil {
			return fmt.Errorf("recover NFS endpoint for node %s at ClusterIP %s: %w", record.node, record.clusterIP, err)
		}
	}
	return nil
}

func recoveryRecordFromPV(name string, annotations map[string]string, missingNFS bool, nfsServer string) (recoveryRecord, error) {
	record := recoveryRecord{
		node:      annotations[AnnotationNode],
		rootPath:  annotations[AnnotationRootPath],
		clusterIP: annotations[AnnotationServiceIP],
	}
	var err error
	record.rootSquash, err = strconv.ParseBool(annotations[AnnotationRootSquash])
	if record.node == "" || record.rootPath == "" || record.clusterIP == "" || err != nil || missingNFS || nfsServer != record.clusterIP {
		return recoveryRecord{}, fmt.Errorf("PV %s lacks consistent immutable recovery metadata; restore its node, root-path, root-squash, service-cluster-ip, and spec.nfs.server values before --recover", name)
	}
	return record, nil
}

// RecordedEndpointIPs maps each managed endpoint to the immutable ClusterIP its
// PVs already mount, keyed as nfs.RecordedEndpointKey does. An upgrade uses it to
// reject a Service that was deleted and recreated with a fresh address while
// existing PVs still point at the old one. Disagreement between a PV's recorded
// annotation and its own spec.nfs.server fails closed: an upgrade must not pick
// a winner when either choice can strand a live mount.
func RecordedEndpointIPs(ctx context.Context, client kubernetes.Interface) (map[string]string, error) {
	volumes, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list local-rwx PVs to reconcile endpoint addresses: %w", err)
	}
	recorded := map[string]string{}
	for i := range volumes.Items {
		pv := &volumes.Items[i]
		if pv.Annotations[AnnotationProvisioner] != ProvisionerName {
			continue
		}
		mode := pv.Annotations[AnnotationMode]
		if mode == "" {
			mode = "shared"
		}
		if mode == "hostpath" {
			continue
		}
		identity := pv.Annotations[AnnotationNode]
		if mode == "dedicated" {
			identity = pv.Name
		}
		clusterIP := pv.Annotations[AnnotationServiceIP]
		if identity == "" || clusterIP == "" || pv.Spec.NFS == nil || pv.Spec.NFS.Server != clusterIP {
			return nil, fmt.Errorf("PV %s lacks a consistent immutable endpoint address; restore its %s annotation and spec.nfs.server before upgrading", pv.Name, AnnotationServiceIP)
		}
		key := nfs.RecordedEndpointKey(mode, identity)
		if existing, found := recorded[key]; found && existing != clusterIP {
			return nil, fmt.Errorf("PVs for endpoint %s record conflicting immutable addresses %s and %s; restore consistent local-rwx annotations before upgrading", key, existing, clusterIP)
		}
		recorded[key] = clusterIP
	}
	return recorded, nil
}
