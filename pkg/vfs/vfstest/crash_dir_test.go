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

// dirEntryCase is one directory change. before builds the durable state on the
// base filesystem, change makes the change through the driver, and undone and
// kept describe the two states a cut may leave.
type dirEntryCase struct {
	name   string
	before func(t *testing.T, dir string)
	change func(t *testing.T, c *CrashFS, dir string)
	undone map[string]string // path relative to dir -> content, "" for absent
	kept   map[string]string
}

const absent = "\x00absent"

func (tc dirEntryCase) check(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for name, content := range want {
		got, err := os.ReadFile(filepath.Join(dir, name))
		switch {
		case content == absent && err == nil:
			t.Errorf("%s holds %q, want it absent", name, got)
		case content != absent && err != nil:
			t.Errorf("%s: %v, want %q", name, err, content)
		case content != absent && string(got) != content:
			t.Errorf("%s holds %q, want %q", name, got, content)
		}
	}
}

func dirEntryCases() []dirEntryCase {
	seed := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	rename := func(t *testing.T, c *CrashFS, from, to string) {
		t.Helper()
		if err := c.Rename(from, to); err != nil {
			t.Fatalf("Rename: %v", err)
		}
	}
	return []dirEntryCase{
		{
			name:   "create",
			before: func(*testing.T, string) {},
			change: func(t *testing.T, c *CrashFS, dir string) {
				putFile(t, c, filepath.Join(dir, "f"), "new", true)
			},
			undone: map[string]string{"f": absent},
			kept:   map[string]string{"f": "new"},
		},
		{
			name:   "rename to a new name",
			before: func(t *testing.T, dir string) { seed(t, filepath.Join(dir, "a"), "data") },
			change: func(t *testing.T, c *CrashFS, dir string) {
				rename(t, c, filepath.Join(dir, "a"), filepath.Join(dir, "b"))
			},
			undone: map[string]string{"a": "data", "b": absent},
			kept:   map[string]string{"a": absent, "b": "data"},
		},
		{
			name:   "replace a file the driver opened",
			before: func(t *testing.T, dir string) { seed(t, filepath.Join(dir, "f"), "old") },
			change: func(t *testing.T, c *CrashFS, dir string) {
				path := filepath.Join(dir, "f")
				f, err := c.Open(path, os.O_RDWR, 0o600)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				// Unsynced, so the old file must come back without it.
				if _, err := f.Write([]byte("OLDER")); err != nil {
					t.Fatalf("Write: %v", err)
				}
				_ = f.Close()
				putFile(t, c, path+".new", "new", true)
				rename(t, c, path+".new", path)
			},
			undone: map[string]string{"f": "old", "f.new": absent},
			kept:   map[string]string{"f": "new", "f.new": absent},
		},
		{
			name:   "replace a file the driver never opened",
			before: func(t *testing.T, dir string) { seed(t, filepath.Join(dir, "f"), "old") },
			change: func(t *testing.T, c *CrashFS, dir string) {
				path := filepath.Join(dir, "f")
				putFile(t, c, path+".new", "new", true)
				rename(t, c, path+".new", path)
			},
			undone: map[string]string{"f": "old", "f.new": absent},
			kept:   map[string]string{"f": "new", "f.new": absent},
		},
		{
			name:   "remove",
			before: func(t *testing.T, dir string) { seed(t, filepath.Join(dir, "f"), "old") },
			change: func(t *testing.T, c *CrashFS, dir string) {
				if err := c.Remove(filepath.Join(dir, "f")); err != nil {
					t.Fatalf("Remove: %v", err)
				}
			},
			undone: map[string]string{"f": "old"},
			kept:   map[string]string{"f": absent},
		},
		{
			name:   "new directories with a synced file inside",
			before: func(*testing.T, string) {},
			change: func(t *testing.T, c *CrashFS, dir string) {
				if err := c.MkdirAll(filepath.Join(dir, "x", "y"), 0o700); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				inner := filepath.Join(dir, "x", "y", "f")
				putFile(t, c, inner, "new", true)
				// A sync of the children must not commit x in dir.
				for _, p := range []string{inner, filepath.Dir(inner)} {
					if err := vfs.SyncParentDir(c, p); err != nil {
						t.Fatalf("SyncParentDir: %v", err)
					}
				}
			},
			undone: map[string]string{"x/y/f": absent},
			kept:   map[string]string{"x/y/f": "new"},
		},
	}
}

