package provisioner

import (
	"strings"
	"testing"
	"time"

	types "k8s.io/apimachinery/pkg/types"
)

func TestVolumePathsUsePVCUIDAndStayUnderConfiguredRoot(t *testing.T) {
	host, export, err := VolumePaths("/var/lib/local-rwx", types.UID("abcd-1234"))
	if err != nil {
		t.Fatal(err)
	}
	if host != "/var/lib/local-rwx/shared/pvc-abcd-1234" || export != "/export/pvc-abcd-1234" {
		t.Fatalf("paths = %q, %q", host, export)
	}
}

func TestVolumePathsRejectEmptyOrRelativeRoot(t *testing.T) {
	for _, root := range []string{"", "relative"} {
		if _, _, err := VolumePaths(root, types.UID("id")); err == nil {
			t.Errorf("VolumePaths(%q) unexpectedly succeeded", root)
		}
	}
}

func TestArchiveNameIsStableSafeAndTimestamped(t *testing.T) {
	got := ArchiveName("team-a", "cache.data", time.Date(2026, 9, 1, 12, 34, 56, 0, time.UTC))
	want := "archived-team-a-cache.data-20260901T123456Z"
	if got != want {
		t.Fatalf("ArchiveName() = %q, want %q", got, want)
	}
	if strings.Contains(got, "/") {
		t.Fatalf("archive name is not a basename: %q", got)
	}
}

func TestParseParametersDefaultsAndRejectsUnsupportedMode(t *testing.T) {
	got, err := ParseParameters(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Mode != "shared" || got.Path != "/var/lib/local-rwx" || !got.ArchiveOnDelete || !got.RootSquash {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	if _, err := ParseParameters(map[string]string{"mode": "dedicated"}); err == nil || !strings.Contains(err.Error(), "only mode=shared") {
		t.Fatalf("unsupported mode error = %v", err)
	}
}
