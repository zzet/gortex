package indexer

import (
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// moduleBindings is where the names of a file come from that it does not
// declare: what it imports, and what it exports from elsewhere or under another
// name. Everything is in the spelling of the source, which the store keeps on
// the import and export links, so the two sides of a save can be compared
// although one of them is resolved.
type moduleBindings struct {
	imports map[string]string // name in the file → module and name there
	exports map[string]string // name for importers → the same, or ownBinding and the name in the file
	// unnamed are the imported files of which the store does not say what
	// they are called here, named those of which it does.
	unnamed, named map[string]struct{}
}

const (
	ownBinding = "\x00own:"
	wholeFile  = "*" // of a module: `export * as ns`, `import * as ns`
)

// unlistedExport reports whether an export has no name its importers must
// spell: a wildcard or a default.
func unlistedExport(name string) bool {
	switch name {
	case wholeFile, graph.JSDefaultBinding, graph.JSInteropDefaultBinding, graph.JSInteropMarkerBinding:
		return true
	}
	return false
}

func bindingsOf(language, file string, nodes []*graph.Node, edges []*graph.Edge) moduleBindings {
	out := moduleBindings{
		imports: make(map[string]string), exports: make(map[string]string),
		unnamed: make(map[string]struct{}), named: make(map[string]struct{}),
	}
	from := make(map[string][]string)
	switch language {
	case "go":
		for _, n := range nodes {
			if n.Kind != graph.KindImport {
				continue
			}
			module, alias := stringMeta(n.Meta, "path"), stringMeta(n.Meta, "alias")
			names := []string{alias}
			if alias == "" {
				names = goPackageNames(module)
			}
			for _, name := range names {
				from[name] = append(from[name], module)
			}
		}
	case "js":
		for _, e := range edges {
			source := jsImportSource(e)
			switch e.Kind {
			case graph.EdgeReExports:
				for name, original := range reExportedNames(e) {
					out.exports[name] += source + "#" + original + "\n"
				}
			case graph.EdgeImports:
				for name, original := range graph.JSBindingPairs(stringMeta(e.Meta, graph.ImportBindingsMeta)) {
					from[name] = append(from[name], source+"#"+original)
				}
			}
			out.addTarget(e, source != "")
		}
	case "python":
		for _, e := range edges {
			module := stringMeta(e.Meta, "py_import_path")
			if module != "" && e.Kind == graph.EdgeImports {
				name := stringMeta(e.Meta, "import_alias")
				if name == "" {
					name = module[strings.LastIndexByte(module, '.')+1:]
				}
				from[name] = append(from[name], module)
			}
			// A package records all its names, see graph.PyReexportsMeta.
			out.addTarget(e, module != "" || path.Base(file) == "__init__.py")
		}
	}
	for name, modules := range from {
		slices.Sort(modules) // the store keeps no order
		out.imports[name] = strings.Join(modules, "\n")
	}
	for name, lines := range out.exports {
		if parts := strings.Split(lines, "\n"); len(parts) > 2 {
			slices.Sort(parts)
			out.exports[name] = strings.Join(parts, "\n")
		}
	}
	for _, n := range nodes {
		if n.Kind == graph.KindFile {
			maps.Copy(out.exports, exportsOfFileNode(n))
		}
	}
	return out
}

func (m moduleBindings) addTarget(e *graph.Edge, named bool) {
	if e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports {
		return
	}
	target, _, _ := strings.Cut(e.To, "::")
	if graph.IsUnresolvedTarget(e.To) {
		target = e.To
	}
	if named {
		m.named[target] = struct{}{}
	} else {
		m.unnamed[target] = struct{}{}
	}
}

// movedTo compares the bindings of a file before and after a save: the names it
// imports from elsewhere now, the exports that are new, gone or from elsewhere,
// and whether something moved that has no name to list. An import that is only
// added moves nothing: what mentions it is itself new or changed.
func (m moduleBindings) movedTo(now moduleBindings) (imports, exports map[string]struct{}, unlisted bool) {
	imports, exports = make(map[string]struct{}), make(map[string]struct{})
	for name, from := range m.imports {
		if now.imports[name] != from {
			imports[name] = struct{}{}
			unlisted = unlisted || name == "." // a Go dot import
		}
	}
	for name, from := range m.exports {
		if now.exports[name] != from {
			exports[name] = struct{}{}
		}
	}
	for name := range now.exports {
		if _, had := m.exports[name]; !had {
			exports[name] = struct{}{}
		}
	}
	for name := range exports {
		unlisted = unlisted || unlistedExport(name)
	}
	for file := range m.unnamed {
		_, named := m.named[file]
		_, stillNamed := now.named[file]
		_, still := now.unnamed[file]
		unlisted = unlisted || !named && !still && !stillNamed
	}
	return imports, exports, unlisted
}

// exportsOfFileNode returns the exports recorded on a file node.
func exportsOfFileNode(n *graph.Node) map[string]string {
	out := make(map[string]string)
	for name, local := range graph.JSBindingPairs(stringMeta(n.Meta, graph.JSLocalExportsMeta)) {
		out[name] = ownBinding + local
	}
	if local := stringMeta(n.Meta, graph.DefaultExportMeta); local != "" {
		out[graph.JSDefaultBinding] = ownBinding + local
	}
	passed, _ := n.Meta[graph.PyReexportsMeta].(map[string]any)
	for name, from := range passed {
		if source, ok := from.(string); ok {
			out[name] = source
		}
	}
	return out
}

func jsImportSource(e *graph.Edge) string {
	source, _, _ := strings.Cut(stringMeta(e.Meta, graph.JSImportSourceMeta), "::")
	return source
}

// reExportedNames returns the names a re-export gives its importers, each with
// the name in the other module. wholeFile stands for all of them.
func reExportedNames(e *graph.Edge) map[string]string {
	if e.Meta["type_only"] == true {
		value := *e
		value.Meta = maps.Clone(e.Meta)
		delete(value.Meta, "type_only")
		e = &value
	}
	bindings, wildcard, namespace := carriedReExportParts(e)
	out := make(map[string]string, len(bindings)+1)
	maps.Copy(out, bindings)
	if wildcard {
		out[wholeFile] = wholeFile
	}
	if namespace {
		name := e.Alias
		if name == "" {
			name = stringMeta(e.Meta, "import_alias")
		}
		out[name] = wholeFile
	}
	return out
}

var goModuleVersion = regexp.MustCompile(`^v[0-9]+$`)

// goPackageNames returns the names an import without an alias may have in the
// file. The package clause decides, and it can differ from the path:
// `gopkg.in/yaml.v3` is yaml, `.../go-redis/v9` is redis.
func goPackageNames(module string) []string {
	last := path.Base(module)
	if goModuleVersion.MatchString(last) {
		last = path.Base(path.Dir(module))
	}
	return append(strings.FieldsFunc(last, func(r rune) bool { return r == '.' || r == '-' }), last)
}

// withReExportersOf adds to importers the files that re-export a name of file
// that reach has. Such a link leads to the name and not to the file.
func (c *editDeltaImporters) withReExportersOf(file string, importers []string, reach importReach) []string {
	var ids []string
	if reach.every {
		for _, n := range c.req.Base.GetFileNodes(file) {
			if n.Kind != graph.KindFile && graph.IsReferenceableSymbol(n.Kind) {
				ids = append(ids, n.ID)
			}
		}
	}
	for name := range reach.names {
		ids = append(ids, file+"::"+name)
	}
	found := make(map[string]struct{})
	for _, edges := range c.req.Base.GetInEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e.Kind == graph.EdgeReExports && e.FilePath != "" && e.FilePath != file {
				found[e.FilePath] = struct{}{}
			}
		}
	}
	for _, importer := range importers {
		found[importer] = struct{}{}
	}
	return slices.Sorted(maps.Keys(found))
}

