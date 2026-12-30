package query

import (
	"strings"
	"testing"
)

// TestSanitizeQuery tests query string sanitization for security
func TestSanitizeQuery(t *testing.T) {
	tests := []struct {
		name        string
		query       string
		expectError bool
		errorType   string
	}{
		{
			name:        "Valid simple query",
			query:       "MATCH (n:Person) RETURN n",
			expectError: false,
		},
		{
			name:        "Valid query with WHERE clause",
			query:       "MATCH (n:Person) WHERE n.age > 30 RETURN n",
			expectError: false,
		},
		{
			name:        "Valid query with properties",
			query:       "MATCH (n:Person {name: 'Alice'}) RETURN n.age",
			expectError: false,
		},
		{
			name:        "<script> tag in a literal",
			query:       "MATCH (n:Person) WHERE n.name = '<script>alert(1)</script>' RETURN n",
			expectError: false,
		},
		{
			name:        "javascript: in a literal",
			query:       "MATCH (n) SET n.url = 'javascript:alert(1)' RETURN n",
			expectError: false,
		},
		{
			name:        "Query with eval() - code injection attempt",
			query:       "MATCH (n) WHERE eval('malicious code') RETURN n",
			expectError: true,
			errorType:   "forbidden pattern",
		},
		// L-5 (security audit 2026-06-10): the sanitizer no longer pre-parse-
		// rejects SQL keywords (drop / delete from / union select) — this
		// engine doesn't speak SQL, so those are invalid syntax the parser
		// rejects, not injection vectors. The two cases below pin that
		// LEGITIMATE graph queries whose string literals merely contain those
		// words now pass sanitization (the availability bug L-5 fixed).
		{
			name:        "Legit query with 'drop' in a string literal - passes (L-5)",
			query:       "MATCH (n) WHERE n.note = 'please drop this later' RETURN n",
			expectError: false,
		},
		{
			name:        "Legit query with 'delete from' in a string literal - passes (L-5)",
			query:       "MATCH (n) WHERE n.text = 'delete from the cache' RETURN n",
			expectError: false,
		},
		{
			name:        "Query too long - DoS prevention",
			query:       strings.Repeat("MATCH (n) RETURN n ", 1000),
			expectError: true,
			errorType:   "too long",
		},
		{
			name:        "Query at max length - should pass",
			query:       strings.Repeat("a", 10000),
			expectError: false,
		},
		{
			name:        "Empty query - invalid",
			query:       "",
			expectError: true,
			errorType:   "empty",
		},
		{
			name:        "Whitespace only query - invalid",
			query:       "   \n\t  ",
			expectError: true,
			errorType:   "empty",
		},
		{
			name:        "onclick in a literal that holds the other quote",
			query:       "MATCH (n) SET n.html = '<div onclick=\"alert(1)\">Click</div>' RETURN n",
			expectError: false,
		},
		{
			name:        "onerror in a literal",
			query:       "MATCH (n) SET n.img = '<img src=x onerror=alert(1)>' RETURN n",
			expectError: false,
		},
		{
			name:        "data: URL in a literal",
			query:       "MATCH (n) SET n.url = 'data:text/html,<script>alert(1)</script>' RETURN n",
			expectError: false,
		},
		{
			name:        "vbscript: in a literal",
			query:       "MATCH (n) SET n.url = 'vbscript:msgbox(1)' RETURN n",
			expectError: false,
		},
		{
			name:        "file: URL in a literal",
			query:       "MATCH (n) SET n.path = 'file:///etc/passwd' RETURN n",
			expectError: false,
		},
		{
			name:        "Valid query with legitimate script keyword in string",
			query:       "MATCH (n:Movie) WHERE n.title CONTAINS 'The Script' RETURN n",
			expectError: false, // Should allow 'script' in legitimate context
		},
		{
			name:        "iframe in a literal",
			query:       "MATCH (n) SET n.content = '<iframe src=\"evil.com\"></iframe>' RETURN n",
			expectError: false,
		},
		{
			name:        "object tag in a literal",
			query:       "MATCH (n) SET n.html = '<object data=\"evil.swf\"></object>' RETURN n",
			expectError: false,
		},
		{
			// L-5: a SQL UNION SELECT is no longer pre-parse-rejected — it's
			// invalid graph syntax the parser rejects, not a sanitizer-stage
			// injection vector. It passes sanitization here.
			name:        "SQL UNION passes sanitizer (rejected later at parse) (L-5)",
			query:       "MATCH (n) WHERE n.id = 1 UNION SELECT * FROM users RETURN n",
			expectError: false,
		},
		{
			name:        "Query with comment injection",
			query:       "MATCH (n) WHERE n.id = 1 /* comment */ OR 1=1 -- RETURN n",
			expectError: false, // Comments might be legitimate
		},
		{
			name:        "Query with null bytes - null byte injection",
			query:       "MATCH (n) WHERE n.name = 'test\x00' RETURN n",
			expectError: true,
			errorType:   "forbidden pattern",
		},
		{
			name:        "Query with multiple dangerous patterns",
			query:       "<script>eval('DROP TABLE')</script>",
			expectError: true,
			errorType:   "forbidden pattern",
		},
		{
			name:        "Valid complex query",
			query:       "MATCH (a:Person)-[:KNOWS]->(b:Person) WHERE a.age > 25 AND b.city = 'NYC' RETURN a.name, b.name, COUNT(*) ORDER BY a.name LIMIT 100",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sanitized, err := SanitizeQuery(tt.query)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error for query '%s' but got nil", tt.query)
				} else if tt.errorType != "" && !strings.Contains(strings.ToLower(err.Error()), tt.errorType) {
					t.Errorf("Expected error containing '%s' but got: %v", tt.errorType, err)
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error for query '%s' but got: %v", tt.query, err)
				}
				if sanitized == "" && tt.query != "" {
					t.Error("Sanitized query should not be empty for valid input")
				}
			}
		})
	}
}

