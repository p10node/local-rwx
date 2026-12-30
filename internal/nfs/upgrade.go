package nfs

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

// RecordedEndpointKey names an endpoint the way managed PVs identify it, so an
// upgrade can reconcile a live Service against the immutable address its PVs
// already mount. Shared endpoints are keyed by node, dedicated ones by PV.
func RecordedEndpointKey(mode, identity string) string {
	return mode + "/" + identity
}

// ReconcileServerImages is the explicit release-upgrade path. Provisioning
// validation remains read-only so creating another PVC never restarts a live
// server. The complete fleet is preflighted before the first mutation so an
// unsafe endpoint cannot leave a partially upgraded fleet. Each conflict retry
// fetches and validates the endpoint again before its image-only update.
//
// recorded maps RecordedEndpointKey to the ClusterIP that managed PVs already
// mount. Validating a Service against its own address would accept a Service
// that was deleted and recreated with a fresh ClusterIP while existing PVs still
// point at the old one, so an endpoint whose live address disagrees with its PVs
// fails preflight instead of being upgraded into a broken mount.
//
// It returns the endpoints it deliberately left alone because they had no
// available replica. Those keep their current image until the next leadership
// acquisition; the caller is expected to say so out loud.
func (e *Ensurer) ReconcileServerImages(ctx context.Context, recorded map[string]string) ([]string, error) {
	deployments, err := e.client.AppsV1().Deployments(e.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=local-rwx-server"})
	if err != nil {
		return nil, fmt.Errorf("list managed NFS server Deployments for image reconciliation: %w", err)
	}
	names := make([]string, 0, len(deployments.Items))
	for i := range deployments.Items {
		names = append(names, deployments.Items[i].Name)
	}
	sort.Strings(names)
	var validationErrors []error
	unavailable := map[string]bool{}
	for i := range deployments.Items {
		deployment := deployments.Items[i].DeepCopy()
		err := e.validateEndpointForImageUpgrade(ctx, deployment, recorded)
		if err == nil {
			continue
		}
		if isUnavailableEndpoint(err) {
			unavailable[deployment.Name] = true
			continue
		}
		validationErrors = append(validationErrors, fmt.Errorf("preflight NFS server Deployment %s before image reconciliation: %w", deployment.Name, err))
	}
	if err := errors.Join(validationErrors...); err != nil {
		return nil, err
	}

	skipped := make([]string, 0, len(unavailable))
	var reconciliationErrors []error
	for _, name := range names {
		if unavailable[name] {
			skipped = append(skipped, name)
			continue
		}
		err := e.reconcileServerImage(ctx, name, recorded)
		switch {
		case err == nil:
		case isUnavailableEndpoint(err):
			// It was available at preflight and is not now, so something is
			// rolling it out already. Leave it to the next leadership.
			skipped = append(skipped, name)
		default:
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("reconcile NFS server Deployment %s image to %s: %w", name, e.image, err))
		}
	}
	if err := errors.Join(reconciliationErrors...); err != nil {
		return nil, err
	}
	return skipped, nil
}

func isUnavailableEndpoint(err error) bool {
	var unavailable *unavailableEndpointError
	return errors.As(err, &unavailable)
}

func (e *Ensurer) reconcileServerImage(ctx context.Context, name string, recorded map[string]string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment, err := e.client.AppsV1().Deployments(e.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		beforeValidation := deployment.DeepCopy()
		if err := e.validateEndpointForImageUpgrade(ctx, deployment, recorded); err != nil {
			return err
		}
		migrated := !reflect.DeepEqual(beforeValidation.Spec, deployment.Spec)
		if deployment.Spec.Template.Spec.Containers[0].Image == e.image && !migrated {
			return nil
		}
		deployment.Spec.Template.Spec.Containers[0].Image = e.image
		_, err = e.client.AppsV1().Deployments(e.namespace).Update(ctx, deployment, metav1.UpdateOptions{})
		return err
	})
}

