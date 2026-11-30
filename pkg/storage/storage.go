package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dd0wney/graphdb/pkg/metrics"
	"github.com/dd0wney/graphdb/pkg/tenantid"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/wal"
)

// ErrNodeNotFound and ErrEdgeNotFound are defined in errors.go

// DefaultStorageConfig returns the config NewGraphStorage uses. Callers
// that need to override a single field (e.g. wire EncryptionEngine at
// construction time) start from this instead of duplicating defaults.
func DefaultStorageConfig(dataDir string) StorageConfig {
	return StorageConfig{
		DataDir: dataDir,
		// Per-write fsync is the default: it is the strongest-durability path
		// AND the fastest on local/NVMe storage, where an fsync (~11µs) is far
		// cheaper than BatchedWAL's flush-interval wait. The FlushInterval
		// benchmark (bench_wal_flush_interval_test.go) measured per-write fsync
		// at ~10.8µs/op vs batched-1ms at ~135µs/op — 13× faster — because at low
		// writer counts each batched write is bounded by the flush timer.
		// BatchedWAL (EnableBatching: true) amortizes fsync across a batch and
		// wins only when fsync is EXPENSIVE — slow or networked disks under high
		// write concurrency. Enable it per-deployment there; durability is
		// preserved either way (a write returns only after its (batch-)fsync).
		EnableBatching:        false,
		EnableCompression:     false,
		EnableEdgeCompression: true, // Enabled by default for 5.08x memory savings
		BatchSize:             100,
		FlushInterval:         10 * time.Millisecond,
		// mmap-backed lazy reopen is the DEFAULT as of v1.2 (validated: #440
		// property-based JSON<->mmap oracle proves byte-identical enumeration;
		// #444 measured reopen ~1370x cheaper than JSON at ICIJ scale). It is
		// safe to default because mmapEligible() falls back to the JSON path
		// automatically when incompatible (encryption enabled, disk-backed
		// edges) and reopen loads a legacy snapshot.json when no snapshot.mmap
		// exists (existing stores migrate to mmap on their next Close). Opt out
		// with UseMmapSnapshot:false (library) or GRAPHDB_STORAGE_MODE=json (cmd).
		UseMmapSnapshot: true,
	}
}

// NewGraphStorage creates a new graph storage engine with default config
func NewGraphStorage(dataDir string) (*GraphStorage, error) {
	return NewGraphStorageWithConfig(DefaultStorageConfig(dataDir))
}

