package vfstest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// LoseDirEntries makes a power cut undo each create, rename, remove and new
// directory whose parent directory was not synced after it.
//
// It is off by default because it also changes what a sweep counts: Rename,
// Remove and MkdirAll become operations that a cut can land on.
//
// Only a Sync that succeeds, on a handle of the directory itself, makes a change
// durable. A change that touches two directories needs both. Under LosePartial
// and ReorderAndLose a random first part of the pending changes survives, in
// order, because a journalling filesystem does not reorder them.
//
// Renaming or removing a directory is refused: the model tracks files.
func LoseDirEntries(c *CrashFS) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loseDirEntries = true
}

// dirChange is one change of directory entries that a power cut can still undo.
type dirChange struct {
	unsynced []string // the parent directories that no Sync has covered yet
	undo     func() error
}

func (c *CrashFS) recordDirChangeLocked(undo func() error, dirs ...string) {
	slices.Sort(dirs)
	c.dirChanges = append(c.dirChanges, dirChange{unsynced: slices.Compact(dirs), undo: undo})
}

// commitDirLocked records that dir was synced.
func (c *CrashFS) commitDirLocked(dir string) {
	pending := c.dirChanges[:0]
	for _, change := range c.dirChanges {
		change.unsynced = slices.DeleteFunc(change.unsynced, func(d string) bool { return d == dir })
		if len(change.unsynced) > 0 {
			pending = append(pending, change)
		}
	}
	c.dirChanges = pending
}

// undoDirChangesLocked undoes the pending changes, newest first, and returns how
// many it undid.
func (c *CrashFS) undoDirChangesLocked() (int, error) {
	pending := c.dirChanges
	c.dirChanges = nil
	if len(pending) == 0 {
		return 0, nil // without a draw, so that a seed means the same with the option off
	}
	survive := 0
	if c.policy != LoseUnsynced {
		survive = c.rnd.Intn(len(pending) + 1)
	}
	undone := 0
	for i := len(pending) - 1; i >= survive; i-- {
		if err := pending[i].undo(); err != nil {
			return undone, fmt.Errorf("crash driver undo of a directory change: %w", err)
		}
		undone++
	}
	return undone, nil
}

func (c *CrashFS) recordCreateLocked(path string) {
	c.recordDirChangeLocked(func() error {
		delete(c.nodes, path)
		return c.base.Remove(path)
	}, filepath.Dir(path))
}

func (c *CrashFS) removeUndoablyLocked(path string) error {
	if err := c.stepLocked(); err != nil {
		return err
	}
	old, err := c.existingFileLocked(path)
	if err != nil {
		return err
	}
	if err := c.base.Remove(path); err != nil {
		return err
	}
	delete(c.nodes, path)
	c.recordDirChangeLocked(func() error { return c.restoreLocked(path, old) }, filepath.Dir(path))
	return nil
}

func (c *CrashFS) renameUndoablyLocked(from, to string) error {
	if err := c.stepLocked(); err != nil {
		return err
	}
	if _, err := c.existingFileLocked(from); err != nil {
		return err
	}
	replaced, err := c.existingFileLocked(to)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := c.renameLocked(from, to); err != nil {
		return err
	}
	c.recordDirChangeLocked(func() error {
		if err := c.renameLocked(to, from); err != nil {
			return err
		}
		if replaced == nil {
			return nil
		}
		return c.restoreLocked(to, replaced)
	}, filepath.Dir(from), filepath.Dir(to))
	return nil
}

func (c *CrashFS) mkdirAllUndoablyLocked(path string, perm os.FileMode) error {
	if err := c.stepLocked(); err != nil {
		return err
	}
	var missing []string // deepest first
	for dir := path; ; dir = filepath.Dir(dir) {
		_, err := c.base.Stat(dir)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, dir)
	}
	if err := c.base.MkdirAll(path, perm); err != nil {
		return err
	}
	for _, dir := range slices.Backward(missing) {
		c.recordDirChangeLocked(func() error { return c.removeTreeLocked(dir) }, filepath.Dir(dir))
	}
	return nil
}

// existingFileLocked returns the record of the file at path. It reads the file
// if the driver never opened it, because an undo must be able to put it back.
func (c *CrashFS) existingFileLocked(path string) (*crashNode, error) {
	info, err := c.base.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("vfstest: %s is a directory, and LoseDirEntries does not model its rename or removal", path)
	}
	if node, ok := c.nodes[path]; ok {
		return node, nil
	}
	return c.readNode(path)
}

// restoreLocked puts a file back that a rename or a remove took away, with the
// bytes that were durable.
func (c *CrashFS) restoreLocked(path string, node *crashNode) error {
	node.unsynced = nil
	c.nodes[path] = node
	return c.rewrite(path, node.durable)
}

// removeTreeLocked removes a directory whose own entry was lost. What is inside
// goes with it, synced or not: nothing can reach it any more.
func (c *CrashFS) removeTreeLocked(dir string) error {
	entries, err := c.base.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			err = c.removeTreeLocked(path)
		} else {
			delete(c.nodes, path)
			err = c.base.Remove(path)
		}
		if err != nil {
			return err
		}
	}
	return c.base.Remove(dir)
}

// crashDir is an open directory. Its Sync is an operation of its own, so a cut
// can land on it.
type crashDir struct {
	vfs.File
	fs   *CrashFS
	path string
}

func (d *crashDir) Sync() error {
	d.fs.mu.Lock()
	defer d.fs.mu.Unlock()
	if err := d.fs.stepLocked(); err != nil {
		return err
	}
	if err := d.File.Sync(); err != nil {
		return err
	}
	d.fs.commitDirLocked(d.path)
	return nil
}
