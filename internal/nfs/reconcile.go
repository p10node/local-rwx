package nfs

import (
	"context"
	"fmt"
	"maps"
	"net"
	"regexp"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	ServerNamespace   = "local-rwx-server"
	ResourceFinalizer = "local-rwx.p10node.io/protect-nfs-endpoint"
	AnnotationNode    = "local-rwx.p10node.io/node"
	AnnotationPath    = "local-rwx.p10node.io/path"
	AnnotationSquash  = "local-rwx.p10node.io/root-squash"
)

type Ensurer struct {
	client       kubernetes.Interface
	namespace    string
	image        string
	validateOnly bool
}

// unavailableEndpointError separates a liveness condition from configuration
// drift. Provisioning must refuse either way: handing out a PV that points at a
// server with no running replica strands the claim. A release upgrade must not,
// because an endpoint that is momentarily rolling out, or whose node is down, is
// not evidence that the fleet is unsafe -- and failing the whole fleet on it
// used to exit the controller process, which stops provisioning, garbage
// collection and recovery cluster-wide for as long as one node stays down.
type unavailableEndpointError struct{ name string }

func (e *unavailableEndpointError) Error() string {
	return fmt.Sprintf("NFS server Deployment %s has no available replica; restore the server before provisioning", e.name)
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
	return e.ensureNormal(ctx, nodeName, hostPath, rootSquash)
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
	if err := validateDeployment(dep, nodeName, hostPath, rootSquash); err != nil {
		return err
	}
	pdb, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get NFS server PodDisruptionBudget %s; run --recover before provisioning: %w", name, err)
	}
	if err := validatePDB(pdb, name); err != nil {
		return err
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

func (e *Ensurer) ensureNormal(ctx context.Context, nodeName, hostPath string, rootSquash bool) (string, error) {
	name := ServerName(nodeName)
	svc, svcErr := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	dep, depErr := e.client.AppsV1().Deployments(e.namespace).Get(ctx, name, metav1.GetOptions{})
	pdb, pdbErr := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, name, metav1.GetOptions{})
	for resource, err := range map[string]error{"Service": svcErr, "Deployment": depErr, "PodDisruptionBudget": pdbErr} {
		if err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get NFS server %s %s: %w", resource, name, err)
		}
	}
	existing := 0
	for _, err := range []error{svcErr, depErr, pdbErr} {
		if err == nil {
			existing++
		}
	}
	if existing == 0 {
		return e.ensure(ctx, nodeName, hostPath, rootSquash, "", false)
	}
	if existing != 3 {
		return "", fmt.Errorf("NFS endpoint %s is incomplete after interrupted provisioning; run the controller once with --recover before provisioning", name)
	}
	if err := validateService(svc, nodeName, hostPath, rootSquash, ""); err != nil {
		return "", err
	}
	if err := validateDeployment(dep, nodeName, hostPath, rootSquash); err != nil {
		return "", err
	}
	if err := validatePDB(pdb, name); err != nil {
		return "", err
	}
	return e.renewSharedProvisioningLease(ctx, nodeName, hostPath, rootSquash)
}

func (e *Ensurer) renewSharedProvisioningLease(ctx context.Context, nodeName, hostPath string, rootSquash bool) (string, error) {
	name := ServerName(nodeName)
	clusterIP := ""
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		svc, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if err := validateService(svc, nodeName, hostPath, rootSquash, ""); err != nil {
			return err
		}
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		svc.Annotations[AnnotationProvisioningSince] = time.Now().UTC().Format(time.RFC3339Nano)
		delete(svc.Annotations, AnnotationIdleSince)
		updated, err := e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{})
		if err == nil {
			clusterIP = updated.Spec.ClusterIP
		}
		return err
	})
	if err != nil {
		return "", fmt.Errorf("renew shared endpoint provisioning lease %s: %w", name, err)
	}
	return clusterIP, nil
}

