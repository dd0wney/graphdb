package query

import (
	"context"
	"sort"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// A pattern whose FIRST node has no variable matched nothing. matchPath took
// the start node back out of the binding set by its variable, and an unnamed
// node has no entry there. An unnamed node anywhere else in the path worked,
// so the same question gave rows or none depending on the direction it was
// written in.

func TestAnonymousStartNode_SameRowsAsNamed(t *testing.T) {
	_, ex := newEmploymentGraph(t)
	mustRun(t, ex, "MATCH (a:Company {name: 'c1'}), (b:Company {name: 'c2'}) CREATE (a)-[:OWNS]->(b)")

	// named is the query with a variable on the start node that nothing reads:
	// the variable must not change the rows.
	cases := []struct {
		name, anonymous, named string
		rows                   int
	}{
		{"bare", "MATCH ()-[:WORKS_AT]->(c) RETURN c.name",
			"MATCH (x)-[:WORKS_AT]->(c) RETURN c.name", 3},
		{"every node unnamed", "MATCH ()-[r]->() RETURN type(r)",
			"MATCH (x)-[r]->() RETURN type(r)", 4},
		{"label", "MATCH (:Person)-[:WORKS_AT]->(c) RETURN c.name",
			"MATCH (x:Person)-[:WORKS_AT]->(c) RETURN c.name", 3},
		{"label that excludes", "MATCH (:Company)-[:WORKS_AT]->(c) RETURN c.name",
			"MATCH (x:Company)-[:WORKS_AT]->(c) RETURN c.name", 0},
		{"property map", "MATCH ({name: 'p3'})-[:WORKS_AT]->(c) RETURN c.name",
			"MATCH (x {name: 'p3'})-[:WORKS_AT]->(c) RETURN c.name", 1},
		{"incoming", "MATCH (:Company)<-[:WORKS_AT]-(p) RETURN p.name",
			"MATCH (x:Company)<-[:WORKS_AT]-(p) RETURN p.name", 3},
		{"undirected", "MATCH ()-[:WORKS_AT]-(n) RETURN n.name",
			"MATCH (x)-[:WORKS_AT]-(n) RETURN n.name", 6},
		{"two hops", "MATCH (:Person)-[:WORKS_AT]->(c)-[:OWNS]->(d) RETURN c.name, d.name",
			"MATCH (x:Person)-[:WORKS_AT]->(c)-[:OWNS]->(d) RETURN c.name, d.name", 2},
		{"variable length", "MATCH (:Person)-[:WORKS_AT*1..2]->(c) RETURN c.name",
			"MATCH (x:Person)-[:WORKS_AT*1..2]->(c) RETURN c.name", 3},
		{"target bound by an earlier pattern",
			"MATCH (c:Company {name: 'c1'}), ()-[:WORKS_AT]->(c) RETURN c.name",
			"MATCH (c:Company {name: 'c1'}), (x)-[:WORKS_AT]->(c) RETURN c.name", 2},
		{"second MATCH", "MATCH (c:Company) MATCH ()-[:WORKS_AT]->(c) RETURN c.name",
			"MATCH (c:Company) MATCH (x)-[:WORKS_AT]->(c) RETURN c.name", 3},
		{"aggregate", "MATCH ()-[r:WORKS_AT]->() RETURN count(r) AS n",
			"MATCH (x)-[r:WORKS_AT]->() RETURN count(r) AS n", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := sortedRows(t, ex, c.named)
			// Without this a fault in the named form would make two empty
			// answers look like agreement.
			if len(want) != c.rows {
				t.Fatalf("the named form gave %d rows, want %d: %v", len(want), c.rows, want)
			}
			assertRows(t, sortedRows(t, ex, c.anonymous), want...)
		})
	}
}

func TestAnonymousStartNode_CountsRelationships(t *testing.T) {
	_, ex := newEmploymentGraph(t)

	rows := runRows(t, ex, "MATCH ()-[r]->() RETURN count(r) AS n")

	if len(rows) != 1 || countOf(rows[0]["n"]) != 3 {
		t.Fatalf("rows = %v, want one row with n = 3", rows)
	}
}

func TestAnonymousStartNode_OptionalMatchFindsTheNeighbour(t *testing.T) {
	_, ex := newEmploymentGraph(t)

	got := sortedRows(t, ex,
		"MATCH (c:Company {name: 'c2'}) OPTIONAL MATCH (:Person)-[r:WORKS_AT]->(c) RETURN c.name, type(r) AS rel")

	assertRows(t, got, "map[c.name:c2 rel:WORKS_AT]")
}

