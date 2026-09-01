package nfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	types "k8s.io/apimachinery/pkg/types"
)

func TestDedicatedFSIDIsStablePositiveAndUIDSpecific(t *testing.T) {
	a := DedicatedFSID(types.UID("11111111-1111-1111-1111-111111111111"))
	b := DedicatedFSID(types.UID("22222222-2222-2222-2222-222222222222"))
	if a == 0 || a > 65535 || a == b || a != DedicatedFSID(types.UID("11111111-1111-1111-1111-111111111111")) {
		t.Fatalf("unexpected fsids: a=%d b=%d", a, b)
	}
}

func TestLoadOrCreateSharedFSIDPersistsAndReusesValue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".local-rwx", "shared-export-fsid")
	first, err := LoadOrCreateSharedFSID(path, bytes.NewReader([]byte{0x12, 0x34, 0x56, 0x78}))
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadOrCreateSharedFSID(path, bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff}))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("restart changed shared fsid: %d -> %d", first, second)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) == "" {
		t.Fatalf("persisted fsid missing: %q %v", data, err)
	}
}

func TestRenderConfigUsesOneV41ExportAndPersistentRecovery(t *testing.T) {
	got := RenderConfig(42, true)
	for _, want := range []string{"Protocols = 4;", "Minor_Versions = 1;", "NFS_Port = 2049;", `RecoveryRoot = "/export/.local-rwx/ganesha-recov";`, "Export_Id = 42;", `Path = "/export/shared";`, `Pseudo = "/export";`, "Squash = Root_Squash;"} {
		if !bytes.Contains([]byte(got), []byte(want)) {
			t.Errorf("config missing %q", want)
		}
	}
}
