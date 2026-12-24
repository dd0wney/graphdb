package query

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The parser kept an aggregate argument only when it was a property or a
// variable. Any other argument was parsed and dropped, so sum(1) was 0,
// collect(1) was [], count(null) counted every row, and an operator in the
// argument was a syntax error.

func newAggArgGraph(t *testing.T) *Executor {
	t.Helper()
	_, ex := newGroupingGraph(t)
	mustRun(t, ex, "CREATE (:P {v: 10, g: 'a'})")
	mustRun(t, ex, "CREATE (:P {v: 20, g: 'a'})")
	mustRun(t, ex, "CREATE (:P {v: 30, g: 'b'})")
	mustRun(t, ex, "CREATE (:Q {w: 1})")
	return ex
}

func TestAggregateArgument_AnyExpression(t *testing.T) {
	ex := newAggArgGraph(t)
	ones := []any{int64(1), int64(1), int64(1)}
	cases := []struct {
		arg  string
		want any
	}{
		// The forms that already worked.
		{"sum(p.v)", int64(60)},
		{"sum((p.v))", int64(60)},
		{"count(p)", 3},
		{"count(p.nosuch)", 0},
		// A literal.
		{"collect(1)", ones},
		{"sum(1)", int64(3)},
		{"count(1)", 3},
		{"count(null)", 0},
		{"collect(null)", []any{}},
		{"max('x')", "x"},
		// Arithmetic.
		{"sum(p.v * 2)", int64(120)},
		{"max(p.v + 1)", int64(31)},
		{"min(-p.v)", int64(-30)},
		{"count(p.nosuch + 1)", 0},
		// A function call and CASE.
		{"avg(abs(p.v))", float64(20)},
		{"sum(size(p.g))", int64(3)},
		{"sum(CASE WHEN p.v > 10 THEN 1 ELSE 0 END)", int64(2)},
		{"count(CASE WHEN p.v > 10 THEN 1 END)", 2},
		// A predicate: null is not counted, false is.
		{"count(p.v > 10)", 3},
		{"count(p.nosuch > 10)", 0},
	}
	for _, tc := range cases {
		t.Run(tc.arg, func(t *testing.T) {
			rows := runRows(t, ex, "MATCH (p:P) RETURN "+tc.arg+" AS r")

			if len(rows) != 1 || !reflect.DeepEqual(rows[0]["r"], tc.want) {
				t.Errorf("%s = %#v, want one row with %#v", tc.arg, rows, tc.want)
			}
		})
	}
}

func TestAggregateArgument_NoMatchedRows(t *testing.T) {
	ex := newAggArgGraph(t)

	rows := runRows(t, ex, "MATCH (p:NoSuch) RETURN sum(p.v * 2) AS s, count(1) AS c, collect(1) AS l")

	want := map[string]any{"s": 0, "c": 0, "l": []any{}}
	if len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
		t.Errorf("rows = %#v, want one row %#v", rows, want)
	}
}

func TestAggregateArgument_PerGroup(t *testing.T) {
	ex := newAggArgGraph(t)
	want := []string{"map[g:a s:60]", "map[g:b s:60]"}

	for _, q := range []string{
		"MATCH (p:P) RETURN p.g AS g, sum(p.v * 2) AS s",
		"MATCH (p:P) WITH p.g AS g, sum(p.v * 2) AS s RETURN g AS g, s AS s",
	} {
		if got := rowStrings(runRows(t, ex, q)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s\n got %v\nwant %v", q, got, want)
		}
	}
}

// WITH refused these arguments, because the value was lost in the parser.
func TestAggregateArgument_With(t *testing.T) {
	ex := newAggArgGraph(t)

	rows := runRows(t, ex,
		"MATCH (p:P) WITH count(1) AS c, collect(1) AS xs, max(p.v + 1) AS m WHERE c > 2 RETURN c AS c, xs AS xs, m AS m")

	want := map[string]any{"c": int64(3), "xs": []any{int64(1), int64(1), int64(1)}, "m": int64(31)}
	if len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
		t.Errorf("rows = %#v, want one row %#v", rows, want)
	}
}

