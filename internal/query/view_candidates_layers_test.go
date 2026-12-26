package query

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search"
)

// A checkout's view of a base plus two commit layers must answer a symbol
// search exactly as a fresh single-layer index of the same tree does. Every
// generation's rows live in one full-text table, so a hit's score means the
// same in every layer; a merge that ranks each layer's own best hits side by
// side instead lets a small layer's weak matches crowd out stronger ones.

type layeredSymbol struct {
	file, name, tokens string
	line               int
}

func (s layeredSymbol) id() string { return s.file + "::" + s.name }

// layeredRepo is the repository a fixture file belongs to: its first path
// segment.
func layeredRepo(file string) string { return file[:strings.IndexByte(file, '/')] }

// layeredBase is the indexed tree. The filler symbols match neither query and
// only give the corpus its size.
var layeredBase = []layeredSymbol{
	{"repo/a.go", "ConfigLoader", "config loader", 3},
	{"repo/b.go", "LoadConfig", "load config", 3},
	{"repo/c.go", "ConfigStore", "config store", 3},
	{"repo/d.go", "LoaderPool", "loader pool", 3},
	{"repo/e.go", "ConfigLoaderCache", "config loader cache", 3},
	{"repo/k.go", "Config", "config", 3},
	{"repo/m.go", "ConfigLoaderRetry", "config loader retry", 3},
	{"repo/n.go", "ConfigLoaderPool", "config loader pool", 3},
}

// layeredCommit is one commit layer: what its files hold afterwards and which
// files it deletes.
type layeredCommit struct {
	symbols []layeredSymbol
	deleted []string
}

// layeredCommits are the two commit layers, the second over the first.
var layeredCommits = []layeredCommit{
	{symbols: []layeredSymbol{
		{"repo/c.go", "ConfigStore", "config store remote sync", 5},
		{"repo/i.go", "RemoteConfig", "remote config", 3},
	}},
	{symbols: []layeredSymbol{
		{"repo/d.go", "LoaderPool", "loader pool worker queue", 7},
		{"repo/j.go", "ConfigLoaderV2", "config loader v2", 3},
	}, deleted: []string{"repo/e.go"}},
}

func layeredFiller() []layeredSymbol {
	out := make([]layeredSymbol, 0, 40)
	for i := range 40 {
		out = append(out, layeredSymbol{fmt.Sprintf("repo/fill%02d.go", i), fmt.Sprintf("Filler%02d", i), fmt.Sprintf("filler alpha beta %02d", i), 3})
	}
	return out
}

func layeredNodes(symbols []layeredSymbol) []*graph.Node {
	files := make(map[string]bool)
	var nodes []*graph.Node
	for _, s := range symbols {
		if !files[s.file] {
			files[s.file] = true
			file := viewFileNode(s.file)
			file.RepoPrefix = layeredRepo(s.file)
			nodes = append(nodes, file)
		}
		symbol := viewSymbolNode(s.id(), s.name, s.file, s.line)
		symbol.RepoPrefix = layeredRepo(s.file)
		nodes = append(nodes, symbol)
	}
	return nodes
}

func layeredIndex(tb testing.TB, handle *store_sqlite.Store, symbols []layeredSymbol) {
	tb.Helper()
	handle.AddBatch(layeredNodes(symbols), nil)
	items := make([]graph.SymbolFTSItem, 0, len(symbols))
	for _, s := range symbols {
		items = append(items, graph.SymbolFTSItem{NodeID: s.id(), Tokens: s.tokens})
	}
	if err := handle.BatchUpsertSymbolFTS(items); err != nil {
		tb.Fatalf("BatchUpsertSymbolFTS: %v", err)
	}
}

// finalTree is the tree the view composes: the base with every commit's files
// replaced and its deletions applied.
func layeredFinalTree(base []layeredSymbol, commits []layeredCommit) []layeredSymbol {
	byFile := make(map[string][]layeredSymbol)
	var order []string
	put := func(s layeredSymbol) {
		if _, ok := byFile[s.file]; !ok {
			order = append(order, s.file)
		}
		byFile[s.file] = append(byFile[s.file], s)
	}
	for _, s := range base {
		put(s)
	}
	for _, commit := range commits {
		replaced := make(map[string]bool)
		for _, s := range commit.symbols {
			if !replaced[s.file] {
				replaced[s.file] = true
				delete(byFile, s.file)
			}
			put(s)
		}
		for _, file := range commit.deleted {
			delete(byFile, file)
		}
	}
	var out []layeredSymbol
	for _, file := range order {
		out = append(out, byFile[file]...)
	}
	return out
}

func openLayeredStore(t testing.TB, name string) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// newLayeredViewEngine indexes the base, publishes the commit layers over it,
// and returns an engine reading and searching through the composed view.
func newLayeredViewEngine(t testing.TB, base []layeredSymbol, commits []layeredCommit) *Engine {
	t.Helper()
	return newLayeredViewEngineOver(t, base, commits, func(s *store_sqlite.Store) graph.SymbolSearcher { return s })
}

