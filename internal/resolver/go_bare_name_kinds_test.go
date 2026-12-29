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

// bareNameRowCountingStore counts, per kind, the rows of goBareNameIgnoredKinds
// the name warm-up's reads of the Go bare names return (Go scope, the names
// in bareNames). Other reads (the cross-package guard's) are not counted.
type bareNameRowCountingStore struct {
	*store_sqlite.Store
	ignoredRows map[graph.NodeKind]int
	bareScopes  int
}

var bareNames = []string{"helper", "Do", "Widget", "Reader", "err"}

// countedIgnoredKinds is spelled out rather than read from
// goBareNameIgnoredKinds, so a kind dropped from the list shows up as rows
// the bare-name read returns.
var countedIgnoredKinds = []graph.NodeKind{graph.KindParam, graph.KindLocal, graph.KindField, graph.KindImport}

func (s *bareNameRowCountingStore) FindNodesByResolverNameScopes(scopes []graph.ResolverNameScope) ([]map[string][]*graph.Node, error) {
	out, err := s.Store.FindNodesByResolverNameScopes(scopes)
	for i, hits := range out {
		if !slices.Contains(scopes[i].Languages, "go") {
			continue
		}
		if len(scopes[i].ExcludeKinds) > 0 {
			s.bareScopes++
		}
		for name, nodes := range hits {
			if !slices.Contains(bareNames, name) {
				continue
			}
			for _, n := range nodes {
				if slices.Contains(countedIgnoredKinds, n.Kind) {
					s.ignoredRows[n.Kind]++
				}
			}
		}
	}
	return out, err
}

// goBareNameBoundKind reports the kinds a Go bare-name tier binds to.
func goBareNameBoundKind(kind graph.NodeKind) bool {
	switch kind {
	case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface:
		return true
	}
	return false
}

// goBareNameFixtureKinds are the node kinds in the fixture: the kinds a Go
// reference binds to (one declaration per bound name), and the ignored kinds
// and the other symbol kinds an extractor emits (on every shared name).
var goBareNameFixtureKinds = []graph.NodeKind{
	graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface,
	graph.KindVariable, graph.KindConstant, graph.KindField, graph.KindParam,
	graph.KindLocal, graph.KindImport, graph.KindEnumMember, graph.KindClosure,
	graph.KindGenericParam, graph.KindModule, graph.KindPackage, graph.KindMacro,
	graph.KindBuiltin, graph.KindContract,
}

