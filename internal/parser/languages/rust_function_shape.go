package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/rustparams"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// emitRustFunctionShape emits KindParam / EdgeParamOf / EdgeTypedAs /
// EdgeReturns / KindGenericParam for a Rust function_item or
// function_signature_item.
func emitRustFunctionShape(ownerID string, funcNode *sitter.Node, src []byte, filePath string, declLine int, result *parser.ExtractionResult) {
	if funcNode == nil {
		return
	}
	if params := funcNode.ChildByFieldName("parameters"); params != nil {
		emitRustParamNodes(ownerID, params, src, filePath, declLine, result)
	}
	if rt := rustReturnTypeRaw(funcNode, src); rt != "" {
		emitRustReturnEdges(ownerID, rt, filePath, declLine, result, rustEnclosingModulePath(funcNode, src))
	}
	emitRustGenericParamNodes(ownerID, funcNode, src, filePath, result)
	if body := funcNode.ChildByFieldName("body"); body != nil {
		emitRustAsyncSpawns(ownerID, body, src, filePath, result)
	}
}

// emitRustAsyncSpawns walks a Rust function body and emits
// EdgeSpawns for every `.await` postfix call and every tokio::spawn /
// tokio::task::spawn / tokio::spawn_blocking / async_std::task::spawn
// call. Mode is "async" for .await, "tokio" / "task" for the spawn
// helpers.
func emitRustAsyncSpawns(ownerID string, body *sitter.Node, src []byte, filePath string, result *parser.ExtractionResult) {
	if body == nil {
		return
	}
	seen := map[string]bool{}
	emit := func(target, mode string, line int) {
		if target == "" {
			return
		}
		key := mode + "\x00" + target
		if seen[key] {
			return
		}
		seen[key] = true
		meta := map[string]any{"mode": mode}
		if mode == "async" && strings.Contains(target, "::") {
			// An await is a summary, not independent dispatch evidence.
			// Keep the full path and suppress generic basename resolution.
			// The ordinary calls edge carries Rust scope resolution.
			meta["rust_path"] = target
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From:     ownerID,
			To:       "unresolved::" + target,
			Kind:     graph.EdgeSpawns,
			FilePath: filePath,
			Line:     line,
			Origin:   graph.OriginASTInferred,
			Meta:     meta,
		})
	}
	walkRustNodes(body, func(n *sitter.Node) bool {
		switch n.Type() {
		case "function_item", "closure_expression":
			// Don't descend into nested function or closure
			// bodies — their awaits belong to themselves.
			return false
		case "await_expression":
			// `expr.await` — the awaited value is the operand.
			// If it's a call_expression we extract the callee
			// name; otherwise we still emit a spawn edge to
			// "<unknown>" so the count is preserved.
			line := int(n.StartPoint().Row) + 1
			operand := n.NamedChild(0)
			if operand != nil && operand.Type() == "call_expression" {
				if name := rustCallTargetName(operand, src); name != "" {
					emit(name, "async", line)
				}
			} else if operand != nil {
				// `foo.await` — pick last segment of expression.
				if name := rustExprTailName(operand, src); name != "" {
					emit(name, "async", line)
				}
			}
		case "call_expression":
			fn := n.ChildByFieldName("function")
			if fn == nil {
				return true
			}
			if fn.Type() == "scoped_identifier" {
				path := strings.TrimSpace(fn.Content(src))
				switch path {
				case "tokio::spawn", "tokio::task::spawn":
					emit(path, "tokio", int(n.StartPoint().Row)+1)
				case "tokio::spawn_blocking", "tokio::task::spawn_blocking":
					emit(path, "blocking", int(n.StartPoint().Row)+1)
				case "async_std::task::spawn", "smol::spawn":
					emit(path, "task", int(n.StartPoint().Row)+1)
				}
			}
		}
		return true
	})
}

// walkRustNodes visits n and its named descendants in source order; a visit that
// returns false skips the descendants of that node.
func walkRustNodes(n *sitter.Node, visit func(*sitter.Node) bool) { n.WalkNamed(visit) }

func rustCallTargetName(call *sitter.Node, src []byte) string {
	fn := call.ChildByFieldName("function")
	if fn == nil {
		return ""
	}
	switch fn.Type() {
	case "identifier", "scoped_identifier":
		return strings.TrimSpace(fn.Content(src))
	case "field_expression":
		if f := fn.ChildByFieldName("field"); f != nil {
			return f.Content(src)
		}
	}
	return ""
}

func rustExprTailName(expr *sitter.Node, src []byte) string {
	switch expr.Type() {
	case "identifier":
		return expr.Content(src)
	case "field_expression":
		if f := expr.ChildByFieldName("field"); f != nil {
			return f.Content(src)
		}
	}
	return ""
}

