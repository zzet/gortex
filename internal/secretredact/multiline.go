package secretredact

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// Multiline redaction is limited to config leaves. Keep their newline count
// so a window or another line-based read can use the original coordinates.
func redactMultiline(base, body string) (string, int) {
	switch {
	case isDotenv(base):
		return redactDotenvQuotes(body, base == ".envrc")
	case filepath.Ext(base) == ".toml":
		return redactTOMLStrings(body)
	case isHCLConfig(base):
		return redactHCLHeredocs(body)
	default:
		return body, 0
	}
}

func isDotenv(base string) bool {
	return base == ".env" || base == ".envrc" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env")
}

func isHCLConfig(base string) bool {
	switch filepath.Ext(base) {
	case ".tf", ".tofu", ".tfvars", ".hcl":
		return true
	default:
		return false
	}
}

// MayContainMultilineConfig reports when clipping a config can remove
// the delimiters needed to classify its credential values.
func MayContainMultilineConfig(path string, body []byte) bool {
	base := strings.ToLower(filepath.Base(filepath.ToSlash(path)))
	switch {
	case isDotenv(base):
		return bytes.ContainsAny(body, "\"'`")
	case filepath.Ext(base) == ".toml":
		return bytes.Contains(body, []byte(`"""`)) || bytes.Contains(body, []byte("'''"))
	case isHCLConfig(base):
		return bytes.Contains(body, []byte("<<"))
	default:
		return false
	}
}

var (
	tomlAssignment = regexp.MustCompile(`([A-Za-z0-9_.-]+|"[^"\n]+"|'[^'\n]+')[ \t]*=[ \t]*$`)
	envAssignment  = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z0-9_.-]+)[ \t]*=[ \t]*`)
)

func redactTOMLStrings(body string) (string, int) {
	var out strings.Builder
	lineStart, copied, hits := 0, 0, 0
	for i := 0; i < len(body); {
		switch body[i] {
		case '\n':
			i++
			lineStart = i
			continue
		case '#':
			next := strings.IndexByte(body[i:], '\n')
			if next < 0 {
				i = len(body)
			} else {
				i += next
			}
			continue
		}

		quote := body[i]
		if quote != '\'' && quote != '"' {
			i++
			continue
		}
		var key []string
		prefix := strings.TrimRight(body[lineStart:i], " \t")
		if strings.HasSuffix(prefix, "=") {
			key = tomlAssignment.FindStringSubmatch(prefix)
		}
		delim := body[i : i+1]
		if strings.HasPrefix(body[i:], strings.Repeat(delim, 3)) {
			delim = strings.Repeat(delim, 3)
		}
		start := i + len(delim)
		end, next := configQuoteEnd(body, start, delim)
		value := body[start:end]
		if len(delim) == 3 && len(key) == 2 &&
			KeyIsCredential(strings.ReplaceAll(strings.Trim(key[1], "\"'"), " ", "_")) &&
			strings.TrimSpace(value) != "" {
			out.WriteString(body[copied:start])
			writeWithheldLines(&out, value)
			copied = end
			hits++
		}
		if last := strings.LastIndexByte(body[i:next], '\n'); last >= 0 {
			lineStart = i + last + 1
		}
		i = next
	}
	if hits == 0 {
		return body, 0
	}
	out.WriteString(body[copied:])
	return out.String(), hits
}

func configQuoteEnd(body string, start int, delim string) (end, next int) {
	for i := start; i < len(body); i++ {
		switch {
		case body[i] == '\n' && len(delim) == 1:
			return i, i
		case body[i] == '\\' && delim[0] == '"':
			i++
		case strings.HasPrefix(body[i:], delim):
			end, next = i, i+len(delim)
			// TOML allows one or two value quotes before the delimiter.
			for len(delim) == 3 && next < len(body) && body[next] == delim[0] && next < i+5 {
				end++
				next++
			}
			return end, next
		}
	}
	return len(body), len(body)
}

// A later assignment's own quoted fields cannot close a preceding value.
// Without an independently identifiable close, withhold a credential to EOF:
// an assignment-shaped continuation can be part of the credential.
func redactDotenvQuotes(body string, shell bool) (string, int) {
	if !hasQuotedDotenvCredential(body) {
		return body, 0
	}
	lines := strings.SplitAfter(body, "\n")
	assignments := make([][]int, len(lines))
	closes := make([][3]int, len(lines))
	for i, line := range lines {
		assignments[i] = envAssignment.FindStringSubmatchIndex(line)
		if assignments[i] == nil {
			for j, quote := range []byte{'"', '\'', '`'} {
				closes[i][j], _ = dotenvLineClose(line, quote, shell)
			}
		} else {
			closes[i] = [3]int{-1, -1, -1}
		}
	}
	// The nearest independently plausible closer and next assignment are
	// precomputed so repeated malformed assignments cannot rescan the tail.
	nextClose := make([][3]int, len(lines))
	nextQuoted := make([]int, len(lines))
	lastClose := [3]int{-1, -1, -1}
	lastQuoted := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		nextClose[i], nextQuoted[i] = lastClose, lastQuoted
		for j, close := range closes[i] {
			if close >= 0 {
				lastClose[j] = i
			}
		}
		if assignments[i] != nil && dotenvQuotedAssignment(lines[i], assignments[i]) {
			lastQuoted = i
		}
	}

	hits := 0
	for i := 0; i < len(lines); i++ {
		match := assignments[i]
		if match == nil || match[1] == len(lines[i]) {
			continue
		}
		open := match[1]
		quote := lines[i][open]
		col := strings.IndexByte("\"'`", quote)
		if col < 0 {
			continue
		}
		credential := KeyIsCredential(lines[i][match[2]:match[3]])
		close, ambiguous := dotenvLineClose(lines[i][open+1:], quote, shell)
		if close >= 0 {
			literalBackslash := quote == '\'' && strings.Contains(lines[i][open+1:open+1+close], "\\")
			if credential && (ambiguous || literalBackslash) {
				holdDotenvValue(lines, i, open+1, i, open+1+close)
				hits++
			}
			continue
		}
		end := nextClose[i][col]
		// Once another assignment opens a quoted value, its continuations
		// cannot establish the previous assignment's closing delimiter.
		if end >= 0 && nextQuoted[i] < end &&
			(credential || !verifiedDotenvInterior(lines, assignments, nextClose, nextQuoted, i, end, quote, shell)) {
			end = -1
		}
		if end >= 0 {
			if credential {
				holdDotenvValue(lines, i, open+1, end, closes[end][col])
				hits++
			}
			i = end
		} else if credential {
			last := len(lines) - 1
			holdDotenvValue(lines, i, open+1, last, len(lines[last]))
			hits++
			break
		}
	}
	if hits == 0 {
		return body, 0
	}
	return strings.Join(lines, ""), hits
}

