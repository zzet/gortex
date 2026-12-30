package languages

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Fortran covers the fixed-form and free-form dialects alike. The
// unit of code is `subroutine`, `function`, `module`, `submodule`,
// `program`, and `type`. Imports are `use Module [, only: name]`; calls
// come through `call name(...)` for subroutines or via expression context
// for functions — we only catch the `call` form reliably, and not the
// type-bound `call object%name(...)`.
//
// The patterns match a whole statement, as fortranStatements returns it.
const (
	fortranTypeSpec = `(?:integer|real|logical|complex|character|byte|double\s*precision|double\s*complex|type|class)` +
		`(?:\s*\*\s*\d+|\s*\*?\s*\((?:[^()]|\((?:[^()]|\([^()]*\))*\))*\))?`
	fortranPrefix = `(?i)^(?:(?:pure|impure|simple|elemental|recursive|non_recursive|module|attributes\s*\([^()]*\)|` +
		fortranTypeSpec + `)\s*|\w+\s+)*` // or a macro
)

var (
	fortranSubRe  = regexp.MustCompile(fortranPrefix + `subroutine\s+(\w+)\s*(?:\(.*|bind\b.*)?$`)
	fortranFnRe   = regexp.MustCompile(fortranPrefix + `function\s+(\w+)\s*\(`)
	fortranProcRe = regexp.MustCompile(`(?i)^module\s+procedure\s+(\w+)$`)
	fortranModRe  = regexp.MustCompile(`(?i)^module\s+(\w+)$`)
	fortranSmodRe = regexp.MustCompile(`(?i)^submodule\s*\(\s*(\w+)(?:\s*:\s*\w+)?\s*\)\s*(\w+)$`)
	fortranProgRe = regexp.MustCompile(`(?i)^program\s+(\w+)$`)
	fortranDataRe = regexp.MustCompile(`(?i)^block\s*data(?:\s+\w+)?$`)
	fortranTypeRe = regexp.MustCompile(`(?i)^type(?:(?:\s*,[^:]*)?\s*::\s*|\s+)(\w+)\s*(?:\((.*)\))?$`)
	fortranIntfRe = regexp.MustCompile(`(?i)^(?:abstract\s+)?interface(?:\s+\w+(?:\s*\(.*\))?)?$`)
	fortranEndRe  = regexp.MustCompile(`(?i)^end(?:\s*(subroutine|function|procedure|module|submodule|program|block\s*data|type|interface)(?:\s+\w.*)?)?$`)
	fortranUseRe  = regexp.MustCompile(`(?i)^use(?:\s*,\s*\w+\s*::\s*|\s*::\s*|\s+)(\w+)\s*(?:,.*)?$`)
	fortranCallRe = regexp.MustCompile(`(?i)(?:^|\)\s*)call\s+(\w+)\s*(?:\(|$)`)
)

// FortranExtractor extracts Fortran source using regex.
type FortranExtractor struct{}

func NewFortranExtractor() *FortranExtractor { return &FortranExtractor{} }

func (e *FortranExtractor) Language() string { return "fortran" }
func (e *FortranExtractor) Extensions() []string {
	return []string{".f", ".F", ".for", ".FOR", ".ftn", ".f90", ".F90", ".f95", ".F95", ".f03", ".F03", ".f08", ".F08"}
}

// fortranStatement is one statement without its label, comments and the text
// of its strings. Continuation lines are joined.
type fortranStatement struct {
	text      string
	line, end int
}

// fortranFixedForm reports whether the compiler reads the file in fixed form:
// column 1 marks a comment and column 6 a continuation line.
func fortranFixedForm(filePath string) bool {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".f", ".for", ".ftn":
		return true
	}
	return false
}

// fortranCard returns the columns of a line that the compiler reads in fixed
// form. The ones from 73 on often hold a sequence number.
func fortranCard(line string) string {
	column := 0
	for i := 0; i < len(line); i++ {
		if column++; line[i] == '\t' && column < 6 {
			column = 6
		}
		if column > 72 {
			return line[:i]
		}
	}
	return line
}

