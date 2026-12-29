package languages

import (
	"strings"
	"unicode"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Async-chain receiver descriptors.
//
// rustAsyncChainExpr recognises one narrow receiver shape: a call chain
// carrying at least one await or fallible transition, e.g.
//
//	Store::connect().await?.prepare().load()
//	maker.refresh().await.unwrap().load()
//	s.lookup().unwrap().load()
//	Store::new().start_async().await.load()
//	make_store().await?.load()
//
// It returns a pipe-separated descriptor
// (kind|owner|baseMethod|baseFlags|intermediateHops) for the resolver's
// Rust async-chain walk, or "" when the syntax does not prove the shape.
// Flags are "a" for await plus an optional transition: "?" (try),
// "u" (unwrap) or "e" (expect). Kinds are "scoped" (Type::method),
// "self"/"var" (a method on a proven receiver) and "free" (a bare
// function call). A chain with neither an await nor a transition is an
// ordinary synchronous chain and is left to the existing chain helpers.
// The innermost hop need not be the awaited one: a synchronous
// fallible hop (or a synchronous factory feeding an awaited method)
// is exactly the intermediate shape this walk proves hop by hop.
//
// The descriptor is purely syntactic (plus the receiver type of a plain
// variable, resolved by the caller's closure). Whether each named
// method is async, what return shell it declares, and which type that
// shell produces is proven by the resolver walk against the graph —
// return shells are stamped on declarations below from the AST, never
// re-parsed from signature text.

type rustAsyncHop struct {
	name  string
	flags string
}

func rustAsyncFlags(await bool, trans string) string {
	if await {
		return "a" + trans
	}
	return trans
}

func rustAsyncIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
		if i == 0 && unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// rustAsyncChainExpr builds the descriptor for a receiver (or let RHS)
// expression. lookupVar resolves a plain variable receiver name at a
// specific site to its proven type, or "" when unknown; it is supplied
// by the caller (see rustAsyncLexicalVarType) so precedence stays
// lexical instead of falling back to a file-wide name map.
type rustAsyncVarLookup func(site *sitter.Node, name string) string

func rustAsyncChainExpr(expr *sitter.Node, src []byte, lookupVar rustAsyncVarLookup) string {
	if expr == nil {
		return ""
	}
	var hops []rustAsyncHop // collected outer-to-inner
	var baseKind, baseOwner string
	pendingAwait := false
	pendingTrans := ""
	finished := false
	node := expr
	for iter := 0; iter < 24 && !finished; iter++ {
		if node == nil {
			return ""
		}
		switch node.Type() {
		case "parenthesized_expression":
			if node.NamedChildCount() != 1 {
				return ""
			}
			node = node.NamedChild(0)
		case "try_expression":
			// `expr?` binds outside the await: `call().await?`.
			if pendingTrans != "" || pendingAwait || node.NamedChildCount() != 1 {
				return ""
			}
			pendingTrans = "?"
			node = node.NamedChild(0)
		case "await_expression":
			if pendingAwait || node.NamedChildCount() != 1 {
				return ""
			}
			pendingAwait = true
			node = node.NamedChild(0)
		case "call_expression":
			fn := node.ChildByFieldName("function")
			if fn == nil {
				return ""
			}
			if fn.Type() == "generic_function" {
				inner := fn.ChildByFieldName("function")
				if inner == nil {
					return ""
				}
				fn = inner
			}
			switch fn.Type() {
			case "field_expression":
				field := fn.ChildByFieldName("field")
				val := fn.ChildByFieldName("value")
				if field == nil || field.Type() != "field_identifier" || val == nil {
					return ""
				}
				name := field.Content(src)
				if name == "unwrap" || name == "expect" {
					// A transition on the hop inside, never a hop
					// itself: `call().await.unwrap()`. A transition
					// inside an await (`call().unwrap().await`) is
					// not the proven shape.
					if pendingTrans != "" || pendingAwait {
						return ""
					}
					if name == "unwrap" {
						pendingTrans = "u"
					} else {
						pendingTrans = "e"
					}
					node = val
					continue
				}
				if !rustAsyncIdent(name) || len(hops) >= 8 {
					return ""
				}
				hops = append(hops, rustAsyncHop{name, rustAsyncFlags(pendingAwait, pendingTrans)})
				pendingAwait, pendingTrans = false, ""
				node = val
			case "scoped_identifier":
				owner, method, ok := rustAsyncScopedBase(fn.Content(src), expr, src)
				if !ok || len(hops) >= 8 {
					return ""
				}
				baseKind, baseOwner = "scoped", owner
				hops = append(hops, rustAsyncHop{method, rustAsyncFlags(pendingAwait, pendingTrans)})
				finished = true
			case "identifier":
				name := fn.Content(src)
				if !rustAsyncIdent(name) || len(hops) >= 8 {
					return ""
				}
				// A bare call on a bound value is a callable
				// variable, not evidence of a free function.
				if lookupVar != nil && lookupVar(fn, name) != "" {
					return ""
				}
				if rustCallHasLocalBinding(node, name, src) {
					return ""
				}
				baseKind, baseOwner = "free", ""
				hops = append(hops, rustAsyncHop{name, rustAsyncFlags(pendingAwait, pendingTrans)})
				finished = true
			default:
				return ""
			}
		default:
			// The receiver of the innermost method hop: `self`, a
			// plain variable, or nothing we can type.
			owner, kind, ok := rustAsyncTypedBase(node, expr, src, lookupVar)
			if !ok {
				return ""
			}
			baseKind, baseOwner = kind, owner
			finished = true
		}
	}
	if !finished || baseKind == "" || len(hops) == 0 {
		return ""
	}
	// Reverse to innermost-first; the innermost hop is the base call.
	for i, j := 0, len(hops)-1; i < j; i, j = i+1, j-1 {
		hops[i], hops[j] = hops[j], hops[i]
	}
	marked := false
	for _, h := range hops {
		if h.flags != "" {
			marked = true
			break
		}
	}
	if !marked {
		return "" // no await and no fallible transition: an ordinary chain
	}
	tokens := make([]string, 0, len(hops)-1)
	for _, h := range hops[1:] {
		tokens = append(tokens, h.name+":"+h.flags)
	}
	return baseKind + "|" + baseOwner + "|" + hops[0].name + "|" + hops[0].flags + "|" + strings.Join(tokens, ",")
}

// rustAsyncScopedBase splits a scoped callee into its qualifier path and
// method name. `Self::method` is resolved to the enclosing impl owner;
// any other `Self` segment, turbofish generics, or non-identifier
// segment is refused.
func rustAsyncScopedBase(text string, expr *sitter.Node, src []byte) (owner, method string, ok bool) {
	text = strings.Join(strings.Fields(text), "")
	segments := strings.Split(text, "::")
	if len(segments) < 2 {
		return "", "", false
	}
	method = segments[len(segments)-1]
	if !rustAsyncIdent(method) {
		return "", "", false
	}
	ownerSegs := segments[:len(segments)-1]
	for _, seg := range ownerSegs {
		if !rustAsyncIdent(seg) {
			return "", "", false
		}
	}
	owner = strings.Join(ownerSegs, "::")
	if owner == "Self" {
		resolved := rustAsyncSelfOwner(expr, src, false)
		if resolved == "" {
			return "", "", false
		}
		return resolved, method, true
	}
	if strings.Contains(owner, "Self") {
		return "", "", false
	}
	return owner, method, true
}

// rustAsyncSelfOwner returns the enclosing impl type for `self`/`Self`
// in expr's function. keepPath preserves a qualified impl type;
// otherwise the last path segment is used (the scoped-qualifier form,
// where the resolver looks the method up by owner name).
func rustAsyncSelfOwner(expr *sitter.Node, src []byte, keepPath bool) string {
	fn := findEnclosingRustContainer(expr, "function_item")
	if fn == nil {
		return ""
	}
	owner := rustImplMethodReceiver(fn, src)
	if owner == "" {
		return ""
	}
	owner = rustAsyncStripGenerics(owner)
	if keepPath {
		return owner
	}
	if i := strings.LastIndex(owner, "::"); i >= 0 {
		owner = owner[i+2:]
	}
	return owner
}

func rustAsyncStripGenerics(t string) string {
	t = strings.TrimSpace(t)
	if i := strings.Index(t, "<"); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	return t
}

func rustAsyncTypedBase(node, expr *sitter.Node, src []byte, lookupVar rustAsyncVarLookup) (owner, kind string, ok bool) {
	text := strings.TrimSpace(node.Content(src))
	if node.Type() == "self" || text == "self" {
		owner = rustAsyncSelfOwner(expr, src, true)
		if owner == "" {
			return "", "", false
		}
		return owner, "self", true
	}
	if node.Type() != "identifier" || !rustAsyncIdent(text) || lookupVar == nil {
		return "", "", false
	}
	t := lookupVar(node, text)
	if t == "" {
		return "", "", false
	}
	t = rustAsyncStripGenerics(t)
	if i := strings.LastIndex(t, "::"); i >= 0 {
		t = t[i+2:]
	}
	if !rustAsyncIdent(t) {
		return "", "", false
	}
	return t, "var", true
}

// rustAsyncBoundLocals records async-chain descriptors for let bindings
// whose RHS is an awaited or unwrapped call chain, keyed by enclosing
// function then binding name. The same conservative shadowing rule as
// the synchronous fallible locals applies: any other binding of the
// name in the function discards the hint, and two different descriptors
// for one name are ambiguous. Explicitly typed bindings are left to the
// type environment.
func rustAsyncBoundLocals(lets []rustDeferredLet, ranges []funcRange, src []byte, lookupVar func(callerID string, site *sitter.Node, name string) string) map[string]map[string]string {
	var out map[string]map[string]string
	ambiguous := make(map[string]bool)
	for _, binding := range lets {
		if binding.value == nil || binding.typeRaw != "" || binding.name == "" {
			continue
		}
		caller := findEnclosingFunc(ranges, binding.line)
		if caller == "" {
			continue
		}
		key := caller + "\x00" + binding.name
		if ambiguous[key] {
			continue
		}
		// Descriptor first: the shadow check walks the whole enclosing
		// function, so it runs only for bindings that actually are
		// async/fallible chains.
		desc := rustAsyncChainExpr(binding.value, src, func(site *sitter.Node, name string) string {
			return lookupVar(caller, site, name)
		})
		if desc == "" || rustFallibleBindingMayBeShadowed(binding.value, binding.name, src) {
			continue
		}
		if out == nil {
			out = make(map[string]map[string]string)
		}
		if out[caller] == nil {
			out[caller] = make(map[string]string)
		}
		if prev, exists := out[caller][binding.name]; exists && prev != desc {
			delete(out[caller], binding.name)
			ambiguous[key] = true
			continue
		}
		out[caller][binding.name] = desc
	}
	return out
}

// --- Return-shell stamps on declarations ------------------------------
//
// rustStampReturnShell writes Meta["rust_return_shell"] ("result",
// "option" or "bare") and Meta["rust_return_inner"] (the produced type:
// "Self", a bare type name proven to belong to the declaring module, or
// a qualified crate::/self::/super:: path) on a function/method node,
// read from the tree-sitter return-type AST. The resolver walk consumes
// these stamps instead of re-parsing signature text. A shell head is
// stamped only when it is the standard prelude shell in the declaring
// module: a local or imported type also named Result/Option (or a
// shadowed std/core, a glob import, or #![no_implicit_prelude] for the
// bare forms) leaves the declaration unstamped, so lookalike wrappers
// never drive a chain hop. Unknown return shapes (references, tuples,
// impl Trait, compiler wrappers) are likewise left unstamped.
func rustStampReturnShell(meta map[string]any, fn *sitter.Node, src []byte) {
	ret := fn.ChildByFieldName("return_type")
	if ret == nil {
		return
	}
	module := rustModuleBody(fn)
	if ret.Type() == "generic_type" && ret.NamedChildCount() >= 2 {
		head, args := ret.NamedChild(0), ret.NamedChild(1)
		if head != nil && args != nil && args.Type() == "type_arguments" && args.NamedChildCount() > 0 {
			headText := strings.Join(strings.Fields(head.Content(src)), "")
			if shell := rustStandardReturnShell(headText, module, src); shell != "" {
				inner, ok := rustReturnInnerIdentity(args.NamedChild(0), fn, src)
				if !ok {
					return
				}
				meta["rust_return_shell"] = shell
				meta["rust_return_inner"] = inner
				return
			}
		}
	}
	if inner, ok := rustReturnInnerIdentity(ret, fn, src); ok {
		meta["rust_return_shell"] = "bare"
		meta["rust_return_inner"] = inner
	}
}

func rustStandardReturnShell(head string, module *sitter.Node, src []byte) string {
	switch head {
	case "Result":
		if module != nil && !rustNoImplicitPrelude(module, src) && !rustScopeMayBind(module, "Result", src) {
			return "result"
		}
	case "::std::result::Result", "::core::result::Result":
		return "result"
	case "std::result::Result":
		if module != nil && !rustScopeMayBind(module, "std", src) {
			return "result"
		}
	case "core::result::Result":
		if module != nil && !rustScopeMayBind(module, "core", src) {
			return "result"
		}
	case "Option":
		if module != nil && !rustNoImplicitPrelude(module, src) && !rustScopeMayBind(module, "Option", src) {
			return "option"
		}
	case "::std::option::Option", "::core::option::Option":
		return "option"
	case "std::option::Option":
		if module != nil && !rustScopeMayBind(module, "std", src) {
			return "option"
		}
	case "core::option::Option":
		if module != nil && !rustScopeMayBind(module, "core", src) {
			return "option"
		}
	}
	return ""
}

// rustNoImplicitPrelude reports whether module or an enclosing module
// carries a leading #![no_implicit_prelude] inner attribute. Only
// leading attribute items of each enclosing module scope are scanned,
// so the check stays bounded instead of scanning the whole file per
// declaration.
func rustNoImplicitPrelude(module *sitter.Node, src []byte) bool {
	for scope := module; scope != nil; {
		for i := 0; i < int(scope.NamedChildCount()); i++ {
			child := scope.NamedChild(i)
			if child == nil || child.Type() != "attribute_item" {
				break
			}
			if strings.Contains(child.Content(src), "no_implicit_prelude") {
				return true
			}
		}
		scope = rustModuleBody(scope)
	}
	return false
}

// rustReturnInnerIdentity reduces a return/inner type node to the type
// identity the resolver may continue a chain on. Qualified paths are
// stamped verbatim (the resolver proves crate::/self::/super:: module
// identity anchored at the declaring node and refuses every other
// head); a bare name is stamped only when the declaring module owns
// the type or binds it through an explicit use, with the use source
// path stamped instead — a bare name the module cannot account for
// stays unstamped rather than falling back to a same-named type
// elsewhere.
func rustReturnInnerIdentity(t *sitter.Node, fn *sitter.Node, src []byte) (string, bool) {
	if t == nil {
		return "", false
	}
	if t.Type() == "generic_type" {
		head := t.NamedChild(0)
		if head == nil {
			return "", false
		}
		text := strings.Join(strings.Fields(head.Content(src)), "")
		last := text
		if i := strings.LastIndex(text, "::"); i >= 0 {
			last = text[i+2:]
		}
		switch last {
		case "Box", "Rc", "Arc", "Pin", "Mutex", "RwLock", "Cell", "RefCell", "OnceCell", "MaybeUninit":
			return "", false
		}
		return rustProvenTypePath(text, fn, src)
	}
	text := strings.Join(strings.Fields(t.Content(src)), "")
	if text == "Self" {
		return "Self", true
	}
	return rustProvenTypePath(text, fn, src)
}

func rustProvenTypePath(text string, fn *sitter.Node, src []byte) (string, bool) {
	segments := strings.Split(strings.TrimPrefix(text, "::"), "::")
	for _, seg := range segments {
		if !rustAsyncIdent(seg) {
			return "", false
		}
	}
	last := segments[len(segments)-1]
	if len(last) < 2 || last[0] < 'A' || last[0] > 'Z' {
		return "", false
	}
	if len(segments) > 1 {
		return strings.Join(segments, "::"), true
	}
	module := rustModuleBody(fn)
	if module == nil {
		return "", false
	}
	if rustOwnsNominalType(module, text, src) {
		return text, true
	}
	if source := rustUseBindingSource(module, text, src); source != "" {
		return source, true
	}
	return "", false
}

// rustUseBindingSource returns the source path a use declaration in
// module binds to the local name name, or "" when no explicit binding
// proves it. Glob bindings prove nothing and are skipped.
func rustUseBindingSource(module *sitter.Node, name string, src []byte) string {
	for i := 0; i < int(module.NamedChildCount()); i++ {
		item := module.NamedChild(i)
		if item.Type() != "use_declaration" {
			continue
		}
		arg := item.ChildByFieldName("argument")
		if arg == nil {
			continue
		}
		text := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == '\t' {
				return -1
			}
			return r
		}, arg.Content(src))
		for _, full := range rustExpandUseText(strings.TrimSpace(text)) {
			source, local, ok := strings.Cut(full, " as ")
			if !ok {
				source, local = full, full
				if j := strings.LastIndex(source, "::"); j >= 0 {
					local = source[j+2:]
				}
			}
			source = strings.Join(strings.Fields(source), "")
			local = strings.TrimSpace(local)
			if local != name || source == "" || source == name || strings.Contains(source, "*") {
				continue
			}
			valid := true
			for _, seg := range strings.Split(source, "::") {
				if !rustAsyncIdent(seg) {
					valid = false
					break
				}
			}
			if valid {
				return source
			}
		}
	}
	return ""
}

