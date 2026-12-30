package storage

import (
	"errors"
	"fmt"
	"math"
)

// ErrWALWriteFailed is returned by a write whose in-memory change applied
// but whose WAL append did not. The result the method returns is valid and
// every reader already sees the change; it becomes durable at the next
// Snapshot or Close, which the storage forces after any WAL failure. A
// retry would apply the change a second time. Same contract as
// Transaction.Commit. The cause is wrapped.
var ErrWALWriteFailed = errors.New("WAL write failed: change applied in memory, not yet durable")

// Common sentinel errors
var (
	ErrNodeNotFound              = errors.New("node not found")
	ErrEdgeNotFound              = errors.New("edge not found")
	ErrStorageClosed             = errors.New("storage is closed")
	ErrInvalidID                 = errors.New("invalid ID")
	ErrWALAppendFailed           = errors.New("WAL append failed")
	ErrMarshalFailed             = errors.New("marshal failed")
	ErrIndexFailed               = errors.New("index operation failed")
	ErrUniqueConstraintViolation = errors.New("unique constraint violation")
	// ErrInvalidEdgeWeight is returned by edge create/update when the weight is
	// non-finite (±Inf or NaN). The WAL JSON-encodes the edge and cannot marshal
	// non-finite floats, so such an edge would silently fail to persist and be
	// lost on crash — reject it at the boundary instead (#328).
	ErrInvalidEdgeWeight = errors.New("edge weight must be a finite number")

	// ErrRecordUnreadable means a record exists but could not be produced.
	// It is never a statement about existence: the ID IS in the snapshot
	// directory. Two causes reach it, and both wrap into it:
	//
	//   errRecordDamaged — the bytes did not decode. The snapshot CRC covers
	//   the header, the directories and the metadata blob, NOT record bodies,
	//   so bit rot or a partial write survives open and arrives here.
	//
	//   alloc.ErrNoMemory — a length-driven buffer was refused.
	//
	// errors.Is(err, ErrRecordUnreadable) catches the class.
	// errors.Is(err, alloc.ErrNoMemory) still separates refusal from damage.
	ErrRecordUnreadable = errors.New("record unreadable")

	// errRecordDamaged is the cause wrapped into ErrRecordUnreadable when the
	// record bytes themselves are wrong. Unexported: callers discriminate on
	// ErrRecordUnreadable, or on alloc.ErrNoMemory for the other cause.
	errRecordDamaged = errors.New("record did not decode")

	// ErrRequiredUniquenessRuleMissing is the sentinel behind
	// *RequiredRuleMissingError. errors.Is(err, ErrRequiredUniquenessRuleMissing)
	// detects the class without needing the struct fields (ADR 0001).
	ErrRequiredUniquenessRuleMissing = errors.New("required uniqueness rule is not registered")

	// ErrMultipleUniquenessRules is returned when more than one registered
	// uniqueness rule matches a write's labels.
	// CreateNodeWithUniquePropertyForTenant enforces exactly one (label,
	// propertyKey) pair per call, so two matching rules have no safe way to
	// pick one without silently ignoring the other — the failure class
	// ADR 0001's implementation notes name as a known limitation (R7).
	ErrMultipleUniquenessRules = errors.New("multiple uniqueness rules match this write's labels")

	// ErrUniquenessRulePropertyMissing is returned by
	// CreateNodeWithUniquenessRulesForTenant when a write's labels match a
	// registered uniqueness rule and the write's properties omit the rule's
	// PropertyKey. A caller-supplied request that is missing a required
	// field is a client error, not a server error, so stage 2's write
	// surfaces map errors.Is(err, ErrUniquenessRulePropertyMissing) to
	// HTTP 400 rather than falling into the generic 500 bucket.
	ErrUniquenessRulePropertyMissing = errors.New("uniqueness rule requires a property the write did not supply")

	// ErrWALBehindSnapshot is returned by NewGraphStorageWithConfig when the
	// active WAL backend's recovered LSN (GetCurrentLSN right after open,
	// before raiseWALLSNToSnapshotBoundary runs) is lower than the WAL
	// boundary LSN the loaded snapshot recorded, and the recovered LSN is
	// not zero.
	//
	// A store that closed cleanly never produces this: recovered equals the
	// boundary when a post-snapshot WAL truncate failed (the WAL still
	// holds only entries the snapshot already covers), and exceeds it once
	// a further write lands. Recovered strictly below the boundary means one
	// of three things, and this sentinel does not distinguish them: a binary
	// that does not know about the boundary wrote to this WAL directory and
	// reset the LSN counter on its own truncate (a downgrade); the WAL's
	// tail is damaged and read short; or StorageConfig.EnableCompression
	// changed and the NEW backend's file already held entries of its own
	// from an earlier period under that backend. Either way, replay would
	// silently skip entries the loaded snapshot does not actually cover, so
	// the open refuses rather than proceed.
	//
	// This sentinel does NOT cover the ordinary backend switch. Until
	// 2026-09-15 this comment claimed it did. It cannot: the two backends
	// use different files, so a first switch opens a file that does not
	// exist, its recovered LSN is 0, and the check below returns nil on a
	// zero. The previous backend's file then sits on disk holding writes no
	// snapshot covers, and the open drops them without a word. A probe
	// confirmed two acknowledged writes lost that way. ErrWALBackendSwitched
	// closes that hole.
	//
	// errors.Is(err, ErrWALBehindSnapshot) detects the refusal. The
	// returned error wraps this sentinel and names both LSNs.
	ErrWALBehindSnapshot = errors.New("WAL recovered LSN is below the snapshot boundary LSN")

	// ErrBulkImportUnreplayedWAL is returned when a BulkImportMode open finds
	// WAL entries past the snapshot boundary. Bulk mode opens no WAL and so
	// cannot replay them; proceeding would reuse their node and edge IDs and
	// publish a snapshot without them, losing acknowledged writes with no
	// error. Open the directory once without BulkImportMode and Close it, so
	// the entries reach a snapshot, then open it in bulk mode.
	//
	// errors.Is(err, ErrBulkImportUnreplayedWAL) detects the refusal. The
	// returned error wraps this sentinel and names the WAL file and both LSNs.
	ErrBulkImportUnreplayedWAL = errors.New("bulk import mode cannot open a directory whose WAL holds writes past the snapshot")

	// ErrEphemeralStore is returned when a StorageConfig.Ephemeral store is
	// asked to persist, and when an Ephemeral open finds a data directory that
	// is not empty.
	//
	// Snapshot refuses rather than writing because Close writes nothing after
	// it: a snapshot taken mid-session would sit on disk older than the store,
	// and a later ordinary open would load that stale state with no error.
	//
	// errors.Is(err, ErrEphemeralStore) detects either refusal.
	ErrEphemeralStore = errors.New("ephemeral store refused the operation")

	// ErrWALBackendSwitched is returned by NewGraphStorageWithConfig when the
	// WAL backend this open selected is not the one that last wrote to the
	// data directory, and the other backend's WAL file still holds bytes.
	//
	// The plain backend writes wal.log and the compressed backend writes
	// wal_compressed.log, both in <dataDir>/wal. Flipping
	// StorageConfig.EnableCompression therefore does not read the other
	// file, it reads a different one. Nothing merges them and nothing warns.
	//
	// A clean shutdown leaves the old file empty, because Truncate replaces
	// it, so an ordinary switch after a clean Close opens normally. Bytes in
	// the other file mean the opposite: a crash, or writes that no snapshot
	// covers. Opening would serve a graph missing those writes while the
	// bytes sit unread on disk, so the open refuses and names the file.
	//
	// The refusal is deliberately coarse. It fires on any non-empty foreign
	// file, including the rare one whose entries the snapshot already covers
	// (a Close whose truncate failed). A needless refusal costs the operator
	// one inspection. The opposite mistake costs acknowledged writes.
	//
	// errors.Is(err, ErrWALBackendSwitched) detects it. The returned error
	// names the file found, its size, and the backend this open selected.
	ErrWALBackendSwitched = errors.New("a different WAL backend last wrote to this data directory")
)

