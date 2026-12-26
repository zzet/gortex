// Package rustshape reads Rust struct and enum declarations for change.verify.
package rustshape

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

// A named field already has its own node. Only the payload form and the
// positional fields of tuple structs/variants are missing from membership.
type Payload struct {
	Form   string
	Tuple  string
	Fields map[string]string
}

type Declaration struct {
	Digest   string
	Payload  Payload
	Variants map[string]Payload
}

// Stamp keeps an exact no-op witness without storing the entire item (which
// can include a large amount of documentation). Variants share the enum's.
func Stamp(meta map[string]any, item *sitter.Node, src []byte) {
	if item.HasError() {
		return
	}
	if item.Type() != "enum_variant" {
		meta["rust_decl_hash"] = digest(src[item.StartByte():item.EndByte()])
	}
	if item.Type() != "enum_item" {
		form, tuple := payloadForm(item.ChildByFieldName("body"), src)
		meta["rust_payload"] = form
		if tuple != "" {
			meta["rust_tuple"] = tuple
		}
	}
}

func digest(src []byte) string {
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:])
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
	decl := Declaration{Digest: digest(src)}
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
	return p, true
}

func conditional(n *sitter.Node, src []byte) bool {
	if n.Type() != "attribute_item" {
		return false
	}
	attr := n.NamedChild(0)
	return attr != nil && attr.NamedChild(0) != nil && strings.HasPrefix(attr.NamedChild(0).Content(src), "cfg")
}
