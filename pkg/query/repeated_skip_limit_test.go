package query

import (
	"strings"
	"testing"
)

// A second SKIP or LIMIT after RETURN parsed, and the last value silently
// replaced the first. openCypher allows one of each, SKIP first, so the parser
// refuses a repeat, as it refuses a repeated RETURN, and a SKIP after LIMIT.
func TestRepeatedSkipLimitRefused(t *testing.T) {
	cases := []struct {
		q    string
		want string // a part of the error; empty means the query must parse
	}{
		{`MATCH (p:Person) RETURN p SKIP 1 SKIP 2`, "repeated SKIP"},
		{`MATCH (p:Person) RETURN p LIMIT 1 LIMIT 2`, "repeated LIMIT"},
		// SKIP 0 and LIMIT 0 are values, not absence, so a repeat is still a repeat.
		{`MATCH (p:Person) RETURN p SKIP 0 SKIP 2`, "repeated SKIP"},
		{`MATCH (p:Person) RETURN p LIMIT 0 LIMIT 2`, "repeated LIMIT"},
		{`MATCH (p:Person) RETURN p SKIP 1 LIMIT 2 SKIP 3`, "repeated SKIP"},
		{`MATCH (p:Person) RETURN p SKIP 1 LIMIT 2 LIMIT 3`, "repeated LIMIT"},
		// graphdb applies SKIP before LIMIT whatever the text order, so LIMIT 2
		// SKIP 1 gave the rows of SKIP 1 LIMIT 2. openCypher allows SKIP only
		// before LIMIT.
		{`MATCH (p:Person) RETURN p LIMIT 2 SKIP 1`, "SKIP after LIMIT"},
		// Controls: one of each still parses.
		{`MATCH (p:Person) RETURN p SKIP 1`, ""},
		{`MATCH (p:Person) RETURN p LIMIT 2`, ""},
		{`MATCH (p:Person) RETURN p SKIP 1 LIMIT 2`, ""},
		{`MATCH (p:Person) RETURN p ORDER BY p.id SKIP 0 LIMIT 0`, ""},
		// Each part of a UNION has its own SKIP and LIMIT.
		{`MATCH (p:Person) RETURN p.id AS id LIMIT 1 UNION MATCH (p:Person) RETURN p.id AS id LIMIT 2`, ""},
	}
	for _, c := range cases {
		err := parseQueryText(c.q)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error: %v", c.q, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: parsed, want an error with %q", c.q, c.want)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q, want it to contain %q", c.q, err, c.want)
		}
	}
}