// newLayeredViewEngineOver is newLayeredViewEngine searching every generation
// through what searcher makes of its store handle.
func newLayeredViewEngineOver(t testing.TB, base []layeredSymbol, commits []layeredCommit, searcher func(*store_sqlite.Store) graph.SymbolSearcher) *Engine {
	t.Helper()
	store := openLayeredStore(t, "layered.sqlite")
	layeredIndex(t, store, base)

	var reader graph.Reader = store.AtGeneration(0)
	var layers []ViewLayerSource
	var below int64
	for i, commit := range commits {
		generationID, handle, err := store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
			OwnerKind:        "dedicated_graph",
			GraphID:          "graph-layered",
			LayerID:          fmt.Sprintf("layer-layered-%d", i),
			CheckoutID:       "wt-layered",
			GenerationKind:   "commit",
			BaseGenerationID: below,
			TreeOID:          fmt.Sprintf("tree-layered-%d", i),
			CreatedAt:        int64(1000 * (i + 1)),
		})
		if err != nil {
			t.Fatalf("BeginPayloadGeneration(%d): %v", i, err)
		}
		layeredIndex(t, handle, commit.symbols)
		var masks []store_sqlite.FileMask
		seen := make(map[string]bool)
		for _, s := range commit.symbols {
			if !seen[s.file] {
				seen[s.file] = true
				masks = append(masks, store_sqlite.FileMask{RepoPrefix: layeredRepo(s.file), FilePath: s.file, Mode: store_sqlite.OwnershipReplace})
			}
		}
		for _, file := range commit.deleted {
			masks = append(masks, store_sqlite.FileMask{RepoPrefix: layeredRepo(file), FilePath: file, Mode: store_sqlite.OwnershipDelete})
		}
		if err := handle.SetFileMasks(masks); err != nil {
			t.Fatalf("SetFileMasks(%d): %v", i, err)
		}
		if err := store.PublishPayloadGeneration(context.Background(), generationID, int64(1000*(i+1)+500)); err != nil {
			t.Fatalf("PublishPayloadGeneration(%d): %v", i, err)
		}
		published := store.AtGeneration(generationID)
		layer, err := graphview.NewGenerationLayer(published)
		if err != nil {
			t.Fatalf("NewGenerationLayer(%d): %v", i, err)
		}
		reader = graph.NewOverlaidViewWithLayer(reader, layer)
		layers = append(layers, ViewLayerSource{Search: search.NewSymbolSearcherBackend(searcher(published)), Layer: layer})
		below = generationID
	}

	// The indexed corpus is wrapped as the indexer wraps it, so the view's
	// score merge has to see through both wrappers to the store.
	e := NewEngine(store)
	e.SetSearch(search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(searcher(store)), search.NewVector(8), nil)))
	return e.WithViewLayers(reader, layers)
}

// newFreshEngine indexes symbols into a store of its own, as one layer.
func newFreshEngine(t testing.TB, symbols []layeredSymbol) *Engine {
	t.Helper()
	store := openLayeredStore(t, "fresh.sqlite")
	layeredIndex(t, store, symbols)
	e := NewEngine(store)
	e.SetSearch(search.NewSymbolSearcherBackend(store))
	return e
}

func searchNodeIDs(e *Engine, query string, limit int) []string {
	var ids []string
	for _, n := range e.SearchSymbols(query, limit) {
		ids = append(ids, n.ID)
	}
	return ids
}

func TestLayeredViewSearchMatchesAFreshIndex(t *testing.T) {
	base := append(slices.Clone(layeredBase), layeredFiller()...)
	view := newLayeredViewEngine(t, base, layeredCommits)
	fresh := newFreshEngine(t, layeredFinalTree(base, layeredCommits))

	// The exact-name query at small limits is filled by the substring lane,
	// whose composed reader must take the same smallest IDs across layers as
	// one index of the tree. The scores of both stores are bm25 over tables
	// of different sizes, so equality also rests on this fixture's statistics
	// agreeing on every comparison.
	cases := []struct {
		name, query string
		limits      []int
	}{
		{"exact name", "Config", []int{1, 2, 3, 4, 5, 20}},
		{"fuzzy name", "config loader", []int{3, 5, 20}},
	}
	for _, tc := range cases {
		for _, limit := range tc.limits {
			t.Run(fmt.Sprintf("%s/limit=%d", tc.name, limit), func(t *testing.T) {
				want := searchNodeIDs(fresh, tc.query, limit)
				if len(want) == 0 {
					t.Fatalf("the fresh index answered nothing for %q", tc.query)
				}
				if got := searchNodeIDs(view, tc.query, limit); !slices.Equal(got, want) {
					t.Fatalf("view of three layers answered %q with\n  %v\nwant the fresh index's\n  %v", tc.query, got, want)
				}
				wantCands := gatherIDs(fresh, tc.query, limit)
				if got := gatherIDs(view, tc.query, limit); !slices.Equal(got, wantCands) {
					t.Fatalf("view of three layers gathered %q candidates\n  %v\nwant the fresh index's\n  %v", tc.query, got, wantCands)
				}
			})
		}
	}
}