// recordDoesNotDecodePhrase is the exact wording CheckInvariants uses to
// report a record the snapshot directory lists but that failed to decode
// (see checkInvariantsMmap in invariants.go). damaged_record_test.go asserts
// on this phrase. Both sides read the same constant so a copy-edit to the
// message cannot silently break the test.
const recordDoesNotDecodePhrase = "does not decode"

// validateEdgeWeight rejects non-finite (±Inf/NaN) edge weights, which the WAL
// cannot JSON-marshal (#328). Returns ErrInvalidEdgeWeight wrapped with the
// offending value.
func validateEdgeWeight(weight float64) error {
	if math.IsInf(weight, 0) || math.IsNaN(weight) {
		return fmt.Errorf("%w: got %v", ErrInvalidEdgeWeight, weight)
	}
	return nil
}

// UniqueConstraintError is returned by CreateNodeWithUniquePropertyForTenant
// when a node with the same (label, propertyKey, propertyValue) already
// exists in the tenant. Use errors.Is(err, ErrUniqueConstraintViolation)
// to detect this class. TenantID is preserved on the struct for logs and
// audit records; it is intentionally omitted from Error() so the message
// can be safely forwarded to HTTP/GraphQL response bodies without leaking
// the operating tenant.
type UniqueConstraintError struct {
	Label             string
	PropertyKey       string
	ConflictingNodeID uint64
	TenantID          string
}

