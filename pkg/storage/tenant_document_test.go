package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

const (
	tenantContentA = `{"masking_policies":{"default":{"properties":{"ssn":"full"}}}}`
	tenantContentB = `{"masking_policies":{"acme":{"properties":{"email":"partial"}}}}`
)

func openTenantStore(t *testing.T, dir string, engine encryption.EncryptDecrypter) *GraphStorage {
	t.Helper()
	cfg := DefaultStorageConfig(dir)
	cfg.EncryptionEngine = engine
	gs, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if !gs.closed.Load() {
			if err := gs.Close(); err != nil {
				t.Logf("close: %v", err)
			}
		}
	})
	return gs
}

func tenantPaths(dir string) (doc, tmp, marker string) {
	doc = filepath.Join(dir, "tenants.json")
	return doc, doc + ".new", filepath.Join(dir, "tenants.marker")
}

// fileBytes returns the bytes of path, or nil when the file is absent.
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func putFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func requireTenantDocument(t *testing.T, gs *GraphStorage, want string) {
	t.Helper()
	got, found, err := gs.ReadTenantDocument()
	if err != nil || !found || string(got) != want {
		t.Fatalf("ReadTenantDocument = %q, %v, %v; want %q", got, found, err, want)
	}
}

func sealedOnDisk(t *testing.T, path string) bool {
	t.Helper()
	return bytes.HasPrefix(fileBytes(t, path), []byte(`{"version":2,`))
}

func TestWriteTenantDocument_RoundTrip(t *testing.T) {
	for name, engine := range map[string]encryption.EncryptDecrypter{"plain": nil, "encrypted": testEncryptionEngine(t)} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			gs := openTenantStore(t, dir, engine)
			doc, tmp, marker := tenantPaths(dir)
			for _, content := range []string{tenantContentA, tenantContentB} {
				if err := gs.WriteTenantDocument([]byte(content)); err != nil {
					t.Fatalf("write: %v", err)
				}
				requireTenantDocument(t, gs, content)
			}
			if sealedOnDisk(t, doc) != (engine != nil) {
				t.Errorf("sealed = %v", sealedOnDisk(t, doc))
			}
			for _, path := range []string{doc, marker} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatalf("stat: %v", err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("%s has mode %o", path, info.Mode().Perm())
				}
			}
			if fileBytes(t, tmp) != nil {
				t.Error("a temporary file stayed")
			}
			if err := gs.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			requireTenantDocument(t, openTenantStore(t, dir, engine), tenantContentB)
		})
	}
}

func TestWriteTenantDocument_TooLargeChangesNothing(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	doc, _, _ := tenantPaths(dir)
	if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	before := fileBytes(t, doc)
	err := gs.WriteTenantDocument([]byte(`"` + strings.Repeat("a", maxTenantDocumentContent) + `"`))
	if !errors.Is(err, ErrTenantDocumentTooLarge) || errors.Is(err, ErrTenantDocumentUnknownResult) {
		t.Errorf("want ErrTenantDocumentTooLarge only, got %v", err)
	}
	if !bytes.Equal(before, fileBytes(t, doc)) {
		t.Error("the file changed")
	}
}

func TestTenantDocument_StoreThatDoesNotPersist(t *testing.T) {
	cfg := DefaultStorageConfig(t.TempDir())
	cfg.Ephemeral = true
	ephemeral, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = ephemeral.Close() }()
	for name, gs := range map[string]*GraphStorage{"ephemeral": ephemeral, "no data directory": {fs: vfs.Default()}} {
		if err := gs.WriteTenantDocument([]byte(tenantContentA)); !errors.Is(err, ErrEphemeralStore) {
			t.Errorf("%s: write: want ErrEphemeralStore, got %v", name, err)
		}
		if _, found, err := gs.ReadTenantDocument(); found || err != nil {
			t.Errorf("%s: read: found=%v err=%v", name, found, err)
		}
	}
}

// One test for each row of the start table.

func TestReadTenantDocument_NewStore(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	doc, tmp, marker := tenantPaths(dir)
	putFile(t, tmp, []byte("an old temporary file"))
	content, found, err := gs.ReadTenantDocument()
	if content != nil || found || err != nil {
		t.Fatalf("new store: %q, %v, %v", content, found, err)
	}
	if fileBytes(t, tmp) != nil {
		t.Error("the old temporary file stayed")
	}
	if fileBytes(t, doc) != nil || fileBytes(t, marker) != nil {
		t.Error("a read of a new store made a file")
	}
}

