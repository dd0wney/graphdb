package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/tenantid"
	"github.com/dd0wney/graphdb/pkg/vfs"
)

// PropertyIndexSnapshot is a serializable representation of a PropertyIndex
type PropertyIndexSnapshot struct {
	PropertyKey string
	IndexType   ValueType
	Index       map[string][]uint64
}

// Snapshot saves the current state to disk
func (gs *GraphStorage) Snapshot() error {
	cut, err := gs.snapshotBeforeCut()
	if err != nil || !cut {
		return err
	}
	return gs.HoldWALCompaction(gs.truncateActiveWAL)
}

// snapshotBeforeCut writes a snapshot and reports whether the caller must then
// empty the WAL, which is so when the WAL is poisoned. The caller does the cut,
// because one of them holds compactMu already.
func (gs *GraphStorage) snapshotBeforeCut() (cut bool, err error) {
	poisoned := gs.activeWALPoisoned() != nil
	if _, err := gs.snapshotWithBoundary(false); err != nil {
		return false, err
	}
	if gs.activeWALPoisoned() == nil {
		return false, nil
	}
	// A poisoned WAL refuses every append until the process restarts (see
	// wal.ErrWALPoisoned), so it holds only entries that were applied to memory
	// before the poison took hold. A snapshot captured after that has them all,
	// and the cut drops nothing. One captured before it can lack a
	// confirmed write, so take a second one.
	if !poisoned {
		if _, err := gs.snapshotWithBoundary(false); err != nil {
			return false, err
		}
	}
	// Without the cut, a periodic Snapshot (unlike Close, which already
	// truncates) leaves the WAL boundary this snapshot just recorded ahead
	// of a WAL file a crash can leave short — the poisoned WAL's own sync
	// failure is direct evidence that its unflushed-or-unconfirmed tail is
	// not reliably on disk — and the next open then refuses with
	// ErrWALBehindSnapshot (graphdb:v1.4-boundary-lsn-downgrade-guard).
	return true, nil
}

// compressEdgeListsForSnapshot is the gs.mu.Lock section of
// snapshotWithBoundary. The comment there says why an mmap-backed store is
// skipped. The deferred unlock matters: the Cypher executor and net/http
// recover panics, so a panic here that left gs.mu held would hang every later
// call, Close included.
func (gs *GraphStorage) compressEdgeListsForSnapshot() {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("snapshotWithBoundary")
	if gs.mmapSnap == nil {
		gs.compressAllEdgeLists()
		// Clear uncompressed maps to free memory
		gs.outgoingEdges = make(map[uint64][]uint64)
		gs.incomingEdges = make(map[uint64][]uint64)
	}
}

