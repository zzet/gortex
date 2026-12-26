package reach

import (
	"context"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

type impactBatchStore struct {
	*graph.Graph
	scanned int
}

func (s *impactBatchStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	batch, err := s.Graph.ReadImpactEdges(ctx, ids, q)
	s.scanned += batch.Scanned
	return batch, err
}

func TestLookupBatchSharesScanAcrossTypeSeeds(t *testing.T) {
	store := &impactBatchStore{Graph: graph.New()}
	ids := []string{"Policy", "State"}
	for _, id := range ids {
		store.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindType})
		store.AddNode(&graph.Node{ID: id + "User", Kind: graph.KindFunction})
		store.AddEdge(&graph.Edge{From: id + "User", To: id, Kind: graph.EdgeReferences, Confidence: 1})
	}
	// Both closures fit individually. Their union crosses one seed’s scan
	// allowance before the third-level test caller.
	for i := range maxLookupEdges {
		store.AddEdge(&graph.Edge{From: "local" + strconv.Itoa(i), To: ids[i%2] + "User", Kind: graph.EdgeMemberOf})
	}
	store.AddNode(&graph.Node{ID: "middle", Kind: graph.KindFunction})
	store.AddNode(&graph.Node{ID: "test", Kind: graph.KindFunction, FilePath: "policy_test.go"})
	store.AddEdge(&graph.Edge{From: "middle", To: "PolicyUser", Kind: graph.EdgeCalls, Confidence: 1})
	store.AddEdge(&graph.Edge{From: "test", To: "middle", Kind: graph.EdgeCalls, Confidence: 1})
	check := func(wantScanned int) {
		t.Helper()
		store.scanned = 0
		d1, d2, d3, hit, status := LookupBatchContext(t.Context(), store, ids)
		if !hit || status.Incomplete() || store.scanned != wantScanned ||
			joinIDs(d1) != "PolicyUser,StateUser" || joinIDs(d2) != "middle" || joinIDs(d3) != "test" {
			t.Fatalf("tiers=%v %v %v hit=%v status=%+v scanned=%d, want %d", d1, d2, d3, hit, status, store.scanned, wantScanned)
		}
	}
	check(maxLookupEdges + 4)
	BuildIndex(store)
	check(0)
	InvalidateIndex()
	check(maxLookupEdges + 4)
}

func TestLookupBatchScanCountsDistinctSeedsAndStopsAtCap(t *testing.T) {
	store := &impactBatchStore{Graph: graph.New()}
	store.AddNode(&graph.Node{ID: "user", Kind: graph.KindFunction})
	seeds := make([]string, 11)
	for i := range seeds {
		seeds[i] = "type" + strconv.Itoa(i)
		store.AddNode(&graph.Node{ID: seeds[i], Kind: graph.KindType})
		store.AddEdge(&graph.Edge{From: "user", To: seeds[i], Kind: graph.EdgeReferences, Confidence: 1})
	}
	for i := range maxBatchLookupEdges {
		store.AddEdge(&graph.Edge{From: "member" + strconv.Itoa(i), To: "user", Kind: graph.EdgeMemberOf})
	}
	for _, tc := range []struct {
		ids  []string
		want int
	}{
		{[]string{seeds[0], seeds[0]}, 5_000},
		{[]string{seeds[0], seeds[1], seeds[0]}, 10_000},
		{seeds, 50_000},
	} {
		store.scanned = 0
		d1, _, _, hit, status := LookupBatchContext(t.Context(), store, tc.ids)
		if !hit || !status.Truncated || store.scanned != tc.want || joinIDs(d1) != "user" {
			t.Fatalf("seeds=%v d1=%v hit=%v status=%+v scanned=%d, want %d", tc.ids, d1, hit, status, store.scanned, tc.want)
		}
	}
}

func TestReadSeedEdgesReservesVisibleTypeUsers(t *testing.T) {
	store := openSeedAndCaller(t)
	var edges []*graph.Edge
	for i := range 128 {
		edges = append(edges, &graph.Edge{From: "busy" + strconv.Itoa(i), To: "a", Kind: graph.EdgeCalls})
	}
	for i := range 30 {
		edges = append(edges, &graph.Edge{From: "member" + strconv.Itoa(i), To: "b", Kind: graph.EdgeMemberOf})
	}
	for i := range 12 {
		edges = append(edges, &graph.Edge{From: "user" + strconv.Itoa(i), To: "b", Kind: graph.EdgeReferences})
	}
	store.AddBatch([]*graph.Node{{ID: "a", Kind: graph.KindFunction}, {ID: "b", Kind: graph.KindType}}, edges)
	selected := maskedImpactReader{store, func(e *graph.Edge) bool { return e.From != "user0" }}
	batch, err := readSeedEdges(t.Context(), selected, []string{"a", "b"}, 128)
	if err != nil || !batch.Truncated || batch.Scanned > 128 || len(batch.Rows["b"]) != 8 {
		t.Fatalf("quiet type: got %d uses, scanned=%d truncated=%v err=%v", len(batch.Rows["b"]), batch.Scanned, batch.Truncated, err)
	}
	for _, edge := range batch.Rows["b"] {
		if edge.Kind != graph.EdgeReferences || edge.From == "user0" {
			t.Fatalf("unexpected type user: %+v", edge)
		}
	}
}

