package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

func readKeyCheckFile(t *testing.T, dir string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "keycheck.json"))
	if err != nil {
		t.Fatalf("read keycheck.json: %v", err)
	}
	return data
}

func TestSetEncryption_RewritesKeyCheck(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	e2 := otherEncryptionEngine(t, "n")
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)

	gs, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, e1))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = gs.Close() }()
	if err := gs.SetEncryption(e2, &mockKeyProvider{}); err != nil {
		t.Fatalf("SetEncryption: %v", err)
	}
	data := readKeyCheckFile(t, dir)
	if err := verifyKeyCheck(data, e2); err != nil {
		t.Errorf("keycheck.json does not verify under the new engine: %v", err)
	}
	if err := verifyKeyCheck(data, e1); err == nil {
		t.Error("keycheck.json still verifies under the old engine")
	}
}

func TestSetEncryption_NilRemovesKeyCheck(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)

	gs, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, e1))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := gs.SetEncryption(nil, nil); err != nil {
		t.Fatalf("SetEncryption(nil): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "keycheck.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("keycheck.json after SetEncryption(nil): stat err = %v, want not-exist", err)
	}
	// Close before the reopen: a reopen on a live store is a separate, known
	// defect (coord task v1.4-set-encryption-live-store).
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	re, err := NewGraphStorageWithConfig(jsonConfig(dir))
	if err != nil {
		t.Fatalf("reopen without an engine: %v", err)
	}
	_ = re.Close()
}

// switchFailFS fails the open of keycheck.json.new while armed.
type switchFailFS struct {
	vfs.FileSystem
	armed atomic.Bool
}

func (f *switchFailFS) Open(name string, flag int, perm os.FileMode) (vfs.File, error) {
	if f.armed.Load() && strings.HasSuffix(name, "keycheck.json.new") {
		return nil, errors.New("injected keycheck.json.new failure")
	}
	return f.FileSystem.Open(name, flag, perm)
}

func TestSetEncryption_KeyCheckFailureRestoresRules(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	e2 := otherEncryptionEngine(t, "n")
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)
	rulesBefore := readRulesFile(t, dir)
	keyCheckBefore := readKeyCheckFile(t, dir)

	ffs := &switchFailFS{FileSystem: vfs.Default()}
	cfg := encryptedRulesConfig(dir, e1)
	cfg.FS = ffs
	gs, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ffs.armed.Store(true)
	err = gs.SetEncryption(e2, &mockKeyProvider{})
	ffs.armed.Store(false)
	if err == nil {
		_ = gs.Close()
		t.Fatal("SetEncryption with a failing keycheck.json write: want an error, got nil")
	}
	if !strings.Contains(err.Error(), "keycheck.json") {
		t.Errorf("error %q does not name keycheck.json", err)
	}
	if got := readRulesFile(t, dir); !bytes.Equal(got, rulesBefore) {
		t.Error("rules.json bytes changed after the failed SetEncryption")
	}
	if got := readKeyCheckFile(t, dir); !bytes.Equal(got, keyCheckBefore) {
		t.Error("keycheck.json bytes changed after the failed SetEncryption")
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	re, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, e1))
	if err != nil {
		t.Fatalf("reopen with the old engine: %v", err)
	}
	_ = re.Close()
}

const (
	roleDir   vfstest.Role = "dir"
	roleRules vfstest.Role = "rules"
)

// classifyDirAndRules puts opens of the data directory itself in roleDir, so
// a test can fail the directory sync that follows a rename or a remove, and
// opens of rules.json.new in roleRules.
func classifyDirAndRules(dir string) vfstest.Classifier {
	return func(op vfstest.Op, name string, _ int) vfstest.Role {
		switch {
		case filepath.Clean(name) == filepath.Clean(dir):
			return roleDir
		case strings.HasSuffix(name, "rules.json.new"):
			return roleRules
		}
		return vfstest.RoleUnknown
	}
}

func openWithFS(t *testing.T, dir string, e *encryption.Engine, fsys vfs.FileSystem) *GraphStorage {
	t.Helper()
	cfg := encryptedRulesConfig(dir, e)
	cfg.FS = fsys
	gs, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return gs
}

func assertOpensWith(t *testing.T, dir string, e *encryption.Engine) {
	t.Helper()
	re, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, e))
	if err != nil {
		t.Fatalf("reopen with the original engine: %v", err)
	}
	_ = re.Close()
}

// The directory sync follows the keycheck.json rename, so the failure comes
// after the file changed. SetEncryption must put keycheck.json back too.
func TestSetEncryption_KeyCheckSyncFailureRestoresBothFiles(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)
	rulesBefore := readRulesFile(t, dir)
	keyCheckBefore := readKeyCheckFile(t, dir)

	rfs := vfstest.NewRoles(vfs.Default(), "dirsync", classifyDirAndRules(dir))
	gs := openWithFS(t, dir, e1, rfs)
	// Directory opens during SetEncryption: #1 rules.json publish, #2 keycheck.json publish.
	rfs.FailAtKey(vfstest.Key{Role: roleDir, Op: vfstest.OpOpen, Nth: 2})
	err := gs.SetEncryption(otherEncryptionEngine(t, "n"), &mockKeyProvider{})
	if !rfs.Fired() {
		t.Fatal("the injected directory-open failure never fired")
	}
	if err == nil {
		_ = gs.Close()
		t.Fatal("SetEncryption: want an error, got nil")
	}
	if got := readRulesFile(t, dir); !bytes.Equal(got, rulesBefore) {
		t.Error("rules.json bytes changed after the failed SetEncryption")
	}
	if got := readKeyCheckFile(t, dir); !bytes.Equal(got, keyCheckBefore) {
		t.Error("keycheck.json bytes changed after the failed call")
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertOpensWith(t, dir, e1)
}

