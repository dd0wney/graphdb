package graphql

import (
	"fmt"
	"strings"

	"github.com/graphql-go/graphql"

	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// LimitConfig defines limits for query results
type LimitConfig struct {
	DefaultLimit int // Default limit when no limit specified
	MaxLimit     int // Maximum allowed limit
}

// ValidateLimitConfig validates the limit configuration
func ValidateLimitConfig(config *LimitConfig) error {
	if config.MaxLimit <= 0 {
		return fmt.Errorf("max limit must be greater than 0, got %d", config.MaxLimit)
	}
	if config.DefaultLimit > config.MaxLimit {
		return fmt.Errorf("default limit (%d) cannot exceed max limit (%d)", config.DefaultLimit, config.MaxLimit)
	}
	if config.DefaultLimit <= 0 {
		return fmt.Errorf("default limit must be greater than 0, got %d", config.DefaultLimit)
	}
	return nil
}

// applyLimit applies default and max limit constraints to a limit value
func applyLimit(requestedLimit int, config *LimitConfig) int {
	// If no limit specified or negative, use default
	if requestedLimit < 0 {
		return config.DefaultLimit
	}

	// If limit is 0, return 0 (empty results)
	if requestedLimit == 0 {
		return 0
	}

	// Cap at max limit
	if requestedLimit > config.MaxLimit {
		return config.MaxLimit
	}

	return requestedLimit
}

// requestedLimit reads the `limit` argument, or -1 when the caller gave none
// so applyLimit substitutes the default.
func requestedLimit(args map[string]any) int {
	if limit, ok := args["limit"].(int); ok {
		return limit
	}
	return -1
}

// GenerateSchemaWithLimits generates a GraphQL schema with filtering
// and result limits (tenant-blind). API callers should use
// GenerateSchemaWithLimitsForTenant per audit A9 (#36).
//
// Masking is disabled (deps = nil); use GenerateSchemaWithLimitsForTenant
// for the production path that needs per-tenant masking.
func GenerateSchemaWithLimits(gs *storage.GraphStorage, config *LimitConfig) (graphql.Schema, error) {
	if err := ValidateLimitConfig(config); err != nil {
		return graphql.Schema{}, err
	}
	return generateSchemaWithLimitsForLabels(gs, config, gs.GetAllLabels(), nil)
}

// GenerateSchemaWithLimitsForTenant scopes the schema's type
// registry to one tenant's labels. Audit A9 (2026-05-08).
//
// deps is the F3 masking hookup; nil disables masking. The
// pkg/api server passes the server's PolicyStore + Masker.
func GenerateSchemaWithLimitsForTenant(gs *storage.GraphStorage, config *LimitConfig, tenantID string, deps *MaskingDeps) (graphql.Schema, error) {
	if err := ValidateLimitConfig(config); err != nil {
		return graphql.Schema{}, err
	}
	return generateSchemaWithLimitsForLabels(gs, config, gs.GetLabelsForTenant(tenantID), deps)
}

func generateSchemaWithLimitsForLabels(gs *storage.GraphStorage, config *LimitConfig, labels []string, deps *MaskingDeps) (graphql.Schema, error) {
	nodeTypes := make(map[string]*graphql.Object)

	// Create where input type
	whereInputType := graphql.NewScalar(graphql.ScalarConfig{
		Name:        "WhereInput",
		Description: "Filter conditions for queries",
		Serialize: func(value any) any {
			return value
		},
	})

	// Create orderBy input type once
	orderByInputType := createOrderByInputType()

	// Create node types
	for _, label := range labels {
		nodeTypes[label] = createNodeType(label, deps)
	}

	// Create edge type
	edgeType := createEdgeType(deps)

	// Create query fields
	queryFields := graphql.Fields{
		"health": &graphql.Field{
			Type: graphql.String,
			Resolve: func(p graphql.ResolveParams) (any, error) {
				return "ok", nil
			},
		},
	}

	// Add node queries with filtering and limits
	for _, label := range labels {
		nodeType := nodeTypes[label]

		// Singular query (no filtering/limits needed)
		singularName := strings.ToLower(label)
		queryFields[singularName] = &graphql.Field{
			Type: nodeType,
			Args: graphql.FieldConfigArgument{
				"id": &graphql.ArgumentConfig{
					Type: graphql.NewNonNull(graphql.ID),
				},
			},
			Resolve: createNodeResolver(gs, label),
		}

		// Plural query with filtering and limits
		pluralName := strings.ToLower(label) + "s"
		queryFields[pluralName] = &graphql.Field{
			Type: graphql.NewList(nodeType),
			Args: graphql.FieldConfigArgument{
				"where": &graphql.ArgumentConfig{
					Type: whereInputType,
				},
				"orderBy": &graphql.ArgumentConfig{
					Type: orderByInputType,
				},
				"limit": &graphql.ArgumentConfig{
					Type: graphql.Int,
				},
				"offset": &graphql.ArgumentConfig{
					Type: graphql.Int,
				},
				"after": &graphql.ArgumentConfig{
					Type:        graphql.ID,
					Description: "ID cursor: return items with ID greater than this. Mutually exclusive with offset and orderBy. A page shorter than limit is the last page.",
				},
			},
			Resolve: createNodesResolverWithLimits(gs, label, config),
		}
	}

	// Add edge queries with filtering and limits
	queryFields["edge"] = &graphql.Field{
		Type: edgeType,
		Args: graphql.FieldConfigArgument{
			"id": &graphql.ArgumentConfig{
				Type: graphql.NewNonNull(graphql.ID),
			},
		},
		Resolve: createEdgeResolver(gs),
	}

	queryFields["edges"] = &graphql.Field{
		Type: graphql.NewList(edgeType),
		Args: graphql.FieldConfigArgument{
			"where": &graphql.ArgumentConfig{
				Type: whereInputType,
			},
			"orderBy": &graphql.ArgumentConfig{
				Type: orderByInputType,
			},
			"limit": &graphql.ArgumentConfig{
				Type: graphql.Int,
			},
			"offset": &graphql.ArgumentConfig{
				Type: graphql.Int,
			},
			"after": &graphql.ArgumentConfig{
				Type:        graphql.ID,
				Description: "ID cursor: return edges with ID greater than this. Mutually exclusive with offset and orderBy. A page shorter than limit is the last page.",
			},
		},
		Resolve: createEdgesResolverWithLimits(gs, config),
	}

	queryType := graphql.NewObject(graphql.ObjectConfig{
		Name:   "Query",
		Fields: queryFields,
	})

	// Mount the same mutation set the edges_schema.go uses. Without
	// this, cmd/server's GraphQL endpoint exposes only queries, which
	// makes the createNode/createEdge resolvers — and the B-lite
	// :Claim uniqueness check that piggy-backs on createNode —
	// unreachable from the live server. (H4.2.)
	mutationType := buildMutationType(gs, edgeType, deps)

	schema, err := graphql.NewSchema(graphql.SchemaConfig{
		Query:    queryType,
		Mutation: mutationType,
	})

	if err != nil {
		return graphql.Schema{}, fmt.Errorf("failed to create schema: %w", err)
	}

	return schema, nil
}

// createNodesResolverWithLimits creates a resolver with filtering and limit enforcement
func createNodesResolverWithLimits(gs *storage.GraphStorage, label string, config *LimitConfig) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		// Audit A6c-graphql-resolvers: tenant-scoped label query.
		tenantID := tenant.MustFromContext(p.Context)
		paging, err := parseListPaging(p.Args)
		if err != nil {
			return nil, err
		}
		filterExpr := parseWhere(p.Args)
		effectiveLimit := applyLimit(requestedLimit(p.Args), config)

		// Index-level path (the GraphQL half of #366): seek to the cursor in
		// the sorted ID set and clone only the page. Without orderBy, offset
		// or where this yields the same rows as the materialise path below,
		// because both walk in ascending ID order.
		//
		// ADR 0003: the damage window is the page scan, as on the REST list
		// endpoints, so an intact page no longer fails because of a damaged
		// record elsewhere in the tenant. The page that meets damage still
		// refuses: a GraphQL field cannot carry a partial list beside an
		// error, and this schema has no equivalent of the REST
		// X-Enumeration-Incomplete header yet. That signal is a follow-up.
		// The materialise path below keeps the whole-set window: one damaged
		// record anywhere in the label fails a where/offset/orderBy request.
		if paging.indexLevel(filterExpr != nil) {
			nodes, _, err := gs.NodesByLabelPageForTenant(tenantID, label, paging.afterID, effectiveLimit)
			if err != nil {
				return nil, fmt.Errorf("list %s nodes: %w", label, err)
			}
			return nodes, nil
		}

		nodes, err := gs.GetNodesByLabelForTenant(tenantID, label)
		if err != nil {
			return nil, fmt.Errorf("list %s nodes: %w", label, err)
		}

		// Apply filtering
		var filteredNodes []*storage.Node
		for _, node := range nodes {
			if evaluateFilter(node, filterExpr) {
				filteredNodes = append(filteredNodes, node)
			}
		}

		// Apply sorting if specified
		orderBy := parseOrderBy(p.Args)
		filteredNodes = sortNodes(filteredNodes, orderBy)

		// Apply the cursor. parseListPaging refused orderBy with after, so
		// the slice is still in ascending ID order here.
		if paging.hasAfter {
			filteredNodes = seekPastID(filteredNodes, func(n *storage.Node) uint64 { return n.ID }, paging.afterID)
		}

		// Apply offset
		offset, offsetOk := p.Args["offset"].(int)
		if offsetOk && offset > 0 {
			if offset >= len(filteredNodes) {
				return []*storage.Node{}, nil
			}
			filteredNodes = filteredNodes[offset:]
		}

		// Apply limit with enforcement
		if effectiveLimit == 0 {
			return []*storage.Node{}, nil
		}

		if effectiveLimit > 0 && effectiveLimit < len(filteredNodes) {
			filteredNodes = filteredNodes[:effectiveLimit]
		}

		return filteredNodes, nil
	}
}