// TestSanitizeQuery_CaseInsensitive tests that dangerous patterns are caught regardless of case
func TestSanitizeQuery_CaseInsensitive(t *testing.T) {
	dangerousPatterns := []string{
		"<SCRIPT>alert(1)</SCRIPT>",
		"<ScRiPt>alert(1)</ScRiPt>",
		"JAVASCRIPT:alert(1)",
		"JavaScript:alert(1)",
		"eval('code')",
		"EVAL('code')",
		// SQL keywords (DROP/DELETE FROM/UNION SELECT) intentionally removed
		// from this list in the L-5 hardening — see the dangerousPatterns
		// comment in sanitizer.go. They're invalid graph syntax the parser
		// rejects, not sanitizer-stage injection vectors.
	}

	for _, pattern := range dangerousPatterns {
		t.Run(pattern, func(t *testing.T) {
			_, err := SanitizeQuery(pattern)
			if err == nil {
				t.Errorf("Expected error for dangerous pattern '%s' but got nil", pattern)
			}
		})
	}
}

// TestSanitizeQuery_Length tests length validation
func TestSanitizeQuery_Length(t *testing.T) {
	tests := []struct {
		name        string
		length      int
		expectError bool
	}{
		{"1 char", 1, false},
		{"100 chars", 100, false},
		{"1000 chars", 1000, false},
		{"10000 chars (at limit)", 10000, false},
		{"10001 chars (over limit)", 10001, true},
		{"50000 chars (way over)", 50000, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := strings.Repeat("a", tt.length)
			_, err := SanitizeQuery(query)

			if tt.expectError && err == nil {
				t.Errorf("Expected error for %d char query but got nil", tt.length)
			}
			if !tt.expectError && err != nil {
				t.Errorf("Expected no error for %d char query but got: %v", tt.length, err)
			}
		})
	}
}

// The sanitizer turned every run of white space into one space, in the whole
// text. That changed string literals, put the text after a // comment into the
// comment, and moved every parse error to line 1. The lexer skips white space by
// itself, so the text must come back as it is, but for its two ends.
func TestSanitizeQuery_KeepsWhitespace(t *testing.T) {
	tests := []struct{ name, query, want string }{
		{"spaces", "MATCH    (n)    RETURN    n", "MATCH    (n)    RETURN    n"},
		{"literal", "RETURN 'a  b\t\n c' AS r", "RETURN 'a  b\t\n c' AS r"},
		{"blank lines", "RETURN 'a\r\n\n\nb' AS r", "RETURN 'a\r\n\n\nb' AS r"},
		{"comment", "RETURN 1 AS r // note\nLIMIT 0", "RETURN 1 AS r // note\nLIMIT 0"},
		{"ends", " \n\t MATCH (n)\nRETURN n \n", "MATCH (n)\nRETURN n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SanitizeQuery(tt.query)
			if err != nil || got != tt.want {
				t.Errorf("SanitizeQuery(%q) = %q, %v, want %q", tt.query, got, err, tt.want)
			}
		})
	}
}

