package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/dd0wney/graphdb/pkg/audit"
	"github.com/dd0wney/graphdb/pkg/auth"
	"github.com/dd0wney/graphdb/pkg/search"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// TenantCreateRequest represents a request to create a tenant
type TenantCreateRequest struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Quota       *tenant.TenantQuota `json:"quota,omitempty"`
	Metadata    map[string]string   `json:"metadata,omitempty"`
	// Status is "active" (the default) or "suspended". A suspended tenant can
	// get its masking policy before it accepts a data request.
	Status string `json:"status,omitempty"`
}

// TenantUpdateRequest represents a request to update a tenant
type TenantUpdateRequest struct {
	Name        string              `json:"name,omitempty"`
	Description string              `json:"description,omitempty"`
	Quota       *tenant.TenantQuota `json:"quota,omitempty"`
	Metadata    map[string]string   `json:"metadata,omitempty"`
}

// TenantResponse represents a tenant in API responses
type TenantResponse struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Status      tenant.TenantStatus `json:"status"`
	Quota       *tenant.TenantQuota `json:"quota,omitempty"`
	Metadata    map[string]string   `json:"metadata,omitempty"`
	CreatedAt   int64               `json:"created_at"`
	UpdatedAt   int64               `json:"updated_at"`
}

// TenantListResponse represents the response for listing tenants
type TenantListResponse struct {
	Tenants []TenantResponse `json:"tenants"`
	Count   int              `json:"count"`
}

// TenantUsageResponse represents tenant usage statistics
type TenantUsageResponse struct {
	TenantID     string             `json:"tenant_id"`
	NodeCount    int64              `json:"node_count"`
	EdgeCount    int64              `json:"edge_count"`
	StorageBytes int64              `json:"storage_bytes"`
	QuotaUsage   *tenant.QuotaUsage `json:"quota_usage,omitempty"`
	LastUpdated  int64              `json:"last_updated"`
}

// handleCreateTenant handles POST /tenants (admin only)
func (s *Server) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	claims := s.requireAdminClaims(w, r)
	if claims == nil {
		return
	}

	var req TenantCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Validate required fields
	if req.ID == "" {
		s.respondError(w, http.StatusBadRequest, "Tenant ID is required")
		return
	}
	if req.Name == "" {
		s.respondError(w, http.StatusBadRequest, "Tenant name is required")
		return
	}

	status := tenant.TenantStatus(req.Status)
	switch status {
	case "", tenant.TenantStatusActive, tenant.TenantStatusSuspended:
	default:
		s.respondError(w, http.StatusBadRequest, `Status must be "active" or "suspended"`)
		return
	}

	// Create tenant
	t := &tenant.Tenant{
		ID:          req.ID,
		Name:        req.Name,
		Description: req.Description,
		Status:      status, // Create makes an empty status active
		Quota:       req.Quota,
		Metadata:    req.Metadata,
	}

	if err := s.registry.Create(t); err != nil {
		s.respondTenantChangeError(w, r, tenantEvent(t.ID, audit.ActionCreate), err)
		return
	}

	// Log audit event
	s.logAuditEvent(&audit.Event{
		TenantID:     t.ID,
		UserID:       claims.UserID,
		Username:     claims.Username,
		Action:       audit.ActionCreate,
		ResourceType: "tenant",
		ResourceID:   t.ID,
		Status:       audit.StatusSuccess,
		IPAddress:    getIPAddress(r),
		UserAgent:    r.UserAgent(),
	})

	// Create puts the stored record into t, with its timestamps.
	s.respondJSON(w, http.StatusCreated, tenantToResponse(t))
}

// handleListTenants handles GET /tenants (admin only)
func (s *Server) handleListTenants(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	tenants := s.registry.State().List()

	response := TenantListResponse{
		Tenants: make([]TenantResponse, 0, len(tenants)),
		Count:   len(tenants),
	}

	for _, t := range tenants {
		response.Tenants = append(response.Tenants, tenantToResponse(t))
	}

	s.respondJSON(w, http.StatusOK, response)
}

