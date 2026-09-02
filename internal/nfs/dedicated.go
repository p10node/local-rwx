package nfs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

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
	hostPath := dedicatedHostPath(rootPath, pvName)

	rollback := func(cause error) (string, uint16, error) {
		if rollbackErr := e.rollbackDedicatedEndpoint(ctx, name, pvName); rollbackErr != nil {
			cause = errors.Join(cause, fmt.Errorf("rollback partial dedicated endpoint %s: %w", name, rollbackErr))
		}
		return "", 0, cause
	}
	svc, serviceCreated, err := e.ensureDedicatedService(ctx, name, labels, annotations)
	if err != nil {
		return rollback(err)
	}
	_ = serviceCreated
	networkPolicyCreated, err := e.ensureNetworkPolicy(ctx, name, labels, "dedicated")
	if err != nil {
		return rollback(err)
	}
	_ = networkPolicyCreated
	deploymentCreated, err := e.ensureDedicatedDeployment(ctx, name, labels, annotations, nodeName, hostPath, rootSquash, fsid)
	if err != nil {
		return rollback(err)
	}
	_ = deploymentCreated
	pdbCreated, err := e.ensureDedicatedPDB(ctx, name, labels)
	if err != nil {
		return rollback(err)
	}
	_ = pdbCreated
	return svc.Spec.ClusterIP, fsid, nil
}

func dedicatedHostPath(rootPath, pvName string) string {
	return filepath.Join(filepath.Clean(rootPath), "dedicated", "pvc-"+strings.TrimPrefix(pvName, "pvc-"))
}

func (e *Ensurer) rollbackDedicatedEndpoint(ctx context.Context, name, pvName string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if _, err := e.client.CoreV1().PersistentVolumes().Get(cleanupCtx, pvName, metav1.GetOptions{}); err == nil {
		return nil // A persisted PV owns this endpoint; cleanup must never race it.
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("fence rollback on PV %s: %w", pvName, err)
	}
	owned := func(object metav1.Object) bool {
		annotations, labels := object.GetAnnotations(), object.GetLabels()
		return (annotations[annotationMode] == "dedicated" && annotations[annotationDedicatedPV] == pvName) ||
			(labels[annotationDedicatedPV] == pvName && labels["app.kubernetes.io/name"] == "local-rwx-server")
	}
	checks := []struct {
		kind string
		get  func() (metav1.Object, error)
	}{
		{"Service", func() (metav1.Object, error) {
			return e.client.CoreV1().Services(e.namespace).Get(cleanupCtx, name, metav1.GetOptions{})
		}},
		{"Deployment", func() (metav1.Object, error) {
			return e.client.AppsV1().Deployments(e.namespace).Get(cleanupCtx, name, metav1.GetOptions{})
		}},
		{"PDB", func() (metav1.Object, error) {
			return e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(cleanupCtx, name, metav1.GetOptions{})
		}},
		{"NetworkPolicy", func() (metav1.Object, error) {
			return e.client.NetworkingV1().NetworkPolicies(e.namespace).Get(cleanupCtx, name, metav1.GetOptions{})
		}},
	}
	for _, check := range checks {
		object, err := check.get()
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect dedicated %s before rollback: %w", check.kind, err)
		}
		if !owned(object) {
			return fmt.Errorf("refuse to rollback dedicated %s %s without matching PV ownership", check.kind, name)
		}
	}
	return e.DeleteDedicated(cleanupCtx, pvName)
}

func (e *Ensurer) ensureDedicatedService(ctx context.Context, name string, labels, annotations map[string]string) (*corev1.Service, bool, error) {
	expected := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, SessionAffinity: corev1.ServiceAffinityNone, Selector: labels, Ports: []corev1.ServicePort{{Name: "nfs", Protocol: corev1.ProtocolTCP, Port: 2049, TargetPort: intstr.FromInt32(2049)}}}}
	existing, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if e.validateOnly {
			return nil, false, fmt.Errorf("dedicated Service %s is missing", name)
		}
		created, createErr := e.client.CoreV1().Services(e.namespace).Create(ctx, expected, metav1.CreateOptions{})
		if createErr != nil {
			return nil, false, fmt.Errorf("create dedicated Service %s: %w", name, createErr)
		}
		return created, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get dedicated Service %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !hasString(existing.Finalizers, ResourceFinalizer) || existing.Spec.ClusterIP == "" || existing.Spec.ClusterIP == corev1.ClusterIPNone || !sameStringMap(existing.Labels, labels) || !sameStringMap(existing.Annotations, annotations) || !sameStringMap(existing.Spec.Selector, labels) || len(existing.Spec.Ports) != 1 || existing.Spec.Ports[0].Protocol != corev1.ProtocolTCP || existing.Spec.Ports[0].Port != 2049 || existing.Spec.Ports[0].TargetPort != intstr.FromInt32(2049) || existing.Spec.Ports[0].NodePort != 0 || existing.Spec.Type != corev1.ServiceTypeClusterIP || len(existing.Spec.ExternalIPs) != 0 || existing.Spec.LoadBalancerIP != "" {
		return nil, false, fmt.Errorf("dedicated Service %s drifted from its immutable per-volume endpoint; restore it before retrying", name)
	}
	return existing, false, nil
}

