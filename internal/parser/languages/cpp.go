package languages

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/cpp"
)

// qCppAll is a single tree-sitter query alternating over every pattern
// the C++ extractor needs. One tree walk per file replaces the 8
// `parser.RunQuery` calls the previous design made (each of which
// recompiled its query and ran an independent cursor over the whole
// tree). Capture names are disjoint across patterns so the dispatch
// in Extract can branch on which name is set. Class-method extraction
// still walks the class_specifier body inline — C++ methods can have
// declarators other than bare identifiers (destructor_name,
// field_identifier, qualified_identifier), which the legacy code
// handled via extractFuncName and an explicit body walk; keeping that
// walk inside the class.def dispatch preserves behaviour while still
// collapsing the repeated whole-tree scans into one.
const qCppAll = `
[
  (namespace_definition
    name: (namespace_identifier) @ns.name) @ns.def

  (class_specifier
    name: (type_identifier) @class.name) @class.def

  (struct_specifier
    name: (type_identifier) @struct.name) @struct.def

  (enum_specifier
    name: (type_identifier) @enum.name) @enum.def

  ; A definition written outside its declaring scope — void ns::Cls::run()
  ; in the .cpp for a header's class — declares itself with a
  ; qualified_identifier, so admitting only a bare identifier here dropped the
  ; whole definition: no node, and every call in the body went with it for
  ; want of an enclosing function range. emitOutOfLineMember reads the
  ; qualifier off the node; the capture stays the plain-name fast path.
  ; A field_identifier is a method, but behind an error also a free function.
  (function_definition
    declarator: (function_declarator
      declarator: [(identifier) (qualified_identifier) (field_identifier)] @func.name)) @func.def

  (function_definition
    declarator: (pointer_declarator
      declarator: (function_declarator
        declarator: [(identifier) (qualified_identifier) (field_identifier)] @func.name))) @func.def

  (function_definition
    declarator: (pointer_declarator
      declarator: (pointer_declarator
        declarator: (function_declarator
          declarator: [(identifier) (qualified_identifier) (field_identifier)] @func.name)))) @func.def

  (function_definition
    declarator: (reference_declarator
      (function_declarator
        declarator: [(identifier) (qualified_identifier) (field_identifier)] @func.name))) @func.def

  (template_declaration
    (function_definition) @tmplfn.inner) @tmplfn.def

  (preproc_include
    path: (_) @include.path) @include.def

  (preproc_def
    name: (identifier) @macro.name) @macro.def

  (preproc_function_def
    name: (identifier) @macrofn.name) @macrofn.def

  (call_expression
    function: (identifier) @call.name) @call.expr

  (call_expression
    function: (field_expression
      field: (field_identifier) @callm.method)) @callm.expr

  ; Explicitly instantiated template calls. foo<T>() wraps its callee in
  ; a template_function, and obj.foo<T>() / ptr->foo<T>() wrap the member
  ; in a template_method, so neither pattern above could match and every
  ; templated call site emitted no edge at all.
  (call_expression
    function: (template_function
      name: (identifier) @call.name)) @call.expr

  (call_expression
    function: (field_expression
      field: (template_method
        name: (field_identifier) @callm.method))) @callm.expr

  ; Namespace-qualified free calls. Capture the complete qualified_identifier
  ; instead of fixing the query to one nesting depth: a::b::c() nests another
  ; qualified_identifier in its name field, and the trailing identifier is
  ; recovered structurally in cppQualifiedCallName.
  (call_expression
    function: (qualified_identifier) @callq.name) @callq.expr

  [(namespace_alias_definition) (alias_declaration) (type_definition)
   (using_declaration) (template_declaration) (namespace_definition)] @alias.def
]
`

// CppExtractor extracts C++ source files into graph nodes and edges.
type CppExtractor struct {
	lang          *sitter.Language
	qAll          *parser.PreparedQuery
	qExportMacros *parser.PreparedQuery
	// scopes is set only in the copy that Extract makes for a file with syntax
	// errors.
	scopes *cppScopes
}

func NewCppExtractor() *CppExtractor {
	lang := cpp.GetLanguage()
	return &CppExtractor{
		lang:          lang,
		qAll:          parser.MustPreparedQuery(qCppAll, lang),
		qExportMacros: parser.MustPreparedQuery(qCppExportMacros, lang),
	}
}

func (e *CppExtractor) Language() string { return "cpp" }
func (e *CppExtractor) Extensions() []string {
	// Metal Shading Language is C++14-based, so .metal sources share the
	// C++ grammar and extractor.
	return []string{".cpp", ".cc", ".cxx", ".hpp", ".hxx", ".C", ".H", ".metal"}
}

// --- Deferred call buffer ----------------------------------------

// cppDeferredCall buffers a call site discovered during the
// per-match walk so the post-pass can attribute it to the enclosing
// function once funcRanges is built. argTypes carries the C++ ADL
// hint set populated by extractCppCallArgTypes.
type cppDeferredCall struct {
	name     string
	line     int
	isMember bool
	// bare marks a call written as the name alone: size(), not ::size(),
	// std::size() or key.size().
	bare bool
	// scopes holds what stands in front of the name: a::b::c() has a and b,
	// and ::b::c() has an empty scope and b. For a member call on a temporary,
	// a::T(1).c(), it is a and T.
	scopes    []string
	startByte uint32
	receiver  string
	object    cppReceiver
	argTypes  []string
}

