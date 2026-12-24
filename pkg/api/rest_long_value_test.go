package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// A REST write cut each string at 10,000 bytes, inside a character if need be,
// and answered with success. GraphQL and a Cypher parameter never did. The size
// of the request body is the limit now, so what a write accepts it stores.
func TestREST_WritesStoreALongStringInFull(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	const tenantID = tenant.DefaultTenantID
	// Three bytes per character, so a cut at 10,000 also splits one. Two MiB,
	// so a larger cut would show too.
	long := strings.Repeat("語", 700_000)
	props := map[string]any{"body": long, "list": []any{long}, "map": map[string]any{"k": long}}

	newNode := func(t *testing.T) uint64 {
		t.Helper()
		n, err := server.graph.CreateNodeWithTenant(tenantID, []string{"Doc"}, map[string]storage.Value{"old": storage.IntValue(1)})
		if err != nil {
			t.Fatal(err)
		}
		return n.ID
	}
	a, b := newNode(t), newNode(t)
	edge, err := server.graph.CreateEdgeWithTenant(tenantID, a, b, "REL", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	node := map[string]any{"labels": []string{"Doc"}, "properties": props}
	rel := map[string]any{"from_node_id": a, "to_node_id": b, "type": "REL", "properties": props, "weight": 1}
	registerHostRule(t, server)
	host := func(ip string) NodeRequest { return hostNode(ip, props) }

	cases := []struct {
		name, method, path string
		handler            http.HandlerFunc
		body               any
	}{
		{"create node", http.MethodPost, "/nodes", server.handleNodes, node},
		{"update node", http.MethodPut, fmt.Sprintf("/nodes/%d", a), server.handleNode, map[string]any{"properties": props}},
		{"batch nodes", http.MethodPost, "/nodes/batch", server.handleBatchNodes, map[string]any{"nodes": []any{node}}},
		{"create edge", http.MethodPost, "/edges", server.handleEdges, rel},
		{"update edge", http.MethodPut, fmt.Sprintf("/edges/%d", edge.ID), server.handleEdge, map[string]any{"properties": props}},
		{"batch edges", http.MethodPost, "/edges/batch", server.handleBatchEdges, map[string]any{"edges": []any{rel}}},
		{"upsert that creates", http.MethodPost, "/nodes?on_conflict=merge", server.handleNodes, host("10.0.0.1")},
		{"upsert that merges", http.MethodPost, "/nodes?on_conflict=merge", server.handleNodes, host("10.0.0.1")},
		{"batch upsert", http.MethodPost, "/nodes/batch?on_conflict=merge", server.handleBatchNodes, map[string]any{"nodes": []any{host("10.0.0.2")}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			tc.handler(rr, reqWithTenant(t, tc.method, tc.path, tc.body, tenantID))
			if rr.Code != http.StatusOK && rr.Code != http.StatusCreated {
				t.Fatalf("status %d body=%.200s", rr.Code, rr.Body.String())
			}
			got := firstProperties(t, rr.Body.Bytes())
			if s, _ := got["body"].(string); s != long {
				t.Errorf("body: %d bytes came back, want %d", len(s), len(long))
			}
			for _, key := range []string{"list", "map"} {
				if s := fmt.Sprint(got[key]); !strings.Contains(s, long) {
					t.Errorf("%s: the value came back cut (%d bytes)", key, len(s))
				}
			}
		})
	}
}

// A record above the WAL limit was written, answered with success, and then
// refused by replay together with every record after it. Escaping makes each
// quote five bytes, so one request within the body limit reaches it.
func TestWrites_RefuseARecordThatReplayCannotRead(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	const tenantID = tenant.DefaultTenantID
	quotes := map[string]any{"body": strings.Repeat("'", 10_300_000)}
	n, err := server.graph.CreateNodeWithTenant(tenantID, []string{"Doc"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	edge, err := server.graph.CreateEdgeWithTenant(tenantID, n.ID, n.ID, "REL", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	node := map[string]any{"labels": []string{"Doc"}, "properties": quotes}
	registerHostRule(t, server)
	rel := map[string]any{"from_node_id": n.ID, "to_node_id": n.ID, "type": "REL", "properties": quotes, "weight": 1}
	cypher := map[string]any{
		"query":      "CREATE (n:Doc {a: $v, b: $v, c: $v, d: $v, e: $v, f: $v})",
		"parameters": map[string]any{"v": strings.Repeat("x", 9<<20)},
	}

	cases := []struct {
		name, method, path string
		handler            http.HandlerFunc
		body               any
	}{
		{"create node", http.MethodPost, "/nodes", server.handleNodes, node},
		{"update node", http.MethodPut, fmt.Sprintf("/nodes/%d", n.ID), server.handleNode, map[string]any{"properties": quotes}},
		{"upsert node", http.MethodPost, "/nodes?on_conflict=merge", server.handleNodes, hostNode("10.0.0.1", quotes)},
		{"create edge", http.MethodPost, "/edges", server.handleEdges, rel},
		{"update edge", http.MethodPut, fmt.Sprintf("/edges/%d", edge.ID), server.handleEdge, map[string]any{"properties": quotes}},
		{"cypher parameter", http.MethodPost, "/query", server.handleQuery, cypher},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			tc.handler(rr, reqWithTenant(t, tc.method, tc.path, tc.body, tenantID))
			if rr.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rr.Body.String(), "too large to store") {
				t.Errorf("status %d body=%.300s, want a 413 that says why", rr.Code, rr.Body.String())
			}
		})
	}

	rr := httptest.NewRecorder()
	server.handleBatchNodes(rr, reqWithTenant(t, http.MethodPost, "/nodes/batch",
		map[string]any{"nodes": []any{node, map[string]any{"labels": []string{"Small"}}}}, tenantID))
	var batch BatchNodeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if batch.Created != 1 || batch.Failed != 1 || batch.Errors[0].Index != 0 {
		t.Errorf("batch: created %d, failed %d, errors %v, want the large item alone to fail", batch.Created, batch.Failed, batch.Errors)
	}
	if got := server.graph.GetStatistics().NodeCount; got != 2 {
		t.Errorf("%d nodes, want the first one and the small batch item", got)
	}
}

// firstProperties reads the properties of a single, a batch node or a batch
// edge response.
func firstProperties(t *testing.T, body []byte) map[string]any {
	t.Helper()
	type item struct {
		Properties map[string]any `json:"properties"`
	}
	var resp struct {
		item
		Nodes []item `json:"nodes"`
		Edges []item `json:"edges"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if items := append(resp.Nodes, resp.Edges...); len(items) > 0 {
		return items[0].Properties
	}
	return resp.Properties
}
