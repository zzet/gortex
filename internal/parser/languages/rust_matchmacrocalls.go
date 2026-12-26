package languages

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// rustMatchMacros have the shape `matches!(expr, pattern if guard)` (the
// assert variants also allow trailing format arguments). They are not in
// rustPatternMacros: only the pattern segment must be skipped, the rest
// is scanned by the ordinary walk.
// rustMacroMatchInfo holds the pattern segment to skip in a whole match
// body, the guard segment after it, and the names the pattern binds.
// The zero value skips nothing.
var rustMatchMacros = map[string]bool{
	"matches": true, "assert_matches": true, "debug_assert_matches": true,
}

type rustMacroMatchInfo struct {
	patLo, patHi     int
	guardLo, guardHi int
	bound            map[string]bool
}

// rustMacroMatchBodyInfo returns the info for a whole match body. For a
// token tree nested inside one (ordinary groups inherit macroName), it
// instead returns just the guard bindings when this tree lies in the
// nearest enclosing body's guard segment, so bound callees nested in
// guard arguments are still recognised as shadowed.
func rustMacroMatchBodyInfo(tt *sitter.Node, src []byte, macroName string) rustMacroMatchInfo {
	if name := rustMacroMatchBodyName(tt, src); name != "" && name == macroName {
		return rustMacroBodyRanges(tt, src)
	}
	if !rustMatchMacros[macroName] {
		return rustMacroMatchInfo{}
	}
	for anc := tt.Parent(); anc != nil; anc = anc.Parent() {
		if rustMacroMatchBodyName(anc, src) == "" {
			continue
		}
		info := rustMacroBodyRanges(anc, src)
		if len(info.bound) == 0 {
			return rustMacroMatchInfo{}
		}
		child := tt
		for child.Parent() != nil && !child.Parent().Equal(anc) {
			child = child.Parent()
		}
		for j := 0; j < int(anc.ChildCount()); j++ {
			if anc.Child(j).Equal(child) && j >= info.guardLo && j < info.guardHi {
				return rustMacroMatchInfo{guardHi: int(tt.ChildCount()), bound: info.bound}
			}
		}
		return rustMacroMatchInfo{}
	}
	return rustMacroMatchInfo{}
}

// rustMacroBodyRanges computes the segments of a detected match body:
// expression before the first top-level comma, pattern up to the next
// top-level comma or `if`, guard after `if`, then any trailing format
// arguments. Only the pattern segment is reported for skipping.
func rustMacroBodyRanges(tt *sitter.Node, src []byte) rustMacroMatchInfo {
	n := int(tt.ChildCount())
	commas := rustMacroTopLevelCommas(tt, src)
	if len(commas) == 0 {
		if n < 2 {
			return rustMacroMatchInfo{}
		}
		return rustMacroMatchInfo{patLo: 1, patHi: n - 1}
	}
	info := rustMacroMatchInfo{patLo: commas[0] + 1, patHi: n}
	segEnd := n
	if len(commas) > 1 {
		segEnd = commas[1]
	}
	guard := -1
	for i := info.patLo; i < segEnd; i++ {
		if c := tt.Child(i); c != nil && (c.Type() == "if" || (c.Type() == "identifier" && c.Content(src) == "if")) {
			guard = i
			break
		}
	}
	if guard < 0 {
		info.patHi = segEnd
		return info
	}
	info.patHi = guard
	info.guardLo = guard + 1
	info.guardHi = segEnd
	info.bound = map[string]bool{}
	rustMacroCollectBindings(tt, src, info.patLo, info.patHi, info.bound)
	if len(info.bound) == 0 {
		info.bound = nil
	}
	return info
}

// rustMacroMatchBodyName returns the macro name when tt is that macro's
// own delimited body: previous meaningful sibling `!`, before it the
// macro name, under a token_tree (nested) or macro_invocation (top)
// parent. Child groups inside a body fail this, so they are not bodies.
func rustMacroMatchBodyName(tt *sitter.Node, src []byte) string {
	if tt == nil {
		return ""
	}
	if p := tt.Parent(); p == nil || (p.Type() != "token_tree" && p.Type() != "macro_invocation") {
		return ""
	}
	bang := rustMacroPrevSibling(tt)
	if bang == nil || bang.Type() != "!" {
		return ""
	}
	nameNode := rustMacroPrevSibling(bang)
	if nameNode == nil {
		return ""
	}
	if name := rustLastPathSegment(nameNode.Content(src)); rustMatchMacros[name] {
		return name
	}
	return ""
}

func rustMacroPrevSibling(n *sitter.Node) *sitter.Node {
	for p := n.PrevSibling(); p != nil; p = p.PrevSibling() {
		if t := p.Type(); t != "line_comment" && t != "block_comment" {
			return p
		}
	}
	return nil
}

// rustMacroTopLevelCommas lists separator commas at tt's top level:
// commas inside nested groups are in child token trees, and commas
// inside generic arguments are excluded. `<` opens generics only after
// `::`, at the start, after an operator/expression keyword, or after
// the type name of a cast (`x as Wrap<A, B>`), and only when a matching
// `>` exists, so a comparison `a < b` — including one applied to a
// cast result, `x as Wrap < y` — cannot swallow the separator.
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
		case c.Type() == "<" && rustMacroGenericOpen(tt, i, src) && rustMacroGenericCloses(tt, i):
			depth = 1
		}
	}
	return commas
}

