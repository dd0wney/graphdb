package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
)

// seedLinkChain creates a -NEXT-> b -NEXT-> c in tenantID. Each link has the
// property "note".
func seedLinkChain(t *testing.T, s *Server, tenantID string, notes ...string) {
	t.Helper()
	names := []string{"a", "b", "c"}
	ids := make([]uint64, len(names))
	for i, name := range names {
		node, err := s.graph.CreateNodeWithTenant(tenantID, []string{"Step"}, map[string]storage.Value{"name": storage.StringValue(name)})
		if err != nil {
			t.Fatalf("create node %s: %v", name, err)
		}
		ids[i] = node.ID
	}
	for i, note := range notes {
		props := map[string]storage.Value{"note": storage.StringValue(note)}
		if _, err := s.graph.CreateEdgeWithTenant(tenantID, ids[i], ids[i+1], "NEXT", props, 1); err != nil {
			t.Fatalf("create link %d: %v", i, err)
		}
	}
}

func decodedQueryRows(t *testing.T, s *Server, query string) []map[string]any {
	t.Helper()
	rr := makeQueryRequest(t, s, query)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s: status %d, body: %s", query, rr.Code, rr.Body.String())
	}
	var resp QueryResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("%s: decode response: %v", query, err)
	}
	return resp.Rows
}

// linkNotes reads the "note" of each link in a list, in the documented shape.
func linkNotes(t *testing.T, list any) []string {
	t.Helper()
	links, ok := list.([]any)
	if !ok {
		t.Fatalf("want a list of links, got %T: %v", list, list)
	}
	notes := make([]string, 0, len(links))
	for _, link := range links {
		props, ok := link.(map[string]any)["properties"].(map[string]any)
		if !ok {
			t.Fatalf(`the link has no readable "properties": %v`, link)
		}
		note, _ := props["note"].(string)
		notes = append(notes, note)
	}
	return notes
}

// A variable-length pattern binds its relationship variable to a list of
// links. The list used to reach the client in the internal form: "Properties"
// with {"Type", "Data"} values in base64, beside "TenantID".
func TestAPI_Query_Decode_VariableLengthLinks(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	seedLinkChain(t, server, "default", "first", "déanach")

	rows := decodedQueryRows(t, server, "MATCH (a:Step)-[r:NEXT*1..2]->(b:Step) WHERE a.name = 'a' RETURN b.name, r")
	got := map[any][]string{}
	for _, row := range rows {
		got[row["b.name"]] = linkNotes(t, row["r"])
	}
	want := map[any][]string{"b": {"first"}, "c": {"first", "déanach"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("notes for each end = %v, want %v", got, want)
	}
}

// A link must have one shape, alone or in a list.
//
// CONSUMER CONTRACT: CC33-link-list-shape — all REST consumers
func TestAPI_Query_Decode_LinkInAListEqualsTheSingleLink(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	seedLinkChain(t, server, "default", "only")

	single := decodedQueryRows(t, server, "MATCH (a:Step)-[r:NEXT]->(b:Step) RETURN r")
	list := decodedQueryRows(t, server, "MATCH (a:Step)-[r:NEXT*1..2]->(b:Step) RETURN r")
	if len(single) != 1 || len(list) != 1 {
		t.Fatalf("want 1 row each, got %v and %v", single, list)
	}
	if want := []any{single[0]["r"]}; !reflect.DeepEqual(list[0]["r"], want) {
		t.Errorf("list = %v, want %v", list[0]["r"], want)
	}
}

// COLLECT makes a list of lists.
func TestAPI_Query_Decode_CollectedLinkLists(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	seedLinkChain(t, server, "default", "first", "second")

	rows := decodedQueryRows(t, server, "MATCH (a:Step)-[r:NEXT*2..2]->(b:Step) RETURN COLLECT(r) AS lists")
	lists, ok := rows[0]["lists"].([]any)
	if !ok || len(lists) != 1 {
		t.Fatalf("want one collected list, got %v", rows[0]["lists"])
	}
	if got, want := linkNotes(t, lists[0]), []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Errorf("notes = %v, want %v", got, want)
	}
}

// A pattern that allows zero hops also gives the start node, with no links.
func TestAPI_Query_Decode_ZeroHopsGiveAnEmptyList(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	seedLinkChain(t, server, "default", "first")

	for _, row := range decodedQueryRows(t, server, "MATCH (a:Step)-[r:NEXT*0..1]->(b:Step) WHERE a.name = 'a' RETURN b.name, r") {
		if row["b.name"] == "a" {
			if links, ok := row["r"].([]any); !ok || len(links) != 0 {
				t.Errorf("zero hops: r = %v (%T), want an empty list", row["r"], row["r"])
			}
			return
		}
	}
	t.Fatal("no row for zero hops")
}

// The masking policy of a tenant covers a link that is returned alone, so it
// must cover the same link in a list.
//
// CONSUMER CONTRACT: CC33-link-list-shape — all REST consumers
func TestMasking_Query_AppliesToALinkInAList(t *testing.T) {
	const secret = "123-45-6789"
	server, cleanup := setupTestServer(t)
	defer cleanup()
	seedComplianceTestTenants(t, server)
	seedLinkChain(t, server, "tenant-a", secret)

	admin, err := server.userStore.CreateUser("root", "RootPassword123!", auth.RoleAdmin)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, err := server.jwtManager.GenerateTokenWithTenant(admin.ID, admin.Username, admin.Role, "tenant-a")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	policy := maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"note": masking.StrategyFull}}
	if code, body := callMaskingPolicySet(t, server, token, "", policy); code != http.StatusOK {
		t.Fatalf("set policy: status %d, body %v", code, body)
	}

	for _, pattern := range []string{"[r:NEXT]", "[r:NEXT*1..2]"} {
		req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"query": "MATCH (a:Step)-`+pattern+`->(b:Step) RETURN r"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		server.requireAuth(server.withTenant(http.HandlerFunc(server.handleQuery))).ServeHTTP(rr, req)

		body := rr.Body.String()
		if rr.Code != http.StatusOK || !strings.Contains(body, "NEXT") {
			t.Fatalf("%s: status %d without the link: %s", pattern, rr.Code, body)
		}
		if strings.Contains(body, secret) || strings.Contains(body, base64.StdEncoding.EncodeToString([]byte(secret))) {
			t.Errorf("%s: the masked value is in the response: %s", pattern, body)
		}
	}
}