func (e *Ensurer) ensureDedicatedDeployment(ctx context.Context, name string, labels, annotations map[string]string, nodeName, hostPath string, rootSquash bool, fsid uint16) (bool, error) {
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
		if e.validateOnly {
			return false, fmt.Errorf("dedicated Deployment %s is missing", name)
		}
		if _, createErr := e.client.AppsV1().Deployments(e.namespace).Create(ctx, expected, metav1.CreateOptions{}); createErr != nil {
			return false, fmt.Errorf("create dedicated Deployment %s: %w", name, createErr)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get dedicated Deployment %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !hasString(existing.Finalizers, ResourceFinalizer) || !sameStringMap(existing.Labels, labels) || !sameStringMap(existing.Annotations, annotations) || !reflect.DeepEqual(existing.Spec, expected.Spec) {
		return false, fmt.Errorf("dedicated Deployment %s drifted from its pinned per-volume server; restore it before retrying", name)
	}
	return false, nil
}

func (e *Ensurer) ensureDedicatedPDB(ctx context.Context, name string, labels map[string]string) (bool, error) {
	one := intstr.FromInt32(1)
	expected := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels}, Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &one, Selector: &metav1.LabelSelector{MatchLabels: labels}}}
	existing, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if e.validateOnly {
			return false, fmt.Errorf("dedicated PDB %s is missing", name)
		}
		_, err = e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Create(ctx, expected, metav1.CreateOptions{})
		return err == nil, wrap("create dedicated PDB", err)
	}
	if err != nil {
		return false, fmt.Errorf("get dedicated PDB %s: %w", name, err)
	}
	if existing.DeletionTimestamp != nil || !sameStringMap(existing.Labels, labels) || !reflect.DeepEqual(existing.Spec, expected.Spec) {
		return false, fmt.Errorf("dedicated PDB %s drifted from its per-volume selector; restore it before retrying", name)
	}
	return false, nil
}

func (e *Ensurer) ensureNetworkPolicy(ctx context.Context, name string, labels map[string]string, endpointKind string) (bool, error) {
	protocol, port := corev1.ProtocolTCP, intstr.FromInt32(2049)
	peers, err := e.nodeIngressPeers(ctx)
	if err != nil {
		return false, err
	}
	expected := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: labels}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, Ingress: []networkingv1.NetworkPolicyIngressRule{{From: peers, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}}}}}}
	existing, err := e.client.NetworkingV1().NetworkPolicies(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if e.validateOnly {
			return false, fmt.Errorf("%s NetworkPolicy %s is missing", endpointKind, name)
		}
		_, err = e.client.NetworkingV1().NetworkPolicies(e.namespace).Create(ctx, expected, metav1.CreateOptions{})
		return err == nil, wrap("create "+endpointKind+" NetworkPolicy", err)
	}
	if err != nil {
		return false, fmt.Errorf("get %s NetworkPolicy %s: %w", endpointKind, name, err)
	}
	if existing.DeletionTimestamp != nil || !sameStringMap(existing.Labels, labels) || !reflect.DeepEqual(existing.Spec, expected.Spec) {
		return false, fmt.Errorf("%s NetworkPolicy %s drifted from its endpoint selector or node ingress peers; restore it before retrying", endpointKind, name)
	}
	return false, nil
}

func (e *Ensurer) nodeIngressPeers(ctx context.Context) ([]networkingv1.NetworkPolicyPeer, error) {
	nodes, err := e.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list node addresses for NFS NetworkPolicy: %w", err)
	}
	cidrs := map[string]struct{}{}
	for i := range nodes.Items {
		podCIDRs := nodes.Items[i].Spec.PodCIDRs
		if len(podCIDRs) == 0 && nodes.Items[i].Spec.PodCIDR != "" {
			podCIDRs = []string{nodes.Items[i].Spec.PodCIDR}
		}
		for _, rawCIDR := range podCIDRs {
			_, network, err := net.ParseCIDR(rawCIDR)
			if err != nil {
				return nil, fmt.Errorf("node %s reports invalid pod CIDR %q; repair the Node before provisioning NFS storage", nodes.Items[i].Name, rawCIDR)
			}
			cidrs[network.String()] = struct{}{}
		}
		for _, address := range nodes.Items[i].Status.Addresses {
			if address.Type != corev1.NodeInternalIP {
				continue
			}
			ip := net.ParseIP(address.Address)
			if ip == nil {
				return nil, fmt.Errorf("node %s reports invalid InternalIP %q; repair the Node before provisioning NFS storage", nodes.Items[i].Name, address.Address)
			}
			suffix := "/128"
			if ip.To4() != nil {
				suffix = "/32"
			}
			cidrs[address.Address+suffix] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(cidrs))
	for cidr := range cidrs {
		ordered = append(ordered, cidr)
	}
	sort.Strings(ordered)
	if len(ordered) == 0 {
		return nil, fmt.Errorf("no node InternalIP or pod CIDR is available for the NFS NetworkPolicy; repair Node networking before retrying")
	}
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(ordered))
	for _, cidr := range ordered {
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	return peers, nil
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
