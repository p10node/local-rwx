package node

import (
	"fmt"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
)

const (
	StorageLabel        = "local-rwx.p10node.io/storage"
	NodeAnnotation      = "local-rwx.p10node.io/node"
	FreeBytesAnnotation = "local-rwx.p10node.io/free-bytes"
)

// Select chooses a deterministic, Ready, schedulable storage node. PVC annotation
// has precedence over the StorageClass parameter because it is the per-claim override.
func Select(nodes []corev1.Node, pvc *corev1.PersistentVolumeClaim, parameters map[string]string, volumesByNode map[string]int) (corev1.Node, error) {
	explicit := ""
	if parameters != nil {
		explicit = parameters["nodeName"]
	}
	if pvc != nil && pvc.Annotations[NodeAnnotation] != "" {
		explicit = pvc.Annotations[NodeAnnotation]
	}
	if pvc != nil && pvc.Annotations["volume.kubernetes.io/selected-node"] != "" {
		explicit = pvc.Annotations["volume.kubernetes.io/selected-node"]
	}
	eligible := make([]corev1.Node, 0, len(nodes))
	for _, candidate := range nodes {
		if explicit != "" && candidate.Name != explicit {
			continue
		}
		if isReadyAndSchedulable(candidate) {
			eligible = append(eligible, candidate)
		}
	}
	if explicit != "" && len(eligible) == 0 {
		return corev1.Node{}, fmt.Errorf("requested node %q does not exist; set StorageClass parameter nodeName or PVC annotation %s to a schedulable Ready node", explicit, NodeAnnotation)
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
		return corev1.Node{}, fmt.Errorf("no schedulable Ready storage node exists; make a node Ready and schedulable or label one %s=true", StorageLabel)
	}
	sort.Slice(eligible, func(i, j int) bool {
		left, right := volumesByNode[eligible[i].Name], volumesByNode[eligible[j].Name]
		if left == right {
			leftFree, _ := strconv.ParseUint(eligible[i].Annotations[FreeBytesAnnotation], 10, 64)
			rightFree, _ := strconv.ParseUint(eligible[j].Annotations[FreeBytesAnnotation], 10, 64)
			if leftFree != rightFree {
				return leftFree > rightFree
			}
			return eligible[i].Name < eligible[j].Name
		}
		return left < right
	})
	return eligible[0], nil
}

func isReadyAndSchedulable(node corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute {
			return false
		}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