// Error implements the error interface.
//
// The message is response-body-safe: callers can forward Error() to an HTTP
// or GraphQL response without leaking the tenant identifier. Internal
// observers (logs, audit) that need the tenant should pull it from the
// TenantID struct field via errors.As.
func (e *UniqueConstraintError) Error() string {
	return fmt.Sprintf("unique constraint violation: label=%s property=%s already held by node %d",
		e.Label, e.PropertyKey, e.ConflictingNodeID)
}

// Unwrap allows errors.Is(err, ErrUniqueConstraintViolation).
func (e *UniqueConstraintError) Unwrap() error {
	return ErrUniqueConstraintViolation
}

// RequiredRuleMissingError is returned by
// CreateNodeWithUniquenessRulesForTenant when a deployment's required-rule
// list (StorageConfig.RequiredUniquenessRules, ADR 0001) names a rule for
// one of the write's labels and that rule is not registered.
//
// Fail-closed is a property of the DEPLOYMENT, not of the label: graphdb
// never refuses a write because of what the label is called, only because a
// rule the deployment itself declared required is absent
// (docs/adr/0001-uniqueness-rules-registry.md, "Where fail-closed lives").
type RequiredRuleMissingError struct {
	RuleName string
	Label    string
}

// Error implements the error interface. The wording is fixed and used
// verbatim by both write surfaces' HTTP/GraphQL error mapping in stage 2
// (R4) — do not change it without updating those call sites.
func (e *RequiredRuleMissingError) Error() string {
	return fmt.Sprintf("required uniqueness rule %q for label %q is not registered", e.RuleName, e.Label)
}

// Unwrap allows errors.Is(err, ErrRequiredUniquenessRuleMissing).
func (e *RequiredRuleMissingError) Unwrap() error {
	return ErrRequiredUniquenessRuleMissing
}

