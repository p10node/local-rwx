package provisioner

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDedicatedDirectoryPathsSeparateExportedDataFromRecoveryState(t *testing.T) {
	if got := modeEnsureDataPath("dedicated", "uid"); got != "/data/dedicated/pvc-uid/shared" {
		t.Fatalf("dedicated exported data path=%q", got)
	}
	if got := modeVolumeRootPath("dedicated", "uid"); got != "/data/dedicated/pvc-uid" {
		t.Fatalf("dedicated deletion root=%q", got)
	}
}

func TestDirectoryJobReachesTheDataNodeThroughAnyTaint(t *testing.T) {
	client := fake.NewSimpleClientset()
	manager := NewJobDirectoryManager(client, "local-rwx-server", "server:test")
	manager.pollInterval = time.Millisecond
	manager.timeout = 10 * time.Millisecond

	// The Job never succeeds against the fake client; the created object is what
	// matters here.
	_ = manager.EnsureMode(context.Background(), "pvc-uid", "tainted-worker", "/var/lib/local-rwx", "uid", "hostpath", 0o777, -1, -1)
	job, err := client.BatchV1().Jobs("local-rwx-server").Get(context.Background(), "pvc-uid-mkdir", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.NodeName != "tainted-worker" {
		t.Fatalf("directory Job nodeName=%q, want the recorded data node", pod.NodeName)
	}
	// A hostpath volume follows the node the scheduler already placed a
	// tolerating consumer on, and a transient NoExecute taint must not evict a
	// directory operation a PVC is waiting on.
	if len(pod.Tolerations) != 1 || pod.Tolerations[0].Operator != corev1.TolerationOpExists ||
		pod.Tolerations[0].Key != "" || pod.Tolerations[0].Effect != "" {
		t.Fatalf("directory Job tolerations=%v; want one unconditional Exists toleration", pod.Tolerations)
	}
}

func TestFailedDirectoryJobIsRemovedSoProvisioningCanRetry(t *testing.T) {
	failed := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "operation", Namespace: "local-rwx-server"},
		Status:     batchv1.JobStatus{Failed: 1},
	}
	client := fake.NewSimpleClientset(failed)
	manager := NewJobDirectoryManager(client, "local-rwx-server", "server:test")
	manager.pollInterval = time.Millisecond

	err := manager.run(context.Background(), "operation", "worker-a", "/data", []string{"true"})
	if err == nil || !strings.Contains(err.Error(), "removed failed directory Job") {
		t.Fatalf("run() error = %v", err)
	}
	_, getErr := client.BatchV1().Jobs("local-rwx-server").Get(context.Background(), "operation", metav1.GetOptions{})
	if !apierrors.IsNotFound(getErr) {
		t.Fatalf("failed Job was not removed: %v", getErr)
	}
}
