package languages

import (
	"bytes"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// Verus support by source projection.
//
// A `verus! { ... }` block is a macro token_tree to the Rust
// grammar, so everything inside it — spec/proof/exec functions above
// all — is invisible to the ordinary extractor. Instead of a second
// item parser, projectVerusSource clones the source once and masks
// equal-width spans (newlines preserved, strings and comments never
// touched):
//
//   - the `verus ! { }` wrapper itself, so the block's contents parse
//     as ordinary items at their true positions;
//   - mode markers (`spec`/`proof`/`exec`, plus `closed`/`open` in a
//     fn qualifier run), `tracked`/`ghost` binding markers and the
//     `broadcast` in `broadcast use`;
//   - Verus-only operators (`==>`, `<==>`, `===`, `=~=`, `&&&`, …)
//     rewritten to equal-width Rust operators;
//   - named returns `-> (r: T)` → `-> (T)`;
//   - `assert(..) by { .. }` → `assert(..); { .. }`;
//   - `forall|pat| body` / `exists|pat| body` → `body`;
//   - loop-header `invariant … decreases …` regions;
//   - fn-header contract clauses (`requires`/`ensures`/…), blanked
//     out of the header but recorded as metadata, with the calls
//     inside them re-emitted as evidence after extraction.
//
// RustExtractor then reparses the projection and runs its stock walk
// over it: declarations, impl/trait ownership, signatures (plain
// Rust, so rustparams/VerifyChanges see a normal `fn` signature),
// scope and call edges all come from the one real extractor. The
// only Verus-specific output is metadata stamping: Meta["verus"]
// (mode), Meta["requires"]/["ensures"]/…, and contract-clause call
// edges labelled via_macro=verus.
//
// Only a bare `verus!` or `vstd::prelude::verus!` (each with a `{}`
// token tree at item level, file or module body) is projected.
// Any other qualified `...::verus!` is an unrelated macro and keeps
// the ordinary opaque-macro behaviour. Anything else
// named verus, and any parse errors the projection introduces that
// the original tree did not have, mark the file incomplete
// (rust_verus_incomplete, parse_health=partial, ParseChecked=false)
// rather than silently looking clean.

// verusTok is one leaf of a flattened verus! token_tree.
type verusTok struct {
	text  string
	typ   string
	line  int // 1-based
	col   int // 0-based
	start uint32
	end   uint32
	depth int
	open  bool
	close bool
	match int // partner delimiter index, -1 for leaves
}

func verusTokFromNode(n *sitter.Node, src []byte, depth int) verusTok {
	sp := n.StartPoint()
	return verusTok{
		text:  n.Content(src),
		typ:   n.Type(),
		line:  int(sp.Row) + 1,
		col:   int(sp.Column),
		start: n.StartByte(),
		end:   n.EndByte(),
		depth: depth,
		match: -1,
	}
}

// flattenVerusTokenTree flattens the contents of a `{ ... }`
// token_tree. Comments are dropped whole and literal nodes stay a
// single token, so item-shaped text inside them is never touched.
// The returned skip ranges cover comment and literal byte spans,
// which byte-level masking (operators) must never rewrite.
func flattenVerusTokenTree(tt *sitter.Node, src []byte) ([]verusTok, [][2]uint32) {
	var out []verusTok
	var skip [][2]uint32
	if tt == nil {
		return out, skip
	}
	n := int(tt.ChildCount())
	if n < 2 {
		return out, skip
	}
	flattenVerusChildren(tt, 1, n-1, 0, src, &out, &skip)
	return out, skip
}

func flattenVerusChildren(parent *sitter.Node, lo, hi, depth int, src []byte, out *[]verusTok, skip *[][2]uint32) {
	for i := lo; i < hi; i++ {
		c := parent.Child(i)
		if c == nil {
			continue
		}
		switch c.Type() {
		case "line_comment", "block_comment":
			*skip = append(*skip, [2]uint32{c.StartByte(), c.EndByte()})
			continue
		case "token_tree":
			cn := int(c.ChildCount())
			if cn < 2 {
				continue
			}
			openIdx := len(*out)
			ot := verusTokFromNode(c.Child(0), src, depth)
			ot.open = true
			*out = append(*out, ot)
			flattenVerusChildren(c, 1, cn-1, depth+1, src, out, skip)
			closeIdx := len(*out)
			ct := verusTokFromNode(c.Child(cn-1), src, depth)
			ct.close = true
			ct.match = openIdx
			*out = append(*out, ct)
			(*out)[openIdx].match = closeIdx
		default:
			t := verusTokFromNode(c, src, depth)
			if strings.Contains(t.typ, "literal") {
				*skip = append(*skip, [2]uint32{t.start, t.end})
			}
			*out = append(*out, t)
		}
	}
}

func verusIsNameTok(t *verusTok) bool {
	if t == nil {
		return false
	}
	switch t.typ {
	case "identifier", "type_identifier", "field_identifier":
		return true
	}
	return false
}

func verusNameText(t *verusTok) string {
	if t == nil {
		return ""
	}
	return strings.TrimPrefix(t.text, "r#")
}

func verusAngleDelta(text string) int {
	switch text {
	case "<":
		return 1
	case ">", ">=":
		return -1
	case ">>":
		return -2
	}
	return 0
}

func verusSkipAngle(toks []verusTok, i, hi int) int {
	depth := 0
	for j := i; j < hi; j++ {
		t := toks[j]
		if t.open {
			j = t.match
			continue
		}
		depth += verusAngleDelta(t.text)
		if depth == 0 {
			return j + 1
		}
		if depth < 0 {
			return j
		}
	}
	return hi
}

func verusIsContractKw(text string) bool {
	switch text {
	case "requires", "ensures", "recommends", "decreases":
		return true
	}
	return false
}

var verusHeaderStops = map[string]bool{
	"requires": true, "ensures": true, "recommends": true, "decreases": true,
	"where": true, "{": true, ";": true,
}

// verusScanUntil returns the first stop token at depth with angle
// depth 0, skipping balanced groups, or hi.
func verusScanUntil(toks []verusTok, lo, hi, depth int, stops map[string]bool) int {
	angle := 0
	for j := lo; j < hi; j++ {
		t := toks[j]
		if t.open {
			if stops[t.text] && angle == 0 && t.depth == depth {
				return j
			}
			j = t.match
			continue
		}
		if t.depth != depth {
			continue
		}
		if angle == 0 && stops[t.text] {
			if verusIsContractKw(t.text) && j > lo &&
				(toks[j-1].text == "::" || toks[j-1].text == ".") {
				// `mod::requires` is a path segment, not a clause.
			} else {
				return j
			}
		}
		angle += verusAngleDelta(t.text)
		if angle < 0 {
			angle = 0
		}
	}
	return hi
}

type verusSeg struct{ lo, hi int }

func verusSplitCommas(toks []verusTok, lo, hi, depth int) []verusSeg {
	var segs []verusSeg
	start := lo
	angle := 0
	for j := lo; j < hi; j++ {
		t := toks[j]
		if t.open {
			j = t.match
			continue
		}
		if t.depth != depth {
			continue
		}
		if angle == 0 && t.text == "," {
			segs = append(segs, verusSeg{start, j})
			start = j + 1
			continue
		}
		angle += verusAngleDelta(t.text)
		if angle < 0 {
			angle = 0
		}
	}
	if start < hi || len(segs) == 0 {
		segs = append(segs, verusSeg{start, hi})
	}
	return segs
}

func verusTrimTrailingCommas(toks []verusTok, lo, hi, depth int) int {
	for hi > lo {
		t := toks[hi-1]
		if t.text != "," || t.depth != depth || t.open || t.close {
			break
		}
		hi--
	}
	return hi
}

// verusRecord is the metadata recovered for one Verus declaration:
// its mode word and contract clauses, keyed to the name token the
// stock walk emits from the projection.
type verusRecord struct {
	name       string
	line, col  int
	mode       string
	requires   []string
	ensures    []string
	recommends []string
	decreases  []string
	clauses    [][2]int // token ranges of contract expressions
	toks       []verusTok
}

type verusProjector struct {
	src       []byte
	out       []byte
	toks      []verusTok
	skip      [][2]uint32 // literal/comment spans never rewritten
	spanStart uint32      // content span of the verus! token tree
	spanEnd   uint32
}

func (p *verusProjector) blank(start, end uint32) {
	for i := int(start); i < int(end) && i < len(p.out); i++ {
		if p.out[i] != '\n' && p.out[i] != '\r' {
			p.out[i] = ' '
		}
	}
}

func (p *verusProjector) blankTok(i int) {
	t := p.toks[i]
	p.blank(t.start, t.end)
}

// writePadded writes `to` at start, padded with spaces to len(from).
func (p *verusProjector) writePadded(start uint32, from, to string) {
	for k := 0; k < len(from); k++ {
		at := int(start) + k
		if at < 0 || at >= len(p.out) {
			return
		}
		if k < len(to) {
			p.out[at] = to[k]
		} else if p.out[at] != '\n' && p.out[at] != '\r' {
			p.out[at] = ' '
		}
	}
}

// verusLooksStructLit reports whether the `{` group at toks[i]
// holds field-like contents (`f: ..`, `f, ..`, or `..`) as a struct
// literal would. A lone expression or an empty group reads as a
// block (a fn body), never a literal — mistaking a body for a
// literal would swallow the body and what follows it.
func verusLooksStructLit(toks []verusTok, i int) bool {
	hi := toks[i].match
	j := i + 1
	if j >= hi {
		return false
	}
	if toks[j].text == ".." {
		return true
	}
	if !verusIsNameTok(&toks[j]) || j+1 >= hi {
		return false
	}
	next := toks[j+1].text
	return next == ":" || next == ","
}

// verusIsStructLitBrace additionally requires the token before the
// brace to name a type: a capitalized name, or any name after `::`.
func verusIsStructLitBrace(toks []verusTok, i, lo int) bool {
	if i <= lo || !verusIsNameTok(&toks[i-1]) {
		return false
	}
	prev := &toks[i-1]
	if !isRustCapitalized(prev.text) && !(i >= 2 && toks[i-2].text == "::") {
		return false
	}
	return verusLooksStructLit(toks, i)
}

// verusMacroPathAccepted reports whether a macro path is one of the
// two legitimate Verus spellings: bare `verus!`, or
// `vstd::prelude::verus!` with an optional leading `::`. Whitespace
// from formatting gaps around the separators is ignored. Every
// other path — `other_crate::verus!`, `crate::verus!`, a re-export
// alias — is an unrelated macro and is never projected.
func verusMacroPathAccepted(path string) bool {
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case ' ', '\t', '\n', '\r':
		default:
			b.WriteByte(path[i])
		}
	}
	switch b.String() {
	case "verus", "vstd::prelude::verus", "::vstd::prelude::verus":
		return true
	}
	return false
}

