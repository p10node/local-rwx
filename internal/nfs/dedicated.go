package nfs

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	annotationDedicatedPV   = "local-rwx.p10node.io/pv"
	annotationDedicatedFSID = "local-rwx.p10node.io/fsid"
)

func DedicatedName(pvName string) string {
	name := strings.Trim(invalidDNS.ReplaceAllString(strings.ToLower(pvName), "-"), "-")
	if len(name) > 42 {
		name = name[:42]
	}
	return "local-rwx-ded-" + name
}

// EnsureDedicated reconciles the per-volume endpoint from an identity available
// before PV creation. sig-storage-lib-external-provisioner supplies PVName as
// pvc-<PVC UID>, so retries use the same name and therefore the same FSID.
func (e *Ensurer) EnsureDedicated(ctx context.Context, nodeName, rootPath string, rootSquash bool, pvName string) (string, uint16, error) {
	if pvName == "" {
		return "", 0, fmt.Errorf("dedicated PV name is required before endpoint creation")
	}
	name := DedicatedName(pvName)
	fsid := DedicatedFSID(types.UID(pvName))
	labels := dedicatedLabels(name, pvName)
	annotations := map[string]string{
		AnnotationNode:          nodeName,
		AnnotationPath:          rootPath,
		AnnotationSquash:        fmt.Sprint(rootSquash),
		annotationMode:          "dedicated",
		annotationDedicatedPV:   pvName,
		annotationDedicatedFSID: fmt.Sprint(fsid),
	}
	hostPath := filepath.Join(filepath.Clean(rootPath), "dedicated", "pvc-"+strings.TrimPrefix(pvName, "pvc-"))

	svc, err := e.ensureDedicatedService(ctx, name, labels, annotations)
	if err != nil {
		return "", 0, err
	}
	if err := e.ensureDedicatedDeployment(ctx, name, labels, annotations, nodeName, hostPath, rootSquash, fsid); err != nil {
		return "", 0, err
	}
	if err := e.ensureDedicatedPDB(ctx, name, labels); err != nil {
		return "", 0, err
	}
	if err := e.ensureDedicatedNetworkPolicy(ctx, name, labels); err != nil {
		return "", 0, err
	}
	return svc.Spec.ClusterIP, fsid, nil
}

func (e *Ensurer) ensureDedicatedService(ctx context.Context, name string, labels, annotations map[string]string) (*corev1.Service, error) {
	expected := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, SessionAffinity: corev1.ServiceAffinityNone, Selector: labels, Ports: []corev1.ServicePort{{Name: "nfs", Protocol: corev1.ProtocolTCP, Port: 2049, TargetPort: intstr.FromInt32(2049)}}}}
	existing, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		created, createErr := e.client.CoreV1().Services(e.namespace).Create(ctx, expected, metav1.CreateOptions{})
		if createErr != nil {
			return nil, fmt.Errorf("create dedicated Service %s: %w", name, createErr)
		}
		return created, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get dedicated Service %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !hasString(existing.Finalizers, ResourceFinalizer) || existing.Spec.ClusterIP == "" || existing.Spec.ClusterIP == corev1.ClusterIPNone || !sameStringMap(existing.Labels, labels) || !sameStringMap(existing.Annotations, annotations) || !sameStringMap(existing.Spec.Selector, labels) || len(existing.Spec.Ports) != 1 || existing.Spec.Ports[0].Protocol != corev1.ProtocolTCP || existing.Spec.Ports[0].Port != 2049 || existing.Spec.Ports[0].TargetPort != intstr.FromInt32(2049) || existing.Spec.Ports[0].NodePort != 0 || existing.Spec.Type != corev1.ServiceTypeClusterIP || len(existing.Spec.ExternalIPs) != 0 || existing.Spec.LoadBalancerIP != "" {
		return nil, fmt.Errorf("dedicated Service %s drifted from its immutable per-volume endpoint; restore it before retrying", name)
	}
	return existing, nil
}

