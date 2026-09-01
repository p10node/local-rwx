package provisioner

import (
	"context"
	"errors"
	"strings"
	"testing"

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
)

type fakeServer struct {
	ip          string
	calls       int
	recoveries  int
	recoveredIP string
}

func (f *fakeServer) Ensure(context.Context, string, string, bool) (string, error) {
	f.calls++
	return f.ip, nil
}

func (f *fakeServer) Recover(_ context.Context, _, _ string, _ bool, clusterIP string) (string, error) {
	f.recoveries++
	f.recoveredIP = clusterIP
	return clusterIP, nil
}

type fakeDirectories struct {
	ensure, remove int
	archived       bool
}

func (f *fakeDirectories) Ensure(context.Context, string, string, string, string) error {
	f.ensure++
	return nil
}
func (f *fakeDirectories) Delete(context.Context, string, string, string, string, string, bool) error {
	f.remove++
	return nil
}

func TestProvisionCreatesImmutableNFSCoordinatesFromServiceClusterIP(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"))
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

func TestProvisionFailsAndEmitsEventWhenVolumeCountsCannotBeListed(t *testing.T) {
	client := fake.NewSimpleClientset(readyNodeForProvision("worker-a"))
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

func readyNodeForProvision(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
}
