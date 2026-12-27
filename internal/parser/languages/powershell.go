package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// PowerShell. Shapes we capture: `function Verb-Noun` and `filter`
// definitions, `class` declarations (PS 5.0+) with their methods, `enum`,
// commands called inside a function or method, `Import-Module`, `using module`
// and dot-source statements.
//
// A command has no syntax of its own: `Get-Item` is a call at the start of a
// statement and a string anywhere else. So psScanner walks over the source once
// and keeps track of where a statement can start.
var (
	psImportRe    = regexp.MustCompile(`(?i)^(?:Import-Module[ \t]+(?:-Name[ \t]+)?|using[ \t]+module[ \t]+)['"]?([\w./\\-]+)['"]?`)
	psDotSourceRe = regexp.MustCompile(`(?i)^\.[ \t]+['"]?([\w./\\-]+\.ps[md]?1)['"]?`)
	psCommandRe   = regexp.MustCompile(`^(?:[\w.]+\\)?([\w-]+(?:\.[\w-]+)*)$`)
)

// PowerShellExtractor extracts PowerShell source with a small scanner.
type PowerShellExtractor struct{}

func NewPowerShellExtractor() *PowerShellExtractor { return &PowerShellExtractor{} }

func (e *PowerShellExtractor) Language() string { return "powershell" }
func (e *PowerShellExtractor) Extensions() []string {
	return []string{".ps1", ".psm1", ".psd1"}
}

func (e *PowerShellExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	result := &parser.ExtractionResult{}
	starts := lineStartOffsets(src)
	lineAt := func(offset int) int { return lineForOffset(starts, offset) }

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(starts),
		Language: "powershell",
	}
	result.Nodes = append(result.Nodes, fileNode)
	addEdge := func(from, to string, kind graph.EdgeKind, line int) *graph.Edge {
		edge := &graph.Edge{From: from, To: to, Kind: kind, FilePath: filePath, Line: line}
		result.Edges = append(result.Edges, edge)
		return edge
	}

	s := psScanner{src: src}
	s.scan()

	ids := make([]string, len(s.defs))
	names := make(map[string]string) // PowerShell does not tell `get-x` from `Get-X`
	seen := make(map[string]bool)
	for i, d := range s.defs {
		line := lineAt(d.start)
		node := &graph.Node{
			ID: filePath + "::" + d.name, Kind: d.kind, Name: d.name,
			FilePath: filePath, StartLine: line, EndLine: lineAt(d.end),
			Language: "powershell",
		}
		switch {
		case d.kind == graph.KindMethod:
			class := s.defs[d.class].name
			if strings.EqualFold(d.name, class) {
				node.Name = class + ".<init>"
				node.ID = filePath + "::" + node.Name
			} else {
				node.ID = filePath + "::" + class + "." + d.name
			}
			node.Meta = map[string]any{"receiver": class}
		case d.kind == graph.KindFunction:
			names[strings.ToLower(d.name)] = d.name
		case d.enum:
			node.Meta = map[string]any{"kind": "enum"}
		}
		node.ID, _ = disambiguateIDAt(seen, node.ID, line, d.start-starts[line-1]+1)
		ids[i] = node.ID
		result.Nodes = append(result.Nodes, node)
		addEdge(fileNode.ID, node.ID, graph.EdgeDefines, line)
		if d.kind == graph.KindMethod {
			addEdge(node.ID, ids[d.class], graph.EdgeMemberOf, line)
		}
		for _, base := range d.bases {
			addEdge(node.ID, "unresolved::"+base, graph.EdgeExtends, line)
		}
	}
	for _, m := range s.imports {
		addEdge(fileNode.ID, "unresolved::import::"+m.name, graph.EdgeImports, lineAt(m.start))
	}
	for _, c := range s.calls {
		caller := ids[c.def]
		if c.class != "" {
			edge := addEdge(caller, "unresolved::*."+c.name, graph.EdgeCalls, lineAt(c.start))
			edge.Meta = map[string]any{"receiver_type": c.class}
			continue
		}
		name := c.name
		if defined, ok := names[strings.ToLower(name)]; ok {
			name = defined
		}
		addEdge(caller, "unresolved::"+name, graph.EdgeCalls, lineAt(c.start))
	}
	return result, nil
}

type psDef struct {
	kind       graph.NodeKind
	name       string
	start, end int
	enum       bool
	class      int      // of a method, in psScanner.defs
	bases      []string // of a class
}

// psRef is a command or method that is called, or a module that is imported.
type psRef struct {
	name  string
	start int
	def   int    // the function or method around it, in psScanner.defs
	class string // for `$this.name()`
}