type maskedImpactReader struct {
	graph.Reader
	keep func(*graph.Edge) bool
}

func (r maskedImpactReader) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	q.WithMeta = true
	return graph.ReadImpactEdges(ctx, r.Reader, ids, q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
		out := rows[:0]
		for _, edge := range rows {
			if r.keep(edge) {
				out = append(out, edge)
			}
		}
		return out, ctx.Err()
	}))
}

func TestLookupSelectedContextKeepingEveryEdgeMatchesLookupContext(t *testing.T) {
	g, ids := newCallChain(t, 5)
	want1, want2, want3, wantHit, wantStatus := LookupContext(t.Context(), g, ids[4])
	d1, d2, d3, hit, status := LookupSelectedContext(t.Context(), g, []string{ids[4]}, g)
	if hit != wantHit || status.Incomplete() || wantStatus.Incomplete() {
		t.Fatalf("hit=%v status=%+v, want hit=%v status=%+v", hit, status, wantHit, wantStatus)
	}
	for i, pair := range [][2][]Entry{{d1, want1}, {d2, want2}, {d3, want3}} {
		if got, want := joinIDs(pair[0]), joinIDs(pair[1]); got != want {
			t.Fatalf("d%d = %q, want %q", i+1, got, want)
		}
	}
}

func TestLookupSelectedContextStopsAtHiddenEdges(t *testing.T) {
	g, ids := newCallChain(t, 5)
	// fn-2 -> fn-3 is hidden, so nothing past fn-3 reaches the seed.
	selected := maskedImpactReader{g, func(e *graph.Edge) bool { return e.From != ids[2] }}
	d1, d2, d3, hit, status := LookupSelectedContext(t.Context(), g, []string{ids[4]}, selected)
	if !hit || status.Incomplete() {
		t.Fatalf("hit=%v status=%+v, want an exact hit", hit, status)
	}
	if got := joinIDs(d1); got != ids[3] {
		t.Fatalf("d1 = %q, want %q", got, ids[3])
	}
	if len(d2)+len(d3) != 0 {
		t.Fatalf("d2=%v d3=%v, want nothing past the hidden edge", d2, d3)
	}
}

// A published record was built over every edge, hidden ones included, so a
// filtered lookup recomputes even when a current record is stamped.
func TestLookupSelectedContextNeverReadsAPublishedRecord(t *testing.T) {
	g, ids := newCallChain(t, 3)
	seed := g.GetNode(ids[2])
	if seed == nil {
		t.Fatal("seed node missing")
	}
	// A current, complete record that claims no callers at all.
	published := *seed
	published.Meta = map[string]any{
		MetaReachBuild:     BuildCounter(),
		MetaReachEpoch:     reachProcessEpoch,
		MetaReachComplete:  true,
		MetaReachTruncated: false,
	}
	g.AddNode(&published)

	cached1, cached2, _, hit, _ := LookupContext(t.Context(), g, ids[2])
	if !hit || len(cached1)+len(cached2) != 0 {
		t.Fatalf("control: LookupContext d1=%v d2=%v hit=%v, want the published empty record", cached1, cached2, hit)
	}
	d1, d2, _, hit, status := LookupSelectedContext(t.Context(), g, []string{ids[2]}, g)
	if !hit || status.Incomplete() {
		t.Fatalf("hit=%v status=%+v, want an exact hit", hit, status)
	}
	if got := joinIDs(d1); got != ids[1] {
		t.Fatalf("d1 = %q, want %q; the published record was read", got, ids[1])
	}
	if got := joinIDs(d2); got != ids[0] {
		t.Fatalf("d2 = %q, want %q", got, ids[0])
	}
}

