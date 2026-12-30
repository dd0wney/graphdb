package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

// backupSuccessCount reads the current graphdb_backup_total{result="success"}
// value. The default metrics registry is shared across tests, so callers
// assert on the delta rather than an absolute count.
func backupSuccessCount(t *testing.T, server *Server) float64 {
	t.Helper()
	c, err := server.metricsRegistry.BackupsTotal.GetMetricWithLabelValues("success")
	if err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.Counter.GetValue()
}

// backupReq issues a request to handleBackup wrapped in requireAdmin. The
// caller's role is one of auth.RoleAdmin / auth.RoleViewer (plain strings).
// We use distinct literal usernames to avoid conflicts between sub-tests.
func backupReq(t *testing.T, server *Server, role, username, method string) *httptest.ResponseRecorder {
	t.Helper()
	user, err := server.userStore.CreateUser(username, "Password123!", role)
	if err != nil {
		t.Fatal(err)
	}
	token, err := server.jwtManager.GenerateToken(user.ID, user.Username, user.Role)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/admin/backup", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	server.requireAdmin(server.handleBackup)(rr, req)
	return rr
}

// TestHandleBackup_AdminGetsGzip verifies that an admin POST returns 200 with
// a non-empty gzip body and the expected download headers.
func TestHandleBackup_AdminGetsGzip(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	rr := backupReq(t, server, "admin", "admin-backup-user", http.MethodPost)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/gzip" {
		t.Errorf("Content-Type = %q, want application/gzip", ct)
	}
	if cd := rr.Header().Get("Content-Disposition"); cd == "" {
		t.Error("missing Content-Disposition")
	}
	if rr.Body.Len() == 0 {
		t.Error("empty archive body")
	}
}

// TestHandleBackup_RecordsMetrics verifies a successful backup increments the
// success counter.
func TestHandleBackup_RecordsMetrics(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	before := backupSuccessCount(t, server)
	rr := backupReq(t, server, "admin", "admin-backup-metrics", http.MethodPost)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if after := backupSuccessCount(t, server); after-before != 1 {
		t.Errorf("success counter delta = %v, want 1", after-before)
	}
}

// TestHandleBackup_NonAdminForbidden verifies that a viewer (non-admin) POST
// is rejected with 403 before the handler body runs.
func TestHandleBackup_NonAdminForbidden(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	rr := backupReq(t, server, "viewer", "viewer-backup-user", http.MethodPost)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rr.Code)
	}
}

// TestHandleBackup_MethodNotAllowed verifies that a non-POST verb from an
// admin is rejected with 405.
func TestHandleBackup_MethodNotAllowed(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	rr := backupReq(t, server, "admin", "admin-backup-user2", http.MethodGet)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rr.Code)
	}
}

// TestHandleBackup_WaitsForTheWALCompactionHold verifies that the handler opens
// the backup files under the hold that keeps CompactWAL out.
func TestHandleBackup_WaitsForTheWALCompactionHold(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	done := make(chan *httptest.ResponseRecorder, 1)
	err := server.graph.HoldWALCompaction(func() error {
		go func() {
			rr := httptest.NewRecorder()
			server.handleBackup(rr, httptest.NewRequest(http.MethodPost, "/admin/backup", nil))
			done <- rr
		}()
		select {
		case <-done:
			t.Error("the backup finished while WAL compaction was held")
			done <- nil
		case <-time.After(500 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if rr := <-done; rr != nil && rr.Code != http.StatusOK {
		t.Errorf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
}

// TestHandleBackup_OpenFailureGives500 verifies that a file the backup cannot
// open fails the request before any archive byte goes out.
func TestHandleBackup_OpenFailureGives500(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	auth := filepath.Join(server.dataDir, "auth")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(auth, "absent"), filepath.Join(auth, "dangling")); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	server.handleBackup(rr, httptest.NewRequest(http.MethodPost, "/admin/backup", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
}
