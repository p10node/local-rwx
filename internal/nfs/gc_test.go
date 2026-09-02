package nfs

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestGarbageCollectSharedWaitsWhileManagedSharedPVRemains(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	client := fake.NewSimpleClientset(
		sharedServiceForGC("worker-a", now.Add(-time.Hour)),
		sharedDeploymentForGC("worker-a"),
		sharedPDBForGC("worker-a"),
		managedPVForGC("pv-a", "worker-a", "shared"),
	)
	ensurer := NewEnsurer(client, ServerNamespace, "server:test")

	if err := ensurer.GarbageCollectShared(context.Background(), time.Second, now); err != nil {
		t.Fatal(err)
	}
	svc, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("active shared Service was removed: %v", err)
	}
	if svc.Annotations[AnnotationIdleSince] != "" {
		t.Fatalf("active shared Service kept stale idle marker %q", svc.Annotations[AnnotationIdleSince])
	}
}

func TestGarbageCollectSharedRemovesEndpointOnlyAfterLastManagedPVAndGrace(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	client := fake.NewSimpleClientset(
		sharedServiceForGC("worker-a", time.Time{}),
		sharedDeploymentForGC("worker-a"),
		sharedPDBForGC("worker-a"),
	)
	ensurer := NewEnsurer(client, ServerNamespace, "server:test")

	if err := ensurer.GarbageCollectShared(context.Background(), 2*time.Second, now); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{}); err != nil {
		t.Fatalf("Service removed before grace: %v", err)
	}
	if err := ensurer.GarbageCollectShared(context.Background(), 2*time.Second, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.AppsV1().Deployments(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{}); err != nil {
		t.Fatalf("Deployment removed before full grace: %v", err)
	}
	if err := ensurer.GarbageCollectShared(context.Background(), 2*time.Second, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	assertSharedEndpointGone(t, client, ServerName("worker-a"))
}

func TestGarbageCollectSharedProtectsProvisioningLeaseUntilPVAppears(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	svc := sharedServiceForGC("worker-a", now.Add(-time.Hour))
	svc.Annotations["local-rwx.p10node.io/provisioning-since"] = now.Format(time.RFC3339Nano)
	client := fake.NewSimpleClientset(svc, sharedDeploymentForGC("worker-a"), sharedPDBForGC("worker-a"))
	ensurer := NewEnsurer(client, ServerNamespace, "server:test")

	if err := ensurer.GarbageCollectShared(context.Background(), 10*time.Minute, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{}); err != nil {
		t.Fatalf("fresh provisioning lease did not protect shared endpoint: %v", err)
	}
	if _, err := client.CoreV1().PersistentVolumes().Create(context.Background(), managedPVForGC("pv-a", "worker-a", "shared"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ensurer.GarbageCollectShared(context.Background(), 10*time.Minute, now.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	updated, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("persisted PV did not protect shared endpoint: %v", err)
	}
	if updated.Annotations["local-rwx.p10node.io/provisioning-since"] != "" || updated.Annotations[AnnotationIdleSince] != "" {
		t.Fatalf("active endpoint retained lifecycle markers: %#v", updated.Annotations)
	}
}

func TestGarbageCollectSharedExpiresAbandonedProvisioningLease(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	svc := sharedServiceForGC("worker-a", time.Time{})
	svc.Annotations[AnnotationProvisioningSince] = now.Format(time.RFC3339Nano)
	client := fake.NewSimpleClientset(svc, sharedDeploymentForGC("worker-a"), sharedPDBForGC("worker-a"))
	ensurer := NewEnsurer(client, ServerNamespace, "server:test")
	grace := 10 * time.Minute

	if err := ensurer.GarbageCollectShared(context.Background(), grace, now.Add(grace+time.Second)); err != nil {
		t.Fatal(err)
	}
	updated, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("endpoint deleted without a post-lease idle grace: %v", err)
	}
	if updated.Annotations[AnnotationProvisioningSince] != "" || updated.Annotations[AnnotationIdleSince] == "" {
		t.Fatalf("expired lease did not transition to idle: %#v", updated.Annotations)
	}
	if err := ensurer.GarbageCollectShared(context.Background(), grace, now.Add(2*grace+2*time.Second)); err != nil {
		t.Fatal(err)
	}
	assertSharedEndpointGone(t, client, ServerName("worker-a"))
}

func TestGarbageCollectSharedRechecksPVsImmediatelyBeforeDeletion(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	client := fake.NewSimpleClientset(sharedServiceForGC("worker-a", now.Add(-time.Hour)), sharedDeploymentForGC("worker-a"), sharedPDBForGC("worker-a"))
	listCalls := 0
	client.PrependReactor("list", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		listCalls++
		if listCalls == 2 {
			return true, &corev1.PersistentVolumeList{Items: []corev1.PersistentVolume{*managedPVForGC("pv-racing", "worker-a", "shared")}}, nil
		}
		return false, nil, nil
	})
	if err := NewEnsurer(client, ServerNamespace, "server:test").GarbageCollectShared(context.Background(), time.Second, now); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{}); err != nil {
		t.Fatalf("fresh PV from final recheck did not protect endpoint: %v", err)
	}
}

func TestGarbageCollectSharedSkipsDeletionWhenProvisioningLeaseWinsCAS(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	name := ServerName("worker-a")
	client := fake.NewSimpleClientset(sharedServiceForGC("worker-a", now.Add(-time.Hour)), sharedDeploymentForGC("worker-a"), sharedPDBForGC("worker-a"))
	client.PrependReactor("update", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "services"}, name, errors.New("provisioning lease renewed"))
	})
	if err := NewEnsurer(client, ServerNamespace, "server:test").GarbageCollectShared(context.Background(), time.Second, now); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
		t.Fatalf("Service was deleted after provisioning won CAS: %v", err)
	}
	if _, err := client.AppsV1().Deployments(ServerNamespace).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
		t.Fatalf("Deployment was deleted after provisioning won CAS: %v", err)
	}
}

func sharedServiceForGC(node string, idleSince time.Time) *corev1.Service {
	annotations := map[string]string{AnnotationNode: node, AnnotationPath: "/var/lib/local-rwx", AnnotationSquash: "true"}
	if !idleSince.IsZero() {
		annotations[AnnotationIdleSince] = idleSince.Format(time.RFC3339Nano)
	}
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: ServerName(node), Namespace: ServerNamespace, Labels: serverLabels(ServerName(node)), Annotations: annotations, Finalizers: []string{ResourceFinalizer}}}
}

func managedPVForGC(name, node, mode string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
		"local-rwx.p10node.io/provisioner": "local-rwx.p10node.io/provisioner",
		"local-rwx.p10node.io/node":        node,
		"local-rwx.p10node.io/mode":        mode,
	}}}
}

func sharedDeploymentForGC(node string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: ServerName(node), Namespace: ServerNamespace, Finalizers: []string{ResourceFinalizer}}}
}

func sharedPDBForGC(node string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: ServerName(node), Namespace: ServerNamespace}}
}

func assertSharedEndpointGone(t *testing.T, client *fake.Clientset, name string) {
	t.Helper()
	if _, err := client.CoreV1().Services(ServerNamespace).Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("Service remains after grace")
	}
	if _, err := client.AppsV1().Deployments(ServerNamespace).Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("Deployment remains after grace")
	}
	if _, err := client.PolicyV1().PodDisruptionBudgets(ServerNamespace).Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("PDB remains after grace")
	}
}
