package storage

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

var tenantCrashPolicies = map[string]vfstest.CrashPolicy{
	"LoseUnsynced":   vfstest.LoseUnsynced,
	"LosePartial":    vfstest.LosePartial,
	"ReorderAndLose": vfstest.ReorderAndLose,
}

// restartedStore stands for the next process. The store of the last one is
// closed on the real disk, so that its Close makes nothing safe on the
// simulated one.
func restartedStore(t *testing.T, previous *GraphStorage, dir string) *GraphStorage {
	t.Helper()
	if previous != nil {
		previous.fs = vfs.OS()
		// The cut can have removed the whole directory, and then the last
		// snapshot of the old process has nowhere to go.
		if err := previous.Close(); err != nil {
			t.Logf("close after the cut: %v", err)
		}
	}
	return openTenantStore(t, dir, nil)
}

func TestTenantDocument_CrashSweep(t *testing.T) {
	// The third content is shorter than the second, so a file that keeps old
	// bytes at its end shows.
	contents := []string{tenantContentA, `{"masking_policies":{"acme":{"properties":{"email":"partial","ssn":"full"}}}}`, `{}`}
	for name, policy := range tenantCrashPolicies {
		t.Run(name, func(t *testing.T) {
			var (
				dir       string
				gs        *GraphStorage
				confirmed int // writes that returned nil
				started   int // writes that were called
			)
			run := func(disk vfs.FileSystem) error {
				dir, gs, confirmed, started = filepath.Join(t.TempDir(), "data"), nil, 0, 0
				// Made on the simulated disk, so that its name is not safe
				// until something syncs the parent.
				if err := disk.MkdirAll(dir, dirPermissions); err != nil {
					return err
				}
				gs = openTenantStore(t, dir, nil)
				gs.fs = disk
				for _, content := range contents {
					started++
					if err := gs.WriteTenantDocument([]byte(content)); err != nil {
						return err
					}
					confirmed++
				}
				return nil
			}
			check := func(t *testing.T, n, repeat int, runErr error) {
				// Asked before the next start, which would write it again.
				if _, _, marker := tenantPaths(dir); confirmed > 0 && fileBytes(t, marker) == nil {
					t.Fatalf("cut %d repeat %d: no marker after %d confirmed writes", n, repeat, confirmed)
				}
				got, found, err := restartedStore(t, gs, dir).ReadTenantDocument()
				if err != nil {
					t.Fatalf("cut %d repeat %d: the start refused after %d confirmed writes: %v", n, repeat, confirmed, err)
				}
				// The last confirmed content, or the one in progress.
				allowed := contents[max(confirmed-1, 0):started]
				switch {
				case !found && confirmed > 0:
					t.Fatalf("cut %d repeat %d: %d confirmed writes are gone", n, repeat, confirmed)
				case found && !slices.Contains(allowed, string(got)):
					t.Fatalf("cut %d repeat %d: content %q after %d confirmed of %d started", n, repeat, got, confirmed, started)
				}
			}
			vfstest.SweepCrash(t, 96, 4, policy, run, check, vfstest.LoseDirEntries)
		})
	}
}

// The first start with a key writes the plain file again. A cut there must
// leave a file that the next start reads.
func TestTenantDocument_CrashSweepFirstEncryption(t *testing.T) {
	engine := testEncryptionEngine(t)
	plain, err := encodeTenantDocument([]byte(tenantContentA), nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	for name, policy := range tenantCrashPolicies {
		t.Run(name, func(t *testing.T) {
			var dir string
			var gs *GraphStorage
			run := func(disk vfs.FileSystem) error {
				dir = t.TempDir()
				gs = openTenantStore(t, dir, engine)
				doc, _, _ := tenantPaths(dir)
				putFile(t, doc, plain)
				gs.fs = disk
				_, _, err := gs.ReadTenantDocument()
				return err
			}
			check := func(t *testing.T, n, repeat int, runErr error) {
				gs.fs = vfs.OS()
				requireTenantDocument(t, gs, tenantContentA)
				if err := gs.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			}
			vfstest.SweepCrash(t, 96, 4, policy, run, check, vfstest.LoseDirEntries)
		})
	}
}

// The last run stopped between the rename and the fsync of the directory. What
// the next start reads must then stay, also through a power cut.
func TestTenantDocument_StopThenPowerCut(t *testing.T) {
	for name, earlierWrite := range map[string]bool{"first write": false, "later write": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			disk := vfstest.NewCrash(vfs.OS(), "stop", 1)
			vfstest.LoseDirEntries(disk)
			gs := openTenantStore(t, dir, nil)
			gs.fs = disk
			if earlierWrite {
				if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
					t.Fatalf("write: %v", err)
				}
			}
			rfs := vfstest.NewRoles(disk, "stop", classifyTenantFiles(dir))
			rfs.FailAtKey(vfstest.Key{Role: roleDataDir, Op: vfstest.OpSync, Nth: 1})
			gs.fs = rfs
			if err := gs.WriteTenantDocument([]byte(tenantContentB)); err == nil || !rfs.Fired() {
				t.Fatalf("want a failed directory sync, got %v (fired %v)", err, rfs.Fired())
			}

			next := restartedStore(t, gs, dir)
			next.fs = disk
			requireTenantDocument(t, next, tenantContentB)
			if _, err := disk.Crash(); err != nil {
				t.Fatalf("crash: %v", err)
			}
			requireTenantDocument(t, next, tenantContentB)
		})
	}
}

// A file that something else put there, a restore for one, can be visible and
// not safe.
func TestTenantDocument_ReadMakesAPlacedFileSafe(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	disk := vfstest.NewCrash(vfs.OS(), "placed", 1)
	vfstest.LoseDirEntries(disk)
	gs.fs = disk

	data, err := encodeTenantDocument([]byte(tenantContentA), nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	doc, _, _ := tenantPaths(dir)
	f, err := disk.Open(doc, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	requireTenantDocument(t, gs, tenantContentA)
	if _, err := disk.Crash(); err != nil {
		t.Fatalf("crash: %v", err)
	}
	requireTenantDocument(t, gs, tenantContentA)
}