// projectVerusSource returns an equal-width projection of src with
// every item-level `verus! { ... }` block unwrapped and Verus-only
// syntax masked, plus the mode/contract records recovered from the
// original token trees. It returns nil (and no clone) when the file
// has no projectable verus! block; incomplete reports verus syntax
// that was found but not projected. A failed parse of the projection
// also marks the file incomplete.
func projectVerusSource(src []byte, root *sitter.Node) ([]byte, []verusRecord, bool) {
	if !bytes.Contains(src, []byte("verus")) {
		return nil, nil, false
	}
	type invocation struct {
		inv *sitter.Node
		tt  *sitter.Node
	}
	var invs []invocation
	incomplete := false
	walkNodes(root, func(n *sitter.Node) {
		if n.Type() != "macro_invocation" {
			return
		}
		mn := n.ChildByFieldName("macro")
		if mn == nil || !verusMacroPathAccepted(mn.Content(src)) {
			return
		}
		var tt *sitter.Node
		for i := 0; i < int(n.ChildCount()); i++ {
			if c := n.Child(i); c != nil && c.Type() == "token_tree" {
				tt = c
				break
			}
		}
		parent := n.Parent()
		itemLevel := parent != nil &&
			(parent.Type() == "source_file" || parent.Type() == "declaration_list")
		if tt == nil || tt.ChildCount() == 0 || tt.Child(0).Content(src) != "{" || !itemLevel {
			// A verus! that is not a brace block at item level
			// (parenthesized, or local to a function body) keeps
			// its opaque-macro behaviour; its declarations, if
			// any, stay invisible and the file is flagged.
			incomplete = true
			return
		}
		invs = append(invs, invocation{n, tt})
	})
	if len(invs) == 0 {
		return nil, nil, incomplete
	}

	out := append([]byte(nil), src...)
	var records []verusRecord
	for _, invoke := range invs {
		toks, skip := flattenVerusTokenTree(invoke.tt, src)
		p := &verusProjector{src: src, out: out, toks: toks, skip: skip}
		if n := int(invoke.tt.ChildCount()); n > 2 {
			p.spanStart = invoke.tt.Child(1).StartByte()
			p.spanEnd = invoke.tt.Child(n - 2).EndByte()
		}
		p.maskWrapper(invoke.inv, invoke.tt)
		p.passOperators()
		p.passReturnNames()
		records = append(records, p.passFnHeaders()...)
		records = append(records, p.passModeConsts()...)
		p.passQuantifiers()
		p.passByBroadcastTracked()
		p.passLoopInvariants()
	}
	return out, records, incomplete
}

