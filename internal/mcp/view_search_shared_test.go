package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// The search half of the routed-view fixture. newViewStack indexes the
// repositories and routes the worktree; this re-routes it at a pair of
// generations that also carry their own FTS rows, which is what the
// production builder writes and what candidate enumeration reads.
const (
	searchCommitLayerID = "layer-search-commit"
	searchDirtyLayerID  = "layer-search-dirty"

	searchNewID    = "repo/edit.go::New"
	searchFreshID  = "repo/added.go::Fresh"
	searchOldID    = "repo/edit.go::Old"
	searchKeeperID = "repo/keep.go::Keeper"
	searchDirtyID  = "repo/keep.go::Dirty"
	searchHiddenID = "repo/hidden.go::Hidden"

	// searchProseQuery reaches every corpus at once and names no symbol, so
	// nothing it returns can have come from the exact-name or substring lanes.
	searchProseQuery = "zephyr scheduler"
)

// searchNode is a fixture symbol carrying the same workspace and project
// binding the real index writes, so the session's scope filter admits it the
// way it admits an indexed one.
func searchNode(id, name, file string, startLine int) *graph.Node {
	n := viewRepoNode(id, name, graph.KindFunction, file, startLine)
	n.WorkspaceID = "main-ws"
	n.ProjectID = "repo"
	return n
}

func newSearchViewStack(t *testing.T) *viewStack {
	t.Helper()
	v := newViewStack(t)

	// The fixture's engine runs on the null backend; candidate enumeration
	// needs the store's own FTS on both sides of the composition.
	v.srv.engine.SetSearch(search.NewSymbolSearcherBackend(v.store))

	// One indexed symbol whose file a generation deletes, plus FTS rows for
	// the corpus symbols the real index already wrote nodes for.
	v.store.AddBatch([]*graph.Node{
		viewFileNode("repo/hidden.go", 6),
		searchNode(searchHiddenID, "Hidden", "repo/hidden.go", 3),
	}, nil)
	indexSearchSymbols(t, v.store, map[string]string{
		searchOldID:    "old zephyr scheduler",
		searchKeeperID: "keeper zephyr scheduler",
		searchHiddenID: "hidden zephyr scheduler",
	})
	if hits, err := v.store.SearchSymbols(searchProseQuery, 10); err != nil || len(hits) == 0 {
		t.Fatalf("the indexed corpus answers nothing: hits=%d err=%v", len(hits), err)
	}

	commit := writeSearchCommitGeneration(t, v.store, v.graphID)
	dirty := writeSearchDirtyGeneration(t, v.store, v.graphID, commit)
	routeViewCheckout(t, v.store, v.graphID, commit, dirty, store_sqlite.RouteActive)
	v.commit, v.dirty = commit, dirty
	return v
}

func indexSearchSymbols(t *testing.T, handle *store_sqlite.Store, tokensByID map[string]string) {
	t.Helper()
	for id, tokens := range tokensByID {
		if err := handle.UpsertSymbolFTS(id, tokens); err != nil {
			t.Fatalf("UpsertSymbolFTS(%s): %v", id, err)
		}
	}
}

// writeSearchCommitGeneration republishes the commit slot with an FTS corpus:
// edit.go renamed, added.go new, hidden.go deleted.
func writeSearchCommitGeneration(t *testing.T, store *store_sqlite.Store, graphID string) int64 {
	t.Helper()
	generationID, handle, err := store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind:      "dedicated_graph",
		GraphID:        graphID,
		LayerID:        searchCommitLayerID,
		CheckoutID:     viewTestWorktree,
		GenerationKind: "commit",
		TreeOID:        "tree-search-commit",
		CreatedAt:      5000,
	})
	if err != nil {
		t.Fatalf("BeginPayloadGeneration(commit): %v", err)
	}
	handle.AddBatch([]*graph.Node{
		viewFileNode("repo/edit.go", 8),
		viewFileNode("repo/added.go", 6),
		searchNode(searchNewID, "New", "repo/edit.go", 3),
		searchNode(searchFreshID, "Fresh", "repo/added.go", 3),
	}, nil)
	indexSearchSymbols(t, handle, map[string]string{
		searchNewID:   "new zephyr scheduler",
		searchFreshID: "fresh zephyr scheduler",
	})
	appendSearchContent(t, handle, "repo/added.go", "repo/added.go::doc#1", "zephyr scheduler notes for the added file")
	if err := handle.SetFileMasks([]store_sqlite.FileMask{
		{RepoPrefix: "repo", FilePath: "repo/edit.go", Mode: store_sqlite.OwnershipReplace},
		{RepoPrefix: "repo", FilePath: "repo/added.go", Mode: store_sqlite.OwnershipReplace},
		{RepoPrefix: "repo", FilePath: "repo/hidden.go", Mode: store_sqlite.OwnershipDelete},
	}); err != nil {
		t.Fatalf("SetFileMasks(commit): %v", err)
	}
	if err := store.PublishPayloadGeneration(context.Background(), generationID, 6000); err != nil {
		t.Fatalf("PublishPayloadGeneration(commit): %v", err)
	}
	return generationID
}

