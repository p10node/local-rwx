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

	coordinationv1 "k8s.io/api/coordination/v1"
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

func TestRunPublishesFreeBytesLeaseAndRetriesConflict(t *testing.T) {
	root := t.TempDir()
	installHostFixtures(t, root)
	client := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: ReportNamespace}},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	client.PrependReactor("patch", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, "worker-a", errors.New("race"))
		}
		cancel()
		return false, nil, nil
	})
	failOnNodeWrites(t, client)
	if err := Run(ctx, client, record.NewFakeRecorder(10), "worker-a", root, "127.0.0.1:0"); err != nil {
		t.Fatalf("Run exited after a recoverable lease conflict: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("lease patch attempts=%d, want conflict retry", attempts)
	}
	lease, err := client.CoordinationV1().Leases(ReportNamespace).Get(context.Background(), "worker-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Annotations[FreeBytesAnnotation] == "" {
		t.Fatal("free-bytes lease annotation was not published")
	}
	if lease.Annotations[FreeBytesPathAnnotation] != DefaultStoragePath {
		t.Fatalf("reported path=%q, want %s", lease.Annotations[FreeBytesPathAnnotation], DefaultStoragePath)
	}
	if _, err := time.Parse(time.RFC3339Nano, lease.Annotations[FreeBytesObservedAtAnnotation]); err != nil {
		t.Fatalf("observed-at annotation=%q: %v", lease.Annotations[FreeBytesObservedAtAnnotation], err)
	}
}

func TestRunCreatesTheFreeBytesLeaseWhenItIsMissing(t *testing.T) {
	root := t.TempDir()
	installHostFixtures(t, root)
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.PrependReactor("create", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})
	failOnNodeWrites(t, client)
	if err := Run(ctx, client, record.NewFakeRecorder(10), "worker-a", root, "127.0.0.1:0"); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	lease, err := client.CoordinationV1().Leases(ReportNamespace).Get(context.Background(), "worker-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("a missing lease must be created on the first report: %v", err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "worker-a" || lease.Spec.RenewTime == nil {
		t.Fatalf("lease spec=%#v, want holder identity and renew time", lease.Spec)
	}
}

func TestRunClearsStaleFreeBytesAfterPreflightFailure(t *testing.T) {
	hostRoot := t.TempDir()
	client := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Namespace: ReportNamespace, Annotations: map[string]string{FreeBytesAnnotation: "9999999999"}}},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	patchedZero := false
	client.PrependReactor("patch", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patch := string(action.(clienttesting.PatchAction).GetPatch())
		patchedZero = strings.Contains(patch, `"local-rwx.p10node.io/free-bytes":"0"`) &&
			strings.Contains(patch, `"local-rwx.p10node.io/free-bytes-path":"/var/lib/local-rwx"`) &&
			strings.Contains(patch, `"local-rwx.p10node.io/free-bytes-observed-at":`)
		cancel()
		return true, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Namespace: ReportNamespace}}, nil
	})
	failOnNodeWrites(t, client)
	if err := Run(ctx, client, record.NewFakeRecorder(1), "node-a", hostRoot, "127.0.0.1:0"); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if !patchedZero {
		t.Fatal("preflight failure did not atomically publish unavailable bytes, path, and observation time")
	}
}

// failOnNodeWrites locks in the least-privilege telemetry transport: RBAC cannot
// scope a Node write to the writer's own Node, so the agent must never write one.
func failOnNodeWrites(t *testing.T, client *fake.Clientset) {
	t.Helper()
	for _, verb := range []string{"patch", "update", "create", "delete"} {
		client.PrependReactor(verb, "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
			t.Errorf("agent performed a %s on nodes; it must only write its namespaced lease", action.GetVerb())
			return true, nil, nil
		})
	}
}

// A stock Debian or Ubuntu node with nfs-common installed registers no nfs4
// until something loads the module, and the kernel loads it on the first real
// mount. Calling that node unsupported refused every volume on a cluster that
// works, which is what a fresh three-node Ubuntu 24.04 install actually did.
func TestPreflightAcceptsAnInstalledButUnloadedNFSv4Module(t *testing.T) {
	root := t.TempDir()
	installHostFixtures(t, root)
	if err := os.WriteFile(filepath.Join(root, "proc", "filesystems"), []byte("nodev\ttmpfs\nnodev\tcgroup2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Preflight(root); err == nil {
		t.Fatal("a node with neither a registered nfs4 nor an installed module was accepted")
	}

	kernel := "6.8.0-138-generic"
	if err := os.MkdirAll(filepath.Join(root, "proc/sys/kernel"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc/sys/kernel/osrelease"), []byte(kernel+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Preflight(root); err == nil {
		t.Fatal("a node with no nfsv4 module for its running kernel was accepted")
	}

	moduleDir := filepath.Join(root, "usr/lib/modules", kernel, "kernel/fs/nfs")
	if err := os.MkdirAll(moduleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moduleDir, "nfsv4.ko.zst"), []byte("module"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := Preflight(root)
	if err != nil {
		t.Fatalf("a node whose kernel ships nfsv4 was rejected: %v", err)
	}
	if !result.NFSv4 {
		t.Fatal("NFSv4 support was not reported for a node with an installed module")
	}
}

func TestRunPublishesAndThenClearsThePreflightReason(t *testing.T) {
	root := t.TempDir()
	// No mount.nfs anywhere: preflight fails with an actionable reason.
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	if err := RunForPath(ctx, client, record.NewFakeRecorder(8), "node-a", root, DefaultStoragePath, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	lease, err := client.CoordinationV1().Leases(ReportNamespace).Get(context.Background(), "node-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lease.Annotations[PreflightErrorAnnotation], "mount.nfs is missing") {
		t.Fatalf("lease preflight reason = %q; want the actionable cause", lease.Annotations[PreflightErrorAnnotation])
	}
	if lease.Annotations[FreeBytesAnnotation] != "0" {
		t.Fatalf("free bytes = %q; a failed preflight must still fail the floor closed", lease.Annotations[FreeBytesAnnotation])
	}

	// Once the node is repaired the stale reason must not linger, or every later
	// placement would keep blaming a condition that no longer exists.
	installHostFixtures(t, root)
	ctx, cancel = context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	if err := RunForPath(ctx, client, record.NewFakeRecorder(8), "node-a", root, DefaultStoragePath, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	lease, err = client.CoordinationV1().Leases(ReportNamespace).Get(context.Background(), "node-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reason, found := lease.Annotations[PreflightErrorAnnotation]; found && reason != "" {
		t.Fatalf("recovered node still reports %q", reason)
	}
	if lease.Annotations[FreeBytesAnnotation] == "0" || lease.Annotations[FreeBytesAnnotation] == "" {
		t.Fatalf("recovered node reports free bytes %q", lease.Annotations[FreeBytesAnnotation])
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
