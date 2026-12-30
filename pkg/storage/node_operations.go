package storage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/dd0wney/graphdb/pkg/tenantid"
	"github.com/dd0wney/graphdb/pkg/wal"
)

// CreateNode creates a new node in the default tenant.
// For multi-tenant operations, use CreateNodeWithTenant instead.
func (gs *GraphStorage) CreateNode(labels []string, properties map[string]Value) (*Node, error) {
	return gs.CreateNodeWithTenant(DefaultTenantID, labels, properties)
}

// CreateNodeWithTenant creates a new node for a specific tenant.
//
// Lock discipline (R2.1, S11 spike §7.4): the gs.mu.Lock is released
// before notifyNodeCreated runs so observer code never executes under
// any storage lock. createNodeUnderLock holds gs.mu with a deferred unlock,
// so the notify call lands after the lock release and a panic still
// releases it.
func (gs *GraphStorage) CreateNodeWithTenant(tenantID string, labels []string, properties map[string]Value) (*Node, error) {
	node, walPending, vectorPlans, err := gs.createNodeUnderLock(tenantID, labels, properties)
	// Run the HNSW insert(s) OUTSIDE gs.mu (Track P item 3 / H2) — the O(log N)
	// traversal + O(M^2) pruning no longer serialize behind the global write
	// lock. Ordered before the WAL wait and the observer dispatch so a node's
	// declared vector is searchable before any observer (e.g. auto-embed) acts.
	gs.applyNodeVectorInserts(vectorPlans)
	// Wait for WAL durability OUTSIDE gs.mu so concurrent writers can fill the
	// same batch (group commit, Track P item 1). nil handle = synchronous path
	// (already durable). A wait error wraps ErrWALWriteFailed; the node is
	// already applied and notified, so it is still returned alongside the
	// error rather than rolled back.
	if waitErr := gs.waitWALPending(wal.OpCreateNode, walPending); err == nil {
		err = waitErr
	}
	if node != nil {
		gs.notifyNodeCreated(context.Background(), node)
	}
	return node, err
}

// createNodeUnderLock is createNodeLocked inside gs.mu. The deferred unlock
// matters: the Cypher executor and net/http recover panics, so a panic here
// that left gs.mu held would hang every later write, Close included.
func (gs *GraphStorage) createNodeUnderLock(tenantID string, labels []string, properties map[string]Value) (*Node, *wal.Pending, []vectorInsertPlan, error) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("CreateNodeWithTenant")
	return gs.createNodeLocked(tenantID, labels, properties)
}

// NodeSpec describes one node for bulk creation.
type NodeSpec struct {
	Labels     []string
	Properties map[string]Value
}

// CreateNodesWithTenant creates many nodes under one acquisition of gs.mu,
// mirroring CreateNodeWithTenant's per-node logic (createNodeLocked) but
// amortizing the global write lock across the whole batch. Post-lock steps
// (vector inserts, WAL durability wait, observer notify) run once after unlock,
// exactly as the single-node path does. Returns the new IDs in input order.
//
// On error mid-batch the lock is released and the IDs created so far are
// returned alongside the error — the nodes already published before the failure
// stay durable (their WAL entries were enqueued under the lock), matching the
// single-create contract where a successful createNodeLocked is not rolled back.
func (gs *GraphStorage) CreateNodesWithTenant(tenantID string, specs []NodeSpec) ([]uint64, error) {
	b, err := gs.createNodesUnderLock(tenantID, specs)
	if err != nil {
		// The creation error, not a WAL wait error, is this call's result —
		// mirrors the pre-existing mid-batch contract below.
		_ = gs.flushNodeBatchEffects(b.plans, b.pendings, b.created)
		return b.ids, err
	}

	err = gs.flushNodeBatchEffects(b.plans, b.pendings, b.created)
	return b.ids, err
}

// nodeBatch is what the locked half of CreateNodesWithTenant hands to the
// off-lock half.
type nodeBatch struct {
	ids      []uint64
	created  []*Node
	pendings []*wal.Pending
	plans    []vectorInsertPlan
}

// createNodesUnderLock creates every spec under one hold of gs.mu. On error it
// returns the nodes created so far alongside the error. The deferred unlock
// matters: see createNodeUnderLock.
func (gs *GraphStorage) createNodesUnderLock(tenantID string, specs []NodeSpec) (nodeBatch, error) {
	b := nodeBatch{ids: make([]uint64, 0, len(specs))}

	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("CreateNodesWithTenant")
	// The batch returns only IDs, so a clone is owed only to an observer. Read
	// under gs.mu, which AddObserver also takes, so the answer holds for the
	// whole batch. An observer registered after the unlock misses this batch;
	// observers are registered at startup (see AddObserver).
	notify := len(gs.observers) > 0
	if notify {
		b.created = make([]*Node, 0, len(specs))
	}
	for _, s := range specs {
		node, wp, vps, err := gs.createLiveNodeLocked(tenantID, s.Labels, s.Properties)
		if err != nil {
			return b, err
		}
		b.ids = append(b.ids, node.ID)
		if notify {
			// Cloned here, under the lock: after the unlock a concurrent
			// update could change the live node during the copy.
			b.created = append(b.created, node.Clone())
		}
		if wp != nil {
			b.pendings = append(b.pendings, wp)
		}
		b.plans = append(b.plans, vps...)
	}
	return b, nil
}