// snapshotWithBoundary saves the current state to disk and returns the WAL
// boundary LSN captured under the same gs.mu.RLock as the serialized state:
// every write visible in the snapshot has LSN ≤ boundary, every write that
// lands after has LSN > boundary. CompactWAL pairs this with
// TruncateUpTo(boundary) to checkpoint the WAL without losing concurrent
// writers' entries (M-1).
//
// closing is true for the call that Close makes. That call returns the
// boundary without writing when the file on disk already holds the live state.
// Snapshot and CompactWAL pass false — an explicit request to write is
// honoured, and its damage refusal (captureMmapSnapshot) stays a contract a
// caller can rely on. After Close they are refused.
func (gs *GraphStorage) snapshotWithBoundary(closing bool) (uint64, error) {
	// Here rather than in Snapshot, so every caller that persists is refused,
	// CompactWAL and any later one included. Close does not reach this: it
	// skips the snapshot for an Ephemeral store, which is not an error there.
	if gs.ephemeral {
		return 0, fmt.Errorf("%w: an Ephemeral store writes no snapshot", ErrEphemeralStore)
	}

	gs.snapshotMu.Lock()
	defer gs.snapshotMu.Unlock()

	// Under the lock, so that a snapshot either finishes before Close writes its
	// own or is refused. Close releases the mmap base: a snapshot after it would
	// describe the overlay alone and replace the complete file.
	if !closing && gs.closed.Load() {
		return 0, ErrStorageClosed
	}

	// Decided before anything else runs: on a clean Close the edge
	// compression below was the whole remaining cost (1.1 s on the
	// 2.0M-node ICIJ store) for a file that was not going to be written.
	if closing {
		if boundary, clean := gs.snapshotAlreadyOnDisk(); clean {
			return boundary, nil
		}
	}

	// Compress edge lists before snapshot if compression is enabled — but
	// only on a JSON-backed store (gs.mmapSnap == nil). On an mmap-backed
	// store, gs.outgoingEdges/gs.incomingEdges hold the post-open OVERLAY
	// only; the base adjacency lives in the CSR run inside gs.mmapSnap and
	// is never copied into these maps. Compressing and clearing the overlay
	// there would leave a compressed entry that holds ONLY the overlay
	// edges for a node — and getEdgeIDsForNode checks the compressed maps
	// FIRST, returning that entry before it ever reaches the
	// overlay-plus-base union below, hiding the base edges entirely.
	// TestEdgeCompression_ComposesWithMmapOverlay names this defect. The
	// mmap base is already compact in its CSR form, so skipping compression
	// there costs only the (post-open-write-bounded) overlay.
	if gs.useEdgeCompression {
		gs.compressEdgeListsForSnapshot()
	}

	// mmap reopen mode: write snapshot.mmap (merged overlay ∪ base − tombstones)
	// instead of the JSON snapshot. gs.useMmapSnapshot is set once, in the
	// constructor, so reading it here without gs.mu is safe.
	if gs.useMmapSnapshot {
		capture, err := gs.captureMmapSnapshot()
		if err != nil {
			return 0, err
		}
		return gs.writeMmapSnapshot(capture)
	}

	capture := gs.captureJSONSnapshot()
	snapshot, engine, epoch, boundary := capture.snapshot, capture.engine, capture.epoch, capture.boundary

	data, err := json.Marshal(snapshot)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal snapshot: %w", err)
	}

	// Encrypt data if encryption is enabled
	if engine != nil {
		encrypted, err := engine.Encrypt(data)
		if err != nil {
			return 0, fmt.Errorf("failed to encrypt snapshot: %w", err)
		}
		data = encrypted
	}

	// M-14: versioned magic-header envelope; the encrypted flag replaces
	// the first-byte plaintext-vs-ciphertext heuristic on load.
	data = encodeSnapshotEnvelope(data, engine != nil)

	if err := gs.publishJSONSnapshot(data, boundary, engine, epoch); err != nil {
		return 0, err
	}

	// Update LastSnapshot timestamp (safe to modify after releasing lock)
	gs.stats.LastSnapshot = time.Now()

	return boundary, nil
}

// jsonSnapshot is the on-disk shape of snapshot.json. Field names and order
// are the format: do not change them without a version bump.
type jsonSnapshot struct {
	Nodes           map[uint64]*Node
	Edges           map[uint64]*Edge
	NodesByLabel    map[string][]uint64
	EdgesByType     map[string][]uint64
	OutgoingEdges   map[uint64][]uint64
	IncomingEdges   map[uint64][]uint64
	PropertyIndexes map[string]PropertyIndexSnapshot
	VectorIndexes   []VectorIndexDef
	NextNodeID      uint64
	NextEdgeID      uint64
	Stats           Statistics
	// WALBoundaryLSN is additive: absent in a snapshot written before this
	// field existed, which decodes as 0 and means "the boundary is
	// unknown, skip nothing" — today's behaviour, unchanged for old files.
	WALBoundaryLSN uint64
}

// jsonSnapshotCapture is what captureJSONSnapshot hands to the code that runs
// after the lock is released.
type jsonSnapshotCapture struct {
	snapshot jsonSnapshot
	engine   encryption.EncryptDecrypter
	epoch    uint64
	boundary uint64
}

