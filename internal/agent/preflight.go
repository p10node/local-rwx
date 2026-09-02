package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
)

const (
	FreeBytesAnnotation           = "local-rwx.p10node.io/free-bytes"
	FreeBytesObservedAtAnnotation = "local-rwx.p10node.io/free-bytes-observed-at"
	FreeBytesPathAnnotation       = "local-rwx.p10node.io/free-bytes-path"
	// PreflightErrorAnnotation carries why this node reported zero free bytes.
	// Without it the placement failure reads as "no node has enough disk space"
	// on nodes with a mostly empty disk, and the operator goes looking for the
	// wrong thing: the usual cause is a missing NFS client, not a full filesystem.
	PreflightErrorAnnotation = "local-rwx.p10node.io/preflight-error"
	DefaultStoragePath       = "/var/lib/local-rwx"
	// ReportNamespace holds one Lease per node carrying that node's free-space
	// telemetry. Kubernetes RBAC cannot restrict a Node write to the writer's own
	// Node, so the agent never writes Node objects: cluster-wide "nodes: patch"
	// would let any compromised agent pod taint, label, or cordon every Node in
	// the cluster. A namespaced Lease keeps the blast radius inside this chart's
	// own namespace.
	ReportNamespace = "local-rwx-server"
)

type Result struct {
	MountHelper string
	NFSv4       bool
	FreeBytes   uint64
}

var (
	PreflightOK = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "local_rwx_agent_nfs_preflight_ok", Help: "Whether mount.nfs and NFSv4 support are present on a node."}, []string{"node"})
	FreeBytes   = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "local_rwx_agent_free_bytes", Help: "Free bytes under the local-rwx host storage root."}, []string{"node"})
	statfs      = syscall.Statfs
)

func init() { prometheus.MustRegister(PreflightOK, FreeBytes) }

func Preflight(hostRoot string) (Result, error) {
	return PreflightPath(hostRoot, DefaultStoragePath)
}

func PreflightPath(hostRoot, storagePath string) (Result, error) {
	if !filepath.IsAbs(storagePath) || filepath.Clean(storagePath) != storagePath {
		return Result{}, fmt.Errorf("agent storage path must be a clean absolute path: %q", storagePath)
	}
	var helper string
	for _, candidate := range []string{"sbin/mount.nfs", "usr/sbin/mount.nfs", "bin/mount.nfs", "usr/bin/mount.nfs"} {
		path := filepath.Join(hostRoot, candidate)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			helper = path
			break
		}
	}
	if helper == "" {
		return Result{}, fmt.Errorf("mount.nfs is missing; install nfs-common (Debian/Ubuntu) or nfs-utils (RHEL/Fedora) on this node")
	}
	nfsv4, err := hostSupportsNFSv4(hostRoot)
	if err != nil {
		return Result{}, err
	}
	if !nfsv4 {
		return Result{MountHelper: helper}, fmt.Errorf("this node has no NFSv4 client: nfs4 is not registered in /proc/filesystems and no nfsv4 module is installed for the running kernel; install the kernel's NFS client modules, or run modprobe nfsv4, before using local-rwx NFS classes")
	}
	var stat syscall.Statfs_t
	hostStoragePath := filepath.Join(hostRoot, strings.TrimPrefix(storagePath, string(filepath.Separator)))
	if err := statfs(hostStoragePath, &stat); err != nil {
		return Result{MountHelper: helper, NFSv4: true}, fmt.Errorf("cannot inspect free space for host storage path %s: %w", storagePath, err)
	}
	free := stat.Bavail * uint64(stat.Bsize)
	return Result{MountHelper: helper, NFSv4: true, FreeBytes: free}, nil
}

// hostSupportsNFSv4 answers "can this node mount NFSv4", which is not the same
// question as "is nfs4 registered right now". A stock Debian or Ubuntu node with
// nfs-common installed lists no nfs4 in /proc/filesystems until something loads
// the module, and the kernel autoloads it on the first real mount -- so treating
// the absent registration as unsupported refuses every volume on a node that
// works perfectly, which is the worst possible first run for a zero-config
// installer. Both signals are read through the agent's existing read-only host
// mounts; the agent never loads a module and holds no capability to.
func hostSupportsNFSv4(hostRoot string) (bool, error) {
	filesystems, err := os.ReadFile(filepath.Join(hostRoot, "proc/filesystems"))
	if err != nil {
		return false, fmt.Errorf("cannot inspect host NFS support: %w", err)
	}
	for _, field := range strings.Fields(string(filesystems)) {
		if field == "nfs4" {
			return true, nil
		}
	}
	release, err := os.ReadFile(filepath.Join(hostRoot, "proc/sys/kernel/osrelease"))
	if err != nil {
		return false, fmt.Errorf("cannot read the running kernel release to look for an NFSv4 module: %w", err)
	}
	kernel := strings.TrimSpace(string(release))
	if kernel == "" || strings.ContainsRune(kernel, filepath.Separator) {
		return false, fmt.Errorf("host reports an unusable kernel release %q", kernel)
	}
	// /lib is a symlink to /usr/lib on every distribution in the support matrix,
	// and only /usr is mounted into the agent.
	moduleDir := filepath.Join(hostRoot, "usr/lib/modules", kernel, "kernel/fs/nfs")
	matches, err := filepath.Glob(filepath.Join(moduleDir, "nfsv4.ko*"))
	if err != nil {
		return false, fmt.Errorf("cannot search for an NFSv4 kernel module: %w", err)
	}
	return len(matches) > 0, nil
}

