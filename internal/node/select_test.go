package node

import (
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSelectPrefersExplicitPVCAnnotation(t *testing.T) {
	nodes := []corev1.Node{readyNode("a", nil), readyNode("b", map[string]string{StorageLabel: "true"})}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{NodeAnnotation: "a"}}}
	got, err := Select(nodes, reportsOf(nodes), pvc, map[string]string{"nodeName": "b"}, nil)
	if err != nil || got.Name != "a" {
		t.Fatalf("Select(, reportsOf()) = %v, %v; want a", got.Name, err)
	}
}

func TestSelectUsesStorageClassOverride(t *testing.T) {
	nodes := []corev1.Node{readyNode("a", nil), readyNode("b", nil)}
	got, err := Select(nodes, reportsOf(nodes), &corev1.PersistentVolumeClaim{}, map[string]string{"nodeName": "b"}, nil)
	if err != nil || got.Name != "b" {
		t.Fatalf("Select(, reportsOf()) = %v, %v; want b", got.Name, err)
	}
}

func TestSelectUsesOnlyLabeledNodesWhenAnyExist(t *testing.T) {
	nodes := []corev1.Node{readyNode("a", nil), readyNode("b", map[string]string{StorageLabel: "true"})}
	got, err := Select(nodes, reportsOf(nodes), &corev1.PersistentVolumeClaim{}, nil, map[string]int{"a": 0, "b": 9})
	if err != nil || got.Name != "b" {
		t.Fatalf("Select(, reportsOf()) = %v, %v; want b", got.Name, err)
	}
}

func TestSelectFallsBackToLeastUsedSchedulableReadyNode(t *testing.T) {
	bad := readyNode("bad", nil)
	bad.Spec.Unschedulable = true
	nodes := []corev1.Node{readyNode("busy", nil), readyNode("free", nil), bad}
	got, err := Select(nodes, reportsOf(nodes), &corev1.PersistentVolumeClaim{}, nil, map[string]int{"busy": 3, "free": 1})
	if err != nil || got.Name != "free" {
		t.Fatalf("Select(, reportsOf()) = %v, %v; want free", got.Name, err)
	}
}

func TestSelectUsesReportedFreeSpaceToBreakEqualVolumeCounts(t *testing.T) {
	// The Node objects carry the opposite ranking on purpose: only the agent's
	// lease report may decide placement, and the agent cannot write Nodes.
	low := readyNode("low", nil)
	low.Annotations[FreeBytesAnnotation] = "4294967296"
	high := readyNode("high", nil)
	high.Annotations[FreeBytesAnnotation] = "2147483648"
	reports := map[string]map[string]string{
		"low":  freeSpaceAnnotations(2147483648, time.Now(), "/var/lib/local-rwx"),
		"high": freeSpaceAnnotations(4294967296, time.Now(), "/var/lib/local-rwx"),
	}
	got, err := Select([]corev1.Node{low, high}, reports, &corev1.PersistentVolumeClaim{}, nil, map[string]int{"low": 1, "high": 1})
	if err != nil || got.Name != "high" {
		t.Fatalf("Select() = %v, %v; want the node whose lease reports more free space", got.Name, err)
	}
}

