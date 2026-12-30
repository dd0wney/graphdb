package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// secretPath is in each injected error. An answer that holds it leaks.
const secretPath = "/secret/data/tenants.json"

// faultStore is the real tenant document with a write that a test can fail.
type faultStore struct {
	*storage.GraphStorage
	err  error
	skip int // writes that succeed before err applies
}

func (f *faultStore) WriteTenantDocument(content []byte) error {
	if f.err != nil {
		if f.skip == 0 {
			return f.err
		}
		f.skip--
	}
	return f.GraphStorage.WriteTenantDocument(content)
}

// useFaultStore gives the server of h a registry that saves through a
// faultStore.
func useFaultStore(h *statusHarness) *faultStore {
	h.t.Helper()
	store := &faultStore{GraphStorage: h.server.graph}
	registry, err := tenant.OpenRegistry(store)
	if err != nil {
		h.t.Fatalf("OpenRegistry: %v", err)
	}
	h.server.registry = registry
	h.server.readState = func() requestState { return registry.State() }
	return store
}

func errorMessage(t *testing.T, resp string) string {
	t.Helper()
	var body ErrorResponse
	if err := json.Unmarshal([]byte(resp), &body); err != nil {
		t.Fatalf("decode %q: %v", resp, err)
	}
	return body.Message
}

