package languages

import (
	"bytes"
	"strings"
)

// Tree-sitter parses C++ without a preprocessor, so macros the build expands
// to nothing look like code to it. Unreal Engine headers are the worst case:
// UCLASS(...) before a class, GENERATED_BODY() inside it, UPROPERTY(...) and
// UFUNCTION(...) before members and a MODULE_API export macro in every class
// and function head. Each one can turn a class body into an ERROR node or a
// function body, and the class is then lost or named after the macro.
//
// scanCppMacros blanks those macros, with their argument lists, to spaces
// before the parse. Byte offsets and line breaks stay where they were, so
// every capture still slices the original source.

// unrealFileMarkers are tokens only Unreal Engine code uses. A file holding
// one of them gets the Unreal preset; other files only get the narrow export
// macro rule and the user's configured macros.
var unrealFileMarkers = [][]byte{
	[]byte("GENERATED_BODY"),
	[]byte("GENERATED_UCLASS_BODY"),
	[]byte("GENERATED_USTRUCT_BODY"),
	[]byte("GENERATED_IINTERFACE_BODY"),
	[]byte("GENERATED_UINTERFACE_BODY"),
	[]byte("UCLASS("),
	[]byte("USTRUCT("),
	[]byte("UENUM("),
	[]byte("UINTERFACE("),
	[]byte("UFUNCTION("),
	[]byte("UPROPERTY("),
	[]byte(".generated.h\""),
	[]byte("UE_INLINE_GENERATED_CPP_BY_NAME"),
	[]byte("DECLARE_DYNAMIC_"),
	[]byte("DECLARE_DELEGATE"),
	[]byte("DECLARE_MULTICAST_DELEGATE"),
	[]byte("DECLARE_TS_MULTICAST_DELEGATE"),
	[]byte("DECLARE_EVENT"),
}

// unrealIgnoredMacros expand to nothing, or to attributes and generated
// boilerplate, in an Unreal build. Their argument list, when one follows, is
// blanked with them.
var unrealIgnoredMacros = cppMacroNames(
	"UCLASS", "USTRUCT", "UENUM", "UINTERFACE", "UFUNCTION", "UPROPERTY",
	"UPARAM", "UMETA", "UDELEGATE",
	"GENERATED_BODY", "GENERATED_BODY_LEGACY", "GENERATED_UCLASS_BODY",
	"GENERATED_USTRUCT_BODY", "GENERATED_IINTERFACE_BODY", "GENERATED_UINTERFACE_BODY",
	"UE_DEPRECATED", "UE_DEPRECATED_FORGAME", "DEPRECATED_FORGAME", "PURE_VIRTUAL",
	"UE_INLINE_GENERATED_CPP_BY_NAME",
	"FORCEINLINE", "FORCENOINLINE", "FORCEINLINE_DEBUGGABLE", "UE_NODISCARD",
	"PRAGMA_DISABLE_DEPRECATION_WARNINGS", "PRAGMA_ENABLE_DEPRECATION_WARNINGS",
	"P_NATIVE_BEGIN", "P_NATIVE_END",
)