func (e *CppExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	tree, delegates, err := e.parseWithExportMacros(src)
	if err != nil {
		return nil, err
	}
	defer tree.Close()

	root := tree.RootNode()
	scopes := &cppScopes{src: src}
	if root.HasError() {
		file := *e
		file.scopes = scopes
		e = &file
	}
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: int(root.EndPoint().Row) + 1,
		Language: "cpp",
	}
	fileID := fileNode.ID
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	var calls []cppDeferredCall
	aliases := newCppScopeAliases()

	// The query and inline class/body walks emit graph values and scalar
	// deferred calls only; no tree-sitter wrapper escapes this pass.
	root.WithScratch(func() {
		parser.EachMatch(e.qAll, root, src, func(m parser.QueryResult) {
			switch {

			case m.Captures["ns.def"] != nil:
				e.emitNamespace(m, filePath, fileID, result, seen)

			case m.Captures["class.def"] != nil:
				e.emitClass(m, "class", filePath, fileID, src, scopes, aliases, result, seen)
				aliases.addType(m.Captures["class.name"].Text, m.Captures["class.def"].Node, src)

			case m.Captures["struct.def"] != nil:
				e.emitClass(m, "struct", filePath, fileID, src, scopes, aliases, result, seen)
				aliases.addType(m.Captures["struct.name"].Text, m.Captures["struct.def"].Node, src)

			case m.Captures["enum.def"] != nil:
				e.emitEnum(m, filePath, fileID, result, seen)

			case m.Captures["tmplfn.def"] != nil:
				e.emitTemplateFunction(m, filePath, fileID, src, result, seen)

			case m.Captures["func.def"] != nil:
				e.emitFunction(m, filePath, fileID, src, result, seen)

			case m.Captures["include.def"] != nil:
				e.emitInclude(m, filePath, fileID, result)

			case m.Captures["macro.def"] != nil:
				emitCMacro(m.Captures["macro.def"].Node, false, filePath, fileID, "cpp", src, result, seen)

			case m.Captures["macrofn.def"] != nil:
				emitCMacro(m.Captures["macrofn.def"].Node, true, filePath, fileID, "cpp", src, result, seen)

			case m.Captures["callm.expr"] != nil:
				expr := m.Captures["callm.expr"]
				calls = append(calls, cppDeferredCall{
					name:      m.Captures["callm.method"].Text,
					line:      expr.StartLine + 1,
					isMember:  true,
					receiver:  cppCallReceiverText(expr.Node, src),
					scopes:    cppTemporaryType(expr.Node, src),
					startByte: expr.Node.StartByte(),
					object:    cppReceiverOf(expr.Node, src),
					argTypes:  extractCppCallArgTypes(expr.Node, src),
				})

			case m.Captures["callq.expr"] != nil:
				expr := m.Captures["callq.expr"]
				callee := m.Captures["callq.name"].Node
				scopes, name, global := cppQualifiedParts(callee, src)
				if name == "" {
					return
				}
				if len(scopes) > 0 && global {
					scopes = append([]string{""}, scopes...)
				}
				calls = append(calls, cppDeferredCall{
					name:      name,
					line:      expr.StartLine + 1,
					scopes:    scopes,
					startByte: expr.Node.StartByte(),
					argTypes:  extractCppCallArgTypes(expr.Node, src),
				})

			case m.Captures["alias.def"] != nil:
				aliases.add(m.Captures["alias.def"].Node, src)

			case m.Captures["call.expr"] != nil:
				expr := m.Captures["call.expr"]
				calls = append(calls, cppDeferredCall{
					name:     m.Captures["call.name"].Text,
					line:     expr.StartLine + 1,
					bare:     true,
					argTypes: extractCppCallArgTypes(expr.Node, src),
				})
			}
		})
	})

	emitCppDelegates(delegates, filePath, fileID, result, seen)

	for _, n := range scopes.loose {
		// The type may have come after the one whose body took the function in.
		if owner, _ := n.Meta["receiver"].(string); owner != "" && seen[cppTypeMarker(filePath, owner)] {
			result.Edges = append(result.Edges, &graph.Edge{
				From: n.ID, To: filePath + "::" + owner, Kind: graph.EdgeMemberOf, FilePath: filePath, Line: n.StartLine,
			})
		}
	}

	// Resolve call edges against funcRanges.
	funcRanges := buildFuncRanges(result)

	// Emit type-use edges (EdgeTypedAs) for declaration positions the
	// per-match pass leaves edge-less: local variable declarations,
	// function parameters, and return types — each attributed to the
	// enclosing function/method via funcRanges. Member/field type-uses
	// are attributed to the owning class/struct node during the body
	// walk above, so they're already in result.Edges.
	root.WithScratch(func() {
		collectCppTypeUseEdges(root, funcRanges, filePath, src, result)
	})

	// Emit the remaining reference forms a type can appear in beyond a
	// declaration position: construction (new / stack), base-class
	// inheritance, casts, and Capitalized scope/static access. These are
	// EdgeInstantiates (construction) and EdgeReferences with a
	// ref_context subkind (inherit / cast / static_access).
	root.WithScratch(func() {
		emitCppReferenceForms(root, src, filePath, fileID, funcRanges, result)
	})

	var variables cppVariables
	root.WithScratch(func() {
		var nested []string
		variables, nested = collectCppVariables(root, src)
		for key, list := range map[string][]string{"cpp_nested_members": nested, "cpp_aliases": aliases.ofFile()} {
			if len(list) == 0 {
				continue
			}
			if fileNode.Meta == nil {
				fileNode.Meta = map[string]any{}
			}
			fileNode.Meta[key] = strings.Join(list, ",")
		}
	})

	methods := make(map[string]bool)
	classes := make(map[string]string)
	namespaces := make(map[string]string)
	for _, n := range result.Nodes {
		if n.Kind == graph.KindMethod {
			methods[n.ID] = true
			classes[n.ID], _ = n.Meta["receiver"].(string)
		}
		if ns, _ := n.Meta["scope_ns_read"].(string); ns != "" {
			namespaces[n.ID], _, _ = strings.Cut(ns, ",")
		} else if ns, _ := n.Meta["scope_ns"].(string); ns != "" {
			namespaces[n.ID] = ns
		}
	}
	firstCall := len(result.Edges)
	for _, c := range calls {
		callerID := findEnclosingFunc(funcRanges, c.line)
		if callerID == "" {
			continue
		}
		edge := &graph.Edge{
			Kind: graph.EdgeCalls, FilePath: filePath, Line: c.line,
			From: callerID,
		}
		if c.isMember {
			edge.To = "unresolved::*." + c.name
		} else {
			edge.To = "unresolved::" + c.name
		}
		if len(c.argTypes) > 0 {
			edge.Meta = map[string]any{
				"scope_arg_types": strings.Join(c.argTypes, ","),
			}
		}
		if c.bare && methods[callerID] {
			// Only such a call looks in the caller's class first.
			if edge.Meta == nil {
				edge.Meta = map[string]any{}
			}
			edge.Meta["scope_kind"] = "unqualified"
		}
		if len(c.scopes) > 0 {
			if edge.Meta == nil {
				edge.Meta = map[string]any{}
			}
			scopes := aliases.expand(c.scopes, c.startByte)
			if c.isMember {
				edge.Meta["scope_temporary"] = strings.Join(scopes, "::")
			} else {
				edge.Meta["scope_qualifier"] = strings.Join(scopes, "::")
			}
			if scopes[0] != "" && scopes[0] != "std" {
				lookup := append([]string{namespaces[callerID]}, aliases.opened(c.startByte)...)
				if around := strings.Join(lookup, ","); around != "" {
					edge.Meta["scope_lookup"] = around
				}
			}
		}
		if c.isMember && c.receiver != "" {
			stampFactoryChainReceiver(edge, c.receiver, resolveChainType(c.receiver, nil, result))
			stampCppReceiver(edge, c.object, c.startByte, classes[callerID], variables)
		}
		result.Edges = append(result.Edges, edge)
	}
	result.Edges = append(result.Edges[:firstCall], separateCppMemberCalls(result.Edges[firstCall:])...)

	captureCFnPointerDispatch(result, root, filePath, src, false)
	root.WithScratch(func() {
		captureFnValueCandidatesExcept(result, root, filePath, src, func(n *sitter.Node) bool {
			return aliases.meansNoFunction(n, src, result.Nodes)
		})
	})

	return result, nil
}

