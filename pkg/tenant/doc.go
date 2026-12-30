// Package tenant provides graphdb's multi-tenancy primitives.
//
// Two pieces work together. The context helpers [WithTenant] and [FromContext]
// (and [MustFromContext]) thread a tenant ID through a request's
// context.Context; the storage and API layers use that ID to scope every
// operation. [Registry] (from [OpenRegistry]) holds the tenants, their masking
// policies and their usage counters. It saves the tenants and the policies
// through a [DocumentStore]; the counters stay in memory.
//
// A "default" tenant is pre-created for backward compatibility with tenant-blind
// callers. Internally the registry keys by tenantid.TenantID; its public methods
// accept plain tenant-ID strings for HTTP-handler convenience.
package tenant