func rustExpandUseText(text string) []string {
	i := strings.Index(text, "::{")
	if i < 0 {
		return []string{text}
	}
	rest := text[i+3:]
	j := strings.Index(rest, "}")
	if j < 0 {
		return nil
	}
	if strings.TrimSpace(rest[j+1:]) != "" {
		return nil
	}
	var out []string
	for _, item := range strings.Split(rest[:j], ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, rustExpandUseText(text[:i]+"::"+item)...)
		}
	}
	return out
}

// rustAsyncLexicalVarType resolves a variable receiver name at site
// (the identifier occurrence) lexically: the nearest preceding let
// binding in an enclosing block wins, pattern bindings (match, for,
// if-let, closure parameters) shadow instead of falling through, and
// the enclosing function's typed parameters are the outermost source.
// An untyped or otherwise unproven nearest binding yields "" rather
// than guessing from an outer scope or a file-wide name environment.
// fallible holds the caller's proven synchronous fallible-constructor
// types.
type rustAsyncLetKey struct {
	block uint32
	name  string
}

// rustAsyncLetIndex groups let bindings by their enclosing block so a
// lexical lookup touches only the block's bindings for the name, not
// every let in the file. Nil-initializer lets cannot be anchored to a
// block by value and are kept apart for a line-containment check.
type rustAsyncLetIndex struct {
	byBlock  map[rustAsyncLetKey][]*rustDeferredLet
	deferred []*rustDeferredLet
}

