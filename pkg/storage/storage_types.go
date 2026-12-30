package storage

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/metrics"
	"github.com/dd0wney/graphdb/pkg/tenantid"
	"github.com/dd0wney/graphdb/pkg/vfs"
	"github.com/dd0wney/graphdb/pkg/wal"
)

const (
	// File and directory permissions. Owner-only (security audit H-2):
	// the snapshot file is customer-data-equivalent and the data
	// directory holds the WAL + snapshots, so neither should be readable
	// by other local users. (The audit named wal/search/lsm and assumed
	// pkg/storage was already 0600 — it was 0644/0755; tightened here too.)
	dirPermissions  = 0o700 // rwx------: owner only
	filePermissions = 0o600 // rw-------: owner only
)

// GraphStorage is the core in-memory graph storage engine
type GraphStorage struct {
	// Core data structures
	//
	// nodeShards partitions all nodes across 256 disjoint maps, indexed
	// by `id & shardMask`. Each shard is guarded by shardLocks[i]; this
	// lets concurrent readers on different shards proceed without
	// contending on a single global lock and avoids the Go runtime
	// "concurrent map read and map write" panic that a single shared
	// map would risk under shard-grained locking. Audit task A4
	// (2026-05-10).
	nodeShards [256]map[uint64]*Node
	// edgeShards mirrors nodeShards's partition shape for edges.
	// Same rationale: a single shared map[uint64]*Edge can't be safely
	// read under shard.RLock while another goroutine writes to it under
	// any lock — Go's map runtime panics on concurrent map read+write
	// even across distinct keys (bucket splits / rehash mutate map
	// metadata). Audit task A4-edges (2026-05-10).
	edgeShards [256]map[uint64]*Edge

	// Indexes for fast lookups
	nodesByLabel    labelIndex                // label -> set of node IDs (O(1) remove; see node_indexing.go)
	edgesByType     labelIndex                // edge type -> set of edge IDs
	outgoingEdges   map[uint64][]uint64       // node ID -> outgoing edge IDs (uncompressed)
	incomingEdges   map[uint64][]uint64       // node ID -> incoming edge IDs (uncompressed)
	propertyIndexes map[string]*PropertyIndex // property key -> index
	vectorIndex     *VectorIndex              // vector search indexes

	// Tenant-scoped indexes for multi-tenancy.
	// Keyed by tenantid.TenantID since audit task A1 (2026-05-06); public
	// methods that take "tenantID string" still convert at the boundary
	// until A3 migrates the public surface.
	tenantNodesByLabel map[tenantid.TenantID]labelIndex   // tenant -> label -> set of node IDs
	tenantEdgesByType  map[tenantid.TenantID]labelIndex   // tenant -> edge type -> set of edge IDs
	tenantStats        map[tenantid.TenantID]*TenantStats // tenant -> usage statistics

	// tenantNodeIDs is the per-tenant node-ID enumeration index: the set
	// of every node ID owned by a tenant, label or not. It exists so
	// GetAllNodesForTenant enumerates only the caller's nodes (O(tenant))
	// instead of scanning all 256 shards across every tenant and filtering
	// (O(total-DB) — the H4 cross-tenant read amplification). A set, not a
	// slice, so create/delete maintenance stays O(1) on the write hot path.
	// Unlike tenantNodesByLabel it includes unlabeled nodes — which is the
	// gap that forced the full-scan fallback. Maintained by add/remove-
	// NodeToTenantIndex, so it is rebuilt on snapshot-load and WAL-replay
	// through the same hook (no on-disk format change). Track P item (2)
	// (AUDIT_performance_saas_load_2026-06-02 § H4).
	tenantNodeIDs map[tenantid.TenantID]map[uint64]struct{} // tenant -> set of node IDs

	// tenantEdgeIDs is the edge analogue of tenantNodeIDs: the set of every
	// edge ID owned by a tenant. It backs GetAllEdgesForTenant (and so the
	// GraphQL edge connection resolvers) so a tenant's edge enumeration is
	// O(tenant) instead of a full cross-tenant shard scan (H4). Same set-vs-
	// slice rationale and same rebuild-via-addEdgeToTenantIndex property as
	// tenantNodeIDs — and that rebuild only became correct once the edge
	// tenant index was wired into snapshot-load + WAL-replay (#259).
	tenantEdgeIDs map[tenantid.TenantID]map[uint64]struct{} // tenant -> set of edge IDs

	// Compressed edge storage (optional)
	compressedOutgoing map[uint64]*CompressedEdgeList // node ID -> compressed outgoing edges
	compressedIncoming map[uint64]*CompressedEdgeList // node ID -> compressed incoming edges
	useEdgeCompression bool

	// Disk-backed edge storage (Milestone 2)
	edgeStore          *EdgeStore // LSM-backed edge storage with LRU cache
	useDiskBackedEdges bool       // If true, use EdgeStore instead of in-memory maps

	// mmap-backed lazy reopen (graphdb ask #1, Stage 1). When mmapSnap != nil
	// the snapshot is memory-mapped and nodes/edges materialize lazily on read
	// (mmapSnap is the read-only base). The nodeShards/edgeShards maps act as a
	// copy-on-write OVERLAY: writes promote the entry into its shard and mutate
	// there; reads resolve overlay → mmap base. deletedNodes/deletedEdges
	// tombstone mmap-resident entries removed since open, sharded and guarded by
	// shardLocks exactly like nodeShards (read under rlockShard, write under
	// lockShard). All nil/empty when mmap mode is off, so the JSON path is
	// unchanged. See mmap_snapshot_loader.go.
	useMmapSnapshot bool // write snapshot.mmap (set from mmapEligible at construction)
	// ephemeral is StorageConfig.Ephemeral, copied once at construction and
	// never mutated after, so it is read without a lock.
	ephemeral bool

	// fs is the filesystem driver, resolved once at construction from
	// StorageConfig.FS. Never nil after NewGraphStorageWithConfig returns.
	fs       vfs.FileSystem
	mmapSnap *mmapSnapshot
	// releaseDataDirLock drops the lock on <DataDir>/LOCK. Nil when the driver
	// has no Locker, on a platform without flock, and for skipDataDirLock.
	releaseDataDirLock func() error
	deletedNodes       [256]map[uint64]struct{}
	deletedEdges       [256]map[uint64]struct{}
	// walLSNAtOpen is the WAL LSN once construction finished (snapshot loaded,
	// WAL replayed). A Close whose boundary still equals it logged nothing;
	// mmapSnapshotCleanLocked uses that as one of its four conditions.
	walLSNAtOpen uint64
	// snapshotBoundaryLSN is the WAL boundary LSN the loaded snapshot
	// recorded (WALBoundaryLSN in both the JSON and mmap formats), set by
	// loadFromDisk / loadFromDiskMmap before replayWAL runs. Every WAL entry
	// at or below it is already reflected in the state just loaded, so
	// replayEntry skips it, and the constructor raises the active WAL
	// backend's counter to at least this value (RaiseLSNTo) before replay
	// starts. Zero for a snapshot written before this field existed, or for
	// a fresh database — both read as "skip nothing," today's behaviour.
	// Constructor-only; no locking.
	snapshotBoundaryLSN uint64

	// ID generators
	nextNodeID uint64
	nextEdgeID uint64

	// Concurrency control
	mu         sync.RWMutex       // Global lock for global indexes (label/property/vector/tenant)
	shardLocks [256]*sync.RWMutex // Per-shard locks; shardLocks[i] guards nodeShards[i]
	shardMask  uint64             // Mask for efficient shard calculation (255 for 256 shards)
	// closed is read on the GetNode hot path which now takes only the
	// per-shard read lock (audit task A4, 2026-05-10); using atomic.Bool
	// avoids the previous gs.mu.RLock/RUnlock dance just to read a bool.
	closed atomic.Bool

	// Persistence
	dataDir        string
	wal            *wal.WAL
	batchedWAL     *wal.BatchedWAL
	compressedWAL  *wal.CompressedWAL
	useBatching    bool
	useCompression bool
	// compactMu covers every cut of the WAL: CompactWAL (one snapshot+truncate
	// checkpoint at a time), Close, DeleteAllNodes, and Snapshot on a poisoned
	// WAL. HoldWALCompaction is how a backup keeps them out. Independent of
	// gs.mu — the checkpoint takes gs.mu.RLock internally via
	// snapshotWithBoundary.
	compactMu sync.Mutex
	// txWALBarrier closes the Transaction.Commit window where buffered
	// changes are applied in-memory under gs.mu.Lock but the WAL batch is
	// appended AFTER the unlock: Commit holds the read side from before
	// its unlock until the append lands; snapshotWithBoundary takes the
	// write side (under gs.mu.RLock) so a boundary LSN is never captured
	// while a commit's entries are applied-but-unappended. Deadlock-free:
	// read-holders never wait on gs.mu, and the two lock-orders
	// (mu.Lock→barrier.RLock vs mu.RLock→barrier.Lock) cannot overlap
	// because gs.mu already excludes them from each other.
	txWALBarrier sync.RWMutex

	// Statistics (using atomic operations for thread-safety)
	stats Statistics
	// Internal field for atomic float64 operations on AvgQueryTime
	avgQueryTimeBits uint64 // Stores AvgQueryTime as bits for atomic access

	// Transaction management
	txIDCounter uint64

	// Metrics
	metricsRegistry *metrics.Registry

	// Encryption (using typed interfaces for compile-time safety)
	encryptionEngine encryption.EncryptDecrypter // Handles data encryption/decryption
	keyManager       encryption.KeyProvider      // Manages encryption keys
	// walReplaySawPlaintext is set during constructor-time WAL replay
	// when encryption is enabled but a legacy plaintext entry was
	// replayed — the constructor then runs CompactWAL once so pre-toggle
	// plaintext leaves the disk (H-3). Constructor-only; no locking.
	walReplaySawPlaintext bool
	// walReplayedEntries counts the WAL entries constructor-time replay
	// applied on top of the loaded snapshot. Constructor-only; no locking.
	// Non-zero means the snapshot on disk is behind memory at open.
	walReplayedEntries uint64
	// walSkippedEntries counts the WAL entries constructor-time replay found
	// at or below snapshotBoundaryLSN and did not apply, because the loaded
	// snapshot already reflects them. Constructor-only; no locking.
	walSkippedEntries uint64
	// jsonSnapshotLoadedInSync is set by loadFromDisk when the snapshot it
	// read is in the current envelope format and its encryption matches the
	// engine, so a rewrite would produce the same file. Constructor-only.
	jsonSnapshotLoadedInSync bool
	// jsonSnapshotSync is the JSON-mode sync point; see json_snapshot_clean.go.
	// Guarded by gs.mu.
	jsonSnapshotSync jsonSnapshotSync
	// jsonSyncEpoch counts invalidations of the sync point. Guarded by gs.mu.
	jsonSyncEpoch uint64
	// walWriteFailed is set when any WAL append fails and never cleared: a
	// write that reached memory and not the WAL leaves the LSN behind the
	// state, so the LSN can no longer prove a Close has nothing to write.
	walWriteFailed atomic.Bool
	// snapshotMu covers a snapshot from the capture of the state to the rename
	// of the file, in both formats. Snapshots are then published in the order
	// they were captured, so an older one never replaces the file on whose
	// strength CompactWAL or Close cut the WAL. It also keeps two of them off
	// the one temporary path. Taken after compactMu and before gs.mu.
	snapshotMu sync.Mutex

	// observers is the registered NodeObserver slice. Mutated by
	// AddObserver under gs.mu.Lock; snapshot-copied for dispatch under
	// gs.mu.RLock by snapshotObservers (pkg/storage/observation.go).
	// R2.1 / S11 spike §7.4.
	observers []NodeObserver

	// uniquenessRules is the registry ADR 0001 introduces: a
	// deployment-configured set of (label, propertyKey) uniqueness
	// constraints, keyed by rule name, persisted to rules.json (see
	// uniqueness_rules.go).
	uniquenessRules map[string]UniquenessRule
	// requiredUniquenessRules is deployment configuration
	// (StorageConfig.RequiredUniquenessRules), copied once at construction
	// and never mutated after. Read under rulesMu alongside uniquenessRules
	// for a consistent view, even though this slice itself never changes.
	requiredUniquenessRules []RequiredUniquenessRule
	// tenantDocMu guards tenants.json and tenants.marker. Lock order: rulesMu,
	// then tenantDocMu, then mu. It is never held while compactMu or
	// snapshotMu is taken.
	tenantDocMu sync.Mutex
	// tenantDocEncrypted is set when the start encrypted a plain tenants.json.
	tenantDocEncrypted atomic.Bool

	// rulesMu guards uniquenessRules and requiredUniquenessRules. NOT gs.mu:
	// CreateNodeWithUniquenessRulesForTenant reads this registry and then
	// calls a gs.mu-taking primitive (CreateNodeWithUniquePropertyForTenant
	// or CreateNodeWithTenant), so sharing gs.mu would make that call
	// re-entrant.
	rulesMu sync.RWMutex

	// rulesFileWasPlaintext records that loadUniquenessRules read a version 1
	// rules.json. The constructor seals it under an engine only once the rest
	// of the open has proved the engine's key (sealPlaintextRulesAfterOpen).
	rulesFileWasPlaintext bool
	// rulesFileExisted records that loadUniquenessRules found a rules.json.
	// Constructor-only; no locking.
	rulesFileExisted bool
	// keyCheckExisted records that checkKeyAtOpen found a keycheck.json, so the
	// constructor does not write a second one. Constructor-only; no locking.
	keyCheckExisted bool
	// encryptionKeyProven records that the configured engine decrypted real
	// ciphertext of this store: the snapshot, a WAL entry, or a version 2
	// rules.json. Written by the constructor before the store is shared and by
	// SetEncryption under gs.mu; read under gs.mu.RLock (rulesSealState).
	// rules.json is sealed only while it is true: sealing under a key that
	// nothing proved could lock out the right key.
	encryptionKeyProven bool
}