func TestSelectRejectsNodesBelowMinimumFreeSpace(t *testing.T) {
	low := readyNode("low", nil)
	low.Annotations[FreeBytesAnnotation] = "1024"
	_, err := Select([]corev1.Node{low}, reportsOf([]corev1.Node{low}), &corev1.PersistentVolumeClaim{}, map[string]string{"minFreeBytes": "2048"}, nil)
	if err == nil || err.Error() != "no eligible storage node reports at least 2048 free bytes; free disk space, lower StorageClass parameter minFreeBytes, or repair the local-rwx agent" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSelectFailsClosedWhenFreeSpaceIsUnreported(t *testing.T) {
	node := readyNode("unknown", nil)
	delete(node.Annotations, FreeBytesAnnotation)
	_, err := Select([]corev1.Node{node}, reportsOf([]corev1.Node{node}), &corev1.PersistentVolumeClaim{}, map[string]string{"minFreeBytes": "1"}, nil)
	if err == nil || !strings.Contains(err.Error(), "repair the local-rwx agent") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSelectFailsClosedOnStaleFutureOrWrongPathFreeSpaceReports(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		parameters  map[string]string
		want        string
	}{
		{name: "stale", annotations: freeSpaceAnnotations(1<<40, time.Now().Add(-3*time.Minute), "/var/lib/local-rwx"), want: "stale"},
		{name: "future", annotations: freeSpaceAnnotations(1<<40, time.Now().Add(time.Hour), "/var/lib/local-rwx"), want: "future"},
		{name: "wrong path", annotations: freeSpaceAnnotations(1<<40, time.Now(), "/var/lib/local-rwx"), parameters: map[string]string{"path": "/mnt/data"}, want: "/mnt/data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := readyNode("worker", nil)
			node.Annotations = tt.annotations
			_, err := Select([]corev1.Node{node}, reportsOf([]corev1.Node{node}), &corev1.PersistentVolumeClaim{}, tt.parameters, nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Select(, reportsOf()) error=%v, want fail-closed message containing %q", err, tt.want)
			}
		})
	}
}

func TestSelectAllowsExplicitFreeSpaceFloorOptOutWithoutTelemetry(t *testing.T) {
	node := readyNode("worker", nil)
	node.Annotations = nil
	got, err := Select([]corev1.Node{node}, reportsOf([]corev1.Node{node}), &corev1.PersistentVolumeClaim{}, map[string]string{"minFreeBytes": "0", "path": "/mnt/unreported"}, nil)
	if err != nil || got.Name != "worker" {
		t.Fatalf("Select(, reportsOf()) = %q, %v; want explicit minFreeBytes=0 opt-out", got.Name, err)
	}
}

func TestSelectHonorsSchedulerSelectedTaintedNode(t *testing.T) {
	selected := readyNode("selected", nil)
	selected.Spec.Taints = []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"volume.kubernetes.io/selected-node": "selected"}}}
	got, err := Select([]corev1.Node{selected}, reportsOf([]corev1.Node{selected}), pvc, map[string]string{"minFreeBytes": "1"}, nil)
	if err != nil || got.Name != "selected" {
		t.Fatalf("Select(, reportsOf()) = %q, %v; want scheduler-selected tainted node", got.Name, err)
	}
}

func TestSelectExcludesNodesWithUntoleratedNoScheduleTaints(t *testing.T) {
	controlPlane := readyNode("control-plane", nil)
	controlPlane.Spec.Taints = []corev1.Taint{{
		Key:    "node-role.kubernetes.io/control-plane",
		Effect: corev1.TaintEffectNoSchedule,
	}}

	got, err := Select(
		[]corev1.Node{controlPlane, readyNode("worker", nil)}, reportsOf([]corev1.Node{controlPlane, readyNode("worker", nil)}),
		&corev1.PersistentVolumeClaim{},
		nil,
		nil,
	)
	if err != nil || got.Name != "worker" {
		t.Fatalf("Select(, reportsOf()) = %v, %v; want worker because server pods do not tolerate NoSchedule taints", got.Name, err)
	}
}

