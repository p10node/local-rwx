package nfs

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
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