func fortranStatements(lines []string, fixed bool) []fortranStatement {
	var out []fortranStatement
	var text strings.Builder
	var quote byte
	start, last := 0, 0
	flush := func() {
		for _, part := range strings.Split(text.String(), ";") {
			// A label can be in front.
			if part = strings.TrimSpace(strings.TrimLeft(part, " \t0123456789")); part != "" {
				out = append(out, fortranStatement{text: part, line: start, end: last})
			}
		}
		text.Reset()
		quote = 0
	}
	continues, full := false, false // full: the line before has text up to column 72
	for i, line := range lines {
		if fixed {
			line = fortranCard(line)
		}
		line = strings.TrimRight(line, " \t\r")
		body := strings.TrimLeft(line, " \t")
		if body == "" || body[0] == '#' {
			continue
		}
		splits := false // a continuation line can go on in the middle of a word
		if fixed {
			splits = full
			if line[0] == 'c' || line[0] == 'C' || line[0] == '*' {
				continue
			}
			switch {
			case len(line) > 5 && strings.TrimSpace(line[:5]) == "" && !strings.Contains(line[:5], "\t") &&
				line[5] != ' ' && line[5] != '\t' && line[5] != '0':
				continues = text.Len() > 0
				body = line[6:]
			case line[0] == '\t' && len(line) > 1 && line[1] >= '1' && line[1] <= '9':
				continues = text.Len() > 0
				body = line[2:]
			case body[0] == '!':
				continue
			}
		} else if body[0] == '!' {
			// A comment line can be between the lines of a statement.
			continue
		} else if continues && body[0] == '&' {
			body, splits = body[1:], true
		}
		if !continues {
			flush()
			start = i + 1
		} else if quote == 0 && !splits {
			text.WriteByte(' ')
		}
		last, full = i+1, len(line) >= 72
		continues = !fixed && strings.HasSuffix(body, "&")
		for k := 0; k < len(body); k++ {
			c := body[k]
			if quote != 0 {
				if c == quote {
					quote = 0
					text.WriteByte(c)
				}
				continue
			}
			if c == '!' {
				// `& ! comment` continues as well.
				continues = !fixed && strings.HasSuffix(strings.TrimRight(body[:k], " \t"), "&")
				break
			}
			if c == '\'' || c == '"' {
				quote = c
			}
			if c != '&' {
				text.WriteByte(c)
			}
		}
	}
	flush()
	return out
}

// fortranScope is a block that `end` closes. For a derived type and an
// interface that is only `end type` and `end interface`.
type fortranScope struct {
	kind     string
	node     *graph.Node // nil for an interface and `block data`
	contains bool        // after the `contains` statement
}

func (s *fortranScope) isProcedure() bool {
	return s.kind == "subroutine" || s.kind == "function" || s.kind == "procedure" || s.kind == "program"
}