func emitRustParamNodes(ownerID string, params *sitter.Node, src []byte, filePath string, declLine int, result *parser.ExtractionResult) {
	pos := 0
	for i, _nc := 0, int(params.NamedChildCount()); i < _nc; i++ {
		decl := params.NamedChild(i)
		pat, typ := rustparams.Binding(decl)
		if pat == nil || typ == nil {
			continue
		}
		name := rustParamName(pat, src)
		if name == "" || name == "_" {
			continue
		}
		typeRaw := typ.Content(src)
		paramID := ownerID + "#param:" + name + "@" + strconv.Itoa(pos)
		meta := map[string]any{"position": pos}
		scope := rustEnclosingModulePath(decl, src)
		if scope != "" {
			meta["scope_mod"] = scope
		}
		if typeRaw != "" {
			meta["type"] = typeRaw
		}
		startLine := int(decl.StartPoint().Row) + 1
		if startLine == 0 {
			startLine = declLine
		}
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: paramID, Kind: graph.KindParam, Name: name,
			FilePath: filePath, Language: "rust", Meta: meta,
			StartLine: startLine, StartColumn: int(decl.StartPoint().Column),
			EndLine: int(decl.EndPoint().Row) + 1, EndColumn: int(decl.EndPoint().Column),
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From:     paramID,
			To:       ownerID,
			Kind:     graph.EdgeParamOf,
			FilePath: filePath,
			Line:     startLine,
			Origin:   graph.OriginASTResolved,
		})
		emitRustTypeUseEdges(paramID, typeRaw, filePath, startLine, result, scope)
		pos++
	}
}

func rustParamName(pat *sitter.Node, src []byte) string {
	switch pat.Type() {
	case "identifier":
		return pat.Content(src)
	case "mutable_specifier":
		// Older grammar shapes; rare.
	}
	// Walk for identifier child (mut_pattern (identifier)).
	for i, _nc := 0, int(pat.NamedChildCount()); i < _nc; i++ {
		c := pat.NamedChild(i)
		if c != nil && c.Type() == "identifier" {
			return c.Content(src)
		}
	}
	return strings.TrimSpace(pat.Content(src))
}

func rustReturnTypeRaw(funcNode *sitter.Node, src []byte) string {
	if rt := funcNode.ChildByFieldName("return_type"); rt != nil {
		return strings.TrimSpace(rt.Content(src))
	}
	return ""
}

func emitRustReturnEdges(ownerID, returnText, filePath string, line int, result *parser.ExtractionResult, scope string) {
	if returnText == "" {
		return
	}
	// A tuple return names one type per slot, so each gets its own edge
	// at its own position.
	for i, ref := range rustCanonicalTypeRefs(returnText) {
		meta := map[string]any{"position": i}
		if ref.path != "" {
			meta["rust_type_path"] = ref.path
		}
		if scope != "" {
			meta["rust_scope_mod"] = scope
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From:     ownerID,
			To:       "unresolved::" + ref.name,
			Kind:     graph.EdgeReturns,
			FilePath: filePath,
			Line:     line,
			Origin:   graph.OriginASTInferred,
			Meta:     meta,
		})
	}
}

// emitRustTypeUseEdges emits an EdgeTypedAs from ownerID to the named
// type referenced by a `let x: Type = ...` binding annotation. typeText
// is the verbatim annotation source; it's canonicalized to its bare
// named form (references / generics / wrappers like Box<T>, Vec<T>,
// Option<T>, Arc<T>, Rc<T>, Result<T, _> stripped to the inner named
// type via canonicalizeRustTypeRef) and primitives are skipped, so the
// edge only fires for workspace-resolvable types. Mirrors the param /
// return function-shape emission so a type used only in a local binding
// is still visible to find_usages without a language server.
func emitRustTypeUseEdges(ownerID, typeText, filePath string, line int, result *parser.ExtractionResult, scope string) {
	if ownerID == "" || typeText == "" {
		return
	}
	for _, ref := range rustCanonicalTypeRefs(typeText) {
		edge := &graph.Edge{
			From:     ownerID,
			To:       "unresolved::" + ref.name,
			Kind:     graph.EdgeTypedAs,
			FilePath: filePath,
			Line:     line,
			Origin:   graph.OriginASTInferred,
		}
		if ref.path != "" || scope != "" {
			meta := make(map[string]any, 2)
			if ref.path != "" {
				meta["rust_type_path"] = ref.path
			}
			if scope != "" {
				meta["rust_scope_mod"] = scope
			}
			edge.Meta = meta
		}
		result.Edges = append(result.Edges, edge)
	}
}

