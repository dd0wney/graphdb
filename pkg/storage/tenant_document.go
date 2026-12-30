package storage

// tenants.json keeps one document for the server: its tenants and masking
// policies. Losing it, or reading it as empty, makes masked values visible, so
// every doubt here is a refusal.
//
// tenants.marker is an empty file, written after the first tenants.json. It is
// what tells a lost file from a store that never had one.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

const (
	tenantDocumentFileName = "tenants.json"
	tenantMarkerFileName   = "tenants.marker"
)

func tenantDocumentPath(dataDir string) string {
	return filepath.Join(dataDir, tenantDocumentFileName)
}

func tenantMarkerPath(dataDir string) string {
	return filepath.Join(dataDir, tenantMarkerFileName)
}

// ReadTenantDocument returns the content of tenants.json. Call it one time, at
// the start: it also removes a temporary file of an interrupted write, and it
// makes what it read durable before the caller acts on it. found is false for a
// store that never had a document, and for a store that does not persist.
//
// It refuses with ErrTenantDocumentLost, ErrTenantDocumentDamaged,
// ErrTenantDocumentTooLarge or ErrEncryptionRequired. A caller that gets an
// error must not start with an empty document.
func (gs *GraphStorage) ReadTenantDocument() (content []byte, found bool, err error) {
	if gs.ephemeral || gs.dataDir == "" {
		return nil, false, nil
	}
	gs.tenantDocMu.Lock()
	defer gs.tenantDocMu.Unlock()
	if gs.closed.Load() {
		return nil, false, ErrStorageClosed
	}

	path := tenantDocumentPath(gs.dataDir)
	if err := gs.removeIfPresent(path + ".new"); err != nil {
		return nil, false, fmt.Errorf("tenant document: %w", err)
	}
	data, err := gs.readTenantFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("tenant document: %w", err)
	}
	marked, err := gs.tenantMarkerExists()
	if err != nil {
		return nil, false, fmt.Errorf("tenant document: %w", err)
	}
	if data == nil {
		if marked {
			marker := tenantMarkerPath(gs.dataDir)
			return nil, false, fmt.Errorf("%w: %s exists and %s does not. Restore %s from a backup, or delete %s to start with an empty list and set each masking policy again",
				ErrTenantDocumentLost, marker, path, path, marker)
		}
		return nil, false, nil
	}

	engine, _ := gs.rulesSealState()
	content, sealed, err := decodeTenantDocument(data, engine)
	if err != nil {
		return nil, false, fmt.Errorf("tenant document: %s: %w", path, err)
	}
	// The last run can have stopped between the rename and the fsync of the
	// directory. The content is then visible and not safe, and a power cut
	// after this start would bring the older content back.
	if err := gs.syncFileAndDir(path); err != nil {
		return nil, false, fmt.Errorf("tenant document: %w", err)
	}
	if !sealed && engine != nil {
		if data, err = encodeTenantDocument(content, engine); err != nil {
			return nil, false, err
		}
		if err := gs.publishTenantDocument(data); err != nil {
			return nil, false, fmt.Errorf("tenant document: encrypt %s: %w", path, err)
		}
		gs.tenantDocEncrypted.Store(true)
	}
	if !marked {
		if err := gs.writeTenantMarker(); err != nil {
			return nil, false, fmt.Errorf("tenant document: %w", err)
		}
	}
	return content, true, nil
}

// TenantDocumentEncrypted reports that ReadTenantDocument found a plain
// tenants.json in an encrypted store and encrypted it. Older backups can still
// hold the plain file, so a caller records it.
func (gs *GraphStorage) TenantDocumentEncrypted() bool { return gs.tenantDocEncrypted.Load() }