// captureJSONSnapshot is the gs.mu.RLock section of the JSON path of
// snapshotWithBoundary. It is the only function that locks and unlocks gs.mu
// on this path, and the deferred unlock matters: the Cypher executor and
// net/http recover panics, so a panic here that left the read lock held would
// hang every later write and Close.
func (gs *GraphStorage) captureJSONSnapshot() jsonSnapshotCapture {
	gs.mu.RLock()
	defer gs.mu.RUnlock()
	panicPoint("captureJSONSnapshot")
	boundary := gs.walLSNBarrieredLocked()

	// Capture the engine under the same RLock as the state it encrypts:
	// SetEncryption writes this field under gs.mu.Lock, and the encrypt
	// call + envelope flag below must agree on one value. The epoch is read
	// under the same lock so the publish can tell whether an invalidation
	// happened after this state was captured (json_snapshot_clean.go).
	engine := gs.encryptionEngine
	epoch := gs.jsonSyncEpoch

	// Get statistics atomically before creating snapshot
	stats := gs.GetStatistics()

	// Serialize property indexes. Index is deep-copied (not referenced):
	// see the isolation comment on the snapshot struct below.
	propertyIndexSnapshots := make(map[string]PropertyIndexSnapshot)
	for key, idx := range gs.propertyIndexes {
		idx.mu.RLock()
		propertyIndexSnapshots[key] = PropertyIndexSnapshot{
			PropertyKey: idx.propertyKey,
			IndexType:   idx.indexType,
			Index:       cloneStringIDIndex(idx.index),
		}
		idx.mu.RUnlock()
	}

	snapshot := jsonSnapshot{
		// ISOLATION: every field below must be a deep copy, never a
		// reference to a live structure. json.Marshal runs after
		// gs.mu.RUnlock (deliberately — writers shouldn't stall for the
		// full reflection encode), so a writer mutating a referenced
		// map/slice/node during the marshal is a data race and a
		// mapEncoder index-out-of-range panic. Latent while Snapshot ran
		// only at Close() (no writers); CompactWAL (M-1) snapshots under
		// live traffic, where it bites. flattenLabelIndex already builds
		// fresh maps+slices; nodes/edges are Clone()d (the flat maps were
		// already fresh but shared the pointers); adjacency and the
		// property indexes above are copied explicitly.
		Nodes:           gs.cloneNodesForSnapshotLocked(),
		Edges:           gs.cloneEdgesForSnapshotLocked(),
		NodesByLabel:    flattenLabelIndex(gs.nodesByLabel),
		EdgesByType:     flattenLabelIndex(gs.edgesByType),
		OutgoingEdges:   cloneAdjacency(gs.outgoingEdges),
		IncomingEdges:   cloneAdjacency(gs.incomingEdges),
		PropertyIndexes: propertyIndexSnapshots,
		// Vector index DEFINITIONS only — the HNSW graph is not serialized; it
		// is rebuilt from the node set after WAL replay (rebuildVectorIndexes-
		// FromNodes). Additive field: snapshots written before this stay
		// readable (absent field -> no indexes recreated -> the prior
		// vectors-lost-on-restart behaviour, unchanged for old files).
		VectorIndexes: gs.vectorIndex.IndexDefinitions(),
		// Atomic loads: Transaction ops allocate IDs via atomic.AddUint64
		// WITHOUT gs.mu, so a plain read here races them (a high-water
		// counter that runs slightly ahead of visible state is fine —
		// recovery just starts IDs past it).
		NextNodeID: atomic.LoadUint64(&gs.nextNodeID),
		NextEdgeID: atomic.LoadUint64(&gs.nextEdgeID),
		Stats:      stats,
		// The boundary this snapshot covers: every write visible above has a
		// WAL LSN ≤ boundary, so replay on the next open can skip WAL entries
		// at or below it instead of re-applying writes already reflected here.
		WALBoundaryLSN: boundary,
	}

	return jsonSnapshotCapture{snapshot: snapshot, engine: engine, epoch: epoch, boundary: boundary}
}

// walLSNBarrieredLocked captures the WAL boundary for the state visible under
// the caller's gs.mu. The barrier write-lock waits out any Transaction.Commit
// that applied its changes in-memory (visible to this snapshot) but hasn't
// appended its WAL batch yet — those appends happen after gs.mu is released,
// so the RLock alone doesn't exclude them. New commits can't reach that
// window while we hold gs.mu. Holding the barrier across the LSN read costs
// nothing here (no commit can contend for it) and keeps the critical section
// non-empty.
func (gs *GraphStorage) walLSNBarrieredLocked() uint64 {
	gs.txWALBarrier.Lock()
	defer gs.txWALBarrier.Unlock()
	return gs.walBoundaryLSNLocked()
}

