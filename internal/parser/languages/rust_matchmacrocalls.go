package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// rustMatchMacros carry a pattern between an expression and an optional
// guard: `matches!(expr, pattern if guard)`, plus the `assert_matches!` /
// `debug_assert_matches!` variants, which also allow trailing format
// arguments. They are not in rustPatternMacros: the expression (and the
// guard, and any trailing format arguments) hold real calls, only the
// pattern segment must not be scanned — its constructors such as the
// `Some` in `matches!(x, Some(_))` are not calls. rustMacroMatchBodyInfo
// computes that segment for scanRustTokenTree to skip.
var rustMatchMacros = map[string]bool{
	"matches": true, "assert_matches": true, "debug_assert_matches": true,
}

// rustMacroMatchInfo describes the pattern segment of one whole
// match-macro body, and the guard segment after it. The zero value (any
// non-body token tree) skips nothing.
type rustMacroMatchInfo struct {
	patLo, patHi     int // pattern children [patLo, patHi) of the body
	guardLo, guardHi int // guard children [guardLo, guardHi); empty when no guard
	bound            map[string]bool
}

// rustMacroMatchBodyInfo returns the info for tt when tt is the whole
// body of a match macro, and the zero value otherwise. Detection needs
// the macro name the walk inherited (macroName) and proof that tt is
// that macro's own body — its immediately preceding sibling is the `!`
// of the invocation, itself preceded by the macro name — so ordinary
// child token trees inside the body, which merely inherit macroName,
// are not mistaken for bodies (and never get a pattern segment skipped
// inside an expression or guard argument).
func rustMacroMatchBodyInfo(tt *sitter.Node, src []byte, macroName string) rustMacroMatchInfo {
	if !rustMacroIsMatchBody(tt, src, macroName) {
		return rustMacroMatchInfo{}
	}
	n := int(tt.ChildCount())
	commas := rustMacroTopLevelCommas(tt, src)
	if len(commas) == 0 {
		// No expression/pattern separator: not a well-formed match
		// macro body, so treat the whole interior as pattern rather
		// than mint calls from it. Children include the delimiters.
		if n < 2 {
			return rustMacroMatchInfo{}
		}
		return rustMacroMatchInfo{patLo: 1, patHi: n - 1}
	}
	info := rustMacroMatchInfo{patLo: commas[0] + 1, patHi: n}
	patSegEnd := n
	if len(commas) > 1 {
		patSegEnd = commas[1]
	}
	guard := -1
	for i := info.patLo; i < patSegEnd; i++ {
		if c := tt.Child(i); c != nil && rustMacroIsIfToken(c, src) {
			guard = i
			break
		}
	}
	if guard < 0 {
		info.patHi = patSegEnd
	} else {
		info.patHi = guard
		info.guardLo = guard + 1
		info.guardHi = patSegEnd
		info.bound = rustMacroPatternBindings(tt, src, info.patLo, info.patHi)
	}
	return info
}

// rustMacroIsMatchBody reports whether tt is the delimited body of a
// `matches!`-family invocation: preceding sibling `!`, before that the
// macro name (a plain identifier for a nested invocation, or a possibly
// scoped macro path at the top level), and a parent that can hold an
// invocation body.
func rustMacroIsMatchBody(tt *sitter.Node, src []byte, macroName string) bool {
	if tt == nil || !rustMatchMacros[macroName] {
		return false
	}
	parent := tt.Parent()
	if parent == nil || (parent.Type() != "token_tree" && parent.Type() != "macro_invocation") {
		return false
	}
	bang := rustMacroPrevMeaningfulSibling(tt)
	if bang == nil || bang.Type() != "!" {
		return false
	}
	nameNode := rustMacroPrevMeaningfulSibling(bang)
	if nameNode == nil {
		return false
	}
	return rustLastPathSegment(nameNode.Content(src)) == macroName
}