func emitRustGenericParamNodes(ownerID string, funcNode *sitter.Node, src []byte, filePath string, result *parser.ExtractionResult) {
	index := 0
	visitRustTypeParams(funcNode, src, func(decl *sitter.Node, tp map[string]string) {
		name := tp["name"]
		start, end := decl.StartPoint(), decl.EndPoint()
		line := int(start.Row) + 1
		gpID := ownerID + "#tparam:" + name
		// Declaration order, so consumers can align a type's
		// arguments with these parameters without guessing.
		meta := map[string]any{"rust_tparam_index": index}
		index++
		if b := tp["bound"]; b != "" {
			meta["bound"] = b
		}
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: gpID, Kind: graph.KindGenericParam, Name: name,
			FilePath: filePath, Language: "rust", Meta: meta,
			StartLine: line, StartColumn: int(start.Column),
			EndLine: int(end.Row) + 1, EndColumn: int(end.Column),
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From:     gpID,
			To:       ownerID,
			Kind:     graph.EdgeMemberOf,
			FilePath: filePath,
			Line:     line,
			Origin:   graph.OriginASTResolved,
		})
	})
}

// canonicalizeRustTypeRef strips wrappers Rust idiomatic typing has
// so the resolver lands on the actual struct/enum/trait node:
// Result<X, _> → X, Option<X> → X, Box<X> → X, Vec<X> → X, &X → X,
// &mut X → X.
func canonicalizeRustTypeRef(t string) string {
	name, _ := canonicalizeRustTypeRefPath(t)
	return name
}

// canonicalizeRustTypeRefPath is canonicalizeRustTypeRef's single
// pass: it returns the basename the resolver's generic cascade keys
// on together with the qualifier-preserving spelling (`crate::a::Row`,
// `super::Plan`) the resolver's proven-scope pass needs. Wrappers and
// references unwrap exactly as the basename-only form always did; a
// qualified wrapper head keeps its path (`std::vec::Vec<Row>` →
// name Vec, path std::vec::Vec). The path is "" when any segment is
// not a plain identifier — the basename still resolves as before,
// just without qualifier evidence.
func canonicalizeRustTypeRefPath(t string) (string, string) {
	t = strings.TrimSpace(t)
	if t == "" {
		return "", ""
	}
	// Strip leading & / &mut / &'a / &'static.
	for {
		if strings.HasPrefix(t, "&") {
			t = strings.TrimSpace(t[1:])
			continue
		}
		if strings.HasPrefix(t, "mut ") {
			t = strings.TrimSpace(t[4:])
			continue
		}
		// '_ lifetime or 'a lifetime annotation.
		if strings.HasPrefix(t, "'") {
			if idx := strings.IndexAny(t, " \t"); idx > 0 {
				t = strings.TrimSpace(t[idx:])
				continue
			}
		}
		break
	}
	// Strip wrappers.
	for _, wrapper := range []string{"Box", "Arc", "Rc", "Vec", "Option", "Pin", "RefCell", "Cell", "Mutex", "RwLock"} {
		prefix := wrapper + "<"
		if strings.HasPrefix(t, prefix) && strings.HasSuffix(t, ">") {
			inner := t[len(prefix) : len(t)-1]
			return canonicalizeRustTypeRefPath(inner)
		}
	}
	// Result<X, _> — pick the success type only.
	if strings.HasPrefix(t, "Result<") && strings.HasSuffix(t, ">") {
		inner := t[len("Result<") : len(t)-1]
		// Split at top-level comma, take first.
		depth := 0
		for i := 0; i < len(inner); i++ {
			c := inner[i]
			switch c {
			case '<', '(', '[':
				depth++
			case '>', ')', ']':
				depth--
			case ',':
				if depth == 0 {
					return canonicalizeRustTypeRefPath(strings.TrimSpace(inner[:i]))
				}
			}
		}
		return canonicalizeRustTypeRefPath(inner)
	}
	// impl Trait — pick the trait name.
	if strings.HasPrefix(t, "impl ") {
		t = strings.TrimSpace(t[5:])
		if idx := strings.Index(t, "+"); idx > 0 {
			t = strings.TrimSpace(t[:idx])
		}
		return canonicalizeRustTypeRefPath(t)
	}
	// dyn Trait
	if strings.HasPrefix(t, "dyn ") {
		t = strings.TrimSpace(t[4:])
		return canonicalizeRustTypeRefPath(t)
	}
	// Raw pointers: *const T / *mut T.
	if strings.HasPrefix(t, "*") {
		t = strings.TrimSpace(t[1:])
		t = strings.TrimPrefix(t, "const ")
		t = strings.TrimPrefix(t, "mut ")
		return canonicalizeRustTypeRefPath(strings.TrimSpace(t))
	}
	// Slices and arrays: [T] and [T; N] both carry T.
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
		inner := strings.TrimSpace(t[1 : len(t)-1])
		if parts := rustSplitTopLevel(inner, ';'); len(parts) > 0 {
			inner = parts[0]
		}
		return canonicalizeRustTypeRefPath(inner)
	}
	// Strip generic <...> tail.
	if idx := strings.Index(t, "<"); idx > 0 {
		t = t[:idx]
	}
	// Strip parens.
	for strings.HasPrefix(t, "(") && strings.HasSuffix(t, ")") {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	// A trait-object or bound list keeps only its first trait:
	// `Error + Send + 'static` names Error.
	if idx := strings.Index(t, "+"); idx > 0 {
		t = strings.TrimSpace(t[:idx])
	}
	// The basename is the final path segment: crate::foo::Bar → Bar.
	t = strings.TrimSpace(t)
	name := t
	if idx := strings.LastIndex(t, "::"); idx >= 0 {
		name = t[idx+2:]
	}
	name = strings.TrimSpace(name)
	// Anything still carrying punctuation is not a type name. Emitting
	// it anyway produced targets like "unresolved::u8, u16" and
	// "unresolved::[Item]" — edges that can never resolve and that
	// pollute every unresolved-reference report.
	if !rustSimpleIdentifier(name) {
		return "", ""
	}
	if t == name {
		return name, ""
	}
	if strings.ContainsAny(t, " \t\r\n") {
		t = strings.Join(strings.Fields(t), "")
	}
	for seg := range strings.SplitSeq(strings.TrimPrefix(t, "::"), "::") {
		if !rustSimpleIdentifier(seg) {
			return name, ""
		}
	}
	return name, t
}