func (e *Ensurer) ensure(ctx context.Context, nodeName, hostPath string, rootSquash bool, requestedClusterIP string, reconcileExisting bool) (string, error) {
	name := ServerName(nodeName)
	labels := serverLabels(name)
	// The endpoint's immutable identity, and nothing else, goes on the
	// Deployment. GarbageCollectShared reads the provisioning lease from the
	// Service, so putting that timestamp on the Deployment as well would land it
	// in the pod template and make every reconciliation of an existing endpoint
	// a Recreate rollout -- a real outage for every consumer on that node,
	// during the one operation whose job is to restore service.
	identity := map[string]string{
		AnnotationNode:   nodeName,
		AnnotationPath:   hostPath,
		AnnotationSquash: fmt.Sprint(rootSquash),
	}
	annotations := map[string]string{AnnotationProvisioningSince: time.Now().UTC().Format(time.RFC3339Nano)}
	maps.Copy(annotations, identity)
	if !reconcileExisting {
		svc, err := e.client.CoreV1().Services(e.namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, SessionAffinity: corev1.ServiceAffinityNone, Selector: labels, Ports: []corev1.ServicePort{{Name: "nfs", Protocol: corev1.ProtocolTCP, Port: 2049, TargetPort: intstr.FromInt32(2049)}}}}, metav1.CreateOptions{})
		if err != nil {
			return "", fmt.Errorf("create new NFS Service %s failed, possibly because endpoint state appeared concurrently; run --recover before retrying: %w", name, err)
		}
		if err := e.ensureDeployment(ctx, name, labels, identity, nodeName, hostPath, rootSquash, false); err != nil {
			return "", err
		}
		if err := e.ensurePDB(ctx, name, labels, false); err != nil {
			return "", err
		}
		return svc.Spec.ClusterIP, nil
	}

	svc, err := e.client.CoreV1().Services(e.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		svc, err = e.client.CoreV1().Services(e.namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: requestedClusterIP, SessionAffinity: corev1.ServiceAffinityNone, Selector: labels, Ports: []corev1.ServicePort{{Name: "nfs", Protocol: corev1.ProtocolTCP, Port: 2049, TargetPort: intstr.FromInt32(2049)}}}}, metav1.CreateOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("ensure load-bearing NFS Service: %w", err)
	}
	if !hasString(svc.Finalizers, ResourceFinalizer) {
		if !reconcileExisting {
			return "", fmt.Errorf("NFS Service %s is missing protection finalizer %s; run --recover before provisioning", name, ResourceFinalizer)
		}
		svc.Finalizers = append(svc.Finalizers, ResourceFinalizer)
		if svc, err = e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
			return "", fmt.Errorf("protect load-bearing NFS Service: %w", err)
		}
	}
	if err := validateService(svc, nodeName, hostPath, rootSquash, requestedClusterIP); err != nil {
		return "", err
	}
	if err := e.ensureDeployment(ctx, name, labels, identity, nodeName, hostPath, rootSquash, reconcileExisting); err != nil {
		return "", err
	}
	if err := e.ensurePDB(ctx, name, labels, reconcileExisting); err != nil {
		return "", err
	}
	return svc.Spec.ClusterIP, nil
}

