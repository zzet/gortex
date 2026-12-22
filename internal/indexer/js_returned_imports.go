package indexer

import (
	"bytes"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/crashpool"
	"github.com/zzet/gortex/internal/resolver"
)

// jsNewlyImportable lists the names a named import of the module binds to a
// declaration after a reparse and bound to the file before it. Both parses
// carry repository-prefixed IDs.
func jsNewlyImportable(prior, fresh []*graph.Node) (jsFreshImportIndex, []string) {
	after := newJSFreshImportIndex(fresh, nil)
	if after.file == nil || len(prior) == 0 || parseSkipped(fresh) {
		return after, nil
	}
	before := newJSFreshImportIndex(prior, nil)
	if before.file == nil {
		return after, nil
	}
	var names []string
	add := func(name string) {
		id, target := after.importTarget(name)
		if target == nil {
			return
		}
		if was, _ := before.importTarget(name); was != id {
			names = append(names, name)
		}
	}
	for _, n := range fresh {
		if n != nil && n.Kind != graph.KindFile && n.ID == graph.JSExportID(after.file, n.Name) {
			add(n.Name)
		}
	}
	if stringMeta(after.file.Meta, graph.JSExportScopeMeta) != "" {
		for name := range graph.JSBindingPairs(stringMeta(after.file.Meta, graph.JSLocalExportsMeta)) {
			add(name)
		}
	}
	slices.Sort(names)
	return after, slices.Compact(names)
}

// parkReturnedImports parks the named imports and re-exports that fell back to
// a module's file node and can bind to a declaration the module now holds. It
// returns the files to resolve.
//
// The fallback can merge an import into the row of its statement, which names
// no single symbol, so the importers' source says which names they import. Only
// a reparse that makes a name importable reads any, and only an importer that
// mentions such a name is parsed. An importer changed on disk since it was
// indexed is left to its own save.
func (idx *Indexer) parkReturnedImports(graphPath string, prior, fresh []*graph.Node, batch *reparsePendingEnrichmentBatch) []string {
	if !closureJSTSPath(graphPath) {
		return nil
	}
	module, names := jsNewlyImportable(prior, fresh)
	if len(names) == 0 {
		return nil
	}
	rows := make(map[string][]*graph.Edge)
	for _, e := range idx.graph.GetInEdges(module.file.ID) {
		if e != nil && (e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports) && closureJSTSPath(e.FilePath) &&
			(idx.repoPrefix == "" || strings.HasPrefix(e.FilePath, idx.repoPrefix+"/")) {
			rows[e.FilePath] = append(rows[e.FilePath], e)
		}
	}
	var importers []string
	var moves []graph.EdgeReindex
	var added []*graph.Edge
	for _, importer := range slices.Sorted(maps.Keys(rows)) {
		imports := idx.importEdgesNaming(importer, names)
		if len(imports) == 0 {
			continue
		}
		type site struct {
			from string
			kind graph.EdgeKind
			line int
		}
		siteOf := func(e *graph.Edge) site { return site{e.From, e.Kind, e.Line} }
		held := make(map[site]*graph.Edge, len(rows[importer]))
		for _, row := range rows[importer] {
			held[siteOf(row)] = row
		}
		symbolOf := func(e *graph.Edge) (spec, symbol string) {
			spec, _ = strings.CutPrefix(e.To, graph.UnresolvedMarker+"import::")
			return resolver.SplitImportSpecSymbol(spec)
		}
		// The row stays while a statement, or a name the module still
		// lacks, falls back to the file on the same line.
		stays := make(map[site]bool)
		for _, e := range imports {
			if _, symbol := symbolOf(e); symbol == "" {
				stays[siteOf(e)] = true
			} else if _, target := module.importTarget(symbol); target == nil {
				stays[siteOf(e)] = true
			}
		}
		parked := false
		for _, e := range imports {
			row := held[siteOf(e)]
			_, symbol := symbolOf(e)
			if _, returned := slices.BinarySearch(names, symbol); row == nil || !returned {
				continue
			}
			parked = true
			if !stays[siteOf(e)] {
				stays[siteOf(e)] = true
				moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: row.To})
				continue
			}
			added = append(added, e)
		}
		if parked {
			importers = append(importers, importer)
		}
	}
	batch.recordDropped(idx.applyParkingReindexes(moves))
	if len(added) > 0 {
		idx.graph.AddBatch(nil, added)
	}
	return importers
}

// importEdgesNaming parses an indexed importer and returns its import and
// re-export edges, unresolved, or nil when its source mentions none of names
// or is not the one indexed.
func (idx *Indexer) importEdgesNaming(graphPath string, names []string) []*graph.Edge {
	relPath := graphPath
	if idx.repoPrefix != "" {
		relPath = strings.TrimPrefix(graphPath, idx.repoPrefix+"/")
	}
	absPath := filepath.Join(idx.rootPath, filepath.FromSlash(relPath))
	if _, current := idx.statReceiptCandidate(absPath); !current {
		return nil
	}
	src, _, err := idx.readFileWithVersion(absPath)
	if err != nil || !slices.ContainsFunc(names, func(name string) bool { return bytes.Contains(src, []byte(name)) }) {
		return nil
	}
	lang, ok := idx.effectiveLanguage(absPath, src)
	if !ok {
		return nil
	}
	ext, _ := idx.registry.GetByLanguage(lang)
	if ext == nil {
		return nil
	}
	var pool *crashpool.Pool
	var quarantine *crashpool.Quarantine
	if idx.crashIsolationEnabled() {
		pool, quarantine = idx.sharedParsePool()
	}
	// The save this serves holds its own parse admission; waiting here for more
	// could wait on itself. One importer is parsed at a time.
	result, skipped, err := idx.extractFile(pool, quarantine, absPath, relPath, lang, ext, idx.transforms.run(relPath, src))
	if quarantine != nil && quarantine.Len() > 0 {
		_ = quarantine.Save()
	}
	defer result.ReleaseTree()
	if err != nil || skipped || result == nil {
		return nil
	}
	idx.applyRepoPrefix(result.Nodes, result.Edges)
	var imports []*graph.Edge
	for _, e := range result.Edges {
		if (e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports) && strings.HasPrefix(e.To, graph.UnresolvedMarker+"import::") {
			imports = append(imports, e)
		}
	}
	return imports
}