func TestLookupSelectedContextRequiresVisibleTypeAndOwnership(t *testing.T) {
	store := openSeedAndCaller(t)
	store.AddBatch([]*graph.Node{
		{ID: "T", Name: "T", Kind: graph.KindType, FilePath: "type.go"},
		{ID: "arg", Name: "x", Kind: graph.KindParam, FilePath: "api.go"},
	}, []*graph.Edge{
		{From: "arg", To: "T", Kind: graph.EdgeTypedAs, Origin: graph.OriginLSPResolved, Confidence: .74,
			FilePath: "api.go", Meta: map[string]any{"hide": "type"}},
		{From: "arg", To: "seed", Kind: graph.EdgeParamOf, Confidence: 1,
			FilePath: "ownership.go", Meta: map[string]any{"hide": "owner"}},
	})
	BuildIndex(store)
	d1, d2, _, hit, published := LookupCached(store, "T")
	if !hit || published.Incomplete() || len(d1) != 1 || d1[0] != (Entry{ID: "seed", Conf: .74, Label: "INFERRED"}) || joinIDs(d2) != "caller" {
		t.Fatalf("published signature: d1=%v d2=%v hit=%v status=%+v", d1, d2, hit, published)
	}

	for _, hide := range []string{"type", "owner"} {
		selected := maskedImpactReader{store, func(e *graph.Edge) bool { return e.Meta["hide"] != hide }}
		d1, d2, d3, hit, status := LookupSelectedContext(t.Context(), store, []string{"T"}, selected)
		if !hit || status.Incomplete() || len(d1)+len(d2)+len(d3) != 0 {
			t.Fatalf("hidden %s gave d1=%v d2=%v d3=%v hit=%v status=%+v", hide, d1, d2, d3, hit, status)
		}
	}

	// Only the ownership evidence is masked; the type edge remains visible.
	layer := graph.NewOverlayLayer()
	layer.MarkFile("ownership.go", true)
	selected := graph.NewOverlaidView(store, layer)
	d1, d2, d3, hit, status := LookupSelectedContext(t.Context(), store, []string{"T"}, selected)
	if !hit || status.Incomplete() || len(d1)+len(d2)+len(d3) != 0 {
		t.Fatalf("selected lookup exposed a base owner: %v %v %v hit=%v status=%+v", d1, d2, d3, hit, status)
	}
}

func TestBuildIndexImpactBindingsCannotDisplaceDependents(t *testing.T) {
	g, ids := newCallChain(t, 2)
	seed := ids[1]
	for i := range 60 {
		id := "binding-" + iToA(i)
		g.AddNode(&graph.Node{ID: id, Name: "x", Kind: graph.KindLocal})
		g.AddEdge(&graph.Edge{From: id, To: seed, Kind: graph.EdgeReferences, Confidence: 1})
		g.AddEdge(&graph.Edge{From: "elsewhere", To: id, Kind: graph.EdgeCalls, Confidence: 1})
	}
	g.AddNode(&graph.Node{ID: "elsewhere", Name: "Elsewhere", Kind: graph.KindFunction})
	BuildIndex(g)
	d1, d2, d3, hit, status := LookupCached(g, seed)
	if !hit || status.Incomplete() || len(d1) != 1 || d1[0] != (Entry{ID: ids[0], Conf: 1, Label: "EXTRACTED"}) || len(d2)+len(d3) != 0 {
		t.Fatalf("published binding or expanded it: %v %v %v hit=%v status=%+v", d1, d2, d3, hit, status)
	}
}

// The edge budget is charged for every row read, visible or not: hidden rows
// that exhaust it end the traversal as a lower bound instead of letting it
// read further.
func TestLookupSelectedContextChargesHiddenRowsToTheBudget(t *testing.T) {
	g := graph.New()
	nodes := []*graph.Node{
		{ID: "seed", Name: "seed", Kind: graph.KindFunction},
		{ID: "caller", Name: "caller", Kind: graph.KindFunction},
		{ID: "outer", Name: "outer", Kind: graph.KindFunction},
	}
	edges := []*graph.Edge{
		{From: "caller", To: "seed", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "outer", To: "caller", Kind: graph.EdgeCalls, Confidence: 1},
	}
	for i := range maxLookupEdges - 1 {
		id := "hidden-" + iToA(i)
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
		edges = append(edges, &graph.Edge{From: id, To: "seed", Kind: graph.EdgeCalls, Confidence: 1})
	}
	g.AddBatch(nodes, edges)

	selected := maskedImpactReader{g, func(e *graph.Edge) bool { return e.From == "caller" || e.From == "outer" }}
	d1, d2, d3, hit, status := LookupSelectedContext(t.Context(), g, []string{"seed"}, selected)
	if !hit {
		t.Fatal("expected a bounded hit")
	}
	if got := joinIDs(d1); got != "caller" {
		t.Fatalf("d1 = %q, want caller", got)
	}
	if len(d2)+len(d3) != 0 {
		t.Fatalf("d2=%v d3=%v, want the exhausted budget to stop the walk", d2, d3)
	}
	if !status.Truncated {
		t.Fatal("a walk stopped by the budget must report truncation")
	}
}
