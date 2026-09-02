package nfs

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AnnotationIdleSince         = "local-rwx.p10node.io/idle-since"
	AnnotationProvisioningSince = "local-rwx.p10node.io/provisioning-since"
	annotationMode              = "local-rwx.p10node.io/mode"
	annotationOwner             = "local-rwx.p10node.io/provisioner"
	provisionerName             = "local-rwx.p10node.io/provisioner"
)

// GarbageCollectShared removes a per-node shared endpoint only after no managed
// shared PV has referenced its node for the full grace period. Dedicated
// endpoints are deleted with their PV and are excluded here.
func (e *Ensurer) GarbageCollectShared(ctx context.Context, grace time.Duration, now time.Time) error {
	if grace <= 0 {
		return fmt.Errorf("shared server GC grace must be positive")
	}
	activeNodes, err := e.activeSharedNodes(ctx)
	if err != nil {
		return err
	}
	services, err := e.client.CoreV1().Services(e.namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=local-rwx-server"})
	if err != nil {
		return fmt.Errorf("list shared NFS Services: %w", err)
	}
	for i := range services.Items {
		svc := &services.Items[i]
		if svc.Annotations[annotationMode] == "dedicated" {
			continue
		}
		node := svc.Annotations[AnnotationNode]
		if activeNodes[node] {
			if svc.Annotations[AnnotationIdleSince] != "" || svc.Annotations[AnnotationProvisioningSince] != "" {
				delete(svc.Annotations, AnnotationIdleSince)
				delete(svc.Annotations, AnnotationProvisioningSince)
				if _, err := e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
					return fmt.Errorf("clear active shared Service lifecycle markers %s: %w", svc.Name, err)
				}
			}
			continue
		}
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		if rawLease := svc.Annotations[AnnotationProvisioningSince]; rawLease != "" {
			leaseStarted, err := time.Parse(time.RFC3339Nano, rawLease)
			if err != nil {
				return fmt.Errorf("service %s has invalid provisioning timestamp: %w", svc.Name, err)
			}
			if leaseStarted.After(now) {
				return fmt.Errorf("service %s has provisioning timestamp in the future; repair clock skew before GC", svc.Name)
			}
			if now.Sub(leaseStarted) < grace {
				continue
			}
			delete(svc.Annotations, AnnotationProvisioningSince)
			svc.Annotations[AnnotationIdleSince] = now.UTC().Format(time.RFC3339Nano)
			if _, err := e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
				return fmt.Errorf("expire shared Service provisioning lease %s: %w", svc.Name, err)
			}
			continue
		}
		if svc.Annotations[AnnotationIdleSince] == "" {
			svc.Annotations[AnnotationIdleSince] = now.UTC().Format(time.RFC3339Nano)
			if _, err := e.client.CoreV1().Services(e.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
				return fmt.Errorf("mark shared Service %s idle: %w", svc.Name, err)
			}
			continue
		}
		idleSince, err := time.Parse(time.RFC3339Nano, svc.Annotations[AnnotationIdleSince])
		if err != nil {
			return fmt.Errorf("service %s has invalid idle timestamp: %w", svc.Name, err)
		}
		if now.Sub(idleSince) < grace {
			continue
		}
		// Close the list/delete window: a PV may have appeared after the first
		// snapshot. Provisioning also renews the Service lease before returning;
		// the exact-resourceVersion finalizer update below conflicts with that
		// renewal, so only one side can cross the destructive boundary.
		activeNow, err := e.activeSharedNodes(ctx)
		if err != nil {
			return err
		}
		if activeNow[node] {
			continue
		}
		_, deleteErr := e.deleteSharedEndpoint(ctx, svc)
		if deleteErr != nil {
			return deleteErr
		}
	}
	return nil
}

func (e *Ensurer) activeSharedNodes(ctx context.Context) (map[string]bool, error) {
	volumes, err := e.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list managed PVs for shared server GC: %w", err)
	}
	active := map[string]bool{}
	for i := range volumes.Items {
		annotations := volumes.Items[i].Annotations
		if annotations[annotationOwner] != provisionerName {
			continue
		}
		mode := annotations[annotationMode]
		if mode == "" {
			mode = "shared"
		}
		if mode == "shared" && annotations[AnnotationNode] != "" {
			active[annotations[AnnotationNode]] = true
		}
	}
	return active, nil
}

func (e *Ensurer) deleteSharedEndpoint(ctx context.Context, svc *corev1.Service) (bool, error) {
	name := svc.Name
	fenced := svc.DeepCopy()
	if !hasString(fenced.Finalizers, ResourceFinalizer) {
		return false, fmt.Errorf("refuse to delete idle shared Service %s without protection finalizer %s", name, ResourceFinalizer)
	}
	fenced.Finalizers = removeString(fenced.Finalizers, ResourceFinalizer)
	if _, err := e.client.CoreV1().Services(e.namespace).Update(ctx, fenced, metav1.UpdateOptions{}); apierrors.IsConflict(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("fence idle shared Service %s deletion: %w", name, err)
	}
	if err := e.client.CoreV1().Services(e.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("delete idle shared Service %s: %w", name, err)
	}
	if err := e.removeDeploymentFinalizerAndDelete(ctx, name); err != nil {
		return false, fmt.Errorf("delete idle shared Deployment %s: %w", name, err)
	}
	if err := e.client.PolicyV1().PodDisruptionBudgets(e.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("delete idle shared PDB %s: %w", name, err)
	}
	return true, nil
}