// flushNodeBatchEffects runs the post-lock side effects of a node batch once,
// in the same order as the single-node path (CreateNodeWithTenant): vector
// inserts first (so a node's vector is searchable before observers act), then
// WAL durability waits, then observer notifications. Caller must NOT hold
// gs.mu. Every pending is waited on regardless of an earlier failure, and the
// first wait error (wrapping ErrWALWriteFailed) is returned — every created
// node is already applied and notified either way.
func (gs *GraphStorage) flushNodeBatchEffects(plans []vectorInsertPlan, pendings []*wal.Pending, created []*Node) error {
	gs.applyNodeVectorInserts(plans)
	var firstErr error
	for _, wp := range pendings {
		if err := gs.waitWALPending(wal.OpCreateNode, wp); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, node := range created {
		gs.notifyNodeCreated(context.Background(), node)
	}
	return firstErr
}

// CreateNodeWithUniquePropertyForTenant creates a node only if no other
// node in the same tenant already has the same value for
// (uniqueLabel, uniquePropertyKey). The check + create runs under a
// single gs.mu.Lock acquisition, so two concurrent calls cannot both
// observe "no conflict" and both create. On conflict, returns a
// *UniqueConstraintError (errors.Is matches ErrUniqueConstraintViolation).
//
// uniqueLabel must be present in labels and the new properties must
// contain uniquePropertyKey. The constraint is enforced for the named
// label only, mirroring the per-label scope in pkg/constraints —
// nodes with other labels can hold the same property value.
//
// Introduced for B-lite (docs/COORD_DEPLOY_SPIKE_2026-05-10.md §5.2 /
// §10 PR 1) so the GraphQL :Claim resolver can enforce one active claim
// per for_task. Generic enough to reuse if other coord types need
// uniqueness; a fully general HTTP/GraphQL constraint API (B-full) is
// still deferred per the spike.
func (gs *GraphStorage) CreateNodeWithUniquePropertyForTenant(
	tenantID string,
	labels []string,
	properties map[string]Value,
	uniqueLabel string,
	uniquePropertyKey string,
) (*Node, error) {
	if uniqueLabel == "" || uniquePropertyKey == "" {
		return nil, fmt.Errorf("uniqueLabel and uniquePropertyKey are required")
	}

	// Caller-side sanity: the new node must carry the labelled property
	// so the uniqueness rule is meaningful.
	if !containsString(labels, uniqueLabel) {
		return nil, fmt.Errorf("uniqueLabel %q must be present in labels", uniqueLabel)
	}
	newVal, ok := properties[uniquePropertyKey]
	if !ok {
		return nil, fmt.Errorf("property %q is required for uniqueness check", uniquePropertyKey)
	}

	node, walPending, vectorPlans, err := gs.createNodeUniqueUnderLock(tenantID, labels, properties, uniqueLabel, uniquePropertyKey, newVal)
	// HNSW insert(s) off-lock (Track P item 3 / H2); see CreateNodeWithTenant.
	gs.applyNodeVectorInserts(vectorPlans)
	// Wait for WAL durability after lock release (group commit, Track P item 1).
	// A wait error wraps ErrWALWriteFailed; see CreateNodeWithTenant.
	if waitErr := gs.waitWALPending(wal.OpCreateNode, walPending); err == nil {
		err = waitErr
	}
	// R2.1: dispatch after lock release. See CreateNodeWithTenant.
	if node != nil {
		gs.notifyNodeCreated(context.Background(), node)
	}
	return node, err
}

// createNodeUniqueUnderLock is the part of CreateNodeWithUniquePropertyForTenant
// that runs under gs.mu: the closed check, the uniqueness scan and the create.
// The deferred unlock matters: see createNodeUnderLock.
func (gs *GraphStorage) createNodeUniqueUnderLock(
	tenantID string,
	labels []string,
	properties map[string]Value,
	uniqueLabel string,
	uniquePropertyKey string,
	newVal Value,
) (*Node, *wal.Pending, []vectorInsertPlan, error) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("CreateNodeWithUniquePropertyForTenant")

	if err := gs.checkClosed(); err != nil {
		return nil, nil, nil, err
	}

	tid := effectiveTenantID(tenantID)
	for _, existingID := range gs.membershipNodeIDsByLabelLocked(tid, uniqueLabel) {
		existing, err := gs.resolveNodeRefLocked(existingID)
		if err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				// Legitimately absent (e.g. a tombstone the membership run
				// has not dropped yet) — not a conflict.
				continue
			}
			// An unreadable record must not be read as "no conflict": the
			// store cannot tell whether existingID holds newVal, so it must
			// not answer "no conflict" for it. Abort the whole create and
			// wrap ErrRecordUnreadable so the caller can tell this apart
			// from both success and a real *UniqueConstraintError.
			return nil, nil, nil, fmt.Errorf("uniqueness scan for %s.%s: node %d: %w", uniqueLabel, uniquePropertyKey, existingID, err)
		}
		if existingVal, has := existing.Properties[uniquePropertyKey]; has && valuesEqual(existingVal, newVal) {
			return nil, nil, nil, &UniqueConstraintError{
				Label:             uniqueLabel,
				PropertyKey:       uniquePropertyKey,
				ConflictingNodeID: existingID,
				TenantID:          tid.String(),
			}
		}
	}

	return gs.createNodeLocked(tenantID, labels, properties)
}

// createNodeLocked is the body of CreateNodeWithTenant minus the lock.
// Caller must hold gs.mu.Lock().
//
// Returns a *wal.Pending durability handle alongside the created node. For the
// batched WAL the node's WAL entry is enqueued (in-memory mutation order is
// preserved because the enqueue happens under gs.mu) but NOT yet durable; the
// caller must release gs.mu and then call the handle's Wait() before treating
// the create as durable (Track P item 1). For the synchronous WAL path the
// handle is nil and the write is already durable on return. The handle is nil
// on any error path.
func (gs *GraphStorage) createNodeLocked(tenantID string, labels []string, properties map[string]Value) (*Node, *wal.Pending, []vectorInsertPlan, error) {
	node, walPending, vectorPlans, err := gs.createLiveNodeLocked(tenantID, labels, properties)
	if err != nil {
		return nil, nil, nil, err
	}
	return node.Clone(), walPending, vectorPlans, nil
}

