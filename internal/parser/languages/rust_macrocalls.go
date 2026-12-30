package languages

import (
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Rust's grammar does not parse macro arguments as expressions: every
// `macro_invocation` carries an opaque `token_tree` of raw tokens. A
// call written inside one is therefore invisible to a query over
// `call_expression`, and the amount hiding there is not marginal —
// across 4,000 files of real crate source there are 68,551 macro
// invocations concealing 65,525 call sites, against 238,457 call edges
// the extractor finds everywhere else. Test suites suffer worst: 42,511
// of those invocations are `assert*!`, so the call that a `#[test]`
// actually exercises is precisely the one that goes unrecorded.
//
// scanRustMacroCalls recovers them by walking the token stream for the
// three call shapes Rust can spell, using the anonymous `.` / `::`
// separator tokens to tell them apart.

// A token tree can see the invocation's enclosing bindings, or a closure's
// own parameters. The zero value prevents lookup through an uncertain scope.
type rustMacroScope struct {
	site   *sitter.Node
	params map[string]string
	// Expand a macro-local let (let cmd = dir.command()) at each use.
	chains map[string]rustMacroChain
}

type rustMacroChain struct {
	expr     string
	rootType string
}

// rustPatternMacros are macros whose token tree holds patterns, cfg
// predicates or literal text rather than expressions. Scanning them
// mints calls to things that are not functions — `matches!(x, Some(_))`
// would otherwise report a call to `Some`, and `cfg!(any(unix, windows))`
// a call to `any`.
var rustPatternMacros = map[string]bool{
	"cfg": true, "cfg_if": true, "cfg_attr": true, "cfg_match": true,
	"derive": true, "stringify": true, "concat": true, "concat_idents": true,
	"include": true, "include_str": true, "include_bytes": true,
	"env": true, "option_env": true, "line": true, "file": true,
	"column": true, "module_path": true, "compile_error": true,
}

// rustNonCallIdents are prelude constructors that dominate macro bodies
// but carry no call-graph value: `assert_eq!(f(), Ok(3))` is a statement
// about `f`, not about `Ok`. Across the sample corpus these three alone
// accounted for 5,733 of 17,322 plain-call hits.
var rustNonCallIdents = map[string]bool{
	"Some": true, "Ok": true, "Err": true,
}

// scanRustMacroCalls walks the token trees of a macro_invocation and
// appends every call site it can identify.
func scanRustMacroCalls(inv *sitter.Node, src []byte, out *[]rustDeferredCall) {
	if inv == nil {
		return
	}
	macroName := ""
	if mn := inv.ChildByFieldName("macro"); mn != nil {
		macroName = rustLastPathSegment(mn.Content(src))
	}
	if rustPatternMacros[macroName] {
		return
	}
	for i := 0; i < int(inv.ChildCount()); i++ {
		c := inv.Child(i)
		if c != nil && c.Type() == "token_tree" {
			scanRustTokenTree(c, src, macroName, rustMacroScope{site: inv}, out)
		}
	}
}

// scanRustTokenTree is the recursive token walk. It looks for an
// identifier immediately followed by a parenthesised token tree, then
// classifies the site by the token that precedes the identifier.
func scanRustTokenTree(tt *sitter.Node, src []byte, macroName string, scope rustMacroScope, out *[]rustDeferredCall) {
	n := int(tt.ChildCount())
	matchInfo := rustMacroMatchBodyInfo(tt, src, macroName)
	ownBindings := false
	pendingLet := 0
	block, armStart := 0, 1
	var beforeArm *rustMacroScope
	for i := 0; i < n; i++ {
		if i >= matchInfo.patLo && i < matchInfo.patHi {
			continue
		}
		c := tt.Child(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "token_tree":
			child := scope
			if c.Child(0).Type() == "{" {
				if block != 0 {
					// Nested functions cannot capture locals. A for, if let
					// or while let shadows its pattern only inside the body.
					child = rustMacroScope{}
					if kind := tt.Child(block).Type(); kind == "for" || kind == "let" {
						child = scope.withPattern(tt, block+1, i, src)
					}
					block = 0
				}
				// A block arm need not have a trailing comma.
				if i > 0 && tt.Child(i-1).Type() == "=>" && beforeArm != nil {
					scope, beforeArm = *beforeArm, nil
					armStart = i + 1
				}
			}
			scanRustTokenTree(c, src, macroName, child, out)
			continue
		case "|":
			if body, params := rustMacroClosure(tt, i, src); body != 0 {
				scanRustTokenTree(tt.Child(body), src, macroName, rustMacroScope{params: params}, out)
				i = body
				continue
			}
			// An expression closure or an unsupported pattern may rebind a name.
			scope = rustMacroScope{}
		case "let":
			// A let comes into scope only after its initializer. Scan
			// that expression with the previous bindings still in force.
			if i > 0 && (tt.Child(i-1).Type() == "if" || tt.Child(i-1).Type() == "while") {
				block = i
			} else if scope.site != nil || scope.params != nil {
				pendingLet = i + 1
			}
		case ";":
			if pendingLet != 0 && (scope.site != nil || scope.params != nil) {
				// Nested groups inherit the enclosing bindings. Copy on
				// the first declaration, not once per let in a long block.
				if !ownBindings {
					scope.params = maps.Clone(scope.params)
					scope.chains = maps.Clone(scope.chains)
					ownBindings = true
				}
				scope = scope.afterLet(tt, pendingLet, i, src)
				pendingLet = 0
			}
		case "for", "fn":
			block = i
		case "=>":
			// Keep the invocation site for names the arm does not bind.
			outer := scope
			beforeArm = &outer
			scope = scope.withPattern(tt, armStart, i, src)
		case ",":
			// select! permits a precondition between the future and =>.
			if beforeArm == nil && i+1 < n && tt.Child(i+1).Type() == "if" {
				continue
			}
			if beforeArm != nil {
				scope, beforeArm = *beforeArm, nil
			}
			armStart = i + 1
		}
		if c.Type() != "identifier" {
			continue
		}
		if i+1 >= n {
			continue
		}
		name := c.Content(src)
		if nxt := tt.Child(i + 1); nxt == nil || nxt.Type() != "!" {
			if rustMacroShadowedGuardCall(tt, i, matchInfo, name) {
				continue
			}
		}
		line := int(c.StartPoint().Row) + 1

		// A nested macro invocation: `ident ! ( .. )`. Record the
		// invocation, and only descend into its body when that macro
		// holds expressions.
		if nxt := tt.Child(i + 1); nxt != nil && nxt.Type() == "!" {
			if i+2 < n {
				if body := tt.Child(i + 2); body != nil && body.Type() == "token_tree" {
					*out = append(*out, rustDeferredCall{
						name: name, line: line, viaMacro: macroName, isMacro: true,
					})
					if !rustPatternMacros[name] {
						scanRustTokenTree(body, src, name, scope, out)
					}
					i += 2
					continue
				}
			}
			continue
		}
		nxt := tt.Child(i + 1)
		if nxt == nil || nxt.Type() != "token_tree" || nxt.Child(0).Type() != "(" {
			if !rustMacroMatchTurbofish(tt, i, macroName) {
				continue
			}
		}

		// Classify by the separator token in front of the identifier.
		sep, prev := "", (*sitter.Node)(nil)
		if i > 0 {
			prev = tt.Child(i - 1)
			if prev != nil {
				sep = prev.Type()
			}
		}
		switch sep {
		case ".":
			call := rustDeferredCall{
				name: name, line: line, site: scope.site,
				isSelector: true, viaMacro: macroName,
			}
			if start, tail := rustMacroReceiver(tt, i-1, src); start >= 0 {
				root := tt.Child(start).Content(src)
				if !rustMacroShadowedGuardCall(tt, start, matchInfo, root) {
					scope.setReceiver(&call, root, tail)
				}
			}
			*out = append(*out, call)
		case "::":
			*out = append(*out, rustDeferredCall{
				name: name, line: line, viaMacro: macroName,
				path: rustMacroCallPath(tt, i, src),
			})
		default:
			if rustNonCallIdents[name] {
				continue
			}
			*out = append(*out, rustDeferredCall{
				name: name, line: line, viaMacro: macroName,
			})
		}
	}
}

// Recognize a block closure only at an argument boundary. The grammar leaves
// both pipes, the parameter tokens and the braced body as siblings. Do not
// split text on commas: a pattern or a type can contain its own comma list.
func rustMacroClosure(tt *sitter.Node, pipe int, src []byte) (int, map[string]string) {
	prev := pipe - 1
	if prev > 0 && tt.Child(prev).Type() == "identifier" && tt.Child(prev).Content(src) == "move" {
		prev--
	}
	if prev > 0 && tt.Child(prev).Type() != "," {
		return 0, nil
	}
	last := int(tt.ChildCount()) - 1 // closing delimiter
	i := pipe + 1
	params := make(map[string]string)
	for i < last && tt.Child(i).Type() != "|" {
		if tt.Child(i).Type() == "mutable_specifier" {
			i++
		}
		id := tt.Child(i)
		if id.Type() != "identifier" && id.Type() != "_" {
			return 0, nil
		}
		i++
		var typ string
		if tt.Child(i).Type() == ":" {
			i++
			if tt.Child(i).Type() == "&" {
				i++
				if tt.Child(i).Type() == "mutable_specifier" {
					i++
				}
			}
			t := tt.Child(i)
			switch t.Type() {
			case "identifier", "primitive_type", "_":
				typ = rustReceiverType(t.Content(src))
			default:
				return 0, nil
			}
			i++
		}
		if name := strings.TrimPrefix(id.Content(src), "r#"); name != "_" {
			if _, duplicate := params[name]; duplicate {
				return 0, nil
			}
			params[name] = typ
		}
		switch tt.Child(i).Type() {
		case ",":
			i++
		case "|":
		default:
			return 0, nil
		}
	}
	body := i + 1
	if body >= last || (body+1 < last && tt.Child(body+1).Type() != ",") {
		return 0, nil
	}
	if block := tt.Child(body); block.Type() != "token_tree" || block.Child(0).Type() != "{" {
		return 0, nil
	}
	return body, params
}

// withPattern hides the names bound by an arm, loop or if let.
// The expression after '=' or 'in' is evaluated in the enclosing scope.
func (s rustMacroScope) withPattern(tt *sitter.Node, start, end int, src []byte) rustMacroScope {
	for i := start; i < end; i++ {
		switch tt.Child(i).Type() {
		case "=", "if", "in":
			end = i
		}
	}
	bound := make(map[string]bool)
	rustMacroCollectBindings(tt, src, start, end, bound)
	if len(bound) == 0 {
		return s
	}
	params := make(map[string]string, len(s.params)+len(bound))
	maps.Copy(params, s.params)
	s.params, s.chains = params, maps.Clone(s.chains)
	for name := range bound {
		s.params[name] = ""
		delete(s.chains, name)
	}
	return s
}

// Only a simple let pattern lets us retain evidence for other parameters.
// A shadow in a nested token tree must not affect its enclosing scope.
func (s rustMacroScope) afterLet(tt *sitter.Node, i, end int, src []byte) rustMacroScope {
	if tt.Child(i).Type() == "mutable_specifier" {
		i++
	}
	id := tt.Child(i)
	if id == nil || id.Type() != "identifier" && id.Type() != "_" {
		return rustMacroScope{}
	}
	name := strings.TrimPrefix(id.Content(src), "r#")
	next := tt.Child(i + 1)
	if next == nil {
		return rustMacroScope{}
	}
	if name == "_" {
		return s
	}
	// Even an untyped binding hides an outer variable. Look up the
	// initializer before replacing that variable (let x = x.first()).
	var typ string
	var chain rustMacroChain
	switch next.Type() {
	case "=":
		chain = s.macroInitChain(tt, i+2, end, src)
	case ":":
		// Only a complete, simple annotation proves the local's type.
		if i+3 <= end && (i+3 == end || tt.Child(i+3).Type() == "=") {
			if t := tt.Child(i + 2); t.Type() == "identifier" {
				typ = rustReceiverType(t.Content(src))
			}
		}
	case ";": // Declaration without a type or initializer.
	default:
		return rustMacroScope{}
	}
	if s.params == nil {
		s.params = make(map[string]string)
	}
	s.params[name] = typ
	if chain.expr == "" {
		delete(s.chains, name)
	} else {
		if s.chains == nil {
			s.chains = make(map[string]rustMacroChain)
		}
		s.chains[name] = chain
	}
	return s
}

// Keep a complex receiver under the opaque target until Rust scope proves
// the chain. A typed macro binding supplies its own anchor; otherwise
// selector looks up the root at the enclosing invocation.
func (s rustMacroScope) setReceiver(call *rustDeferredCall, root, tail string) {
	ch := s.receiverChain(root, tail)
	switch {
	case ch.rootType != "":
		if tail == "" {
			call.receiver = root
		}
		call.macroReceiverChain = ch.expr
		call.macroChainRoot = ch.rootType
	case ch.expr != "":
		call.receiverChain = ch.expr
	case tail == "":
		call.receiver = root
		if typ, local := s.params[strings.TrimPrefix(root, "r#")]; local {
			call.site = nil
			call.macroReceiverType = typ
			if typ == "" {
				// A known shadow cannot borrow a unique method by name.
				call.receiver = ""
			}
		}
	}
}

func (s rustMacroScope) receiverChain(root, tail string) rustMacroChain {
	key := strings.TrimPrefix(root, "r#")
	if ch, ok := s.chains[key]; ok {
		ch.expr += tail
		return ch
	}
	if tail == "" {
		return rustMacroChain{}
	}
	if typ, local := s.params[key]; local {
		if typ == "" {
			return rustMacroChain{}
		}
		return rustMacroChain{expr: key + tail, rootType: typ}
	}
	if s.site != nil {
		return rustMacroChain{expr: root + tail}
	}
	return rustMacroChain{}
}

// An initializer must be the entire chain, not the suffix of an expression.
func (s rustMacroScope) macroInitChain(tt *sitter.Node, i, end int, src []byte) rustMacroChain {
	start, tail := rustMacroReceiver(tt, end, src)
	if start != i {
		return rustMacroChain{}
	}
	return s.receiverChain(tt.Child(start).Content(src), tail)
}

// Walk back from the dot or semicolon to a simple root. As in
// rustScopedCallChain, keep the whole receiver spine or none of it.
// Only parentheses are arguments: skipping brackets would turn an
// indexed value into a call on the collection.
func rustMacroReceiver(tt *sitter.Node, end int, src []byte) (int, string) {
	var hops []string
	for i := end - 1; i > 0 && len(hops) < 64; {
		try := ""
		if tt.Child(i).Type() == "?" {
			try = "?"
			i--
		}
		call := tt.Child(i).Type() == "token_tree"
		if call {
			if open := tt.Child(i).Child(0); open == nil || open.Type() != "(" {
				break
			}
			i--
		}
		if i <= 0 {
			break
		}
		id := tt.Child(i)
		if id.Type() != "identifier" && id.Type() != "self" {
			break
		}
		j := i - 1
		for j > 0 && (tt.Child(j).Type() == "line_comment" || tt.Child(j).Type() == "block_comment") {
			j--
		}
		switch tt.Child(j).Type() {
		case "::", "$":
			return -1, ""
		case ".":
			hop := id.Content(src)
			if !call {
				hop += "#field"
			}
			hops = append(hops, "."+hop+try)
			i = j - 1
		default:
			if call {
				return -1, ""
			}
			slices.Reverse(hops)
			return i, try + strings.Join(hops, "")
		}
	}
	return -1, ""
}

// rustMacroCallPath rebuilds the full `a::b::c` path of a qualified call
// by walking backwards over alternating `::` separators and identifiers.
func rustMacroCallPath(tt *sitter.Node, nameIdx int, src []byte) string {
	path, _ := rustMacroQualifiedPath(tt, nameIdx, src)
	return path
}

func rustMacroQualifiedPath(tt *sitter.Node, nameIdx int, src []byte) (path string, absolute bool) {
	parts := []string{tt.Child(nameIdx).Content(src)}
	i := nameIdx - 1
pathSegments:
	for i >= 1 {
		sep := tt.Child(i)
		if sep == nil || sep.Content(src) != "::" {
			break
		}
		seg := tt.Child(i - 1)
		if seg == nil {
			break
		}
		switch seg.Type() {
		case "identifier", "self", "super", "crate", "metavariable":
			parts = append(parts, seg.Content(src))
		default:
			// A separator with no preceding path segment is the leading ::.
			absolute = true
			break pathSegments
		}
		i -= 2
	}
	for a, b := 0, len(parts)-1; a < b; a, b = a+1, b-1 {
		parts[a], parts[b] = parts[b], parts[a]
	}
	if len(parts) < 2 {
		return "", absolute
	}
	return strings.Join(parts, "::"), absolute
}

// stampRustMacroOrigin records how a call site was recovered. A site
// found by the token scan is a weaker signal than one the grammar
// parsed as a call_expression, so it is labelled rather than silently
// mixed in.
func stampRustMacroOrigin(e *graph.Edge, c rustDeferredCall) {
	if c.viaMacro == "" && !c.isMacro {
		return
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	if c.viaMacro != "" {
		e.Meta["via_macro"] = c.viaMacro
	}
	if c.isMacro {
		e.Meta["rust_macro"] = true
	}
}

// rustLastPathSegment reduces `tokio::spawn` to `spawn`.
func rustLastPathSegment(s string) string {
	if i := strings.LastIndex(s, "::"); i >= 0 {
		return s[i+2:]
	}
	return s
}
