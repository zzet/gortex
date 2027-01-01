package indexer

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

const (
	refFactFileBatch = 32
	refFactNodeBatch = 256
	refFactEdgeBatch = 512
)

// Reference-facts sidecar persistence. After resolution settles, each resolved
// reference edge becomes a durable, auditable fact (from → to + provenance
// tier) persisted per source file in the backend's ref_facts table. Only the
// on-disk store implements graph.RefFactsWriter; the in-memory backend has no
// durable layer to seed, so persistence is a no-op there (the live edges ARE
// the facts).

// refFactsWriter returns the backend's reference-facts persistence capability
// if it implements one.
func (idx *Indexer) refFactsWriter() (graph.RefFactsWriter, bool) {
	w, ok := idx.graph.(graph.RefFactsWriter)
	return w, ok
}

// walkRefFacts derives resolved-reference facts from bounded node/edge/target
// batches and yields at most refFactEdgeBatch rows at a time. It never issues
// per-node adjacency or per-edge target lookups.
func walkRefFacts(g graph.Store, nodes []*graph.Node, legs *refFactLegs, yield func([]graph.RefFact) error) error {
	facts := make([]graph.RefFact, 0, refFactEdgeBatch)
	emit := func(fact graph.RefFact) error {
		facts = append(facts, fact)
		if len(facts) < refFactEdgeBatch {
			return nil
		}
		if err := yield(facts); err != nil {
			return err
		}
		facts = facts[:0]
		return nil
	}
	for nodeStart := 0; nodeStart < len(nodes); nodeStart += refFactNodeBatch {
		nodeEnd := min(nodeStart+refFactNodeBatch, len(nodes))
		nodeByID := make(map[string]*graph.Node, nodeEnd-nodeStart)
		ids := make([]string, 0, nodeEnd-nodeStart)
		for _, node := range nodes[nodeStart:nodeEnd] {
			if node == nil || node.ID == "" {
				continue
			}
			if _, exists := nodeByID[node.ID]; exists {
				continue
			}
			nodeByID[node.ID] = node
			ids = append(ids, node.ID)
		}
		if len(ids) == 0 {
			continue
		}
		legs.lap("walk")
		out := g.GetOutEdgesByNodeIDs(ids)
		legs.lap("out_edges")
		selected := make([]*graph.Edge, 0, refFactEdgeBatch)
		flush := func() error {
			if len(selected) == 0 {
				return nil
			}
			targetIDs := make([]string, 0, len(selected))
			for _, edge := range selected {
				targetIDs = append(targetIDs, edge.To)
			}
			legs.lap("walk")
			targets := refFactTargetNames(g, targetIDs)
			legs.lap("targets")
			for _, edge := range selected {
				source := nodeByID[edge.From]
				if source == nil {
					continue
				}
				refName := targets[edge.To]
				origin := edge.Origin
				if origin == "" {
					semanticSource, _ := edge.Meta["semantic_source"].(string)
					origin = graph.DefaultOriginFor(edge.Kind, edge.Confidence, semanticSource)
				}
				if err := emit(graph.RefFact{
					RepoPrefix: source.RepoPrefix,
					FromID:     edge.From, ToID: edge.To, Kind: string(edge.Kind),
					RefName: refName, Line: edge.Line, Origin: origin,
					Tier: graph.ResolvedBy(origin), FilePath: source.FilePath,
					Lang: source.Language,
				}); err != nil {
					return err
				}
			}
			selected = selected[:0]
			return nil
		}
		for _, id := range ids {
			for _, edge := range out[id] {
				if edge == nil || !graph.IsResolvableRefEdge(edge.Kind) || edge.To == "" ||
					graph.IsUnresolvedTarget(edge.To) || graph.IsStub(edge.To) {
					continue
				}
				selected = append(selected, edge)
				if len(selected) == refFactEdgeBatch {
					if err := flush(); err != nil {
						return err
					}
				}
			}
		}
		if err := flush(); err != nil {
			return err
		}
	}
	if len(facts) > 0 {
		return yield(facts)
	}
	return nil
}

