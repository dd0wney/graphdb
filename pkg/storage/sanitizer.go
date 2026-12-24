package storage

import (
	"html"
	"strings"
)

// SanitizeStringValue sanitizes a string value to prevent XSS attacks
// It performs the following:
// - HTML escaping to neutralize script tags, event handlers, etc.
// - Removal of null bytes
//
// It has no length limit: the API bounds the request body, and a cut here
// would lose data that the client was told is stored.
func SanitizeStringValue(s string) string {
	// Remove null bytes (potential for null byte injection)
	s = strings.ReplaceAll(s, "\x00", "")

	// HTML escape to prevent XSS
	// This converts: < > & " ' to their HTML entity equivalents
	return html.EscapeString(s)
}

// SanitizePropertyValue sanitizes a property value based on its type
// Returns the sanitized value and a boolean indicating if it was modified
func SanitizePropertyValue(value any) (any, bool) {
	if value == nil {
		return nil, false
	}

	modified := false

	switch v := value.(type) {
	case string:
		sanitized := SanitizeStringValue(v)
		return sanitized, sanitized != v

	case []any:
		// Sanitize each element in the array
		sanitizedSlice := make([]any, len(v))
		for i, elem := range v {
			sanitizedElem, elemModified := SanitizePropertyValue(elem)
			sanitizedSlice[i] = sanitizedElem
			if elemModified {
				modified = true
			}
		}
		return sanitizedSlice, modified

	case map[string]any:
		// Sanitize each value in the map
		sanitizedMap := make(map[string]any, len(v))
		for key, val := range v {
			sanitizedVal, valModified := SanitizePropertyValue(val)
			sanitizedMap[key] = sanitizedVal
			if valModified {
				modified = true
			}
		}
		return sanitizedMap, modified

	default:
		// For other types (int, float64, bool), return as-is
		return value, false
	}
}

// SanitizePropertyMap sanitizes all string values in a property map
// This should be called before storing properties to prevent XSS attacks
func SanitizePropertyMap(properties map[string]any) map[string]any {
	if properties == nil {
		return nil
	}

	sanitized := make(map[string]any, len(properties))
	for key, value := range properties {
		sanitizedValue, _ := SanitizePropertyValue(value)
		sanitized[key] = sanitizedValue
	}

	return sanitized
}