type rustTypeRef struct {
	name string
	path string
}

// A tuple names one type per element. Keep each element's module path.
func rustCanonicalTypeRefs(t string) []rustTypeRef {
	t = strings.TrimSpace(t)
	// Only a genuine tuple — parens wrapping a top-level comma list.
	if strings.HasPrefix(t, "(") && strings.HasSuffix(t, ")") {
		inner := strings.TrimSpace(t[1 : len(t)-1])
		if parts := rustSplitTopLevel(inner, ','); len(parts) > 1 {
			out := make([]rustTypeRef, 0, len(parts))
			for _, p := range parts {
				if ref := rustTypeRefOf(p); ref.name != "" {
					out = append(out, ref)
				}
			}
			return out
		}
	}
	if ref := rustTypeRefOf(t); ref.name != "" {
		return []rustTypeRef{ref}
	}
	return nil
}

// rustTypeUseKeyName is the dedup identity of a type-use edge inside
// one extraction pass: the qualifier-preserving spelling when there
// is one, so two same-basename types from different modules on one
// line stay distinct rows instead of collapsing to the basename.
func rustTypeUseKeyName(canon, qual string) string {
	if qual != "" {
		return qual
	}
	return canon
}

// Keep bare targets for name-based incremental lookup unless different
// paths would otherwise share an edge key (e.g. a tuple of two Row types).
func disambiguateRustQualifiedTypeTargets(edges []*graph.Edge) {
	type key struct {
		from, to string
		kind     graph.EdgeKind
		line     int
	}
	paths := make(map[key]string)
	collisions := false
	for _, e := range edges {
		p, _ := e.Meta["rust_type_path"].(string)
		if p == "" {
			switch e.Kind {
			case graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeImplements:
				p = graph.UnresolvedName(e.To)
			}
			if p == "" {
				continue
			}
		}
		k := key{e.From, e.To, e.Kind, e.Line}
		if prev, ok := paths[k]; ok && prev != p {
			p = ""
			collisions = true
		}
		paths[k] = p
	}
	if !collisions {
		return
	}
	for _, e := range edges {
		if p, _ := e.Meta["rust_type_path"].(string); strings.Contains(p, "::") && paths[key{e.From, e.To, e.Kind, e.Line}] == "" {
			e.To = graph.UnresolvedMarker + p
			// A later save must restore this same key even after the edge binds.
			e.Meta["rust_full_type_stub"] = true
		}
	}
}

func rustTypeRefOf(t string) rustTypeRef {
	name, path := canonicalizeRustTypeRefPath(t)
	if name == "" || isRustPrimitive(name) {
		return rustTypeRef{}
	}
	return rustTypeRef{name: name, path: path}
}

func isRustPrimitive(t string) bool {
	switch t {
	case "", "()", "!",
		"bool", "char", "str", "String",
		"i8", "i16", "i32", "i64", "i128", "isize",
		"u8", "u16", "u32", "u64", "u128", "usize",
		"f32", "f64",
		"Self":
		return true
	}
	return false
}
