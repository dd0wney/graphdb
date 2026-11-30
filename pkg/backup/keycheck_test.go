package backup_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/dd0wney/graphdb/pkg/backup"
	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/storage"
)

func keyCheckEngine(t *testing.T, b byte) *encryption.Engine {
	t.Helper()
	e, err := encryption.NewEngine(bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func openEncrypted(dir string, e *encryption.Engine) (*storage.GraphStorage, error) {
	cfg := storage.DefaultStorageConfig(dir)
	cfg.EncryptionEngine = e
	return storage.NewGraphStorageWithConfig(cfg)
}

// TestArchive_IncludesKeyCheck proves a backup carries keycheck.json, so a
// restored directory still refuses a wrong key (spec 3.4, test 9).
func TestArchive_IncludesKeyCheck(t *testing.T) {
	e1, e2 := keyCheckEngine(t, 'k'), keyCheckEngine(t, 'w')
	srcDir := t.TempDir()
	gs, err := openEncrypted(srcDir, e1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gs.CreateNodeWithTenant("t1", []string{"P"}, map[string]storage.Value{"n": storage.StringValue("x")}); err != nil {
		t.Fatal(err)
	}
	if err := gs.Snapshot(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := backup.WriteArchive(&buf, srcDir, "test"); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if err := gs.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(srcDir, "keycheck.json"))
	if err != nil {
		t.Fatalf("source has no keycheck.json: %v", err)
	}

	// The manifest must list the file.
	gz, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	listed := false
	for {
		hdr, nerr := tr.Next()
		if nerr == io.EOF {
			break
		}
		if nerr != nil {
			t.Fatal(nerr)
		}
		if hdr.Name != backup.ManifestName {
			continue
		}
		var m backup.Manifest
		b, _ := io.ReadAll(tr)
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for _, f := range m.Files {
			if f.Path == "keycheck.json" {
				listed = true
			}
		}
	}
	if !listed {
		t.Fatal("manifest does not list keycheck.json")
	}

	dst := t.TempDir()
	if err := backup.Extract(bytes.NewReader(buf.Bytes()), dst); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "keycheck.json"))
	if err != nil {
		t.Fatalf("restore has no keycheck.json: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("restored keycheck.json differs from the source")
	}

	if _, err := openEncrypted(dst, e2); !errors.Is(err, storage.ErrEncryptionKeyMismatch) {
		t.Fatalf("wrong key on restored dir: want ErrEncryptionKeyMismatch, got %v", err)
	}
	gs2, err := openEncrypted(dst, e1)
	if err != nil {
		t.Fatalf("right key on restored dir: %v", err)
	}
	_ = gs2.Close()
}
