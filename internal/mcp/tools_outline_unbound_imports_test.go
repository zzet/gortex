//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// importWorkSpy counts the reads the unbound import ranking issues below the
// contract-core wrapper. Target hydration uses GetNodesByIDsContext.
type importWorkSpy struct {
	graph.Reader
	onStats               func()
	onEdgeKind            func(graph.EdgeKind)
	batchErr              error
	allEdges              int
	getNode               int
	edgeKinds             map[graph.EdgeKind]int
	targetBatches         [][]string
	openKindEnumerations  int
	hydratedDuringIterate bool
}

func (s *importWorkSpy) Stats() graph.GraphStats {
	if s.onStats != nil {
		s.onStats()
	}
	return s.Reader.Stats()
}

func (s *importWorkSpy) AllEdges() []*graph.Edge {
	s.allEdges++
	return s.Reader.AllEdges()
}

func (s *importWorkSpy) GetNode(id string) *graph.Node {
	s.getNode++
	return s.Reader.GetNode(id)
}

func (s *importWorkSpy) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	s.targetBatches = append(s.targetBatches, append([]string(nil), ids...))
	if s.openKindEnumerations > 0 {
		s.hydratedDuringIterate = true
	}
	if s.batchErr != nil {
		return nil, s.batchErr
	}
	if checked, ok := s.Reader.(boundedReadsContextNodes); ok {
		return checked.GetNodesByIDsContext(ctx, ids)
	}
	nodes := s.GetNodesByIDs(ids)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nodes, nil
}

func (s *importWorkSpy) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	if s.onEdgeKind != nil {
		s.onEdgeKind(kind)
	}
	if s.edgeKinds == nil {
		s.edgeKinds = make(map[graph.EdgeKind]int)
	}
	s.edgeKinds[kind]++
	inner := s.Reader.EdgesByKind(kind)
	return func(yield func(*graph.Edge) bool) {
		s.openKindEnumerations++
		defer func() { s.openKindEnumerations-- }()
		for edge := range inner {
			if !yield(edge) {
				return
			}
		}
	}
}

// countedImportReader is a fixture with only the checked target batch and the
// kind counter exposed; the embedded graph.Reader hides the file aggregate.
type countedImportReader struct {
	graph.Reader
	counts        map[string]int
	nodes         map[string]*graph.Node
	targetBatches [][]string
	enumerations  int
	batchErr      error
	onCounts      func()
	onBatch       func()
}

func (r *countedImportReader) InEdgeCountsByKind([]graph.EdgeKind) map[string]int {
	r.enumerations++
	if r.onCounts != nil {
		r.onCounts()
	}
	return r.counts
}

func (r *countedImportReader) GetNodesByIDsContext(_ context.Context, ids []string) (map[string]*graph.Node, error) {
	r.targetBatches = append(r.targetBatches, append([]string(nil), ids...))
	if r.onBatch != nil {
		r.onBatch()
	}
	if r.batchErr != nil {
		return nil, r.batchErr
	}
	nodes := make(map[string]*graph.Node, len(ids))
	for _, id := range ids {
		if node := r.nodes[id]; node != nil {
			nodes[id] = node
		}
	}
	return nodes, nil
}

func flattenImportBatches(batches [][]string) []string {
	var flat []string
	for _, batch := range batches {
		flat = append(flat, batch...)
	}
	return flat
}

