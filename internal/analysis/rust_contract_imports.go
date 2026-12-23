package analysis

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// File imports are not inherited by inline modules. Only use them for a
// declaration known to be at the root, never by matching a type's basename.
func rustContractImports(g graph.Reader, node *graph.Node) map[string]string {
	if node.Language != "rust" || node.FilePath == "" || node.Meta["scope_mod"] != nil {
		return nil
	}
	var traitID string
	if node.Meta["trait_decl"] == "true" {
		// Trait methods carry the file-root marker on their owner.
		owner, _ := node.Meta["receiver"].(string)
		traitID = node.FilePath + "::" + owner
		trait := g.GetNode(traitID)
		if trait == nil || trait.Kind != graph.KindInterface || trait.Meta["rust_file_root"] != true {
			return nil
		}
	} else if node.Meta["rust_root_function"] != true && node.Meta["rust_file_root"] != true {
		return nil
	}
	imports := resolver.RustRootUsePaths(g, node.FilePath)
	for local, path := range imports {
		// Includes parameters inherited from the enclosing impl block.
		head, _, _ := strings.Cut(path, "::")
		if node.HasTypeParam(local) || node.HasTypeParam(strings.TrimSpace(head)) {
			delete(imports, local)
		}
	}
	if len(imports) == 0 {
		return nil
	}
	for _, decl := range g.GetFileNodes(node.FilePath) {
		if decl.Meta["scope_mod"] != nil || imports[decl.Name] == "" {
			continue
		}
		switch decl.Kind {
		case graph.KindType, graph.KindInterface, graph.KindPackage:
			delete(imports, decl.Name)
		case graph.KindGenericParam:
			if traitID != "" && strings.HasPrefix(decl.ID, traitID+"#tparam:") {
				delete(imports, decl.Name)
			}
		}
	}
	return imports
}