// goBareNameKindsFixture holds Go bare-name references of every edge kind the
// bare-name read serves, each name bound through one kind a Go tier accepts
// (helper a function, Do a method, Widget a type, Reader an interface) and
// carried by every other kind too, in the caller's directory and outside it.
// It also holds the references that must keep every kind, because a node of
// an ignored kind changes what they bind to:
//   - next: a Go method call; a parameter in the caller's directory keeps
//     resolveMethodCall's reachability filter from widening to the method in
//     an unimported directory;
//   - Token: a Go DI token, which takes a candidate of any kind;
//   - Foo: a C# call whose overload narrowing keeps a parameter.
func goBareNameKindsFixture(t *testing.T, g graph.Store) {
	t.Helper()
	nodes := []*graph.Node{
		{ID: "app/d/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "app/d/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/d/a.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app/d/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/e/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "app/e/b.go", RepoPrefix: "app", Language: "go"},
		// The bound declarations.
		{ID: "app/d/c.go::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "app/d/c.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/d/c.go::T.Do", Kind: graph.KindMethod, Name: "Do", FilePath: "app/d/c.go", RepoPrefix: "app", Language: "go", Meta: map[string]any{"receiver": "T"}},
		{ID: "app/e/b.go::Widget", Kind: graph.KindType, Name: "Widget", FilePath: "app/e/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/e/b.go::Reader", Kind: graph.KindInterface, Name: "Reader", FilePath: "app/e/b.go", RepoPrefix: "app", Language: "go"},
		// Kind-sensitive references' declarations.
		{ID: "app/d/a.go::Other#param:next", Kind: graph.KindParam, Name: "next", FilePath: "app/d/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/e/b.go::T.next", Kind: graph.KindMethod, Name: "next", FilePath: "app/e/b.go", RepoPrefix: "app", Language: "go", Meta: map[string]any{"receiver": "T"}},
		{ID: "app/d/a.go::Other#param:Token", Kind: graph.KindParam, Name: "Token", FilePath: "app/d/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/e/b.go::Token", Kind: graph.KindConstant, Name: "Token", FilePath: "app/e/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/cs/P.cs", Kind: graph.KindFile, Name: "P.cs", FilePath: "app/cs/P.cs", RepoPrefix: "app", Language: "csharp"},
		{ID: "app/cs/P.cs::P.Run", Kind: graph.KindMethod, Name: "Run", FilePath: "app/cs/P.cs", RepoPrefix: "app", Language: "csharp", Meta: map[string]any{"receiver": "P"}},
		{ID: "app/cs/P.cs::P.Other#param:Foo", Kind: graph.KindParam, Name: "Foo", FilePath: "app/cs/P.cs", RepoPrefix: "app", Language: "csharp"},
		{ID: "app/cs/Q.cs::Q.Foo", Kind: graph.KindMethod, Name: "Foo", FilePath: "app/cs/Q.cs", RepoPrefix: "app", Language: "csharp", Meta: map[string]any{"receiver": "Q", "param_count": 2}},
		{ID: "app/cs/R.cs::R.Foo", Kind: graph.KindMethod, Name: "Foo", FilePath: "app/cs/R.cs", RepoPrefix: "app", Language: "csharp", Meta: map[string]any{"receiver": "R", "param_count": 3}},
	}
	for _, name := range bareNames {
		for _, kind := range goBareNameFixtureKinds {
			if goBareNameBoundKind(kind) {
				continue // each name binds to its own declaration above
			}
			for _, dir := range []string{"app/d", "app/f"} {
				nodes = append(nodes, &graph.Node{
					ID:   fmt.Sprintf("%s/k.go::Holder#%s:%s", dir, kind, name),
					Kind: kind, Name: name, FilePath: dir + "/k.go", RepoPrefix: "app", Language: "go",
				})
			}
		}
	}
	var edges []*graph.Edge
	line := 1
	for _, kind := range []graph.EdgeKind{
		graph.EdgeCalls, graph.EdgeReads, graph.EdgeWrites, graph.EdgeArgOf, graph.EdgeValueFlow, graph.EdgeCaptures,
		graph.EdgeReferences, graph.EdgeInstantiates,
		graph.EdgeTypedAs, graph.EdgeReturns, graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes,
	} {
		for _, name := range []string{"helper", "Do", "Widget", "Reader", "err", "absent"} {
			edges = append(edges, &graph.Edge{From: "app/d/a.go::Run", To: "unresolved::" + name, Kind: kind, FilePath: "app/d/a.go", Line: line})
			line++
		}
	}
	edges = append(edges,
		// A bare read of `next` on either side of the method call puts
		// the name in one page needed both ways; the method call keeps
		// the parameter.
		&graph.Edge{From: "app/d/a.go::Run", To: "unresolved::next", Kind: graph.EdgeReads, FilePath: "app/d/a.go", Line: line - 1},
		&graph.Edge{From: "app/d/a.go::Run", To: "unresolved::*.next", Kind: graph.EdgeCalls, FilePath: "app/d/a.go", Line: line},
		&graph.Edge{From: "app/d/a.go::Run", To: "unresolved::next", Kind: graph.EdgeWrites, FilePath: "app/d/a.go", Line: line + 2},
		&graph.Edge{From: "app/d/a.go::Run", To: "unresolved::Token", Kind: graph.EdgeProvides, FilePath: "app/d/a.go", Line: line + 1},
		&graph.Edge{From: "app/cs/P.cs::P.Run", To: "unresolved::Foo", Kind: graph.EdgeCalls, FilePath: "app/cs/P.cs", Line: 3, Meta: map[string]any{"arg_count": 1}},
	)
	g.AddBatch(nodes, edges)
}

func goBareNameEdgeRows(g graph.Store) []string {
	var rows []string
	for _, e := range g.AllEdges() {
		rows = append(rows, fmt.Sprintf("%s -%s-> %s @%d origin=%s conf=%.2f meta=%v", e.From, e.Kind, e.To, e.Line, e.Origin, e.Confidence, e.Meta))
	}
	sort.Strings(rows)
	return rows
}

func runGoBareNameKindsPass(t *testing.T, keepAllKinds bool) (*bareNameRowCountingStore, *ResolveStats) {
	t.Helper()
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	store := &bareNameRowCountingStore{Store: base, ignoredRows: map[graph.NodeKind]int{}}
	goBareNameKindsFixture(t, store)
	r := New(store)
	r.nameLookupKeepsAllKinds = keepAllKinds
	return store, r.ResolveAll()
}

// A resolve pass binds the same edges whether or not the name read for Go
// bare-name references carries parameter, local, field and import rows, and
// the references an ignored kind can steer still see those rows.
func TestGoBareNameLookupSkipsIgnoredKindsWithSameEdges(t *testing.T) {
	unfiltered, wantStats := runGoBareNameKindsPass(t, true)
	filtered, gotStats := runGoBareNameKindsPass(t, false)

	want, got := goBareNameEdgeRows(unfiltered), goBareNameEdgeRows(filtered)
	require.Equal(t, want, got)
	require.Equal(t, wantStats.Resolved, gotStats.Resolved)
	require.Equal(t, wantStats.Unresolved, gotStats.Unresolved)
	require.Equal(t, wantStats.External, gotStats.External)

	has := func(prefix string) bool {
		return slices.ContainsFunc(got, func(r string) bool { return strings.HasPrefix(r, prefix) })
	}
	// Each kind a Go bare-name tier accepts is bound through the read.
	for _, row := range []string{
		"app/d/a.go::Run -arg_of-> app/d/c.go::helper ",     // function
		"app/d/a.go::Run -typed_as-> app/e/b.go::Widget ",   // type
		"app/d/a.go::Run -implements-> app/e/b.go::Reader ", // interface
	} {
		require.True(t, has(row), "no edge %q in\n%s", row, strings.Join(got, "\n"))
	}
	// The references an ignored kind steers keep what that kind decides.
	for _, row := range []string{
		"app/d/a.go::Run -calls-> unresolved::*.next ",               // the parameter keeps the method call unresolved
		"app/d/a.go::Run -provides-> app/d/a.go::Other#param:Token ", // a token takes the same-directory parameter
		"app/cs/P.cs::P.Run -calls-> unresolved::Foo ",               // the parameter keeps the non-applicable overloads out
	} {
		require.True(t, has(row), "no edge %q in\n%s", row, strings.Join(got, "\n"))
	}

	// The read without the ignored kinds left out every one of them; the
	// read with them returned each.
	for _, kind := range countedIgnoredKinds {
		require.Positive(t, unfiltered.ignoredRows[kind], "the unfiltered read returned no %s rows", kind)
	}
	// A bare name means none of the methods it reads.
	for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeArgOf, graph.EdgeReferences, graph.EdgeInstantiates} {
		require.True(t, has("app/d/a.go::Run -"+string(kind)+"-> unresolved::Do "), "a bare name took a method as %s", kind)
	}
	require.Zero(t, unfiltered.bareScopes)
	require.Positive(t, filtered.bareScopes)
	require.Empty(t, filtered.ignoredRows, "the Go bare names' read returned ignored kinds")
}

