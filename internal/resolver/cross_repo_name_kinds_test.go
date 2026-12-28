package resolver

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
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

// crossRepoNameKindsFixture holds pending edges that the cross-repo pass binds
// to each kind its consumers accept: a function and a method of an imported
// repository by name, a Go
// type in the caller's own module and a Go interface in a tracked module, and
// a JS variable and constant through a required barrel closure. Parameters,
// locals, fields and imports share those names, and some names belong only to
// a parameter or a local.
func crossRepoNameKindsFixture(t *testing.T, g graph.Store) {
	t.Helper()
	g.AddBatch([]*graph.Node{
		{ID: "app/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/a.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/a.go::Run#param:err", Kind: graph.KindParam, Name: "err", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/a.go::Run#local:ok", Kind: graph.KindLocal, Name: "ok", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "lib/names/n.go", Kind: graph.KindFile, Name: "n.go", FilePath: "lib/names/n.go", RepoPrefix: "lib", Language: "go"},
		{ID: "lib/names/n.go::T.Close", Kind: graph.KindMethod, Name: "Close", FilePath: "lib/names/n.go", RepoPrefix: "lib", Language: "go"},
		{ID: "lib/names/n.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "lib/names/n.go", RepoPrefix: "lib", Language: "go"},
		{ID: "app/b.go::Wrap#param:Close", Kind: graph.KindParam, Name: "Close", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Wrap#local:Helper", Kind: graph.KindLocal, Name: "Helper", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Wrap#local:Info", Kind: graph.KindLocal, Name: "Info", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::T.Helper", Kind: graph.KindField, Name: "Helper", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::import::Close", Kind: graph.KindImport, Name: "Close", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::T.ok", Kind: graph.KindField, Name: "ok", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "ext::go:example.org/log::Logger.Info", Kind: graph.KindMethod, Name: "Info", Language: "go"},
		{ID: "app/sub/t.go", Kind: graph.KindFile, Name: "t.go", FilePath: "app/sub/t.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/sub/t.go::Widget", Kind: graph.KindType, Name: "Widget", FilePath: "app/sub/t.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Wrap#param:Widget", Kind: graph.KindParam, Name: "Widget", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "lib/api/i.go", Kind: graph.KindFile, Name: "i.go", FilePath: "lib/api/i.go", RepoPrefix: "lib", Language: "go"},
		{ID: "lib/api/i.go::Reader", Kind: graph.KindInterface, Name: "Reader", FilePath: "lib/api/i.go", RepoPrefix: "lib", Language: "go"},
		{ID: "app/b.go::T.Reader", Kind: graph.KindField, Name: "Reader", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
	}, []*graph.Edge{
		{From: "app/a.go", To: "lib/names/n.go", Kind: graph.EdgeImports, FilePath: "app/a.go", Line: 1},
		{From: "app/a.go::Run", To: "unresolved::Helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 3},
		{From: "app/a.go::Run", To: "unresolved::*.Close", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 4},
		{From: "app/a.go::Run", To: "unresolved::err", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 5},
		{From: "app/a.go::Run", To: "unresolved::*.ok", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 6},
		{From: "app/a.go::Run#param:err", To: "unresolved::*.Info", Kind: graph.EdgeArgOf, FilePath: "app/a.go", Line: 7},
		{From: "app/a.go::Run#local:ok", To: "unresolved::*.err", Kind: graph.EdgeValueFlow, FilePath: "app/a.go", Line: 8},
		{From: "app/a.go::Run", To: "unresolved::extern::example.org/lib::Helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 9},
		{From: "app/a.go::Run", To: "unresolved::extern::example.org/app/sub::Widget", Kind: graph.EdgeReferences, FilePath: "app/a.go", Line: 10},
		{From: "app/a.go::Run", To: "unresolved::extern::example.org/lib/api::Reader", Kind: graph.EdgeReferences, FilePath: "app/a.go", Line: 11},
	})
	crossRepoNameKindsJSFixture(t, g)
}

// crossRepoNameKindsGoModules maps the fixture's repositories to modules.
var crossRepoNameKindsGoModules = map[string]string{"app": "example.org/app", "lib": "example.org/lib"}

// crossRepoNameKindsJSFiles is a require() through a barrel chain deeper than
// the re-export walk follows, so the call binds through the require-closure
// candidates (a name lookup) rather than the walk. other() calls the same
// names without a require binding, which puts them in the name warm-up.
func crossRepoNameKindsJSFiles() map[string]string {
	files := map[string]string{
		"app/web/main.js": "export function run() { const { work, limit } = require('./r0'); work(); limit() }\n" +
			"export function other() { work(); limit() }\n" +
			"export function third(work, limit) { return [work, limit] }\n",
		"app/web/leaf.js": "export let work = make()\nexport let limit = make()\n",
	}
	for i := 0; i <= 10; i++ {
		next := fmt.Sprintf("./r%d", i+1)
		if i == 10 {
			next = "./leaf"
		}
		files[fmt.Sprintf("app/web/r%d.js", i)] = "export * from '" + next + "'\n"
	}
	return files
}

func crossRepoNameKindsJSFixture(t *testing.T, g graph.Store) {
	t.Helper()
	js := buildGraphFromSources(t, crossRepoNameKindsJSFiles())
	nodes := js.AllNodes()
	for _, n := range nodes {
		n.RepoPrefix = "app"
		if n.ID == "app/web/leaf.js::limit" {
			n.Kind = graph.KindConstant // the extractor emits both as variables
		}
	}
	g.AddBatch(nodes, js.AllEdges())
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
	files := []string{"app/a.go", "app/web/main.js"}
	cr := NewCrossRepo(store)
	cr.SetGoModules(crossRepoNameKindsGoModules)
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
	// Each kind a consumer accepts is bound through the pass.
	for _, row := range []string{
		"app/a.go::Run -calls-> lib/names/n.go::Helper @3 cross=true ",     // function
		"app/a.go::Run -calls-> lib/names/n.go::T.Close @4 cross=true ",    // method
		"app/a.go::Run -references-> app/sub/t.go::Widget @10 ",            // type
		"app/a.go::Run -references-> lib/api/i.go::Reader @11 cross=true ", // interface
		"app/web/main.js::run -calls-> app/web/leaf.js::work ",             // variable
		"app/web/main.js::run -calls-> app/web/leaf.js::limit ",            // constant
	} {
		require.True(t, slices.ContainsFunc(got, func(r string) bool { return strings.HasPrefix(r, row) }), "no edge %q in\n%s", row, strings.Join(got, "\n"))
	}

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

	names := []string{"Helper", "Close", "err", "ok", "Info", "absent"}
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
		"Helper": {"lib/names/n.go::Helper"},
		"Close":  {"lib/names/n.go::T.Close"},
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

// The denylist and the kinds the pass's name consumers accept must not meet:
// a consumed kind on the denylist would turn real candidates into cached
// negatives.
func TestCrossRepoNonCandidateKindsMissEveryConsumedKind(t *testing.T) {
	consumed := []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface, graph.KindVariable, graph.KindConstant}
	for _, kind := range consumed {
		require.NotContains(t, crossRepoNonCandidateKinds, kind)
	}
	for _, kind := range crossRepoNonCandidateKinds {
		require.False(t, importableValueKind(kind), "require-closure accepts %s", kind)
		for _, probe := range []*graph.Node{
			{ID: "app/x.go::N", Kind: kind, Name: "N", FilePath: "app/x/x.go", RepoPrefix: "app", Language: "go"},
		} {
			require.Nil(t, goModulePreciseLocal(crossRepoNameKindsGoModules, indexGoModulePaths(crossRepoNameKindsGoModules), "example.org/app/x", []*graph.Node{probe}, "app", "").node, "Go module tier accepts %s", kind)
		}
	}
}