func TestAggregateArgument_Parameter(t *testing.T) {
	ex := newAggArgGraph(t)
	params := map[string]any{"n": int64(5), "none": nil}

	for _, q := range []string{
		"MATCH (p:P) RETURN sum($n) AS s, sum(p.v * $n) AS m, count($none) AS z",
		"MATCH (p:P) WITH sum($n) AS s, sum(p.v * $n) AS m, count($none) AS z RETURN s AS s, m AS m, z AS z",
	} {
		rs, err := ex.ExecuteWithParams(parseCallInput(t, q), params)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := rowStrings(rs.Rows); !reflect.DeepEqual(got, []string{"map[m:300 s:15 z:0]"}) {
			t.Errorf("%s: rows = %v, want s 15, m 300, z 0", q, got)
		}
	}
}

// sum(m.v) read a property of a node or a relationship only, so it was 0 for a
// map, where RETURN m.v gives the value.
func TestAggregateArgument_MapValue(t *testing.T) {
	ex := newAggArgGraph(t)

	rows := runRows(t, ex, "MATCH (p:P) WITH properties(p) AS m RETURN sum(m.v) AS s, count(m.nosuch) AS c")

	if len(rows) != 1 || rows[0]["s"] != int64(60) || rows[0]["c"] != 0 {
		t.Errorf("rows = %#v, want s 60 and c 0", rows)
	}
}

func TestAggregateArgument_UnwoundParameterRows(t *testing.T) {
	ex := newAggArgGraph(t)
	params := map[string]any{"rows": []any{
		map[string]any{"v": int64(1)}, map[string]any{"v": int64(2)}, map[string]any{"v": nil},
	}}

	rs, err := ex.ExecuteWithParams(parseCallInput(t, "UNWIND $rows AS r RETURN sum(r.v) AS s, count(r.v) AS c"), params)
	if err != nil {
		t.Fatal(err)
	}

	if len(rs.Rows) != 1 || rs.Rows[0]["s"] != int64(3) || rs.Rows[0]["c"] != 2 {
		t.Errorf("rows = %#v, want s 3 and c 2", rs.Rows)
	}
}

// With one name for every expression argument, two aggregates share a column
// and the row holds only the second value.
func TestAggregateArgument_ColumnNames(t *testing.T) {
	ex := newAggArgGraph(t)
	cases := []struct {
		items string
		want  []string
	}{
		{"sum(p.v), count(p)", []string{"SUM(p.v)", "COUNT(p)"}},
		{"sum(p.v * 2), sum(p.v*3)", []string{"SUM(p.v * 2)", "SUM(p.v*3)"}},
		{"sum(1), sum(2)", []string{"SUM(1)", "SUM(2)"}},
		{"collect(g), collect('g'), collect($g)", []string{"COLLECT(g)", "COLLECT('g')", "COLLECT($g)"}},
		{`collect("it's"), collect('it"s')`, []string{`COLLECT('it\'s')`, `COLLECT('it"s')`}},
		{"max(abs(p.v))", []string{"MAX(abs(p.v))"}},
		{`collect("a'b" = g)`, []string{`COLLECT('a\'b' = g)`}},
		{`collect('a\'b'=g)`, []string{`COLLECT('a\'b'=g)`}},
		{`collect('été'), collect('é' = g)`, []string{`COLLECT('été')`, `COLLECT('é' = g)`}},
	}
	for _, tc := range cases {
		t.Run(tc.items, func(t *testing.T) {
			q := parseCallInput(t, "MATCH (p:P) WITH p, p.g AS g RETURN "+tc.items)
			rs, err := ex.ExecuteWithParams(q, map[string]any{"g": "z"})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rs.Columns, tc.want) {
				t.Errorf("columns = %q, want %q", rs.Columns, tc.want)
			}
			for _, col := range tc.want {
				if _, ok := rs.Rows[0][col]; !ok {
					t.Errorf("row %v has no value under %q", rs.Rows[0], col)
				}
			}
		})
	}
}

