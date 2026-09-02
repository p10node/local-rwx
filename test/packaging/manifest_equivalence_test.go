package packaging_test

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestHelmDefaultsMatchGeneratedManifest(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	root := repositoryRoot(t)
	cmd := exec.Command(helm, "template", "local-rwx", filepath.Join(root, "charts/local-rwx"))
	rendered, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, rendered)
	}
	generated, err := os.ReadFile(filepath.Join(root, "deploy/manifest/local-rwx.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	assertObjectsEqual(t, "default Helm", rendered, generated)
}

func TestKustomizeDefaultsMatchGeneratedManifest(t *testing.T) {
	kustomize, err := exec.LookPath("kustomize")
	if err != nil {
		t.Skip("kustomize is not installed")
	}
	root := repositoryRoot(t)
	cmd := exec.Command(kustomize, "build", filepath.Join(root, "deploy/kustomize"))
	rendered, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("kustomize build: %v\n%s", err, rendered)
	}
	generated, err := os.ReadFile(filepath.Join(root, "deploy/manifest/local-rwx.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	assertObjectsEqual(t, "default Kustomize", rendered, generated)
}

func TestAcceptanceHarnessIsFailClosedAndPinsRealPreviousRelease(t *testing.T) {
	root := repositoryRoot(t)
	harness, err := os.ReadFile(filepath.Join(root, "test/packaging/acceptance.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(harness)
	for _, required := range []string{
		"cleanup() (",
		"*e*) echo \"HARNESS_FAIL_CLOSED_PASS\"",
		"previous_commit=2a65cb42ece588705390949214af0385d6fdc128",
		"helm install local-rwx \"$root/test/packaging/fixtures/chart-v0.1.0\"",
		"git -C \"$root\" archive \"$previous_commit\"",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("acceptance harness is missing fail-closed/N-1 invariant %q", required)
		}
	}
	chart, err := os.ReadFile(filepath.Join(root, "test/packaging/fixtures/chart-v0.1.0/Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(chart), "version: 0.1.0") || !strings.Contains(string(chart), "appVersion: \"0.1.0\"") {
		t.Fatal("vendored N-1 chart fixture is not version/appVersion 0.1.0")
	}
	fixtureHashes := map[string]string{
		".helmignore":            "709d27034fa97901e5c24c80bd13fda1aecfe9e567b00a7dde2f2b0d60d38696",
		"Chart.yaml":             "06de587540e326aa14a2911173c295292c99cf69e60f570aea655fa80cff399b",
		"files/install.tpl":      "fecad3f8615f5c7429656a1f0099373e138e8eacb823259c9ac0eadfefefd679",
		"templates/NOTES.txt":    "18d7b448b6ed783aa7332bcda84c40cb4a9a892f75d9dda5e1b4e0f9c1ed37d3",
		"templates/install.yaml": "84e6021b6e093c7ea629ec302d2e9a21074db53b453ec42fe5669642d46eeb76",
		"values.yaml":            "dd38b472ccfc0bb18dbf7212b388ff7d6fa483b864ae99b22825a9e90fde9ae8",
	}
	for name, expected := range fixtureHashes {
		contents, err := os.ReadFile(filepath.Join(root, "test/packaging/fixtures/chart-v0.1.0", name))
		if err != nil {
			t.Fatal(err)
		}
		if actual := fmt.Sprintf("%x", sha256.Sum256(contents)); actual != expected {
			t.Fatalf("vendored N-1 fixture %s hash=%s, want pinned historical bytes %s", name, actual, expected)
		}
	}
}

func assertObjectsEqual(t *testing.T, source string, gotYAML, wantYAML []byte) {
	t.Helper()
	want := decodeObjects(t, wantYAML)
	got := decodeObjects(t, gotYAML)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s objects differ from deploy/manifest/local-rwx.yaml\nrendered: %s\nmanifest: %s", source, objectSummary(got), objectSummary(want))
	}
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test source")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
}

func decodeObjects(t *testing.T, data []byte) map[string]json.RawMessage {
	t.Helper()
	decoder := utilyaml.NewYAMLToJSONDecoder(bufio.NewReader(bytes.NewReader(data)))
	objects := map[string]json.RawMessage{}
	for {
		var object map[string]interface{}
		if err := decoder.Decode(&object); err != nil {
			if strings.Contains(err.Error(), "EOF") {
				break
			}
			t.Fatalf("decode YAML: %v", err)
		}
		if len(object) == 0 {
			continue
		}
		metadata, _ := object["metadata"].(map[string]interface{})
		key := fmt.Sprintf("%s/%s/%s", object["kind"], metadata["namespace"], metadata["name"])
		encoded, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := objects[key]; exists {
			t.Fatalf("duplicate object %s", key)
		}
		objects[key] = encoded
	}
	return objects
}

func objectSummary(objects map[string]json.RawMessage) string {
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

// TestAgentHoldsNoClusterScopedWriteOrHostRoot locks in the least-privilege node
// agent. RBAC cannot scope a Node write to the writer's own Node, so any cluster
// -wide write verb on nodes would let a compromised agent pod taint, label, or
// cordon every Node; mounting host / would expose /var/lib/kubelet, which holds
// every Secret mounted on that node.
func TestAgentHoldsNoClusterScopedWriteOrHostRoot(t *testing.T) {
	root := repositoryRoot(t)
	manifest, err := os.ReadFile(filepath.Join(root, "deploy/manifest/local-rwx.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	objects := decodeObjects(t, manifest)

	// decodeObjects renders the nil namespace of a cluster-scoped object through
	// %s, so match on the kind and name rather than that formatting artifact.
	var clusterRole json.RawMessage
	for key, object := range objects {
		if strings.HasPrefix(key, "ClusterRole/") && strings.HasSuffix(key, "/local-rwx-agent") {
			clusterRole = object
			break
		}
	}
	if clusterRole == nil {
		t.Fatal("agent ClusterRole is missing from the generated manifest")
	}
	var role struct {
		Rules []struct {
			Resources []string `json:"resources"`
			Verbs     []string `json:"verbs"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(clusterRole, &role); err != nil {
		t.Fatal(err)
	}
	writeVerbs := map[string]bool{"create": true, "update": true, "patch": true, "delete": true, "deletecollection": true}
	for _, rule := range role.Rules {
		for _, resource := range rule.Resources {
			if resource != "nodes" {
				continue
			}
			for _, verb := range rule.Verbs {
				if writeVerbs[verb] || verb == "*" {
					t.Fatalf("agent ClusterRole grants %q on nodes; telemetry must go to its namespaced lease instead", verb)
				}
			}
		}
	}

	daemonSet, found := objects["DaemonSet/local-rwx-server/local-rwx-agent"]
	if !found {
		t.Fatal("agent DaemonSet is missing from the generated manifest")
	}
	var agent struct {
		Spec struct {
			Template struct {
				Spec struct {
					Volumes []struct {
						Name     string `json:"name"`
						HostPath *struct {
							Path string `json:"path"`
						} `json:"hostPath"`
					} `json:"volumes"`
					Containers []struct {
						VolumeMounts []struct {
							Name     string `json:"name"`
							ReadOnly bool   `json:"readOnly"`
						} `json:"volumeMounts"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(daemonSet, &agent); err != nil {
		t.Fatal(err)
	}
	pod := agent.Spec.Template.Spec
	readOnly := map[string]bool{}
	for _, container := range pod.Containers {
		for _, mount := range container.VolumeMounts {
			readOnly[mount.Name] = mount.ReadOnly
		}
	}
	for _, volume := range pod.Volumes {
		if volume.HostPath == nil {
			continue
		}
		if volume.HostPath.Path == "/" {
			t.Fatal("agent mounts host /; mount only the preflight paths it reads")
		}
		if !readOnly[volume.Name] {
			t.Fatalf("agent host mount %q (%s) is writable; every host mount must be read-only", volume.Name, volume.HostPath.Path)
		}
	}
}
