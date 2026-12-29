//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func nameResolveServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t) // pkg/foo.go::Bar, pkg/foo.go::Baz
	// Make "Bar" ambiguous across two files.
	s.graph.AddNode(&graph.Node{ID: "pkg/other.go::Bar", Name: "Bar", Kind: graph.KindFunction, FilePath: "pkg/other.go"})
	// A non-definition node named "Bar" must be ignored.
	s.graph.AddNode(&graph.Node{ID: "pkg/foo.go::Bar#local", Name: "Bar", Kind: graph.KindLocal, FilePath: "pkg/foo.go"})
	s.engine = query.NewEngine(s.graph)
	return s
}

// TestResolveSymbolID_WithoutMultiIndexer_StillAnchorsThePath pins the rung
// order inside resolveSymbolID: the cwd rung needs the multi-repo index to map
// a directory to a repo prefix, the graphRelID rung does not. Returning early
// on a nil multiIndexer skipped both, so a server built without
// MultiRepoOptions — cmd/gortex's eval_recall.go and eval_server.go — lost path
// anchoring entirely.
//
// The absolute-path spelling is deliberate: it exercises the rung on every
// platform, so the linux/macos matrix protects this. On Windows the same rung
// additionally reconciles the separator, which is what graphPathKey exists
// for — filepath.Rel hands back `pkga\a.go` while the store holds
// `pkga/a.go::Foo`, and move_symbol answered "symbol not found" for an
// indexed symbol.
func TestResolveSymbolID_WithoutMultiIndexer_StillAnchorsThePath(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": "package pkga\n\nfunc Foo() int { return 42 }\n",
	})
	require.Nil(t, srv.multiIndexer, "fixture must exercise the nil-multiIndexer path")

	var stored string
	for _, n := range srv.graph.FindNodesByName("Foo") {
		if n != nil && n.Kind == graph.KindFunction {
			stored = n.ID
		}
	}
	require.NotEmpty(t, stored, "fixture must index Foo")

	absID := filepath.Join(dir, "pkga", "a.go") + "::Foo"
	require.Nil(t, srv.graph.GetNode(absID), "the absolute spelling must not be a stored id")

	assert.Equal(t, stored, srv.resolveSymbolID(context.Background(), absID),
		"an absolute-path id must anchor back to the stored id without a multiIndexer")
}

func TestResolveNameToIDs(t *testing.T) {
	s := nameResolveServer(t)
	ctx := context.Background()
	got := s.resolveNameToIDs(ctx, "Bar")
	// Two definitions, the KindLocal excluded, sorted.
	require.Equal(t, []string{"pkg/foo.go::Bar", "pkg/other.go::Bar"}, got)

	// Unique name → single id.
	require.Equal(t, []string{"pkg/foo.go::Baz"}, s.resolveNameToIDs(ctx, "Baz"))
	// No match → nil.
	require.Nil(t, s.resolveNameToIDs(ctx, "Nope"))
}

// get_callers and why read a bare name the way read.symbol does: a member
// by Type.Member, and a placeholder only when nothing indexed has the name.
func TestResolveNameToIDsMatchesTheReadShorthand(t *testing.T) {
	s := nameResolveServer(t)
	for _, n := range []*graph.Node{
		{ID: "pkg/m.go::Server.Close", Name: "Close", Kind: graph.KindMethod, FilePath: "pkg/m.go"},
		{ID: "pkg/m.go::Client.Close", Name: "Close", Kind: graph.KindMethod, FilePath: "pkg/m.go"},
		{ID: "ext::go:os::Baz", Name: "Baz", Kind: graph.KindFunction, FilePath: "external::go:os"},
		{ID: "pkg::stdlib::os::Baz", Name: "Baz", Kind: graph.KindFunction},
		{ID: "ext::go:os::Quux", Name: "Quux", Kind: graph.KindFunction, FilePath: "external::go:os"},
	} {
		s.graph.AddNode(n)
	}
	s.engine = query.NewEngine(s.graph)
	ctx := context.Background()

	require.Equal(t, []string{"pkg/m.go::Server.Close"}, s.resolveNameToIDs(ctx, "Server.Close"))
	require.Equal(t, []string{"pkg/foo.go::Baz"}, s.resolveNameToIDs(ctx, "Baz"))
	require.Equal(t, []string{"ext::go:os::Quux"}, s.resolveNameToIDs(ctx, "Quux"))
}

func TestSymbolTargetArgExactIDWins(t *testing.T) {
	s := nameResolveServer(t)
	// A full id that exists resolves to itself — never reinterpreted as a name,
	// even though "Bar" is ambiguous.
	id, cands := s.resolveSymbolTarget(context.Background(), "pkg/foo.go::Bar")
	assert.Equal(t, "pkg/foo.go::Bar", id)
	assert.Nil(t, cands)
}

func TestGetCallersUniqueBareName(t *testing.T) {
	s := nameResolveServer(t)
	// "Baz" is unique → resolves, get_callers proceeds (no disambiguation).
	res := callHandler(t, s.handleGetCallers, map[string]any{"id": "Baz"})
	m := unmarshalResult(t, res)
	if _, ambiguous := m["ambiguous"]; ambiguous {
		t.Errorf("unique bare name should resolve, not disambiguate: %+v", m)
	}
}