// createLiveNodeLocked is createNodeLocked without the clone: it returns the
// live shard pointer, which the caller may read only while it holds gs.mu. A
// bulk create that returns only IDs uses it so it clones a node only for an
// observer.
func (gs *GraphStorage) createLiveNodeLocked(tenantID string, labels []string, properties map[string]Value) (*Node, *wal.Pending, []vectorInsertPlan, error) {
	start := time.Now()

	// Check if storage is closed
	if err := gs.checkClosed(); err != nil {
		gs.recordOperation("create_node", "error", start)
		return nil, nil, nil, err
	}

	// Check for ID space exhaustion
	if gs.nextNodeID == ^uint64(0) { // MaxUint64
		gs.recordOperation("create_node", "error", start)
		return nil, nil, nil, fmt.Errorf("node ID space exhausted")
	}

	nodeID := gs.nextNodeID
	gs.nextNodeID++

	now := time.Now().Unix()
	node := &Node{
		ID: nodeID,
		// Node.TenantID is still string — A3 will migrate it. For now,
		// .String() preserves the existing wire format.
		TenantID:   effectiveTenantID(tenantID).String(),
		Labels:     labels,
		Properties: properties,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	// Publish the node into all in-memory structures + indexes (the shared
	// persist helper — same logic Transaction.Commit uses). Returns the vector
	// plans for the caller to apply off-lock.
	vectorPlans, err := gs.persistNodeLocked(node)
	if err != nil {
		gs.recordOperation("create_node", "error", start)
		return nil, nil, nil, err
	}

	// Enqueue to WAL for durability. For the batched WAL this does NOT block on
	// the fsync — the caller waits on the returned handle AFTER releasing gs.mu
	// so concurrent writers can fill the same batch (Track P item 1). Enqueue
	// happens here, under gs.mu, so WAL order matches in-memory mutation order.
	walPending := gs.enqueueWAL(wal.OpCreateNode, node)

	gs.recordOperation("create_node", "success", start)
	return node, walPending, vectorPlans, nil
}

// persistNodeLocked publishes a fully-built node (ID, TenantID, Labels,
// Properties, timestamps already set) into every in-memory structure — shard
// map, global label index, per-tenant index, adjacency maps, stats, property
// indexes — and returns the vector-insert plans for the caller to apply
// off-lock. It does NOT write the WAL: the caller chooses durability (a
// single-op enqueueWAL on the direct create path; one atomic batch for
// Transaction.Commit). Caller must hold gs.mu.Lock.
//
// Vector planning runs FIRST (decode + dimension-validate) so a bad vector
// aborts before any structure is mutated — the node is never published in a
// half-indexed state (Track P item 3). This is the single source of truth for
// "persist a node," shared by createNodeLocked and Transaction.Commit, so the
// two cannot drift (the drift is what left the pre-2026-06-03 Commit bypassing
// the tenant/vector/property indexes entirely).
func (gs *GraphStorage) persistNodeLocked(node *Node) ([]vectorInsertPlan, error) {
	// Refuse before any index or shard sees the node: the mmap snapshot
	// cannot record it, and a wrapped length loses it at the next reopen.
	if err := checkNodeWrite(node.TenantID, node.Labels, node.Properties); err != nil {
		return nil, err
	}
	vectorPlans, err := gs.planNodeVectorInserts(node)
	if err != nil {
		return nil, err
	}

	// Per-shard write lock (A4) excludes shard.RLock readers during the
	// nodeShards mutation; released as soon as the node is in the shard map.
	gs.lockShard(node.ID)
	gs.storeNodeInShard(node)
	gs.unlockShard(node.ID)

	// Global label index (tenant-blind, backward compatibility).
	for _, label := range node.Labels {
		addToLabelIndex(gs.nodesByLabel, label, node.ID)
	}

	// Per-tenant indexes (label + enumeration set + stats).
	gs.addNodeToTenantIndex(node)

	// Initialize edge lists.
	gs.outgoingEdges[node.ID] = make([]uint64, 0)
	gs.incomingEdges[node.ID] = make([]uint64, 0)

	atomic.AddUint64(&gs.stats.NodeCount, 1)

	if err := gs.insertNodeIntoPropertyIndexes(node.ID, node.Properties); err != nil {
		return nil, err
	}

	return vectorPlans, nil
}

func valuesEqual(a, b Value) bool {
	if a.Type != b.Type {
		return false
	}
	if len(a.Data) != len(b.Data) {
		return false
	}
	for i := range a.Data {
		if a.Data[i] != b.Data[i] {
			return false
		}
	}
	return true
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// GetNode retrieves a node by ID.
//
// Tenant-blind. New callers should prefer GetNodeForTenant. Legacy
// callers retain this entry point until the audit-driven migration
// completes — see docs/AUDIT_fixes_plan_2026-05-06.md task A3.
func (gs *GraphStorage) GetNode(nodeID uint64) (*Node, error) {
	start := time.Now()
	defer gs.startQueryTiming()()

	// Closed-check uses atomic load (A4); no global lock required.
	if err := gs.checkClosed(); err != nil {
		gs.recordOperation("get_node", "error", start)
		return nil, err
	}

	// Per-shard read lock (A4). Concurrent readers on different shards
	// proceed in parallel; readers on the same shard contend only with
	// writers actively mutating that shard's nodeShards entry.
	gs.rlockShard(nodeID)
	defer gs.runlockShard(nodeID)

	node, owned, err := gs.resolveNodeRefOwnedLocked(nodeID)
	if err != nil {
		gs.recordOperation("get_node", "error", start)
		return nil, err
	}
	if !owned {
		node = node.Clone()
	}

	gs.recordOperation("get_node", "success", start)
	return node, nil
}

// GetNodeForTenant retrieves a node by ID, scoped to the given tenant.
//
// Returns ErrNodeNotFound if the node does not exist OR belongs to a
// different tenant. The same error in both cases is intentional — a
// distinct ErrCrossTenant would let an attacker enumerate "this ID
// exists in *some* tenant" via response-shape inference.
//
// Empty tenantID defaults to tenantid.Default ("default"). This matches
// CreateNode's default-tenant fallback so single-tenant deployments and
// tests that don't supply a tenant continue to work transparently.
//
// Closes Security CRIT #1 from docs/AUDIT_security_2026-05-06.md.
func (gs *GraphStorage) GetNodeForTenant(nodeID uint64, tenantID string) (*Node, error) {
	// Per-shard read lock (A4) — see GetNode for the rationale.
	gs.rlockShard(nodeID)
	defer gs.runlockShard(nodeID)
	node, owned, err := gs.resolveNodeRefOwnedLocked(nodeID)
	if err != nil {
		// An unreadable record must not tell a cross-tenant caller that the ID
		// exists. The record's tenant is inside the record we could not read,
		// so consult the membership run instead. Not knowable means not found.
		if errors.Is(err, ErrRecordUnreadable) &&
			!gs.tenantOwnsUnreadableNode(nodeID, effectiveTenantID(tenantID)) {
			return nil, ErrNodeNotFound
		}
		return nil, err
	}
	if node.TenantID != effectiveTenantID(tenantID).String() {
		// Cross-tenant: same error as missing to avoid existence-leak side channel.
		return nil, ErrNodeNotFound
	}
	if !owned {
		node = node.Clone()
	}
	return node, nil
}

// tenantOwnsUnreadableNode reports whether a node ID whose record would not
// decode belongs to the given tenant, so that a cross-tenant caller cannot
// learn the ID exists from the error class alone.
//
// The ordering is what makes this cheap. The caller consults it ONLY after a
// decode has already failed, which is rare, so the happy path pays nothing.
// The search itself is O(log n) over the mapped bytes with no allocation —
// membershipRun would copy every ID the tenant owns.
//
// Returns false when there is no mmap base and when the snapshot carries no
// membership section. The caller turns false into ErrNodeNotFound, so those
// cases leak nothing.
//
// A DAMAGED run is NOT one of those cases, and this guard is not a defence
// against a corrupt file. The run bytes lie outside computeCRC, so a damaged
// run can produce either answer: membershipContains refuses a read that would
// leave the mapping, but a wrong value that is still in range compares like
// any other and can return true. What this guard defends is a cross-tenant
// probe against an INTACT file.
func (gs *GraphStorage) tenantOwnsUnreadableNode(nodeID uint64, tid tenantid.TenantID) bool {
	if gs.mmapSnap == nil {
		return false
	}
	return gs.mmapSnap.membershipContains(membKindNodeTenant, string(tid), "", nodeID)
}

// WithNodeRefForTenant invokes fn with the live node pointer for the
// given (id, tenantID), holding the per-shard read lock for the
// duration of fn. Returns ErrNodeNotFound if the node does not exist
// or belongs to a different tenant (same unified-error rationale as
// GetNodeForTenant).
//
// Caller contract: fn MUST NOT escape the *Node pointer past its own
// return — the shard lock is released as soon as fn finishes, and a
// concurrent writer may mutate the node's fields immediately after.
// To retain a snapshot beyond fn, call node.Clone() before returning.
//
// Designed for hot-path filter loops (vector search post-filter, etc.)
// where most candidates are rejected before any escape is needed; the
// per-iteration clone of GetNodeForTenant is wasted work for rejected
// candidates. Audit task A4 clone-elision (2026-05-10) — closes
// Performance HIGH-1 from docs/AUDIT_performance_2026-05-06.md.
func (gs *GraphStorage) WithNodeRefForTenant(nodeID uint64, tenantID string, fn func(*Node) error) error {
	gs.rlockShard(nodeID)
	defer gs.runlockShard(nodeID)
	node, err := gs.getNodeRefForTenant(nodeID, tenantID)
	if err != nil {
		return err
	}
	return fn(node)
}

// getNodeRefForTenant returns the live node pointer (NO clone) after
// validating tenant ownership. Caller MUST hold the per-shard read
// lock for nodeID (gs.rlockShard/runlockShard) for the duration that
// the returned pointer is used. Audit task A4 (2026-05-10) migrated
// the locking contract from gs.mu.RLock to per-shard.
//
// Internal use only — package-private. Hot-path callers (post-filter
// loops in vector search etc.) avoid the per-iteration clone cost via
// this helper. Public callers must use GetNodeForTenant which clones
// for safety.
//
// Returns ErrNodeNotFound on missing or cross-tenant. See
// GetNodeForTenant for the rationale on the unified error response.
//
// Note: GetNodeForTenant no longer delegates here — it calls resolveNodeRefOwnedLocked
// directly to obtain the `owned` flag and skip the redundant Clone on mmap-base nodes
// (Stage 2c). This helper remains for internal inspection callers (e.g. WithNodeRefForTenant).
func (gs *GraphStorage) getNodeRefForTenant(nodeID uint64, tenantID string) (*Node, error) {
	node, err := gs.resolveNodeRefLocked(nodeID)
	if err != nil {
		// See GetNodeForTenant: an unreadable record must not leak its
		// existence to a caller from another tenant.
		if errors.Is(err, ErrRecordUnreadable) &&
			!gs.tenantOwnsUnreadableNode(nodeID, effectiveTenantID(tenantID)) {
			return nil, ErrNodeNotFound
		}
		return nil, err
	}
	expectedTenant := effectiveTenantID(tenantID).String()
	if node.TenantID != expectedTenant {
		// Cross-tenant access: same error as missing to avoid an
		// existence-leak side channel.
		return nil, ErrNodeNotFound
	}
	return node, nil
}

// UpdateNodeForTenant updates a node's properties, scoped to the given
// tenant. Returns ErrNodeNotFound on missing or cross-tenant (same
// rationale as GetNodeForTenant).
func (gs *GraphStorage) UpdateNodeForTenant(nodeID uint64, properties map[string]Value, tenantID string) error {
	return gs.PatchNodeForTenant(nodeID, properties, nil, tenantID)
}

// UpdateNode updates a node's properties.
//
// Tenant-blind. New callers should prefer UpdateNodeForTenant.
func (gs *GraphStorage) UpdateNode(nodeID uint64, properties map[string]Value) error {
	return gs.patchNode(nodeID, properties, nil)
}

// RemoveNodeProperties removes specified properties from a node.
// Unlike UpdateNode (which merges), this deletes keys from the
// properties map. Tenant-blind — new callers in tenant-scoped code
// paths should prefer RemoveNodePropertiesForTenant.
func (gs *GraphStorage) RemoveNodeProperties(nodeID uint64, keys []string) error {
	return gs.patchNode(nodeID, nil, keys)
}

// PatchNodeForTenant sets the keys in set and removes the keys in remove, as
// one write with one WAL record, so a crash cannot leave half of it applied.
// This is the storage half of JSON Merge Patch on PUT /nodes/{id}. A key in
// both is set and then removed, the order replay applies. Returns
// ErrNodeNotFound on missing or cross-tenant.
func (gs *GraphStorage) PatchNodeForTenant(nodeID uint64, set map[string]Value, remove []string, tenantID string) error {
	// Check ownership under the shard read lock, release it, then take the
	// write locks in patchNode. The window between is benign: tenant IDs are
	// immutable after creation and node IDs don't recycle, so the only race is
	// "node deleted by another goroutine first", which patchNode reports as
	// ErrNodeNotFound.
	if err := gs.checkNodeTenant(nodeID, tenantID); err != nil {
		return err
	}
	return gs.patchNode(nodeID, set, remove)
}

// patchNode is the one node property write path: UpdateNode, RemoveNodeProperties
// and PatchNodeForTenant all come here, so the locks, the indexes, the vector
// work and the WAL record cannot drift apart between them.
//
// Lock discipline (R2.1, S11 spike §7.4): notifyNodeUpdated dispatches
// after gs.mu.Lock is released. The oldNode / newNode clones are taken
// inside the lock window (when the live shard pointer is safe) and are
// only allocated when observers are registered — observerless callers pay
// zero clone cost.
func (gs *GraphStorage) patchNode(nodeID uint64, set map[string]Value, remove []string) error {
	// The registry is read here, before gs.mu is taken, and never while gs.mu
	// is held: rulesMu and gs.mu are not ordered anywhere else, so nesting
	// them would invite a deadlock. A rule registered after this read is not
	// seen, the same window the create and the upsert have.
	var rules []UniquenessRule
	if len(set) > 0 {
		rules = gs.UniquenessRules()
	}
	p, err := gs.applyNodePatch(nodeID, set, remove, rules)
	if err != nil {
		return err
	}
	return gs.finishNodePatch(nodeID, p)
}

// finishNodePatch is the off-lock half of a node property write: the HNSW work,
// the WAL wait and the observer dispatch. patchNode and the node upsert share
// it so a patch and an upsert-merge leave the vector index, the WAL and the
// observers in the same state.
//
// HNSW work runs off-lock (Track P item 3 / H2), before the WAL wait and
// observer dispatch so the index matches the node before observers act.
// RemoveVectorForTenant is idempotent; its errors are logged fail-soft
// (the property is already removed, and the index is rebuilt from the
// node set on restart).
func (gs *GraphStorage) finishNodePatch(nodeID uint64, p nodePatch) error {
	for _, prop := range p.vectorRemovals {
		if err := gs.vectorIndex.RemoveVectorForTenant(p.tid, prop, nodeID); err != nil {
			log.Printf("node_operations: vector index removal failed for prop %q node %d tenant %s: %v", prop, nodeID, p.tid, err)
		}
	}
	gs.applyNodeVectorInserts(p.vectorPlans)
	// A wait error wraps ErrWALWriteFailed; the update stays applied and
	// observers are still notified.
	err := gs.waitWALPending(wal.OpUpdateNode, p.walPending)
	if p.newNode != nil {
		gs.notifyNodeUpdated(context.Background(), p.newNode, p.oldNode)
	}
	return err
}

// nodePatch is what the locked half of patchNode hands to the off-lock half.
type nodePatch struct {
	tid              tenantid.TenantID
	vectorPlans      []vectorInsertPlan
	vectorRemovals   []string
	walPending       *wal.Pending
	oldNode, newNode *Node
}

// applyNodePatch is the part of patchNode that runs under gs.mu. The deferred
// unlock matters: the Cypher executor and net/http recover panics, so a panic
// here that left gs.mu held would hang every later write, Close included.
//
// rules is the registry snapshot patchNode took before the lock. A set value
// that another node holds under one of them refuses the whole patch with
// *UniqueConstraintError, before anything is written.
func (gs *GraphStorage) applyNodePatch(nodeID uint64, set map[string]Value, remove []string, rules []UniquenessRule) (nodePatch, error) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("patchNode")

	if err := gs.checkPatchAgainstRulesLocked(nodeID, set, remove, rules); err != nil {
		return nodePatch{}, err
	}

	// mmap mode: promote a base-resident node into the shard overlay (copy-on-write)
	// before the in-place mutation below. No-op (plain lookup) when mmap is off.
	node, err := gs.materializeNode(nodeID)
	if err != nil {
		return nodePatch{}, err
	}
	return gs.applyNodePatchLocked(node, set, remove)
}

// checkPatchAgainstRulesLocked is the registry check for a write to the stored
// node nodeID, shared by applyNodePatch and the Batch update. The lookup is
// read-only: the mmap copy-on-write promotion the caller does next must not
// happen for a write that is refused. A lookup error passes, so the caller's
// own lookup reports it as it always has. Caller holds gs.mu.
func (gs *GraphStorage) checkPatchAgainstRulesLocked(nodeID uint64, set map[string]Value, remove []string, rules []UniquenessRule) error {
	if len(rules) == 0 || len(set) == 0 {
		return nil
	}
	if existing, err := gs.resolveNodeRefLocked(nodeID); err == nil {
		return gs.checkSetAgainstRulesLocked(effectiveTenantID(existing.TenantID), existing, set, remove, rules)
	}
	return nil
}

// applyNodePatchLocked is the body of applyNodePatch minus the lock and the
// node lookup, the same split createNodeLocked has. The node upsert calls it
// from its own lock section, so a merge and a patch share one write path.
// Caller holds gs.mu.Lock and passes the shard-resident node (the result of
// materializeNode), because the mutation is in place.
func (gs *GraphStorage) applyNodePatchLocked(node *Node, set map[string]Value, remove []string) (nodePatch, error) {
	nodeID := node.ID

	// R2.1: snapshot pre-update state for observer dispatch. Only allocate
	// when observers are registered.
	var p nodePatch
	if len(gs.observers) > 0 {
		p.oldNode = node.Clone()
	}

	if err := checkNodePatch(node, set, remove); err != nil {
		return nodePatch{}, err
	}

	// Plan vector-index inserts before anything changes, on a preview of the
	// patched properties, so a bad vector refuses the whole patch and leaves
	// the node, its indexes and the HNSW index as they were. The expensive
	// HNSW remove+add runs after the lock is released (Track P item 3 / H2);
	// the plan holds decoded copies of the vectors, which is what makes that
	// off-lock insert race-free. A pure removal sets nothing, so it re-inserts
	// nothing, and with no vector index at all there is nothing to plan, so
	// the hot path skips the preview copy.
	if len(set) > 0 && gs.vectorIndex.HasAnyIndex() {
		preview := &Node{ID: node.ID, TenantID: node.TenantID, Properties: patchedProperties(node.Properties, set, remove)}
		var err error
		p.vectorPlans, err = gs.planNodeVectorInserts(preview)
		if err != nil {
			return nodePatch{}, err
		}
	}

	// Update property indexes (global structures — under gs.mu.Lock).
	if err := gs.updatePropertyIndexes(nodeID, node, set); err != nil {
		return nodePatch{}, err
	}

	p.tid = effectiveTenantID(node.TenantID)
	var removed []string
	removed, p.vectorRemovals = gs.writeNodePatchShard(node, set, remove, p.tid)

	// Enqueue to WAL under gs.mu (preserves WAL order); wait on durability
	// after releasing gs.mu so concurrent writers can fill the batch (group
	// commit, Track P item 1). The record names the removed keys, not the
	// keys that remain: replay merges Properties into the snapshot copy, so a
	// map cannot express a removal.
	p.walPending = gs.enqueueWAL(wal.OpUpdateNode, nodeUpdateRecord{
		NodeID:     nodeID,
		Properties: set,
		Removed:    removed,
	})

	// R2.1: snapshot post-update state before releasing the lock so the
	// observer sees a consistent view.
	if p.oldNode != nil {
		p.newNode = node.Clone()
	}
	return p, nil
}

// writeNodePatchShard applies set and remove to node in place, and returns the
// keys it removed and the removed keys that are vector-indexed. Caller holds
// gs.mu.
//
// Per-shard write lock (A4) excludes shard.RLock readers during the
// in-place Node-struct mutation. The removals walk node.Properties for the
// index Remove calls before they delete, so they stay inside the same window.
//
// A removed vector-indexed property must also leave the HNSW index, or
// VectorSearch keeps returning the stale vector. HasIndexForTenant reads
// the index map, so the removals are planned here and applied off-lock,
// per key, so the node's other vector properties are untouched.
func (gs *GraphStorage) writeNodePatchShard(node *Node, set map[string]Value, remove []string, tid tenantid.TenantID) (removed, vectorRemovals []string) {
	gs.lockShard(node.ID)
	defer gs.unlockShard(node.ID)
	panicPoint("patchNode.shard")

	// A node created with nil properties has no map to write into.
	if node.Properties == nil && len(set) > 0 {
		node.Properties = make(map[string]Value, len(set))
	}
	for k, v := range set {
		node.Properties[k] = v
	}
	removed = gs.deleteNodePropertiesLocked(node.ID, node, remove)
	for _, key := range removed {
		if gs.vectorIndex.HasIndexForTenant(tid, key) {
			vectorRemovals = append(vectorRemovals, key)
		}
	}
	node.UpdatedAt = time.Now().Unix()
	return removed, vectorRemovals
}

// patchedProperties returns a copy of props with set applied and then remove,
// the order patchNode and replay use. It lets a patch be checked before it
// changes the node.
func patchedProperties(props, set map[string]Value, remove []string) map[string]Value {
	out := make(map[string]Value, len(props)+len(set))
	for k, v := range props {
		out[k] = v
	}
	for k, v := range set {
		out[k] = v
	}
	for _, k := range remove {
		delete(out, k)
	}
	return out
}

// deleteNodePropertiesLocked deletes keys from node and from the property
// indexes, and returns the keys the node held. The live removal path and WAL
// replay share it so a recovered removal leaves the indexes as the live one
// did. Caller holds gs.mu, plus the node's shard lock outside replay.
func (gs *GraphStorage) deleteNodePropertiesLocked(nodeID uint64, node *Node, keys []string) []string {
	var held []string
	for _, key := range keys {
		oldValue, hasKey := node.Properties[key]
		if !hasKey {
			continue
		}
		// Gated on type-match (see updatePropertyIndexes): a mismatched value
		// was never indexed, so Remove would log a spurious "not found".
		if idx, exists := gs.propertyIndexes[key]; exists && oldValue.Type == idx.indexType {
			if err := idx.Remove(nodeID, oldValue); err != nil {
				log.Printf("node_operations: property index Remove failed for key %q node %d: %v", key, nodeID, err)
			}
		}
		delete(node.Properties, key)
		held = append(held, key)
	}
	return held
}

// RemoveNodePropertiesForTenant removes specified properties from a
// node, scoped to the given tenant. Returns ErrNodeNotFound on
// missing or cross-tenant. Audit A6c-query (2026-05-08).
func (gs *GraphStorage) RemoveNodePropertiesForTenant(nodeID uint64, keys []string, tenantID string) error {
	return gs.PatchNodeForTenant(nodeID, nil, keys, tenantID)
}

// DeleteAllNodesForTenant removes every node (and its edges) belonging to one
// tenant, leaving all other tenants' data and the shared WAL/snapshot intact.
// Each delete is routed through DeleteNodeForTenant so the per-node WAL records
// and mmap tombstones are written: other tenants are unaffected and deleted
// nodes do not resurrect from the mmap base on reopen (cf. #416/#423). Backs the
// tenant-scoped DELETE /nodes endpoint. O(tenant size); a bulk path can come
// later if a consumer needs it.
// A node the enumeration could not read is a node this method cannot delete,
// so "cleared" would be a false claim about the tenant's data — the exact
// claim a compliance erasure request depends on. The deletes still run for
// every node that DID enumerate, so the caller keeps as much progress as the
// store can give, and the enumeration error is returned afterwards (ADR 0003).
//
// A delete whose WAL append fails (ErrWALWriteFailed) does NOT stop the
// cascade: the delete already applied in memory, so aborting there would
// leave the rest of the tenant's nodes behind for no reason — the exact
// mid-wipe outcome a bulk erasure must not have. The loop continues, and
// the first such error is remembered and returned (wrapped, so
// errors.Is(err, ErrWALWriteFailed) holds) after every node has been
// swept. A returned ErrWALWriteFailed therefore means the cascade
// completed — every node in the enumeration is gone — and at least one of
// those deletes is not durable yet. Any other error still aborts
// immediately, same as before.
func (gs *GraphStorage) DeleteAllNodesForTenant(tenantID string) error {
	nodes, enumErr := gs.GetAllNodesForTenant(tenantID) // snapshot before mutating
	var walErr error
	for _, n := range nodes {
		if err := gs.DeleteNodeForTenant(n.ID, tenantID); err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				continue // concurrent delete already removed it — that's the goal
			}
			if errors.Is(err, ErrWALWriteFailed) {
				// The delete applied in memory; keep sweeping the rest of
				// the tenant's nodes instead of aborting mid-wipe.
				if walErr == nil {
					walErr = err
				}
				continue
			}
			return fmt.Errorf("delete node %d for tenant %s: %w", n.ID, tenantID, err)
		}
	}
	if enumErr != nil {
		return fmt.Errorf("delete all nodes for tenant %s is incomplete: %w", tenantID, enumErr)
	}
	if walErr != nil {
		return fmt.Errorf("delete all nodes for tenant %s: %w", tenantID, walErr)
	}
	return nil
}

