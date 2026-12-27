package languages

import (
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// emitRustVariantImportedUses covers the variant sites the qualified
// struct-style pass in rust_variant_uses.go cannot see: bare imported
// variants (named, aliased or through a glob), tuple-variant calls and
// unit variants written as a plain or qualified path. The resolver pass
// in rust_variant_imported.go proves each lead against the import edges
// and the enum declaration; a lead that proves nothing stays unresolved
// rather than guessing by name.
func emitRustVariantImportedUses(root *sitter.Node, fileID, filePath string, module rustStdModule, result *parser.ExtractionResult) {
	src := module.src
	seen := map[string]bool{}
	// The shape pass runs first and owns the sites it can prove in
	// scope, shape marks included. Never duplicate one of its edges:
	// this pass only adds the leads it cannot see (bare imported
	// variants, tuple/unit forms, cross-crate and absolute paths).
	existing := map[string]bool{}
	existingSite := map[string]map[string]bool{}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeReferences && strings.HasPrefix(graph.UnresolvedName(e.To), "rust_variant::") {
			existing[e.From+"\x00"+e.To+"\x00"+strconv.Itoa(e.Line)] = true
			// Track the distinct bound targets the shape pass emitted
			// per leaf at this site: a bare spelled lead may be
			// suppressed only when exactly one canonical target
			// exists (A::Open and B::Open on one line are two).
			bound := graph.UnresolvedName(e.To)
			if i := strings.Index(bound, "."); i >= 0 {
				bound = bound[:i]
			}
			site := e.From + "\x00" + rustLastPathSegment(bound) + "\x00" + strconv.Itoa(e.Line)
			if existingSite[site] == nil {
				existingSite[site] = map[string]bool{}
			}
			existingSite[site][bound] = true
		}
	}
	owners := make(map[rustVariantFunction]string)
	for _, n := range result.Nodes {
		if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			continue
		}
		key := rustVariantFunction{name: n.Name, start: n.StartLine, end: n.EndLine}
		if _, collision := owners[key]; collision {
			owners[key] = fileID
		} else {
			owners[key] = n.ID
		}
	}
	evidence := rustVariantImportEvidence{src: src, scopes: map[rustVariantByteRange]rustVariantScopeInfo{}}
	emit := func(target, field string, n *sitter.Node) {
		line := int(n.StartPoint().Row) + 1
		owner := rustVariantFunctionOwner(n, src, owners, fileID)
		full := "unresolved::rust_variant::" + target
		key := owner + "\x00" + full + "\x00" + strconv.Itoa(line)
		// Exact-target dedup against the shape pass. A bare lead is
		// additionally suppressed when the shape pass canonicalised
		// this same site to exactly one bound target; with two
		// distinct targets on the line (A::Open, B::Open) the leaf
		// alone proves nothing and the lead must survive.
		bareCanonical := false
		if !strings.Contains(target, "::") {
			site := owner + "\x00" + rustVariantLeaf(target) + "\x00" + strconv.Itoa(line)
			bareCanonical = len(existingSite[site]) == 1
		}
		if !seen[key] && !existing[key] && !bareCanonical {
			seen[key] = true
			e := &graph.Edge{From: owner, To: full, Kind: graph.EdgeReferences, FilePath: filePath, Line: line, Origin: graph.OriginASTInferred}
			result.Edges = append(result.Edges, e)
			if field == "" {
				markRustShapeSite(e, n, src)
			}
		}
	}
	emitQualified := func(path, field string, n *sitter.Node) {
		path = strings.Join(strings.Fields(path), "")
		typePath, variant, ok := splitRustLastPath(path)
		if !ok || !isRustCapitalized(variant) || rustVariantScreaming(variant) || !isRustCapitalized(rustLastPathSegment(typePath)) ||
			strings.ContainsAny(path, "<>[]()") || typePath == "Self" {
			return
		}
		trimmed := strings.TrimPrefix(typePath, "::")
		if trimmed == "Self" || trimmed == "" {
			return
		}
		// A block-local declaration, import or glob can shadow the
		// qualifier for this site only.
		head, _, _ := strings.Cut(trimmed, "::")
		if evidence.shadowedQualifier(n, head) || !evidence.qualifierProof(n, head, path) {
			return
		}
		target := path
		if field != "" {
			target += "." + field
		}
		emit(target, field, n)
	}
	emitBare := func(name, field string, n *sitter.Node) {
		if !isRustCapitalized(name) || strings.Contains(name, "::") || evidence.shadowed(n, name) {
			return
		}
		if !evidence.bareProven(n, name) {
			return
		}
		target := name
		if field != "" {
			target += "." + field
		}
		emit(target, field, n)
	}
	emitFields := func(body *sitter.Node, qualified bool, path string, n *sitter.Node) {
		for child := range body.NamedChildren() {
			var field *sitter.Node
			switch child.Type() {
			case "field_initializer":
				field = child.ChildByFieldName("field")
			case "shorthand_field_initializer":
				field = child.NamedChild(int(child.NamedChildCount()) - 1)
			}
			if field == nil {
				continue
			}
			if qualified {
				emitQualified(path, field.Content(src), field)
			} else {
				emitBare(path, field.Content(src), field)
			}
		}
	}

	var macros []*sitter.Node
	walkRustNodes(root, func(n *sitter.Node) bool {
		switch n.Type() {
		case "call_expression":
			fn := n.ChildByFieldName("function")
			for fn != nil && fn.Type() == "generic_function" {
				fn = fn.ChildByFieldName("function")
			}
			if fn == nil {
				break
			}
			switch fn.Type() {
			case "identifier":
				emitBare(fn.Content(src), "", fn)
			case "scoped_identifier":
				emitQualified(fn.Content(src), "", fn)
			}
		case "struct_expression":
			name, body := n.ChildByFieldName("name"), n.ChildByFieldName("body")
			if name != nil && body != nil && rustVariantBareTypeName(name, src) {
				emitBare(name.Content(src), "", name)
				emitFields(body, false, name.Content(src), name)
			}
		case "struct_pattern", "tuple_struct_pattern":
			typ := n.ChildByFieldName("type")
			if typ == nil || !rustVariantBareTypeName(typ, src) {
				break
			}
			emitBare(typ.Content(src), "", typ)
			if n.Type() == "struct_pattern" {
				for child := range n.NamedChildren() {
					if child.Type() == "field_pattern" {
						if field := child.ChildByFieldName("name"); field != nil {
							emitBare(typ.Content(src), field.Content(src), field)
						}
					}
				}
			}
		case "scoped_identifier":
			leaf := n.ChildByFieldName("name")
			if leaf == nil || !isRustCapitalized(leaf.Content(src)) || !rustVariantValueParent(n) {
				break
			}
			if rustVariantUnderUse(n) || rustVariantIsCallFunction(n) {
				break
			}
			emitQualified(n.Content(src), "", n)
		case "identifier":
			name := n.Content(src)
			if !isRustCapitalized(name) || !rustVariantValueParent(n) || rustVariantUnderUse(n) || rustVariantIsCallFunction(n) {
				break
			}
			if parent := n.Parent(); parent != nil {
				switch parent.Type() {
				case "let_declaration":
					// A binding in the pattern is the site itself; a
					// value identifier is an ordinary expression. Both
					// are leads only when an import brings the name in.
				case "parameter", "shorthand_field_initializer", "struct_pattern":
					return true
				}
			}
			emitBare(name, "", n)
		case "macro_invocation":
			macros = append(macros, n)
			return false
		}
		return true
	})
	for _, n := range macros {
		rustVariantImportedMacro(n, src, emitBare, emitQualified)
	}
}

