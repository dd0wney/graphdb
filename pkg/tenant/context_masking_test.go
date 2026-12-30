package tenant

import (
	"context"
	"errors"
	"testing"

	"github.com/dd0wney/graphdb/pkg/masking"
)

type brokenPolicies struct{ err error }

func (b brokenPolicies) Policy(string) (*masking.Policy, error) { return nil, b.err }

func TestMaskingPolicy(t *testing.T) {
	r := openRegistry(t, nil)
	mustSetPolicy(t, r, "acme", ssnPolicy())
	ctx := WithTenant(context.Background(), "acme")
	pinned := WithState(ctx, r.State())
	mustSetPolicy(t, r, "acme", &masking.Policy{AutoDetect: true})

	if p, err := MaskingPolicy(pinned, r); err != nil || p == nil || p.AutoDetect {
		t.Errorf("with a state = %+v, %v; want the policy of that state", p, err)
	}
	if p, err := MaskingPolicy(ctx, r); err != nil || p == nil || !p.AutoDetect {
		t.Errorf("without a state = %+v, %v; want the current policy", p, err)
	}
	for name, c := range map[string]context.Context{
		"no tenant": context.Background(),
		"no policy": WithTenant(context.Background(), "other"),
	} {
		if p, err := MaskingPolicy(c, r); err != nil || p != nil {
			t.Errorf("%s = %+v, %v; want nil, nil", name, p, err)
		}
	}
	cause := errors.New("cannot read")
	if _, err := MaskingPolicy(WithState(ctx, brokenPolicies{cause}), r); !errors.Is(err, cause) {
		t.Errorf("a failed lookup = %v, want the cause", err)
	}
}
