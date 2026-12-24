package query

import (
	"fmt"
	"strconv"
	"strings"
)

// parseMatch parses a MATCH clause
func (p *Parser) parseMatch() (*MatchClause, error) {
	if _, err := p.expect(TokenMatch); err != nil {
		return nil, err
	}

	patterns := make([]*Pattern, 0)

	// Parse comma-separated patterns
	for {
		pattern, err := p.parsePattern()
		if err != nil {
			return nil, err
		}
		patterns = append(patterns, pattern)

		if p.peek().Type != TokenComma {
			break
		}
		p.advance() // consume comma
	}

	return &MatchClause{Patterns: patterns}, nil
}

// parseWhere parses a WHERE clause
func (p *Parser) parseWhere() (*WhereClause, error) {
	if _, err := p.expect(TokenWhere); err != nil {
		return nil, err
	}

	expr, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	return &WhereClause{Expression: expr}, nil
}

// parseReturn parses a RETURN clause
func (p *Parser) parseReturn() (*ReturnClause, error) {
	if _, err := p.expect(TokenReturn); err != nil {
		return nil, err
	}

	returnClause := &ReturnClause{
		Items: make([]*ReturnItem, 0),
	}

	// DISTINCT (optional)
	if p.peek().Type == TokenDistinct {
		p.advance()
		returnClause.Distinct = true
	}

	// Parse return items
	for {
		item, err := p.parseReturnItem()
		if err != nil {
			return nil, err
		}
		returnClause.Items = append(returnClause.Items, item)

		if p.peek().Type != TokenComma {
			break
		}
		p.advance()
	}

	// GROUP BY (optional)
	if p.peek().Type == TokenGroup {
		p.advance() // consume GROUP
		if p.peek().Type != TokenOrderBy {
			return nil, syntaxErrorAt(p.peek(), "expected BY after GROUP")
		}
		p.advance() // consume BY

		// Parse group by expressions
		for {
			expr, err := p.parsePrimaryExpression()
			if err != nil {
				return nil, err
			}
			if propExpr, ok := expr.(*PropertyExpression); ok {
				returnClause.GroupBy = append(returnClause.GroupBy, propExpr)
			}

			if p.peek().Type != TokenComma {
				break
			}
			p.advance()
		}
	}

	// ORDER BY (optional)
	if p.peek().Type == TokenOrder {
		p.advance() // consume ORDER
		if p.peek().Type != TokenOrderBy {
			return nil, syntaxErrorAt(p.peek(), "expected BY after ORDER")
		}
		p.advance() // consume BY

		for {
			expr, err := p.parseExpression()
			if err != nil {
				return nil, err
			}

			item := &OrderByItem{Ascending: true}
			if propExpr, ok := expr.(*PropertyExpression); ok {
				item.Expression = propExpr
			} else {
				item.ValueExpr = expr
			}

			// Optional ASC/DESC
			if p.peek().Type == TokenAsc {
				p.advance()
				item.Ascending = true
			} else if p.peek().Type == TokenDesc {
				p.advance()
				item.Ascending = false
			}

			returnClause.OrderBy = append(returnClause.OrderBy, item)

			if p.peek().Type != TokenComma {
				break
			}
			p.advance()
		}
	}

	if err := checkGroupedOrderBy(returnClause); err != nil {
		return nil, err
	}
	return returnClause, nil
}

// checkGroupedOrderBy refuses an ORDER BY that names neither a result column
// nor a grouping key when the RETURN aggregates. After grouping, such an
// expression has no single value per row, and sorting by it was silently a
// no-op.
func checkGroupedOrderBy(rc *ReturnClause) error {
	if !hasAggregates(rc.Items) && len(rc.GroupBy) == 0 {
		return nil
	}
	for _, ob := range rc.OrderBy {
		if ob.Expression == nil || groupedOrderColumn(rc, ob.Expression) != "" {
			continue
		}
		return fmt.Errorf("ORDER BY %s after aggregation must name a RETURN column or a grouping key", exprColumnName(ob.Expression))
	}
	return nil
}