// openImportRankingStore seeds a single-repository store whose visible import
// fan-in is shared=3, third=2, other=1.
func openImportRankingStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store := openContractCoreCapStore(t)
	store.AddBatch([]*graph.Node{
		{ID: "shared", Kind: graph.KindFile, FilePath: "pkg/shared.go"},
		{ID: "other", Kind: graph.KindFile, FilePath: "pkg/other.go"},
		{ID: "third", Kind: graph.KindFile, FilePath: "pkg/third.go"},
		{ID: "source-a", Kind: graph.KindFile, FilePath: "src/a.go"},
		{ID: "source-b", Kind: graph.KindFile, FilePath: "src/b.go"},
		{ID: "source-c", Kind: graph.KindFile, FilePath: "src/c.go"},
		{ID: "source-d", Kind: graph.KindFile, FilePath: "src/d.go"},
	}, []*graph.Edge{
		{From: "source-a", To: "shared", Kind: graph.EdgeImports},
		{From: "source-b", To: "shared", Kind: graph.EdgeImports},
		{From: "source-c", To: "shared", Kind: graph.EdgeImports},
		{From: "source-d", To: "other", Kind: graph.EdgeImports},
		{From: "source-b", To: "third", Kind: graph.EdgeImports},
		{From: "source-c", To: "third", Kind: graph.EdgeImports},
		{From: "source-a", To: "shared", Kind: graph.EdgeCalls},
		{From: "source-a", To: "other", Kind: graph.EdgeReferences},
		{From: "source-b", To: "third", Kind: graph.EdgeProvides},
	})
	return store
}

func TestOutlineUnboundImportsUseKindCountsNotAllEdges(t *testing.T) {
	store := openImportRankingStore(t)
	spy := &importWorkSpy{Reader: store}
	reader := newContractCoreEdges(spy, t.Context(), nil)

	rows, err := mostImportedFiles(t.Context(), reader, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"path": "pkg/shared.go", "import_count": 3},
		{"path": "pkg/third.go", "import_count": 2},
		{"path": "pkg/other.go", "import_count": 1},
	}, rows)

	require.Zero(t, spy.allEdges, "unbound ranking must not materialise every edge")
	require.Zero(t, spy.getNode, "targets must be hydrated in batches, not per edge")
	require.Equal(t, map[graph.EdgeKind]int{graph.EdgeImports: 1}, spy.edgeKinds, "only the imports kind is enumerated")
	require.False(t, spy.hydratedDuringIterate, "counting must finish before any target read")
	require.Len(t, spy.targetBatches, 1)
	require.ElementsMatch(t, []string{"shared", "other", "third"}, flattenImportBatches(spy.targetBatches))
}

func TestOutlineUnboundImportsCountEdgesThenFiles(t *testing.T) {
	reader := &countedImportReader{
		Reader: graph.New(),
		counts: map[string]int{"libA": 3, "libA2": 2, "bare": 1, "missing": 4},
		nodes: map[string]*graph.Node{
			"libA":  {ID: "libA", FilePath: "lib/a.go"},
			"libA2": {ID: "libA2", FilePath: "lib/a.go"},
			"bare":  {ID: "bare"},
		},
	}

	rows, err := mostImportedFiles(t.Context(), reader, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"path": "lib/a.go", "import_count": 5},
		{"path": "bare", "import_count": 1},
	}, rows, "targets sharing a file sum their edge counts; empty paths fall back to the ID; absent targets are skipped")

	require.Equal(t, 1, reader.enumerations)
	require.Len(t, reader.targetBatches, 1)
	require.ElementsMatch(t, []string{"libA", "libA2", "bare", "missing"}, flattenImportBatches(reader.targetBatches))

	empty := &countedImportReader{Reader: graph.New(), counts: map[string]int{}, nodes: map[string]*graph.Node{}}
	rows, err = mostImportedFiles(t.Context(), empty, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Empty(t, empty.targetBatches, "nothing to hydrate when no import survives")
}

