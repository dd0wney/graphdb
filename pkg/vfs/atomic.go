package vfs

import (
	"errors"
	"fmt"
	"os"
)

// WriteFileAtomic replaces path with data, so that a crash or a power cut
// leaves the old file or the new one, complete. A handle that is open on the
// old file keeps reading the old bytes.
//
// It writes path + ".tmp" first. The caller must keep two writes of one path
// apart, because they share that name. An error at the rename or after it does
// not tell which of the two files a later open finds.
func WriteFileAtomic(fsys FileSystem, path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	err := writeSynced(fsys, tmp, data, perm)
	if err == nil {
		err = fsys.Rename(tmp, path)
	}
	if err != nil {
		if rmErr := fsys.Remove(tmp); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
		return fmt.Errorf("replace %s: %w", path, err)
	}
	if err := SyncParentDir(fsys, path); err != nil {
		return fmt.Errorf("sync the directory of %s: %w", path, err)
	}
	return nil
}

func writeSynced(fsys FileSystem, path string, data []byte, perm os.FileMode) error {
	f, err := fsys.Open(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Sync(); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}