// writeSearchDirtyGeneration republishes the working-tree slot: keep.go
// re-derived with Keeper moved and Dirty added, the symbol that exists in this
// generation and nowhere else.
func writeSearchDirtyGeneration(t *testing.T, store *store_sqlite.Store, graphID string, base int64) int64 {
	t.Helper()
	generationID, handle, err := store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind:        "dedicated_graph",
		GraphID:          graphID,
		LayerID:          searchDirtyLayerID,
		CheckoutID:       viewTestWorktree,
		GenerationKind:   "dirty",
		BaseGenerationID: base,
		TreeOID:          "tree-search-dirty",
		CreatedAt:        7000,
	})
	if err != nil {
		t.Fatalf("BeginPayloadGeneration(dirty): %v", err)
	}
	handle.AddBatch([]*graph.Node{
		viewFileNode("repo/keep.go", 9),
		searchNode(searchKeeperID, "Keeper", "repo/keep.go", 70),
		searchNode(searchDirtyID, "Dirty", "repo/keep.go", 80),
	}, nil)
	indexSearchSymbols(t, handle, map[string]string{
		searchKeeperID: "keeper zephyr scheduler",
		searchDirtyID:  "dirty zephyr scheduler",
	})
	if err := handle.SetFileMasks([]store_sqlite.FileMask{
		{RepoPrefix: "repo", FilePath: "repo/keep.go", Mode: store_sqlite.OwnershipReplace},
	}); err != nil {
		t.Fatalf("SetFileMasks(dirty): %v", err)
	}
	if err := store.PublishPayloadGeneration(context.Background(), generationID, 8000); err != nil {
		t.Fatalf("PublishPayloadGeneration(dirty): %v", err)
	}
	return generationID
}

func appendSearchContent(t *testing.T, handle *store_sqlite.Store, filePath, nodeID, body string) {
	t.Helper()
	if err := handle.AppendContent("repo", []graph.ContentFTSItem{
		{NodeID: nodeID, FilePath: filePath, Ordinal: 1, Body: body},
	}); err != nil {
		t.Fatalf("AppendContent(%s): %v", filePath, err)
	}
}

// routedArgs names the worktree explicitly, from a session sitting in the
// repository. The automatic (cwd) binding routes the same view — see
// TestRoutedSearchFromTheWorktreeCWD, which drives the same composition with
// no selector at all — so the two arms differ only in how the view is chosen.
func routedArgs() map[string]any {
	return map[string]any{"view": map[string]any{
		"kind": "worktree", "checkout_id": viewTestWorktree,
	}}
}

// searchIDs runs one routed request through the whole tool middleware and
// returns the node IDs the engine produced for it, in rank order.
func (v *viewStack) searchIDs(t *testing.T, query string) []string {
	t.Helper()
	var ids []string
	_, err := v.callWithView(t, v.repoRoot, "search_symbols", routedArgs(),
		func(ctx context.Context) (*mcplib.CallToolResult, error) {
			for _, n := range v.srv.engineFor(ctx).SearchSymbols(query, 30) {
				ids = append(ids, n.ID)
			}
			return mcplib.NewToolResultText(`{"ok":true}`), nil
		})
	if err != nil {
		t.Fatalf("routed request failed: %v", err)
	}
	return ids
}

func hasID(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func searchToolRequest(query string) mcplib.CallToolRequest {
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": query, "limit": 30}
	return req
}

func singleTextOrFail(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	text, ok := singleTextContent(res)
	if !ok {
		t.Fatalf("the tool returned no text content")
	}
	var probe map[string]any
	if err := json.Unmarshal([]byte(text), &probe); err != nil {
		t.Fatalf("the tool returned non-JSON text: %v", err)
	}
	return text
}