// Sentinels of the node upsert (UpsertNodeForTenant). Each one has a typed
// error below that carries the detail a caller needs, so a write surface can
// map errors.Is to a status code and errors.As to the body.
var (
	// ErrUpsertAmbiguous is returned when more than one node of the tenant
	// holds the upsert's key. Picking one would update a node the caller did
	// not mean, so the upsert refuses and writes nothing.
	ErrUpsertAmbiguous = errors.New("more than one node holds the upsert key")

	// ErrUpsertLabelsDiffer is returned when the upsert matches a node whose
	// labels do not include every label of the request. Storage has no label
	// mutation, so accepting the request would silently drop a label.
	ErrUpsertLabelsDiffer = errors.New("upsert labels are not a subset of the matched node's labels")

	// ErrUpsertKeyNotRegistered is returned when a registered uniqueness rule
	// covers the request's labels and the explicit upsert key is not that
	// rule's key. Upserting on a key nothing enforces would let the rule's own
	// key be duplicated.
	ErrUpsertKeyNotRegistered = errors.New("upsert key is not the registered uniqueness key for these labels")

	// ErrNoUniquenessRule is returned by UpsertNodeWithUniquenessRulesForTenant
	// when no registered rule covers the labels. An upsert needs a key, so
	// there is no fallback to a plain create.
	ErrNoUniquenessRule = errors.New("no uniqueness rule covers these labels")
)

// UpsertAmbiguousError is the typed form of ErrUpsertAmbiguous. NodeIDs lists
// every node that holds the key, in label-bucket order, so a caller can repair
// the duplicates. Two nodes can hold one key when a rule was registered after
// the duplicates were written, or when a write surface bypassed the registry.
type UpsertAmbiguousError struct {
	Label       string
	PropertyKey string
	NodeIDs     []uint64
}

// Error implements the error interface. The text omits the tenant and any
// rule name, so a write surface can forward it.
func (e *UpsertAmbiguousError) Error() string {
	return fmt.Sprintf("upsert is ambiguous: label=%s property=%s is held by %d nodes %v",
		e.Label, e.PropertyKey, len(e.NodeIDs), e.NodeIDs)
}

// Unwrap allows errors.Is(err, ErrUpsertAmbiguous).
func (e *UpsertAmbiguousError) Unwrap() error {
	return ErrUpsertAmbiguous
}

// UpsertLabelsDifferError is the typed form of ErrUpsertLabelsDiffer. NodeID is
// the matched node and Missing lists the request labels it lacks.
type UpsertLabelsDifferError struct {
	NodeID  uint64
	Missing []string
}

// Error implements the error interface.
func (e *UpsertLabelsDifferError) Error() string {
	return fmt.Sprintf("upsert labels differ: node %d lacks labels %v", e.NodeID, e.Missing)
}

// Unwrap allows errors.Is(err, ErrUpsertLabelsDiffer).
func (e *UpsertLabelsDifferError) Unwrap() error {
	return ErrUpsertLabelsDiffer
}

// UpsertKeyNotRegisteredError is the typed form of ErrUpsertKeyNotRegistered.
// It names the caller's own key only, never the rule that refused it, so the
// message cannot leak the registry (ADR 0001, R4).
type UpsertKeyNotRegisteredError struct {
	KeyLabel    string
	KeyProperty string
}

// Error implements the error interface.
func (e *UpsertKeyNotRegisteredError) Error() string {
	return fmt.Sprintf("upsert key %s.%s is not the registered uniqueness key for these labels", e.KeyLabel, e.KeyProperty)
}

// Unwrap allows errors.Is(err, ErrUpsertKeyNotRegistered).
func (e *UpsertKeyNotRegisteredError) Unwrap() error {
	return ErrUpsertKeyNotRegistered
}

// StorageError provides structured error information for storage operations.
type StorageError struct {
	Op      string // Operation that failed (e.g., "CreateNode", "DeleteEdge")
	Entity  string // Entity type (e.g., "node", "edge", "index")
	ID      uint64 // Entity ID (if applicable)
	Field   string // Field name (for property operations)
	Cause   error  // Underlying error
	Context string // Additional context
}