func TestOutlineUnboundImportsBatchTargetsAndRankAcrossBatches(t *testing.T) {
	const targetCount = 300
	counts := make(map[string]int, targetCount)
	nodes := make(map[string]*graph.Node, targetCount)
	allIDs := make([]string, 0, targetCount)
	for i := range targetCount {
		id := fmt.Sprintf("tgt-%03d", i)
		allIDs = append(allIDs, id)
		path := fmt.Sprintf("dir/%03d.go", i)
		switch i {
		case 0, outlineImportTargetBatchSize, 2 * outlineImportTargetBatchSize:
			// Spread one file's contributions over three different batches.
			path = "combined.go"
			counts[id] = 2
		default:
			counts[id] = 1
		}
		nodes[id] = &graph.Node{ID: id, FilePath: path}
	}
	reader := &countedImportReader{Reader: graph.New(), counts: counts, nodes: nodes}

	rows, err := mostImportedFiles(t.Context(), reader, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Len(t, rows, outlineMostImportedLimit)
	require.Equal(t, map[string]any{"path": "combined.go", "import_count": 6}, rows[0], "a file's contributions must combine before the top ten")
	for i := 1; i < len(rows); i++ {
		require.Equal(t, map[string]any{"path": fmt.Sprintf("dir/%03d.go", i), "import_count": 1}, rows[i], "count descending, path ascending")
	}

	require.Len(t, reader.targetBatches, 3)
	require.Equal(t, []int{outlineImportTargetBatchSize, outlineImportTargetBatchSize, targetCount - 2*outlineImportTargetBatchSize},
		[]int{len(reader.targetBatches[0]), len(reader.targetBatches[1]), len(reader.targetBatches[2])})
	require.ElementsMatch(t, allIDs, flattenImportBatches(reader.targetBatches), "every distinct target is hydrated once, including the short final batch")
}

func TestOutlineUnboundImportsPreserveContractVisibility(t *testing.T) {
	store := openContractCoreCapStore(t)
	store.AddBatch([]*graph.Node{
		{ID: "a.go", Kind: graph.KindFile, FilePath: "a.go"},
		{ID: "b.go", Kind: graph.KindFile, FilePath: "b.go"},
		{ID: "masked.go", Kind: graph.KindFile, FilePath: "masked.go"},
		{ID: "contract", Kind: graph.KindContract, FilePath: "a.go"},
		{ID: "i1.go", Kind: graph.KindFile, RepoPrefix: "repo-a", FilePath: "i1.go"},
		{ID: "i2.go", Kind: graph.KindFile, RepoPrefix: "repo-b", FilePath: "i2.go"},
	}, []*graph.Edge{
		{From: "i1.go", To: "a.go", Kind: graph.EdgeImports},
		{From: "i2.go", To: "a.go", Kind: graph.EdgeImports},
		{From: "i1.go", To: "masked.go", Kind: graph.EdgeImports},
		{From: "i2.go", To: "masked.go", Kind: graph.EdgeImports},
		{From: "contract", To: "a.go", Kind: graph.EdgeImports},
		{From: "i1.go", To: "contract", Kind: graph.EdgeImports},
		{From: "i2.go", To: "b.go", Kind: graph.EdgeImports, Meta: map[string]any{"via": "spring.Bean"}},
		{From: "i1.go", To: "b.go", Kind: graph.EdgeImports},
		{From: "i2.go", To: "a.go", Kind: graph.EdgeCalls},
	})

	// The compatibility oracle hides the kind counter, so it takes the
	// pre-change AllEdges fallback through the same filtered adjacency.
	oracle := func(reader graph.Reader) []map[string]any {
		t.Helper()
		rows, err := mostImportedFiles(t.Context(), legacyOutlineReader{Reader: reader}, nil, outlineMostImportedLimit)
		require.NoError(t, err)
		return rows
	}

	kindMasked := newContractCoreEdges(store, t.Context(), nil)
	rows, err := mostImportedFiles(t.Context(), kindMasked, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"path": "a.go", "import_count": 2},
		{"path": "masked.go", "import_count": 2},
		{"path": "b.go", "import_count": 1},
	}, rows, "hidden contract endpoints and via: spring.Bean imports stay out")
	require.Equal(t, oracle(kindMasked), rows)

	explicitMask := newContractCoreEdges(store, t.Context(), map[string]bool{"masked.go": true})
	rows, err = mostImportedFiles(t.Context(), explicitMask, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"path": "a.go", "import_count": 4},
		{"path": "b.go", "import_count": 1},
	}, rows, "an explicit ID mask replaces kind classification")
	require.Equal(t, oracle(explicitMask), rows)

	// An explicit ownership set replaces kind classification, even when empty.
	emptyMask := newContractCoreEdges(store, t.Context(), map[string]bool{})
	rows, err = mostImportedFiles(t.Context(), emptyMask, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"path": "a.go", "import_count": 4},
		{"path": "masked.go", "import_count": 2},
		{"path": "b.go", "import_count": 1},
	}, rows)
	require.Equal(t, oracle(emptyMask), rows)

	layer := graph.NewOverlayLayer()
	layer.MarkFile("i2.go", true)
	layer.AddEdge(&graph.Edge{From: "i1.go", To: "b.go", Kind: graph.EdgeImports})
	view := graph.NewOverlaidView(store, layer)
	selected := newContractCoreEdges(view, t.Context(), nil)
	rows, err = mostImportedFiles(t.Context(), selected, nil, outlineMostImportedLimit)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{
		{"path": "b.go", "import_count": 2},
		{"path": "a.go", "import_count": 1},
		{"path": "masked.go", "import_count": 1},
	}, rows, "base-only imports from a removed file must not reappear")
	require.Equal(t, oracle(selected), rows)
}

