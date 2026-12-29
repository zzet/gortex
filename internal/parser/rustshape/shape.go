// Package rustshape reads Rust struct and enum declarations for change.verify.
package rustshape

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

// A named field already has its own node. Only the payload form and the
// positional fields of tuple structs/variants are missing from membership.
// Tuple slots are keyed by position ("0", "1", ...) in Fields, matching
// the positional field nodes the extractor emits, so a slot whose type
// changed reads as a retype of that key rather than a removal.
type Payload struct {
	Form   string
	Tuple  string
	Fields map[string]string
}

type Declaration struct {
	Digest      string // token-canonical hash of the declaration (see canonicalDigests)
	NoVisDigest string // same, with the item's own visibility modifier removed
	Visibility  string // the item's own visibility modifier text, "" when absent
	Payload     Payload
	Variants    map[string]Payload
}

// Stamp keeps a short fingerprint for no-op checks without storing the
// entire declaration. Variants share the enum's fingerprint.
func Stamp(meta map[string]any, item *sitter.Node, src []byte) {
	if item.HasError() {
		return
	}
	if item.Type() != "enum_variant" {
		full, noVis, vis := canonicalDigests(item, src)
		meta["rust_decl_hash"] = full
		meta["rust_no_vis_hash"] = noVis
		if vis != "" {
			meta["rust_visibility"] = vis
		}
	}
	if item.Type() != "enum_item" {
		form, tuple := payloadForm(item.ChildByFieldName("body"), src)
		meta["rust_payload"] = form
		if tuple != "" {
			meta["rust_tuple"] = tuple
		}
	}
}

// canonicalDigests folds a declaration to its tree-sitter leaf tokens:
// whitespace between tokens is not a leaf, so it drops out, while leaf
// boundaries (and literal contents, which are leaves) are preserved by
// the separator. Comments are leaves too and are skipped. The second
// digest additionally drops the leaves under the item's own
// visibility_modifier, and the third return is that modifier's text.
// The attributes stacked above the item are siblings, not part of it,
// but they are part of the declaration both the index and a proposal
// restate, so identical stacked-attribute evidence leads both digests:
// adding or removing #[repr(C)] (or a derive) is a real change in
// either direction, never a silent no-op or a visibility-only one.
func canonicalDigests(item *sitter.Node, src []byte) (full, noVis, vis string) {
	var visNode *sitter.Node
	for i := 0; i < int(item.ChildCount()); i++ {
		if c := item.Child(i); c != nil && c.Type() == "visibility_modifier" {
			visNode = c
			break
		}
	}
	fullHash, noVisHash := sha256.New(), sha256.New()
	var vb strings.Builder
	lastVis := ""
	write := func(leaf *sitter.Node, inVis bool) {
		text := src[leaf.StartByte():leaf.EndByte()]
		writeLeaf(fullHash, text)
		if inVis {
			// Keep word tokens apart (`in crate` must not fuse into
			// `incrate`); punctuation leaves need no separator.
			if lastVis != "" && len(text) > 0 && isVisWordByte(lastVis[len(lastVis)-1]) && isVisWordByte(text[0]) {
				vb.WriteByte(' ')
			}
			vb.Write(text)
			lastVis = string(text)
		} else {
			writeLeaf(noVisHash, text)
		}
	}
	var prefixes []*sitter.Node
	for prev := item.PrevSibling(); prev != nil; prev = prev.PrevSibling() {
		switch prev.Type() {
		case "attribute_item":
			prefixes = append(prefixes, prev)
		case "line_comment", "block_comment":
		default:
			prev = nil
		}
		if prev == nil {
			break
		}
	}
	for i := len(prefixes) - 1; i >= 0; i-- {
		walkLeaves(prefixes[i], nil, write)
	}
	walkLeaves(item, visNode, write)
	return hexDigest(fullHash), hexDigest(noVisHash), vb.String()
}

func isVisWordByte(b byte) bool {
	return b == '_' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9'
}

// leafSep separates leaf tokens in the canonical stream. It is shared:
// hash.Hash.Write does not retain the slice, so concurrent stamps can
// read it safely without a per-leaf allocation.
var leafSep = []byte{0}

func writeLeaf(h hash.Hash, text []byte) {
	h.Write(text)
	h.Write(leafSep)
}