// rustMacroPrevMeaningfulSibling is PrevSibling skipping comments,
// which the grammar admits as extras between any two tokens.
func rustMacroPrevMeaningfulSibling(n *sitter.Node) *sitter.Node {
	for p := n.PrevSibling(); p != nil; p = p.PrevSibling() {
		if t := p.Type(); t != "line_comment" && t != "block_comment" {
			return p
		}
	}
	return nil
}

// rustMacroIsIfToken reports whether c is the guard-introducing `if`.
// Keywords surface either as an anonymous token typed "if" or, in some
// token trees, as an identifier whose text is "if".
func rustMacroIsIfToken(c *sitter.Node, src []byte) bool {
	return c.Type() == "if" || (c.Type() == "identifier" && c.Content(src) == "if")
}

// rustMacroTopLevelCommas returns the indexes of the commas separating
// segments at the top level of tt. A comma inside generic arguments —
// `matches!(parse::<Vec<u8>, String>(s), Some(_))` or
// `matches!(<Wrapper<String, u32>>::build(), _)` — is not a separator.
// Generic arguments are recognised only where `<` opens them (after
// `::`, at the start of the body, after an operator or a keyword that
// introduces an expression), so a comparison such as `a < b` in the
// expression or guard cannot swallow the separating comma.
func rustMacroTopLevelCommas(tt *sitter.Node, src []byte) []int {
	var commas []int
	depth := 0
	for i := 0; i < int(tt.ChildCount()); i++ {
		c := tt.Child(i)
		if c == nil {
			continue
		}
		if depth > 0 {
			depth += rustMacroAngleDelta(c)
			if depth < 0 {
				depth = 0
			}
			continue
		}
		switch {
		case c.Type() == ",":
			commas = append(commas, i)
		case c.Type() == "<" && rustMacroGenericOpen(tt, i, src):
			depth = 1
		}
	}
	return commas
}

// rustMacroAngleDelta is the generic-argument depth change of one
// anonymous token. Only punctuation tokens count: a `<` or `>` inside a
// literal or identifier-sized token is text, not a bracket. A `>>`
// closing two nested lists counts twice, whether the lexer emits it as
// one token or as two `>` tokens.
func rustMacroAngleDelta(c *sitter.Node) int {
	switch c.Type() {
	case "<":
		return 1
	case ">":
		return -1
	case ">>":
		return -2
	default:
		return 0
	}
}

// rustMacroGenericOpen reports whether the `<` at tt[i] opens generic
// arguments rather than a comparison, by looking at the token before
// it. After an operand (identifier, literal, group) `<` compares; after
// `::` it is a turbofish, at the start of a scoped call `<T>::m()` it
// opens the self type, and after an operator or an expression keyword
// a scoped type may begin the next operand.
func rustMacroGenericOpen(tt *sitter.Node, i int, src []byte) bool {
	if i == 0 {
		return true
	}
	prev := tt.Child(i - 1)
	if prev == nil {
		return true
	}
	switch prev.Type() {
	case "::", "!", "&", "&&", "*", "-", "+", "=", "=>", "|", "||", "(", ",", ":", ";", "?", "if", "else", "return", "match", "while", "as":
		return true
	}
	if prev.Type() == "identifier" {
		switch prev.Content(src) {
		case "if", "else", "return", "match", "while", "as":
			return true
		}
	}
	return false
}

// rustMacroPatternBindings collects the names a pattern binds, for
// guard-shadow suppression. Only lowercase-start identifiers in binding
// position count as known bindings: an identifier followed by a group
// is a constructor (`Some(check)` binds check, not Some), one followed
// by `::`, `:` (a struct field name) or `!` is a path/field/macro name,
// and one preceded by `.`, `::` or a range operator is a path segment
// or constant. `Foo { check, other: binding }` binds both check
// (shorthand) and binding. Nested macro bodies in a pattern are not
// descended into.
func rustMacroPatternBindings(tt *sitter.Node, src []byte, lo, hi int) map[string]bool {
	bound := map[string]bool{}
	rustMacroCollectPatternBindings(tt, src, lo, hi, bound)
	if len(bound) == 0 {
		return nil
	}
	return bound
}

