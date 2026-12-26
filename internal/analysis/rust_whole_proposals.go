package analysis

import (
	"strings"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/rustparams"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

// Parsing of complete Rust declaration proposals. Every parser fails
// closed (ok=false) on cfg attributes, macro-generated members, duplicate
// names, or anything besides the one expected item.

type rustProposedTraitMethod struct {
	name       string
	sig        string // declaration text without body or trailing semicolon
	hasDefault bool
}

type rustProposedOther struct {
	name string
	sig  string // normalized declaration text
}

type rustProposedTrait struct {
	methods []rustProposedTraitMethod
	others  []rustProposedOther
	header  string // normalized declaration prefix, comparable to the indexed stamp
}

func parseRustProposedTrait(proposal, name string) (rustProposedTrait, bool) {
	src := []byte(strings.TrimSpace(proposal))
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return rustProposedTrait{}, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return rustProposedTrait{}, false
	}
	var item *sitter.Node
	for child := range root.NamedChildren() {
		switch child.Type() {
		case "line_comment", "block_comment":
			continue
		case "attribute_item":
			if item == nil && !rustAttrIsCfg(child, src) {
				continue
			}
			return rustProposedTrait{}, false
		case "trait_item":
			if item != nil || child.ChildByFieldName("name") == nil || child.ChildByFieldName("name").Content(src) != name {
				return rustProposedTrait{}, false
			}
			item = child
		default:
			return rustProposedTrait{}, false
		}
	}
	if item == nil {
		return rustProposedTrait{}, false
	}
	parsed := rustProposedTrait{header: rustparams.DeclarationHeader(item, src)}
	body := item.ChildByFieldName("body")
	if body == nil {
		return rustProposedTrait{}, false
	}
	seen := map[string]bool{}
	for member := range body.NamedChildren() {
		switch member.Type() {
		case "line_comment", "block_comment":
			continue
		case "attribute_item":
			if rustAttrIsCfg(member, src) {
				return rustProposedTrait{}, false
			}
			continue
		case "function_signature_item", "function_item":
			nameNode := member.ChildByFieldName("name")
			if nameNode == nil {
				return rustProposedTrait{}, false
			}
			mName := nameNode.Content(src)
			if seen[mName] {
				return rustProposedTrait{}, false
			}
			seen[mName] = true
			text := member.Content(src)
			hasDefault := false
			if b := member.ChildByFieldName("body"); b != nil {
				hasDefault = true
				text = string(src[member.StartByte():b.StartByte()])
			}
			parsed.methods = append(parsed.methods, rustProposedTraitMethod{
				name:       mName,
				sig:        strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";")),
				hasDefault: hasDefault,
			})
		case "associated_type", "const_item":
			nameNode := member.ChildByFieldName("name")
			if nameNode == nil {
				return rustProposedTrait{}, false
			}
			parsed.others = append(parsed.others, rustProposedOther{name: nameNode.Content(src), sig: normalizeRustSig(member.Content(src))})
		default:
			return rustProposedTrait{}, false
		}
	}
	return parsed, true
}

// rustDeriveBase reduces a derive path (serde::Serialize, Iterator<Item=T>)
// to its base trait name.
func rustDeriveBase(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "<"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "::"); i >= 0 {
		s = s[i+2:]
	}
	return strings.TrimSpace(s)
}

// parseRustProposedDerives reads derive lists from one complete struct or
// enum declaration. flavor narrows the item kind when recorded.
func parseRustProposedDerives(proposal, name, flavor string) (map[string]bool, bool) {
	src := []byte(strings.TrimSpace(proposal))
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return nil, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return nil, false
	}
	derives := map[string]bool{}
	found := false
	for child := range root.NamedChildren() {
		switch child.Type() {
		case "line_comment", "block_comment":
			continue
		case "attribute_item":
			if found || rustAttrIsCfg(child, src) {
				return nil, false
			}
			for base := range rustDeriveAttrBases(child, src) {
				derives[base] = true
			}
		case "struct_item", "enum_item":
			kind := strings.TrimSuffix(child.Type(), "_item")
			if found || (flavor != "" && kind != flavor) || child.ChildByFieldName("name") == nil || child.ChildByFieldName("name").Content(src) != name {
				return nil, false
			}
			found = true
			for sub := range child.NamedChildren() {
				if sub.Type() == "attribute_item" {
					for base := range rustDeriveAttrBases(sub, src) {
						derives[base] = true
					}
				}
			}
		default:
			return nil, false
		}
	}
	if !found {
		return nil, false
	}
	return derives, true
}

func rustDeriveAttrBases(attr *sitter.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	inner := attr.NamedChild(0)
	if inner == nil || inner.Type() != "attribute" {
		return out
	}
	var head, args string
	for c := range inner.NamedChildren() {
		switch c.Type() {
		case "scoped_identifier", "identifier", "path":
			if head == "" {
				head = c.Content(src)
			}
		case "token_tree":
			args = c.Content(src)
		}
	}
	if head != "derive" && !strings.HasSuffix(head, "::derive") {
		return out
	}
	args = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(args), "("), ")")
	for _, entry := range splitRustTopLevel(args) {
		if base := rustDeriveBase(entry); base != "" {
			out[base] = true
		}
	}
	return out
}

func splitRustTopLevel(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i := range len(s) {
		switch s[i] {
		case '<', '(', '[', '{':
			depth++
		case '>', ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

func rustAttrIsCfg(attr *sitter.Node, src []byte) bool {
	if attr == nil || attr.Type() != "attribute_item" {
		return false
	}
	inner := attr.NamedChild(0)
	if inner == nil {
		return false
	}
	for c := range inner.NamedChildren() {
		head := c.Content(src)
		return head == "cfg" || strings.HasSuffix(head, "::cfg")
	}
	return false
}

func normalizeRustSig(sig string) string {
	return strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(sig), ";")), " ")
}

// rustSignatureReturnText extracts the return type following the parameter
// list (up to a where clause), whitespace-normalized. "" when absent.
func rustSignatureReturnText(sig string) string {
	open := strings.Index(sig, "(")
	if open < 0 {
		if _, rest, found := strings.Cut(sig, "->"); found {
			return normalizeRustSig(rest)
		}
		return ""
	}
	depth := 0
	for i := open; i < len(sig); i++ {
		switch sig[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sig[i+1:]), "->"))
				if rest == "where" || strings.HasPrefix(rest, "where ") {
					return ""
				}
				rest, _, _ = strings.Cut(rest, " where ")
				return normalizeRustSig(rest)
			}
		}
	}
	return ""
}

// rustTraitBaseFromPath reads the trait named by a qualified call path:
// "<Point as Clone>::clone" and "std::clone::Clone::clone" name Clone.
func rustTraitBaseFromPath(path string) string {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(path, "<") {
		if _, rest, found := strings.Cut(path, " as "); found {
			if trait, _, ok := strings.Cut(rest, ">"); ok {
				return rustDeriveBase(trait)
			}
		}
		return ""
	}
	parts := strings.Split(path, "::")
	if len(parts) < 2 {
		return ""
	}
	return rustDeriveBase(parts[len(parts)-2])
}
