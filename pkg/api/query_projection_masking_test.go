package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/vector"
)

const (
	secretSSN    = "123-45-6789"
	secretSalary = 918273
)

// newMaskedQueryServer returns a server with two people and one link in
// tenant-a, and a function that runs a query there. The policy is not set yet.
func newMaskedQueryServer(t *testing.T) (*Server, string) {
	t.Helper()
	server, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	seedComplianceTestTenants(t, server)
	var ids []uint64
	for _, name := range []string{"Aoife", "Brian"} {
		ids = append(ids, seedMaskingNode(t, server, "tenant-a", "Person", map[string]storage.Value{
			"name":   storage.StringValue(name),
			"ssn":    storage.StringValue(secretSSN),
			"salary": storage.IntValue(secretSalary),
		}))
	}
	if _, err := server.graph.CreateEdgeWithTenant("tenant-a", ids[0], ids[1], "KNOWS",
		map[string]storage.Value{"ssn": storage.StringValue(secretSSN)}, 1); err != nil {
		t.Fatalf("create link: %v", err)
	}
	admin, err := server.userStore.CreateUser("root", "RootPassword123!", auth.RoleAdmin)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := server.jwtManager.GenerateTokenWithTenant(admin.ID, admin.Username, admin.Role, "tenant-a")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return server, token
}

func setMaskingPolicy(t *testing.T, s *Server, token string, policy maskingPolicyRequest) {
	t.Helper()
	if code, body := callMaskingPolicySet(t, s, token, "", policy); code != http.StatusOK {
		t.Fatalf("set policy: status %d, body %v", code, body)
	}
}

// maskedQuery runs a query as tenant-a and returns the body and its rows.
func maskedQuery(t *testing.T, s *Server, token, query string) (string, []map[string]any) {
	t.Helper()
	return maskedQueryWith(t, s, token, query, nil)
}

func maskedQueryWith(t *testing.T, s *Server, token, query string, parameters map[string]any) (string, []map[string]any) {
	t.Helper()
	reqBody, err := json.Marshal(QueryRequest{Query: query, Parameters: parameters})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(string(reqBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	s.requireAuth(s.withTenant(http.HandlerFunc(s.handleQuery))).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s: status %d, body %s", query, rr.Code, rr.Body.String())
	}
	var resp QueryResponse
	body := rr.Body.String()
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("%s: decode: %v", query, err)
	}
	if len(resp.Rows) == 0 {
		t.Fatalf("%s: no rows, so the test proves nothing", query)
	}
	return body, resp.Rows
}

// leakedForms returns the forms in which the two secrets can reach a response:
// clear, in base64, and as the decimal bytes that fmt prints for a node.
func leakedForms() []string {
	forms := []string{secretSSN, fmt.Sprint(secretSalary)}
	for _, stored := range [][]byte{[]byte(secretSSN), storage.IntValue(secretSalary).Data} {
		forms = append(forms, base64.StdEncoding.EncodeToString(stored), strings.Trim(fmt.Sprintf("%d", stored), "[]"))
	}
	return forms
}