// DeleteNodeForTenant deletes a node and all its edges, scoped to the
// given tenant. Returns ErrNodeNotFound on missing or cross-tenant
// (same rationale as GetNodeForTenant).
func (gs *GraphStorage) DeleteNodeForTenant(nodeID uint64, tenantID string) error {
	// Tenant check under per-shard read lock (A4), then delegate to
	// DeleteNode which acquires the write lock. The brief lock-drop
	// window between the two is benign: tenant IDs are immutable after
	// node creation (no API to change them) and node IDs don't get
	// recycled, so the only race is "node deleted by another goroutine
	// before our delete" — which DeleteNode handles correctly by
	// returning ErrNodeNotFound.
	if err := gs.checkNodeTenant(nodeID, tenantID); err != nil {
		return err
	}
	return gs.DeleteNode(nodeID)
}

// checkNodeTenant reports ErrNodeNotFound when nodeID is missing or belongs to
// another tenant. It holds the node's shard read lock for the check only, with
// a deferred unlock: the Cypher executor and net/http recover panics, so a
// panic that left the read lock held would block every later write to the
// shard. PatchNodeForTenant and DeleteNodeForTenant share it.
func (gs *GraphStorage) checkNodeTenant(nodeID uint64, tenantID string) error {
	gs.rlockShard(nodeID)
	defer gs.runlockShard(nodeID)
	panicPoint("checkNodeTenant")
	_, err := gs.getNodeRefForTenant(nodeID, tenantID)
	return err
}

