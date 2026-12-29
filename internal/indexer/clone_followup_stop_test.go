//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// cancelOnRepoRead ends the build as soon as it asks for the repository's nodes
// and counts what is read after that.
type cancelOnRepoRead struct {
	graph.Reader
	cancel context.CancelFunc
	read   int
}

func (r *cancelOnRepoRead) GetRepoNodes(repo string) []*graph.Node {
	return r.GetRepoNodesContext(context.Background(), repo)
}

func (r *cancelOnRepoRead) GetRepoNodesContext(ctx context.Context, repo string) []*graph.Node {
	r.cancel()
	nodes := graph.RepoNodesContext(ctx, r.Reader, repo)
	r.read = len(nodes)
	return nodes
}

// canceledAfter reports a cancel from its looks-th look on.
type canceledAfter struct {
	context.Context
	looks atomic.Int64
}

func (c *canceledAfter) Err() error {
	if c.looks.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

// A follow-up that was told to stop does not read on through the repository and
// does not compare the bodies that are left: a save waits for its lane.
func TestACanceledCloneFollowupStops(t *testing.T) {
	const bodies = 60
	t.Run("reading all nodes", func(t *testing.T) {
		store := builderOpenStore(t, "clone-followup-stop")
		nodes := make([]*graph.Node, bodies)
		for i := range nodes {
			id := fmt.Sprintf("repo/a.go::F%02d", i)
			nodes[i] = &graph.Node{ID: id, Kind: graph.KindFunction, Name: id, RepoPrefix: "repo", FilePath: "repo/a.go", StartLine: i + 1}
		}
		store.AddBatch(nodes, nil)
		require.Len(t, store.GetRepoNodes("repo"), bodies)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		base := &cancelOnRepoRead{Reader: store, cancel: cancel}
		dw := graph.NewDeltaWriter(commitLayerBase{Reader: base, cloneCorpusBase: store}, nil)
		_, err := prepareCloneFollowup(ctx, commitLayerBase{Reader: base, cloneCorpusBase: store}, dw, store, nil, "repo", 0.8)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, base.read, "nodes were read after the cancel")
	})
	t.Run("comparing bodies", func(t *testing.T) {
		scratch := graph.New()
		nodes := make([]*graph.Node, bodies)
		rows := make([]graph.CloneCorpusRow, bodies)
		shingles := make([]uint64, 200)
		for i := range shingles {
			shingles[i] = uint64(i + 1)
		}
		for i := range nodes {
			id := fmt.Sprintf("repo/a.go::F%02d", i)
			nodes[i] = &graph.Node{ID: id, Kind: graph.KindFunction, RepoPrefix: "repo", FilePath: "repo/a.go", StartLine: i + 1}
			rows[i] = graph.CloneCorpusRow{NodeID: id, RepoPrefix: "repo", Shingles: shingles, TokenCount: 60}
		}
		scratch.AddBatch(nodes, nil)
		require.NoError(t, scratch.BulkSetCloneCorpus("repo", rows))
		const looks = 20
		ctx := &canceledAfter{Context: t.Context()}
		ctx.looks.Store(looks)
		stats, baseline := detectClonesAndEmitEdgesWithBaselineCtx(graph.WithCancellableScans(ctx), scratch, "repo", 0.8, nil)
		require.LessOrEqual(t, stats.Pairs, looks, "bodies were compared after the cancel")
		require.False(t, baseline.complete)
		require.Zero(t, scratch.EdgeCount())

		// A pass that goes on after a cancel still gets every pair.
		ctx.looks.Store(looks)
		stats, _ = detectClonesAndEmitEdgesWithBaselineCtx(ctx, scratch, "repo", 0.8, nil)
		require.Equal(t, bodies*(bodies-1)/2, stats.Pairs)
	})
}
