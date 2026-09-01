package node

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSelectPrefersExplicitPVCAnnotation(t *testing.T) {
	nodes := []corev1.Node{readyNode("a", nil), readyNode("b", map[string]string{StorageLabel: "true"})}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{NodeAnnotation: "a"}}}
	got, err := Select(nodes, pvc, map[string]string{"nodeName": "b"}, nil)
	if err != nil || got.Name != "a" {
		t.Fatalf("Select() = %v, %v; want a", got.Name, err)
	}
}

func TestSelectUsesStorageClassOverride(t *testing.T) {
	nodes := []corev1.Node{readyNode("a", nil), readyNode("b", nil)}
	got, err := Select(nodes, &corev1.PersistentVolumeClaim{}, map[string]string{"nodeName": "b"}, nil)
	if err != nil || got.Name != "b" {
		t.Fatalf("Select() = %v, %v; want b", got.Name, err)
	}
}

func TestSelectUsesOnlyLabeledNodesWhenAnyExist(t *testing.T) {
	nodes := []corev1.Node{readyNode("a", nil), readyNode("b", map[string]string{StorageLabel: "true"})}
	got, err := Select(nodes, &corev1.PersistentVolumeClaim{}, nil, map[string]int{"a": 0, "b": 9})
	if err != nil || got.Name != "b" {
		t.Fatalf("Select() = %v, %v; want b", got.Name, err)
	}
}

func TestSelectFallsBackToLeastUsedSchedulableReadyNode(t *testing.T) {
	bad := readyNode("bad", nil)
	bad.Spec.Unschedulable = true
	nodes := []corev1.Node{readyNode("busy", nil), readyNode("free", nil), bad}
	got, err := Select(nodes, &corev1.PersistentVolumeClaim{}, nil, map[string]int{"busy": 3, "free": 1})
	if err != nil || got.Name != "free" {
		t.Fatalf("Select() = %v, %v; want free", got.Name, err)
	}
}

func TestSelectUsesReportedFreeSpaceToBreakEqualVolumeCounts(t *testing.T) {
	low := readyNode("low", nil)
	low.Annotations = map[string]string{FreeBytesAnnotation: "1024"}
	high := readyNode("high", nil)
	high.Annotations = map[string]string{FreeBytesAnnotation: "4096"}
	got, err := Select([]corev1.Node{low, high}, &corev1.PersistentVolumeClaim{}, nil, map[string]int{"low": 1, "high": 1})
	if err != nil || got.Name != "high" {
		t.Fatalf("Select() = %v, %v; want node with more reported free space", got.Name, err)
	}
}

func TestSelectExcludesNodesWithUntoleratedNoScheduleTaints(t *testing.T) {
	controlPlane := readyNode("control-plane", nil)
	controlPlane.Spec.Taints = []corev1.Taint{{
		Key:    "node-role.kubernetes.io/control-plane",
		Effect: corev1.TaintEffectNoSchedule,
	}}

	got, err := Select(
		[]corev1.Node{controlPlane, readyNode("worker", nil)},
		&corev1.PersistentVolumeClaim{},
		nil,
		nil,
	)
	if err != nil || got.Name != "worker" {
		t.Fatalf("Select() = %v, %v; want worker because server pods do not tolerate NoSchedule taints", got.Name, err)
	}
}

func TestSelectRejectsMissingExplicitNodeWithActionableMessage(t *testing.T) {
	_, err := Select([]corev1.Node{readyNode("a", nil)}, &corev1.PersistentVolumeClaim{}, map[string]string{"nodeName": "missing"}, nil)
	if err == nil || err.Error() != `requested node "missing" does not exist; set StorageClass parameter nodeName or PVC annotation local-rwx.p10node.io/node to a schedulable Ready node` {
		t.Fatalf("unexpected error: %v", err)
	}
}

func readyNode(name string, labels map[string]string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
}
