package resolver

import (
	"context"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// lowerLayerFieldPrefetchCap bounds the distinct Go field names one pass reads
// from the layer below. Past the cap the lookup is unavailable: a Go read that
// would otherwise bind its one visible field stays unresolved instead. The
// store reads names in 5000-name chunks, so this ceiling allows about 27
// chunked seeks while still bounding a pathological pass.
const lowerLayerFieldPrefetchCap = 1 << 17

// lowerLayerFieldState answers the same-directory Go field ambiguity check
// against the layer beneath a sparse layer build.
//
// The pass itself carries only the changed files and the resolution context
// they name, so a same-named field in an unchanged file of the same folder is
// absent there. Counting it here keeps resolveFieldRef from linking to the one
// field the pass happened to read, which a clean index of the same tree leaves
// unresolved.
//
// The layer below is read in one batched, repository-scoped call before
// resolution starts. ready is true only when that call covered every field
// name the pass could ask for; when it did not (cap exceeded, read failed, or
// prefetch never ran), the fallback stays unresolved rather than binding the
// single visible candidate.
//
// excluded holds graph paths the build changed or deleted: the layer below
// still holds their previous rows, but the composed view hides them, so their
// old field rows must not count as candidates.
type lowerLayerFieldState struct {
	repo     string
	lookup   func(context.Context, []string) (map[string][]*graph.Node, error)
	excluded map[string]struct{}

	ready  bool
	byName map[string][]*graph.Node
	capHit bool
}

// SetLowerLayerFieldLookup installs the layer beneath a layer build's field
// fallback candidate lookup. lookup receives the pass's distinct unresolved
// field read/write names and returns the layer-below rows for each, keyed by
// name. Pass nil to remove the lookup (for example after a pass). Setup-only:
// call before resolving, never concurrently with a pass.
func (r *Resolver) SetLowerLayerFieldLookup(
	repo string,
	lookup func(context.Context, []string) (map[string][]*graph.Node, error),
	excluded map[string]struct{},
) {
	if lookup == nil {
		r.lowerLayerFields = nil
		return
	}
	r.lowerLayerFields = &lowerLayerFieldState{repo: repo, lookup: lookup, excluded: excluded}
}

// prefetchLowerLayerFields collects the pass's unresolved field read/write
// names and reads all their layer-below declarations in one batch before
// resolution workers start. Any cap overflow, read failure, or names the batch
// did not cover leave ready false so resolveFieldRef fails closed.
func (r *Resolver) prefetchLowerLayerFields(ctx context.Context) {
	r.prefetchLowerLayerFieldsWithLimit(ctx, lowerLayerFieldPrefetchCap)
}

func (r *Resolver) prefetchLowerLayerFieldsWithLimit(ctx context.Context, limit int) {
	state := r.lowerLayerFields
	if state == nil {
		return
	}
	state.ready = false
	state.byName = nil
	state.capHit = false
	names, ok := collectLowerLayerFieldNames(r.graph, limit)
	if !ok {
		state.capHit = true
		r.logger.Warn("resolver: lower-layer field lookup skipped at name cap; field fallback stays unresolved",
			zap.Int("cap", limit))
		return
	}
	if len(names) == 0 {
		state.ready = true
		state.byName = map[string][]*graph.Node{}
		return
	}
	raw, err := state.lookup(ctx, names)
	if err != nil {
		r.logger.Warn("resolver: lower-layer field lookup failed; field fallback stays unresolved",
			zap.Int("names", len(names)), zap.Error(err))
		return
	}
	byName := make(map[string][]*graph.Node, len(names))
	for _, name := range names {
		byName[name] = filterLowerLayerFieldNodes(raw[name], state.repo, state.excluded)
	}
	state.byName = byName
	state.ready = true
}

// LayerFieldLookupCapHit reports whether the last lower-layer field prefetch
// was skipped because the pass exceeded lowerLayerFieldPrefetchCap. The build
// report records this so a layer built without its single-candidate field
// fallbacks can be told apart from one that consulted the layer below.
func (r *Resolver) LayerFieldLookupCapHit() bool {
	return r.lowerLayerFields != nil && r.lowerLayerFields.capHit
}

// collectLowerLayerFieldNames reads the member names of the pass's unresolved
// Go field reads and writes, skipping edges from files that are not Go. It
// walks the graph's unresolved identity projection where available so it never
// decodes the full pending edge corpus. On cap overflow it returns ok=false and
// the caller leaves the lookup unavailable.
func collectLowerLayerFieldNames(store graph.Store, limit int) ([]string, bool) {
	if store == nil {
		return nil, true
	}
	seen := make(map[string]struct{})
	names := make([]string, 0, 64)
	overCap := false
	add := func(kind graph.EdgeKind, to, filePath string) bool {
		if kind != graph.EdgeReads && kind != graph.EdgeWrites || !strings.HasSuffix(filePath, ".go") {
			return true
		}
		target := graph.UnresolvedName(to)
		if !strings.HasPrefix(target, "*.") {
			return true
		}
		name := strings.TrimPrefix(target, "*.")
		if name == "" {
			return true
		}
		if _, duplicate := seen[name]; duplicate {
			return true
		}
		if len(names) >= limit {
			overCap = true
			return false
		}
		seen[name] = struct{}{}
		names = append(names, name)
		return true
	}
	if scanner, ok := store.(graph.UnresolvedEdgeIdentityBatchScanner); ok {
		scanner.ScanUnresolvedEdgeIdentitiesBatched(
			[]graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites}, 1024,
			func(batch []graph.EdgeIdentity) bool {
				for _, e := range batch {
					if !add(e.Kind, e.To, e.FilePath) {
						return false
					}
				}
				return true
			},
		)
	} else {
		for e := range store.EdgesWithUnresolvedTarget() {
			if e == nil {
				continue
			}
			if !add(e.Kind, e.To, e.FilePath) {
				break
			}
		}
	}
	if overCap {
		return nil, false
	}
	sort.Strings(names)
	return names, true
}

// filterLowerLayerFieldNodes keeps only repository-source Go field rows the
// layer below may count as ambiguity candidates. Light declaration rows do not
// promise a language, so the .go path suffix decides Go; attributed terminals
// and synthetic external buckets are not declarations a clean index could see.
func filterLowerLayerFieldNodes(nodes []*graph.Node, repo string, excluded map[string]struct{}) []*graph.Node {
	var filtered []*graph.Node
	for _, n := range withoutAttributedTerminals(nodes) {
		if n == nil || n.Kind != graph.KindField || !strings.HasSuffix(n.FilePath, ".go") ||
			!graph.IsAuditableRepoSourcePath(n.FilePath) {
			continue
		}
		if repo != "" && n.RepoPrefix != "" && n.RepoPrefix != repo {
			continue
		}
		if _, stale := excluded[n.FilePath]; stale {
			continue
		}
		filtered = append(filtered, n)
	}
	return filtered
}

// lowerLayerGoFields returns the prefetched layer-below Go field nodes named
// name for the caller's repository, excluding paths the build superseded.
// available is false when the batch lookup did not cover this name, so the
// fallback leaves the read unresolved rather than binding its one candidate.
func (r *Resolver) lowerLayerGoFields(repo, name string) ([]*graph.Node, bool) {
	state := r.lowerLayerFields
	if state == nil || !state.ready || repo != state.repo {
		return nil, false
	}
	hits, ok := state.byName[name]
	if !ok {
		return nil, false
	}
	return hits, true
}
