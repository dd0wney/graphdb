package tenant

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenantid"
)

// The content of the tenant document. The JSON tags here and on Tenant and
// TenantQuota are the file format: a change of one needs a new version of the
// document.
type document struct {
	Tenants         []*Tenant                           `json:"tenants"`
	MaskingPolicies map[tenantid.TenantID]*storedPolicy `json:"masking_policies"`
}

// storedPolicy has no tenant ID, because the map key carries it.
type storedPolicy struct {
	Properties map[string]masking.MaskingStrategy `json:"properties,omitempty"`
	AutoDetect bool                               `json:"auto_detect"`
	UpdatedAt  time.Time                          `json:"updated_at"`
}

func encodeState(s *State) ([]byte, error) {
	doc := document{
		Tenants:         make([]*Tenant, 0, len(s.tenants)),
		MaskingPolicies: make(map[tenantid.TenantID]*storedPolicy, len(s.policies)),
	}
	for _, record := range s.tenants {
		doc.Tenants = append(doc.Tenants, record)
	}
	slices.SortFunc(doc.Tenants, func(a, b *Tenant) int { return strings.Compare(a.ID, b.ID) })
	for id, p := range s.policies {
		doc.MaskingPolicies[id] = &storedPolicy{Properties: p.Properties, AutoDetect: p.AutoDetect, UpdatedAt: p.UpdatedAt}
	}
	return json.Marshal(doc)
}

// decodeState refuses each content that it cannot keep completely. An older
// server would else drop a new field, and its next write would remove it. No
// error holds bytes of the content.
func decodeState(content []byte) (*State, error) {
	damaged := func(reason string) error {
		return fmt.Errorf("%w: %s", storage.ErrTenantDocumentDamaged, reason)
	}
	var doc document
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return nil, damaged("the content is not JSON, or it has an unknown field or a value of a wrong type")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, damaged("there is data after the content")
	}
	// An absent section must not read as an empty one, or the policies go away.
	if doc.Tenants == nil || doc.MaskingPolicies == nil {
		return nil, damaged("a section is absent")
	}

	s := newState()
	for _, record := range doc.Tenants {
		if record == nil || ValidateTenantID(record.ID) != nil {
			return nil, damaged("a tenant has no valid ID")
		}
		switch record.Status {
		case TenantStatusActive, TenantStatusSuspended, TenantStatusDeleted:
		default:
			return nil, damaged("a tenant has an unknown status")
		}
		id := tenantid.TenantID(record.ID)
		if _, ok := s.tenants[id]; ok {
			return nil, damaged("a tenant ID occurs two times")
		}
		s.tenants[id] = record
	}
	for id, p := range doc.MaskingPolicies {
		if p == nil {
			return nil, damaged("a masking policy is null")
		}
		// An older server must not apply a strategy of a newer one.
		for _, strategy := range p.Properties {
			if !strategy.Valid() {
				return nil, damaged("a masking policy has an unknown strategy")
			}
		}
		s.policies[id] = &masking.Policy{
			TenantID:   string(id),
			Properties: p.Properties,
			AutoDetect: p.AutoDetect,
			UpdatedAt:  p.UpdatedAt,
		}
	}
	return s, nil
}
