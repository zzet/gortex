package languages

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Pinia store instance-method binding. A Pinia component or test reads a store
// via its getter (`const user = useUserStore()`, `let s; beforeEach(() => { s = useUserStore() })`,
// `useUserStore().login()`, or `const { login } = useUserStore()`) and calls
// actions on the instance. The static call graph cannot see which action runs
// because the instance is a runtime object. This pass lexically binds runtime
// store locals to their getter and upgrades or appends a binding-qualified
// store-factory placeholder (`unresolved::<getter>.<member>`) that
// SynthStoreFactory resolves across files. Shared by the JS and TS extractors
// (and, through Vue's <script> delegation, by .vue single-file components).

// piniaAmbiguousGetter marks a variable assigned from conflicting store
// getters or reassigned to a non-store value; calls on an ambiguous local
// emit no store-factory edge rather than guessing.
const piniaAmbiguousGetter = "\x00ambiguous"

func isJSIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_' || b == '$'
}

// hasPiniaGetterToken reports whether src contains a JS/TS identifier matching
// piniaStoreGetterName (`use<NonEmpty>Store`), avoiding AST walks on non-Pinia
// files that merely contain "Store" (NgRx, Redux, domain classes) while still
// covering Nuxt auto-imported getters that have no `pinia` import.
func hasPiniaGetterToken(src []byte) bool {
	const suffix = "Store"
	for i := 0; i < len(src); {
		rel := bytes.Index(src[i:], []byte(suffix))
		if rel < 0 {
			return false
		}
		end := i + rel + len(suffix)
		if end < len(src) && isJSIdentByte(src[end]) {
			i = end
			continue
		}
		start := i + rel
		for start > 0 && isJSIdentByte(src[start-1]) {
			start--
		}
		if end-start > len("useStore") && bytes.HasPrefix(src[start:end], []byte("use")) {
			return true
		}
		i = end
	}
	return false
}

func isPiniaNullishReset(n *sitter.Node, src []byte) bool {
	n = unwrapPiniaExpr(n)
	if n == nil {
		return false
	}
	switch n.Type() {
	case "null", "undefined":
		return true
	case "identifier":
		return n.Content(src) == "undefined"
	}
	return false
}

// piniaStoreGetterName reports whether a callee name is a Pinia store
// getter by the framework convention: `use<Name>Store`.
func piniaStoreGetterName(name string) bool {
	return len(name) > len("useStore") && strings.HasPrefix(name, "use") && strings.HasSuffix(name, "Store")
}

type piniaActionRef struct {
	getter string
	action string
}

type piniaPendingAssign struct {
	node    *sitter.Node
	varName string
	getter  string
}

func unwrapPiniaExpr(n *sitter.Node) *sitter.Node {
	for n != nil {
		switch n.Type() {
		case "await_expression", "parenthesized_expression",
			"as_expression", "satisfies_expression", "non_null_expression":
			n = firstNonCommentNamedChild(n)
		case "type_assertion":
			expr := n.ChildByFieldName("expression")
			if expr == nil {
				seen := 0
				for i := 0; i < int(n.NamedChildCount()); i++ {
					if c := n.NamedChild(i); c != nil && c.Type() != "comment" {
						seen++
						if seen == 2 {
							expr = c
							break
						}
					}
				}
			}
			n = expr
		default:
			return n
		}
	}
	return nil
}

func piniaCallGetter(n *sitter.Node, src []byte) string {
	n = unwrapPiniaExpr(n)
	if n == nil || n.Type() != "call_expression" {
		return ""
	}
	getter := jsCalleeLastName(n.ChildByFieldName("function"), src)
	if !piniaStoreGetterName(getter) {
		return ""
	}
	return getter
}

func isPiniaScopeNode(t string) bool {
	switch t {
	case "program", "statement_block",
		"function_declaration", "generator_function_declaration",
		"function_expression", "function", "generator_function",
		"arrow_function", "method_definition", "catch_clause":
		return true
	}
	return false
}

func enclosingPiniaScope(n *sitter.Node) *sitter.Node {
	for cur := n.Parent(); cur != nil; cur = cur.Parent() {
		if isPiniaScopeNode(cur.Type()) {
			return cur
		}
	}
	return nil
}

