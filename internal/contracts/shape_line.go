package contracts

import "strings"

// skipQuoted returns the index of the quote that closes the string opening at
// s[i], or the last index when it does not close in s.
func skipQuoted(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case s[i]:
			return j
		}
	}
	return len(s) - 1
}

// closingIndex returns the index of the bracket that closes the one at s[i],
// or -1 when it does not close in s. Quoted text is skipped.
func closingIndex(s string, i int, open, end byte) int {
	depth := 0
	for ; i < len(s); i++ {
		switch s[i] {
		case '"', '\'':
			i = skipQuoted(s, i)
		case open:
			depth++
		case end:
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

// splitLeadingAnnotations separates the `@Name(...)` annotations at the start
// of a line from the declaration after them. An annotation that continues on
// the next line takes the rest of the line.
func splitLeadingAnnotations(line string) (annotations []string, rest string) {
	for strings.HasPrefix(line, "@") {
		end := 1
		for end < len(line) && (isIdentByte(line[end]) || line[end] == '.' || line[end] == ':') {
			end++
		}
		if args := strings.TrimLeft(line[end:], " \t"); strings.HasPrefix(args, "(") {
			open := len(line) - len(args)
			closing := closingIndex(line, open, '(', ')')
			if closing < 0 {
				return append(annotations, line), ""
			}
			end = closing + 1
		}
		annotations = append(annotations, line[:end])
		line = strings.TrimSpace(line[end:])
	}
	return annotations, line
}

// splitLeadingAttributes does the same for bracketed attributes: `[Name(...)]`
// in C# with prefix "[", `#[name(...)]` in Rust with prefix "#[".
func splitLeadingAttributes(line, prefix string) (attributes []string, rest string) {
	for strings.HasPrefix(line, prefix) {
		closing := closingIndex(line, len(prefix)-1, '[', ']')
		if closing < 0 {
			return append(attributes, line), ""
		}
		attributes = append(attributes, line[:closing+1])
		line = strings.TrimSpace(line[closing+1:])
	}
	return attributes, line
}

// assignsBefore reports whether a plain `=` stands before index end, so that
// what follows is a default value. `=>`, `==`, `<=` and the like do not count.
func assignsBefore(line string, end int) bool {
	for i := 1; i < end; i++ {
		if line[i] != '=' {
			continue
		}
		if i+1 < len(line) && (line[i+1] == '=' || line[i+1] == '>') {
			return false
		}
		if !strings.ContainsRune("=!<>", rune(line[i-1])) {
			return true
		}
	}
	return false
}

// braceDelta is the number of braces a line opens minus those it closes,
// outside quoted text and a trailing `//` comment.
func braceDelta(line string) int {
	delta := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"', '\'':
			i = skipQuoted(line, i)
		case '/':
			if strings.HasPrefix(line[i:], "//") {
				return delta
			}
		case '{':
			delta++
		case '}':
			delta--
		}
	}
	return delta
}