// rustVariantBareTypeName reports whether a struct or pattern head is a
// single-segment name (the qualified scoped forms belong to the other
// pass and are left to it).
func rustVariantBareTypeName(n *sitter.Node, src []byte) bool {
	switch n.Type() {
	case "type_identifier", "identifier":
		return !strings.Contains(n.Content(src), "::")
	case "scoped_type_identifier":
		return !strings.Contains(n.Content(src), "::")
	}
	return false
}

// rustVariantValueParent reports whether a path-shaped node sits where a
// value or a pattern can name a variant, as opposed to a type, a field
// name or a declaration.
func rustVariantValueParent(n *sitter.Node) bool {
	p := n.Parent()
	if p == nil {
		return false
	}
	switch p.Type() {
	case "let_declaration", "return_expression", "arguments", "tuple_expression",
		"assignment_expression", "block", "match_arm", "let_condition",
		"field_initializer", "tuple_pattern", "tuple_struct_pattern",
		"array_expression", "parenthesized_expression", "ref_expression",
		"const_item", "static_item", "binary_expression", "field_expression",
		"match_pattern", "or_pattern", "parenthesized_pattern", "slice_pattern",
		"struct_pattern", "expression_statement", "await_expression",
		"try_expression", "cast_expression", "unary_expression":
		return true
	}
	return false
}

