package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/vfs/vfstest"
)

func wrongKeyEngine(t *testing.T) *encryption.Engine {
	t.Helper()
	e, err := encryption.NewEngine(bytes.Repeat([]byte("w"), 32))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return e
}

// passThroughEngine does not authenticate: Decrypt returns its input. It lets
// the test prove the prefix check works without the AEAD tag.
type passThroughEngine struct{}

func (passThroughEngine) Encrypt(b []byte) ([]byte, error) { return b, nil }
func (passThroughEngine) Decrypt(b []byte) ([]byte, error) { return b, nil }

func TestKeyCheck_RoundTrip(t *testing.T) {
	e1 := testEncryptionEngine(t)
	a, err := sealKeyCheck(e1)
	if err != nil {
		t.Fatalf("sealKeyCheck: %v", err)
	}
	if err := verifyKeyCheck(a, e1); err != nil {
		t.Fatalf("verifyKeyCheck: %v", err)
	}
	b, err := sealKeyCheck(e1)
	if err != nil {
		t.Fatalf("sealKeyCheck 2: %v", err)
	}
	if bytes.Equal(a, b) {
		t.Fatal("two seals of one engine gave identical bytes")
	}
}

func TestKeyCheck_WrongKey(t *testing.T) {
	data, err := sealKeyCheck(testEncryptionEngine(t))
	if err != nil {
		t.Fatalf("sealKeyCheck: %v", err)
	}
	err = verifyKeyCheck(data, wrongKeyEngine(t))
	if !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Fatalf("want ErrEncryptionKeyMismatch, got %v", err)
	}
}

func TestKeyCheck_PrefixChecked(t *testing.T) {
	// Sealed without the prefix: pass-through Decrypt hands the junk back.
	data := []byte(`{"version":1,"sealed":"` + "AAECAwQFBgcICQoLDA0ODxAREhMUFRYX" + `"}`)
	err := verifyKeyCheck(data, passThroughEngine{})
	if !errors.Is(err, ErrEncryptionKeyMismatch) {
		t.Fatalf("want ErrEncryptionKeyMismatch, got %v", err)
	}
}

func TestKeyCheck_Damaged(t *testing.T) {
	for _, in := range []string{
		`{`,
		`{"version":2,"sealed":"AA=="}`,
		`{"version":1,"sealed":"!!"}`,
		``,
	} {
		err := verifyKeyCheck([]byte(in), testEncryptionEngine(t))
		if !errors.Is(err, ErrKeyCheckDamaged) {
			t.Errorf("input %q: want ErrKeyCheckDamaged, got %v", in, err)
		}
	}
}

func TestKeyCheck_ErrorsHideBytes(t *testing.T) {
	data, _ := sealKeyCheck(testEncryptionEngine(t))
	err := verifyKeyCheck(data, wrongKeyEngine(t))
	if err == nil || bytes.Contains([]byte(err.Error()), data) {
		t.Fatalf("error must not carry file bytes: %v", err)
	}
}

func newKeyCheckStore(t *testing.T, fsys vfs.FileSystem) *GraphStorage {
	t.Helper()
	return &GraphStorage{dataDir: t.TempDir(), fs: fsys}
}

func TestWriteKeyCheck_CrashLeavesOldFile(t *testing.T) {
	faults := vfstest.NewFaults(vfs.OS(), "keycheck-crash")
	gs := newKeyCheckStore(t, faults)
	e1 := testEncryptionEngine(t)
	if err := gs.writeKeyCheck(e1); err != nil {
		t.Fatalf("first write: %v", err)
	}
	path := keyCheckPath(gs.dataDir)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	faults.FailSync(vfstest.Once)
	if err := gs.writeKeyCheck(e1); err == nil {
		t.Fatal("write succeeded despite an injected sync fault")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("keycheck.json changed after a failed write")
	}
}

func TestWriteKeyCheck_NilEngineRemoves(t *testing.T) {
	gs := newKeyCheckStore(t, vfs.OS())
	if err := gs.writeKeyCheck(testEncryptionEngine(t)); err != nil {
		t.Fatal(err)
	}
	path := keyCheckPath(gs.dataDir)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file missing after write: %v", err)
	}
	if err := gs.writeKeyCheck(nil); err != nil {
		t.Fatalf("nil write: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still present: %v", err)
	}
	if err := gs.writeKeyCheck(nil); err != nil {
		t.Fatalf("second nil write: %v", err)
	}
}

func TestWriteKeyCheck_ReplacesLeftoverTemp(t *testing.T) {
	gs := newKeyCheckStore(t, vfs.OS())
	path := keyCheckPath(gs.dataDir)
	if err := os.WriteFile(path+".new", bytes.Repeat([]byte("junk"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	e1 := testEncryptionEngine(t)
	if err := gs.writeKeyCheck(e1); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyKeyCheck(data, e1); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if _, err := os.Stat(path + ".new"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}
}

func TestWriteFileAtomic_PathInDataDir(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.json")
	if err := writeFileAtomic(vfs.OS(), p, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "hi" {
		t.Fatalf("got %q", got)
	}
}
