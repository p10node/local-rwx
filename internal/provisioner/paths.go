package provisioner

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	types "k8s.io/apimachinery/pkg/types"
)

const (
	DefaultPath = "/var/lib/local-rwx"
	DefaultMode = "shared"
)

type Parameters struct {
	Mode            string
	Path            string
	ArchiveOnDelete bool
	RootSquash      bool
	NodeName        string
	DirMode         uint32
	UID             int64
	GID             int64
}

func ParseParameters(values map[string]string) (Parameters, error) {
	result := Parameters{Mode: DefaultMode, Path: DefaultPath, ArchiveOnDelete: true, RootSquash: true, DirMode: 0o777, UID: -1, GID: -1}
	if values == nil {
		return result, nil
	}
	if values["mode"] != "" {
		result.Mode = values["mode"]
	}
	if result.Mode != "shared" && result.Mode != "dedicated" && result.Mode != "hostpath" {
		return Parameters{}, fmt.Errorf("mode must be shared, dedicated, or hostpath; fix the StorageClass parameter")
	}
	if values["path"] != "" {
		result.Path = filepath.Clean(values["path"])
	}
	if !filepath.IsAbs(result.Path) {
		return Parameters{}, fmt.Errorf("path must be absolute; set StorageClass parameter path to an absolute host path")
	}
	var err error
	if values["archiveOnDelete"] != "" {
		result.ArchiveOnDelete, err = strconv.ParseBool(values["archiveOnDelete"])
		if err != nil {
			return Parameters{}, fmt.Errorf("archiveOnDelete must be true or false; fix the StorageClass parameter")
		}
	}
	if values["rootSquash"] != "" {
		result.RootSquash, err = strconv.ParseBool(values["rootSquash"])
		if err != nil {
			return Parameters{}, fmt.Errorf("rootSquash must be true or false; fix the StorageClass parameter")
		}
	}
	result.NodeName = values["nodeName"]
	if raw := values["dirMode"]; raw != "" {
		mode, parseErr := strconv.ParseUint(raw, 8, 12)
		if parseErr != nil || mode > 0o777 {
			return Parameters{}, fmt.Errorf("dirMode must be an octal permission such as 0777; fix the StorageClass parameter")
		}
		result.DirMode = uint32(mode)
	}
	for key, target := range map[string]*int64{"uid": &result.UID, "gid": &result.GID} {
		if raw := values[key]; raw != "" {
			value, parseErr := strconv.ParseInt(raw, 10, 32)
			if parseErr != nil || value < 0 {
				return Parameters{}, fmt.Errorf("%s must be a non-negative numeric ID; fix the StorageClass parameter", key)
			}
			*target = value
		}
	}
	return result, nil
}

func ModeVolumePaths(root, mode string, uid types.UID) (hostPath, exportPath string, err error) {
	if mode == "shared" {
		return VolumePaths(root, uid)
	}
	if !filepath.IsAbs(root) || uid == "" {
		return "", "", fmt.Errorf("storage root must be absolute and PVC UID must be set")
	}
	name := "pvc-" + safeName(string(uid))
	switch mode {
	case "dedicated":
		return filepath.Join(filepath.Clean(root), "dedicated", name, "shared"), "/export", nil
	case "hostpath":
		return filepath.Join(filepath.Clean(root), "hostpath", name), "", nil
	default:
		return "", "", fmt.Errorf("unsupported volume mode %q", mode)
	}
}

func VolumePaths(root string, uid types.UID) (hostPath, exportPath string, err error) {
	if !filepath.IsAbs(root) || uid == "" {
		return "", "", fmt.Errorf("storage root must be absolute and PVC UID must be set")
	}
	name := "pvc-" + safeName(string(uid))
	return filepath.Join(filepath.Clean(root), "shared", name), "/export/" + name, nil
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(value string) string {
	value = strings.Trim(unsafeName.ReplaceAllString(value, "-"), "-.")
	if value == "" {
		return "unknown"
	}
	return value
}

func ArchiveName(namespace, claim string, now time.Time) string {
	return fmt.Sprintf("archived-%s-%s-%s", safeName(namespace), safeName(claim), now.UTC().Format("20060102T150405Z"))
}
