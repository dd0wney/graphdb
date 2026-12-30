package tenant

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
)

// memStore is a DocumentStore that a test can fail or pause.
type memStore struct {
	mu       sync.Mutex
	content  []byte
	writes   int
	readErr  error
	writeErr error
	entered  chan struct{} // gets one value when a write starts, if not nil
	release  chan struct{} // a write waits for it, if not nil
	delay    time.Duration
}

func (m *memStore) ReadTenantDocument() ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readErr != nil {
		return nil, false, m.readErr
	}
	return bytes.Clone(m.content), m.content != nil, nil
}

func (m *memStore) WriteTenantDocument(content []byte) error {
	m.mu.Lock()
	entered, release, delay := m.entered, m.release, m.delay
	m.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if release != nil {
		<-release
	}
	time.Sleep(delay)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	if m.writeErr != nil {
		return m.writeErr
	}
	m.content = bytes.Clone(content)
	return nil
}

func (m *memStore) saved() (string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return string(m.content), m.writes
}

func openRegistry(t *testing.T, store DocumentStore) *Registry {
	t.Helper()
	r, err := OpenRegistry(store)
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	return r
}

func mustCreate(t *testing.T, r *Registry, tn *Tenant) {
	t.Helper()
	if err := r.Create(tn); err != nil {
		t.Fatalf("Create %s: %v", tn.ID, err)
	}
}

func mustGet(t *testing.T, r *Registry, id string) *Tenant {
	t.Helper()
	tn, err := r.State().Get(id)
	if err != nil {
		t.Fatalf("Get %s: %v", id, err)
	}
	return tn
}

func mustSetPolicy(t *testing.T, r *Registry, id string, p *masking.Policy) {
	t.Helper()
	if _, err := r.SetPolicy(id, p); err != nil {
		t.Fatalf("SetPolicy %s: %v", id, err)
	}
}

func ssnPolicy() *masking.Policy {
	return &masking.Policy{Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyFull}}
}

func TestOpenRegistry_NewStore(t *testing.T) {
	store := &memStore{}
	r := openRegistry(t, store)
	if !r.Created() {
		t.Error("Created = false for a store with no document")
	}
	def := mustGet(t, r, DefaultTenantID)
	if def.Status != TenantStatusActive || def.Quota != nil {
		t.Errorf("default tenant = %+v, want active with no quota", def)
	}
	if _, writes := store.saved(); writes != 1 {
		t.Errorf("writes = %d, want 1", writes)
	}

	again := openRegistry(t, store)
	if again.Created() {
		t.Error("Created = true for a store with a document")
	}
	if _, writes := store.saved(); writes != 1 {
		t.Errorf("a normal start wrote the document again: writes = %d", writes)
	}
}

func TestOpenRegistry_WithoutAStore(t *testing.T) {
	r := openRegistry(t, nil)
	mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp"})
	mustGet(t, r, "acme")
}

func TestOpenRegistry_AddsAnAbsentDefaultTenant(t *testing.T) {
	store := &memStore{content: []byte(`{"tenants":[],"masking_policies":{}}`)}
	r := openRegistry(t, store)
	mustGet(t, r, DefaultTenantID)
	if content, _ := store.saved(); !strings.Contains(content, `"id":"default"`) {
		t.Errorf("the default tenant was not saved: %s", content)
	}
}

func TestOpenRegistry_Refuses(t *testing.T) {
	cause := errors.New("cannot read")
	if r, err := OpenRegistry(&memStore{readErr: cause}); !errors.Is(err, cause) || r != nil {
		t.Errorf("read error: OpenRegistry = %v, %v; want no registry and the cause", r, err)
	}
	if r, err := OpenRegistry(&memStore{writeErr: cause}); !errors.Is(err, cause) || r != nil {
		t.Errorf("first write fails: OpenRegistry = %v, %v; want no registry and the cause", r, err)
	}
	bad := &memStore{content: []byte(`{"tenants":[],"masking_policies":{},"extra":1}`)}
	if r, err := OpenRegistry(bad); !errors.Is(err, storage.ErrTenantDocumentDamaged) || r != nil {
		t.Errorf("unknown field: OpenRegistry = %v, %v; want ErrTenantDocumentDamaged", r, err)
	}
	if _, writes := bad.saved(); writes != 0 {
		t.Errorf("a refused start wrote the document: writes = %d", writes)
	}
}

