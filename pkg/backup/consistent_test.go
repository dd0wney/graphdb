package backup_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dd0wney/graphdb/pkg/backup"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

var snapshotModes = []struct {
	name string
	mmap bool
}{{"mmap", true}, {"json", false}}

func openStore(t *testing.T, dir string, mmap bool) (*storage.GraphStorage, error) {
	t.Helper()
	cfg := storage.DefaultStorageConfig(dir)
	cfg.UseMmapSnapshot = mmap
	return storage.NewGraphStorageWithConfig(cfg)
}

func mustOpenStore(t *testing.T, dir string, mmap bool) *storage.GraphStorage {
	t.Helper()
	gs, err := openStore(t, dir, mmap)
	if err != nil {
		t.Fatal(err)
	}
	return gs
}

func createNode(t *testing.T, gs *storage.GraphStorage) uint64 {
	t.Helper()
	n, err := gs.CreateNode([]string{"P"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return n.ID
}

// restore extracts the archive into a new directory and opens the store there.
func restore(t *testing.T, archive []byte, mmap bool) *storage.GraphStorage {
	t.Helper()
	into := t.TempDir()
	if err := backup.Extract(bytes.NewReader(archive), into); err != nil {
		t.Fatalf("extract: %v", err)
	}
	gs, err := openStore(t, into, mmap)
	if err != nil {
		t.Fatalf("open of the restored store: %v", err)
	}
	t.Cleanup(func() {
		if err := gs.Close(); err != nil {
			t.Errorf("close of the restored store: %v", err)
		}
	})
	return gs
}

// openHeld opens the backup files the way POST /admin/backup does: the
// snapshot and the open of the files, with no WAL compaction between them.
func openHeld(t *testing.T, gs *storage.GraphStorage, dir string) *backup.Source {
	t.Helper()
	var src *backup.Source
	err := gs.HoldWALCompaction(func() (err error) {
		if err = gs.Snapshot(); err != nil {
			return err
		}
		src, err = backup.OpenSource(vfs.OS(), dir)
		return err
	})
	if err != nil {
		t.Fatalf("open the backup source: %v", err)
	}
	t.Cleanup(func() {
		if err := src.Close(); err != nil {
			t.Errorf("close the backup source: %v", err)
		}
	})
	return src
}

func TestBackup_TenantDeleteDuringTheCopy(t *testing.T) {
	for _, mode := range snapshotModes {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			gs := mustOpenStore(t, dir, mode.mmap)
			defer func() { _ = gs.Close() }()
			before := createNode(t, gs)
			src := openHeld(t, gs, dir)

			middle := createNode(t, gs)
			if err := gs.CompactWAL(); err != nil { // what a tenant delete does
				t.Fatal(err)
			}
			late := createNode(t, gs)
			if _, err := gs.CreateEdge(middle, late, "KNOWS", nil, 1); err != nil {
				t.Fatal(err)
			}

			var buf bytes.Buffer
			if err := src.WriteTo(&buf, "x"); err != nil {
				t.Fatal(err)
			}
			checkRestored(t, restore(t, buf.Bytes(), mode.mmap), before)
		})
	}
}

// checkRestored fails if the restored graph lacks before or is not whole.
func checkRestored(t *testing.T, r *storage.GraphStorage, before uint64) {
	t.Helper()
	if _, err := r.GetNode(before); err != nil {
		t.Errorf("node %d, confirmed before the backup: %v", before, err)
	}
	broken, err := storage.CheckInvariants(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(broken) != 0 {
		t.Errorf("broken invariants: %v", broken)
	}
	edges := r.GetStatistics().EdgeCount
	for id := uint64(1); id <= edges; id++ {
		e, err := r.GetEdge(id)
		if err != nil {
			t.Errorf("edge %d: %v", id, err)
			continue
		}
		for _, end := range []uint64{e.FromNodeID, e.ToNodeID} {
			if _, err := r.GetNode(end); err != nil {
				t.Errorf("edge %d has no node %d: %v", id, end, err)
			}
		}
	}
}

// swapFS renames replacement over target directly after the backup opened
// target, as a second snapshot does.
type swapFS struct {
	vfs.FileSystem
	target, replacement string
	swapped             bool
}

func (s *swapFS) Open(name string, flag int, perm os.FileMode) (vfs.File, error) {
	f, err := s.FileSystem.Open(name, flag, perm)
	if err != nil || s.swapped || name != s.target {
		return f, err
	}
	s.swapped = true
	if err := os.Rename(s.replacement, s.target); err != nil {
		return nil, fmt.Errorf("swap: %w", err)
	}
	return f, nil
}

// closedStore makes a store of n nodes, closes it and gives its snapshot path.
func closedStore(t *testing.T, dir string, n int, mmap bool) string {
	t.Helper()
	gs := mustOpenStore(t, dir, mmap)
	for range n {
		createNode(t, gs)
	}
	if err := gs.Close(); err != nil {
		t.Fatal(err)
	}
	if mmap {
		return filepath.Join(dir, "snapshot.mmap")
	}
	return filepath.Join(dir, "snapshot.json")
}

func TestBackup_SnapshotReplacedAfterOpen(t *testing.T) {
	for _, mode := range snapshotModes {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			fs := &swapFS{
				FileSystem:  vfs.OS(),
				target:      closedStore(t, dir, 500, mode.mmap),
				replacement: closedStore(t, t.TempDir(), 50, mode.mmap),
			}
			var buf bytes.Buffer
			if err := backup.WriteArchiveWithFS(fs, &buf, dir, "x"); err != nil {
				t.Fatal(err)
			}
			if !fs.swapped {
				t.Fatal("the backup did not open the snapshot, so the test confirmed nothing")
			}
			if got := restore(t, buf.Bytes(), mode.mmap).GetStatistics().NodeCount; got != 500 {
				t.Errorf("restored nodes: got %d, want 500", got)
			}
		})
	}
}

