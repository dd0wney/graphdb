package vfstest

import (
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// CrashPolicy selects what a simulated power cut does to writes that were never
// synced.
type CrashPolicy int

const (
	// LoseUnsynced discards every write since the last Sync. This is the clean
	// model, and the one graphdb's earlier crash tests used.
	LoseUnsynced CrashPolicy = iota

	// LosePartial applies a random prefix of the unsynced writes and discards
	// the rest, modelling a flush that was interrupted.
	LosePartial

	// ReorderAndLose applies a random SUBSET of the unsynced writes in a random
	// ORDER. This is the interesting one, and the shape graphdb had never
	// tested: SQLite's crash VFS "randomly reorders and corrupts the
	// unsynchronized write operations to simulate the effect of buffered
	// filesystems". Truncation cannot produce it, because the tail can survive
	// while a span in the middle does not.
	ReorderAndLose
)

// CrashFS models a filesystem with a write-back cache.
//
// Writes reach the underlying file immediately, so reads behave normally and
// the store under test works as it would in production. Separately, the driver
// keeps each file's contents as of its last Sync and records the writes that
// follow. Crash rolls each file back to those contents and then re-applies
// the recorded writes according to the policy — losing them, losing some, or
// applying them out of order.
//
// The record belongs to the file and not to a handle: closing a file, opening
// it again or renaming it syncs nothing.
//
// Two limits. A truncation is durable at once, whether it comes from O_TRUNC or
// from Truncate; that is the state in which a write without a sync does the
// most harm. And a create, a rename or a remove survives the cut unless
// LoseDirEntries is on.
//
// This mirrors TH3's approach: snapshot the filesystem at a chosen I/O
// operation, then damage it "in the ways one expects to see following a power
// loss".
type CrashFS struct {
	base vfs.FileSystem
	name string

	// mu covers each operation completely, the call to base included, so that
	// nothing reaches the disk after the cut and no write slips in between an
	// fsync and the record of it.
	mu     sync.Mutex
	nodes  map[string]*crashNode // by cleaned current path
	rnd    *rand.Rand
	policy CrashPolicy

	loseDirEntries bool
	dirChanges     []dirChange // oldest first; empty unless loseDirEntries

	// crashAt fires the power cut on the N-th I/O operation, which is the
	// sweep SQLite describes: "make a snapshot of its state on the N-th system
	// call, for N=1,2,3,...". Zero disarms it, and Crash must then be called
	// by hand.
	crashAt int
	ops     int
	crashed bool
}

// ErrPowerLoss is returned by every operation after the simulated cut. The
// process would be gone in reality; returning an error is how a caller in a
// test unwinds so recovery can be inspected.
var ErrPowerLoss = fmt.Errorf("vfstest: simulated power loss")

// NewCrash wraps base. The seed makes a run reproducible: SQLite seeds its PRNG
// for the same reason, because a crash test that cannot be replayed cannot be
// debugged.
func NewCrash(base vfs.FileSystem, name string, seed int64) *CrashFS {
	return &CrashFS{
		base:  base,
		name:  name,
		nodes: make(map[string]*crashNode),
		rnd:   rand.New(rand.NewSource(seed)),
	}
}

// CrashAt arms a power cut on the N-th I/O operation, counting from 1. Every
// operation from that point returns ErrPowerLoss.
func (c *CrashFS) CrashAt(n int) {
	c.mu.Lock()
	c.crashAt, c.ops, c.crashed = n, 0, false
	c.mu.Unlock()
}

// Crashed reports whether an armed cut actually fired. A sweep ends when it
// does not: N has passed the end of the operation sequence.
func (c *CrashFS) Crashed() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.crashed }

// Ops reports how many I/O operations reached the driver.
func (c *CrashFS) Ops() int { c.mu.Lock(); defer c.mu.Unlock(); return c.ops }

// stepLocked counts one operation. It returns ErrPowerLoss when the cut has
// happened, or happens on this operation. Caller holds c.mu.
func (c *CrashFS) stepLocked() error {
	if c.crashed {
		return ErrPowerLoss
	}
	c.ops++
	if c.crashAt == 0 || c.ops != c.crashAt {
		return nil
	}
	c.crashed = true
	if _, err := c.crashLocked(); err != nil {
		return err
	}
	return ErrPowerLoss
}

// aliveLocked refuses an operation that is not counted. Without it, the cleanup
// of a process that no longer exists would still change the disk under test.
// Caller holds c.mu.
func (c *CrashFS) aliveLocked() error {
	if c.crashed {
		return ErrPowerLoss
	}
	return nil
}

