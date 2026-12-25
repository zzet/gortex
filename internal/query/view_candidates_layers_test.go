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
		layers = append(layers, ViewLayerSource{Search: search.NewSymbolSearcherBackend(published), Layer: layer})
		below = generationID
	}

	// The indexed corpus is wrapped as the indexer wraps it, so the view's
	// score merge has to see through both wrappers to the store.
	e := NewEngine(store)
	e.SetSearch(search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(store), search.NewVector(8), nil)))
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

	// The exact-name query stops at limits where the substring fill takes
	// every match: below that, the composed reader fills from the layers
	// before the base, which is a separate lane from the full-text merge and
	// is left to a follow-up. The scores of both stores are bm25 over tables
	// of different sizes, so equality also rests on this fixture's statistics
	// agreeing on every comparison.
	cases := []struct {
		name, query string
		limits      []int
	}{
		{"exact name", "Config", []int{5, 20}},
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
// full-text hits to an exact-name hit of another repository's layer: the
// layers are searched unscoped, and the store's own exact-name step never lets
// an out-of-scope exact hit stand in for the scoped answer.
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

// A stack holding a corpus that scores on its own scale, a pending edit's name
// corpus, keeps the rank-position merge: its scores say nothing next to the
// table's.
func TestLayeredViewSearchWithAPendingNameCorpusKeepsTheRankMerge(t *testing.T) {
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