// snapshotAlreadyOnDisk reports whether the snapshot on disk already holds the
// live state, and the boundary that state has. One check for both formats,
// under the same lock and the same boundary capture the write path uses:
// mmap_snapshot_clean.go for snapshot.mmap, json_snapshot_clean.go for
// snapshot.json. Snapshot() and CompactWAL never ask; only Close does.
func (gs *GraphStorage) snapshotAlreadyOnDisk() (uint64, bool) {
	gs.mu.RLock()
	defer gs.mu.RUnlock()
	boundary := gs.walLSNBarrieredLocked()
	if gs.useMmapSnapshot {
		return boundary, gs.mmapSnapshotCleanLocked(boundary)
	}
	return boundary, gs.jsonSnapshotCleanLocked(boundary, gs.encryptionEngine)
}

// publishJSONSnapshot writes data as snapshot.json and records the sync point
// for it. The caller holds snapshotMu: the sync point must describe whichever
// file renamed last, which only holds if the rename and the record happen under
// the same lock.
func (gs *GraphStorage) publishJSONSnapshot(data []byte, boundary uint64, engine encryption.EncryptDecrypter, epoch uint64) error {
	snapshotPath := jsonSnapshotPath(gs.dataDir)
	tmpPath := snapshotPath + ".tmp"

	// Write to temporary file first
	if err := writeFileWithFS(gs.fs, tmpPath, data, filePermissions); err != nil {
		return fmt.Errorf("failed to write snapshot: %w", err)
	}

	// Atomic rename
	if err := gs.fs.Rename(tmpPath, snapshotPath); err != nil {
		return fmt.Errorf("failed to rename snapshot: %w", err)
	}

	// The rename is atomic, but the directory entry it creates is not durable
	// until the parent directory is itself synced. Without this a power cut
	// after the rename loses the publish whole: the bytes are on the disk and
	// no name points at them. PR #530 did this for the mmap path; this path
	// kept the gap until a crash sweep generated the states it produces.
	if err := vfs.SyncParentDir(gs.fs, snapshotPath); err != nil {
		return fmt.Errorf("failed to sync the data directory after the snapshot rename: %w", err)
	}

	gs.mu.Lock()
	gs.markJSONSnapshotSyncedLocked(boundary, engine, epoch)
	gs.mu.Unlock()
	return nil
}

