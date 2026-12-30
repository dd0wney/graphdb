package vfs_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

// Each operation of the write fails one time. The file then holds the old bytes
// or the new ones, and the temporary file is gone.
func TestWriteFileAtomic_EachFailure(t *testing.T) {
	const role = vfstest.Role("all")
	for n := 1; ; n++ {
		path := filepath.Join(t.TempDir(), "f.json")
		if err := vfs.WriteFileAtomic(vfs.OS(), path, []byte("old"), 0o600); err != nil {
			t.Fatalf("first write: %v", err)
		}
		fs := vfstest.NewRoles(vfs.OS(), t.Name(), func(vfstest.Op, string, int) vfstest.Role { return role })
		fs.FailNthOpForRole(role, n)
		err := vfs.WriteFileAtomic(fs, path, []byte("new"), 0o600)
		if !fs.Fired() {
			if err != nil || n < 6 {
				t.Fatalf("no failure at operation %d: error %v", n, err)
			}
			return
		}
		key, _ := fs.FiredKey()
		if err == nil {
			t.Errorf("operation %d (%v) failed and the write reported success", n, key)
		}
		if got, readErr := os.ReadFile(path); readErr != nil || (string(got) != "old" && string(got) != "new") {
			t.Errorf("operation %d (%v): the file holds %q (error %v)", n, key, got, readErr)
		}
		if _, statErr := os.Stat(path + ".tmp"); !os.IsNotExist(statErr) {
			t.Errorf("operation %d (%v): the temporary file is still there (%v)", n, key, statErr)
		}
	}
}
