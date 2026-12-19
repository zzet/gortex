//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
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
		if sliced {
			initialEdges := h.EdgeCount()
			previous := initialEdges
			commits := 0
			b.withdrawalCommitted = func(view *store_sqlite.Store) error {
				// Count from a different handle after commit, not from the planned
				// frontier. An atomic EvictFiles regression would expose no slices.
				remaining := s.AtGeneration(id).EdgeCount()
				require.LessOrEqual(t, previous-remaining, 512)
				require.Len(t, view.GetInEdges(hub.ID), fan)
				if commits == 0 {
					require.Greater(t, remaining, fan+2)
					require.NoError(t, s.AddBatchCheckedContext(t.Context(), []*graph.Node{{ID: "unrelated::Writer", Name: "Writer", Kind: graph.KindFunction, RepoPrefix: "unrelated", FilePath: "unrelated/write.go"}}, nil))
				}
				previous = remaining
				commits++
				return nil
			}
			defer func() { require.GreaterOrEqual(t, commits, 3); require.GreaterOrEqual(t, initialEdges-previous, fan) }()
		}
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
		require.NoError(t, b.declareProducers(req, h, &report))
		require.NoError(t, s.PublishPayloadGeneration(t.Context(), id, 1))
		return builderComposed(t, s, id)
	}
	reference := build("atomic", false)
	candidate := build("sliced", true)
	require.NotNil(t, candidate.GetNode(declared.ID))
	require.Len(t, candidate.GetInEdges(hub.ID), fan)
	builderAssertReadersAgree(t, candidate, reference)
}

// Model a pressure-retained reservation at the durable boundary. Simulate
// loss of the physical flight, not merely a new call on the same cursor.
func TestWithdrawalAdoptionRefusesPartialGeneration(t *testing.T) {
	f := newSparseBuildFlightFixture(t)
	ctx := t.Context()
	req := f.request
	id, h, _, err := f.store.BeginPayloadGenerationWithStatus(ctx, payloadRequestForBuild(req))
	require.NoError(t, err)
	flight, leader, _, err := f.store.JoinPayloadBuildFlight(ctx, id, false)
	require.NoError(t, err)
	require.True(t, leader)
	const file = builderRepoPrefix + "/discarded.go"
	stale := deltaWriteSetFn(file, "Abandoned")
	edges := make([]*graph.Edge, 650)
	for i := range edges {
		edges[i] = &graph.Edge{From: stale.ID, To: stale.ID, Kind: graph.EdgeCalls, Line: i + 1, FilePath: file}
	}
	h.AddBatch([]*graph.Node{stale}, edges)
	session := h.NewWithdrawalSession(string(graphview.CapSyntaxGraph))
	session.AfterCommit = func(*store_sqlite.Store) error { return store_sqlite.ErrWarmupWALPressure }
	err = session.WithdrawPayload(ctx, &store_sqlite.PayloadWithdrawal{Edges: edges, NodeIDs: []string{stale.ID}})
	require.ErrorIs(t, err, store_sqlite.ErrWarmupWALPressure)
	require.Greater(t, h.EdgeCount(), 0)
	require.Less(t, h.EdgeCount(), len(edges))
	// A live leader's marker must never cause a follower to reject the build.
	follower, leader, ready, joinErr := f.store.JoinPayloadBuildFlight(ctx, id, true)
	require.NoError(t, joinErr)
	require.False(t, leader || ready)
	flight.Complete(err)
	require.ErrorIs(t, follower.Wait(ctx), store_sqlite.ErrWarmupWALPressure)
	retry, _, err := f.builder.Build(ctx, req)
	require.NoError(t, err)
	require.NotEqual(t, id, retry)
	row, found, err := f.store.Catalog().GetViewGeneration(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.ViewGenerationFailed, row.State)
	require.Nil(t, f.store.AtGeneration(retry).GetNode(stale.ID))
	req.Identity.LayerID += "-clean"
	clean, _, err := f.builder.Build(ctx, req)
	require.NoError(t, err)
	builderAssertReadersAgree(t, builderComposed(t, f.store, retry), builderComposed(t, f.store, clean))
}

// Exercise the real failed-build path as well as a lost flight. A checkout
// retaining WAL-refused reservations must reject the partly withdrawn ID;
// a caller that abandoned it immediately must produce the same result.
func TestWithdrawalPressureRetryBuild(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := builderTempDir(t, "retry-closure")
	s := builderOpenStore(t, "retry-closure")
	b := builderNewBuilder(s)
	builderWriteTree(t, root, builderContextScaleTree(150, false))
	builderIndex(t, s, root)
	builderWriteFile(t, root, "hub.go", builderContextScaleTree(150, true)["hub.go"])
	target, err := source.NewFilesystemSource(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	req := BuildRequest{Identity: fastPathGenerationIdentity("interrupted"), Base: s, Target: target, RootPath: root, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix, Changes: []LayerPathChange{{Path: "hub.go", Kind: LayerPathModified}}}
	var interrupted int64
	b.withdrawalCommitted = func(h *store_sqlite.Store) error {
		interrupted = h.ViewGeneration()
		require.NotEmpty(t, h.GetRepoNodes(builderRepoPrefix))
		return fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
	}
	id, _, err := b.Build(t.Context(), req)
	require.ErrorIs(t, err, store_sqlite.ErrWarmupWALPressure)
	require.NotZero(t, interrupted)
	require.Equal(t, id, interrupted)
	b.withdrawalCommitted = nil
	next, report, err := b.Build(t.Context(), req)
	require.NoError(t, err)
	require.NotEqual(t, id, next)
	require.False(t, report.ContextHeldInMemory)
	require.NotEmpty(t, report.ContextPaths)
	old, found, err := s.Catalog().GetViewGeneration(t.Context(), id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.ViewGenerationFailed, old.State)
	req.Identity.LayerID = "clean"
	clean, _, err := b.Build(t.Context(), req)
	require.NoError(t, err)
	builderAssertReadersAgree(t, builderComposed(t, s, next), builderComposed(t, s, clean))
}