type aggregateCountingStore struct {
	*store_sqlite.Store
	fileImportCounts int
	kindCounts       int
	nodeBatches      int
}

func (s *aggregateCountingStore) FileImportCounts(scope []string) []graph.FileImportCountRow {
	s.fileImportCounts++
	return s.Store.FileImportCounts(scope)
}

func (s *aggregateCountingStore) InEdgeCountsByKind(kinds []graph.EdgeKind) map[string]int {
	s.kindCounts++
	return s.Store.InEdgeCountsByKind(kinds)
}

func (s *aggregateCountingStore) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	s.nodeBatches++
	return s.Store.GetNodesByIDsContext(ctx, ids)
}

func TestOutlineUnboundImportsDispatchBoundaries(t *testing.T) {
	t.Run("file aggregate stays first", func(t *testing.T) {
		store := &aggregateCountingStore{Store: openImportRankingStore(t)}
		rows, err := mostImportedFiles(t.Context(), store, nil, outlineMostImportedLimit)
		require.NoError(t, err)
		require.Len(t, rows, 3)
		require.Equal(t, 1, store.fileImportCounts)
		require.Zero(t, store.kindCounts, "a reader with the file aggregate must not enumerate kinds")
		require.Zero(t, store.nodeBatches)
	})

	t.Run("explicit empty scope never counts the store", func(t *testing.T) {
		base := graph.New()
		base.AddBatch([]*graph.Node{
			{ID: "visible-a", Kind: graph.KindFile, FilePath: "a.go"},
			{ID: "visible-b", Kind: graph.KindFile, FilePath: "b.go"},
		}, []*graph.Edge{{From: "visible-a", To: "visible-b", Kind: graph.EdgeImports}})
		reader := &countedImportReader{Reader: base, counts: map[string]int{"visible-b": 1}}
		rows, err := mostImportedFiles(t.Context(), reader, map[string]bool{}, outlineMostImportedLimit)
		require.NoError(t, err)
		require.Empty(t, rows)
		require.Zero(t, reader.enumerations, "a non-nil empty scope is bound, not unbound")
	})

	t.Run("aggregate and capability-less fallback agree", func(t *testing.T) {
		store := openImportRankingStore(t)
		candidate, err := mostImportedFiles(t.Context(), store, nil, outlineMostImportedLimit)
		require.NoError(t, err)
		legacy, err := mostImportedFiles(t.Context(), legacyOutlineReader{Reader: store}, nil, outlineMostImportedLimit)
		require.NoError(t, err)
		require.Equal(t, candidate, legacy)
	})
}

