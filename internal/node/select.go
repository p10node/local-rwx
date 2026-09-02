package node

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
)

const (
	StorageLabel                  = "local-rwx.p10node.io/storage"
	NodeAnnotation                = "local-rwx.p10node.io/node"
	FreeBytesAnnotation           = "local-rwx.p10node.io/free-bytes"
	FreeBytesObservedAtAnnotation = "local-rwx.p10node.io/free-bytes-observed-at"
	FreeBytesPathAnnotation       = "local-rwx.p10node.io/free-bytes-path"
	PreflightErrorAnnotation      = "local-rwx.p10node.io/preflight-error"
	DefaultMinFreeBytes           = uint64(1 << 30)
	DefaultStoragePath            = "/var/lib/local-rwx"
	FreeBytesMaxAge               = 2 * time.Minute
)

// Select chooses a deterministic, Ready, schedulable storage node. PVC annotation
// has precedence over the StorageClass parameter because it is the per-claim override.
//
// reports maps a node name to the free-space annotations its agent published. The
// agent writes those to a namespaced Lease rather than to the Node object: RBAC
// cannot scope a Node write to the writer's own Node, so a Node-writing agent
// would hold cluster-wide permission to taint, label, or cordon every Node.
func Select(nodes []corev1.Node, reports map[string]map[string]string, pvc *corev1.PersistentVolumeClaim, parameters map[string]string, volumesByNode map[string]int) (corev1.Node, error) {
	explicit := ""
	selectedByScheduler := false
	minimumFreeBytes := DefaultMinFreeBytes
	storagePath := DefaultStoragePath
	if parameters != nil {
		explicit = parameters["nodeName"]
		if parameters["path"] != "" {
			storagePath = filepath.Clean(parameters["path"])
		}
		if raw := parameters["minFreeBytes"]; raw != "" {
			quantity, err := apiresource.ParseQuantity(raw)
			if err != nil || quantity.Sign() < 0 {
				return corev1.Node{}, fmt.Errorf("StorageClass parameter minFreeBytes must be a non-negative Kubernetes quantity such as 1Gi")
			}
			minimumFreeBytes = uint64(quantity.Value())
		}
	}
	if pvc != nil && pvc.Annotations[NodeAnnotation] != "" {
		explicit = pvc.Annotations[NodeAnnotation]
	}
	if pvc != nil && pvc.Annotations["volume.kubernetes.io/selected-node"] != "" {
		explicit = pvc.Annotations["volume.kubernetes.io/selected-node"]
		selectedByScheduler = true
	}
	eligible := make([]corev1.Node, 0, len(nodes))
	var firstTelemetryError error
	now := time.Now()
	for _, candidate := range nodes {
		if explicit != "" && candidate.Name != explicit {
			continue
		}
		if !isReady(candidate) || (!selectedByScheduler && !isSchedulable(candidate)) {
			continue
		}
		if minimumFreeBytes > 0 {
			free, err := reportedFreeBytes(candidate.Name, reports[candidate.Name], storagePath, now)
			if err != nil {
				if firstTelemetryError == nil {
					firstTelemetryError = err
				}
				continue
			}
			if free < minimumFreeBytes {
				continue
			}
		}
		eligible = append(eligible, candidate)
	}
	if explicit != "" && len(eligible) == 0 {
		for _, candidate := range nodes {
			if candidate.Name != explicit {
				continue
			}
			if !isReady(candidate) {
				return corev1.Node{}, fmt.Errorf("requested node %q is not Ready; restore the node or choose another with StorageClass parameter nodeName or PVC annotation %s", explicit, NodeAnnotation)
			}
			if !selectedByScheduler && !isSchedulable(candidate) {
				return corev1.Node{}, fmt.Errorf("requested node %q is tainted or unschedulable; make it schedulable or choose another with StorageClass parameter nodeName or PVC annotation %s", explicit, NodeAnnotation)
			}
			if minimumFreeBytes > 0 {
				free, err := reportedFreeBytes(candidate.Name, reports[candidate.Name], storagePath, now)
				if err != nil {
					return corev1.Node{}, fmt.Errorf("requested node %q cannot be used: %w", explicit, err)
				}
				return corev1.Node{}, fmt.Errorf("requested node %q reports %d free bytes, below StorageClass minFreeBytes %d; free disk space or lower the floor", explicit, free, minimumFreeBytes)
			}
		}
		return corev1.Node{}, fmt.Errorf("requested node %q does not exist; set StorageClass parameter nodeName or PVC annotation %s to an existing node", explicit, NodeAnnotation)
	}
	if explicit == "" {
		hasLabeled := false
		for _, candidate := range eligible {
			if candidate.Labels[StorageLabel] == "true" {
				hasLabeled = true
				break
			}
		}
		if hasLabeled {
			filtered := eligible[:0]
			for _, candidate := range eligible {
				if candidate.Labels[StorageLabel] == "true" {
					filtered = append(filtered, candidate)
				}
			}
			eligible = filtered
		}
	}
	if len(eligible) == 0 {
		if minimumFreeBytes > 0 {
			if firstTelemetryError != nil {
				return corev1.Node{}, fmt.Errorf("no storage node is usable: %w", firstTelemetryError)
			}
			return corev1.Node{}, fmt.Errorf("no eligible storage node reports at least %d free bytes; free disk space, lower StorageClass parameter minFreeBytes, or repair the local-rwx agent", minimumFreeBytes)
		}
		return corev1.Node{}, fmt.Errorf("no schedulable Ready storage node exists; make a node Ready and schedulable or label one %s=true", StorageLabel)
	}
	// The tie-break reads the agent's lease report, never the Node object: the
	// agent has no permission to write Nodes, so a free-bytes annotation found
	// there was written by something else and must not steer placement.
	sort.Slice(eligible, func(i, j int) bool {
		left, right := volumesByNode[eligible[i].Name], volumesByNode[eligible[j].Name]
		if left == right {
			leftFree, _ := strconv.ParseUint(reports[eligible[i].Name][FreeBytesAnnotation], 10, 64)
			rightFree, _ := strconv.ParseUint(reports[eligible[j].Name][FreeBytesAnnotation], 10, 64)
			if leftFree != rightFree {
				return leftFree > rightFree
			}
			return eligible[i].Name < eligible[j].Name
		}
		return left < right
	})
	return eligible[0], nil
}