// candidateLanes lists each gathered candidate with the lane it entered by:
// "text" for a full-text hit, "fill" for one the substring fill added.
func candidateLanes(e *Engine, query string, limit int, opts QueryOptions) []string {
	var out []string
	for _, c := range e.GatherSymbolCandidates(query, limit, opts, nil) {
		lane := "text"
		if c.TextRank < 0 {
			lane = "fill"
		}
		out = append(out, c.Node.ID+"@"+lane)
	}
	return out
}

// A request narrowed to one repository must not lose that repository's
// full-text hits to an exact-name hit of another repository's layer: an
// out-of-scope exact hit never stands in for the scoped answer.
func TestLayeredViewSearchKeepsScopedHitsBesideAnotherRepositorysExactName(t *testing.T) {
	base := []layeredSymbol{
		{"beta/b1.go", "BetaWidget", "beta widget", 3},
		{"beta/b2.go", "WidgetPool", "widget pool", 3},
		{"alpha/a0.go", "Other", "other", 3},
	}
	commits := []layeredCommit{{symbols: []layeredSymbol{{"alpha/a1.go", "Widget", "widget", 3}}}}
	view := newLayeredViewEngine(t, base, commits)
	fresh := newFreshEngine(t, layeredFinalTree(base, commits))
	opts := QueryOptions{RepoAllow: map[string]bool{"beta": true}}

	want := candidateLanes(fresh, "Widget", 10, opts)
	if len(want) == 0 || !strings.HasSuffix(want[0], "@text") {
		t.Fatalf("the fresh index gave no scoped full-text hit: %v", want)
	}
	if got := candidateLanes(view, "Widget", 10, opts); !slices.Equal(got, want) {
		t.Fatalf("scoped view candidates = %v, want the fresh index's %v", got, want)
	}
}

// scopeRecordingBackend counts the hits a layer's batch search returns that
// belong to another repository than the one asked for.
type scopeRecordingBackend struct {
	*search.SymbolSearcherBackend
	repo    string
	limits  []int
	foreign int
}

func (b *scopeRecordingBackend) SearchViewBatchContextErr(ctx context.Context, query string, repoAllow []string, peers []search.Backend, limit int) ([][]search.SearchResult, bool, error) {
	return b.SearchViewBatchExactFirstErr(ctx, query, repoAllow, peers, limit, nil)
}

func (b *scopeRecordingBackend) SearchViewBatchExactFirstErr(ctx context.Context, query string, repoAllow []string, peers []search.Backend, limit int, settled func([][]search.SearchResult) bool) ([][]search.SearchResult, bool, error) {
	inner := make([]search.Backend, len(peers))
	for i, peer := range peers {
		inner[i] = peer.(*scopeRecordingBackend).SymbolSearcherBackend
	}
	out, handled, err := b.SymbolSearcherBackend.SearchViewBatchExactFirstErr(ctx, query, repoAllow, inner, limit, settled)
	b.limits = append(b.limits, limit)
	for _, hits := range out {
		for _, hit := range hits {
			if !strings.HasPrefix(hit.ID, b.repo+"/") {
				b.foreign++
			}
		}
	}
	return out, handled, err
}

// The layers are searched under the request's repositories. A layer full of
// another repository's stronger hits must not fill the page, or the search
// stops or reads deeper for hits it then throws away.
func TestLayeredViewSearchesTheLayersInTheRequestsRepositories(t *testing.T) {
	base := []layeredSymbol{{"beta/b1.go", "BetaWidget", "beta widget", 3}}
	commit := layeredCommit{symbols: []layeredSymbol{
		{"beta/b2.go", "WidgetPool", "widget pool of the beta repository", 3},
	}}
	for i := range 60 {
		commit.symbols = append(commit.symbols, layeredSymbol{fmt.Sprintf("alpha/a%02d.go", i), fmt.Sprintf("WidgetAlpha%02d", i), "widget widget", 3})
	}
	view := newLayeredViewEngine(t, base, []layeredCommit{commit})
	layer := view.viewLayers[0]
	recorder := &scopeRecordingBackend{SymbolSearcherBackend: layer.Search.(*search.SymbolSearcherBackend), repo: "beta"}
	view.viewLayers = []ViewLayerSource{{Search: recorder, Layer: layer.Layer}}
	fresh := newFreshEngine(t, layeredFinalTree(base, []layeredCommit{commit}))
	opts := QueryOptions{RepoAllow: map[string]bool{"beta": true}}

	want := candidateLanes(fresh, "widget", 5, opts)
	if got := candidateLanes(view, "widget", 5, opts); !slices.Equal(got, want) {
		t.Fatalf("scoped view candidates = %v, want the fresh index's %v", got, want)
	}
	if recorder.foreign != 0 || len(recorder.limits) != 1 {
		t.Fatalf("the layer returned %d hits of another repository in %d reads, want none in one", recorder.foreign, len(recorder.limits))
	}
}