// capturePiniaStoreCalls maps runtime Pinia store bindings and chained getter
// calls to binding-qualified store-factory placeholders (`unresolved::<getter>.<member>`),
// upgrading pre-emitted EdgeCalls in place so SQLite keeps via="store-factory"
// metadata. Runs at the tail of Extract so all enclosing function nodes exist.
func capturePiniaStoreCalls(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte) {
	if root == nil || result == nil {
		return
	}
	if !bytes.Contains(src, []byte("Store")) {
		return
	}
	hasDefineStore := bytes.Contains(src, []byte("defineStore"))
	hasGetterToken := hasPiniaGetterToken(src)
	if !hasDefineStore && !hasGetterToken {
		return
	}
	// 0. Tag setup-store actions (returned functions) so they join the
	// store-factory index the options-API path already populates.
	if hasDefineStore {
		tagPiniaSetupStoreActions(result, root, filePath, src)
	}
	if !hasGetterToken {
		return
	}

	// 1. Lexically scoped bindings keyed by scopeNode.Id() (tsitter allocates
	// fresh *sitter.Node wrappers per AST navigation).
	declaredScope := map[uintptr]map[string]bool{}
	scopeGetter := map[uintptr]map[string]string{}
	scopeDestructured := map[uintptr]map[string]piniaActionRef{}
	var pendingAssigns []piniaPendingAssign

	markDeclared := func(scopeID uintptr, varName string) {
		if scopeID == 0 || varName == "" {
			return
		}
		m := declaredScope[scopeID]
		if m == nil {
			m = make(map[string]bool)
			declaredScope[scopeID] = m
		}
		m[varName] = true
	}
	recordScopeGetter := func(scopeID uintptr, varName, getter string) {
		if scopeID == 0 || varName == "" || getter == "" {
			return
		}
		m := scopeGetter[scopeID]
		if m == nil {
			m = make(map[string]string)
			scopeGetter[scopeID] = m
		}
		if cur, exists := m[varName]; exists && cur != getter {
			m[varName] = piniaAmbiguousGetter
			return
		}
		m[varName] = getter
	}
	recordScopeDestructured := func(scopeID uintptr, local, getter, action string) {
		if scopeID == 0 || local == "" || getter == "" || action == "" {
			return
		}
		m := scopeDestructured[scopeID]
		if m == nil {
			m = make(map[string]piniaActionRef)
			scopeDestructured[scopeID] = m
		}
		if cur, exists := m[local]; exists && (cur.getter != getter || cur.action != action) {
			m[local] = piniaActionRef{getter: piniaAmbiguousGetter}
			return
		}
		m[local] = piniaActionRef{getter: getter, action: action}
	}

	piniaWalk(root, func(n *sitter.Node) {
		switch n.Type() {
		case "function_declaration", "generator_function_declaration",
			"function_expression", "function", "generator_function",
			"arrow_function", "method_definition":
			fnID := n.Id()
			visitJSPattern(n.ChildByFieldName("parameters"), src, func(v string) { markDeclared(fnID, v) })
			visitJSPattern(n.ChildByFieldName("parameter"), src, func(v string) { markDeclared(fnID, v) })
			if n.Type() == "function_declaration" || n.Type() == "generator_function_declaration" {
				if fnName := n.ChildByFieldName("name"); fnName != nil {
					if enc := enclosingPiniaScope(n); enc != nil {
						markDeclared(enc.Id(), fnName.Content(src))
					}
				}
			} else if n.Type() == "function_expression" || n.Type() == "function" || n.Type() == "generator_function" {
				if fnName := n.ChildByFieldName("name"); fnName != nil {
					markDeclared(fnID, fnName.Content(src))
				}
			}

		case "catch_clause":
			catchID := n.Id()
			visitJSPattern(n.ChildByFieldName("parameter"), src, func(v string) { markDeclared(catchID, v) })

		case "variable_declarator":
			enc := enclosingPiniaScope(n)
			if enc == nil {
				return
			}
			scopeID := enc.Id()
			nameNode := n.ChildByFieldName("name")
			if nameNode == nil {
				return
			}
			visitJSPattern(nameNode, src, func(v string) { markDeclared(scopeID, v) })
			valNode := n.ChildByFieldName("value")
			getter := piniaCallGetter(valNode, src)
			if getter == "" {
				if valNode != nil && !isPiniaNullishReset(valNode, src) && nameNode.Type() == "identifier" {
					recordScopeGetter(scopeID, nameNode.Content(src), piniaAmbiguousGetter)
				}
				return
			}
			switch nameNode.Type() {
			case "identifier":
				recordScopeGetter(scopeID, nameNode.Content(src), getter)
			case "object_pattern":
				for i, nc := 0, int(nameNode.NamedChildCount()); i < nc; i++ {
					c := nameNode.NamedChild(i)
					if c == nil {
						continue
					}
					switch c.Type() {
					case "shorthand_property_identifier_pattern":
						ident := c.Content(src)
						recordScopeDestructured(scopeID, ident, getter, ident)
					case "object_assignment_pattern":
						if left := c.ChildByFieldName("left"); left != nil &&
							(left.Type() == "shorthand_property_identifier_pattern" || left.Type() == "identifier") {
							ident := left.Content(src)
							recordScopeDestructured(scopeID, ident, getter, ident)
						}
					case "pair_pattern":
						origProp := rtkPairKey(c, src)
						valNode := c.ChildByFieldName("value")
						if valNode != nil && valNode.Type() == "assignment_pattern" {
							valNode = valNode.ChildByFieldName("left")
						}
						if origProp != "" && valNode != nil && valNode.Type() == "identifier" {
							recordScopeDestructured(scopeID, valNode.Content(src), getter, origProp)
						}
					}
				}
			}

		case "assignment_expression":
			left := n.ChildByFieldName("left")
			if left == nil || left.Type() != "identifier" {
				return
			}
			right := n.ChildByFieldName("right")
			if isPiniaNullishReset(right, src) {
				return
			}
			getter := piniaCallGetter(right, src)
			if getter == "" {
				getter = piniaAmbiguousGetter
			}
			pendingAssigns = append(pendingAssigns, piniaPendingAssign{
				node:    n,
				varName: left.Content(src),
				getter:  getter,
			})
		}
	})

	for _, pa := range pendingAssigns {
		immediate := enclosingPiniaScope(pa.node)
		if immediate == nil {
			continue
		}
		targetID := immediate.Id()
		for cur := immediate; cur != nil; cur = enclosingPiniaScope(cur) {
			if declaredScope[cur.Id()][pa.varName] {
				targetID = cur.Id()
				break
			}
		}
		recordScopeGetter(targetID, pa.varName, pa.getter)
		if m := scopeDestructured[targetID]; m != nil {
			if _, exists := m[pa.varName]; exists {
				m[pa.varName] = piniaActionRef{getter: piniaAmbiguousGetter}
			}
		}
	}

	// 2. `<local>.member(...)`, `useXStore().member(...)`, and destructured
	// `member(...)` → binding-qualified store-factory placeholder.
	funcRanges := buildFuncRanges(result)
	seen := map[string]bool{}
	piniaWalk(root, func(call *sitter.Node) {
		if call.Type() != "call_expression" {
			return
		}
		fn := unwrapPiniaExpr(call.ChildByFieldName("function"))
		if fn == nil {
			return
		}
		var getter, member, objName, destructuredLocal string
		switch fn.Type() {
		case "member_expression":
			prop := fn.ChildByFieldName("property")
			if prop == nil {
				return
			}
			member = prop.Content(src)
			if member == "" {
				return
			}
			obj := unwrapPiniaExpr(fn.ChildByFieldName("object"))
			if obj == nil {
				return
			}
			if obj.Type() == "identifier" {
				objName = obj.Content(src)
				for cur := enclosingPiniaScope(call); cur != nil; cur = enclosingPiniaScope(cur) {
					sid := cur.Id()
					if g := scopeGetter[sid][objName]; g != "" {
						if g != piniaAmbiguousGetter {
							getter = g
						}
						break
					}
					if declaredScope[sid][objName] {
						break
					}
				}
			} else if g := piniaCallGetter(obj, src); g != "" {
				getter = g
			}
		case "identifier":
			fnName := fn.Content(src)
			if fnName == "" {
				return
			}
			for cur := enclosingPiniaScope(call); cur != nil; cur = enclosingPiniaScope(cur) {
				sid := cur.Id()
				if ref, ok := scopeDestructured[sid][fnName]; ok && ref.getter != "" {
					if ref.getter != piniaAmbiguousGetter {
						getter = ref.getter
						member = ref.action
						destructuredLocal = fnName
					}
					break
				}
				if declaredScope[sid][fnName] {
					break
				}
			}
		}
		if getter == "" || member == "" {
			return
		}

		line := int(call.StartPoint().Row) + 1
		from := findEnclosingFunc(funcRanges, line)
		if from == "" {
			from = filePath
		}
		k := from + "\x00" + strconv.Itoa(line) + "\x00" + getter + "\x00" + member
		if seen[k] {
			return
		}
		seen[k] = true

		placeholder := "unresolved::" + getter + "." + member
		for _, e := range result.Edges {
			if e == nil || e.Kind != graph.EdgeCalls {
				continue
			}
			if e.Meta != nil && e.Meta["via"] == "store-factory" {
				continue
			}
			if e.From != from || e.FilePath != filePath || e.Line != line {
				continue
			}
			if destructuredLocal != "" {
				if e.To != "unresolved::"+destructuredLocal {
					continue
				}
			} else {
				if e.To != "unresolved::*."+member {
					continue
				}
				var rn string
				if e.Meta != nil {
					rn, _ = e.Meta["receiver_name"].(string)
				}
				if objName != "" {
					if rn != "" && rn != objName {
						continue
					}
				} else if rn != "" {
					continue
				}
			}
			meta := map[string]any{
				"via":           "store-factory",
				"store_binding": getter,
				"store_action":  member,
			}
			if e.Meta != nil {
				if ru, ok := e.Meta["return_usage"]; ok && ru != nil {
					meta["return_usage"] = ru
				}
			}
			e.To = placeholder
			e.Meta = meta
			return
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From:     from,
			To:       placeholder,
			Kind:     graph.EdgeCalls,
			FilePath: filePath,
			Line:     line,
			Meta: map[string]any{
				"via":           "store-factory",
				"store_binding": getter,
				"store_action":  member,
			},
		})
	})
}

