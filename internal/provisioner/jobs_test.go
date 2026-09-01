package provisioner

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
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
