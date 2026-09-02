package provisioner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ext "sigs.k8s.io/sig-storage-lib-external-provisioner/v10/controller"

	localagent "github.com/p10node/local-rwx/internal/agent"
	localmetrics "github.com/p10node/local-rwx/internal/metrics"
)

type fakeServer struct {
	ip               string
	calls            int
	validations      int
	validateErr      error
	recoveries       int
	recoveredIP      string
	dedicatedCreates int
	dedicatedDeletes int
	deleteErr        error
	deleteCanceled   bool
}

func (f *fakeServer) Ensure(context.Context, string, string, bool) (string, error) {
	f.calls++
	return f.ip, nil
}

func (f *fakeServer) Validate(context.Context, string, string, bool, string) error {
	f.validations++
	return f.validateErr
}

func (f *fakeServer) Recover(_ context.Context, _, _ string, _ bool, clusterIP string) (string, error) {
	f.recoveries++
	f.recoveredIP = clusterIP
	return clusterIP, nil
}

func (f *fakeServer) EnsureDedicated(context.Context, string, string, bool, string) (string, uint16, error) {
	f.dedicatedCreates++
	return f.ip, 1234, nil
}

func (f *fakeServer) DeleteDedicated(ctx context.Context, _ string) error {
	f.dedicatedDeletes++
	f.deleteCanceled = ctx.Err() != nil
	return f.deleteErr
}

type fakeDirectories struct {
	ensure, remove int
	mode           string
	ensureErr      error
}

func (f *fakeDirectories) Ensure(context.Context, string, string, string, string) error {
	f.ensure++
	return nil
}
func (f *fakeDirectories) Delete(context.Context, string, string, string, string, string, bool) error {
	f.remove++
	return nil
}

func (f *fakeDirectories) EnsureMode(_ context.Context, _, _, _, _ string, mode string, _ uint32, _, _ int64) error {
	f.ensure++
	f.mode = mode
	return f.ensureErr
}

func (f *fakeDirectories) DeleteMode(_ context.Context, _, _, _, _ string, mode, _ string, _ bool) error {
	f.remove++
	f.mode = mode
	return nil
}

func TestInitializeMetricsRestoresManagedVolumesAfterRestart(t *testing.T) {
	localmetrics.ResetForTest()
	t.Cleanup(localmetrics.ResetForTest)
	client := fake.NewSimpleClientset(
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "managed", Annotations: map[string]string{AnnotationProvisioner: ProvisionerName}}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
	)
	p := New(client, &fakeServer{}, &fakeDirectories{}, record.NewFakeRecorder(10))
	if err := p.InitializeMetrics(context.Background()); err != nil {
		t.Fatalf("InitializeMetrics: %v", err)
	}
	if got := testutil.ToFloat64(localmetrics.Volumes.WithLabelValues("available")); got != 1 {
		t.Fatalf("available volumes after restart = %v, want 1", got)
	}
}

func TestProvisionCreatesImmutableNFSCoordinatesFromServiceClusterIP(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"))
	server := &fakeServer{ip: "10.96.1.44"}
	dirs := &fakeDirectories{}
	p := New(client, server, dirs, record.NewFakeRecorder(20))
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "team", UID: types.UID("uid-1")}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: apiresource.MustParse("1Gi")}}}}
	pv, state, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-uid-1", PVC: pvc, StorageClass: &storagev1.StorageClass{Parameters: map[string]string{}}})
	if err != nil || state != ext.ProvisioningFinished {
		t.Fatalf("Provision() = %#v, %s, %v", pv, state, err)
	}
	if pv.Spec.NFS == nil || pv.Spec.NFS.Server != server.ip || pv.Spec.NFS.Path != "/export/pvc-uid-1" {
		t.Fatalf("NFS source = %#v", pv.Spec.NFS)
	}
	if pv.Annotations[AnnotationServiceIP] != server.ip || pv.Annotations[AnnotationNode] != "worker-a" {
		t.Fatalf("bookkeeping annotations = %#v", pv.Annotations)
	}
	if pv.Annotations[AnnotationRootSquash] != "true" {
		t.Fatalf("recovery rootSquash annotation = %q", pv.Annotations[AnnotationRootSquash])
	}
	if dirs.ensure != 1 || server.calls != 1 {
		t.Fatalf("calls: dirs=%d server=%d", dirs.ensure, server.calls)
	}
	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Fatalf("reclaim policy = %s", pv.Spec.PersistentVolumeReclaimPolicy)
	}
}