func cppMacroNames(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

// cppDelegateDecl is one Unreal delegate or event type declared by a
// DECLARE_*DELEGATE* / DECLARE_*EVENT* macro.
type cppDelegateDecl struct {
	name               string
	startLine, endLine int // 1-based lines of the macro invocation
}

// cppMacroScan is what scanCppMacros did to one file.
type cppMacroScan struct {
	// masked is the parse input, or nil when nothing was blanked.
	masked    []byte
	delegates []cppDelegateDecl
}

// cppIgnoreMacroSet is a parsed user list of macros to ignore. An entry is a
// macro name, optionally with one leading or trailing `*` wildcard
// (`*_EXPORT`, `MYLIB_*`).
type cppIgnoreMacroSet struct {
	exact              map[string]bool
	prefixes, suffixes []string
}

func newCppIgnoreMacroSet(names []string) *cppIgnoreMacroSet {
	set := &cppIgnoreMacroSet{exact: map[string]bool{}}
	for _, name := range names {
		name = strings.TrimSpace(name)
		name = strings.TrimSuffix(name, "()")
		switch {
		case name == "" || name == "*":
		case strings.HasPrefix(name, "*") && isCppIdent(name[1:]):
			set.suffixes = append(set.suffixes, name[1:])
		case strings.HasSuffix(name, "*") && isCppIdent(name[:len(name)-1]):
			set.prefixes = append(set.prefixes, name[:len(name)-1])
		case isCppIdent(name):
			set.exact[name] = true
		}
	}
	if len(set.exact) == 0 && len(set.prefixes) == 0 && len(set.suffixes) == 0 {
		return nil
	}
	return set
}

func (s *cppIgnoreMacroSet) has(tok string) bool {
	if s == nil {
		return false
	}
	if s.exact[tok] {
		return true
	}
	for _, p := range s.prefixes {
		if len(tok) > len(p) && strings.HasPrefix(tok, p) {
			return true
		}
	}
	for _, p := range s.suffixes {
		if len(tok) > len(p) && strings.HasSuffix(tok, p) {
			return true
		}
	}
	return false
}

// MaskCppMacros blanks every use of the named macros, and the argument list
// that follows one, outside comments, string literals and preprocessor lines.
// It returns nil when nothing matched. The result has the same length and line
// breaks as src. This is the `index.cpp_ignore_macros` pass; the extractor's
// built-in Unreal and export-macro handling runs on its own.
func MaskCppMacros(src []byte, names []string) []byte {
	set := newCppIgnoreMacroSet(names)
	if set == nil {
		return nil
	}
	return scanCppMacrosWith(src, set, false, false).masked
}

// scanCppMacros runs the extractor's built-in macro handling: the Unreal
// preset on files that carry an Unreal marker, and the export macro rule on
// files that mention `_API` or `EXPORT`.
func scanCppMacros(src []byte) cppMacroScan {
	unreal := isUnrealSource(src)
	if !unreal && !bytes.Contains(src, []byte("_API")) && !bytes.Contains(src, []byte("EXPORT")) {
		return cppMacroScan{}
	}
	return scanCppMacrosWith(src, nil, unreal, true)
}

func isUnrealSource(src []byte) bool {
	for _, m := range unrealFileMarkers {
		if bytes.Contains(src, m) {
			return true
		}
	}
	return false
}

// isCppExportMacro reports whether tok has the shape of a symbol export
// macro: upper case, digits and underscores, and either ending in _API with
// something before it (MODULE_API) or containing EXPORT (MYLIB_EXPORT,
// Q_CORE_EXPORT, DLLEXPORT).
func isCppExportMacro(tok string) bool {
	if tok == "" || tok[0] < 'A' || tok[0] > 'Z' {
		return false
	}
	if (len(tok) <= len("_API") || !strings.HasSuffix(tok, "_API")) && !strings.Contains(tok, "EXPORT") {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func isCppIdent(s string) bool {
	if s == "" || !isCppIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isCppIdentByte(s[i]) {
			return false
		}
	}
	return true
}

func isCppIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isCppIdentByte(c byte) bool {
	return isCppIdentStart(c) || (c >= '0' && c <= '9')
}

// cppMacroScanner walks the source token by token, skipping comments,
// literals and preprocessor lines, and records the spans to blank.
type cppMacroScanner struct {
	src       []byte
	masked    []byte
	user      *cppIgnoreMacroSet
	unreal    bool
	exportAPI bool
	delegates []cppDelegateDecl
	// prevIdent is the identifier right before the current token, or "" when
	// something else came between them; prevIdent2 is the one before that.
	prevIdent, prevIdent2 string
	// lineAt is the offset up to which line breaks are counted in lines.
	lineAt, lines int
}

func scanCppMacrosWith(src []byte, user *cppIgnoreMacroSet, unreal, exportAPI bool) cppMacroScan {
	s := &cppMacroScanner{src: src, user: user, unreal: unreal, exportAPI: exportAPI}
	s.run()
	return cppMacroScan{masked: s.masked, delegates: s.delegates}
}

func (s *cppMacroScanner) run() {
	src := s.src
	n := len(src)
	lineStart := true
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '\n':
			lineStart = true
			i++
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '#' && lineStart:
			i = skipCppDirective(src, i)
			s.prevIdent = ""
		case c == '/' && i+1 < n && (src[i+1] == '/' || src[i+1] == '*'):
			i = skipCppComment(src, i)
		case c == '"':
			i = skipCppQuoted(src, i, '"')
			s.prevIdent, lineStart = "", false
		case c == '\'' && (i == 0 || !isCppIdentByte(src[i-1])):
			i = skipCppQuoted(src, i, '\'')
			s.prevIdent, lineStart = "", false
		case isCppIdentStart(c):
			j := i + 1
			for j < n && isCppIdentByte(src[j]) {
				j++
			}
			lineStart = false
			if j < n && src[j] == '"' && isCppRawStringPrefix(src[i:j]) {
				i = skipCppRawString(src, j)
				s.prevIdent = ""
				continue
			}
			i = s.token(i, j)
		default:
			s.prevIdent, lineStart = "", false
			i++
		}
	}
}