func newRustAsyncLetIndex(lets []rustDeferredLet) rustAsyncLetIndex {
	idx := rustAsyncLetIndex{byBlock: make(map[rustAsyncLetKey][]*rustDeferredLet)}
	for i := range lets {
		l := &lets[i]
		if l.value == nil {
			idx.deferred = append(idx.deferred, l)
			continue
		}
		for p := l.value.Parent(); p != nil; p = p.Parent() {
			if p.Type() == "block" {
				key := rustAsyncLetKey{block: p.StartByte(), name: l.name}
				idx.byBlock[key] = append(idx.byBlock[key], l)
				break
			}
		}
	}
	return idx
}

func rustAsyncLexicalVarType(idx rustAsyncLetIndex, params, fallible map[string]string, site *sitter.Node, name string, src []byte) string {
	if site == nil {
		return ""
	}
	for n := site; n != nil; n = n.Parent() {
		switch n.Type() {
		case "block":
			var best *rustDeferredLet
			for _, l := range idx.byBlock[rustAsyncLetKey{block: n.StartByte(), name: name}] {
				if rustAsyncLetVisibleAt(l, site) {
					best = l // source order; the last visible wins
				}
			}
			if best == nil {
				for _, l := range idx.deferred {
					if l.name == name && rustAsyncLetLineIn(l, n, site) {
						best = l
					}
				}
			}
			if best != nil {
				if best.typeRaw != "" {
					return best.explicit
				}
				if t := fallible[name]; t != "" {
					return t
				}
				if best.value != nil {
					return inferTypeFromRustExpr(best.value, src)
				}
				return ""
			}
		case "closure_expression":
			if p := n.ChildByFieldName("parameters"); p != nil && containsRustIdentifier(p.Content(src), name) {
				return rustAsyncClosureParamType(p, name, src)
			}
		case "for_expression", "match_arm":
			if n.Type() == "for_expression" && !rustPatternBodyContains(n, site) {
				continue
			}
			if p := n.ChildByFieldName("pattern"); p != nil && rustPatternBinds(p, name, src) {
				return ""
			}
		case "if_expression", "while_expression":
			if cond := n.ChildByFieldName("condition"); cond != nil && cond.Type() == "let_condition" && rustPatternBodyContains(n, site) {
				if p := cond.ChildByFieldName("pattern"); p != nil && rustPatternBinds(p, name, src) {
					return ""
				}
			}
		case "function_item", "function_signature_item":
			return params[name]
		}
	}
	return ""
}

