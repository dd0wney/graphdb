package query

import (
	"slices"
)

// ExposureKind says in which form a result column can hold stored property
// values.
type ExposureKind int

const (
	// ExposesAnything is a value that can come from any property. It is the
	// zero value, so a column that this file does not know counts as this.
	ExposesAnything ExposureKind = iota
	// ExposesNothing is a value without a property value: a literal, a
	// parameter, a count, an ID, a label.
	ExposesNothing
	// ExposesEntity is a whole node or relationship.
	ExposesEntity
	// ExposesProperty is the unchanged value of the one property in
	// Exposure.Properties.
	ExposesProperty
	// ExposesPropertyMap is the map that properties(n) returns.
	ExposesPropertyMap
	// ExposesDerived is a value calculated from the properties in
	// Exposure.Properties.
	ExposesDerived
)

// Exposure says which stored property values one result column can hold.
type Exposure struct {
	Kind       ExposureKind
	Properties []string // sorted, no duplicates
	// ListDepth counts the lists around the value, as collect() makes them.
	ListDepth int
}

var (
	noExposure     = Exposure{Kind: ExposesNothing}
	entityExposure = Exposure{Kind: ExposesEntity}
)

// ColumnExposures returns, for each key of the result rows, the property values
// that it can hold. columns are the columns of the result. It reads only the
// query text, so a caller that must hide a property can treat the result after
// the query ran, and the rows, their order and their groups stay the same.
//
// The answer can name too much and never too little. A row key that is not in
// the map has the zero Exposure: it can hold anything.
func ColumnExposures(q *Query, columns []string) map[string]Exposure {
	result := queryExposures(q, exposureScope{similarity: similarityExposure(q)})
	out := exposuresByName{}
	for i, name := range columns {
		out.add(name, result.at(i))
	}
	for name, e := range result.hidden {
		out.add(name, e)
	}
	return out
}

// resultExposures describes the columns of a query by position, because UNION
// joins its parts by position.
type resultExposures struct {
	names   []string // of the columns, when the text names them
	columns []Exposure
	// others is for a position that is not in columns: a query without RETURN
	// has columns that its text does not name.
	others Exposure
	// hidden is for row keys that are not columns.
	hidden exposuresByName
}

func (r resultExposures) at(position int) Exposure {
	if position < len(r.columns) {
		return r.columns[position]
	}
	return r.others
}

type exposuresByName map[string]Exposure

// add merges, because two values with one name share a key and either can win.
func (m exposuresByName) add(name string, e Exposure) {
	if known, ok := m[name]; ok {
		e = mergeExposures(known, e)
	}
	m[name] = e
}

// exposureScope holds the variables of one query segment.
type exposureScope struct {
	variables exposuresByName
	// others is for a name that is not in variables: a CALL without YIELD
	// binds columns that the text does not name.
	others Exposure
	// similarity is for n.similarity_score, which is not a stored property: a
	// vector search calculates it. It is the same for each segment of a query.
	similarity Exposure
}

func (s exposureScope) of(name string) Exposure {
	if e, ok := s.variables[name]; ok {
		return e
	}
	return s.others
}

func queryExposures(q *Query, scope exposureScope) resultExposures {
	if q.UnionNext != nil {
		first := *q
		first.Union, first.UnionNext = nil, nil
		return unionExposures(queryExposures(&first, scope), queryExposures(q.UnionNext, exposureScope{similarity: scope.similarity}))
	}
	if explainsOnly(q) {
		return resultExposures{others: noExposure} // the steps of the plan
	}

	scope = bindVariables(q, scope)
	if q.With != nil && q.Next != nil {
		next := exposureScope{variables: exposuresByName{}, similarity: scope.similarity}
		for _, item := range q.With.Items {
			if name := withKeyName(item); name != "" {
				next.variables.add(name, itemExposure(item, scope))
			}
		}
		return queryExposures(q.Next, next)
	}

	if q.Return != nil {
		return returnExposures(q.Return, scope)
	}
	if q.Call != nil && !hasWriteClause(q) {
		return callResultExposures(q, scope)
	}
	return resultExposures{others: noExposure} // the number of changed rows
}

// callResultExposures describes the result of a CALL that no RETURN follows. Its
// columns are the variables of the CALL as the last clause left them. Only an
// UNWIND can bind one again: a CALL refuses a name that is already bound, and a
// write clause gives a different result.
func callResultExposures(q *Query, scope exposureScope) resultExposures {
	out := resultExposures{names: q.Call.YieldItems, others: scope.others, hidden: scope.variables}
	for _, name := range q.Call.YieldItems {
		out.columns = append(out.columns, scope.of(name))
	}
	if q.Unwind != nil {
		// Without YIELD the position of that column is not in the text.
		out.others = mergeExposures(out.others, scope.of(q.Unwind.Alias))
	}
	return out
}

