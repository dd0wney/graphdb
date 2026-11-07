package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dd0wney/graphdb/pkg/vfs"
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