func TestProvisionUsesExplicitSafeNFS41MountOptions(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"))
	p := New(client, &fakeServer{ip: "10.96.1.44"}, &fakeDirectories{}, record.NewFakeRecorder(20))
	pv, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-u", PVC: pvcForProvision("claim", "u"), StorageClass: &storagev1.StorageClass{}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"nfsvers=4.1", "hard", "noatime", "nodiratime"}
	if strings.Join(pv.Spec.MountOptions, ",") != strings.Join(want, ",") {
		t.Fatalf("mount options=%v", pv.Spec.MountOptions)
	}
}

func TestProvisionCopiesStorageClassMountOptions(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"))
	p := New(client, &fakeServer{ip: "10.96.1.44"}, &fakeDirectories{}, record.NewFakeRecorder(20))
	want := []string{"nfsvers=4.1", "hard", "noatime", "actimeo=60", "nconnect=4"}
	pv, _, err := p.Provision(context.Background(), ext.ProvisionOptions{
		PVName:       "pvc-u",
		PVC:          pvcForProvision("claim", "u"),
		StorageClass: &storagev1.StorageClass{MountOptions: want},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(pv.Spec.MountOptions, ",") != strings.Join(want, ",") {
		t.Fatalf("mount options=%v, want %v", pv.Spec.MountOptions, want)
	}
}

func TestProvisionRejectsSoftMountWithActionableEvent(t *testing.T) {
	for _, option := range []string{"soft", " SOFT ", "softerr", "SoFtErR"} {
		t.Run(strings.TrimSpace(option), func(t *testing.T) {
			recorder := record.NewFakeRecorder(20)
			server := &fakeServer{ip: "10.96.1.44"}
			p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, &fakeDirectories{}, recorder)
			_, _, err := p.Provision(context.Background(), ext.ProvisionOptions{
				PVName:       "pvc-u",
				PVC:          pvcForProvision("claim", "u"),
				StorageClass: &storagev1.StorageClass{MountOptions: []string{"nfsvers=4.1", option}},
			})
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(strings.TrimSpace(option))) || !strings.Contains(err.Error(), "hard") {
				t.Fatalf("Provision() error=%v, want %q rejection with hard-mount fix", err, option)
			}
			if server.calls != 0 {
				t.Fatalf("unsafe mount options reached server creation: calls=%d", server.calls)
			}
			select {
			case event := <-recorder.Events:
				if !strings.Contains(event, "Warning UnsafeMountOptions") || !strings.Contains(event, "hard") {
					t.Fatalf("event=%q", event)
				}
			default:
				t.Fatal("expected actionable UnsafeMountOptions Warning Event")
			}
		})
	}
}

func TestProvisionRejectsMountOptionsOutsideNFS41HardTCPContract(t *testing.T) {
	tests := []struct {
		name    string
		options []string
		want    string
	}{
		{name: "NFSv3", options: []string{"nfsvers=3", "hard"}, want: "4.1"},
		{name: "wrong minor", options: []string{"vers=4.2", "hard"}, want: "4.1"},
		{name: "conflicting versions", options: []string{"nfsvers=4.1", "vers=3", "hard"}, want: "4.1"},
		{name: "missing version", options: []string{"hard", "noatime"}, want: "4.1"},
		{name: "missing hard", options: []string{"nfsvers=4.1", "noatime"}, want: "hard"},
		{name: "UDP", options: []string{"nfsvers=4.1", "hard", "proto=udp"}, want: "TCP"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(20)
			server := &fakeServer{ip: "10.96.1.44"}
			p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, &fakeDirectories{}, recorder)
			_, _, err := p.Provision(context.Background(), ext.ProvisionOptions{
				PVName:       "pvc-u",
				PVC:          pvcForProvision("claim", "u"),
				StorageClass: &storagev1.StorageClass{MountOptions: tt.options},
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Provision() error=%v, want rejection mentioning %q", err, tt.want)
			}
			if server.calls != 0 {
				t.Fatalf("invalid mount options reached server creation: calls=%d", server.calls)
			}
			select {
			case event := <-recorder.Events:
				if !strings.Contains(event, "Warning UnsafeMountOptions") || !strings.Contains(event, tt.want) {
					t.Fatalf("event=%q, want actionable rejection mentioning %q", event, tt.want)
				}
			default:
				t.Fatal("expected actionable UnsafeMountOptions Warning Event")
			}
		})
	}
}

