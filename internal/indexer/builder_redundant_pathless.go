package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Pathless identities the layer below already serves.
//
// A pass re-derives the edited file's references to external symbols, and the
// resolver mints (or re-mints) the pathless identities they point at: a
// `stdlib::…` or `dep::…` stub, its module, their membership edge. The layer
// below holds each of them already, byte for byte. Carrying such a copy in the
// generation is not harmless: a generation that carries a node at no path
// tombstones it, and a tombstone owns the node's whole outgoing adjacency, so
// every base edge out of the stub recorded in a file the generation never
// touched — every other file's value flowing out of fmt.Errorf, say — is
// hidden by a body edit that merely calls fmt.Errorf. On this repository a
// one-line edit in internal/config/config.go hid 3,332 such rows.
//
// pruneRedundantPathless drops those copies: a pathless node whose layer-below
// copy is identical, together with its out-edges recorded at no file when the
// layer below holds each of them identically. Its other edges stay — they are
// recorded at paths the generation claims and belong to the edited file — and
// the composition settles them edge by edge (withoutSettledContextSources then
// drops the node's edge-source marker, since the generation no longer carries
// the node). A pathless node that is new, or differs from its layer-below
// copy, or has an out-edge at no file the layer below lacks, stays as before.
//
// An external symbol of the type checker (`ext::go:strings::ToUpper`) is the
// same class of identity: its path, `external::go:strings`, names no file, and
// its module edge is recorded there. "Pathless" and "at no file" cover it.
type redundantPathlessPlan struct {
	pruned      []string
	redundant   map[string]struct{}
	unpathedOut map[string][]*graph.Edge
	corpusEdges []*graph.Edge
}

func (p redundantPathlessPlan) withdrawal() *store_sqlite.PayloadWithdrawal {
	if len(p.pruned) == 0 {
		return nil
	}
	var remove []*graph.Edge
	for _, id := range p.pruned {
		remove = append(remove, p.unpathedOut[id]...)
	}
	return &store_sqlite.PayloadWithdrawal{NodeIDs: p.pruned, Edges: remove}
}

