package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChartAppVersionIsSingleReleaseSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Chart.yaml")
	if err := os.WriteFile(path, []byte("version: 0.3.0\nappVersion: \"0.3.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	version, err := chartAppVersion(path)
	if err != nil {
		t.Fatal(err)
	}
	if version != "0.3.0" {
		t.Fatalf("version=%q", version)
	}
	rendered := strings.ReplaceAll(manifest, "{{APP_VERSION}}", version)
	for _, image := range []string{
		"ghcr.io/p10node/local-rwx-controller:v0.3.0",
		"ghcr.io/p10node/local-rwx-server:v0.3.0",
	} {
		if !strings.Contains(rendered, image) {
			t.Fatalf("rendered manifest does not contain %s", image)
		}
	}
}

func TestChartAppVersionRejectsMetadataDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Chart.yaml")
	if err := os.WriteFile(path, []byte("version: 0.3.0\nappVersion: 0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := chartAppVersion(path); err == nil {
		t.Fatal("accepted mismatched chart version and appVersion")
	}
}