func rustMacroCollectPatternBindings(tt *sitter.Node, src []byte, lo, hi int, bound map[string]bool) {
	for i := lo; i < hi; i++ {
		c := tt.Child(i)
		if c == nil {
			continue
		}
		if c.Type() == "token_tree" {
			if prev := tt.Child(i - 1); i > 0 && prev != nil && prev.Type() == "!" {
				continue // a macro body inside the pattern
			}
			rustMacroCollectPatternBindings(c, src, 0, int(c.ChildCount()), bound)
			continue
		}
		if c.Type() != "identifier" {
			continue
		}
		name := strings.TrimPrefix(c.Content(src), "r#")
		if name == "" || name[0] < 'a' || name[0] > 'z' {
			continue
		}
		if i+1 < hi {
			if nxt := tt.Child(i + 1); nxt != nil {
				switch nxt.Type() {
				case "token_tree", "::", ":", "!", ".":
					continue
				}
			}
		}
		if i > 0 {
			if prev := tt.Child(i - 1); prev != nil {
				switch prev.Type() {
				case ".", "::", "..", "..=":
					continue
				}
			}
		}
		bound[name] = true
	}
}

// rustMacroShadowedGuardCall reports whether the identifier at tt[i],
// a plain (unqualified, non-selector) callee in the guard segment, is
// known to be a pattern binding — `matches!(x, Some(check) if check())`
// calls the bound value, not a global function named check, so the
// site must not attach to one. Its argument group is still walked by
// the caller loop, so calls inside the arguments are kept.
func rustMacroShadowedGuardCall(tt *sitter.Node, i int, info rustMacroMatchInfo, name string) bool {
	if i < info.guardLo || i >= info.guardHi || len(info.bound) == 0 {
		return false
	}
	if !info.bound[strings.TrimPrefix(name, "r#")] {
		return false
	}
	if i > 0 {
		if prev := tt.Child(i - 1); prev != nil && (prev.Type() == "." || prev.Type() == "::") {
			return false
		}
	}
	return true
}

// rustMacroEffectiveCallParen returns the node the caller's `nxt`
// check should test. For every macro but the match family that is
// exactly the next sibling, leaving their behaviour (including the
// check that follows) untouched. Inside a match-macro walk it also
// recognises a turbofish argument list, `name::<A, B>(args)`: the
// identifier is followed by `::`, a balanced `<...>` list, then the
// parenthesised group, which is returned instead. A generic path with
// no trailing group (`Vec::<u8>::new`, a value, a type) falls back to
// the next sibling and is rejected by the caller's check as before.
func rustMacroEffectiveCallParen(tt *sitter.Node, i int, src []byte, macroName string) *sitter.Node {
	nxt := tt.Child(i + 1)
	if !rustMatchMacros[macroName] {
		return nxt
	}
	if nxt != nil && nxt.Type() == "token_tree" && strings.HasPrefix(nxt.Content(src), "(") {
		return nxt
	}
	if nxt == nil || nxt.Type() != "::" {
		return nxt
	}
	open := i + 2
	if open >= int(tt.ChildCount()) {
		return nxt
	}
	if o := tt.Child(open); o == nil || o.Type() != "<" {
		return nxt
	}
	depth := 1
	for j := open + 1; j < int(tt.ChildCount()); j++ {
		c := tt.Child(j)
		if c == nil {
			continue
		}
		depth += rustMacroAngleDelta(c)
		if depth == 0 {
			if grp := tt.Child(j + 1); grp != nil && grp.Type() == "token_tree" && strings.HasPrefix(grp.Content(src), "(") {
				return grp
			}
			return nxt
		}
		if depth < 0 {
			return nxt
		}
	}
	return nxt
}
