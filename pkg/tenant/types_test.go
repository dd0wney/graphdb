package tenant

import "testing"

// Types tests

func TestTenant_IsActive(t *testing.T) {
	tests := []struct {
		status   TenantStatus
		expected bool
	}{
		{TenantStatusActive, true},
		{TenantStatusSuspended, false},
		{TenantStatusDeleted, false},
	}

	for _, tt := range tests {
		tenant := &Tenant{Status: tt.status}
		if tenant.IsActive() != tt.expected {
			t.Errorf("Tenant.IsActive() with status %s = %v, expected %v", tt.status, tenant.IsActive(), tt.expected)
		}
	}
}

func TestTenantQuota_IsUnlimited(t *testing.T) {
	tests := []struct {
		name     string
		quota    *TenantQuota
		expected bool
	}{
		{
			name:     "All unlimited",
			quota:    &TenantQuota{MaxNodes: -1, MaxEdges: -1, MaxStorageBytes: -1},
			expected: true,
		},
		{
			name:     "Nodes limited",
			quota:    &TenantQuota{MaxNodes: 100, MaxEdges: -1, MaxStorageBytes: -1},
			expected: false,
		},
		{
			name:     "All limited",
			quota:    &TenantQuota{MaxNodes: 100, MaxEdges: 500, MaxStorageBytes: 1024},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.quota.IsUnlimited() != tt.expected {
				t.Errorf("IsUnlimited() = %v, expected %v", tt.quota.IsUnlimited(), tt.expected)
			}
		})
	}
}

func TestNewQuotaUsage(t *testing.T) {
	usage := &TenantUsage{
		NodeCount:    25,
		EdgeCount:    100,
		StorageBytes: 5368709120, // 5GB
	}

	quota := &TenantQuota{
		MaxNodes:        100,
		MaxEdges:        500,
		MaxStorageBytes: 10737418240, // 10GB
	}

	qu := NewQuotaUsage(quota, usage)

	if qu.NodesUsed != 25 {
		t.Errorf("Expected NodesUsed 25, got %d", qu.NodesUsed)
	}

	if qu.NodesLimit != 100 {
		t.Errorf("Expected NodesLimit 100, got %d", qu.NodesLimit)
	}

	if qu.NodesPercent != 25.0 {
		t.Errorf("Expected NodesPercent 25.0, got %f", qu.NodesPercent)
	}

	if qu.EdgesPercent != 20.0 {
		t.Errorf("Expected EdgesPercent 20.0, got %f", qu.EdgesPercent)
	}

	if qu.StoragePercent != 50.0 {
		t.Errorf("Expected StoragePercent 50.0, got %f", qu.StoragePercent)
	}
}

func TestNewQuotaUsage_NilQuota(t *testing.T) {
	usage := &TenantUsage{
		NodeCount: 100,
		EdgeCount: 500,
	}

	qu := NewQuotaUsage(nil, usage)

	if qu.NodesLimit != -1 {
		t.Errorf("Expected NodesLimit -1 for nil quota, got %d", qu.NodesLimit)
	}

	if qu.NodesPercent != -1 {
		t.Errorf("Expected NodesPercent -1 for nil quota, got %f", qu.NodesPercent)
	}
}

func TestDefaultQuota(t *testing.T) {
	quota := DefaultQuota()

	if quota.MaxNodes != 1000000 {
		t.Errorf("Expected MaxNodes 1000000, got %d", quota.MaxNodes)
	}

	if quota.MaxEdges != 5000000 {
		t.Errorf("Expected MaxEdges 5000000, got %d", quota.MaxEdges)
	}

	if quota.MaxStorageBytes != 10737418240 {
		t.Errorf("Expected MaxStorageBytes 10737418240, got %d", quota.MaxStorageBytes)
	}
}
