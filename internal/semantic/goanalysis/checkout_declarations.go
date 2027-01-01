package goanalysis

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// mapCheckoutContextDeclarations maps the handle's uses of declarations that
// live in files the handle does not carry onto the nodes the layer below
// serves for them, and returns how many objects it mapped.
//
// A whole-module load maps such a declaration through its own package's
// definitions: the defining package is a root, its TypesInfo.Defs names the
// object, and the node sits in the graph at the declaration's position. A
// checkout pass reads its node projection from the generation handle, which
// carries only the files the generation re-derived — so a use in a re-derived
// file of a declaration in an unchanged file (a call into another package, a
// type from a sibling file) found no node and was dropped: the edge lost its
// type-resolved provenance, which a clean index gives it.
//
// The object is the same one the whole-module load would map (go/types
// imports it from export data or type-checks it from source, with the same
// position), and the node is the layer below's copy of the declaration at that
// position — which is what the whole-module load would find, because the file
// is unchanged by this generation (every changed file is on the handle) and
// the layer below is the composed state of every file the generation does not
// carry. Matching reuses matchRepoDefinitionNode without syntax context: only
// declarations another file can use are asked for (package-level functions,
// types, constants and variables, methods and fields), and those are the
// kinds the context-free ranks already classify.
//
// Only objects of the main module's own packages and of the in-repo replace
// targets the build includes (nested) are mapped: a whole-module load loads
// those as roots and maps them, but does not map vendored or other modules'
// declarations either (they go through the externals attribution). On a
// handle-rooted load a replace target's package is a dependency; mapping it
// keeps the edge the whole-module load writes. Objects on the handle's own
// files, or already mapped, are left alone.
func mapCheckoutContextDeclarations(
	pkgs []*packages.Package,
	closure map[string]*packages.Package,
	fset *token.FileSet,
	paths *graphPaths,
	handleFiles map[string]struct{},
	objToNode map[types.Object]string,
	reader semantic.CheckoutDeclarationReader,
	nested nestedBuildModules,
) int {
	if reader == nil || fset == nil {
		return 0
	}
	owned := checkoutOwnedPackages(pkgs, nested)
	if owned == nil {
		return 0
	}
	byPath := make(map[string][]pendingDeclaration)
	seen := make(map[types.Object]struct{})
	var trimmedFiles map[string]string
	for _, pkg := range pkgs {
		if pkg == nil || pkg.TypesInfo == nil {
			continue
		}
		for ident, obj := range pkg.TypesInfo.Uses {
			if obj == nil || obj.Pkg() == nil || !obj.Pos().IsValid() {
				continue
			}
			if _, done := seen[obj]; done {
				continue
			}
			// Only a use the pass projects can carry the mapping into an
			// edge: resolveGoUse keeps a use only when its (line-directive
			// adjusted) position lies in a function of a handle file. A use in
			// a sibling file of a root package (parsed for its declarations,
			// never projected) must not make the layer below serve that
			// declaration's whole file: in a package of hundreds of files that
			// read was the pass's dominant cost and changed no edge.
			if !handleFileUse(ident, fset, paths, handleFiles) {
				continue
			}
			seen[obj] = struct{}{}
			if _, mapped := objToNode[obj]; mapped {
				continue
			}
			if !owned(obj.Pkg().Path()) || !contextDeclarationKind(obj) {
				continue
			}
			pos, relPath := paths.relOfPos(fset, obj.Pos())
			if relPath == "" && !filepath.IsAbs(pos.Filename) {
				if trimmedFiles == nil {
					trimmedFiles = checkoutTrimmedDeclarationFilesWithClosure(pkgs, closure, paths.absRoot, owned)
				}
				relPath = trimmedFiles[filepath.ToSlash(pos.Filename)]
			}
			if relPath == "" || pos.Line <= 0 || !strings.HasSuffix(relPath, ".go") || excludedFromModuleLoad(relPath) {
				continue
			}
			graphPath := scopedGraphPath(paths.repoPrefix, relPath)
			if _, onHandle := handleFiles[normalizeRelPath(graphPath)]; onHandle {
				continue
			}
			byPath[graphPath] = append(byPath[graphPath], pendingDeclaration{obj: obj, pos: pos})
		}
	}
	return len(mapPendingDeclarations(byPath, reader, objToNode))
}