func rustVariantUnderUse(n *sitter.Node) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Type() == "use_declaration" {
			return true
		}
		if p.Type() == "source_file" {
			return false
		}
	}
	return false
}

func rustVariantIsCallFunction(n *sitter.Node) bool {
	p := n.Parent()
	for p != nil && p.Type() == "generic_function" {
		n, p = p, p.Parent()
	}
	return p != nil && p.Type() == "call_expression"
}

// rustVariantImportEvidence answers, for one site, whether an enclosing
// module or block imports the name (named or through a glob) and whether
// an enclosing declaration or local binding shadows it. It is only a
// noise gate: the resolver re-proves the binding from the import edges.
type rustVariantImportEvidence struct {
	src    []byte
	scopes map[rustVariantByteRange]rustVariantScopeInfo
}

type rustVariantScopeInfo struct {
	imports map[string]string
	globs   []string
	decls   map[string]bool
}

func (e *rustVariantImportEvidence) scopeInfo(scope *sitter.Node) rustVariantScopeInfo {
	key := rustVariantByteRange{start: scope.StartByte(), end: scope.EndByte()}
	if info, ok := e.scopes[key]; ok {
		return info
	}
	info := rustVariantScopeInfo{decls: map[string]bool{}}
	uses := rustStdModule{src: e.src, imports: map[string]string{}}
	for item := range scope.NamedChildren() {
		switch {
		case item.Type() == "use_declaration":
			uses.addUse(item.ChildByFieldName("argument"), "")
		case strings.HasSuffix(item.Type(), "_item") || item.Type() == "extern_crate_declaration":
			if name := item.ChildByFieldName("name"); name != nil {
				info.decls[name.Content(e.src)] = true
			}
		}
	}
	info.imports = uses.imports
	info.globs = uses.globs
	e.scopes[key] = info
	return info
}

func rustVariantLeaf(target string) string {
	if i := strings.Index(target, "."); i >= 0 {
		target = target[:i]
	}
	return rustLastPathSegment(target)
}

// rustVariantScreaming reports whether a name is an underscore const
// spelling (BATCH_SIZE), which a variant construction never uses.
// Plain all-caps words (HTTP, MAX) are not consts by spelling alone:
// a qualified HTTP variant of a proved enum is a real variant.
func rustVariantScreaming(name string) bool {
	return len(name) > 1 && strings.Contains(name, "_") && name == strings.ToUpper(name)
}

func (e *rustVariantImportEvidence) scopesOf(n *sitter.Node, includeFile bool) []rustVariantScopeInfo {
	var out []rustVariantScopeInfo
	for p := n.Parent(); p != nil; p = p.Parent() {
		isScope := p.Type() == "block" ||
			p.Type() == "declaration_list" && p.Parent() != nil && p.Parent().Type() == "mod_item" ||
			includeFile && p.Type() == "source_file"
		if isScope {
			out = append(out, e.scopeInfo(p))
		}
		if p.Type() == "source_file" {
			break
		}
	}
	return out
}

func (e *rustVariantImportEvidence) declared(n *sitter.Node, name string) bool {
	for _, info := range e.scopesOf(n, true) {
		if info.decls[name] {
			return true
		}
	}
	return false
}

// namedSource returns the canonical source of a named import of name
// in an enclosing scope, if any. A declaration of the name shadows it.
func (e *rustVariantImportEvidence) namedSource(n *sitter.Node, name string) (string, bool) {
	for _, info := range e.scopesOf(n, true) {
		if info.decls[name] {
			return "", false
		}
		if source, ok := info.imports[name]; ok {
			return source, true
		}
	}
	return "", false
}

