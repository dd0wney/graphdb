package tenant

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenantid"
)

// DocumentStore keeps one document safe. *storage.GraphStorage implements it.
type DocumentStore interface {
	ReadTenantDocument() ([]byte, bool, error)
	WriteTenantDocument([]byte) error
}

// Errors of a change that could not be saved. After each of them, the registry
// keeps the state from before the change.
var (
	// ErrNotSaved means that nothing changed.
	ErrNotSaved = errors.New("the change was not saved")
	// ErrResultUnknown means that the change can appear after a restart.
	ErrResultUnknown = errors.New("the result of the change is not known")
	// ErrDocumentTooLarge means that the change goes above the size limit.
	ErrDocumentTooLarge = errors.New("the tenant list and the masking policies are too large")
)

var errDeleteDefaultTenant = errors.New("cannot delete default tenant")

// Registry holds the tenants and the masking policies. It saves the complete
// state on each change, and it shows a change only after the save. The usage
// counters stay in memory.
type Registry struct {
	// writers is held from the copy of the state to its publication, so two
	// changes cannot lose one of them. Readers never take it.
	writers sync.Mutex
	// deletes counts the running deletes of each tenant. writers guards it.
	deletes map[tenantid.TenantID]int
	state   atomic.Pointer[State]
	store   DocumentStore // nil works in memory only
	created bool

	usageMu sync.RWMutex
	usage   map[tenantid.TenantID]*TenantUsage
}

// OpenRegistry reads the saved state, or makes a new one with the default
// tenant. A nil store, and a store that does not persist, give a registry in
// memory. A caller that gets an error must not serve requests: an empty list
// would show data that a policy hides.
func OpenRegistry(store DocumentStore) (*Registry, error) {
	r := &Registry{store: store, created: true, deletes: make(map[tenantid.TenantID]int), usage: make(map[tenantid.TenantID]*TenantUsage)}
	loaded := newState()
	if store != nil {
		content, found, err := store.ReadTenantDocument()
		if err != nil {
			return nil, fmt.Errorf("tenant registry: %w", err)
		}
		if found {
			if loaded, err = decodeState(content); err != nil {
				return nil, fmt.Errorf("tenant registry: %w", err)
			}
			r.created = false
		}
	}
	r.state.Store(loaded)
	if _, ok := loaded.tenants[tenantid.Default]; ok {
		return r, nil
	}

	now := time.Now().UnixMilli()
	next := loaded.copy()
	next.tenants[tenantid.Default] = &Tenant{
		ID:          DefaultTenantID,
		Name:        "Default Tenant",
		Description: "Default tenant for backward compatibility",
		Status:      TenantStatusActive,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	_, err := r.commit(next)
	if errors.Is(err, storage.ErrEphemeralStore) {
		r.store = nil
		_, err = r.commit(next)
	}
	if err != nil {
		return nil, fmt.Errorf("tenant registry: add the default tenant: %w", err)
	}
	return r, nil
}

// Created reports that the start found no saved state and made a new list.
func (r *Registry) Created() bool { return r.created }

// State returns the present state. It never waits for a write.
func (r *Registry) State() *State { return r.state.Load() }

// commit saves next and then publishes it. The caller holds writers, or has the
// only reference to r.
func (r *Registry) commit(next *State) (*State, error) {
	content, err := encodeState(next)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotSaved, err)
	}
	// Publish what a restart will read, not what the caller gave: JSON changes
	// invalid UTF-8. This also stops a write that the next start would refuse.
	saved, err := decodeState(content)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotSaved, err)
	}
	if r.store != nil {
		if err := r.store.WriteTenantDocument(content); err != nil {
			class := ErrNotSaved
			switch {
			case errors.Is(err, storage.ErrTenantDocumentUnknownResult):
				class = ErrResultUnknown
			case errors.Is(err, storage.ErrTenantDocumentTooLarge):
				class = ErrDocumentTooLarge
			}
			return nil, fmt.Errorf("%w: %w", class, err)
		}
	}
	r.state.Store(saved)
	return saved, nil
}

// change lets apply edit a copy of the state, then saves and publishes it.
func (r *Registry) change(apply func(next *State) error) (*State, error) {
	r.writers.Lock()
	defer r.writers.Unlock()
	next := r.State().copy()
	if err := apply(next); err != nil {
		return nil, err
	}
	return r.commit(next)
}