// DeleteNode deletes a node and all its edges.
//
// Tenant-blind. New callers should prefer DeleteNodeForTenant.
//
// Lock discipline (R2.1, S11 spike §7.4): deleteNodeUnderLock holds gs.mu
// with a deferred unlock, so notifyNodeDeleted dispatches strictly after
// gs.mu.Lock is released. The deleted node's TenantID is
// captured under lock (from the resolveNodeRefLocked lookup) and passed to the
// notify call after unlock — the node's data is not accessible by then.
func (gs *GraphStorage) DeleteNode(nodeID uint64) error {
	walPending, tenantID, err := gs.deleteNodeUnderLock(nodeID)
	if err != nil {
		return err
	}

	// A wait error wraps ErrWALWriteFailed; the delete stays applied and
	// observers are still notified.
	err = gs.waitWALPending(wal.OpDeleteNode, walPending)
	// R2.1: dispatch after lock release. See lock-discipline comment in
	// pkg/storage/observation.go.
	gs.notifyNodeDeleted(context.Background(), nodeID, tenantID)
	return err
}

// deleteNodeUnderLock is the part of DeleteNode that runs under gs.mu. It
// returns the WAL handle to wait on and the deleted node's TenantID for the
// observer dispatch, both used after the unlock. The deferred unlock matters:
// the Cypher executor and net/http recover panics, so a panic here that left
// gs.mu held would hang every later write, Close included.
func (gs *GraphStorage) deleteNodeUnderLock(nodeID uint64) (*wal.Pending, string, error) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("DeleteNode")

	// resolve overlay → base; the node's fields drive index removal below.
	node, err := gs.resolveNodeRefLocked(nodeID)
	if err != nil {
		return nil, "", err
	}

	// Capture for OnNodeDeleted dispatch after unlock. node.TenantID is
	// stable for the lifetime of the node (immutable after creation).
	tenantID := node.TenantID

	// Get edges to delete (disk-backed or in-memory)
	var outgoingEdgeIDs, incomingEdgeIDs []uint64
	if gs.useDiskBackedEdges {
		var err error
		outgoingEdgeIDs, err = gs.edgeStore.GetOutgoingEdges(nodeID)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get outgoing edges for node %d: %w", nodeID, err)
		}
		incomingEdgeIDs, err = gs.edgeStore.GetIncomingEdges(nodeID)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get incoming edges for node %d: %w", nodeID, err)
		}
	} else {
		// Use getEdgeIDsForNode so that mmap mode picks up CSR-base edges
		// (not just the post-open overlay). In JSON mode mmapSnap == nil and
		// the helper falls back to the plain maps, so behaviour is unchanged.
		outgoingEdgeIDs = gs.getEdgeIDsForNode(nodeID, true)
		incomingEdgeIDs = gs.getEdgeIDsForNode(nodeID, false)
	}

	// Cascade delete all outgoing edges
	for _, edgeID := range outgoingEdgeIDs {
		if err := gs.cascadeDeleteOutgoingEdge(edgeID); err != nil {
			return nil, "", fmt.Errorf("failed to cascade delete outgoing edge %d: %w", edgeID, err)
		}
	}

	// Cascade delete all incoming edges
	for _, edgeID := range incomingEdgeIDs {
		if err := gs.cascadeDeleteIncomingEdge(edgeID); err != nil {
			return nil, "", fmt.Errorf("failed to cascade delete incoming edge %d: %w", edgeID, err)
		}
	}

	// Remove from global label indexes
	for _, label := range node.Labels {
		gs.removeFromLabelIndex(label, nodeID)
	}

	// Remove from tenant-scoped indexes
	gs.removeNodeFromTenantIndex(node)

	// Remove from property indexes
	if err := gs.removeNodeFromPropertyIndexes(nodeID, node.Properties); err != nil {
		return nil, "", err
	}

	// Remove from vector indexes (R1.2: routes by node.TenantID; empty
	// TenantID on legacy tenant-blind nodes falls back to tenantid.Default
	// inside RemoveNodeFromVectorIndexes).
	if err := gs.RemoveNodeFromVectorIndexes(nodeID, node.TenantID); err != nil {
		return nil, "", err
	}

	// Delete node — per-shard write lock (A4) excludes shard.RLock
	// readers during the nodeShards delete. The cascade work above
	// (label/property/vector index removal, edge cascades) all touches
	// global structures under the gs.mu.Lock that's held throughout
	// this function.
	gs.removeNodeFromShard(nodeID)

	// Delete adjacency lists (disk-backed or in-memory)
	if err := gs.clearNodeAdjacency(nodeID); err != nil {
		return nil, "", fmt.Errorf("failed to clear adjacency for node %d: %w", nodeID, err)
	}

	// Atomic decrement with underflow protection
	atomicDecrementWithUnderflowProtection(&gs.stats.NodeCount)

	// Enqueue to WAL under gs.mu (preserves WAL order); wait on durability after
	// releasing gs.mu so concurrent writers can fill the batch (Track P item 1).
	return gs.enqueueWAL(wal.OpDeleteNode, node), tenantID, nil
}