// reboundFactFiles is this repository's files whose waiting references a pass
// bound. Each holds a fact the edit's own files do not cover.
func (idx *Indexer) reboundFactFiles(stats *resolver.ResolveStats) []string {
	if stats == nil || len(stats.ReboundFiles) == 0 {
		return nil
	}
	return filterSameRepoPaths(idx.repoPrefix, slices.Collect(maps.Keys(stats.ReboundFiles)))
}

// restoredFactFiles is this repository's files whose waiting references a pass
// bound back to the declaration they previously held (a restub round trip).
// ReboundFiles omits them by contract, but semantic Go Use refresh still needs
// them after a target file is deleted and restored.
func (idx *Indexer) restoredFactFiles(stats *resolver.ResolveStats) []string {
	if stats == nil || len(stats.RestoredFiles) == 0 {
		return nil
	}
	return filterSameRepoPaths(idx.repoPrefix, slices.Collect(maps.Keys(stats.RestoredFiles)))
}

func (idx *Indexer) semanticReboundGoFiles(stats *resolver.ResolveStats) []string {
	if stats == nil || (len(stats.ReboundFiles) == 0 && len(stats.RestoredFiles) == 0) {
		return nil
	}
	return reboundGoFiles(appendUniqueSorted(idx.reboundFactFiles(stats), idx.restoredFactFiles(stats)...))
}

// reboundGoFiles returns the Go files among files whose waiting references
// just rebound to a restored or newly declared target. Those files were not
// modified themselves, so semantic enrichment would otherwise skip them and
// leave semantic calls/reads downgraded to AST-resolved edges.
func reboundGoFiles(files []string) []string {
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, ".go") {
			out = append(out, f)
		}
	}
	return out
}

// catchUpReboundFiles finishes the references a pass over names bound in files
// no other step of the save reads: their arguments and results move to the
// callee's parameters, and their facts are written.
func (idx *Indexer) catchUpReboundFiles(stats *resolver.ResolveStats) {
	files := idx.reboundFactFiles(stats)
	idx.materializeDataflowParamsForFiles(files)
	idx.persistRefFactsForFiles(files)
}

// persistRefFactsForFiles re-derives and persists the resolved-reference facts
// for the given graph file paths (delete-then-set per file so stale facts from
// removed references don't linger). Every requested file is deleted even when
// it yields no fresh facts — a file whose last resolvable reference just
// degraded to an unresolved stub must drop its stale rows, not keep them
// because there is nothing new to write. No-op when the backend has no
// durable layer or the file list is empty.
func (idx *Indexer) persistRefFactsForFiles(graphPaths []string) {
	graphPaths = uniqueSortedRefFactPaths(graphPaths)
	if len(graphPaths) == 0 {
		return
	}
	if rebuilder, ok := idx.graph.(graph.RefFactsRebuilder); ok {
		if err := rebuilder.ReplaceRefFactsForFiles(idx.repoPrefix, graphPaths); err != nil {
			idx.logger.Debug("ref-facts: set-oriented replace failed", zap.Error(err))
		}
		return
	}
	w, ok := idx.refFactsWriter()
	if !ok {
		return
	}
	legs := newRefFactLegs(idx.writeCounterMark)
	defer func() { idx.logger.Info("ref-facts: persisted", legs.fields(len(graphPaths))...) }()
	for start := 0; start < len(graphPaths); start += refFactFileBatch {
		end := min(start+refFactFileBatch, len(graphPaths))
		paths := graphPaths[start:end]
		byPath := idx.graph.GetFileNodesByPaths(paths)
		legs.lap("file_nodes")
		nodesByRepo := make(map[string][]*graph.Node)
		filesByRepo := make(map[string]map[string]struct{})
		for _, path := range paths {
			nodes := byPath[path]
			seenRepos := make(map[string]struct{})
			for _, node := range nodes {
				if node == nil {
					continue
				}
				repo := node.RepoPrefix
				nodesByRepo[repo] = append(nodesByRepo[repo], node)
				seenRepos[repo] = struct{}{}
			}
			if len(seenRepos) == 0 {
				seenRepos[idx.repoPrefix] = struct{}{}
			}
			for repo := range seenRepos {
				if filesByRepo[repo] == nil {
					filesByRepo[repo] = make(map[string]struct{})
				}
				filesByRepo[repo][path] = struct{}{}
			}
		}
		for repo, fileSet := range filesByRepo {
			files := make([]string, 0, len(fileSet))
			for file := range fileSet {
				files = append(files, file)
			}
			sort.Strings(files)
			if err := w.DeleteRefFactsByFiles(repo, files); err != nil {
				idx.logger.Debug("ref-facts: delete failed", zap.Error(err))
				continue
			}
			legs.lap("delete")
			if err := walkRefFacts(idx.graph, nodesByRepo[repo], legs, func(facts []graph.RefFact) error {
				legs.lap("walk")
				defer legs.lap("write")
				return w.BulkSetRefFacts(repo, facts)
			}); err != nil {
				idx.logger.Debug("ref-facts: persist failed", zap.Error(err))
			}
		}
	}
}

