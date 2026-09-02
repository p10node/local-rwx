package packaging_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runGuard executes the Gate E guard against a fixture tree and returns its
// combined output plus whether it exited zero.
func runGuard(t *testing.T, tree string) (string, bool) {
	t.Helper()
	guard := filepath.Join(repositoryRoot(t), "hack/gate-e-guard.sh")
	command := exec.Command(guard)
	command.Env = append(os.Environ(), "GATE_E_ROOT="+tree, "GATE_E_EVIDENCE="+filepath.Join(tree, "docs/benchmarks.md"))
	output, err := command.CombinedOutput()
	return string(output), err == nil
}

// writeEvidenceTree lays out a complete, passing Gate E evidence tree, then
// applies edits to the evidence file so one invariant at a time can be broken.
func writeEvidenceTree(t *testing.T, hardware string, mutate func(t *testing.T, tree string, fields map[string]string)) string {
	t.Helper()
	tree := t.TempDir()
	for _, dir := range []string{"docs", "hack"} {
		if err := os.MkdirAll(filepath.Join(tree, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	results := []byte("op,p50_us,p99_us\nread-cold-remote,214,880\n")
	if err := os.WriteFile(filepath.Join(tree, "docs/benchmarks.csv"), results, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "hack/benchmark.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{
		"GATE_E_HARDWARE":       hardware,
		"GATE_E_RESULTS":        "docs/benchmarks.csv",
		"GATE_E_RESULTS_SHA256": fmt.Sprintf("%x", sha256.Sum256(results)),
		"GATE_E_REPRODUCE":      "hack/benchmark.sh",
	}
	if mutate != nil {
		mutate(t, tree, fields)
	}
	body := "# Benchmarks\n\n"
	for _, key := range []string{"GATE_E_HARDWARE", "GATE_E_RESULTS", "GATE_E_RESULTS_SHA256", "GATE_E_REPRODUCE"} {
		if value, present := fields[key]; present {
			body += key + ": " + value + "\n"
		}
	}
	if err := os.WriteFile(filepath.Join(tree, "docs/benchmarks.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestGateEGuardAcceptsCompleteOwnerEvidence(t *testing.T) {
	tree := writeEvidenceTree(t, "3 physical nodes, Ryzen 7 5800X, NVMe, 10GbE", nil)
	output, ok := runGuard(t, tree)
	if !ok {
		t.Fatalf("complete owner evidence was rejected: %s", output)
	}
	if !strings.Contains(output, "GATE_E_OWNER_EVIDENCE_PASS") {
		t.Fatalf("output=%q, want the pass marker", output)
	}
}

func TestGateEGuardFailsClosedWithoutEvidence(t *testing.T) {
	tree := t.TempDir()
	output, ok := runGuard(t, tree)
	if ok {
		t.Fatal("a release with no Gate E evidence at all must be refused")
	}
	if !strings.Contains(output, "GATE_E_BLOCKED") {
		t.Fatalf("output=%q, want a GATE_E_BLOCKED refusal", output)
	}
}

func TestGateEGuardRejectsUnmeasuredOrUnderpoweredHardware(t *testing.T) {
	for _, hardware := range []string{
		"TBD",
		"3-node kind cluster on a laptop",
		"3 nodes, minikube",
		"simulated 5 physical nodes",
		"2 physical nodes, NVMe, 10GbE",
		"NVMe, 10GbE",
	} {
		t.Run(hardware, func(t *testing.T) {
			output, ok := runGuard(t, writeEvidenceTree(t, hardware, nil))
			if ok {
				t.Fatalf("hardware %q was accepted as authorized physical evidence", hardware)
			}
			if !strings.Contains(output, "GATE_E_BLOCKED") {
				t.Fatalf("output=%q, want a GATE_E_BLOCKED refusal", output)
			}
		})
	}
}

func TestGateEGuardRejectsBrokenEvidenceReferences(t *testing.T) {
	good := "3 physical nodes, Ryzen 7 5800X, NVMe, 10GbE"
	// A mutator that silently failed would leave the evidence intact and turn a
	// refusal test into a pass, so each one asserts its own edit landed.
	cases := map[string]func(t *testing.T, tree string, fields map[string]string){
		"missing results file": func(t *testing.T, tree string, _ map[string]string) {
			if err := os.Remove(filepath.Join(tree, "docs/benchmarks.csv")); err != nil {
				t.Fatal(err)
			}
		},
		"missing reproduce script": func(t *testing.T, tree string, _ map[string]string) {
			if err := os.Remove(filepath.Join(tree, "hack/benchmark.sh")); err != nil {
				t.Fatal(err)
			}
		},
		"reproduce not executable": func(t *testing.T, tree string, _ map[string]string) {
			if err := os.Chmod(filepath.Join(tree, "hack/benchmark.sh"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"checksum does not match": func(_ *testing.T, _ string, fields map[string]string) {
			fields["GATE_E_RESULTS_SHA256"] = strings.Repeat("0", 64)
		},
		"results escape the tree": func(_ *testing.T, _ string, fields map[string]string) {
			fields["GATE_E_RESULTS"] = "../../../etc/hosts"
		},
		"absolute results path": func(_ *testing.T, _ string, fields map[string]string) {
			fields["GATE_E_RESULTS"] = "/etc/hosts"
		},
		"no reproduce line": func(_ *testing.T, _ string, fields map[string]string) {
			delete(fields, "GATE_E_REPRODUCE")
		},
		"no checksum line": func(_ *testing.T, _ string, fields map[string]string) {
			delete(fields, "GATE_E_RESULTS_SHA256")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			output, ok := runGuard(t, writeEvidenceTree(t, good, mutate))
			if ok {
				t.Fatalf("%s was accepted: %s", name, output)
			}
			if !strings.Contains(output, "GATE_E_BLOCKED") {
				t.Fatalf("output=%q, want a GATE_E_BLOCKED refusal", output)
			}
		})
	}
}

func TestReleaseWorkflowRunsTheGateEGuardBeforePublishing(t *testing.T) {
	workflow, err := os.ReadFile(filepath.Join(repositoryRoot(t), ".github/workflows/release.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(workflow)
	guard := strings.Index(body, "./hack/gate-e-guard.sh")
	if guard < 0 {
		t.Fatal("the tag release workflow does not run the Gate E owner-evidence guard")
	}
	publish := strings.Index(body, "  release:")
	if publish < 0 {
		t.Fatal("release job not found")
	}
	if guard > publish {
		t.Fatal("the Gate E guard must run in preflight, before anything is built or published")
	}
	if !strings.Contains(body, "needs: preflight") {
		t.Fatal("the publishing job must depend on preflight so the guard is fail-closed")
	}
}
