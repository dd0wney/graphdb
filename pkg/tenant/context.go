package tenant

import (
	"context"
	"errors"
	"fmt"

	"github.com/dd0wney/graphdb/pkg/masking"
)

// contextKey is an unexported type for context keys to prevent collisions
type contextKey struct{}

// tenantKey is the context key for tenant ID
var tenantKey = contextKey{}

// WithTenant returns a new context with the tenant ID set
func WithTenant(ctx context.Context, tenantID string) context.Context {
	if tenantID == "" {
		tenantID = DefaultTenantID
	}
	return context.WithValue(ctx, tenantKey, tenantID)
}

// FromContext extracts the tenant ID from the context.
// Returns the tenant ID and true if found, or empty string and false if not.
func FromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	tenantID, ok := ctx.Value(tenantKey).(string)
	return tenantID, ok
}

// MustFromContext extracts the tenant ID from the context.
// Returns DefaultTenantID if not found (safe for backward compatibility).
func MustFromContext(ctx context.Context) string {
	tenantID, ok := FromContext(ctx)
	if !ok || tenantID == "" {
		return DefaultTenantID
	}
	return tenantID
}

// IsDefaultTenant returns true if the tenant ID is the default tenant
func IsDefaultTenant(tenantID string) bool {
	return tenantID == "" || tenantID == DefaultTenantID
}

// PolicyReader is the part of a request's state that masking reads. *State is
// one.
type PolicyReader interface {
	Policy(id string) (*masking.Policy, error)
}

type stateKey struct{}

// WithState returns a context that carries the state of one request. Every mask
// of the request then comes from the same moment.
func WithState(ctx context.Context, state PolicyReader) context.Context {
	return context.WithValue(ctx, stateKey{}, state)
}

// MaskingPolicy returns the policy that applies to the request in ctx, or nil
// when nothing is to be masked: no tenant, or no policy for it. It reads the
// state from WithState, and current only for a context that carries none.
//
// A caller that gets an error must not show the data: only
// masking.ErrPolicyNotFound means "no mask".
func MaskingPolicy(ctx context.Context, current *Registry) (*masking.Policy, error) {
	id, ok := FromContext(ctx)
	if !ok || id == "" {
		return nil, nil
	}
	policies, ok := ctx.Value(stateKey{}).(PolicyReader)
	if !ok {
		if current == nil {
			return nil, nil
		}
		policies = current.State()
	}
	policy, err := policies.Policy(id)
	if errors.Is(err, masking.ErrPolicyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the masking policy: %w", err)
	}
	return policy, nil
}