func (p *verusProjector) maskWrapper(inv, tt *sitter.Node) {
	if mn := inv.ChildByFieldName("macro"); mn != nil {
		p.blank(mn.StartByte(), mn.EndByte())
	}
	for i := 0; i < int(inv.ChildCount()); i++ {
		c := inv.Child(i)
		if c != nil && c.Type() == "!" {
			p.blank(c.StartByte(), c.EndByte())
		}
	}
	n := int(tt.ChildCount())
	if n >= 2 {
		first, last := tt.Child(0), tt.Child(n-1)
		p.blank(first.StartByte(), first.EndByte())
		p.blank(last.StartByte(), last.EndByte())
	}
}

// --- Verus operators ------------------------------------------------

var verusOpSubs = [][2]string{
	{"<==>", "=="}, {"=~~=", "=="}, {"==>", "=="}, {"===", "=="}, {"!==", "!="},
	{"=~=", "=="}, {"<~>", "=="}, {"&&&", "&&"}, {"|||", "||"},
	{"=~", "=="}, {"~=", "=="},
}

// passOperators rewrites Verus-only operators inside the block to
// equal-width Rust operators. It scans the block's byte span
// directly (the tree-sitter lexer may split these operators into
// several tokens, or none), skipping literal and comment spans.
func (p *verusProjector) passOperators() {
	// Literal and comment spans arrive in source order. Skip each once.
	skip := p.skip
	for pos := p.spanStart; pos < p.spanEnd; {
		if len(skip) != 0 && pos >= skip[0][0] {
			pos = max(pos, skip[0][1])
			skip = skip[1:]
			continue
		}
		width := uint32(1)
		switch p.src[pos] {
		case '<', '=', '!', '&', '|', '~':
			for _, op := range verusOpSubs {
				if bytes.HasPrefix(p.src[pos:p.spanEnd], []byte(op[0])) {
					p.writePadded(pos, op[0], op[1])
					width = uint32(len(op[0]))
					break
				}
			}
		}
		pos += width
	}
}

