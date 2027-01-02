package store_sqlite

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestEdgeCollisionParity(t *testing.T) {
	first := &graph.Edge{
		From: "repo::caller", To: "repo::target", Kind: graph.EdgeReferences,
		FilePath: "pkg/a.go", Line: 7, Origin: "plain", Confidence: 0.4,
		Meta: map[string]any{"via": "read", "previous": true},
	}
	second := &graph.Edge{
		From: first.From, To: first.To, Kind: first.Kind, FilePath: first.FilePath, Line: first.Line,
		Origin: "registration", Confidence: 0.9, Meta: map[string]any{"via": "callback"},
	}
	for _, transport := range []struct {
		name string
		json string
	}{{"placeholders", "0"}, {"jsonb", "1"}} {
		t.Run(transport.name, func(t *testing.T) {
			t.Setenv("GORTEX_SQLITE_JSONB_INGEST", transport.json)
			for _, order := range []struct {
				name  string
				edges []*graph.Edge
			}{{"forward", []*graph.Edge{first, second}}, {"reverse", []*graph.Edge{second, first}}} {
				t.Run(order.name, func(t *testing.T) {
					for _, mode := range []string{"single", "batch"} {
						t.Run(mode, func(t *testing.T) {
							memory := graph.New()
							path := filepath.Join(t.TempDir(), "edges.sqlite")
							store, err := Open(path)
							require.NoError(t, err)
							t.Cleanup(func() { _ = store.Close() })
							if mode == "single" {
								for _, edge := range order.edges {
									memory.AddEdge(edge)
									store.AddEdge(edge)
								}
							} else {
								memory.AddBatch(nil, order.edges)
								require.NoError(t, store.AddBatchChecked(nil, order.edges))
							}
							require.NoError(t, store.Close())
							reopened, err := Open(path)
							require.NoError(t, err)
							t.Cleanup(func() { _ = reopened.Close() })
							want := memory.GetOutEdges(first.From)
							require.Equal(t, []*graph.Edge{order.edges[1]}, want)
							require.Equal(t, want, reopened.GetOutEdges(first.From))
							require.Equal(t, want, reopened.GetInEdges(first.To))
						})
					}
				})
			}
		})
	}
}

func TestEdgeCollisionBatchReplayKeepsFinalPayloadWithoutRewriting(t *testing.T) {
	store := openReindexReceiptTestStore(t)
	_, edges := coldBatchFixture(edgeAttributeUpdateChunkSize + 2)
	first := edges[0]
	first.Origin = "plain"
	last := *first
	last.Origin = "registration"
	last.CrossRepo = true
	edges = append(edges, &last)

	require.NoError(t, store.AddBatchChecked(nil, edges))
	require.Equal(t, []*graph.Edge{&last}, store.GetOutEdges(first.From))
	var rowID int64
	require.NoError(t, store.db.QueryRow(`SELECT id FROM edges WHERE line = ?`, first.Line).Scan(&rowID))
	revision, origins := store.EdgeMutationRevision(), store.EdgeIdentityRevisions()

	token := store.BeginMutationReceipt()
	require.NoError(t, store.AddBatchChecked(nil, edges))
	require.True(t, store.EndMutationReceipt(token).Complete)
	require.Equal(t, revision, store.EdgeMutationRevision())
	require.Equal(t, origins, store.EdgeIdentityRevisions())
	var replayID int64
	require.NoError(t, store.db.QueryRow(`SELECT id FROM edges WHERE line = ?`, first.Line).Scan(&replayID))
	require.Equal(t, rowID, replayID)
}

func TestEdgeCollisionReplacementInvalidatesActiveAnalysis(t *testing.T) {
	store := openMutationReceiptStore(t)
	edge := &graph.Edge{From: "repo::caller", To: "repo::target", Kind: graph.EdgeReferences, FilePath: "a.go"}
	store.AddEdge(edge)
	buildMinimalAnalysisGeneration(t, store, "edge-collision-replacement", 0, true)

	token := store.BeginMutationReceipt()
	store.AddEdge(edge)
	require.True(t, store.EndMutationReceipt(token).Complete)
	_, active, err := store.LoadActiveAnalysisHeader(77)
	require.NoError(t, err)
	require.True(t, active)

	replacement := *edge
	replacement.Origin = "replacement"
	token = store.BeginMutationReceipt()
	store.AddEdge(&replacement)
	require.False(t, store.EndMutationReceipt(token).Complete)
	_, active, err = store.LoadActiveAnalysisHeader(77)
	require.NoError(t, err)
	require.False(t, active)
}

func TestEdgeCollisionWithDifferentImportAliasesRequiresReceiptRescan(t *testing.T) {
	store := openMutationReceiptStore(t)
	first := &graph.Edge{
		From: "repo::caller", To: "repo::target", Kind: graph.EdgeImports, FilePath: "a.go", Alias: "first",
	}
	second := *first
	second.Alias = "second"

	token := store.BeginMutationReceipt()
	require.NoError(t, store.AddBatchChecked(nil, []*graph.Edge{first, &second}))
	require.False(t, store.EndMutationReceipt(token).Complete)
}

func TestEdgeCollisionIgnoresNaNConfidenceInPlaceholderBatch(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_JSONB_INGEST", "0")
	store := openMutationReceiptStore(t)
	first := &graph.Edge{
		From: "repo::caller", To: "repo::target", Kind: graph.EdgeReferences, FilePath: "a.go",
		Confidence: 0.4,
	}
	winner := *first
	winner.Confidence = 0.9
	invalid := winner
	invalid.Confidence = math.NaN()

	store.AddEdge(first)
	require.NoError(t, store.AddBatchChecked(nil, []*graph.Edge{&winner, &invalid}))
	require.Equal(t, []*graph.Edge{&winner}, store.GetOutEdges(first.From))

	winner.Kind, winner.Alias = graph.EdgeImports, "valid"
	invalid.Kind, invalid.Alias = graph.EdgeImports, "ignored"
	token := store.BeginMutationReceipt()
	require.NoError(t, store.AddBatchChecked(nil, []*graph.Edge{&winner, &invalid}))
	receipt := store.EndMutationReceipt(token)
	require.True(t, receipt.Complete)
	require.Contains(t, receipt.ImportCandidates, "valid")
	require.NotContains(t, receipt.ImportCandidates, "ignored")
}