// --- Per-match emit helpers -----------------------------------------

func (e *CppExtractor) emitNamespace(m parser.QueryResult, filePath, fileID string, result *parser.ExtractionResult, seen map[string]bool) {
	name := m.Captures["ns.name"].Text
	def := m.Captures["ns.def"]
	id := filePath + "::" + name
	// Records that this name is a namespace, so an out-of-line definition
	// qualified with it is read as a free function rather than a member.
	seen[cppNamespaceMarker(filePath, name)] = true
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: id, Kind: graph.KindPackage, Name: name,
		FilePath: filePath, StartLine: def.StartLine + 1, EndLine: def.EndLine + 1,
		Language: "cpp",
	})
	result.Edges = append(result.Edges, &graph.Edge{
		From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: def.StartLine + 1,
	})
}

// emitClass emits the node of a class or struct (flavor names which, and
// prefixes the query captures) and walks its body inline for methods.
// The inline body walk replaces legacy extractClassMethods and catches
// declarators the outer function_definition query misses
// (field_identifier, destructor_name, qualified_identifier).
func (e *CppExtractor) emitClass(m parser.QueryResult, flavor, filePath, fileID string, src []byte, scopes *cppScopes, aliases cppScopeAliases, result *parser.ExtractionResult, seen map[string]bool) {
	className := m.Captures[flavor+".name"].Text
	def := m.Captures[flavor+".def"]
	classID := filePath + "::" + className
	meta := map[string]any{"type_flavor": flavor}
	e.stampCppNamespace(meta, def.Node, nil, src)
	if parent := extractCppParentClass(def.Node, src); parent != "" {
		meta["scope_parent"] = parent
	}
	stampCppBases(meta, def.Node, src, aliases)
	stampCppTypeAliases(meta, def.Node, src, aliases)
	stampCppOuterClass(meta, def.Node, src)
	stampCppMemberTypes(meta, def.Node, src)
	if !emitCppTypeNode(def.Node, classID, className, filePath, fileID, def.StartLine+1, def.EndLine+1, meta, result, seen) {
		return
	}
	e.walkClassBody(def.Node, src, scopes, filePath, fileID, className, classID, seen, result)
}

// emitCppTypeNode emits the type node for a class or struct specifier and
// reports whether the caller should go on to walk its body. A header often
// forward-declares a class before defining it (class AActor; ... class AActor
// : public UObject { ... }), and both specifiers share one id. The first one
// seen used to keep the id, so the definition, its span and its members were
// dropped. A bodiless declaration now holds the id only until a definition in
// the same file takes it over. An elaborated type use (static class APawn*
// GetPawn()) declares nothing here and gets no node.
func emitCppTypeNode(spec *sitter.Node, id, name, filePath, fileID string, startLine, endLine int, meta map[string]any, result *parser.ExtractionResult, seen map[string]bool) bool {
	hasBody := spec.ChildByFieldName("body") != nil
	if !hasBody && !cppStandaloneSpecifier(spec) {
		return false
	}
	if seen[id] {
		forward := cppForwardMarker(id)
		if !hasBody || !seen[forward] {
			return false
		}
		delete(seen, forward)
		for _, n := range result.Nodes {
			if n.ID == id {
				n.StartLine, n.EndLine, n.Meta = startLine, endLine, meta
				break
			}
		}
		for _, edge := range result.Edges {
			if edge.To == id && edge.From == fileID && edge.Kind == graph.EdgeDefines {
				edge.Line = startLine
				break
			}
		}
		return true
	}
	seen[id] = true
	seen[cppTypeMarker(filePath, name)] = true
	if !hasBody {
		seen[cppForwardMarker(id)] = true
		meta["declaration_only"] = true
	}
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: id, Kind: graph.KindType, Name: name,
		FilePath: filePath, StartLine: startLine, EndLine: endLine,
		Language: "cpp", Meta: meta,
	})
	result.Edges = append(result.Edges, &graph.Edge{
		From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: startLine,
	})
	return true
}