// passReturnNames masks named returns. A single named return
// `-> (r: bool)` collapses to the ordinary unnamed form, parens
// and bracketing comma included, so the stock signature and
// return metadata match `-> bool` exactly. Multi-segment named
// tuples keep their parens (only the names are masked), as do
// trailing commas in that case.
func (p *verusProjector) passReturnNames() {
	toks := p.toks
	for i := 0; i < len(toks); i++ {
		if toks[i].text != "->" || toks[i].open || toks[i].close {
			continue
		}
		if i+1 >= len(toks) || !toks[i+1].open || toks[i+1].text != "(" {
			continue
		}
		openIdx := i + 1
		lo, hi := openIdx+1, toks[openIdx].match
		segs := verusSplitCommas(toks, lo, hi, toks[openIdx].depth+1)
		if len(segs) == 1 {
			seg := segs[0]
			j := seg.lo
			if j < seg.hi && verusIsNameTok(&toks[j]) &&
				j+1 < seg.hi && toks[j+1].text == ":" {
				p.blankTok(openIdx)
				p.blankTok(toks[openIdx].match)
				p.blankTok(j)
				p.blankTok(j + 1)
				if seg.hi < hi {
					// Trailing comma after the single segment:
					// it belonged to the parens being masked.
					p.blankTok(seg.hi)
				}
				continue
			}
		}
		for _, seg := range segs {
			j := seg.lo
			if j < seg.hi && verusIsNameTok(&toks[j]) &&
				j+1 < seg.hi && toks[j+1].text == ":" {
				p.blankTok(j)
				p.blankTok(j + 1)
			}
		}
	}
}