// An exact name in one of the request's repositories answers alone, as it does
// in a fresh index of the same tree.
func TestLayeredViewSearchAppliesTheExactRuleInTheRequestsRepositories(t *testing.T) {
	base := []layeredSymbol{
		{"beta/b1.go", "BetaWidget", "beta widget", 3},
		{"alpha/a0.go", "WidgetOther", "widget other", 3},
	}
	commits := []layeredCommit{{symbols: []layeredSymbol{{"beta/b2.go", "Widget", "widget", 3}}}}
	view := newLayeredViewEngine(t, base, commits)
	fresh := newFreshEngine(t, layeredFinalTree(base, commits))
	opts := QueryOptions{RepoAllow: map[string]bool{"beta": true}}

	want := candidateLanes(fresh, "Widget", 10, opts)
	if got := candidateLanes(view, "Widget", 10, opts); !slices.Equal(got, want) {
		t.Fatalf("scoped view candidates = %v, want the fresh index's %v", got, want)
	}
}

// If a base corpus was searched unscoped while generations were narrowed to
// repoAllow, an out-of-scope exact hit from the base must not wipe out in-scope
// full-text hits from the layers.
func TestLayeredViewSearchBaseUnscopedProtectsLayerHitsFromOutOfScopeExactHit(t *testing.T) {
	base := []layeredSymbol{
		{"alpha/a1.go", "Widget", "widget", 3},
	}
	commits := []layeredCommit{{symbols: []layeredSymbol{
		{"beta/b1.go", "BetaWidget", "beta widget", 3},
	}}}
	view := newLayeredViewEngine(t, base, commits)

	unscopedBase := []search.SearchResult{{ID: "alpha/a1.go::Widget", Score: graph.SymbolExactNameScore}}
	got, err := view.viewTextCandidatesContextErr(
		context.Background(),
		"Widget",
		10,
		unscopedBase,
		nil,
		viewTextScope{repoAllow: []string{"beta"}, baseUnscoped: true},
	)
	if err != nil {
		t.Fatalf("viewTextCandidatesContextErr: %v", err)
	}
	var ids []string
	for _, h := range got {
		ids = append(ids, h.ID)
	}
	if !slices.Contains(ids, "beta/b1.go::BetaWidget") {
		t.Fatalf("layer hit dropped when base was unscoped: %v", ids)
	}
}

// A commit that deletes or renames away every symbol whose name is the query
// leaves no exact answer in the composed tree. The base (or an earlier layer)
// still short circuits on the masked exact symbol, so the view must fall
// through to the full-text tier and answer as a fresh index does. When at
// least one exact hit survives, the exact-name tier stays.
func TestLayeredViewSearchFallsThroughToFullTextWhenADeletedExactNameIsMasked(t *testing.T) {
	cases := []struct {
		name      string
		base      []layeredSymbol
		commits   []layeredCommit
		query     string
		limit     int
		wantExact bool
	}{
		{
			name:    "deleted exact name",
			base:    append(slices.Clone(layeredBase), layeredSymbol{"repo/k2.go", "config_loader", "config loader", 3}),
			commits: []layeredCommit{{deleted: []string{"repo/k.go", "repo/k2.go"}}},
			query:   "config_loader",
			limit:   20,
		},
		{
			name: "renamed sole exact name merges base and layer full-text hits",
			base: slices.Clone(layeredBase),
			commits: []layeredCommit{{
				symbols: []layeredSymbol{
					{"repo/k_renamed.go", "ConfigSettings", "config settings", 3},
				},
				deleted: []string{"repo/k.go"},
			}},
			query: "Config",
			limit: 20,
		},
		{
			name: "partial masking keeps exact-name tier",
			base: append(slices.Clone(layeredBase), layeredSymbol{"repo/k2.go", "Config", "config", 3}),
			commits: []layeredCommit{{
				deleted: []string{"repo/k.go"},
			}},
			query:     "Config",
			limit:     20,
			wantExact: true,
		},
		{
			name: "exact name added then deleted switches layer to full-text and refills",
			base: []layeredSymbol{
				{"repo/a.go", "WidgetAlpha", "widget alpha", 3},
				{"repo/b.go", "WidgetBeta", "widget beta", 3},
			},
			commits: []layeredCommit{
				{symbols: []layeredSymbol{
					{"repo/w.go", "Widget", "widget", 3},
					{"repo/w1.go", "WidgetOne", "widget one", 3},
					{"repo/w2.go", "WidgetTwo", "widget two", 3},
				}},
				{deleted: []string{"repo/w.go", "repo/w1.go"}},
			},
			query: "Widget",
			limit: 2,
		},
		{
			name: "base whose first full-text page is masked refills after fallthrough",
			base: []layeredSymbol{
				{"repo/k.go", "Config", "config", 3},
				{"repo/m1.go", "ConfigOne", "config", 3},
				{"repo/m2.go", "ConfigTwo", "config", 3},
				{"repo/v1.go", "ConfigVisibleOne", "config visible", 3},
				{"repo/v2.go", "ConfigVisibleTwo", "config visible", 3},
			},
			commits: []layeredCommit{{
				deleted: []string{"repo/k.go", "repo/m1.go", "repo/m2.go"},
			}},
			query: "Config",
			limit: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := append(slices.Clone(tc.base), layeredFiller()...)
			view := newLayeredViewEngine(t, base, tc.commits)
			fresh := newFreshEngine(t, layeredFinalTree(base, tc.commits))

			want := searchNodeIDs(fresh, tc.query, tc.limit)
			if len(want) == 0 {
				t.Fatalf("the fresh index answered nothing for %q", tc.query)
			}
			if got := searchNodeIDs(view, tc.query, tc.limit); !slices.Equal(got, want) {
				t.Fatalf("view symbol hits = %v, want the fresh index's %v", got, want)
			}
			wantCands := candidateLanes(fresh, tc.query, tc.limit, QueryOptions{})
			gotCands := candidateLanes(view, tc.query, tc.limit, QueryOptions{})
			if !slices.Equal(gotCands, wantCands) {
				t.Fatalf("view candidates = %v, want the fresh index's %v", gotCands, wantCands)
			}
			if tc.wantExact && (len(gotCands) == 0 || !strings.HasSuffix(gotCands[0], "@text") || len(gotCands) != len(wantCands)) {
				t.Fatalf("expected surviving exact hit only, got %v", gotCands)
			}
		})
	}
}

