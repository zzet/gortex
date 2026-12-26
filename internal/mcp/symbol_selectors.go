package mcp

import (
	"encoding/json"
	"strings"
	"unicode"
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
			if len(closers) == 0 {
				// Operator names can end in <, <<, <= or <=>. Look past a
				// second < since Wrap<<T as Trait>::Item, U> is a generic.
				tail := strings.TrimLeftFunc(strings.TrimPrefix(s[i+1:], "<"), unicode.IsSpace)
				if tail == "" || tail[0] == ',' || tail[0] == '=' {
					continue
				}
			} else if closers[len(closers)-1] != '>' {
				// Other groups already shield commas, including in const
				// expressions where < and > may be operators.
				continue
			}
			closers = append(closers, '>')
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
	// An unmatched opener must not swallow later IDs.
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