// loadFromDisk loads the graph from disk
func (gs *GraphStorage) loadFromDisk() error {
	prof := newLoadProfiler()
	snapshotPath := filepath.Join(gs.dataDir, "snapshot.json")

	data, err := readFileWithFS(gs.fs, snapshotPath)
	if err != nil {
		return err
	}
	prof.mark("readFile")

	payload, isEncrypted, legacy, err := decodeSnapshotEnvelope(data)
	if err != nil {
		return err
	}
	data = payload

	if legacy {
		// Pre-M-14 headerless snapshot: no envelope flag to consult. The old
		// first-byte heuristic ("ciphertext isn't '{' or '['") mis-fired ~0.8%
		// of the time, because the stored payload begins with a random GCM
		// nonce that can collide with a JSON opener — a CI flake and a real
		// load-failure risk on genuine legacy encrypted snapshots. Instead,
		// let AES-GCM's authentication tag decide: a successful authenticated
		// decrypt means it was ciphertext; an auth failure means it was always
		// plaintext. This branch ages out as legacy files are rewritten with
		// the envelope.
		if gs.encryptionEngine != nil {
			if decrypted, derr := gs.encryptionEngine.Decrypt(data); derr == nil {
				data = decrypted
				gs.encryptionKeyProven = true
			}
			// derr != nil → not our ciphertext → genuine legacy plaintext; keep data.
		}
	} else if isEncrypted {
		// New-format envelope carries an explicit encrypted flag.
		if gs.encryptionEngine == nil {
			return fmt.Errorf("snapshot is encrypted but encryption is not enabled (set ENCRYPTION_ENABLED=true)")
		}
		decrypted, err := gs.encryptionEngine.Decrypt(data)
		if err != nil {
			return fmt.Errorf("failed to decrypt snapshot: %w", err)
		}
		data = decrypted
		gs.encryptionKeyProven = true
	}

	var snapshot struct {
		Nodes           map[uint64]*Node
		Edges           map[uint64]*Edge
		NodesByLabel    map[string][]uint64
		EdgesByType     map[string][]uint64
		OutgoingEdges   map[uint64][]uint64
		IncomingEdges   map[uint64][]uint64
		PropertyIndexes map[string]PropertyIndexSnapshot
		VectorIndexes   []VectorIndexDef
		NextNodeID      uint64
		NextEdgeID      uint64
		Stats           Statistics
		// WALBoundaryLSN is additive: absent in a snapshot written before this
		// field existed, which decodes as 0 and means "the boundary is
		// unknown, skip nothing" — today's behaviour, unchanged for old files.
		WALBoundaryLSN uint64
	}

	prof.mark("decode/decrypt envelope")

	if err := json.Unmarshal(data, &snapshot); err != nil {
		return fmt.Errorf("failed to unmarshal snapshot: %w", err)
	}
	prof.mark("json.Unmarshal")
	// A rewrite of this file would change nothing only if the envelope is
	// current and its encryption matches the engine we hold now.
	gs.jsonSnapshotLoadedInSync = !legacy && isEncrypted == (gs.encryptionEngine != nil)

	gs.rebucketSnapshotNodes(snapshot.Nodes)
	gs.rebucketSnapshotEdges(snapshot.Edges)
	prof.mark("rebucket nodes+edges")
	// The global label/type indexes are DERIVED indexes: their MEMBERSHIP is
	// rebuilt below from the authoritative flat node/edge set (mirroring how the
	// per-tenant indexes and edge adjacency are rebuilt — see below + the
	// rebuildEdgeAdjacencyFromSnapshot comment). This is what lets the in-memory
	// index be a set without a snapshot format bump: the serialized form stays
	// map[string][]uint64 for on-disk compatibility.
	//
	// We still seed the KEYS from the serialized index so a "sticky" label/type
	// — one whose last node/edge was deleted, leaving an empty bucket — stays
	// registered across restart (GetAllLabels and the GraphQL schema built from
	// it keep exposing it). Pre-Path-C this happened implicitly because the
	// empty []uint64 was serialized and restored; here membership comes from the
	// flat set and the empty buckets are reconstructed from the keys.
	gs.nodesByLabel = make(labelIndex)
	gs.edgesByType = make(labelIndex)
	for label := range snapshot.NodesByLabel {
		if gs.nodesByLabel[label] == nil {
			gs.nodesByLabel[label] = make(map[uint64]struct{})
		}
	}
	for edgeType := range snapshot.EdgesByType {
		if gs.edgesByType[edgeType] == nil {
			gs.edgesByType[edgeType] = make(map[uint64]struct{})
		}
	}
	// Edge adjacency is a DERIVED index, rebuilt from the authoritative flat
	// edge set — not restored from the serialized maps. The snapshot persists
	// only the plain gs.outgoingEdges/incomingEdges; with edge compression
	// enabled (the NewGraphStorage default), live adjacency migrates into the
	// compressed representation (compressedOutgoing/Incoming) which is NOT
	// serialized, leaving the plain maps empty at save time. A naive
	// `= snapshot.OutgoingEdges` restore therefore loses ALL adjacency on
	// reopen: edges load fine (GetEdge works) but GetOutgoingEdges/Incoming
	// return nothing, silently breaking every traversal after a restart.
	// Surfaced independently by two consumers (coi-screen path-finding +
	// Stór reference-survival). Rebuilding here is config-independent and
	// format-free (no snapshot schema bump). Disk-backed adjacency persists in
	// edgeStore on its own, so skip the rebuild there to avoid double-counting.
	gs.rebuildEdgeAdjacencyFromSnapshot(snapshot.Edges)
	prof.mark("edge adjacency rebuild")
	gs.nextNodeID = snapshot.NextNodeID
	gs.nextEdgeID = snapshot.NextEdgeID
	gs.stats = snapshot.Stats
	// The boundary this snapshot covers. The constructor raises the active
	// WAL backend's LSN counter to at least this value before replay, and
	// replayEntry skips every WAL entry at or below it.
	gs.snapshotBoundaryLSN = snapshot.WALBoundaryLSN
	// Restore avgQueryTimeBits from AvgQueryTime (needed for atomic operations)
	atomic.StoreUint64(&gs.avgQueryTimeBits, math.Float64bits(snapshot.Stats.AvgQueryTime))

	// Deserialize property indexes
	gs.propertyIndexes = make(map[string]*PropertyIndex)
	for key, idxSnapshot := range snapshot.PropertyIndexes {
		idx := &PropertyIndex{
			propertyKey: idxSnapshot.PropertyKey,
			indexType:   idxSnapshot.IndexType,
			index:       idxSnapshot.Index,
		}
		gs.propertyIndexes[key] = idx
	}

	// Recreate the vector index DEFINITIONS (empty HNSW graphs). The vectors
	// themselves are inserted after WAL replay, over the final node set, by
	// rebuildVectorIndexesFromNodes — so post-snapshot writes recovered from the
	// WAL are indexed too. Skip a definition whose index already exists (it can
	// when reopening into a process that pre-created indexes).
	for _, def := range snapshot.VectorIndexes {
		if gs.vectorIndex.HasIndexForTenant(tenantid.TenantID(def.TenantID), def.PropertyName) {
			continue
		}
		if err := gs.vectorIndex.CreateIndexForTenant(
			tenantid.TenantID(def.TenantID), def.PropertyName,
			def.Dimensions, def.M, def.EfConstruction, def.Metric,
		); err != nil {
			return fmt.Errorf("failed to recreate vector index %s/%s: %w", def.TenantID, def.PropertyName, err)
		}
	}

	// H4.3-followup: rebuild tenantNodesByLabel + tenantStats from the
	// snapshot's flat node set. The snapshot struct (line 135 above) only
	// persists the global nodesByLabel — without this loop, post-restart
	// per-tenant GraphQL queries 400 with `Cannot query field "tasks" on
	// type "Query"` until the tenant's next write reseeds the index.
	// Sibling fix to the WAL-replay fix in persistence_replay.go's
	// replayCreateNode (H4.3).
	prof.mark("property+vector index defs")

	for _, node := range snapshot.Nodes {
		for _, label := range node.Labels {
			addToLabelIndex(gs.nodesByLabel, label, node.ID)
		}
		gs.addNodeToTenantIndex(node)
	}
	prof.mark("node label+tenant index loop")

	// Edge sibling of the node rebuild above: the snapshot persists only
	// the global edgesByType, so without this loop tenantEdgesByType stays
	// empty after a clean restart and GetEdgesByTypeForTenant returns nil
	// for every loaded edge until the tenant's next write reseeds it. Same
	// defect H4.3 fixed on the node side; addEdgeToTenantIndex also rebuilds
	// per-tenant EdgeCount stats.
	for _, edge := range snapshot.Edges {
		addToLabelIndex(gs.edgesByType, edge.Type, edge.ID)
		gs.addEdgeToTenantIndex(edge)
	}
	prof.mark("edge type+tenant index loop")

	prof.report()
	return nil
}