// WriteTenantDocument replaces the content of tenants.json. content must be
// valid JSON. When it returns nil, the content survives a power cut.
//
// An error that wraps ErrTenantDocumentUnknownResult means the new content can
// appear after a restart. After each other error, nothing changed.
func (gs *GraphStorage) WriteTenantDocument(content []byte) error {
	if gs.ephemeral || gs.dataDir == "" {
		return fmt.Errorf("%w: no data directory keeps the tenant document", ErrEphemeralStore)
	}
	gs.tenantDocMu.Lock()
	defer gs.tenantDocMu.Unlock()
	if gs.closed.Load() {
		return ErrStorageClosed
	}

	engine, _ := gs.rulesSealState()
	data, err := encodeTenantDocument(content, engine)
	if err != nil {
		return err
	}
	marked, err := gs.tenantMarkerExists()
	if err != nil {
		return fmt.Errorf("tenant document: %w", err)
	}
	if !marked {
		// The data directory can be new, and then its own name is not safe yet.
		dir, err := filepath.Abs(gs.dataDir)
		if err == nil {
			err = vfs.SyncParentDir(gs.fs, dir)
		}
		if err != nil {
			return fmt.Errorf("tenant document: sync the parent of the data directory: %w", err)
		}
	}

	if err := gs.publishTenantDocument(data); err != nil {
		var write *atomicWriteError
		if errors.As(err, &write) && write.renameReached {
			return fmt.Errorf("%w: %w", ErrTenantDocumentUnknownResult, err)
		}
		return fmt.Errorf("tenant document: %w", err)
	}
	if !marked {
		if err := gs.writeTenantMarker(); err != nil {
			return fmt.Errorf("%w: %w", ErrTenantDocumentUnknownResult, err)
		}
	}
	return nil
}

// rekeyTenantDocument returns the present bytes of tenants.json and the bytes
// to write under engine. Both are nil when there is no file. Caller holds
// tenantDocMu.
func (gs *GraphStorage) rekeyTenantDocument(engine encryption.EncryptDecrypter) (before, after []byte, err error) {
	path := tenantDocumentPath(gs.dataDir)
	before, err = gs.readTenantFile(path)
	if err != nil || before == nil {
		return nil, nil, err
	}
	oldEngine, _ := gs.rulesSealState()
	content, _, err := decodeTenantDocument(before, oldEngine)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	after, err = encodeTenantDocument(content, engine)
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// publishTenantDocument replaces tenants.json through a temporary file that is
// new each time: an fsync that failed must not run again on the same file,
// because Linux can then report success for lost data. Caller holds
// tenantDocMu.
func (gs *GraphStorage) publishTenantDocument(data []byte) error {
	path := tenantDocumentPath(gs.dataDir)
	if err := gs.removeIfPresent(path + ".new"); err != nil {
		return err
	}
	err := writeFileAtomic(gs.fs, path, data)
	if err != nil {
		err = errors.Join(err, gs.removeIfPresent(path+".new"))
	}
	return err
}

func (gs *GraphStorage) removeIfPresent(path string) error {
	if err := gs.fs.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// readTenantFile returns the bytes of path, or nil when the file is absent. It
// checks the size first, so an oversized file is never pulled into memory.
func (gs *GraphStorage) readTenantFile(path string) ([]byte, error) {
	info, err := gs.fs.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("stat %s: %w", path, err)
	case info.Size() > maxTenantDocumentFile:
		return nil, fmt.Errorf("%w: %s is %d bytes, above the %d-byte limit",
			ErrTenantDocumentTooLarge, path, info.Size(), maxTenantDocumentFile)
	}
	return gs.readFileBytesOrNil(path)
}

// tenantMarkerExists reports an error for each answer it cannot trust. Reading
// such an answer as "absent" would turn a lost file into a new store.
func (gs *GraphStorage) tenantMarkerExists() (bool, error) {
	path := tenantMarkerPath(gs.dataDir)
	_, err := gs.fs.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	return true, nil
}

// writeTenantMarker must run only after tenants.json is durable. A marker that
// survives a power cut without its document stops every later start.
func (gs *GraphStorage) writeTenantMarker() error {
	path := tenantMarkerPath(gs.dataDir)
	err := writeFileWithFS(gs.fs, path, nil, filePermissions)
	if err == nil {
		err = vfs.SyncParentDir(gs.fs, path)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// syncFileAndDir makes a file and its name durable. The file is opened for
// writing because Windows cannot sync a read-only handle.
func (gs *GraphStorage) syncFileAndDir(path string) error {
	f, err := gs.fs.Open(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s to sync it: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := vfs.SyncParentDir(gs.fs, path); err != nil {
		return fmt.Errorf("sync the directory of %s: %w", path, err)
	}
	return nil
}