func (e *Ensurer) ensureDeployment(ctx context.Context, name string, labels, annotations map[string]string, nodeName, hostPath string, rootSquash bool, reconcileExisting bool) error {
	replicas := int32(1)
	privileged, escalation, automountToken := false, false, false
	typeDir := corev1.HostPathDirectoryOrCreate
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels, Annotations: annotations, Finalizers: []string{ResourceFinalizer}}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}, Spec: corev1.PodSpec{PriorityClassName: "system-cluster-critical", RestartPolicy: corev1.RestartPolicyAlways, AutomountServiceAccountToken: &automountToken, Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName}}}}}}}}, Containers: []corev1.Container{{Name: "server", Image: e.image, ImagePullPolicy: corev1.PullIfNotPresent, Env: []corev1.EnvVar{{Name: "LOCAL_RWX_ROOT_SQUASH", Value: fmt.Sprint(rootSquash)}}, Ports: []corev1.ContainerPort{{Name: "nfs", ContainerPort: 2049, Protocol: corev1.ProtocolTCP}}, ReadinessProbe: serverReadinessProbe(), Resources: serverResourceRequirements(), SecurityContext: &corev1.SecurityContext{Privileged: &privileged, AllowPrivilegeEscalation: &escalation, Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"DAC_READ_SEARCH", "SYS_RESOURCE"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/export"}}}}, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: &typeDir}}}}}}}}
	if !reconcileExisting {
		_, err := e.client.AppsV1().Deployments(e.namespace).Create(ctx, dep, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create new NFS Deployment %s failed, possibly because endpoint state appeared concurrently; run --recover before retrying: %w", name, err)
		}
		return nil
	}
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
	if !sameStringMap(svc.Labels, serverLabels(svc.Name)) {
		return fmt.Errorf("NFS Service %s managed identity labels drifted; run --recover before provisioning", svc.Name)
	}
	if !hasString(svc.Finalizers, ResourceFinalizer) {
		return fmt.Errorf("NFS Service %s is missing protection finalizer %s; run --recover before provisioning", svc.Name, ResourceFinalizer)
	}
	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("NFS Service %s has no allocated ClusterIP; wait for Kubernetes service allocation and retry", svc.Name)
	}
	if requestedClusterIP != "" && svc.Spec.ClusterIP != requestedClusterIP {
		return fmt.Errorf("NFS Service %s uses ClusterIP %s, not the recorded immutable address %s; do not change existing PVs", svc.Name, svc.Spec.ClusterIP, requestedClusterIP)
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.ExternalName != "" || len(svc.Spec.ExternalIPs) != 0 || svc.Spec.LoadBalancerIP != "" || len(svc.Spec.LoadBalancerSourceRanges) != 0 || svc.Spec.HealthCheckNodePort != 0 || svc.Spec.PublishNotReadyAddresses || (svc.Spec.SessionAffinity != "" && svc.Spec.SessionAffinity != corev1.ServiceAffinityNone) || (svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy != corev1.ServiceInternalTrafficPolicyCluster) {
		return fmt.Errorf("NFS Service %s exposure drifted beyond ClusterIP-only; run --recover before provisioning", svc.Name)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Protocol != corev1.ProtocolTCP || svc.Spec.Ports[0].Port != 2049 || svc.Spec.Ports[0].TargetPort != intstr.FromInt32(2049) {
		return fmt.Errorf("NFS Service %s no longer exposes only TCP 2049; run --recover after restoring safe endpoint settings", svc.Name)
	}
	if svc.Spec.Ports[0].NodePort != 0 {
		return fmt.Errorf("NFS Service %s unexpectedly exposes NFS through NodePort; run --recover before provisioning", svc.Name)
	}
	if !sameStringMap(svc.Spec.Selector, serverLabels(svc.Name)) {
		return fmt.Errorf("NFS Service %s selector no longer targets its pinned server; run --recover before provisioning", svc.Name)
	}
	return nil
}

func validateDeployment(dep *appsv1.Deployment, nodeName, hostPath string, rootSquash bool) error {
	name := dep.Name
	if dep.DeletionTimestamp != nil {
		return fmt.Errorf("NFS server Deployment %s is marked for deletion; restore it before provisioning", name)
	}
	if !hasString(dep.Finalizers, ResourceFinalizer) {
		return fmt.Errorf("NFS server Deployment %s is missing protection finalizer %s; run --recover before provisioning", name, ResourceFinalizer)
	}
	if dep.Annotations[AnnotationNode] != nodeName || dep.Annotations[AnnotationPath] != hostPath || dep.Annotations[AnnotationSquash] != fmt.Sprint(rootSquash) {
		return fmt.Errorf("NFS server Deployment %s does not match immutable shared settings; run --recover only after restoring consistent metadata", name)
	}
	pod := dep.Spec.Template.Spec
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || len(pod.EphemeralContainers) != 0 || pod.HostNetwork || pod.HostPID || pod.HostIPC || pod.NodeName != "" || pod.RestartPolicy != corev1.RestartPolicyAlways || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		return fmt.Errorf("NFS server Deployment %s executable pod shape drifted; run --recover before provisioning", name)
	}
	if !isPinnedToNode(pod.Affinity, nodeName) {
		return fmt.Errorf("NFS server Deployment %s is not pinned exclusively to recorded node %s; run --recover before provisioning", name, nodeName)
	}
	if pod.PriorityClassName != "system-cluster-critical" {
		return fmt.Errorf("NFS server Deployment %s lost required system-cluster-critical priority; run --recover before provisioning", name)
	}
	if len(pod.Volumes) != 1 || !hasBackingVolume(pod.Volumes, hostPath) {
		return fmt.Errorf("NFS server Deployment %s does not mount recorded hostPath %s; run --recover before provisioning", name, hostPath)
	}
	container, found := namedContainer(pod.Containers, "server")
	if !found || len(container.Command) != 0 || len(container.Args) != 0 || container.WorkingDir != "" || container.Lifecycle != nil || container.LivenessProbe != nil || !safeReadinessProbe(container.ReadinessProbe) || !safeServerResources(container.Resources) || container.StartupProbe != nil || container.Stdin || container.StdinOnce || container.TTY || container.ImagePullPolicy != corev1.PullIfNotPresent || len(container.Env) != 1 || container.Env[0].ValueFrom != nil || len(container.Ports) != 1 || container.Ports[0].Name != "nfs" || container.Ports[0].Protocol != corev1.ProtocolTCP || container.Ports[0].ContainerPort != 2049 || container.Ports[0].HostPort != 0 || container.Ports[0].HostIP != "" || !hasExportMount(container.VolumeMounts) || !hasEnvValue(container.Env, "LOCAL_RWX_ROOT_SQUASH", fmt.Sprint(rootSquash)) {
		return fmt.Errorf("NFS server Deployment %s pod template no longer matches immutable export/root-squash settings; run --recover before provisioning", name)
	}
	if !safeServerSecurityContext(container.SecurityContext) {
		return fmt.Errorf("NFS server Deployment %s security context drifted from the required non-privileged profile; run --recover before provisioning", name)
	}
	if dep.Status.AvailableReplicas < 1 {
		return &unavailableEndpointError{name: name}
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 || dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		return fmt.Errorf("NFS server Deployment %s must retain one replica with Recreate strategy; run --recover before provisioning", name)
	}
	expectedLabels := serverLabels(name)
	if !sameStringMap(dep.Labels, expectedLabels) || !sameStringMap(dep.Spec.Template.Labels, expectedLabels) || dep.Spec.Selector == nil || len(dep.Spec.Selector.MatchExpressions) != 0 || !sameStringMap(dep.Spec.Selector.MatchLabels, expectedLabels) {
		return fmt.Errorf("NFS server Deployment %s labels or selector no longer target its pinned pod; run --recover before provisioning", name)
	}
	return nil
}

func validatePDB(pdb *policyv1.PodDisruptionBudget, serverName string) error {
	if pdb.DeletionTimestamp != nil || !sameStringMap(pdb.Labels, serverLabels(serverName)) || pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 || pdb.Spec.Selector == nil || len(pdb.Spec.Selector.MatchExpressions) != 0 || !sameStringMap(pdb.Spec.Selector.MatchLabels, serverLabels(serverName)) {
		return fmt.Errorf("NFS server PodDisruptionBudget %s no longer protects one pinned server replica; run --recover before provisioning", pdb.Name)
	}
	return nil
}

func serverLabels(name string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": "local-rwx-server", "local-rwx.p10node.io/server": name}
}

func sameStringMap(actual, expected map[string]string) bool {
	if len(actual) != len(expected) {
		return false
	}
	for key, value := range expected {
		if actual[key] != value {
			return false
		}
	}
	return true
}

func isPinnedToNode(affinity *corev1.Affinity, nodeName string) bool {
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	return len(terms) == 1 && len(terms[0].MatchExpressions) == 0 && len(terms[0].MatchFields) == 1 && terms[0].MatchFields[0].Key == "metadata.name" && terms[0].MatchFields[0].Operator == corev1.NodeSelectorOpIn && len(terms[0].MatchFields[0].Values) == 1 && terms[0].MatchFields[0].Values[0] == nodeName
}

func hasBackingVolume(volumes []corev1.Volume, hostPath string) bool {
	for _, volume := range volumes {
		if volume.Name == "data" && volume.HostPath != nil && volume.HostPath.Path == hostPath && volume.HostPath.Type != nil && *volume.HostPath.Type == corev1.HostPathDirectoryOrCreate {
			return true
		}
	}
	return false
}

func safeReadinessProbe(probe *corev1.Probe) bool {
	if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port != intstr.FromInt32(2049) || probe.Exec != nil || probe.HTTPGet != nil || probe.GRPC != nil {
		return false
	}
	return probe.InitialDelaySeconds == 1 && probe.PeriodSeconds == 2 && probe.TimeoutSeconds == 1 && probe.FailureThreshold == 3 && (probe.SuccessThreshold == 0 || probe.SuccessThreshold == 1) && probe.TerminationGracePeriodSeconds == nil
}

func serverReadinessProbe() *corev1.Probe {
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(2049)}}, InitialDelaySeconds: 1, PeriodSeconds: 2, TimeoutSeconds: 1, FailureThreshold: 3}
}

