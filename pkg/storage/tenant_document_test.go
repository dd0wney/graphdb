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
	"time"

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

func TestWriteTenantDocument_AfterCloseIsRefused(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	doc, _, _ := tenantPaths(dir)
	if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	before := fileBytes(t, doc)
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := gs.WriteTenantDocument([]byte(tenantContentB)); !errors.Is(err, ErrStorageClosed) {
		t.Errorf("write: want ErrStorageClosed, got %v", err)
	}
	if _, found, err := gs.ReadTenantDocument(); !errors.Is(err, ErrStorageClosed) || found {
		t.Errorf("read: want ErrStorageClosed, got found=%v err=%v", found, err)
	}
	if !bytes.Equal(before, fileBytes(t, doc)) {
		t.Error("the file changed")
	}
}

// Another process can open the directory the moment LOCK is free, so no write
// of this store can be in progress then.
func TestClose_WaitsForATenantWrite(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	rfs := vfstest.NewRoles(vfs.OS(), "tenant", func(op vfstest.Op, name string, flag int) vfstest.Role {
		if op == vfstest.OpRemove {
			return vfstest.RoleUnknown
		}
		return classifyTenantFiles(dir)(op, name, flag)
	})
	// Open, write, then the fsync of the temporary file.
	pause := rfs.PauseBeforeNthOpForRole(t, roleTenantDoc, 3)
	gs.fs = rfs

	written := make(chan error, 1)
	go func() { written <- gs.WriteTenantDocument([]byte(tenantContentA)) }()
	pause.Wait(t, 5*time.Second)
	closed := make(chan error, 1)
	go func() { closed <- gs.Close() }()

	select {
	case err := <-closed:
		t.Errorf("Close returned during a write: %v", err)
		closed <- err
	case <-time.After(500 * time.Millisecond):
	}
	if release, err := vfs.LockFile(vfs.OS(), filepath.Join(dir, dataDirLockFile)); err == nil {
		t.Error("LOCK is free during a write")
		if err := release(); err != nil {
			t.Fatalf("release: %v", err)
		}
	} else if !errors.Is(err, vfs.ErrLocked) {
		t.Fatalf("lock: %v", err)
	}

	pause.Release(nil)
	if err := <-written; err != nil {
		t.Errorf("write: %v", err)
	}
	if err := <-closed; err != nil {
		t.Errorf("close: %v", err)
	}
	doc, _, _ := tenantPaths(dir)
	requireContentOnDisk(t, doc, tenantContentA)
}

// rekeyConfig is a store that can change its key: an mmap snapshot is plain.
func rekeyConfig(dir string, engine encryption.EncryptDecrypter) StorageConfig {
	cfg := DefaultStorageConfig(dir)
	cfg.UseMmapSnapshot = false
	cfg.EncryptionEngine = engine
	return cfg
}

func openJSONStore(t *testing.T, dir string, engine encryption.EncryptDecrypter) *GraphStorage {
	t.Helper()
	gs, err := NewGraphStorageWithConfig(rekeyConfig(dir, engine))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return gs
}

func TestSetEncryption_RewritesTheTenantDocument(t *testing.T) {
	e1, e2 := testEncryptionEngine(t), otherEncryptionEngine(t, "n")
	for name, c := range map[string]struct{ from, to encryption.EncryptDecrypter }{
		"plain to key": {nil, e1},
		"key to key":   {e1, e2},
		"key to plain": {e1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			gs := openJSONStore(t, dir, c.from)
			if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
				t.Fatalf("write: %v", err)
			}
			if err := gs.SetEncryption(c.to, &mockKeyProvider{}); err != nil {
				t.Fatalf("SetEncryption: %v", err)
			}
			doc, _, _ := tenantPaths(dir)
			got, sealed, err := decodeTenantDocument(fileBytes(t, doc), c.to)
			if err != nil || string(got) != tenantContentA || sealed != (c.to != nil) {
				t.Fatalf("after the key change: %q sealed=%v err=%v", got, sealed, err)
			}
			if err := gs.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			re := openJSONStore(t, dir, c.to)
			defer func() { _ = re.Close() }()
			requireTenantDocument(t, re, tenantContentA)
		})
	}

	t.Run("absent stays absent", func(t *testing.T) {
		dir := t.TempDir()
		gs := openJSONStore(t, dir, e1)
		defer func() { _ = gs.Close() }()
		if err := gs.SetEncryption(e2, &mockKeyProvider{}); err != nil {
			t.Fatalf("SetEncryption: %v", err)
		}
		doc, _, marker := tenantPaths(dir)
		if fileBytes(t, doc) != nil || fileBytes(t, marker) != nil {
			t.Error("a key change made a tenant file")
		}
	})
}

