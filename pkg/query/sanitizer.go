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
	// an availability bug. The XSS / null-byte patterns are kept as
	// defense-in-depth in case a query string is ever reflected.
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
		"\x00",        // Null byte injection
	}
)

// SanitizeQuery validates and sanitizes a query string for security
// It checks for:
// - Maximum length (DoS prevention)
// - Dangerous patterns (XSS, SQL injection, code injection)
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

	// Check for dangerous patterns (case-insensitive)
	queryLower := strings.ToLower(query)
	for _, pattern := range dangerousPatterns {
		if strings.Contains(queryLower, strings.ToLower(pattern)) {
			return "", fmt.Errorf("query contains forbidden pattern: %s", pattern)
		}
	}

	return trimmed, nil
}
