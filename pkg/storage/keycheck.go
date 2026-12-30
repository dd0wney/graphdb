package storage

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

const (
	keyCheckFileName = "keycheck.json"
	keyCheckVersion  = 1
	// keyCheckPrefix guards a custom EncryptDecrypter whose Decrypt does not
	// authenticate: a wrong key could then "succeed" with garbage.
	keyCheckPrefix = "graphdb-keycheck-v1\n"
	keyCheckRandom = 32
)

// keyCheckDocument is the on-disk shape. Sealed is base64 in JSON. The version
// is independent of every other graphdb on-disk format.
type keyCheckDocument struct {
	Version int    `json:"version"`
	Sealed  []byte `json:"sealed"`
}

// keyCheckPath returns the keycheck.json path for a data directory.
func keyCheckPath(dataDir string) string {
	return filepath.Join(dataDir, keyCheckFileName)
}

// sealKeyCheck returns the bytes of a new keycheck.json: a random plaintext
// with a fixed prefix, sealed by engine. The random part makes every seal
// differ, so no two stores share a sealed value.
func sealKeyCheck(engine encryption.EncryptDecrypter) ([]byte, error) {
	plain := make([]byte, len(keyCheckPrefix)+keyCheckRandom)
	copy(plain, keyCheckPrefix)
	if _, err := rand.Read(plain[len(keyCheckPrefix):]); err != nil {
		return nil, fmt.Errorf("key check: random: %w", err)
	}
	sealed, err := engine.Encrypt(plain)
	if err != nil {
		return nil, fmt.Errorf("key check: encrypt: %w", err)
	}
	data, err := json.Marshal(keyCheckDocument{Version: keyCheckVersion, Sealed: sealed})
	if err != nil {
		return nil, fmt.Errorf("key check: marshal: %w", err)
	}
	return data, nil
}

// verifyKeyCheck returns nil when engine opens data. It wraps
// ErrKeyCheckDamaged when data does not parse, and ErrEncryptionKeyMismatch
// when engine cannot open it. No error carries the file bytes.
func verifyKeyCheck(data []byte, engine encryption.EncryptDecrypter) error {
	var doc keyCheckDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		// The json error can quote input, so name only the class of fault.
		return fmt.Errorf("%w: not valid JSON with a base64 sealed field", ErrKeyCheckDamaged)
	}
	if doc.Version != keyCheckVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrKeyCheckDamaged, doc.Version)
	}
	if len(doc.Sealed) == 0 {
		return fmt.Errorf("%w: sealed field is empty", ErrKeyCheckDamaged)
	}
	plain, err := engine.Decrypt(doc.Sealed)
	if err != nil {
		return fmt.Errorf("%w: the sealed value did not decrypt", ErrEncryptionKeyMismatch)
	}
	if !bytes.HasPrefix(plain, []byte(keyCheckPrefix)) {
		return fmt.Errorf("%w: the decrypted value lacks the key-check prefix", ErrEncryptionKeyMismatch)
	}
	return nil
}

// writeKeyCheck publishes keycheck.json sealed with engine. A nil engine
// removes the file; a missing file is not an error. Either way the parent
// directory is synced so the change survives a crash.
func (gs *GraphStorage) writeKeyCheck(engine encryption.EncryptDecrypter) error {
	path := keyCheckPath(gs.dataDir)
	if engine == nil {
		if err := gs.fs.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("key check: remove %s: %w", path, err)
		}
		if err := vfs.SyncParentDir(gs.fs, path); err != nil {
			return fmt.Errorf("key check: sync data directory after removing %s: %w", path, err)
		}
		return nil
	}
	data, err := sealKeyCheck(engine)
	if err != nil {
		return err
	}
	return writeFileAtomic(gs.fs, path, data)
}

// atomicWriteError tells a caller at which side of the rename writeFileAtomic
// failed. Before the rename the old file is certainly there. At the rename or
// after it, a restart can show either file.
type atomicWriteError struct {
	renameReached bool
	err           error
}

func (e *atomicWriteError) Error() string { return e.err.Error() }

func (e *atomicWriteError) Unwrap() error { return e.err }

