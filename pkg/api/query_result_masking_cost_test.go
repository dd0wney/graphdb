package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dd0wney/graphdb/pkg/masking"
	"github.com/dd0wney/graphdb/pkg/query"
	"github.com/dd0wney/graphdb/pkg/tenant"
)

// A column can name a thousand properties and read none of them, because CASE
// evaluates one branch. The check of those names must run one time for the
// column and not one time for each row: a viewer chooses both numbers.
func TestMaskResultRows_CostDoesNotGrowWithTheProperties(t *testing.T) {
	server, _ := newMaskedQueryServer(t)
	if _, err := server.registry.SetPolicy("tenant-a", &masking.Policy{AutoDetect: true}); err != nil {
		t.Fatalf("SetPolicy: %v", err)
	}
	ctx := tenant.WithTenant(t.Context(), "tenant-a")

	measure := func(properties int) time.Duration {
		names := make([]string, properties)
		for i := range names {
			names[i] = fmt.Sprintf("p.z%d", i)
		}
		text := "MATCH (p:Person) RETURN CASE WHEN true THEN 1 ELSE " + strings.Join(names, "+") + " END AS x"
		tokens, err := query.NewLexer(text).Tokenize()
		if err != nil {
			t.Fatalf("tokenize: %v", err)
		}
		q, err := query.NewParser(tokens).Parse()
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		best := time.Hour
		for range 3 {
			rows := make([]map[string]any, 5000)
			for i := range rows {
				rows[i] = map[string]any{"x": int64(1)}
			}
			start := time.Now()
			rows = server.maskResultRows(ctx, q, []string{"x"}, rows)
			best = min(best, time.Since(start))
			if rows[0]["x"] != int64(1) {
				t.Fatalf("no property is masked, but x = %v", rows[0]["x"])
			}
		}
		return best
	}

	// Per row the factor was about 1000. One pass over the names is still
	// allowed, so the limit is far from both.
	few, many := measure(2), measure(1000)
	if limit := 50*few + 20*time.Millisecond; many > limit {
		t.Errorf("5000 rows took %v with 2 properties and %v with 1000, want at most %v", few, many, limit)
	}
}