func (e *Ensurer) ensureDedicatedDeployment(ctx context.Context, name string, labels, annotations map[string]string, nodeName, hostPath string, rootSquash bool, fsid uint16) error {
	replicas, no, typeDir := int32(1), false, corev1.HostPathDirectoryOrCreate
	affinity := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName}}}}}}}}
	container := corev1.Container{
		Name: "server", Image: e.image, ImagePullPolicy: corev1.PullIfNotPresent,
		Env:            []corev1.EnvVar{{Name: "LOCAL_RWX_ROOT_SQUASH", Value: fmt.Sprint(rootSquash)}, {Name: "LOCAL_RWX_FSID", Value: fmt.Sprint(fsid)}},
		Ports:          []corev1.ContainerPort{{Name: "nfs", ContainerPort: 2049, Protocol: corev1.ProtocolTCP}},
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(2049)}}, InitialDelaySeconds: 1, PeriodSeconds: 2, TimeoutSeconds: 1, FailureThreshold: 3},
		Resources:      serverResourceRequests(),
		SecurityContext: &corev1.SecurityContext{Privileged: &no, AllowPrivilegeEscalation: &no, Capabilities: &corev1.Capabilities{
			Add: []corev1.Capability{"DAC_READ_SEARCH", "SYS_RESOURCE"},
		}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/export"}},
	}
	expected := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}, Spec: corev1.PodSpec{PriorityClassName: "system-cluster-critical", RestartPolicy: corev1.RestartPolicyAlways, AutomountServiceAccountToken: &no, Affinity: affinity, Containers: []corev1.Container{container}, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: &typeDir}}}}}}}}
	existing, err := e.client.AppsV1().Deployments(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, createErr := e.client.AppsV1().Deployments(e.namespace).Create(ctx, expected, metav1.CreateOptions{}); createErr != nil {
			return fmt.Errorf("create dedicated Deployment %s: %w", name, createErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get dedicated Deployment %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !hasString(existing.Finalizers, ResourceFinalizer) || !sameStringMap(existing.Labels, labels) || !sameStringMap(existing.Annotations, annotations) || !reflect.DeepEqual(existing.Spec, expected.Spec) {
		return fmt.Errorf("dedicated Deployment %s drifted from its pinned per-volume server; restore it before retrying", name)
	}
	return nil
}

func (e *Ensurer) ensureDedicatedPDB(ctx context.Context, name string, labels map[string]string) error {
	one := intstr.FromInt32(1)
	expected := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels}, Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &one, Selector: &metav1.LabelSelector{MatchLabels: labels}}}
	existing, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Create(ctx, expected, metav1.CreateOptions{})
		return wrap("create dedicated PDB", err)
	}
	if err != nil {
		return fmt.Errorf("get dedicated PDB %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !sameStringMap(existing.Labels, labels) || !reflect.DeepEqual(existing.Spec, expected.Spec) {
		return fmt.Errorf("dedicated PDB %s drifted from its per-volume selector; restore it before retrying", name)
	}
	return nil
}

func (e *Ensurer) ensureDedicatedNetworkPolicy(ctx context.Context, name string, labels map[string]string) error {
	protocol, port := corev1.ProtocolTCP, intstr.FromInt32(2049)
	expected := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: labels}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}}, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}}}}}}
	existing, err := e.client.NetworkingV1().NetworkPolicies(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = e.client.NetworkingV1().NetworkPolicies(e.namespace).Create(ctx, expected, metav1.CreateOptions{})
		return wrap("create dedicated NetworkPolicy", err)
	}
	if err != nil {
		return fmt.Errorf("get dedicated NetworkPolicy %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !sameStringMap(existing.Labels, labels) || !reflect.DeepEqual(existing.Spec, expected.Spec) {
		return fmt.Errorf("dedicated NetworkPolicy %s drifted from its per-volume selector; restore it before retrying", name)
	}
	return nil
}

func dedicatedLabels(name, pvName string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": "local-rwx-server", "local-rwx.p10node.io/server": name, annotationDedicatedPV: pvName}
}

func serverResourceRequests() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: apiresource.MustParse("10m"), corev1.ResourceMemory: apiresource.MustParse("16Mi")}}
}

func (e *Ensurer) DeleteDedicated(ctx context.Context, pvName string) error {
	name := DedicatedName(pvName)
	if err := e.removeServiceFinalizerAndDelete(ctx, name); err != nil {
		return fmt.Errorf("delete dedicated Service %s: %w", name, err)
	}
	if err := e.removeDeploymentFinalizerAndDelete(ctx, name); err != nil {
		return fmt.Errorf("delete dedicated Deployment %s: %w", name, err)
	}
	if err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete dedicated PDB %s: %w", name, err)
	}
	if err := e.client.NetworkingV1().NetworkPolicies(e.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete dedicated NetworkPolicy %s: %w", name, err)
	}
	return nil
}

func (e *Ensurer) removeServiceFinalizerAndDelete(ctx context.Context, name string) error {
	svc, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(svc.Finalizers) != 0 {
		svc.Finalizers = removeString(svc.Finalizers, ResourceFinalizer)
		if _, err = e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	if err = e.client.CoreV1().Services(e.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (e *Ensurer) removeDeploymentFinalizerAndDelete(ctx context.Context, name string) error {
	dep, err := e.client.AppsV1().Deployments(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(dep.Finalizers) != 0 {
		dep.Finalizers = removeString(dep.Finalizers, ResourceFinalizer)
		if _, err = e.client.AppsV1().Deployments(e.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	if err = e.client.AppsV1().Deployments(e.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func removeString(values []string, target string) []string {
	result := values[:0]
	for _, value := range values {
		if value != target {
			result = append(result, value)
		}
	}
	return result
}
