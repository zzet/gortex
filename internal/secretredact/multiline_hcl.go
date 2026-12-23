package secretredact

import (
	"context"
	"regexp"
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/hcl"
)

var hclTraversalReference = regexp.MustCompile(`^\$\{[ \t]*[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)+[ \t]*\}$`)

func redactHCLHeredocs(body string) (string, int) {
	if !strings.Contains(body, "<<") {
		return body, 0
	}
	// The pinned HCL grammar owns the quoting/comment state, including
	// interpolations spanning more than one line.
	source := []byte(body)
	if !strings.HasSuffix(body, "\n") {
		source = append(source, '\n')
	}
	parser := sitter.NewParser()
	defer parser.Close()
	parser.SetLanguage(hcl.GetLanguage())
	tree, err := parser.ParseCtx(context.Background(), nil, source)
	if err != nil {
		return withholdUnparsedHCL(body)
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		// Parser recovery can lose an opener or terminator. Do not serve
		// a partially understood heredoc-bearing file as unredacted text.
		return withholdUnparsedHCL(body)
	}

	type frame struct {
		node       *sitter.Node
		credential bool
	}
	stack := []frame{{node: root}}
	var out strings.Builder
	copied, hits := 0, 0
	for len(stack) > 0 {
		last := len(stack) - 1
		entry := stack[last]
		stack = stack[:last]
		node := entry.node
		switch node.Type() {
		case "attribute":
			if key := node.NamedChild(0); key != nil && key.Type() == "identifier" {
				entry.credential = entry.credential || KeyIsCredential(key.Content(source))
			}
		case "object_elem":
			if key := node.ChildByFieldName("key"); key != nil {
				entry.credential = entry.credential || KeyIsCredential(strings.Trim(key.Content(source), "\""))
			}
		case "heredoc_template":
			if entry.credential {
				start, end, ok := hclHeredocBody(node, body)
				if !ok || start < copied {
					return withholdUnparsedHCL(body)
				}
				if start < end && !onlyHCLReferences(body[start:end]) {
					out.WriteString(body[copied:start])
					writeWithheldLines(&out, body[start:end])
					copied = end
					hits++
				}
				continue
			}
		}
		for child := int(node.NamedChildCount()) - 1; child >= 0; child-- {
			stack = append(stack, frame{node.NamedChild(child), entry.credential})
		}
	}
	if hits == 0 {
		return body, 0
	}
	out.WriteString(body[copied:])
	return out.String(), hits
}

func hclHeredocBody(node *sitter.Node, body string) (start, end int, ok bool) {
	var open, close *sitter.Node
	for child := range node.NamedChildren() {
		if child.Type() != "heredoc_identifier" {
			continue
		}
		if open == nil {
			open = child
		} else {
			close = child
		}
	}
	if open == nil || close == nil {
		return 0, 0, false
	}
	openEnd, closeStart := int(open.EndByte()), int(close.StartByte())
	if openEnd > closeStart || closeStart > len(body) {
		return 0, 0, false
	}
	between := body[openEnd:closeStart]
	first := strings.IndexByte(between, '\n')
	last := strings.LastIndexByte(between, '\n')
	if first < 0 {
		return 0, 0, false
	}
	return openEnd + first + 1, openEnd + last + 1, true
}

func onlyHCLReferences(body string) bool {
	found := false
	for line := range strings.SplitSeq(body, "\n") {
		if text := strings.TrimSpace(line); text != "" {
			if !hclTraversalReference.MatchString(text) {
				return false
			}
			found = true
		}
	}
	return found
}

func withholdUnparsedHCL(body string) (string, int) {
	var out strings.Builder
	writeWithheldLines(&out, body)
	return out.String(), 1
}