// pendingDeclaration is an object whose node the layer below serves.
type pendingDeclaration struct {
	obj types.Object
	pos token.Position
}

// checkoutOwnedPackages returns the test for a package that the pass maps: one
// of the main module or of an in-repo replace target. nil without a main module.
func checkoutOwnedPackages(pkgs []*packages.Package, nested nestedBuildModules) func(importPath string) bool {
	for _, pkg := range pkgs {
		if pkg != nil && pkg.Module != nil && pkg.Module.Main && pkg.Module.Path != "" {
			modulePath := pkg.Module.Path
			return func(importPath string) bool {
				return mainModulePackage(importPath, modulePath) || nested.ownsPackage(importPath)
			}
		}
	}
	return nil
}

// withContextInterfaces returns the two maps with the interfaces added that the
// load holds in files the handle doesn't carry. A go.mod or go.work edit can
// move a re-derived type to another module's copy of an interface. No use names
// that interface, and the layer below links the type to the old copy.
func withContextInterfaces(
	pkgs []*packages.Package,
	fset *token.FileSet,
	paths *graphPaths,
	handleFiles map[string]struct{},
	objToNode map[types.Object]string,
	nodesByID map[string]*graph.Node,
	reader semantic.CheckoutDeclarationReader,
	nested nestedBuildModules,
) (map[types.Object]string, map[string]*graph.Node) {
	owned := checkoutOwnedPackages(pkgs, nested)
	if owned == nil || fset == nil {
		return objToNode, nodesByID
	}
	byPath := make(map[string][]pendingDeclaration)
	for _, pkg := range pkgs {
		if pkg == nil || pkg.Types == nil || !owned(pkg.Types.Path()) {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			obj, isType := scope.Lookup(name).(*types.TypeName)
			if !isType || !types.IsInterface(obj.Type()) {
				continue
			}
			if _, mapped := objToNode[obj]; mapped {
				continue
			}
			pos, relPath := paths.relOfPos(fset, obj.Pos())
			if relPath == "" || pos.Line <= 0 || !strings.HasSuffix(relPath, ".go") || excludedFromModuleLoad(relPath) {
				continue
			}
			graphPath := scopedGraphPath(paths.repoPrefix, relPath)
			if _, onHandle := handleFiles[normalizeRelPath(graphPath)]; !onHandle {
				byPath[graphPath] = append(byPath[graphPath], pendingDeclaration{obj: obj, pos: pos})
			}
		}
	}
	objects, nodes := maps.Clone(objToNode), maps.Clone(nodesByID)
	for _, node := range mapPendingDeclarations(byPath, reader, objects) {
		nodes[node.ID] = node
	}
	return objects, nodes
}

// mapPendingDeclarations adds the objects that the layer below has a node for
// and returns those nodes, one per object.
func mapPendingDeclarations(
	byPath map[string][]pendingDeclaration, reader semantic.CheckoutDeclarationReader, objToNode map[types.Object]string,
) []*graph.Node {
	if len(byPath) == 0 {
		return nil
	}
	files := make([]string, 0, len(byPath))
	for graphPath := range byPath {
		files = append(files, graphPath)
	}
	sort.Strings(files)
	served := reader.GetFileNodesByPaths(files)
	var mapped []*graph.Node
	for _, graphPath := range files {
		fileNodes := served[graphPath]
		if len(fileNodes) == 0 {
			continue
		}
		goNodes := make([]*graph.Node, 0, len(fileNodes))
		for _, node := range fileNodes {
			if node != nil && node.Language == "go" {
				goNodes = append(goNodes, node)
			}
		}
		for _, want := range byPath[graphPath] {
			node := matchRepoDefinitionNode(goNodes, want.pos, want.obj.Name(), want.obj, goDefinitionContext{})
			if node == nil {
				continue
			}
			objToNode[want.obj] = node.ID
			mapped = append(mapped, node)
		}
	}
	return mapped
}