// removeNodeFromShard deletes the node from its shard map and, in mmap mode,
// masks the base-resident copy. Caller holds gs.mu. The deferred shard unlock
// keeps a panic from leaving the shard write-locked.
func (gs *GraphStorage) removeNodeFromShard(nodeID uint64) {
	gs.lockShard(nodeID)
	defer gs.unlockShard(nodeID)
	panicPoint("DeleteNode.shard")
	gs.deleteNodeShardEntry(nodeID)
	gs.markNodeDeletedLocked(nodeID) // mmap mode: mask the base-resident node
}

// GetAllNodeIDs returns all node IDs in the storage.
// This is the preferred way to iterate over all nodes, as it handles
// deleted nodes correctly (unlike iterating from 1 to NodeCount).
func (gs *GraphStorage) GetAllNodeIDs() []uint64 {
	gs.mu.RLock()
	defer gs.mu.RUnlock()

	nodeIDs := make([]uint64, 0, gs.nodeCount())
	gs.forEachNodeIDUnlocked(func(id uint64) bool {
		nodeIDs = append(nodeIDs, id)
		return true
	})
	return nodeIDs
}

// GetAllNodesAcrossTenants returns every node from every tenant.
//
// Use ONLY for legitimate cross-tenant operations: replication, full
// backup, admin reports. The name is deliberately verbose so that
// reaching for it is a deliberate decision; calling it from any HTTP
// handler is almost certainly the wrong choice — use
// GetAllNodesForTenant(getTenantFromContext(r)) instead.
//
// Replaced the previous GetAllNodes (removed 2026-05-08, audit A3b)
// which had identical semantics under a name that made it easy to call
// accidentally from request-scoped code paths. That accidental misuse
// in pkg/api/handlers_nodes.go was Security CRIT #2 in the
// 2026-05-06 audit.
func (gs *GraphStorage) GetAllNodesAcrossTenants() []*Node {
	gs.mu.RLock()
	defer gs.mu.RUnlock()

	nodes := make([]*Node, 0, gs.nodeCount())
	gs.forEachNodeUnlocked(func(node *Node) bool {
		nodes = append(nodes, node.Clone())
		return true
	})
	return nodes
}