func TestFullTextTierRespectsRepoAllow(t *testing.T) {
	store := openLayeredStore(t, "scoped_ft.sqlite")
	layeredIndex(t, store, []layeredSymbol{
		{"alpha/a1.go", "Widget", "widget", 3},
		{"alpha/a2.go", "WidgetAlpha", "widget alpha", 3},
		{"beta/b1.go", "WidgetBeta", "widget beta", 3},
		{"beta/b2.go", "BetaWidget", "beta widget", 3},
	})
	backend := search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(store), search.NewVector(8), nil))
	results, handled, err := backend.SearchFullTextContextErr(context.Background(), "Widget", []string{"beta"}, 10)
	if err != nil {
		t.Fatalf("SearchFullTextContextErr: %v", err)
	}
	if !handled {
		t.Fatalf("expected full-text tier to be handled")
	}
	if len(results) == 0 {
		t.Fatalf("expected scoped full-text hits for beta")
	}
	for _, r := range results {
		if !strings.HasPrefix(r.ID, "beta/") {
			t.Fatalf("out-of-scope hit leaked into repo-scoped full-text tier: %s", r.ID)
		}
	}
}

// A mask the stack does not carry, such as an editor buffer over the view,
// hides a hit only when candidates are materialised. The exact-name rule must
// not treat an exact hit that mask hides as the view's answer and throw the
// layers' full-text hits away.
func TestLayeredViewSearchExactRuleSeesOnlyMasksTheStackCarries(t *testing.T) {
	base := append(slices.Clone(layeredBase), layeredFiller()...)
	view := newLayeredViewEngine(t, base, layeredCommits)
	buffer := graph.NewOverlayLayer()
	buffer.MarkFile("repo/k.go", true)
	edited := view.WithLayers(append(slices.Clone(view.layers), buffer))

	for _, c := range candidateLanes(edited, "Config", 20, QueryOptions{}) {
		if strings.HasPrefix(c, "repo/j.go::ConfigLoaderV2@") {
			if strings.HasSuffix(c, "@fill") {
				t.Fatalf("the layer's full-text hit was dropped for an exact hit the buffer hides: %s", c)
			}
			return
		}
	}
	t.Fatalf("the layer's symbol is missing from the candidates")
}

// A stack holding a corpus that scores on its own scale, such as a pending
// edit's name corpus, merges the store-backed corpora by score and rank-merges
// the pending corpus against that list: its scores say nothing next to the
// table's.
func TestLayeredViewSearchRankMergesAPendingNameCorpusAgainstStoreLayers(t *testing.T) {
	base := append(slices.Clone(layeredBase), layeredFiller()...)
	view := newLayeredViewEngine(t, base, layeredCommits)
	pending := &contextPlainBackend{results: []search.SearchResult{{ID: "repo/p.go::Pending", Score: 3}}}
	mixed := view.WithViewLayers(view.g, append(slices.Clone(view.viewLayers), ViewLayerSource{Search: pending}))

	first := []search.SearchResult{{ID: "repo/zz1.go::First", Score: 90}, {ID: "repo/zz2.go::Second", Score: 80}}
	pos := make(map[string]int)
	for i, hit := range mixed.viewTextCandidatesContext(context.Background(), "config loader", 20, first, nil) {
		pos[hit.ID] = i
	}
	second, ok := pos["repo/zz2.go::Second"]
	if !ok || pos["repo/p.go::Pending"] > second {
		t.Fatalf("a rank-zero hit of the pending corpus came after the base's rank-one hit: %v", pos)
	}
	if got := view.viewTextCandidatesContext(context.Background(), "config loader", 20, first, nil); len(got) < 2 || got[1].ID != "repo/zz2.go::Second" {
		t.Fatalf("without the pending corpus the stack should merge by score: %v", got)
	}
}