// A store that declares that it keeps nothing gives a registry in memory.
func TestOpenRegistry_StoreThatDoesNotPersist(t *testing.T) {
	r := openRegistry(t, &memStore{writeErr: fmt.Errorf("%w: test", storage.ErrEphemeralStore)})
	mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp"})
	mustGet(t, r, "acme")
}

func TestDecodeState_Refuses(t *testing.T) {
	const good = `{"id":"acme","name":"Acme Corp","status":"active","created_at":1,"updated_at":1}`
	doc := func(tenants, policies string) string {
		return `{"tenants":[` + tenants + `],"masking_policies":{` + policies + `}}`
	}
	if _, err := decodeState([]byte(doc(good, `"x":{"auto_detect":true,"updated_at":"2026-12-30T00:00:00Z"}`))); err != nil {
		t.Fatalf("control: %v", err)
	}
	cases := map[string]string{
		"unknown field on the top":  `{"tenants":[],"masking_policies":{},"secretfield":1}`,
		"unknown field of a tenant": doc(`{"id":"acme","status":"active","secretfield":1}`, ""),
		"unknown field of a quota":  doc(`{"id":"acme","status":"active","quota":{"secretfield":1}}`, ""),
		"unknown field of a policy": doc(good, `"acme":{"auto_detect":true,"secretfield":1}`),
		"duplicate tenant ID":       doc(good+","+good, ""),
		"invalid tenant ID":         doc(`{"id":"a b","status":"active"}`, ""),
		"unknown status":            doc(`{"id":"acme","status":"secretfield"}`, ""),
		"no status":                 doc(`{"id":"acme"}`, ""),
		"null tenant":               doc(`null`, ""),
		"null policy":               doc(good, `"acme":null`),
		"null document":             `null`,
		"no tenant section":         `{"masking_policies":{}}`,
		"no policy section":         `{"tenants":[]}`,
		"a second value":            doc(good, "") + `{}`,
		"not JSON":                  `secretfield`,
	}
	for name, content := range cases {
		_, err := decodeState([]byte(content))
		if !errors.Is(err, storage.ErrTenantDocumentDamaged) {
			t.Errorf("%s: decodeState = %v, want ErrTenantDocumentDamaged", name, err)
			continue
		}
		if strings.Contains(err.Error(), "secretfield") || strings.Contains(err.Error(), "acme") {
			t.Errorf("%s: the error text holds bytes of the file: %v", name, err)
		}
	}
}

// The masker uses "partial" for a strategy that it does not know, so a server
// that reads one could show more than the policy permits.
func TestDecodeState_RefusesAnUnknownMaskingStrategy(t *testing.T) {
	for _, strategy := range []string{"secretstrategy", "", "Full"} {
		content := `{"tenants":[],"masking_policies":{"acme":{"properties":{"secretproperty":"` +
			strategy + `"},"auto_detect":false,"updated_at":"2026-12-30T00:00:00Z"}}}`
		_, err := decodeState([]byte(content))
		if !errors.Is(err, storage.ErrTenantDocumentDamaged) {
			t.Errorf("strategy %q: decodeState = %v, want ErrTenantDocumentDamaged", strategy, err)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("strategy %q: the error text holds bytes of the file: %v", strategy, err)
		}
	}
}

func TestRegistry_SetPolicyRefusesAnUnknownStrategy(t *testing.T) {
	store := &memStore{}
	r := openRegistry(t, store)
	mustSetPolicy(t, r, "acme", ssnPolicy())
	content, writes := store.saved()

	_, err := r.SetPolicy("acme", &masking.Policy{
		Properties: map[string]masking.MaskingStrategy{"ssn": "secretstrategy"},
	})
	if !errors.Is(err, ErrNotSaved) {
		t.Fatalf("SetPolicy = %v, want ErrNotSaved", err)
	}
	if after, n := store.saved(); after != content || n != writes {
		t.Errorf("the document changed after %d writes: %s", n-writes, after)
	}
	policy, err := r.State().Policy("acme")
	if err != nil || policy.Properties["ssn"] != masking.StrategyFull {
		t.Errorf("the policy = %v, %v; want the old one", policy, err)
	}
}

