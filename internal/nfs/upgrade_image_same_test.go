package nfs

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcileServerImagesMigratesV010ShapeWhenImageAlreadyMatches(t *testing.T) {
	client, _, _ := establishedEndpointWithImage(t, "server:same")
	name := ServerName("worker-a")
	deployments := client.AppsV1().Deployments("local-rwx-server")
	dep, err := deployments.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[0].ReadinessProbe = nil
	dep.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	if _, err := deployments.Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewEnsurer(client, "local-rwx-server", "server:same").ReconcileServerImages(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	dep, err = deployments.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "server:same" {
		t.Fatalf("image=%q, want server:same", got)
	}
	if err := validateDeployment(dep, "worker-a", "/data", true); err != nil {
		t.Fatalf("migrated deployment is not current-safe: %v", err)
	}
}
