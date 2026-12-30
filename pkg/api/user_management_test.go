package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/storage"
)

const (
	umAdminPassword = "Bootstrap-Admin-1"
	umOldPassword   = "Old-Password-1"
	umNewPassword   = "New-Password-2"
)

// userRig is a server on a data directory that can be started again.
type userRig struct {
	t       *testing.T
	dir     string
	graph   *storage.GraphStorage
	handler http.Handler
	admin   string
}

func newUserRig(t *testing.T) *userRig {
	t.Helper()
	t.Setenv("ADMIN_PASSWORD", umAdminPassword)
	r := &userRig{t: t, dir: t.TempDir()}
	r.start()
	t.Cleanup(func() { _ = r.graph.Close() })
	return r
}

func (r *userRig) start() {
	r.t.Helper()
	graph, err := storage.NewGraphStorage(filepath.Join(r.dir, "graph"))
	if err != nil {
		r.t.Fatalf("NewGraphStorage: %v", err)
	}
	srv, err := NewServerWithDataDir(graph, 0, r.dir)
	if err != nil {
		r.t.Fatalf("NewServerWithDataDir: %v", err)
	}
	mux := http.NewServeMux()
	srv.authRateLimiter = nil // these tests send more than its burst
	srv.registerRoutes(mux)
	r.graph, r.handler = graph, mux
	r.admin, _ = r.login("admin", umAdminPassword)
	if r.admin == "" {
		r.t.Fatal("the administrator cannot log in")
	}
}

func (r *userRig) restart() {
	r.t.Helper()
	if err := r.graph.Close(); err != nil {
		r.t.Fatalf("Close: %v", err)
	}
	r.start()
}

func (r *userRig) send(token, method, path string, body any) (int, map[string]any) {
	r.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		r.t.Fatalf("Marshal: %v", err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out) // a list or an empty body has no fields to read
	return rec.Code, out
}

func (r *userRig) login(name, password string) (access, refresh string) {
	r.t.Helper()
	code, out := r.send("", http.MethodPost, "/auth/login", map[string]string{"username": name, "password": password})
	if code != http.StatusOK {
		return "", ""
	}
	access, _ = out["access_token"].(string)
	refresh, _ = out["refresh_token"].(string)
	return access, refresh
}

func (r *userRig) create(name, role string) string {
	r.t.Helper()
	code, out := r.send(r.admin, http.MethodPost, "/api/users",
		map[string]string{"username": name, "password": umOldPassword, "role": role})
	user, _ := out["user"].(map[string]any)
	id, _ := user["id"].(string)
	if code != http.StatusCreated || id == "" {
		r.t.Fatalf("create %s: %d %v", name, code, out)
	}
	return id
}

func (r *userRig) must(want int, method, path string, body any) {
	r.t.Helper()
	if code, out := r.send(r.admin, method, path, body); code != want {
		r.t.Fatalf("%s %s = %d %v, want %d", method, path, code, out, want)
	}
}

func TestUserPassword_TheRouteChangesIt(t *testing.T) {
	r := newUserRig(t)
	id := r.create("kim", auth.RoleViewer)
	r.must(http.StatusOK, http.MethodPut, "/api/users/"+id+"/password", map[string]string{"new_password": umNewPassword})
	if access, _ := r.login("kim", umOldPassword); access != "" {
		t.Error("the old password still works")
	}
	if access, _ := r.login("kim", umNewPassword); access == "" {
		t.Error("the new password does not work")
	}
}

// A path below a user that no handler owns must not fall through to the
// handler of the user itself.
func TestUserRoutes_UnknownPathBelowAUser(t *testing.T) {
	r := newUserRig(t)
	id := r.create("kim", auth.RoleViewer)
	for _, tt := range []struct{ method, tail string }{
		{http.MethodDelete, "/password"},
		{http.MethodDelete, "/revoke-tokens"},
		{http.MethodGet, "/password"},
		{http.MethodPut, "/unknown"},
		{http.MethodPut, "/password/x"},
	} {
		if code, _ := r.send(r.admin, tt.method, "/api/users/"+id+tt.tail, map[string]string{"role": auth.RoleAdmin}); code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tt.method, tt.tail, code)
		}
	}
	code, out := r.send(r.admin, http.MethodGet, "/api/users/"+id, nil)
	if user, _ := out["user"].(map[string]any); code != http.StatusOK || user["role"] != auth.RoleViewer {
		t.Errorf("the user changed: %d %v", code, out)
	}
}