// cppForwardMarker is the seen-set key recording that id so far has only a
// forward declaration.
func cppForwardMarker(id string) string { return id + "\x00forward" }

// cppStandaloneSpecifier reports whether a bodiless class or struct specifier
// is a forward declaration of its own (class AActor;) rather than the type of
// a variable, parameter or return value (class AActor* Owner).
func cppStandaloneSpecifier(spec *sitter.Node) bool {
	parent := spec.Parent()
	if parent == nil {
		return true
	}
	switch parent.Type() {
	case "translation_unit", "declaration_list", "template_declaration", "linkage_specification",
		"preproc_if", "preproc_ifdef", "preproc_elif", "preproc_elifdef", "preproc_else":
		// A declaration inside an #if / #ifdef block (an include guard
		// included) is a child of the preprocessor node.
		return true
	case "field_declaration":
		return parent.ChildByFieldName("declarator") == nil
	}
	return false
}

// emitCppDelegates emits a type node for each Unreal delegate or event type
// declared through a DECLARE_*DELEGATE* / DECLARE_*EVENT* macro. The macro
// call is blanked before the parse, so the tree has nothing for them.
func emitCppDelegates(delegates []cppDelegateDecl, filePath, fileID string, result *parser.ExtractionResult, seen map[string]bool) {
	for _, d := range delegates {
		id := filePath + "::" + d.name
		if seen[id] {
			continue
		}
		seen[id] = true
		seen[cppTypeMarker(filePath, d.name)] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindType, Name: d.name,
			FilePath: filePath, StartLine: d.startLine, EndLine: d.endLine,
			Language: "cpp", Meta: map[string]any{"type_flavor": "delegate"},
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: d.startLine,
		})
	}
}

func (e *CppExtractor) walkClassBody(classNode *sitter.Node, src []byte, scopes *cppScopes, filePath, fileID, className, classID string, seen map[string]bool, result *parser.ExtractionResult) {
	var body *sitter.Node
	for i, _nc := 0, int(classNode.NamedChildCount()); i < _nc; i++ {
		child := classNode.NamedChild(i)
		if child.Type() == "field_declaration_list" {
			body = child
			break
		}
	}
	if body == nil {
		return
	}
	end := scopes.bodyEnd(classNode, body)
	typeSeen := make(map[string]bool)
	for i, _nc := 0, int(body.NamedChildCount()); i < _nc; i++ {
		child := body.NamedChild(i)
		if end > 0 && int(child.StartByte()) > end {
			// Only the tree says that it is a member.
			e.emitAfterBody(child, src, scopes, filePath, fileID, seen, result)
			continue
		}
		switch child.Type() {
		case "access_specifier":
			continue
		case "function_definition":
			e.addMethodFromNode(child, src, filePath, fileID, className, classID, seen, result)
		case "template_declaration":
			for j, _nc := 0, int(child.NamedChildCount()); j < _nc; j++ {
				if fn := child.NamedChild(j); fn.Type() == "function_definition" {
					e.addMethodFromNode(fn, src, filePath, fileID, className, classID, seen, result)
				}
			}
		case "field_declaration":
			// Member/field type-use: a `Foo bar;` member references Foo.
			// Attribute to the owning class node (the extractor doesn't
			// materialise a per-field node). Smart-pointer / container
			// fields unwrap to the inner type via the canonicaliser.
			line := int(child.StartPoint().Row) + 1
			if tn := child.ChildByFieldName("type"); tn != nil {
				emitCppTypeUseEdges(classID, tn.Content(src), filePath, line, result, typeSeen)
			}
		case "declaration_list":
			for j, _nc := 0, int(child.NamedChildCount()); j < _nc; j++ {
				gc := child.NamedChild(j)
				if gc.Type() == "function_definition" {
					e.addMethodFromNode(gc, src, filePath, fileID, className, classID, seen, result)
				}
			}
		}
	}
}

// emitAfterBody emits the functions of a node that the parser put into the body
// of a type although the type ends before it: as members of the type in whose
// braces they lie, otherwise like any other function of the file.
func (e *CppExtractor) emitAfterBody(node *sitter.Node, src []byte, scopes *cppScopes, filePath, fileID string, seen map[string]bool, result *parser.ExtractionResult) {
	emit := func(fn, whole *sitter.Node) {
		if fn.Type() != "function_definition" {
			return
		}
		nodes, edges := len(result.Nodes), len(result.Edges)
		defer func() {
			linked := slices.ContainsFunc(result.Edges[edges:], func(e *graph.Edge) bool { return e.Kind == graph.EdgeMemberOf })
			if len(result.Nodes) > nodes && !linked {
				scopes.loose = append(scopes.loose, result.Nodes[nodes])
			}
		}()
		if owner := scopes.typeAround(int(fn.StartByte())); owner != "" {
			e.addMethodFromNode(fn, src, filePath, fileID, owner, filePath+"::"+owner, seen, result)
			return
		}
		// Mark line so the function_definition dispatcher skips this.
		seen[filePath+"::_method_L"+fmt.Sprint(int(fn.StartPoint().Row)+1)] = true
		startLine, endLine := int(whole.StartPoint().Row)+1, int(whole.EndPoint().Row)+1
		if e.emitOutOfLineMember(fn, startLine, endLine, filePath, fileID, src, result, seen) {
			return
		}
		name := extractFuncName(fn, src)
		if name == "" {
			name = cppFreeTemplateFuncName(fn, src)
		}
		e.emitFreeFunction(name, fn, startLine, endLine, filePath, fileID, src, result, seen)
	}
	switch node.Type() {
	case "function_definition":
		emit(node, node)
	case "template_declaration":
		for i, _nc := 0, int(node.NamedChildCount()); i < _nc; i++ {
			emit(node.NamedChild(i), node)
		}
	case "declaration_list":
		for i, _nc := 0, int(node.NamedChildCount()); i < _nc; i++ {
			fn := node.NamedChild(i)
			emit(fn, fn)
		}
	}
}

