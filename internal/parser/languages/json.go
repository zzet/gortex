package languages

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// JSON has no symbol semantics, but we still want CLAUDE.md /
// package.json / tsconfig keys to show up in the graph so they can
// be referenced and searched. Extract top-level keys of the outermost
// object as variable nodes. Nested keys are intentionally skipped.
type JSONExtractor struct{}

func NewJSONExtractor() *JSONExtractor { return &JSONExtractor{} }

func (e *JSONExtractor) Language() string     { return "json" }
func (e *JSONExtractor) Extensions() []string { return []string{".json", ".json5", ".jsonc"} }

func (e *JSONExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: 1,
		Language: "json",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, start int) {
		if name == "" {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindVariable, Name: name,
			FilePath: filePath, StartLine: start, EndLine: start,
			Language: "json",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	// followedByColon looks past whitespace from k for the `:` of a key.
	followedByColon := func(k int) bool {
		for k < len(src) && (src[k] == ' ' || src[k] == '\t' || src[k] == '\r' || src[k] == '\n') {
			k++
		}
		return k < len(src) && src[k] == ':'
	}

	// Manual scan: track brace/bracket depth while skipping strings and
	// comments (JSON5/JSONC). Emit each key that sits at depth == 1 inside
	// an object (not an array) and is followed by a `:`. A key is a double
	// or single quoted string, or a bare JSON5 identifier.
	//
	// Depth convention: incremented on `{` / `[`, decremented on `}` / `]`.
	// A key is "top-level" when the innermost open container is the
	// outermost `{` — i.e. depth transitions 0 -> 1 on `{`, and we accept
	// keys at depth == 1 while the innermost container is an object.
	var stack []byte // tracks nested container chars: '{' or '['
	line := 1
	i := 0
	n := len(src)
	for i < n {
		c := src[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == '/' && i+1 < n && src[i+1] == '/':
			// Line comment (JSON5/JSONC).
			for i < n && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && src[i+1] == '*':
			i += 2
			for i+1 < n && (src[i] != '*' || src[i+1] != '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < n {
				i += 2
			}
		case c == '{' || c == '[':
			stack = append(stack, c)
			i++
		case c == '}' || c == ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			i++
		case c == '"' || c == '\'':
			// String literal — capture the contents.
			keyStart := i + 1
			j := i + 1
			for j < n {
				if src[j] == '\\' && j+1 < n {
					if src[j+1] == '\n' {
						line++
					}
					j += 2
					continue
				}
				if src[j] == c {
					break
				}
				if src[j] == '\n' {
					line++
				}
				j++
			}
			if j >= n {
				i = n
				break
			}
			// Move past closing quote. Keep the key as a byte window until
			// the structural checks prove it is a top-level object key; JSON
			// values and nested keys vastly outnumber emitted symbols.
			i = j + 1
			// Look ahead past whitespace for `:` — if present at depth 1
			// inside an object, it's a top-level key. Depth 1 means stack
			// length is exactly 1 and top is '{'.
			if followedByColon(i) && len(stack) == 1 && stack[0] == '{' {
				add(string(src[keyStart:j]), line)
			}
		case isJSON5IdentStart(c):
			// Bare JSON5 key, or a literal value (true, null, NaN, 0x1F's
			// tail) that is not followed by a `:` and so is not emitted.
			j := i + 1
			for j < n && isJSON5IdentPart(src[j]) {
				j++
			}
			if followedByColon(j) && len(stack) == 1 && stack[0] == '{' {
				add(string(src[i:j]), line)
			}
			i = j
		default:
			i++
		}
	}

	fileNode.EndLine = line
	return result, nil
}

// isJSON5IdentStart and isJSON5IdentPart accept the ASCII identifier
// characters of a JSON5 key plus any non-ASCII byte, so a key such as café
// is read whole.
func isJSON5IdentStart(c byte) bool {
	return c == '$' || c == '_' || c >= 0x80 || (c|0x20) >= 'a' && (c|0x20) <= 'z'
}

func isJSON5IdentPart(c byte) bool {
	return isJSON5IdentStart(c) || c >= '0' && c <= '9'
}

var _ parser.Extractor = (*JSONExtractor)(nil)