// SetEncryption sets the encryption engine and key manager for the storage.
// Uses typed interfaces for compile-time safety.
//
// It writes rules.json again in the same call, sealed under the new engine, or
// as version 1 when engine is nil, so the registry never stays under the old
// key. It writes tenants.json and keycheck.json the same way (an absent
// tenants.json stays absent, and keycheck.json is removed for a nil engine).
// When a write fails, SetEncryption puts the original bytes of all three files
// back and returns the error, so the engine, the files and memory stay
// consistent. A tenants.json that does not open under the present key makes it
// refuse before any write.
// The snapshot is not written here. The next snapshot or Close writes it under
// the new engine (json_snapshot_clean.go).
//
// Lock order is rulesMu, then tenantDocMu, then gs.mu.
func (gs *GraphStorage) SetEncryption(engine encryption.EncryptDecrypter, keyManager encryption.KeyProvider) error {
	gs.rulesMu.Lock()
	defer gs.rulesMu.Unlock()
	// Held until the new engine is active. A tenant write in between would
	// seal the document under the old key.
	gs.tenantDocMu.Lock()
	defer gs.tenantDocMu.Unlock()

	// Keep the original bytes of the files so a failed write can put them
	// back. Re-sealing under the old engine instead would seal a file under a
	// key this call never proved (the #721 hazard).
	rulesPath := uniquenessRulesPath(gs.dataDir)
	rulesBefore, err := gs.readFileBytesOrNil(rulesPath)
	if err != nil {
		return fmt.Errorf("set encryption: uniqueness rules: %w", err)
	}
	tenantBefore, tenantAfter, err := gs.rekeyTenantDocument(engine)
	if err != nil {
		return fmt.Errorf("set encryption: tenant document: %w", err)
	}
	keyCheckBefore, err := gs.readFileBytesOrNil(keyCheckPath(gs.dataDir))
	if err != nil {
		return fmt.Errorf("set encryption: key check: %w", err)
	}
	wasPlaintext := gs.rulesFileWasPlaintext

	var rulesAfter []byte // stays nil, and so unused, until rules.json is written
	rekey := func() error {
		if err := gs.rewriteUniquenessRulesForEngine(engine); err != nil {
			return err
		}
		// Only used to word an error; an unreadable file reports as unknown.
		rulesAfter, _ = gs.readFileBytesOrNil(rulesPath)
		if tenantAfter != nil {
			if err := gs.publishTenantDocument(tenantAfter); err != nil {
				return err
			}
		}
		return gs.writeKeyCheck(engine)
	}
	// A write can fail after its file changed, because the directory sync
	// follows the rename or the remove. So each file needs the restore, also
	// the one whose write failed. An unchanged file is left alone.
	if err := rekey(); err != nil {
		oldEngine, _ := gs.rulesSealState()
		tenantPath := tenantDocumentPath(gs.dataDir)
		kcRestoreErr := gs.restoreFileBytes(keyCheckPath(gs.dataDir), keyCheckBefore)
		tenantRestoreErr := gs.restoreFileBytes(tenantPath, tenantBefore)
		rulesRestoreErr := gs.restoreFileBytes(rulesPath, rulesBefore)
		if rulesRestoreErr == nil {
			gs.rulesFileWasPlaintext = wasPlaintext
		}
		if kcRestoreErr != nil || tenantRestoreErr != nil || rulesRestoreErr != nil {
			return fmt.Errorf("set encryption: %w; the restore also failed (rules.json: %v; tenants.json: %v; keycheck.json: %v), so rules.json is %s, tenants.json is %s and keycheck.json is %s, and the data directory may refuse both keys",
				err, rulesRestoreErr, tenantRestoreErr, kcRestoreErr,
				gs.fileState(rulesPath, rulesBefore, rulesAfter),
				gs.fileState(tenantPath, tenantBefore, tenantAfter),
				gs.keyCheckState(oldEngine, engine))
		}
		return fmt.Errorf("set encryption: %w", err)
	}

	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.encryptionEngine = engine
	gs.keyManager = keyManager
	// The caller supplied this key for the snapshot the next Close writes, so
	// rules.json and the snapshot now agree on it.
	gs.encryptionKeyProven = engine != nil
	return nil
}

