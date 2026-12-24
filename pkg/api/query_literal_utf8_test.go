package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dd0wney/graphdb/pkg/tenant"
)

// A Cypher literal sent over HTTP was stored with every character outside ASCII
// broken, so a REST read of the node, or a parameter, did not see the same text.
func TestQuery_StringLiteralKeepsUTF8(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	post := func(query string) QueryResponse {
		t.Helper()
		rr := httptest.NewRecorder()
		server.handleQuery(rr, queryReqWithTenant(t, query, tenant.DefaultTenantID))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status %d body=%s", query, rr.Code, rr.Body.String())
		}
		var resp QueryResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	post("CREATE (:City {name: 'Zürich', jp: '日本'})")

	nodes, err := server.graph.GetNodesByLabelForTenant(tenant.DefaultTenantID, "City")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes = %v, err = %v, want one", nodes, err)
	}
	if name, _ := nodes[0].Properties["name"].AsString(); name != "Zürich" {
		t.Errorf("stored name = %q, want Zürich", name)
	}
	resp := post("MATCH (c:City) WHERE c.name = 'Zürich' RETURN c.jp AS jp")
	if len(resp.Rows) != 1 || resp.Rows[0]["jp"] != "日本" {
		t.Errorf("rows = %v, want one with 日本", resp.Rows)
	}
}