func TestReadTenantDocument_WritesAnAbsentMarker(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	doc, tmp, marker := tenantPaths(dir)
	data, err := encodeTenantDocument([]byte(tenantContentA), nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	putFile(t, doc, data)
	putFile(t, tmp, []byte("an old temporary file"))
	requireTenantDocument(t, gs, tenantContentA)
	if fileBytes(t, marker) == nil {
		t.Error("no marker after the read")
	}
	if fileBytes(t, tmp) != nil {
		t.Error("the old temporary file stayed")
	}
}

func TestReadTenantDocument_LostFile(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	doc, _, marker := tenantPaths(dir)
	if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Remove(doc); err != nil {
		t.Fatalf("remove: %v", err)
	}
	_, found, err := gs.ReadTenantDocument()
	if !errors.Is(err, ErrTenantDocumentLost) || found {
		t.Fatalf("want ErrTenantDocumentLost, got found=%v err=%v", found, err)
	}
	for _, want := range []string{doc, marker, "backup"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestReadTenantDocument_RefusesAFileItCannotTrust(t *testing.T) {
	future := `{"version":3,"SECRET":true}`
	over := []byte(`"` + strings.Repeat("a", maxTenantDocumentContent) + `"`)
	sum := sha256.Sum256(over)
	cases := map[string]struct {
		data []byte
		want error
	}{
		"damaged":         {[]byte(`SECRET`), ErrTenantDocumentDamaged},
		"empty":           {[]byte{}, ErrTenantDocumentDamaged},
		"unknown version": {[]byte(future), ErrTenantDocumentDamaged},
		"content too large": {
			[]byte(envelopeOf("1", hex.EncodeToString(sum[:]), string(over), "")), ErrTenantDocumentTooLarge},
		"file too large": {make([]byte, maxTenantDocumentFile+1), ErrTenantDocumentTooLarge},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			gs := openTenantStore(t, dir, testEncryptionEngine(t))
			doc, _, marker := tenantPaths(dir)
			putFile(t, doc, c.data)
			_, found, err := gs.ReadTenantDocument()
			if !errors.Is(err, c.want) || found {
				t.Fatalf("want %v, got found=%v err=%v", c.want, found, err)
			}
			if !strings.Contains(err.Error(), doc) || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error must name the file and hold none of its bytes: %v", err)
			}
			if !bytes.Equal(fileBytes(t, doc), c.data) || fileBytes(t, marker) != nil {
				t.Error("a refused read changed the directory")
			}
		})
	}
}

func TestReadTenantDocument_SealsAPlainFile(t *testing.T) {
	dir := t.TempDir()
	// JSON mode: a store with a plain mmap snapshot does not open with a key.
	cfg := DefaultStorageConfig(dir)
	cfg.UseMmapSnapshot = false
	plain, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := plain.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := plain.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	engine := testEncryptionEngine(t)
	gs := openTenantStore(t, dir, engine)
	requireTenantDocument(t, gs, tenantContentA)
	doc, _, _ := tenantPaths(dir)
	if !sealedOnDisk(t, doc) {
		t.Fatal("the file is still plain")
	}
	requireTenantDocument(t, gs, tenantContentA)
}

func TestReadTenantDocument_SealedFileAndNoKey(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	doc, _, _ := tenantPaths(dir)
	data, err := encodeTenantDocument([]byte(tenantContentA), testEncryptionEngine(t))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	putFile(t, doc, data)
	if _, found, err := gs.ReadTenantDocument(); !errors.Is(err, ErrEncryptionRequired) || found {
		t.Fatalf("want ErrEncryptionRequired, got found=%v err=%v", found, err)
	}
	if !bytes.Equal(fileBytes(t, doc), data) {
		t.Error("the file changed")
	}
}

func TestReadTenantDocument_WrongKeyTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, testEncryptionEngine(t))
	if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	doc, tmp, marker := tenantPaths(dir)
	before := fileBytes(t, doc)
	putFile(t, tmp, []byte("an old temporary file"))

	cfg := DefaultStorageConfig(dir)
	cfg.EncryptionEngine = wrongKeyEngine(t)
	if _, err := NewGraphStorageWithConfig(cfg); !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Fatalf("want ErrEncryptionKeyMismatch, got %v", err)
	}
	if !bytes.Equal(fileBytes(t, doc), before) || fileBytes(t, tmp) == nil || fileBytes(t, marker) == nil {
		t.Error("a refused open touched the tenant files")
	}
}

const (
	roleTenantDoc    vfstest.Role = "tenant-doc"
	roleTenantMarker vfstest.Role = "tenant-marker"
	roleDataDir      vfstest.Role = "data-dir"
	roleParentDir    vfstest.Role = "parent-dir"
)

func classifyTenantFiles(dir string) vfstest.Classifier {
	doc, tmp, marker := tenantPaths(dir)
	return func(_ vfstest.Op, name string, _ int) vfstest.Role {
		switch filepath.Clean(name) {
		case doc, tmp:
			return roleTenantDoc
		case marker:
			return roleTenantMarker
		case dir:
			return roleDataDir
		case filepath.Dir(dir):
			return roleParentDir
		}
		return vfstest.RoleUnknown
	}
}