// groupedOrderColumn returns the result column an ORDER BY expression sorts
// grouped rows by: a column of that name, or the column of the grouping key
// written with the same expression.
func groupedOrderColumn(rc *ReturnClause, expr *PropertyExpression) string {
	name := exprColumnName(expr)
	for _, item := range rc.Items {
		if buildColumnName(item) == name {
			return name
		}
	}
	for _, item := range rc.Items {
		if item.Aggregate == "" && item.Expression != nil &&
			item.Expression.Variable == expr.Variable && item.Expression.Property == expr.Property {
			return buildColumnName(item)
		}
	}
	for _, g := range rc.GroupBy {
		if g.Variable == expr.Variable && g.Property == expr.Property {
			return name
		}
	}
	return ""
}

// isAggregateFunction checks if a name is a known aggregate function. Cypher
// function names are case-insensitive: count(n) is COUNT(n). Matching only the
// upper-case spelling made count(n) an ordinary per-row function call that
// returned null.
func isAggregateFunction(name string) bool {
	switch strings.ToUpper(name) {
	case "COUNT", "SUM", "AVG", "MIN", "MAX", "COLLECT":
		return true
	default:
		return false
	}
}

// setExpression stores a parsed expression. A property or a bare variable goes
// in Expression, which the result-building code reads, and any other form in
// ValueExpr. No form may be dropped: the static checks and the executor see
// only what the item holds.
func (item *ReturnItem) setExpression(expr Expression) {
	if propExpr, ok := expr.(*PropertyExpression); ok {
		item.Expression = propExpr
		return
	}
	item.ValueExpr = expr
}

// sourceText writes tokens back as query text, with one space where the query
// had white space. A token does not hold its quotes or its "$", so both are put
// back: without them collect(g), collect('g') and collect($g) get one name.
func sourceText(tokens []Token) string {
	var b strings.Builder
	for i, tok := range tokens {
		text := tok.Value
		switch tok.Type {
		case TokenString:
			text = "'" + stringEscaper.Replace(tok.Value) + "'"
		case TokenParameter:
			text = "$" + tok.Value
		}
		if i > 0 && tok.Pos > tokens[i-1].end {
			b.WriteByte(' ')
		}
		b.WriteString(text)
	}
	return b.String()
}

var stringEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

// parseReturnItem parses a single return item
func (p *Parser) parseReturnItem() (*ReturnItem, error) {
	item := &ReturnItem{}

	// Aggregate functions need special handling: COUNT(x), SUM(x), etc.
	// Detect: identifier + '(' where identifier is a known aggregate
	if p.peek().Type == TokenIdentifier && p.peekAhead(1).Type == TokenLeftParen && isAggregateFunction(p.peek().Value) {
		funcName := p.advance().Value // consume function name
		p.advance()                   // consume (

		start := p.pos
		expr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		item.setExpression(expr)
		item.argText = sourceText(p.tokens[start:p.pos])

		if _, err := p.expect(TokenRightParen); err != nil {
			return nil, err
		}

		item.Aggregate = strings.ToUpper(funcName)
	} else {
		// Everything else: delegate to parseExpression which handles
		// arithmetic, unary minus/NOT, IS NULL, function calls, properties, etc.
		expr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}

		item.setExpression(expr)
	}

	// AS alias (optional)
	if p.peek().Type == TokenAs {
		p.advance()
		aliasToken, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}
		item.Alias = aliasToken.Value
	}

	return item, nil
}

// parseCreate parses a CREATE clause
func (p *Parser) parseCreate() (*CreateClause, error) {
	if _, err := p.expect(TokenCreate); err != nil {
		return nil, err
	}

	patterns := make([]*Pattern, 0)

	for {
		pattern, err := p.parsePattern()
		if err != nil {
			return nil, err
		}
		patterns = append(patterns, pattern)

		if p.peek().Type != TokenComma {
			break
		}
		p.advance()
	}

	return &CreateClause{Patterns: patterns}, nil
}

// parseDelete parses a DELETE clause
func (p *Parser) parseDelete() (*DeleteClause, error) {
	deleteClause := &DeleteClause{
		Variables: make([]string, 0),
	}

	// DETACH DELETE (optional)
	if p.peek().Type == TokenDetach {
		p.advance()
		deleteClause.Detach = true
	}

	if _, err := p.expect(TokenDelete); err != nil {
		return nil, err
	}

	// Parse variables
	for {
		varToken, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}
		deleteClause.Variables = append(deleteClause.Variables, varToken.Value)

		if p.peek().Type != TokenComma {
			break
		}
		p.advance()
	}

	return deleteClause, nil
}