func reportedFreeBytes(nodeName string, report map[string]string, storagePath string, now time.Time) (uint64, error) {
	// A node whose agent reported a failed preflight publishes zero bytes so the
	// floor refuses it. Report why: otherwise a missing NFS client surfaces as
	// "no node has enough disk space" on nodes with an almost empty disk, and the
	// operator spends the outage looking at the wrong thing.
	if reason := report[PreflightErrorAnnotation]; reason != "" {
		return 0, fmt.Errorf("node %s failed its local-rwx node preflight: %s", nodeName, reason)
	}
	free, err := strconv.ParseUint(report[FreeBytesAnnotation], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("node %s has no valid %s report; repair the local-rwx agent", nodeName, FreeBytesAnnotation)
	}
	reportedPath := filepath.Clean(report[FreeBytesPathAnnotation])
	if reportedPath != filepath.Clean(storagePath) {
		return 0, fmt.Errorf("node %s measures path %q, not StorageClass path %q; point the StorageClass and the agent at the same absolute path", nodeName, report[FreeBytesPathAnnotation], storagePath)
	}
	observedAt, err := time.Parse(time.RFC3339Nano, report[FreeBytesObservedAtAnnotation])
	if err != nil {
		return 0, fmt.Errorf("node %s has no valid %s timestamp; repair the local-rwx agent", nodeName, FreeBytesObservedAtAnnotation)
	}
	if observedAt.After(now) {
		return 0, fmt.Errorf("node %s free-space report is from the future (%s)", nodeName, observedAt.UTC().Format(time.RFC3339Nano))
	}
	if now.Sub(observedAt) > FreeBytesMaxAge {
		return 0, fmt.Errorf("node %s free-space report is stale (%s old); repair the local-rwx agent", nodeName, now.Sub(observedAt).Round(time.Second))
	}
	return free, nil
}

// ReportsFromLeases indexes the agent free-space leases by node name.
func ReportsFromLeases(leases []coordinationv1.Lease) map[string]map[string]string {
	reports := make(map[string]map[string]string, len(leases))
	for _, lease := range leases {
		reports[lease.Name] = lease.Annotations
	}
	return reports
}

func isSchedulable(node corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute {
			return false
		}
	}
	return true
}

func isReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