// The kinds a Go bare-name reference binds to are never ignored.
func TestGoBareNameIgnoredKindsMissEveryBoundKind(t *testing.T) {
	for _, kind := range goBareNameFixtureKinds {
		if goBareNameBoundKind(kind) {
			require.NotContains(t, goBareNameIgnoredKinds, kind)
		}
	}
}

// goBareNameReference admits exactly the Go bare identifiers of the edge kinds
// whose consumers ignore the kinds.
func TestGoBareNameReferenceShapes(t *testing.T) {
	goSource := &graph.Node{ID: "app/a.go::Run", Kind: graph.KindFunction, Language: "go"}
	edge := func(kind graph.EdgeKind, file string) *graph.Edge {
		return &graph.Edge{From: goSource.ID, Kind: kind, FilePath: file}
	}
	require.True(t, goBareNameReference(edge(graph.EdgeCalls, "app/a.go"), goSource, "err"))
	require.True(t, goBareNameReference(edge(graph.EdgeTypedAs, "app/a.go"), goSource, "Widget_2"))
	for _, target := range []string{"*.next", "pkg.Func", "extern::example.org/x::F", "import::fmt", "", "a-b"} {
		require.False(t, goBareNameReference(edge(graph.EdgeCalls, "app/a.go"), goSource, target), target)
	}
	for _, kind := range []graph.EdgeKind{graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeRendersChild, graph.EdgeImports} {
		require.False(t, goBareNameReference(edge(kind, "app/a.go"), goSource, "Token"), kind)
	}
	require.False(t, goBareNameReference(edge(graph.EdgeCalls, "app/a.ts"), goSource, "err"))
	require.False(t, goBareNameReference(edge(graph.EdgeCalls, "app/a.go"), &graph.Node{Language: "csharp"}, "err"))
	require.False(t, goBareNameReference(edge(graph.EdgeCalls, "app/a.go"), nil, "err"))
}