// writeFileAtomic replaces path with data so a crash leaves the old file or the
// new one: temp file, fsync, close, rename, then fsync of the parent directory
// so the rename is durable. It mirrors writeUniquenessRulesLocked. Each error
// is an *atomicWriteError.
func writeFileAtomic(fsys vfs.FileSystem, path string, data []byte) error {
	tmpPath := path + ".new"
	before := func(err error) error { return &atomicWriteError{err: err} }
	after := func(err error) error { return &atomicWriteError{renameReached: true, err: err} }

	f, err := fsys.Open(tmpPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, filePermissions)
	if err != nil {
		return before(fmt.Errorf("open %s: %w", tmpPath, err))
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return before(fmt.Errorf("write %s: %w", tmpPath, err))
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return before(fmt.Errorf("sync %s: %w", tmpPath, err))
	}
	if err := f.Close(); err != nil {
		return before(fmt.Errorf("close %s: %w", tmpPath, err))
	}
	if err := fsys.Rename(tmpPath, path); err != nil {
		return after(fmt.Errorf("rename %s to %s: %w", tmpPath, path, err))
	}
	if err := vfs.SyncParentDir(fsys, path); err != nil {
		return after(fmt.Errorf("sync data directory after publishing %s: %w", path, err))
	}
	return nil
}

// checkKeyAtOpen compares the configured engine with keycheck.json before any
// other open step touches the directory, so a wrong key is refused before a
// WAL file, a snapshot or a rules file can be created or changed. An absent
// file is not an error: the store predates the check, or is new. An Ephemeral
// store never reads the directory.
func (gs *GraphStorage) checkKeyAtOpen() error {
	if gs.ephemeral {
		return nil
	}
	path := keyCheckPath(gs.dataDir)
	data, err := readFileWithFS(gs.fs, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("key check: read %s: %w", path, err)
	}
	gs.keyCheckExisted = true
	if gs.encryptionEngine == nil {
		return fmt.Errorf("%w: %s exists, so this data directory was written with an encryption key", ErrEncryptionRequired, path)
	}
	if err := verifyKeyCheck(data, gs.encryptionEngine); err != nil {
		return fmt.Errorf("data directory %s: %w", gs.dataDir, err)
	}
	gs.encryptionKeyProven = true
	return nil
}

// readFileBytesOrNil returns the bytes of path, or nil when the file is
// absent.
func (gs *GraphStorage) readFileBytesOrNil(path string) ([]byte, error) {
	data, err := readFileWithFS(gs.fs, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// restoreFileBytes puts path back to its original bytes with the same
// crash-safe write, or removes it when it was absent (original is nil). A file
// that already holds the original bytes is left alone, so a restore does not
// repeat the write that just failed.
func (gs *GraphStorage) restoreFileBytes(path string, original []byte) error {
	if current, err := gs.readFileBytesOrNil(path); err == nil && bytes.Equal(current, original) && (current != nil) == (original != nil) {
		return nil
	}
	if original != nil {
		return writeFileAtomic(gs.fs, path, original)
	}
	if err := gs.fs.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return vfs.SyncParentDir(gs.fs, path)
}

// keyCheckState names the key keycheck.json is under right now, by reading it.
// It is used only to word an error, so a read failure reports "unknown".
func (gs *GraphStorage) keyCheckState(oldEngine, newEngine encryption.EncryptDecrypter) string {
	data, err := gs.readFileBytesOrNil(keyCheckPath(gs.dataDir))
	switch {
	case err != nil:
		return "in an unknown state"
	case data == nil:
		return "absent"
	case oldEngine != nil && verifyKeyCheck(data, oldEngine) == nil:
		return "under the old key"
	case newEngine != nil && verifyKeyCheck(data, newEngine) == nil:
		return "under the new key"
	}
	return "in an unknown state"
}

// rulesFileState names the key rules.json is under right now, by reading it
// and comparing the bytes with the original and the rewritten file. It is used
// only to word an error, so a read failure reports "unknown".
func (gs *GraphStorage) rulesFileState(before, after []byte) string {
	current, err := gs.readFileBytesOrNil(uniquenessRulesPath(gs.dataDir))
	switch {
	case err != nil:
		return "in an unknown state"
	case bytes.Equal(current, before) && (current != nil) == (before != nil):
		return "under the old key"
	case bytes.Equal(current, after) && (current != nil) == (after != nil):
		return "under the new key"
	}
	return "in an unknown state"
}