func TestProvisionDedicatedUsesPVNameIdentityAndPerVolumeEndpoint(t *testing.T) {
	server := &fakeServer{ip: "10.96.2.50"}
	dirs := &fakeDirectories{}
	p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, dirs, record.NewFakeRecorder(20))
	p.EnableDedicated()
	pv, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-pvc-uid", PVC: pvcForProvision("dedicated", "pvc-uid"), StorageClass: &storagev1.StorageClass{Parameters: map[string]string{"mode": "dedicated"}}})
	if err != nil {
		t.Fatal(err)
	}
	if server.dedicatedCreates != 1 || dirs.mode != "dedicated" {
		t.Fatalf("dedicated calls: server=%d directory-mode=%q", server.dedicatedCreates, dirs.mode)
	}
	if pv.Spec.NFS == nil || pv.Spec.NFS.Server != server.ip || pv.Spec.NFS.Path != "/export" || pv.Annotations[AnnotationFSID] != "1234" || pv.Annotations[AnnotationMode] != "dedicated" {
		t.Fatalf("dedicated PV=%#v", pv)
	}
	if err := p.Delete(context.Background(), pv); err != nil {
		t.Fatal(err)
	}
	if server.dedicatedDeletes != 1 {
		t.Fatalf("dedicated deletes=%d", server.dedicatedDeletes)
	}
}

func TestProvisionDedicatedRollsBackEndpointAfterDirectoryFailureWithUncanceledContext(t *testing.T) {
	server := &fakeServer{ip: "10.96.2.50"}
	dirs := &fakeDirectories{ensureErr: errors.New("directory failed")}
	p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, dirs, record.NewFakeRecorder(20))
	p.EnableDedicated()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := p.Provision(ctx, ext.ProvisionOptions{PVName: "pvc-rollback", PVC: pvcForProvision("dedicated", "rollback"), StorageClass: &storagev1.StorageClass{Parameters: map[string]string{"mode": "dedicated"}}})
	if err == nil || !strings.Contains(err.Error(), "directory failed") {
		t.Fatalf("Provision() error=%v, want primary directory failure", err)
	}
	if server.dedicatedDeletes != 1 {
		t.Fatalf("dedicated deletes=%d, want exactly one", server.dedicatedDeletes)
	}
	if server.deleteCanceled {
		t.Fatal("dedicated cleanup inherited canceled provisioning context")
	}
}

func TestProvisionDedicatedRetainsPrimaryAndRollbackErrors(t *testing.T) {
	server := &fakeServer{ip: "10.96.2.50", deleteErr: errors.New("cleanup failed")}
	dirs := &fakeDirectories{ensureErr: errors.New("directory failed")}
	p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, dirs, record.NewFakeRecorder(20))
	p.EnableDedicated()
	_, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-rollback-errors", PVC: pvcForProvision("dedicated", "rollback-errors"), StorageClass: &storagev1.StorageClass{Parameters: map[string]string{"mode": "dedicated"}}})
	if err == nil || !strings.Contains(err.Error(), "directory failed") || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("Provision() error=%v, want joined primary and cleanup failures", err)
	}
}