// token handles the identifier src[start:end] and returns where scanning
// resumes.
func (s *cppMacroScanner) token(start, end int) int {
	tok := string(s.src[start:end])
	prev, prev2 := s.prevIdent, s.prevIdent2
	s.prevIdent, s.prevIdent2 = tok, prev
	switch {
	case s.unreal && strings.HasPrefix(tok, "DECLARE_"):
		if next, ok := s.delegate(tok, start, end); ok {
			s.prevIdent = ""
			return next
		}
	case s.unreal && unrealIgnoredMacros[tok], s.user.has(tok):
		return s.blankMacro(start, end)
	case s.unreal && strings.HasSuffix(tok, "_API") && isCppExportMacro(tok):
		// In Unreal code a MODULE_API export macro is always followed by the
		// rest of a declaration head: class ENGINE_API AActor,
		// ENGINE_API void F(). EXPORT forms are left to the head rule below,
		// as an all-caps name with EXPORT in it can be a real type
		// (IMAGE_EXPORT_DIRECTORY Dir;).
		if p := skipCppSpace(s.src, end); p < len(s.src) && (isCppIdentStart(s.src[p]) || s.src[p] == '~') {
			s.blank(start, end)
			s.prevIdent = prev
		}
	case s.exportAPI && isCppExportMacro(tok) && (prev == "class" || prev == "struct"):
		if s.exportHead(end, prev2 == "enum") {
			s.blank(start, end)
			s.prevIdent, s.prevIdent2 = prev, prev2
		}
	}
	return end
}

// exportHead reports whether `class TOK` continues as a named class head:
// class TOK Name : Base, class TOK Name final, or class TOK Name followed by a
// `{` that ends its line. Without a preprocessor `class NAME_API value{1};`
// is a variable of type NAME_API, so a brace with more on its line is left to
// the tree-based recovery. After `enum class` any brace opens the enumerator
// list.
func (s *cppMacroScanner) exportHead(end int, enum bool) bool {
	src := s.src
	p := skipCppSpaceComments(src, end)
	q := p
	for q < len(src) && isCppIdentByte(src[q]) {
		q++
	}
	if q == p || !isCppIdentStart(src[p]) || string(src[p:q]) == "final" {
		return false
	}
	r := skipCppSpaceComments(src, q)
	if r < len(src) && src[r] == ':' {
		return r+1 >= len(src) || src[r+1] != ':'
	}
	if r < len(src) && src[r] == '{' {
		return enum || cppRestOfLineBlank(src, r+1)
	}
	t := r
	for t < len(src) && isCppIdentByte(src[t]) {
		t++
	}
	return string(src[r:t]) == "final"
}

// cppRestOfLineBlank reports whether only white space or a comment follows i
// on its line.
func cppRestOfLineBlank(src []byte, i int) bool {
	for i < len(src) {
		switch c := src[i]; {
		case c == '\n':
			return true
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			return true
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			i = skipCppComment(src, i)
		default:
			return false
		}
	}
	return true
}

