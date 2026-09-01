package nfs

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestDedicatedServerUsesPerPVEndpointAndStableFSID(t *testing.T) {
	client := fakeWithServiceIPs()
	ensurer := NewEnsurer(client, "local-rwx-server", "server:test")
	ip, fsid, err := ensurer.EnsureDedicated(context.Background(), "worker-a", "/data", true, "pvc-abc")
	if err != nil {
		t.Fatal(err)
	}
	if ip == "" || fsid == 0 || fsid != DedicatedFSID("pvc-abc") {
		t.Fatalf("ip=%q fsid=%d", ip, fsid)
	}
	name := DedicatedName("pvc-abc")
	dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Template.Spec.Containers[0].Env[1].Name != "LOCAL_RWX_FSID" {
		t.Fatalf("env=%#v", dep.Spec.Template.Spec.Containers[0].Env)
	}
	if dep.Spec.Template.Spec.Volumes[0].HostPath.Path != "/data/dedicated/pvc-abc" {
		t.Fatalf("path=%q", dep.Spec.Template.Spec.Volumes[0].HostPath.Path)
	}
	if err := ensurer.DeleteDedicated(context.Background(), "pvc-abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Services("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("dedicated Service remains")
	}
}

func TestDedicatedServerRetryCompletesPartialEndpointWithoutChangingClusterIP(t *testing.T) {
	client := fakeWithServiceIPs()
	ensurer := NewEnsurer(client, "local-rwx-server", "server:test")
	ip, _, err := ensurer.EnsureDedicated(context.Background(), "worker-a", "/data", true, "pvc-retry")
	if err != nil {
		t.Fatal(err)
	}
	name := DedicatedName("pvc-retry")
	if err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.NetworkingV1().NetworkPolicies("local-rwx-server").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	retriedIP, _, err := ensurer.EnsureDedicated(context.Background(), "worker-a", "/data", true, "pvc-retry")
	if err != nil {
		t.Fatal(err)
	}
	if retriedIP != ip {
		t.Fatalf("retry changed load-bearing ClusterIP from %s to %s", ip, retriedIP)
	}
	if _, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{}); err != nil {
		t.Fatalf("retry did not restore PDB: %v", err)
	}
	if _, err := client.NetworkingV1().NetworkPolicies("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{}); err != nil {
		t.Fatalf("retry did not restore NetworkPolicy: %v", err)
	}
}

func TestDedicatedEndpointsHaveDistinctNetworkPolicySelectors(t *testing.T) {
	client := fakeWithServiceIPs()
	ensurer := NewEnsurer(client, "local-rwx-server", "server:test")
	for _, pvName := range []string{"pvc-one", "pvc-two"} {
		if _, _, err := ensurer.EnsureDedicated(context.Background(), "worker-a", "/data", true, pvName); err != nil {
			t.Fatal(err)
		}
	}
	one, _ := client.NetworkingV1().NetworkPolicies("local-rwx-server").Get(context.Background(), DedicatedName("pvc-one"), metav1.GetOptions{})
	two, _ := client.NetworkingV1().NetworkPolicies("local-rwx-server").Get(context.Background(), DedicatedName("pvc-two"), metav1.GetOptions{})
	if one.Spec.PodSelector.MatchLabels["local-rwx.p10node.io/pv"] == two.Spec.PodSelector.MatchLabels["local-rwx.p10node.io/pv"] {
		t.Fatalf("dedicated NetworkPolicies share selector: one=%v two=%v", one.Spec.PodSelector.MatchLabels, two.Spec.PodSelector.MatchLabels)
	}
}

func TestEnsureServerCreatesLoadBearingPinnedResources(t *testing.T) {
	client := fakeWithServiceIPs()
	ensurer := NewEnsurer(client, "local-rwx-server", "server:test")
	ip, err := ensurer.Ensure(context.Background(), "worker-a", "/var/lib/local-rwx", true)
	if err != nil {
		t.Fatal(err)
	}
	if ip == "" {
		t.Fatal("Ensure returned empty ClusterIP")
	}
	name := ServerName("worker-a")
	svc, _ := client.CoreV1().Services("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{})
	if !contains(svc.Finalizers, ResourceFinalizer) || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 2049 || svc.Spec.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Fatalf("unsafe service: %#v", svc)
	}
	dep, _ := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{})
	assertDeploymentSafety(t, dep, "worker-a", "/var/lib/local-rwx")
	pdb, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil || pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 {
		t.Fatalf("PDB missing or unsafe: %#v, %v", pdb, err)
	}
}