func hexDigest(h hash.Hash) string {
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func walkLeaves(n *sitter.Node, visNode *sitter.Node, fn func(leaf *sitter.Node, inVis bool)) {
	var rec func(n *sitter.Node, inVis bool)
	rec = func(n *sitter.Node, inVis bool) {
		if n == nil {
			return
		}
		if visNode != nil && n.Equal(visNode) {
			inVis = true
		}
		// Comments may be subtrees (doc-comment markers) rather than
		// leaves depending on grammar version; skip the whole subtree.
		switch n.Type() {
		case "line_comment", "block_comment", "doc_comment":
			return
		}
		if int(n.ChildCount()) == 0 {
			fn(n, inVis)
			return
		}
		for i := 0; i < int(n.ChildCount()); i++ {
			rec(n.Child(i), inVis)
		}
	}
	rec(n, false)
}

// TypeTextEqual reports whether two type texts are the same token
// sequence, ignoring whitespace and comments between tokens. It runs
// only on the verify path, and only for texts that are not already
// byte-equal after trimming: each side is parsed once inside a tiny
// synthetic struct and compared by its type node's leaf tokens, so
// literal contents and token boundaries are preserved.
func TypeTextEqual(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == b {
		return true
	}
	ca, okA := canonicalTypeText(a)
	cb, okB := canonicalTypeText(b)
	return okA && okB && ca == cb
}

func canonicalTypeText(text string) (string, bool) {
	src := []byte("struct S{x:" + text + "}")
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return "", false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return "", false
	}
	for child := range root.NamedChildren() {
		if child.Type() != "struct_item" {
			continue
		}
		body := child.ChildByFieldName("body")
		if body == nil {
			return "", false
		}
		for f := range body.NamedChildren() {
			if f.Type() != "field_declaration" {
				continue
			}
			typ := f.ChildByFieldName("type")
			if typ == nil {
				return "", false
			}
			var b strings.Builder
			walkLeaves(typ, nil, func(leaf *sitter.Node, _ bool) {
				b.Write(src[leaf.StartByte():leaf.EndByte()])
				b.WriteByte(0)
			})
			return b.String(), true
		}
		return "", false
	}
	return "", false
}

func payloadForm(body *sitter.Node, src []byte) (string, string) {
	if body == nil {
		return "unit", ""
	}
	if body.Type() == "field_declaration_list" {
		return "named", ""
	}
	arity := 0
	for c := range body.NamedChildren() {
		switch c.Type() {
		case "visibility_modifier", "attribute_item", "line_comment", "block_comment":
		default:
			arity++
		}
	}
	return "tuple/" + strconv.Itoa(arity), body.Content(src)
}

// Parse accepts exactly one complete declaration of the indexed kind and
// name. A cfg-dependent member list isn't a single required-field contract.
func Parse(text, kind, name string) (Declaration, bool) {
	src := []byte(strings.TrimSpace(text))
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return Declaration{}, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return Declaration{}, false
	}
	var item *sitter.Node
	for child := range root.NamedChildren() {
		switch child.Type() {
		case "line_comment", "block_comment":
			continue
		case "attribute_item":
			if item == nil && !conditional(child, src) {
				continue
			}
		case kind + "_item":
			if item == nil && child.ChildByFieldName("name").Content(src) == name {
				item = child
				continue
			}
		}
		return Declaration{}, false
	}
	if item == nil {
		return Declaration{}, false
	}
	full, noVis, vis := canonicalDigests(item, src)
	decl := Declaration{
		Digest:      full,
		NoVisDigest: noVis,
		Visibility:  vis,
	}
	if kind == "struct" {
		p, ok := readPayload(item, src)
		decl.Payload = p
		return decl, ok
	}
	decl.Variants = make(map[string]Payload)
	for v := range item.ChildByFieldName("body").NamedChildren() {
		if conditional(v, src) {
			return Declaration{}, false
		}
		if v.Type() != "enum_variant" {
			continue
		}
		key := v.ChildByFieldName("name").Content(src)
		p, ok := readPayload(v, src)
		if _, duplicate := decl.Variants[key]; duplicate || !ok {
			return Declaration{}, false
		}
		decl.Variants[key] = p
	}
	return decl, true
}

func readPayload(item *sitter.Node, src []byte) (Payload, bool) {
	body := item.ChildByFieldName("body")
	form, tuple := payloadForm(body, src)
	p := Payload{Form: form, Tuple: tuple}
	if body == nil {
		return p, true
	}
	for f := range body.NamedChildren() {
		if conditional(f, src) {
			return Payload{}, false
		}
		if f.Type() != "field_declaration" {
			continue
		}
		name := f.ChildByFieldName("name").Content(src)
		if p.Fields == nil {
			p.Fields = make(map[string]string)
		}
		if _, duplicate := p.Fields[name]; duplicate {
			return Payload{}, false
		}
		p.Fields[name] = f.ChildByFieldName("type").Content(src)
	}
	if strings.HasPrefix(form, "tuple/") {
		for i, slot := range tupleSlots(body, src) {
			if p.Fields == nil {
				p.Fields = make(map[string]string)
			}
			p.Fields[strconv.Itoa(i)] = slot
		}
	}
	return p, true
}

// tupleSlots returns a tuple body's slot type texts in order. The
// grammar marks slot types with the "type" field name (the same test
// the extractor's positional-field emitter uses); without any such
// marking, the remaining named children are the slots.
func tupleSlots(body *sitter.Node, src []byte) []string {
	var slots []string
	for i := 0; i < int(body.ChildCount()); i++ {
		if c := body.Child(i); c != nil && body.FieldNameForChild(i) == "type" {
			slots = append(slots, c.Content(src))
		}
	}
	if len(slots) > 0 {
		return slots
	}
	for c := range body.NamedChildren() {
		switch c.Type() {
		case "visibility_modifier", "attribute_item", "line_comment", "block_comment":
		case "field_declaration":
			if t := c.ChildByFieldName("type"); t != nil {
				slots = append(slots, t.Content(src))
			}
		default:
			slots = append(slots, c.Content(src))
		}
	}
	return slots
}

func conditional(n *sitter.Node, src []byte) bool {
	if n.Type() != "attribute_item" {
		return false
	}
	attr := n.NamedChild(0)
	return attr != nil && attr.NamedChild(0) != nil && strings.HasPrefix(attr.NamedChild(0).Content(src), "cfg")
}