func TestProvisionHostpathCreatesLocalRWOWithoutNFS(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"))
	p := New(client, &fakeServer{ip: "10.96.1.44"}, &fakeDirectories{}, record.NewFakeRecorder(20))
	pvc := pvcForProvision("db", "db-uid")
	pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	pvc.Annotations = map[string]string{"volume.kubernetes.io/selected-node": "worker-a"}
	pv, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-db", PVC: pvc, StorageClass: &storagev1.StorageClass{Parameters: map[string]string{"mode": "hostpath"}}})
	if err != nil {
		t.Fatal(err)
	}
	if pv.Spec.NFS != nil || pv.Spec.HostPath == nil {
		t.Fatalf("source=%#v", pv.Spec.PersistentVolumeSource)
	}
	if pv.Spec.HostPath.Path != "/var/lib/local-rwx/hostpath/pvc-db-uid" {
		t.Fatalf("path=%q", pv.Spec.HostPath.Path)
	}
	if pv.Spec.NodeAffinity == nil || len(pv.Spec.AccessModes) != 1 || pv.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Fatalf("local PV shape=%#v", pv.Spec)
	}
}

func TestKnownDatabaseOnNFSWarnsButStillProvisions(t *testing.T) {
	recorder := record.NewFakeRecorder(20)
	p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), &fakeServer{ip: "10.96.1.44"}, &fakeDirectories{}, recorder)
	pvc := pvcForProvision("mongo", "u")
	pvc.Labels = map[string]string{"app.kubernetes.io/name": "mongodb"}
	if _, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-u", PVC: pvc, StorageClass: &storagev1.StorageClass{}}); err != nil {
		t.Fatal(err)
	}
	event := <-recorder.Events
	if !strings.Contains(event, "Warning DatabaseOnNFS") || !strings.Contains(event, "local-rwx-hostpath") {
		t.Fatalf("event=%q", event)
	}
}

func TestProvisionFailsAndEmitsEventWhenVolumeCountsCannotBeListed(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"))
	client.PrependReactor("list", "persistentvolumes", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	recorder := record.NewFakeRecorder(20)
	p := New(client, &fakeServer{ip: "10.96.1.44"}, &fakeDirectories{}, recorder)
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "team", UID: types.UID("uid-1")}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: apiresource.MustParse("1Gi")}}}}

	_, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-uid-1", PVC: pvc, StorageClass: &storagev1.StorageClass{}})
	if err == nil || !strings.Contains(err.Error(), "list existing volumes") {
		t.Fatalf("Provision() error = %v", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Warning VolumeDiscoveryFailed") || !strings.Contains(event, "retry") {
			t.Fatalf("event = %q", event)
		}
	default:
		t.Fatal("expected actionable PVC Warning Event")
	}
}

func TestProvisionValidatesRecordedEndpointWithoutReconcilingServer(t *testing.T) {
	existing := existingPVForProvision("worker-a", "10.96.9.9")
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"), existing)
	server := &fakeServer{ip: "10.96.1.44"}
	p := New(client, server, &fakeDirectories{}, record.NewFakeRecorder(20))
	pvc := pvcForProvision("next", "uid-next")

	pv, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-uid-next", PVC: pvc, StorageClass: &storagev1.StorageClass{}})
	if err != nil {
		t.Fatal(err)
	}
	if server.calls != 0 || server.validations != 1 {
		t.Fatalf("server calls=%d validations=%d, want validation only", server.calls, server.validations)
	}
	if pv.Spec.NFS.Server != "10.96.9.9" {
		t.Fatalf("PV server=%q, want recorded immutable ClusterIP", pv.Spec.NFS.Server)
	}
}

func TestProvisionRefusesMissingRecordedEndpointWithActionableEvent(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a"), existingPVForProvision("worker-a", "10.96.9.9"))
	recorder := record.NewFakeRecorder(20)
	server := &fakeServer{validateErr: errors.New("Service is missing; run the controller once with --recover")}
	p := New(client, server, &fakeDirectories{}, recorder)

	_, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-uid-next", PVC: pvcForProvision("next", "uid-next"), StorageClass: &storagev1.StorageClass{}})
	if err == nil || !strings.Contains(err.Error(), "--recover") {
		t.Fatalf("Provision() error=%v", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Warning ServerUnavailable") || !strings.Contains(event, "--recover") {
			t.Fatalf("event=%q", event)
		}
	default:
		t.Fatal("expected actionable PVC Warning Event")
	}
}