func (e *CppExtractor) addMethodFromNode(funcNode *sitter.Node, src []byte, filePath, fileID, className, classID string, seen map[string]bool, result *parser.ExtractionResult) {
	methodName := extractFuncName(funcNode, src)
	if methodName == "" {
		return
	}
	startLine := int(funcNode.StartPoint().Row) + 1
	endLine := int(funcNode.EndPoint().Row) + 1

	id := filePath + "::" + className + "." + methodName
	if seen[id] {
		id = filePath + "::" + className + "." + methodName + "_L" + fmt.Sprint(startLine)
	}
	if seen[id] {
		return
	}
	seen[id] = true
	// Mark line so the function_definition dispatcher skips this.
	seen[filePath+"::_method_L"+fmt.Sprint(startLine)] = true

	meta := map[string]any{"receiver": className, "scope_class": className}
	e.stampCppNamespace(meta, funcNode, nil, src)
	if rt := cppReturnType(funcNode, src); rt != "" {
		meta["return_type"] = rt
	}
	stampCppSignature(meta, funcNode, src)
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: id, Kind: graph.KindMethod, Name: methodName,
		FilePath: filePath, StartLine: startLine, EndLine: endLine,
		Language: "cpp",
		Meta:     meta,
	})
	result.Edges = append(result.Edges, &graph.Edge{
		From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: startLine,
	})
	// The parser may have lost the type that emitAfterBody finds in the text.
	if seen[cppTypeMarker(filePath, className)] {
		result.Edges = append(result.Edges, &graph.Edge{
			From: id, To: classID, Kind: graph.EdgeMemberOf, FilePath: filePath, Line: startLine,
		})
	}
}

// cppReturnType returns the base return type of a C++ function/method node (its
// `type` field, or what stands behind its `->`), stripping
// reference/pointer/const/template decoration to the bare type name — the seed
// for chained-factory receiver inference (`Foo::make().x()`).
func cppReturnType(node *sitter.Node, src []byte) string {
	t := node.ChildByFieldName("type")
	if t == nil {
		return ""
	}
	rt := strings.TrimSpace(t.Content(src))
	for d := node.ChildByFieldName("declarator"); d != nil; d = d.ChildByFieldName("declarator") {
		if behind, _ := cppTrailingReturn(d, src); behind != "" {
			rt = behind // `auto make() -> Widget`
			break
		}
	}
	// Unwrap a smart-pointer / optional return (`unique_ptr<Widget>` → Widget)
	// so a chained factory call (`make_widget()->draw()`) infers the pointee as
	// the receiver, not the wrapper.
	rt = graph.UnwrapCppSmartPointer(rt)
	rt = strings.TrimPrefix(rt, "const ")
	rt = strings.TrimRight(rt, " &*")
	if i := strings.IndexByte(rt, '<'); i >= 0 {
		rt = strings.TrimSpace(rt[:i])
	}
	return rt
}

func (e *CppExtractor) emitEnum(m parser.QueryResult, filePath, fileID string, result *parser.ExtractionResult, seen map[string]bool) {
	name := m.Captures["enum.name"].Text
	def := m.Captures["enum.def"]
	id := filePath + "::" + name
	if seen[id] {
		return
	}
	seen[id] = true
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: id, Kind: graph.KindType, Name: name,
		FilePath: filePath, StartLine: def.StartLine + 1, EndLine: def.EndLine + 1,
		Language: "cpp", Meta: map[string]any{"type_flavor": "enum"},
	})
	result.Edges = append(result.Edges, &graph.Edge{
		From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: def.StartLine + 1,
	})
}

// emitFunction emits a free function. When the same line was already
// claimed by the class-body walk (seen "_method_L<line>"), this is a
// class method with a bare identifier declarator that was emitted
// through addMethodFromNode — skip the duplicate.
func (e *CppExtractor) emitFunction(m parser.QueryResult, filePath, fileID string, src []byte, result *parser.ExtractionResult, seen map[string]bool) {
	def := m.Captures["func.def"]
	startLine := def.StartLine + 1
	lineKey := filePath + "::_method_L" + fmt.Sprint(startLine)
	if seen[lineKey] {
		return
	}
	if cppTemplateOwnsDefinition(def.Node) {
		return
	}
	name := m.Captures["func.name"].Text
	if m.Captures["func.name"].Node.Type() == "field_identifier" {
		if cppInsideTypeBody(def.Node) {
			return // walkClassBody emits the methods of a class
		}
		if e.scopes != nil {
			if owner := e.scopes.typeAround(int(def.Node.StartByte())); owner != "" {
				e.addMethodFromNode(def.Node, src, filePath, fileID, owner, filePath+"::"+owner, seen, result)
				return
			}
		}
	}
	if e.emitOutOfLineMember(def.Node, startLine, def.EndLine+1, filePath, fileID, src, result, seen) {
		return
	}
	if strings.Contains(name, " ") {
		// `EXPORT std::string to_str() {}` reads like a qualified name.
		if own := extractFuncName(def.Node, src); own != "" {
			name = own
		}
	}
	e.emitFreeFunction(name, def.Node, startLine, def.EndLine+1,
		filePath, fileID, src, result, seen)
}

