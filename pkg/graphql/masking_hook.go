package graphql

import (
	"context"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// MaskingDeps bundles the per-tenant masking dependencies that GraphQL
// resolvers need to apply a tenant's masking policy at response-shaping
// time. The deps are server-lifecycle and captured in resolver closures
// (mirroring how *storage.GraphStorage is captured); the actual tenant
// and policy are resolved per-request via context.
//
// A nil *MaskingDeps means masking is disabled for this schema (e.g.,
// CLI builds, tests, or schema variants that aren't on the production
// API path). All resolver hook sites tolerate nil deps gracefully.
type MaskingDeps struct {
	// Registry gives the policy to a context that carries no request state.
	Registry *tenant.Registry
	Masker   *masking.Masker
}

// applyMaskingPolicyForGraphQL is the GraphQL-side twin of the REST
// Server.applyMaskingPolicy hook. Resolvers call this just before
// iterating node.Properties / edge.Properties to ensure tenant-policy
// masking is consistent across REST and GraphQL response surfaces.
//
// It returns props unchanged without deps or a masker, without a tenant in ctx,
// and for a tenant with no policy. On an error the resolver must fail.
func applyMaskingPolicyForGraphQL(
	ctx context.Context, deps *MaskingDeps, props map[string]storage.Value,
) (map[string]storage.Value, error) {
	if deps == nil || deps.Masker == nil || ctx == nil || len(props) == 0 {
		return props, nil
	}
	policy, err := tenant.MaskingPolicy(ctx, deps.Registry)
	if err != nil {
		return nil, err
	}
	return policy.ApplyToStorageValues(props, deps.Masker), nil
}
