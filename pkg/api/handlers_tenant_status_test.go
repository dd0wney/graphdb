package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dd0wney/graphdb/pkg/auth"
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