// An unpublished edit's name corpus scores on its own scale, but it must not
// turn the score merge off for the store-backed generations beside it: the
// store part of a view with two commit layers and a pending projection still
// answers in the fresh index's order, with only the pending hits interleaved by
// rank.
func TestLayeredViewSearchMergesStoreLayersByScoreBesideAPendingProjection(t *testing.T) {
	base := append(slices.Clone(layeredBase), layeredFiller()...)
	view := newLayeredViewEngine(t, base, layeredCommits)
	fresh := newFreshEngine(t, layeredFinalTree(base, layeredCommits))
	const pendingID = "repo/pending.go::PendingEdit"
	pending := &contextPlainBackend{results: []search.SearchResult{{ID: pendingID, Score: 500}}}
	mixed := view.WithViewLayers(view.g, append(slices.Clone(view.viewLayers), ViewLayerSource{Search: pending}))

	const query = "config loader"
	for _, limit := range []int{3, 5, 20} {
		wantHits := fresh.viewTextCandidatesContext(context.Background(), query, limit, fresh.getSearch().Search(query, limit), nil)
		want := make([]string, 0, len(wantHits))
		for _, hit := range wantHits {
			want = append(want, hit.ID)
		}
		if len(want) < 2 {
			t.Fatalf("the fresh index answered %q with too few hits: %v", query, want)
		}

		gotHits := mixed.viewTextCandidatesContext(context.Background(), query, limit, view.getSearch().Search(query, limit), nil)
		gotStore := make([]string, 0, len(gotHits))
		pendingSeen := false
		for _, hit := range gotHits {
			if hit.ID == pendingID {
				pendingSeen = true
				continue
			}
			gotStore = append(gotStore, hit.ID)
		}
		if !pendingSeen {
			t.Fatalf("limit %d: the pending projection is missing from %v", limit, gotHits)
		}
		wantStore := want[:min(len(want), limit-1)]
		if len(gotStore) > len(wantStore) {
			gotStore = gotStore[:len(wantStore)]
		}
		if !slices.Equal(gotStore, wantStore) {
			t.Fatalf("limit %d: store part of the view = %v, want the fresh index's order %v", limit, gotStore, wantStore)
		}
	}
}

// When the base's hits come from an unscored lane (baseUnscored), the
// store-backed commit layers still merge by score while the base is
// rank-merged against them.
func TestLayeredViewSearchWithUnscoredBaseScoreMergesLayersAndRankMergesBase(t *testing.T) {
	base := append(slices.Clone(layeredBase), layeredFiller()...)
	view := newLayeredViewEngine(t, base, layeredCommits)
	fresh := newFreshEngine(t, layeredFinalTree(base, layeredCommits))

	const query = "config loader"
	unscoredBase := []search.SearchResult{
		{ID: "repo/unscored1.go::UnscoredFirst", Score: 0.01},
		{ID: "repo/unscored2.go::UnscoredSecond", Score: 0.005},
	}
	got, err := view.viewTextCandidatesContextErr(context.Background(), query, 10, unscoredBase, nil, viewTextScope{baseUnscored: true})
	if err != nil {
		t.Fatalf("viewTextCandidatesContextErr: %v", err)
	}
	if len(got) < 3 {
		t.Fatalf("expected unscored base and score-merged layer hits, got %v", got)
	}
	pos := make(map[string]int, len(got))
	for i, h := range got {
		pos[h.ID] = i
	}
	firstPos, ok := pos["repo/unscored1.go::UnscoredFirst"]
	if !ok || firstPos > 1 {
		t.Fatalf("expected unscored base rank-0 hit in top rank pair (tie-broken by ID), got %v", got)
	}
	if secondPos, ok := pos["repo/unscored2.go::UnscoredSecond"]; !ok || secondPos <= firstPos {
		t.Fatalf("expected unscored base rank-1 hit after rank-0 hit, got %v", got)
	}
	var layerIDs []string
	for _, h := range got {
		if h.ID == "repo/unscored1.go::UnscoredFirst" || h.ID == "repo/unscored2.go::UnscoredSecond" {
			continue
		}
		layerIDs = append(layerIDs, h.ID)
	}
	if len(layerIDs) < 2 {
		t.Fatalf("expected score-merged layer hits beside unscored base, got %v", got)
	}
	// Verify layer hits are in the same relative order as the score-only view.
	wantAll := fresh.viewTextCandidatesContext(context.Background(), query, 20, fresh.getSearch().Search(query, 20), nil)
	wantPos := make(map[string]int, len(wantAll))
	for i, h := range wantAll {
		wantPos[h.ID] = i
	}
	for i := 1; i < len(layerIDs); i++ {
		if p0, ok0 := wantPos[layerIDs[i-1]]; ok0 {
			if p1, ok1 := wantPos[layerIDs[i]]; ok1 && p0 > p1 {
				t.Fatalf("layer hits out of score order (%s before %s): %v", layerIDs[i-1], layerIDs[i], layerIDs)
			}
		}
	}
}