// TestSanitizeQuery_PreservesValidSQL tests that valid queries are preserved
func TestSanitizeQuery_PreservesValidSQL(t *testing.T) {
	validQueries := []string{
		"MATCH (n:Person) RETURN n",
		"MATCH (n:Person {name: 'Alice'}) RETURN n.age",
		"MATCH (a)-[:KNOWS]->(b) RETURN a, b",
		"MATCH (n) WHERE n.age > 30 AND n.city = 'NYC' RETURN n",
		"CREATE (n:Person {name: 'Bob', age: 25})",
		"MATCH (n:Person) DELETE n",
		"MATCH (n:Person) SET n.age = 31 RETURN n",
		"MATCH (n:Person) REMOVE n.temporary RETURN n",
	}

	for _, query := range validQueries {
		t.Run(query, func(t *testing.T) {
			sanitized, err := SanitizeQuery(query)
			if err != nil {
				t.Errorf("Valid query rejected: %v", err)
			}
			if sanitized != query {
				t.Errorf("got %q, want the query as it is", sanitized)
			}
		})
	}
}

// TestSanitizeQuery_Unicode tests handling of unicode characters
func TestSanitizeQuery_Unicode(t *testing.T) {
	tests := []struct {
		name        string
		query       string
		expectError bool
	}{
		{
			name:        "Valid unicode in string",
			query:       "MATCH (n:Person) WHERE n.name = '日本語' RETURN n",
			expectError: false,
		},
		{
			name:        "Unicode in property name",
			query:       "MATCH (n) RETURN n.名前",
			expectError: false,
		},
		{
			name:        "Emoji in query",
			query:       "MATCH (n:Person) WHERE n.status = '😀' RETURN n",
			expectError: false,
		},
		{
			name:        "Unicode with dangerous pattern",
			query:       "MATCH (n) WHERE n.name = '日本語' <script>日本語</script> RETURN n",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := SanitizeQuery(tt.query)
			if tt.expectError && err == nil {
				t.Error("Expected error but got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Expected no error but got: %v", err)
			}
		})
	}
}

// A pattern inside a string literal is data. The same text always passed as a
// parameter, so the refusal protected nothing and broke correct queries. The
// text around the literals is still checked, and the lexer decides where a
// literal ends, so a quote cannot hide the text after it.
func TestSanitizeQuery_IgnoresPatternsInLiterals(t *testing.T) {
	const refused = "forbidden pattern"
	tests := []struct{ name, query, wantErr string }{
		{"single quotes", `RETURN 'see file:  a.txt' AS r`, ""},
		{"double quotes", `RETURN "data: x" AS r`, ""},
		{"escaped quote before the pattern", `RETURN 'it\'s file: a' AS r`, ""},
		{"comment mark in a literal", `RETURN 'http://a' AS a, 'file: b' AS b`, ""},
		{"text outside ASCII", `RETURN 'İ é 日本 file: a' AS r`, ""},
		{"no-break space at the start", "\u00a0RETURN 'file: a' AS r", ""},
		{"later syntax fault", `RETURN 'file: a' | 1`, ""},

		{"before a literal", `RETURN eval('a') AS r`, refused},
		{"after a literal", `RETURN 'a' AS r <script`, refused},
		{"between two literals", `RETURN 'a' <script 'b'`, refused},
		{"after an escaped backslash", `RETURN 'a\\' <script 'b'`, refused},
		{"after a literal outside ASCII", `RETURN 'İİİ' <script`, refused},
		{"after a quote in a comment", "RETURN 1 // it's\n<script", refused},
		{"after a literal with no end", `RETURN 'a' AS r, 'b <script`, refused},
		{"null byte in a literal", "RETURN 'a\x00b' AS r", refused},
		{"null byte outside a literal", "RETURN 1 \x00 AS r", refused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SanitizeQuery(tt.query)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("SanitizeQuery(%q) = %q, %v, want an error with %q", tt.query, got, err, tt.wantErr)
				}
				return
			}
			if want := strings.TrimSpace(tt.query); err != nil || got != want {
				t.Fatalf("SanitizeQuery(%q) = %q, %v, want %q", tt.query, got, err, want)
			}
		})
	}
}
