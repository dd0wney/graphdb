package masking

import (
	"testing"
	"time"
)

func TestPolicy_Clone(t *testing.T) {
	original := &Policy{
		TenantID:   "tenant-a",
		Properties: map[string]MaskingStrategy{"email": StrategyPartial},
		AutoDetect: true,
		UpdatedAt:  time.Now(),
	}
	cp := original.Clone()
	cp.Properties["email"] = StrategyFull
	cp.AutoDetect = false

	if original.Properties["email"] != StrategyPartial {
		t.Errorf("Clone shared the Properties map; original mutated")
	}
	if !original.AutoDetect {
		t.Errorf("Clone shared scalar AutoDetect somehow (impossible) or original is wrong")
	}
}

func TestPolicy_CloneNil(t *testing.T) {
	var p *Policy
	if p.Clone() != nil {
		t.Errorf("Clone on nil *Policy should return nil")
	}
}