// The brackets that psScanner is in.
const (
	psBlock  = '{' // statements
	psClass  = 'c' // the members of a class
	psEnum   = 'e' // the names of an enum
	psSwitch = 's' // the cases of a switch
	psHash   = 'h' // @{ key = value }
	psGroup  = '(' // statements: `(…)`, `$(…)`, `@(…)` and the condition of an `if`
	psArgs   = 'a' // an expression: the arguments of a method, or parameters
	psIndex  = '[' // a type, an attribute or an index
	psString = '"' // `$(…)` in a string
)

// psMaxHeader is how long the name and the bases of a class can be, so that a
// file full of the word `class` is not read to its end for each.
const psMaxHeader = 2000

type psFrame struct {
	kind    byte
	def     int  // that the bracket is the body or the parameters of, or -1
	inside  int  // the function or method around the text in the bracket, or -1
	start   bool // these three are the state before the bracket
	command bool
	value   bool
	here    bool // the string of psString is a here-string
}

type psScanner struct {
	src     []byte
	defs    []psDef
	calls   []psRef
	imports []psRef

	frames  []psFrame
	start   bool // a statement can start here
	command bool // the statement is a command, so that a `=` in it is text
	value   bool // in psHash: after the `=`

	// What the next bracket is, as the words before it say.
	next      byte
	nextDef   int
	nextDepth int
}

// scan fills defs, calls and imports.
func (s *psScanner) scan() {
	s.start, s.nextDef = true, -1
	src := s.src
	i := 0
	if bytes.HasPrefix(src, []byte("\xef\xbb\xbf")) {
		i = 3
	}
	goesOn := false // the end of the line does not end the statement
	for i < len(src) {
		c := src[i]
		switch c {
		case ' ', '\t', '\r':
			i++
			continue
		case '\n':
			if kind := s.kind(); kind != psArgs && kind != psIndex && !goesOn {
				s.start, s.command, s.value = true, false, false
			}
			i++
			continue
		case '#':
			i = psLineEnd(src, i)
			continue
		case '<':
			if i+1 < len(src) && src[i+1] == '#' {
				i = psIndexAfter(src, i+2, "#>")
				continue
			}
		case '`':
			i++
			if i < len(src) && src[i] == '\r' {
				i++
			}
			if i < len(src) && src[i] == '\n' {
				i++
				continue
			}
			i++
			s.start = false
			continue
		}
		goesOn = c == ',' || c == '|' || c == '=' && !s.command
		switch c {
		case ';':
			s.start, s.command, s.value = true, false, false
			i++
		case '|':
			s.start, s.command, s.value = true, false, true
			i++
		case '&':
			if i == 0 || src[i-1] != '>' {
				s.start, s.command = true, false
			}
			i++
		case '=':
			if kind := s.kind(); !s.command && kind != psArgs && kind != psIndex {
				s.start, s.value = true, true
			}
			i++
		case '\'', '"':
			i = s.quoted(i)
		case '@':
			i++
			if i < len(src) && (src[i] == '\'' || src[i] == '"') {
				i = s.hereString(i)
			}
		case '$':
			i = s.variable(i)
		case '{', '(', '[':
			s.open(i)
			i++
		case '}', ')', ']':
			i = s.close(i)
		case '.':
			if s.start && i+1 < len(src) && strings.IndexByte(" \t'\"$({", src[i+1]) >= 0 {
				if m := psDotSourceRe.FindSubmatch(src[i:]); m != nil {
					s.imports = append(s.imports, psRef{name: string(m[1]), start: i})
				}
				i++
				continue
			}
			i = s.word(i)
		case ':':
			i++
			if s.start { // a label, as in `:rows foreach`
				i = psWordEnd(src, i)
			}
		default:
			i = s.word(i)
		}
	}
	for i := range s.defs {
		if s.defs[i].end == 0 {
			s.defs[i].end = s.defs[i].start
		}
	}
}

func (s *psScanner) kind() byte {
	if len(s.frames) == 0 {
		return psBlock
	}
	return s.frames[len(s.frames)-1].kind
}

// def returns the function or method that the scanner is in, or -1.
func (s *psScanner) def() int {
	if len(s.frames) == 0 {
		return -1
	}
	return s.frames[len(s.frames)-1].inside
}

func (s *psScanner) push(f psFrame) {
	f.inside = s.def()
	if f.def >= 0 && f.kind != psClass && f.kind != psEnum {
		f.inside = f.def
	}
	s.frames = append(s.frames, f)
}

// expect sets the kind of the next bracket at this depth.
func (s *psScanner) expect(kind byte, def int) {
	s.next, s.nextDef, s.nextDepth = kind, def, len(s.frames)
}