// handleGetTenant handles GET /tenants/{id}
func (s *Server) handleGetTenant(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	tenantID := extractPathParam(r.URL.Path, "/api/v1/tenants/")
	if tenantID == "" {
		s.respondError(w, http.StatusBadRequest, "Tenant ID is required")
		return
	}

	// Remove any trailing path segments (for /usage endpoint)
	if idx := strings.Index(tenantID, "/"); idx != -1 {
		tenantID = tenantID[:idx]
	}

	claims, ok := r.Context().Value(claimsContextKey).(*auth.Claims)
	if !ok {
		s.respondError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	// Non-admins can only view their own tenant
	if claims.Role != auth.RoleAdmin {
		currentTenant := getTenantFromContext(r)
		if tenantID != currentTenant {
			s.respondError(w, http.StatusForbidden, "Cannot access other tenants")
			return
		}
	}

	t, err := s.registry.State().Get(tenantID)
	if err != nil {
		s.respondError(w, http.StatusNotFound, "Tenant not found")
		return
	}

	s.respondJSON(w, http.StatusOK, tenantToResponse(t))
}

// handleUpdateTenant handles PUT /tenants/{id} (admin only)
func (s *Server) handleUpdateTenant(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	tenantID := extractPathParam(r.URL.Path, "/api/v1/tenants/")
	if tenantID == "" {
		s.respondError(w, http.StatusBadRequest, "Tenant ID is required")
		return
	}

	claims := s.requireAdminClaims(w, r)
	if claims == nil {
		return
	}

	var req TenantUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// The change runs under the lock of the registry, so a suspend that
	// arrives at the same time is kept.
	updated, err := s.registry.Update(tenantID, func(t *tenant.Tenant) error {
		if req.Name != "" {
			t.Name = req.Name
		}
		if req.Description != "" {
			t.Description = req.Description
		}
		if req.Quota != nil {
			t.Quota = req.Quota
		}
		if req.Metadata != nil {
			t.Metadata = req.Metadata
		}
		return nil
	})
	if err != nil {
		s.respondTenantChangeError(w, r, tenantEvent(tenantID, audit.ActionUpdate), err)
		return
	}

	// Log audit event
	s.logAuditEvent(&audit.Event{
		TenantID:     tenantID,
		UserID:       claims.UserID,
		Username:     claims.Username,
		Action:       audit.ActionUpdate,
		ResourceType: "tenant",
		ResourceID:   tenantID,
		Status:       audit.StatusSuccess,
		IPAddress:    getIPAddress(r),
		UserAgent:    r.UserAgent(),
	})

	s.respondJSON(w, http.StatusOK, tenantToResponse(updated))
}

// handleDeleteTenant handles DELETE /tenants/{id} (admin only)
func (s *Server) handleDeleteTenant(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	tenantID := extractPathParam(r.URL.Path, "/api/v1/tenants/")
	if tenantID == "" {
		s.respondError(w, http.StatusBadRequest, "Tenant ID is required")
		return
	}

	claims := s.requireAdminClaims(w, r)
	if claims == nil {
		return
	}

	// Guard BEFORE any cascade: the default tenant is undeletable, and a
	// missing tenant is a 404 — don't cascade graph data for a non-tenant.
	if tenantID == tenant.DefaultTenantID {
		s.respondError(w, http.StatusForbidden, "cannot delete default tenant")
		return
	}
	if _, err := s.registry.State().Get(tenantID); err != nil {
		s.respondError(w, http.StatusNotFound, "Tenant not found")
		return
	}

	// 1. Save "suspended" before any data goes away. A failed save then
	//    leaves the tenant as it was, and each later failure leaves it
	//    closed to data requests with its masking policy in place. A repeat
	//    of a completed delete finds it deleted, which is closed too.
	defer s.registry.BeginDelete(tenantID)()
	switch err := s.registry.Suspend(tenantID); {
	case err == nil:
		// When the process stops before the delete ends, this event tells why
		// the tenant is suspended.
		event := tenantEvent(tenantID, audit.ActionUpdate)
		event.Status = audit.StatusSuccess
		event.Metadata = map[string]any{"action": "suspend", "cause": "delete"}
		s.logRequestEvent(r, event)
	case !errors.Is(err, tenant.ErrTenantDeleted):
		s.respondTenantChangeError(w, r, tenantEvent(tenantID, audit.ActionDelete), err)
		return
	}

	// 2. Cascade the tenant's graph data — nodes, edges, per-tenant indexes,
	//    and vector-index definitions (#223). Without this the tenant's data
	//    stayed queryable under its ID after the record was deleted.
	//
	//    DeleteTenant's own cascade tolerates a WAL append failure on an
	//    individual delete (it completes both passes instead of aborting —
	//    see its doc comment in tenant_operations.go), returning it
	//    wrapped alongside the counts. That outcome is remembered as
	//    walErr and does NOT return here: steps 3-5 below (search index
	//    cleanup, WAL compaction, tenant record delete, audit log) still
	//    need to run — the cascade completed, so the tenant offboarding
	//    should too — and the 202-vs-200 choice is made once, after all
	//    of them, so the response accurately reflects everything this
	//    request did.
	nodesDeleted, edgesDeleted, err := s.graph.DeleteTenant(tenantID)
	var walErr error
	if err != nil {
		if !errors.Is(err, storage.ErrWALWriteFailed) {
			s.respondDeleteIncomplete(w, r, tenantID, "data", err)
			return
		}
		walErr = err
	}

	// 3. Drop the tenant's server-owned search indexes. LSA must be unlinked
	//    on disk too (else LoadAll resurrects it on restart); FTS is in-memory.
	//    A failure to remove the on-disk LSA snapshot is NOT swallowed
	//    (security audit M-2): that file holds the deleted tenant's full
	//    indexed content, so leaving it orphaned is a data-remanence /
	//    right-to-erasure gap. DeleteLSASnapshot already no-ops on a missing
	//    file, so a non-nil error is a real FS failure — fail the request so
	//    the operator retries. The delete is re-runnable: DeleteTenant
	//    tolerates already-removed data and lsaIndexes.Delete is idempotent.
	if s.lsaIndexes != nil {
		s.lsaIndexes.Delete(tenantID)
		if rmErr := search.DeleteLSASnapshot(filepath.Join(s.dataDir, "lsa"), tenantID); rmErr != nil {
			s.respondDeleteIncomplete(w, r, tenantID, "LSA snapshot cleanup", rmErr)
			return
		}
	}
	if s.searchIndexes != nil {
		s.searchIndexes.Delete(tenantID)
	}

	// 4. Purge the tenant's WAL records (security audit M-1 / DR-1): the
	//    cascade above appended OpDelete* entries, but the tenant's
	//    original OpCreate* entries — its full property data — stay in
	//    the WAL until the next snapshot+truncate, which on a long-
	//    running server is hours away. CompactWAL checkpoints (snapshot
	//    + TruncateUpTo the boundary) so erasure is immediate without
	//    losing concurrent writers' entries. Loud-fail like the LSA file
	//    above: the delete is re-runnable, so the operator retries.
	if err := s.graph.CompactWAL(); err != nil {
		s.respondDeleteIncomplete(w, r, tenantID, "WAL compaction", err)
		return
	}

	// 5. Save the final record and remove the masking policy (idempotent).
	//    This is last: the policy must stay as long as data can stay.
	policyRemoved, err := s.registry.FinishDelete(tenantID)
	if err != nil {
		s.auditSaveFailure(r, tenantEvent(tenantID, audit.ActionDelete), err)
		s.respondDeleteIncomplete(w, r, tenantID, "final record", err)
		return
	}
	if policyRemoved {
		event := policyEvent(tenantID, audit.ActionDelete)
		event.Status = audit.StatusSuccess
		s.logRequestEvent(r, event)
	}

	// Log audit event
	s.logAuditEvent(&audit.Event{
		TenantID:     tenantID,
		UserID:       claims.UserID,
		Username:     claims.Username,
		Action:       audit.ActionDelete,
		ResourceType: "tenant",
		ResourceID:   tenantID,
		Status:       audit.StatusSuccess,
		IPAddress:    getIPAddress(r),
		UserAgent:    r.UserAgent(),
	})

	// walErr is non-nil when at least one node or edge delete's WAL append
	// failed during the cascade above (step 2) — the whole cascade still
	// ran to completion and every later step (search index cleanup, WAL
	// compaction, tenant record delete, audit log) still happened, but the
	// deletes it carries are not all durable yet.
	if walErr != nil {
		s.respondWALWriteFailed(w, walErr, 0)
		return
	}

	s.respondJSON(w, http.StatusOK, map[string]any{
		"message":       "Tenant deleted successfully",
		"id":            tenantID,
		"nodes_deleted": nodesDeleted,
		"edges_deleted": edgesDeleted,
	})
}

// handleGetTenantUsage handles GET /tenants/{id}/usage
func (s *Server) handleGetTenantUsage(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	// Extract tenant ID from path like /api/v1/tenants/{id}/usage
	parts, ok := s.NewPathExtractor(w, r).ExtractParts("/api/v1/tenants/")
	if !ok {
		return
	}
	if len(parts) < 2 || parts[1] != "usage" {
		s.respondError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	tenantID := parts[0]

	claims, ok := r.Context().Value(claimsContextKey).(*auth.Claims)
	if !ok {
		s.respondError(w, http.StatusUnauthorized, "Authentication required")
		return
	}

	// Non-admins can only view their own tenant
	if claims.Role != auth.RoleAdmin {
		currentTenant := getTenantFromContext(r)
		if tenantID != currentTenant {
			s.respondError(w, http.StatusForbidden, "Cannot access other tenants")
			return
		}
	}

	// Get tenant to check it exists and get quota
	t, err := s.registry.State().Get(tenantID)
	if err != nil {
		s.respondError(w, http.StatusNotFound, "Tenant not found")
		return
	}

	// Get usage
	usage, err := s.registry.GetUsage(tenantID)
	if err != nil {
		s.respondError(w, http.StatusNotFound, "Usage data not found")
		return
	}

	response := TenantUsageResponse{
		TenantID:     tenantID,
		NodeCount:    usage.NodeCount,
		EdgeCount:    usage.EdgeCount,
		StorageBytes: usage.StorageBytes,
		LastUpdated:  usage.LastUpdated,
	}

	if t.Quota != nil {
		response.QuotaUsage = tenant.NewQuotaUsage(t.Quota, usage)
	}

	s.respondJSON(w, http.StatusOK, response)
}

// handleSuspendTenant handles POST /tenants/{id}/suspend (admin only)
func (s *Server) handleSuspendTenant(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	// Extract tenant ID
	parts, ok := s.NewPathExtractor(w, r).ExtractParts("/api/v1/tenants/")
	if !ok {
		return
	}
	if len(parts) < 2 || parts[1] != "suspend" {
		s.respondError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	tenantID := parts[0]

	claims := s.requireAdminClaims(w, r)
	if claims == nil {
		return
	}

	if err := s.registry.Suspend(tenantID); err != nil {
		s.respondTenantChangeError(w, r, tenantEvent(tenantID, audit.ActionUpdate), err)
		return
	}

	// Log audit event
	s.logAuditEvent(&audit.Event{
		TenantID:     tenantID,
		UserID:       claims.UserID,
		Username:     claims.Username,
		Action:       audit.ActionUpdate,
		ResourceType: "tenant",
		ResourceID:   tenantID,
		Status:       audit.StatusSuccess,
		IPAddress:    getIPAddress(r),
		UserAgent:    r.UserAgent(),
		Metadata:     map[string]any{"action": "suspend"},
	})

	s.respondJSON(w, http.StatusOK, map[string]string{
		"message": "Tenant suspended",
		"id":      tenantID,
	})
}

// handleActivateTenant handles POST /tenants/{id}/activate (admin only)
func (s *Server) handleActivateTenant(w http.ResponseWriter, r *http.Request) {
	if !s.tenantsEnabled {
		s.respondError(w, http.StatusServiceUnavailable, "Multi-tenancy is not enabled")
		return
	}

	// Extract tenant ID
	parts, ok := s.NewPathExtractor(w, r).ExtractParts("/api/v1/tenants/")
	if !ok {
		return
	}
	if len(parts) < 2 || parts[1] != "activate" {
		s.respondError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	tenantID := parts[0]

	claims := s.requireAdminClaims(w, r)
	if claims == nil {
		return
	}

	if err := s.registry.Activate(tenantID); err != nil {
		s.respondTenantChangeError(w, r, tenantEvent(tenantID, audit.ActionUpdate), err)
		return
	}

	// Log audit event
	s.logAuditEvent(&audit.Event{
		TenantID:     tenantID,
		UserID:       claims.UserID,
		Username:     claims.Username,
		Action:       audit.ActionUpdate,
		ResourceType: "tenant",
		ResourceID:   tenantID,
		Status:       audit.StatusSuccess,
		IPAddress:    getIPAddress(r),
		UserAgent:    r.UserAgent(),
		Metadata:     map[string]any{"action": "activate"},
	})

	s.respondJSON(w, http.StatusOK, map[string]string{
		"message": "Tenant activated",
		"id":      tenantID,
	})
}

// The fixed texts of a change that could not be saved. A client gets no other
// text: the error of a save holds the path of the data directory and the text
// of the file system.
const (
	tenantNotSavedMessage      = "The change was not saved."
	tenantResultUnknownMessage = "The result is not known. Send the request again."
	tenantTooLargeMessage      = "The change was not saved: the tenant list and the masking policies are too large."
	deleteNotCompleteMessage   = "The delete is not complete. Send the request again."
)

// saveFailure is the answer to a change that could not be saved.
func saveFailure(err error) (status int, message string) {
	switch {
	case errors.Is(err, tenant.ErrDocumentTooLarge):
		return http.StatusRequestEntityTooLarge, tenantTooLargeMessage
	case errors.Is(err, tenant.ErrResultUnknown):
		return http.StatusInternalServerError, tenantResultUnknownMessage
	default:
		return http.StatusInternalServerError, tenantNotSavedMessage
	}
}

// auditSaveFailure records a save that failed, or whose result is not known.
func (s *Server) auditSaveFailure(r *http.Request, event audit.Event, err error) {
	event.Status = audit.StatusFailure
	_, event.ErrorMessage = saveFailure(err)
	s.logRequestEvent(r, event)
}

// respondTenantChangeError answers an error of a registry change. event names
// the change, for the audit log of a save that failed.
func (s *Server) respondTenantChangeError(w http.ResponseWriter, r *http.Request, event audit.Event, err error) {
	switch {
	case errors.Is(err, tenant.ErrTenantNotFound):
		s.respondError(w, http.StatusNotFound, "Tenant not found")
	case errors.Is(err, tenant.ErrTenantDeleted), errors.Is(err, tenant.ErrTenantExists), errors.Is(err, tenant.ErrDeleteRunning):
		s.respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, tenant.ErrInvalidTenantID), errors.Is(err, tenant.ErrInvalidTenantName):
		s.respondError(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("ERROR [save tenant change]: %v", err)
		s.auditSaveFailure(r, event, err)
		status, message := saveFailure(err)
		s.respondError(w, status, message)
	}
}

// respondDeleteIncomplete answers a delete that stopped after the tenant was
// suspended. The same request completes it.
func (s *Server) respondDeleteIncomplete(w http.ResponseWriter, r *http.Request, tenantID, step string, err error) {
	log.Printf("ERROR [tenant delete %q: %s]: %v", tenantID, step, err)
	event := tenantEvent(tenantID, audit.ActionDelete)
	event.Status, event.ErrorMessage = audit.StatusFailure, deleteNotCompleteMessage
	event.Metadata = map[string]any{"step": step}
	s.logRequestEvent(r, event)
	s.respondError(w, http.StatusInternalServerError, deleteNotCompleteMessage)
}

// tenantToResponse converts a tenant to API response format
func tenantToResponse(t *tenant.Tenant) TenantResponse {
	return TenantResponse{
		ID:          t.ID,
		Name:        t.Name,
		Description: t.Description,
		Status:      t.Status,
		Quota:       t.Quota,
		Metadata:    t.Metadata,
		CreatedAt:   t.CreatedAt,
		UpdatedAt:   t.UpdatedAt,
	}
}

// extractPathParam extracts a path parameter after a prefix
func extractPathParam(path, prefix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	return strings.TrimPrefix(path, prefix)
}

// handleTenantsEndpoint routes /api/v1/tenants based on HTTP method
func (s *Server) handleTenantsEndpoint(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleListTenants(w, r)
	case http.MethodPost:
		s.handleCreateTenant(w, r)
	default:
		s.respondError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// handleTenantEndpoint routes /api/v1/tenants/{id}[/action] based on HTTP method and path
func (s *Server) handleTenantEndpoint(w http.ResponseWriter, r *http.Request) {
	parts, ok := s.NewPathExtractor(w, r).ExtractParts("/api/v1/tenants/")
	if !ok {
		return
	}
	if parts[0] == "" {
		// Defensive: catches double-slash URLs like /api/v1/tenants//abc
		// where ExtractParts returns ["", "abc"] but the tenant ID is empty.
		s.respondError(w, http.StatusBadRequest, "Tenant ID is required")
		return
	}

	// Check for sub-resource actions
	if len(parts) >= 2 {
		switch parts[1] {
		case "usage":
			if r.Method == http.MethodGet {
				s.handleGetTenantUsage(w, r)
				return
			}
		case "suspend":
			if r.Method == http.MethodPost {
				if s.requireAdminClaims(w, r) == nil {
					return
				}
				s.handleSuspendTenant(w, r)
				return
			}
		case "activate":
			if r.Method == http.MethodPost {
				if s.requireAdminClaims(w, r) == nil {
					return
				}
				s.handleActivateTenant(w, r)
				return
			}
		}
		s.respondError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Handle base tenant resource
	switch r.Method {
	case http.MethodGet:
		s.handleGetTenant(w, r)
	case http.MethodPut:
		if s.requireAdminClaims(w, r) == nil {
			return
		}
		s.handleUpdateTenant(w, r)
	case http.MethodDelete:
		if s.requireAdminClaims(w, r) == nil {
			return
		}
		s.handleDeleteTenant(w, r)
	default:
		s.respondError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}
