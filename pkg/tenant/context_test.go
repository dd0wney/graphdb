package tenant

import (
	"context"
	"testing"
)

// Context tests

func TestWithTenant_FromContext(t *testing.T) {
	ctx := context.Background()

	// Add tenant to context
	ctx = WithTenant(ctx, "my-tenant")

	// Extract tenant
	tenantID, ok := FromContext(ctx)
	if !ok {
		t.Error("Expected to find tenant in context")
	}

	if tenantID != "my-tenant" {
		t.Errorf("Expected tenant 'my-tenant', got %s", tenantID)
	}
}

func TestWithTenant_EmptyDefaults(t *testing.T) {
	ctx := context.Background()

	// Empty tenant should default to DefaultTenantID
	ctx = WithTenant(ctx, "")

	tenantID, ok := FromContext(ctx)
	if !ok {
		t.Error("Expected to find tenant in context")
	}

	if tenantID != DefaultTenantID {
		t.Errorf("Expected default tenant, got %s", tenantID)
	}
}

func TestMustFromContext(t *testing.T) {
	// With tenant set
	ctx := WithTenant(context.Background(), "my-tenant")
	if MustFromContext(ctx) != "my-tenant" {
		t.Errorf("Expected 'my-tenant', got %s", MustFromContext(ctx))
	}

	// Without tenant - should return default
	ctx = context.Background()
	if MustFromContext(ctx) != DefaultTenantID {
		t.Errorf("Expected default tenant, got %s", MustFromContext(ctx))
	}
}

func TestFromContext_NilContext(t *testing.T) {
	// Deliberately pass nil to assert FromContext defends against it.
	// The SA1012 lint rule warns against nil contexts in general use; this
	// test is the exception — we're testing the defensive code path.
	//nolint:staticcheck // SA1012: testing nil-context defensive behaviour
	tenantID, ok := FromContext(nil)
	if ok {
		t.Error("Expected ok to be false for nil context")
	}
	if tenantID != "" {
		t.Errorf("Expected empty string, got %s", tenantID)
	}
}

func TestIsDefaultTenant(t *testing.T) {
	tests := []struct {
		tenantID string
		expected bool
	}{
		{"", true},
		{DefaultTenantID, true},
		{"other-tenant", false},
		{"DEFAULT", false}, // Case sensitive
	}

	for _, tt := range tests {
		result := IsDefaultTenant(tt.tenantID)
		if result != tt.expected {
			t.Errorf("IsDefaultTenant(%q) = %v, expected %v", tt.tenantID, result, tt.expected)
		}
	}
}
