package query

// AST (Abstract Syntax Tree) represents a parsed query

// Query represents a complete query statement
type Query struct {
	Match           *MatchClause
	Where           *WhereClause
	Return          *ReturnClause
	Create          *CreateClause
	Delete          *DeleteClause
	Set             *SetClause
	Remove          *RemoveClause
	Unwind          *UnwindClause
	Merges          []*MergeClause // in text order; each runs on the rows the one before it left
	With            *WithClause
	OptionalMatches []*OptionalMatchClause
	Union           *UnionClause
	UnionNext       *Query // For UNION chaining
	Next            *Query // For WITH chaining
	Call            *CallClause
	// Limit is nil when the query has no LIMIT. LIMIT 0 is valid and keeps no
	// row, so 0 cannot also mean "absent" (the same rule as WithClause.Limit).
	Limit   *int
	Skip    int
	Explain bool
	Profile bool

	// InitialBindings are injected by WITH clause chaining
	InitialBindings []*BindingSet
}

// MatchClause represents a MATCH pattern
type MatchClause struct {
	Patterns []*Pattern
}

// Pattern represents a graph pattern to match
type Pattern struct {
	Nodes         []*NodePattern
	Relationships []*RelationshipPattern
}

// NodePattern represents a node in a pattern
type NodePattern struct {
	Variable   string
	Labels     []string
	Properties map[string]any
}

// RelationshipPattern represents a relationship in a pattern
type RelationshipPattern struct {
	Variable   string
	Type       string
	Direction  Direction
	Properties map[string]any
	From       *NodePattern
	To         *NodePattern
	MinHops    int // For variable-length paths
	MaxHops    int
}

// Direction represents relationship direction
type Direction int

const (
	DirectionOutgoing Direction = iota
	DirectionIncoming
	DirectionBoth
)

func (d Direction) String() string {
	switch d {
	case DirectionOutgoing:
		return "->"
	case DirectionIncoming:
		return "<-"
	case DirectionBoth:
		return "-"
	default:
		return "?"
	}
}

// WhereClause represents filtering conditions
type WhereClause struct {
	Expression Expression
}

// ReturnClause represents what to return
type ReturnClause struct {
	Items     []*ReturnItem
	Distinct  bool
	OrderBy   []*OrderByItem
	GroupBy   []*PropertyExpression
	Ascending bool
}

// ReturnItem represents a single return item
type ReturnItem struct {
	Expression *PropertyExpression
	ValueExpr  Expression // Broader type for function calls; if non-nil, takes precedence
	Alias      string
	Aggregate  string // COUNT, SUM, AVG, MIN, MAX, COLLECT; its argument is Expression or ValueExpr
	argText    string // the aggregate argument as written, for the column name
}

// OrderByItem represents ordering specification
type OrderByItem struct {
	Expression *PropertyExpression
	ValueExpr  Expression // broader expression (takes precedence when non-nil)
	Ascending  bool
}

// CreateClause represents node/relationship creation
type CreateClause struct {
	Patterns []*Pattern
}

// DeleteClause represents deletion
type DeleteClause struct {
	Variables []string
	Detach    bool // DETACH DELETE removes relationships too
}

// SetClause represents property updates
type SetClause struct {
	Assignments []*Assignment
}

// Assignment represents a property assignment
type Assignment struct {
	Variable  string
	Property  string
	Value     any        // literal value (used when ValueExpr is nil)
	ValueExpr Expression // expression RHS (takes precedence over Value when non-nil)
}

// UnwindClause represents an UNWIND operation
type UnwindClause struct {
	Expression Expression
	Alias      string
}

// CallClause represents a procedure call (e.g. CALL algo.shortestPath(...))
type CallClause struct {
	ProcedureName string
	Arguments     []Expression
	YieldItems    []string // Variables to bind from result
}

// MergeClause represents a MERGE operation (match-or-create)
type MergeClause struct {
	Pattern  *Pattern
	OnMatch  *SetClause
	OnCreate *SetClause
}

// WithClause represents a WITH projection between query segments
type WithClause struct {
	Items []*ReturnItem
	Where *WhereClause
	// Skip and Limit are nil when absent. A LIMIT of 0 is valid and keeps no
	// row, so a plain int could not tell it from "no LIMIT".
	Skip  *int
	Limit *int
}

// ParameterRef represents a parameter reference in property maps ({name: $name})
type ParameterRef struct {
	Name string // "name" from $name
}

// RowExprRef is a pattern property value that reads a row variable, such as
// {id: item.id} after UNWIND ... WITH item. A *ParameterRef is the same for
// every row and the executor resolves it once, before the query runs. This
// value differs for each row, so each step that reads a pattern map calculates
// it against that row's bindings (resolveRowProps).
type RowExprRef struct {
	Expr Expression
}

// UnionClause represents a UNION between query segments
type UnionClause struct {
	All bool // true = UNION ALL (keep duplicates), false = UNION (deduplicate)
}

// OptionalMatchClause represents an OPTIONAL MATCH pattern with left-outer-join semantics
type OptionalMatchClause struct {
	Patterns []*Pattern
	Where    *WhereClause // WHERE scoped to this optional match
}

// RemoveClause represents property or label removal
type RemoveClause struct {
	Items []*RemoveItem
}

// RemoveItem represents a single property or label to remove
type RemoveItem struct {
	Variable string
	Property string // non-empty for property removal
}
