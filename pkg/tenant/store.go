package tenant

import (
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/dd0wney/graphdb/pkg/tenantid"
)

const (
	MinTenantNameLength = 3
	MaxTenantNameLength = 100
	MinTenantIDLength   = 3
	MaxTenantIDLength   = 64
)

// tenantIDRegex validates tenant IDs (alphanumeric, hyphens, underscores)
var tenantIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// ValidateTenantID reports whether id is an acceptable tenant identifier:
// 3-64 characters, starting alphanumeric, containing only alphanumerics,
// hyphens, and underscores. It is the single source of truth for what a
// tenant ID may contain — both creation (validateTenant) and the admin
// X-Tenant-ID override path (security audit M-5) route through it, so a
// value that can never be created can never be supplied as an override
// either. Rejecting here also closes the log-injection vector: a value
// that passes has no CR/LF or control characters to smuggle into logs.
func ValidateTenantID(id string) error {
	if len(id) < MinTenantIDLength || len(id) > MaxTenantIDLength {
		return fmt.Errorf("%w: ID must be %d-%d characters", ErrInvalidTenantID, MinTenantIDLength, MaxTenantIDLength)
	}
	if !tenantIDRegex.MatchString(id) {
		return fmt.Errorf("%w: ID must be alphanumeric with hyphens/underscores", ErrInvalidTenantID)
	}
	return nil
}

// TenantStore manages tenant storage and operations.
//
// Internal maps are keyed by tenantid.TenantID since audit task A1
// (2026-05-06). Public method signatures still take "tenantID string"
// to avoid mass migration of HTTP handlers; conversion happens at the
// boundary inside each method. A3 will migrate the public surface.
type TenantStore struct {
	tenants map[tenantid.TenantID]*Tenant      // tenantID -> Tenant
	usage   map[tenantid.TenantID]*TenantUsage // tenantID -> TenantUsage
	mu      sync.RWMutex
}

