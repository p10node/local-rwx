package packaging_test

import (
	"bufio"
	"bytes"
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
	want := decodeObjects(t, generated)
	got := decodeObjects(t, rendered)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default Helm objects differ from deploy/manifest/local-rwx.yaml\nhelm: %s\nmanifest: %s", objectSummary(got), objectSummary(want))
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