// A masked value must not reach the response, whichever expression reads it.
func TestMasking_Query_NoProjectionShowsAMaskedValue(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{
		"ssn": masking.StrategyFull, "salary": masking.StrategyRedact,
	}})

	queries := []string{
		"MATCH (p:Person) RETURN p",
		"MATCH (p:Person) RETURN p.ssn",
		"MATCH (p:Person) RETURN p.ssn AS name",
		"MATCH (p:Person) RETURN p.salary",
		"MATCH (p:Person) RETURN DISTINCT p.ssn",
		"MATCH (a:Person)-[r:KNOWS]->(b:Person) RETURN r.ssn",
		"MATCH (p:Person) RETURN COLLECT(p.ssn) AS x",
		"MATCH (p:Person) RETURN COLLECT(p) AS x",
		"MATCH (p:Person) RETURN MIN(p.ssn), MAX(p.salary)",
		"MATCH (p:Person) RETURN AVG(p.salary) AS x",
		"MATCH (p:Person) WHERE p.name = 'Aoife' RETURN SUM(p.salary) AS x",
		"MATCH (p:Person) RETURN p.ssn, COUNT(p) AS n",
		"MATCH (p:Person) RETURN COUNT(p) AS n GROUP BY p.ssn",
		"MATCH (p:Person) RETURN toLower(p.ssn) AS x",
		"MATCH (p:Person) RETURN substring(p.ssn, 0, 11) AS x",
		"MATCH (p:Person) RETURN '' + p.ssn AS x",
		"MATCH (p:Person) RETURN p.salary + 0 AS x",
		"MATCH (p:Person) RETURN -(-p.salary) AS x",
		"MATCH (p:Person) RETURN toString(p.salary) AS x",
		"MATCH (p:Person) RETURN CASE WHEN p.name = 'Aoife' THEN p.ssn ELSE 'none' END AS x",
		"MATCH (p:Person) RETURN properties(p) AS x",
		"MATCH (p:Person) RETURN COLLECT(properties(p)) AS x",
		"MATCH (p:Person) RETURN toString(p) AS x",
		"MATCH (p:Person) RETURN toString(properties(p)) AS x",
		"MATCH (p:Person) WITH p.ssn AS s RETURN s",
		"MATCH (p:Person) WITH p.ssn AS s WITH s AS t RETURN t AS u",
		"MATCH (p:Person) WITH properties(p) AS m RETURN m.ssn AS x, m",
		"MATCH (p:Person) WITH COLLECT(p.ssn) AS every UNWIND every AS one RETURN one",
		"MATCH (p:Person) WITH COLLECT(p) AS every UNWIND every AS one RETURN one.ssn AS x",
		"MATCH (p:Person) RETURN p.name AS x UNION ALL MATCH (q:Person) RETURN q.ssn AS y",
		"MATCH (p:Person) RETURN p.ssn AS x UNION MATCH (q:Person) RETURN q.name AS y",
		"MATCH (p:Person) RETURN p.name ORDER BY p.ssn",
		// The first part of a UNION names the columns, also when it has no RETURN.
		"MERGE (x:Person {name: 'Aoife'}) UNION ALL MATCH (p:Person) RETURN p.ssn AS y",
		"CALL algo.nodeSimilarity(1, 2) UNION ALL MATCH (p:Person) RETURN p.ssn AS y",
		"EXPLAIN MATCH (a) RETURN a.name, a.age UNION ALL MATCH (p:Person) RETURN p.ssn AS b, p.salary AS c",
		"MATCH (q:Person) RETURN q.name AS a UNION ALL CALL algo.nodeSimilarity(1, 2) UNION ALL MATCH (p:Person) RETURN p.ssn AS y",
		// A procedure can return its arguments.
		"MATCH (p:Person) CALL algo.shortestPath(p.salary, p.salary)",
		"MATCH (p:Person) CALL algo.shortestPath(p.salary, p.salary) RETURN path",
		"MATCH (p:Person) CALL algo.shortestPath(p.salary, p.salary) YIELD path RETURN path",
		"MATCH (p:Person) CALL algo.shortestPath(p.salary, p.salary) YIELD path UNWIND path AS v RETURN v",
		// A CALL without RETURN shows its columns as the last clause left them.
		"MATCH (p:Person) CALL algo.kHop(1, 1) YIELD totalReachable UNWIND p.ssn AS totalReachable",
		"MATCH (p:Person) CALL algo.kHop(1, 1) UNWIND p.ssn AS totalReachable",
		"MATCH (p:Person) CALL algo.kHop(1, 1) YIELD totalReachable, byHop UNWIND p.salary AS byHop",
		"MATCH (p:Person) CALL algo.kHop(1, 1) YIELD totalReachable UNWIND properties(p) AS totalReachable",
		"MATCH (p:Person) WITH p.ssn AS s CALL algo.kHop(1, 1) YIELD totalReachable UNWIND s AS totalReachable",
		"MATCH (p:Person) CALL algo.kHop(1, 1) YIELD totalReachable UNWIND p.ssn AS totalReachable UNION ALL RETURN 1 AS y",
		"RETURN 1 AS y UNION ALL MATCH (p:Person) CALL algo.kHop(1, 1) YIELD totalReachable UNWIND p.ssn AS totalReachable",
		"MATCH (q:Person) RETURN q.name AS a, 1 AS b, 1 AS c UNION ALL MATCH (p:Person) CALL algo.kHop(1, 1) UNWIND p.ssn AS totalReachable",
		// The links of a variable-length pattern.
		"MATCH (a:Person)-[r:KNOWS*1..2]->(b:Person) RETURN r",
		"MATCH (a:Person)-[r:KNOWS*1..2]->(b:Person) RETURN COLLECT(r) AS x",
		"MATCH (a:Person)-[r:KNOWS*1..2]->(b:Person) RETURN CASE WHEN true THEN r END AS x",
		// One name for two things.
		"CALL algo.nodeSimilarity(1, 2) YIELD score MERGE (score:Person {name: 'Aoife'}) RETURN score.ssn AS x",
		"MATCH (p:Person) WITH MIN(p.ssn) AS a, p.name AS a RETURN a",
	}
	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			body, _ := maskedQuery(t, server, token, query)
			for _, form := range leakedForms() {
				if strings.Contains(body, form) {
					t.Fatalf("the response contains a masked value as %q: %s", form, body)
				}
			}
		})
	}
}