// unionExposures puts the values of the second part under the names of the
// first, by position. Two columns of the first with one name are one row key.
func unionExposures(first, second resultExposures) resultExposures {
	out := resultExposures{
		names:  first.names,
		others: mergeExposures(first.others, second.others),
		hidden: first.hidden,
	}
	for i := range max(len(first.columns), len(second.columns)) {
		out.columns = append(out.columns, mergeExposures(first.at(i), second.at(i)))
	}
	byName := exposuresByName{}
	for i, name := range out.names {
		byName.add(name, out.columns[i])
	}
	for i, name := range out.names {
		out.columns[i] = byName[name]
	}
	return out
}

func returnExposures(r *ReturnClause, scope exposureScope) resultExposures {
	byName := exposuresByName{}
	for _, item := range r.Items {
		byName.add(buildColumnName(item), itemExposure(item, scope))
	}
	// A GROUP BY expression is in the row under its own name, also when it is
	// not a column.
	for _, expr := range r.GroupBy {
		byName.add(exprColumnName(expr), expressionExposure(expr, scope))
	}
	out := resultExposures{others: noExposure, hidden: byName}
	for _, item := range r.Items {
		name := buildColumnName(item)
		out.names = append(out.names, name)
		out.columns = append(out.columns, byName[name])
	}
	return out
}

// bindVariables adds the variables of this segment in the order in which the
// executor binds them. A name that is bound twice can hold either value.
func bindVariables(q *Query, incoming exposureScope) exposureScope {
	scope := exposureScope{variables: exposuresByName{}, others: incoming.others, similarity: incoming.similarity}
	for name, e := range incoming.variables {
		scope.variables.add(name, e)
	}
	if q.Match != nil {
		bindEntities(scope, q.Match.Patterns)
	}
	for _, om := range q.OptionalMatches {
		bindEntities(scope, om.Patterns)
	}
	if q.Call != nil {
		e := callExposure(q.Call, scope)
		for _, name := range q.Call.YieldItems {
			scope.variables.add(name, e)
		}
		if len(q.Call.YieldItems) == 0 {
			scope.others = e
		}
	}
	for _, m := range q.Merges {
		if m.Pattern != nil {
			bindEntities(scope, []*Pattern{m.Pattern})
		}
	}
	if q.Unwind != nil {
		scope.variables.add(q.Unwind.Alias, elementExposure(expressionExposure(q.Unwind.Expression, scope)))
	}
	if q.Create != nil {
		bindEntities(scope, q.Create.Patterns)
	}
	return scope
}

func bindEntities(scope exposureScope, patterns []*Pattern) {
	for _, p := range patterns {
		for _, node := range p.Nodes {
			scope.variables.add(node.Variable, entityExposure)
		}
		for _, rel := range p.Relationships {
			e := entityExposure
			if isVariableLengthRel(rel) {
				e.ListDepth = 1
			}
			scope.variables.add(rel.Variable, e)
		}
	}
}

// callExposure returns the exposure of each column of a procedure. The built-in
// procedures return IDs and numbers, but an argument can come back as an ID.
func callExposure(call *CallClause, scope exposureScope) Exposure {
	inputs := make([]Exposure, len(call.Arguments))
	for i, arg := range call.Arguments {
		inputs[i] = expressionExposure(arg, scope)
	}
	switch call.ProcedureName {
	case "algo.shortestPath", "algo.kHop", "algo.nodeSimilarity", "algo.linkPrediction", "algo.pageRank",
		"algo.detectCycles", "algo.scc", "algo.labelPropagation", "algo.connectedComponents",
		"algo.betweennessCentrality":
		return derivedExposure(inputs...)
	default:
		return Exposure{} // it reads a property, or another package registered it
	}
}

// itemExposure returns the exposure of a RETURN or WITH item.
func itemExposure(item *ReturnItem, scope exposureScope) Exposure {
	e := expressionExposure(item.expr(), scope)
	switch item.Aggregate {
	case "", "MIN", "MAX":
		return e // one of the values, unchanged
	case "COUNT":
		return noExposure
	case "COLLECT":
		if e.Kind == ExposesProperty || e.Kind == ExposesPropertyMap || e.Kind == ExposesEntity {
			e.ListDepth++
		}
		return e
	default:
		return derivedExposure(e)
	}
}

func expressionExposure(expr Expression, scope exposureScope) Exposure {
	switch e := expr.(type) {
	case nil, *LiteralExpression, *ParameterExpression:
		return noExposure
	case *PropertyExpression:
		return propertyExposure(e, scope)
	case *FunctionCallExpression:
		return functionExposure(e, scope)
	case *UnaryExpression:
		return derivedExposure(expressionExposure(e.Operand, scope))
	case *ArithmeticExpression:
		return derivedExposure(expressionExposure(e.Left, scope), expressionExposure(e.Right, scope))
	case *BinaryExpression:
		return comparisonExposure(e, scope)
	case *CaseExpression:
		return caseExposure(e, scope)
	default:
		return Exposure{}
	}
}