// NewTenantStore creates a new tenant store with a default tenant
func NewTenantStore() *TenantStore {
	store := &TenantStore{
		tenants: make(map[tenantid.TenantID]*Tenant),
		usage:   make(map[tenantid.TenantID]*TenantUsage),
	}

	// Create the default tenant for backward compatibility
	now := time.Now().UnixMilli()
	store.tenants[tenantid.Default] = &Tenant{
		ID:          DefaultTenantID,
		Name:        "Default Tenant",
		Description: "Default tenant for backward compatibility",
		Status:      TenantStatusActive,
		Quota:       nil, // Unlimited for default tenant
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	store.usage[tenantid.Default] = NewTenantUsage(DefaultTenantID)

	return store
}

// Create creates a new tenant
func (s *TenantStore) Create(tenant *Tenant) error {
	if err := s.validateTenant(tenant); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check for duplicate ID
	if _, exists := s.tenants[tenantid.TenantID(tenant.ID)]; exists {
		return fmt.Errorf("%w: %s", ErrTenantExists, tenant.ID)
	}

	// Set timestamps
	now := time.Now().UnixMilli()
	tenant.CreatedAt = now
	tenant.UpdatedAt = now

	// Set default status if not specified
	if tenant.Status == "" {
		tenant.Status = TenantStatusActive
	}

	// Store tenant
	s.tenants[tenantid.TenantID(tenant.ID)] = tenant
	s.usage[tenantid.TenantID(tenant.ID)] = NewTenantUsage(tenant.ID)

	return nil
}

// Get retrieves a tenant by ID
func (s *TenantStore) Get(tenantID string) (*Tenant, error) {
	if tenantID == "" {
		return nil, ErrInvalidTenantID
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	tenant, exists := s.tenants[tenantid.TenantID(tenantID)]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	return tenant, nil
}

// GetActive retrieves a tenant by ID and verifies it's active
func (s *TenantStore) GetActive(tenantID string) (*Tenant, error) {
	tenant, err := s.Get(tenantID)
	if err != nil {
		return nil, err
	}

	switch tenant.Status {
	case TenantStatusSuspended:
		return nil, fmt.Errorf("%w: %s", ErrTenantSuspended, tenantID)
	case TenantStatusDeleted:
		return nil, fmt.Errorf("%w: %s", ErrTenantDeleted, tenantID)
	}

	return tenant, nil
}

// List returns all tenants (excluding deleted)
func (s *TenantStore) List() []*Tenant {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenants := make([]*Tenant, 0, len(s.tenants))
	for _, tenant := range s.tenants {
		if tenant.Status != TenantStatusDeleted {
			tenants = append(tenants, tenant)
		}
	}

	return tenants
}

// ListAll returns all tenants including deleted
func (s *TenantStore) ListAll() []*Tenant {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenants := make([]*Tenant, 0, len(s.tenants))
	for _, tenant := range s.tenants {
		tenants = append(tenants, tenant)
	}

	return tenants
}

// Update updates an existing tenant. An empty Status keeps the stored one, so
// that a caller cannot undo a Suspend with a copy that it read before.
func (s *TenantStore) Update(tenant *Tenant) error {
	if tenant.ID == "" {
		return ErrInvalidTenantID
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, err := s.changeableLocked(tenant.ID)
	if err != nil {
		return err
	}

	// Validate name if changed
	if tenant.Name != existing.Name {
		if len(tenant.Name) < MinTenantNameLength || len(tenant.Name) > MaxTenantNameLength {
			return ErrInvalidTenantName
		}
	}

	// Update mutable fields
	updated := *existing
	updated.Name = tenant.Name
	updated.Description = tenant.Description
	if tenant.Status != "" {
		updated.Status = tenant.Status
	}
	updated.Quota = tenant.Quota
	updated.Metadata = tenant.Metadata
	s.storeLocked(updated)

	return nil
}

// Delete soft-deletes a tenant (marks as deleted)
func (s *TenantStore) Delete(tenantID string) error {
	if tenantID == "" {
		return ErrInvalidTenantID
	}

	// Prevent deletion of default tenant
	if tenantID == DefaultTenantID {
		return fmt.Errorf("cannot delete default tenant")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Not changeableLocked: a repeated delete must succeed, because the
	// caller retries a delete to complete an erasure.
	existing, exists := s.tenants[tenantid.TenantID(tenantID)]
	if !exists {
		return fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	deleted := *existing
	deleted.Status = TenantStatusDeleted
	s.storeLocked(deleted)

	return nil
}

// Suspend suspends a tenant
func (s *TenantStore) Suspend(tenantID string) error {
	return s.setStatus(tenantID, TenantStatusSuspended)
}

// Activate activates a suspended tenant
func (s *TenantStore) Activate(tenantID string) error {
	return s.setStatus(tenantID, TenantStatusActive)
}

func (s *TenantStore) setStatus(tenantID string, status TenantStatus) error {
	if tenantID == "" {
		return ErrInvalidTenantID
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, err := s.changeableLocked(tenantID)
	if err != nil {
		return err
	}

	changed := *existing
	changed.Status = status
	s.storeLocked(changed)

	return nil
}

// changeableLocked returns the record of a tenant that can still change. A
// delete is final. The caller holds s.mu and must not write to the record,
// because Get and List give it out without a copy.
func (s *TenantStore) changeableLocked(tenantID string) (*Tenant, error) {
	existing, exists := s.tenants[tenantid.TenantID(tenantID)]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}
	if existing.Status == TenantStatusDeleted {
		return nil, fmt.Errorf("%w: %s", ErrTenantDeleted, tenantID)
	}
	return existing, nil
}

// storeLocked replaces a record with a new one. The caller holds s.mu.
func (s *TenantStore) storeLocked(tenant Tenant) {
	tenant.UpdatedAt = time.Now().UnixMilli()
	s.tenants[tenantid.TenantID(tenant.ID)] = &tenant
}

// GetUsage returns the usage for a tenant
func (s *TenantStore) GetUsage(tenantID string) (*TenantUsage, error) {
	if tenantID == "" {
		return nil, ErrInvalidTenantID
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	return usage, nil
}

// UpdateUsage updates the usage for a tenant
func (s *TenantStore) UpdateUsage(tenantID string, nodeCount, edgeCount, storageBytes int64) error {
	if tenantID == "" {
		return ErrInvalidTenantID
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		return fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	usage.NodeCount = nodeCount
	usage.EdgeCount = edgeCount
	usage.StorageBytes = storageBytes
	usage.LastUpdated = time.Now().UnixMilli()

	return nil
}

// IncrementNodeCount atomically increments the node count for a tenant
func (s *TenantStore) IncrementNodeCount(tenantID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		// Auto-create usage for backward compatibility
		usage = NewTenantUsage(tenantID)
		s.usage[tenantid.TenantID(tenantID)] = usage
	}

	usage.NodeCount++
	usage.LastUpdated = time.Now().UnixMilli()

	return nil
}

// DecrementNodeCount atomically decrements the node count for a tenant
func (s *TenantStore) DecrementNodeCount(tenantID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		return nil // Nothing to decrement
	}

	if usage.NodeCount > 0 {
		usage.NodeCount--
		usage.LastUpdated = time.Now().UnixMilli()
	}

	return nil
}

// IncrementEdgeCount atomically increments the edge count for a tenant
func (s *TenantStore) IncrementEdgeCount(tenantID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		// Auto-create usage for backward compatibility
		usage = NewTenantUsage(tenantID)
		s.usage[tenantid.TenantID(tenantID)] = usage
	}

	usage.EdgeCount++
	usage.LastUpdated = time.Now().UnixMilli()

	return nil
}

// DecrementEdgeCount atomically decrements the edge count for a tenant
func (s *TenantStore) DecrementEdgeCount(tenantID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		return nil // Nothing to decrement
	}

	if usage.EdgeCount > 0 {
		usage.EdgeCount--
		usage.LastUpdated = time.Now().UnixMilli()
	}

	return nil
}

// CheckNodeQuota checks if a tenant can create a new node
func (s *TenantStore) CheckNodeQuota(tenantID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenant, exists := s.tenants[tenantid.TenantID(tenantID)]
	if !exists {
		// Allow for backward compatibility (default tenant)
		if tenantID == DefaultTenantID {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		return nil // No usage tracked yet
	}

	return usage.CheckNodeQuota(tenant.Quota)
}

// CheckEdgeQuota checks if a tenant can create a new edge
func (s *TenantStore) CheckEdgeQuota(tenantID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenant, exists := s.tenants[tenantid.TenantID(tenantID)]
	if !exists {
		// Allow for backward compatibility (default tenant)
		if tenantID == DefaultTenantID {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	usage, exists := s.usage[tenantid.TenantID(tenantID)]
	if !exists {
		return nil // No usage tracked yet
	}

	return usage.CheckEdgeQuota(tenant.Quota)
}

// Exists returns true if the tenant exists
func (s *TenantStore) Exists(tenantID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	_, exists := s.tenants[tenantid.TenantID(tenantID)]
	return exists
}

// Count returns the number of tenants (excluding deleted)
func (s *TenantStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	count := 0
	for _, tenant := range s.tenants {
		if tenant.Status != TenantStatusDeleted {
			count++
		}
	}

	return count
}

// validateTenant validates tenant fields
func (s *TenantStore) validateTenant(tenant *Tenant) error {
	if tenant == nil {
		return ErrInvalidTenantID
	}

	// Validate ID (single source of truth — see ValidateTenantID).
	if err := ValidateTenantID(tenant.ID); err != nil {
		return err
	}

	// Validate name
	if len(tenant.Name) < MinTenantNameLength || len(tenant.Name) > MaxTenantNameLength {
		return ErrInvalidTenantName
	}

	return nil
}

// GetTenantInfo returns a summary view of a tenant with usage
func (s *TenantStore) GetTenantInfo(tenantID string) (*TenantInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenant, exists := s.tenants[tenantid.TenantID(tenantID)]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, tenantID)
	}

	usage := s.usage[tenantid.TenantID(tenantID)]
	if usage == nil {
		usage = NewTenantUsage(tenantID)
	}

	info := &TenantInfo{
		ID:        tenant.ID,
		Name:      tenant.Name,
		Status:    tenant.Status,
		NodeCount: usage.NodeCount,
		EdgeCount: usage.EdgeCount,
	}

	if tenant.Quota != nil {
		info.QuotaUsage = NewQuotaUsage(tenant.Quota, usage)
	}

	return info, nil
}
