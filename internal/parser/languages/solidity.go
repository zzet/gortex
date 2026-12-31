package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Solidity is the dominant smart-contract language for the EVM. Its
// top-level constructs are `contract`, `library`, `interface`,
// `abstract contract`; each holding functions, modifiers, events,
// state variables, and struct / enum definitions. Imports resolve
// to file paths (`./X.sol`) or named symbols
// (`import {IERC20} from "./IERC20.sol"`).
//
// The indentation is matched with [ \t], not \s: \s also takes the line breaks
// of blank lines before a declaration, which would move its start line up.
var (
	solContractRe = regexp.MustCompile(`(?m)^[ \t]*(abstract\s+contract|contract|library|interface)\s+(\w+)`)
	solFuncRe     = regexp.MustCompile(`(?m)^[ \t]*function\s+(\w+)\s*\(`)
	solModifierRe = regexp.MustCompile(`(?m)^[ \t]*modifier\s+(\w+)\s*\(?`)
	solEventRe    = regexp.MustCompile(`(?m)^[ \t]*event\s+(\w+)\s*\(`)
	solStructRe   = regexp.MustCompile(`(?m)^[ \t]*struct\s+(\w+)\s*\{`)
	solEnumRe     = regexp.MustCompile(`(?m)^[ \t]*enum\s+(\w+)\s*\{`)
	solImportRe   = regexp.MustCompile(`(?m)^[ \t]*import\s+(?:\{[^}]*\}\s+from\s+)?["']([^"']+)["']`)
	solVarRe      = regexp.MustCompile(`(?m)^\s+(?:public|private|internal|external)?\s*(\w+(?:\[\])?)\s+(?:public\s+|private\s+|internal\s+|constant\s+|immutable\s+)*(\w+)\s*(?:=|;)`)
	solCallRe     = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*\(`)

	// Sized types: int, uint and bytes, with or without a width. A name that
	// only starts like one, such as interestRate, is an ordinary identifier.
	solSizedTypeRe = regexp.MustCompile(`^(u?int|bytes)[0-9]*$`)
)

// SolidityExtractor extracts Solidity source using regex.
type SolidityExtractor struct{}

func NewSolidityExtractor() *SolidityExtractor { return &SolidityExtractor{} }

func (e *SolidityExtractor) Language() string     { return "solidity" }
func (e *SolidityExtractor) Extensions() []string { return []string{".sol"} }

func (e *SolidityExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "solidity",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int, meta map[string]any) {
		if name == "" || isSolidityKeyword(name) {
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
			Language: "solidity",
			Meta:     meta,
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	for _, m := range solContractRe.FindAllSubmatchIndex(src, -1) {
		keyword := strings.TrimSpace(string(src[m[2]:m[3]]))
		name := string(src[m[4]:m[5]])
		line := lineAt(src, m[0])
		end := findBlockEnd(lines, line)
		kind := graph.KindType
		if strings.Contains(keyword, "interface") {
			kind = graph.KindInterface
		}
		add(name, kind, line, end, map[string]any{"sol_kind": keyword})
	}

	for _, m := range solFuncRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findBlockEnd(lines, line)
		add(name, graph.KindMethod, line, end, nil)
	}
	for _, m := range solModifierRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findBlockEnd(lines, line)
		add(name, graph.KindMethod, line, end, map[string]any{"sol_kind": "modifier"})
	}
	for _, m := range solEventRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindMethod, line, line, map[string]any{"sol_kind": "event"})
	}
	for _, m := range solStructRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findBlockEnd(lines, line)
		add(name, graph.KindType, line, end, map[string]any{"sol_kind": "struct"})
	}
	for _, m := range solEnumRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findBlockEnd(lines, line)
		add(name, graph.KindType, line, end, map[string]any{"sol_kind": "enum"})
	}
	for _, m := range solVarRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[4]:m[5]])
		if isSolidityType(strings.ToLower(name)) {
			continue
		}
		line := lineAt(src, m[0])
		add(name, graph.KindVariable, line, line, nil)
	}

	for _, m := range solImportRe.FindAllSubmatchIndex(src, -1) {
		path := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + path,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	for _, m := range solCallRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isSolidityKeyword(name) || isSolidityType(strings.ToLower(name)) {
			continue
		}
		line := lineAt(src, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" || strings.HasSuffix(callerID, "::"+name) {
			continue
		}
		edge := &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		}
		if owner := solidityCallOwner(src, m[2]); owner != "" {
			edge.Meta = map[string]any{"receiver_name": owner}
		}
		result.Edges = append(result.Edges, edge)
	}

	return result, nil
}

// solidityCallOwner returns the library or contract that a call names in front
// of the function at start, such as Bytes in `Bytes.slice(...)`. Those names
// start with a capital letter, and variables do not.
func solidityCallOwner(src []byte, start int) string {
	if start == 0 || src[start-1] != '.' {
		return ""
	}
	end := start - 1
	begin := end
	for begin > 0 && (src[begin-1] == '_' || src[begin-1] == '$' ||
		'0' <= src[begin-1] && src[begin-1] <= '9' ||
		'a' <= src[begin-1] && src[begin-1] <= 'z' || 'A' <= src[begin-1] && src[begin-1] <= 'Z') {
		begin--
	}
	owner := string(src[begin:end])
	if owner == "" || !isUpperASCII(owner[0]) || begin > 0 && src[begin-1] == '.' {
		return ""
	}
	return owner
}

func isSolidityKeyword(s string) bool {
	switch s {
	case "if", "else", "for", "while", "do", "break", "continue", "return",
		"function", "modifier", "event", "struct", "enum", "contract",
		"library", "interface", "abstract", "pragma", "import", "using",
		"new", "delete", "emit", "payable", "view", "pure", "public",
		"private", "internal", "external", "memory", "storage", "calldata",
		"require", "assert", "revert", "assembly", "true", "false", "null",
		"returns", "override", "catch", "type":
		return true
	}
	return false
}

func isSolidityType(s string) bool {
	switch s {
	case "address", "bool", "string", "byte", "mapping":
		return true
	}
	return solSizedTypeRe.MatchString(s)
}

var _ parser.Extractor = (*SolidityExtractor)(nil)

// SolidityImports returns the import specifiers of a Solidity file as they are written.
func SolidityImports(src []byte) []string {
	var specifiers []string
	for _, m := range solImportRe.FindAllSubmatch(src, -1) {
		specifiers = append(specifiers, string(m[1]))
	}
	return specifiers
}
