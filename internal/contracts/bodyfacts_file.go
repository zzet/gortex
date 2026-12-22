package contracts

import (
	"context"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// GoBodyFactsForFile indexes one accepted file once, avoiding one root scan per
// function. It uses only the supplied AST/source and never a BindingResolver.
// Returned facts belong to the caller-owned tree and must not outlive it.
//
// A function that matches no declaration on its line, or more than one, has no
// facts: unmatched lists its ID. The other functions of the file keep theirs,
// and the caller must not read the missing facts as empty ones.
func GoBodyFactsForFile(ctx context.Context, tree *parser.ParseTree, nodes []*graph.Node) (facts map[string]BodyFacts, unmatched []string, err error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("body facts: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if tree == nil || tree.Tree() == nil || tree.Lang() != "go" {
		return nil, nil, fmt.Errorf("body facts: incomplete accepted Go tree")
	}
	type indexedBody struct {
		name, receiver string
		body           *sitter.Node
	}
	bodies := make(map[int][]indexedBody)
	var visit func(*sitter.Node) error
	visit = func(node *sitter.Node) error {
		if node == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch node.Type() {
		case "function_declaration", "method_declaration", "func_literal":
			name := ""
			if named := node.ChildByFieldName("name"); named != nil {
				name = named.Content(tree.Source())
			}
			// Bodyless declarations are accepted Go syntax, not missing AST evidence.
			bodies[int(node.StartPoint().Row)+1] = append(bodies[int(node.StartPoint().Row)+1], indexedBody{name, goBodyFactsReceiver(node, tree.Source()), node.ChildByFieldName("body")})
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if err := visit(node.NamedChild(i)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(tree.Tree().RootNode()); err != nil {
		return nil, nil, err
	}
	facts = make(map[string]BodyFacts)
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if node == nil || node.Kind != graph.KindFunction && node.Kind != graph.KindMethod {
			continue
		}
		var body *sitter.Node
		matches := 0
		for _, candidate := range bodies[node.StartLine] {
			receiver, _ := node.Meta["receiver"].(string)
			if candidate.name == node.Name && (node.Kind != graph.KindMethod || receiver == candidate.receiver) {
				matches++
				body = candidate.body
			}
		}
		if matches == 0 && len(bodies[node.StartLine]) == 1 && bodies[node.StartLine][0].name == "" {
			matches = 1
			body = bodies[node.StartLine][0].body
		}
		if matches != 1 {
			unmatched = append(unmatched, node.ID)
			continue
		}
		bf := &goBodyFacts{tree: tree, src: tree.Source(), handler: node, body: body, bindings: make(map[string]Binding)}
		bf.walk(body)
		facts[node.ID] = bf
	}
	return facts, unmatched, nil
}

func goBodyFactsReceiver(method *sitter.Node, src []byte) string {
	receiver := method.ChildByFieldName("receiver")
	if receiver == nil {
		return ""
	}
	var find func(*sitter.Node) string
	find = func(node *sitter.Node) string {
		if node == nil {
			return ""
		}
		if node.Type() == "type_identifier" {
			return node.Content(src)
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if found := find(node.NamedChild(i)); found != "" {
				return found
			}
		}
		return ""
	}
	return find(receiver)
}
