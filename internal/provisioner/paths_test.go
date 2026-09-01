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

func TestDedicatedModeVolumePathPointsAtExportedDataDirectory(t *testing.T) {
	host, export, err := ModeVolumePaths("/var/lib/local-rwx", "dedicated", types.UID("abcd"))
	if err != nil {
		t.Fatal(err)
	}
	if host != "/var/lib/local-rwx/dedicated/pvc-abcd/shared" || export != "/export" {
		t.Fatalf("dedicated paths=(%q,%q)", host, export)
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

func TestParseParametersSupportsAllModesAndOwnershipDefaults(t *testing.T) {
	got, err := ParseParameters(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Mode != "shared" || got.Path != "/var/lib/local-rwx" || !got.ArchiveOnDelete || !got.RootSquash {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	if got.DirMode != 0o777 || got.UID != -1 || got.GID != -1 {
		t.Fatalf("ownership defaults: %+v", got)
	}
	for _, mode := range []string{"shared", "dedicated", "hostpath"} {
		got, err := ParseParameters(map[string]string{"mode": mode})
		if err != nil || got.Mode != mode {
			t.Fatalf("mode %s: %#v, %v", mode, got, err)
		}
	}
}

func TestParseParametersValidatesOwnership(t *testing.T) {
	got, err := ParseParameters(map[string]string{"dirMode": "0750", "uid": "1000", "gid": "2000"})
	if err != nil {
		t.Fatal(err)
	}
	if got.DirMode != 0o750 || got.UID != 1000 || got.GID != 2000 {
		t.Fatalf("ownership = %#v", got)
	}
	for _, values := range []map[string]string{{"dirMode": "888"}, {"uid": "-2"}, {"gid": "who"}, {"mode": "other"}} {
		if _, err := ParseParameters(values); err == nil {
			t.Fatalf("accepted %#v", values)
		}
	}
}