// createEdgesResolverWithLimits creates an edge resolver with filtering and limit enforcement
func createEdgesResolverWithLimits(gs *storage.GraphStorage, config *LimitConfig) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		// Audit A6c-graphql-resolvers: tenant-scoped enumeration.
		tenantID := tenant.MustFromContext(p.Context)
		paging, err := parseListPaging(p.Args)
		if err != nil {
			return nil, err
		}
		filterExpr := parseWhere(p.Args)
		effectiveLimit := applyLimit(requestedLimit(p.Args), config)

		// Index-level path; see createNodesResolverWithLimits.
		if paging.indexLevel(filterExpr != nil) {
			edges, _, err := gs.EdgesPageForTenant(tenantID, paging.afterID, effectiveLimit)
			if err != nil {
				return nil, fmt.Errorf("list edges: %w", err)
			}
			return edges, nil
		}

		edges, err := gs.GetAllEdgesForTenant(tenantID)
		if err != nil {
			return nil, fmt.Errorf("list edges: %w", err)
		}

		// Apply filtering
		var filteredEdges []*storage.Edge
		for _, edge := range edges {
			if evaluateEdgeFilter(edge, filterExpr) {
				filteredEdges = append(filteredEdges, edge)
			}
		}

		// Apply sorting if specified
		orderBy := parseOrderBy(p.Args)
		filteredEdges = sortEdges(filteredEdges, orderBy)

		// Apply the cursor; see the node resolver.
		if paging.hasAfter {
			filteredEdges = seekPastID(filteredEdges, func(e *storage.Edge) uint64 { return e.ID }, paging.afterID)
		}

		// Apply offset
		offset, offsetOk := p.Args["offset"].(int)
		if offsetOk && offset > 0 {
			if offset >= len(filteredEdges) {
				return []*storage.Edge{}, nil
			}
			filteredEdges = filteredEdges[offset:]
		}

		// Apply limit with enforcement
		if effectiveLimit == 0 {
			return []*storage.Edge{}, nil
		}

		if effectiveLimit > 0 && effectiveLimit < len(filteredEdges) {
			filteredEdges = filteredEdges[:effectiveLimit]
		}

		return filteredEdges, nil
	}
}
