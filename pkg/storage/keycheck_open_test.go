package storage

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

// snapshotFiles reads every regular file under dir except LOCK.
func snapshotFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() == "LOCK" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotFiles: %v", err)
	}
	return out
}

func assertSameFiles(t *testing.T, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Errorf("file set changed: before %d files, after %d files", len(before), len(after))
	}
	for name, b := range before {
		a, ok := after[name]
		if !ok {
			t.Errorf("file %s was removed", name)
		} else if !bytes.Equal(a, b) {
			t.Errorf("file %s changed", name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("file %s was created", name)
		}
	}
}

// createEncryptedStore opens an encrypted store with one node and closes it.
func createEncryptedStore(t *testing.T, dir string) {
	t.Helper()
	gs, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, testEncryptionEngine(t)))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := gs.CreateNode([]string{"KeyCheckNode"}, map[string]Value{"n": StringValue("v")}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestKeyCheck_WrongKeyRefusedBeforeAnyWrite(t *testing.T) {
	dir := t.TempDir()
	createEncryptedStore(t, dir)
	before := snapshotFiles(t, dir)

	_, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, otherEncryptionEngine(t, "w")))
	if !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Fatalf("wrong-key open: err = %v, want ErrEncryptionKeyMismatch", err)
	}
	assertSameFiles(t, before, snapshotFiles(t, dir))

	gs, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, testEncryptionEngine(t)))
	if err != nil {
		t.Fatalf("right-key open: %v", err)
	}
	defer func() { _ = gs.Close() }()
	if n := len(gs.GetAllNodesAcrossTenants()); n != 1 {
		t.Errorf("nodes = %d, want 1", n)
	}
}

func TestKeyCheck_WrongKeyOtherWALModeCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	createEncryptedStore(t, dir)

	cfg := encryptedRulesConfig(dir, otherEncryptionEngine(t, "w"))
	cfg.EnableCompression = true
	if _, err := NewGraphStorageWithConfig(cfg); !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Fatalf("err = %v, want ErrEncryptionKeyMismatch", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal", "wal_compressed.log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wal_compressed.log exists after a refused open (stat err = %v)", err)
	}
}

func TestKeyCheck_NoEngineRefused(t *testing.T) {
	dir := t.TempDir()
	createEncryptedStore(t, dir)
	if _, err := NewGraphStorageWithConfig(jsonConfig(dir)); !errors.Is(err, ErrEncryptionRequired) {
		t.Fatalf("err = %v, want ErrEncryptionRequired", err)
	}
}

func TestKeyCheck_DamagedRefusedAndKept(t *testing.T) {
	dir := t.TempDir()
	createEncryptedStore(t, dir)
	path := filepath.Join(dir, "keycheck.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, testEncryptionEngine(t))); !errors.Is(err, ErrKeyCheckDamaged) {
		t.Fatalf("err = %v, want ErrKeyCheckDamaged", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "{" {
		t.Errorf("keycheck.json = %q, %v; want it kept as {", got, err)
	}
}

func TestKeyCheck_UpgradeWritesOnRightKey(t *testing.T) {
	dir := t.TempDir()
	createEncryptedStore(t, dir)
	path := filepath.Join(dir, "keycheck.json")
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove keycheck.json (it should exist after create): %v", err)
	}

	if _, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, otherEncryptionEngine(t, "w"))); err == nil {
		t.Fatal("wrong-key open on a store with no keycheck.json: want an error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("keycheck.json exists after a refused open (stat err = %v)", err)
	}

	e1 := testEncryptionEngine(t)
	gs, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, e1))
	if err != nil {
		t.Fatalf("right-key open: %v", err)
	}
	defer func() { _ = gs.Close() }()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("keycheck.json not written: %v", err)
	}
	if err := verifyKeyCheck(data, e1); err != nil {
		t.Errorf("keycheck.json does not verify with the right key: %v", err)
	}
}

func TestKeyCheck_LegacySnapshotWrongKeyWritesNothing(t *testing.T) {
	engine := testEncryptionEngine(t)
	data := writeSnapshotToDir(t, t.TempDir(), nil)
	encrypted, err := engine.Encrypt(data[snapshotHeaderSize:])
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), encrypted, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, otherEncryptionEngine(t, "w"))); err == nil {
		t.Fatal("wrong-key open of a legacy encrypted snapshot: want an error")
	}
	if _, err := os.Stat(filepath.Join(dir, "keycheck.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("keycheck.json exists after a refused open (stat err = %v)", err)
	}
}

func TestKeyCheck_OnlyKeyCheckLeft(t *testing.T) {
	dir := t.TempDir()
	createEncryptedStore(t, dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "LOCK" || e.Name() == "keycheck.json" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "keycheck.json")); err != nil {
		t.Fatalf("keycheck.json missing after create: %v", err)
	}
	if _, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, otherEncryptionEngine(t, "w"))); !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Fatalf("wrong-key open: err = %v, want ErrEncryptionKeyMismatch", err)
	}
	gs, err := NewGraphStorageWithConfig(encryptedRulesConfig(dir, testEncryptionEngine(t)))
	if err != nil {
		t.Fatalf("right-key open: %v", err)
	}
	_ = gs.Close()
}

// failKeyCheckWriteFS fails any open of keycheck.json.new.
type failKeyCheckWriteFS struct{ vfs.FileSystem }

func (f failKeyCheckWriteFS) Open(name string, flag int, perm os.FileMode) (vfs.File, error) {
	if strings.HasSuffix(name, "keycheck.json.new") {
		return nil, errors.New("injected keycheck.json.new failure")
	}
	return f.FileSystem.Open(name, flag, perm)
}

func TestKeyCheck_FailedWriteFailsOpen(t *testing.T) {
	cfg := encryptedRulesConfig(t.TempDir(), testEncryptionEngine(t))
	cfg.FS = failKeyCheckWriteFS{vfs.Default()}
	gs, err := NewGraphStorageWithConfig(cfg)
	if err == nil {
		_ = gs.Close()
		t.Fatal("open with a failing keycheck.json write: want an error, got nil")
	}
	if !strings.Contains(err.Error(), "keycheck.json") {
		t.Errorf("error %q does not name keycheck.json", err)
	}
}

func TestKeyCheck_EphemeralStoreWritesNoKeyCheck(t *testing.T) {
	dir := t.TempDir()
	cfg := encryptedRulesConfig(dir, testEncryptionEngine(t))
	cfg.Ephemeral = true
	gs, err := NewGraphStorageWithConfig(cfg)
	if err != nil {
		t.Fatalf("open ephemeral: %v", err)
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "keycheck.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("keycheck.json after an Ephemeral open: stat err = %v, want not-exist", err)
	}
}

func TestKeyCheck_BulkImportModeChecksAndWrites(t *testing.T) {
	dir := t.TempDir()
	bulk := func(engine *encryption.Engine) StorageConfig {
		cfg := encryptedRulesConfig(dir, engine)
		cfg.BulkImportMode = true
		return cfg
	}
	e1 := testEncryptionEngine(t)
	gs, err := NewGraphStorageWithConfig(bulk(e1))
	if err != nil {
		t.Fatalf("first bulk open: %v", err)
	}
	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := verifyKeyCheck(readKeyCheckFile(t, dir), e1); err != nil {
		t.Fatalf("keycheck.json after a BulkImportMode open does not verify: %v", err)
	}
	_, err = NewGraphStorageWithConfig(bulk(otherEncryptionEngine(t, "w")))
	if !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Errorf("BulkImportMode open with a wrong key: err = %v, want ErrEncryptionKeyMismatch", err)
	}
}