// parseSet parses a SET clause
func (p *Parser) parseSet() (*SetClause, error) {
	if _, err := p.expect(TokenSet); err != nil {
		return nil, err
	}

	setClause := &SetClause{
		Assignments: make([]*Assignment, 0),
	}

	for {
		// variable.property = value
		varToken, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokenDot); err != nil {
			return nil, err
		}
		propToken, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokenEquals); err != nil {
			return nil, err
		}

		expr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}

		assignment := &Assignment{
			Variable: varToken.Value,
			Property: propToken.Value,
		}
		// If the expression is a simple literal, store in Value for backward compat
		// A list that holds a parameter stays an expression: the value is the
		// binding of the row, known only at run time.
		if lit, ok := expr.(*LiteralExpression); ok && !containsParameterRef(lit.Value) {
			assignment.Value = lit.Value
		} else {
			assignment.ValueExpr = expr
		}
		setClause.Assignments = append(setClause.Assignments, assignment)

		if p.peek().Type != TokenComma {
			break
		}
		p.advance()
	}

	return setClause, nil
}

// parseRemove parses a REMOVE clause: REMOVE n.prop, m.prop
func (p *Parser) parseRemove() (*RemoveClause, error) {
	if _, err := p.expect(TokenRemove); err != nil {
		return nil, err
	}

	clause := &RemoveClause{
		Items: make([]*RemoveItem, 0),
	}

	for {
		varToken, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokenDot); err != nil {
			return nil, err
		}
		propToken, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}

		clause.Items = append(clause.Items, &RemoveItem{
			Variable: varToken.Value,
			Property: propToken.Value,
		})

		if p.peek().Type != TokenComma {
			break
		}
		p.advance()
	}

	return clause, nil
}

// parseFunctionCall parses a function call: name(arg1, arg2, ...)
func (p *Parser) parseFunctionCall(name string) (Expression, error) {
	if _, err := p.expect(TokenLeftParen); err != nil {
		return nil, err
	}

	args := make([]Expression, 0)

	// Handle empty argument list
	if p.peek().Type != TokenRightParen {
		for {
			arg, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			args = append(args, arg)

			if p.peek().Type != TokenComma {
				break
			}
			p.advance() // consume comma
		}
	}

	if _, err := p.expect(TokenRightParen); err != nil {
		return nil, syntaxErrorAt(p.peek(), "expected ) after function arguments")
	}

	return &FunctionCallExpression{
		Name: name,
		Args: args,
	}, nil
}

// parseWith parses a WITH clause: WITH items [WHERE ...]
func (p *Parser) parseWith() (*WithClause, error) {
	if _, err := p.expect(TokenWith); err != nil {
		return nil, err
	}

	withClause := &WithClause{
		Items: make([]*ReturnItem, 0),
	}

	// Parse WITH items (same format as RETURN items)
	for {
		item, err := p.parseReturnItem()
		if err != nil {
			return nil, err
		}
		withClause.Items = append(withClause.Items, item)

		if p.peek().Type != TokenComma {
			break
		}
		p.advance() // consume comma
	}

	// SKIP, then LIMIT. They belong to this WITH. Left unread they would start
	// the next segment, where only RETURN looks at them.
	if p.peek().Type == TokenSkip {
		skip, err := p.parseSkipLimitValue("SKIP")
		if err != nil {
			return nil, err
		}
		withClause.Skip = &skip
	}
	if p.peek().Type == TokenLimit {
		limit, err := p.parseSkipLimitValue("LIMIT")
		if err != nil {
			return nil, err
		}
		withClause.Limit = &limit
	}

	// Optional WHERE after WITH
	if p.peek().Type == TokenWhere {
		// openCypher writes WHERE after SKIP and LIMIT in a WITH. Whether it
		// filters before or after them is not confirmed from a local source,
		// and a wrong guess changes which rows a following write reaches.
		if withClause.Skip != nil || withClause.Limit != nil {
			return nil, syntaxErrorAt(p.peek(), "WHERE with SKIP or LIMIT after WITH is not supported yet: split the query with a second WITH")
		}
		where, err := p.parseWhere()
		if err != nil {
			return nil, err
		}
		withClause.Where = where
	}

	return withClause, nil
}