func TestSelectRejectsMissingExplicitNodeWithActionableMessage(t *testing.T) {
	_, err := Select([]corev1.Node{readyNode("a", nil)}, reportsOf([]corev1.Node{readyNode("a", nil)}), &corev1.PersistentVolumeClaim{}, map[string]string{"nodeName": "missing"}, nil)
	if err == nil || err.Error() != `requested node "missing" does not exist; set StorageClass parameter nodeName or PVC annotation local-rwx.p10node.io/node to an existing node` {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSelectReportsExplicitNodeBelowFreeSpaceFloor(t *testing.T) {
	node := readyNode("full", nil)
	node.Annotations[FreeBytesAnnotation] = "1024"
	_, err := Select([]corev1.Node{node}, reportsOf([]corev1.Node{node}), &corev1.PersistentVolumeClaim{}, map[string]string{"nodeName": "full", "minFreeBytes": "2Ki"}, nil)
	if err == nil || !strings.Contains(err.Error(), "reports 1024 free bytes") || !strings.Contains(err.Error(), "minFreeBytes 2048") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSelectNamesTheRealPreflightCauseInsteadOfBlamingDiskSpace(t *testing.T) {
	// The agent zeroes free bytes when preflight fails, which is how the floor
	// refuses the node. Reporting only that reads as "no node has enough disk
	// space" on a node with an almost empty disk.
	node := readyNode("worker", nil)
	reports := map[string]map[string]string{"worker": freeSpaceAnnotations(0, time.Now(), "/var/lib/local-rwx")}
	reports["worker"][PreflightErrorAnnotation] = "mount.nfs is missing; install nfs-common (Debian/Ubuntu) or nfs-utils (RHEL/Fedora) on this node"

	_, err := Select([]corev1.Node{node}, reports, &corev1.PersistentVolumeClaim{}, nil, nil)
	if err == nil {
		t.Fatal("a node that failed preflight was accepted")
	}
	if !strings.Contains(err.Error(), "failed its local-rwx node preflight") || !strings.Contains(err.Error(), "mount.nfs is missing") {
		t.Fatalf("error = %v; want the preflight reason, not a disk-space message", err)
	}
	if strings.Contains(err.Error(), "free disk space") {
		t.Fatalf("error = %v; blames disk space for a preflight failure", err)
	}

	// The same node, once its agent recovers, is placed normally.
	delete(reports["worker"], PreflightErrorAnnotation)
	reports["worker"] = freeSpaceAnnotations(10<<30, time.Now(), "/var/lib/local-rwx")
	if got, err := Select([]corev1.Node{node}, reports, &corev1.PersistentVolumeClaim{}, nil, nil); err != nil || got.Name != "worker" {
		t.Fatalf("Select() = %q, %v; want the recovered node", got.Name, err)
	}
}

func TestSelectReportsAnExplicitNodesPreflightCause(t *testing.T) {
	node := readyNode("pinned", nil)
	reports := map[string]map[string]string{"pinned": freeSpaceAnnotations(0, time.Now(), "/var/lib/local-rwx")}
	reports["pinned"][PreflightErrorAnnotation] = "this node has no NFSv4 client"
	_, err := Select([]corev1.Node{node}, reports, &corev1.PersistentVolumeClaim{}, map[string]string{"nodeName": "pinned"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no NFSv4 client") {
		t.Fatalf("error = %v; want the pinned node's preflight reason", err)
	}
}

func readyNode(name string, labels map[string]string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, Annotations: freeSpaceAnnotations(10737418240, time.Now(), "/var/lib/local-rwx")}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
}

func freeSpaceAnnotations(bytes uint64, observedAt time.Time, path string) map[string]string {
	return map[string]string{
		FreeBytesAnnotation:           strconv.FormatUint(bytes, 10),
		FreeBytesObservedAtAnnotation: observedAt.UTC().Format(time.RFC3339Nano),
		FreeBytesPathAnnotation:       path,
	}
}

func TestSelectIgnoresFreeSpaceAnnotationsOnTheNodeObject(t *testing.T) {
	// The agent has no permission to write Node objects, so anything found there
	// is untrusted: only the namespaced lease report may satisfy the floor.
	node := readyNode("a", nil)
	if _, err := Select([]corev1.Node{node}, nil, &corev1.PersistentVolumeClaim{}, map[string]string{"minFreeBytes": "1"}, nil); err == nil {
		t.Fatal("Node annotations must not satisfy the free-space floor without a lease report")
	}
	reports := map[string]map[string]string{"a": freeSpaceAnnotations(10737418240, time.Now(), "/var/lib/local-rwx")}
	if got, err := Select([]corev1.Node{node}, reports, &corev1.PersistentVolumeClaim{}, map[string]string{"minFreeBytes": "1"}, nil); err != nil || got.Name != "a" {
		t.Fatalf("Select() = %q, %v; want the node backed by a lease report", got.Name, err)
	}
}

// reportsOf indexes the free-space annotations the fixtures put on each node.
// Production reads the same annotations from the agent's namespaced Lease.
func reportsOf(nodes []corev1.Node) map[string]map[string]string {
	reports := make(map[string]map[string]string, len(nodes))
	for _, node := range nodes {
		reports[node.Name] = node.Annotations
	}
	return reports
}