// One case for each row of the failure table of the design, on each route that
// changes a tenant or a policy.
func TestTenantChange_Answers(t *testing.T) {
	const (
		notSaved = "The change was not saved."
		unknown  = "The result is not known. Send the request again."
		tooLarge = "The change was not saved: the tenant list and the masking policies are too large."
	)
	rows := map[string]struct {
		err  error
		code int
		text string
	}{
		"before the rename": {errors.New("write " + secretPath + ": no space"), 500, notSaved},
		"store closed":      {storage.ErrStorageClosed, 500, notSaved},
		"at the rename": {fmt.Errorf("%w: rename %s: input/output error",
			storage.ErrTenantDocumentUnknownResult, secretPath), 500, unknown},
		"above the limit": {fmt.Errorf("%w: %s", storage.ErrTenantDocumentTooLarge, secretPath), 413, tooLarge},
	}
	routes := []struct{ method, path, body, xTenant string }{
		{"POST", "/api/v1/tenants", `{"id":"newco","name":"New Co"}`, ""},
		{"PUT", "/api/v1/tenants/acme", `{"name":"Changed"}`, ""},
		{"POST", "/api/v1/tenants/acme/suspend", "", ""},
		{"POST", "/api/v1/tenants/idle/activate", "", ""},
		{"POST", "/v1/compliance/masking-policy", ssnPolicyBody, "acme"},
		{"DELETE", "/api/v1/tenants/acme", "", ""},
	}
	h := harnessOn(t, t.TempDir())
	store := useFaultStore(h)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"idle","name":"Idle Corp","status":"suspended"}`, "")
	for name, row := range rows {
		store.err = row.err
		for _, c := range routes {
			code, resp := h.call(h.admin, c.method, c.path, c.body, c.xTenant)
			if code != row.code || errorMessage(t, resp) != row.text {
				t.Errorf("%s: %s %s = %d %q, want %d %q", name, c.method, c.path,
					code, errorMessage(t, resp), row.code, row.text)
			}
			if strings.Contains(resp, "secret") {
				t.Errorf("%s: %s %s: the answer names a file: %s", name, c.method, c.path, resp)
			}
		}
	}
}

// The same two rows with the real storage, so the classes of its errors are
// checked too.
func TestTenantChange_RealFailuresNameNoPath(t *testing.T) {
	dir := t.TempDir()
	h := harnessOn(t, dir)

	big := `{"id":"big","name":"Big Corp","metadata":{"k":"` + strings.Repeat("a", 17<<20) + `"}}`
	code, resp := h.call(h.admin, "POST", "/api/v1/tenants", big, "")
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("a 17 MiB tenant = %d, want 413: %.200s", code, resp)
	}

	// A directory that is not empty, at the target of the rename.
	path := filepath.Join(dir, "tenants.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	resp = h.want(http.StatusInternalServerError, "POST", "/api/v1/tenants", `{"id":"newco","name":"New Co"}`, "")
	if got := errorMessage(t, resp); got != "The result is not known. Send the request again." {
		t.Errorf("a failed rename answers %q", got)
	}
	if strings.Contains(resp, dir) || strings.Contains(resp, "tenants.json") {
		t.Errorf("the answer names a file: %s", resp)
	}
}

// deleteFixture is a tenant with a record, data and a policy.
func deleteFixture(t *testing.T) (h *statusHarness, store *faultStore, dir string) {
	t.Helper()
	dir = t.TempDir()
	h = harnessOn(t, dir)
	store = useFaultStore(h)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants",
		`{"id":"acme","name":"Acme Corp","description":"d","metadata":{"region":"au"},"quota":{"max_nodes":7}}`, "")
	h.want(http.StatusOK, "POST", "/v1/compliance/masking-policy", ssnPolicyBody, "acme")
	seedSSN(h, "acme")
	return h, store, dir
}

// wantTenant checks the status, the policy and the number of nodes of acme.
func wantTenant(h *statusHarness, when string, status tenant.TenantStatus, policy bool, nodes uint64) {
	h.t.Helper()
	state := h.server.registry.State()
	record, err := state.Get("acme")
	if err != nil {
		h.t.Fatalf("%s: %v", when, err)
	}
	if record.Status != status {
		h.t.Errorf("%s: status = %q, want %q", when, record.Status, status)
	}
	if _, err := state.Policy("acme"); (err == nil) != policy {
		h.t.Errorf("%s: policy present = %v, want %v", when, err == nil, policy)
	}
	if got := h.server.graph.CountNodesForTenant("acme"); got != nodes {
		h.t.Errorf("%s: nodes = %d, want %d", when, got, nodes)
	}
}

// wantCompleteDelete repeats the delete and checks the final record.
func wantCompleteDelete(h *statusHarness) {
	h.t.Helper()
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
	wantTenant(h, "after the repeated delete", tenant.TenantStatusDeleted, false, 0)
	record, err := h.server.registry.State().Get("acme")
	if err != nil {
		h.t.Fatal(err)
	}
	final := tenant.Tenant{ID: "acme", Status: tenant.TenantStatusDeleted,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt}
	if !reflect.DeepEqual(*record, final) || record.CreatedAt == 0 || record.UpdatedAt == 0 {
		h.t.Errorf("the final record holds more than ID, status and times: %+v", *record)
	}
	// A repeat of a completed delete also succeeds.
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
}

const deleteNotComplete = "The delete is not complete. Send the request again."

// The first step is the save of "suspended". When it fails, nothing of the
// tenant goes away.
func TestDeleteTenant_FailureAtTheSuspend(t *testing.T) {
	h, store, _ := deleteFixture(t)
	store.err = errors.New("write " + secretPath)

	resp := h.want(http.StatusInternalServerError, "DELETE", "/api/v1/tenants/acme", "", "")
	if got := errorMessage(t, resp); got != "The change was not saved." {
		t.Errorf("answer = %q", got)
	}
	wantTenant(h, "after the failure", tenant.TenantStatusActive, true, 1)

	store.err = nil
	wantCompleteDelete(h)
}

func TestDeleteTenant_FailureAtTheData(t *testing.T) {
	// Each entry puts a directory that is not empty where a step must remove
	// or replace a file.
	for name, blocked := range map[string]string{
		"search snapshot": filepath.Join("lsa", "acme.lsa"),
		"WAL compaction":  "snapshot.mmap",
	} {
		t.Run(name, func(t *testing.T) {
			h, store, dir := deleteFixture(t)
			path := filepath.Join(dir, blocked)
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
				t.Fatal(err)
			}

			resp := h.want(http.StatusInternalServerError, "DELETE", "/api/v1/tenants/acme", "", "")
			if got := errorMessage(t, resp); got != deleteNotComplete {
				t.Errorf("answer = %q", got)
			}
			if strings.Contains(resp, dir) {
				t.Errorf("the answer names a file: %s", resp)
			}
			wantTenant(h, "after the failure", tenant.TenantStatusSuspended, true, 0)
			// The delete does not run any more, so the administrator decides.
			h.want(http.StatusOK, "POST", "/api/v1/tenants/acme/activate", "", "")
			h.want(http.StatusOK, "POST", "/api/v1/tenants/acme/suspend", "", "")
			if code, _ := h.call(mintTestToken(t, h.server, auth.RoleViewer, "viewer-acme", "acme"), "GET", "/nodes", "", ""); code != http.StatusForbidden {
				t.Errorf("a data request after the failure = %d, want 403", code)
			}

			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			store.err = nil
			wantCompleteDelete(h)
		})
	}
}

// An activate that arrives while a delete runs would open the tenant, and its
// clients could write data that the delete does not see.
func TestDeleteTenant_NoActivateWhileItRuns(t *testing.T) {
	h, _, _ := deleteFixture(t)
	for i := range 2000 {
		if _, err := h.server.graph.CreateNodeWithTenant("acme", []string{"N"}, map[string]storage.Value{"i": storage.IntValue(int64(i))}); err != nil {
			t.Fatal(err)
		}
	}
	activated := make(chan int, 1)
	go func() {
		for {
			record, err := h.server.registry.State().Get("acme")
			if err != nil || record.Status != tenant.TenantStatusActive {
				break
			}
			time.Sleep(50 * time.Microsecond)
		}
		code, _ := h.call(h.admin, "POST", "/api/v1/tenants/acme/activate", "", "")
		activated <- code
	}()
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
	if code := <-activated; code != http.StatusConflict {
		t.Errorf("an activate during the delete = %d, want 409", code)
	}
}

func TestDeleteTenant_FailureAtTheFinalRecord(t *testing.T) {
	for name, cause := range map[string]error{
		"not saved": errors.New("write " + secretPath),
		"unknown":   fmt.Errorf("%w: %s", storage.ErrTenantDocumentUnknownResult, secretPath),
	} {
		t.Run(name, func(t *testing.T) {
			h, store, _ := deleteFixture(t)
			store.err, store.skip = cause, 1

			resp := h.want(http.StatusInternalServerError, "DELETE", "/api/v1/tenants/acme", "", "")
			if got := errorMessage(t, resp); got != deleteNotComplete {
				t.Errorf("answer = %q", got)
			}
			if strings.Contains(resp, "secret") {
				t.Errorf("the answer names a file: %s", resp)
			}
			wantTenant(h, "after the failure", tenant.TenantStatusSuspended, true, 0)

			store.err = nil
			wantCompleteDelete(h)
		})
	}
}

// With TENANT_ENABLED=false a tenant needs no record, and the setting must not
// open a tenant that was suspended or deleted before.
func TestTenantsDisabled_StillRefusesSuspendedAndDeleted(t *testing.T) {
	dir := t.TempDir()
	first := harnessOn(t, dir)
	first.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"idle","name":"Idle Corp","status":"suspended"}`, "")
	first.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"gone","name":"Gone Corp"}`, "")
	first.want(http.StatusOK, "DELETE", "/api/v1/tenants/gone", "", "")
	first.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"live","name":"Live Corp"}`, "")

	t.Setenv("TENANT_ENABLED", "false")
	h := harnessOn(t, copyDataDir(t, dir))
	for id, want := range map[string]int{"norecord": 200, "live": 200, "default": 200, "idle": 403, "gone": 403} {
		viewer := mintTestToken(t, h.server, auth.RoleViewer, "viewer-"+id, id)
		for who, req := range map[string]struct{ token, xTenant string }{
			"viewer": {viewer, ""}, "admin": {h.admin, id},
		} {
			if code, resp := h.call(req.token, "GET", "/nodes", "", req.xTenant); code != want {
				t.Errorf("%s of %s = %d, want %d: %s", who, id, code, want, resp)
			}
			if code, resp := h.call(req.token, "POST", "/query", ssnQueryBody, req.xTenant); code != want {
				t.Errorf("%s query of %s = %d, want %d: %s", who, id, code, want, resp)
			}
		}
	}
}
