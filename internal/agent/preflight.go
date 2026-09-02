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
	corev1 "k8s.io/api/core/v1"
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
	DefaultStoragePath            = "/var/lib/local-rwx"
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
	filesystems, err := os.ReadFile(filepath.Join(hostRoot, "proc/filesystems"))
	if err != nil {
		return Result{}, fmt.Errorf("cannot inspect host NFS support: %w", err)
	}
	nfsv4 := false
	for _, line := range strings.Fields(string(filesystems)) {
		if line == "nfs4" {
			nfsv4 = true
			break
		}
	}
	if !nfsv4 {
		return Result{MountHelper: helper}, fmt.Errorf("the node kernel does not report NFSv4 support; load/enable the nfs client module before using local-rwx NFS classes")
	}
	var stat syscall.Statfs_t
	hostStoragePath := filepath.Join(hostRoot, strings.TrimPrefix(storagePath, string(filepath.Separator)))
	if err := statfs(hostStoragePath, &stat); err != nil {
		return Result{MountHelper: helper, NFSv4: true}, fmt.Errorf("cannot inspect free space for host storage path %s: %w", storagePath, err)
	}
	free := stat.Bavail * uint64(stat.Bsize)
	return Result{MountHelper: helper, NFSv4: true, FreeBytes: free}, nil
}

func Run(ctx context.Context, client kubernetes.Interface, recorder record.EventRecorder, nodeName, hostRoot, listen string) error {
	return RunForPath(ctx, client, recorder, nodeName, hostRoot, DefaultStoragePath, listen)
}

func RunForPath(ctx context.Context, client kubernetes.Interface, recorder record.EventRecorder, nodeName, hostRoot, storagePath, listen string) error {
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
			if patchErr := reportFreeBytes(ctx, client, nodeName, 0, storagePath, observedAt); patchErr != nil {
				return fmt.Errorf("mark node unavailable after NFS preflight failure: %w", patchErr)
			}
		} else {
			PreflightOK.WithLabelValues(nodeName).Set(1)
			FreeBytes.WithLabelValues(nodeName).Set(float64(result.FreeBytes))
			if patchErr := reportFreeBytes(ctx, client, nodeName, result.FreeBytes, storagePath, observedAt); patchErr != nil {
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

func reportFreeBytes(ctx context.Context, client kubernetes.Interface, nodeName string, freeBytes uint64, storagePath string, observedAt time.Time) error {
	annotations := map[string]string{
		FreeBytesAnnotation:           fmt.Sprint(freeBytes),
		FreeBytesPathAnnotation:       storagePath,
		FreeBytesObservedAtAnnotation: observedAt.Format(time.RFC3339Nano),
	}
	payload, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return fmt.Errorf("encode free-space annotation patch: %w", err)
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		_, err := client.CoreV1().Nodes().Patch(ctx, nodeName, types.MergePatchType, payload, metav1.PatchOptions{})
		return err
	})
}
