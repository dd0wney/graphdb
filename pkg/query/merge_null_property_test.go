package query

import (
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// openCypher refuses a MERGE whose property value is null: a node with a null
// key cannot be found again, so each run would add another. A row expression
// was already refused; a literal null and a null parameter were not. CREATE
// with a null property value stores no property, where graphdb stored a null.

func nodesWithLabel(t *testing.T, ex *Executor, label string) []*storage.Node {
	t.Helper()
	nodes, err := ex.graph.FindNodesByLabelAcrossTenants(label)
	if err != nil {
		t.Fatal(err)
	}
	return nodes
}

func edgesWithType(t *testing.T, ex *Executor, typ string) int {
	t.Helper()
	edges, err := ex.graph.FindEdgesByTypeAcrossTenants(typ)
	if err != nil {
		t.Fatal(err)
	}
	return len(edges)
}

func TestMergeNullPropertyRefused(t *testing.T) {
	cases := []struct {
		name   string
		q      string
		params map[string]any
	}{
		{"node literal null", `MERGE (n:L {id: null}) RETURN n`, nil},
		{"node null parameter", `MERGE (n:L {id: $p}) RETURN n`, map[string]any{"p": nil}},
		{"node null beside a value", `MERGE (n:L {k: 1, id: null}) RETURN n`, nil},
		{"relationship literal null", `MATCH (a:A), (b:B) MERGE (a)-[r:R {w: null}]->(b) RETURN r`, nil},
		{"relationship null parameter", `MATCH (a:A), (b:B) MERGE (a)-[r:R {w: $p}]->(b) RETURN r`, map[string]any{"p": nil}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ex := orderStore(t)
			_, err := runUnwind(t, ex, c.q, c.params)
			if err == nil || !strings.Contains(err.Error(), "null property value") {
				t.Errorf("%s: error = %v, want a refusal that names the null property value", c.q, err)
			}
			if n := len(nodesWithLabel(t, ex, "L")); n != 0 {
				t.Errorf("%s: %d :L nodes after the query, want 0 (no write)", c.q, n)
			}
			if n := edgesWithType(t, ex, "R"); n != 0 {
				t.Errorf("%s: %d :R edges after the query, want 0 (no write)", c.q, n)
			}
		})
	}
}

// Controls: a MERGE with no null still runs, once.
func TestMergeNonNullPropertyStillRuns(t *testing.T) {
	ex := orderStore(t)
	for range 2 {
		if _, err := runUnwind(t, ex, `MERGE (n:L {id: $p}) RETURN n`, map[string]any{"p": int64(7)}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(nodesWithLabel(t, ex, "L")); n != 1 {
		t.Errorf(":L nodes after two MERGEs = %d, want 1", n)
	}
	if _, err := runUnwind(t, ex, `MATCH (a:A), (b:B) MERGE (a)-[r:R {w: 1}]->(b) RETURN r`, nil); err != nil {
		t.Fatal(err)
	}
	if n := edgesWithType(t, ex, "R"); n != 1 {
		t.Errorf(":R edges = %d, want 1", n)
	}
}

func TestCreateNullPropertyStoresNone(t *testing.T) {
	cases := []struct {
		name   string
		q      string
		params map[string]any
	}{
		{"literal null", `CREATE (n:L {a: null, b: 1}) RETURN n`, nil},
		{"null parameter", `CREATE (n:L {a: $p, b: 1}) RETURN n`, map[string]any{"p": nil}},
		{"null row expression", `UNWIND [null] AS x CREATE (n:L {a: x, b: 1}) RETURN n`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ex := orderStore(t)
			if _, err := runUnwind(t, ex, c.q, c.params); err != nil {
				t.Fatalf("%s: %v", c.q, err)
			}
			nodes := nodesWithLabel(t, ex, "L")
			if len(nodes) != 1 {
				t.Fatalf("%s: %d :L nodes, want 1", c.q, len(nodes))
			}
			if v, ok := nodes[0].Properties["a"]; ok {
				t.Errorf("%s: property a stored as %v, want no property a", c.q, v)
			}
			if _, ok := nodes[0].Properties["b"]; !ok {
				t.Errorf("%s: property b missing; the non-null value must still be stored", c.q)
			}
		})
	}
}

// The same rule for a relationship: CREATE stores no null property on it.
func TestCreateNullRelationshipPropertyStoresNone(t *testing.T) {
	ex := orderStore(t)
	if _, err := runUnwind(t, ex, `MATCH (a:A), (b:B) CREATE (a)-[r:R {w: null, k: 1}]->(b) RETURN r`, nil); err != nil {
		t.Fatal(err)
	}
	edges, err := ex.graph.FindEdgesByTypeAcrossTenants("R")
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 1 {
		t.Fatalf(":R edges = %d, want 1", len(edges))
	}
	if v, ok := edges[0].Properties["w"]; ok {
		t.Errorf("property w stored as %v, want no property w", v)
	}
	if _, ok := edges[0].Properties["k"]; !ok {
		t.Error("property k missing; the non-null value must still be stored")
	}
}