func TestGetCallersBareNameDisambiguation(t *testing.T) {
	s := nameResolveServer(t)
	// "Bar" is ambiguous → disambiguation result with both candidates.
	res := callHandler(t, s.handleGetCallers, map[string]any{"id": "Bar"})
	m := unmarshalResult(t, res)
	require.Equal(t, true, m["ambiguous"])
	require.Equal(t, "Bar", m["name"])
	cands, ok := m["candidates"].([]any)
	require.True(t, ok, "candidates should be a list, got %T", m["candidates"])
	require.Len(t, cands, 2)
}

// A repository can have a top folder with its own name. The paths in it start
// like full ones, so an id copied from there must find its symbol too, in the
// main checkout and in a linked worktree. The id as written always comes first,
// also while the graph is behind the root file, and a change never goes to the
// folder's file while the root has a file of that name.
func TestSymbolIDInFolderNamedLikeItsRepository(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	primary, worktree := filepath.Join(base, "repo"), filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(filepath.Join(primary, "repo"), 0o755))
	for name, body := range map[string]string{
		".gortex.yaml":  "workspace: folder-named-like-repository\n",
		"stop.go":       "package root\n\nfunc OnlyRoot() int { return 1 }\n\nfunc Both() int { return 10 }\n",
		"repo/stop.go":  "package repo\n\nfunc OnlyFolder() int { return 2 }\n\nfunc Both() int { return 20 }\n\nfunc Later() int { return 6 }\n",
		"repo/inner.go": "package repo\n\nfunc OnlyInner() int { return 3 }\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(primary, filepath.FromSlash(name)), []byte(body), 0o644))
	}
	checkoutMutationGit(t, primary, "init", "--initial-branch=main")
	checkoutMutationGit(t, primary, "add", "-A")
	checkoutMutationGit(t, primary, "commit", "-m", "base")
	checkoutMutationGit(t, primary, "worktree", "add", "-b", "feature", worktree)
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "repo", "inner.go"),
		[]byte("package repo\n\nfunc OnlyInner() int { return 33 }\n"), 0o644))
	f := openRealCheckoutMutationFixture(t, base, nil, nil)

	// Above the repository, repo/inner.go is a file in its root.
	above := WithSessionCWD(WithSessionID(t.Context(), "folder-named-like-repository-above"), base)
	require.Equal(t, "repo/inner.go::OnlyInner", f.srv.resolveSymbolID(above, "repo/inner.go::OnlyInner"))

	callIn := func(t *testing.T, root, tool string, handler server.ToolHandlerFunc, args map[string]any) (string, bool) {
		req := mcplib.CallToolRequest{}
		req.Params.Name = tool
		req.Params.Arguments = cloneArgsWith(args, map[string]any{"format": "json"})
		ctx := WithSessionCWD(WithSessionID(t.Context(), "folder-named-like-repository-"+filepath.Base(root)), root)
		res, err := f.srv.wrapToolHandler(handler)(ctx, req)
		require.NoError(t, err)
		return viewResultText(t, res), !res.IsError
	}
	foundIn := func(t *testing.T, root, id string) string {
		text, ok := callIn(t, root, "get_symbol_source", f.srv.handleGetSymbolSource, map[string]any{"id": id})
		if !ok {
			return ""
		}
		var source struct{ ID string }
		require.NoError(t, json.Unmarshal([]byte(text), &source), text)
		return source.ID
	}
	// A busy file can be refused at first. The first answer has to be right.
	firstFoundIn := func(t *testing.T, root, id string) string {
		var got string
		require.Eventually(t, func() bool {
			got = foundIn(t, root, id)
			return got != ""
		}, 20*time.Second, 50*time.Millisecond, id)
		return got
	}

	for _, root := range []string{worktree, primary} {
		t.Run(filepath.Base(root), func(t *testing.T) {
			call := func(tool string, handler server.ToolHandlerFunc, args map[string]any) (string, bool) {
				return callIn(t, root, tool, handler, args)
			}
			found := func(id string) string { return foundIn(t, root, id) }
			writeRootFile := func(body string) {
				require.NoError(t, os.WriteFile(filepath.Join(root, "stop.go"), []byte(body), 0o644))
			}
			content := func(name string) string {
				raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
				require.NoError(t, err)
				return string(raw)
			}

			for id, want := range map[string]string{
				"repo/inner.go::OnlyInner":     "repo/repo/inner.go::OnlyInner",
				"repo/stop.go::OnlyFolder":     "repo/repo/stop.go::OnlyFolder",
				"repo/repo/stop.go::Both":      "repo/repo/stop.go::Both",
				"repo/stop.go::Both":           "repo/stop.go::Both",
				"stop.go::OnlyRoot":            "repo/stop.go::OnlyRoot",
				"repo/repo/stop.go::OnlyInner": "",
				// This one names the root file, which has no such function.
				"stop.go::OnlyFolder": "",
			} {
				require.Equal(t, want, found(id), id)
			}

			// Another program writes the root file: its text decides at once.
			original := content("stop.go")
			require.Equal(t, "repo/repo/stop.go::Later", firstFoundIn(t, root, "repo/stop.go::Later"))
			writeRootFile(original + "\nfunc Later() int { return 7 }\n")
			require.Equal(t, "repo/stop.go::Later", firstFoundIn(t, root, "repo/stop.go::Later"))
			writeRootFile(original)
			require.Equal(t, "repo/repo/stop.go::Later", firstFoundIn(t, root, "repo/stop.go::Later"))

			// The root has no inner.go, so the id has one meaning only.
			text, ok := call("edit_symbol", f.srv.handleEditSymbol, map[string]any{
				"id": "repo/inner.go::OnlyInner", "old_source": "return", "new_source": "return 1 +"})
			require.True(t, ok, text)
			require.Contains(t, content("repo/inner.go"), "return 1 + 3")

			// It has a stop.go: name the other function, do not change it.
			edit := map[string]any{"id": "repo/stop.go::OnlyFolder", "old_source": "return", "new_source": "return 1 +"}
			text, ok = call("edit_symbol", f.srv.handleEditSymbol, edit)
			require.False(t, ok, text)
			require.Contains(t, text, "repo/repo/stop.go::OnlyFolder")
			text, _ = call("batch_edit", f.srv.handleBatchEdit, map[string]any{"edits": []any{cloneArgsWith(edit, map[string]any{"op": "edit_symbol"})}})
			require.Contains(t, text, "repo/repo/stop.go::OnlyFolder")
			require.NotContains(t, content("repo/stop.go"), "return 1 +")

			// Once the root file has a function of that name, the id means it,
			// whether or not the graph has it yet. When the graph catches up
			// during the edit, that edit is refused and has to be repeated.
			text, ok = call("edit_file", f.srv.handleEditFile, map[string]any{
				"path": "repo/stop.go", "old_string": "func OnlyRoot() int { return 1 }",
				"new_string": "func OnlyRoot() int { return 1 }\n\nfunc OnlyFolder() int { return 5 }"})
			require.True(t, ok, text)
			text, ok = call("edit_symbol", f.srv.handleEditSymbol, edit)
			overtaken := func() bool {
				return !ok && (strings.Contains(text, errSymbolAmbiguous.Error()) || strings.Contains(text, string(ErrCodeSymbolEditPending)))
			}
			for end := time.Now().Add(20 * time.Second); overtaken() && time.Now().Before(end); {
				t.Logf("repeating the refused edit: %s", text)
				time.Sleep(50 * time.Millisecond)
				text, ok = call("edit_symbol", f.srv.handleEditSymbol, edit)
			}
			require.True(t, ok, text)
			require.Contains(t, content("stop.go"), "return 1 + 5")

			// Once it is gone again, the folder's function stays as it is. A
			// linked worktree refuses every delete, so repeat the edit there.
			if root == worktree {
				writeRootFile(original)
				text, ok = call("edit_symbol", f.srv.handleEditSymbol, edit)
				require.False(t, ok, text)
				require.Contains(t, text, "repo/repo/stop.go::OnlyFolder")
				return
			}
			remove := map[string]any{"id": "repo/stop.go::Both", "dry_run": false}
			require.Eventually(t, func() bool {
				text, _ = call("safe_delete_symbol", f.srv.handleSafeDeleteSymbol, remove)
				return !strings.Contains(content("stop.go"), "func Both()")
			}, 20*time.Second, 50*time.Millisecond, text)
			require.Eventually(t, func() bool { return found("repo/stop.go::Both") == "repo/repo/stop.go::Both" },
				20*time.Second, 50*time.Millisecond, "the graph still has the deleted function")
			text, ok = call("safe_delete_symbol", f.srv.handleSafeDeleteSymbol, remove)
			require.False(t, ok, text)
			require.Contains(t, text, "repo/repo/stop.go::Both")
			require.Contains(t, content("repo/stop.go"), "return 20")
		})
	}

	// The worktree still has the function that the main checkout deleted.
	require.Equal(t, "repo/stop.go::Both", firstFoundIn(t, worktree, "repo/stop.go::Both"))
}

// Another workspace can track a repository under a name that is also a folder
// path here. Reading an id as a path in that folder must not reveal it.
func TestSymbolIDInFolderNamedLikeItsRepositoryKeepsForeignRepositoryHidden(t *testing.T) {
	stack := newViewStackWithSibling(t)
	foreign := writeViewRepo(t, filepath.Join(t.TempDir(), "foreign"), "other-ws", map[string]string{
		"x.go": "package foreign\n\nfunc Hidden() {}\n",
	})
	_, err := stack.srv.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Path: foreign, Name: "repo/repo", Workspace: "other-ws"})
	require.NoError(t, err)
	require.NotNil(t, stack.store.GetNode("repo/repo/x.go::Hidden"))
	ctx := sessionCtx("folder-named-like-repository-foreign", stack.repoRoot)
	require.Equal(t, "repo/x.go::Hidden", stack.srv.resolveSymbolID(ctx, "repo/x.go::Hidden"))
}
