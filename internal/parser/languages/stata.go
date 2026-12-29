package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Stata. User-defined programs are
//
//	program define NAME
//	...
//	end
//
// Most follow a `capture program drop NAME` line, so that the file can run
// again. A name that is only dropped is kept as a variable marker. `local NAME`
// and `global NAME` are scalar/macro variables. Data load is `use "X"`
// and script inclusion is `do "X"`, `run "X"` or `include "X"`.
//
// A program is called by its name, as built-in commands are, so only calls of
// the programs in the same file are known here.
//
// Commands can be abbreviated: `cap prog drop NAME`, `pr de NAME`, `qui use X`.
const (
	stataPrefix  = `(?m)^[ \t]*(?:(?:cap(?:t|tu|tur|ture)?|qui(?:e|et|etl|etly)?|n(?:o|oi|ois|oisi|oisil|oisily)?)\b[ \t]*:?[ \t]*)*`
	stataProgram = `pr(?:o|og|ogr|ogra|ogram)?[ \t]+`
	stataFile    = "(?:`?" + `"([^"\n]+)"|([^"\s,{][^"\s,]*))`
	// A condition ends where a value is followed by a word instead of an operator.
	stataIf = `(?:if\b(?:"[^"\n]*"|[^"\n])*?(?:"[^"\n]*"|[\w)'\]])[ \t]+)?`
	// Commands that run the one after their colon, as in `simulate b=r(b): NAME`.
	stataPrefixCommand = `(?:(?:by|bys|byso|bysor|bysort|svy|xi|simulate|bootstrap|bs|jackknife|permute|statsby|rolling|mi[ \t]+est\w*|version|frame)\b[^:"\n]*:[ \t]*)*`
)

var (
	stataProgDefRe  = regexp.MustCompile(stataPrefix + stataProgram + `(de(?:f|fi|fin|fine)?[ \t]+)?(\w+)`)
	stataProgDropRe = regexp.MustCompile(stataPrefix + stataProgram + `drop[ \t]+(\w+)`)
	stataLocalRe    = regexp.MustCompile(`(?m)^\s*local\s+(\w+)`)
	stataGlobalRe   = regexp.MustCompile(`(?m)^\s*global\s+(\w+)`)
	stataUseRe      = regexp.MustCompile(stataPrefix + `use[ \t]+(?:[^"\n]*?\busing[ \t]+)?` + stataFile)
	stataDoRe       = regexp.MustCompile(stataPrefix + `(?:do|run|include)[ \t]+` + stataFile)
	stataCommandRe  = regexp.MustCompile(stataPrefix + `(?:else[ \t]+)?` + stataIf + stataPrefixCommand + `(\w+)`)
	stataEndRe      = regexp.MustCompile(`(?m)^[ \t]*end(?:[ \t\r;]|$)`)
)

// stataWithoutComments returns src with a space for each byte of a comment, so
// that positions stay as they are. The end of a line inside a comment or after
// `///` does not end the command, and becomes a space as well.
func stataWithoutComments(src []byte) []byte {
	out := append([]byte(nil), src...)
	depth := 0                   // of /* */, which can be nested
	quoted, start := false, true // in "...", and at the start of a line
	for i := 0; i < len(src); i++ {
		c := src[i]
		next := byte(0)
		if i+1 < len(src) {
			next = src[i+1]
		}
		switch {
		case !quoted && c == '/' && next == '*' || depth > 0 && c == '*' && next == '/':
			if c == '/' {
				depth++
			} else {
				depth--
			}
			out[i], out[i+1] = ' ', ' '
			i++
		case depth > 0:
			out[i] = ' '
		case c == '\n':
			quoted, start = false, true
		case c == '"':
			quoted, start = !quoted, false
		case start && c == '*', !quoted && c == '/' && next == '/' && (i == 0 || src[i-1] <= ' '):
			continues := c == '/' && i+2 < len(src) && src[i+2] == '/'
			for ; i < len(src) && src[i] != '\n'; i++ {
				out[i] = ' '
			}
			if continues && i < len(src) {
				out[i] = ' '
			} else {
				i--
			}
		case c != ' ' && c != '\t':
			start = false
		}
	}
	return out
}

// StataExtractor extracts Stata source using regex.
type StataExtractor struct{}

func NewStataExtractor() *StataExtractor { return &StataExtractor{} }

func (e *StataExtractor) Language() string     { return "stata" }
func (e *StataExtractor) Extensions() []string { return []string{".do", ".ado"} }

func (e *StataExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "stata",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "stata",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	code := stataWithoutComments(src)
	starts := lineStartOffsets(src)
	programs := make(map[string]bool)
	for _, m := range stataProgDefRe.FindAllSubmatchIndex(code, -1) {
		name := string(code[m[4]:m[5]])
		if m[2] < 0 && isStataProgramSubcommand(name) {
			continue
		}
		line := lineForOffset(starts, m[4])
		end := line
		// Stata reads the lines of a program up to the first `end`, also if that is
		// the one of a `mata` or `python` block.
		if at := stataEndRe.FindIndex(code[m[5]:]); at != nil {
			end = lineForOffset(starts, m[5]+at[1]-1)
		}
		add(name, graph.KindFunction, line, end)
		programs[name] = true
	}
	for _, m := range stataProgDropRe.FindAllSubmatchIndex(code, -1) {
		if name := string(code[m[2]:m[3]]); name != "_all" && name != "_allado" {
			line := lineForOffset(starts, m[2])
			add(name, graph.KindVariable, line, line)
		}
	}
	for _, re := range []*regexp.Regexp{stataLocalRe, stataGlobalRe} {
		for _, m := range re.FindAllSubmatchIndex(code, -1) {
			line := lineForOffset(starts, m[2])
			add(string(code[m[2]:m[3]]), graph.KindVariable, line, line)
		}
	}

	for _, re := range []*regexp.Regexp{stataUseRe, stataDoRe} {
		for _, m := range re.FindAllSubmatchIndex(code, -1) {
			at, end := m[2], m[3]
			if at < 0 {
				at, end = m[4], m[5]
			}
			mod := string(code[at:end])
			if strings.Contains(mod, "`") {
				// The name comes from a macro.
				continue
			}
			result.Edges = append(result.Edges, &graph.Edge{
				From: fileNode.ID, To: "unresolved::import::" + mod,
				Kind: graph.EdgeImports, FilePath: filePath, Line: lineForOffset(starts, at),
			})
		}
	}

	funcRanges := buildFuncRanges(result)
	for _, m := range stataCommandRe.FindAllSubmatchIndex(code, -1) {
		name := string(code[m[2]:m[3]])
		if !programs[name] || m[3] < len(code) && code[m[3]] == '(' {
			continue
		}
		line := lineForOffset(starts, m[2])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || strings.HasSuffix(callerID, "::"+name) {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// isStataProgramSubcommand reports whether `program NAME` manages programs
// instead of defining one.
func isStataProgramSubcommand(name string) bool {
	switch name {
	case "drop", "dir", "di", "list", "lis", "li", "l":
		return true
	}
	return false
}

var _ parser.Extractor = (*StataExtractor)(nil)
