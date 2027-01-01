package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// SAS — a mix of data-step and macro language. Case-insensitive
// keywords. The building blocks:
//   - DATA <name>;  ... RUN;                (dataset — variable)
//   - PROC <name> ...;  ... RUN;            (procedure call — function)
//   - %MACRO <name>(args);  ... %MEND <name>; (macro — function)
//
// Imports arrive through `%INCLUDE 'file';` and `LIBNAME ref '/path';`.
var (
	sasDataRe     = regexp.MustCompile(`(?im)^[ \t]*data\s+([\w.]+)`)
	sasProcRe     = regexp.MustCompile(`(?im)^[ \t]*proc\s+(\w+)`)
	sasMacroRe    = regexp.MustCompile(`(?im)^[ \t]*%macro\s+(\w+)`)
	sasIncludeRe  = regexp.MustCompile(`(?im)^[ \t]*%include\s+['"]?([^'";\s]+)`)
	sasLibnameRe  = regexp.MustCompile(`(?im)^[ \t]*libname\s+(\w+)`)
	sasFunctionRe = regexp.MustCompile(`(?i)(\bcall\s+)?\b(\w+)\s*$`)
	sasCallRe     = regexp.MustCompile(`%(\w+)\s*[(;]`)
)

// SASExtractor extracts SAS source using regex.
type SASExtractor struct{}

func NewSASExtractor() *SASExtractor { return &SASExtractor{} }

func (e *SASExtractor) Language() string     { return "sas" }
func (e *SASExtractor) Extensions() []string { return []string{".sas"} }

func (e *SASExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	src, code := sasBlankText(src)
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "sas",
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
			Language: "sas",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	for _, m := range sasDataRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findKeywordBlockEnd(lines, line, "run;", "run ;")
		add(name, graph.KindVariable, line, end)
	}
	for _, m := range sasProcRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findKeywordBlockEnd(lines, line, "run;", "run ;", "quit;")
		add(name, graph.KindFunction, line, end)
	}
	for _, m := range sasMacroRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findKeywordBlockEnd(lines, line, "%mend")
		add(name, graph.KindFunction, line, end)
	}

	for _, m := range sasIncludeRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	for _, m := range sasLibnameRe.FindAllSubmatchIndex(src, -1) {
		mod := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	for _, m := range sasCallRe.FindAllSubmatchIndex(code, -1) {
		name := string(src[m[2]:m[3]])
		if isSASMacroKeyword(name) {
			continue
		}
		line := lineAt(src, m[0])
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

// sasBlankText returns src with comments replaced by spaces, line breaks kept:
// `/* ... */` anywhere outside a string, `* ... ;` where a statement can
// start, and `%* ... ;`. A string is only followed to the end of its line, so
// that a lone apostrophe in data lines does not swallow the rest of the file.
//
// code is the same text without the content of single-quoted strings, where SAS
// calls no macro, unless it runs the string: `call execute('%name(' || x || ')')`.
// A quote marked as text, as in `%str(%'%name%')`, opens none.
func sasBlankText(src []byte) (out, code []byte) {
	out = append(out, src...)
	var literals [][2]int
	blankTo := func(i int, end string) int {
		stop := len(src)
		if n := bytes.Index(src[i:], []byte(end)); n >= 0 {
			stop = i + n + len(end)
		}
		for ; i < stop; i++ {
			if src[i] != '\n' && src[i] != '\r' {
				out[i] = ' '
			}
		}
		return stop
	}
	statementStart := true
	var runs []bool // for every open `(`: is a string in it run as code?
	for i := 0; i < len(src); {
		switch c := src[i]; {
		case bytes.HasPrefix(src[i:], []byte("/*")):
			i += 2
			out[i-2], out[i-1] = ' ', ' '
			i = blankTo(i, "*/")
			continue
		case c == '*' && statementStart, bytes.HasPrefix(src[i:], []byte("%*")):
			i = blankTo(i, ";")
			statementStart = true
			continue
		case (c == '\'' || c == '"') && i > 0 && src[i-1] == '%':
			statementStart = false
		case c == '\'' || c == '"':
			open := i
			for i++; i < len(src) && src[i] != c && src[i] != '\n'; i++ {
			}
			if c == '\'' && i < len(src) && src[i] == c && (len(runs) == 0 || !runs[len(runs)-1]) {
				literals = append(literals, [2]int{open + 1, i})
			}
			statementStart = false
		case c == '(':
			runs = append(runs, sasRunsText(out[:i], len(runs) > 0 && runs[len(runs)-1]))
			statementStart = false
		case c == ')':
			if len(runs) > 0 {
				runs = runs[:len(runs)-1]
			}
			statementStart = false
		case c == ';':
			runs = runs[:0]
			statementStart = true
		case c != ' ' && c != '\t' && c != '\r' && c != '\n':
			statementStart = false
		}
		i++
	}
	code = append(code, out...)
	for _, l := range literals {
		for i := l[0]; i < l[1]; i++ {
			code[i] = ' '
		}
	}
	return out, code
}

// sasRunsText reports whether SAS runs the strings in a `(` that follows before,
// macro calls included: those of CALL EXECUTE, DOSUBL and RESOLVE. inside tells
// that of the `(` around it, whose string can be built in parentheses or with
// the functions that join and trim text.
func sasRunsText(before []byte, inside bool) bool {
	m := sasFunctionRe.FindSubmatch(before[max(0, len(before)-200):])
	if m == nil {
		return inside
	}
	switch strings.ToLower(string(m[2])) {
	case "execute":
		return len(m[1]) > 0
	case "dosubl", "resolve":
		return true
	case "cat", "cats", "catt", "catx", "compbl", "ifc", "left", "strip", "trim", "trimn", "nrstr", "str":
		return inside
	}
	return false
}

// isSASMacroKeyword reports whether %name is a statement or function of the
// macro language itself and not a macro of a program.
func isSASMacroKeyword(name string) bool {
	switch strings.ToLower(name) {
	case "abort", "by", "do", "else", "end", "eval", "global", "goto", "if",
		"include", "index", "length", "let", "local", "macro", "mend",
		"bquote", "nrbquote", "nrquote", "nrstr", "put", "qscan", "qsubstr",
		"qsysfunc", "quote", "qupcase", "return", "scan", "str", "substr",
		"superq", "symdel", "symexist", "symglobl", "symlocal", "syscall",
		"sysevalf", "sysexec", "sysfunc", "sysget", "sysmacexec",
		"sysmacexist", "sysmexecdepth", "sysmexecname", "sysmstoreclear",
		"sysprod", "then", "to", "unquote", "until", "upcase", "while":
		return true
	}
	return false
}

var _ parser.Extractor = (*SASExtractor)(nil)