// tagPiniaSetupStoreActions stamps the functions a setup-style
// `defineStore('id', () => { function login(){} return { login } })`
// returns with Meta["store_factory"], so the same ResolveStoreFactoryCalls
// index that the options-API (`actions: {...}`) path feeds also covers
// setup stores. Options-API stores (object 2nd arg) are untouched here —
// they are already tagged by the store-factory extractor.
func tagPiniaSetupStoreActions(result *parser.ExtractionResult, root *sitter.Node, filePath string, src []byte) {
	piniaWalk(root, func(n *sitter.Node) {
		if n.Type() != "variable_declarator" {
			return
		}
		name := n.ChildByFieldName("name")
		init := n.ChildByFieldName("value")
		if name == nil || name.Type() != "identifier" || init == nil || init.Type() != "call_expression" {
			return
		}
		getter := name.Content(src)
		if !piniaStoreGetterName(getter) || jsCalleeLastName(init.ChildByFieldName("function"), src) != "defineStore" {
			return
		}
		setupFn := piniaSetupFn(init)
		if setupFn == nil {
			return
		}
		obj := rtkReturnedObject(setupFn)
		if obj == nil {
			return
		}
		returned := map[string]bool{}
		for i, _nc := 0, int(obj.NamedChildCount()); i < _nc; i++ {
			c := obj.NamedChild(i)
			if c == nil {
				continue
			}
			switch c.Type() {
			case "pair":
				if k := rtkPairKey(c, src); k != "" {
					returned[k] = true
				}
			case "shorthand_property_identifier", "shorthand_property_identifier_pattern":
				returned[c.Content(src)] = true
			}
		}
		if len(returned) == 0 {
			return
		}
		for _, nd := range result.Nodes {
			if nd == nil || nd.FilePath != filePath || !returned[nd.Name] {
				continue
			}
			switch nd.Kind {
			case graph.KindFunction, graph.KindMethod, graph.KindVariable:
				if nd.Meta == nil {
					nd.Meta = map[string]any{}
				}
				if _, has := nd.Meta["store_factory"]; !has {
					nd.Meta["store_factory"] = getter
					nd.Meta["store_member"] = nd.Name
				}
			}
		}
	})
}

// piniaSetupFn returns the setup function argument of a defineStore call —
// the arrow/function 2nd argument of a setup store. Returns nil for the
// options-API form (object 2nd argument).
func piniaSetupFn(call *sitter.Node) *sitter.Node {
	args := call.ChildByFieldName("arguments")
	if args == nil {
		return nil
	}
	for i, _nc := 0, int(args.NamedChildCount()); i < _nc; i++ {
		c := args.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "arrow_function", "function_expression", "function":
			return c
		}
	}
	return nil
}

// piniaWalk visits n and all its named descendants.
func piniaWalk(n *sitter.Node, fn func(*sitter.Node)) {
	if n == nil {
		return
	}
	fn(n)
	for i, _nc := 0, int(n.NamedChildCount()); i < _nc; i++ {
		piniaWalk(n.NamedChild(i), fn)
	}
}
