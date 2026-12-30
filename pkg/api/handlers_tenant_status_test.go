package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/storage"
)

// statusHarness drives the real route table, because the middleware wrapping
// of each route is part of what these tests check.
type statusHarness struct {
	t      *testing.T
	server *Server
	mux    *http.ServeMux
	admin  string // token of an administrator with no tenant claim
}

func newStatusHarness(t *testing.T) *statusHarness {
	t.Helper()
	server, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	mux := http.NewServeMux()
	server.registerRoutes(mux)
	return &statusHarness{t: t, server: server, mux: mux,
		admin: mintTestToken(t, server, auth.RoleAdmin, "status-admin", "")}
}

func (h *statusHarness) call(token, method, path, body, xTenant string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if xTenant != "" {
		req.Header.Set(TenantIDHeader, xTenant)
	}
	rr := httptest.NewRecorder()
	h.mux.ServeHTTP(rr, req)
	return rr.Code, rr.Body.String()
}

// want calls as the administrator and fails on a different status.
func (h *statusHarness) want(code int, method, path, body, xTenant string) string {
	h.t.Helper()
	got, resp := h.call(h.admin, method, path, body, xTenant)
	if got != code {
		h.t.Errorf("%s %s (X-Tenant-ID=%q) = %d, want %d: %s", method, path, xTenant, got, code, strings.TrimSpace(resp))
	}
	return resp
}

func TestTenantHandlers_DeletedTenant409(t *testing.T) {
	h := newStatusHarness(t)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")

	h.want(http.StatusConflict, "PUT", "/api/v1/tenants/acme", `{"name":"Acme Again"}`, "")
	h.want(http.StatusConflict, "POST", "/api/v1/tenants/acme/suspend", "", "")
	h.want(http.StatusConflict, "POST", "/api/v1/tenants/acme/activate", "", "")
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
}

func TestTenantHandlers_UpdateBesideList(t *testing.T) {
	h := newStatusHarness(t)

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 50 {
				h.call(h.admin, "PUT", "/api/v1/tenants/default", `{"name":"Name One"}`, "")
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				h.call(h.admin, "GET", "/api/v1/tenants", "", "")
			}
		}()
	}
	wg.Wait()

	resp := h.want(http.StatusOK, "PUT", "/api/v1/tenants/default", `{"name":"Name Two"}`, "")
	if !strings.Contains(resp, `"name":"Name Two"`) {
		t.Errorf("PUT response must show the stored record: %s", resp)
	}
}

func TestAdminCanActivateASuspendedDefaultTenant(t *testing.T) {
	h := newStatusHarness(t)
	h.want(http.StatusOK, "POST", "/api/v1/tenants/default/suspend", "", "")
	h.want(http.StatusForbidden, "GET", "/nodes", "", "")
	h.want(http.StatusOK, "POST", "/api/v1/tenants/default/activate", "", "")
	h.want(http.StatusOK, "GET", "/nodes", "", "")
}

func TestAdminSetsAPolicyOnASuspendedTenant(t *testing.T) {
	h := newStatusHarness(t)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants",
		`{"id":"acme","name":"Acme Corp","status":"suspended"}`, "")
	h.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", `{"properties":{"ssn":"full"}}`, "acme")
	h.want(http.StatusForbidden, "GET", "/nodes", "", "acme")
	h.want(http.StatusOK, "POST", "/api/v1/tenants/acme/activate", "", "")

	seedMaskingNode(t, h.server, "acme", "Person", map[string]storage.Value{
		"ssn": storage.StringValue("123-45-6789"),
	})
	user := mintTestToken(t, h.server, auth.RoleViewer, "acme-viewer", "acme")
	code, resp := h.call(user, "POST", "/query", `{"query":"MATCH (p:Person) RETURN p.ssn"}`, "")
	if code != http.StatusOK || !strings.Contains(resp, "p.ssn") {
		t.Fatalf("query of a tenant user = %d: %s", code, resp)
	}
	if strings.Contains(resp, "123-45-6789") {
		t.Errorf("query of a tenant user is not masked: %s", resp)
	}
}

func TestCreateTenantRefusesAnUnknownStatus(t *testing.T) {
	h := newStatusHarness(t)
	for _, status := range []string{"deleted", "paused"} {
		h.want(http.StatusBadRequest, "POST", "/api/v1/tenants",
			`{"id":"acme","name":"Acme Corp","status":"`+status+`"}`, "")
	}
	h.want(http.StatusNotFound, "GET", "/api/v1/tenants/acme", "", "")
}

func TestPolicyForAnUnknownTenantIsRefused(t *testing.T) {
	h := newStatusHarness(t)
	const policy = `{"properties":{"ssn":"full"}}`
	h.want(http.StatusForbidden, "POST", "/v1/compliance/masking-policy", policy, "acmee")
	h.want(http.StatusNotFound, "GET", "/v1/compliance/masking-policy/acmee", "", "")

	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
	h.want(http.StatusConflict, "POST", "/v1/compliance/masking-policy", policy, "acme")
	h.want(http.StatusNotFound, "GET", "/v1/compliance/masking-policy/acme", "", "")
}

// TENANT_ENABLED=false leaves no store to look the target tenant up in.
func TestPolicyWithoutATenantStore(t *testing.T) {
	t.Setenv("TENANT_ENABLED", "false")
	h := newStatusHarness(t)
	h.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", `{"properties":{"ssn":"full"}}`, "acme")
}

func TestNonAdminKeepsTheStatusCheck(t *testing.T) {
	h := newStatusHarness(t)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"other","name":"Other Corp"}`, "")

	for _, role := range []string{auth.RoleViewer, auth.RoleEditor} {
		active := mintTestToken(t, h.server, role, role+"-other", "other")
		if code, resp := h.call(active, "GET", "/api/v1/tenants/default", "", ""); code != http.StatusForbidden {
			t.Errorf("%s of an active tenant reads default = %d, want 403: %s", role, code, resp)
		}
	}

	h.want(http.StatusOK, "POST", "/api/v1/tenants/acme/suspend", "", "")
	for _, role := range []string{auth.RoleViewer, auth.RoleEditor} {
		user := mintTestToken(t, h.server, role, role+"-acme", "acme")
		for _, path := range []string{
			"/api/v1/tenants/acme",
			"/api/v1/tenants/acme/usage",
			"/v1/compliance/masking-policy/acme",
			"/nodes",
		} {
			if code, resp := h.call(user, "GET", path, "", ""); code != http.StatusForbidden {
				t.Errorf("%s of a suspended tenant: GET %s = %d, want 403: %s", role, path, code, resp)
			}
		}
		if code, resp := h.call(user, "POST", "/v1/compliance/masking-policy", `{}`, ""); code != http.StatusForbidden {
			t.Errorf("%s of a suspended tenant: POST policy = %d, want 403: %s", role, code, resp)
		}
	}
}
