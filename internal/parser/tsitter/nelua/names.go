package nelua

import (
	"strings"

	"github.com/zzet/gortex/internal/parser/tsitter"
)

// FunctionName returns the receiver and leaf name used by both symbol
// extraction and selective body compression. In M.A:run, M.A is the name
// field and run is a sibling. In M.A.run the field contains all three.
func FunctionName(decl *tsitter.Node, src []byte) (receiver, name string) {
	if decl.Type() == "function_expression" || decl.Type() == "lambda_expression" {
		parent := decl.Parent()
		if parent == nil || (parent.Type() != "variable_declaration" && parent.Type() != "assignment_statement") {
			return "", ""
		}
		names, values := Bindings(parent)
		for i, value := range values {
			if value.Equal(decl) && i < len(names) {
				return Name(names[i], src)
			}
		}
		return "", ""
	}
	id := decl.ChildByFieldName("name")
	if id == nil || id.IsMissing() || id.HasError() || strings.Contains(id.Content(src), "#|") {
		return "", ""
	}
	for next := id.NextNamedSibling(); next != nil; next = next.NextNamedSibling() {
		if next.Type() == "comment" {
			continue
		}
		if next.Type() == "preprocess_name" {
			return "", ""
		}
		if next.Type() == "identifier" {
			return id.Content(src), next.Content(src)
		}
		break
	}
	full := id.Content(src)
	if dot := strings.LastIndexByte(full, '.'); dot > 0 {
		return strings.TrimSpace(full[:dot]), strings.TrimSpace(full[dot+1:])
	}
	return "", full
}

// Bindings pairs declarations and assignments by position, ignoring comments
// on either side of the equals sign. Either list may be longer than the other.
func Bindings(stmt *tsitter.Node) (names, values []*tsitter.Node) {
	initialized := false
	for i, count := 0, int(stmt.ChildCount()); i < count; i++ {
		child := stmt.Child(i)
		switch {
		case child.Type() == "=":
			initialized = true
		case !child.IsNamed() || child.Type() == "comment":
			continue
		case initialized:
			values = append(values, child)
		default:
			names = append(names, child)
		}
	}
	return names, values
}

// Name splits a reference or binding into receiver and leaf name.
func Name(n *tsitter.Node, src []byte) (receiver, name string) {
	if n != nil && n.Type() == "parameter" {
		n = n.ChildByFieldName("name")
	}
	if n == nil || n.IsMissing() {
		return "", ""
	}
	switch n.Type() {
	case "identifier":
		return "", n.Content(src)
	case "declaration_name", "member_expression":
		if n.Type() == "declaration_name" && strings.Contains(n.Content(src), "#|") {
			return "", ""
		}
		last := n.NamedChild(int(n.NamedChildCount()) - 1)
		if last == nil || last.Type() != "identifier" || last.IsMissing() {
			return "", ""
		}
		// Avoid retaining a whole expression for a call through e.g.
		// make_widget(...):show(). Its method name is still known.
		if n.EndByte()-n.StartByte() > 512 {
			return "*", last.Content(src)
		}
		text := string(src[n.StartByte():last.StartByte()])
		if i := strings.LastIndexAny(text, ".:"); i > 0 {
			return strings.TrimSpace(text[:i]), last.Content(src)
		}
	}
	return "", ""
}