// persistRefFactsForFilesInGraph re-derives and persists resolved-reference
// facts for graphPaths under repoPrefix without requiring a repository Indexer.
// Uses the atomic RefFactsRebuilder path when implemented and falls back to
// delete-then-set via RefFactsWriter otherwise. Nil logger is safe.
func persistRefFactsForFilesInGraph(g graph.Store, repoPrefix string, graphPaths []string, logger *zap.Logger) {
	if g == nil {
		return
	}
	graphPaths = uniqueSortedRefFactPaths(graphPaths)
	if len(graphPaths) == 0 {
		return
	}
	if rebuilder, ok := g.(graph.RefFactsRebuilder); ok {
		if err := rebuilder.ReplaceRefFactsForFiles(repoPrefix, graphPaths); err != nil {
			if logger != nil {
				logger.Debug("ref-facts: set-oriented replace failed", zap.Error(err))
			}
		}
		return
	}
	w, ok := g.(graph.RefFactsWriter)
	if !ok {
		return
	}
	for start := 0; start < len(graphPaths); start += refFactFileBatch {
		end := min(start+refFactFileBatch, len(graphPaths))
		paths := graphPaths[start:end]
		byPath := g.GetFileNodesByPaths(paths)
		nodesByRepo := make(map[string][]*graph.Node)
		filesByRepo := make(map[string]map[string]struct{})
		for _, path := range paths {
			nodes := byPath[path]
			seenRepos := make(map[string]struct{})
			for _, node := range nodes {
				if node == nil {
					continue
				}
				repo := node.RepoPrefix
				nodesByRepo[repo] = append(nodesByRepo[repo], node)
				seenRepos[repo] = struct{}{}
			}
			if len(seenRepos) == 0 {
				seenRepos[repoPrefix] = struct{}{}
			}
			for repo := range seenRepos {
				if filesByRepo[repo] == nil {
					filesByRepo[repo] = make(map[string]struct{})
				}
				filesByRepo[repo][path] = struct{}{}
			}
		}
		for repo, fileSet := range filesByRepo {
			files := make([]string, 0, len(fileSet))
			for file := range fileSet {
				files = append(files, file)
			}
			sort.Strings(files)
			if err := w.DeleteRefFactsByFiles(repo, files); err != nil {
				if logger != nil {
					logger.Debug("ref-facts: delete failed", zap.Error(err))
				}
				continue
			}
			if err := walkRefFacts(g, nodesByRepo[repo], nil, func(facts []graph.RefFact) error {
				return w.BulkSetRefFacts(repo, facts)
			}); err != nil {
				if logger != nil {
					logger.Debug("ref-facts: persist failed", zap.Error(err))
				}
			}
		}
	}
}

