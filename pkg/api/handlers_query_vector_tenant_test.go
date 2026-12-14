package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
	"github.com/dd0wney/graphdb/pkg/tenantid"
	"github.com/dd0wney/graphdb/pkg/vector"
)

// The vector.similarity fast path (VectorSearchStep) searched the default
// tenant's index and fetched nodes tenant-blind, whatever the caller's tenant.
// A query from tenant-A then returned the default tenant's node and missed
// its own: a cross-tenant read, and a wrong answer for tenant-A. A plain MATCH
// in the same store kept the tenants apart, which is the control.
//
// Each tenant asks the same question, so each must see only its own document,
// with or without an index of its own:
//   - default and tenant-A have an index on "embedding"
//   - tenant-B has none, so its query runs the scan and the function
func TestA6c_Query_VectorSimilarityIsolation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	g := server.graph
	def := tenantid.Default.String()

	for _, tid := range []string{def, "tenant-A"} {
		if err := g.CreateVectorIndexForTenant(tid, "embedding", 3, 16, 200, vector.MetricCosine); err != nil {
			t.Fatalf("CreateVectorIndexForTenant(%s): %v", tid, err)
		}
	}
	docs := map[string]string{def: "default-doc", "tenant-A": "a-doc", "tenant-B": "b-doc"}
	for tid, name := range docs {
		if _, err := g.CreateNodeWithTenant(tid, []string{"Doc"}, map[string]storage.Value{
			"name":      storage.StringValue(name),
			"embedding": storage.VectorValue([]float32{1, 0, 0}),
		}); err != nil {
			t.Fatalf("seed %s: %v", tid, err)
		}
	}

	const q = "MATCH (d:Doc) WHERE vector.similarity(d.embedding, $q) > 0.5 RETURN d.name, d.similarity_score"
	params := map[string]any{"q": []any{1.0, 0.0, 0.0}}
	hasIndex := map[string]bool{def: true, "tenant-A": true, "tenant-B": false}
	for _, tid := range []string{def, "tenant-A", "tenant-B"} {
		t.Run(tid, func(t *testing.T) {
			resp := queryAs(t, server, tid, q, params)
			got := make([]string, 0, len(resp.Rows))
			for _, row := range resp.Rows {
				got = append(got, fmt.Sprint(row["d.name"]))
				// The scan gives the same names, so the names cannot show that
				// the index answered. Only VectorSearchStep sets
				// similarity_score: a value where this tenant has an index,
				// null where the scan and the function answered.
				if scored := row["d.similarity_score"] != nil; scored != hasIndex[tid] {
					t.Errorf("tenant %s: similarity_score = %v, want a score: %v", tid, row["d.similarity_score"], hasIndex[tid])
				}
			}
			sort.Strings(got)
			if want := []string{docs[tid]}; fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("tenant %s: got %v, want %v", tid, got, want)
			}
			// The plan names the step only where this tenant has an index.
			explain := queryAs(t, server, tid, "EXPLAIN "+q, params)
			usesStep := false
			for _, row := range explain.Rows {
				if row["step"] == "VectorSearchStep" {
					usesStep = true
				}
			}
			if usesStep != hasIndex[tid] {
				t.Errorf("tenant %s: plan uses VectorSearchStep = %v, want %v (plan %v)", tid, usesStep, hasIndex[tid], explain.Rows)
			}
		})
	}
}

// queryAs runs q through handleQuery as tenantID and returns the response.
func queryAs(t *testing.T, server *Server, tenantID, q string, params map[string]any) QueryResponse {
	t.Helper()
	body, err := json.Marshal(QueryRequest{Query: q, Parameters: params})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(tenant.WithTenant(req.Context(), tenantID))
	rr := httptest.NewRecorder()
	server.handleQuery(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("tenant %s: status %d body=%s", tenantID, rr.Code, rr.Body.String())
	}
	var resp QueryResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return resp
}
