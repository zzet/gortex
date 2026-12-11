package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Forward the old corpus capabilities without selecting the private Store
// fast path. Both candidates use real SQLite generations over the same base.
type atomicWithdrawalCorpus struct{ *store_sqlite.Store }

func TestPrivateWithdrawalMatchesAtomicComposition(t *testing.T) {
	s := builderOpenStore(t, "withdrawal-parity")
	b := builderNewBuilder(s)
	changed := deltaWriteSetFn(builderRepoPrefix+"/edit.go", "Edit")
	hub := deltaWriteSetFn(builderRepoPrefix+"/hub.go", "Hub")
	shared := deltaWriteSetFn(changed.FilePath, "Shared")
	shared.Kind = graph.KindContract
	shared.Meta = map[string]any{"contract_owner_record": true}
	orphan := deltaWriteSetFn(changed.FilePath, "Orphan")
	orphan.Kind, orphan.Meta = graph.KindContract, shared.Meta
	child := deltaWriteSetFn(changed.FilePath, "Child")
	child.Kind, child.Meta = graph.KindContract, shared.Meta
	declared := deltaWriteSetFn(hub.FilePath, "Declared")
	declared.Kind = graph.KindContract
	nodes := []*graph.Node{hub, changed, shared, orphan, child, declared}
	edges := []*graph.Edge{
		{From: hub.ID, To: shared.ID, Kind: graph.EdgeProvides, FilePath: hub.FilePath},
		{From: changed.ID, To: shared.ID, Kind: graph.EdgeConsumes, FilePath: changed.FilePath},
		{From: changed.ID, To: declared.ID, Kind: graph.EdgeConsumes, FilePath: changed.FilePath},
		{From: hub.ID, To: orphan.ID, Kind: graph.EdgeProvides, FilePath: hub.FilePath},
		{From: orphan.ID, To: child.ID, Kind: graph.EdgeProvides, FilePath: changed.FilePath},
		{From: changed.ID, To: shared.ID, Kind: graph.EdgeCalls, FilePath: hub.FilePath, Line: 42},
	}
	const fan = 1050
	for line := 1; line <= fan; line++ {
		edges = append(edges, &graph.Edge{From: changed.ID, To: hub.ID, Kind: graph.EdgeCalls, FilePath: changed.FilePath, Line: line},
			&graph.Edge{From: hub.ID, To: changed.ID, Kind: graph.EdgeCalls, FilePath: hub.FilePath, Line: line})
	}
	s.AddBatch(nodes, edges)
	build := func(name string, sliced bool) graph.Reader {
		id, h, err := s.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: name, GenerationKind: "commit", TreeOID: name, CreatedAt: 1})
		require.NoError(t, err)
		h.AddBatch(nodes, edges)
		require.NoError(t, h.SetFileMetas(builderRepoPrefix, []graph.FileMetaRow{{FilePath: changed.FilePath, ContentHash: "edited"}, {FilePath: hub.FilePath, ContentHash: "same"}}))
		var corpus contextCorpus = h
		if !sliced {
			corpus = atomicWithdrawalCorpus{h}
		}
		req := BuildRequest{RepoPrefix: builderRepoPrefix, Base: s}
		plan := buildPlan{indexed: []string{"edit.go", "hub.go"}, context: []string{"hub.go"}, declared: map[string]struct{}{"hub.go": {}}}
		separation, err := b.separateAndPrune(t.Context(), req, plan, corpus, nil)
		require.NoError(t, err)
		require.Equal(t, []string{hub.FilePath}, separation.withheldPaths)
		require.Nil(t, h.GetNode(orphan.ID))
		require.Nil(t, h.GetNode(child.ID))
		require.NotNil(t, h.GetNode(shared.ID))
		require.Nil(t, h.GetNode(declared.ID))
		require.Len(t, h.GetInEdges(hub.ID), fan)
		var report BuildReport
		separation.record(&plan, &report)
		require.NoError(t, b.writeMasks(req, plan, h, &report))
		require.NoError(t, s.PublishPayloadGeneration(t.Context(), id, 1))
		return builderComposed(t, s, id)
	}
	reference := build("atomic", false)
	candidate := build("sliced", true)
	require.NotNil(t, candidate.GetNode(declared.ID))
	require.Len(t, candidate.GetInEdges(hub.ID), fan)
	builderAssertReadersAgree(t, candidate, reference)
}