// emitTemplateFunction emits a free template function definition —
// `template <typename Char> void vprintf(buffer<Char>&, …) {…}` at file or
// namespace scope. Two things need the template_declaration rather than the
// function_definition it wraps: the symbol's span has to cover the
// `template <…>` header, and an explicit specialization declares itself with a
// `render<char>` declarator, a form the plain function_definition patterns
// never reach. A template member declared inside a class or struct body is not
// a free function; walkClassBody emits it.
func (e *CppExtractor) emitTemplateFunction(m parser.QueryResult, filePath, fileID string, src []byte, result *parser.ExtractionResult, seen map[string]bool) {
	def, inner := m.Captures["tmplfn.def"], m.Captures["tmplfn.inner"]
	if def == nil || inner == nil || inner.Node == nil || cppInsideTypeBody(inner.Node) {
		return
	}
	// `template <typename T> void Holder<T>::put(T) {…}` is an out-of-line
	// member, not a free template function — its span is still the
	// template_declaration's, so the header is covered either way.
	if e.emitOutOfLineMember(inner.Node, def.StartLine+1, def.EndLine+1, filePath, fileID, src, result, seen) {
		return
	}
	e.emitFreeFunction(cppFreeTemplateFuncName(inner.Node, src), inner.Node,
		def.StartLine+1, def.EndLine+1, filePath, fileID, src, result, seen)
}

func (e *CppExtractor) emitFreeFunction(name string, fnNode *sitter.Node, startLine, endLine int, filePath, fileID string, src []byte, result *parser.ExtractionResult, seen map[string]bool) {
	if name == "" {
		return
	}
	id := filePath + "::" + name
	if seen[id] {
		id = filePath + "::" + name + "_L" + fmt.Sprint(startLine)
	}
	if seen[id] {
		return
	}
	seen[id] = true
	meta := map[string]any{}
	e.stampCppNamespace(meta, fnNode, nil, src)
	if class := e.enclosingSpecialization(fnNode, src); class != "" {
		meta["scope_specialization"] = class
	}
	// Free-function return type (smart-pointer-unwrapped) seeds chained-factory
	// receiver inference for a bare factory call (`make_widget()->draw()`), the
	// same way addMethodFromNode seeds `Foo::make().x()`.
	if rt := cppReturnType(fnNode, src); rt != "" {
		meta["return_type"] = rt
	}
	stampCppSignature(meta, fnNode, src)
	if cppTemplateOwnsDefinition(fnNode) {
		meta["cpp_template"] = "1"
	}
	result.Nodes = append(result.Nodes, &graph.Node{
		ID: id, Kind: graph.KindFunction, Name: name,
		FilePath: filePath, StartLine: startLine, EndLine: endLine,
		Language: "cpp", Meta: meta,
	})
	result.Edges = append(result.Edges, &graph.Edge{
		From: fileID, To: id, Kind: graph.EdgeDefines, FilePath: filePath, Line: startLine,
	})
}

// cppTemplateOwnsDefinition reports whether a function_definition is emitted by
// the template dispatch instead of the free-function one — true only for a free
// template function, so members inside a class or struct body still come
// through emitFunction.
func cppTemplateOwnsDefinition(fn *sitter.Node) bool {
	if fn == nil {
		return false
	}
	p := fn.Parent()
	return p != nil && p.Type() == "template_declaration" && !cppInsideTypeBody(fn)
}

// cppInsideTypeBody reports whether a node sits in a class / struct body, where
// a definition is a member rather than a free function. The walk stops at the
// first enclosing body-shaped ancestor so a member of a class nested in a
// namespace is not mistaken for a namespace-scope definition.
func cppInsideTypeBody(n *sitter.Node) bool {
	if n == nil {
		return false
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "field_declaration_list":
			return true
		case "translation_unit", "namespace_definition", "declaration_list":
			return false
		}
	}
	return false
}

// cppFreeTemplateFuncName resolves the declarator name of a template function
// definition. Beyond the declarator forms extractFuncName walks, an explicit
// specialization names itself with a template_function declarator
// (`render<char>`). A qualified declarator (`Holder<T>::put`) is an out-of-line
// member, not a free function, so it yields no name here.
func cppFreeTemplateFuncName(fn *sitter.Node, src []byte) string {
	fd := cppFunctionDeclarator(fn.ChildByFieldName("declarator"))
	if fd == nil {
		return ""
	}
	for i, _nc := 0, int(fd.NamedChildCount()); i < _nc; i++ {
		c := fd.NamedChild(i)
		switch c.Type() {
		case "identifier", "operator_name":
			return c.Content(src)
		case "template_function":
			if n := c.ChildByFieldName("name"); n != nil {
				return n.Content(src)
			}
			return ""
		}
	}
	return ""
}

func (e *CppExtractor) emitInclude(m parser.QueryResult, filePath, fileID string, result *parser.ExtractionResult) {
	pathCap := m.Captures["include.path"]
	raw := strings.TrimSpace(pathCap.Text)
	kind := "system"
	if strings.HasPrefix(raw, `"`) {
		kind = "quoted"
	}
	includePath := strings.Trim(raw, `"<>`)
	result.Edges = append(result.Edges, &graph.Edge{
		From:     fileID,
		To:       "unresolved::import::" + includePath,
		Kind:     graph.EdgeImports,
		FilePath: filePath,
		Line:     pathCap.StartLine + 1,
		Meta:     map[string]any{"include_kind": kind},
	})
}

// --- Helpers --------------------------------------------------------

// extractFuncName walks a function_definition node to find the function name.
// It handles both `identifier` (free functions) and `field_identifier` (methods),
// and peels pointer / reference / parenthesized declarator wrappers so a
// pointer-return method (`robj *Cls::bar() {…}`, `Widget &make() {…}`) is not
// dropped — the function_declarator nests one or two levels below the outer
// declarator in those signatures.
func extractFuncName(funcNode *sitter.Node, src []byte) string {
	fd := cppFunctionDeclarator(funcNode.ChildByFieldName("declarator"))
	if fd == nil {
		return ""
	}
	for j, _nc := 0, int(fd.NamedChildCount()); j < _nc; j++ {
		gc := fd.NamedChild(j)
		switch gc.Type() {
		case "identifier", "field_identifier", "destructor_name", "operator_name":
			return gc.Content(src)
		case "qualified_identifier":
			_, name, _ := cppQualifiedParts(gc, src)
			return name
		}
	}
	return ""
}

