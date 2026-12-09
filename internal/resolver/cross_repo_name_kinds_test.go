package resolver

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// nameRowCountingStore counts the rows of kinds the cross-repo pass cannot
// bind (parameters, locals, fields, imports) its batched name reads return.
type nameRowCountingStore struct {
	*store_sqlite.Store
	nameReads      int
	nonCandidateRs int
}

func (s *nameRowCountingStore) count(hits map[string][]*graph.Node) map[string][]*graph.Node {
	s.nameReads++
	for _, nodes := range hits {
		for _, n := range nodes {
			if slices.Contains(crossRepoNonCandidateKinds, n.Kind) {
				s.nonCandidateRs++
			}
		}
	}
	return hits
}

func (s *nameRowCountingStore) FindNodesByNames(names []string) map[string][]*graph.Node {
	return s.count(s.Store.FindNodesByNames(names))
}

func (s *nameRowCountingStore) FindNodesByNamesExcludingKinds(names []string, exclude []graph.NodeKind) map[string][]*graph.Node {
	return s.count(s.Store.FindNodesByNamesExcludingKinds(names, exclude))
}

// crossRepoNameKindsFixture is one repository whose parameters, locals,
// fields and imports share names with the functions and methods its pending edges name, plus
// names only a parameter or local carries.
func crossRepoNameKindsFixture(t *testing.T, g graph.Store) {
	t.Helper()
	g.AddBatch([]*graph.Node{
		{ID: "app/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/a.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/a.go::Run#param:err", Kind: graph.KindParam, Name: "err", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/a.go::Run#local:ok", Kind: graph.KindLocal, Name: "ok", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::T.Close", Kind: graph.KindMethod, Name: "Close", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Wrap#param:Close", Kind: graph.KindParam, Name: "Close", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Wrap#local:helper", Kind: graph.KindLocal, Name: "helper", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Wrap#local:Info", Kind: graph.KindLocal, Name: "Info", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::T.helper", Kind: graph.KindField, Name: "helper", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::import::Close", Kind: graph.KindImport, Name: "Close", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::T.ok", Kind: graph.KindField, Name: "ok", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "ext::go:example.org/log::Logger.Info", Kind: graph.KindMethod, Name: "Info", Language: "go"},
	}, []*graph.Edge{
		{From: "app/a.go::Run", To: "unresolved::helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 3},
		{From: "app/a.go::Run", To: "unresolved::*.Close", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 4},
		{From: "app/a.go::Run", To: "unresolved::err", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 5},
		{From: "app/a.go::Run", To: "unresolved::*.ok", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 6},
		{From: "app/a.go::Run#param:err", To: "unresolved::*.Info", Kind: graph.EdgeArgOf, FilePath: "app/a.go", Line: 7},
		{From: "app/a.go::Run#local:ok", To: "unresolved::*.err", Kind: graph.EdgeValueFlow, FilePath: "app/a.go", Line: 8},
		{From: "app/a.go::Run", To: "unresolved::extern::example.org/lib::helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 9},
	})
}

func crossRepoEdgeRows(g graph.Store) []string {
	var rows []string
	for _, e := range g.AllEdges() {
		rows = append(rows, fmt.Sprintf("%s -%s-> %s @%d cross=%v origin=%s conf=%.2f meta=%v",
			e.From, e.Kind, e.To, e.Line, e.CrossRepo, e.Origin, e.Confidence, e.Meta))
	}
	sort.Strings(rows)
	return rows
}

func runCrossRepoNameKindsPass(t *testing.T, skipNonCandidates bool) (*nameRowCountingStore, *CrossRepoStats) {
	t.Helper()
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	store := &nameRowCountingStore{Store: base}
	crossRepoNameKindsFixture(t, store)
	files := []string{"app/a.go"}
	cr := NewCrossRepo(store)
	cr.nameLookupKeepsAllKinds = !skipNonCandidates
	stats := cr.ResolveMutationFrontiers(files, files, files)
	return store, stats
}

// The cross-repository pass of a single-repository edit binds the same edges
// whether or not its name read carries parameter, local, field and import
// rows: no consumer of the name buckets can choose those kinds.
func TestCrossRepoNameLookupSkipsNonCandidateKindsWithSameEdges(t *testing.T) {
	unfiltered, wantStats := runCrossRepoNameKindsPass(t, false)
	filtered, gotStats := runCrossRepoNameKindsPass(t, true)

	want, got := crossRepoEdgeRows(unfiltered), crossRepoEdgeRows(filtered)
	require.Equal(t, want, got)
	require.Equal(t, wantStats.Resolved, gotStats.Resolved)
	require.Equal(t, wantStats.Unresolved, gotStats.Unresolved)
	require.Equal(t, wantStats.CrossRepoEdges, gotStats.CrossRepoEdges)
	// The fixture exercises the name tiers: the same-repository function and
	// method, and the synthetic method a parameter flows into.
	require.Contains(t, got, "app/a.go::Run -calls-> app/b.go::helper @3 cross=false origin= conf=0.00 meta=map[]")
	require.Positive(t, gotStats.Resolved)

	require.Positive(t, unfiltered.nameReads)
	require.Positive(t, unfiltered.nonCandidateRs, "the unfiltered read returned rows the pass cannot bind")
	require.Positive(t, filtered.nameReads)
	require.Zero(t, filtered.nonCandidateRs, "the pass read rows it cannot bind")
}

// The store form and the in-Go fallback agree, row for row and in order.
func TestFindNodesByNamesExcludingKindsMatchesFilteredRead(t *testing.T) {
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	mem := graph.New()
	crossRepoNameKindsFixture(t, base)
	crossRepoNameKindsFixture(t, mem)

	names := []string{"helper", "Close", "err", "ok", "Info", "absent"}
	exclude := crossRepoNonCandidateKinds
	ids := func(hits map[string][]*graph.Node) map[string][]string {
		out := make(map[string][]string, len(hits))
		for name, nodes := range hits {
			for _, n := range nodes {
				out[name] = append(out[name], n.ID)
			}
		}
		return out
	}
	want := map[string][]string{
		"helper": {"app/b.go::helper"},
		"Close":  {"app/b.go::T.Close"},
		"Info":   {"ext::go:example.org/log::Logger.Info"},
	}
	require.Equal(t, want, ids(base.FindNodesByNamesExcludingKinds(names, exclude)))
	require.Equal(t, want, ids(graph.FindNodesByNamesExcludingKinds(mem, names, exclude)))
	require.Equal(t, ids(base.FindNodesByNames(names)), ids(graph.FindNodesByNamesExcludingKinds(base, names, nil)))

	// Several kept rows per name keep the store's order.
	base.AddBatch([]*graph.Node{
		{ID: "app/c.go::Dup", Kind: graph.KindFunction, Name: "Dup", FilePath: "app/c.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/c.go::Dup#local:x", Kind: graph.KindLocal, Name: "Dup", FilePath: "app/c.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/d.go::T.Dup", Kind: graph.KindMethod, Name: "Dup", FilePath: "app/d.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/e.go::Dup", Kind: graph.KindType, Name: "Dup", FilePath: "app/e.go", RepoPrefix: "app", Language: "go"},
	}, nil)
	names = append(names, "Dup")
	hidden := struct{ graph.Store }{base} // no backend capability: the in-Go filter
	require.Equal(t, ids(graph.FindNodesByNamesExcludingKinds(hidden, names, exclude)), ids(base.FindNodesByNamesExcludingKinds(names, exclude)))
	require.Len(t, base.FindNodesByNamesExcludingKinds([]string{"Dup"}, exclude)["Dup"], 3)
}
