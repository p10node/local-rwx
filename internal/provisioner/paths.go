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
}

func ParseParameters(values map[string]string) (Parameters, error) {
	result := Parameters{Mode: DefaultMode, Path: DefaultPath, ArchiveOnDelete: true, RootSquash: true}
	if values == nil {
		return result, nil
	}
	if values["mode"] != "" {
		result.Mode = values["mode"]
	}
	if result.Mode != DefaultMode {
		return Parameters{}, fmt.Errorf("only mode=shared is supported in this release; set mode=shared or remove the mode parameter")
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
	return result, nil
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