// SetPolicy chooses what the next Crash does.
func (c *CrashFS) SetPolicy(p CrashPolicy) {
	c.mu.Lock()
	c.policy = p
	c.mu.Unlock()
}

// Crash simulates a power cut across every file the driver opened.
//
// It returns the number of files it damaged plus the number of directory changes
// it undid, so a caller can assert that the crash actually reached something. A
// crash test whose crash touched nothing passes for the wrong reason.
func (c *CrashFS) Crash() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.crashLocked()
}

func (c *CrashFS) crashLocked() (int, error) {
	// Sorted, because the damage is drawn from one random sequence: in map order
	// the same seed would hand each file a different part of it on every run.
	paths := make([]string, 0, len(c.nodes))
	for path := range c.nodes {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	touched := 0
	for _, path := range paths {
		content, damaged := c.nodes[path].crash(c.policy, c.rnd)
		if !damaged {
			continue
		}
		if err := c.rewrite(path, content); err != nil {
			return touched, err
		}
		touched++
	}
	// After the data: a file must go back to its old name with the bytes that
	// survived, not with the ones that were lost.
	undone, err := c.undoDirChangesLocked()
	return touched + undone, err
}

// rewrite replaces the content of path on the base filesystem.
//
// It uses a FRESH handle rather than the caller's. graphdb opens its WAL with
// O_APPEND, and Go rejects WriteAt on an append-mode file — every write goes to
// the end regardless of offset, so a rollback through that handle is
// impossible. Building the target content in memory and replacing the file is
// also the more faithful model: a power cut leaves a state, not a sequence of
// repair operations.
func (c *CrashFS) rewrite(path string, content []byte) error {
	out, err := c.base.Open(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("crash rewrite open %s: %w", path, err)
	}
	if _, err := out.Write(content); err != nil {
		_ = out.Close()
		return fmt.Errorf("crash rewrite %s: %w", path, err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return fmt.Errorf("crash rewrite sync %s: %w", path, err)
	}
	return out.Close()
}

func (c *CrashFS) Open(name string, flag int, perm os.FileMode) (vfs.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.stepLocked(); err != nil {
		return nil, err
	}
	path := filepath.Clean(name)
	creates := false
	if c.loseDirEntries && flag&os.O_CREATE != 0 {
		_, err := c.base.Stat(path)
		creates = errors.Is(err, os.ErrNotExist)
	}
	inner, err := c.base.Open(name, flag, perm)
	if err != nil {
		return nil, err
	}
	if creates {
		c.recordCreateLocked(path)
	}
	info, err := c.base.Stat(name)
	if err != nil {
		_ = inner.Close()
		return nil, fmt.Errorf("crash driver stat %s: %w", name, err)
	}
	if info.IsDir() {
		return &crashDir{File: inner, fs: c, path: path}, nil
	}
	node, err := c.openNodeLocked(path, flag&os.O_TRUNC != 0)
	if err != nil {
		_ = inner.Close()
		return nil, err
	}
	return &crashFile{File: inner, fs: c, node: node, appends: flag&os.O_APPEND != 0}, nil
}

// openNodeLocked returns the record for path. A file that the driver sees for
// the first time is durable as it stands, so it still has a state to roll back
// to if nobody ever syncs it.
func (c *CrashFS) openNodeLocked(path string, truncated bool) (*crashNode, error) {
	if node, ok := c.nodes[path]; ok {
		if truncated {
			node.truncate(0)
		}
		return node, nil
	}
	node, err := c.readNode(path)
	if err != nil {
		return nil, err
	}
	c.nodes[path] = node
	return node, nil
}

// readNode records the present content of path as durable.
func (c *CrashFS) readNode(path string) (*crashNode, error) {
	f, err := c.base.Open(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("crash driver read %s: %w", path, err)
	}
	content, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("crash driver read %s: %w", path, err)
	}
	return &crashNode{durable: content}, nil
}

func (c *CrashFS) Remove(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := filepath.Clean(name)
	if c.loseDirEntries {
		return c.removeUndoablyLocked(path)
	}
	if err := c.aliveLocked(); err != nil {
		return err
	}
	if err := c.base.Remove(path); err != nil {
		return err
	}
	delete(c.nodes, path)
	return nil
}

func (c *CrashFS) Rename(oldpath, newpath string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	from, to := filepath.Clean(oldpath), filepath.Clean(newpath)
	if c.loseDirEntries {
		return c.renameUndoablyLocked(from, to)
	}
	if err := c.aliveLocked(); err != nil {
		return err
	}
	return c.renameLocked(from, to)
}

// renameLocked renames a file on the base, and its record with it.
func (c *CrashFS) renameLocked(from, to string) error {
	if err := c.base.Rename(from, to); err != nil {
		return err
	}
	node, ok := c.nodes[from]
	delete(c.nodes, from)
	delete(c.nodes, to)
	if ok {
		c.nodes[to] = node
	}
	return nil
}

func (c *CrashFS) Stat(name string) (os.FileInfo, error) { return c.base.Stat(name) }

func (c *CrashFS) MkdirAll(p string, m os.FileMode) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loseDirEntries {
		return c.mkdirAllUndoablyLocked(filepath.Clean(p), m)
	}
	if err := c.aliveLocked(); err != nil {
		return err
	}
	return c.base.MkdirAll(p, m)
}