// Create adds a tenant. An empty Status means active. On success it puts the
// stored record into t.
func (r *Registry) Create(t *Tenant) error {
	if t == nil {
		return ErrInvalidTenantID
	}
	if err := ValidateTenantID(t.ID); err != nil {
		return err
	}
	if !validName(t.Name) {
		return ErrInvalidTenantName
	}
	id := tenantid.TenantID(t.ID)
	saved, err := r.change(func(next *State) error {
		if _, ok := next.tenants[id]; ok {
			return fmt.Errorf("%w: %s", ErrTenantExists, t.ID)
		}
		record := t.clone()
		now := time.Now().UnixMilli()
		record.CreatedAt, record.UpdatedAt = now, now
		if record.Status == "" {
			record.Status = TenantStatusActive
		}
		next.tenants[id] = record
		return nil
	})
	if err != nil {
		return err
	}
	*t = *saved.tenants[id].clone()
	return nil
}

// Update lets change edit a copy of a record, and returns the stored result.
// The ID and the creation time cannot change, and an empty Status keeps the
// stored one. change runs while the registry is locked for writers, so it must
// not call a method that changes the registry.
func (r *Registry) Update(id string, change func(*Tenant) error) (*Tenant, error) {
	saved, err := r.change(func(next *State) error {
		record, err := next.changeable(id)
		if err != nil {
			return err
		}
		changed := record.clone()
		if err := change(changed); err != nil {
			return err
		}
		if changed.Name != record.Name && !validName(changed.Name) {
			return ErrInvalidTenantName
		}
		changed.ID, changed.CreatedAt = record.ID, record.CreatedAt
		if changed.Status == "" {
			changed.Status = record.Status
		}
		if changed.Status == TenantStatusActive && r.deletes[tenantid.TenantID(id)] > 0 {
			return fmt.Errorf("%w: %s", ErrDeleteRunning, id)
		}
		changed.UpdatedAt = time.Now().UnixMilli()
		next.tenants[tenantid.TenantID(id)] = changed
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved.Get(id)
}

// Suspend suspends a tenant.
func (r *Registry) Suspend(id string) error { return r.setStatus(id, TenantStatusSuspended) }

// Activate activates a suspended tenant.
func (r *Registry) Activate(id string) error { return r.setStatus(id, TenantStatusActive) }

func (r *Registry) setStatus(id string, status TenantStatus) error {
	_, err := r.Update(id, func(t *Tenant) error {
		t.Status = status
		return nil
	})
	return err
}

// BeginDelete refuses each change that keeps or makes the tenant active, until
// the caller calls end. Without it an activate could let clients write data
// that the running delete does not see. It does not change the record.
func (r *Registry) BeginDelete(id string) (end func()) {
	key := tenantid.TenantID(id)
	add := func(n int) {
		r.writers.Lock()
		defer r.writers.Unlock()
		if r.deletes[key] += n; r.deletes[key] == 0 {
			delete(r.deletes, key)
		}
	}
	add(1)
	return func() { add(-1) }
}

// FinishDelete makes the final record of a deleted tenant, which holds the ID,
// the status and the times only, and removes its masking policy. Call it after
// the data of the tenant is gone. A repeated call succeeds, because a caller
// repeats a delete to complete an erasure.
func (r *Registry) FinishDelete(id string) (policyRemoved bool, err error) {
	if id == DefaultTenantID {
		return false, errDeleteDefaultTenant
	}
	key := tenantid.TenantID(id)
	_, err = r.change(func(next *State) error {
		record, ok := next.tenants[key]
		if !ok {
			return fmt.Errorf("%w: %s", ErrTenantNotFound, id)
		}
		next.tenants[key] = &Tenant{
			ID:        record.ID,
			Status:    TenantStatusDeleted,
			CreatedAt: record.CreatedAt,
			UpdatedAt: time.Now().UnixMilli(),
		}
		_, policyRemoved = next.policies[key]
		delete(next.policies, key)
		return nil
	})
	if err != nil {
		return false, err
	}
	return policyRemoved, nil
}

// SetPolicy sets or replaces the masking policy of a tenant and returns the
// stored policy. The tenant needs no record, but it must not be deleted.
func (r *Registry) SetPolicy(id string, p *masking.Policy) (*masking.Policy, error) {
	if id == "" {
		return nil, ErrInvalidTenantID
	}
	if p == nil {
		return nil, errors.New("no masking policy given")
	}
	key := tenantid.TenantID(id)
	saved, err := r.change(func(next *State) error {
		if record, ok := next.tenants[key]; ok && record.Status == TenantStatusDeleted {
			return fmt.Errorf("%w: %s", ErrTenantDeleted, id)
		}
		policy := p.Clone()
		policy.TenantID = id
		policy.UpdatedAt = time.Now().UTC()
		next.policies[key] = policy
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved.Policy(id)
}

func validName(name string) bool {
	return len(name) >= MinTenantNameLength && len(name) <= MaxTenantNameLength
}