// With a pending corpus present, the completeness floor still comes from the
// score-merged store corpora, so a mostly masked base page must still refill.
func TestLayeredViewSearchReadsPastAMaskedBasePageWithAPendingCorpus(t *testing.T) {
	stack := newViewStack(t)
	e := stack.viewEngine()
	pending := &contextPlainBackend{results: []search.SearchResult{{ID: "repo/p.go::Pending", Score: 999}}}
	mixed := e.WithViewLayers(e.g, append(slices.Clone(e.viewLayers), ViewLayerSource{Search: pending}))

	base := []search.SearchResult{
		{ID: viewOldID, Score: 9},
		{ID: viewDoomedID, Score: 8},
		{ID: viewStayerID, Score: 7},
		{ID: "repo/other.go::Other", Score: 6},
	}
	var widths []int
	refill := func(limit int) []search.SearchResult {
		widths = append(widths, limit)
		return base[:min(limit, len(base))]
	}

	got := mixed.viewTextCandidatesContext(context.Background(), viewProseQuery, 2, base[:2], refill)
	ids := make([]string, 0, len(got))
	for _, hit := range got {
		ids = append(ids, hit.ID)
	}
	if !slices.Contains(ids, viewStayerID) {
		t.Fatalf("candidates = %v, want the base's stronger visible hit %s after refill", ids, viewStayerID)
	}
	if !slices.Equal(widths, []int{4}) {
		t.Fatalf("base refill widths = %v, want [4]", widths)
	}
}

// A full merged page is not final while a corpus whose page was mostly masked
// could still hold stronger hits below it: the base's next visible hits
// outscore everything the layers returned, so they must be read before the
// page is cut.
func TestLayeredViewSearchReadsPastAMaskedBasePage(t *testing.T) {
	stack := newViewStack(t)
	e := stack.viewEngine()

	base := []search.SearchResult{
		{ID: viewOldID, Score: 9},
		{ID: viewDoomedID, Score: 8},
		{ID: viewStayerID, Score: 7},
		{ID: "repo/other.go::Other", Score: 6},
	}
	var widths []int
	refill := func(limit int) []search.SearchResult {
		widths = append(widths, limit)
		return base[:min(limit, len(base))]
	}

	got := e.viewTextCandidatesContext(context.Background(), viewProseQuery, 2, base[:2], refill)
	ids := make([]string, 0, len(got))
	for _, hit := range got {
		ids = append(ids, hit.ID)
	}
	if want := []string{viewStayerID, "repo/other.go::Other"}; !slices.Equal(ids, want) {
		t.Fatalf("candidates = %v, want the base's stronger visible hits %v", ids, want)
	}
	if !slices.Equal(widths, []int{4}) {
		t.Fatalf("base refill widths = %v, want [4]", widths)
	}
}

// A request narrowed to one repository falls through to the full-text tier in
// that repository only. The commit deletes the only exact name, so the view
// re-reads the full-text tier; another repository's stronger hits must not take
// the page's slots and leave it short of a fresh scoped index's answer.
func TestLayeredViewSearchFallsThroughToFullTextInTheRequestsRepositories(t *testing.T) {
	base := []layeredSymbol{
		{"alpha/k.go", "Config", "config", 3},
		{"alpha/c1.go", "ConfigOne", "config one of the alpha repository", 3},
		{"alpha/c2.go", "ConfigTwo", "config two of the alpha repository", 3},
		{"alpha/c3.go", "ConfigThree", "config three of the alpha repository", 3},
	}
	for i := range 40 {
		base = append(base, layeredSymbol{fmt.Sprintf("beta/b%02d.go", i), fmt.Sprintf("ConfigBeta%02d", i), "config", 3})
	}
	commits := []layeredCommit{{deleted: []string{"alpha/k.go"}}}
	view := newLayeredViewEngine(t, base, commits)
	fresh := newFreshEngine(t, layeredFinalTree(base, commits))
	opts := QueryOptions{RepoAllow: map[string]bool{"alpha": true}}

	for _, limit := range []int{2, 3} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			want := candidateLanes(fresh, "Config", limit, opts)
			if len(want) < limit {
				t.Fatalf("the fresh scoped index answered %v, want at least %d hits", want, limit)
			}
			if got := candidateLanes(view, "Config", limit, opts); !slices.Equal(got, want) {
				t.Fatalf("scoped view candidates = %v, want the fresh index's %v", got, want)
			}
		})
	}
}

// fullTextRead is one batch search: the generations ranked by full text and
// how many hits each was asked for.
type fullTextRead struct {
	generations int
	limit       int
}

// countingSearchStore records the batch searches that rank generations by full
// text. The exact-name tier read on its own is not one of them.
type countingSearchStore struct {
	*store_sqlite.Store
	reads *[]fullTextRead
}

func (s countingSearchStore) SharesSymbolSearchCore(other any) bool {
	if peer, ok := other.(countingSearchStore); ok {
		other = peer.Store
	}
	return s.Store.SharesSymbolSearchCore(other)
}