func TestUserChanges_SurviveARestart(t *testing.T) {
	r := newUserRig(t)
	r.create("created", auth.RoleEditor)
	deleted := r.create("deleted", auth.RoleAdmin)
	demoted := r.create("demoted", auth.RoleAdmin)
	password := r.create("password", auth.RoleViewer)
	revoked := r.create("revoked", auth.RoleViewer)
	oldAccess, oldRefresh := r.login("revoked", umOldPassword)
	r.restart()

	r.must(http.StatusOK, http.MethodDelete, "/api/users/"+deleted, nil)
	r.must(http.StatusOK, http.MethodPut, "/api/users/"+demoted, map[string]string{"role": auth.RoleViewer})
	r.must(http.StatusOK, http.MethodPut, "/api/users/"+password+"/password", map[string]string{"new_password": umNewPassword})
	r.must(http.StatusOK, http.MethodPost, "/api/users/"+revoked+"/revoke-tokens", nil)
	r.restart()

	if access, _ := r.login("created", umOldPassword); access == "" {
		t.Error("a created user is gone")
	}
	if access, _ := r.login("deleted", umOldPassword); access != "" {
		t.Error("a deleted user can log in again")
	}
	if _, out := r.send(r.admin, http.MethodGet, "/api/users/"+demoted, nil); out["user"].(map[string]any)["role"] != auth.RoleViewer {
		t.Errorf("the role is back: %v", out)
	}
	if access, _ := r.login("password", umOldPassword); access != "" {
		t.Error("the old password works again")
	}
	if access, _ := r.login("password", umNewPassword); access == "" {
		t.Error("the new password is gone")
	}
	if code, _ := r.send(oldAccess, http.MethodGet, "/nodes", nil); code != http.StatusUnauthorized {
		t.Errorf("a revoked access token = %d, want 401", code)
	}
	if code, _ := r.send("", http.MethodPost, "/auth/refresh", map[string]string{"refresh_token": oldRefresh}); code != http.StatusUnauthorized {
		t.Errorf("a revoked refresh token = %d, want 401", code)
	}
}

// The tokens of an administrator end with the rights of that administrator, on
// each route that accepts them.
func TestUserTokens_EndWithTheRights(t *testing.T) {
	r := newUserRig(t)
	changes := map[string]func(id string){
		"deleted": func(id string) { r.must(http.StatusOK, http.MethodDelete, "/api/users/"+id, nil) },
		"demoted": func(id string) {
			r.must(http.StatusOK, http.MethodPut, "/api/users/"+id, map[string]string{"role": auth.RoleViewer})
		},
		"revoked": func(id string) { r.must(http.StatusOK, http.MethodPost, "/api/users/"+id+"/revoke-tokens", nil) },
		"password": func(id string) {
			r.must(http.StatusOK, http.MethodPut, "/api/users/"+id+"/password", map[string]string{"new_password": umNewPassword})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			id := r.create(name, auth.RoleAdmin)
			access, refresh := r.login(name, umOldPassword)
			if code, _ := r.send(access, http.MethodGet, "/api/users", nil); code != http.StatusOK {
				t.Fatalf("before the change: %d", code)
			}
			if code, _ := r.send("", http.MethodPost, "/auth/refresh", map[string]string{"refresh_token": refresh}); code != http.StatusOK {
				t.Fatalf("refresh before the change: %d", code)
			}
			change(id)
			newUser := map[string]string{"username": "by-" + name, "password": umOldPassword, "role": auth.RoleAdmin}
			for _, req := range []struct {
				method, path string
				body         any
			}{
				{http.MethodGet, "/api/users", nil},
				{http.MethodPost, "/api/users", newUser},
				{http.MethodPost, "/auth/register", newUser},
				{http.MethodGet, "/auth/me", nil},
				{http.MethodGet, "/nodes", nil},
			} {
				if code, _ := r.send(access, req.method, req.path, req.body); code != http.StatusUnauthorized {
					t.Errorf("%s %s with the old token = %d, want 401", req.method, req.path, code)
				}
			}
			if code, _ := r.send("", http.MethodPost, "/auth/refresh", map[string]string{"refresh_token": refresh}); code != http.StatusUnauthorized {
				t.Errorf("the old refresh token = %d, want 401", code)
			}
		})
	}
}

// A change that cannot be saved is not done, and the answer says so with no
// detail of the file system.
func TestUserChanges_FailedSave(t *testing.T) {
	r := newUserRig(t)
	id := r.create("kim", auth.RoleViewer)
	// A directory at the name of the temporary file makes each save fail, also
	// for root.
	block := filepath.Join(r.dir, "auth", "users.json.tmp")
	if err := os.MkdirAll(filepath.Join(block, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/users", map[string]string{"username": "new", "password": umOldPassword, "role": auth.RoleViewer}},
		{http.MethodPost, "/auth/register", map[string]string{"username": "new", "password": umOldPassword, "role": auth.RoleViewer}},
		{http.MethodPut, "/api/users/" + id, map[string]string{"role": auth.RoleAdmin}},
		{http.MethodPut, "/api/users/" + id + "/password", map[string]string{"new_password": umNewPassword}},
		{http.MethodPost, "/api/users/" + id + "/revoke-tokens", nil},
		{http.MethodDelete, "/api/users/" + id, nil},
	} {
		code, out := r.send(r.admin, req.method, req.path, req.body)
		if code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d %v, want 500", req.method, req.path, code, out)
		}
		if text, _ := json.Marshal(out); strings.Contains(string(text), "users.json") || strings.Contains(string(text), r.dir) {
			t.Errorf("%s %s shows a path: %s", req.method, req.path, text)
		}
	}
	if access, _ := r.login("kim", umOldPassword); access == "" {
		t.Error("a change that failed took effect")
	}
	if access, _ := r.login("new", umOldPassword); access != "" {
		t.Error("a user that was not saved can log in")
	}
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	r.must(http.StatusOK, http.MethodDelete, "/api/users/"+id, nil)
	r.restart()
	if access, _ := r.login("kim", umOldPassword); access != "" {
		t.Error("the repeated delete did not reach the file")
	}
}
