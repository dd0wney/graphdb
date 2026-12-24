package storage

import (
	"encoding/json"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/wal"
)

// The WAL cannot replay a record above wal.MaxRecordSize, and it drops every
// record after one. So a write whose record is too large must be refused before
// it reaches memory. The record holds the property bytes in base64, and an edge
// write or any delete records the whole entity, so the size of the entity is
// what counts, not the size of one write.

const mib = 1 << 20

func text(n int) Value { return StringValue(strings.Repeat("x", n)) }

func assertTooLarge(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("%s: err = %v, want ErrRecordTooLarge", what, err)
	}
}

// afterCrash opens a copy of the directory of a store that is still open, which
// is what a restart after a crash finds.
func afterCrash(t *testing.T, gs *GraphStorage) *GraphStorage {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "copy")
	if out, err := exec.Command("cp", "-r", gs.dataDir, dir).CombinedOutput(); err != nil {
		t.Fatalf("copy: %v: %s", err, out)
	}
	if err := os.Remove(filepath.Join(dir, "LOCK")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	re, err := NewGraphStorageWithConfig(DefaultStorageConfig(dir))
	if err != nil {
		t.Fatalf("open after the crash: %v", err)
	}
	t.Cleanup(func() { _ = re.Close() })
	return re
}

func TestRecordSize_RefusedWriteKeepsLaterWritesDurable(t *testing.T) {
	gs := widthTestStore(t)
	create := func(v Value) (*Node, error) {
		return gs.CreateNodeWithTenant("a", []string{"N"}, map[string]Value{"v": v})
	}
	first, err := create(IntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = create(text(50 * mib)) // 67 MiB in base64
	assertTooLarge(t, "create", err)
	third, err := gs.CreateNodeWithTenant("b", []string{"N"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	re := afterCrash(t, gs)
	if n := re.GetStatistics().NodeCount; n != 2 {
		t.Errorf("%d nodes after the crash, want 2", n)
	}
	if _, err := re.GetNodeForTenant(first.ID, "a"); err != nil {
		t.Errorf("the write before the refused one: %v", err)
	}
	if _, err := re.GetNodeForTenant(third.ID, "b"); err != nil {
		t.Errorf("the write of another tenant after the refused one: %v", err)
	}
}

// Each path starts from an entity of 30 MiB and adds 20 MiB, so that no single
// write is too large, and the entity is.
func TestRecordSize_EveryWritePathCountsTheWholeEntity(t *testing.T) {
	base, more := map[string]Value{"a": text(30 * mib)}, map[string]Value{"b": text(20 * mib)}
	both := map[string]Value{"a": base["a"], "b": more["b"]}
	gs := widthTestStore(t)
	node, err := gs.CreateNodeWithTenant("", []string{"N"}, base)
	if err != nil {
		t.Fatal(err)
	}
	edge, err := gs.CreateEdgeWithTenant("", node.ID, node.ID, "R", base, 1)
	if err != nil {
		t.Fatal(err)
	}
	tenant := node.TenantID

	paths := map[string]func() error{
		"update node": func() error { return gs.UpdateNodeForTenant(node.ID, more, tenant) },
		"patch node":  func() error { return gs.PatchNodeForTenant(node.ID, more, nil, tenant) },
		"create edge": func() error {
			_, err := gs.CreateEdgeWithTenant("", node.ID, node.ID, "R", both, 1)
			return err
		},
		"patch edge": func() error { return gs.PatchEdgeForTenant(edge.ID, more, nil, nil, tenant) },
		"upsert edge": func() error {
			_, _, err := gs.UpsertEdge(node.ID, node.ID, "R", more, 1)
			return err
		},
		"batch create": func() error {
			_, err := gs.BeginBatch().AddNode([]string{"N"}, both)
			return err
		},
		"batch create edge": func() error {
			_, err := gs.BeginBatch().AddEdge(node.ID, node.ID, "R", both, 1)
			return err
		},
		"batch create edge, map grown before the commit": func() error {
			b, props := gs.BeginBatch(), map[string]Value{"a": base["a"]}
			if _, err := b.AddEdge(node.ID, node.ID, "R", props, 1); err != nil {
				return err
			}
			props["b"] = more["b"]
			return b.Commit()
		},
		"batch update": func() error {
			b := gs.BeginBatch()
			b.UpdateNode(node.ID, more)
			return b.Commit()
		},
		"transaction create": func() error {
			tx, err := gs.BeginTransaction()
			if err != nil {
				return err
			}
			if _, err := tx.CreateNode([]string{"N"}, both); err != nil {
				return err
			}
			return tx.Commit()
		},
		"transaction create edge": func() error {
			tx, err := gs.BeginTransaction()
			if err != nil {
				return err
			}
			if _, err := tx.CreateNode([]string{"N"}, nil); err != nil {
				return err
			}
			if _, err := tx.CreateEdge(node.ID, node.ID, "R", both, 1); err != nil {
				return err
			}
			return tx.Commit()
		},
		"transaction update": func() error {
			tx, err := gs.BeginTransaction()
			if err != nil {
				return err
			}
			if err := tx.UpdateNode(node.ID, more); err != nil {
				return err
			}
			return tx.Commit()
		},
	}
	for name, write := range paths {
		t.Run(name, func(t *testing.T) { assertTooLarge(t, name, write()) })
	}
	got, err := gs.GetNodeForTenant(node.ID, tenant)
	if err != nil || len(got.Properties) != 1 {
		t.Errorf("a refused write changed the node: %d properties, err %v", len(got.Properties), err)
	}
	if n, e := gs.GetStatistics().NodeCount, gs.GetStatistics().EdgeCount; n != 1 || e != 1 {
		t.Errorf("refused writes left %d nodes and %d edges, want 1 and 1", n, e)
	}
	// A patch that replaces or removes the large value keeps the node small.
	if err := gs.PatchNodeForTenant(node.ID, map[string]Value{"b": text(40 * mib)}, []string{"a"}, tenant); err != nil {
		t.Errorf("replace one large value with another: %v", err)
	}
	if err := gs.UpdateNodeForTenant(node.ID, map[string]Value{"b": text(41 * mib)}, tenant); err != nil {
		t.Errorf("overwrite a large value: %v", err)
	}
}

// The record of a patch holds every value it sets, also one that it then
// removes, and the name of each removed key.
func TestRecordSize_PatchCountsWhatItsRecordHolds(t *testing.T) {
	gs := widthTestStore(t)
	node, err := gs.CreateNodeWithTenant("", []string{"N"}, map[string]Value{"a": IntValue(1)})
	if err != nil {
		t.Fatal(err)
	}
	err = gs.PatchNodeForTenant(node.ID, map[string]Value{"b": text(50 * mib)}, []string{"b"}, node.TenantID)
	assertTooLarge(t, "set and remove one key", err)
}

// An entity from before the limit can leave the store with no write that the
// WAL cannot hold: remove its large value, then delete it.
func TestRecordSize_ExistingOversizedNodeCanBeShrunkAndDeleted(t *testing.T) {
	gs := widthTestStore(t)
	node, err := gs.CreateNodeWithTenant("", []string{"N"}, map[string]Value{"a": IntValue(1)})
	if err != nil {
		t.Fatal(err)
	}
	gs.mu.Lock()
	stored, _ := gs.lookupNodeShard(node.ID)
	stored.Properties["a"] = text(60 * mib)
	gs.mu.Unlock()

	assertTooLarge(t, "an update that leaves it too large",
		gs.UpdateNodeForTenant(node.ID, map[string]Value{"b": IntValue(1)}, node.TenantID))
	if err := gs.PatchNodeForTenant(node.ID, nil, []string{"a"}, node.TenantID); err != nil {
		t.Fatalf("remove the large value: %v", err)
	}
	if err := gs.DeleteNodeForTenant(node.ID, node.TenantID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := afterCrash(t, gs).GetStatistics().NodeCount; n != 0 {
		t.Errorf("%d nodes after the crash, want 0", n)
	}
}

// A store can hold an oversized entity from before the limit. Its snapshot must
// still be written, or the next close loses the store's unsaved changes.
func TestRecordSize_ExistingOversizedNodeStillSnapshots(t *testing.T) {
	gs := widthTestStore(t)
	node, err := gs.CreateNodeWithTenant("", []string{"N"}, map[string]Value{"a": IntValue(1)})
	if err != nil {
		t.Fatal(err)
	}
	gs.mu.Lock()
	stored, _ := gs.lookupNodeShard(node.ID)
	stored.Properties["a"] = text(60 * mib)
	gs.mu.Unlock()
	if err := gs.Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	got, err := afterCrash(t, gs).GetNodeForTenant(node.ID, node.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.Properties["a"].Data); n != 60*mib {
		t.Errorf("%d bytes after the reopen, want %d", n, 60*mib)
	}
}

// The bound must never be below the real size of the record.
func TestRecordSize_BoundCoversTheEncodedRecord(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	alphabet := []string{"a", "é", "語", "😀", "<", "&", "\"", "\\", "\x00", "\n", "\u2028", "\xff"}
	str := func(max int) string {
		var b strings.Builder
		for i := r.Intn(max + 1); i > 0; i-- {
			b.WriteString(alphabet[r.Intn(len(alphabet))])
		}
		return b.String()
	}
	for i := 0; i < 20_000; i++ {
		props := map[string]Value{}
		for j := r.Intn(5); j > 0; j-- {
			props[str(12)] = Value{Type: ValueType(r.Intn(int(TypeJSON) + 1)), Data: []byte(str(40))}
		}
		labels := make([]string, r.Intn(4))
		for j := range labels {
			labels[j] = str(10)
		}
		n := &Node{ID: ^uint64(0), TenantID: str(10), Labels: labels, Properties: props, CreatedAt: -1 << 63, UpdatedAt: -1 << 63}
		e := &Edge{ID: ^uint64(0), TenantID: str(10), FromNodeID: ^uint64(0), ToNodeID: ^uint64(0), Type: str(10), Properties: props, Weight: -1.7976931348623157e308, CreatedAt: -1 << 63}
		for _, c := range []struct {
			record any
			bound  int
		}{
			{n, nodeFixedBytes(n.TenantID, n.Labels) + propertyBytes(props)},
			{e, edgeFixedBytes(e.TenantID, e.Type) + propertyBytes(props)},
		} {
			data, err := json.Marshal(c.record)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > c.bound {
				t.Fatalf("record of %d bytes, bound %d: %s", len(data), c.bound, data)
			}
		}
	}
	if maxRecordBytes >= wal.MaxRecordSize {
		t.Errorf("no room is left for the seal of an encrypted store")
	}
}