func TestGoBareNameSourceShapes(t *testing.T) {
	for _, tc := range []struct {
		from, file string
		kind       graph.EdgeKind
		want       bool
	}{
		{"unresolved::cursor", "a/x.go", graph.EdgeArgOf, true},
		{"unresolved::cursor", "a/x.go", graph.EdgeValueFlow, true},
		{"unresolved::*.cursor", "a/x.go", graph.EdgeValueFlow, false},
		{"unresolved::cursor", "a/x.ts", graph.EdgeArgOf, false},
		{"unresolved::cursor", "a/x.go", graph.EdgeCalls, false},
		{"a/x.go::cursor", "a/x.go", graph.EdgeArgOf, false},
	} {
		edge := &graph.Edge{From: tc.from, To: "unresolved::use", Kind: tc.kind, FilePath: tc.file}
		require.Equal(t, tc.want, GoBareNameSource(edge), "%s %s in %s", tc.from, tc.kind, tc.file)
	}
	require.False(t, GoBareNameSource(nil))
}

// A name read without the ignored kinds stays out of the repository-wide view
// and never answers a later read that keeps them; a read that kept them,
// filtered, answers a bare-name read.
func TestGoBareNameReadsStayApartInCaches(t *testing.T) {
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	goBareNameKindsFixture(t, base)
	source := base.GetNode("app/d/a.go::Run")
	bare := &graph.Edge{From: source.ID, To: "unresolved::err", Kind: graph.EdgeReads, FilePath: "app/d/a.go"}
	method := &graph.Edge{From: source.ID, To: "unresolved::*.err", Kind: graph.EdgeCalls, FilePath: "app/d/a.go"}

	r := New(base)
	r.nodeByID = map[string]*graph.Node{source.ID: source}
	r.hotCache = newResolveHotCache(resolveHotCacheBudgetBytes(), 2)
	scope, _ := r.resolverNameScopeForEdge(bare, "app")

	_, _, err = r.warmRepoLanguageNameCache([]*graph.Edge{bare})
	require.NoError(t, err)
	require.NotEmpty(t, r.nodesByRepoLanguageName[scope]["err"])
	for _, n := range r.nodesByRepoLanguageName[scope]["err"] {
		require.NotContains(t, goBareNameIgnoredKinds, n.Kind, "the bare-name read returned an ignored kind")
	}
	_, inRepoView := r.nodesByRepoName["app"]["err"]
	require.False(t, inRepoView, "a bare-name read entered the repository view")

	_, _, err = r.warmRepoLanguageNameCache([]*graph.Edge{method})
	require.NoError(t, err)
	kinds := map[graph.NodeKind]bool{}
	for _, n := range r.nodesByRepoLanguageName[scope]["err"] {
		kinds[n.Kind] = true
	}
	for _, kind := range goBareNameIgnoredKinds {
		require.True(t, kinds[kind], "the method call's read lost %s rows to the cached bare-name read", kind)
	}
	require.NotEmpty(t, r.nodesByRepoName["app"]["err"])

	// The whole read is now cached; the bare-name read takes it, filtered.
	_, _, err = r.warmRepoLanguageNameCache([]*graph.Edge{bare})
	require.NoError(t, err)
	for _, n := range r.nodesByRepoLanguageName[scope]["err"] {
		require.NotContains(t, goBareNameIgnoredKinds, n.Kind)
	}
	require.NotEmpty(t, r.nodesByRepoLanguageName[scope]["err"], "the filtered whole read kept the other kinds")
}

