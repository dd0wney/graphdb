package query

import (
	"fmt"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// matchNode matches a single node pattern against the graph and binds each match.
func (ms *MatchStep) matchNode(ctx *ExecutionContext, nodePattern *NodePattern, existingBinding *BindingSet) ([]*BindingSet, error) {
	nodes, err := ms.matchingNodes(ctx, nodePattern, existingBinding)
	if err != nil {
		return nil, err
	}
	results := make([]*BindingSet, 0, len(nodes))
	for _, node := range nodes {
		results = append(results, ms.bindNode(existingBinding, nodePattern, node))
	}
	return results, nil
}

// matchingNodes returns the nodes that match nodePattern for this row.
// If the variable is already bound in existingBinding, only validates that the
// bound node matches labels/properties (avoids re-scanning all nodes).
//
// It returns nodes and not bindings because a binding set cannot carry a node
// that has no variable, and a path needs its start node either way.
func (ms *MatchStep) matchingNodes(ctx *ExecutionContext, nodePattern *NodePattern, existingBinding *BindingSet) ([]*storage.Node, error) {
	// If the variable is already bound, validate the bound node instead of scanning
	if nodePattern.Variable != "" {
		existing, ok := existingBinding.bindings[nodePattern.Variable]
		if ok && existing == nil {
			return nil, nil // bound to null: a pattern on it matches nothing
		}
		if node, isNode := existing.(*storage.Node); isNode {
			if !ms.nodeMatchesPattern(node, nodePattern) {
				return nil, nil
			}
			return []*storage.Node{node}, nil
		}
	}

	candidates, err := ms.candidateNodes(ctx)
	if err != nil {
		return nil, err
	}
	var matches []*storage.Node
	for _, node := range candidates {
		if ms.nodeMatchesPattern(node, nodePattern) {
			matches = append(matches, node)
		}
	}
	return matches, nil
}

// bindNode returns a copy of binding with node under the pattern's variable. An
// unnamed node adds no entry, so a query cannot read it.
func (ms *MatchStep) bindNode(binding *BindingSet, nodePattern *NodePattern, node *storage.Node) *BindingSet {
	bound := ms.copyBinding(binding)
	if nodePattern.Variable != "" {
		bound.bindings[nodePattern.Variable] = node
	}
	return bound
}

// matchCartesianProduct handles matching multiple independent nodes (no relationships)
// Returns the cartesian product of all matching nodes.
// Limited by MaxCartesianProductResults to prevent memory exhaustion.
func (ms *MatchStep) matchCartesianProduct(ctx *ExecutionContext, pattern *Pattern, existingBinding *BindingSet) ([]*BindingSet, error) {
	// Start with the existing binding, or create an initial empty one
	results := []*BindingSet{existingBinding}
	if existingBinding == nil {
		results = []*BindingSet{{bindings: make(map[string]any)}}
	}

	// For each node pattern, match nodes and compute cartesian product
	for _, nodePattern := range pattern.Nodes {
		newResults := make([]*BindingSet, 0)

		// Create an empty binding for matchNode
		emptyBinding := &BindingSet{bindings: make(map[string]any)}

		// Match nodes for this pattern
		nodeMatches, err := ms.matchNode(ctx, nodePattern, emptyBinding)
		if err != nil {
			return nil, err
		}

		// Check if the product would exceed the limit
		expectedSize := len(results) * len(nodeMatches)
		if expectedSize > MaxCartesianProductResults {
			return nil, fmt.Errorf("cartesian product would produce %d results, exceeding limit of %d; consider adding relationship constraints or LIMIT clause",
				expectedSize, MaxCartesianProductResults)
		}

		// For each existing binding, combine with each matching node
		for _, existingResult := range results {
			for _, nodeMatch := range nodeMatches {
				// matchNode ran on an empty binding, so it did not see a
				// variable this row already binds; enforce it here.
				if boundToOther(existingResult, nodePattern.Variable, nodeMatch.bindings[nodePattern.Variable]) {
					continue
				}
				// Create new binding combining existing and new
				newBinding := ms.copyBinding(existingResult)

				// Add the node binding from nodeMatch
				if nodePattern.Variable != "" {
					newBinding.bindings[nodePattern.Variable] = nodeMatch.bindings[nodePattern.Variable]
				}

				newResults = append(newResults, newBinding)
			}
		}

		results = newResults
	}

	return results, nil
}
