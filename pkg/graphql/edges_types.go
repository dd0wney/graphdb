package graphql

import (
	"encoding/json"
	"fmt"

	"github.com/graphql-go/graphql"

	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// createEdgeType creates a GraphQL type for edges. deps is the masking hookup;
// nil disables masking on the "properties" resolver.
func createEdgeType(deps *MaskingDeps) *graphql.Object {
	return graphql.NewObject(graphql.ObjectConfig{
		Name: "Edge",
		Fields: graphql.Fields{
			"id": &graphql.Field{
				Type: graphql.NewNonNull(graphql.ID),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if edge, ok := p.Source.(*storage.Edge); ok {
						return fmt.Sprintf("%d", edge.ID), nil
					}
					return nil, nil
				},
			},
			"fromNodeId": &graphql.Field{
				Type: graphql.NewNonNull(graphql.ID),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if edge, ok := p.Source.(*storage.Edge); ok {
						return fmt.Sprintf("%d", edge.FromNodeID), nil
					}
					return nil, nil
				},
			},
			"toNodeId": &graphql.Field{
				Type: graphql.NewNonNull(graphql.ID),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if edge, ok := p.Source.(*storage.Edge); ok {
						return fmt.Sprintf("%d", edge.ToNodeID), nil
					}
					return nil, nil
				},
			},
			"type": &graphql.Field{
				Type: graphql.NewNonNull(graphql.String),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if edge, ok := p.Source.(*storage.Edge); ok {
						return edge.Type, nil
					}
					return nil, nil
				},
			},
			"weight": &graphql.Field{
				Type: graphql.Float,
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if edge, ok := p.Source.(*storage.Edge); ok {
						return edge.Weight, nil
					}
					return nil, nil
				},
			},
			"properties": &graphql.Field{
				Type: graphql.String,
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if edge, ok := p.Source.(*storage.Edge); ok {
						maskedProps, err := applyMaskingPolicyForGraphQL(p.Context, deps, edge.Properties)
						if err != nil {
							return nil, err
						}
						b, err := json.Marshal(storage.PropertiesToJSON(maskedProps))
						if err != nil {
							return nil, fmt.Errorf("marshal edge properties: %w", err)
						}
						return string(b), nil
					}
					return nil, nil
				},
			},
		},
	})
}

// createNodeTypeWithEdges creates a node type with edge traversal fields.
//
// deps is the F3 masking hookup; nil disables masking on this node
// type's "properties" resolver. Non-production schemas (CLI, tests)
// pass nil; the production-tenant schema-build through
// generateSchemaWithLimitsForLabels doesn't reach this helper (it uses
// createNodeType — the no-edges variant).
func createNodeTypeWithEdges(label string, edgeType *graphql.Object, gs *storage.GraphStorage, deps *MaskingDeps) *graphql.Object {
	return graphql.NewObject(graphql.ObjectConfig{
		Name: label,
		Fields: graphql.Fields{
			"id": &graphql.Field{
				Type: graphql.NewNonNull(graphql.ID),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if node, ok := p.Source.(*storage.Node); ok {
						return fmt.Sprintf("%d", node.ID), nil
					}
					return nil, nil
				},
			},
			"labels": &graphql.Field{
				Type: graphql.NewList(graphql.String),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if node, ok := p.Source.(*storage.Node); ok {
						return node.Labels, nil
					}
					return nil, nil
				},
			},
			"properties": &graphql.Field{
				Type: graphql.String,
				Resolve: func(p graphql.ResolveParams) (any, error) {
					if node, ok := p.Source.(*storage.Node); ok {
						// F3 masking hook (design doc §3 Decision 3).
						maskedProps, err := applyMaskingPolicyForGraphQL(p.Context, deps, node.Properties)
						if err != nil {
							return nil, err
						}
						b, err := json.Marshal(storage.PropertiesToJSON(maskedProps))
						if err != nil {
							return nil, fmt.Errorf("marshal node properties: %w", err)
						}
						return string(b), nil
					}
					return nil, nil
				},
			},
			"outgoingEdges": &graphql.Field{
				Type: graphql.NewList(edgeType),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					// Audit A6c-graphql-resolvers: tenant-scoped.
					if node, ok := p.Source.(*storage.Node); ok {
						return gs.GetOutgoingEdgesForTenant(node.ID, tenant.MustFromContext(p.Context))
					}
					return nil, nil
				},
			},
			"incomingEdges": &graphql.Field{
				Type: graphql.NewList(edgeType),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					// Audit A6c-graphql-resolvers: tenant-scoped.
					if node, ok := p.Source.(*storage.Node); ok {
						return gs.GetIncomingEdgesForTenant(node.ID, tenant.MustFromContext(p.Context))
					}
					return nil, nil
				},
			},
		},
	})
}