func TestCrashFS_DirEntryLoss(t *testing.T) {
	if !vfs.DirSyncSupported {
		t.Skip("this platform cannot sync a directory handle")
	}
	for _, tc := range dirEntryCases() {
		for _, synced := range []bool{false, true} {
			name := tc.name + "/not synced"
			if synced {
				name = tc.name + "/synced"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				tc.before(t, dir)
				c := NewCrash(vfs.OS(), "crash", 1)
				LoseDirEntries(c)
				tc.change(t, c, dir)
				want := tc.undone
				if synced {
					want = tc.kept
					if err := vfs.SyncParentDir(c, filepath.Join(dir, "any")); err != nil {
						t.Fatalf("SyncParentDir: %v", err)
					}
				}
				touched := mustCrash(t, c)
				tc.check(t, dir, want)
				if !synced && touched == 0 {
					t.Error("Crash undid a change and reported that it touched nothing")
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatalf("ReadDir: %v", err)
				}
				if !synced && tc.undone["x/y/f"] == absent && len(entries) != 0 {
					t.Errorf("the new directory is still there: %v", entries)
				}
			})
		}
	}
}

// Each of these looks like a commit and is not one. A driver that accepts any
// of them would pass code that forgets the directory sync.
func TestCrashFS_OnlyTheDirectorySyncCommits(t *testing.T) {
	if !vfs.DirSyncSupported {
		t.Skip("this platform cannot sync a directory handle")
	}
	openDir := func(c *CrashFS, dir string) (vfs.File, error) { return c.Open(dir, os.O_RDONLY, 0) }
	for name, act := range map[string]func(t *testing.T, c *CrashFS, faults *FaultFS, dir string){
		"nothing": func(*testing.T, *CrashFS, *FaultFS, string) {},
		"a sync of the file": func(t *testing.T, c *CrashFS, _ *FaultFS, dir string) {
			f, err := c.Open(filepath.Join(dir, "f"), os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := f.Sync(); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			_ = f.Close()
		},
		"a sync of another directory": func(t *testing.T, c *CrashFS, _ *FaultFS, _ string) {
			if err := vfs.SyncParentDir(c, filepath.Join(t.TempDir(), "any")); err != nil {
				t.Fatalf("SyncParentDir: %v", err)
			}
		},
		"an open of the directory": func(t *testing.T, c *CrashFS, _ *FaultFS, dir string) {
			d, err := openDir(c, dir)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			_ = d.Close()
		},
		"a cut at the open": func(t *testing.T, c *CrashFS, _ *FaultFS, dir string) {
			c.CrashAt(1)
			if err := vfs.SyncParentDir(c, filepath.Join(dir, "any")); err == nil {
				t.Fatal("the cut did not fire")
			}
		},
		"a cut at the sync": func(t *testing.T, c *CrashFS, _ *FaultFS, dir string) {
			c.CrashAt(2)
			if err := vfs.SyncParentDir(c, filepath.Join(dir, "any")); err == nil {
				t.Fatal("the cut did not fire")
			}
		},
		"a sync that the disk refuses": func(t *testing.T, c *CrashFS, faults *FaultFS, dir string) {
			faults.FailSync(Always)
			if err := vfs.SyncParentDir(c, filepath.Join(dir, "any")); err == nil {
				t.Fatal("the injected sync error did not arrive")
			}
			faults.FailSync(Off)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			faults := NewFaults(vfs.OS(), "faults")
			c := NewCrash(faults, "crash", 1)
			LoseDirEntries(c)
			putFile(t, c, path+".new", "new", true)
			if err := c.Rename(path+".new", path); err != nil {
				t.Fatalf("Rename: %v", err)
			}

			act(t, c, faults, dir)
			if !c.Crashed() {
				mustCrash(t, c)
			}
			if got := string(readAll(t, path)); got != "old" {
				t.Errorf("after the cut the file holds %q, want %q: the rename was never synced", got, "old")
			}
		})
	}
}