// The round trip uses the real storage, so it also checks that the hash of the
// file fits after a restart.
func TestRegistry_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	open := func() (*Registry, *storage.GraphStorage) {
		gs, err := storage.NewGraphStorage(dir)
		if err != nil {
			t.Fatalf("open storage: %v", err)
		}
		return openRegistry(t, gs), gs
	}
	r, gs := open()
	mustCreate(t, r, &Tenant{
		ID: "acme", Name: "Acme <Corp>", Description: "a \u2028 & b", Status: TenantStatusSuspended,
		Quota:    &TenantQuota{MaxNodes: 1000, MaxEdges: -1, MaxStorageBytes: 5},
		Metadata: map[string]string{"region": "au", "bad": "x\xffy", "key\xfe": "v"},
	})
	mustCreate(t, r, &Tenant{ID: "gone", Name: "Gone Corp"})
	if _, err := r.FinishDelete("gone"); err != nil {
		t.Fatalf("FinishDelete: %v", err)
	}
	mustSetPolicy(t, r, "acme", &masking.Policy{
		Properties: map[string]masking.MaskingStrategy{"ssn": masking.StrategyFull, "email": masking.StrategyNone},
		AutoDetect: true,
	})
	mustSetPolicy(t, r, "norecord", ssnPolicy())
	mustSetPolicy(t, r, "emptyprops", &masking.Policy{Properties: map[string]masking.MaskingStrategy{}})
	mustSetPolicy(t, r, "nilprops", &masking.Policy{})

	ids := []string{"acme", "norecord", "emptyprops", "nilprops"}
	policies := func(r *Registry) map[string]*masking.Policy {
		out := map[string]*masking.Policy{}
		for _, id := range ids {
			p, err := r.State().Policy(id)
			if err != nil {
				t.Fatalf("Policy %s: %v", id, err)
			}
			out[id] = p
		}
		return out
	}
	records := func(r *Registry) []*Tenant {
		all := r.State().ListAll()
		sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
		return all
	}
	wantTenants, wantPolicies := records(r), policies(r)
	if len(wantTenants) != 3 {
		t.Fatalf("records before the restart = %d, want 3", len(wantTenants))
	}

	if err := gs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	r, gs = open()
	defer func() {
		if err := gs.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	if got := records(r); !reflect.DeepEqual(got, wantTenants) {
		t.Errorf("tenants after the restart:\n got %+v\nwant %+v", got, wantTenants)
	}
	if got := policies(r); !reflect.DeepEqual(got, wantPolicies) {
		t.Errorf("policies after the restart:\n got %+v\nwant %+v", got, wantPolicies)
	}
}

func TestRegistry_FailedSaveKeepsTheOldState(t *testing.T) {
	cause := errors.New("disk says no")
	failures := map[string]struct {
		err   error
		want  error
		never []error
	}{
		"before the rename": {cause, ErrNotSaved, []error{ErrResultUnknown, ErrDocumentTooLarge}},
		"unknown result": {fmt.Errorf("%w: %w", storage.ErrTenantDocumentUnknownResult, cause),
			ErrResultUnknown, []error{ErrNotSaved, ErrDocumentTooLarge}},
		"too large": {fmt.Errorf("%w: %w", storage.ErrTenantDocumentTooLarge, cause),
			ErrDocumentTooLarge, []error{ErrNotSaved, ErrResultUnknown}},
	}
	changes := map[string]func(*Registry) error{
		"Create": func(r *Registry) error { return r.Create(&Tenant{ID: "newco", Name: "New Co"}) },
		"Update": func(r *Registry) error {
			_, err := r.Update("acme", func(tn *Tenant) error { tn.Name = "Changed"; return nil })
			return err
		},
		"Suspend":  func(r *Registry) error { return r.Suspend("acme") },
		"Activate": func(r *Registry) error { return r.Activate("idle") },
		"FinishDelete": func(r *Registry) error {
			removed, err := r.FinishDelete("acme")
			if removed {
				return errors.New("reported a removed policy")
			}
			return err
		},
		"SetPolicy": func(r *Registry) error {
			_, err := r.SetPolicy("acme", &masking.Policy{})
			return err
		},
	}
	for failure, f := range failures {
		for name, change := range changes {
			store := &memStore{}
			r := openRegistry(t, store)
			mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp"})
			mustCreate(t, r, &Tenant{ID: "idle", Name: "Idle Corp", Status: TenantStatusSuspended})
			mustSetPolicy(t, r, "acme", ssnPolicy())
			before := r.State()
			content, _ := store.saved()

			store.writeErr = f.err
			err := change(r)
			if !errors.Is(err, f.want) || !errors.Is(err, cause) {
				t.Errorf("%s, %s: error = %v, want %v with its cause", failure, name, err, f.want)
			}
			for _, never := range f.never {
				if errors.Is(err, never) {
					t.Errorf("%s, %s: error is also %v", failure, name, never)
				}
			}
			if r.State() != before {
				t.Errorf("%s, %s: the state changed although the save failed", failure, name)
			}
			if after, _ := store.saved(); after != content {
				t.Errorf("%s, %s: the document changed", failure, name)
			}
		}
	}
}

