package vfstest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// replaceProtocol replaces the content of a file. The zero value is the safe
// protocol; each field removes one step that makes it safe.
type replaceProtocol struct {
	inPlace         bool
	skipFileSync    bool
	skipDirSync     bool
	ignoreDirErrors bool
}

func (p replaceProtocol) run(fsys vfs.FileSystem, path, content string) error {
	target := path + ".new"
	if p.inPlace {
		target = path
	}
	f, err := fsys.Open(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(content)); err != nil {
		_ = f.Close()
		return err
	}
	if !p.skipFileSync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if p.inPlace {
		return nil
	}
	if err := fsys.Rename(target, path); err != nil {
		return err
	}
	if p.skipDirSync {
		return nil
	}
	if err := vfs.SyncParentDir(fsys, path); err != nil && !p.ignoreDirErrors {
		return err
	}
	return nil
}

// violations sweeps a power cut through one replacement of "old" by "new" and
// returns each broken promise: a confirmed change is there, and an unconfirmed
// one leaves the old content or the new one.
func (p replaceProtocol) violations(t *testing.T, policy CrashPolicy, opts ...func(*CrashFS)) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f")
	var found []string
	SweepCrash(t, 32, 8, policy,
		func(fsys vfs.FileSystem) error {
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if err := os.Remove(path + ".new"); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("clean: %v", err)
			}
			return p.run(fsys, path, "new")
		},
		func(t *testing.T, n, repeat int, runErr error) {
			got := string(readAll(t, path))
			if got == "new" || (got == "old" && runErr != nil) {
				return
			}
			found = append(found, fmt.Sprintf("cut at %d (repeat %d): content %q, run error %v", n, repeat, got, runErr))
		}, opts...)
	return found
}

func TestSweepCrash_AcceptsTheSafeReplace(t *testing.T) {
	for name, policy := range map[string]CrashPolicy{
		"LoseUnsynced": LoseUnsynced, "LosePartial": LosePartial, "ReorderAndLose": ReorderAndLose,
	} {
		if found := (replaceProtocol{}).violations(t, policy, LoseDirEntries); len(found) != 0 {
			t.Errorf("%s: the safe protocol was reported: %v", name, found)
		}
	}
}

// Each missing step is one that real code forgets. A sweep that does not find
// one of them gives no evidence about code that passes it.
func TestSweepCrash_FindsEachBrokenReplace(t *testing.T) {
	if !vfs.DirSyncSupported {
		t.Skip("this platform cannot sync a directory handle")
	}
	for name, p := range map[string]replaceProtocol{
		"written in place":              {inPlace: true},
		"no file sync":                  {skipFileSync: true},
		"no directory sync":             {skipDirSync: true},
		"directory sync errors ignored": {ignoreDirErrors: true},
	} {
		found := p.violations(t, LoseUnsynced, LoseDirEntries)
		if len(found) == 0 {
			t.Errorf("%s: the sweep found nothing", name)
			continue
		}
		t.Logf("%s: %s", name, found[0])
	}
}

func TestSweepCrash_RefusesASweepThatConfirmedNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	noCheck := func(int, int, error) {}
	for name, tc := range map[string]struct {
		run  func(fsys vfs.FileSystem) error
		want string
	}{
		"the run without a cut fails": {func(fsys vfs.FileSystem) error {
			if err := (replaceProtocol{}).run(fsys, path, "x"); err != nil {
				return err
			}
			return errors.New("broken scenario")
		}, "broken scenario"},
		"no I/O": {func(vfs.FileSystem) error { return nil }, "no I/O"},
		"no end": {func(fsys vfs.FileSystem) error { return endless(fsys, path) }, "did not terminate"},
	} {
		err := sweepCrash(16, 1, LoseUnsynced, tc.run, noCheck)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sweepCrash returned %v, want an error that names %q", name, err, tc.want)
		}
	}
	if err := sweepCrash(16, 1, LoseUnsynced, func(fsys vfs.FileSystem) error {
		return replaceProtocol{}.run(fsys, path, "x")
	}, noCheck); err != nil {
		t.Errorf("a good scenario was refused: %v", err)
	}
}

// endless performs I/O until the power goes.
func endless(fsys vfs.FileSystem, path string) error {
	for {
		f, err := fsys.Open(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		_ = f.Close()
	}
}
