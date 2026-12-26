package mcp

import (
	"encoding/json"
	"strings"
)

// splitSymbolIDList handles legacy CLI and MCP shorthand. Only top-level
// commas separate selectors: a receiver can contain nested type arguments,
// tuples and function types. Apostrophes in lifetimes are not quotes. Keep
// empty fields so callers that validate selectors can reject them.
func splitSymbolIDList(s string) []string {
	if !strings.Contains(s, ",") {
		return []string{s}
	}
	var ids []string
	var closers []byte
	start := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '(':
			closers = append(closers, ')')
		case '[':
			closers = append(closers, ']')
		case '{':
			closers = append(closers, '}')
		case '<':
			// Other groups already shield commas, including in const
			// expressions where < and > may be operators.
			if len(closers) == 0 || closers[len(closers)-1] == '>' {
				closers = append(closers, '>')
			}
		case ')', ']', '}', '>':
			if c == '>' && i > 0 && s[i-1] == '-' {
				continue // function return arrow
			}
			if n := len(closers); n > 0 && closers[n-1] == c {
				closers = closers[:n-1]
			}
		case ',':
			if len(closers) == 0 {
				ids = append(ids, s[start:i])
				start = i + 1
			}
		}
	}
	// An unmatched opener (e.g. operator<) must not swallow later IDs.
	if len(closers) != 0 {
		return append(ids, strings.Split(s[start:], ",")...)
	}
	return append(ids, s[start:])
}

// encodeSymbolIDField carries an explicit list across legacy string schemas.
// Preserve the usual shorthand, but never turn a comma in an opaque handle
// (including its file path) into a separator.
func encodeSymbolIDField(ids []string) string {
	for _, id := range ids {
		if strings.Contains(id, ",") {
			encoded, _ := json.Marshal(ids)
			return string(encoded)
		}
	}
	return strings.Join(ids, ",")
}