func propertyExposure(e *PropertyExpression, scope exposureScope) Exposure {
	holder := scope.of(e.Variable)
	if e.Property == "" {
		return holder
	}
	property := storedProperty(e.Property)
	if e.Property == similarityScoreProperty {
		property = mergeExposures(property, scope.similarity)
	}
	switch holder.Kind {
	case ExposesNothing:
		return noExposure // a key of a map that the caller supplied
	case ExposesEntity, ExposesPropertyMap:
		return property
	default:
		return derivedExposure(holder, property) // a key inside a stored map
	}
}

func storedProperty(name string) Exposure {
	return Exposure{Kind: ExposesProperty, Properties: []string{name}}
}

// similarityExposure returns the exposure of n.similarity_score: it is
// calculated from the vector property that the query searches, and the score
// against a unit vector is one component of that vector.
func similarityExposure(q *Query) Exposure {
	var vectors []Exposure
	walkQueryExpressions(q, func(_ string, expr Expression) {
		call, isCall := expr.(*FunctionCallExpression)
		if !isCall || call.Name != "vector.similarity" {
			return
		}
		for _, arg := range call.Args {
			if p, isProperty := arg.(*PropertyExpression); isProperty && p.Property != "" {
				vectors = append(vectors, storedProperty(p.Property))
			}
		}
	})
	return derivedExposure(vectors...)
}

// functionExposure treats a result as derived from every argument. The
// exceptions read a node or a relationship and return no property value, or
// return its properties by name.
func functionExposure(e *FunctionCallExpression, scope exposureScope) Exposure {
	args := make([]Exposure, len(e.Args))
	for i, arg := range e.Args {
		args[i] = expressionExposure(arg, scope)
	}
	switch e.Name {
	case "id", "type", "labels", "keys":
		return noExposure
	case "properties":
		return Exposure{Kind: ExposesPropertyMap}
	case "size", "length":
		if len(args) == 1 && args[0].ListDepth > 0 {
			return noExposure // it counts the items, as COUNT does
		}
	}
	return derivedExposure(args...)
}

// comparisonExposure covers the operators with a boolean result. A comparison
// of two nodes compares their IDs, and keys(n) shows already if a property
// exists.
func comparisonExposure(e *BinaryExpression, scope exposureScope) Exposure {
	if e.Operator == "IS NULL" || e.Operator == "IS NOT NULL" {
		return noExposure
	}
	var operands []Exposure
	for _, operand := range []Expression{e.Left, e.Right} {
		if o := expressionExposure(operand, scope); o.Kind != ExposesEntity {
			operands = append(operands, o)
		}
	}
	return derivedExposure(operands...)
}

// caseExposure merges the results of the branches. A condition on a property
// makes the choice of the branch itself derived from it.
func caseExposure(e *CaseExpression, scope exposureScope) Exposure {
	conditions := []Exposure{expressionExposure(e.Operand, scope)}
	result := expressionExposure(e.ElseResult, scope)
	for _, when := range e.WhenClauses {
		conditions = append(conditions, expressionExposure(when.Condition, scope))
		result = mergeExposures(result, expressionExposure(when.Result, scope))
	}
	// A node as a condition or as the operand is compared, not shown.
	conditions = slices.DeleteFunc(conditions, func(c Exposure) bool { return c.Kind == ExposesEntity })
	condition := derivedExposure(conditions...)
	if condition.Kind == ExposesNothing {
		return result
	}
	return derivedExposure(condition, result)
}

// elementExposure returns the exposure of one element, for UNWIND.
func elementExposure(list Exposure) Exposure {
	switch {
	case list.ListDepth > 0:
		list.ListDepth--
		return list
	case list.Kind == ExposesNothing || list.Kind == ExposesEntity:
		return list
	default:
		return derivedExposure(list) // a part of a stored list
	}
}

// mergeExposures returns the exposure of a value that comes from a or from b.
func mergeExposures(a, b Exposure) Exposure {
	switch {
	case a.Kind == ExposesNothing:
		return b
	case b.Kind == ExposesNothing || a.equal(b):
		return a
	default:
		return derivedExposure(a, b)
	}
}

// derivedExposure returns the exposure of a value calculated from the inputs.
func derivedExposure(inputs ...Exposure) Exposure {
	out := Exposure{Kind: ExposesDerived}
	for _, in := range inputs {
		switch in.Kind {
		case ExposesNothing:
		case ExposesProperty, ExposesDerived:
			out.Properties = append(out.Properties, in.Properties...)
		default: // the text of a node holds all of its properties
			return Exposure{}
		}
	}
	if len(out.Properties) == 0 {
		return noExposure
	}
	slices.Sort(out.Properties)
	out.Properties = slices.Compact(out.Properties)
	return out
}

func (e Exposure) equal(other Exposure) bool {
	return e.Kind == other.Kind && e.ListDepth == other.ListDepth && slices.Equal(e.Properties, other.Properties)
}
