package languages

import (
	"fmt"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// GoConstantValuesFromAST validates literal inputs against already-persisted
// declaration identities. It never invokes an extractor or emits graph rows.
// The caller must first verify that source bytes match the accepted file hash.
func GoConstantValuesFromAST(tree *parser.ParseTree, nodes []*graph.Node) ([]parser.ConstValue, error) {
	if tree == nil || tree.Tree() == nil || tree.Lang() != "go" {
		return nil, fmt.Errorf("go constant projection: missing Go AST")
	}
	source := tree.Source()
	declarations := make(map[int][]*sitter.Node)
	var walk func(*sitter.Node)
	walk = func(node *sitter.Node) {
		if node == nil {
			return
		}
		switch node.Type() {
		case "function_declaration", "method_declaration", "const_declaration":
			line := int(node.StartPoint().Row) + 1
			declarations[line] = append(declarations[line], node)
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			walk(node.NamedChild(i))
		}
	}
	walk(tree.Tree().RootNode())
	var values []parser.ConstValue
	for _, node := range nodes {
		if node == nil || node.Language != "go" {
			continue
		}
		if node.Kind != graph.KindConstant && node.Kind != graph.KindFunction && node.Kind != graph.KindMethod {
			continue
		}
		matched := false
		for _, declaration := range declarations[node.StartLine] {
			var value string
			var literal bool
			switch node.Kind {
			case graph.KindConstant:
				if declaration.Type() != "const_declaration" {
					continue
				}
				identityMatches := false
				for i := 0; i < int(declaration.NamedChildCount()); i++ {
					spec := declaration.NamedChild(i)
					if spec == nil || spec.Type() != "const_spec" {
						continue
					}
					name := spec.ChildByFieldName("name")
					if name != nil && name.Content(source) == node.Name {
						identityMatches = true
						break
					}
				}
				if !identityMatches {
					continue
				}
				if containsGoIotaBlock(declaration.Content(source)) {
					return nil, fmt.Errorf("go constant projection: inconsistent enum identity %s", node.ID)
				}
				value, literal = goConstLiteralValue(declaration, node.Name, source)
			case graph.KindFunction, graph.KindMethod:
				expected := "function_declaration"
				if node.Kind == graph.KindMethod {
					expected = "method_declaration"
				}
				name := declaration.ChildByFieldName("name")
				if declaration.Type() != expected || name == nil || name.Content(source) != node.Name {
					continue
				}
				value, literal = goFuncSingleReturnLiteral(declaration, source)
			}
			if matched {
				return nil, fmt.Errorf("go constant projection: ambiguous declaration %s", node.ID)
			}
			matched = true
			if literal {
				values = append(values, parser.ConstValue{NodeID: node.ID, FilePath: node.FilePath, Value: value})
			}
		}
		if !matched {
			return nil, fmt.Errorf("go constant projection: missing declaration %s", node.ID)
		}
	}
	return values, nil
}
