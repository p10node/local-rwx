package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

func TestPreflightRequiresMountHelperAndNFSv4KernelSupport(t *testing.T) {
	root := t.TempDir()
	if _, err := Preflight(root); err == nil {
		t.Fatal("accepted node without mount.nfs")
	}
	installHostFixtures(t, root)
	result, err := Preflight(root)
	if err != nil {
		t.Fatal(err)
	}
	if !result.NFSv4 || result.MountHelper == "" {
		t.Fatalf("result=%#v", result)
	}
}

func TestPreflightFailsWhenHostFreeSpaceCannotBeRead(t *testing.T) {
	root := t.TempDir()
	installHostFixtures(t, root)
	original := statfs
	statfs = func(string, *syscall.Statfs_t) error { return errors.New("statfs unavailable") }
	t.Cleanup(func() { statfs = original })
	if _, err := Preflight(root); err == nil || !strings.Contains(err.Error(), "cannot inspect free space") {
		t.Fatalf("Preflight() error = %v", err)
	}
}

func TestPreflightMeasuresTheConfiguredHostStoragePath(t *testing.T) {
	root := t.TempDir()
	installHostFixtures(t, root)
	original := statfs
	var measured string
	statfs = func(path string, stat *syscall.Statfs_t) error {
		measured = path
		stat.Bavail = 7
		stat.Bsize = 4096
		return nil
	}
	t.Cleanup(func() { statfs = original })
	result, err := PreflightPath(root, "/mnt/data")
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(root, "mnt/data")
	if measured != wantPath || result.FreeBytes != 7*4096 {
		t.Fatalf("measured=%q free=%d, want path=%q free=%d", measured, result.FreeBytes, wantPath, 7*4096)
	}
}

func TestRunPatchesFreeBytesAndRetriesConflict(t *testing.T) {
	root := t.TempDir()
	installHostFixtures(t, root)
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	client.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "worker-a", errors.New("race"))
		}
		cancel()
		return false, nil, nil
	})
	client.PrependReactor("update", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "worker-a", errors.New("race"))
	})
	if err := Run(ctx, client, record.NewFakeRecorder(10), "worker-a", root, "127.0.0.1:0"); err != nil {
		t.Fatalf("Run exited after a recoverable annotation conflict: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("patch attempts=%d, want conflict retry", attempts)
	}
	node, err := client.CoreV1().Nodes().Get(context.Background(), "worker-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if node.Annotations[FreeBytesAnnotation] == "" {
		t.Fatal("free-bytes annotation was not patched")
	}
	if node.Annotations[FreeBytesPathAnnotation] != DefaultStoragePath {
		t.Fatalf("reported path=%q, want %s", node.Annotations[FreeBytesPathAnnotation], DefaultStoragePath)
	}
	if _, err := time.Parse(time.RFC3339Nano, node.Annotations[FreeBytesObservedAtAnnotation]); err != nil {
		t.Fatalf("observed-at annotation=%q: %v", node.Annotations[FreeBytesObservedAtAnnotation], err)
	}
}

func TestRunClearsStaleFreeBytesAfterPreflightFailure(t *testing.T) {
	hostRoot := t.TempDir()
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Annotations: map[string]string{FreeBytesAnnotation: "9999999999"}}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	patchedZero := false
	client.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch := string(action.(clienttesting.PatchAction).GetPatch())
		patchedZero = strings.Contains(patch, `"local-rwx.p10node.io/free-bytes":"0"`) &&
			strings.Contains(patch, `"local-rwx.p10node.io/free-bytes-path":"/var/lib/local-rwx"`) &&
			strings.Contains(patch, `"local-rwx.p10node.io/free-bytes-observed-at":`)
		cancel()
		return true, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}, nil
	})
	if err := Run(ctx, client, record.NewFakeRecorder(1), "node-a", hostRoot, "127.0.0.1:0"); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if !patchedZero {
		t.Fatal("preflight failure did not atomically publish unavailable bytes, path, and observation time")
	}
}

func installHostFixtures(t *testing.T, root string) {
	t.Helper()
	for _, directory := range []string{"sbin", "proc", "var/lib/local-rwx"} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "sbin", "mount.nfs"), []byte("helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "filesystems"), []byte("nodev\tnfs4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
