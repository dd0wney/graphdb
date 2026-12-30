package backup_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dd0wney/graphdb/pkg/backup"
	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

const tenantDocument = `{"masking_policies":{"default":{"properties":{"ssn":"full"}}}}`

func openTenantSource(dir string, engine *encryption.Engine) (*storage.GraphStorage, error) {
	cfg := storage.DefaultStorageConfig(dir)
	if engine != nil {
		cfg.EncryptionEngine = engine
	}
	return storage.NewGraphStorageWithConfig(cfg)
}

// tenantArchive makes a store with one node, a snapshot and a tenant document,
// and returns its backup.
func tenantArchive(t *testing.T, engine *encryption.Engine) []byte {
	t.Helper()
	dir := t.TempDir()
	gs, err := openTenantSource(dir, engine)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := gs.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	if _, err := gs.CreateNodeWithTenant("t1", []string{"P"}, map[string]storage.Value{"n": storage.StringValue("x")}); err != nil {
		t.Fatal(err)
	}
	if err := gs.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if err := gs.WriteTenantDocument([]byte(tenantDocument)); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := backup.WriteArchive(&buf, dir, "test"); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	return buf.Bytes()
}

func archiveEntries(t *testing.T, archive []byte) (names []string, content map[string][]byte) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	content = map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, content
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		names, content[hdr.Name] = append(names, hdr.Name), data
	}
}

func readRestored(t *testing.T, dir string, engine *encryption.Engine) (string, bool, error) {
	t.Helper()
	gs, err := openTenantSource(dir, engine)
	if err != nil {
		t.Fatalf("open the restored store: %v", err)
	}
	defer func() {
		if err := gs.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	content, found, err := gs.ReadTenantDocument()
	return string(content), found, err
}

func TestBackup_CarriesTheTenantDocument(t *testing.T) {
	for name, engine := range map[string]*encryption.Engine{"plain": nil, "encrypted": keyCheckEngine(t, 'k')} {
		t.Run(name, func(t *testing.T) {
			archive := tenantArchive(t, engine)
			names, _ := archiveEntries(t, archive)
			if len(names) == 0 || names[0] != "tenants.marker" {
				t.Errorf("the first entry is not the marker: %v", names)
			}
			if !slices.Contains(names, "tenants.json") {
				t.Fatalf("no tenants.json in %v", names)
			}
			if _, err := backup.Verify(bytes.NewReader(archive)); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			dst := t.TempDir()
			if err := backup.Extract(bytes.NewReader(archive), dst); err != nil {
				t.Fatal(err)
			}
			got, found, err := readRestored(t, dst, engine)
			if err != nil || !found || got != tenantDocument {
				t.Fatalf("restored: %q, %v, %v", got, found, err)
			}
		})
	}
}

// A restore that stopped halfway must not start as a store with no policies.
// Each place where it can stop, after the first entry, is tried.
func TestBackup_HalfRestoreRefusesToStart(t *testing.T) {
	names, content := archiveEntries(t, tenantArchive(t, nil))
	document := slices.Index(names, "tenants.json")
	if document < 0 {
		t.Fatalf("no tenants.json in %v", names)
	}
	// Each entry of the store comes before the document.
	if rest := names[document+1:]; !slices.Equal(rest, []string{backup.ManifestName}) {
		t.Errorf("entries after tenants.json: %v", rest)
	}
	for _, extra := range []string{"", "snapshot.mmap"} {
		t.Run("marker and "+extra, func(t *testing.T) {
			dst := t.TempDir()
			for _, name := range []string{names[0], extra} {
				if name == "" {
					continue
				}
				data, ok := content[name]
				if !ok {
					t.Fatalf("no %s in %v", name, names)
				}
				if err := os.WriteFile(filepath.Join(dst, name), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, found, err := readRestored(t, dst, nil); !errors.Is(err, storage.ErrTenantDocumentLost) || found {
				t.Fatalf("want ErrTenantDocumentLost, got found=%v err=%v", found, err)
			}
		})
	}
}

// A store that never wrote a document gives the archive that it gave before.
func TestBackup_NoTenantDocument(t *testing.T) {
	dir := t.TempDir()
	gs, err := openTenantSource(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := backup.WriteArchive(&buf, dir, "test"); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	names, _ := archiveEntries(t, buf.Bytes())
	for _, name := range names {
		if name == "tenants.json" || name == "tenants.marker" {
			t.Errorf("unexpected entry %s", name)
		}
	}
}

// An archive without a file that could not be examined would restore as a
// store with no policies.
func TestBackup_RefusesATenantFileItCannotExamine(t *testing.T) {
	for _, name := range []string{"tenants.marker", "tenants.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			rfs := vfstest.NewRoles(vfs.OS(), "backup", func(op vfstest.Op, path string, _ int) vfstest.Role {
				if op == vfstest.OpStat && filepath.Base(path) == name {
					return "examined"
				}
				return vfstest.RoleUnknown
			})
			rfs.FailAllForRole("examined")
			err := backup.WriteArchiveWithFS(rfs, io.Discard, dir, "test")
			if !rfs.Fired() || !errors.Is(err, vfstest.ErrInjected) {
				t.Fatalf("want the stat error, got %v (fired %v)", err, rfs.Fired())
			}
		})
	}
}