// Close performs cleanup
func (gs *GraphStorage) Close() error {
	// Check and mark as closed atomically. CompareAndSwap returns false
	// if closed was already true, giving us the "already closed" branch
	// without holding gs.mu.
	if !gs.closed.CompareAndSwap(false, true) {
		return fmt.Errorf("storage already closed")
	}

	// Held to the end: Close cuts the WAL and then closes the file.
	gs.compactMu.Lock()
	defer gs.compactMu.Unlock()

	// Snapshot first, and do NOT return early when it refuses. Munmap is not
	// managed by the garbage collector and the WAL holds a file handle, while
	// `closed` is already true above — so an early return leaks both and no
	// second Close can clean up, because it answers "storage already closed".
	//
	// captureMmapSnapshot refuses to write when a base record is damaged (#521),
	// which turned this from a full-disk edge case into something ordinary bit
	// rot reaches.
	//
	// An Ephemeral store skips the snapshot: its caller discards the
	// directory, and on a large graph the snapshot was the biggest allocation
	// of the store's life. It still releases everything below.
	var snapErr error
	if !gs.ephemeral {
		_, snapErr = gs.snapshotWithBoundary(true)
	}
	var errs []error
	if snapErr != nil {
		errs = append(errs, snapErr)
	}

	// Unmap the mmap snapshot base. Safe because reads are copy-on-read: any
	// node/edge already returned to a caller owns its bytes (no alias into the
	// mapping). On success the snapshot above captured the merged live state; on
	// a refusal the OLD file plus the WAL stay the recovery pair, and neither
	// needs this mapping.
	if gs.mmapSnap != nil {
		if err := gs.mmapSnap.close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to unmap snapshot: %w", err))
		}
		gs.mmapSnap = nil
	}

	if gs.useDiskBackedEdges && gs.edgeStore != nil {
		if err := gs.edgeStore.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close EdgeStore: %w", err))
		}
	}

	// Truncate ONLY after a snapshot that succeeded. This is the invariant the
	// refusal depends on: with no new snapshot on disk, the old snapshot and the
	// WAL together are the only complete copy, so emptying the WAL here would
	// destroy exactly what the refusal protected.
	//
	// The Close runs either way. Skipping it on a truncate failure was the same
	// leak in a second place.
	if snapErr == nil {
		if err := gs.truncateActiveWAL(); err != nil {
			errs = append(errs, err)
		}
	}

	switch {
	case gs.useBatching && gs.batchedWAL != nil:
		if err := gs.batchedWAL.Close(); err != nil {
			errs = append(errs, err)
		}
	// The compressed WAL had no case here at all, so CompressedWAL.Close was
	// called nowhere in this package and every store opened with
	// EnableCompression leaked its handle on an ORDINARY shutdown. Not an error
	// path: the happy one.
	case gs.useCompression && gs.compressedWAL != nil:
		if err := gs.compressedWAL.Close(); err != nil {
			errs = append(errs, err)
		}
	case gs.wal != nil:
		if err := gs.wal.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	// Last: another process may open the directory the moment this returns,
	// so every write above must be finished first. A tenant write in progress
	// holds tenantDocMu; a later one sees closed and is refused.
	gs.tenantDocMu.Lock()
	defer gs.tenantDocMu.Unlock()
	if gs.releaseDataDirLock != nil {
		if err := gs.releaseDataDirLock(); err != nil {
			errs = append(errs, fmt.Errorf("failed to release data directory lock: %w", err))
		}
		gs.releaseDataDirLock = nil
	}

	return errors.Join(errs...)
}

// activeWALPoisoned reports whether the active WAL backend is poisoned by a
// prior sync failure (nil while healthy, or absent). Mirrors the same
// useBatching/useCompression/plain dispatch as walBoundaryLSNLocked and
// raiseWALLSNToSnapshotBoundary (compact_wal.go).
func (gs *GraphStorage) activeWALPoisoned() error {
	switch {
	case gs.useBatching && gs.batchedWAL != nil:
		return gs.batchedWAL.Poisoned()
	case gs.useCompression && gs.compressedWAL != nil:
		return gs.compressedWAL.Poisoned()
	case gs.wal != nil:
		return gs.wal.Poisoned()
	}
	return nil
}

// truncateActiveWAL truncates whichever WAL backend is active. The single
// place both Close and Snapshot's poisoned-WAL truncate call, so the
// three-way backend dispatch for "which Truncate to call" exists once.
func (gs *GraphStorage) truncateActiveWAL() error {
	switch {
	case gs.useBatching && gs.batchedWAL != nil:
		return gs.batchedWAL.Truncate()
	case gs.useCompression && gs.compressedWAL != nil:
		return gs.compressedWAL.Truncate()
	case gs.wal != nil:
		return gs.wal.Truncate()
	}
	return nil
}