// --- fn headers: modes + contracts ----------------------------------

func (p *verusProjector) passFnHeaders() []verusRecord {
	toks := p.toks
	var recs []verusRecord
	for i := 0; i < len(toks); i++ {
		t := &toks[i]
		if t.text != "fn" || t.open || t.close {
			continue
		}
		if i+1 >= len(toks) || !verusIsNameTok(&toks[i+1]) {
			continue
		}
		if i > 0 && (toks[i-1].text == "." || toks[i-1].text == "::") {
			continue
		}
		nameIdx := i + 1
		depth := toks[nameIdx].depth

		// Mode words sit in the qualifier run directly before fn.
		mode := ""
	modeScan:
		for j := i - 1; j >= 0; j-- {
			tj := &toks[j]
			if tj.close {
				// Only a `pub(...)` group is part of the qualifier
				// run; any other group ends it.
				if tj.match > 0 && toks[tj.match-1].text == "pub" {
					j = tj.match
					continue
				}
				break modeScan
			}
			if tj.depth != depth {
				break
			}
			switch tj.text {
			case "spec", "proof", "exec":
				mode = tj.text
				p.blankTok(j)
			case "closed", "open":
				p.blankTok(j)
			case "const", "async", "unsafe", "default", "pub":
			default:
				if strings.Contains(tj.typ, "literal") {
					continue // extern "C" ABI string: valid Rust, keep
				}
				break modeScan
			}
		}

		j := nameIdx + 1
		if j < len(toks) && toks[j].text == "<" && toks[j].depth == depth {
			j = verusSkipAngle(toks, j, len(toks))
		}
		if j >= len(toks) || !toks[j].open || toks[j].text != "(" || toks[j].depth != depth {
			continue
		}
		j = toks[j].match + 1

		rec := verusRecord{
			name: verusNameText(&toks[nameIdx]),
			line: toks[nameIdx].line, col: toks[nameIdx].col,
			mode: mode, toks: toks,
		}
	header:
		for j < len(toks) {
			tj := &toks[j]
			if tj.depth != depth {
				break
			}
			switch {
			case tj.text == "->":
				j = verusScanUntil(toks, j+1, len(toks), depth, verusHeaderStops)
			case verusIsContractKw(tj.text):
				kw, kwIdx := tj.text, j
				j++
				elo := j
				stop := p.scanClauseEnd(j, depth)
				ehi := verusTrimTrailingCommas(toks, elo, stop, depth)
				// Clause text is the trimmed original source
				// between the expression's first and last tokens
				// (terminal separators excluded), not a
				// reconstruction.
				expr := ""
				if elo < ehi {
					expr = strings.TrimSpace(string(p.src[toks[elo].start:toks[ehi-1].end]))
				}
				switch kw {
				case "requires":
					rec.requires = append(rec.requires, expr)
				case "ensures":
					rec.ensures = append(rec.ensures, expr)
				case "recommends":
					rec.recommends = append(rec.recommends, expr)
				case "decreases":
					rec.decreases = append(rec.decreases, expr)
				}
				rec.clauses = append(rec.clauses, [2]int{elo, ehi})
				endByte := toks[kwIdx].end
				if stop < len(toks) {
					endByte = toks[stop].start
				} else if stop > 0 {
					endByte = toks[stop-1].end
				}
				p.blank(toks[kwIdx].start, endByte)
				j = stop
			case tj.text == "where":
				j = verusScanUntil(toks, j+1, len(toks), depth, verusHeaderStops)
			case tj.open && tj.text == "{":
				break header
			case tj.text == ";" && !tj.open && !tj.close:
				break header
			default:
				break header
			}
		}
		if rec.mode != "" || len(rec.clauses) > 0 {
			recs = append(recs, rec)
		}
		i = j
	}
	return recs
}