func TestOutlineUnboundImportsHonorCancellationAndCheckedFailures(t *testing.T) {
	targets := func() *countedImportReader {
		counts := make(map[string]int, 200)
		nodes := make(map[string]*graph.Node, 200)
		for i := range 200 {
			id := fmt.Sprintf("c-%03d", i)
			counts[id] = i + 1
			nodes[id] = &graph.Node{ID: id, FilePath: fmt.Sprintf("pkg/c%03d.go", i)}
		}
		return &countedImportReader{Reader: graph.New(), counts: counts, nodes: nodes}
	}

	t.Run("cancelled before counting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		reader := targets()
		rows, err := mostImportedFiles(ctx, reader, nil, outlineMostImportedLimit)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, rows)
		require.Zero(t, reader.enumerations, "a cancelled request must not start the count")
		require.Empty(t, reader.targetBatches)
	})

	t.Run("cancelled during enumeration", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		reader := targets()
		reader.onCounts = cancel
		rows, err := mostImportedFiles(ctx, reader, nil, outlineMostImportedLimit)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, rows, "a partial count must not be ranked as a complete answer")
		require.Empty(t, reader.targetBatches)
	})

	t.Run("cancelled between batches", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		reader := targets()
		var cancelled bool
		reader.onBatch = func() {
			if !cancelled {
				cancelled = true
				cancel()
			}
		}
		rows, err := mostImportedFiles(ctx, reader, nil, outlineMostImportedLimit)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, rows)
		require.Len(t, reader.targetBatches, 1, "the next batch is not issued after cancellation")
	})

	t.Run("checked batch failure", func(t *testing.T) {
		sentinel := errors.New("target batch unavailable")
		reader := targets()
		reader.batchErr = sentinel
		rows, err := mostImportedFiles(t.Context(), reader, nil, outlineMostImportedLimit)
		require.ErrorIs(t, err, sentinel)
		require.Nil(t, rows, "a failed batch must not become an empty ranking")
	})
}

type failingKindReadStore struct {
	*store_sqlite.Store
	err         error
	failAt      int // 1-based classification batch that fails
	reads       int
	nodeBatches int
}

func (s *failingKindReadStore) classify() bool {
	s.reads++
	return s.reads < s.failAt
}

func (s *failingKindReadStore) GetNodeKindsByIDsContext(context.Context, []string) (map[string]graph.NodeKindRow, error) {
	if !s.classify() {
		return nil, s.err
	}
	return map[string]graph.NodeKindRow{}, nil
}

func (s *failingKindReadStore) GetNodeIDsByKindsContext(context.Context, []string, []graph.NodeKind) (map[string]struct{}, error) {
	if !s.classify() {
		return nil, s.err
	}
	return map[string]struct{}{}, nil
}

func (s *failingKindReadStore) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	s.nodeBatches++
	return s.Store.GetNodesByIDsContext(ctx, ids)
}

func TestOutlineUnboundImportsStopOnRecordedReadError(t *testing.T) {
	// Enough import edges for two endpoint-classification batches: the first
	// 256 survive, so without the recorded-error stop their targets would be
	// hydrated. The second batch fails and records the read error.
	store := openContractCoreCapStore(t)
	nodes := make([]*graph.Node, 0, 600)
	edges := make([]*graph.Edge, 0, 300)
	for i := range 300 {
		nodes = append(nodes,
			&graph.Node{ID: fmt.Sprintf("imp-%03d", i), Kind: graph.KindFile, FilePath: fmt.Sprintf("src/%03d.go", i)},
			&graph.Node{ID: fmt.Sprintf("dep-%03d", i), Kind: graph.KindFile, FilePath: fmt.Sprintf("dep/%03d.go", i)},
		)
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("imp-%03d", i), To: fmt.Sprintf("dep-%03d", i), Kind: graph.EdgeImports})
	}
	store.AddBatch(nodes, edges)

	sentinel := errors.New("endpoint classification unavailable")
	failing := &failingKindReadStore{Store: store, err: sentinel, failAt: 2}
	ctx := withContractCoreReadErrors(t.Context())
	reader := newContractCoreEdges(failing, ctx, nil)

	rows, err := mostImportedFiles(ctx, reader, nil, outlineMostImportedLimit)
	require.ErrorIs(t, err, sentinel)
	require.Nil(t, rows)
	require.Equal(t, 2, failing.reads, "the first classification batch must succeed so edges remain counted")
	require.Zero(t, failing.nodeBatches, "a recorded count failure must stop before target hydration")
}

