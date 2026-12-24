package query

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/storage"
)

// readString turned each byte of a literal into a rune, so every character
// outside ASCII was stored as two to four wrong ones ('é' became 'Ã©'), and it
// copied the whole value for each byte, so a literal cost quadratic time.

func TestLexerString_KeepsUTF8(t *testing.T) {
	cases := []struct{ name, query, want string }{
		{"empty", `''`, ""},
		{"ascii", `'plain'`, "plain"},
		{"two bytes", `'café'`, "café"},
		{"three bytes", `"日本語"`, "日本語"},
		{"four bytes", `'a😀b'`, "a😀b"},
		{"combining mark", "'e\u0301'", "e\u0301"},
		{"replacement character", "'\uFFFD'", "\uFFFD"},
		{"after an escape", `'\né'`, "\né"},
		{"before an escape", `'é\n'`, "é\n"},
		{"between escapes", `'\té\t日\\'`, "\té\t日\\"},
		{"escaped quote", `'l\'été'`, "l'été"},
		{"other quote", `"l'été"`, "l'été"},
		{"unknown escape keeps the character", `'\é\q'`, "éq"},
		{"only escapes", `'\n\r\t\\\''`, "\n\r\t\\'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toks, err := NewLexer(tc.query).Tokenize()
			if err != nil {
				t.Fatal(err)
			}
			if len(toks) != 2 || toks[0].Type != TokenString || toks[0].Value != tc.want {
				t.Errorf("tokens = %+v, want one string %q", toks, tc.want)
			}
		})
	}
}

// Text that is not UTF-8 has no correct reading, and a value stored from it
// changes when a snapshot or a JSON response encodes it.
func TestLexerString_RefusesInvalidUTF8(t *testing.T) {
	for _, body := range []string{"caf\xe9", "\xff", "a\\\xe9", "é"[:1], "\xed\xa0\x80"} {
		_, err := NewLexer("RETURN '" + body + "' AS r").Tokenize()

		var syntaxErr *SyntaxError
		if !errors.As(err, &syntaxErr) || !strings.Contains(err.Error(), "not valid UTF-8") || syntaxErr.Column != 8 {
			t.Errorf("%q: err = %v, want a syntax error at column 8 for text that is not UTF-8", body, err)
		}
	}
}

// The number of allocations must not grow with the literal. It is a stable
// stand-in for time: one copy for each byte was the quadratic cost.
func TestLexerString_CostDoesNotGrowWithLength(t *testing.T) {
	const n = 20_000
	for name, body := range map[string]string{
		"plain":   strings.Repeat("a", n),
		"utf-8":   strings.Repeat("é", n/2),
		"escapes": strings.Repeat(`\n`, n/2),
	} {
		t.Run(name, func(t *testing.T) {
			q := "RETURN '" + body + "'"
			allocs := testing.AllocsPerRun(3, func() {
				if _, err := NewLexer(q).Tokenize(); err != nil {
					t.Fatal(err)
				}
			})
			if allocs > 50 {
				t.Errorf("%d bytes took %.0f allocations, want 50 at most", len(body), allocs)
			}
		})
	}
}

// A literal, a parameter and a value that the API stored must be the same text.
func TestStringLiteral_AgreesWithParametersAndStoredText(t *testing.T) {
	for _, text := range []string{"café", "日本語", "😀", "naïve – “quoted”"} {
		t.Run(text, func(t *testing.T) {
			gs, ex := newGroupingGraph(t)
			fromAPI := person(t, gs, map[string]storage.Value{"name": storage.StringValue(text)})
			param := map[string]any{"name": text}

			mustRun(t, ex, fmt.Sprintf("CREATE (:Person {name: '%s'})", text))
			mustRun(t, ex, fmt.Sprintf("MERGE (:Person {name: '%s'})", text)) // must match, not create
			mustRun(t, ex, fmt.Sprintf("MATCH (p:Person) WHERE p.name = '%s' SET p.copy = '%s'", text, text))

			rs, err := ex.ExecuteWithParams(parseCallInput(t,
				"MATCH (p:Person) WHERE p.name = $name AND p.copy = $name RETURN count(p) AS c"), param)
			if err != nil {
				t.Fatal(err)
			}
			if got := rowStrings(rs.Rows); !reflect.DeepEqual(got, []string{"map[c:2]"}) {
				t.Errorf("matched by parameter: %v, want the API node and the literal node", got)
			}
			if all := runRows(t, ex, "MATCH (p:Person) RETURN count(p) AS c"); countOf(all[0]["c"]) != 2 {
				t.Errorf("nodes = %v, want 2: MERGE made a duplicate", all)
			}
			node, err := gs.GetNode(fromAPI.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := node.Properties["copy"].AsString(); got != text {
				t.Errorf("SET stored %q, want %q", got, text)
			}
		})
	}
}

// parseGroupKey rebuilt a key byte by byte with the same fault.
func TestParseGroupKey_KeepsUTF8(t *testing.T) {
	ac := &AggregationComputer{}
	cases := []struct {
		key  string
		want []any
	}{
		{"", []any{}},
		{"café", []any{"café"}},
		{"日本\x00é", []any{"日本", "é"}},
		{"\x00b", []any{"", "b"}},
		{"a\x00", []any{"a"}},
	}
	for _, tc := range cases {
		if got := ac.parseGroupKey(tc.key); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseGroupKey(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}
