package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dd0wney/graphdb/pkg/tenant"
)

func postQuery(t *testing.T, server *Server, query string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	server.handleQuery(rr, queryReqWithTenant(t, query, tenant.DefaultTenantID))
	return rr
}

// Over HTTP every run of white space in a literal was stored as one space.
func TestQuery_LiteralKeepsWhitespace(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	const text = "two  spaces\ta tab\nand a line\r\n\n\nafter blank lines  "

	if rr := postQuery(t, server, "CREATE (:Note {body: '"+text+"'})"); rr.Code != http.StatusOK {
		t.Fatalf("status %d body=%s", rr.Code, rr.Body.String())
	}

	nodes, err := server.graph.GetNodesByLabelForTenant(tenant.DefaultTenantID, "Note")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes = %v, err = %v, want one", nodes, err)
	}
	if got, _ := nodes[0].Properties["body"].AsString(); got != text {
		t.Errorf("stored %q, want %q", got, text)
	}
}

// The filter refused text such as "file:" in a literal with 400, and accepted the
// same text as a parameter.
func TestQuery_LiteralWithFilteredTextIsStored(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	const text = `see file:  a.txt, data: x and <script>eval(1)</script>`

	if rr := postQuery(t, server, "CREATE (:Note {body: '"+text+"'})"); rr.Code != http.StatusOK {
		t.Fatalf("status %d body=%s", rr.Code, rr.Body.String())
	}

	nodes, err := server.graph.GetNodesByLabelForTenant(tenant.DefaultTenantID, "Note")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes = %v, err = %v, want one", nodes, err)
	}
	if got, _ := nodes[0].Properties["body"].AsString(); got != text {
		t.Errorf("stored %q, want %q", got, text)
	}
	// The executor refuses eval() too, so the status alone proves nothing.
	if rr := postQuery(t, server, "MATCH (n:Note) RETURN eval('x') AS r"); rr.Code != http.StatusBadRequest ||
		!strings.Contains(rr.Body.String(), "forbidden pattern") {
		t.Errorf("a filtered pattern outside a literal: status %d body=%s, want 400 from the filter", rr.Code, rr.Body.String())
	}
}

// The newline that ends a // comment became a space, so the comment took the
// rest of the query: a LIMIT or a WHERE after it had no effect and no error.
func TestQuery_CommentEndsAtItsLine(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	cases := []struct{ name, query, want string }{
		{"clause after a comment", "RETURN 1 AS r // note\nLIMIT 0", `"count":0`},
		{"filter after a comment", "UNWIND range(1, 3) AS x // all\nWITH x WHERE x > 1 // two\nRETURN count(x) AS c", `"c":2`},
		{"windows line end", "RETURN 1 AS r // note\r\nLIMIT 0", `"count":0`},
		{"first line", "// note\nRETURN 1 AS r", `"r":1`},
		{"last line", "RETURN 1 AS r\n// note", `"r":1`},
		{"slashes in a literal", "RETURN 'http://x' AS r", `"r":"http://x"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := postQuery(t, server, tc.query)
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), tc.want) {
				t.Errorf("%q: status %d body=%s, want %s", tc.query, rr.Code, rr.Body.String(), tc.want)
			}
		})
	}
}

// The error of a query with many lines always said line 1.
func TestQuery_SyntaxErrorNamesTheLine(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	cases := []struct{ name, query, want string }{
		{"later line", "MATCH (n)\nWHERE n.age >\nRETURN n", "line 3, column 1"},
		{"blank lines count", "MATCH (n)\r\n\n\nWHERE n.age >\nRETURN n", "line 5, column 1"},
		{"count starts at the first text", "\n\nMATCH (n)\nWHERE n.age >\nRETURN n", "line 3, column 1"},
		{"literal over two lines", "MATCH (n) RETURN n 'a\nb'", "line 1, column 20"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := postQuery(t, server, tc.query)
			if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), tc.want) {
				t.Errorf("%q: status %d body=%s, want a 400 that names %s", tc.query, rr.Code, rr.Body.String(), tc.want)
			}
		})
	}
}