// The registry never writes a document that the next start would refuse.
func TestRegistry_NeverSavesWhatItCannotRead(t *testing.T) {
	store := &memStore{}
	r := openRegistry(t, store)
	content, _ := store.saved()
	err := r.Create(&Tenant{ID: "acme", Name: "Acme Corp", Status: "paused"})
	if !errors.Is(err, ErrNotSaved) {
		t.Errorf("Create with an unknown status = %v, want ErrNotSaved", err)
	}
	if after, _ := store.saved(); after != content {
		t.Errorf("the document changed: %s", after)
	}
}

func TestRegistry_TwoWritersKeepBothChanges(t *testing.T) {
	store := &memStore{delay: time.Millisecond}
	r := openRegistry(t, store)
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				id := fmt.Sprintf("tenant-%d-%d", w, i)
				if err := r.Create(&Tenant{ID: id, Name: id}); err != nil {
					t.Errorf("Create %s: %v", id, err)
				}
			}
		}()
	}
	wg.Wait()
	if got := len(r.State().List()); got != 41 {
		t.Errorf("tenants in memory = %d, want 41", got)
	}
	if got := len(openRegistry(t, store).State().List()); got != 41 {
		t.Errorf("tenants in the document = %d, want 41", got)
	}
}

func TestRegistry_ReadersDoNotWait(t *testing.T) {
	store := &memStore{}
	r := openRegistry(t, store)
	mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp"})
	store.entered, store.release = make(chan struct{}, 1), make(chan struct{})

	written := make(chan error, 1)
	go func() { written <- r.Suspend("acme") }()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the write did not start")
	}

	read := make(chan error, 1)
	go func() {
		state := r.State()
		_, err := state.GetActive("acme")
		state.List()
		_, _ = r.GetUsage("acme")
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Errorf("GetActive during the write = %v, want the old state", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("a reader waits for the write")
	}
	close(store.release)
	if err := <-written; err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if _, err := r.State().GetActive("acme"); !errors.Is(err, ErrTenantSuspended) {
		t.Errorf("GetActive after the write = %v, want ErrTenantSuspended", err)
	}
}

