package resolver

import (
	"context"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// deltaNameScopeNodes are the base rows the name-scope error tests read: a Go
// function, a Python function of the same name, and a function of another
// repository.
func deltaNameScopeNodes() []*graph.Node {
	return []*graph.Node{
		{ID: "app/a.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/b.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "app/b.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/c.py::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "app/c.py", RepoPrefix: "app", Language: "python"},
		{ID: "app/a.go::Run#param:Helper", Kind: graph.KindParam, Name: "Helper", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"},
		{ID: "lib/l.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "lib/l.go", RepoPrefix: "lib", Language: "go"},
	}
}

func openDeltaNameScopeStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch(deltaNameScopeNodes(), nil)
	return store
}

// A closed store is the failure the non-error reads swallow: every query
// fails with "database is closed", which they turn into an empty answer.
func closedDeltaNameScopeStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store := openDeltaNameScopeStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return store
}

func deltaNameScopeRequests() []graph.ResolverNameScope {
	return []graph.ResolverNameScope{
		{RepoPrefix: "app", Languages: []string{"", "go"}, Names: []string{"Helper", "Missing"}},
		{RepoPrefix: "app", Names: []string{"Helper"}},
		{AllRepos: true, Languages: []string{"", "go"}, Names: []string{"Helper"}},
		{RepoPrefix: "app", Languages: []string{"", "go"}, Names: []string{"Helper"}, ExcludeKinds: goBareNameIgnoredKinds},
		{AllRepos: true, Languages: []string{"", "go"}, Names: []string{"Helper"}, ExcludeKinds: goBareNameIgnoredKinds},
	}
}

// A delta over a base store that fails must report the failure: the resolver
// keeps every answer of a successful scope read as authoritative, misses
// included, so an empty answer for a failed read would leave the page's edges
// unresolved for the rest of the pass. Every scope shape is checked, with and
// without the per-stack projection cache.
func TestDeltaWriterNameScopesReturnBaseStoreErrors(t *testing.T) {
	for _, cached := range []bool{false, true} {
		for i, scope := range deltaNameScopeRequests() {
			dw := graph.NewDeltaWriter(closedDeltaNameScopeStore(t), nil)
			if cached {
				dw.SetBaseProjectionCache(graph.NewBaseProjectionCache())
			}
			results, err := dw.FindNodesByResolverNameScopes([]graph.ResolverNameScope{scope})
			if err == nil {
				t.Fatalf("cached=%v scope %d: read over a closed store returned %v and no error", cached, i, results)
			}
		}
	}
}

// A failed read keeps nothing in the per-stack projection cache: the next
// delta over the stack reads the names again instead of being served the
// failed read's empty answer as known-absent.
func TestDeltaWriterNameScopeErrorsCacheNoNegatives(t *testing.T) {
	cache := graph.NewBaseProjectionCache()
	failing := graph.NewDeltaWriter(closedDeltaNameScopeStore(t), nil)
	failing.SetBaseProjectionCache(cache)
	_, _ = failing.FindNodesByResolverNameScopes(deltaNameScopeRequests())

	healthy := graph.NewDeltaWriter(openDeltaNameScopeStore(t), nil)
	healthy.SetBaseProjectionCache(cache)
	results, err := healthy.FindNodesByResolverNameScopes(deltaNameScopeRequests())
	if err != nil {
		t.Fatal(err)
	}
	wants := []int{2, 3, 3, 1, 2}
	for i, want := range wants {
		if got := len(results[i]["Helper"]); got != want {
			t.Fatalf("scope %d: %d Helper rows after a failed read over the same cache, want %d: %v", i, got, want, results[i]["Helper"])
		}
	}
}

// The resolver's warm-up over a failing delta reports the error and installs
// nothing: no page cache, no repository view, no cross-page negative.
func TestWarmRepoLanguageNameCacheOverFailingDeltaCachesNoNegatives(t *testing.T) {
	for _, cached := range []bool{false, true} {
		dw := graph.NewDeltaWriter(closedDeltaNameScopeStore(t), nil)
		if cached {
			dw.SetBaseProjectionCache(graph.NewBaseProjectionCache())
		}
		r := New(dw)
		r.hotCache = newResolveHotCache(1<<20, 4)
		source := &graph.Node{ID: "app/a.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"}
		r.nodeByID = map[string]*graph.Node{source.ID: source}
		pending := []*graph.Edge{
			{From: source.ID, To: "unresolved::Helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 3},
			{From: source.ID, To: "unresolved::extern::lib::Helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 4},
		}
		if _, _, err := r.warmRepoLanguageNameCache(pending); err == nil {
			t.Fatalf("cached=%v: warm-up over a closed store reported no error", cached)
		}
		if r.nodesByRepoLanguageName != nil || r.nodesByRepoName != nil || r.nodesByExternLanguageName != nil {
			t.Fatalf("cached=%v: a failed warm-up installed page caches: %v / %v / %v", cached,
				r.nodesByRepoLanguageName, r.nodesByRepoName, r.nodesByExternLanguageName)
		}
		scope, _ := resolverNameScope("app", "go")
		if hits, ok := r.hotCache.getNames(hotNameKey(scope.repo, scope.languageKey, "Helper")); ok {
			t.Fatalf("cached=%v: a failed warm-up kept a cross-page answer for Helper: %v", cached, hits)
		}
	}
}

// unscopedNamesStore is a store at the bottom of a delta's stack with the
// batched and checked name reads but no repository-scoped name finder: the
// delta answers every scope from its unscoped name read, filtered in Go.
type unscopedNamesStore struct {
	graph.Store
	checked graph.CheckedNameReader
}

func (s unscopedNamesStore) FindNodesByNamesContext(ctx context.Context, names []string) (map[string][]*graph.Node, error) {
	return s.checked.FindNodesByNamesContext(ctx, names)
}

func (s unscopedNamesStore) FindNodesByNamesInRepoLanguagesContext(ctx context.Context, names []string, repoPrefix string, languages []string, exclude []graph.NodeKind) (map[string][]*graph.Node, error) {
	return s.checked.FindNodesByNamesInRepoLanguagesContext(ctx, names, repoPrefix, languages, exclude)
}

// A delta whose store has no scoped name finder reads the scopes from its
// unscoped name read, and reports that read's failure too.
func TestDeltaWriterUnscopedNameReadReturnsBaseStoreErrors(t *testing.T) {
	if _, ok := any(unscopedNamesStore{}).(graph.RepoLanguageNameFinder); ok {
		t.Fatal("fixture precondition: the store must not have a scoped name finder")
	}
	healthy := openDeltaNameScopeStore(t)
	results, err := graph.NewDeltaWriter(unscopedNamesStore{Store: healthy, checked: healthy}, nil).
		FindNodesByResolverNameScopes(deltaNameScopeRequests())
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{2, 3, 3, 1, 2} {
		if got := len(results[i]["Helper"]); got != want {
			t.Fatalf("scope %d: %d Helper rows, want %d", i, got, want)
		}
	}
	closed := closedDeltaNameScopeStore(t)
	dw := graph.NewDeltaWriter(unscopedNamesStore{Store: closed, checked: closed}, nil)
	if got, err := dw.FindNodesByResolverNameScopes(deltaNameScopeRequests()); err == nil {
		t.Fatalf("read over a closed store returned %v and no error", got)
	}
}

// The public scoped read keeps its failure behaviour (an empty answer for a
// closed store), but what it reads into the per-stack cache is read checked:
// its failure keeps nothing there for the resolver's checked read to find.
func TestDeltaWriterPublicNameReadKeepsNoNegativesOnFailure(t *testing.T) {
	cache := graph.NewBaseProjectionCache()
	failing := graph.NewDeltaWriter(closedDeltaNameScopeStore(t), nil)
	failing.SetBaseProjectionCache(cache)
	if got := failing.FindNodesByNamesInRepoLanguages([]string{"Helper"}, "app", []string{"", "go"}); len(got["Helper"]) != 0 {
		t.Fatalf("a closed store answered %v", got)
	}
	if got := failing.FindNodesByNamesInRepo([]string{"Helper"}, "app"); len(got["Helper"]) != 0 {
		t.Fatalf("a closed store answered %v", got)
	}

	healthy := graph.NewDeltaWriter(openDeltaNameScopeStore(t), nil)
	healthy.SetBaseProjectionCache(cache)
	results, err := healthy.FindNodesByResolverNameScopes(deltaNameScopeRequests()[:2])
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{2, 3} {
		if got := len(results[i]["Helper"]); got != want {
			t.Fatalf("scope %d: %d Helper rows after a failed public read over the same cache, want %d", i, got, want)
		}
	}
}

// A name the warm-up did not read is looked up on its own; when that lookup
// fails, its answer is kept nowhere, so the next lookup of the name reads it
// again, and the pass logs one Warn line, not one per failing lookup.
func TestNamesInScopeMissKeepsNoAnswerOfAFailedRead(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	r := New(graph.NewDeltaWriter(closedDeltaNameScopeStore(t), nil))
	r.SetLogger(zap.New(core))
	scope, _ := resolverNameScope("app", "go")
	r.nodesByRepoLanguageName = map[resolverNameLookupScope]map[string][]*graph.Node{scope: {}}
	source := &graph.Node{ID: "app/a.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"}
	r.nodeByID = map[string]*graph.Node{source.ID: source}
	edge := &graph.Edge{From: source.ID, To: "unresolved::Helper", Kind: graph.EdgeCalls, FilePath: "app/a.go", Line: 3}
	for range 3 {
		if got := r.cachedFindNodesByNameInRepoForEdge("Helper", "app", edge); len(got) != 0 {
			t.Fatalf("a closed store answered %v", got)
		}
		if _, kept := r.namesMiss[scope]["Helper"]; kept {
			t.Fatal("the answer of a failed lookup was kept for the rest of the pass")
		}
	}
	// One Warn line for the pass, however many lookups fail.
	if logs.FilterMessage("resolver: scoped name lookup failed").Len() != 1 {
		t.Fatalf("failed lookups logged %d Warn lines, want 1: %v", logs.FilterMessage("resolver: scoped name lookup failed").Len(), logs.All())
	}
}
