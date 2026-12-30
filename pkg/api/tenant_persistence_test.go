package api

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// harnessOn opens a server on dir, as a start of the process does.
func harnessOn(t *testing.T, dir string) *statusHarness {
	t.Helper()
	gs, err := storage.NewGraphStorage(dir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() {
		if err := gs.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	server, err := NewServerWithDataDir(gs, 8080, dir)
	if err != nil {
		t.Fatalf("open server: %v", err)
	}
	mux := http.NewServeMux()
	server.registerRoutes(mux)
	return &statusHarness{t: t, server: server, mux: mux,
		admin: mintTestToken(t, server, auth.RoleAdmin, "restart-admin", "")}
}

// copyDataDir copies the files of a running server. A test that copies before
// Close fails against code that saves only at Close.
func copyDataDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o600)
	})
	if err != nil {
		t.Fatalf("copy the data directory: %v", err)
	}
	return dst
}

const (
	restartSSN    = "123-45-6789"
	ssnPolicyBody = `{"properties":{"ssn":"full"}}`
	ssnQueryBody  = `{"query":"MATCH (p:Person) RETURN p.ssn"}`
)

// queryIsMasked runs the query as a viewer of tenantID and fails when the
// clear value is in the answer.
func queryIsMasked(h *statusHarness, tenantID string) {
	h.t.Helper()
	viewer := mintTestToken(h.t, h.server, auth.RoleViewer, "viewer-"+tenantID, tenantID)
	code, resp := h.call(viewer, "POST", "/query", ssnQueryBody, "")
	if code != http.StatusOK || !strings.Contains(resp, "p.ssn") {
		h.t.Fatalf("query of %s = %d: %s", tenantID, code, resp)
	}
	if strings.Contains(resp, restartSSN) {
		h.t.Errorf("query of %s is not masked: %s", tenantID, resp)
	}
}

func seedSSN(h *statusHarness, tenantID string) uint64 {
	h.t.Helper()
	return seedMaskingNode(h.t, h.server, tenantID, "Person", map[string]storage.Value{
		"ssn": storage.StringValue(restartSSN),
	})
}

func TestRestart_KeepsTenantsAndPolicies(t *testing.T) {
	dir := t.TempDir()
	first := harnessOn(t, dir)
	first.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", ssnPolicyBody, "default")
	first.want(http.StatusCreated, "POST", "/api/v1/tenants",
		`{"id":"acme","name":"Acme Corp","quota":{"max_nodes":7,"max_edges":-1,"max_storage_bytes":-1},"metadata":{"region":"au"}}`, "")
	first.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", ssnPolicyBody, "acme")
	seedSSN(first, "default")
	seedSSN(first, "acme")
	queryIsMasked(first, "default")
	first.want(http.StatusOK, "POST", "/api/v1/tenants/default/suspend", "", "")
	acme := first.want(http.StatusOK, "GET", "/api/v1/tenants/acme", "", "")

	h := harnessOn(t, copyDataDir(t, dir))

	h.want(http.StatusForbidden, "GET", "/nodes", "", "default")
	if got := h.want(http.StatusOK, "GET", "/api/v1/tenants/acme", "", ""); got != acme {
		t.Errorf("acme after the restart:\n got %s\nwant %s", got, acme)
	}
	queryIsMasked(h, "acme")
	h.want(http.StatusOK, "POST", "/api/v1/tenants/default/activate", "", "")
	queryIsMasked(h, "default")
}

// With TENANT_ENABLED=false there is no tenant record, and the policy must
// stay too.
func TestRestart_KeepsAPolicyWithoutTenants(t *testing.T) {
	t.Setenv("TENANT_ENABLED", "false")
	dir := t.TempDir()
	first := harnessOn(t, dir)
	first.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", ssnPolicyBody, "norecord")
	seedSSN(first, "norecord")

	queryIsMasked(harnessOn(t, copyDataDir(t, dir)), "norecord")
}