// An unnamed node must not get an entry in the row, not even under the empty
// name: every later clause reads the row by name.
func TestAnonymousStartNode_BindsNoName(t *testing.T) {
	gs, _ := newEmploymentGraph(t)
	match := parseCallInput(t, "MATCH (:Person {name: 'p3'})-[r:WORKS_AT]->(c) RETURN c.name").Match
	ctx := &ExecutionContext{
		context:  context.Background(),
		graph:    gs,
		tenantID: storage.DefaultTenantID,
		results:  []*BindingSet{{bindings: map[string]any{}}},
	}

	if err := (&MatchStep{match: match}).Execute(ctx); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if len(ctx.results) != 1 {
		t.Fatalf("%d rows, want 1", len(ctx.results))
	}
	names := make([]string, 0, 2)
	for name := range ctx.results[0].bindings {
		names = append(names, name)
	}
	sort.Strings(names)
	assertRows(t, names, "c", "r")
}

func TestAnonymousStartNode_StaysInItsTenant(t *testing.T) {
	gs, ex := newEmploymentGraph(t)
	mk := func(name string) *storage.Node {
		n, err := gs.CreateNodeWithTenant("other", []string{"Person"},
			map[string]storage.Value{"name": storage.StringValue(name)})
		if err != nil {
			t.Fatalf("CreateNodeWithTenant: %v", err)
		}
		return n
	}
	a, b := mk("foreign-a"), mk("foreign-b")
	if _, err := gs.CreateEdgeWithTenant("other", a.ID, b.ID, "KNOWS", nil, 1); err != nil {
		t.Fatalf("CreateEdgeWithTenant: %v", err)
	}

	assertRows(t, sortedRows(t, ex, "MATCH ()-[:KNOWS]->(b) RETURN b.name"))
	// Zero hops returns the start node itself, so only the scan of the start
	// nodes keeps the foreign ones out here.
	assertRows(t, sortedRows(t, ex, "MATCH ()-[:KNOWS*0..1]->(b:Person) RETURN b.name"),
		"map[b.name:p1]", "map[b.name:p2]", "map[b.name:p3]")
}

// MERGE and DELETE read their match through the same code, so the fault also
// changed what they wrote: MERGE never found its own pattern and created it
// again on every run.
func TestAnonymousStartNode_MergeCreatesOnce(t *testing.T) {
	gs, ex := newEmploymentGraph(t)
	// wrote runs one MERGE and returns how many nodes and edges it added.
	wrote := func(team string) [2]uint64 {
		t.Helper()
		before := gs.GetStatistics()
		mustRun(t, ex, "MERGE (:Team {name: '"+team+"'})-[:PLAYS_IN]->(:League {name: 'l1'})")
		after := gs.GetStatistics()
		return [2]uint64{after.NodeCount - before.NodeCount, after.EdgeCount - before.EdgeCount}
	}

	for _, step := range []struct {
		team string
		want [2]uint64
	}{
		{"t1", [2]uint64{2, 1}}, // nothing to match yet
		{"t1", [2]uint64{0, 0}},
		{"t2", [2]uint64{2, 1}}, // another key must not match t1
	} {
		if got := wrote(step.team); got != step.want {
			t.Fatalf("MERGE %s wrote %v nodes and edges, want %v", step.team, got, step.want)
		}
	}
}

func TestAnonymousStartNode_MergeTakesOnMatch(t *testing.T) {
	_, ex := newEmploymentGraph(t)

	mustRun(t, ex, "MERGE (:Person {name: 'p3'})-[r:WORKS_AT]->(c:Company {name: 'c2'}) "+
		"ON CREATE SET c.how = 'created' ON MATCH SET c.how = 'matched'")

	assertRows(t, sortedRows(t, ex, "MATCH (c:Company {name: 'c2'}) RETURN c.how"), "map[c.how:matched]")
}

func TestAnonymousStartNode_CreateRunsForEachMatch(t *testing.T) {
	_, ex := newEmploymentGraph(t)

	mustRun(t, ex, "MATCH (:Person)-[:WORKS_AT]->(c) CREATE (:Log {at: c.name})")

	assertRows(t, sortedRows(t, ex, "MATCH (l:Log) RETURN l.at"),
		"map[l.at:c1]", "map[l.at:c1]", "map[l.at:c2]")
}

func TestAnonymousStartNode_DeleteRemovesTheEdges(t *testing.T) {
	_, ex := newEmploymentGraph(t)

	mustRun(t, ex, "MATCH (:Person)-[r:WORKS_AT]->(c:Company {name: 'c1'}) DELETE r")

	assertRows(t, sortedRows(t, ex, "MATCH (x)-[:WORKS_AT]->(c) RETURN c.name"), "map[c.name:c2]")
}