// ForEachNode iterates over all nodes, calling the provided function for each.
// The function receives a cloned node to prevent modification.
// Iteration stops early if the function returns false.
func (gs *GraphStorage) ForEachNode(fn func(*Node) bool) {
	gs.mu.RLock()
	defer gs.mu.RUnlock()

	gs.forEachNodeUnlocked(func(node *Node) bool {
		return fn(node.Clone())
	})
}

// DeleteAllNodes removes every node, edge, and index from the graph and truncates
// the WAL, then writes an empty snapshot so a restart doesn't replay the old data.
// Intended for full-reload scenarios where the caller will repopulate the graph
// immediately after.
func (gs *GraphStorage) DeleteAllNodes() error {
	// One hold for the clear and the snapshot: between the two, the old snapshot
	// and the new WAL do not fit together, and a backup must not see them.
	return gs.HoldWALCompaction(func() error {
		if err := gs.clearAllUnderLock(); err != nil {
			return err
		}

		// Write an empty snapshot so a process restart doesn't reload from the
		// old snapshot.json + WAL. The snapshot acquires its own read lock, so
		// clearAllUnderLock has released the write lock by now.
		// An Ephemeral store persists nothing, so there is no old snapshot to
		// supersede, and its snapshot would refuse.
		if gs.dataDir == "" || gs.ephemeral {
			return nil
		}
		cut, err := gs.snapshotBeforeCut()
		if err == nil && cut {
			err = gs.truncateActiveWAL()
		}
		if err != nil {
			return fmt.Errorf("write empty snapshot after clear: %w", err)
		}
		return nil
	})
}