// SUM over n equal rows is n times the value, and a partial mask of that shows
// digits of the value. AVG is a calculation in the same way.
func TestMasking_Query_AggregateArithmeticIsRedacted(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{
		"salary": masking.StrategyPartial,
	}})
	for _, aggregate := range []string{"SUM", "AVG"} {
		_, rows := maskedQuery(t, server, token,
			"MATCH (p:Person) WHERE p.name = 'Aoife' UNWIND range(1, 10) AS i RETURN "+aggregate+"(p.salary) AS x")
		if rows[0]["x"] != "[REDACTED]" {
			t.Errorf("%s: got %v, want [REDACTED]", aggregate, rows[0]["x"])
		}
	}
}

// The similarity of a vector to a unit vector is one component of it.
func TestMasking_Query_SimilarityScoreFollowsTheVector(t *testing.T) {
	const query = "MATCH (d:Doc) WHERE vector.similarity(d.embedding, $q) > 0.0 RETURN d.similarity_score AS s"
	unit := map[string]any{"q": []float64{1, 0, 0}}
	server, token := newMaskedQueryServer(t)
	if err := server.graph.CreateVectorIndexForTenant("tenant-a", "embedding", 3, 16, 200, vector.MetricCosine); err != nil {
		t.Fatalf("create index: %v", err)
	}
	seedMaskingNode(t, server, "tenant-a", "Doc", map[string]storage.Value{
		"embedding": storage.VectorValue([]float32{0.6, 0.8, 0}),
	})

	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"embedding": masking.StrategyRedact}})
	if body, rows := maskedQueryWith(t, server, token, query, unit); rows[0]["s"] != "[REDACTED]" {
		t.Errorf("masked vector: got %s, want [REDACTED]", body)
	}

	// A policy on something else must leave the score usable.
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyRedact}})
	if body, rows := maskedQueryWith(t, server, token, query, unit); fmt.Sprintf("%.2v", rows[0]["s"]) != "0.6" {
		t.Errorf("vector with no mask: got %s, want 0.6", body)
	}
}

// A column that is a property has the same masked value as the whole node, for
// every strategy, so a client can compare the two.
func TestMasking_Query_ColumnEqualsTheNodeProperty(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	for _, strategy := range []masking.MaskingStrategy{
		masking.StrategyFull, masking.StrategyPartial, masking.StrategyHash,
		masking.StrategyRedact, masking.StrategyTokenize, masking.StrategyNone,
	} {
		t.Run(string(strategy), func(t *testing.T) {
			setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{
				"ssn": strategy, "salary": strategy,
			}})
			_, rows := maskedQuery(t, server, token, "MATCH (p:Person) WHERE p.name = 'Aoife' RETURN p, p.ssn AS a, p.salary AS b, COLLECT(p.ssn) AS c, properties(p) AS d")
			props := rows[0]["p"].(map[string]any)["properties"].(map[string]any)
			got := []any{rows[0]["a"], rows[0]["b"], rows[0]["c"], rows[0]["d"]}
			want := []any{props["ssn"], props["salary"], []any{props["ssn"]}, props}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("columns %v, want %v", got, want)
			}
		})
	}
}

// Auto-detection goes by the name of the property and not by the alias.
func TestMasking_Query_AutoDetectUsesThePropertyName(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	setMaskingPolicy(t, server, token, maskingPolicyRequest{AutoDetect: true})
	body, _ := maskedQuery(t, server, token, "MATCH (p:Person) RETURN p.ssn AS x, toUpper(p.ssn) AS y")
	if strings.Contains(body, secretSSN) {
		t.Errorf("the response contains the masked value: %s", body)
	}
}

