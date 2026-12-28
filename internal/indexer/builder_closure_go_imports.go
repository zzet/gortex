package indexer

import (
	"context"
	"path"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// Placing a Go import.
//
// importedFiles offers every file of every directory a specifier could mean.
// A Go package is one directory with up to thousands of files, and a directory
// is a candidate as soon as it shares the specifier's last segment, so one
// `import ".../mcp"` in an added file could fill the declared budget alone and
// cut the files the change does bind to.
//
// What the pass can read out of those directories is much less:
//
//   - The import edge itself binds to one file. resolveImport ranks a
//     directory's Go files alike (its rank reads the directory, the language
//     and the package that owns the directory) and takes the first in path
//     order. goImportRepresentatives keeps that file for every directory, so
//     the ranking between directories sees the same field.
//   - A reference made through the import binds by name: a selector, a method,
//     a field, a type. A file that defines none of the importer's names is
//     never a candidate for one. goImportDefiners keeps the files that do.
//   - Two lookups go one step further than the importer's own names: the type
//     a called constructor returns, and the types a type embeds.
//     goImportDefiners follows both inside the same directories.
//
// Only specifiers that Go files alone import are narrowed. Other languages read
// more out of a directory (barrels, wildcard imports, included headers), and
// keep the whole of it.

// goImportRepresentativesPerLanguage is how many files stand for one language
// of a candidate directory. One is what the import binds to. The second keeps
// the resolver's workspace tie-break honest: it applies only when a workspace
// holds exactly one candidate, which must not become true by leaving files out.
const goImportRepresentativesPerLanguage = 2

// goImportsOnly reports whether every importer of a specifier is a Go file.
func goImportsOnly(callers []string) bool {
	for _, caller := range callers {
		if !strings.HasSuffix(caller, ".go") {
			return false
		}
	}
	return len(callers) > 0
}

// goImportRepresentatives is, per directory and language among files, the
// first files in path order that the target still holds.
func (w *closureWalk) goImportRepresentatives(files []string) []string {
	type class struct{ dir, language string }
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	taken := make(map[class]int)
	var out []string
	for _, file := range sorted {
		if rel, owned := builderRelPath(w.req.RepoPrefix, file); owned {
			if _, gone := w.deleted[rel]; gone {
				continue
			}
		}
		key := class{dir: path.Dir(file), language: w.fileLanguage[file]}
		if taken[key] < goImportRepresentativesPerLanguage {
			taken[key]++
			out = append(out, file)
		}
	}
	return out
}

// importDirsMoved reports whether the change adds or deletes a file in a
// directory the specifier could mean. The import may then bind to another
// directory than the layer below recorded.
func (w *closureWalk) importDirsMoved(spec string) bool {
	last := path.Base(spec)
	for _, change := range w.req.Changes {
		if change.Kind == LayerPathModified {
			continue
		}
		dir := path.Dir(builderGraphPath(w.req.RepoPrefix, change.Path))
		if dir == spec || path.Base(dir) == last {
			return true
		}
	}
	return false
}

// placeGoImports places the specifiers that only Go files import. named is
// what the layer below records each changed file importing (baseNamedImports).
// A file that already named a specifier has what it binds through it among its
// base edges, so the files that define its names are offered only where the
// import is new to the file, or the change moves a candidate directory.
func (w *closureWalk) placeGoImports(
	imports []string,
	refs *closureRefs,
	named map[string]map[string]struct{},
	out map[string]struct{},
) {
	if len(imports) == 0 {
		return
	}
	w.buildDirIndexes()
	dirsByCaller := make(map[string]map[string]struct{})
	for _, spec := range imports {
		for _, file := range w.qualNameImportedFiles(spec) {
			out[file] = struct{}{}
		}
		files := w.cascadeImportedFiles(spec, false)
		for _, file := range w.goImportRepresentatives(files) {
			out[file] = struct{}{}
		}
		if len(files) == 0 {
			continue
		}
		moved := w.importDirsMoved(spec)
		for _, caller := range refs.importCallers(spec) {
			if _, known := named[caller][spec]; known && !moved {
				continue
			}
			dirs := dirsByCaller[caller]
			if dirs == nil {
				dirs = make(map[string]struct{})
				dirsByCaller[caller] = dirs
			}
			for _, file := range files {
				dirs[path.Dir(file)] = struct{}{}
			}
		}
	}
	w.goImportDefiners(dirsByCaller, refs.goNames, out)
}

// goImportDefiners offers the files that define a name an importer uses, in
// the directories that importer imports.
func (w *closureWalk) goImportDefiners(
	dirsByCaller map[string]map[string]struct{},
	namesByCaller map[string]map[string]closureNameUse,
	out map[string]struct{},
) {
	type use struct {
		dirs map[string]struct{}
		as   closureNameUse
	}
	usesByName := make(map[string][]use)
	imported := make(map[string]struct{})
	for caller, dirs := range dirsByCaller {
		for name, as := range namesByCaller[caller] {
			usesByName[name] = append(usesByName[name], use{dirs, as})
		}
		for dir := range dirs {
			imported[dir] = struct{}{}
		}
	}
	if len(usesByName) == 0 {
		return
	}
	names := make([]string, 0, len(usesByName))
	for name := range usesByName {
		names = append(names, name)
	}
	sort.Strings(names)
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	found := make(map[string]struct{})
	var frontier []string
	// Declarations only: the names of a few files also name thousands of
	// parameters and locals, and their metadata is most of what a full row costs.
	err := graph.VisitNodeDeclarationsByNamesContext(ctx, lowerLayerReader(w.req.Base), names, func(node *graph.Node) bool {
		if !w.isBaseDefinition(node) {
			return true
		}
		dir := path.Dir(node.FilePath)
		for _, use := range usesByName[node.Name] {
			if _, reached := use.dirs[dir]; !reached || !use.as.admits(node.Kind) {
				continue
			}
			found[node.FilePath] = struct{}{}
			if goTypeStepKind(node.Kind) {
				frontier = append(frontier, node.ID)
			}
			break
		}
		return true
	})
	if err != nil {
		w.err = err
		return
	}
	seen := make(map[string]struct{}, len(frontier))
	for len(frontier) > 0 {
		if err := ctx.Err(); err != nil {
			w.err = err
			return
		}
		steps := make(map[string]struct{})
		for _, edges := range w.req.Base.GetOutEdgesByNodeIDs(frontier) {
			for _, edge := range edges {
				if edge == nil || !goTypeStepEdge(edge.Kind) || graph.IsUnresolvedTarget(edge.To) {
					continue
				}
				if _, done := seen[edge.To]; !done {
					seen[edge.To] = struct{}{}
					steps[edge.To] = struct{}{}
				}
			}
		}
		if len(steps) == 0 {
			break
		}
		ids := make([]string, 0, len(steps))
		for id := range steps {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		frontier = frontier[:0]
		for _, node := range w.req.Base.GetNodesByIDs(ids) {
			if !w.isBaseDefinition(node) {
				continue
			}
			if _, reached := imported[path.Dir(node.FilePath)]; !reached {
				continue
			}
			found[node.FilePath] = struct{}{}
			frontier = append(frontier, node.ID)
		}
	}
	for file := range found {
		out[file] = struct{}{}
	}
}

// placeGoReceivers offers the file that declares the type of a method, when the
// changed file that declares the method is another one of its package. The
// extractor spells that type as one of the method's own file, which is no
// unresolved name, so nothing else in the walk asks for it.
func (w *closureWalk) placeGoReceivers(receivers map[string]map[string]struct{}, out map[string]struct{}) {
	unique := make(map[string]struct{})
	for _, types := range receivers {
		for name := range types {
			unique[name] = struct{}{}
		}
	}
	if w.err != nil || len(unique) == 0 {
		return
	}
	names := make([]string, 0, len(unique))
	for name := range unique {
		names = append(names, name)
	}
	sort.Strings(names)
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := graph.VisitNodeDeclarationsByNamesContext(ctx, lowerLayerReader(w.req.Base), names, func(node *graph.Node) bool {
		if w.isBaseDefinition(node) && (node.Kind == graph.KindType || node.Kind == graph.KindInterface) {
			if _, wanted := receivers[path.Dir(node.FilePath)][node.Name]; wanted {
				out[node.FilePath] = struct{}{}
			}
		}
		return true
	}); err != nil {
		w.err = err
	}
}

// closureNameUse says how a file's references spell a name, which decides the
// definitions they can mean.
type closureNameUse uint8

const (
	// closureNameBare is a Go bare name (`helper`, `path`) or a name passed as a
	// value (`use(path)`). It never means a field: the resolver drops those
	// before it looks (resolver.GoBareNameReference), and binds a passed name
	// to a function or method only (resolver.ResolveFnValueCallbacks).
	closureNameBare closureNameUse = 1 << iota
	// closureNameAny is every other spelling, and every other language.
	closureNameAny
)

func (u closureNameUse) admits(kind graph.NodeKind) bool {
	return u&closureNameAny != 0 || !resolver.GoBareNameIgnores(kind)
}

// goFunctionValue reports whether edge is the candidate that a name passed as a
// value leaves in a Go file.
func goFunctionValue(edge *graph.Edge) bool {
	return graph.IsFnValuePlaceholder(edge.To) && strings.HasSuffix(edge.FilePath, ".go")
}

// goTypeStepKind reports the declarations whose own type edges a lookup reads
// further: what a function returns and what a type embeds.
func goTypeStepKind(kind graph.NodeKind) bool {
	switch kind {
	case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface:
		return true
	}
	return false
}

func goTypeStepEdge(kind graph.EdgeKind) bool {
	switch kind {
	case graph.EdgeReturns, graph.EdgeExtends, graph.EdgeComposes, graph.EdgeImplements:
		return true
	}
	return false
}