func TestDeleteUsesPersistedBookkeepingAndArchivePolicy(t *testing.T) {
	client := fake.NewSimpleClientset()
	dirs := &fakeDirectories{}
	p := New(client, &fakeServer{}, dirs, record.NewFakeRecorder(20))
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", Annotations: map[string]string{AnnotationNode: "worker", AnnotationRootPath: "/data", AnnotationPVCUID: "uid", AnnotationClaimNamespace: "ns", AnnotationClaimName: "claim", AnnotationArchive: "true", AnnotationProvisioner: ProvisionerName}}}
	if err := p.Delete(context.Background(), pv); err != nil {
		t.Fatal(err)
	}
	if dirs.remove != 1 {
		t.Fatalf("delete calls = %d", dirs.remove)
	}
}

func TestRecoverServersUsesPVBookkeepingToPinClusterIP(t *testing.T) {
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", Annotations: map[string]string{
		AnnotationProvisioner: ProvisionerName,
		AnnotationNode:        "worker-a",
		AnnotationRootPath:    "/var/lib/local-rwx",
		AnnotationRootSquash:  "true",
		AnnotationServiceIP:   "10.96.9.9",
	}}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "10.96.9.9", Path: "/export/pvc-uid"}}}}
	client := fake.NewSimpleClientset(pv)
	server := &fakeServer{}

	if err := RecoverServers(context.Background(), client, server); err != nil {
		t.Fatal(err)
	}
	if server.recoveries != 1 || server.recoveredIP != "10.96.9.9" {
		t.Fatalf("recoveries=%d clusterIP=%q", server.recoveries, server.recoveredIP)
	}
}

func TestRecoverServersSkipsHostpathAndDedicatedVolumes(t *testing.T) {
	volumes := []runtime.Object{
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "hostpath", Annotations: map[string]string{AnnotationProvisioner: ProvisionerName, AnnotationMode: "hostpath"}}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "dedicated", Annotations: map[string]string{AnnotationProvisioner: ProvisionerName, AnnotationMode: "dedicated"}}},
	}
	server := &fakeServer{}
	if err := RecoverServers(context.Background(), fake.NewSimpleClientset(volumes...), server); err != nil {
		t.Fatalf("non-shared volumes blocked shared recovery: %v", err)
	}
	if server.recoveries != 0 {
		t.Fatalf("recoveries=%d, want none for hostpath/dedicated volumes", server.recoveries)
	}
}

// readyNodeForProvision deliberately carries no free-space annotations: telemetry
// now travels on a namespaced Lease, and the Node object must not be consulted.
func readyNodeForProvision(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
}

func freeSpaceLeaseFor(name string) *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: localagent.ReportNamespace, Annotations: map[string]string{
		"local-rwx.p10node.io/free-bytes":             "10737418240",
		"local-rwx.p10node.io/free-bytes-observed-at": time.Now().UTC().Format(time.RFC3339Nano),
		"local-rwx.p10node.io/free-bytes-path":        "/var/lib/local-rwx",
	}}}
}

func pvcForProvision(name string, uid types.UID) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", UID: uid}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}}}
}

func existingPVForProvision(node, clusterIP string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "existing", Annotations: map[string]string{
		AnnotationProvisioner: ProvisionerName,
		AnnotationNode:        node,
		AnnotationRootPath:    "/var/lib/local-rwx",
		AnnotationRootSquash:  "true",
		AnnotationServiceIP:   clusterIP,
	}}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: clusterIP, Path: "/export/pvc-existing"}}}}
}

