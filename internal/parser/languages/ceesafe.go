package languages

import (
	"bytes"
	"regexp"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// CeeSafe (https://github.com/CeeSafe/CeeSafe) has no tree-sitter grammar
// in Gortex. This extractor provides a declaration outline for its
// brace-delimited source, following the item grammar in the language's
// spec/grammar.md:
//
//	Item         = Attribute* Visibility? (FunctionDecl | StructDecl | EnumDecl
//	               | InterfaceDecl | ImplDecl | ExternBlock | ...)
//	Visibility   = 'public' | 'internal' | 'private'
//	FunctionDecl = 'unsafe'? 'async'? 'fn' Identifier TypeParams? '(' ... FunctionBody
//	FunctionBody = Block | '=>' Expr ';'
//	MethodSig    = 'fn' Identifier TypeParams? '(' ... (';' | FunctionBody)
//	ImplDecl     = 'impl' TypeParams? (Type 'for')? Type '{' ... '}'
//	ImportDecl   = 'import' Identifier ('.' Identifier)? ';'
//
// Members of an `extern "C" { ... }` block (`fn`, `struct`, `union`, `enum`)
// may end in `;` without a body.
//
// Every pattern anchors on `[ \t]*` rather than `\s*`, so a match never
// starts on an earlier blank line and the declaration's line is exact.
//
// ceeSafeAttrs matches the `Attribute*` that may precede any item.
const ceeSafeAttrs = `(?:@[A-Za-z_]\w*(?:\([^)\n]*\))?[ \t]+)*`

var (
	ceeSafeFunctionRe = regexp.MustCompile(`(?m)^[ \t]*` + ceeSafeAttrs + `(?:(?:public|internal|private|unsafe|async)[ \t]+)*fn[ \t]+([A-Za-z_]\w*)`)
	ceeSafeTypeRe     = regexp.MustCompile(`(?m)^[ \t]*` + ceeSafeAttrs + `(?:(?:public|internal|private)[ \t]+)*(struct|union|enum|interface)[ \t]+([A-Za-z_]\w*)\b`)
	ceeSafeImplRe     = regexp.MustCompile(`(?m)^[ \t]*` + ceeSafeAttrs + `(?:(?:public|internal|private)[ \t]+)?(impl)\b`)
	ceeSafeImportRe   = regexp.MustCompile(`(?m)^[ \t]*import[ \t]+([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*)[ \t]*;`)
	ceeSafeForRe      = regexp.MustCompile(`\bfor\b`)
)

// ceeSafeMaxTypeParams caps how far skipCeeSafeAngles scans, so a stray
// `<` cannot make one match walk the rest of the file.
const ceeSafeMaxTypeParams = 1024

type CeeSafeExtractor struct{}

func NewCeeSafeExtractor() *CeeSafeExtractor { return &CeeSafeExtractor{} }

func (e *CeeSafeExtractor) Language() string     { return "ceesafe" }
func (e *CeeSafeExtractor) Extensions() []string { return []string{".cee"} }

func (e *CeeSafeExtractor) Extract(filePath string, raw []byte) (*parser.ExtractionResult, error) {
	// Every scan below runs on src, a copy of the file with comments and
	// literals blanked out, so a `fn retired() {}` in a block comment or a
	// raw-string example is not a declaration and a `}` in a string does
	// not end a block. Offsets and line breaks are unchanged.
	src := ceeSafeMaskTrivia(raw)
	starts := lineStartOffsets(src)
	lineAt := func(off int) int { return lineForOffset(starts, off) }
	result := &parser.ExtractionResult{}
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(starts), Language: e.Language(),
	})

	// seen is shared by every declaration. Two `impl` blocks that give one
	// type a method of the same name (`impl Display for X { fn fmt }` and
	// `impl Debug for X { fn fmt }`) are distinct symbols: the first keeps
	// `file::X.fmt`, the second becomes `file::X.fmt_L<line>`.
	seen := make(map[string]bool)
	types := make(map[string]bool)
	type scope struct {
		owner     string
		startLine int
		endLine   int
	}
	var scopes []scope

	for _, m := range ceeSafeTypeRe.FindAllSubmatchIndex(src, -1) {
		keyword := string(src[m[2]:m[3]])
		name := string(src[m[4]:m[5]])
		line := lineAt(m[2])
		end, hasBody := ceeSafeDeclEnd(src, starts, m[5], line)
		kind := graph.KindType
		if keyword == "interface" {
			kind = graph.KindInterface
		}
		id, ok := disambiguateID(seen, filePath+"::"+name, line)
		if !ok {
			continue
		}
		types[name] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name, FilePath: filePath,
			StartLine: line, EndLine: end, Language: e.Language(),
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: line,
		})
		if hasBody {
			scopes = append(scopes, scope{owner: name, startLine: line, endLine: end})
		}
	}

	for _, m := range ceeSafeImplRe.FindAllSubmatchIndex(src, -1) {
		// m[2]:m[3] is the `impl` keyword, after any attribute or
		// visibility prefix.
		owner, ok := ceeSafeImplTarget(src, m[3])
		if !ok {
			continue
		}
		line := lineAt(m[2])
		end, hasBody := ceeSafeDeclEnd(src, starts, m[3], line)
		if hasBody {
			scopes = append(scopes, scope{owner: owner, startLine: line, endLine: end})
		}
	}

	// Functions arrive in source order, so one sweep over the scopes sorted
	// by start line, with a stack of the blocks still open, finds each
	// function's innermost owner without rescanning every scope.
	sort.SliceStable(scopes, func(i, j int) bool { return scopes[i].startLine < scopes[j].startLine })
	var open []scope
	next := 0

	for _, m := range ceeSafeFunctionRe.FindAllSubmatchIndex(src, -1) {
		// A function name must be followed by optional type parameters,
		// which may nest (`fn f<T: Into<U>>(`), and then `(`.
		after, ok := skipCeeSafeAngles(src, skipCeeSafeSpace(src, m[3]))
		if !ok {
			continue
		}
		if after = skipCeeSafeSpace(src, after); after >= len(src) || src[after] != '(' {
			continue
		}
		name := string(src[m[2]:m[3]])
		line := lineAt(m[2])
		end, _ := ceeSafeDeclEnd(src, starts, after, line)

		// The innermost enclosing type or impl body owns the function.
		for ; next < len(scopes) && scopes[next].startLine < line; next++ {
			for len(open) > 0 && open[len(open)-1].endLine < scopes[next].startLine {
				open = open[:len(open)-1]
			}
			open = append(open, scopes[next])
		}
		for len(open) > 0 && open[len(open)-1].endLine < line {
			open = open[:len(open)-1]
		}
		owner := ""
		if len(open) > 0 {
			owner = open[len(open)-1].owner
		}

		baseID := filePath + "::" + name
		kind := graph.KindFunction
		var meta map[string]any
		if owner != "" {
			baseID = filePath + "::" + owner + "." + name
			kind = graph.KindMethod
			meta = map[string]any{"receiver": owner}
		}
		id, ok := disambiguateID(seen, baseID, line)
		if !ok {
			continue
		}
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name, FilePath: filePath,
			StartLine: line, EndLine: end, Language: e.Language(), Meta: meta,
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: line,
		})
		if owner != "" && types[owner] {
			result.Edges = append(result.Edges, &graph.Edge{
				From: id, To: filePath + "::" + owner, Kind: graph.EdgeMemberOf, FilePath: filePath, Line: line,
			})
		}
	}

	for _, m := range ceeSafeImportRe.FindAllSubmatchIndex(src, -1) {
		module := string(src[m[2]:m[3]])
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath, To: "unresolved::import::" + module,
			Kind: graph.EdgeImports, FilePath: filePath, Line: lineAt(m[2]),
		})
	}
	return result, nil
}