func Run(ctx context.Context, client kubernetes.Interface, recorder record.EventRecorder, nodeName, hostRoot, listen string) error {
	return RunForPath(ctx, client, recorder, nodeName, hostRoot, DefaultStoragePath, listen)
}

func RunForPath(ctx context.Context, client kubernetes.Interface, recorder record.EventRecorder, nodeName, hostRoot, storagePath, listen string) error {
	return RunForPathInNamespace(ctx, client, recorder, nodeName, hostRoot, storagePath, listen, ReportNamespace)
}

func RunForPathInNamespace(ctx context.Context, client kubernetes.Interface, recorder record.EventRecorder, nodeName, hostRoot, storagePath, listen, namespace string) error {
	if nodeName == "" {
		return fmt.Errorf("NODE_NAME is required")
	}
	server := &http.Server{Addr: listen, Handler: promhttp.Handler()}
	go func() { _ = server.ListenAndServe() }()
	defer func() { _ = server.Shutdown(context.Background()) }()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		observedAt := time.Now().UTC()
		result, err := PreflightPath(hostRoot, storagePath)
		node, getErr := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("get node %s: %w", nodeName, getErr)
		}
		if err != nil {
			PreflightOK.WithLabelValues(nodeName).Set(0)
			FreeBytes.WithLabelValues(nodeName).Set(0)
			recorder.Eventf(node, corev1.EventTypeWarning, "NFSClientUnavailable", "%s", err.Error())
			if patchErr := reportFreeBytes(ctx, client, namespace, nodeName, 0, storagePath, observedAt, err.Error()); patchErr != nil {
				return fmt.Errorf("mark node unavailable after NFS preflight failure: %w", patchErr)
			}
		} else {
			PreflightOK.WithLabelValues(nodeName).Set(1)
			FreeBytes.WithLabelValues(nodeName).Set(float64(result.FreeBytes))
			if patchErr := reportFreeBytes(ctx, client, namespace, nodeName, result.FreeBytes, storagePath, observedAt, ""); patchErr != nil {
				return fmt.Errorf("report node free space: %w", patchErr)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// reportFreeBytes publishes this node's free-space lease. The Lease is named
// after the node and lives in namespace, so the agent needs no write access to
// any cluster-scoped object.
func reportFreeBytes(ctx context.Context, client kubernetes.Interface, namespace, nodeName string, freeBytes uint64, storagePath string, observedAt time.Time, preflightError string) error {
	annotations := map[string]string{
		FreeBytesAnnotation:           fmt.Sprint(freeBytes),
		FreeBytesPathAnnotation:       storagePath,
		FreeBytesObservedAtAnnotation: observedAt.Format(time.RFC3339Nano),
	}
	// A merge patch removes a key by setting it to null, so a node that recovers
	// clears its own stale reason in the same write that publishes real bytes.
	patchAnnotations := map[string]any{}
	for key, value := range annotations {
		patchAnnotations[key] = value
	}
	if preflightError == "" {
		patchAnnotations[PreflightErrorAnnotation] = nil
	} else {
		annotations[PreflightErrorAnnotation] = preflightError
		patchAnnotations[PreflightErrorAnnotation] = preflightError
	}
	renew := metav1.NewMicroTime(observedAt)
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": patchAnnotations},
		"spec":     map[string]any{"holderIdentity": nodeName, "renewTime": renew},
	})
	if err != nil {
		return fmt.Errorf("encode free-space lease patch: %w", err)
	}
	leases := client.CoordinationV1().Leases(namespace)
	transient := func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }
	return retry.OnError(retry.DefaultRetry, transient, func() error {
		_, err := leases.Patch(ctx, nodeName, types.MergePatchType, payload, metav1.PatchOptions{})
		if !apierrors.IsNotFound(err) {
			return err
		}
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Namespace: namespace, Annotations: annotations, Labels: map[string]string{"app.kubernetes.io/name": "local-rwx-agent"}},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: &nodeName, RenewTime: &renew},
		}
		// A concurrent creator returns AlreadyExists, which transient() retries as a patch.
		_, err = leases.Create(ctx, lease, metav1.CreateOptions{})
		return err
	})
}
