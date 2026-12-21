package secretredact

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
)

// Multiline redaction is limited to config leaves. Keep their newline count
// so a window or another line-based read can use the original coordinates.
func redactMultiline(base, body string) (string, int) {
	switch {
	case isDotenv(base):
		return redactQuotedConfig(body, true)
	case filepath.Ext(base) == ".toml":
		return redactQuotedConfig(body, false)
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
	tomlAssignment        = regexp.MustCompile(`([A-Za-z0-9_.-]+|"[^"\n]+"|'[^'\n]+')[ \t]*=[ \t]*$`)
	envAssignment         = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z0-9_.-]+)[ \t]*=[ \t]*$`)
	hclHeredoc            = regexp.MustCompile(`(?:^|[,{])[ \t]*([A-Za-z0-9_.-]+|"[^"\n]+")[ \t]*[=:][ \t]*(?:[A-Za-z0-9_]+\([ \t]*)*<<-?([A-Za-z_][A-Za-z0-9_-]*)[ \t\r]*$`)
	hclTraversalReference = regexp.MustCompile(`^\$\{[ \t]*[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)+[ \t]*\}$`)
)

func redactQuotedConfig(body string, dotenv bool) (string, int) {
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
		if quote != '\'' && quote != '"' && (!dotenv || quote != '`') {
			i++
			continue
		}
		assignment := tomlAssignment
		if dotenv {
			assignment = envAssignment
		}
		var key []string
		prefix := strings.TrimRight(body[lineStart:i], " \t")
		if strings.HasSuffix(prefix, "=") {
			key = assignment.FindStringSubmatch(prefix)
		}
		if dotenv && key == nil {
			i++
			continue
		}
		delim := body[i : i+1]
		if !dotenv && strings.HasPrefix(body[i:], strings.Repeat(delim, 3)) {
			delim = strings.Repeat(delim, 3)
		}
		start := i + len(delim)
		end, next := configQuoteEnd(body, start, delim, dotenv)
		value := body[start:end]
		if (dotenv || len(delim) == 3) && len(key) == 2 &&
			KeyIsCredential(strings.ReplaceAll(strings.Trim(key[1], "\"'"), " ", "_")) &&
			(!dotenv || strings.Contains(value, "\n")) && strings.TrimSpace(value) != "" {
			out.WriteString(body[copied:start])
			out.WriteString(Placeholder)
			for line := range strings.SplitAfterSeq(value, "\n") {
				if strings.HasSuffix(line, "\r\n") {
					out.WriteString("\r\n")
				} else if strings.HasSuffix(line, "\n") {
					out.WriteByte('\n')
				}
			}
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

func configQuoteEnd(body string, start int, delim string, dotenv bool) (end, next int) {
	for i := start; i < len(body); i++ {
		switch {
		case body[i] == '\n' && !dotenv && len(delim) == 1:
			return i, i
		case body[i] == '\\' && (dotenv || delim[0] == '"'):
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

func redactHCLHeredocs(body string) (string, int) {
	lines := strings.Split(body, "\n")
	hits := 0
	inBlockComment := false
	for i := 0; i < len(lines); i++ {
		code := hclLineCode(lines[i], &inBlockComment)
		if !strings.Contains(code, "<<") {
			continue
		}
		match := hclHeredoc.FindStringSubmatch(code)
		if match == nil {
			continue
		}
		start, end := i+1, i+1
		for end < len(lines) {
			// HCL accepts indentation on both forms of the terminator.
			line := strings.Trim(lines[end], " \t\r")
			if line == match[2] {
				break
			}
			end++
		}
		if KeyIsCredential(strings.Trim(match[1], "\"")) && end > start && !onlyHCLReferences(lines[start:end]) {
			for j := start; j < end; j++ {
				if strings.HasSuffix(lines[j], "\r") {
					lines[j] = "\r"
				} else {
					lines[j] = ""
				}
			}
			lines[start] = Placeholder + lines[start]
			hits++
		}
		i = end
	}
	if hits == 0 {
		return body, 0
	}
	return strings.Join(lines, "\n"), hits
}

// hclLineCode removes comments from the recognition input only. Heredoc
// bodies bypass this scanner, since their comment markers are literal text.
func hclLineCode(line string, inBlock *bool) string {
	if !*inBlock && !strings.ContainsAny(line, "#/") {
		return line
	}
	var code strings.Builder
	start := 0
	for i := 0; i < len(line); {
		if *inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				return code.String()
			}
			i += end + 2
			start = i
			*inBlock = false
			continue
		}
		switch {
		case line[i] == '"':
			i = hclQuotedEnd(line, i+1)
		case strings.HasPrefix(line[i:], "/*"):
			code.WriteString(line[start:i])
			code.WriteByte(' ')
			*inBlock = true
			i += 2
		case line[i] == '#' || strings.HasPrefix(line[i:], "//"):
			code.WriteString(line[start:i])
			return code.String()
		default:
			i++
		}
	}
	if !*inBlock {
		code.WriteString(line[start:])
	}
	return code.String()
}

// Preserve a value that only names existing configuration values. Any literal
// text or an expression more complex than traversal needs redaction.
func onlyHCLReferences(lines []string) bool {
	found := false
	for _, line := range lines {
		if text := strings.TrimSpace(line); text != "" {
			if !hclTraversalReference.MatchString(text) {
				return false
			}
			found = true
		}
	}
	return found
}

// An HCL quoted template can contain an expression with its own quoted
// templates. Track their brace depths so those quotes do not end the
// outer string and expose literal comment markers to the comment scanner.
func hclQuotedEnd(line string, start int) int {
	stack := []int{0} // Zero is quoted text, positive values are expression depth.
	for i := start; i < len(line); i++ {
		top := len(stack) - 1
		if stack[top] == 0 {
			switch {
			case line[i] == '\\':
				i++
			case line[i] == '"':
				stack = stack[:top]
				if len(stack) == 0 {
					return i + 1
				}
			case i+2 < len(line) && (line[i] == '$' || line[i] == '%') &&
				line[i+1] == line[i] && line[i+2] == '{':
				i += 2
			case i+1 < len(line) && (line[i] == '$' || line[i] == '%') && line[i+1] == '{':
				stack = append(stack, 1)
				i++
			}
			continue
		}
		switch line[i] {
		case '"':
			stack = append(stack, 0)
		case '{':
			stack[top]++
		case '}':
			stack[top]--
			if stack[top] == 0 {
				stack = stack[:top]
			}
		}
	}
	return len(line)
}
