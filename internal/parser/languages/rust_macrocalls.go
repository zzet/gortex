package languages

import (
	"maps"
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
	// chains records bindings produced by a simple call chain on a typed
	// root (let cmd = dir.command()), expanded at each later use.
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
			scanRustTokenTree(c, src, macroName, scope, out)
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
			if len(scope.params)+len(scope.chains) != 0 {
				scope = scope.afterLet(tt, i+1, src)
			}
		case "for", "fn", "match", "=>":
			if scope.params != nil {
				scope = rustMacroScope{}
			}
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
			recv := rustMacroReceiver(tt, i, src)
			call := rustDeferredCall{
				name: name, receiver: recv, line: line, site: scope.site,
				isSelector: true, viaMacro: macroName,
				macroReceiverType: scope.params[strings.TrimPrefix(recv, "r#")],
			}
			if ch, ok := scope.chains[strings.TrimPrefix(recv, "r#")]; ok {
				call.macroReceiverChain = ch.expr
				call.macroChainRoot = ch.rootType
				call.macroReceiverType = ""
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

// Only a simple let pattern lets us retain evidence for other parameters.
// A shadow in a nested token tree must not affect its enclosing scope.
func (s rustMacroScope) afterLet(tt *sitter.Node, i int, src []byte) rustMacroScope {
	if tt.Child(i).Type() == "mutable_specifier" {
		i++
	}
	id := tt.Child(i)
	if id.Type() != "identifier" && id.Type() != "_" {
		return rustMacroScope{}
	}
	name := strings.TrimPrefix(id.Content(src), "r#")
	next := tt.Child(i + 1)
	if next == nil {
		return rustMacroScope{}
	}
	// Drop any previous evidence for the shadowed name first; the
	// initializer (or an explicit annotation) may then re-prove it.
	clearName := func() {
		if s.params[name] != "" {
			s.params = maps.Clone(s.params)
			delete(s.params, name)
		}
		if _, ok := s.chains[name]; ok {
			s.chains = maps.Clone(s.chains)
			delete(s.chains, name)
		}
	}
	switch next.Type() {
	case "=":
		clearName()
		if name != "_" {
			if ch, ok := s.macroInitChain(tt, i+2, src); ok {
				if s.chains == nil {
					s.chains = map[string]rustMacroChain{}
				} else {
					s.chains = maps.Clone(s.chains)
				}
				s.chains[name] = ch
			}
		}
		return s
	case ":":
		// let x: Type = ... — an explicit annotation is itself proof.
		clearName()
		if name != "_" && i+2 < int(tt.ChildCount()) {
			t := tt.Child(i + 2)
			if typ := rustReceiverType(t.Content(src)); typ != "" && (t.Type() == "identifier" || strings.Contains(t.Content(src), "::")) {
				s.params = maps.Clone(s.params)
				s.params[name] = typ
			}
		}
		return s
	case ";":
		clearName()
		return s
	default:
		return rustMacroScope{}
	}
}

// macroInitChain parses a simple initializer `root.method(args).other?`
// in the token stream starting at i, expanding a root that is itself a
// known chain. Arguments are token_trees and are skipped whole: only the
// receiver spine proves the produced type.
func (s rustMacroScope) macroInitChain(tt *sitter.Node, i int, src []byte) (rustMacroChain, bool) {
	n := int(tt.ChildCount())
	if i >= n {
		return rustMacroChain{}, false
	}
	root := tt.Child(i)
	if root.Type() != "identifier" && root.Type() != "self" {
		return rustMacroChain{}, false
	}
	rootName := strings.TrimPrefix(root.Content(src), "r#")
	var expr, rootType string
	if ch, ok := s.chains[rootName]; ok {
		expr, rootType = ch.expr, ch.rootType
	} else if typ := s.params[rootName]; typ != "" {
		expr, rootType = rootName, typ
	} else {
		return rustMacroChain{}, false
	}
	i++
	hops := 0
	for i < n {
		c := tt.Child(i)
		switch c.Type() {
		case ";":
			return rustMacroChain{expr: expr, rootType: rootType}, hops > 0
		case ".":
			if i+1 >= n || tt.Child(i+1).Type() != "identifier" {
				return rustMacroChain{}, false
			}
			expr += "." + tt.Child(i+1).Content(src)
			hops++
			i += 2
			if i < n && tt.Child(i).Type() == "token_tree" {
				i++
			}
		case "?":
			expr += "?"
			i++
		default:
			return rustMacroChain{}, false
		}
	}
	return rustMacroChain{}, false
}

// A field or a qualified name is not a local with the same spelling.
func rustMacroReceiver(tt *sitter.Node, method int, src []byte) string {
	if method < 3 {
		return ""
	}
	r := tt.Child(method - 2)
	if r.Type() != "identifier" && r.Type() != "self" {
		return ""
	}
	for j := method - 3; j >= 0; j-- {
		switch tt.Child(j).Type() {
		case "line_comment", "block_comment":
			continue
		case ".", "::", "$":
			return ""
		default:
			return r.Content(src)
		}
	}
	return ""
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
