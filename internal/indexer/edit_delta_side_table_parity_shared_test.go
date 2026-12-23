package indexer

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// sideSource is one corpus of a composed view's stack, bottom first: the
// indexed corpus (no layer) and one generation per entry above it.
type sideSource struct {
	handle *store_sqlite.Store
	layer  graph.OverlayLayerReader
}

func sideSourcesOfChain(t *testing.T, store *store_sqlite.Store, chain []int64) []sideSource {
	t.Helper()
	out := []sideSource{{handle: store.AtGeneration(0)}}
	for _, id := range chain {
		handle := store.AtGeneration(id)
		layer, err := graphview.NewGenerationLayer(handle)
		if err != nil {
			t.Fatalf("NewGenerationLayer(%d): %v", id, err)
		}
		out = append(out, sideSource{handle: handle, layer: layer})
	}
	return out
}

func sideSourcesOfView(store *store_sqlite.Store, view *graphview.RepoView) []sideSource {
	out := []sideSource{{handle: store.AtGeneration(0)}}
	for _, source := range view.GenerationSources() {
		if source.Handle != nil {
			out = append(out, sideSource{handle: source.Handle, layer: source.Layer})
		}
	}
	return out
}

// sideOwner is the topmost source that speaks for n: by its identity alone
// (the symbol lanes' rule, query.hiddenAboveSource) or also by its file.
func sideOwner(sources []sideSource, n *graph.Node, byFile bool) int {
	for i := len(sources) - 1; i > 0; i-- {
		l := sources[i].layer
		if l == nil {
			continue
		}
		if (byFile && n.FilePath != "" && l.HasFile(n.FilePath)) || l.CoversNodeID(n.ID) || l.OwnsNodeIdentity(n.ID) {
			return i
		}
	}
	return 0
}

// sideTableRows renders, per table, what a reader of the stack is served.
type sideTableRows map[string][]string

func collectSideTables(nodes []*graph.Node, sources []sideSource) sideTableRows {
	out := sideTableRows{}
	shingles := map[int]map[string][]uint64{}
	for _, n := range nodes {
		if n == nil || n.Name == "" {
			continue
		}
		// The trailing space makes the query non-identifier-shaped, so the
		// search reads the full-text documents rather than the exact-name
		// tier over the nodes table (which node parity already covers).
		hits, _ := sources[sideOwner(sources, n, false)].handle.SearchSymbols(n.Name+" ", 500)
		src := sources[sideOwner(sources, n, true)].handle
		found := false
		for _, h := range hits {
			if h.NodeID == n.ID {
				found = true
				break
			}
		}
		out["symbol_fts"] = append(out["symbol_fts"], fmt.Sprintf("%s searchable=%v", n.ID, found))
		if n.Kind == graph.KindConstant {
			values, _ := src.ConstantValuesByNodeIDs([]string{n.ID})
			out["constant_values"] = append(out["constant_values"], fmt.Sprintf("%s=%q", n.ID, values[n.ID]))
		}
		if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
			i := sideOwner(sources, n, true)
			if shingles[i] == nil {
				shingles[i], _ = sources[i].handle.LoadCloneShingles(builderRepoPrefix)
				if shingles[i] == nil {
					shingles[i] = map[string][]uint64{}
				}
			}
			out["clone_shingles"] = append(out["clone_shingles"], fmt.Sprintf("%s=%d:%x", n.ID, len(shingles[i][n.ID]), sideHash(shingles[i][n.ID])))
		}
	}
	seen := map[string]struct{}{}
	for _, s := range sources {
		facts, _ := s.handle.LoadRefFactsByFiles(builderRepoPrefix, nil)
		for _, f := range facts {
			key := fmt.Sprintf("%s>%s|%s|%s|%s:%d", f.FromID, f.ToID, f.Kind, f.RefName, f.FilePath, f.Line)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out["ref_facts"] = append(out["ref_facts"], key)
		}
	}
	// Content sections, composed as mcp.viewContentSearcher does: every
	// corpus of the stack, a lower row dropped when a layer above holds its
	// file or speaks for its identity. Rendered with a hash of the body, so a
	// row served twice or served stale shows.
	for i, s := range sources {
		_ = s.handle.ScanContent(builderRepoPrefix, func(nodeID, filePath, body string) bool {
			for j := i + 1; j < len(sources); j++ {
				l := sources[j].layer
				if l != nil && ((filePath != "" && l.HasFile(filePath)) || l.CoversNodeID(nodeID) || l.OwnsNodeIdentity(nodeID)) {
					return true
				}
			}
			out["content_fts"] = append(out["content_fts"], fmt.Sprintf("%s|%s|%x", nodeID, filePath, sideHash([]uint64{uint64(len(body)), sideStringHash(body)})))
			return true
		})
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

func sideStringHash(s string) uint64 {
	h := uint64(1469598103934665603)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint64(s[i])) * 1099511628211
	}
	return h
}