// scanClauseEnd finds where a contract clause expression ends: the
// next clause keyword, a where clause, the body block, or `;`.
func (p *verusProjector) scanClauseEnd(lo, depth int) int {
	toks := p.toks
	for j := lo; j < len(toks); j++ {
		t := &toks[j]
		if t.depth < depth {
			return j
		}
		if t.open {
			if t.text == "{" && !verusIsStructLitBrace(toks, j, lo) {
				return j
			}
			j = t.match
			continue
		}
		// In expressions < usually starts a comparison, not a generic
		// argument list. Only a turbofish proves the latter here.
		if t.text == "<" && j > lo && toks[j-1].text == "::" {
			j = verusSkipAngle(toks, j, len(toks)) - 1
			continue
		}
		if t.text == "where" || t.text == ";" || verusIsContractKw(t.text) &&
			!(j > lo && (toks[j-1].text == "::" || toks[j-1].text == ".")) {
			return j
		}
	}
	return len(toks)
}

// passModeConsts masks `spec const` / `proof const` / `exec static`
// prefixes and records the mode for stamping.
func (p *verusProjector) passModeConsts() []verusRecord {
	toks := p.toks
	var recs []verusRecord
	for i := 0; i < len(toks); i++ {
		mode := toks[i].text
		if mode != "spec" && mode != "proof" && mode != "exec" {
			continue
		}
		j := i + 1
		for j < len(toks) && (toks[j].text == "closed" || toks[j].text == "open") {
			j++
		}
		if j >= len(toks) || (toks[j].text != "const" && toks[j].text != "static") {
			continue
		}
		k := j + 1
		if toks[j].text == "static" && k < len(toks) && toks[k].text == "mut" {
			k++
		}
		if k >= len(toks) || !verusIsNameTok(&toks[k]) {
			continue
		}
		p.blankTok(i)
		for m := i + 1; m < j; m++ {
			p.blankTok(m)
		}
		if toks[j].text == "const" && j+1 < len(toks) && toks[j+1].text == "fn" {
			continue // const fn: handled by the fn pass
		}
		recs = append(recs, verusRecord{
			name: verusNameText(&toks[k]),
			line: toks[k].line, col: toks[k].col,
			mode: mode, toks: toks,
		})
	}
	return recs
}

// --- body-local Verus syntax ----------------------------------------