func (e *Ensurer) validateEndpointForImageUpgrade(ctx context.Context, deployment *appsv1.Deployment, recorded map[string]string) error {
	name := deployment.Name
	if deployment.DeletionTimestamp != nil {
		return fmt.Errorf("managed NFS server Deployment %s is being deleted; finish or cancel deletion before upgrading", name)
	}
	if !hasString(deployment.Finalizers, ResourceFinalizer) {
		return fmt.Errorf("refuse to upgrade NFS server Deployment %s without protection finalizer %s", name, ResourceFinalizer)
	}
	containers := deployment.Spec.Template.Spec.Containers
	if len(containers) != 1 || containers[0].Name != "server" || containers[0].Image == "" {
		return fmt.Errorf("refuse to upgrade NFS server Deployment %s with unexpected container shape", name)
	}
	mode := deployment.Annotations[annotationMode]
	if mode == "" {
		mode = "shared"
	}
	switch mode {
	case "shared":
		return e.validateSharedEndpointForImageUpgrade(ctx, deployment, recorded)
	case "dedicated":
		return e.validateDedicatedEndpointForImageUpgrade(ctx, deployment, recorded)
	default:
		return fmt.Errorf("refuse to upgrade NFS server Deployment %s with unknown mode %q", name, mode)
	}
}

func (e *Ensurer) validateSharedEndpointForImageUpgrade(ctx context.Context, deployment *appsv1.Deployment, recorded map[string]string) error {
	nodeName := deployment.Annotations[AnnotationNode]
	hostPath := deployment.Annotations[AnnotationPath]
	rootSquash, err := canonicalBoolAnnotation(deployment.Annotations[AnnotationSquash])
	if err != nil || nodeName == "" || hostPath == "" || deployment.Name != ServerName(nodeName) {
		return fmt.Errorf("shared Deployment %s has invalid immutable identity annotations", deployment.Name)
	}
	if err := prepareSharedDeploymentForImageUpgrade(deployment, nodeName, hostPath, rootSquash); err != nil {
		return err
	}
	svc, err := e.client.CoreV1().Services(e.namespace).Get(ctx, deployment.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get shared Service %s before image upgrade: %w", deployment.Name, err)
	}
	expectedIP, err := expectedEndpointIP(recorded, RecordedEndpointKey("shared", nodeName), svc.Spec.ClusterIP, deployment.Name)
	if err != nil {
		return err
	}
	if err := validateService(svc, nodeName, hostPath, rootSquash, expectedIP); err != nil {
		return err
	}
	pdb, err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Get(ctx, deployment.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get shared PDB %s before image upgrade: %w", deployment.Name, err)
	}
	return validatePDB(pdb, deployment.Name)
}

func prepareSharedDeploymentForImageUpgrade(deployment *appsv1.Deployment, nodeName, hostPath string, rootSquash bool) error {
	currentErr := validateDeployment(deployment, nodeName, hostPath, rootSquash)
	if currentErr == nil {
		return nil
	}
	if len(deployment.Spec.Template.Spec.Containers) != 1 {
		return currentErr
	}
	container := &deployment.Spec.Template.Spec.Containers[0]
	resources := container.Resources
	if container.ReadinessProbe != nil || len(resources.Limits) != 0 || len(resources.Requests) != 0 || len(resources.Claims) != 0 {
		return currentErr
	}
	// v0.1.0 had the same immutable identity and security contract but omitted
	// these two safety fields. Validate a fully upgraded in-memory copy before
	// the single API update that adds them and changes the image.
	candidate := deployment.DeepCopy()
	candidateContainer := &candidate.Spec.Template.Spec.Containers[0]
	candidateContainer.ReadinessProbe = serverReadinessProbe()
	candidateContainer.Resources = serverResourceRequirements()
	if err := validateDeployment(candidate, nodeName, hostPath, rootSquash); err != nil {
		return fmt.Errorf("endpoint is neither current-safe nor the exact v0.1.0 upgrade shape: %w", currentErr)
	}
	container.ReadinessProbe = candidateContainer.ReadinessProbe.DeepCopy()
	container.Resources = *candidateContainer.Resources.DeepCopy()
	return nil
}