// cppFunctionDeclarator descends a declarator through pointer / reference /
// parenthesized wrappers to the function_declarator that carries the name, or
// nil when the declarator does not resolve to a function. Bounds the walk so a
// pathological tree cannot loop.
func cppFunctionDeclarator(decl *sitter.Node) *sitter.Node {
	for i := 0; decl != nil && i < 8; i++ {
		switch decl.Type() {
		case "function_declarator":
			return decl
		case "pointer_declarator", "reference_declarator", "parenthesized_declarator":
			decl = cppInnerDeclarator(decl)
		default:
			return nil
		}
	}
	return nil
}

// cppInnerDeclarator returns the declarator nested inside a wrapper declarator:
// the `declarator` field when the grammar names it (pointer_declarator), else
// the first declarator-shaped named child (reference_declarator and
// parenthesized_declarator carry it positionally).
func cppInnerDeclarator(decl *sitter.Node) *sitter.Node {
	if inner := decl.ChildByFieldName("declarator"); inner != nil {
		return inner
	}
	for i, _nc := 0, int(decl.NamedChildCount()); i < _nc; i++ {
		c := decl.NamedChild(i)
		switch c.Type() {
		case "function_declarator", "pointer_declarator", "reference_declarator",
			"parenthesized_declarator", "identifier", "field_identifier",
			"qualified_identifier", "destructor_name", "operator_name":
			return c
		}
	}
	return nil
}

// enclosingCppNamespace walks node up through the tree-sitter AST
// looking for namespace_definition ancestors and concatenates their
// names with "::" (so `namespace a { namespace b { void foo() {} } }`
// produces "a::b"). Anonymous namespaces are skipped — a function
// inside one still belongs to the surrounding namespace for ADL.
//
// Stamped onto every function / method / type node so the resolver's
// scope-based static resolver can prefer same-namespace candidates
// before falling back to directory-locality.
//
// The second result leaves out the inline namespaces, whose members are also
// members of the namespace around them.
func enclosingCppNamespace(node *sitter.Node, src []byte) (full, visible string) {
	if node == nil {
		return "", ""
	}
	var parts, visibleParts []string
	for p := node.Parent(); p != nil; p = p.Parent() {
		if p.Type() != "namespace_definition" {
			continue
		}
		nameNode := p.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		var own, ownVisible []string
		inline := bytes.HasPrefix(src[p.StartByte():p.EndByte()], []byte("inline"))
		for part := range strings.SplitSeq(nameNode.Content(src), "::") {
			name, nestedInline := strings.CutPrefix(strings.TrimSpace(part), "inline ")
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			own = append(own, name)
			if !inline && !nestedInline {
				ownVisible = append(ownVisible, name)
			}
		}
		parts = append(own, parts...)
		visibleParts = append(ownVisible, visibleParts...)
	}
	return strings.Join(parts, "::"), strings.Join(visibleParts, "::")
}

// stampCppNamespace records the namespace of a definition, whose name adds
// qualifier to the namespace around it.
func (e *CppExtractor) stampCppNamespace(meta map[string]any, node *sitter.Node, qualifier []string, src []byte) {
	full, visible := enclosingCppNamespace(node, src)
	if read, readVisible := e.scopes.namespaceAt(int(node.StartByte())); read != full && read != "" {
		read, readVisible = cppJoinNamespace(read, qualifier), cppJoinNamespace(readVisible, qualifier)
		if readVisible != read {
			read += "," + readVisible
		}
		meta["scope_ns_read"] = read
	}
	full, visible = cppJoinNamespace(full, qualifier), cppJoinNamespace(visible, qualifier)
	if full != "" {
		meta["scope_ns"] = full
	}
	if visible != "" && visible != full {
		meta["scope_ns_visible"] = visible
	}
}

// enclosingSpecialization returns the name of the class template whose
// specialization a function is defined in: formatter for one in the body of
// `struct formatter<tm> {}`, which gets no node of its own.
func (e *CppExtractor) enclosingSpecialization(node *sitter.Node, src []byte) string {
	for p := node.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "function_definition", "namespace_definition":
			return ""
		case "class_specifier", "struct_specifier":
			name, body := p.ChildByFieldName("name"), p.ChildByFieldName("body")
			if name == nil || name.Type() != "template_type" || body == nil {
				return ""
			}
			if end := e.scopes.bodyEnd(p, body); end > 0 && int(node.StartByte()) > end {
				return ""
			}
			return cppScopeSegment(name, src)
		}
	}
	return ""
}

// extractCppParentClass returns the name of the direct base class for
// a C++ class_specifier, or "" if the class has no base. Used by the
// scope-based static resolver to walk the inheritance chain when
// resolving `super`-style calls (C++ doesn't have a literal `super`
// keyword, but Base::method() qualifications follow the same chain).
func extractCppParentClass(classNode *sitter.Node, src []byte) string {
	if classNode == nil {
		return ""
	}
	for i, _nc := 0, int(classNode.NamedChildCount()); i < _nc; i++ {
		child := classNode.NamedChild(i)
		if child.Type() != "base_class_clause" {
			continue
		}
		for j, _nc := 0, int(child.NamedChildCount()); j < _nc; j++ {
			sub := child.NamedChild(j)
			switch sub.Type() {
			case "type_identifier", "qualified_identifier":
				return strings.TrimSpace(sub.Content(src))
			}
		}
	}
	return ""
}

