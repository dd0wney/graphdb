package graphql

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/storage"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

type brokenPolicies struct{}

func (brokenPolicies) Policy(string) (*masking.Policy, error) {
	return nil, errors.New("the policy cannot be read")
}

// A lookup that fails must fail the field, not show it without a mask.
func TestMaskingHook_FailedLookupFailsTheQuery(t *testing.T) {
	gs, err := storage.NewGraphStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := gs.Close(); err != nil {
			t.Error(err)
		}
	}()
	const secret = "123-45-6789"
	if _, err := gs.CreateNodeWithTenant("default", []string{"Person"},
		map[string]storage.Value{"ssn": storage.StringValue(secret)}); err != nil {
		t.Fatal(err)
	}
	deps := &MaskingDeps{Masker: masking.NewMasker(masking.DefaultMaskingConfig())}
	schema, err := GenerateSchemaWithLimitsForTenant(gs, &LimitConfig{DefaultLimit: 10, MaxLimit: 10}, "default", deps)
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithState(tenant.WithTenant(context.Background(), "default"), brokenPolicies{})

	result := ExecuteQuery(ctx, `{ persons { properties } }`, schema)
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if !result.HasErrors() || strings.Contains(string(body), secret) {
		t.Errorf("result = %s, want an error and no value", body)
	}
}