// failOneOp runs step with each operation of role failing one time, and calls
// check for each failure. setup gives a new store for each run.
func failOneOp(t *testing.T, role vfstest.Role, setup func(t *testing.T) (*GraphStorage, string),
	step func(gs *GraphStorage) error, check func(t *testing.T, gs *GraphStorage, dir string, key vfstest.Key, err error)) int {
	t.Helper()
	for n := 1; ; n++ {
		if n > 64 {
			t.Fatal("the sweep did not end")
		}
		gs, dir := setup(t)
		rfs := vfstest.NewRoles(vfs.OS(), "tenant", classifyTenantFiles(dir))
		rfs.FailNthOpForRole(role, n)
		gs.fs = rfs
		err := step(gs)
		gs.fs = vfs.OS()
		key, fired := rfs.FiredKey()
		if !fired {
			if err != nil {
				t.Fatalf("%s: the run without a fault failed: %v", role, err)
			}
			return n - 1
		}
		t.Run(key.String(), func(t *testing.T) { check(t, gs, dir, key, err) })
	}
}

func TestWriteTenantDocument_FailureBeforeAndAfterTheRename(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("first=%v", first), func(t *testing.T) {
			setup := func(t *testing.T) (*GraphStorage, string) {
				dir := t.TempDir()
				gs := openTenantStore(t, dir, nil)
				if !first {
					if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
						t.Fatalf("write: %v", err)
					}
				}
				return gs, dir
			}
			write := func(gs *GraphStorage) error { return gs.WriteTenantDocument([]byte(tenantContentB)) }
			check := func(t *testing.T, gs *GraphStorage, dir string, key vfstest.Key, err error) {
				if err == nil {
					t.Fatal("the write reported success")
				}
				unknown := (key.Role == roleTenantDoc && key.Op == vfstest.OpRename) ||
					key.Role == roleDataDir ||
					(key.Role == roleTenantMarker && key.Op != vfstest.OpStat)
				if got := errors.Is(err, ErrTenantDocumentUnknownResult); got != unknown {
					t.Errorf("unknown result = %v, want %v: %v", got, unknown, err)
				}
				for _, other := range []error{ErrTenantDocumentDamaged, ErrTenantDocumentLost, ErrTenantDocumentTooLarge} {
					if errors.Is(err, other) {
						t.Errorf("the error wraps %v", other)
					}
				}
				doc, tmp, marker := tenantPaths(dir)
				if fileBytes(t, tmp) != nil {
					t.Error("a temporary file stayed")
				}
				if !unknown {
					if first && fileBytes(t, doc) != nil {
						t.Error("the change was not saved, but the file is there")
					}
					if !first {
						requireContentOnDisk(t, doc, tenantContentA)
					}
				}
				if err := gs.WriteTenantDocument([]byte(tenantContentB)); err != nil {
					t.Fatalf("the next write: %v", err)
				}
				requireContentOnDisk(t, doc, tenantContentB)
				if fileBytes(t, marker) == nil {
					t.Error("no marker after the next write")
				}
			}
			roles := []vfstest.Role{roleTenantDoc, roleDataDir, roleTenantMarker}
			if first {
				roles = append(roles, roleParentDir)
			}
			for _, role := range roles {
				ops := failOneOp(t, role, setup, write, check)
				// A later write asks for the marker and does no more with it.
				if want := 3; ops < want && (first || role != roleTenantMarker) {
					t.Errorf("%s: %d operations, want at least %d", role, ops, want)
				}
			}
		})
	}
}

func requireContentOnDisk(t *testing.T, doc, want string) {
	t.Helper()
	got, _, err := decodeTenantDocument(fileBytes(t, doc), nil)
	if err != nil || string(got) != want {
		t.Fatalf("content on disk = %q, %v; want %q", got, err, want)
	}
}

// Each operation of a start fails one time. A start that cannot make the file
// safe must not answer with its content.
func TestReadTenantDocument_FailureAtTheStart(t *testing.T) {
	setup := func(t *testing.T) (*GraphStorage, string) {
		dir := t.TempDir()
		gs := openTenantStore(t, dir, nil)
		data, err := encodeTenantDocument([]byte(tenantContentA), nil)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		doc, _, _ := tenantPaths(dir)
		putFile(t, doc, data)
		return gs, dir
	}
	var found bool
	read := func(gs *GraphStorage) error {
		var err error
		_, found, err = gs.ReadTenantDocument()
		return err
	}
	check := func(t *testing.T, gs *GraphStorage, dir string, key vfstest.Key, err error) {
		// The read closes the file it only reads, and that error says nothing
		// about the data.
		if err == nil && key.Op == vfstest.OpClose && key.Nth == 1 {
			return
		}
		if err == nil || found {
			t.Fatalf("found=%v err=%v", found, err)
		}
		requireTenantDocument(t, gs, tenantContentA)
	}
	for role, want := range map[vfstest.Role]int{roleTenantDoc: 5, roleDataDir: 3, roleTenantMarker: 3} {
		if ops := failOneOp(t, role, setup, read, check); ops < want {
			t.Errorf("%s: %d operations, want at least %d", role, ops, want)
		}
	}
}
