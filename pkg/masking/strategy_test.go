package masking

import "testing"

func TestMaskingStrategy_Valid(t *testing.T) {
	for _, s := range []MaskingStrategy{
		StrategyFull, StrategyPartial, StrategyHash, StrategyRedact, StrategyTokenize, StrategyNone,
	} {
		if !s.Valid() {
			t.Errorf("%q is not valid", s)
		}
	}
	for _, s := range []MaskingStrategy{"", "Full", "partial ", "mask"} {
		if s.Valid() {
			t.Errorf("%q is valid", s)
		}
	}
}