func sideHash(xs []uint64) uint64 {
	h := uint64(1469598103934665603)
	for _, x := range xs {
		h = (h ^ x) * 1099511628211
	}
	return h
}

// sideCommonNodes is the nodes of view that clean also holds, by ID.
func sideCommonNodes(view, clean graph.Reader) []*graph.Node {
	have := map[string]struct{}{}
	for _, n := range clean.AllNodes() {
		if n != nil {
			have[n.ID] = struct{}{}
		}
	}
	var out []*graph.Node
	for _, n := range view.AllNodes() {
		if n == nil {
			continue
		}
		if _, ok := have[n.ID]; ok {
			out = append(out, n)
		}
	}
	return out
}

func sideDiff(got, want []string) (onlyGot, onlyWant []string) {
	count := map[string]int{}
	for _, w := range want {
		count[w]++
	}
	for _, g := range got {
		if count[g] > 0 {
			count[g]--
			continue
		}
		onlyGot = append(onlyGot, g)
	}
	for w, c := range count {
		for ; c > 0; c-- {
			onlyWant = append(onlyWant, w)
		}
	}
	sort.Strings(onlyWant)
	return onlyGot, onlyWant
}

// sideTableCheckAgainst is sideTableCheck with the clean index given, so one
// clean index of a state serves this comparison and the kind comparison
// (kindAndSideTableCheck).
func sideTableCheckAgainst(t *testing.T, label string, view graph.Reader, sources []sideSource, clean, primary *store_sqlite.Store) {
	t.Helper()
	nodes := sideCommonNodes(view, clean)
	got := collectSideTables(nodes, sources)
	want := collectSideTables(nodes, []sideSource{{handle: clean}})
	var prim sideTableRows
	if primary != nil {
		prim = collectSideTables(sideCommonNodes(view, primary), []sideSource{{handle: primary}})
	}
	tables := []string{"symbol_fts", "content_fts", "constant_values", "clone_shingles", "ref_facts"}
	t.Logf("%s\n        | table | clean | view | delta lost | delta added | engine residual | union superset |", label)
	var failing []string
	for _, table := range tables {
		onlyView, onlyClean := sideDiff(got[table], want[table])
		inPrimary := map[string]int{}
		for _, r := range prim[table] {
			inPrimary[r]++
		}
		var lost, added, residual, superset []string
		for _, r := range onlyClean {
			if primary != nil && inPrimary[r] == 0 {
				residual = append(residual, "clean only: "+r)
				continue
			}
			lost = append(lost, r)
		}
		for _, r := range onlyView {
			switch {
			case table == "ref_facts" && !slices.Contains(want[table], r):
				superset = append(superset, r)
			case primary != nil && inPrimary[r] > 0:
				inPrimary[r]--
				residual = append(residual, "incremental only: "+r)
			default:
				added = append(added, r)
			}
		}
		if table == "ref_facts" {
			// A fact the clean index or the primary per-save path holds and
			// the union lacks is a loss; the rest of the union is its
			// superset. (A whole index persists no reference facts for this
			// fixture, so the primary path is the one that can show a loss.)
			added = nil
			for _, r := range prim[table] {
				if !slices.Contains(got[table], r) {
					lost = append(lost, "primary only: "+r)
				}
			}
		}
		t.Logf("        | %s | %d | %d | %d | %d | %d | %d |", table, len(want[table]), len(got[table]), len(lost), len(added), len(residual), len(superset))
		for _, r := range residual {
			t.Logf("        RESIDUAL %s: %s", table, r)
		}
		stale := 0
		for _, r := range superset {
			tag := "SUPERSET"
			if !slices.Contains(prim[table], r) {
				tag, stale = "SUPERSET not in primary", stale+1
			}
			t.Logf("        %s %s: %s", tag, table, r)
		}
		if len(superset) > 0 {
			t.Logf("        | %s superset rows the primary per-save path lacks: %d |", table, stale)
		}
		if len(lost)+len(added) > 0 {
			line := fmt.Sprintf("%s: lost %v; added %v", table, lost, added)
			failing = append(failing, line)
		}
	}
	if len(failing) > 0 {
		t.Errorf("%s: the stack serves side-table rows other than a clean index's where the primary per-save path does not:\n%s", label, strings.Join(failing, "\n"))
	}
}
