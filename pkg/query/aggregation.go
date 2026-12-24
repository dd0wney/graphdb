package query

import (
	"fmt"
	"strings"

	"github.com/dd0wney/graphdb/pkg/storage"
)

const (
	// nullPlaceholder represents null values in group keys
	nullPlaceholder = "<null>"
	// groupKeySeparator separates multiple group-by values in composite keys
	groupKeySeparator = "\x00"
)

// AggregationComputer handles aggregate function computation
type AggregationComputer struct{}

// ComputeAggregates computes all aggregate functions in the return clause
func (ac *AggregationComputer) ComputeAggregates(ctx *ExecutionContext, returnItems []*ReturnItem) (map[string]any, error) {
	result := make(map[string]any)

	for _, item := range returnItems {
		if item.Aggregate == "" {
			continue
		}

		columnName := buildColumnName(item)

		// Extract values from execution context
		values, err := ac.extractValues(ctx, item)
		if err != nil {
			return nil, err
		}
		if err := checkAggregateInput(item, values); err != nil {
			return nil, err
		}

		// Compute aggregate
		switch item.Aggregate {
		case "COUNT":
			result[columnName] = len(values)
		case "SUM":
			result[columnName] = ac.sum(values)
		case "AVG":
			result[columnName] = ac.avg(values)
		case "MIN":
			result[columnName] = ac.min(values)
		case "MAX":
			result[columnName] = ac.max(values)
		case "COLLECT":
			result[columnName] = ac.collect(values)
		default:
			result[columnName] = nil
		}
	}

	return result, nil
}

// extractValues evaluates the argument of an aggregate for each binding, with
// the evaluator that an expression in RETURN uses. Null is left out, because no
// aggregate counts or collects it.
func (ac *AggregationComputer) extractValues(ctx *ExecutionContext, item *ReturnItem) ([]any, error) {
	arg := item.expr()
	if arg == nil {
		// No argument means COUNT(*): every binding counts.
		return make([]any, len(ctx.results)), nil
	}

	values := make([]any, 0, len(ctx.results))
	for _, binding := range ctx.results {
		v, err := evalOperand(arg, binding.bindings)
		if err != nil {
			return nil, err
		}
		if !isNullValue(v) {
			values = append(values, v)
		}
	}
	return values, nil
}

// expr returns the expression of the item, which for an aggregate is its
// argument, or nil when it has none. ValueExpr takes precedence.
func (item *ReturnItem) expr() Expression {
	if item.ValueExpr != nil {
		return item.ValueExpr
	}
	if item.Expression != nil {
		return item.Expression
	}
	return nil // not item.Expression: a nil pointer in an interface is not nil
}

// argumentText is the argument of an aggregate as a column name shows it.
func (item *ReturnItem) argumentText() string {
	switch {
	case item.Expression != nil:
		return exprColumnName(item.Expression)
	case item.argText != "":
		return item.argText
	case item.ValueExpr != nil:
		return "<expr>" // an item that did not come from the parser
	default:
		return "*"
	}
}

// checkAggregateInput refuses sum, avg, min or max of a node or a
// relationship. They have no numeric value, and the helpers silently gave 0,
// null or an arbitrary entity; count and collect of an entity are defined.
func checkAggregateInput(item *ReturnItem, values []any) error {
	switch item.Aggregate {
	case "SUM", "AVG", "MIN", "MAX":
	default:
		return nil
	}
	for _, v := range values {
		switch v.(type) {
		case *storage.Node, *storage.Edge, []*storage.Edge:
			return fmt.Errorf("%s(%s): a node or relationship has no value to aggregate; aggregate one of its properties",
				strings.ToLower(item.Aggregate), item.argumentText())
		}
	}
	return nil
}

// ExtractValue extracts the actual value from storage.Value
func (ac *AggregationComputer) ExtractValue(val storage.Value) any {
	return extractStorageValue(val)
}

// hasAggregates checks if any return item has an aggregate function
func hasAggregates(returnItems []*ReturnItem) bool {
	for _, item := range returnItems {
		if item.Aggregate != "" {
			return true
		}
	}
	return false
}