// StorageConfig holds configuration for GraphStorage
type StorageConfig struct {
	DataDir               string
	EnableBatching        bool
	EnableCompression     bool
	EnableEdgeCompression bool
	BatchSize             int
	FlushInterval         time.Duration
	UseDiskBackedEdges    bool // Enable disk-backed adjacency lists (Milestone 2)
	EdgeCacheSize         int  // LRU cache size for hot edge lists (default: 10000)
	BulkImportMode        bool // Disable WAL and use fast path for bulk loading

	// Ephemeral marks a store whose data the caller discards after Close: a
	// per-scan store in a temp directory that nothing reopens. It opens no WAL
	// (as BulkImportMode does), Close writes no snapshot, and Snapshot returns
	// ErrEphemeralStore. Close still releases every resource.
	//
	// Use it for a scratch store that nothing reopens. The default config
	// fsyncs each write: a consumer measured about 137µs per fsync on an ext4
	// SSD, which put one 80k-node load at about 18 minutes.
	//
	// Close writes no snapshot because on a large graph that snapshot was the
	// biggest allocation of the store's life: a consumer measured RSS rising
	// from 827 MiB to 1707 MiB inside Close, after its work had finished.
	//
	// The open refuses unless DataDir is absent or empty (a LOCK file is
	// permitted), so the flag cannot be pointed at a durable store whose data
	// it would then never write back. EnableBatching and EnableCompression
	// only select a WAL backend, so an Ephemeral store ignores them.
	//
	// Two writers still put files in DataDir during the session, and the
	// caller deletes them with the directory: RegisterUniquenessRule writes
	// rules.json, and UseDiskBackedEdges writes the edge store. Neither is a
	// copy of the graph that a reopen could use.
	Ephemeral bool

	// UseMmapSnapshot opts into the mmap-backed lazy-reopen path (graphdb ask
	// #1, Stage 1): the snapshot is written/read as snapshot.mmap and
	// nodes/edges materialize lazily on access instead of being allocated up
	// front. Falls back to the JSON path when ineligible (encryption enabled,
	// disk-backed edges, or no snapshot.mmap present). ON by default since
	// v1.2 (#447); set false to opt out.
	UseMmapSnapshot bool

	// FS is the filesystem driver every file operation in this package goes
	// through. Nil means vfs.Default(), which is what ships. Set it to inject
	// I/O errors, to simulate a power cut, or to serve a store from memory.
	// See ADR 0002 and the pkg/vfs doc comment.
	FS vfs.FileSystem

	// EncryptionEngine/KeyManager wire at-rest encryption at CONSTRUCTION
	// time, so the constructor's loadFromDisk can decrypt an encrypted
	// snapshot. SetEncryption after construction is too late for that
	// path — before M-14 an encrypted snapshot could never load at
	// restart (the server exited with "encryption is not enabled").
	EncryptionEngine encryption.EncryptDecrypter
	KeyManager       encryption.KeyProvider

	// RequiredUniquenessRules names the uniqueness rules this deployment
	// insists must be registered before graphdb accepts a node write
	// covered by the paired label. Empty by default: a general-purpose
	// deployment with no uniqueness rules pays nothing for the feature.
	// See ADR 0001 (docs/adr/0001-uniqueness-rules-registry.md).
	RequiredUniquenessRules []RequiredUniquenessRule

	// skipDataDirLock opens without the lock on <DataDir>/LOCK. Unexported on
	// purpose: only this package's crash-simulation tests set it, because they
	// leave one store open and open a second on its directory in the same
	// process, where a dead process would have released the lock. No caller
	// outside the package can turn off the check that stops two stores
	// discarding each other's writes.
	skipDataDirLock bool
}

// Statistics tracks database statistics
type Statistics struct {
	NodeCount    uint64
	EdgeCount    uint64
	LastSnapshot time.Time
	TotalQueries uint64
	AvgQueryTime float64
}

// TenantStats tracks per-tenant usage statistics for multi-tenancy
type TenantStats struct {
	NodeCount    uint64 // Number of nodes belonging to this tenant
	EdgeCount    uint64 // Number of edges belonging to this tenant
	StorageBytes uint64 // Estimated storage used by this tenant
	LastUpdated  int64  // Unix timestamp of last update
}
