package api

import (
	"log"
	"net/http"

	"github.com/dd0wney/graphdb/pkg/audit"
	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// The audit events of the tenant registry. None holds a property name, a
// property value, a strategy, a part of a tenant record or the text of an
// error.

func tenantEvent(tenantID string, action audit.Action) audit.Event {
	return audit.Event{TenantID: tenantID, Action: action, ResourceType: "tenant", ResourceID: tenantID}
}

func policyEvent(tenantID string, action audit.Action) audit.Event {
	return audit.Event{TenantID: tenantID, Action: action,
		ResourceType: audit.ResourceCompliance, ResourceID: "masking-policy/" + tenantID}
}

// logRequestEvent adds the caller of r to event and logs it.
func (s *Server) logRequestEvent(r *http.Request, event audit.Event) {
	if claims, ok := r.Context().Value(claimsContextKey).(*auth.Claims); ok {
		event.UserID, event.Username = claims.UserID, claims.Username
	}
	event.IPAddress, event.UserAgent = getIPAddress(r), r.UserAgent()
	s.logAuditEvent(&event)
}

// auditStart records what a start found. A new list is worth an event: after it
// no tenant has a masking policy.
func (s *Server) auditStart() {
	record := func(action audit.Action) {
		s.logAuditEvent(&audit.Event{TenantID: tenant.DefaultTenantID, Action: action,
			ResourceType: "tenant", ResourceID: "tenant-registry", Status: audit.StatusSuccess})
	}
	if s.registry.Created() {
		record(audit.ActionCreate)
	}
	if s.graph.TenantDocumentEncrypted() {
		record(audit.ActionUpdate)
	}
	state := s.registry.State()
	for _, id := range s.graph.ListTenants() {
		if s.graph.CountNodesForTenant(id) == 0 && s.graph.CountEdgesForTenant(id) == 0 {
			continue
		}
		switch record, err := state.Get(id); {
		case err != nil:
			log.Printf("⚠️  Tenant %q has data and no tenant record. An administrator can create the record.", id)
		case record.Status == tenant.TenantStatusDeleted:
			log.Printf("⚠️  Tenant %q is deleted and still has data. Delete it again to complete the erasure.", id)
		}
	}
}