// A benign outer value may contain other assignment-shaped text. Skip it
// only when every competing quoted assignment uses a different delimiter
// and is independently bounded before the outer close.
func verifiedDotenvInterior(lines []string, assignments [][]int, nextClose [][3]int, nextQuoted []int, first, end int, outerQuote byte, shell bool) bool {
	for i := nextQuoted[first]; i < end; i = nextQuoted[i] {
		start := assignments[i][1]
		quote := lines[i][start]
		if quote == outerQuote {
			return false
		}
		close, ambiguous := dotenvLineClose(lines[i][start+1:], quote, shell)
		if ambiguous {
			return false
		}
		if close >= 0 {
			continue
		}
		col := strings.IndexByte("\"'`", quote)
		closeLine := nextClose[i][col]
		if closeLine < 0 || closeLine >= end || nextQuoted[i] < closeLine {
			return false
		}
	}
	return true
}

func hasQuotedDotenvCredential(body string) bool {
	if !strings.ContainsAny(body, "\"'`") {
		return false
	}
	for line := range strings.SplitSeq(body, "\n") {
		if match := envAssignment.FindStringSubmatchIndex(line); match != nil &&
			dotenvQuotedAssignment(line, match) && KeyIsCredential(line[match[2]:match[3]]) {
			return true
		}
	}
	return false
}

func dotenvQuotedAssignment(line string, match []int) bool {
	return match[1] < len(line) && strings.IndexByte("\"'`", line[match[1]]) >= 0
}

func dotenvLineClose(line string, quote byte, shell bool) (int, bool) {
	ambiguous := false
	for i := 0; i < len(line); i++ {
		// Single-quoted values treat backslashes as literal bytes.
		if line[i] == '\\' && quote != '\'' {
			i++
			continue
		}
		if line[i] != quote {
			continue
		}
		tail := strings.TrimLeftFunc(line[i+1:], unicode.IsSpace)
		if tail == "" || tail[0] == '#' || (shell && strings.ContainsRune(";&|)", rune(tail[0]))) {
			return i, ambiguous
		}
		ambiguous = true
	}
	return -1, ambiguous
}

func holdDotenvValue(lines []string, first, start, last, end int) {
	var out strings.Builder
	out.WriteString(lines[first][:start])
	value := strings.Join(lines[first:last+1], "")
	writeWithheldLines(&out, value[start:len(value)-len(lines[last])+end])
	out.WriteString(lines[last][end:])
	lines[first] = out.String()
	for i := first + 1; i <= last; i++ {
		lines[i] = ""
	}
}

func writeWithheldLines(out *strings.Builder, value string) {
	out.WriteString(Placeholder)
	for line := range strings.SplitAfterSeq(value, "\n") {
		if strings.HasSuffix(line, "\r\n") {
			out.WriteString("\r\n")
		} else if strings.HasSuffix(line, "\n") {
			out.WriteByte('\n')
		}
	}
}