func (s *psScanner) open(i int) {
	f := psFrame{def: -1, start: s.start, command: s.command, value: s.value}
	before := byte(' ')
	if i > 0 {
		before = s.src[i-1]
	}
	expected := s.next != 0 && s.nextDepth == len(s.frames)
	switch s.src[i] {
	case '[':
		f.kind = psIndex
	case '(':
		f.kind = psGroup
		switch {
		case expected && s.next == psArgs:
			f.kind, f.def = psArgs, s.nextDef
			if f.def < 0 { // `param(…)`, which a statement can follow
				s.next, f.start = 0, true
			}
		case s.kind() == psIndex, psWordByte(before) && s.member(i):
			f.kind = psArgs
		}
	case '{':
		f.kind = psBlock
		if before == '@' {
			f.kind = psHash
		} else if expected {
			f.def = s.nextDef
			if s.next != psArgs && s.next != psGroup {
				f.kind = s.next
			}
			s.next, s.nextDef = 0, -1
		}
	}
	s.push(f)
	s.start, s.command, s.value = f.kind != psIndex && f.kind != psArgs, false, false
}

// close handles the closing bracket at i and returns the offset to go on at.
func (s *psScanner) close(i int) int {
	c := s.src[i]
	n := len(s.frames) - 1
	for ; n >= 0; n-- {
		kind := s.frames[n].kind
		brace := kind != psIndex && kind != psArgs && kind != psGroup && kind != psString
		if c == '}' && brace || c == ')' && !brace && kind != psIndex || c == ']' && kind == psIndex {
			break
		}
		if c == ']' || c == ')' && brace {
			// One bracket too many, as in the text of a command.
			s.frames = s.frames[:n+1]
			return i + 1
		}
	}
	if n < 0 {
		s.frames = s.frames[:0]
		return i + 1
	}
	f := s.frames[n]
	s.frames = s.frames[:n]
	s.start, s.command, s.value = false, f.command, f.value
	switch c {
	case '}':
		if f.def >= 0 {
			s.defs[f.def].end = i
		}
		s.start = !f.command && f.kind != psHash
	case ')':
		s.start = f.start && f.kind == psArgs
	case ']': // `[void] Name(…)` in a class
		s.start = f.start && s.kind() == psClass
	}
	if f.kind == psString {
		return s.text(i+1, f.here)
	}
	return i + 1
}

// member reports whether the word before i is that of `$x.Name` or `[X]::Name`.
func (s *psScanner) member(i int) bool {
	for i > 0 && psWordByte(s.src[i-1]) {
		i--
	}
	return i > 0 && (s.src[i-1] == '.' || s.src[i-1] == ':')
}

func (s *psScanner) quoted(i int) int {
	s.start = false
	if s.src[i] == '"' {
		return s.text(i+1, false)
	}
	return psIndexAfter(s.src, i+1, "'")
}

// hereString handles `@'` and `@"`, with i at the quote.
func (s *psScanner) hereString(i int) int {
	s.start = false
	if s.src[i] == '"' {
		return s.text(i+1, true)
	}
	return psIndexAfter(s.src, i+1, "\n'@")
}

// text skips the text of a `"` string from i on, up to its end or a `$(`.
func (s *psScanner) text(i int, here bool) int {
	for ; i < len(s.src); i++ {
		switch s.src[i] {
		case '`':
			i++
		case '"':
			if !here {
				return i + 1
			}
			if i+1 < len(s.src) && s.src[i+1] == '@' && s.src[i-1] == '\n' {
				return i + 2
			}
		case '$':
			if i+1 < len(s.src) && s.src[i+1] == '(' {
				s.push(psFrame{kind: psString, def: -1, command: s.command, value: s.value, here: here})
				s.start, s.command = true, false
				return i + 2
			}
		}
	}
	return i
}

func (s *psScanner) variable(i int) int {
	src := s.src
	start := i
	i++
	if i < len(src) && src[i] == '(' {
		return i
	}
	if i < len(src) && src[i] == '{' {
		i = psIndexAfter(src, i, "}")
	} else {
		for i < len(src) && (psWordByte(src[i]) && src[i] != '-' || src[i] == ':' || src[i] == '?' || src[i] == '^' || src[i] == '$') {
			i++
		}
	}
	s.start = false
	if strings.EqualFold(string(src[start:i]), "$this") && i < len(src) && src[i] == '.' {
		end := psWordEnd(src, i+1)
		def := s.def()
		if end < len(src) && src[end] == '(' && end > i+1 && def >= 0 && s.defs[def].kind == graph.KindMethod {
			s.calls = append(s.calls, psRef{
				name: string(src[i+1 : end]), start: i + 1, def: def, class: s.defs[s.defs[def].class].name,
			})
		}
	}
	return i
}