// writeWithoutPause creates nodes and compacts the WAL until stop is called.
// confirmed gives the nodes whose creation returned.
func writeWithoutPause(t *testing.T, gs *storage.GraphStorage) (confirmed func() []uint64, stop func()) {
	var (
		mu   sync.Mutex
		ids  []uint64
		wg   sync.WaitGroup
		done = make(chan struct{})
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			n, err := gs.CreateNode([]string{"P"}, nil)
			if err != nil {
				t.Errorf("create: %v", err)
				return
			}
			mu.Lock()
			ids = append(ids, n.ID)
			mu.Unlock()
			if i%5 == 0 {
				if err := gs.CompactWAL(); err != nil {
					t.Errorf("compact: %v", err)
					return
				}
			}
		}
	}()
	confirmed = func() []uint64 {
		mu.Lock()
		defer mu.Unlock()
		return append([]uint64(nil), ids...)
	}
	return confirmed, func() { close(done); wg.Wait() }
}

func TestBackup_WhileClientsWrite(t *testing.T) {
	for _, mode := range snapshotModes {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			gs := mustOpenStore(t, dir, mode.mmap)
			defer func() { _ = gs.Close() }()
			confirmed, stop := writeWithoutPause(t, gs)
			defer stop()

			for i := range 20 {
				want := confirmed()
				var buf bytes.Buffer
				if err := openHeld(t, gs, dir).WriteTo(&buf, "x"); err != nil {
					t.Fatalf("backup %d: %v", i, err)
				}
				r := restore(t, buf.Bytes(), mode.mmap)
				absent := 0
				for _, id := range want {
					if _, err := r.GetNode(id); err != nil {
						absent++
					}
				}
				if absent != 0 {
					t.Fatalf("backup %d: %d of %d confirmed nodes are absent", i, absent, len(want))
				}
			}
		})
	}
}

func TestBackup_AbsentParts(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"no wal directory", map[string]string{"snapshot.json": "{}"}, []string{"snapshot.json"}},
		{"no snapshot", map[string]string{"wal/wal.log": "entry"}, []string{"wal/wal.log"}},
		{"empty WAL file", map[string]string{"wal/wal.log": ""}, []string{"wal/wal.log"}},
		{"empty directory", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range c.files {
				p := filepath.Join(dir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var buf bytes.Buffer
			if err := backup.WriteArchive(&buf, dir, "x"); err != nil {
				t.Fatal(err)
			}
			got := decodeArchive(t, buf.Bytes()).order // the manifest is not a member of order
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("entries: got %v, want %v", got, c.want)
			}
		})
	}
}

func TestHoldWALCompaction_Blocks(t *testing.T) {
	gs := mustOpenStore(t, t.TempDir(), true)
	defer func() { _ = gs.Close() }()
	createNode(t, gs)

	sentinel := errors.New("fn failed")
	compacted := make(chan error, 1)
	err := gs.HoldWALCompaction(func() error {
		go func() { compacted <- gs.CompactWAL() }()
		select {
		case err := <-compacted:
			t.Errorf("CompactWAL returned while fn ran: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Errorf("error: got %v, want the error of fn", err)
	}
	select {
	case err := <-compacted:
		if err != nil {
			t.Errorf("CompactWAL after fn: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CompactWAL did not run after fn returned an error")
	}
}