func (e *FortranExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "fortran",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	var stack []*fortranScope
	var defined, declared []*graph.Node
	top := func() *fortranScope {
		if len(stack) == 0 {
			return nil
		}
		return stack[len(stack)-1]
	}
	// closeTo closes the scopes from index i on.
	closeTo := func(i, line int) {
		for _, scope := range stack[i:] {
			if scope.node != nil {
				scope.node.EndLine = max(line, scope.node.StartLine)
			}
		}
		stack = stack[:i]
	}
	open := func(kind, name string, nodeKind graph.NodeKind, line int) {
		if scope := top(); scope != nil && scope.isProcedure() && !scope.contains && kind != "type" && kind != "interface" {
			// A procedure is inside another one only after `contains`. Without
			// it the header is there twice, for `#ifdef` and `#else`, or the
			// end is missing.
			if kind == scope.kind && strings.EqualFold(name, scope.node.Name) {
				return
			}
			closeTo(len(stack)-1, line-1)
		}
		scope := &fortranScope{kind: kind}
		if name != "" {
			var meta map[string]any
			if kind != "type" {
				meta = map[string]any{"fortran_kind": kind}
			}
			scope.node = &graph.Node{
				ID: filePath + "::" + name, Kind: nodeKind, Name: name,
				FilePath: filePath, StartLine: line, EndLine: line,
				Language: "fortran",
				Meta:     meta,
			}
			if parent := top(); parent != nil && parent.kind == "interface" {
				declared = append(declared, scope.node)
			} else if id, ok := disambiguateID(seen, scope.node.ID, line); ok {
				scope.node.ID = id
				defined = append(defined, scope.node)
			}
		}
		stack = append(stack, scope)
	}

	for _, stmt := range fortranStatements(lines, fortranFixedForm(filePath)) {
		text := stmt.text
		if m := fortranEndRe.FindStringSubmatch(text); m != nil {
			kind := strings.ToLower(strings.Join(strings.Fields(m[1]), ""))
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].kind == kind || kind == "" && stack[i].kind != "type" && stack[i].kind != "interface" {
					closeTo(i, stmt.end)
					break
				}
			}
			continue
		}
		inInterface := top() != nil && top().kind == "interface"
		switch {
		case strings.EqualFold(text, "contains"):
			if scope := top(); scope != nil {
				scope.contains = true
			}
			continue
		case fortranIntfRe.MatchString(text):
			open("interface", "", "", stmt.line)
			continue
		case fortranDataRe.MatchString(text):
			open("blockdata", "", "", stmt.line)
			continue
		}
		if m := fortranProcRe.FindStringSubmatch(text); m != nil {
			// In an interface it only names a procedure.
			if !inInterface {
				open("procedure", m[1], graph.KindFunction, stmt.line)
			}
		} else if m := fortranModRe.FindStringSubmatch(text); m != nil {
			open("module", m[1], graph.KindType, stmt.line)
		} else if m := fortranSmodRe.FindStringSubmatch(text); m != nil {
			open("submodule", m[2], graph.KindType, stmt.line)
			result.Edges = append(result.Edges, fortranImport(fileNode, m[1], stmt.line))
		} else if m := fortranProgRe.FindStringSubmatch(text); m != nil {
			open("program", m[1], graph.KindFunction, stmt.line)
		} else if m := fortranSubRe.FindStringSubmatch(text); m != nil {
			open("subroutine", m[1], graph.KindFunction, stmt.line)
		} else if m := fortranFnRe.FindStringSubmatch(text); m != nil {
			open("function", m[1], graph.KindFunction, stmt.line)
		} else if m := fortranTypeRe.FindStringSubmatch(text); m != nil {
			// `type is (integer)` is a case of `select type`.
			if !strings.EqualFold(m[1], "is") || m[2] == "" {
				open("type", m[1], graph.KindType, stmt.line)
			}
		} else if m := fortranUseRe.FindStringSubmatch(text); m != nil {
			result.Edges = append(result.Edges, fortranImport(fileNode, m[1], stmt.line))
		} else if m := fortranCallRe.FindStringSubmatch(text); m != nil {
			scope := top()
			if scope == nil || !scope.isProcedure() || strings.EqualFold(scope.node.Name, m[1]) {
				continue
			}
			result.Edges = append(result.Edges, &graph.Edge{
				From: scope.node.ID, To: "unresolved::" + m[1],
				Kind: graph.EdgeCalls, FilePath: filePath, Line: stmt.line,
			})
		}
	}
	closeTo(0, len(lines))

	// A definition goes before a declaration in an interface.
	for _, node := range declared {
		if !seen[node.ID] {
			seen[node.ID] = true
			defined = append(defined, node)
		}
	}
	for _, node := range defined {
		result.Nodes = append(result.Nodes, node)
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: node.ID, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: node.StartLine,
		})
	}
	return result, nil
}

func fortranImport(fileNode *graph.Node, module string, line int) *graph.Edge {
	return &graph.Edge{
		From: fileNode.ID, To: "unresolved::import::" + module,
		Kind: graph.EdgeImports, FilePath: fileNode.FilePath, Line: line,
	}
}

var _ parser.Extractor = (*FortranExtractor)(nil)