// stampCppBases records every direct base of a class or struct, qualified as
// written and without template arguments (`ns::Base<int>` → `ns::Base`), or what
// it stands for if it is an alias of the file.
// scope_parent holds only the first one that is no template.
func stampCppBases(meta map[string]any, typeNode *sitter.Node, src []byte, aliases cppScopeAliases) {
	var bases []string
	for i, _nc := 0, int(typeNode.NamedChildCount()); i < _nc; i++ {
		clause := typeNode.NamedChild(i)
		if clause.Type() != "base_class_clause" {
			continue
		}
		for j, _nc := 0, int(clause.NamedChildCount()); j < _nc; j++ {
			var parts []string
			base := clause.NamedChild(j)
			for base != nil && base.Type() == "qualified_identifier" {
				if scope := base.ChildByFieldName("scope"); scope != nil {
					parts = append(parts, cppScopeSegment(scope, src))
				}
				base = base.ChildByFieldName("name")
			}
			if base != nil && (base.Type() == "type_identifier" || base.Type() == "template_type") {
				parts = append(parts, cppScopeSegment(base, src))
				bases = append(bases, strings.Join(aliases.expandType(parts, typeNode.StartByte()), "::"))
			}
		}
	}
	if len(bases) > 0 {
		meta["scope_bases"] = strings.Join(bases, ",")
	}
}

// extractCppCallArgTypes returns the type-name hints harvested from a
// C++ call_expression's argument list, used to seed Argument-Dependent
// Lookup. We restrict the harvest to the cases where the argument
// type is structurally unambiguous from the call site alone:
//
//   - `new Type(...)`  → "Type"
//   - `Type{...}`      → "Type" (compound literal / temporary)
//   - `Type(arg)`      → "Type" (functional cast / explicit ctor)
//
// Anything else (bare variables, method-chain returns, expressions)
// is skipped — ADL is best-effort here, and a partial type list is
// strictly better than guessing. The resolver treats an empty hint
// set as "no ADL evidence" and falls through to the regular cascade.
func extractCppCallArgTypes(callNode *sitter.Node, src []byte) []string {
	if callNode == nil {
		return nil
	}
	args := callNode.ChildByFieldName("arguments")
	if args == nil {
		return nil
	}
	var out []string
	for i, _nc := 0, int(args.NamedChildCount()); i < _nc; i++ {
		arg := args.NamedChild(i)
		// The parser puts one half of `"text" MACRO` in an ERROR node.
		if arg.Type() == "comment" || arg.IsError() {
			continue
		}
		// The list is split at commas, so template arguments must not have any.
		typeName := strings.ReplaceAll(cppArgTypeHint(arg, src), ",", " ")
		if typeName == "" {
			// Positional placeholder so the overload ranker keeps argument
			// alignment (an unknown arg is compatible with any param). The ADL
			// namespace pass ignores "?" (it yields no namespace).
			typeName = "?"
		}
		out = append(out, typeName)
	}
	return out
}

func cppArgTypeHint(arg *sitter.Node, src []byte) string {
	if arg == nil {
		return ""
	}
	switch arg.Type() {
	case "number_literal":
		if strings.ContainsAny(arg.Content(src), ".eE") && !strings.HasPrefix(arg.Content(src), "0x") {
			return "double"
		}
		return "int"
	case "string_literal", "raw_string_literal", "concatenated_string":
		switch text := arg.Content(src); {
		case strings.HasPrefix(text, "L"):
			return "wstring"
		case strings.HasPrefix(text, "U"):
			return "u32string"
		case strings.HasPrefix(text, "u") && !strings.HasPrefix(text, "u8"):
			return "u16string"
		}
		return "string"
	case "char_literal":
		return "char"
	case "true", "false":
		return "bool"
	case "null", "nullptr":
		return "null"
	case "parameter_pack_expansion":
		return "..."
	case "new_expression":
		if t := arg.ChildByFieldName("type"); t != nil {
			return strings.TrimSpace(t.Content(src))
		}
	case "compound_literal_expression":
		if t := arg.ChildByFieldName("type"); t != nil {
			return strings.TrimSpace(t.Content(src))
		}
	case "call_expression":
		// Functional-cast `Type(arg)`: the function position is a
		// type_identifier or qualified_identifier whose text is the
		// type itself. Distinguishes from regular method calls by
		// checking that the function position resolves to a type
		// name (proper-cased, single-segment) — heuristic but safe
		// because the resolver treats ADL hints as evidence, not
		// truth.
		if f := arg.ChildByFieldName("function"); f != nil {
			switch f.Type() {
			case "type_identifier", "qualified_identifier":
				return strings.TrimSpace(f.Content(src))
			}
		}
	}
	return ""
}

// cppTemporaryType returns the segments of what stands in front of the arguments
// in `a::T(1).c()` or `a::T{1}.c()`, with an empty one first if that starts
// with ::. With parentheses it can be a function as well as a type.
func cppTemporaryType(call *sitter.Node, src []byte) []string {
	fn := call.ChildByFieldName("function")
	if op := fn.ChildByFieldName("operator"); op == nil || op.Content(src) != "." {
		return nil // T(1)->c() calls what operator-> returns
	}
	made := fn.ChildByFieldName("argument")
	for made != nil && made.Type() == "parenthesized_expression" {
		made = made.NamedChild(0)
	}
	if made == nil {
		return nil
	}
	var name *sitter.Node
	switch made.Type() {
	case "call_expression":
		name = made.ChildByFieldName("function")
	case "compound_literal_expression":
		name = made.ChildByFieldName("type")
	}
	segments := cppAliasTarget(name, src)
	if len(segments) > 0 && name.Type() == "qualified_identifier" && name.ChildByFieldName("scope") == nil {
		return append([]string{""}, segments...)
	}
	return segments
}

// cppCallReceiverText returns the receiver expression text of a member call
// `recv.method(...)` / `recv->method(...)` -- the object of the call's
// field_expression -- so a factory chain (`make().with().build()`) can be
// typed by resolveChainType.
func cppCallReceiverText(callNode *sitter.Node, src []byte) string {
	if callNode == nil {
		return ""
	}
	fn := callNode.ChildByFieldName("function")
	if fn == nil || fn.Type() != "field_expression" {
		return ""
	}
	obj := fn.ChildByFieldName("argument")
	if obj == nil && fn.NamedChildCount() > 0 {
		obj = fn.NamedChild(0)
	}
	if obj == nil {
		return ""
	}
	return strings.TrimSpace(obj.Content(src))
}
