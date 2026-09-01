package provisioner

import (
	"context"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type JobDirectoryManager struct {
	client       kubernetes.Interface
	namespace    string
	image        string
	pollInterval time.Duration
	timeout      time.Duration
}

func NewJobDirectoryManager(client kubernetes.Interface, namespace, image string) *JobDirectoryManager {
	return &JobDirectoryManager{client: client, namespace: namespace, image: image, pollInterval: time.Second, timeout: 2 * time.Minute}
}

func (m *JobDirectoryManager) Ensure(ctx context.Context, operation, nodeName, rootPath, pvcUID string) error {
	path := "/data/shared/pvc-" + safeName(pvcUID)
	return m.run(ctx, operation+"-mkdir", nodeName, rootPath, []string{"set -eu; mkdir -p -- \"$1\"; chmod 0777 -- \"$1\"", path})
}

func (m *JobDirectoryManager) Delete(ctx context.Context, operation, nodeName, rootPath, pvcUID, archiveName string, archive bool) error {
	source := "/data/shared/pvc-" + safeName(pvcUID)
	if archive {
		destination := "/data/" + safeName(archiveName)
		return m.run(ctx, operation+"-archive", nodeName, rootPath, []string{"set -eu; if [ -e \"$1\" ]; then test ! -e \"$2\"; mv -- \"$1\" \"$2\"; fi", source, destination})
	}
	return m.run(ctx, operation+"-remove", nodeName, rootPath, []string{"set -eu; rm -rf -- \"$1\"", source})
}

func (m *JobDirectoryManager) run(ctx context.Context, rawName, nodeName, rootPath string, commandArgs []string) error {
	name := safeName(rawName)
	if len(name) > 63 {
		name = name[:63]
	}
	jobs := m.client.BatchV1().Jobs(m.namespace)
	job, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		backoff := int32(1)
		ttl := int32(600)
		typeDir := corev1.HostPathDirectoryOrCreate
		privileged, escalation := false, false
		job = &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.namespace, Labels: map[string]string{"app.kubernetes.io/name": "local-rwx-directory-operation"}}, Spec: batchv1.JobSpec{BackoffLimit: &backoff, TTLSecondsAfterFinished: &ttl, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/name": "local-rwx-directory-operation"}}, Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, NodeName: nodeName, PriorityClassName: "system-cluster-critical", Containers: []corev1.Container{{Name: "directory", Image: m.image, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"/bin/sh", "-c", commandArgs[0], "--"}, Args: commandArgs[1:], SecurityContext: &corev1.SecurityContext{Privileged: &privileged, AllowPrivilegeEscalation: &escalation, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}}, Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: rootPath, Type: &typeDir}}}}}}}}
		job, err = jobs.Create(ctx, job, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("create directory operation Job %s: %w", name, err)
	}
	if job.Status.Failed > 0 && job.Status.Active == 0 {
		propagation := metav1.DeletePropagationBackground
		if err := jobs.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("remove failed directory Job %s so the PVC operation can retry: %w", name, err)
		}
		return fmt.Errorf("removed failed directory Job %s; correct the node path or permissions and retry the PVC operation", name)
	}
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	timer := time.NewTimer(m.timeout)
	defer timer.Stop()
	for {
		if job.Status.Succeeded > 0 {
			return nil
		}
		if job.Status.Failed > 0 && job.Status.Active == 0 {
			return fmt.Errorf("directory operation Job %s failed; inspect kubectl logs -n %s job/%s", name, m.namespace, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("directory operation Job %s timed out; inspect kubectl describe job -n %s %s", name, m.namespace, name)
		case <-ticker.C:
			job, err = jobs.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("watch directory operation Job %s: %w", name, err)
			}
		}
	}
}