// Error implements the error interface.
func (e *StorageError) Error() string {
	if e.ID != 0 {
		if e.Field != "" {
			return fmt.Sprintf("%s %s %d (field %s): %v", e.Op, e.Entity, e.ID, e.Field, e.Cause)
		}
		return fmt.Sprintf("%s %s %d: %v", e.Op, e.Entity, e.ID, e.Cause)
	}
	if e.Field != "" {
		return fmt.Sprintf("%s %s (field %s): %v", e.Op, e.Entity, e.Field, e.Cause)
	}
	if e.Context != "" {
		return fmt.Sprintf("%s %s (%s): %v", e.Op, e.Entity, e.Context, e.Cause)
	}
	return fmt.Sprintf("%s %s: %v", e.Op, e.Entity, e.Cause)
}

// Unwrap returns the underlying cause for error chain support.
func (e *StorageError) Unwrap() error {
	return e.Cause
}

// Is reports whether the target error matches this error or its cause.
func (e *StorageError) Is(target error) bool {
	if target == nil {
		return false
	}
	return errors.Is(e.Cause, target)
}

// ErrorBuilder provides a fluent interface for building StorageErrors.
type ErrorBuilder struct {
	err StorageError
}

// NewError creates a new error builder with the given operation.
func NewError(op string) *ErrorBuilder {
	return &ErrorBuilder{err: StorageError{Op: op}}
}

// Node sets the entity to "node" with the given ID.
func (b *ErrorBuilder) Node(id uint64) *ErrorBuilder {
	b.err.Entity = "node"
	b.err.ID = id
	return b
}

// Edge sets the entity to "edge" with the given ID.
func (b *ErrorBuilder) Edge(id uint64) *ErrorBuilder {
	b.err.Entity = "edge"
	b.err.ID = id
	return b
}

// Index sets the entity to "index" with the given field name.
func (b *ErrorBuilder) Index(field string) *ErrorBuilder {
	b.err.Entity = "index"
	b.err.Field = field
	return b
}

// WAL sets the entity to "WAL".
func (b *ErrorBuilder) WAL() *ErrorBuilder {
	b.err.Entity = "WAL"
	return b
}

// Field sets the field name for property operations.
func (b *ErrorBuilder) Field(name string) *ErrorBuilder {
	b.err.Field = name
	return b
}

// Context sets additional context information.
func (b *ErrorBuilder) Context(ctx string) *ErrorBuilder {
	b.err.Context = ctx
	return b
}

// Cause sets the underlying error cause.
func (b *ErrorBuilder) Cause(err error) *ErrorBuilder {
	b.err.Cause = err
	return b
}

// Build returns the constructed StorageError.
func (b *ErrorBuilder) Build() *StorageError {
	return &b.err
}

// Err returns the error as an error interface.
func (b *ErrorBuilder) Err() error {
	return &b.err
}

// Convenience functions for common error patterns

// NodeNotFoundError creates a node not found error.
func NodeNotFoundError(nodeID uint64) error {
	return NewError("get").Node(nodeID).Cause(ErrNodeNotFound).Err()
}

// EdgeNotFoundError creates an edge not found error.
func EdgeNotFoundError(edgeID uint64) error {
	return NewError("get").Edge(edgeID).Cause(ErrEdgeNotFound).Err()
}

// WALError creates a WAL operation error.
func WALError(op string, cause error) error {
	return NewError(op).WAL().Cause(cause).Err()
}

// IndexError creates an index operation error.
func IndexError(op, field string, cause error) error {
	return NewError(op).Index(field).Cause(cause).Err()
}

// MarshalError creates a marshal error for the given entity.
func MarshalError(entity string, id uint64, cause error) error {
	return &StorageError{
		Op:     "marshal",
		Entity: entity,
		ID:     id,
		Cause:  cause,
	}
}