// Without the option a directory change survives, which the sweeps from before
// it rely on.
func TestCrashFS_DirEntriesSurviveByDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	c := NewCrash(vfs.OS(), "crash", 1)
	putFile(t, c, path+".new", "new", true)
	if err := c.Rename(path+".new", path); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if touched := mustCrash(t, c); touched != 0 {
		t.Errorf("Crash touched %d files, want 0", touched)
	}
	if got := string(readAll(t, path)); got != "new" {
		t.Errorf("after the cut the file holds %q, want %q", got, "new")
	}
}

// The random policies keep a first part of the changes, in order: a later
// change never survives an earlier one.
func TestCrashFS_RandomPoliciesKeepAPrefixOfTheDirectoryChanges(t *testing.T) {
	seen := map[string]bool{}
	for seed := int64(0); seed < 60; seed++ {
		dir := t.TempDir()
		c := NewCrash(vfs.OS(), "crash", seed)
		c.SetPolicy(LosePartial)
		LoseDirEntries(c)
		for _, name := range []string{"1", "2", "3"} {
			putFile(t, c, filepath.Join(dir, name), name, true)
		}
		mustCrash(t, c)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		state := ""
		for _, e := range entries {
			state += e.Name()
		}
		seen[state] = true
	}
	for _, want := range []string{"", "1", "12", "123"} {
		if !seen[want] {
			t.Errorf("60 seeds never left the files %q", want)
		}
		delete(seen, want)
	}
	if len(seen) != 0 {
		t.Errorf("a later change survived an earlier one: %v", seen)
	}
}

// A rename between two directories is durable when both of them are synced.
func TestCrashFS_RenameAcrossDirectoriesNeedsBothSyncs(t *testing.T) {
	if !vfs.DirSyncSupported {
		t.Skip("this platform cannot sync a directory handle")
	}
	for name, tc := range map[string]struct {
		sync []string
		kept bool
	}{
		"none":   {nil, false},
		"source": {[]string{"a"}, false},
		"target": {[]string{"b"}, false},
		"both":   {[]string{"a", "b"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, d := range []string{"a", "b"} {
				if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			}
			from, to := filepath.Join(root, "a", "f"), filepath.Join(root, "b", "f")
			if err := os.WriteFile(from, []byte("data"), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			c := NewCrash(vfs.OS(), "crash", 1)
			LoseDirEntries(c)
			if err := c.Rename(from, to); err != nil {
				t.Fatalf("Rename: %v", err)
			}
			for _, d := range tc.sync {
				if err := vfs.SyncParentDir(c, filepath.Join(root, d, "any")); err != nil {
					t.Fatalf("SyncParentDir: %v", err)
				}
			}
			mustCrash(t, c)
			want := from
			if tc.kept {
				want = to
			}
			if got := string(readAll(t, want)); got != "data" {
				t.Errorf("%s holds %q, want %q", want, got, "data")
			}
		})
	}
}

// The name that comes back must hold the bytes that survived.
func TestCrashFS_UndoneRenameHoldsTheDurableBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("durable"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	c := NewCrash(vfs.OS(), "crash", 1)
	LoseDirEntries(c)
	putFile(t, c, path, "lost", false) // truncates, which is durable at once
	if err := c.Rename(path, path+".moved"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	mustCrash(t, c)
	if got := readAll(t, path); len(got) != 0 {
		t.Errorf("after the cut the file holds %q, want nothing", got)
	}
}

func TestCrashFS_RefusesToMoveOrRemoveADirectory(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	c := NewCrash(vfs.OS(), "crash", 1)
	LoseDirEntries(c)
	if err := c.Rename(sub, sub+".moved"); err == nil {
		t.Error("Rename moved a directory that the model does not cover")
	}
	if err := c.Remove(sub); err == nil {
		t.Error("Remove removed a directory that the model does not cover")
	}
}
