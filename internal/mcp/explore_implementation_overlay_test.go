//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

func requireExploreImplementationStoreParity(t *testing.T, store graph.Store) {
	t.Helper()
	fixture := newExploreImplementationStoreFixture()
	addExploreImplementationFixtureToStore(store, fixture)
	server := &Server{engine: query.NewEngine(store)}

	expanded := server.expandImplementationTargets(
		context.Background(), []exploreTarget{{node: fixture.seed, score: 1}}, graph.LocalizationNodeScope{},
	)
	if len(expanded) != 2 || expanded[0].node.ID != fixture.seed.ID || expanded[1].node.ID != fixture.member.ID {
		t.Fatalf("implementation expansion = %#v", expanded)
	}
	if !exploreImplementationAnswerBlocked(
		context.Background(), "find concrete implementation", []exploreTarget{{node: fixture.seed}},
		store, graph.LocalizationNodeScope{},
	) {
		t.Fatal("abstract-only implementation head did not block answer_ready")
	}

	folded := server.foldMemberOwners(context.Background(), []exploreTarget{
		{node: fixture.foldA, score: 1},
		{node: fixture.foldB, score: .9},
	}, graph.LocalizationNodeScope{})
	if len(folded) != 3 || folded[0].node.ID != fixture.foldOwner.ID {
		t.Fatalf("owner fold = %#v", folded)
	}
}

func TestImplementationRecoveryGraphSQLiteParity(t *testing.T) {
	t.Run("graph", func(t *testing.T) {
		requireExploreImplementationStoreParity(t, graph.New())
	})
	t.Run("sqlite", func(t *testing.T) {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "implementation.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := store.Close(); err != nil {
				t.Errorf("close sqlite store: %v", err)
			}
		}()
		requireExploreImplementationStoreParity(t, store)
	})
}