// ceeSafeDeclEnd returns the last line of the declaration that starts on
// line and whose header continues at src[from:], in source already passed
// through ceeSafeMaskTrivia. It looks for the first `{` or `;` outside
// parentheses and brackets, so `[u8; 4]`
// in a parameter list does not count. A `{` means a block: the declaration
// ends at its closing brace. A `;` means no body (an interface method
// signature, an extern `fn` / `struct`, or an `=> expr;` body): the
// declaration ends on the line of that `;`. hasBody reports which case
// applied.
func ceeSafeDeclEnd(src []byte, starts []int, from, line int) (end int, hasBody bool) {
	depth := 0
	for i := from; i < len(src); i++ {
		switch src[i] {
		case '(', '[':
			depth++
		case ')', ']':
			if depth > 0 {
				depth--
			}
		case ';':
			if depth == 0 {
				return lineForOffset(starts, i), false
			}
		case '{':
			if depth == 0 {
				return lineForOffset(starts, ceeSafeBlockClose(src, i)), true
			}
		}
	}
	return line, false
}

// ceeSafeBlockClose returns the offset of the `}` that closes the block
// opened by the `{` at src[open], or the last offset of src when the block
// is unterminated. src is masked, so `"}"` in a method body cannot end its
// `impl`.
func ceeSafeBlockClose(src []byte, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(src) - 1
}

// ceeSafeMaskTrivia returns a copy of src in which every comment and
// string, raw-string and char literal, delimiters included, is replaced by
// spaces. Newlines and carriage returns are kept, so every offset and line
// number in the copy matches src.
func ceeSafeMaskTrivia(src []byte) []byte {
	out := make([]byte, len(src))
	copy(out, src)
	for i := 0; i < len(src); i++ {
		next, ok := ceeSafeSkipTrivia(src, i)
		if !ok {
			continue
		}
		for j := i; j < next; j++ {
			if out[j] != '\n' && out[j] != '\r' {
				out[j] = ' '
			}
		}
		i = next - 1
	}
	return out
}

