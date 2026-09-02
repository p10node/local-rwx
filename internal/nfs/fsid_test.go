package nfs

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	types "k8s.io/apimachinery/pkg/types"
)

func TestDedicatedFSIDIsStablePositiveAndUIDSpecific(t *testing.T) {
	a := DedicatedFSID(types.UID("11111111-1111-1111-1111-111111111111"))
	b := DedicatedFSID(types.UID("22222222-2222-2222-2222-222222222222"))
	if a == 0 || a == b || a != DedicatedFSID(types.UID("11111111-1111-1111-1111-111111111111")) {
		t.Fatalf("unexpected fsids: a=%d b=%d", a, b)
	}
}

// The export contract lives in the shipped Ganesha template, not in a Go copy
// of it. Asserting a second rendering would prove nothing about the server that
// actually runs, so these tests read the files the image is built from.
func TestShippedGaneshaTemplateIsOneNFSv41ExportWithPersistentRecovery(t *testing.T) {
	template := readRepositoryFile(t, "build/server/ganesha.conf")
	for _, want := range []string{
		"Protocols = 4;",
		"Minor_Versions = 1;",
		"NFS_Port = 2049;",
		"Enable_UDP = false;",
		"Enable_NLM = false;",
		"RecoveryBackend = fs_ng;",
		`RecoveryRoot = "/export/.local-rwx/ganesha-recov";`,
		"Export_Id = {{FSID}};",
		"Filesystem_id = {{FSID}}.0;",
		`Path = "/export/shared";`,
		`Pseudo = "/export";`,
		"Squash = {{SQUASH}};",
		"Transports = TCP;",
	} {
		if !strings.Contains(template, want) {
			t.Errorf("build/server/ganesha.conf is missing %q", want)
		}
	}
	if strings.Contains(template, "Minor_Versions = 0") || strings.Contains(template, "Protocols = 3") {
		t.Error("build/server/ganesha.conf offers a protocol version the server does not support")
	}
}

func TestServerEntrypointKeepsTheSharedExportFSIDStableAcrossRestarts(t *testing.T) {
	entrypoint := readRepositoryFile(t, "build/server/entrypoint.sh")
	// A restart must reuse the persisted value, a dedicated server must take the
	// controller's, the write must be atomic, and a corrupt value must fail
	// closed rather than silently reassign file handles. The live behaviour is
	// exercised by the packaging upgrade gate, which asserts the on-disk fsid is
	// unchanged across a v0.1.0 to v0.3.0 server image replacement.
	for _, want := range []string{
		`fsid_file=$state_dir/shared-export-fsid`,
		`fsid=${LOCAL_RWX_FSID:-}`,
		`if [ -s "$fsid_file" ]; then`,
		`fsid=$(cat "$fsid_file")`,
		`mv "$tmp" "$fsid_file"`,
		`''|*[!0-9]*)`,
	} {
		if !strings.Contains(entrypoint, want) {
			t.Errorf("build/server/entrypoint.sh no longer guarantees a stable shared export fsid: missing %q", want)
		}
	}
	if strings.Contains(entrypoint, `rm -f "$fsid_file"`) {
		t.Error("build/server/entrypoint.sh removes the persisted fsid; mounted clients would get ESTALE")
	}
}

func readRepositoryFile(t *testing.T, relative string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the repository root")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	data, err := os.ReadFile(filepath.Join(root, relative))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