// bareProven mirrors the shape pass's proof rules: a named import
// whose source names a variant (capitalised second-last segment, or
// the spelled leaf itself), or a glob of an enum. Module globs and
// prelude leaves (Some/Ok/…) bring types, not variants, and a glob of
// a module never imports its enums' variants.
func (e *rustVariantImportEvidence) bareProven(n *sitter.Node, name string) bool {
	if rustVariantScreaming(name) || e.declared(n, name) {
		return false
	}
	if source, ok := e.namedSource(n, name); ok {
		segs := rustVariantPathSegmentsOf(source)
		return len(segs) >= 2 && (isRustCapitalized(segs[len(segs)-2]) || segs[len(segs)-1] == name)
	}
	switch name {
	case "Some", "None", "Ok", "Err":
		return false
	}
	for _, info := range e.scopesOf(n, true) {
		for _, glob := range info.globs {
			segs := rustVariantPathSegmentsOf(glob)
			if len(segs) > 0 && isRustCapitalized(segs[len(segs)-1]) {
				return true
			}
		}
	}
	return false
}

// qualifierProof reports whether the head of a qualified path is
// bound in scope the way the shape pass requires: a declaration, a
// non-std named import, a non-std glob, a crate/self/super keyword,
// or a direct extern/module path of at least three segments.
func (e *rustVariantImportEvidence) qualifierProof(n *sitter.Node, head, path string) bool {
	switch head {
	case "crate", "self", "super":
		return true
	case "std", "core", "alloc", "Option", "Result":
		// Prelude/stdlib heads are covered by the shape pass's own
		// filters; a local declaration or non-std import of the same
		// name still counts below.
		if !e.declared(n, head) {
			if _, ok := e.namedSource(n, head); !ok {
				return false
			}
			if source, _ := e.namedSource(n, head); source != "" {
				if sh := rustVariantFirstSegment(source); sh == "std" || sh == "core" || sh == "alloc" {
					return false
				}
				return true
			}
			return false
		}
		return true
	}
	if e.declared(n, head) {
		return true
	}
	if source, ok := e.namedSource(n, head); ok && source != "" {
		if sh := rustVariantFirstSegment(source); sh != "std" && sh != "core" && sh != "alloc" {
			return true
		}
		return false
	}
	for _, info := range e.scopesOf(n, true) {
		for _, glob := range info.globs {
			if sh := rustVariantFirstSegment(glob); sh != "std" && sh != "core" && sh != "alloc" {
				return true
			}
		}
	}
	segs := rustVariantPathSegmentsOf(path)
	return !isRustCapitalized(head) && len(segs) >= 3
}

func rustVariantPathSegmentsOf(p string) []string {
	var out []string
	for _, seg := range strings.Split(p, "::") {
		seg = strings.TrimSpace(seg)
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func rustVariantFirstSegment(p string) string {
	segs := rustVariantPathSegmentsOf(p)
	if len(segs) == 0 {
		return ""
	}
	return segs[0]
}

func (e *rustVariantImportEvidence) imports(n *sitter.Node, name string) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		isScope := p.Type() == "source_file" || p.Type() == "block" ||
			p.Type() == "declaration_list" && p.Parent() != nil && p.Parent().Type() == "mod_item"
		if !isScope {
			continue
		}
		info := e.scopeInfo(p)
		if info.decls[name] {
			return false
		}
		if _, named := info.imports[name]; named {
			return true
		}
		if _, glob := info.imports[""]; glob {
			return true
		}
	}
	return false
}

// shadowedQualifier reports whether an enclosing block or inline module
// declares, imports or glob-imports the qualifier head, shadowing any
// outer binding for this site. File-root bindings deliberately do not
// count: a root import of the qualifier is exactly what this pass and
// the resolver prove.
func (e *rustVariantImportEvidence) shadowedQualifier(n *sitter.Node, head string) bool {
	for p := n.Parent(); p != nil && p.Type() != "source_file"; p = p.Parent() {
		isScope := p.Type() == "block" ||
			p.Type() == "declaration_list" && p.Parent() != nil && p.Parent().Type() == "mod_item"
		if !isScope {
			continue
		}
		info := e.scopeInfo(p)
		if info.decls[head] {
			return true
		}
		if _, imported := info.imports[head]; imported {
			return true
		}
		if _, glob := info.imports[""]; glob {
			return true
		}
	}
	return false
}

