package nfs

import (
	"hash/fnv"

	types "k8s.io/apimachinery/pkg/types"
)

// DedicatedFSID derives one export identity from a name that exists before the
// PV does. Shared mode has one export for many PVs, so its identity cannot come
// from any single PV: the server generates it once and persists it beside the
// data and NFSv4 recovery state, in build/server/entrypoint.sh. Nothing in the
// controller may recompute that value.
func DedicatedFSID(uid types.UID) uint16 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return uint16(h.Sum32()%65534 + 1)
}
