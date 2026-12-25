package analysis

import (
	"maps"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// Only file-level facts are shared by declarations in a verification pass.
// A method's type parameters can shadow an import without hiding it from
// the next method in the same file.
type rustImportCache map[string]rustFileImports

type rustFileImports struct {
	paths       map[string]string
	traitParams []*graph.Node
}

func readRustFileImports(g graph.Reader, file string) rustFileImports {
	f := rustFileImports{paths: resolver.RustRootUsePaths(g, file)}
	if len(f.paths) == 0 {
		return f
	}
	for _, decl := range g.GetFileNodes(file) {
		if decl.Meta["scope_mod"] != nil || f.paths[decl.Name] == "" {
			continue
		}
		switch decl.Kind {
		case graph.KindType, graph.KindInterface, graph.KindPackage:
			delete(f.paths, decl.Name)
		case graph.KindGenericParam:
			f.traitParams = append(f.traitParams, decl)
		}
	}
	return f
}

// File imports are not inherited by inline modules. Only use them for a
// declaration known to be at the root, never by matching a type's basename.
func rustContractImports(g graph.Reader, node *graph.Node, cache rustImportCache) map[string]string {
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
	file, ok := cache[node.FilePath]
	if !ok {
		file = readRustFileImports(g, node.FilePath)
		cache[node.FilePath] = file
	}
	imports := file.paths
	cloned := false
	hide := func(name string) {
		if !cloned {
			imports = maps.Clone(imports)
			cloned = true
		}
		delete(imports, name)
	}
	if node.Meta["type_params"] != nil {
		for local, path := range file.paths {
			head, _, _ := strings.Cut(path, "::")
			if node.HasTypeParam(local) || node.HasTypeParam(strings.TrimSpace(head)) {
				hide(local)
			}
		}
	}
	if traitID != "" {
		for _, param := range file.traitParams {
			if strings.HasPrefix(param.ID, traitID+"#tparam:") {
				hide(param.Name)
			}
		}
	}
	return imports
}