// The nil-engine path removes keycheck.json, then syncs the directory. Fail
// the sync, so the file is already gone when the error returns.
func TestSetEncryption_NilKeyCheckFailureRestoresRules(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)
	rulesBefore := readRulesFile(t, dir)
	keyCheckBefore := readKeyCheckFile(t, dir)

	rfs := vfstest.NewRoles(vfs.Default(), "dirsync", classifyDirAndRules(dir))
	gs := openWithFS(t, dir, e1, rfs)
	// Directory opens during SetEncryption(nil): #1 rules.json publish, #2 after the remove.
	rfs.FailAtKey(vfstest.Key{Role: roleDir, Op: vfstest.OpOpen, Nth: 2})
	err := gs.SetEncryption(nil, nil)
	if !rfs.Fired() {
		t.Fatal("the injected directory-open failure never fired")
	}
	if err == nil {
		_ = gs.Close()
		t.Fatal("SetEncryption(nil): want an error, got nil")
	}
	if got := readRulesFile(t, dir); !bytes.Equal(got, rulesBefore) {
		t.Error("rules.json bytes changed after the failed SetEncryption(nil)")
	}
	if got := readKeyCheckFile(t, dir); !bytes.Equal(got, keyCheckBefore) {
		t.Error("keycheck.json bytes changed after the failed call")
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertOpensWith(t, dir, e1)
}

// When the restore of rules.json also fails, the error names both files and
// the key each one is under.
func TestSetEncryption_DoubleFailureNamesBothFilesAndKeys(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)

	rfs := vfstest.NewRoles(vfs.Default(), "rules", classifyDirAndRules(dir))
	kfs := &switchFailFS{FileSystem: rfs}
	gs := openWithFS(t, dir, e1, kfs)
	defer func() { _ = gs.Close() }()
	kfs.armed.Store(true)
	// rules.json.new opens: #1 the rewrite, #2 the restore.
	rfs.FailAtKey(vfstest.Key{Role: roleRules, Op: vfstest.OpOpen, Nth: 2})
	err := gs.SetEncryption(otherEncryptionEngine(t, "n"), &mockKeyProvider{})
	kfs.armed.Store(false)
	if err == nil {
		t.Fatal("SetEncryption: want an error, got nil")
	}
	for _, want := range []string{"rules.json is under the new key", "keycheck.json is under the old key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

// The rules.json restore can fail at the directory sync after its rename. The
// file then holds its original bytes, and the error must say so.
func TestSetEncryption_DoubleFailureReportsRestoredRulesAsOldKey(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)
	rulesBefore := readRulesFile(t, dir)

	rfs := vfstest.NewRoles(vfs.Default(), "rules", classifyDirAndRules(dir))
	kfs := &switchFailFS{FileSystem: rfs}
	gs := openWithFS(t, dir, e1, kfs)
	defer func() { _ = gs.Close() }()
	kfs.armed.Store(true)
	// Directory opens: #1 the rules.json rewrite, #2 the rules.json restore.
	rfs.FailAtKey(vfstest.Key{Role: roleDir, Op: vfstest.OpOpen, Nth: 2})
	err := gs.SetEncryption(otherEncryptionEngine(t, "n"), &mockKeyProvider{})
	kfs.armed.Store(false)
	if !rfs.Fired() {
		t.Fatal("the injected directory-open failure never fired")
	}
	if err == nil {
		t.Fatal("SetEncryption: want an error, got nil")
	}
	if got := readRulesFile(t, dir); !bytes.Equal(got, rulesBefore) {
		t.Fatal("precondition: rules.json should hold its original bytes after the rename")
	}
	for _, want := range []string{"rules.json is under the old key", "keycheck.json is under the old key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

// The rules.json rewrite can fail at the directory sync after its rename. The
// file is then under the new key while keycheck.json is under the old one, so
// SetEncryption must put rules.json back.
func TestSetEncryption_RulesSyncFailureRestoresRules(t *testing.T) {
	dir := t.TempDir()
	e1 := testEncryptionEngine(t)
	registerAndClose(t, encryptedRulesConfig(dir, e1), sealedTestRule)
	rulesBefore := readRulesFile(t, dir)
	keyCheckBefore := readKeyCheckFile(t, dir)

	rfs := vfstest.NewRoles(vfs.Default(), "dirsync", classifyDirAndRules(dir))
	gs := openWithFS(t, dir, e1, rfs)
	// Directory opens during SetEncryption: #1 is the rules.json publish.
	rfs.FailAtKey(vfstest.Key{Role: roleDir, Op: vfstest.OpOpen, Nth: 1})
	err := gs.SetEncryption(otherEncryptionEngine(t, "n"), &mockKeyProvider{})
	if !rfs.Fired() {
		t.Fatal("the injected directory-open failure never fired")
	}
	if err == nil {
		_ = gs.Close()
		t.Fatal("SetEncryption: want an error, got nil")
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := readRulesFile(t, dir); !bytes.Equal(got, rulesBefore) {
		t.Error("rules.json bytes changed after the failed SetEncryption")
	}
	if got := readKeyCheckFile(t, dir); !bytes.Equal(got, keyCheckBefore) {
		t.Error("keycheck.json bytes changed after the failed SetEncryption")
	}
	assertOpensWith(t, dir, e1)
}