func TestSuggestQueriesPropagatesUnboundImportReadFailure(t *testing.T) {
	s, store := outlineFixture(t)
	installContractCoreKindTestRuntime(t, s)
	sentinel := errors.New("target batch unavailable")
	spy := &importWorkSpy{Reader: store, batchErr: sentinel}

	// The request view carries the failing batch read through the contract
	// wrapper's hydration call.
	ctx := withRequestView(context.Background(), &requestView{reader: spy})
	_, err := s.handleSuggestQueries(ctx, makeReq("suggest_queries", nil))
	require.ErrorIs(t, err, sentinel)
	require.NotEmpty(t, spy.targetBatches, "the failure happened during target hydration")
}

func TestOutlineUnboundImportsHandlerParity(t *testing.T) {
	s, store := outlineFixture(t)
	installContractCoreKindTestRuntime(t, s)
	spy := &importWorkSpy{Reader: store}

	got := outlineJSON(t, s, context.Background(), spy)
	legacy := outlineJSON(t, s, context.Background(), legacyOutlineReader{Reader: store})
	require.JSONEq(t, string(legacy), string(got), "the complete unbound response must be unchanged")

	var decoded struct {
		MostImported []struct {
			Path        string `json:"path"`
			ImportCount int    `json:"import_count"`
		} `json:"most_imported_files"`
	}
	require.NoError(t, json.Unmarshal(got, &decoded))
	require.Equal(t, []struct {
		Path        string `json:"path"`
		ImportCount int    `json:"import_count"`
	}{
		{Path: "a/lib.go", ImportCount: 4},
		{Path: "external::go:fmt", ImportCount: 2},
		{Path: "source.go", ImportCount: 1},
	}, decoded.MostImported)

	require.Zero(t, spy.allEdges)
	require.Zero(t, spy.getNode)
	require.Equal(t, map[graph.EdgeKind]int{graph.EdgeImports: 1}, spy.edgeKinds)
	require.False(t, spy.hydratedDuringIterate)
	require.NotEmpty(t, spy.targetBatches)

	again := outlineJSON(t, s, context.Background(), spy)
	require.JSONEq(t, string(got), string(again), "a second unbound request must not depend on a cache hit")
	require.Equal(t, 2, spy.edgeKinds[graph.EdgeImports], "the second unbound request recomputes the count instead of serving a cache hit")
}

func TestOutlineUnboundImportsHandlerHonorsMidEnumerationCancellation(t *testing.T) {
	s, store := outlineFixture(t)
	installContractCoreKindTestRuntime(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel only once the import counter starts enumerating. The handler may
	// report cancellation from its own final check, so this proves the import
	// section was reached and the request still fails, not which check fired.
	spy := &importWorkSpy{Reader: store}
	spy.onEdgeKind = func(kind graph.EdgeKind) {
		if kind == graph.EdgeImports {
			cancel()
		}
	}
	_, err := s.handleGetRepoOutline(withRequestView(ctx, &requestView{reader: spy}), makeReq("get_repo_outline", nil))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, spy.edgeKinds[graph.EdgeImports], "the import count started before cancellation")
	require.Zero(t, spy.allEdges)
}
