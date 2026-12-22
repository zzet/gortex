package mcp

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// adminToolHandler is the shape every handler under test has.
type adminToolHandler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)

// callAdminTool runs one handler and returns its JSON payload.
func callAdminTool(t *testing.T, handler adminToolHandler, args map[string]any) []byte {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = args
	res, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError, "tool failed: %+v", res.Content)
	return []byte(extractTextFromContent(t, res.Content))
}

// checkoutAdminFixture is one tracked repository and the linked worktree
// beside it, with the catalog rows the daemon made of them.
type checkoutAdminFixture struct {
	srv      *Server
	mi       *indexer.MultiIndexer
	catalog  *store_sqlite.Catalog
	dir      string
	main     string
	worktree string
	prefix   string
}

func newCheckoutAdminFixture(t *testing.T) *checkoutAdminFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	srv, mi, catalog, dir := newCatalogMCPServer(t)

	main := filepath.Join(dir, "main-repo")
	gitInitWorktreeRepo(t, main)
	worktree := filepath.Join(dir, "wt")
	gitInit(t, main, "worktree", "add", "-q", "-b", "task", worktree)

	prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": main})
	require.Equal(t, "tracked", status)

	fixture := &checkoutAdminFixture{
		srv: srv, mi: mi, catalog: catalog, dir: dir,
		main: main, worktree: worktree, prefix: prefix,
	}
	// The worktree beside the tracked repository is the family's other
	// checkout. A reconciliation is what mints its identity.
	callAdminTool(t, srv.handleReconcileCheckouts, map[string]any{})
	return fixture
}

// activateWorktree wakes the family's automatic checkout — what a session
// selecting its view does — and waits for its coordinator to come up, so a
// test that needs a live coordinator to count has one. Registration only mints
// the identity; the coordinator is started on demand.
func (f *checkoutAdminFixture) activateWorktree(t *testing.T, familyID string) {
	t.Helper()
	ctx := context.Background()
	checkouts, err := f.catalog.ListCheckouts(ctx, familyID)
	require.NoError(t, err)
	var automatic string
	for i := range checkouts {
		if checkouts[i].EffectiveMode == store_sqlite.CheckoutModeAutomatic {
			automatic = checkouts[i].CheckoutID
		}
	}
	require.NotEmpty(t, automatic, "the family has no automatic checkout to activate")
	require.True(t, f.srv.lifecycle.ActivateCheckout(automatic, "test select"))
	deadline := time.Now().Add(30 * time.Second)
	for f.srv.lifecycle.LiveCoordinators(familyID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the activated worktree never ran a coordinator")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// quiesce stops the family's build loops.
//
// A live coordinator repoints the route it finds at the layers it builds
// itself: it clears the working-tree slot and puts the route back to pending
// for the length of the rebuild. A test that installs a route by hand and
// then reads it has to stop the loops first, or it races that rebuild.
//
// Closing writes nothing to the catalog — it is about the goroutines — and it
// returns only once a cycle already in flight has finished, so no coordinator
// can touch a route after it.
func (f *checkoutAdminFixture) quiesce(t *testing.T) {
	t.Helper()
	require.NoError(t, f.srv.lifecycle.Close())
}

// families reads the listing tool's answer.
func (f *checkoutAdminFixture) families(t *testing.T, args map[string]any) indexer.FamiliesOverview {
	t.Helper()
	var overview indexer.FamiliesOverview
	require.NoError(t, json.Unmarshal(callAdminTool(t, f.srv.handleListCheckouts, args), &overview))
	return overview
}

// checkoutNamed finds one family's checkout by the name git administers it as.
func checkoutNamed(t *testing.T, family indexer.FamilyOverview, adminName string) indexer.CheckoutOverview {
	t.Helper()
	for _, checkout := range family.Checkouts {
		if checkout.AdminName == adminName {
			return checkout
		}
	}
	t.Fatalf("family %s holds no checkout administered as %q", family.FamilyID, adminName)
	return indexer.CheckoutOverview{}
}

// seedGeneration writes one published generation so a route may name it.
func seedGeneration(t *testing.T, catalog *store_sqlite.Catalog, graphID, checkoutID, kind string) int64 {
	t.Helper()
	id, err := catalog.CreateViewGeneration(context.Background(), store_sqlite.ViewGeneration{
		OwnerKind:      "checkout",
		GraphID:        graphID,
		CheckoutID:     checkoutID,
		GenerationKind: kind,
		State:          store_sqlite.ViewGenerationReady,
	})
	require.NoError(t, err)
	return id
}