// word handles the bare word at i and returns the offset after it.
func (s *psScanner) word(i int) int {
	src := s.src
	end := i
	for end < len(src) && (strings.IndexByte(" \t\r\n;(){}[]|&,'\"`=<>$@#", src[end]) < 0 || src[end] == '#' && end > i) {
		end++
	}
	if end == i {
		s.start = false
		return i + 1
	}
	word := string(src[i:end])
	lower := strings.ToLower(word)
	kind := s.kind()
	if !s.start {
		if lower == "in" && kind == psGroup && !s.command {
			s.start = true // `foreach ($x in Get-Item)`
		}
		if word == "--%" { // the rest of the line is text
			return psLineEnd(src, end)
		}
		return end
	}
	s.start = false
	after := end
	for after < len(src) && (src[after] == ' ' || src[after] == '\t') {
		after++
	}
	switch kind {
	case psEnum, psSwitch:
		return end
	case psHash:
		if !s.value {
			return end
		}
	case psClass:
		switch {
		case lower == "static" || lower == "hidden":
			s.start = true
		case after < len(src) && src[after] == '(':
			class := s.frames[len(s.frames)-1].def
			s.define(psDef{kind: graph.KindMethod, name: word, start: i, class: class}, psArgs)
		}
		return end
	}
	switch lower {
	case "function", "filter":
		for end = after; end < len(src) && strings.IndexByte(" \t\r\n;(){}", src[end]) < 0; {
			end++
		}
		if name := psWithoutScope(string(src[after:end])); name != "" {
			s.define(psDef{kind: graph.KindFunction, name: name, start: i}, psArgs)
		}
		return end
	case "class", "enum":
		end = after
		for end < len(src) && end < after+psMaxHeader && src[end] != '{' && src[end] != '}' && src[end] != ';' {
			end++
		}
		name, bases, _ := strings.Cut(string(src[after:end]), ":")
		name = strings.TrimSpace(name)
		if end >= len(src) || src[end] != '{' || !psCommandRe.MatchString(name) {
			return after
		}
		d := psDef{kind: graph.KindType, name: name, start: i, enum: lower == "enum"}
		if d.enum {
			s.define(d, psEnum)
			return end
		}
		for _, base := range strings.Split(bases, ",") {
			if base = strings.TrimSpace(base); base != "" {
				d.bases = append(d.bases, base)
			}
		}
		s.define(d, psClass)
		return end
	case "if", "elseif", "while", "until", "for", "foreach":
		s.expect(psGroup, -1)
		return end
	case "switch":
		s.expect(psSwitch, -1)
		return end
	case "param":
		s.expect(psArgs, -1)
		return end
	case "using":
		s.command = true
		if m := psImportRe.FindSubmatch(src[i:]); m != nil {
			s.imports = append(s.imports, psRef{name: string(m[1]), start: i})
		}
		return end
	case "return", "throw", "exit":
		s.start = true
		return end
	case "else", "do", "try", "catch", "finally", "trap", "begin", "process", "end", "clean",
		"dynamicparam", "data", "break", "continue":
		return end
	}
	s.command = true
	m := psCommandRe.FindStringSubmatch(psWithoutScope(word))
	if m == nil || word[0] >= '0' && word[0] <= '9' || word[0] == '-' {
		return end
	}
	if lower == "import-module" {
		if m := psImportRe.FindSubmatch(src[i:]); m != nil {
			s.imports = append(s.imports, psRef{name: string(m[1]), start: i})
		}
	}
	if def := s.def(); def >= 0 {
		s.calls = append(s.calls, psRef{name: m[1], start: i, def: def})
	}
	return end
}

// define adds a definition, whose parameters or body come next.
func (s *psScanner) define(d psDef, next byte) {
	s.defs = append(s.defs, d)
	s.expect(next, len(s.defs)-1)
}

// psWithoutScope returns the name of a function without a scope before it, as in
// `global:prompt`.
func psWithoutScope(name string) string {
	if scope, rest, ok := strings.Cut(name, ":"); ok {
		switch strings.ToLower(scope) {
		case "global", "local", "script", "private":
			return rest
		}
	}
	return name
}

func psWordByte(c byte) bool {
	return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func psWordEnd(src []byte, i int) int {
	for i < len(src) && psWordByte(src[i]) {
		i++
	}
	return i
}

// psIndexAfter returns the offset after the next text from i on, or the end.
func psIndexAfter(src []byte, i int, text string) int {
	if i > len(src) {
		return len(src)
	}
	if n := bytes.Index(src[i:], []byte(text)); n >= 0 {
		return i + n + len(text)
	}
	return len(src)
}

func psLineEnd(src []byte, i int) int {
	if n := bytes.IndexByte(src[i:], '\n'); n >= 0 {
		return i + n
	}
	return len(src)
}

var _ parser.Extractor = (*PowerShellExtractor)(nil)
