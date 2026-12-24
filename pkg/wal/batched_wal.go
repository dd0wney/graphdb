package wal

import (
	"fmt"
	"hash/crc32"
	"strconv"
	"sync"
	"time"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// BatchConfigError refuses a batched-WAL configuration that cannot run.
// Field uses the StorageConfig field name, because that is what the
// operator set.
type BatchConfigError struct {
	Field  string
	Value  string
	Reason string
}

func (e *BatchConfigError) Error() string {
	return fmt.Sprintf("wal: batched WAL %s %s, got %s", e.Field, e.Reason, e.Value)
}

// BatchedWAL wraps WAL with batching capabilities for better write performance
type BatchedWAL struct {
	wal           *WAL
	buffer        []*pendingEntry
	batchSize     int
	flushInterval time.Duration
	mu            sync.Mutex
	// flushMu serializes whole flush bodies (buffer handoff + AppendBatch
	// + notify). bw.mu alone only guards the handoff: without flushMu a
	// CheckpointLSN could observe an empty buffer while a concurrent
	// flush's entries are still awaiting LSN assignment in AppendBatch,
	// and return a boundary that misses them.
	flushMu   sync.Mutex
	stopCh    chan struct{}
	flushCh   chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// pendingEntry represents an entry waiting to be flushed
type pendingEntry struct {
	opType OpType
	data   []byte
	doneCh chan error
}

// NewBatchedWAL creates a new batched WAL
func NewBatchedWAL(dataDir string, batchSize int, flushInterval time.Duration) (*BatchedWAL, error) {
	return NewBatchedWALWithFS(dataDir, batchSize, flushInterval, nil)
}

// NewBatchedWALWithFS is NewBatchedWAL on a filesystem driver. A nil fs means
// vfs.Default(). The batching layer holds no file of its own, so this forwards
// the driver to the WAL underneath it.
func NewBatchedWALWithFS(dataDir string, batchSize int, flushInterval time.Duration, fs vfs.FileSystem) (*BatchedWAL, error) {
	// Checked before the WAL file opens: a refusal must leave nothing to
	// close. A non-positive interval would otherwise panic in the flusher
	// goroutine, where no caller can recover it.
	if flushInterval <= 0 {
		return nil, &BatchConfigError{Field: "FlushInterval", Value: flushInterval.String(), Reason: "must be positive"}
	}
	if batchSize < 0 {
		return nil, &BatchConfigError{Field: "BatchSize", Value: strconv.Itoa(batchSize), Reason: "must not be negative"}
	}

	wal, err := NewWALWithFS(dataDir, fs)
	if err != nil {
		return nil, err
	}

	bw := &BatchedWAL{
		wal:           wal,
		buffer:        make([]*pendingEntry, 0, batchSize),
		batchSize:     batchSize,
		flushInterval: flushInterval,
		stopCh:        make(chan struct{}),
		flushCh:       make(chan struct{}, 1),
	}

	// Start background flusher
	bw.wg.Add(1)
	go bw.backgroundFlusher()

	return bw, nil
}

// Pending represents an entry that has been enqueued into the batch buffer but
// is not yet durable. Wait blocks until the entry's batch has been flushed and
// fsynced.
//
// Splitting enqueue from wait lets a caller release a higher-level lock (e.g.
// storage's gs.mu) AFTER the entry is enqueued but BEFORE blocking on the
// fsync. Concurrent writers can then enqueue into the same batch — the
// group-commit path. Holding the higher-level lock across the wait (as a plain
// Append does) makes the batch unable to fill beyond one entry, defeating
// batching entirely. See Track P item (1).
type Pending struct {
	doneCh chan error
}

// Wait blocks until the enqueued entry's batch has been flushed and fsynced,
// returning the flush error (if any).
func (p *Pending) Wait() error {
	return <-p.doneCh
}

// FailedPending returns a *Pending whose Wait returns err at once. Use it when
// a write failed before an entry could be enqueued (a marshal, seal, or
// synchronous-append error) so the caller can still Wait() on a uniform handle
// instead of special-casing "the enqueue itself never happened."
func FailedPending(err error) *Pending {
	doneCh := make(chan error, 1)
	doneCh <- err
	close(doneCh) // as Enqueue's flusher does: a second Wait must not block
	return &Pending{doneCh: doneCh}
}

// Enqueue appends an entry to the batch buffer and returns a Pending handle
// WITHOUT waiting for durability. The caller MUST call Wait() on the returned
// handle before treating the write as durable. Entries become durable in
// enqueue order (batches flush FIFO), so a caller that enqueues under a lock
// preserves WAL order even after releasing that lock before Wait().
func (bw *BatchedWAL) Enqueue(opType OpType, data []byte) *Pending {
	// A poisoned wrapped WAL refuses every append (see ErrWALPoisoned).
	// Check before adding to the buffer: past this point the entry would
	// wait for flushLocked to call AppendBatch, which would refuse the
	// WHOLE batch once it reaches the poisoned WAL — failing every other
	// entry sharing that flush, not just this one.
	if err := bw.wal.Poisoned(); err != nil {
		return FailedPending(err)
	}
	// Refused here for the same reason: in the buffer it would fail its batch.
	if err := checkRecordSize(data); err != nil {
		return FailedPending(err)
	}

	doneCh := make(chan error, 1)

	entry := &pendingEntry{
		opType: opType,
		data:   data,
		doneCh: doneCh,
	}

	bw.mu.Lock()
	bw.buffer = append(bw.buffer, entry)
	shouldFlush := len(bw.buffer) >= bw.batchSize
	bw.mu.Unlock()

	// Trigger immediate flush if batch is full
	if shouldFlush {
		select {
		case bw.flushCh <- struct{}{}:
		default:
		}
	}

	return &Pending{doneCh: doneCh}
}

// Append enqueues an entry and blocks until it is durable. Equivalent to
// Enqueue followed by Wait; retained for callers that don't need to release a
// lock between the two.
func (bw *BatchedWAL) Append(opType OpType, data []byte) (uint64, error) {
	if err := bw.Enqueue(opType, data).Wait(); err != nil {
		return 0, err
	}

	// Return the LSN (we could track this more precisely, but for now return current LSN)
	return bw.wal.GetCurrentLSN(), nil
}

// backgroundFlusher periodically flushes buffered entries
func (bw *BatchedWAL) backgroundFlusher() {
	defer bw.wg.Done()

	ticker := time.NewTicker(bw.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-bw.stopCh:
			// Final flush on shutdown
			bw.flush()
			return

		case <-ticker.C:
			bw.flush()

		case <-bw.flushCh:
			bw.flush()
		}
	}
}

// flush writes all buffered entries to WAL with a single fsync
func (bw *BatchedWAL) flush() {
	bw.flushMu.Lock()
	defer bw.flushMu.Unlock()
	bw.flushLocked()
}

// flushLocked is flush's body; callers must hold bw.flushMu.
func (bw *BatchedWAL) flushLocked() {
	bw.mu.Lock()
	if len(bw.buffer) == 0 {
		bw.mu.Unlock()
		return
	}

	// Take ownership of current buffer
	entries := bw.buffer
	bw.buffer = make([]*pendingEntry, 0, bw.batchSize)
	bw.mu.Unlock()

	// Write all entries using the low-level batch write
	err := bw.wal.AppendBatch(entries)

	// Notify all waiting goroutines
	for _, entry := range entries {
		entry.doneCh <- err
		close(entry.doneCh)
	}
}

// BatchEntry is one (opType, data) pair for an atomic batch write. It is the
// exported input to AppendBatchAtomic — the storage layer's transaction-commit
// path builds these directly (the internal pendingEntry carries a done-channel
// the synchronous atomic path does not need).
type BatchEntry struct {
	OpType OpType
	Data   []byte
}

// AppendBatch writes multiple buffered entries with a single fsync. Used by
// BatchedWAL.flush; delegates to AppendBatchAtomic so the write/flush/fsync
// logic lives in one place.
func (w *WAL) AppendBatch(entries []*pendingEntry) error {
	if len(entries) == 0 {
		return nil
	}
	batch := make([]BatchEntry, len(entries))
	for i, e := range entries {
		batch[i] = BatchEntry{OpType: e.opType, Data: e.data}
	}
	return w.AppendBatchAtomic(batch)
}

// AppendBatchAtomic writes all entries then a SINGLE flush + fsync, so the
// whole batch is durable all-or-none at the fsync boundary — the primitive a
// transaction commit needs for atomic durability. Synchronous: returns once
// durable (no done-channel). On a mid-batch write or flush error it restores
// the LSN counter to its value before the call and returns the error.
func (w *WAL) AppendBatchAtomic(entries []BatchEntry) error {
	if len(entries) == 0 {
		return nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	// A poisoned WAL refuses every append until the process restarts — see
	// ErrWALPoisoned. Checked first, before the LSN is touched or anything
	// is written.
	if w.poisoned != nil {
		return wrapPoisoned(w.poisoned)
	}
	// All entries are checked before the first one is written, because the
	// batch is all-or-none.
	for _, entry := range entries {
		if err := checkRecordSize(entry.Data); err != nil {
			return err
		}
	}

	// start is the LSN counter's value before this batch touches it. Every
	// failure branch below restores exactly this value, never a subtraction
	// of len(entries): nothing in the batch is flushed or synced until the
	// single Flush/Sync after the loop, so a failure ANYWHERE before that
	// point means NONE of the batch's entries are durable, regardless of how
	// many of the loop's iterations had already run their own currentLSN++.
	// Subtracting len(entries) unconditionally assumed the failure always
	// landed after every entry had been counted; a failure on an earlier
	// entry then left currentLSN below every durably-written LSN — or made
	// it underflow past zero for a small enough start — so the next
	// successful Append reused an LSN a real, already-durable entry held on
	// disk. TestAppendBatchAtomic_WriteFailureOnSecondEntryRestoresPreBatchLSN
	// is the regression test (graphdb:v1.4-boundary-lsn-downgrade-guard, F1).
	start := w.currentLSN

	// Write all entries to buffer
	for _, entry := range entries {
		w.currentLSN++

		walEntry := Entry{
			LSN:       w.currentLSN,
			OpType:    entry.OpType,
			Data:      entry.Data,
			Checksum:  0, // Will be calculated in writeEntry
			Timestamp: time.Now().Unix(),
		}

		// Calculate checksum
		walEntry.Checksum = walEntry.calculateChecksum()

		if err := w.writeEntry(&walEntry); err != nil {
			w.currentLSN = start
			return err
		}
	}

	// Single flush for all entries. Restores start like the write loop
	// above: a batch small enough to sit entirely inside the bufio buffer
	// reaches this Flush with none of its bytes yet handed to the file, or
	// only a torn prefix that ReadAll stops at (Flush can hand over part of
	// the buffer before the writer fails), so a failure here means the whole
	// batch is as absent as a writeEntry failure would have left it. Safe to
	// reuse the LSNs
	// afterwards for the same reason as WAL.Append: bufio.Writer keeps
	// returning a write error, unattempted, until Truncate's Reset clears
	// it.
	if err := w.writer.Flush(); err != nil {
		w.currentLSN = start
		return err
	}

	// Single fsync for all entries (this is the key optimization). Does NOT
	// roll back: Flush already handed the bytes to the file, so a later
	// Append would reuse these LSNs for different entries written right
	// after bytes that may already be on disk — see WAL.Append's Sync
	// comment for why that collision is worse than the caller-visible error.
	if err := w.file.Sync(); err != nil {
		w.poisoned = err
		return err
	}

	return nil
}

// AppendBatchAtomic writes a batch of entries to the underlying WAL with a
// single fsync (all-or-none at the fsync boundary), bypassing the background-
// flush queue. The underlying WAL serializes this against the background
// flusher via its own mutex, so it is safe to call concurrently with ticker
// flushes. Used by Transaction.Commit for atomic commit durability.
func (bw *BatchedWAL) AppendBatchAtomic(entries []BatchEntry) error {
	return bw.wal.AppendBatchAtomic(entries)
}

// calculateChecksum calculates CRC32 checksum for entry data
func (e *Entry) calculateChecksum() uint32 {
	return crc32.ChecksumIEEE(e.Data)
}

// Replay replays WAL entries
func (bw *BatchedWAL) Replay(handler func(*Entry) error) error {
	return bw.wal.Replay(handler)
}

// Truncate truncates the WAL. BatchedWAL keeps no LSN counter of its own —
// it delegates to the wrapped WAL, whose Truncate is monotonic (does not
// reset the LSN). See WAL.Truncate.
func (bw *BatchedWAL) Truncate() error {
	// Ensure all buffered entries are flushed first
	bw.flush()
	return bw.wal.Truncate()
}

// Close closes the batched WAL
func (bw *BatchedWAL) Close() error {
	var closeErr error
	bw.closeOnce.Do(func() {
		// Signal background flusher to stop
		close(bw.stopCh)

		// Wait for background flusher to complete (including final flush)
		bw.wg.Wait()

		// Close underlying WAL
		closeErr = bw.wal.Close()
	})
	return closeErr
}

// GetCurrentLSN returns the current LSN. Monotonic for the life of the data
// directory — see WAL.GetCurrentLSN.
func (bw *BatchedWAL) GetCurrentLSN() uint64 {
	return bw.wal.GetCurrentLSN()
}

// RaiseLSNTo sets the underlying WAL's LSN counter to lsn when it is
// currently lower, and otherwise leaves it unchanged. See WAL.RaiseLSNTo.
func (bw *BatchedWAL) RaiseLSNTo(lsn uint64) {
	bw.wal.RaiseLSNTo(lsn)
}

// Poisoned reports whether the wrapped WAL is poisoned by a prior sync
// failure. See WAL.Poisoned.
func (bw *BatchedWAL) Poisoned() error {
	return bw.wal.Poisoned()
}
