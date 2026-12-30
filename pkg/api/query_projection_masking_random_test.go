package api

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/masking"
)

// queryGenerator builds read queries that move a property value around. The
// names come from a small pool that includes the columns of the procedures, so
// that two clauses often bind the same name: that is where a check that reads
// only the query text goes wrong.
type queryGenerator struct {
	*rand.Rand
	bound []string // names that the clauses so far have bound
}

var generatedNames = []string{"x", "y", "totalReachable", "byHop", "score", "path"}

func (g *queryGenerator) pick(options ...string) string { return options[g.Intn(len(options))] }

func (g *queryGenerator) name() string { return g.pick(generatedNames...) }

// bind returns name after it is added to the names in scope.
func (g *queryGenerator) bind(name string) string {
	g.bound = append(g.bound, name)
	return name
}

func (g *queryGenerator) expression(depth int) string {
	v := g.pick(g.bound...)
	if depth == 0 {
		return g.pick(v, v, v+".ssn", v+".ssn", v+".salary", v+".name", "properties("+v+")", "1")
	}
	inner := g.expression(depth - 1)
	return g.pick(
		inner, inner,
		"toString("+inner+")",
		"toUpper("+inner+")",
		"'' + "+inner,
		"0 + "+inner,
		"CASE WHEN true THEN "+inner+" ELSE "+g.expression(depth-1)+" END",
		"CASE WHEN "+inner+" IS NULL THEN 1 ELSE "+inner+" END",
		inner+" = "+g.expression(depth-1),
		"size("+inner+")",
	)
}

func (g *queryGenerator) item() string {
	e := g.expression(g.Intn(3))
	if g.Intn(3) == 0 {
		e = g.pick("COLLECT", "MIN", "MAX", "COUNT", "SUM") + "(" + e + ")"
	}
	return e
}

// segment returns the clauses between two WITH clauses.
func (g *queryGenerator) segment() string {
	var clauses []string
	if len(g.bound) == 0 || g.Intn(3) == 0 {
		clauses = append(clauses, g.pick(
			"MATCH ("+g.bind("p")+":Person)",
			"MATCH (a:Person)-["+g.bind("r")+":KNOWS]->("+g.bind("p")+":Person)",
			"MATCH ("+g.bind("p")+":Person)-["+g.bind("r")+":KNOWS*1..2]->(b:Person)",
		))
	}
	if g.Intn(3) == 0 {
		switch g.Intn(4) {
		case 0:
			clauses = append(clauses, "CALL algo.kHop(1, 1)")
			g.bind("totalReachable")
		case 1:
			clauses = append(clauses, "CALL algo.kHop(1, 1) YIELD "+g.bind("totalReachable")+", "+g.bind("byHop"))
		case 2:
			clauses = append(clauses, "CALL algo.nodeSimilarity(1, 2) YIELD "+g.bind("score"))
		case 3:
			clauses = append(clauses, "CALL algo.shortestPath("+g.expression(0)+", 1) YIELD "+g.bind("path"))
		}
	}
	if g.Intn(3) == 0 {
		e := g.expression(g.Intn(2))
		clauses = append(clauses, "UNWIND "+e+" AS "+g.bind(g.name()))
	}
	return strings.Join(clauses, " ")
}

func (g *queryGenerator) part() string {
	g.bound = nil
	query := g.segment()
	for g.Intn(3) == 0 {
		items := []string{}
		names := []string{}
		for range 1 + g.Intn(2) {
			e, name := g.item(), g.name()
			items = append(items, e+" AS "+name)
			names = append(names, name)
		}
		g.bound = names
		query += " WITH " + strings.Join(items, ", ") + " " + g.segment()
	}
	if strings.Contains(query, "CALL") && g.Intn(2) == 0 {
		return query // a CALL can end a query
	}
	items := []string{}
	for range 1 + g.Intn(3) {
		item := g.item()
		if g.Intn(3) > 0 {
			item += " AS " + g.name()
		}
		items = append(items, item)
	}
	return query + " RETURN " + g.pick("", "", "DISTINCT ") + strings.Join(items, ", ")
}

func (g *queryGenerator) query() string {
	query := g.part()
	for g.Intn(4) == 0 {
		query += g.pick(" UNION ", " UNION ALL ") + g.part()
	}
	return query
}

// The check reads the query text and must know every way in which a value moves
// from a node to a column. The list of queries in the test above holds the ways
// that somebody thought of; this one looks for the others.
func TestMasking_Query_RandomQueriesShowNoMaskedValue(t *testing.T) {
	const queries = 20000
	server, token := newMaskedQueryServer(t)
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{
		"ssn": masking.StrategyRedact, "salary": masking.StrategyRedact,
	}})
	handler := server.requireAuth(server.withTenant(http.HandlerFunc(server.handleQuery)))
	secrets := append(leakedForms(secretSSN), fmt.Sprint(secretSalary))

	g := &queryGenerator{Rand: rand.New(rand.NewSource(1))}
	answered, redacted, leaks := 0, 0, 0
	for i := range queries {
		query := g.query()
		reqBody, err := json.Marshal(QueryRequest{Query: query})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(string(reqBody)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		body := rr.Body.String()
		if rr.Code == http.StatusOK && !strings.Contains(body, `"count":0`) {
			answered++
			if strings.Contains(body, "REDACTED") {
				redacted++
			}
		}
		for _, secret := range secrets {
			if strings.Contains(body, secret) {
				t.Errorf("query %d shows %q: %s\n  %.300s", i, secret, query, body)
				leaks++
				break
			}
		}
		if leaks == 5 {
			t.Fatal("stopped after 5 leaks")
		}
	}
	t.Logf("%d queries, %d with rows, %d with a redacted value", queries, answered, redacted)
	// Without this a generator that builds only refused queries would pass.
	if answered < queries/4 || redacted < queries/10 {
		t.Errorf("only %d of %d queries gave rows and %d a redacted value: the test proves too little", answered, queries, redacted)
	}
}