// rustAsyncLetVisibleAt reports whether an indexed let is declared
// before site. A let whose own RHS contains site refers outward, so
// it does not count for occurrences inside its initializer.
func rustAsyncLetVisibleAt(l *rustDeferredLet, site *sitter.Node) bool {
	if site.StartByte() >= l.value.StartByte() && site.EndByte() <= l.value.EndByte() {
		return false
	}
	return l.value.StartByte() < site.StartByte()
}

// rustAsyncLetLineIn checks a no-initializer let by line containment
// in block before site (only typed lets reach here without a value).
func rustAsyncLetLineIn(l *rustDeferredLet, block, site *sitter.Node) bool {
	line := int(site.StartPoint().Row) + 1
	return l.line >= int(block.StartPoint().Row)+1 && l.line <= int(block.EndPoint().Row)+1 && l.line <= line
}

func rustAsyncClosureParamType(params *sitter.Node, name string, src []byte) string {
	for child := range params.NamedChildren() {
		if child == nil || child.Type() != "parameter" {
			continue
		}
		if pat := child.ChildByFieldName("pattern"); pat != nil && pat.Content(src) == name {
			if ty := child.ChildByFieldName("type"); ty != nil {
				return normalizeRustTypeName(ty.Content(src))
			}
		}
	}
	return ""
}

