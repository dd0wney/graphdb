package query

import "testing"

// RETURN ... LIMIT 0 keeps no row in openCypher. Query.Limit was an int whose
// zero value also meant "no LIMIT", so the plan read LIMIT 0 as absent and kept
// every row. WITH ... LIMIT 0 was fixed the same way in #773.
func TestReturnLimitZero(t *testing.T) {
	cases := []struct {
		name string
		q    string
		want int
	}{
		{"limit 0", `MATCH (p:Person) RETURN p.id AS id LIMIT 0`, 0},
		{"order by then limit 0", `MATCH (p:Person) RETURN p.id AS id ORDER BY id LIMIT 0`, 0},
		{"skip then limit 0", `MATCH (p:Person) RETURN p.id AS id SKIP 2 LIMIT 0`, 0},
		{"aggregate then limit 0", `MATCH (p:Person) RETURN count(p) AS c LIMIT 0`, 0},
		// A keyless aggregate gives one row, and SKIP and LIMIT apply to that row.
		{"aggregate then skip 1", `MATCH (p:Person) RETURN count(p) AS c SKIP 1`, 0},
		{"aggregate then limit 1", `MATCH (p:Person) RETURN count(p) AS c LIMIT 1`, 1},
		// Controls: an absent LIMIT keeps every row, and a positive one still cuts.
		{"no limit", `MATCH (p:Person) RETURN p.id AS id`, 6},
		{"limit 2", `MATCH (p:Person) RETURN p.id AS id LIMIT 2`, 2},
		{"skip 2 no limit", `MATCH (p:Person) RETURN p.id AS id SKIP 2`, 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ex := withLimitStore(t)
			res, err := runUnwind(t, ex, c.q, nil)
			if err != nil {
				t.Fatalf("%s: %v", c.q, err)
			}
			if len(res.Rows) != c.want {
				t.Errorf("%s: rows = %d, want %d", c.q, len(res.Rows), c.want)
			}
			if res.Count != len(res.Rows) {
				t.Errorf("%s: Count = %d, but %d rows", c.q, res.Count, len(res.Rows))
			}
		})
	}
}
