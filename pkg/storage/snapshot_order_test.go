package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

// pausedSnapshot stops a snapshot after it captured the state and before it
// publishes the file, and runs hook there one time. The two formats need
// different places: the mmap path opens its temporary file with no lock held,
// and the JSON path encrypts the encoded state before it publishes.
type pausedSnapshot struct{ hook func() }

func (p *pausedSnapshot) fire() {
	if hook := p.hook; hook != nil {
		p.hook = nil
		hook()
	}
}

type pausingFS struct {
	vfs.FileSystem
	pause *pausedSnapshot
}

func (f *pausingFS) Open(name string, flag int, perm os.FileMode) (vfs.File, error) {
	if strings.HasSuffix(name, "snapshot.mmap.tmp") {
		f.pause.fire()
	}
	return f.FileSystem.Open(name, flag, perm)
}

type pausingEngine struct {
	encryption.EncryptDecrypter
	pause *pausedSnapshot
}

func (e *pausingEngine) Encrypt(plain []byte) ([]byte, error) {
	if bytes.HasPrefix(plain, []byte(`{"Nodes"`)) {
		e.pause.fire()
	}
	return e.EncryptDecrypter.Encrypt(plain)
}

// openPausing opens a store whose next snapshot fires pause.
func openPausing(t *testing.T, format string, base vfs.FileSystem, pause *pausedSnapshot) (*GraphStorage, StorageConfig) {
	t.Helper()
	cfg := DefaultStorageConfig(t.TempDir())
	cfg.UseMmapSnapshot = format == "mmap"
	cfg.FS = &pausingFS{FileSystem: base, pause: pause}
	if !cfg.UseMmapSnapshot {
		engine, err := encryption.NewEngine(make([]byte, 32))
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		cfg.EncryptionEngine = &pausingEngine{EncryptDecrypter: engine, pause: pause}
	}
	gs, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return gs, cfg
}

// A snapshot that captured the state first must not be the file that is
// published last. CompactWAL and Close cut the WAL on the strength of their own
// snapshot, so an older file in its place loses each write in between.
func TestSnapshot_NeverReplacesANewerOne(t *testing.T) {
	for _, format := range []string{"mmap", "json"} {
		for name, overtake := range map[string]func(*GraphStorage) error{
			"CompactWAL": (*GraphStorage).CompactWAL,
			"Close":      (*GraphStorage).Close,
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				pause := &pausedSnapshot{}
				gs, cfg := openPausing(t, format, vfs.OS(), pause)
				create := func(name string) uint64 {
					n, err := gs.CreateNode([]string{"P"}, map[string]Value{"name": StringValue(name)})
					if err != nil {
						t.Fatalf("CreateNode: %v", err)
					}
					return n.ID
				}
				create("before")

				var late uint64
				overtaken := make(chan error, 1)
				pause.hook = func() {
					late = create("late")
					go func() { overtaken <- overtake(gs) }()
					// Long enough for the overtaking call to finish if nothing
					// orders the two. With the order it must wait, so this
					// always runs to the end then.
					select {
					case err := <-overtaken:
						overtaken <- err
					case <-time.After(200 * time.Millisecond):
					}
				}
				if err := gs.Snapshot(); err != nil {
					t.Fatalf("Snapshot: %v", err)
				}
				if late == 0 {
					t.Fatal("the snapshot was never paused, so the test proved nothing")
				}
				if err := <-overtaken; err != nil {
					t.Fatalf("%s: %v", name, err)
				}

				// A kill at this moment, and not a Close, which would write the
				// state one more time and hide the loss.
				reopened := openCopyOf(t, cfg)
				if _, err := reopened.GetNode(late); err != nil {
					t.Errorf("a confirmed node is gone after the reopen: %v", err)
				}
				_ = gs.Close() // an error is right when the overtaking call was Close
			})
		}
	}
}

// Snapshot empties a WAL that a failed fsync poisoned. When the fsync fails after
// the capture, the WAL can hold a confirmed write that the snapshot lacks.
func TestSnapshot_KeepsAWriteFromBeforeThePoison(t *testing.T) {
	for _, format := range []string{"mmap", "json"} {
		t.Run(format, func(t *testing.T) {
			faults := vfstest.NewFaults(vfs.OS(), "poison")
			pause := &pausedSnapshot{}
			gs, cfg := openPausing(t, format, faults, pause)
			defer func() { _ = gs.Close() }()
			if _, err := gs.CreateNode([]string{"P"}, nil); err != nil {
				t.Fatalf("CreateNode: %v", err)
			}
			var late uint64
			pause.hook = func() {
				n, err := gs.CreateNode([]string{"P"}, nil)
				if err != nil {
					t.Fatalf("CreateNode: %v", err)
				}
				late = n.ID
				faults.FailSync(vfstest.Once)
				if _, err := gs.CreateNode([]string{"P"}, nil); !errors.Is(err, ErrWALWriteFailed) {
					t.Fatalf("CreateNode with a failed fsync returned %v, want ErrWALWriteFailed", err)
				}
			}
			if err := gs.Snapshot(); err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if late == 0 {
				t.Fatal("the snapshot was never paused, so the test proved nothing")
			}
			if _, err := openCopyOf(t, cfg).GetNode(late); err != nil {
				t.Errorf("a confirmed node is gone after the reopen: %v", err)
			}
		})
	}
}

// openCopyOf opens a copy of the data directory of cfg, as it is on disk now.
func openCopyOf(t *testing.T, cfg StorageConfig) *GraphStorage {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(cfg.DataDir)); err != nil {
		t.Fatalf("copy the data directory: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "LOCK")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove the copied lock: %v", err)
	}
	cfg.DataDir = dir
	gs, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open the copy: %v", err)
	}
	t.Cleanup(func() { _ = gs.Close() })
	return gs
}

// Close releases the mmap base, so a snapshot after it would describe an almost
// empty store and replace the complete one on disk.
func TestSnapshot_AfterCloseIsRefused(t *testing.T) {
	for _, format := range []string{"mmap", "json"} {
		for name, write := range map[string]func(*GraphStorage) error{
			"Snapshot":   (*GraphStorage).Snapshot,
			"CompactWAL": (*GraphStorage).CompactWAL,
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				cfg := DefaultStorageConfig(t.TempDir())
				cfg.UseMmapSnapshot = format == "mmap"
				open := func() *GraphStorage {
					gs, err := NewGraphStorageWithConfig(cfg)
					if err != nil {
						t.Fatalf("open: %v", err)
					}
					return gs
				}
				gs := open()
				n, err := gs.CreateNode([]string{"P"}, nil)
				if err != nil {
					t.Fatalf("CreateNode: %v", err)
				}
				if err := gs.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				gs = open() // the node is now in the mmap base only
				if err := gs.Close(); err != nil {
					t.Fatalf("second Close: %v", err)
				}

				if err := write(gs); !errors.Is(err, ErrStorageClosed) {
					t.Errorf("%s after Close returned %v, want ErrStorageClosed", name, err)
				}
				gs = open()
				defer func() { _ = gs.Close() }()
				if _, err := gs.GetNode(n.ID); err != nil {
					t.Errorf("the node is gone after a %s on the closed store: %v", name, err)
				}
			})
		}
	}
}