func assertDeploymentSafety(t *testing.T, dep *appsv1.Deployment, nodeName, hostPath string) {
	t.Helper()
	if dep == nil || !contains(dep.Finalizers, ResourceFinalizer) {
		t.Fatalf("deployment finalizer missing: %#v", dep)
	}
	pod := dep.Spec.Template.Spec
	if pod.PriorityClassName != "system-cluster-critical" || pod.Affinity == nil || pod.Affinity.NodeAffinity == nil {
		t.Fatalf("pod is not protected/pinned: %#v", pod)
	}
	container := pod.Containers[0]
	if container.ReadinessProbe == nil || container.ReadinessProbe.TCPSocket == nil || container.ReadinessProbe.TCPSocket.Port.IntValue() != 2049 || container.LivenessProbe != nil {
		t.Fatalf("server probes = readiness %#v liveness %#v", container.ReadinessProbe, container.LivenessProbe)
	}
	if container.Resources.Requests.Memory().String() != "16Mi" || len(container.Resources.Limits) != 0 {
		t.Fatalf("server memory resources = %#v", container.Resources)
	}
	if container.SecurityContext == nil || container.SecurityContext.Privileged == nil || *container.SecurityContext.Privileged || container.SecurityContext.AllowPrivilegeEscalation == nil || *container.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("container privilege settings unsafe: %#v", container.SecurityContext)
	}
	gotCaps := container.SecurityContext.Capabilities.Add
	if len(gotCaps) != 2 || gotCaps[0] != "DAC_READ_SEARCH" || gotCaps[1] != "SYS_RESOURCE" {
		t.Fatalf("capabilities = %v", gotCaps)
	}
	for _, capability := range container.SecurityContext.Capabilities.Drop {
		if capability == "ALL" {
			t.Fatal("dropping all runtime-default capabilities breaks Ganesha VFS set_threadgroups under root squash")
		}
	}
	if pod.Volumes[0].HostPath == nil || pod.Volumes[0].HostPath.Path != hostPath {
		t.Fatalf("hostPath = %#v", pod.Volumes)
	}
}

func TestEnsureServerIsIdempotent(t *testing.T) {
	client, ensurer, first := establishedEndpoint(t)
	client.ClearActions()
	second, err := ensurer.Ensure(context.Background(), "worker-a", "/data", true)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("ClusterIP changed: %s -> %s", first, second)
	}
	assertNoMutatingActions(t, client)
}

func TestEnsureExistingServerDoesNotApplyImageDriftOnProvisioningPath(t *testing.T) {
	client, _, ip := establishedEndpointWithImage(t, "server:old")
	if err := NewEnsurer(client, "local-rwx-server", "server:new").Validate(context.Background(), "worker-a", "/data", true, ip); err != nil {
		t.Fatal(err)
	}
	dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "server:old" {
		t.Fatalf("existing server image=%q after PVC hot-path Validate, want server:old", got)
	}
}

func TestEnsureRejectsDriftedOrphanDeployment(t *testing.T) {
	client, ensurer, _ := establishedEndpoint(t)
	dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Volumes[0].HostPath.Path = "/wrong"
	if _, err := client.AppsV1().Deployments("local-rwx-server").Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ensurer.Ensure(context.Background(), "worker-a", "/data", true); err == nil {
		t.Fatal("Ensure accepted annotation-preserving orphan Deployment drift")
	}
}