// blankMacro blanks a macro token and the balanced argument list right after
// it. An argument list that never closes is left alone, token included.
func (s *cppMacroScanner) blankMacro(start, end int) int {
	p := skipCppSpace(s.src, end)
	if p < len(s.src) && s.src[p] == '(' {
		closeAt := matchCppParen(s.src, p)
		if closeAt < 0 {
			return end
		}
		s.blank(start, closeAt+1)
		s.prevIdent = ""
		return closeAt + 1
	}
	s.blank(start, end)
	s.prevIdent = ""
	return end
}

// delegate blanks one DECLARE_*DELEGATE* / DECLARE_*EVENT* invocation and its
// trailing semicolon, and records the type it declares. The type name is the
// first argument, the second for the _RetVal and event forms (whose first
// argument is the return or owning type) and the third for
// DECLARE_DERIVED_EVENT(Owner, Base, Name).
func (s *cppMacroScanner) delegate(tok string, start, end int) (int, bool) {
	nameArg := -1
	switch {
	case strings.HasPrefix(tok, "DECLARE_DERIVED_EVENT"):
		nameArg = 2
	case strings.HasPrefix(tok, "DECLARE_EVENT"):
		nameArg = 1
	case strings.Contains(tok, "DELEGATE"):
		nameArg = 0
		if strings.Contains(tok, "_RetVal") {
			nameArg = 1
		}
	}
	if nameArg < 0 {
		return end, false
	}
	open := skipCppSpace(s.src, end)
	if open >= len(s.src) || s.src[open] != '(' {
		return end, false
	}
	closeAt := matchCppParen(s.src, open)
	if closeAt < 0 {
		return end, false
	}
	args := splitCppMacroArgs(s.src[open+1 : closeAt])
	if nameArg >= len(args) {
		return end, false
	}
	name := strings.TrimSpace(args[nameArg])
	if !isCppIdent(name) {
		return end, false
	}
	stop := closeAt + 1
	if p := skipCppSpace(s.src, stop); p < len(s.src) && s.src[p] == ';' {
		stop = p + 1
	}
	s.blank(start, stop)
	startLine := s.lineOf(start)
	s.delegates = append(s.delegates, cppDelegateDecl{
		name:      name,
		startLine: startLine,
		endLine:   s.lineOf(closeAt),
	})
	return stop, true
}

// lineOf returns the 1-based line of offset i. The scanner only moves
// forward, so each call counts line breaks from where the last one stopped
// and the file is counted once in all.
func (s *cppMacroScanner) lineOf(i int) int {
	if i > s.lineAt {
		s.lines += bytes.Count(s.src[s.lineAt:i], []byte("\n"))
		s.lineAt = i
	}
	return s.lines + 1
}

// blank overwrites src[start:end] with spaces in the masked copy, keeping
// line breaks so line numbers do not move.
func (s *cppMacroScanner) blank(start, end int) {
	if s.masked == nil {
		s.masked = bytes.Clone(s.src)
	}
	for i := start; i < end; i++ {
		if c := s.masked[i]; c != '\n' && c != '\r' {
			s.masked[i] = ' '
		}
	}
}

// splitCppMacroArgs splits a macro argument list at its top-level commas.
// Delegate arguments are types, so commas inside <...> belong to a template
// argument list and do not split.
func splitCppMacroArgs(b []byte) []string {
	var args []string
	depth, last := 0, 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '(', '<', '[', '{':
			depth++
		case ')', '>', ']', '}':
			if depth > 0 {
				depth--
			}
		case '"', '\'':
			i = skipCppQuoted(b, i, b[i]) - 1
		case ',':
			if depth == 0 {
				args = append(args, string(b[last:i]))
				last = i + 1
			}
		}
	}
	return append(args, string(b[last:]))
}

