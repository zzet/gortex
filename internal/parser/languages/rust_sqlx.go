package languages

import (
	"bytes"
	"strconv"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/sql"
)

func rustHasSQLx(src []byte) bool {
	return bytes.Contains(src, []byte("sqlx")) && (bytes.Contains(src, []byte("query")) || bytes.Contains(src, []byte("raw_sql")))
}

// Collect the existing Rust query captures, not a second walk of the file.
// A macro's SQL argument is in its token tree; a function's is in arguments,
// including when a turbofish wraps the callee.
type rustSQLxQueries struct {
	calls []*sitter.Node
}

func (q *rustSQLxQueries) capture(m parser.QueryResult) {
	if inv := m.Captures["minvoke.expr"]; inv != nil {
		q.calls = append(q.calls, inv.Node)
		return
	}
	for _, key := range []string{"callp.expr", "callgp.expr", "call.expr", "callg.expr"} {
		if call := m.Captures[key]; call != nil {
			q.calls = append(q.calls, call.Node)
			return
		}
	}
}

func (q *rustSQLxQueries) emit(ranges []funcRange, file string, src []byte, result *parser.ExtractionResult) {
	if len(q.calls) == 0 {
		return
	}
	imports := rustSQLxImports(result.Edges)
	for _, call := range q.calls {
		literal := rustSQLxLiteral(call, imports, src)
		if literal == nil {
			continue
		}
		query := rustSQLxText(literal, src)
		if !bytes.Contains(query, []byte(".")) || !bytes.Contains(query, []byte("(")) {
			continue
		}
		caller := findEnclosingFunc(ranges, int(call.StartPoint().Row)+1)
		if caller == "" {
			caller = file
		}
		emitSQLxInvocations(query, int(literal.StartPoint().Row)+1, caller, file, result)
	}
}

// Only explicit sqlx imports make a bare query/query! a SQLx call. A glob,
// an identically named method or another crate's query is not evidence.
func rustSQLxImports(edges []*graph.Edge) map[string]string {
	var imports map[string]string
	for _, edge := range edges {
		if edge.Kind != graph.EdgeImports || edge.Meta["rust_use_non_root"] == true {
			continue
		}
		path, _ := edge.Meta["rust_source_use_path"].(string)
		rest, ok := strings.CutPrefix(strings.TrimPrefix(path, "::"), "sqlx::")
		if !ok {
			continue
		}
		for _, item := range rustSplitTopLevel(strings.Trim(rest, "{}"), ',') {
			name, alias, renamed := strings.Cut(item, " as ")
			if !renamed {
				alias = name
			}
			if imports == nil {
				imports = make(map[string]string)
			}
			imports[alias] = name
		}
	}
	return imports
}

func rustSQLxLiteral(call *sitter.Node, imports map[string]string, src []byte) *sitter.Node {
	macro := call.Type() == "macro_invocation"
	var fn *sitter.Node
	if macro {
		fn = call.ChildByFieldName("macro")
	} else {
		fn = call.ChildByFieldName("function")
		if fn != nil && fn.Type() == "generic_function" {
			fn = fn.ChildByFieldName("function")
		}
	}
	if fn == nil {
		return nil
	}
	path := fn.Content(src)
	name, qualified := strings.CutPrefix(strings.TrimPrefix(path, "::"), "sqlx::")
	if !qualified {
		name = imports[path]
		if name == "" || findEnclosingRustContainer(call, "mod_item") != nil || (!macro && rustCallHasLocalBinding(call, path, src)) {
			return nil
		}
	}
	var args *sitter.Node
	skipType := false
	if macro {
		switch name {
		case "query_as", "query_as_unchecked":
			skipType = true
		case "query", "query_unchecked", "query_scalar", "query_scalar_unchecked":
		default:
			return nil
		}
		args = childOfTypeRust(call, "token_tree")
	} else {
		switch name {
		case "query", "query_as", "query_scalar", "query_with", "query_as_with", "query_scalar_with", "raw_sql":
		default:
			return nil
		}
		args = call.ChildByFieldName("arguments")
	}
	if args == nil {
		return nil
	}
	// Never scan bound arguments: they are data, not query text.
	for i := 1; i < int(args.ChildCount())-1; i++ {
		arg := args.Child(i)
		if skipType {
			skipType = arg.Type() != ","
			continue
		}
		switch arg.Type() {
		case "line_comment", "block_comment":
			continue
		case "string_literal", "raw_string_literal":
			return arg
		}
		break
	}
	return nil
}

func rustSQLxText(literal *sitter.Node, src []byte) []byte {
	text := src[literal.StartByte():literal.EndByte()]
	start, end := bytes.IndexByte(text, '"'), bytes.LastIndexByte(text, '"')
	if start < 0 || start >= end {
		return nil
	}
	if literal.Type() == "raw_string_literal" || !bytes.Contains(text, []byte(`\`)) {
		return text[start+1 : end]
	}
	// Rust also permits physical newlines in an ordinary quoted string.
	quoted := strings.ReplaceAll(string(text), "\n", `\n`)
	decoded, err := strconv.Unquote(quoted)
	if err != nil {
		return nil
	}
	return []byte(decoded)
}

var sqlxLanguage = sync.OnceValue(sql.GetLanguage)

// Use SQL's own grammar and declaration name extraction. In particular,
// INSERT INTO schema.table(cols), strings and comments are not invocations.
func emitSQLxInvocations(query []byte, line int, caller, file string, result *parser.ExtractionResult) {
	tree, err := parser.ParseFile(maskSQLDollarQuotedBodies(query), sqlxLanguage())
	if err != nil {
		return
	}
	defer tree.Close()
	var visit func(*sitter.Node, int)
	visit = func(n *sitter.Node, depth int) {
		if depth > maxDDLWalkDepth {
			return
		}
		if n.Type() == "invocation" {
			obj := findObject(n, query)
			if obj.Schema != "" && obj.Name != "" {
				result.Edges = append(result.Edges, &graph.Edge{
					From: caller, To: graph.SQLFunctionPlaceholder(obj.Schema, obj.Name), Kind: graph.EdgeCalls,
					FilePath: file, Line: line + int(n.StartPoint().Row), Origin: graph.OriginASTInferred,
					Meta: map[string]any{"via": sqlCallsiteVia, "sql_schema": obj.Schema, "sql_function": obj.Name},
				})
			}
		}
		for child := range n.NamedChildren() {
			visit(child, depth+1)
		}
	}
	visit(tree.RootNode(), 0)
}