func TestRegistry_UpdateBesideList(t *testing.T) {
	r := openRegistry(t, &memStore{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 50 {
			_, err := r.Update(DefaultTenantID, func(tn *Tenant) error {
				tn.Name = fmt.Sprintf("Name %d", i)
				tn.Metadata = map[string]string{"n": tn.Name}
				return nil
			})
			if err != nil {
				t.Errorf("Update: %v", err)
			}
			if _, err := r.SetPolicy(DefaultTenantID, ssnPolicy()); err != nil {
				t.Errorf("SetPolicy: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			state := r.State()
			for _, tn := range state.List() {
				_ = tn.Name + tn.Metadata["n"]
			}
			_, _ = state.Policy(DefaultTenantID)
		}
	}()
	wg.Wait()
}

func TestRegistry_ACallerCannotChangeTheState(t *testing.T) {
	r := openRegistry(t, nil)
	input := &Tenant{ID: "acme", Name: "Acme Corp", Quota: &TenantQuota{MaxNodes: 1},
		Metadata: map[string]string{"k": "v"}}
	mustCreate(t, r, input)
	policy := ssnPolicy()
	mustSetPolicy(t, r, "acme", policy)
	held := r.State()

	damage := func(tn *Tenant) {
		tn.Name, tn.Status, tn.Quota.MaxNodes, tn.Metadata["k"] = "x", TenantStatusDeleted, 9, "x"
	}
	damage(input)
	damage(mustGet(t, r, "acme"))
	for _, tn := range r.State().ListAll() {
		if tn.ID == "acme" {
			damage(tn)
		}
	}
	policy.Properties["ssn"] = masking.StrategyNone
	got, err := r.State().Policy("acme")
	if err != nil {
		t.Fatalf("Policy: %v", err)
	}
	got.Properties["ssn"] = masking.StrategyNone

	check := func(when string, state *State) {
		tn, err := state.Get("acme")
		if err != nil {
			t.Fatalf("%s: Get: %v", when, err)
		}
		if tn.Name != "Acme Corp" || tn.Status != TenantStatusActive || tn.Quota.MaxNodes != 1 || tn.Metadata["k"] != "v" {
			t.Errorf("%s: the record changed: %+v quota %+v", when, tn, tn.Quota)
		}
		p, err := state.Policy("acme")
		if err != nil || p.Properties["ssn"] != masking.StrategyFull {
			t.Errorf("%s: the policy changed: %+v, %v", when, p, err)
		}
	}
	check("current state", r.State())
	if _, err := r.FinishDelete("acme"); err != nil {
		t.Fatalf("FinishDelete: %v", err)
	}
	check("held state after a delete", held)
}

func TestRegistry_Create(t *testing.T) {
	long := strings.Repeat("a", MaxTenantIDLength+1)
	tests := []struct {
		name    string
		tenant  *Tenant
		wantErr error
	}{
		{"valid", &Tenant{ID: "tenant-1", Name: "Test Tenant"}, nil},
		{"ID too short", &Tenant{ID: "ab", Name: "Short ID"}, ErrInvalidTenantID},
		{"ID too long", &Tenant{ID: long, Name: "Long ID"}, ErrInvalidTenantID},
		{"name too short", &Tenant{ID: "tenant-2", Name: "AB"}, ErrInvalidTenantName},
		{"invalid characters", &Tenant{ID: "tenant@x", Name: "Invalid"}, ErrInvalidTenantID},
		{"starts with a hyphen", &Tenant{ID: "-tenant", Name: "Invalid"}, ErrInvalidTenantID},
		{"nil", nil, ErrInvalidTenantID},
		{"duplicate", &Tenant{ID: DefaultTenantID, Name: "Again"}, ErrTenantExists},
	}
	for _, tt := range tests {
		r := openRegistry(t, nil)
		err := r.Create(tt.tenant)
		if !errors.Is(err, tt.wantErr) {
			t.Errorf("%s: Create = %v, want %v", tt.name, err, tt.wantErr)
		}
		if tt.wantErr == nil {
			got := mustGet(t, r, tt.tenant.ID)
			if got.Status != TenantStatusActive || got.CreatedAt == 0 || tt.tenant.CreatedAt != got.CreatedAt {
				t.Errorf("%s: stored %+v, input %+v", tt.name, got, tt.tenant)
			}
		}
	}
}

func TestRegistry_GetAndGetActive(t *testing.T) {
	r := openRegistry(t, nil)
	mustCreate(t, r, &Tenant{ID: "active", Name: "Active Tenant"})
	mustCreate(t, r, &Tenant{ID: "idle", Name: "Idle Tenant"})
	mustCreate(t, r, &Tenant{ID: "gone", Name: "Gone Tenant"})
	if err := r.Suspend("idle"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FinishDelete("gone"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]error{
		"active": nil, DefaultTenantID: nil, "idle": ErrTenantSuspended, "gone": ErrTenantDeleted,
		"nobody": ErrTenantNotFound, "": ErrInvalidTenantID,
	} {
		tn, err := r.State().GetActive(id)
		if !errors.Is(err, want) {
			t.Errorf("GetActive(%q) = %v, want %v", id, err, want)
		}
		if want == nil && (tn == nil || tn.ID != id) {
			t.Errorf("GetActive(%q) record = %+v", id, tn)
		}
	}
	if got := len(r.State().List()); got != 3 {
		t.Errorf("List = %d, want 3 (no deleted tenant)", got)
	}
	if got := len(r.State().ListAll()); got != 4 {
		t.Errorf("ListAll = %d, want 4", got)
	}
}

func TestRegistry_Update(t *testing.T) {
	r := openRegistry(t, nil)
	mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp"})
	if err := r.Suspend("acme"); err != nil {
		t.Fatal(err)
	}
	got, err := r.Update("acme", func(tn *Tenant) error {
		tn.ID, tn.CreatedAt, tn.Status = "other", 0, ""
		tn.Name, tn.Description = "New Name", "New description"
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	stored := mustGet(t, r, "acme")
	if !reflect.DeepEqual(got, stored) {
		t.Errorf("Update returned %+v, stored %+v", got, stored)
	}
	if stored.Name != "New Name" || stored.Description != "New description" ||
		stored.ID != "acme" || stored.CreatedAt == 0 || stored.Status != TenantStatusSuspended {
		t.Errorf("stored = %+v", stored)
	}
	if _, err := r.Update("acme", func(tn *Tenant) error { tn.Name = "AB"; return nil }); !errors.Is(err, ErrInvalidTenantName) {
		t.Errorf("short name = %v, want ErrInvalidTenantName", err)
	}
	refuse := errors.New("no")
	if _, err := r.Update("acme", func(tn *Tenant) error { tn.Name = "Zzz"; return refuse }); !errors.Is(err, refuse) {
		t.Errorf("Update = %v, want the error of the change", err)
	}
	if mustGet(t, r, "acme").Name != "New Name" {
		t.Error("a refused change was kept")
	}
	if _, err := r.Update("nobody", func(*Tenant) error { return nil }); !errors.Is(err, ErrTenantNotFound) {
		t.Errorf("Update of an unknown tenant = %v", err)
	}
	if err := r.Activate("acme"); err != nil {
		t.Fatal(err)
	}
	if mustGet(t, r, "acme").Status != TenantStatusActive {
		t.Error("Activate did not activate")
	}
}

func TestRegistry_FinishDelete(t *testing.T) {
	r := openRegistry(t, &memStore{})
	mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp", Description: "secret", Metadata: map[string]string{"a": "b"},
		Quota: &TenantQuota{MaxNodes: 1}})
	mustSetPolicy(t, r, "acme", ssnPolicy())
	created := mustGet(t, r, "acme").CreatedAt

	removed, err := r.FinishDelete("acme")
	if err != nil || !removed {
		t.Fatalf("FinishDelete = %v, %v; want a removed policy", removed, err)
	}
	got := mustGet(t, r, "acme")
	want := &Tenant{ID: "acme", Status: TenantStatusDeleted, CreatedAt: created, UpdatedAt: got.UpdatedAt}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("final record = %+v, want %+v", got, want)
	}
	if _, err := r.State().Policy("acme"); !errors.Is(err, masking.ErrPolicyNotFound) {
		t.Errorf("policy after the delete = %v", err)
	}
	if removed, err := r.FinishDelete("acme"); err != nil || removed {
		t.Errorf("repeated FinishDelete = %v, %v; want false, nil", removed, err)
	}
	for name, change := range map[string]func() error{
		"Create": func() error { return r.Create(&Tenant{ID: "acme", Name: "Acme Again"}) },
		"Update": func() error {
			_, err := r.Update("acme", func(tn *Tenant) error { tn.Status = TenantStatusActive; return nil })
			return err
		},
		"Suspend":  func() error { return r.Suspend("acme") },
		"Activate": func() error { return r.Activate("acme") },
		"SetPolicy": func() error {
			_, err := r.SetPolicy("acme", ssnPolicy())
			return err
		},
	} {
		want := ErrTenantDeleted
		if name == "Create" {
			want = ErrTenantExists
		}
		if err := change(); !errors.Is(err, want) {
			t.Errorf("%s of a deleted tenant = %v, want %v", name, err, want)
		}
	}
	if _, err := r.FinishDelete(DefaultTenantID); err == nil {
		t.Error("FinishDelete of the default tenant passed")
	}
	if _, err := r.FinishDelete("nobody"); !errors.Is(err, ErrTenantNotFound) {
		t.Errorf("FinishDelete of an unknown tenant = %v", err)
	}
}

func TestRegistry_Policy(t *testing.T) {
	r := openRegistry(t, nil)
	if _, err := r.State().Policy("tenant-a"); !errors.Is(err, masking.ErrPolicyNotFound) {
		t.Fatalf("Policy = %v, want ErrPolicyNotFound", err)
	}
	p := ssnPolicy()
	p.TenantID = "tenant-b"
	first, err := r.SetPolicy("tenant-a", p)
	if err != nil {
		t.Fatalf("SetPolicy: %v", err)
	}
	if first.TenantID != "tenant-a" || first.UpdatedAt.IsZero() || first.Properties["ssn"] != masking.StrategyFull {
		t.Errorf("stored policy = %+v", first)
	}
	if _, err := r.State().Policy("tenant-b"); !errors.Is(err, masking.ErrPolicyNotFound) {
		t.Errorf("the tenant ID of the argument must win: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	second, err := r.SetPolicy("tenant-a", &masking.Policy{AutoDetect: true})
	if err != nil {
		t.Fatalf("SetPolicy: %v", err)
	}
	if !second.UpdatedAt.After(first.UpdatedAt) || !second.AutoDetect || len(second.Properties) != 0 {
		t.Errorf("replaced policy = %+v", second)
	}
	if _, err := r.SetPolicy("tenant-a", nil); err == nil {
		t.Error("SetPolicy(nil) passed")
	}
	if _, err := r.SetPolicy("", ssnPolicy()); !errors.Is(err, ErrInvalidTenantID) {
		t.Errorf("SetPolicy with no ID = %v", err)
	}
}

func TestRegistry_UsageAndQuota(t *testing.T) {
	store := &memStore{}
	r := openRegistry(t, store)
	mustCreate(t, r, &Tenant{ID: "acme", Name: "Acme Corp", Quota: &TenantQuota{MaxNodes: 3, MaxEdges: 20}})
	for range 3 {
		if err := r.CheckNodeQuota("acme"); err != nil {
			t.Fatalf("CheckNodeQuota: %v", err)
		}
		if err := r.IncrementNodeCount("acme"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.CheckNodeQuota("acme"); !errors.Is(err, ErrQuotaExceeded) {
		t.Errorf("CheckNodeQuota at the limit = %v", err)
	}
	for range 10 {
		_ = r.IncrementEdgeCount("acme")
	}
	_ = r.DecrementNodeCount("acme")
	_ = r.DecrementEdgeCount("acme")
	usage, err := r.GetUsage("acme")
	if err != nil || usage.NodeCount != 2 || usage.EdgeCount != 9 {
		t.Fatalf("usage = %+v, %v", usage, err)
	}
	usage.NodeCount = 99
	info, err := r.GetTenantInfo("acme")
	if err != nil || info.NodeCount != 2 || info.QuotaUsage == nil || info.QuotaUsage.EdgesPercent != 45 {
		t.Errorf("info = %+v, %v", info, err)
	}
	if err := r.CheckEdgeQuota("acme"); err != nil {
		t.Errorf("CheckEdgeQuota: %v", err)
	}
	if err := r.UpdateUsage("acme", 1, 2, 3); err != nil {
		t.Fatal(err)
	}
	if usage, _ := r.GetUsage("acme"); usage == nil || usage.StorageBytes != 3 {
		t.Errorf("usage after UpdateUsage = %+v", usage)
	}
	if _, err := r.GetUsage("nobody"); !errors.Is(err, ErrTenantNotFound) {
		t.Errorf("GetUsage of an unknown tenant = %v", err)
	}
	// The counters stay in memory, so a tenant from the document has none yet.
	after, err := openRegistry(t, store).GetUsage("acme")
	if err != nil || after.NodeCount != 0 {
		t.Errorf("usage after a restart = %+v, %v; want zero", after, err)
	}
}

func TestRegistry_BeginDelete(t *testing.T) {
	r, err := OpenRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Create(&Tenant{ID: "acme", Name: "Acme Corp"}); err != nil {
		t.Fatal(err)
	}
	first, second := r.BeginDelete("acme"), r.BeginDelete("acme")
	if err := r.Suspend("acme"); err != nil {
		t.Errorf("suspend during a delete: %v", err)
	}
	first()
	if err := r.Activate("acme"); !errors.Is(err, ErrDeleteRunning) {
		t.Errorf("activate while the second delete runs = %v, want ErrDeleteRunning", err)
	}
	if err := r.Activate("default"); err != nil {
		t.Errorf("activate of a different tenant: %v", err)
	}
	second()
	if err := r.Activate("acme"); err != nil {
		t.Errorf("activate after both deletes ended: %v", err)
	}
}