func (e *Ensurer) validateDedicatedEndpointForImageUpgrade(ctx context.Context, deployment *appsv1.Deployment, recorded map[string]string) error {
	pvName := deployment.Annotations[annotationDedicatedPV]
	nodeName := deployment.Annotations[AnnotationNode]
	rootPath := deployment.Annotations[AnnotationPath]
	rootSquash, err := canonicalBoolAnnotation(deployment.Annotations[AnnotationSquash])
	if err != nil || pvName == "" || nodeName == "" || rootPath == "" || deployment.Name != DedicatedName(pvName) {
		return fmt.Errorf("dedicated Deployment %s has invalid immutable identity annotations", deployment.Name)
	}
	fsid, err := strconv.ParseUint(deployment.Annotations[annotationDedicatedFSID], 10, 16)
	if err != nil || uint16(fsid) != DedicatedFSID(types.UID(pvName)) {
		return fmt.Errorf("dedicated Deployment %s has invalid stable FSID annotation", deployment.Name)
	}
	validator := *e
	validator.image = deployment.Spec.Template.Spec.Containers[0].Image
	validator.validateOnly = true
	labels := dedicatedLabels(deployment.Name, pvName)
	annotations := map[string]string{
		AnnotationNode:          nodeName,
		AnnotationPath:          rootPath,
		AnnotationSquash:        strconv.FormatBool(rootSquash),
		annotationMode:          "dedicated",
		annotationDedicatedPV:   pvName,
		annotationDedicatedFSID: strconv.FormatUint(fsid, 10),
	}
	svc, _, err := validator.ensureDedicatedService(ctx, deployment.Name, labels, annotations)
	if err != nil {
		return err
	}
	if svc != nil {
		if _, err := expectedEndpointIP(recorded, RecordedEndpointKey("dedicated", pvName), svc.Spec.ClusterIP, deployment.Name); err != nil {
			return err
		}
	}
	if _, err := validator.ensureDedicatedDeployment(ctx, deployment.Name, labels, annotations, nodeName, dedicatedHostPath(rootPath, pvName), rootSquash, uint16(fsid)); err != nil {
		return err
	}
	if deployment.Status.AvailableReplicas < 1 {
		return &unavailableEndpointError{name: deployment.Name}
	}
	if _, err := validator.ensureDedicatedPDB(ctx, deployment.Name, labels); err != nil {
		return err
	}
	if _, err := validator.ensureNetworkPolicy(ctx, deployment.Name, labels, "dedicated"); err != nil {
		return err
	}
	return nil
}

// expectedEndpointIP fails closed when the live Service address disagrees with
// the immutable address managed PVs already mount. An endpoint no PV references
// has nothing to strand, so its own address is authoritative.
func expectedEndpointIP(recorded map[string]string, key, liveClusterIP, name string) (string, error) {
	pvIP, found := recorded[key]
	if !found {
		return liveClusterIP, nil
	}
	if pvIP != liveClusterIP {
		return "", fmt.Errorf("endpoint %s serves ClusterIP %s but its managed PVs mount the immutable address %s; the Service was recreated with a new address, so restore it with --recover before upgrading rather than upgrading into a broken mount", name, liveClusterIP, pvIP)
	}
	return pvIP, nil
}

func canonicalBoolAnnotation(raw string) (bool, error) {
	value, err := strconv.ParseBool(raw)
	if err != nil || strconv.FormatBool(value) != raw {
		return false, fmt.Errorf("expected canonical boolean annotation, got %q", raw)
	}
	return value, nil
}