func (c *CrashFS) ReadDir(name string) ([]os.DirEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.stepLocked(); err != nil {
		return nil, err
	}
	return c.base.ReadDir(name)
}

func (c *CrashFS) Name() string { return c.name }

// segment is one write recorded since the last Sync.
type segment struct {
	off  int64
	data []byte
}

// crashNode is what the driver knows about one file, whatever its name is now
// and however many handles are open on it. CrashFS.mu covers it.
type crashNode struct {
	durable  []byte
	unsynced []segment
}

// record keeps a copy of a write that no Sync has covered.
func (n *crashNode) record(off int64, p []byte) {
	n.unsynced = append(n.unsynced, segment{off: off, data: append([]byte(nil), p...)})
}

// replay applies segs to the durable content. A write past the end extends the
// file, which is what a filesystem does.
func (n *crashNode) replay(segs []segment) []byte {
	out := append([]byte(nil), n.durable...)
	for _, seg := range segs {
		if end := seg.off + int64(len(seg.data)); end > int64(len(out)) {
			out = append(out, make([]byte, end-int64(len(out)))...)
		}
		copy(out[seg.off:], seg.data)
	}
	return out
}

// truncate makes size the durable length and drops the writes beyond it.
func (n *crashNode) truncate(size int64) {
	resized := make([]byte, size)
	copy(resized, n.durable)
	n.durable = resized

	kept := n.unsynced[:0]
	for _, seg := range n.unsynced {
		if seg.off >= size {
			continue
		}
		if end := size - seg.off; int64(len(seg.data)) > end {
			seg.data = seg.data[:end]
		}
		kept = append(kept, seg)
	}
	n.unsynced = kept
}

// crash decides which unsynced writes survive, makes the result the durable
// content and returns it. It reports whether anything was unsynced, so a caller
// can tell a crash that damaged something from one that found nothing to
// damage.
func (n *crashNode) crash(policy CrashPolicy, rnd *rand.Rand) (content []byte, damaged bool) {
	if len(n.unsynced) == 0 {
		return n.durable, false
	}
	pending := n.unsynced
	n.unsynced = nil

	var survivors []segment
	switch policy {
	case LoseUnsynced:
	case LosePartial:
		survivors = pending[:rnd.Intn(len(pending)+1)]
	case ReorderAndLose:
		// Keep each write with probability 1/2, then shuffle what survives.
		for _, seg := range pending {
			if rnd.Intn(2) == 0 {
				survivors = append(survivors, seg)
			}
		}
		rnd.Shuffle(len(survivors), func(i, j int) { survivors[i], survivors[j] = survivors[j], survivors[i] })
	}
	n.durable = n.replay(survivors)
	return n.durable, true
}

type crashFile struct {
	vfs.File
	fs      *CrashFS
	node    *crashNode
	appends bool
}

func (f *crashFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.stepLocked(); err != nil {
		return 0, err
	}
	// Asked of the handle, because a Read moves it too and an append ignores it.
	whence := io.SeekCurrent
	if f.appends {
		whence = io.SeekEnd
	}
	off, err := f.File.Seek(0, whence)
	if err != nil {
		return 0, err
	}
	n, err := f.File.Write(p)
	f.node.record(off, p[:n])
	return n, err
}

func (f *crashFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.stepLocked(); err != nil {
		return 0, err
	}
	n, err := f.File.WriteAt(p, off)
	f.node.record(off, p[:n])
	return n, err
}

func (f *crashFile) Truncate(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.aliveLocked(); err != nil {
		return err
	}
	if err := f.File.Truncate(size); err != nil {
		return err
	}
	f.node.truncate(size)
	return nil
}

func (f *crashFile) Sync() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	// The cut lands BEFORE the fsync commits, which is the interesting moment:
	// the caller believes it is making data durable and the power goes.
	if err := f.fs.stepLocked(); err != nil {
		return err
	}
	if err := f.File.Sync(); err != nil {
		return err
	}
	f.node.durable = f.node.replay(f.node.unsynced)
	f.node.unsynced = nil
	return nil
}
