package api

import (
	"context"
	"slices"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/query"
	"github.com/dd0wney/graphdb/pkg/storage"
)

// maskResultRows applies the tenant's masking policy to property values that a
// query returns outside their node or relationship: p.ssn, an alias of it,
// COLLECT(p.ssn), or a value calculated from it. Whole nodes and relationships
// are masked already, in nodeToResponse and edgeToResponse.
//
// It runs on the finished rows. The query itself reads the stored values, so a
// policy never changes which rows a query finds (docs/COMPLIANCE.md, 4.3).
//
// rows must belong to the caller, as the result of decodeResultRows does: the
// masked values replace the old ones in place.
func (s *Server) maskResultRows(ctx context.Context, q *query.Query, columns []string, rows []map[string]any) []map[string]any {
	policy := s.tenantMaskingPolicy(ctx)
	if !policy.MasksAny() {
		return rows
	}
	exposures := query.ColumnExposures(q, columns)
	shown := make(map[string]bool, len(exposures))
	for name, exposure := range exposures {
		shown[name] = showsNoMaskedValue(policy, s.masker, exposure)
	}
	for _, row := range rows {
		for name, value := range row {
			if !shown[name] {
				row[name] = maskExposedValue(policy, s.masker, exposures[name], value)
			}
		}
	}
	return rows
}

// showsNoMaskedValue reports whether a column can stay as it is. It checks the
// name of each property behind the column, and a query can name a thousand of
// them, so it must run one time for a column and not for each row.
func showsNoMaskedValue(policy *masking.Policy, masker *masking.Masker, exposure query.Exposure) bool {
	switch exposure.Kind {
	case query.ExposesNothing, query.ExposesEntity:
		return true
	case query.ExposesProperty, query.ExposesDerived:
		return !slices.ContainsFunc(exposure.Properties, func(name string) bool { return policy.Masks(name, masker) })
	default:
		return false
	}
}

// maskLinkList masks the links that a variable-length pattern binds. The list
// keeps the internal form that v1.16.0 gives it, with each value in base64: a
// patch release must not change it. The next minor release does.
func (s *Server) maskLinkList(ctx context.Context, links []*storage.Edge) []*storage.Edge {
	policy := s.tenantMaskingPolicy(ctx)
	if !policy.MasksAny() {
		return links
	}
	masked := make([]*storage.Edge, len(links))
	for i, link := range links {
		if link == nil {
			continue
		}
		edge := *link
		edge.Properties = policy.ApplyToStorageValues(link.Properties, s.masker)
		masked[i] = &edge
	}
	return masked
}

// maskExposedValue masks one value of a column that shows a masked property.
func maskExposedValue(policy *masking.Policy, masker *masking.Masker, exposure query.Exposure, value any) any {
	if value == nil || value == "" {
		return value // nothing to hide: a missing property, or toUpper of one
	}
	if items, isList := value.([]any); isList && exposure.ListDepth > 0 {
		exposure.ListDepth--
		masked := make([]any, len(items))
		for i, item := range items {
			masked[i] = maskExposedValue(policy, masker, exposure, item)
		}
		return masked
	}

	switch exposure.Kind {
	case query.ExposesProperty:
		return policy.ApplyValue(exposure.Properties[0], value, masker)
	case query.ExposesPropertyMap:
		if properties, isMap := value.(map[string]any); isMap {
			return policy.Apply(properties, masker)
		}
	}
	// The strategy of a property does not fit a calculated value: "partial"
	// on substring(p.ssn, 0, 4) would show all of it.
	return masker.ApplyStrategy("-", masking.StrategyRedact, masking.FieldTypeGeneric)
}