// passQuantifiers masks `forall|pat| body` / `exists|pat| body` to
// just `body`, which is the same expression in Rust.
func (p *verusProjector) passQuantifiers() {
	toks := p.toks
	for i := 0; i < len(toks); i++ {
		t := &toks[i]
		if (t.text != "forall" && t.text != "exists") || t.open || t.close {
			continue
		}
		if i > 0 && (toks[i-1].text == "." || toks[i-1].text == "::") {
			continue
		}
		if i+1 >= len(toks) {
			continue
		}
		if toks[i+1].text == "||" {
			p.blank(t.start, toks[i+1].end)
			continue
		}
		if toks[i+1].text != "|" {
			continue
		}
		for j := i + 2; j < len(toks); j++ {
			if toks[j].open {
				j = toks[j].match
				continue
			}
			if toks[j].text == "|" {
				p.blank(t.start, toks[j].end)
				i = j
				break
			}
		}
	}
}

// passByBroadcastTracked masks statement-level Verus markers:
// `assert(p) by { .. }` becomes `assert(p); { .. }`, `broadcast use`
// drops `broadcast`, and `let tracked x` / `let ghost x` / tracked
// parameters drop the binding marker.
func (p *verusProjector) passByBroadcastTracked() {
	toks := p.toks
	for i := 0; i < len(toks); i++ {
		t := &toks[i]
		if t.open || t.close {
			continue
		}
		switch t.text {
		case "by":
			if i > 0 && toks[i-1].close && toks[i-1].text == ")" &&
				i+1 < len(toks) && toks[i+1].open &&
				(toks[i+1].text == "{" || toks[i+1].text == "(") {
				p.writePadded(t.start, "by", ";")
			}
		case "broadcast":
			if i+1 < len(toks) && toks[i+1].text == "use" {
				p.blankTok(i)
			}
		case "tracked", "ghost":
			if i == 0 || i+1 >= len(toks) {
				continue
			}
			prev := toks[i-1].text
			if prev != "let" && prev != "mut" && prev != "," && prev != "(" {
				continue
			}
			next := &toks[i+1]
			if verusIsNameTok(next) || next.text == "mut" {
				p.blankTok(i)
			}
		}
	}
}

// passLoopInvariants masks loop-header invariant/decreases regions:
// `for .. invariant .. decreases .. { }` → `for .. { }`. Only the
// header form (before the loop body block) is handled; any other
// placement surfaces as a projection parse error and flags the file.
func (p *verusProjector) passLoopInvariants() {
	toks := p.toks
	for i := 0; i < len(toks); i++ {
		t := &toks[i]
		if t.text != "invariant" || t.open || t.close {
			continue
		}
		depth := t.depth
		for j := i + 1; j < len(toks); j++ {
			tj := &toks[j]
			if tj.open {
				if tj.text == "{" && tj.depth == depth && !verusIsStructLitBrace(toks, j, i) {
					p.blank(t.start, tj.start)
					break
				}
				j = tj.match
				continue
			}
			if tj.depth < depth {
				break
			}
		}
	}
}

// --- metadata stamping + contract-call evidence ---------------------

// stampVerusRecords stamps mode/contract metadata onto the nodes
// the ordinary walk emitted from the projection and re-emits the
// call sites that lived inside the blanked contract clauses.
//
// Match only the identifier position emitted by emitRustDeclaration.
// A namesake in another module is not a fallback for an unparsed item.
func stampVerusRecords(result *parser.ExtractionResult, records []verusRecord, filePath string) {
	type position struct{ line, col int }
	byPos := make(map[position]*verusRecord, len(records))
	for i := range records {
		rec := &records[i]
		byPos[position{rec.line, rec.col}] = rec
	}
	for _, node := range result.Nodes {
		rec := byPos[position{node.StartLine, node.StartColumn}]
		if rec == nil || rec.name != node.Name {
			continue
		}
		switch node.Kind {
		case graph.KindFunction, graph.KindMethod, graph.KindConstant, graph.KindVariable:
		default:
			continue
		}
		if node.Meta == nil {
			node.Meta = map[string]any{}
		}
		if rec.mode != "" {
			node.Meta["verus"] = rec.mode
		}
		if len(rec.requires) > 0 {
			node.Meta["requires"] = strings.Join(rec.requires, ", ")
		}
		if len(rec.ensures) > 0 {
			node.Meta["ensures"] = strings.Join(rec.ensures, ", ")
		}
		if len(rec.recommends) > 0 {
			node.Meta["recommends"] = strings.Join(rec.recommends, ", ")
		}
		if len(rec.decreases) > 0 {
			node.Meta["decreases"] = strings.Join(rec.decreases, ", ")
		}
		for _, cl := range rec.clauses {
			emitVerusContractCalls(result, rec.toks, cl[0], cl[1], node.ID, filePath)
		}
	}
}