// parseSkipLimitValue consumes the SKIP or LIMIT keyword and its number.
func (p *Parser) parseSkipLimitValue(name string) (int, error) {
	p.advance() // consume the keyword
	tok, err := p.expect(TokenNumber)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(tok.Value)
	if err != nil {
		return 0, syntaxErrorAt(tok, "invalid %s value: %s", name, tok.Value)
	}
	return n, nil
}

// parseMerge parses a MERGE clause with optional ON CREATE SET / ON MATCH SET
func (p *Parser) parseMerge() (*MergeClause, error) {
	if _, err := p.expect(TokenMerge); err != nil {
		return nil, err
	}

	pattern, err := p.parsePattern()
	if err != nil {
		return nil, err
	}

	merge := &MergeClause{Pattern: pattern}

	// Parse optional ON CREATE SET and ON MATCH SET (in any order)
	for p.peek().Type == TokenOn {
		p.advance() // consume ON

		next := p.peek()
		switch next.Type {
		case TokenCreate:
			p.advance() // consume CREATE
			setClause, err := p.parseSet()
			if err != nil {
				return nil, err
			}
			merge.OnCreate = setClause

		case TokenMatch:
			p.advance() // consume MATCH
			setClause, err := p.parseSet()
			if err != nil {
				return nil, err
			}
			merge.OnMatch = setClause

		default:
			return nil, syntaxErrorAt(next, "expected CREATE or MATCH after ON, got %s", describeToken(next))
		}
	}

	return merge, nil
}

// parseUnwind parses an UNWIND clause: UNWIND expr AS alias
func (p *Parser) parseUnwind() (*UnwindClause, error) {
	if _, err := p.expect(TokenUnwind); err != nil {
		return nil, err
	}

	// Any expression: a property, a list literal, a parameter or a function
	// call. AS is a keyword token, so the expression parser stops before it.
	expr, err := p.parseExpression()
	if err != nil {
		return nil, err
	}

	if _, err := p.expect(TokenAs); err != nil {
		return nil, syntaxErrorAt(p.peek(), "expected AS after UNWIND expression")
	}

	aliasToken, err := p.expect(TokenIdentifier)
	if err != nil {
		return nil, syntaxErrorAt(p.peek(), "expected alias after UNWIND ... AS")
	}

	return &UnwindClause{
		Expression: expr,
		Alias:      aliasToken.Value,
	}, nil
}

// parseCall parses a CALL clause: CALL procedure(args) YIELD items
func (p *Parser) parseCall() (*CallClause, error) {
	if _, err := p.expect(TokenCall); err != nil {
		return nil, err
	}

	// Procedure name (can be multiple parts joined by dots, e.g. algo.shortestPath)
	var procName strings.Builder
	for {
		token, err := p.expect(TokenIdentifier)
		if err != nil {
			return nil, err
		}
		procName.WriteString(token.Value)

		if p.peek().Type == TokenDot {
			p.advance()
			procName.WriteString(".")
		} else {
			break
		}
	}

	call := &CallClause{
		ProcedureName: procName.String(),
	}

	// Arguments
	if p.peek().Type == TokenLeftParen {
		p.advance()
		for p.peek().Type != TokenRightParen && !p.isAtEnd() {
			arg, err := p.parseExpression()
			if err != nil {
				return nil, err
			}
			call.Arguments = append(call.Arguments, arg)

			if p.peek().Type == TokenComma {
				p.advance()
			}
		}
		if _, err := p.expect(TokenRightParen); err != nil {
			return nil, err
		}
	}

	// YIELD (optional)
	if p.peek().Type == TokenYield {
		p.advance()
		for {
			item, err := p.expect(TokenIdentifier)
			if err != nil {
				return nil, err
			}
			call.YieldItems = append(call.YieldItems, item.Value)

			if p.peek().Type != TokenComma {
				break
			}
			p.advance()
		}
	}

	return call, nil
}
