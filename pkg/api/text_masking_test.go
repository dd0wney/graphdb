package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
)

// postAsTenantA sends body to a handler through the production middleware and
// returns the response body. It fails the test unless the status is 200.
func postAsTenantA(t *testing.T, s *Server, token, path string, h http.HandlerFunc, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	s.requireAuth(s.withTenant(h)).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s %s: status %d, body %s", path, raw, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func indexForSearch(t *testing.T, s *Server, token string, labels, properties []string) {
	t.Helper()
	postAsTenantA(t, s, token, "/search/index", s.handleSearchIndex, map[string]any{"labels": labels, "properties": properties})
}

// The text endpoints return text of the search index, not of a node, so
// nodeToResponse does not mask it.
func TestMasking_IndexedTextFollowsThePolicy(t *testing.T) {
	endpoints := []struct {
		name string
		path string
		body map[string]any
		call func(*Server) http.HandlerFunc
	}{
		{"search", "/search", map[string]any{"query": "Aoife", "include_content": true}, func(s *Server) http.HandlerFunc { return s.handleSearch }},
		{"hybrid search", "/hybrid-search", map[string]any{"query": "Aoife", "include_content": true}, func(s *Server) http.HandlerFunc { return s.handleHybridSearch }},
		{"retrieve", "/v1/retrieve", map[string]any{"query": "Aoife", "max_hops": 1}, func(s *Server) http.HandlerFunc { return s.handleRetrieve }},
	}
	for _, e := range endpoints {
		t.Run(e.name, func(t *testing.T) {
			server, token := newMaskedQueryServer(t)
			indexForSearch(t, server, token, []string{"Person"}, []string{"name", "ssn"})

			// Without a policy the text is there. If it is not, the test below
			// passes for the wrong reason.
			if out := postAsTenantA(t, server, token, e.path, e.call(server), e.body); !strings.Contains(out, "Aoife "+secretSSN) {
				t.Fatalf("no policy: want the indexed text, got %s", out)
			}

			setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyRedact}})
			out := postAsTenantA(t, server, token, e.path, e.call(server), e.body)
			if strings.Contains(out, secretSSN) {
				t.Errorf("the response shows the masked value: %s", out)
			}
			if !strings.Contains(out, "Aoife [REDACTED]") {
				t.Errorf("want the other text unchanged, got %s", out)
			}
		})
	}
}

// A second build with other properties keeps the text of the nodes that it does
// not visit, so the property list of the last build does not describe that text.
func TestMasking_IndexedTextOfAnEarlierBuild(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	seedMaskingNode(t, server, "tenant-a", "Team", map[string]storage.Value{"title": storage.StringValue("Harbour")})
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyRedact}})
	indexForSearch(t, server, token, []string{"Person"}, []string{"name", "ssn"})
	indexForSearch(t, server, token, []string{"Team"}, []string{"title"})

	out := postAsTenantA(t, server, token, "/search", server.handleSearch, map[string]any{"query": "Aoife", "include_content": true})
	if strings.Contains(out, secretSSN) || !strings.Contains(out, "Aoife [REDACTED]") {
		t.Errorf("want the masked text of the first build, got %s", out)
	}
}

// Auto-detect masks by the name of the property, so it needs the name too.
func TestMasking_IndexedTextFollowsAutoDetect(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	setMaskingPolicy(t, server, token, maskingPolicyRequest{AutoDetect: true})
	indexForSearch(t, server, token, []string{"Person"}, []string{"name", "ssn"})
	out := postAsTenantA(t, server, token, "/search", server.handleSearch, map[string]any{"query": "Aoife", "include_content": true})
	if strings.Contains(out, secretSSN) {
		t.Errorf("the response shows the masked value: %s", out)
	}
}

// A node that the index does not hold gets its properties as JSON text.
func TestMasking_RetrieveOfANodeWithNoIndexedText(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	seed := seedMaskingNode(t, server, "tenant-a", "Team", map[string]storage.Value{"title": storage.StringValue("Harbour")})
	person := seedMaskingNode(t, server, "tenant-a", "Person", map[string]storage.Value{
		"name": storage.StringValue("Ciara"), "ssn": storage.StringValue(secretSSN),
	})
	if _, err := server.graph.CreateEdgeWithTenant("tenant-a", seed, person, "HAS", nil, 1); err != nil {
		t.Fatalf("create link: %v", err)
	}
	indexForSearch(t, server, token, []string{"Team"}, []string{"title"})
	body := map[string]any{"query": "Harbour", "max_hops": 1}

	if out := postAsTenantA(t, server, token, "/v1/retrieve", server.handleRetrieve, body); !strings.Contains(out, secretSSN) {
		t.Fatalf("no policy: want the properties as text, got %s", out)
	}
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyRedact}})
	out := postAsTenantA(t, server, token, "/v1/retrieve", server.handleRetrieve, body)
	if strings.Contains(out, secretSSN) || !strings.Contains(out, "Ciara") || !strings.Contains(out, "[REDACTED]") {
		t.Errorf("want the properties with the policy applied, got %s", out)
	}
}

func TestGraphQL_Masking_EdgeProperties(t *testing.T) {
	server, token := newMaskedQueryServer(t)
	queries := []string{
		`{ edges { properties } }`,
		`{ edge(id: "1") { properties } }`,
		`mutation { updateEdge(id: "1", properties: "{\"since\": \"2020\"}") { properties } }`,
		`mutation { createEdge(fromNodeId: "1", toNodeId: "2", type: "KNOWS", properties: "{\"ssn\": \"` + secretSSN + `\"}") { properties } }`,
	}
	for _, q := range queries {
		if out := postAsTenantA(t, server, token, "/graphql", server.handleGraphQL, map[string]any{"query": q}); !strings.Contains(out, secretSSN) {
			t.Fatalf("no policy: want the value from %s, got %s", q, out)
		}
	}
	setMaskingPolicy(t, server, token, maskingPolicyRequest{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyRedact}})
	for _, q := range queries {
		out := postAsTenantA(t, server, token, "/graphql", server.handleGraphQL, map[string]any{"query": q})
		if strings.Contains(out, secretSSN) || !strings.Contains(out, "[REDACTED]") {
			t.Errorf("%s shows the masked value or no mask: %s", q, out)
		}
	}
}
