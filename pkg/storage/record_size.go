package storage

import (
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/dd0wney/graphdb/pkg/wal"
)

// maxRecordBytes is the largest encoded node or edge that a write may leave.
// The rest of wal.MaxRecordSize is room for the seal of an encrypted store.
const maxRecordBytes = wal.MaxRecordSize - 4<<10

// ErrRecordTooLarge is returned when a write would leave a node or an edge
// whose WAL record replay refuses. Replay stops at such a record, so it would
// also lose every later write, of every tenant. The write is refused before it
// reaches memory. The size is that of the whole entity: an edge write and every
// delete record all of it, whatever the size of the write.
//
// The snapshot writer does not check it. A store can hold an entity from before
// the limit, and a snapshot is what makes that entity safe.
var ErrRecordTooLarge = errors.New("record exceeds the write-ahead log's limit")

func checkRecordBytes(n int) error {
	if n > maxRecordBytes {
		return fmt.Errorf("%w: it needs up to %d bytes encoded, the limit is %d", ErrRecordTooLarge, n, maxRecordBytes)
	}
	return nil
}

// The functions below return upper bounds of the JSON that a WAL record holds,
// so that a check costs no encoding. JSON writes one byte as six at most
// (\u00XX), and a Value's data as base64.

func jsonStringBytes(s string) int { return 6*len(s) + 3 }

func onePropertyBytes(key string, v Value) int {
	return jsonStringBytes(key) + base64.StdEncoding.EncodedLen(len(v.Data)) + 48
}

func propertyBytes(props map[string]Value) int {
	n := 0
	for k, v := range props {
		n += onePropertyBytes(k, v)
	}
	return n
}

func nodeFixedBytes(tenant string, labels []string) int {
	n := 256 + jsonStringBytes(tenant)
	for _, l := range labels {
		n += jsonStringBytes(l)
	}
	return n
}

func edgeFixedBytes(tenant, edgeType string) int {
	return 320 + jsonStringBytes(tenant) + jsonStringBytes(edgeType)
}

// patchedBytes is the size of an entity after a patch, or of the record of the
// patch itself, whichever is larger. That record holds every value the patch
// sets, also one that it then removes, and the names of the removed keys.
//
// It runs on every update, so it looks a key up only when the simple sum is
// over the limit.
func patchedBytes(fixed int, existing, set map[string]Value, remove []string) int {
	written := fixed + propertyBytes(set)
	for _, k := range remove {
		written += jsonStringBytes(k)
	}
	if n := written + propertyBytes(existing); n <= maxRecordBytes {
		return n
	}
	gone := make(map[string]struct{}, len(remove))
	for _, k := range remove {
		gone[k] = struct{}{}
	}
	n := written
	for k, v := range existing {
		_, removed := gone[k]
		if _, replaced := set[k]; !removed && !replaced {
			n += onePropertyBytes(k, v)
		}
	}
	return n
}

// checkNodeWrite refuses a new node that the snapshot or the WAL cannot hold.
func checkNodeWrite(tenant string, labels []string, props map[string]Value) error {
	if err := checkNodeWidths(tenant, labels, props); err != nil {
		return err
	}
	return checkRecordBytes(nodeFixedBytes(tenant, labels) + propertyBytes(props))
}

// checkEdgeWrite is checkNodeWrite for a new edge.
func checkEdgeWrite(tenant, edgeType string, props map[string]Value) error {
	if err := checkEdgeWidths(tenant, edgeType, props); err != nil {
		return err
	}
	return checkRecordBytes(edgeFixedBytes(tenant, edgeType) + propertyBytes(props))
}

// checkNodePatch refuses a patch that leaves a node the snapshot or the WAL
// cannot hold.
func checkNodePatch(node *Node, set map[string]Value, remove []string) error {
	if err := checkPatchWidths(node.Properties, set, remove); err != nil {
		return err
	}
	return checkRecordBytes(patchedBytes(nodeFixedBytes(node.TenantID, node.Labels), node.Properties, set, remove))
}

// checkEdgePatch is checkNodePatch for an edge.
func checkEdgePatch(edge *Edge, set map[string]Value, remove []string) error {
	if err := checkPatchWidths(edge.Properties, set, remove); err != nil {
		return err
	}
	return checkRecordBytes(patchedBytes(edgeFixedBytes(edge.TenantID, edge.Type), edge.Properties, set, remove))
}