func rustMacroAngleDelta(c *sitter.Node) int {
	switch c.Type() {
	case "<":
		return 1
	case ">":
		return -1
	case ">>":
		return -2
	}
	return 0
}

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
	return prev.Type() == "identifier" && rustMacroCastGenericOpen(tt, i, src)
}

// rustMacroGenericCloses reports whether the `<` at tt[i] has a
// matching `>` at this level before the body ends.
func rustMacroGenericCloses(tt *sitter.Node, i int) bool {
	depth := 0
	for j := i; j < int(tt.ChildCount()); j++ {
		if c := tt.Child(j); c != nil {
			depth += rustMacroAngleDelta(c)
			if depth == 0 {
				return true
			}
			if depth < 0 {
				return false
			}
		}
	}
	return false
}

// rustMacroCastGenericOpen reports whether the `<` at tt[i], which
// follows a type name, opens that name's generic arguments in a cast:
// walking back over `::` path segments (including a scoped self type
// `<T>::Out<…>`) and type prefixes (`&`, `*const`, `dyn`, …) reaches
// `as`. A plain comparison `a < b` never reaches an `as` this way.
func rustMacroCastGenericOpen(tt *sitter.Node, i int, src []byte) bool {
	j := i - 1
	if j < 0 || tt.Child(j) == nil || tt.Child(j).Type() != "identifier" {
		return false
	}
	for j >= 2 && tt.Child(j-1) != nil && tt.Child(j-1).Type() == "::" {
		seg := tt.Child(j - 2)
		if seg == nil {
			return false
		}
		matched := -1
		switch seg.Type() {
		case "identifier", "crate", "super", "self", "primitive_type":
			j -= 2
		case ">", ">>":
			depth := 0
			for k := j - 2; k >= 0; k-- {
				switch c := tt.Child(k); {
				case c == nil:
				case c.Type() == ">":
					depth++
				case c.Type() == ">>":
					depth += 2
				case c.Type() == "<":
					depth--
				}
				if depth == 0 {
					matched = k
					break
				}
				if depth < 0 {
					break
				}
			}
			if matched < 0 {
				return false
			}
			j = matched
		default:
			return false
		}
		if matched >= 0 {
			break
		}
	}
	for j >= 1 {
		p := tt.Child(j - 1)
		if p == nil {
			break
		}
		if p.Type() == "&" || p.Type() == "*" || p.Type() == "mutable_specifier" || p.Type() == "const" || p.Type() == "dyn" ||
			(p.Type() == "identifier" && (p.Content(src) == "dyn" || p.Content(src) == "mut")) {
			j--
			continue
		}
		break
	}
	if j < 1 {
		return false
	}
	before := tt.Child(j - 1)
	return before != nil && (before.Type() == "as" || (before.Type() == "identifier" && before.Content(src) == "as"))
}

// rustMacroCollectBindings adds lowercase identifiers in binding
// position within [lo,hi): `Some(check)` binds check, not Some (a
// constructor is followed by a group); identifiers followed by `::`,
// `:` or `!`, or preceded by `.`, `::` or a range, are names, not
// bindings. Macro bodies inside the pattern are not descended into.
func rustMacroCollectBindings(tt *sitter.Node, src []byte, lo, hi int, bound map[string]bool) {
	for i := lo; i < hi; i++ {
		c := tt.Child(i)
		if c == nil {
			continue
		}
		if c.Type() == "token_tree" {
			if i > 0 {
				if p := tt.Child(i - 1); p != nil && p.Type() == "!" {
					continue
				}
			}
			rustMacroCollectBindings(c, src, 0, int(c.ChildCount()), bound)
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
			if p := tt.Child(i - 1); p != nil {
				switch p.Type() {
				case ".", "::", "..", "..=":
					continue
				}
			}
		}
		bound[name] = true
	}
}

// rustMacroShadowedGuardCall reports whether tt[i] is a plain callee in
// the guard segment whose name the pattern binds — such a call invokes
// the bound value, not a global function of that name.
func rustMacroShadowedGuardCall(tt *sitter.Node, i int, info rustMacroMatchInfo, name string) bool {
	if i < info.guardLo || i >= info.guardHi || !info.bound[strings.TrimPrefix(name, "r#")] {
		return false
	}
	if i > 0 {
		if p := tt.Child(i - 1); p != nil && (p.Type() == "." || p.Type() == "::") {
			return false
		}
	}
	return true
}

// rustMacroMatchTurbofish reports whether tt[i] is a call through a
// turbofish list inside a match-family walk: `name::<A, B>(args)`.
// It is consulted only when the ordinary next-sibling check fails, so
// other macros keep exactly their previous behaviour.
func rustMacroMatchTurbofish(tt *sitter.Node, i int, macroName string) bool {
	if !rustMatchMacros[macroName] || i+2 >= int(tt.ChildCount()) {
		return false
	}
	if sep, open := tt.Child(i+1), tt.Child(i+2); sep == nil || sep.Type() != "::" || open == nil || open.Type() != "<" {
		return false
	}
	depth := 1
	for j := i + 3; j < int(tt.ChildCount()); j++ {
		c := tt.Child(j)
		if c == nil {
			continue
		}
		depth += rustMacroAngleDelta(c)
		if depth == 0 {
			grp := tt.Child(j + 1)
			return grp != nil && grp.Type() == "token_tree" && grp.Child(0) != nil && grp.Child(0).Type() == "("
		}
		if depth < 0 {
			return false
		}
	}
	return false
}
