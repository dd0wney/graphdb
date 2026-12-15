package query

import (
	"errors"
	"fmt"
	"log"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// FilterStep executes a WHERE clause
type FilterStep struct {
	where      *WhereClause
	strictMode bool // When true, return first error; when false, log and continue
}

func (fs *FilterStep) Execute(ctx *ExecutionContext) error {
	filtered := make([]*BindingSet, 0)
	var evalErrors []error

	for i, binding := range ctx.results {
		// Check for cancellation periodically (every 1000 rows for large result sets)
		if i > 0 && i%1000 == 0 {
			if err := ctx.CheckCancellation(); err != nil {
				return fmt.Errorf("filter cancelled after processing %d rows: %w", i, err)
			}
		}

		// Evaluate expression with this binding
		match, err := evalPredicate(fs.where.Expression, binding.bindings)
		if err != nil {
			// A refusal stops the query in each mode: the lenient drop
			// would turn an arithmetic error into an empty result.
			if isRefusal(err) {
				return err
			}
			if fs.strictMode {
				return fmt.Errorf("filter evaluation failed at row %d: %w", i, err)
			}
			// Track error but continue (lenient mode)
			evalErrors = append(evalErrors, fmt.Errorf("row %d: %w", i, err))
			continue
		}

		if match {
			filtered = append(filtered, binding)
		}
	}

	ctx.results = filtered

	// Log warning if errors occurred in lenient mode
	if len(evalErrors) > 0 {
		log.Printf("WARNING: %d filter evaluation errors occurred and were skipped", len(evalErrors))
	}

	return nil
}

// convertToStorageValue converts a generic any value to storage.Value
func convertToStorageValue(val any) storage.Value {
	switch v := val.(type) {
	case string:
		return storage.StringValue(v)
	case int64:
		return storage.IntValue(v)
	case float64:
		return storage.FloatValue(v)
	case bool:
		return storage.BoolValue(v)
	default:
		// nil, lists and maps: the converter REST and GraphQL share, so a
		// Cypher write stores what a REST write stores. This used to be
		// fmt.Sprintf("%v"), which stored null as "<nil>" and a list as
		// "[a b]" with no error. The scalar cases above stay Cypher's own:
		// ValueFromJSON would turn a whole float such as 2.0 into an int.
		return storage.ValueFromJSON(v)
	}
}

// convertCreateProperty converts a CREATE/MERGE property value to a
// storage.Value, failing loud on an unresolved *ParameterRef (#237). Such a
// value means the query ran without parameter substitution (Execute /
// ExecuteWithContext instead of ExecuteWithParams[Context]); previously it was
// %v-stringified and the literal "&{name}" was persisted — silent corruption.
func convertCreateProperty(val any) (storage.Value, error) {
	// A caller must calculate a row expression first (resolveRowProps).
	// Stored through the default case below, it would become a garbage value.
	if _, ok := val.(*RowExprRef); ok {
		return storage.Value{}, fmt.Errorf("unresolved row expression in a pattern property map")
	}
	if ref, ok := val.(*ParameterRef); ok {
		return storage.Value{}, fmt.Errorf("unresolved query parameter $%s: parameterized queries must run via ExecuteWithParams", ref.Name)
	}
	return convertToStorageValue(val), nil
}

// createProps converts the property map of a CREATE or MERGE pattern. A null
// value stores no property, as openCypher does: CREATE (n {a: null}) gives a
// node with no a. Stored, the null became the JSON text "null".
func createProps(in map[string]any) (map[string]storage.Value, error) {
	props := make(map[string]storage.Value, len(in))
	for key, val := range in {
		if val == nil {
			continue
		}
		sv, err := convertCreateProperty(val)
		if err != nil {
			return nil, err
		}
		props[key] = sv
	}
	return props, nil
}

// IndexLookupStep uses a property index for efficient node lookup
// This replaces a full scan when the optimizer detects an indexable equality condition
type IndexLookupStep struct {
	propertyKey string        // The indexed property key
	value       storage.Value // The value to lookup
	variable    string        // Variable name to bind results to
	labels      []string      // Optional label filters to apply

	// shape is the MATCH clause this step stands in for, laid out inside the
	// step so that building it costs the step's own allocation and no other.
	// newIndexLookupStep fills it. A step made by a struct literal has none,
	// and Execute builds a local one.
	shape indexMatchShape
}

// indexMatchShape holds a one-node MatchClause and the pointers that join it.
type indexMatchShape struct {
	node     NodePattern
	nodes    [1]*NodePattern
	pattern  Pattern
	patterns [1]*Pattern
	clause   MatchClause
}

func (sh *indexMatchShape) fill(variable string, labels []string) *MatchClause {
	sh.node = NodePattern{Variable: variable, Labels: labels}
	sh.nodes[0] = &sh.node
	sh.pattern = Pattern{Nodes: sh.nodes[:]}
	sh.patterns[0] = &sh.pattern
	sh.clause = MatchClause{Patterns: sh.patterns[:]}
	return &sh.clause
}

func newIndexLookupStep(propertyKey string, value storage.Value, variable string, labels []string) *IndexLookupStep {
	ils := &IndexLookupStep{propertyKey: propertyKey, value: value, variable: variable, labels: labels}
	ils.shape.fill(variable, labels)
	return ils
}

// Execute gives the rows that the MatchStep it stands in for gives. It runs
// that step's own code with the index as the source of candidates, so a row
// that enters keeps its bindings (a WITH segment's variables and the "$name"
// parameters), a variable the row already binds must be the same node, and no
// input row gives no output row. The first version built its rows from the
// index alone and dropped all of that.
func (ils *IndexLookupStep) Execute(ctx *ExecutionContext) error {
	clause := &ils.shape.clause
	if clause.Patterns == nil {
		// Not built by newIndexLookupStep. Build on this call's own copy,
		// because a step in a cached plan may run on several goroutines.
		var local indexMatchShape
		clause = local.fill(ils.variable, ils.labels)
	}
	match := MatchStep{match: clause, index: ils}
	return match.Execute(ctx)
}

// lookup asks the index for the nodes with the value, scoped to the caller's
// tenant like the scan it replaces. Audit A6c-query (2026-05-08).
func (ils *IndexLookupStep) lookup(ctx *ExecutionContext) ([]*storage.Node, error) {
	nodes, err := ctx.graph.FindNodesByPropertyIndexedForTenant(ils.propertyKey, ils.value, ctx.tenantID)
	if err != nil {
		// Index lookup failed, this shouldn't happen if optimizer did its job
		return nil, fmt.Errorf("index lookup failed: %w", err)
	}
	return nodes, nil
}

// CreateStep executes a CREATE clause
type CreateStep struct {
	create *CreateClause
	// allowUndirected lets MERGE create a relationship written without a
	// direction, left to right, as openCypher does. CREATE refuses one.
	allowUndirected bool
}

func (cs *CreateStep) Execute(ctx *ExecutionContext) error {
	// CREATE acts once for each row, and with no rows it creates nothing.
	for _, row := range ctx.results {
		for _, pattern := range cs.create.Patterns {
			if err := cs.createPattern(ctx, pattern, row); err != nil {
				return err
			}
		}
	}
	return nil
}

// createPattern creates one pattern for one row. A node whose variable the row
// already binds is reused, never created again; the new nodes and the new
// relationship are bound into the row so later clauses see them.
func (cs *CreateStep) createPattern(ctx *ExecutionContext, pattern *Pattern, row *BindingSet) error {
	// Calculate the row expressions of the maps before any write, so a refused
	// expression leaves no node behind.
	pattern, err := patternWithRowProps(pattern, row)
	if err != nil {
		return err
	}
	// Refuse before creating anything, so a refused pattern leaves no node
	// behind.
	if err := cs.checkPattern(pattern, row); err != nil {
		return err
	}

	// Pattern nodes without a variable are found again by pointer: the
	// relationship's From and To are the same *NodePattern values.
	nodes := make(map[*NodePattern]*storage.Node, len(pattern.Nodes))
	for _, np := range pattern.Nodes {
		node, err := cs.bindOrCreateNode(ctx, np, row)
		if err != nil {
			return err
		}
		nodes[np] = node
	}

	for _, rel := range pattern.Relationships {
		from, err := createEndpoint(nodes, rel.From, row)
		if err != nil {
			return err
		}
		to, err := createEndpoint(nodes, rel.To, row)
		if err != nil {
			return err
		}
		// (a)<-[:R]-(b) is b -> a; MATCH reads it that way, so creating it
		// a -> b made MERGE miss its own edge and add another each run.
		if rel.Direction == DirectionIncoming {
			from, to = to, from
		}

		props, err := createProps(rel.Properties)
		if err != nil {
			return err
		}

		// Audit A6c-query: tenant-scoped edge create. Uses
		// CreateEdgeWithTenant which is tenant-strict on from/to
		// node verification (A6a follow-up #20), so a Cypher CREATE
		// referencing a foreign-tenant node ID surfaces
		// ErrNodeNotFound.
		edge, err := ctx.graph.CreateEdgeWithTenant(ctx.tenantID, from.ID, to.ID, rel.Type, props, 1.0)
		if err != nil {
			return err
		}
		if rel.Variable != "" {
			row.bindings[rel.Variable] = edge
		}
	}
	return nil
}

// checkPattern refuses what CREATE cannot write: a bound variable with labels
// or properties, a variable bound to something other than a node, a
// relationship variable the row already binds, and, outside MERGE, a
// relationship without a direction.
func (cs *CreateStep) checkPattern(pattern *Pattern, row *BindingSet) error {
	for _, np := range pattern.Nodes {
		if err := checkBoundCreateNode(np, row); err != nil {
			return err
		}
	}
	for _, rel := range pattern.Relationships {
		for _, end := range []*NodePattern{rel.From, rel.To} {
			if end != nil {
				if err := checkBoundCreateNode(end, row); err != nil {
					return err
				}
			}
		}
		if rel.Direction == DirectionBoth && !cs.allowUndirected {
			return fmt.Errorf("CREATE: relationship %s needs a direction", rel.Type)
		}
		if rel.Variable != "" {
			if _, bound := row.bindings[rel.Variable]; bound {
				return fmt.Errorf("CREATE: relationship variable %s is already bound", rel.Variable)
			}
		}
	}
	return nil
}

func checkBoundCreateNode(np *NodePattern, row *BindingSet) error {
	if np.Variable == "" {
		return nil
	}
	existing, bound := row.bindings[np.Variable]
	if !bound {
		return nil
	}
	if node, isNode := existing.(*storage.Node); !isNode || node == nil {
		return fmt.Errorf("CREATE: variable %s is not bound to a node", np.Variable)
	}
	if len(np.Labels) > 0 || len(np.Properties) > 0 {
		return fmt.Errorf("CREATE: variable %s is already bound; it cannot take labels or properties here", np.Variable)
	}
	return nil
}

// createEndpoint resolves a relationship endpoint: the node the pattern just
// bound or created, or, for an endpoint that is not one of the pattern's
// nodes (a hand-built AST), the node the row binds to its variable.
func createEndpoint(nodes map[*NodePattern]*storage.Node, np *NodePattern, row *BindingSet) (*storage.Node, error) {
	if np == nil {
		return nil, fmt.Errorf("CREATE: relationship has no endpoint")
	}
	if node := nodes[np]; node != nil {
		return node, nil
	}
	if node, ok := row.bindings[np.Variable].(*storage.Node); ok && node != nil {
		return node, nil
	}
	return nil, fmt.Errorf("CREATE: relationship endpoint %q is not bound to a node", np.Variable)
}

// bindOrCreateNode returns the node the row binds to np's variable, or
// creates one. openCypher refuses labels or properties on a bound variable,
// because they would describe a node the query already has.
func (cs *CreateStep) bindOrCreateNode(ctx *ExecutionContext, np *NodePattern, row *BindingSet) (*storage.Node, error) {
	// checkPattern has refused a bound variable that is not a node.
	if node, ok := row.bindings[np.Variable].(*storage.Node); ok && np.Variable != "" {
		return node, nil
	}

	props, err := createProps(np.Properties)
	if err != nil {
		return nil, err
	}

	// Audit A6c-query: tenant-scoped node create. ADR 0001: through the
	// uniqueness-rules registry, so a Cypher write cannot store a duplicate
	// of a registered key. A refusal stops the query. Cypher writes here are
	// not transactional, so nodes and edges that earlier rows or earlier
	// patterns of the same query created stay; nothing undoes them.
	node, err := ctx.graph.CreateNodeWithUniquenessRulesForTenant(ctx.tenantID, np.Labels, props)
	if err != nil {
		return nil, fmt.Errorf("CREATE: %w", err)
	}
	if np.Variable != "" {
		row.bindings[np.Variable] = node
	}
	return node, nil
}

// SetStep executes a SET clause
type SetStep struct {
	set *SetClause
}

func (ss *SetStep) Execute(ctx *ExecutionContext) error {
	for _, binding := range ctx.results {
		for _, assignment := range ss.set.Assignments {
			if err := ss.executeAssignment(ctx, binding, assignment); err != nil {
				return err
			}
		}
	}

	return nil
}

// executeAssignment executes a single property assignment
func (ss *SetStep) executeAssignment(ctx *ExecutionContext, binding *BindingSet, assignment *Assignment) error {
	target, err := resolvePropertyTarget(binding, "SET", assignment.Variable)
	if err != nil || target == nil {
		return err
	}

	// Resolve the value: expression RHS takes precedence over literal. An
	// evaluation error refuses the query: extractValue would turn it into
	// nil, and nil removes the property, so a failed expression would
	// delete data.
	val := assignment.Value
	if assignment.ValueExpr != nil {
		v, err := assignment.ValueExpr.EvalValue(binding.bindings)
		if err != nil {
			return fmt.Errorf("SET %s.%s: %w", assignment.Variable, assignment.Property, err)
		}
		val = v
	}

	// SET n.x = null removes the property (Cypher semantics, and the rule
	// PUT follows since #634).
	if val == nil {
		return target.removeProperty(ctx, assignment.Property)
	}
	return target.setProperty(ctx, assignment.Property, convertToStorageValue(val))
}

// RemoveStep executes a REMOVE clause — removes properties from nodes and edges
type RemoveStep struct {
	remove *RemoveClause
}

func (rs *RemoveStep) Execute(ctx *ExecutionContext) error {
	for _, binding := range ctx.results {
		for _, item := range rs.remove.Items {
			if err := rs.removeProperty(ctx, binding, item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (rs *RemoveStep) removeProperty(ctx *ExecutionContext, binding *BindingSet, item *RemoveItem) error {
	target, err := resolvePropertyTarget(binding, "REMOVE", item.Variable)
	if err != nil || target == nil {
		return err
	}
	return target.removeProperty(ctx, item.Property)
}

func (rs *RemoveStep) StepName() string   { return "RemoveStep" }
func (rs *RemoveStep) StepDetail() string { return fmt.Sprintf("items=%d", len(rs.remove.Items)) }

// DeleteStep executes a DELETE clause
type DeleteStep struct {
	delete *DeleteClause
}

// Execute collects every node and edge the rows bind before deleting any of
// them. One entity can appear in many rows, and a node delete cascades to its
// edges, so deleting row by row either deletes twice or deletes an edge its
// node already took with it; both surface as a spurious "not found" after the
// delete has happened. Edges go first for the same reason.
func (ds *DeleteStep) Execute(ctx *ExecutionContext) error {
	targets := newDeleteTargets()
	for _, binding := range ctx.results {
		for _, variable := range ds.delete.Variables {
			if err := targets.add(binding, variable); err != nil {
				return err
			}
		}
	}

	// Audit A6c-query: the *ForTenant deletes refuse an entity of another
	// tenant, so a row can never delete outside the caller's tenant.
	for _, id := range targets.edgeIDs {
		if err := ctx.graph.DeleteEdgeForTenant(id, ctx.tenantID); err != nil {
			return fmt.Errorf("failed to delete edge %d: %w", id, err)
		}
	}
	if !ds.delete.Detach {
		if err := ds.noteDetachedRelationships(ctx, targets.nodeIDs); err != nil {
			return err
		}
	}
	for _, id := range targets.nodeIDs {
		if err := ctx.graph.DeleteNodeForTenant(id, ctx.tenantID); err != nil {
			return fmt.Errorf("failed to delete node %d: %w", id, err)
		}
	}
	return nil
}

// noteDetachedRelationships records a deprecation notice when a plain DELETE
// is about to remove relationships the query did not name. openCypher refuses
// such a delete unless it says DETACH DELETE; graphdb 1.x removes them, and
// docs/STABILITY_POLICY.md keeps that until v2.0, which will refuse. It runs
// after the named relationships are gone, so whatever a node still has is
// exactly what the node delete will remove with it.
func (ds *DeleteStep) noteDetachedRelationships(ctx *ExecutionContext, nodeIDs []uint64) error {
	// One set across all nodes: a relationship between two deleted nodes is
	// removed once, not once for each end.
	detached := make(map[uint64]struct{})
	nodes := 0
	for _, id := range nodeIDs {
		out, err := ctx.graph.GetOutgoingEdgesForTenant(id, ctx.tenantID)
		if err != nil {
			return fmt.Errorf("DELETE: relationships of node %d: %w", id, err)
		}
		in, err := ctx.graph.GetIncomingEdgesForTenant(id, ctx.tenantID)
		if err != nil {
			return fmt.Errorf("DELETE: relationships of node %d: %w", id, err)
		}
		if len(out)+len(in) > 0 {
			nodes++
		}
		for _, e := range append(out, in...) {
			detached[e.ID] = struct{}{} // a self-loop is in both lists
		}
	}
	rels := len(detached)
	if nodes > 0 {
		ctx.notices = append(ctx.notices, Notice{
			Code: NoticePlainDeleteDetach,
			Message: fmt.Sprintf("deprecated: plain DELETE removed %d relationships of %d nodes; use DETACH DELETE. "+
				"graphdb v2.0 will refuse a plain DELETE of a node that has relationships", rels, nodes),
		})
	}
	return nil
}

// deleteTargets holds the distinct nodes and edges a DELETE names, in the
// order they were first bound.
type deleteTargets struct {
	nodeIDs, edgeIDs []uint64
	seenNodes        map[uint64]struct{}
	seenEdges        map[uint64]struct{}
}

func newDeleteTargets() *deleteTargets {
	return &deleteTargets{seenNodes: map[uint64]struct{}{}, seenEdges: map[uint64]struct{}{}}
}

// add records what variable is bound to in binding. Anything it cannot delete
// is refused rather than skipped: a skipped DELETE still reports its rows as
// affected, which is how DELETE r on an edge used to change nothing.
func (dt *deleteTargets) add(binding *BindingSet, variable string) error {
	obj, ok := binding.bindings[variable]
	if !ok {
		return refusef("DELETE %s: variable is not defined by the query", variable)
	}

	switch v := obj.(type) {
	case nil:
		return nil // OPTIONAL MATCH found nothing; deleting null is a no-op
	case *storage.Node:
		if _, seen := dt.seenNodes[v.ID]; !seen {
			dt.seenNodes[v.ID] = struct{}{}
			dt.nodeIDs = append(dt.nodeIDs, v.ID)
		}
	case *storage.Edge:
		if _, seen := dt.seenEdges[v.ID]; !seen {
			dt.seenEdges[v.ID] = struct{}{}
			dt.edgeIDs = append(dt.edgeIDs, v.ID)
		}
	case []*storage.Edge:
		return fmt.Errorf("DELETE %s: deleting a variable-length relationship is not supported; match each relationship with a one-hop pattern and delete that", variable)
	default:
		return fmt.Errorf("DELETE %s: cannot delete a value of type %T", variable, obj)
	}
	return nil
}

// MergeStep executes a MERGE clause (match-or-create)
type MergeStep struct {
	merge *MergeClause
}

// Execute decides match-or-create for each row on its own, from that row's
// bindings, in row order, so a later row sees what an earlier row created.
//
// A pattern that uses none of the row's variables, and holds no row
// expression, gets the same answer for every row: the first row matches or creates, and every later row matches
// that result. Deciding it once keeps the openCypher outcome (ON CREATE for
// the first row, ON MATCH after) without a full scan for every row.
func (ms *MergeStep) Execute(ctx *ExecutionContext) error {
	// Before the first write: a null key in the last row of a batch must not
	// leave the earlier rows written.
	if err := refuseNullMergeValues(ms.merge.Pattern, ctx.results); err != nil {
		return err
	}
	matchStep := &MatchStep{match: &MatchClause{Patterns: []*Pattern{ms.merge.Pattern}}}
	createStep := &CreateStep{create: &CreateClause{Patterns: []*Pattern{ms.merge.Pattern}}, allowUndirected: true}
	vars := patternVariables(ms.merge.Pattern)
	// A row expression in a property map reads the row, so the answer differs
	// for each row even when no pattern variable is bound.
	unbound := len(ctx.results) > 0 && !bindsAny(ctx.results[0], vars) && !patternHasRowExpr(ms.merge.Pattern)

	var decided []*BindingSet // pattern bindings of the first row, when unbound
	out := make([]*BindingSet, 0, len(ctx.results))
	for _, row := range ctx.results {
		// Inherit tenantID from parent ctx (audit A6c-query) — the
		// sub-context must scope to the same tenant.
		rowCtx := ctx.subContext()
		set := ms.merge.OnMatch

		if unbound && decided != nil {
			rowCtx.results = joinPatternBindings(row, decided)
		} else {
			rowCtx.results = []*BindingSet{row}
			if err := matchStep.Execute(rowCtx); err != nil {
				return err
			}
			// The match half's truncation belongs to the caller; dropping it
			// would report a complete answer for a match that stopped early.
			if rowCtx.truncation != nil {
				ctx.noteTruncation(rowCtx.truncation)
			}
			if len(rowCtx.results) == 0 {
				rowCtx.results = []*BindingSet{row}
				err := createStep.Execute(rowCtx)
				if errors.Is(err, storage.ErrUniqueConstraintViolation) {
					// A concurrent writer created the node between our
					// match and our create. Match once more, one time only
					// (no loop): a hit means the node is there, so bind it
					// and take the ON MATCH path. A miss means the rule
					// refused for another reason, so return its error.
					rowCtx.results = []*BindingSet{row}
					if rerr := matchStep.Execute(rowCtx); rerr != nil {
						return rerr
					}
					if rowCtx.truncation != nil {
						ctx.noteTruncation(rowCtx.truncation)
					}
					if len(rowCtx.results) > 0 {
						err = nil
					}
				} else if err == nil {
					set = ms.merge.OnCreate
				}
				if err != nil {
					return err
				}
			}
			if unbound {
				decided = onlyVariables(rowCtx.results, vars)
			}
		}

		if set != nil {
			if err := (&SetStep{set: set}).Execute(rowCtx); err != nil {
				return err
			}
		}
		out = append(out, rowCtx.results...)
	}
	ctx.results = out
	return nil
}

// patternVariables lists the node and relationship variables a pattern names.
func patternVariables(p *Pattern) []string {
	var vars []string
	for _, n := range p.Nodes {
		if n.Variable != "" {
			vars = append(vars, n.Variable)
		}
	}
	for _, r := range p.Relationships {
		if r.Variable != "" {
			vars = append(vars, r.Variable)
		}
	}
	return vars
}

func bindsAny(row *BindingSet, vars []string) bool {
	for _, v := range vars {
		if _, ok := row.bindings[v]; ok {
			return true
		}
	}
	return false
}

// onlyVariables keeps just vars from each row, so the decision can be joined
// onto other rows without carrying the first row's other bindings.
func onlyVariables(rows []*BindingSet, vars []string) []*BindingSet {
	kept := make([]*BindingSet, len(rows))
	for i, r := range rows {
		b := &BindingSet{bindings: make(map[string]any, len(vars))}
		for _, v := range vars {
			if val, ok := r.bindings[v]; ok {
				b.bindings[v] = val
			}
		}
		kept[i] = b
	}
	return kept
}

// joinPatternBindings gives row one copy for each decided pattern binding.
func joinPatternBindings(row *BindingSet, decided []*BindingSet) []*BindingSet {
	joined := make([]*BindingSet, len(decided))
	for i, d := range decided {
		b := &BindingSet{bindings: make(map[string]any, len(row.bindings)+len(d.bindings))}
		for k, v := range row.bindings {
			b.bindings[k] = v
		}
		for k, v := range d.bindings {
			b.bindings[k] = v
		}
		joined[i] = b
	}
	return joined
}

func (ms *MergeStep) StepName() string   { return "MergeStep" }
func (ms *MergeStep) StepDetail() string { return "match-or-create" }

// UnwindStep executes an UNWIND clause - expands list values into individual bindings
type UnwindStep struct {
	unwind *UnwindClause
}

func (us *UnwindStep) Execute(ctx *ExecutionContext) error {
	newResults := make([]*BindingSet, 0)

	for _, binding := range ctx.results {
		// evalOperand returns only a refusal as an error, such as an
		// arithmetic error, and reads a parameter from the row's "$name"
		// binding. A bare variable gives its raw binding value.
		val, err := evalOperand(us.unwind.Expression, binding.bindings)
		if err != nil {
			return err
		}
		if val == nil {
			continue // Skip nil values
		}

		// asList is the list rule equality and IN use: a stored array reads
		// back as a typed slice, and it is a list too. A value that is not a
		// list is one element.
		items, ok := asList(val)
		if !ok {
			items = []any{val}
		}

		// Create one new binding per element
		for _, item := range items {
			newBinding := &BindingSet{bindings: make(map[string]any, len(binding.bindings)+1)}
			for k, v := range binding.bindings {
				newBinding.bindings[k] = v
			}
			newBinding.bindings[us.unwind.Alias] = item
			newResults = append(newResults, newBinding)
		}
	}

	ctx.results = newResults
	return nil
}

func (us *UnwindStep) StepName() string { return "UnwindStep" }
func (us *UnwindStep) StepDetail() string {
	return fmt.Sprintf("alias=%s", us.unwind.Alias)
}

// OptionalMatchStep executes an OPTIONAL MATCH clause with left-outer-join semantics.
// When no match is found, variables from the pattern are set to nil (null propagation).
type OptionalMatchStep struct {
	match *MatchClause
	where *WhereClause
}

func (oms *OptionalMatchStep) Execute(ctx *ExecutionContext) error {
	matchHelper := &MatchStep{match: oms.match}
	newResults := make([]*BindingSet, 0)

	for _, binding := range ctx.results {
		matches := make([]*BindingSet, 0)

		for _, pattern := range oms.match.Patterns {
			patternMatches, err := matchHelper.matchPattern(ctx, pattern, binding)
			if err != nil {
				return err
			}
			matches = append(matches, patternMatches...)
		}

		// Apply scoped WHERE filter if present
		if oms.where != nil && len(matches) > 0 {
			filtered := make([]*BindingSet, 0)
			for _, r := range matches {
				match, err := evalPredicate(oms.where.Expression, r.bindings)
				if err != nil {
					if isRefusal(err) {
						return err
					}
					continue
				}
				if match {
					filtered = append(filtered, r)
				}
			}
			matches = filtered
		}

		if len(matches) > 0 {
			newResults = append(newResults, matches...)
		} else {
			// No match: create null bindings for all new variables in the pattern
			nullBinding := &BindingSet{bindings: make(map[string]any, len(binding.bindings))}
			for k, v := range binding.bindings {
				nullBinding.bindings[k] = v
			}
			for _, pattern := range oms.match.Patterns {
				for _, node := range pattern.Nodes {
					if node.Variable != "" {
						if _, exists := nullBinding.bindings[node.Variable]; !exists {
							nullBinding.bindings[node.Variable] = nil
						}
					}
				}
				for _, rel := range pattern.Relationships {
					if rel.Variable != "" {
						if _, exists := nullBinding.bindings[rel.Variable]; !exists {
							nullBinding.bindings[rel.Variable] = nil
						}
					}
				}
			}
			newResults = append(newResults, nullBinding)
		}
	}

	ctx.results = newResults
	return nil
}

func (oms *OptionalMatchStep) StepName() string { return "OptionalMatchStep" }
func (oms *OptionalMatchStep) StepDetail() string {
	return fmt.Sprintf("patterns=%d", len(oms.match.Patterns))
}

// ReturnStep executes a RETURN clause
type ReturnStep struct {
	returnClause *ReturnClause
	limit        *int
	skip         int
}

func (rs *ReturnStep) Execute(ctx *ExecutionContext) error {
	// SKIP and LIMIT are applied in buildResultSet, not here
	// This prevents double-applying pagination
	return nil
}