// clearAllUnderLock is the part of DeleteAllNodes that runs under gs.mu. The
// deferred unlock matters: the Cypher executor and net/http recover panics, so
// a panic here that left gs.mu held would hang every later call, Close included.
func (gs *GraphStorage) clearAllUnderLock() error {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	panicPoint("DeleteAllNodes")

	for i := range gs.nodeShards {
		gs.nodeShards[i] = make(map[uint64]*Node)
	}
	for i := range gs.edgeShards {
		gs.edgeShards[i] = make(map[uint64]*Edge)
	}
	gs.nodesByLabel = make(labelIndex)
	gs.edgesByType = make(labelIndex)
	gs.outgoingEdges = make(map[uint64][]uint64)
	gs.incomingEdges = make(map[uint64][]uint64)
	gs.propertyIndexes = make(map[string]*PropertyIndex)
	gs.tenantNodesByLabel = make(map[tenantid.TenantID]labelIndex)
	gs.tenantEdgesByType = make(map[tenantid.TenantID]labelIndex)
	gs.tenantStats = make(map[tenantid.TenantID]*TenantStats)
	gs.tenantNodeIDs = make(map[tenantid.TenantID]map[uint64]struct{})
	gs.tenantEdgeIDs = make(map[tenantid.TenantID]map[uint64]struct{})
	// Atomic stores, not assignment: the counters are read and bumped with
	// atomics by paths that do not take gs.mu (GetStatistics among them).
	atomic.StoreUint64(&gs.stats.NodeCount, 0)
	atomic.StoreUint64(&gs.stats.EdgeCount, 0)
	if err := gs.vectorIndex.clearAll(); err != nil {
		return fmt.Errorf("clear vector index: %w", err)
	}
	if gs.useEdgeCompression {
		gs.compressedOutgoing = make(map[uint64]*CompressedEdgeList)
		gs.compressedIncoming = make(map[uint64]*CompressedEdgeList)
	}

	// The truncate below no longer resets the WAL LSN — it is monotonic for
	// the life of the data directory (see pkg/wal's RaiseLSNTo) — so the
	// boundary right after this truncate can equal, and typically does
	// equal, the boundary a JSON sync point recorded moments before this
	// call ran. Drop the sync point first so that equality cannot make a
	// later Close look clean; the empty snapshot written at the end records
	// a fresh one if it lands.
	gs.invalidateJSONSnapshotSyncLocked()

	// Truncate whichever WAL variant is active so replay doesn't restore deleted data.
	if gs.wal != nil {
		if err := gs.wal.Truncate(); err != nil {
			return fmt.Errorf("truncate WAL: %w", err)
		}
	}
	if gs.batchedWAL != nil {
		if err := gs.batchedWAL.Truncate(); err != nil {
			return fmt.Errorf("truncate batched WAL: %w", err)
		}
	}
	if gs.compressedWAL != nil {
		if err := gs.compressedWAL.Truncate(); err != nil {
			return fmt.Errorf("truncate compressed WAL: %w", err)
		}
	}

	// mmap mode: the shards we just cleared are only an overlay on the mmap base.
	// Without dropping the base, forEachNodeUnlocked (used by the Snapshot below)
	// still enumerates every base node — re-persisting the data we just deleted —
	// and reads keep serving it, because resolveNodeRefLocked falls through to the
	// base for any node that isn't tombstoned and clearing the shards adds no
	// tombstones. Drop the base so the clear is real. Mirrors Close()
	// (persistence.go); same copy-on-read safety invariant. (#416)
	if gs.mmapSnap != nil {
		if err := gs.mmapSnap.close(); err != nil {
			return fmt.Errorf("unmap snapshot base during clear: %w", err)
		}
		gs.mmapSnap = nil
		for i := range gs.deletedNodes {
			gs.deletedNodes[i] = make(map[uint64]struct{})
			gs.deletedEdges[i] = make(map[uint64]struct{})
		}
	}

	return nil
}