// NewGraphStorageWithConfig creates a new graph storage engine with custom config
func NewGraphStorageWithConfig(config StorageConfig) (*GraphStorage, error) {
	gs := &GraphStorage{
		nodesByLabel:    make(labelIndex),
		edgesByType:     make(labelIndex),
		outgoingEdges:   make(map[uint64][]uint64),
		incomingEdges:   make(map[uint64][]uint64),
		propertyIndexes: make(map[string]*PropertyIndex),
		vectorIndex:     NewVectorIndex(),
		// Tenant-scoped indexes for multi-tenancy.
		// Keyed by tenantid.TenantID since audit task A1 (2026-05-06).
		tenantNodesByLabel: make(map[tenantid.TenantID]labelIndex),
		tenantEdgesByType:  make(map[tenantid.TenantID]labelIndex),
		tenantStats:        make(map[tenantid.TenantID]*TenantStats),
		tenantNodeIDs:      make(map[tenantid.TenantID]map[uint64]struct{}),
		tenantEdgeIDs:      make(map[tenantid.TenantID]map[uint64]struct{}),
		compressedOutgoing: make(map[uint64]*CompressedEdgeList),
		compressedIncoming: make(map[uint64]*CompressedEdgeList),
		useEdgeCompression: config.EnableEdgeCompression,
		shardMask:          255, // 256 shards - 1 for bitwise AND
		dataDir:            config.DataDir,
		useBatching:        config.EnableBatching,
		useCompression:     config.EnableCompression,
		nextNodeID:         1,
		nextEdgeID:         1,
		metricsRegistry:    metrics.DefaultRegistry(),
		// Set before loadFromDisk below so an encrypted snapshot can
		// decrypt during construction (M-14).
		encryptionEngine: config.EncryptionEngine,
		keyManager:       config.KeyManager,
		// ADR 0001: the registry map always exists so RegisterUniquenessRule
		// never nil-checks it; the required list is deployment config,
		// copied once and never mutated after construction.
		uniquenessRules:         make(map[string]UniquenessRule),
		requiredUniquenessRules: config.RequiredUniquenessRules,
		ephemeral:               config.Ephemeral,
	}

	// Initialize shard locks for fine-grained concurrency
	for i := range gs.shardLocks {
		gs.shardLocks[i] = &sync.RWMutex{}
	}

	// Initialize the partitioned node and edge shards. Each shard is a
	// distinct map; *Shards[i & shardMask] holds the entity for ID i.
	for i := range gs.nodeShards {
		gs.nodeShards[i] = make(map[uint64]*Node)
	}
	for i := range gs.edgeShards {
		gs.edgeShards[i] = make(map[uint64]*Edge)
	}

	// Resolve the filesystem driver before the first file operation below.
	gs.fs = config.FS
	if gs.fs == nil {
		gs.fs = vfs.Default()
	}

	// Everything below can acquire a WAL handle, an EdgeStore and an mmap
	// mapping, and every error return after that point used to abandon them.
	// The caller receives no store on a failure, so it has nothing to Close and
	// the resources are unreclaimable for the life of the process. CERT
	// FIO42-C, and the shape that rule predicts: violated on the error paths,
	// because the happy path closes.
	//
	// A fault sweep counted the reach — 4 leaking points on an ordinary open,
	// 6 with disk-backed edges, and 17 on the encryption-toggle path, which
	// does the most work after the WAL opens. One defer, rather than a close
	// beside every return, is what keeps that count at zero as returns are
	// added.
	opened := false
	defer func() {
		if !opened {
			gs.releaseAfterFailedOpen()
		}
	}()

	// Create data directory if it doesn't exist
	if err := gs.fs.MkdirAll(config.DataDir, dirPermissions); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}

	// Lock the directory before anything reads or writes it. A second store
	// on one directory appends to the same WAL and overwrites the snapshot on
	// Close, so one of them silently discards the other's writes.
	if !config.skipDataDirLock {
		if err := gs.lockDataDir(config.DataDir); err != nil {
			return nil, err
		}
	}

	// Under the lock, so no other store can write into the directory between
	// this check and the first write below.
	if config.Ephemeral {
		if err := gs.guardEphemeralDirEmpty(); err != nil {
			return nil, err
		}
	}

	// Compare the key with keycheck.json before any WAL constructor, snapshot
	// load or rules write can create or change a file under a wrong key.
	if err := gs.checkKeyAtOpen(); err != nil {
		return nil, err
	}

	// Initialize WAL (compressed, batched, or regular) - skip in bulk import
	// mode and for an Ephemeral store, neither of which replays one.
	if !config.BulkImportMode && !config.Ephemeral {
		if config.EnableCompression {
			compressedWAL, err := wal.NewCompressedWALWithFS(filepath.Join(config.DataDir, "wal"), gs.fs)
			if err != nil {
				return nil, fmt.Errorf("failed to initialize compressed WAL: %w", err)
			}
			gs.compressedWAL = compressedWAL
		} else if config.EnableBatching {
			batchedWAL, err := wal.NewBatchedWALWithFS(
				filepath.Join(config.DataDir, "wal"),
				config.BatchSize,
				config.FlushInterval,
				gs.fs,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to initialize batched WAL: %w", err)
			}
			gs.batchedWAL = batchedWAL
		} else {
			walInstance, err := wal.NewWALWithFS(filepath.Join(config.DataDir, "wal"), gs.fs)
			if err != nil {
				return nil, fmt.Errorf("failed to initialize WAL: %w", err)
			}
			gs.wal = walInstance
		}
	}

	// Load the uniqueness-rules registry (ADR 0001). Before the disk-backed
	// edge and snapshot loading below so a corrupt or oversized rules.json
	// refuses the open before any other on-disk state is touched.
	if err := gs.loadUniquenessRules(); err != nil {
		return nil, err
	}

	// Initialize disk-backed edge storage if enabled (Milestone 2)
	if config.UseDiskBackedEdges {
		cacheSize := config.EdgeCacheSize
		if cacheSize == 0 {
			cacheSize = 10000 // Default cache size
		}

		edgeStoreDir := filepath.Join(config.DataDir, "edgestore")
		edgeStore, err := NewEdgeStoreWithFS(gs.fs, edgeStoreDir, cacheSize)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize EdgeStore: %w", err)
		}
		gs.edgeStore = edgeStore
		gs.useDiskBackedEdges = true
	}

	// Try to load from disk. When the mmap reopen mode is eligible and a
	// snapshot.mmap exists, take the lazy mmap path; otherwise the JSON path.
	// (A store opened in mmap mode with only a legacy snapshot.json loads JSON
	// here and writes snapshot.mmap on its next Snapshot.)
	gs.useMmapSnapshot = mmapEligible(config)
	loadErr := error(nil)
	if gs.useMmapSnapshot && fileExistsWithFS(gs.fs, mmapSnapshotPath(config.DataDir)) {
		loadErr = gs.loadFromDiskMmap()
	} else {
		loadErr = gs.loadFromDisk()
	}
	if loadErr != nil {
		// A missing snapshot means a fresh database ONLY when no snapshot of
		// the other format is sitting beside it. Refuse rather than open
		// empty: the empty store is indistinguishable from a real one, and
		// the next Close() overwrites the snapshot that still holds the data.
		if os.IsNotExist(loadErr) && mmapSnapshotStranded(gs.fs, config) {
			return nil, fmt.Errorf(
				"data directory %q holds snapshot.mmap, but this store is not configured for the mmap "+
					"snapshot path, so it would load an empty database. Set GRAPHDB_STORAGE_MODE=mmap "+
					"(or StorageConfig.UseMmapSnapshot, with encryption and disk-backed edges off), or "+
					"restore a json-mode archive",
				config.DataDir)
		}
		// If no snapshot exists, that's OK (fresh database)
		if !os.IsNotExist(loadErr) {
			return nil, fmt.Errorf("failed to load from disk: %w", loadErr)
		}
	}

	// Refuse the open when the active WAL backend's recovered LSN is below
	// the boundary the loaded snapshot recorded. Must run before the raise
	// below: raiseWALLSNToSnapshotBoundary would otherwise overwrite the
	// recovered value this check needs. See guardWALNotBehindSnapshot.
	if err := gs.guardWALNotBehindSnapshot(); err != nil {
		return nil, err
	}

	// BulkImportMode opened no WAL, so the replay below reads nothing. Refuse
	// when a WAL file holds writes the snapshot does not cover, instead of
	// dropping them. See guardBulkImportWALReplayed.
	if config.BulkImportMode {
		if err := gs.guardBulkImportWALReplayed(); err != nil {
			return nil, err
		}
	}

	// Refuse the open when the OTHER WAL backend's file still holds bytes.
	// The guard above cannot see this: the backend this open selected
	// usually has no file at all, so its recovered LSN is 0 and that check
	// returns nil on the zero while the previous backend's writes sit
	// unread. See guardWALBackendNotSwitched.
	if err := gs.guardWALBackendNotSwitched(); err != nil {
		return nil, err
	}

	// Raise the active WAL backend's LSN counter to at least the boundary the
	// loaded snapshot recorded, before replay reads gs.snapshotBoundaryLSN to
	// decide what to skip. See raiseWALLSNToSnapshotBoundary.
	gs.raiseWALLSNToSnapshotBoundary()

	// Replay WAL entries since last snapshot
	if err := gs.replayWAL(); err != nil {
		return nil, fmt.Errorf("failed to replay WAL: %w", err)
	}

	// Rebuild the HNSW vector index from the FINAL node set (snapshot + WAL
	// replay). The index definitions were recreated in loadFromDisk; the graph
	// itself is not serialized, so without this every vector search silently
	// returns nothing after a restart. Must run last so post-snapshot writes
	// recovered above are indexed too.
	gs.rebuildVectorIndexesFromNodes()

	// H-3 toggle hygiene: encryption is on but the replay saw pre-toggle
	// plaintext entries. Checkpoint once (the snapshot is encrypted; WAL
	// entries ≤ boundary are dropped) so the plaintext leaves the disk
	// instead of lingering next to new ciphertext.
	//
	// MEASURED, not argued. A crash sweep by the github.com/dd0wney/fault
	// session (harness fault-graphdb-sweep, beside this repository and not
	// in it), pinned at graphdb b7f904f:
	//
	//	states 25, reopened 25, reopen failures 0
	//	states that held plaintext before the reopen 12
	//	violations 0
	//
	// Conditions, because a figure without them is the defect this comment
	// exists to prevent.
	//
	// MODEL. crash.Model{}, the zero value: exhaustive cover, whole-Write
	// loss (Sector 0, so no sector tearing), metadata pending until the
	// parent directory is synced. The same model the mmap publish sweep
	// used, NOT the Cover: Prefixes the LSA sweep needed.
	//
	// SCENARIO, two phases, because this branch needs a WAL written
	// WITHOUT encryption and then replayed WITH it.
	//
	//	phase 1  unencrypted store, 3 nodes, each with one property
	//	         holding a canary. ABANDONED, not closed.
	//	phase 2  record the crash over the real directory, reopen WITH
	//	         an engine, Close. Then run every state, reopen each
	//	         rebuilt state with the engine, and scan.
	//
	// Phase 1 is abandoned rather than closed because a clean Close
	// snapshots successfully and truncates the WAL (persistence.go, the
	// Close truncate path, gated on that success), which would destroy
	// the very plaintext this branch exists to purge.
	//
	// THE SCANNER, and this is the most important condition on the
	// figure. It reads the RAW BYTES of every file under the data
	// directory and matches three forms of the canary: the literal,
	// base64.StdEncoding, and base64.RawStdEncoding. graphdb stores
	// property values base64-encoded, so a scanner checking only for
	// literal ASCII would report "no plaintext" for data one base64 -d
	// from readable. Base64 is an encoding, not encryption.
	//
	// FOUR CONTROLS gate the figure above:
	//
	//	the canary must be findable BEFORE the toggle, or the sweep
	//	  refuses to run
	//	the UNCRASHED toggle must leave none, or the invariant is wrong
	//	  rather than the code
	//	the original directory must be byte-identical across the sweep,
	//	  or the run is VOID
	//	at least one state must have held plaintext when its reopen
	//	  began. 12 did — a reachability control, not a claim that 12 is
	//	  an interesting number.
	//
	// What the number does NOT say. It walks the toggle path, not every
	// route by which plaintext reaches a disk: nothing here scans the
	// LSM, the btree, backups, logs, swap, or core dumps. One fixture — 3
	// nodes, one tenant, one property, one key — is not a size or shape
	// argument. Sector 0 means whole writes are lost or kept; it says
	// nothing about a torn write inside one. This was a single process,
	// with no concurrent writer and no second store on the same
	// directory. It says nothing about a deployment where the toggle
	// never runs because encryption was on from the start; that is a
	// different path and it is unmeasured. 25 states is what this model
	// yields for THIS scenario — a longer scenario has more crash points
	// and this result does not extend to them. A reader who takes "the
	// encryption toggle is crash-safe" to mean "plaintext cannot survive
	// on this disk" would be wrong.
	if gs.encryptionEngine != nil && gs.walReplaySawPlaintext {
		if err := gs.CompactWAL(); err != nil {
			return nil, fmt.Errorf("failed to purge plaintext WAL entries after enabling encryption: %w", err)
		}
	}
	// A store with no snapshot, no WAL entry and no rules.json holds nothing
	// that a key could contradict, so the configured key defines it.
	if gs.encryptionEngine != nil && !gs.rulesFileExisted && gs.walReplayedEntries == 0 && os.IsNotExist(loadErr) {
		gs.encryptionKeyProven = true
	}
	if err := gs.sealPlaintextRulesAfterOpen(); err != nil {
		return nil, err
	}
	// Reaching here under an engine means the open either proved the key or
	// found no ciphertext to contradict it, so the engine may define the check.
	if gs.encryptionEngine != nil && !gs.ephemeral && !gs.keyCheckExisted {
		if err := gs.writeKeyCheck(gs.encryptionEngine); err != nil {
			return nil, fmt.Errorf("failed to write keycheck.json: %w", err)
		}
	}

	// Everything that construction can log is logged now (replay, the
	// plaintext purge above). A Close whose boundary still equals this LSN
	// wrote nothing to the WAL; mmapSnapshotCleanLocked reads it.
	gs.mu.Lock()
	gs.walLSNAtOpen = gs.walBoundaryLSNLocked()
	// JSON mode: the file we loaded is the live state when the replay put
	// nothing on top of it and a rewrite would produce the same envelope.
	// A plaintext purge above already recorded its own sync point.
	if gs.jsonSnapshotLoadedInSync && gs.walReplayedEntries == 0 {
		gs.markJSONSnapshotSyncedLocked(gs.walLSNAtOpen, gs.encryptionEngine, gs.jsonSyncEpoch)
	}
	gs.mu.Unlock()

	opened = true
	return gs, nil
}