func (s countingSearchStore) SearchSymbolsViewGenerationsRepoScopedContext(ctx context.Context, query string, repos []string, gens []int64, limit int) (map[int64][]graph.SymbolHit, error) {
	*s.reads = append(*s.reads, fullTextRead{len(gens), limit})
	return s.Store.SearchSymbolsViewGenerationsRepoScopedContext(ctx, query, repos, gens, limit)
}

// newCountedLayeredViewEngine is newLayeredViewEngine with the full-text reads
// of its layers recorded.
func newCountedLayeredViewEngine(t testing.TB, base []layeredSymbol, commits []layeredCommit) (*Engine, *[]fullTextRead) {
	t.Helper()
	reads := new([]fullTextRead)
	return newLayeredViewEngineOver(t, base, commits, func(s *store_sqlite.Store) graph.SymbolSearcher {
		return countingSearchStore{s, reads}
	}), reads
}

// A visible symbol of the queried name answers for the whole view, so no layer
// is ranked by full text, however many there are. Without a visible one every
// layer is.
func TestLayeredViewSearchRanksNoLayerForAnExactName(t *testing.T) {
	widget := layeredSymbol{"repo/w.go", "Widget", "widget", 3}
	pool := layeredCommit{symbols: []layeredSymbol{{"repo/p.go", "WidgetPool", "widget pool", 3}}}
	cache := layeredCommit{symbols: []layeredSymbol{{"repo/q.go", "WidgetCache", "widget cache", 3}}}
	cases := []struct {
		name    string
		base    []layeredSymbol
		commits []layeredCommit
		reads   []fullTextRead
	}{
		{"in the base", []layeredSymbol{widget}, []layeredCommit{pool, cache}, nil},
		{"in one layer", nil, []layeredCommit{pool, {symbols: []layeredSymbol{widget}}, cache}, nil},
		{"removed by a layer", []layeredSymbol{widget}, []layeredCommit{pool, {symbols: cache.symbols, deleted: []string{widget.file}}}, []fullTextRead{{2, 20}}},
		{"nowhere", nil, []layeredCommit{pool, cache}, []fullTextRead{{2, 20}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := append(slices.Clone(tc.base), layeredFiller()...)
			view, reads := newCountedLayeredViewEngine(t, base, tc.commits)
			hits := viewBaseTextRefillContext(context.Background(), view.getSearch(), "Widget", nil)(20)
			got := view.viewTextCandidatesContext(context.Background(), "Widget", 20, hits, nil)
			if len(got) == 0 {
				t.Fatal("the view answered nothing")
			}
			if exact := got[0].ID == widget.id() && len(got) == 1; exact != (tc.reads == nil) {
				t.Fatalf("candidates = %v", got)
			}
			if !slices.Equal(*reads, tc.reads) {
				t.Fatalf("full-text reads of the layers = %v, want %v", *reads, tc.reads)
			}

			fresh := newFreshEngine(t, layeredFinalTree(base, tc.commits))
			want := candidateLanes(fresh, "Widget", 20, QueryOptions{})
			if got := candidateLanes(view, "Widget", 20, QueryOptions{}); !slices.Equal(got, want) {
				t.Fatalf("view candidates = %v, want the fresh index's %v", got, want)
			}
		})
	}
}

// When masking empties the base's first page, only the base is read deeper: the
// layer's page is full too, but its last hit is the page's lowest entry, so
// nothing below it can enter the page.
func TestLayeredViewSearchReadsOnlyTheMaskedSourceDeeper(t *testing.T) {
	commits := []layeredCommit{{symbols: []layeredSymbol{
		{"repo/m1.go", "WidgetPool", "widget thing pool", 3},
		{"repo/m2.go", "WidgetCache", "widget thing cache", 3},
		{"repo/m3.go", "WidgetStore", "widget thing store", 3},
		{"repo/m4.go", "WidgetQueue", "widget thing queue", 3},
	}}}
	view, reads := newCountedLayeredViewEngine(t, layeredFiller(), commits)

	// The base's hits outscore any of the layer's; the layer replaces the files
	// of the first two.
	base := []search.SearchResult{
		{ID: "repo/m1.go::OldPool", Score: 90000},
		{ID: "repo/m2.go::OldCache", Score: 80000},
		{ID: "repo/fill01.go::Filler01", Score: 70000},
		{ID: "repo/fill02.go::Filler02", Score: 60000},
	}
	var widths []int
	refill := func(limit int) []search.SearchResult {
		widths = append(widths, limit)
		return base[:min(limit, len(base))]
	}
	got := view.viewTextCandidatesContext(context.Background(), "widget thing", 2, base[:2], refill)
	var ids []string
	for _, hit := range got {
		ids = append(ids, hit.ID)
	}
	if want := []string{base[2].ID, base[3].ID}; !slices.Equal(ids, want) {
		t.Fatalf("candidates = %v, want the base's visible hits %v", ids, want)
	}
	if !slices.Equal(widths, []int{4}) {
		t.Fatalf("base refill widths = %v, want [4]", widths)
	}
	if want := []fullTextRead{{1, 2}}; !slices.Equal(*reads, want) {
		t.Fatalf("full-text reads of the layer = %v, want only the first page %v", *reads, want)
	}
}
