package nfs

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

const (
	ServerNamespace   = "local-rwx-server"
	ResourceFinalizer = "local-rwx.p10node.io/protect-nfs-endpoint"
	AnnotationNode    = "local-rwx.p10node.io/node"
	AnnotationPath    = "local-rwx.p10node.io/path"
	AnnotationSquash  = "local-rwx.p10node.io/root-squash"
)

type Ensurer struct {
	client    kubernetes.Interface
	namespace string
	image     string
}

func NewEnsurer(client kubernetes.Interface, namespace, image string) *Ensurer {
	return &Ensurer{client: client, namespace: namespace, image: image}
}

var invalidDNS = regexp.MustCompile(`[^a-z0-9-]+`)

func ServerName(nodeName string) string {
	name := strings.Trim(invalidDNS.ReplaceAllString(strings.ToLower(nodeName), "-"), "-")
	if len(name) > 46 {
		name = name[:46]
	}
	return "local-rwx-" + name
}

func (e *Ensurer) Ensure(ctx context.Context, nodeName, hostPath string, rootSquash bool) (string, error) {
	return e.ensure(ctx, nodeName, hostPath, rootSquash, "", false)
}

// Validate checks an existing shared endpoint without mutating any
// load-bearing resource. PVC provisioning uses this after a PV has made the
// endpoint coordinates immutable.
func (e *Ensurer) Validate(ctx context.Context, nodeName, hostPath string, rootSquash bool, clusterIP string) error {
	if net.ParseIP(clusterIP) == nil {
		return fmt.Errorf("recorded Service ClusterIP %q is invalid; repair PV metadata before provisioning", clusterIP)
	}
	name := ServerName(nodeName)
	svc, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("NFS Service %s is missing while existing PVs still reference ClusterIP %s; run the controller once with --recover before provisioning another PVC", name, clusterIP)
	}
	if err != nil {
		return fmt.Errorf("get load-bearing NFS Service %s: %w", name, err)
	}
	if err := validateService(svc, nodeName, hostPath, rootSquash, clusterIP); err != nil {
		return err
	}
	dep, err := e.client.AppsV1().Deployments(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("NFS server Deployment %s is missing; run the controller once with --recover before provisioning another PVC", name)
	}
	if err != nil {
		return fmt.Errorf("get NFS server Deployment %s: %w", name, err)
	}
	if dep.DeletionTimestamp != nil {
		return fmt.Errorf("NFS server Deployment %s is marked for deletion; restore it before provisioning", name)
	}
	if dep.Annotations[AnnotationNode] != nodeName || dep.Annotations[AnnotationPath] != hostPath || dep.Annotations[AnnotationSquash] != fmt.Sprint(rootSquash) {
		return fmt.Errorf("NFS server Deployment %s does not match immutable shared settings; run --recover only after restoring consistent metadata", name)
	}
	if _, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, name, metav1.GetOptions{}); err != nil {
		return fmt.Errorf("get NFS server PodDisruptionBudget %s; run --recover before provisioning: %w", name, err)
	}
	return nil
}

// Recover recreates a missing load-bearing Service with the ClusterIP recorded
// on its PVs. Kubernetes rejects the request if that address has been reused.
func (e *Ensurer) Recover(ctx context.Context, nodeName, hostPath string, rootSquash bool, clusterIP string) (string, error) {
	if net.ParseIP(clusterIP) == nil {
		return "", fmt.Errorf("recorded Service ClusterIP %q is invalid; restore a valid %s PV annotation before recovery", clusterIP, "local-rwx.p10node.io/service-cluster-ip")
	}
	return e.ensure(ctx, nodeName, hostPath, rootSquash, clusterIP, true)
}

func (e *Ensurer) ensure(ctx context.Context, nodeName, hostPath string, rootSquash bool, requestedClusterIP string, reconcileExisting bool) (string, error) {
	name := ServerName(nodeName)
	labels := map[string]string{"app.kubernetes.io/name": "local-rwx-server", "local-rwx.p10node.io/server": name}
	annotations := map[string]string{AnnotationNode: nodeName, AnnotationPath: hostPath, AnnotationSquash: fmt.Sprint(rootSquash)}

	svc, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		svc, err = e.client.CoreV1().Services(e.namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: corev1.ServiceSpec{ClusterIP: requestedClusterIP, Selector: labels, Ports: []corev1.ServicePort{{Name: "nfs", Protocol: corev1.ProtocolTCP, Port: 2049, TargetPort: intstr.FromInt32(2049)}}}}, metav1.CreateOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("ensure load-bearing NFS Service: %w", err)
	}
	if err := validateService(svc, nodeName, hostPath, rootSquash, requestedClusterIP); err != nil {
		return "", err
	}
	if !hasString(svc.Finalizers, ResourceFinalizer) {
		svc.Finalizers = append(svc.Finalizers, ResourceFinalizer)
		if svc, err = e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
			return "", fmt.Errorf("protect load-bearing NFS Service: %w", err)
		}
	}
	if err := e.ensureDeployment(ctx, name, labels, annotations, nodeName, hostPath, rootSquash, reconcileExisting); err != nil {
		return "", err
	}
	if err := e.ensurePDB(ctx, name, labels); err != nil {
		return "", err
	}
	return svc.Spec.ClusterIP, nil
}