// releaseAfterFailedOpen closes everything the constructor acquired, for a
// construction that is about to return an error instead of a store.
//
// Each error is discarded on purpose. The constructor is already returning the
// failure that brought us here, and a cleanup error would replace the one that
// says what actually went wrong. The handle is the point, not the report.
//
// Independent ifs rather than a switch: only one WAL flavour is ever set today,
// and a guard that depends on that staying true is a guard that stops working
// the day it does not.
func (gs *GraphStorage) releaseAfterFailedOpen() {
	// The mapping first. Munmap is not managed by the garbage collector, so a
	// leaked mapping is address space nothing will ever reclaim — worse than a
	// leaked descriptor, and mmap mode is on by default since v1.2.
	if gs.mmapSnap != nil {
		_ = gs.mmapSnap.close()
		gs.mmapSnap = nil
	}
	if gs.edgeStore != nil {
		_ = gs.edgeStore.Close()
		gs.edgeStore = nil
	}
	if gs.batchedWAL != nil {
		_ = gs.batchedWAL.Close()
		gs.batchedWAL = nil
	}
	if gs.compressedWAL != nil {
		_ = gs.compressedWAL.Close()
		gs.compressedWAL = nil
	}
	if gs.wal != nil {
		_ = gs.wal.Close()
		gs.wal = nil
	}
	// Last, after every file handle in the directory is closed.
	if gs.releaseDataDirLock != nil {
		_ = gs.releaseDataDirLock()
		gs.releaseDataDirLock = nil
	}
}

// NOTE: Parallel traversal methods (BFS, DFS, shortest path) are available
// via the parallel package to avoid circular dependencies:
//
//   import "github.com/dd0wney/graphdb/pkg/parallel"
//
//   traverser := parallel.NewParallelTraverser(graph, numWorkers)
//   defer traverser.Close()
//   results := traverser.TraverseBFS(startNodes, maxDepth)
//
// See pkg/parallel/traverse.go for full API documentation.