// checkoutTrimmedDeclarationFiles reverses the Go command's -trimpath file
// names using this load's exact source-file inventory. Only files physically
// inside the checkout and in the existing declaration namespace are eligible.
// A local replacement can qualify; an outside replacement, unknown //line
// target or generated file cannot acquire a checkout path by its basename.
func checkoutTrimmedDeclarationFiles(pkgs []*packages.Package, absRoot, modulePath string) map[string]string {
	return checkoutTrimmedDeclarationFilesWithClosure(pkgs, nil, absRoot, func(importPath string) bool {
		return mainModulePackage(importPath, modulePath)
	})
}

// checkoutTrimmedDeclarationFilesWithClosure is checkoutTrimmedDeclarationFiles
// over the packages owned reports, visiting the retained closure too.
func checkoutTrimmedDeclarationFilesWithClosure(pkgs []*packages.Package, closure map[string]*packages.Package, absRoot string, owned func(importPath string) bool) map[string]string {
	files := make(map[string]string)
	seen := make(map[*packages.Package]bool)
	var visit func(*packages.Package)
	visit = func(pkg *packages.Package) {
		if pkg == nil {
			return
		}
		if cur := closure[pkg.PkgPath]; cur != nil {
			pkg = cur
		}
		if seen[pkg] {
			return
		}
		seen[pkg] = true
		for _, dependency := range pkg.Imports {
			visit(dependency)
		}
		if pkg.Dir == "" || !owned(pkg.PkgPath) {
			return
		}
		prefix := pkg.PkgPath
		if module := pkg.Module; module != nil && module.Version != "" {
			prefix = module.Path + "@" + module.Version + strings.TrimPrefix(pkg.PkgPath, module.Path)
		}
		for _, file := range pkg.GoFiles {
			if !filepath.IsAbs(file) || filepath.Clean(filepath.Dir(file)) != filepath.Clean(pkg.Dir) {
				continue
			}
			rel := relativePath(file, absRoot)
			if rel == "" || excludedFromModuleLoad(rel) {
				continue
			}
			alias := prefix + "/" + filepath.Base(file)
			if previous, exists := files[alias]; exists && previous != rel {
				files[alias] = "" // An ambiguous alias grants no file identity.
			} else if !exists {
				files[alias] = rel
			}
		}
	}
	for _, pkg := range pkgs {
		visit(pkg)
	}
	for _, pkg := range closure {
		visit(pkg)
	}
	return files
}

// handleFileUse reports whether ident's position, as resolveGoUse reads it,
// lies in one of the handle's files.
func handleFileUse(ident *ast.Ident, fset *token.FileSet, paths *graphPaths, handleFiles map[string]struct{}) bool {
	if ident == nil || !ident.Pos().IsValid() {
		return false
	}
	_, graphPath := paths.ofPos(fset, ident.Pos())
	if graphPath == "" {
		return false
	}
	_, onHandle := handleFiles[normalizeRelPath(graphPath)]
	return onHandle
}

// mainModulePackage reports whether importPath is a package of the module
// whose path is modulePath.
func mainModulePackage(importPath, modulePath string) bool {
	return importPath == modulePath || strings.HasPrefix(importPath, modulePath+"/")
}

// contextDeclarationKind reports whether obj is a declaration another file can
// use by name: a function or method, a type, a constant, a package-level
// variable or a struct field. Parameters, locals and labels are file-private
// and never reach this path through a handle file's use.
func contextDeclarationKind(obj types.Object) bool {
	packageScope := obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
	switch obj := obj.(type) {
	case *types.Func:
		// Package functions sit in the package scope; methods have no parent
		// scope. Both are declarations another file can name.
		return true
	case *types.TypeName, *types.Const:
		return packageScope
	case *types.Var:
		return obj.IsField() || packageScope
	}
	return false
}

// excludedFromModuleLoad reports whether a repository-relative path lies in a
// directory a whole-module "./..." load does not type-check as the main
// module's own package: vendor and testdata trees, and dot or underscore
// directories.
func excludedFromModuleLoad(relPath string) bool {
	for _, segment := range strings.Split(path.Dir(relPath), "/") {
		if segment == "vendor" || segment == "testdata" {
			return true
		}
		if segment != "." && segment != "" && (strings.HasPrefix(segment, ".") || strings.HasPrefix(segment, "_")) {
			return true
		}
	}
	return false
}
