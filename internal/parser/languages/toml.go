package languages

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/toml"
	"path/filepath"
	"strings"
)

// TOMLExtractor extracts TOML files into graph nodes and edges.
// Tables ([section]) become KindType, key-value pairs become KindVariable.
type TOMLExtractor struct {
	lang *sitter.Language
}

func NewTOMLExtractor() *TOMLExtractor {
	return &TOMLExtractor{lang: toml.GetLanguage()}
}

func (e *TOMLExtractor) Language() string     { return "toml" }
func (e *TOMLExtractor) Extensions() []string { return []string{".toml"} }

func (e *TOMLExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	tree, err := parser.ParseFile(src, e.lang)
	if err != nil {
		return nil, err
	}
	defer tree.Close()

	root := tree.RootNode()
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: int(root.EndPoint().Row) + 1,
		Language: "toml",
	}
	var libraryName string
	if filepath.Base(filePath) == "Cargo.toml" {
		libraryName = e.cargoLibraryName(root, src)
		if libraryName != "" {
			fileNode.Meta = map[string]any{"cargo_library_name": libraryName}
		}
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	e.walk(root, src, filePath, fileNode.ID, result, seen)
	if libraryName != "" && e.cargoDefaultLibraryPath(root, src) {
		// The dependency-manifest pass can replace the file node. The [lib]
		// declaration carries the explicit layout proof across index routes.
		for _, n := range result.Nodes {
			if n.ID == filePath+"::[lib]" {
				n.Meta = map[string]any{"cargo_default_library_name": libraryName}
				break
			}
		}
	}

	return result, nil
}

func (e *TOMLExtractor) walk(node *sitter.Node, src []byte, filePath, fileID string, result *parser.ExtractionResult, seen map[string]bool) {
	if node == nil {
		return
	}

	nodeType := node.Type()

	switch nodeType {
	case "table":
		// Table header: first child is typically "[" then the key/dotted_key.
		// Look for a child that is a key or bare_key.
		name := e.extractTableName(node, src)
		if name != "" && !seen["table::"+name] {
			seen["table::"+name] = true
			id := filePath + "::[" + name + "]"
			result.Nodes = append(result.Nodes, &graph.Node{
				ID: id, Kind: graph.KindType, Name: "[" + name + "]",
				FilePath: filePath, StartLine: int(node.StartPoint().Row) + 1, EndLine: int(node.EndPoint().Row) + 1,
				Language: "toml",
			})
			result.Edges = append(result.Edges, &graph.Edge{
				From: fileID, To: id, Kind: graph.EdgeDefines,
				FilePath: filePath, Line: int(node.StartPoint().Row) + 1,
			})
		}

	case "pair":
		// Key-value pair. First named child should be the key.
		keyNode := e.findChild(node, "bare_key")
		if keyNode == nil {
			keyNode = e.findChild(node, "dotted_key")
		}
		if keyNode == nil {
			keyNode = e.findChild(node, "quoted_key")
		}
		if keyNode != nil {
			keyName := keyNode.Content(src)
			if keyName != "" && !seen["pair::"+keyName] {
				seen["pair::"+keyName] = true
				id := filePath + "::" + keyName
				result.Nodes = append(result.Nodes, &graph.Node{
					ID: id, Kind: graph.KindVariable, Name: keyName,
					FilePath: filePath, StartLine: int(node.StartPoint().Row) + 1, EndLine: int(node.EndPoint().Row) + 1,
					Language: "toml",
				})
				result.Edges = append(result.Edges, &graph.Edge{
					From: fileID, To: id, Kind: graph.EdgeDefines,
					FilePath: filePath, Line: int(node.StartPoint().Row) + 1,
				})
			}
		}
	}

	for i, _nc := 0, int(node.ChildCount()); i < _nc; i++ {
		child := node.Child(i)
		if child != nil {
			e.walk(child, src, filePath, fileID, result, seen)
		}
	}
}

func (e *TOMLExtractor) extractTableName(tableNode *sitter.Node, src []byte) string {
	// Walk children looking for bare_key or dotted_key inside brackets.
	for i, _nc := 0, int(tableNode.ChildCount()); i < _nc; i++ {
		child := tableNode.Child(i)
		if child == nil {
			continue
		}
		ct := child.Type()
		if ct == "bare_key" || ct == "dotted_key" || ct == "quoted_key" {
			return child.Content(src)
		}
		// Some grammars wrap the key in a different node.
		if ct != "[" && ct != "]" && ct != "comment" {
			text := child.Content(src)
			if text != "" && text != "[" && text != "]" {
				return text
			}
		}
	}
	return ""
}

func (e *TOMLExtractor) findChild(node *sitter.Node, childType string) *sitter.Node {
	for i, _nc := 0, int(node.ChildCount()); i < _nc; i++ {
		child := node.Child(i)
		if child != nil && child.Type() == childType {
			return child
		}
	}
	return nil
}

// Rust integration tests import their own package by its library name, not
// necessarily by the repository directory. Cargo permits an explicit [lib]
// name; otherwise the [package] name is used with dashes turned into `_`.
func (e *TOMLExtractor) cargoLibraryName(root *sitter.Node, src []byte) string {
	var pkg, lib string
	for table := range root.NamedChildren() {
		if table.Type() != "table" {
			continue
		}
		section := e.extractTableName(table, src)
		if section != "package" && section != "lib" {
			continue
		}
		for pair := range table.NamedChildren() {
			if pair.Type() != "pair" || pair.NamedChildCount() != 2 || pair.NamedChild(0).Content(src) != "name" {
				continue
			}
			value := pair.NamedChild(1)
			if value.Type() != "string" {
				continue
			}
			text := strings.Trim(value.Content(src), "\"'")
			if section == "lib" {
				lib = text
			} else {
				pkg = text
			}
		}
	}
	if lib == "" {
		lib = strings.ReplaceAll(pkg, "-", "_")
	}
	for _, c := range lib {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return ""
		}
	}
	return lib
}

// Only the default Rust file layout is supported by repository-based type proof.
func (e *TOMLExtractor) cargoDefaultLibraryPath(root *sitter.Node, src []byte) bool {
	seen := false
	for table := range root.NamedChildren() {
		if table.Type() != "table" || e.extractTableName(table, src) != "lib" {
			continue
		}
		for pair := range table.NamedChildren() {
			if pair.Type() != "pair" || pair.NamedChildCount() != 2 || strings.Trim(pair.NamedChild(0).Content(src), `"'`) != "path" {
				continue
			}
			if seen || strings.Trim(pair.NamedChild(1).Content(src), `"'`) != "src/lib.rs" {
				return false
			}
			seen = true
		}
	}
	return seen
}