func planRedundantPathless(corpus contextCorpus, base LayerBase) (redundantPathlessPlan, error) {
	if base == nil {
		return redundantPathlessPlan{}, fmt.Errorf("indexer: pruning redundant pathless identities needs the layer below")
	}
	pathless := make(map[string]*graph.Node)
	for _, node := range corpus.AllNodes() {
		// Builtin stubs stay. The store writes a missing one back, without its
		// workspace and project, with the first edge into it, so pruning the
		// stamped row would publish an unstamped one. writeMasks claims a
		// builtin by identity only, which leaves its edges below visible.
		if node != nil && node.ID != "" && !graph.IsAuditableRepoSourcePath(node.FilePath) && node.Kind != graph.KindBuiltin {
			pathless[node.ID] = node
		}
	}
	if len(pathless) == 0 {
		return redundantPathlessPlan{}, nil
	}
	ids := make([]string, 0, len(pathless))
	for id := range pathless {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	below := base.GetNodesByIDs(ids)
	if len(below) == 0 {
		// Nothing below carries any of them (a dedicated base builds over an
		// empty layer): no copy can be redundant, and there is no adjacency
		// below to compare against.
		return redundantPathlessPlan{}, nil
	}

	corpusEdges := corpus.AllEdges()
	unpathedOut := make(map[string][]*graph.Edge)
	for _, edge := range corpusEdges {
		if edge == nil {
			continue
		}
		if _, isPathless := pathless[edge.From]; isPathless && !graph.IsAuditableRepoSourcePath(edge.FilePath) {
			unpathedOut[edge.From] = append(unpathedOut[edge.From], edge)
		}
	}
	var belowUnpathed map[string][]*graph.Edge
	if len(unpathedOut) > 0 {
		reader, ok := graph.RecordedEdgesOf(base)
		if !ok {
			// Without it no stub copy can be proven redundant and every one
			// stays carried, hiding the layer below's adjacency of the stub
			// in files the generation never touched. Refuse rather than
			// bring that back silently.
			return redundantPathlessPlan{}, fmt.Errorf("indexer: the layer below (%T) serves no edges by recording file; redundant pathless identities cannot be pruned", base)
		}
		pathSet := map[string]struct{}{}
		for _, edges := range unpathedOut {
			for _, edge := range edges {
				pathSet[edge.FilePath] = struct{}{}
			}
		}
		belowUnpathed = make(map[string][]*graph.Edge)
		for _, edge := range reader.RecordedEdgesAt(slices.Sorted(maps.Keys(pathSet))) {
			if edge == nil {
				continue
			}
			if _, isPathless := pathless[edge.From]; isPathless {
				belowUnpathed[edge.From] = append(belowUnpathed[edge.From], edge)
			}
		}
	}
	redundant := make(map[string]struct{})
	var pruned []string
	for _, id := range ids {
		if !pathlessNodeEquivalent(pathless[id], below[id]) {
			continue
		}
		if !edgesCoveredBy(unpathedOut[id], belowUnpathed[id]) {
			continue
		}
		redundant[id] = struct{}{}
		pruned = append(pruned, id)
	}
	return redundantPathlessPlan{
		pruned:      pruned,
		redundant:   redundant,
		unpathedOut: unpathedOut,
		corpusEdges: corpusEdges,
	}, nil
}

func pruneRedundantPathless(ctx context.Context, corpus contextCorpus, base LayerBase) (nodesRemoved, edgesRemoved int, pruned []string, err error) {
	plan, err := planRedundantPathless(corpus, base)
	if err != nil || len(plan.pruned) == 0 {
		return 0, 0, nil, err
	}
	pruned = plan.pruned
	if handle, ok := corpus.(*store_sqlite.WithdrawalSession); ok {
		// A recorded edge would be restored; leave it in place. Only the
		// unpathed outgoing rows proven identical below are redundant.
		w := plan.withdrawal()
		removeCount := len(w.Edges)
		err := handle.WithdrawPayload(ctx, w)
		return len(pruned), removeCount, pruned, err
	}
	// Every edge touching a pruned node leaves with it; the ones recorded at
	// a path (the edited file's own) are put back.
	var restore []*graph.Edge
	for _, edge := range plan.corpusEdges {
		if edge == nil {
			continue
		}
		_, fromPruned := plan.redundant[edge.From]
		_, toPruned := plan.redundant[edge.To]
		if !fromPruned && !toPruned {
			continue
		}
		if fromPruned && !graph.IsAuditableRepoSourcePath(edge.FilePath) {
			continue // served identically by the layer below
		}
		restore = append(restore, edge)
	}
	evicter, ok := corpus.(graph.PathlessNodeBatchEvicter)
	if !ok {
		return 0, 0, nil, fmt.Errorf("indexer: the corpus cannot evict %d redundant pathless identities", len(pruned))
	}
	nodesRemoved, edgesRemoved = evicter.EvictPathlessNodesByIDs(pruned)
	if len(restore) > 0 {
		corpus.AddBatch(nil, restore)
		edgesRemoved -= len(restore)
	}
	return nodesRemoved, edgesRemoved, pruned, nil
}

// pathlessNodeEquivalent compares the fields a node row carries, Meta through a
// JSON round trip so a value decoded from the store (float64, []any) compares
// equal to the in-memory original (int, []string).
func pathlessNodeEquivalent(a, b *graph.Node) bool {
	if a == nil || b == nil {
		return false
	}
	if a.ID != b.ID || a.Kind != b.Kind || a.Name != b.Name || a.QualName != b.QualName ||
		a.FilePath != b.FilePath || a.StartLine != b.StartLine || a.EndLine != b.EndLine ||
		a.StartColumn != b.StartColumn || a.EndColumn != b.EndColumn || a.Language != b.Language ||
		a.RepoPrefix != b.RepoPrefix || a.WorkspaceID != b.WorkspaceID || a.ProjectID != b.ProjectID ||
		a.Origin != b.Origin || a.Stub != b.Stub {
		return false
	}
	return metaEquivalent(a.Meta, b.Meta)
}

// edgesCoveredBy reports whether every edge of want has an identical row in
// have.
func edgesCoveredBy(want, have []*graph.Edge) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			if edgeRowEquivalent(w, h) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func edgeRowEquivalent(a, b *graph.Edge) bool {
	if a == nil || b == nil {
		return false
	}
	return a.From == b.From && a.To == b.To && a.Kind == b.Kind && a.FilePath == b.FilePath &&
		a.Line == b.Line && a.Confidence == b.Confidence && a.ConfidenceLabel == b.ConfidenceLabel &&
		a.Origin == b.Origin && a.Tier == b.Tier && a.CrossRepo == b.CrossRepo &&
		metaEquivalent(a.Meta, b.Meta)
}

func metaEquivalent(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	na, errA := normalizedMeta(a)
	nb, errB := normalizedMeta(b)
	if errA != nil || errB != nil {
		return false
	}
	return reflect.DeepEqual(na, nb)
}

func normalizedMeta(m map[string]any) (map[string]any, error) {
	if len(m) == 0 {
		return map[string]any{}, nil
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out, nil
}
