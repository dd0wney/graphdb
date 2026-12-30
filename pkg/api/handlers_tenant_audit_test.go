package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/audit"
	"github.com/dd0wney/graphdb/pkg/encryption"
	"github.com/dd0wney/graphdb/pkg/storage"
)

// onlyEvent returns the one event that matches, and fails on another number.
func onlyEvent(h *statusHarness, when string, filter audit.Filter) *audit.Event {
	h.t.Helper()
	events := h.server.inMemoryAuditLogger.GetEvents(&filter)
	if len(events) != 1 {
		h.t.Errorf("%s: %d events match %+v, want 1", when, len(events), filter)
		return &audit.Event{}
	}
	return events[0]
}

// wantNoContent fails when an event holds a property name or value, a strategy
// or a part of a tenant record.
func wantNoContent(h *statusHarness) {
	h.t.Helper()
	events := h.server.inMemoryAuditLogger.GetEvents(nil)
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			h.t.Fatal(err)
		}
		for _, content := range []string{"ssn", restartSSN, `"full"`, "Acme Corp", "New Co", "Changed", "region", "secret"} {
			if strings.Contains(string(data), content) {
				h.t.Errorf("an audit event holds %q: %s", content, data)
			}
		}
	}
}

func TestAudit_FailedAndUnknownSaves(t *testing.T) {
	rows := map[string]error{
		"The change was not saved.": errors.New("write " + secretPath),
		"The result is not known. Send the request again.": fmt.Errorf("%w: %s",
			storage.ErrTenantDocumentUnknownResult, secretPath),
		"The change was not saved: the tenant list and the masking policies are too large.": fmt.Errorf("%w: %s",
			storage.ErrTenantDocumentTooLarge, secretPath),
	}
	routes := []struct {
		method, path, body, xTenant string
		tenantID                    string
		action                      audit.Action
		resource                    audit.ResourceType
		resourceID                  string
	}{
		{"POST", "/api/v1/tenants", `{"id":"newco","name":"New Co"}`, "", "newco", audit.ActionCreate, "tenant", "newco"},
		{"PUT", "/api/v1/tenants/acme", `{"name":"Changed"}`, "", "acme", audit.ActionUpdate, "tenant", "acme"},
		{"POST", "/api/v1/tenants/acme/suspend", "", "", "acme", audit.ActionUpdate, "tenant", "acme"},
		{"POST", "/api/v1/tenants/idle/activate", "", "", "idle", audit.ActionUpdate, "tenant", "idle"},
		{"POST", "/v1/compliance/masking-policy", ssnPolicyBody, "acme", "acme", audit.ActionUpdate, audit.ResourceCompliance, "masking-policy/acme"},
		{"DELETE", "/api/v1/tenants/acme", "", "", "acme", audit.ActionDelete, "tenant", "acme"},
	}
	h := harnessOn(t, t.TempDir())
	store := useFaultStore(h)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"idle","name":"Idle Corp","status":"suspended"}`, "")
	for message, cause := range rows {
		store.err = cause
		for _, c := range routes {
			h.server.inMemoryAuditLogger.Clear()
			h.call(h.admin, c.method, c.path, c.body, c.xTenant)
			when := c.method + " " + c.path + ": " + message
			event := onlyEvent(h, when, audit.Filter{Status: audit.StatusFailure})
			if event.TenantID != c.tenantID || event.Action != c.action || event.ResourceType != c.resource ||
				event.ResourceID != c.resourceID || event.ErrorMessage != message || event.Username == "" {
				t.Errorf("%s: event = %+v", when, *event)
			}
			wantNoContent(h)
		}
	}
}

// A request that the registry refuses saves nothing, and it is not a failed
// save.
func TestAudit_ARefusedRequestIsNoFailedSave(t *testing.T) {
	h := harnessOn(t, t.TempDir())
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.server.inMemoryAuditLogger.Clear()
	h.want(http.StatusConflict, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	h.want(http.StatusNotFound, "POST", "/api/v1/tenants/absent/suspend", "", "")
	if events := h.server.inMemoryAuditLogger.GetEvents(nil); len(events) != 0 {
		t.Errorf("events = %v, want none", events)
	}
}

func TestAudit_DeleteNotComplete(t *testing.T) {
	incomplete := audit.Filter{TenantID: "acme", Action: audit.ActionDelete, ResourceType: "tenant",
		ResourceID: "acme", Status: audit.StatusFailure}
	wantStep := func(h *statusHarness, step string) {
		t.Helper()
		found := 0
		for _, event := range h.server.inMemoryAuditLogger.GetEvents(&incomplete) {
			if event.ErrorMessage == deleteNotComplete && event.Metadata["step"] == step {
				found++
			}
		}
		if found != 1 {
			t.Errorf("%d events for an incomplete delete at %q, want 1", found, step)
		}
		if got := h.server.inMemoryAuditLogger.GetEvents(&audit.Filter{ResourceType: audit.ResourceCompliance, Action: audit.ActionDelete}); len(got) != 0 {
			t.Errorf("the delete is not complete, and an event says that the policy is gone")
		}
		wantNoContent(h)
	}

	t.Run("data", func(t *testing.T) {
		h, _, dir := deleteFixture(t)
		if err := os.MkdirAll(filepath.Join(dir, "lsa", "acme.lsa", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		h.server.inMemoryAuditLogger.Clear()
		h.want(http.StatusInternalServerError, "DELETE", "/api/v1/tenants/acme", "", "")
		wantStep(h, "LSA snapshot cleanup")
	})
	t.Run("final record", func(t *testing.T) {
		h, store, _ := deleteFixture(t)
		store.err, store.skip = errors.New("write "+secretPath), 1
		h.server.inMemoryAuditLogger.Clear()
		h.want(http.StatusInternalServerError, "DELETE", "/api/v1/tenants/acme", "", "")
		wantStep(h, "final record")
		// The save of the final record failed, which is an event of its own.
		saves := 0
		for _, event := range h.server.inMemoryAuditLogger.GetEvents(&incomplete) {
			if event.ErrorMessage == "The change was not saved." {
				saves++
			}
		}
		if saves != 1 {
			t.Errorf("%d events for the failed save, want 1", saves)
		}
	})
}

// A process that stops during a delete leaves a suspended tenant. The event
// tells an operator why.
func TestAudit_ADeleteSuspendsFirst(t *testing.T) {
	h, _, _ := deleteFixture(t)
	h.server.inMemoryAuditLogger.Clear()
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
	event := onlyEvent(h, "two deletes", audit.Filter{ResourceID: "acme", Action: audit.ActionUpdate})
	if event.Status != audit.StatusSuccess || event.Metadata["action"] != "suspend" || event.Metadata["cause"] != "delete" || event.Username == "" {
		t.Errorf("event = %+v", *event)
	}
}

func TestAudit_ADeleteThatRemovesAPolicy(t *testing.T) {
	removed := audit.Filter{ResourceType: audit.ResourceCompliance, Action: audit.ActionDelete}
	h, _, _ := deleteFixture(t)
	// The successful changes of the fixture hold no content either.
	wantNoContent(h)
	h.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"bare","name":"Bare Corp"}`, "")
	h.server.inMemoryAuditLogger.Clear()

	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/bare", "", "")
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")
	h.want(http.StatusOK, "DELETE", "/api/v1/tenants/acme", "", "")

	event := onlyEvent(h, "after three deletes", removed)
	if event.TenantID != "acme" || event.ResourceID != "masking-policy/acme" ||
		event.Status != audit.StatusSuccess || event.Username == "" {
		t.Errorf("event = %+v", *event)
	}
	wantNoContent(h)
}

