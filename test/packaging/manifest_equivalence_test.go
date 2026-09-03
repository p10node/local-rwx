package packaging_test

import (
	"bufio"
	"bytes"
	"crypto/sha1"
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
	cmd := exec.Command(helm, "template", "local-rwx", filepath.Join(root, "charts/local-rwx"), "--kube-version", "v1.35.0")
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
		"previous_commit=" + previousReleaseCommit,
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
	assertFixtureMatchesHistoricalCommit(t, root)
}

// previousReleaseCommit is the v0.1.0 source the upgrade scenario installs from.
const previousReleaseCommit = "2a65cb42ece588705390949214af0385d6fdc128"

// historicalBlobs are the git blob object ids that the tree at
// previousReleaseCommit references under charts/local-rwx. A blob id is
// sha1("blob <length>\x00" + content), so recomputing it from a vendored file
// proves those bytes are exactly that object's bytes even in a shallow clone.
// Where the commit is reachable the test also proves the tree really references
// these ids, which is what ties the fixture to that commit rather than to a
// hash the fixture declared about itself.
var historicalBlobs = map[string]string{
	".helmignore":            "0a5311ec3f7d0b48ba8d7f59fae7a26b0cd6defe",
	"Chart.yaml":             "66af6319eb6e8aae8e4e020a831aad927960be99",
	"files/install.tpl":      "15a7dedc245d585dbf4e17f67e8b5ab68c6c5239",
	"templates/NOTES.txt":    "bb4a9f155609a3407a566739a0037b8cc185f016",
	"templates/install.yaml": "cb332157051907e79f624f49404f956453d1bd9f",
	"values.yaml":            "eafbb80b974e935d29ca5060b9e3ea669dab1be0",
}

func assertFixtureMatchesHistoricalCommit(t *testing.T, root string) {
	t.Helper()
	fixtureRoot := filepath.Join(root, "test/packaging/fixtures/chart-v0.1.0")
	for name, want := range historicalBlobs {
		contents, err := os.ReadFile(filepath.Join(fixtureRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := gitBlobID(contents); got != want {
			t.Fatalf("vendored N-1 fixture %s is blob %s, want the historical blob %s from commit %s", name, got, want, previousReleaseCommit)
		}
	}

	tree, err := gitTreeBlobs(root, previousReleaseCommit, "charts/local-rwx")
	if err != nil {
		// A shallow clone or a source tarball cannot reach the commit. The blob
		// ids above still pin the exact bytes; CI checks out full history so the
		// tie to the commit is proven there.
		t.Logf("skipping the commit-tree half of the provenance check: %v", err)
		return
	}
	if !reflect.DeepEqual(tree, historicalBlobs) {
		t.Fatalf("commit %s references %v under charts/local-rwx, but the fixture pins %v", previousReleaseCommit, tree, historicalBlobs)
	}
}

func gitBlobID(contents []byte) string {
	digest := sha1.New()
	// hash.Hash never reports a write error.
	_, _ = fmt.Fprintf(digest, "blob %d%c", len(contents), 0)
	_, _ = digest.Write(contents)
	return fmt.Sprintf("%x", digest.Sum(nil))
}

// gitTreeBlobs lists the blob ids a commit's tree references under prefix,
// keyed by the path relative to that prefix.
func gitTreeBlobs(root, commit, prefix string) (map[string]string, error) {
	command := exec.Command("git", "-C", root, "ls-tree", "-r", commit, "--", prefix)
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s: %w", commit, err)
	}
	blobs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if line == "" {
			continue
		}
		meta, path, found := strings.Cut(line, "\t")
		if !found {
			return nil, fmt.Errorf("unexpected git ls-tree line %q", line)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("unexpected git ls-tree entry %q", line)
		}
		blobs[strings.TrimPrefix(path, prefix+"/")] = fields[2]
	}
	if len(blobs) == 0 {
		return nil, fmt.Errorf("commit %s has no blobs under %s", commit, prefix)
	}
	return blobs, nil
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