// The argument was dropped before any check could read it, so an unbound name
// or an unknown function in it gave an answer.
func TestAggregateArgument_ChecksReachTheArgument(t *testing.T) {
	ex := newAggArgGraph(t)
	cases := []struct{ arg, want string }{
		{"sum(q.v * 2)", "undefined variable: q"},
		{"count(toLower(q.v))", "undefined variable: q"},
		{"count(nosuchfn(p.v))", "unknown function: nosuchfn()"},
		{"sum(count(p))", "unknown function: count()"},
		{"sum(size(collect(p)))", "unknown function: collect()"},
	}
	for _, tc := range cases {
		for _, tail := range []string{"RETURN %s AS r", "WITH %s AS r RETURN r AS r"} {
			q := "MATCH (p:P) " + fmt.Sprintf(tail, tc.arg)
			t.Run(q, func(t *testing.T) {
				_, err := ex.Execute(parseCallInput(t, q))

				var refusal *RefusalError
				if !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("err = %v (%T), want a refusal with %q", err, err, tc.want)
				}
			})
		}
	}
}

func TestAggregateArgument_MissingParameterIsRefused(t *testing.T) {
	ex := newAggArgGraph(t)

	_, err := ex.ExecuteWithParams(parseCallInput(t, "MATCH (p:P) RETURN sum($nosuch) AS r"), map[string]any{"n": 1})

	if err == nil || !strings.Contains(err.Error(), "nosuch") {
		t.Errorf("err = %v, want an error that names the parameter", err)
	}
}

// sum(p) is refused because a node has no value to add. An expression can give
// a node too, and the answer must not become 0.
func TestAggregateArgument_EntityFromExpressionIsRefused(t *testing.T) {
	ex := newAggArgGraph(t)

	for _, q := range []string{
		"MATCH (p:P) RETURN sum(CASE WHEN p.v > 0 THEN p END) AS r",
		"MATCH (p:P) RETURN p.g AS g, max(CASE WHEN p.v > 0 THEN p END) AS r",
		"MATCH (p:P) WITH min(CASE WHEN p.v > 0 THEN p END) AS r RETURN r AS r",
	} {
		_, err := ex.Execute(parseCallInput(t, q))
		if err == nil || !strings.Contains(err.Error(), "a node or relationship has no value to aggregate") {
			t.Errorf("%s: err = %v, want a refusal of the node", q, err)
		}
	}
}

// Text that is not one whole argument stays a syntax error.
func TestAggregateArgument_StillSyntaxErrors(t *testing.T) {
	for _, arg := range []string{"sum()", "sum(p.v, 2)", "sum(p.v 2)", "sum(p.v *)", "sum(p.v"} {
		toks, err := NewLexer("MATCH (p:P) RETURN " + arg).Tokenize()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewParser(toks).Parse(); err == nil {
			t.Errorf("%s parsed, want a syntax error", arg)
		}
	}
}

// RETURN p.v / 0 is refused. An aggregate over it must be refused too: a row
// left out in silence would make the total wrong.
func TestAggregateArgument_ErrorInARowFailsTheQuery(t *testing.T) {
	ex := newAggArgGraph(t)

	for _, q := range []string{
		"MATCH (p:P) RETURN sum(60 / (p.v - 20)) AS r",
		"MATCH (p:P) RETURN p.g AS g, sum(60 / (p.v - 20)) AS r",
		"MATCH (p:P) WITH sum(60 / (p.v - 20)) AS r RETURN r AS r",
	} {
		_, err := ex.Execute(parseCallInput(t, q))

		var refusal *RefusalError
		if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "division by zero") {
			t.Errorf("%s: err = %v (%T), want the division by zero refusal", q, err, err)
		}
	}
}