// rustAsyncReceiverDescriptor returns the async-chain descriptor for a
// deferred selector call: the bound-let descriptor for a plain
// receiver name, or the direct-chain descriptor derived from the
// call's context node. It returns "" when neither proves a chain.
func rustAsyncReceiverDescriptor(c rustDeferredCall, callerID string, asyncBound map[string]map[string]string, src []byte, lookupVar rustAsyncVarLookup) string {
	if desc := asyncBound[callerID][c.receiver]; desc != "" {
		return desc
	}
	if !strings.Contains(c.receiver, ".") && !strings.Contains(c.receiver, "(") {
		return ""
	}
	return rustAsyncChainExpr(rustAsyncCallReceiver(c.callContext), src, lookupVar)
}

// rustAsyncCallReceiver extracts the receiver expression from a
// selector call node (its field-expression value), unwrapping a
// generic-function callee. It returns nil for non-call contexts
// (macro-recovered sites carry no parsed call node).
func rustAsyncCallReceiver(call *sitter.Node) *sitter.Node {
	if call == nil || call.Type() != "call_expression" {
		return nil
	}
	fn := call.ChildByFieldName("function")
	if fn != nil && fn.Type() == "generic_function" {
		fn = fn.ChildByFieldName("function")
	}
	if fn == nil || fn.Type() != "field_expression" {
		return nil
	}
	return fn.ChildByFieldName("value")
}