func (e *rustVariantImportEvidence) shadowed(n *sitter.Node, name string) bool {
	m := rustStdModule{src: e.src}
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "function_item", "closure_expression":
			names := map[string]bool{}
			if params := p.ChildByFieldName("parameters"); params != nil {
				if p.Type() == "closure_expression" {
					m.markPattern(names, params)
				} else {
					for param := range params.NamedChildren() {
						m.markPattern(names, param)
					}
				}
			}
			if names[name] {
				return true
			}
		case "block":
			for stmt := range p.NamedChildren() {
				if stmt.Type() != "let_declaration" && stmt.Type() != "for_expression" {
					continue
				}
				pattern := stmt.ChildByFieldName("pattern")
				if pattern == nil || rustVariantWithin(n, pattern) {
					continue // the site is this pattern itself
				}
				names := map[string]bool{}
				m.markPattern(names, pattern)
				if names[name] {
					return true
				}
			}
		}
		if p.Type() == "source_file" {
			return false
		}
	}
	return false
}

func rustVariantWithin(n, ancestor *sitter.Node) bool {
	for p := n; p != nil; p = p.Parent() {
		if p.Equal(ancestor) {
			return true
		}
	}
	return false
}

// rustVariantImportedMacro scans the token trees of the assertion
// macros the qualified pass already handles, for the bare and tuple
// forms it misses: a bare struct variant with its fields, and tuple or
// unit variants written bare in a pattern position.
func rustVariantImportedMacro(macro *sitter.Node, src []byte, emitBare func(string, string, *sitter.Node), emitQualified func(string, string, *sitter.Node)) {
	name := macro.ChildByFieldName("macro")
	if name == nil {
		return
	}
	path := strings.TrimPrefix(strings.TrimPrefix(name.Content(src), "std::"), "core::")
	switch path {
	case "assert", "assert_eq", "assert_ne", "matches", "debug_assert", "debug_assert_eq", "debug_assert_ne":
	default:
		return
	}
	for child := range macro.NamedChildren() {
		if child.Type() == "token_tree" {
			rustVariantScanImportedTokens(child, src, macro, emitBare, emitQualified)
		}
	}
}

func rustVariantScanImportedTokens(tree *sitter.Node, src []byte, macro *sitter.Node, emitBare func(string, string, *sitter.Node), emitQualified func(string, string, *sitter.Node)) {
	for i := range int(tree.ChildCount()) {
		child := tree.Child(i)
		if child == nil {
			continue
		}
		before := tree.Child(i - 1)
		if child.Type() == "token_tree" {
			if before != nil && before.Type() == "!" {
				continue // a nested macro's body is not expression grammar
			}
			first := child.Child(0)
			if before != nil && before.Type() == "identifier" && isRustCapitalized(before.Content(src)) && first != nil {
				switch first.Content(src) {
				case "{":
					if qpath, _ := rustMacroQualifiedPath(tree, i-1, src); qpath == "" {
						emitBare(before.Content(src), "", before)
						for j := 1; j+1 < int(child.ChildCount())-1; j++ {
							field, after, prev := child.Child(j), child.Child(j+1), child.Child(j-1)
							if field != nil && field.Type() == "identifier" && after != nil && prev != nil &&
								after.Type() == ":" && (prev.Type() == "{" || prev.Type() == ",") {
								emitBare(before.Content(src), field.Content(src), field)
							}
						}
					}
				case "(":
					if qpath, absolute := rustMacroQualifiedPath(tree, i-1, src); qpath != "" {
						if absolute {
							qpath = "::" + qpath
						}
						emitQualified(qpath, "", before)
					} else {
						emitBare(before.Content(src), "", before)
					}
				}
			}
			rustVariantScanImportedTokens(child, src, macro, emitBare, emitQualified)
			continue
		}
		if child.Type() != "identifier" || !isRustCapitalized(child.Content(src)) || before == nil {
			continue
		}
		switch before.Content(src) {
		case ",", "(", "|":
		default:
			continue
		}
		if next := tree.Child(i + 1); next != nil && (next.Type() == "token_tree" || next.Content(src) == "::") {
			continue
		}
		emitBare(child.Content(src), "", child)
	}
}
