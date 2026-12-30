package tenant

import (
	"fmt"
	"maps"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/tenantid"
)

// State is the tenant list and the masking policies at one moment. A State
// never changes, so a request that holds one sees the status and the policy of
// the same moment. Each record and policy that it returns is a copy.
type State struct {
	// A record or a policy in these maps is never written again. A change
	// replaces the pointer in a new State.
	tenants map[tenantid.TenantID]*Tenant
	// Separate from the records: a policy can exist for a tenant with no record.
	policies map[tenantid.TenantID]*masking.Policy
}

func newState() *State {
	return &State{
		tenants:  make(map[tenantid.TenantID]*Tenant),
		policies: make(map[tenantid.TenantID]*masking.Policy),
	}
}

// Get returns the record of a tenant, also of a suspended or deleted one.
func (s *State) Get(id string) (*Tenant, error) {
	if id == "" {
		return nil, ErrInvalidTenantID
	}
	record, ok := s.tenants[tenantid.TenantID(id)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, id)
	}
	return record.clone(), nil
}

// GetActive returns the record of a tenant that is active.
func (s *State) GetActive(id string) (*Tenant, error) {
	record, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	switch record.Status {
	case TenantStatusSuspended:
		return nil, fmt.Errorf("%w: %s", ErrTenantSuspended, id)
	case TenantStatusDeleted:
		return nil, fmt.Errorf("%w: %s", ErrTenantDeleted, id)
	}
	return record, nil
}

// List returns each tenant that is not deleted.
func (s *State) List() []*Tenant {
	all := make([]*Tenant, 0, len(s.tenants))
	for _, record := range s.tenants {
		if record.Status != TenantStatusDeleted {
			all = append(all, record.clone())
		}
	}
	return all
}

// ListAll returns each tenant, also the deleted ones.
func (s *State) ListAll() []*Tenant {
	all := make([]*Tenant, 0, len(s.tenants))
	for _, record := range s.tenants {
		all = append(all, record.clone())
	}
	return all
}

// Policy returns the masking policy of a tenant. Only
// masking.ErrPolicyNotFound means that nothing is to be masked.
func (s *State) Policy(id string) (*masking.Policy, error) {
	policy, ok := s.policies[tenantid.TenantID(id)]
	if !ok {
		return nil, masking.ErrPolicyNotFound
	}
	return policy.Clone(), nil
}

// copy returns a State whose maps can change. The records and policies are
// shared, because nothing writes to them.
func (s *State) copy() *State {
	return &State{tenants: maps.Clone(s.tenants), policies: maps.Clone(s.policies)}
}

// changeable returns the record of a tenant that can still change. A delete is
// final. The caller must not write to the record.
func (s *State) changeable(id string) (*Tenant, error) {
	if id == "" {
		return nil, ErrInvalidTenantID
	}
	record, ok := s.tenants[tenantid.TenantID(id)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, id)
	}
	if record.Status == TenantStatusDeleted {
		return nil, fmt.Errorf("%w: %s", ErrTenantDeleted, id)
	}
	return record, nil
}

func (t *Tenant) clone() *Tenant {
	c := *t
	if t.Quota != nil {
		quota := *t.Quota
		c.Quota = &quota
	}
	c.Metadata = maps.Clone(t.Metadata)
	return &c
}