// Masking changes how a value looks. It must not change which rows a query
// finds, their order, or a column that no policy covers.
func TestMasking_Query_LeavesTheRestOfTheResultAlone(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	queries := []string{
		"MATCH (p:Person) RETURN p.name, COUNT(p) AS n ORDER BY p.name",
		"MATCH (p:Person) RETURN COUNT(p.ssn) AS n",
		"MATCH (p:Person) WHERE p.ssn = '" + secretSSN + "' RETURN toUpper(p.name) AS x ORDER BY p.name",
		"MATCH (p:Person) WITH p.ssn AS s, p.name AS n WHERE s = '" + secretSSN + "' RETURN n ORDER BY n",
		"MATCH (p:Person) RETURN id(p), labels(p), keys(p), size(labels(p)) + 1 AS x ORDER BY p.name",
		"MATCH (a:Person)-[r:KNOWS]->(b:Person) RETURN type(r), a.name = b.name AS same, a = b AS equal",
		"MATCH (p:Person) RETURN p.ssn IS NOT NULL AS known",
		"MATCH (p:Person) RETURN p.missing AS x, toUpper(p.missing) AS y",
		"UNWIND [1, 2] AS n RETURN n, toString(n) AS s",
		"MATCH (p:Person) RETURN CASE WHEN p.name = 'Aoife' THEN 1 ELSE 2 END AS x ORDER BY p.name",
		"MATCH (p:Person) WITH COLLECT(p) AS every RETURN size(every) AS n",
		"MATCH (p:Person) WITH COLLECT(p.ssn) AS every RETURN size(every) AS n",
		"MATCH (a:Person)-[r:KNOWS*1..2]->(b:Person) RETURN size(r) AS n",
		"CALL algo.nodeSimilarity(1, 2)",
		"MATCH (p:Person) CALL algo.kHop(1, 1) YIELD totalReachable UNWIND [1, 2] AS i",
		"MATCH (p:Person) WITH p.ssn AS s CALL algo.kHop(1, 1)",
		"CALL algo.nodeSimilarity(1, 2) RETURN score + 1 AS n",
		"CALL algo.nodeSimilarity(1, 2) YIELD score RETURN score + 1 AS n",
		"MATCH (p:Person) CALL algo.shortestPath(id(p), id(p)) YIELD path RETURN path",
		"EXPLAIN MATCH (p:Person) RETURN p.ssn",
		"EXPLAIN MATCH (p:Person) WITH p.ssn AS s RETURN s",
		"MATCH (p:Person) REMOVE p.missing",
	}
	before := map[string][]map[string]any{}
	for _, query := range queries {
		_, before[query] = maskedQuery(t, server, token, query)
	}
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{
		"ssn": masking.StrategyFull, "salary": masking.StrategyRedact,
	}})
	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			if _, after := maskedQuery(t, server, token, query); !reflect.DeepEqual(after, before[query]) {
				t.Errorf("the policy changed the result from %v to %v", before[query], after)
			}
		})
	}
}

// Two people with one SSN are one DISTINCT row, and a missing value stays null.
func TestMasking_Query_KeepsRowsAndNulls(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	seedMaskingNode(t, server, "tenant-a", "Person", map[string]storage.Value{"name": storage.StringValue("Ciara")})
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyFull}})

	_, rows := maskedQuery(t, server, token, "MATCH (p:Person) RETURN DISTINCT p.ssn AS a, toUpper(p.ssn) AS b")
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2: %v", len(rows), rows)
	}
	missing := map[string]any{"a": nil, "b": ""} // toUpper(null) is ""
	if !reflect.DeepEqual(rows[0], missing) && !reflect.DeepEqual(rows[1], missing) {
		t.Errorf("want the row %v for the person with no SSN, got %v", missing, rows)
	}
}

// v1.16.0 returns the links of a variable-length pattern in the internal form.
// The mask changes the value and nothing else.
func TestMasking_Query_LinkListKeepsItsForm(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	const links = "MATCH (a:Person)-[r:KNOWS*1..2]->(b:Person) RETURN r"
	_, before := maskedQuery(t, server, token, links)
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyRedact}})
	_, after := maskedQuery(t, server, token, links)

	stored := func(rows []map[string]any) map[string]any {
		link := rows[0]["r"].([]any)[0].(map[string]any)
		return link["Properties"].(map[string]any)["ssn"].(map[string]any)
	}
	if got, want := stored(before)["Data"], base64.StdEncoding.EncodeToString([]byte(secretSSN)); got != want {
		t.Errorf("no policy: Data = %v, want %v", got, want)
	}
	if got, want := stored(after)["Data"], base64.StdEncoding.EncodeToString([]byte("[REDACTED]")); got != want {
		t.Errorf("with a policy: Data = %v, want %v", got, want)
	}
	stored(before)["Data"], stored(after)["Data"] = "", ""
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the form changed:\n%v\n%v", before, after)
	}
}