func TestServerRefusesToStartOnATenantDocumentItCannotTrust(t *testing.T) {
	cases := map[string]struct {
		prepare func(t *testing.T, dir string)
		want    error
	}{
		"damaged": {func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "tenants.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrTenantDocumentDamaged},
		"lost": {func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "tenants.marker"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrTenantDocumentLost},
	}
	for name, c := range cases {
		dir := t.TempDir()
		c.prepare(t, dir)
		gs, err := storage.NewGraphStorage(dir)
		if err != nil {
			t.Fatalf("%s: open storage: %v", name, err)
		}
		server, err := NewServerWithDataDir(gs, 8080, dir)
		if !errors.Is(err, c.want) || server != nil {
			t.Errorf("%s: NewServerWithDataDir = %v, %v; want no server and %v", name, server != nil, err, c.want)
		}
		if err := gs.Close(); err != nil {
			t.Errorf("%s: close: %v", name, err)
		}
	}
}

// A change that cannot be saved answers 500, keeps the old state and names no
// path.
func TestTenantChange_FailedSave(t *testing.T) {
	dir := t.TempDir()
	h := harnessOn(t, dir)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"idle","name":"Idle Corp","status":"suspended"}`, "")
	// A directory that is not empty, where the temporary file goes: each save
	// fails with an error that holds the path.
	if err := os.MkdirAll(filepath.Join(dir, "tenants.json.new", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	before := h.want(http.StatusOK, "GET", "/api/v1/tenants/acme", "", "")

	for _, c := range []struct{ method, path, body, xTenant string }{
		{"POST", "/api/v1/tenants", `{"id":"newco","name":"New Co"}`, ""},
		{"PUT", "/api/v1/tenants/acme", `{"name":"Changed"}`, ""},
		{"POST", "/api/v1/tenants/acme/suspend", "", ""},
		{"POST", "/api/v1/tenants/idle/activate", "", ""},
		{"POST", "/v1/compliance/masking-policy", ssnPolicyBody, "acme"},
		{"DELETE", "/api/v1/tenants/acme", "", ""},
	} {
		resp := h.want(http.StatusInternalServerError, c.method, c.path, c.body, c.xTenant)
		if strings.Contains(resp, dir) || strings.Contains(resp, "tenants.json") {
			t.Errorf("%s %s: the answer names a file: %s", c.method, c.path, resp)
		}
	}
	h.want(http.StatusNotFound, "GET", "/api/v1/tenants/newco", "", "")
	h.want(http.StatusNotFound, "GET", "/v1/compliance/masking-policy/acme", "", "")
	if got := h.want(http.StatusOK, "GET", "/api/v1/tenants/acme", "", ""); got != before {
		t.Errorf("acme changed:\n got %s\nwant %s", got, before)
	}
}

// The policy changes after the middleware took the state and before the handler
// reads the data. The answer keeps the mask of the start of the request.
func TestOneRequestUsesOneState(t *testing.T) {
	h := harnessOn(t, t.TempDir())
	node := seedSSN(h, "default")
	user := mintTestToken(t, h.server, auth.RoleViewer, "one-state-viewer", "default")

	routes := map[string]struct {
		method, path, body string
		handler            http.HandlerFunc
	}{
		"REST nodes": {"GET", "/nodes", "", h.server.handleNodes},
		"GraphQL":    {"POST", "/graphql", `{"query":"{ persons { properties } }"}`, h.server.handleGraphQL},
		"traversal": {"POST", "/traverse",
			fmt.Sprintf(`{"start_node_id":%d,"max_depth":1,"direction":"outgoing"}`, node), h.server.handleTraversal},
		"query": {"POST", "/query", ssnQueryBody, h.server.handleQuery},
	}
	for name, route := range routes {
		h.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", ssnPolicyBody, "default")
		wrapped := h.server.requireAuth(h.server.withTenant(func(w http.ResponseWriter, r *http.Request) {
			h.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", `{}`, "default")
			route.handler(w, r)
		}))
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
		req.Header.Set("Authorization", "Bearer "+user)
		rr := httptest.NewRecorder()
		wrapped.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "ssn") {
			t.Fatalf("%s = %d: %s", name, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), restartSSN) {
			t.Errorf("%s: a change in the middle of the request removed the mask: %s", name, rr.Body.String())
		}
	}
}

// brokenState has the tenants of a state and cannot read a policy.
type brokenState struct{ *tenant.State }

func (brokenState) Policy(string) (*masking.Policy, error) {
	return nil, errors.New("the policy cannot be read")
}

func TestMaskingFailsClosed(t *testing.T) {
	h := harnessOn(t, t.TempDir())
	node := seedSSN(h, "default")
	user := mintTestToken(t, h.server, auth.RoleViewer, "closed-viewer", "default")
	broken := brokenState{h.server.registry.State()}
	h.server.readState = func() requestState { return broken }

	for name, route := range map[string]struct{ method, path, body string }{
		"REST":      {"GET", "/nodes", ""},
		"GraphQL":   {"POST", "/graphql", `{"query":"{ persons { properties } }"}`},
		"traversal": {"POST", "/traverse", fmt.Sprintf(`{"start_node_id":%d,"max_depth":1,"direction":"outgoing"}`, node)},
		"query":     {"POST", "/query", ssnQueryBody},
	} {
		for who, token := range map[string]string{"viewer": user, "admin": h.admin} {
			code, resp := h.call(token, route.method, route.path, route.body, "")
			if code != http.StatusInternalServerError || strings.Contains(resp, restartSSN) {
				t.Errorf("%s as %s = %d, want 500 with no value: %s", name, who, code, resp)
			}
			if strings.Contains(resp, "cannot be read") {
				t.Errorf("%s: the answer holds the cause: %s", name, resp)
			}
		}
	}

	// A path that does not come through withTenant must not show a value.
	ctx := tenant.WithState(tenant.WithTenant(t.Context(), "default"), broken)
	stored, err := h.server.graph.GetNodeForTenant(node, "default")
	if err != nil {
		t.Fatal(err)
	}
	if got := h.server.nodeToResponse(ctx, stored); len(got.Properties) != 0 {
		t.Errorf("nodeToResponse = %v, want no property", got.Properties)
	}
	if mask := h.server.textMask(ctx); mask == nil || mask("ssn", restartSSN) != "" {
		t.Error("textMask shows text")
	}
	rows := []map[string]any{{"p.ssn": restartSSN}}
	if got := h.server.maskResultRows(ctx, nil, []string{"p.ssn"}, rows); len(got) != 0 {
		t.Errorf("maskResultRows = %v, want no row", got)
	}
	req := httptest.NewRequest("POST", "/v1/retrieve", strings.NewReader(`{"query":"x"}`)).WithContext(ctx)
	rr := httptest.NewRecorder()
	h.server.handleRetrieve(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("retrieve = %d, want 500: %s", rr.Code, rr.Body.String())
	}
}
