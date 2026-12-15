package query

import (
	"log"

	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// Optimizer optimizes query execution plans
type Optimizer struct {
	graph *storage.GraphStorage
	stats *storage.Statistics

	// Vector search closures (set via Executor.SetVectorSearch)
	vectorSearch   VectorSearchFunc
	similarityFn   VectorSimilarityFunc
	hasVectorIndex HasVectorIndexFunc
	getNodeFn      GetNodeFunc

	// extraPasses run after the built-in passes. Production code leaves it
	// empty. A test adds a pass that breaks the filter order to prove that
	// Optimize falls back to the plan it was given.
	extraPasses []optimizerPass
}

// optimizerPass rewrites a plan. It must keep every FilterStep where
// buildExecutionPlan put it; Optimize enforces that with filterOrderViolation.
type optimizerPass func(plan *ExecutionPlan, query *Query) *ExecutionPlan

// NewOptimizer creates a new query optimizer
func NewOptimizer(graph *storage.GraphStorage) *Optimizer {
	return &Optimizer{
		graph: graph,
		stats: &storage.Statistics{}, // Would get from graph.GetStatistics()
	}
}

// Optimize optimizes an execution plan.
//
// It returns the plan it was given when a pass moved a FilterStep relative to
// the other steps. The unoptimised plan is always correct, and an optimised
// plan that runs a write before its WHERE destroys data, so the check costs a
// missed optimisation at worst. The log line names the violation so that the
// pass at fault is found rather than silently paid for on every query.
func (o *Optimizer) Optimize(plan *ExecutionPlan, query *Query) *ExecutionPlan {
	return o.OptimizeForTenant(plan, query, tenant.DefaultTenantID)
}

// OptimizeForTenant is Optimize for a plan that runs as tenantID. A pass that
// reads per-tenant state, such as whether a vector index exists and its
// distance metric, reads that tenant's state. The plan is then right only for
// that tenant: do not run it as another.
func (o *Optimizer) OptimizeForTenant(plan *ExecutionPlan, query *Query, tenantID string) *ExecutionPlan {
	result := o.runPasses(plan, query, tenantID)
	if err := filterOrderViolation(plan, result); err != nil {
		log.Printf("WARNING: query optimizer broke the filter order, running the unoptimized plan: %v", err)
		return plan
	}
	return result
}

// runPasses applies each optimization pass in order and returns the raw result,
// unchecked. Tests call it to see what the passes did before any guard ran.
func (o *Optimizer) runPasses(plan *ExecutionPlan, query *Query, tenantID string) *ExecutionPlan {
	// Vector search optimization runs first — it can replace the scan strategy
	result := o.applyVectorSearchOptimization(plan, query, tenantID)
	result = o.applyIndexSelection(result, query)
	result = o.applyFilterPushdown(result, query)
	result = o.applyJoinOrdering(result, query)
	result = o.applyEarlyTermination(result, query)
	for _, pass := range o.extraPasses {
		result = pass(result, query)
	}

	return result
}

// applyIndexSelection chooses optimal indexes for property lookups
func (o *Optimizer) applyIndexSelection(plan *ExecutionPlan, query *Query) *ExecutionPlan {
	optimized := &ExecutionPlan{Steps: make([]ExecutionStep, 0)}

	for _, step := range plan.Steps {
		switch s := step.(type) {
		case *MatchStep:
			optimizedStep := o.optimizeMatchWithIndex(s, query)
			optimized.Steps = append(optimized.Steps, optimizedStep)
		default:
			// OptionalMatchStep and others pass through without index optimization
			optimized.Steps = append(optimized.Steps, step)
		}
	}

	return optimized
}

// optimizeMatchWithIndex optimizes a match step to use indexes when available
func (o *Optimizer) optimizeMatchWithIndex(match *MatchStep, query *Query) ExecutionStep {
	// Check if there's a WHERE clause with indexable conditions
	if query.Where == nil {
		return match
	}

	// Try to extract equality conditions from WHERE clause
	indexInfo := o.extractIndexableCondition(query.Where.Expression)
	if indexInfo == nil {
		return match
	}

	indexType, exists := o.graph.PropertyIndexType(indexInfo.propertyKey)
	if !exists {
		return match
	}

	node, ok := indexReplaceableNode(match.match)
	if !ok {
		return match
	}

	// Verify the property access matches the variable in the match pattern
	if indexInfo.variable != node.Variable {
		return match // Property is on a different variable
	}

	// The index refuses a value of another type and holds no node whose value
	// has another type, so such a value must take the scan to get the same rows.
	storageValue, ok := convertToStorageValueForIndex(indexInfo.value)
	if !ok || storageValue.Type != indexType {
		return match
	}

	return newIndexLookupStep(indexInfo.propertyKey, storageValue, node.Variable, node.Labels)
}

// indexReplaceableNode returns the node pattern that an IndexLookupStep may
// stand in for, and false when the MATCH needs more than that step can do.
//
// IndexLookupStep binds exactly one variable to the nodes the index returns
// and filters them by label. It does not expand relationships, bind a second
// node or pattern, or check an inline property map. Replacing a MatchStep that
// needs any of those changes the query's rows, and the index must never do
// that: it is an access path, not a semantics change.
func indexReplaceableNode(match *MatchClause) (*NodePattern, bool) {
	if match == nil || len(match.Patterns) != 1 {
		return nil, false
	}
	pattern := match.Patterns[0]
	if len(pattern.Nodes) != 1 || len(pattern.Relationships) != 0 {
		return nil, false
	}
	// An inline map is refused outright rather than checked against WHERE:
	// the scan is still correct, and a partial check is how this went wrong.
	node := pattern.Nodes[0]
	if len(node.Properties) != 0 {
		return nil, false
	}
	return node, true
}

// indexableCondition holds info about an indexable WHERE condition
type indexableCondition struct {
	variable    string // e.g., "n" from n.name
	propertyKey string // e.g., "name"
	value       any    // the literal value to match
}

// extractIndexableCondition tries to extract an equality condition that can use an index
func (o *Optimizer) extractIndexableCondition(expr Expression) *indexableCondition {
	if expr == nil {
		return nil
	}

	// Handle binary expressions
	binExpr, ok := expr.(*BinaryExpression)
	if !ok {
		return nil
	}

	// For AND expressions, try to extract from either side
	if binExpr.Operator == "AND" {
		if left := o.extractIndexableCondition(binExpr.Left); left != nil {
			return left
		}
		return o.extractIndexableCondition(binExpr.Right)
	}

	// Only handle equality for index lookups
	if binExpr.Operator != "=" {
		return nil
	}

	// Check if left is PropertyExpression and right is LiteralExpression
	propExpr, propOk := binExpr.Left.(*PropertyExpression)
	litExpr, litOk := binExpr.Right.(*LiteralExpression)

	if propOk && litOk {
		return &indexableCondition{
			variable:    propExpr.Variable,
			propertyKey: propExpr.Property,
			value:       litExpr.Value,
		}
	}

	// Also check the reverse: literal = property
	litExpr, litOk = binExpr.Left.(*LiteralExpression)
	propExpr, propOk = binExpr.Right.(*PropertyExpression)

	if propOk && litOk {
		return &indexableCondition{
			variable:    propExpr.Variable,
			propertyKey: propExpr.Property,
			value:       litExpr.Value,
		}
	}

	return nil
}

// convertToStorageValueForIndex converts a Go value to storage.Value for index lookup
func convertToStorageValueForIndex(val any) (storage.Value, bool) {
	switch v := val.(type) {
	case string:
		return storage.StringValue(v), true
	case int:
		return storage.IntValue(int64(v)), true
	case int64:
		return storage.IntValue(v), true
	case float64:
		return storage.FloatValue(v), true
	case bool:
		return storage.BoolValue(v), true
	default:
		return storage.Value{}, false
	}
}

// vectorCondition holds extracted info from a vector.similarity predicate in WHERE
type vectorCondition struct {
	variable       string  // e.g., "c"
	propertyName   string  // e.g., "embedding"
	threshold      float64 // e.g., 0.8
	queryParamName string  // e.g., "query_embedding" (from $query_embedding)
}

// applyVectorSearchOptimization detects vector.similarity conditions in WHERE
// and inserts a VectorSearchStep before the MatchStep for the target variable.
// The index and its metric are tenantID's: vector indexes are per tenant.
func (o *Optimizer) applyVectorSearchOptimization(plan *ExecutionPlan, query *Query, tenantID string) *ExecutionPlan {
	if query.Where == nil || o.hasVectorIndex == nil || o.vectorSearch == nil {
		return plan
	}

	vc := o.extractVectorCondition(query.Where.Expression)
	if vc == nil {
		return plan
	}

	// Verify that a vector index exists for this property
	if !o.hasVectorIndex(tenantID, vc.propertyName) {
		return plan
	}

	// Determine labels from MATCH pattern for the variable
	var labels []string
	if query.Match != nil {
		for _, pattern := range query.Match.Patterns {
			for _, node := range pattern.Nodes {
				if node.Variable == vc.variable {
					labels = node.Labels
					break
				}
			}
		}
	}

	// Determine k from LIMIT (default 100, or LIMIT*10 for margin)
	k := 100
	if query.Limit != nil && *query.Limit > 0 {
		k = *query.Limit * 10
		if k < 100 {
			k = 100
		}
	}

	// Determine distance metric from the graph's vector index
	distanceMetric := "cosine"
	if metric, err := o.graph.GetVectorIndexMetricForTenant(tenantID, vc.propertyName); err == nil {
		distanceMetric = string(metric)
	}

	vectorStep := &VectorSearchStep{
		variable:             vc.variable,
		propertyName:         vc.propertyName,
		threshold:            vc.threshold,
		labels:               labels,
		queryVectorParamName: vc.queryParamName,
		searchFn:             o.vectorSearch,
		similarityFn:         o.similarityFn,
		getNodeFn:            o.getNodeFn,
		k:                    k,
		ef:                   50,
		distanceMetric:       distanceMetric,
	}

	// Insert VectorSearchStep before the MatchStep
	optimized := &ExecutionPlan{Steps: make([]ExecutionStep, 0, len(plan.Steps)+1)}
	optimized.Steps = append(optimized.Steps, vectorStep)
	optimized.Steps = append(optimized.Steps, plan.Steps...)

	return optimized
}

// extractVectorCondition walks an expression tree to find vector.similarity predicates.
// Returns nil if no vector condition is found.
func (o *Optimizer) extractVectorCondition(expr Expression) *vectorCondition {
	if expr == nil {
		return nil
	}

	binExpr, ok := expr.(*BinaryExpression)
	if !ok {
		return nil
	}

	// For AND expressions, try both sides recursively
	if binExpr.Operator == "AND" {
		if left := o.extractVectorCondition(binExpr.Left); left != nil {
			return left
		}
		return o.extractVectorCondition(binExpr.Right)
	}

	// Look for: vector.similarity(...) > threshold  or  >= threshold
	if binExpr.Operator != ">" && binExpr.Operator != ">=" {
		return nil
	}

	funcExpr, ok := binExpr.Left.(*FunctionCallExpression)
	if !ok || funcExpr.Name != "vector.similarity" {
		return nil
	}

	litExpr, ok := binExpr.Right.(*LiteralExpression)
	if !ok {
		return nil
	}

	threshold, ok := litExpr.Value.(float64)
	if !ok {
		return nil
	}

	// Extract arguments: vector.similarity(variable.property, $param)
	if len(funcExpr.Args) < 2 {
		return nil
	}

	propExpr, ok := funcExpr.Args[0].(*PropertyExpression)
	if !ok {
		return nil
	}

	// Second argument should be a parameter expression
	var queryParamName string
	if paramExpr, ok := funcExpr.Args[1].(*ParameterExpression); ok {
		queryParamName = paramExpr.Name
	}

	return &vectorCondition{
		variable:       propExpr.Variable,
		propertyName:   propExpr.Property,
		threshold:      threshold,
		queryParamName: queryParamName,
	}
}

// applyFilterPushdown keeps every step in the order buildExecutionPlan gave it,
// with one exception: it lifts a FilterStep above a ReturnStep that directly
// precedes it.
//
// buildExecutionPlan already puts the FilterStep directly after the MatchStep,
// which is as early as a filter can run, so the plans it makes need no push.
// The exception serves a hand-made plan that puts the filter after the RETURN;
// TestFilterPushdown builds one. A ReturnStep changes no row, so the lift
// cannot change the answer.
//
// The pass once moved every filter to just after the first *MatchStep, and to
// the end of the plan when it found none. That was wrong the moment
// applyIndexSelection replaced the MatchStep with an IndexLookupStep: the
// filters went after the write step, and
// `MATCH (p) WHERE p.pid = 1 AND p.k > 5 DELETE p` deleted a node the WHERE
// rejects. The rule holds for every access step, so the pass names none. Do not
// reorder here without filterOrderViolation accepting the result.
func (o *Optimizer) applyFilterPushdown(plan *ExecutionPlan, query *Query) *ExecutionPlan {
	if !hasFilterAfterRowNeutralStep(plan.Steps) {
		return plan
	}

	steps := append([]ExecutionStep(nil), plan.Steps...)
	for i, step := range steps {
		if _, ok := step.(*FilterStep); !ok {
			continue
		}
		for j := i; j > 0 && isRowNeutral(steps[j-1]); j-- {
			steps[j-1], steps[j] = steps[j], steps[j-1]
		}
	}
	return &ExecutionPlan{Steps: steps}
}

func hasFilterAfterRowNeutralStep(steps []ExecutionStep) bool {
	for i := 1; i < len(steps); i++ {
		if _, ok := steps[i].(*FilterStep); ok && isRowNeutral(steps[i-1]) {
			return true
		}
	}
	return false
}

// applyJoinOrdering reorders joins to start with most selective
func (o *Optimizer) applyJoinOrdering(plan *ExecutionPlan, query *Query) *ExecutionPlan {
	// For multi-pattern matches, start with most selective patterns
	// Example: MATCH (a:Person {age: 30}), (b:Person)
	// Should process (a) first as it's more selective

	// This requires cardinality estimation
	// For now, return plan as-is
	return plan
}

// applyEarlyTermination adds LIMIT pushdown where possible
func (o *Optimizer) applyEarlyTermination(plan *ExecutionPlan, query *Query) *ExecutionPlan {
	if query.Limit == nil {
		return plan
	}

	// If query has LIMIT and no ORDER BY, we can terminate early
	// This is already handled in ReturnStep, so no changes needed
	return plan
}

// estimateCardinality estimates result cardinality for a pattern
func (o *Optimizer) estimateCardinality(pattern *MatchClause) int {
	// Estimate number of results for a match pattern
	if pattern == nil || len(pattern.Patterns) == 0 {
		return 1000
	}

	// For now, estimate based on label if available
	firstPattern := pattern.Patterns[0]
	if len(firstPattern.Nodes) > 0 && len(firstPattern.Nodes[0].Labels) > 0 {
		label := firstPattern.Nodes[0].Labels[0]
		// Get actual count from graph statistics
		labelNodes, err := o.graph.FindNodesByLabelAcrossTenants(label)
		if err == nil {
			return len(labelNodes)
		}
	}

	// Default estimation
	return 1000
}

// EstimateCost estimates the cost of executing a match pattern
func (o *Optimizer) EstimateCost(pattern *MatchClause) float64 {
	if pattern == nil || len(pattern.Patterns) == 0 {
		return 1000.0
	}

	// Basic cost model: primarily based on cardinality
	cardinality := float64(o.estimateCardinality(pattern))

	// Add cost multipliers for complexity
	cost := cardinality

	firstPattern := pattern.Patterns[0]

	// Add cost for relationships (joins are expensive)
	if len(firstPattern.Relationships) > 0 {
		cost *= float64(len(firstPattern.Relationships) + 1)
	}

	// Add cost for property filters (if properties are specified in pattern)
	if len(firstPattern.Nodes) > 0 && len(firstPattern.Nodes[0].Properties) > 0 {
		// Property filters reduce cardinality but add filtering cost
		cost *= 0.5 // Assume 50% selectivity on average
	}

	return cost
}

// OptimizationHint provides hints about potential optimizations
type OptimizationHint struct {
	Type          string // "index_available", "filter_early", "join_reorder"
	Description   string
	EstimatedGain float64 // Estimated speedup multiplier
}

// AnalyzeQuery analyzes a query and suggests optimizations
func (o *Optimizer) AnalyzeQuery(query *Query) []OptimizationHint {
	hints := make([]OptimizationHint, 0)

	// Check for missing indexes
	if query.Where != nil {
		// Would analyze WHERE clause for property filters
		// and check if indexes exist
		hints = append(hints, OptimizationHint{
			Type:          "index_available",
			Description:   "Consider creating index on frequently filtered properties",
			EstimatedGain: 10.0,
		})
	}

	// Check for suboptimal join order
	if query.Match != nil {
		// Would analyze match patterns
		hints = append(hints, OptimizationHint{
			Type:          "join_reorder",
			Description:   "Start with most selective pattern",
			EstimatedGain: 2.0,
		})
	}

	return hints
}

// QueryStatistics tracks query execution statistics
type QueryStatistics struct {
	QueryText          string
	ExecutionCount     int
	TotalExecutionTime int64 // microseconds
	AvgExecutionTime   int64
	LastOptimized      bool
}

// QueryCache caches compiled/optimized queries
type QueryCache struct {
	cache map[string]*ExecutionPlan
	stats map[string]*QueryStatistics
}

// NewQueryCache creates a new query cache
func NewQueryCache() *QueryCache {
	return &QueryCache{
		cache: make(map[string]*ExecutionPlan),
		stats: make(map[string]*QueryStatistics),
	}
}

// Get retrieves a cached plan
func (qc *QueryCache) Get(queryText string) (*ExecutionPlan, bool) {
	plan, ok := qc.cache[queryText]
	return plan, ok
}

// Put stores a plan in cache
func (qc *QueryCache) Put(queryText string, plan *ExecutionPlan) {
	qc.cache[queryText] = plan
}

// RecordExecution records query execution statistics
func (qc *QueryCache) RecordExecution(queryText string, executionTimeMicros int64, optimized bool) {
	stats, exists := qc.stats[queryText]
	if !exists {
		stats = &QueryStatistics{
			QueryText: queryText,
		}
		qc.stats[queryText] = stats
	}

	stats.ExecutionCount++
	stats.TotalExecutionTime += executionTimeMicros
	stats.AvgExecutionTime = stats.TotalExecutionTime / int64(stats.ExecutionCount)
	stats.LastOptimized = optimized
}

// GetTopQueries returns most frequently executed queries
func (qc *QueryCache) GetTopQueries(limit int) []*QueryStatistics {
	allStats := make([]*QueryStatistics, 0, len(qc.stats))
	for _, stat := range qc.stats {
		allStats = append(allStats, stat)
	}

	// Sort by execution count (descending)
	// Simple selection for top N
	if limit > len(allStats) {
		limit = len(allStats)
	}

	result := make([]*QueryStatistics, 0, limit)
	for i := 0; i < limit && i < len(allStats); i++ {
		maxIdx := i
		for j := i + 1; j < len(allStats); j++ {
			if allStats[j].ExecutionCount > allStats[maxIdx].ExecutionCount {
				maxIdx = j
			}
		}
		if maxIdx != i {
			allStats[i], allStats[maxIdx] = allStats[maxIdx], allStats[i]
		}
		result = append(result, allStats[i])
	}

	return result
}