func (e *Ensurer) ensureDeployment(ctx context.Context, name string, labels, annotations map[string]string, nodeName, hostPath string, rootSquash bool, reconcileExisting bool) error {
	replicas := int32(1)
	privileged, escalation := false, false
	typeDir := corev1.HostPathDirectoryOrCreate
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}, Spec: corev1.PodSpec{PriorityClassName: "system-cluster-critical", Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName}}}}}}}}, Containers: []corev1.Container{{Name: "server", Image: e.image, ImagePullPolicy: corev1.PullIfNotPresent, Env: []corev1.EnvVar{{Name: "LOCAL_RWX_ROOT_SQUASH", Value: fmt.Sprint(rootSquash)}}, Ports: []corev1.ContainerPort{{Name: "nfs", ContainerPort: 2049, Protocol: corev1.ProtocolTCP}}, SecurityContext: &corev1.SecurityContext{Privileged: &privileged, AllowPrivilegeEscalation: &escalation, Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"DAC_READ_SEARCH", "SYS_RESOURCE"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/export"}}}}, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: &typeDir}}}}}}}}
	existing, err := e.client.AppsV1().Deployments(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = e.client.AppsV1().Deployments(e.namespace).Create(ctx, dep, metav1.CreateOptions{})
		return wrap("create pinned NFS server Deployment", err)
	}
	if err != nil {
		return fmt.Errorf("get NFS server Deployment: %w", err)
	}
	if existing.DeletionTimestamp != nil {
		return fmt.Errorf("NFS server Deployment %s is marked for deletion; restore it or remove its finalizer only after all referencing PVs are gone", name)
	}
	if !reconcileExisting {
		return nil
	}
	dep.ResourceVersion = existing.ResourceVersion
	_, err = e.client.AppsV1().Deployments(e.namespace).Update(ctx, dep, metav1.UpdateOptions{})
	return wrap("reconcile pinned NFS server Deployment", err)
}

func validateService(svc *corev1.Service, nodeName, hostPath string, rootSquash bool, requestedClusterIP string) error {
	if svc.DeletionTimestamp != nil {
		return fmt.Errorf("NFS Service %s is marked for deletion; restore it before provisioning or remove its finalizer only after all referencing PVs are gone", svc.Name)
	}
	if svc.Annotations[AnnotationPath] != hostPath || svc.Annotations[AnnotationNode] != nodeName || svc.Annotations[AnnotationSquash] != fmt.Sprint(rootSquash) {
		return fmt.Errorf("NFS server %s already uses different immutable shared settings; use the same path and rootSquash settings for every shared StorageClass on node %s", svc.Name, nodeName)
	}
	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("NFS Service %s has no allocated ClusterIP; wait for Kubernetes service allocation and retry", svc.Name)
	}
	if requestedClusterIP != "" && svc.Spec.ClusterIP != requestedClusterIP {
		return fmt.Errorf("NFS Service %s uses ClusterIP %s, not the recorded immutable address %s; do not change existing PVs", svc.Name, svc.Spec.ClusterIP, requestedClusterIP)
	}
	return nil
}

func (e *Ensurer) ensurePDB(ctx context.Context, name string, labels map[string]string) error {
	one := intstr.FromInt32(1)
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels}, Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &one, Selector: &metav1.LabelSelector{MatchLabels: labels}}}
	existing, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Create(ctx, pdb, metav1.CreateOptions{})
		return wrap("create NFS server PodDisruptionBudget", err)
	}
	if err != nil {
		return fmt.Errorf("get NFS server PodDisruptionBudget: %w", err)
	}
	pdb.ResourceVersion = existing.ResourceVersion
	_, err = e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Update(ctx, pdb, metav1.UpdateOptions{})
	return wrap("reconcile NFS server PodDisruptionBudget", err)
}

func hasString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
func wrap(action string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}