func TestEnsureDoesNotRepairDriftedOrphanResources(t *testing.T) {
	tests := map[string]func(t *testing.T, client *fake.Clientset){
		"Service finalizer": func(t *testing.T, client *fake.Clientset) {
			svc, err := client.CoreV1().Services("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			svc.Finalizers = nil
			if _, err := client.CoreV1().Services("local-rwx-server").Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		},
		"PDB selector": func(t *testing.T, client *fake.Clientset) {
			pdb, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pdb.Spec.Selector.MatchLabels["unmatched"] = "true"
			if _, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Update(context.Background(), pdb, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, drift := range tests {
		t.Run(name, func(t *testing.T) {
			client, ensurer, _ := establishedEndpoint(t)
			drift(t, client)
			client.ClearActions()
			if _, err := ensurer.Ensure(context.Background(), "worker-a", "/data", true); err == nil || !strings.Contains(err.Error(), "--recover") {
				t.Fatalf("Ensure() error=%v, want actionable --recover error", err)
			}
			assertNoMutatingActions(t, client)
		})
	}
}

func TestEnsureDoesNotCompletePartialOrphanEndpoint(t *testing.T) {
	client, ensurer, _ := establishedEndpoint(t)
	name := ServerName("worker-a")
	if err := client.AppsV1().Deployments("local-rwx-server").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if _, err := ensurer.Ensure(context.Background(), "worker-a", "/data", true); err == nil || !strings.Contains(err.Error(), "--recover") {
		t.Fatalf("Ensure() error=%v, want actionable --recover error", err)
	}
	assertNoMutatingActions(t, client)
}

func TestEnsureDoesNotAdoptEndpointAppearingAfterPreflight(t *testing.T) {
	client := fakeWithServiceIPs()
	client.PrependReactor("create", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("Service appeared concurrently")
	})
	ensurer := NewEnsurer(client, "local-rwx-server", "server:test")
	if _, err := ensurer.Ensure(context.Background(), "worker-a", "/data", true); err == nil || !strings.Contains(err.Error(), "--recover") {
		t.Fatalf("Ensure() error=%v, want actionable --recover error", err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "create" && action.GetResource().Resource != "services" {
			t.Fatalf("Ensure created peer %s after concurrent Service appearance", action.GetResource().Resource)
		}
	}
}

func assertNoMutatingActions(t *testing.T, client *fake.Clientset) {
	t.Helper()
	for _, action := range client.Actions() {
		switch action.GetVerb() {
		case "create", "update", "patch", "delete", "deletecollection":
			t.Fatalf("Ensure performed mutating action %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
}

func TestValidateRejectsRemovedEndpointFinalizers(t *testing.T) {
	for _, resource := range []string{"service", "deployment"} {
		t.Run(resource, func(t *testing.T) {
			client, ensurer, ip := establishedEndpoint(t)
			name := ServerName("worker-a")
			if resource == "service" {
				svc, err := client.CoreV1().Services("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				svc.Finalizers = nil
				if _, err := client.CoreV1().Services("local-rwx-server").Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else {
				dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				dep.Finalizers = nil
				if _, err := client.AppsV1().Deployments("local-rwx-server").Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
				t.Fatalf("Validate accepted %s without protection finalizer", resource)
			}
		})
	}
}

func TestValidateRejectsPodTemplateCoordinateDrift(t *testing.T) {
	privileged := true
	unmaskedProc := corev1.UnmaskedProcMount
	tests := map[string]func(*appsv1.Deployment){
		"node affinity": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values[0] = "worker-b"
		},
		"host path": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Volumes[0].HostPath.Path = "/other"
		},
		"export mount": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath = "/wrong"
		},
		"root squash": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].Env[0].Value = "false"
		},
		"pod labels": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Labels["unmatched"] = "true"
		},
		"replica count": func(dep *appsv1.Deployment) {
			two := int32(2)
			dep.Spec.Replicas = &two
		},
		"capability drop all": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].SecurityContext.Capabilities.Drop = []corev1.Capability{"ALL"}
		},
		"privileged sidecar": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers = append(dep.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar:test", SecurityContext: &corev1.SecurityContext{Privileged: &privileged}})
		},
		"server command": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].Command = []string{"sleep"}
			dep.Spec.Template.Spec.Containers[0].Args = []string{"3600"}
		},
		"export subpath": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].VolumeMounts[0].SubPath = ".local-rwx"
		},
		"unmasked proc": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].SecurityContext.ProcMount = &unmaskedProc
		},
		"destructive lifecycle hook": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"/bin/sh", "-c", "rm -rf /export/shared"}}}}
		},
		"exec liveness probe": func(dep *appsv1.Deployment) {
			dep.Spec.Template.Spec.Containers[0].LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/bin/sh", "-c", "touch /export/probe"}}}}
		},
	}
	for name, drift := range tests {
		t.Run(name, func(t *testing.T) {
			client, ensurer, ip := establishedEndpoint(t)
			dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			drift(dep)
			if _, err := client.AppsV1().Deployments("local-rwx-server").Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
				t.Fatalf("Validate accepted drifted %s", name)
			}
		})
	}
}