func TestSetEncryption_DamagedTenantDocumentChangesNothing(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	gs := openJSONStore(t, dir, e1)
	defer func() { _ = gs.Close() }()
	doc, _, _ := tenantPaths(dir)
	putFile(t, doc, []byte(`SECRET`))
	keyCheck := readKeyCheckFile(t, dir)
	err := gs.SetEncryption(otherEncryptionEngine(t, "n"), &mockKeyProvider{})
	if !errors.Is(err, ErrTenantDocumentDamaged) {
		t.Fatalf("want ErrTenantDocumentDamaged, got %v", err)
	}
	if string(fileBytes(t, doc)) != `SECRET` || !bytes.Equal(readKeyCheckFile(t, dir), keyCheck) {
		t.Error("a refused key change changed a file")
	}
}

const (
	roleKeyCheck vfstest.Role = "keycheck"
	roleRuleFile vfstest.Role = "rule-file"
)

func classifyKeyedFiles(dir string) vfstest.Classifier {
	tenant := classifyTenantFiles(dir)
	return func(op vfstest.Op, name string, flag int) vfstest.Role {
		switch strings.TrimSuffix(filepath.Base(name), ".new") {
		case "keycheck.json":
			return roleKeyCheck
		case "rules.json":
			return roleRuleFile
		}
		return tenant(op, name, flag)
	}
}

func TestSetEncryption_RestoresAllThreeFiles(t *testing.T) {
	e1 := testEncryptionEngine(t)
	for name, to := range map[string]encryption.EncryptDecrypter{"new key": otherEncryptionEngine(t, "n"), "no key": nil} {
		for _, role := range []vfstest.Role{roleRuleFile, roleTenantDoc, roleKeyCheck, roleDataDir} {
			t.Run(name+"/"+string(role), func(t *testing.T) {
				failures := 0
				for n := 1; ; n++ {
					dir := t.TempDir()
					gs := openJSONStore(t, dir, e1)
					if err := gs.RegisterUniquenessRule(sealedTestRule); err != nil {
						t.Fatalf("register: %v", err)
					}
					if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
						t.Fatalf("write: %v", err)
					}
					paths := []string{uniquenessRulesPath(dir), tenantDocumentPath(dir), keyCheckPath(dir)}
					before := make([][]byte, len(paths))
					for i, path := range paths {
						before[i] = fileBytes(t, path)
					}

					rfs := vfstest.NewRoles(vfs.OS(), "rekey", classifyKeyedFiles(dir))
					rfs.FailNthOpForRole(role, n)
					gs.fs = rfs
					err := gs.SetEncryption(to, &mockKeyProvider{})
					gs.fs = vfs.OS()
					key, fired := rfs.FiredKey()

					want := e1
					if err == nil {
						// No fault fired, or it hit a read whose result only
						// words an error message.
						if fired && key.Op != vfstest.OpOpen && key.Op != vfstest.OpRead && key.Op != vfstest.OpClose {
							t.Errorf("%s: SetEncryption reported success", key)
						}
					} else {
						failures++
						for i, path := range paths {
							if !bytes.Equal(fileBytes(t, path), before[i]) {
								t.Errorf("%s: %s changed after %v", key, filepath.Base(path), err)
							}
						}
					}
					if fileBytes(t, tenantDocumentPath(dir)+".new") != nil {
						t.Errorf("%s: a temporary file stayed", key)
					}
					if err := gs.Close(); err != nil {
						t.Fatalf("%s: close: %v", key, err)
					}
					var openWith encryption.EncryptDecrypter = want
					if err == nil {
						openWith = to
					}
					re := openJSONStore(t, dir, openWith)
					requireTenantDocument(t, re, tenantContentA)
					if err := re.Close(); err != nil {
						t.Fatalf("%s: close: %v", key, err)
					}
					if !fired {
						break
					}
				}
				if failures == 0 {
					t.Errorf("no fault of %s made SetEncryption fail", role)
				}
			})
		}
	}
}