// persistAllRefFacts persists reference facts for every indexed file. Called
// once after a full resolve so a cold index seeds the durable sidecar.
func (idx *Indexer) persistAllRefFacts() {
	if rebuilder, ok := idx.graph.(graph.RefFactsRebuilder); ok {
		var repos []string
		if idx.repoPrefix != "" {
			repos = []string{idx.repoPrefix}
		}
		if err := rebuilder.RebuildRefFactsForRepos(repos); err != nil {
			idx.logger.Debug("ref-facts: set-oriented rebuild failed", zap.Error(err))
		}
		return
	}
	if _, ok := idx.refFactsWriter(); !ok {
		return
	}
	files := make([]string, 0, refFactFileBatch)
	for n := range idx.graph.NodesByKind(graph.KindFile) {
		if n != nil {
			files = append(files, n.ID)
			if len(files) == refFactFileBatch {
				idx.persistRefFactsForFiles(files)
				files = files[:0]
			}
		}
	}
	if len(files) > 0 {
		idx.persistRefFactsForFiles(files)
	}
}

func uniqueSortedRefFactPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// deleteRefFactsForFiles drops persisted facts sourced in the given graph file
// paths (used when a file is evicted/deleted). No-op without a durable backend.
func (idx *Indexer) deleteRefFactsForFiles(repoPrefix string, graphPaths []string) {
	w, ok := idx.refFactsWriter()
	if !ok || len(graphPaths) == 0 {
		return
	}
	if err := w.DeleteRefFactsByFiles(repoPrefix, graphPaths); err != nil {
		idx.logger.Debug("ref-facts: delete-on-evict failed", zap.Error(err))
	}
}

// refFactLegs times the legs of one ref-facts persistence (the files' nodes,
// their out-edges, the targets' names, the delete and the write), each with
// the major page faults it took. A nil *refFactLegs records nothing.
type refFactLegs struct {
	sampleWrites func() store_sqlite.VFSIOMark
	writes       store_sqlite.VFSIOMark
	writeCounts  map[string]store_sqlite.VFSIOSplit
	last         time.Time
	io           editDeltaIO
	took         map[string]time.Duration
	faults       map[string]int64
	order        []string
}

func newRefFactLegs(sample func() store_sqlite.VFSIOMark) *refFactLegs {
	return &refFactLegs{sampleWrites: sample, writes: sample(), writeCounts: make(map[string]store_sqlite.VFSIOSplit), last: time.Now(), io: editDeltaProcessIO(),
		took: make(map[string]time.Duration), faults: make(map[string]int64)}
}

func (l *refFactLegs) lap(name string) {
	if l == nil {
		return
	}
	now, io := time.Now(), editDeltaProcessIO()
	if _, seen := l.took[name]; !seen {
		l.order = append(l.order, name)
	}
	l.took[name] += now.Sub(l.last)
	l.faults[name] += io.since(l.io).majorFaults
	writes := l.sampleWrites()
	l.writeCounts[name] = addVFSIOSplit(l.writeCounts[name], writes.Since(l.writes))
	l.writes = writes
	l.last, l.io = now, io
}

func (l *refFactLegs) fields(files int) []zap.Field {
	fields := []zap.Field{zap.Int("files", files)}
	for _, name := range l.order {
		fields = append(fields, zap.Duration(name, l.took[name]), zap.Int64(name+"_faults", l.faults[name]))
		fields = append(fields, writeCounterFields(name+"_", l.writeCounts[name])...)
	}
	return fields
}

// refFactNameReader is the name-only node read a store may offer: a fact
// needs only its target's name, not the target's row.
type refFactNameReader interface {
	NodeNamesByIDs(ids []string) map[string]string
}

// refFactTargetNames returns id -> name for the targets g holds, through the
// name-only read when g has one and from full rows otherwise.
func refFactTargetNames(g graph.Store, ids []string) map[string]string {
	if names, ok := g.(refFactNameReader); ok {
		return names.NodeNamesByIDs(ids)
	}
	out := make(map[string]string, len(ids))
	for id, n := range g.GetNodesByIDs(ids) {
		if n != nil {
			out[id] = n.Name
		}
	}
	return out
}