func TestValidateRejectsUnavailableDeploymentAndUnsafePDB(t *testing.T) {
	t.Run("unavailable deployment", func(t *testing.T) {
		client, ensurer, ip := establishedEndpoint(t)
		dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		dep.Status.AvailableReplicas = 0
		if _, err := client.AppsV1().Deployments("local-rwx-server").UpdateStatus(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
			t.Fatal("Validate accepted unavailable server Deployment")
		}
	})
	t.Run("unsafe PDB", func(t *testing.T) {
		client, ensurer, ip := establishedEndpoint(t)
		pdb, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		zero := intstr.FromInt32(0)
		pdb.Spec.MinAvailable = &zero
		if _, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Update(context.Background(), pdb, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
			t.Fatal("Validate accepted unsafe PodDisruptionBudget")
		}
	})
}

func TestValidateRejectsUnmatchedEndpointSelectors(t *testing.T) {
	t.Run("Service", func(t *testing.T) {
		client, ensurer, ip := establishedEndpoint(t)
		svc, err := client.CoreV1().Services("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		svc.Spec.Selector["unmatched"] = "true"
		if _, err := client.CoreV1().Services("local-rwx-server").Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
			t.Fatal("Validate accepted Service selector that matches no server pod")
		}
	})
	t.Run("PDB", func(t *testing.T) {
		client, ensurer, ip := establishedEndpoint(t)
		pdb, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pdb.Spec.Selector.MatchLabels["unmatched"] = "true"
		if _, err := client.PolicyV1().PodDisruptionBudgets("local-rwx-server").Update(context.Background(), pdb, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
			t.Fatal("Validate accepted PDB selector that matches no server pod")
		}
	})
}

func TestValidateRejectsServiceExposureDrift(t *testing.T) {
	client, ensurer, ip := establishedEndpoint(t)
	svc, err := client.CoreV1().Services("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc.Spec.Type = corev1.ServiceTypeNodePort
	svc.Spec.Ports[0].NodePort = 32049
	if _, err := client.CoreV1().Services("local-rwx-server").Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ensurer.Validate(context.Background(), "worker-a", "/data", true, ip); err == nil {
		t.Fatal("Validate accepted NodePort drift that broadens NFS exposure")
	}
}

func establishedEndpoint(t *testing.T) (*fake.Clientset, *Ensurer, string) {
	return establishedEndpointWithImage(t, "server:test")
}

func establishedEndpointWithImage(t *testing.T, image string) (*fake.Clientset, *Ensurer, string) {
	t.Helper()
	client := fakeWithServiceIPs()
	ensurer := NewEnsurer(client, "local-rwx-server", image)
	ip, err := ensurer.Ensure(context.Background(), "worker-a", "/data", true)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := client.AppsV1().Deployments("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Status.AvailableReplicas = 1
	if _, err := client.AppsV1().Deployments("local-rwx-server").UpdateStatus(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return client, ensurer, ip
}

func TestRecoverServerPinsTheRecordedClusterIP(t *testing.T) {
	client := fakeWithServiceIPs()
	ensurer := NewEnsurer(client, "local-rwx-server", "server:test")

	ip, err := ensurer.Recover(context.Background(), "worker-a", "/data", true, "10.96.9.9")
	if err != nil {
		t.Fatal(err)
	}
	if ip != "10.96.9.9" {
		t.Fatalf("Recover() ClusterIP = %q, want recorded address", ip)
	}
	svc, err := client.CoreV1().Services("local-rwx-server").Get(context.Background(), ServerName("worker-a"), metav1.GetOptions{})
	if err != nil || svc.Spec.ClusterIP != "10.96.9.9" {
		t.Fatalf("recovered Service = %#v, %v", svc, err)
	}
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

var _ = policyv1.PodDisruptionBudget{}

func fakeWithServiceIPs() *fake.Clientset {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "services", func(action clienttesting.Action) (bool, runtime.Object, error) {
		create := action.(clienttesting.CreateAction)
		svc := create.GetObject().(*corev1.Service).DeepCopy()
		if svc.Spec.ClusterIP == "" {
			svc.Spec.ClusterIP = "10.96.1.44"
		}
		if err := client.Tracker().Create(corev1.SchemeGroupVersion.WithResource("services"), svc, svc.Namespace); err != nil {
			return true, nil, err
		}
		return true, svc, nil
	})
	return client
}