// A name one page needs both bare and in full is read with every kind,
// whichever edge comes first: the method call's lookup keeps the parameter.
func TestGoBareNameMixedPageKeepsEveryKind(t *testing.T) {
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	goBareNameKindsFixture(t, base)
	source := base.GetNode("app/d/a.go::Run")
	bare := &graph.Edge{From: source.ID, To: "unresolved::next", Kind: graph.EdgeReads, FilePath: "app/d/a.go"}
	method := &graph.Edge{From: source.ID, To: "unresolved::*.next", Kind: graph.EdgeCalls, FilePath: "app/d/a.go"}
	for _, page := range [][]*graph.Edge{{method, bare}, {bare, method}} {
		r := New(base)
		r.nodeByID = map[string]*graph.Node{source.ID: source}
		r.hotCache = newResolveHotCache(resolveHotCacheBudgetBytes(), 2)
		scope, _ := r.resolverNameScopeForEdge(bare, "app")
		_, _, err := r.warmRepoLanguageNameCache(page)
		require.NoError(t, err)
		var ids []string
		for _, n := range r.nodesByRepoLanguageName[scope]["next"] {
			ids = append(ids, n.ID)
		}
		require.Contains(t, ids, "app/d/a.go::Other#param:next", "page %s, %s", page[0].To, page[1].To)
		require.Contains(t, ids, "app/e/b.go::T.next")
		require.NotEmpty(t, r.nodesByRepoName["app"]["next"], "a name read in full enters the repository view")
	}
}

// A failed read is an error, never misses: neither the warmed scope nor the
// hot cache keeps an entry for a name whose read failed.
func TestGoBareNameFailedReadCachesNoNegative(t *testing.T) {
	base, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	goBareNameKindsFixture(t, base)
	source := base.GetNode("app/d/a.go::Run")
	require.NoError(t, base.Close())
	bare := &graph.Edge{From: source.ID, To: "unresolved::err", Kind: graph.EdgeReads, FilePath: "app/d/a.go"}

	r := New(base)
	r.nodeByID = map[string]*graph.Node{source.ID: source}
	r.hotCache = newResolveHotCache(resolveHotCacheBudgetBytes(), 2)
	scope, _ := r.resolverNameScopeForEdge(bare, "app")
	_, _, err = r.warmRepoLanguageNameCache([]*graph.Edge{bare})
	require.Error(t, err, "a bare-name read on a closed store reported success")
	_, warmed := r.nodesByRepoLanguageName[scope]["err"]
	require.False(t, warmed, "a failed bare-name read was kept as a miss")
	_, cached := r.hotCache.getNames(hotBareNameKey(scope.repo, scope.languageKey, "err"))
	require.False(t, cached, "a failed bare-name read was hot-cached as a miss")
	_, cached = r.hotCache.getNames(hotNameKey(scope.repo, scope.languageKey, "err"))
	require.False(t, cached)
}
