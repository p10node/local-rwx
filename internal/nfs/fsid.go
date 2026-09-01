package nfs

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	types "k8s.io/apimachinery/pkg/types"
)

func DedicatedFSID(uid types.UID) uint16 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return uint16(h.Sum32()%65534 + 1)
}

// LoadOrCreateSharedFSID atomically establishes the identity of the one shared
// export. The file belongs on the backing hostPath beside NFSv4 recovery state.
func LoadOrCreateSharedFSID(path string, random io.Reader) (uint16, error) {
	if data, err := os.ReadFile(path); err == nil {
		return parseFSID(data)
	} else if !os.IsNotExist(err) {
		return 0, fmt.Errorf("read persisted shared export fsid: %w", err)
	}
	var raw [4]byte
	if _, err := io.ReadFull(random, raw[:]); err != nil {
		return 0, fmt.Errorf("generate shared export fsid: %w", err)
	}
	value := uint16(binary.BigEndian.Uint32(raw[:])%65534 + 1)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return 0, fmt.Errorf("create shared state directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return 0, fmt.Errorf("read concurrently persisted shared export fsid: %w", readErr)
		}
		return parseFSID(data)
	}
	if err != nil {
		return 0, fmt.Errorf("persist shared export fsid: %w", err)
	}
	if _, err = fmt.Fprintf(file, "%d\n", value); err != nil {
		_ = file.Close()
		return 0, fmt.Errorf("write shared export fsid: %w", err)
	}
	if err = file.Close(); err != nil {
		return 0, fmt.Errorf("close shared export fsid: %w", err)
	}
	return value, nil
}

func parseFSID(data []byte) (uint16, error) {
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 16)
	if err != nil || value == 0 {
		return 0, fmt.Errorf("persisted shared export fsid is invalid; remove it only when no clients are mounted")
	}
	return uint16(value), nil
}

func RenderConfig(fsid uint16, rootSquash bool) string {
	squash := "Root_Squash"
	if !rootSquash {
		squash = "No_Root_Squash"
	}
	return fmt.Sprintf(`NFS_Core_Param {
    Protocols = 4;
    NFS_Port = 2049;
    Enable_UDP = false;
    Enable_NLM = false;
    Enable_RQUOTA = false;
}
NFSv4 {
    Minor_Versions = 1;
    RecoveryBackend = fs_ng;
    RecoveryRoot = "/export/.local-rwx/ganesha-recov";
}
EXPORT {
    Export_Id = %d;
    Filesystem_id = %d.0;
    Path = "/export/shared";
    Pseudo = "/export";
    Protocols = 4;
    Transports = TCP;
    SecType = sys;
    Access_Type = RW;
    Squash = %s;
    FSAL { Name = VFS; }
}
`, fsid, fsid, squash)
}