// ceeSafeSkipTrivia reports whether a comment or a string, raw-string or
// char literal starts at src[i] and, if so, returns the offset just past it.
// Following spec/grammar.md §1.2 and §1.6: `//` runs to the end of the line;
// `/* */` does not nest; `"..."` and `'c'` stay on one line and take
// backslash escapes; `"""` ends its line and runs to the first line whose
// only content before a `"""` is spaces or tabs, with no escapes. A
// `c"..."` prefix needs no handling: the scan reaches its `"` next. An
// unterminated literal or comment ends at the end of its line (quoted) or
// of src (block comment, raw string), as the compiler would reject it.
func ceeSafeSkipTrivia(src []byte, i int) (int, bool) {
	switch src[i] {
	case '/':
		if i+1 >= len(src) {
			return i, false
		}
		switch src[i+1] {
		case '/':
			if j := bytes.IndexByte(src[i:], '\n'); j >= 0 {
				return i + j, true
			}
			return len(src), true
		case '*':
			if j := bytes.Index(src[i+2:], []byte("*/")); j >= 0 {
				return i + 2 + j + 2, true
			}
			return len(src), true
		}
	case '"':
		if bytes.HasPrefix(src[i:], []byte(`"""`)) {
			return ceeSafeSkipRaw(src, i+3), true
		}
		return ceeSafeSkipQuoted(src, i+1, '"'), true
	case '\'':
		return ceeSafeSkipQuoted(src, i+1, '\''), true
	}
	return i, false
}

// ceeSafeSkipQuoted returns the offset just past the quote that closes a
// one-line literal whose content starts at src[i], or the offset of the
// newline (or end of src) that cuts it short.
func ceeSafeSkipQuoted(src []byte, i int, quote byte) int {
	for ; i < len(src); i++ {
		switch src[i] {
		case '\\':
			if i+1 < len(src) && src[i+1] != '\n' {
				i++
			}
		case quote:
			return i + 1
		case '\n':
			return i
		}
	}
	return len(src)
}

// ceeSafeSkipRaw returns the offset just past the `"""` that closes a raw
// literal opened just before src[i]: the first `"""` that is preceded on its
// line by nothing but spaces and tabs, on a line after the opening one.
func ceeSafeSkipRaw(src []byte, i int) int {
	nl := bytes.IndexByte(src[i:], '\n')
	if nl < 0 {
		return len(src)
	}
	for i += nl + 1; i < len(src); {
		j := i
		for j < len(src) && (src[j] == ' ' || src[j] == '\t') {
			j++
		}
		if bytes.HasPrefix(src[j:], []byte(`"""`)) {
			return j + 3
		}
		nl := bytes.IndexByte(src[i:], '\n')
		if nl < 0 {
			return len(src)
		}
		i += nl + 1
	}
	return len(src)
}

// ceeSafeImplTarget reads `impl TypeParams? Type for Type {` from src[from:]
// (just after `impl`) and returns the bare name of the type after `for`,
// without a package qualifier or type arguments: `impl<T> Into<U> for
// a.Vector<T>` yields "Vector". The grammar also has an inherent form,
// `impl TypeParams? Type {`, with no `for`: then the single type named is
// the owner.
func ceeSafeImplTarget(src []byte, from int) (string, bool) {
	start, ok := skipCeeSafeAngles(src, skipCeeSafeSpace(src, from))
	if !ok {
		return "", false
	}
	end := start
	for end < len(src) && src[end] != '{' && src[end] != ';' {
		end++
	}
	header := string(src[start:end])
	if locs := ceeSafeForRe.FindAllStringIndex(header, -1); len(locs) > 0 {
		header = header[locs[len(locs)-1][1]:]
	}
	header = strings.TrimSpace(header)
	if i := strings.IndexByte(header, '<'); i >= 0 {
		header = header[:i]
	}
	if i := strings.LastIndexByte(header, '.'); i >= 0 {
		header = header[i+1:]
	}
	header = strings.TrimSpace(header)
	if header == "" || !isCeeSafeIdent(header) {
		return "", false
	}
	return header, true
}

// skipCeeSafeAngles skips a balanced `<...>` at src[i], allowing nesting
// (`<T: Into<U>>`) and `->` inside it. With no `<` at i it returns i.
func skipCeeSafeAngles(src []byte, i int) (int, bool) {
	if i >= len(src) || src[i] != '<' {
		return i, true
	}
	depth := 0
	for j := i; j < len(src) && j-i < ceeSafeMaxTypeParams; j++ {
		switch src[j] {
		case '<':
			depth++
		case '>':
			if j > 0 && src[j-1] == '-' {
				continue
			}
			depth--
			if depth == 0 {
				return j + 1, true
			}
		case '{', '}', ';':
			return i, false
		}
	}
	return i, false
}

func skipCeeSafeSpace(src []byte, i int) int {
	for i < len(src) && (src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r') {
		i++
	}
	return i
}

func isCeeSafeIdent(s string) bool {
	for i, r := range s {
		ok := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return s != ""
}

var _ parser.Extractor = (*CeeSafeExtractor)(nil)