// IsNotFound returns true if the error is a not found error.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNodeNotFound) || errors.Is(err, ErrEdgeNotFound)
}

// IsClosed returns true if the error indicates the storage is closed.
func IsClosed(err error) bool {
	return errors.Is(err, ErrStorageClosed)
}

// ErrDataDirLocked is the class of DataDirLockedError: another open store, in
// this process or another, holds the data directory.
var ErrDataDirLocked = errors.New("data directory is locked by another open store")

// ErrEncryptionKeyMismatch means the configured encryption key does not open
// the key-check file of the data directory. The refusal is loud on purpose: a
// wrong key must not look like an empty or a corrupt store.
var ErrEncryptionKeyMismatch = errors.New("the encryption key does not match this data directory")

// ErrKeyCheckDamaged means keycheck.json exists but cannot be parsed. It is a
// different fault from a wrong key, so the two have separate sentinels.
var ErrKeyCheckDamaged = errors.New("keycheck.json is damaged")

// ErrEncryptionRequired means the data directory holds a key-check file but no
// encryption engine is configured.
var ErrEncryptionRequired = errors.New("the data directory is encrypted but no encryption engine is configured")

// DataDirLockedError is returned by NewGraphStorageWithConfig when another open
// store holds the lock on the data directory. Two stores on one directory each
// append to the WAL and each write the snapshot on Close, so the second Close
// silently discards what the first wrote; refusing the open is the only safe
// answer. Use errors.Is(err, ErrDataDirLocked) to detect this class.
type DataDirLockedError struct {
	Dir string
}

func (e *DataDirLockedError) Error() string {
	return fmt.Sprintf("data directory %s is locked by another open store: close the other process, or open a different directory", e.Dir)
}

// Unwrap allows errors.Is(err, ErrDataDirLocked).
func (e *DataDirLockedError) Unwrap() error {
	return ErrDataDirLocked
}

// ErrUniquenessRuleKeyTaken is returned by RegisterUniquenessRule when another
// registered rule, under a different name, already covers the same label and
// property. A second rule on a key adds no protection, and it makes every
// create on that label fail with ErrMultipleUniquenessRules, so the operator
// learns of the mistake at registration rather than on the first write.
var ErrUniquenessRuleKeyTaken = errors.New("another uniqueness rule already covers this label and property")

// ErrInvalidUniquenessRule is returned by RegisterUniquenessRule when a field
// of the rule fails validation. The REST handler answers 400 only for this and
// the other sentinels here; any unwrapped error is a 500.
var ErrInvalidUniquenessRule = errors.New("invalid uniqueness rule")

// ErrUniquenessRuleLimit is returned by RegisterUniquenessRule when a new
// rule name would take the registry past its cap. An upsert of a registered
// name is never refused by the cap.
var ErrUniquenessRuleLimit = errors.New("uniqueness rule limit reached")

// Sentinels of the tenant document (tenants.json). The document holds the
// masking policies of a server, so each one refuses rather than guesses.
var (
	// ErrTenantDocumentDamaged means tenants.json is there but cannot be
	// trusted: it does not parse, its hash does not fit, it does not decrypt,
	// or its version or a field is unknown to this build.
	ErrTenantDocumentDamaged = errors.New("tenants.json is damaged or from an unknown version")

	// ErrTenantDocumentTooLarge means the content or the file is above its
	// limit.
	ErrTenantDocumentTooLarge = errors.New("the tenant document is too large")

	// ErrTenantDocumentLost means tenants.marker is there and tenants.json is
	// not. Without the refusal a lost file would look like a new store, and
	// each masking policy would go away with no message.
	ErrTenantDocumentLost = errors.New("tenants.json is lost")

	// ErrTenantDocumentUnknownResult means a write failed at the rename or
	// after it, so the new content can appear after a restart.
	ErrTenantDocumentUnknownResult = errors.New("the result of the tenant document write is not known")
)