// maxCppMacroArgsLen caps how far matchCppParen looks for the closing
// parenthesis. The longest argument list in the Unreal Engine sources and a
// large game project is about 1.1 KiB, so the cap is far above real code; it
// keeps malformed input with many unclosed invocations linear.
const maxCppMacroArgsLen = 8 << 10

// matchCppParen returns the index of the ')' closing the '(' at open, or -1.
// Parentheses inside comments and literals do not count, and the search stops
// at a preprocessor line, or maxCppMacroArgsLen bytes after open, so a broken
// invocation cannot swallow the file.
func matchCppParen(src []byte, open int) int {
	if len(src)-open > maxCppMacroArgsLen {
		src = src[:open+maxCppMacroArgsLen]
	}
	depth := 0
	for i := open; i < len(src); {
		c := src[i]
		switch {
		case c == '(':
			depth++
			i++
		case c == ')':
			depth--
			if depth == 0 {
				return i
			}
			i++
		case c == '"':
			i = skipCppQuoted(src, i, '"')
		case c == '\'' && (i == 0 || !isCppIdentByte(src[i-1])):
			i = skipCppQuoted(src, i, '\'')
		case c == '/' && i+1 < len(src) && (src[i+1] == '/' || src[i+1] == '*'):
			i = skipCppComment(src, i)
		case c == '\n':
			if p := skipCppSpace(src, i+1); p < len(src) && src[p] == '#' {
				return -1
			}
			i++
		default:
			i++
		}
	}
	return -1
}

// skipCppSpace returns the first index at or after i that is not white space.
func skipCppSpace(src []byte, i int) int {
	for i < len(src) {
		switch src[i] {
		case ' ', '\t', '\n', '\r', '\f', '\v':
			i++
		default:
			return i
		}
	}
	return i
}

// skipCppSpaceComments is skipCppSpace that also steps over comments.
func skipCppSpaceComments(src []byte, i int) int {
	for {
		i = skipCppSpace(src, i)
		if i+1 >= len(src) || src[i] != '/' || (src[i+1] != '/' && src[i+1] != '*') {
			return i
		}
		i = skipCppComment(src, i)
	}
}

// skipCppDirective skips a preprocessor line and its backslash continuations.
func skipCppDirective(src []byte, i int) int {
	for i < len(src) {
		switch src[i] {
		case '\\':
			i++
			if i+1 < len(src) && src[i] == '\r' && src[i+1] == '\n' {
				i++
			}
			i++
		case '\n':
			return i
		case '"', '\'':
			i = skipCppQuoted(src, i, src[i])
		case '/':
			if i+1 < len(src) && (src[i+1] == '/' || src[i+1] == '*') {
				i = skipCppComment(src, i)
				continue
			}
			i++
		default:
			i++
		}
	}
	return len(src)
}

// skipCppComment skips the // or /* comment starting at i.
func skipCppComment(src []byte, i int) int {
	if src[i+1] == '/' {
		for i < len(src) && src[i] != '\n' {
			i++
		}
		return i
	}
	if end := bytes.Index(src[i+2:], []byte("*/")); end >= 0 {
		return i + 2 + end + 2
	}
	return len(src)
}

// skipCppQuoted skips a string or character literal opened by quote at i. An
// unterminated literal ends at the line break, as the compiler would reject
// it there.
func skipCppQuoted(src []byte, i int, quote byte) int {
	for i++; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
			if i+1 < len(src) && src[i] == '\r' && src[i+1] == '\n' {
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

func isCppRawStringPrefix(p []byte) bool {
	switch string(p) {
	case "R", "LR", "uR", "UR", "u8R":
		return true
	}
	return false
}

// skipCppRawString skips R"delim( ... )delim" whose quote is at i.
func skipCppRawString(src []byte, i int) int {
	open := bytes.IndexByte(src[i+1:], '(')
	if open < 0 || open > 16 {
		return i + 1
	}
	delim := src[i+1 : i+1+open]
	closer := append(append([]byte{')'}, delim...), '"')
	if end := bytes.Index(src[i+1+open:], closer); end >= 0 {
		return i + 1 + open + end + len(closer)
	}
	return len(src)
}
