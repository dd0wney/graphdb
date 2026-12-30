package vfstest

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// putFile writes data to path through fsys and closes the handle, with or
// without the fsync that would make the data durable.
func putFile(t *testing.T, fsys vfs.FileSystem, path, data string, sync bool) {
	t.Helper()
	f, err := fsys.Open(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("Open %s: %v", path, err)
	}
	if _, err := f.Write([]byte(data)); err != nil {
		t.Fatalf("Write %s: %v", path, err)
	}
	if sync {
		if err := f.Sync(); err != nil {
			t.Fatalf("Sync %s: %v", path, err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close %s: %v", path, err)
	}
}

func mustCrash(t *testing.T, c *CrashFS) int {
	t.Helper()
	touched, err := c.Crash()
	if err != nil {
		t.Fatalf("Crash: %v", err)
	}
	return touched
}

func TestCrashFS_SyncsADirectory(t *testing.T) {
	dir := t.TempDir()
	c := NewCrash(vfs.OS(), "crash", 1)

	if err := vfs.SyncParentDir(c, filepath.Join(dir, "f")); err != nil {
		t.Fatalf("SyncParentDir through the crash driver: %v", err)
	}
	if vfs.DirSyncSupported && c.Ops() != 2 {
		t.Errorf("the directory sync counted %d operations, want 2 (open, sync)", c.Ops())
	}
}

// The classic fault of a replace-by-rename: the new name is there after the
// cut and the bytes are not.
func TestCrashFS_RenameWithoutFileSyncLosesTheData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	c := NewCrash(vfs.OS(), "crash", 1)

	putFile(t, c, path+".new", "new", false)
	if err := c.Rename(path+".new", path); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if touched := mustCrash(t, c); touched != 1 {
		t.Errorf("Crash touched %d files, want 1", touched)
	}
	if got := readAll(t, path); len(got) != 0 {
		t.Errorf("after the cut the file holds %q, want nothing: it was never synced", got)
	}
}

func TestCrashFS_ReopenDoesNotCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	c := NewCrash(vfs.OS(), "crash", 1)

	putFile(t, c, path, "x", false)
	f, err := c.Open(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	_ = f.Close()

	mustCrash(t, c)
	if got := readAll(t, path); len(got) != 0 {
		t.Errorf("after the cut the file holds %q, want nothing: opening a file does not sync it", got)
	}
}

func TestCrashFS_AppendKeepsTheDurablePrefix(t *testing.T) {
	dir := t.TempDir()
	for seed := int64(0); seed < 40; seed++ {
		path := filepath.Join(dir, "log")
		if err := os.WriteFile(path, []byte("OLD"), 0o600); err != nil {
			t.Fatalf("seed file: %v", err)
		}
		c := NewCrash(vfs.OS(), "crash", seed)
		c.SetPolicy(LosePartial)

		f, err := c.Open(path, os.O_RDWR|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := f.Write([]byte("new")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		mustCrash(t, c)
		_ = f.Close()

		if got := string(readAll(t, path)); got != "OLD" && got != "OLDnew" {
			t.Fatalf("seed %d: after the cut the log holds %q, want OLD or OLDnew", seed, got)
		}
	}
}

func TestCrashFS_OpensAWriteOnlyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	c := NewCrash(vfs.OS(), "crash", 1)

	f, err := c.Open(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("Open write-only: %v", err)
	}
	if _, err := io.Copy(f, strings.NewReader("kept")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	_ = f.Close()

	mustCrash(t, c)
	if got := string(readAll(t, path)); got != "kept" {
		t.Errorf("after the cut the file holds %q, want the synced bytes", got)
	}
}

// A crash that cannot be replayed cannot be debugged, so one seed must give
// one result, whatever number of files the cut damages.
func TestCrashFS_OneSeedGivesOneResult(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	run := func() string {
		dir := t.TempDir()
		c := NewCrash(vfs.OS(), "crash", 7)
		c.SetPolicy(LosePartial)
		for _, name := range names {
			f, err := c.Open(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			for i := 0; i < 6; i++ {
				if _, err := f.Write([]byte(name)); err != nil {
					t.Fatalf("Write: %v", err)
				}
			}
			_ = f.Close()
		}
		mustCrash(t, c)
		var got []string
		for _, name := range names {
			got = append(got, string(readAll(t, filepath.Join(dir, name))))
		}
		return strings.Join(got, "|")
	}

	want := run()
	for i := 0; i < 20; i++ {
		if got := run(); got != want {
			t.Fatalf("the same seed gave %q and then %q", want, got)
		}
	}
}

// The process is gone after the cut, so its cleanup must not reach the disk.
func TestCrashFS_NothingReachesTheDiskAfterTheCut(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	c := NewCrash(vfs.OS(), "crash", 1)
	putFile(t, c, path, "kept", true)
	f, err := c.Open(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = f.Close() }()
	c.CrashAt(1)
	if _, err := f.Write([]byte("x")); err == nil {
		t.Fatal("the armed cut did not fire")
	}

	for name, op := range map[string]func() error{
		"Rename":   func() error { return c.Rename(path, path+".moved") },
		"Remove":   func() error { return c.Remove(path) },
		"MkdirAll": func() error { return c.MkdirAll(filepath.Join(dir, "sub"), 0o700) },
		"Truncate": func() error { return f.Truncate(0) },
	} {
		if err := op(); err == nil {
			t.Errorf("%s succeeded after the power cut", name)
		}
	}
	if got := string(readAll(t, path)); got != "kept" {
		t.Errorf("after the cut the file holds %q, want the synced bytes", got)
	}
}