var verusContractCallKeywords = map[string]bool{
	"if": true, "while": true, "for": true, "match": true, "return": true,
	"loop": true, "in": true, "as": true, "let": true, "mut": true,
	"ref": true, "move": true, "dyn": true, "impl": true, "fn": true,
	"where": true, "unsafe": true, "pub": true, "extern": true,
	"async": true, "const": true, "static": true, "self": true,
	"forall": true, "exists": true, "old": true, "result": true,
}

// emitVerusContractCalls recovers call sites from one blanked
// contract clause. The clause no longer parses in the projection,
// but its calls are real evidence (ensures calling a spec fn is
// the dependency impact analysis needs), so they are scanned from
// the original tokens with the same shapes the macro scan uses.
func emitVerusContractCalls(result *parser.ExtractionResult, toks []verusTok, lo, hi int, fromID, filePath string) {
	emit := func(name, path, recv string, line int) {
		meta := map[string]any{"via_macro": "verus"}
		to := graph.UnresolvedMarker + name
		if recv != "" {
			to = graph.UnresolvedMarker + "*." + name
			if recv == "self" || recv == "Self" {
				meta["rust_recv"] = recv
			}
		} else if strings.Contains(path, "::") {
			meta["rust_path"] = path
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: fromID, To: to, Kind: graph.EdgeCalls,
			FilePath: filePath, Line: line, Meta: meta,
		})
	}
	for i := lo; i < hi; i++ {
		t := &toks[i]
		if t.open || t.close || !verusIsNameTok(t) {
			continue
		}
		name := verusNameText(t)
		if verusContractCallKeywords[name] {
			continue
		}
		// Macro invocations in contracts are patterns, not calls.
		if i+2 < hi && toks[i+1].text == "!" && toks[i+2].open {
			i = toks[i+2].match
			continue
		}
		isCall := i+1 < hi && toks[i+1].open && toks[i+1].text == "("
		if !isCall && i+2 < hi && toks[i+1].text == "::" && toks[i+2].text == "<" {
			end := verusSkipAngle(toks, i+2, hi)
			isCall = end < hi && toks[end].open && toks[end].text == "("
		}
		if !isCall {
			continue
		}
		prev := ""
		if i > lo {
			prev = toks[i-1].text
		}
		switch prev {
		case ".":
			recv := ""
			if i >= lo+2 {
				r := &toks[i-2]
				if verusIsNameTok(r) || r.text == "self" {
					recvOK := true
					if i-3 >= lo {
						before := &toks[i-3]
						if before.text == "." || before.text == "::" || before.close {
							recvOK = false
						}
					}
					if recvOK {
						recv = verusNameText(r)
					}
				}
			}
			emit(name, "", recv, t.line)
		case "::":
			parts := []string{name}
			for j := i - 1; j-1 >= lo && toks[j].text == "::"; j -= 2 {
				seg := &toks[j-1]
				if !verusIsNameTok(seg) && seg.text != "self" && seg.text != "super" && seg.text != "crate" {
					break
				}
				parts = append(parts, verusNameText(seg))
			}
			for a, b := 0, len(parts)-1; a < b; a, b = a+1, b-1 {
				parts[a], parts[b] = parts[b], parts[a]
			}
			emit(name, strings.Join(parts, "::"), "", t.line)
		default:
			if rustNonCallIdents[name] {
				continue
			}
			emit(name, "", "", t.line)
		}
	}
}