func TestProvisionRejectsDedicatedWhenNotEnabled(t *testing.T) {
	recorder := record.NewFakeRecorder(20)
	server := &fakeServer{ip: "10.96.2.50"}
	p := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, &fakeDirectories{}, recorder)
	_, _, err := p.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-pvc-uid", PVC: pvcForProvision("dedicated", "pvc-uid"), StorageClass: &storagev1.StorageClass{Parameters: map[string]string{"mode": "dedicated"}}})
	if err == nil {
		t.Fatal("dedicated mode must be rejected unless the controller opts in")
	}
	if server.dedicatedCreates != 0 {
		t.Fatalf("no dedicated endpoint may be created when the mode is disabled: creates=%d", server.dedicatedCreates)
	}
	if !strings.Contains(err.Error(), "--enable-dedicated") || !strings.Contains(err.Error(), "mode: shared") {
		t.Fatalf("error=%q, want an actionable rejection naming both the shared alternative and the opt-in flag", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Warning ModeNotEnabled") {
			t.Fatalf("event=%q, want a ModeNotEnabled Warning", event)
		}
	default:
		t.Fatal("expected an actionable ModeNotEnabled Warning Event")
	}
}

func TestDeleteDedicatedVolumeSucceedsWhenModeIsDisabled(t *testing.T) {
	server := &fakeServer{ip: "10.96.2.50"}
	dirs := &fakeDirectories{}
	enabled := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, dirs, record.NewFakeRecorder(20))
	enabled.EnableDedicated()
	pv, _, err := enabled.Provision(context.Background(), ext.ProvisionOptions{PVName: "pvc-pvc-uid", PVC: pvcForProvision("dedicated", "pvc-uid"), StorageClass: &storagev1.StorageClass{Parameters: map[string]string{"mode": "dedicated"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Disabling the mode must never strand a volume that was provisioned while it was on.
	disabled := New(fake.NewSimpleClientset(readyNodeForProvision("worker-a"), freeSpaceLeaseFor("worker-a")), server, dirs, record.NewFakeRecorder(20))
	if err := disabled.Delete(context.Background(), pv); err != nil {
		t.Fatalf("deleting an existing dedicated PV must work with the mode disabled: %v", err)
	}
	if server.dedicatedDeletes != 1 {
		t.Fatalf("dedicated endpoint cleanup calls=%d, want 1", server.dedicatedDeletes)
	}
}

func TestRecordedEndpointIPsKeysSharedByNodeAndDedicatedByPV(t *testing.T) {
	dedicated := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-ded", Annotations: map[string]string{
		AnnotationProvisioner: ProvisionerName,
		AnnotationMode:        "dedicated",
		AnnotationNode:        "worker-b",
		AnnotationServiceIP:   "10.96.2.50",
	}}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "10.96.2.50", Path: "/export"}}}}
	hostpath := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-hp", Annotations: map[string]string{
		AnnotationProvisioner: ProvisionerName,
		AnnotationMode:        "hostpath",
		AnnotationNode:        "worker-c",
	}}}
	foreign := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "someone-else"}}
	client := fake.NewSimpleClientset(existingPVForProvision("worker-a", "10.96.1.44"), dedicated, hostpath, foreign)

	recorded, err := RecordedEndpointIPs(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"shared/worker-a": "10.96.1.44", "dedicated/pvc-ded": "10.96.2.50"}
	if len(recorded) != len(want) {
		t.Fatalf("recorded=%v, want %v", recorded, want)
	}
	for key, ip := range want {
		if recorded[key] != ip {
			t.Fatalf("recorded[%q]=%q, want %q", key, recorded[key], ip)
		}
	}
}

func TestRecordedEndpointIPsFailsClosedOnInconsistentBookkeeping(t *testing.T) {
	drifted := existingPVForProvision("worker-a", "10.96.1.44")
	// The recorded annotation and the address the kernel actually mounts disagree;
	// picking either one could strand a live mount, so the upgrade must not choose.
	drifted.Spec.NFS.Server = "10.96.9.9"
	if _, err := RecordedEndpointIPs(context.Background(), fake.NewSimpleClientset(drifted)); err == nil {
		t.Fatal("a PV whose annotation and spec.nfs.server disagree must fail closed")
	}

	first := existingPVForProvision("worker-a", "10.96.1.44")
	second := existingPVForProvision("worker-a", "10.96.5.5")
	second.Name = "second"
	if _, err := RecordedEndpointIPs(context.Background(), fake.NewSimpleClientset(first, second)); err == nil {
		t.Fatal("PVs recording conflicting addresses for one endpoint must fail closed")
	}
}