func serverResourceRequirements() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: apiresource.MustParse("16Mi"), corev1.ResourceCPU: apiresource.MustParse("10m")}}
}

func safeServerResources(resources corev1.ResourceRequirements) bool {
	if len(resources.Limits) != 0 || len(resources.Claims) != 0 || len(resources.Requests) != 2 {
		return false
	}
	cpu, hasCPU := resources.Requests[corev1.ResourceCPU]
	memory, hasMemory := resources.Requests[corev1.ResourceMemory]
	return hasCPU && hasMemory && cpu.Cmp(apiresource.MustParse("10m")) == 0 && memory.Cmp(apiresource.MustParse("16Mi")) == 0
}

func namedContainer(containers []corev1.Container, name string) (corev1.Container, bool) {
	for _, container := range containers {
		if container.Name == name {
			return container, true
		}
	}
	return corev1.Container{}, false
}

func hasExportMount(mounts []corev1.VolumeMount) bool {
	if len(mounts) != 1 {
		return false
	}
	mount := mounts[0]
	if mount.MountPropagation != nil && *mount.MountPropagation != corev1.MountPropagationNone {
		return false
	}
	if mount.RecursiveReadOnly != nil && *mount.RecursiveReadOnly != corev1.RecursiveReadOnlyDisabled {
		return false
	}
	return mount.Name == "data" && mount.MountPath == "/export" && !mount.ReadOnly && mount.SubPath == "" && mount.SubPathExpr == ""
}

