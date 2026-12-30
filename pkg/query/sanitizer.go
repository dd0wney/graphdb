package query

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// MaxQueryLength is the maximum allowed query length (10KB)
	MaxQueryLength = 10000
)

var (
	// Dangerous patterns that could indicate injection attacks.
	//
	// SQL-injection patterns (drop/delete from/union select) were removed
	// in the L-5 hardening (security audit 2026-06-10): this engine speaks
	// a graph query language, not SQL, so they are not injection vectors —
	// a crafted `DROP TABLE` is just invalid syntax the parser rejects.
	// Meanwhile the pre-parse substring match rejected *legitimate* queries
	// containing those words in a string literal (e.g. a note `'drop it'`),
	// an availability bug. The XSS patterns are kept as defense-in-depth in
	// case a query string is ever reflected. They do not apply to the content
	// of a string literal: that is data, and the same text always passed as a
	// parameter.
	dangerousPatterns = []string{
		"<script",     // XSS: Script tags
		"</script>",   // XSS: Script closing tags
		"javascript:", // XSS: JavaScript protocol
		"eval(",       // Code injection
		"eval (",      // Code injection with space
		"onclick",     // XSS: Event handler
		"onerror",     // XSS: Error handler
		"onload",      // XSS: Load handler
		"onmouseover", // XSS: Mouse event handler
		"data:",       // XSS: Data URL
		"vbscript:",   // XSS: VBScript protocol
		"file:",       // File access attempt
		"<iframe",     // XSS: Iframe injection
		"<object",     // XSS: Object tag
		"<embed",      // XSS: Embed tag
	}
)

// SanitizeQuery validates and sanitizes a query string for security
// It checks for:
// - Maximum length (DoS prevention)
// - Null bytes, also in a string literal
// - Dangerous patterns (XSS, code injection) outside string literals
// - Empty/whitespace-only queries
//
// It returns the query without the white space at its two ends, and changes
// nothing else. White space inside a query has a meaning: it is part of a
// string literal, a newline ends a // comment, and parse errors count lines.
func SanitizeQuery(query string) (string, error) {
	// Check if query is empty after trimming
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return "", errors.New("query cannot be empty")
	}

	// Check the length first to prevent DoS
	if len(query) > MaxQueryLength {
		return "", fmt.Errorf("query too long: maximum %d characters allowed, got %d", MaxQueryLength, len(query))
	}

	if strings.Contains(trimmed, "\x00") {
		return "", errors.New("query contains forbidden pattern: null byte")
	}

	// Check for dangerous patterns (case-insensitive)
	code := strings.ToLower(emptyLiterals(trimmed))
	for _, pattern := range dangerousPatterns {
		if strings.Contains(code, pattern) {
			return "", fmt.Errorf("query contains forbidden pattern: %s", pattern)
		}
	}

	return trimmed, nil
}

// emptyLiterals returns the query with each string literal replaced by an empty one.
//
// It asks the lexer where a literal ends, and does not look for quotes itself: a
// second opinion about an escape or a quote in a comment would let a query hide
// text from the check. After a lexer fault the rest of the text stays as it is.
func emptyLiterals(query string) string {
	lexer := NewLexer(query)
	// The parser reports the fault with its position; this only needs the
	// tokens before it.
	_, _ = lexer.Tokenize()

	var code strings.Builder
	copied := 0
	for _, token := range lexer.tokens {
		if token.Type == TokenString {
			code.WriteString(query[copied:token.Pos])
			code.WriteString("''")
			copied = token.end
		}
	}
	code.WriteString(query[copied:])
	return code.String()
}