// A write that ran beside a key change would seal the document under the old
// key after the change rewrote it, and no key would then open the store.
func TestSetEncryption_HoldsOffATenantWrite(t *testing.T) {
	dir := t.TempDir()
	e1, e2 := testEncryptionEngine(t), otherEncryptionEngine(t, "n")
	gs := openJSONStore(t, dir, e1)
	defer func() { _ = gs.Close() }()
	if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	rfs := vfstest.NewRoles(vfs.OS(), "rekey", classifyKeyedFiles(dir))
	// Read of the old keycheck.json (open, reads, close), then its publish. The
	// rename is after the tenant document and before the new key is active.
	pause := rfs.PauseBeforeNthOpForRole(t, roleKeyCheck, keyCheckRenameOp(t))
	gs.fs = rfs

	changed := make(chan error, 1)
	go func() { changed <- gs.SetEncryption(e2, &mockKeyProvider{}) }()
	pause.Wait(t, 5*time.Second)
	written := make(chan error, 1)
	go func() { written <- gs.WriteTenantDocument([]byte(tenantContentB)) }()
	select {
	case err := <-written:
		t.Errorf("a write ran during the key change: %v", err)
		written <- err
	case <-time.After(500 * time.Millisecond):
	}
	pause.Release(nil)
	if err := <-changed; err != nil {
		t.Fatalf("SetEncryption: %v", err)
	}
	if err := <-written; err != nil {
		t.Fatalf("write: %v", err)
	}
	doc, _, _ := tenantPaths(dir)
	got, _, err := decodeTenantDocument(fileBytes(t, doc), e2)
	if err != nil || string(got) != tenantContentB {
		t.Fatalf("under the new key: %q, %v", got, err)
	}
}

// keyCheckRenameOp counts the operations on keycheck.json up to its rename, so
// that the test above does not hold a number that a new read would move.
func keyCheckRenameOp(t *testing.T) int {
	t.Helper()
	dir := t.TempDir()
	gs := openJSONStore(t, dir, testEncryptionEngine(t))
	defer func() { _ = gs.Close() }()
	rfs := vfstest.NewRoles(vfs.OS(), "count", classifyKeyedFiles(dir))
	gs.fs = rfs
	if err := gs.SetEncryption(otherEncryptionEngine(t, "n"), &mockKeyProvider{}); err != nil {
		t.Fatalf("SetEncryption: %v", err)
	}
	for i, op := range rfs.Trace(roleKeyCheck) {
		if op == vfstest.OpRename.String() {
			return i + 1
		}
	}
	t.Fatal("no rename of keycheck.json")
	return 0
}

// An fsync that failed must not run again on the same file. A temporary file
// that an earlier run left is such a file. The link shows whether a write used
// it again.
func TestWriteTenantDocument_UsesANewTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	gs := openTenantStore(t, dir, nil)
	_, tmp, _ := tenantPaths(dir)
	putFile(t, tmp, []byte("left behind"))
	witness := tmp + ".witness"
	if err := os.Link(tmp, witness); err != nil {
		t.Skipf("no hard links: %v", err)
	}
	if err := gs.WriteTenantDocument([]byte(tenantContentA)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := string(fileBytes(t, witness)); got != "left behind" {
		t.Errorf("the write used the old temporary file again: %q", got)
	}
}
