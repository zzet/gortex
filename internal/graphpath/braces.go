package graphpath

import (
	"fmt"
	"strings"
)

// MaxBraceExpansions bounds the combinations one pattern expands to.
const MaxBraceExpansions = 64

// scanClass returns the index past the bracket class at i; a ']' right
// after '[' or '[^' is a literal member.
func scanClass(p string, i int) int {
	j := i + 1
	if j < len(p) && p[j] == '^' {
		j++
	}
	if j < len(p) && p[j] == ']' {
		j++
	}
	if k := strings.IndexByte(p[j:], ']'); k >= 0 {
		return j + k + 1
	}
	return len(p)
}

// ExpandBraces expands flat comma groups ({api,web}) per combination.
// Brace-free patterns and comma-free groups (literal {id}) stay as-is;
// nested/empty/malformed/oversized/over-cap expansions refuse.
func ExpandBraces(pattern string) ([]string, error) {
	if !strings.ContainsAny(pattern, "{}") {
		return []string{pattern}, nil
	}
	if len(pattern) > MaxGlobBytes {
		return nil, fmt.Errorf("invalid braces: pattern too large; limit %d bytes", MaxGlobBytes)
	}
	results := []string{""}
	add := func(seg string) {
		for k := range results {
			results[k] += seg
		}
	}
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '[':
			j := scanClass(pattern, i)
			add(pattern[i:j])
			i = j
		case '{':
			var alts []string
			comma := false
			start, j := i+1, i+1
		scan:
			for ; j < len(pattern); j++ {
				switch pattern[j] {
				case '[':
					j = scanClass(pattern, j) - 1
				case '{':
					return nil, fmt.Errorf("invalid braces in %q: nested groups unsupported", pattern)
				case ',':
					comma, alts = true, append(alts, pattern[start:j])
					start = j + 1
				case '}':
					break scan
				}
			}
			if j >= len(pattern) {
				return nil, fmt.Errorf("invalid braces in %q: unclosed '{'", pattern)
			}
			if !comma {
				add(pattern[i : j+1])
				i = j + 1
				continue
			}
			alts = append(alts, pattern[start:j])
			for k := range alts {
				if alts[k] = strings.TrimSpace(alts[k]); alts[k] == "" {
					return nil, fmt.Errorf("invalid braces in %q: empty alternative", pattern)
				}
			}
			if len(results) > MaxBraceExpansions/len(alts) {
				return nil, fmt.Errorf("invalid braces in %q: expansion exceeds %d patterns", pattern, MaxBraceExpansions)
			}
			expanded := make([]string, 0, len(results)*len(alts))
			for _, prefix := range results {
				for _, alt := range alts {
					expanded = append(expanded, prefix+alt)
				}
			}
			results, i = expanded, j+1
		case '}':
			return nil, fmt.Errorf("invalid braces in %q: unmatched '}'", pattern)
		default:
			j := i
			for j < len(pattern) && pattern[j] != '{' && pattern[j] != '}' && pattern[j] != '[' {
				j++
			}
			add(pattern[i:j])
			i = j
		}
	}
	return results, nil
}

// ExpandCSV parses one comma-list string (commas inside {...}/[...] do
// not separate), trims/drops empties and expands each entry. Only for
// the CSV-string parameters (explicit path, save_scope paths).
func ExpandCSV(s string) ([]string, error) {
	var out []string
	depth, start := 0, 0
	flush := func(end int) error {
		piece := strings.TrimSpace(s[start:end])
		if piece == "" {
			return nil
		}
		alts, err := ExpandBraces(piece)
		out = append(out, alts...)
		return err
	}
	for i := 0; i < len(s); {
		switch s[i] {
		case '[':
			i = scanClass(s, i)
			continue
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if err := flush(i); err != nil {
					return nil, err
				}
				start = i + 1
			}
		}
		i++
	}
	if err := flush(len(s)); err != nil {
		return nil, err
	}
	return out, nil
}

// ExpandPaths expands literal entries (inline path:, stored scope
// paths) without comma-splitting: a comma in one entry stays literal.
func ExpandPaths(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		alts, err := ExpandBraces(p)
		if err != nil {
			return nil, err
		}
		out = append(out, alts...)
	}
	return out, nil
}