func TestAudit_AStartWithANewRegistry(t *testing.T) {
	created := audit.Filter{ResourceID: "tenant-registry"}
	dir := t.TempDir()
	first := harnessOn(t, dir)
	event := onlyEvent(first, "first start", created)
	if event.Action != audit.ActionCreate || event.Status != audit.StatusSuccess || event.TenantID != "default" {
		t.Errorf("event = %+v", *event)
	}

	second := harnessOn(t, copyDataDir(t, dir))
	if got := second.server.inMemoryAuditLogger.GetEvents(&created); len(got) != 0 {
		t.Errorf("a normal start has %d events of a new registry", len(got))
	}
}

// A file that was plain before the key can still be in an old backup, so an
// operator must see when it changed.
func TestAudit_AStartThatEncryptsTheFile(t *testing.T) {
	encrypted := audit.Filter{ResourceID: "tenant-registry", Action: audit.ActionUpdate}
	dir := t.TempDir()
	if got := harnessOn(t, dir).server.inMemoryAuditLogger.GetEvents(&encrypted); len(got) != 0 {
		t.Errorf("a start without a key has %d events of an encryption", len(got))
	}
	dir = copyDataDir(t, dir)

	engine, err := encryption.NewEngine(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	for start, want := range []int{1, 0} {
		graph, err := storage.NewGraphStorageWithConfig(storage.StorageConfig{DataDir: dir, EncryptionEngine: engine})
		if err != nil {
			t.Fatal(err)
		}
		server, err := NewServerWithDataDir(graph, 0, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		events := server.inMemoryAuditLogger.GetEvents(&encrypted)
		if len(events) != want {
			t.Errorf("start %d with the key: %d events of an encryption, want %d", start+1, len(events), want)
		}
		if err := graph.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartLogsATenantWithDataItShouldNotHave(t *testing.T) {
	dir := t.TempDir()
	first := harnessOn(t, dir)
	first.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"acme","name":"Acme Corp"}`, "")
	seedSSN(first, "acme")
	seedSSN(first, "default")
	seedSSN(first, "orphan")
	node := seedSSN(first, "emptied")
	if err := first.server.graph.DeleteNodeForTenant(node, "emptied"); err != nil {
		t.Fatal(err)
	}
	// A write that passed the status check before a delete can land after it.
	first.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"erased","name":"Erased Corp"}`, "")
	first.want(http.StatusOK, "DELETE", "/api/v1/tenants/erased", "", "")
	seedSSN(first, "erased")
	copied := copyDataDir(t, dir)

	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	harnessOn(t, copied)
	log.SetOutput(os.Stderr)

	for text, id := range map[string]string{"no tenant record": `"orphan"`, "deleted and still has data": `"erased"`} {
		var lines []string
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.Contains(line, text) {
				lines = append(lines, line)
			}
		}
		if len(lines) != 1 || !strings.Contains(lines[0], id) {
			t.Errorf("lines with %q = %q, want one about %s", text, lines, id)
		}
	}
}