// passedOn returns what each of files, which import from, hands on of reach to
// its own importers. A Go import does not reach through another package.
func (c *editDeltaImporters) passedOn(language, from string, files []string, reach importReach) map[string]importReach {
	if language == "go" || len(files) == 0 {
		return nil
	}
	nodes := c.req.Base.GetNodesByIDs(files)
	var edges map[string][]*graph.Edge
	if language == "js" {
		edges = c.req.Base.GetOutEdgesByNodeIDs(files)
	}
	out := make(map[string]importReach)
	for _, file := range files {
		passed := importReach{names: make(map[string]struct{})}
		// hand notes that the file exports original of from as name.
		hand := func(name, original string) {
			_, moved := reach.names[original]
			switch {
			case original == wholeFile: // reached behind the name, or as itself
				passed = passed.with(reach)
			case !reach.every && !moved:
			case unlistedExport(name):
				passed.every = true
			default:
				passed.names[name] = struct{}{}
			}
		}
		exports := map[string]string{}
		if n := nodes[file]; n != nil {
			exports = exportsOfFileNode(n)
		}
		if language == "python" {
			for name, source := range exports {
				module, original, _ := strings.Cut(source, "#")
				if whole, found := pythonModuleOf(from, module, original); found {
					if whole {
						original = wholeFile
					}
					hand(name, original)
				}
			}
		}
		for _, e := range edges[file] {
			if e.Kind != graph.EdgeReExports && e.Kind != graph.EdgeImports || !jsImportsFrom(e, from) {
				continue
			}
			if e.Kind == graph.EdgeReExports {
				for name, original := range reExportedNames(e) {
					hand(name, original)
				}
				continue
			}
			for local, original := range graph.JSBindingPairs(stringMeta(e.Meta, graph.ImportBindingsMeta)) {
				for name, own := range exports {
					if own == ownBinding+local {
						hand(name, original)
					}
				}
			}
		}
		if !passed.empty() {
			out[file] = passed
		}
	}
	return out
}

// jsImportsFrom reports whether an import or re-export may be one of file.
func jsImportsFrom(e *graph.Edge, file string) bool {
	module := stringMeta(e.Meta, graph.JSBindingModuleMeta)
	if module == "" {
		return true
	}
	return strings.TrimSuffix(module, "/index") == strings.TrimSuffix(graph.JSModuleStem(file), "/index")
}

// pythonModuleOf reports whether `from module import name`, as
// graph.PyReexportsMeta spells the module, takes a name of file, or the file
// itself as a whole.
func pythonModuleOf(file, module, name string) (whole, found bool) {
	stem := "/" + strings.TrimSuffix(strings.TrimSuffix(file, path.Ext(file)), "/__init__")
	if relative, ok := strings.CutPrefix(module, graph.PyRelativeReexportSource); ok {
		module = relative
	} else {
		module = strings.ReplaceAll(module, ".", "/")
	}
	switch {
	case strings.HasSuffix(stem, "/"+module):
		return false, true
	case strings.HasSuffix(stem, "/"+module+"/"+name):
		return true, true
	}
	return false, false
}