func hasEnvValue(env []corev1.EnvVar, name, value string) bool {
	for _, variable := range env {
		if variable.Name == name && variable.Value == value && variable.ValueFrom == nil {
			return true
		}
	}
	return false
}

func safeServerSecurityContext(security *corev1.SecurityContext) bool {
	if security == nil || security.Privileged == nil || *security.Privileged || security.AllowPrivilegeEscalation == nil || *security.AllowPrivilegeEscalation || security.SeccompProfile == nil || security.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || security.Capabilities == nil {
		return false
	}
	if security.SELinuxOptions != nil || security.WindowsOptions != nil || security.RunAsUser != nil || security.RunAsGroup != nil || security.RunAsNonRoot != nil || security.ReadOnlyRootFilesystem != nil || security.AppArmorProfile != nil || (security.ProcMount != nil && *security.ProcMount != corev1.DefaultProcMount) {
		return false
	}
	add := security.Capabilities.Add
	return len(security.Capabilities.Drop) == 0 && len(add) == 2 && add[0] == "DAC_READ_SEARCH" && add[1] == "SYS_RESOURCE"
}

func (e *Ensurer) ensurePDB(ctx context.Context, name string, labels map[string]string, reconcileExisting bool) error {
	one := intstr.FromInt32(1)
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels}, Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &one, Selector: &metav1.LabelSelector{MatchLabels: labels}}}
	if !reconcileExisting {
		_, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Create(ctx, pdb, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create new NFS PodDisruptionBudget %s failed, possibly because endpoint state appeared concurrently; run --recover before retrying: %w", name, err)
		}
		return nil
	}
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
