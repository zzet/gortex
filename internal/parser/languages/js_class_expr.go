package languages

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

type jsClassExprs struct {
	ids   map[uint32]string
	bound map[string]*sitter.Node
}

func nameClassExpressions(filePath string, src []byte, exprs []*parser.CapturedNode, nodes []*graph.Node, varNames []string) jsClassExprs {
	if len(exprs) == 0 {
		return jsClassExprs{}
	}
	named := jsClassExprs{ids: map[uint32]string{}, bound: map[string]*sitter.Node{}}
	taken := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		taken[n.ID] = true
	}
	for _, def := range exprs {
		name := def.Node.ChildByFieldName("name").Content(src)
		id := filePath + "::" + name
		if decl := jsBindingDeclaration(def.Node, name, src); decl != nil && !taken[id] {
			named.bound[name] = decl
			named.ids[def.Node.StartByte()] = id
			taken[id] = true
		}
	}
	for _, name := range varNames {
		if named.bound[name] == nil {
			taken[filePath+"::"+name] = true
		}
	}
	for _, def := range exprs {
		if _, done := named.ids[def.Node.StartByte()]; done {
			continue
		}
		name := def.Node.ChildByFieldName("name").Content(src)
		id, _ := disambiguateIDAt(taken, filePath+"::"+name, def.StartLine+1, int(def.Node.StartPoint().Column))
		named.ids[def.Node.StartByte()] = id
	}
	return named
}

func jsBindingDeclaration(class *sitter.Node, name string, src []byte) *sitter.Node {
	declarator := class.Parent()
	if declarator == nil || declarator.Type() != "variable_declarator" {
		return nil
	}
	if bound := declarator.ChildByFieldName("name"); bound == nil || bound.Content(src) != name {
		return nil
	}
	if decl := declarator.Parent(); decl != nil && jsIsTopLevelDeclaration(decl) {
		return decl
	}
	return nil
}

func jsIsTopLevelDeclaration(decl *sitter.Node) bool {
	parent := decl.Parent()
	if parent != nil && parent.Type() == "export_statement" {
		parent = parent.Parent()
	}
	return parent != nil && parent.Type() == "program"
}

func jsClassID(class *sitter.Node, name, filePath string, classIDs map[uint32]string) string {
	if class.Type() == "class" {
		return classIDs[class.StartByte()]
	}
	return filePath + "::" + name
}

func jsOwnsMember(class, member *sitter.Node) bool {
	if class.Type() != "class" {
		return true
	}
	parent := member.Parent()
	return parent != nil && parent.Type() != "object"
}

func retainMatch(m parser.QueryResult) parser.QueryResult {
	kept := parser.QueryResult{Captures: make(map[string]*parser.CapturedNode, len(m.Captures))}
	for name, c := range m.Captures {
		capture := *c
		kept.Captures[name] = &capture
	}
	return kept
}
