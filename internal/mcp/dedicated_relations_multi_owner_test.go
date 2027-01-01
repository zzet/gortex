//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/reconcile"
)

type multiOwnerRelationWatcher struct{ watchedTierFixture }

func (*multiOwnerRelationWatcher) TierAuthority(prefix string) bool {
	return prefix == "repo" || prefix == "sibling"
}

// The sibling has a catalog binding but no serving lease until the test registers it.
func multiOwnerRelationFixture(t *testing.T) (*viewStack, graphview.RepositoryOwner) {
	t.Helper()
	stack := buildViewStack(t, false, true, false)
	primary := viewTestOwner()
	primary.GraphID = stack.graphID
	require.NoError(t, stack.leases.RegisterRepositoryOwner(primary))
	sibling := graphview.RepositoryOwner{
		GraphID: indexer.GraphIDFor("sibling"), CheckoutID: "co-sibling", Incarnation: "inc-sibling", RepoPrefix: "sibling",
	}
	catalog := stack.store.Catalog()
	require.NoError(t, catalog.UpsertCheckout(t.Context(), store_sqlite.Checkout{
		CheckoutID: sibling.CheckoutID, Incarnation: sibling.Incarnation, FamilyID: viewTestFamily,
		RootPath: stack.siblingRoot, AdminName: "sibling", State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}))
	require.NoError(t, catalog.UpsertDedicatedGraph(t.Context(), store_sqlite.DedicatedGraph{
		GraphID: sibling.GraphID, OwnerCheckoutID: sibling.CheckoutID, RepoPrefix: sibling.RepoPrefix,
		FamilyID: viewTestFamily, State: reconcile.GraphStateReady,
	}))
	mi := stack.srv.multiIndexer
	mi.SetOutputGenerationAuthority(indexer.NewOutputGenerationAuthority(stack.leases))
	mi.CompleteStartupRelations()
	stack.srv.SetWatcher(&multiOwnerRelationWatcher{})
	return stack, sibling
}

func TestDedicatedFreshRelationsCertifySecondAutoOwner(t *testing.T) {
	stack, sibling := multiOwnerRelationFixture(t)

	// The target and CWD are in repo, but the shared reader can also see
	// sibling. Its new source must be discovered before serving the leaf.
	path := filepath.Join(stack.siblingRoot, "late.go")
	require.NoError(t, os.WriteFile(path, []byte("package sibling\nfunc Added() {}\n"), 0o644))
	call := func(removeDuringRead bool) *mcp.CallToolResult {
		t.Helper()
		args := strictRelationArgs(5 * time.Second)
		args["id"] = "repo/edit.go::Old"
		res, err := stack.callWithView(t, stack.repoRoot, "get_callers", args, func(ctx context.Context) (*mcp.CallToolResult, error) {
			node := stack.srv.readerFor(ctx).GetNode("sibling/late.go::Added")
			require.NotNil(t, node, "the shared reader missed the second owner's edit")
			if removeDuringRead {
				require.NoError(t, os.Remove(path))
			}
			return mcp.NewToolResultText(`{"callers":["` + node.ID + `"]}`), nil
		})
		require.NoError(t, err)
		return res
	}
	require.True(t, call(false).IsError, "AUTO ran without admission to the sibling")
	require.NoError(t, stack.leases.RegisterRepositoryOwner(sibling))
	fresh := call(false)
	require.False(t, fresh.IsError, resultText(fresh))
	require.Equal(t, true, resultFreshness(t, fresh)["fresh"])
	require.Contains(t, resultText(fresh), "sibling/late.go::Added")
	stale := call(true)
	assertToolError(t, stale, graphview.CodeViewBuilding)
	require.NotContains(t, resultText(stale), "sibling/late.go::Added")
}

func TestDedicatedRelationOwnersCancelAndJoinOnFailure(t *testing.T) {
	for _, failure := range []string{"error", "panic"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				read := dedicatedRelationRead{owners: make([]dedicatedRelationOwner, 2)}
				started, stopped := make(chan struct{}), make(chan struct{})
				run := func() error {
					return read.forEachOwner(ctx, func(ctx context.Context, i int, _ *dedicatedRelationOwner) error {
						if i == 0 {
							close(started)
							<-ctx.Done()
							time.Sleep(time.Millisecond) // cleanup still needs the request's pins
							close(stopped)
							return ctx.Err()
						}
						<-started
						if failure == "panic" {
							panic(graphview.ErrBaseCorpusChanged)
						}
						return graphview.ErrBaseCorpusChanged
					})
				}
				if failure == "panic" {
					require.PanicsWithValue(t, graphview.ErrBaseCorpusChanged, func() { _ = run() })
				} else {
					require.ErrorIs(t, run(), graphview.ErrBaseCorpusChanged)
				}
				require.NoError(t, ctx.Err(), "the first owner waited for the request deadline")
				select {
				case <-stopped:
				default:
					t.Fatal("request could release its pins while another owner was still using them")
				}
			})
		})
	}
}
