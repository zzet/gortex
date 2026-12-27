//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// Two languages that no edit projection covers. The C# source starts with a
// byte order mark and holds directives, so the index records other bytes than
// the disk holds.
var unprojectedReadLanguages = []struct {
	name, ext, declared string
	source              func(method string) string
}{
	{"ruby", ".rb", "def ", func(method string) string {
		return "class Widget\n  def " + method + "\n    1\n  end\nend\n"
	}},
	{"csharp", ".cs", "int ", func(method string) string {
		return "\ufeffnamespace Shop\n{\n#if DEBUG\n#endif\n    public class Widget\n    {\n        public int " + method + "() { return 1; }\n    }\n}\n"
	}},
}

// A linked worktree answers for a file whose language has no projection from
// its own view, as long as the view holds the bytes on disk.
func TestLinkedWorktreeReadsFilesWithoutProjection(t *testing.T) {
	linkedPendingEnv(t)
	gate := indexer.NewViewBuildGate()
	gate.Open()
	write := func(root, name, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o644))
	}
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(lifecycle *indexer.CheckoutLifecycle, worktree string) {
		lifecycle.SetBuildGate(gate)
		primary := filepath.Join(filepath.Dir(worktree), "repo")
		write(primary, "same.go", "package repo\n\nfunc Steady() {}\n")
		for _, lang := range unprojectedReadLanguages {
			write(primary, "same"+lang.ext, lang.source("steady"))
			write(primary, "own"+lang.ext, lang.source("from_main"))
			write(primary, "edited"+lang.ext, lang.source("indexed"))
		}
		checkoutMutationGit(t, primary, "add", "-A")
		checkoutMutationGit(t, primary, "commit", "-m", "sources")
		checkoutMutationGit(t, worktree, "merge", "--ff-only", "main")
		for _, lang := range unprojectedReadLanguages {
			write(worktree, "own"+lang.ext, lang.source("from_branch"))
			checkoutMutationGit(t, worktree, "add", "own"+lang.ext)
		}
		checkoutMutationGit(t, worktree, "commit", "-m", "own version")
	})
	// The proof shares the read's budget, which a busy test host can use up.
	session := func(root string) context.Context {
		ctx := WithSessionCWD(WithSessionID(t.Context(), "unprojected-reader"), root)
		return context.WithValue(ctx, projectedReadBudgetKey{}, 20*time.Second)
	}
	// answers asks every tool that reads one file or symbol of it.
	answers := func(t *testing.T, file, method string) map[string]*mcplib.CallToolResult {
		t.Helper()
		id := file + "::Widget." + method
		out := map[string]*mcplib.CallToolResult{}
		for tool, args := range map[string]map[string]any{
			"get_file_summary":    {"path": file},
			"get_editing_context": {"path": file},
			"get_symbol":          {"id": id},
			"get_symbol_source":   {"id": id},
			"batch_symbols":       {"ids": id},
		} {
			args["format"] = "json"
			registered := f.srv.mcpServer.GetTool(tool)
			require.NotNil(t, registered, tool)
			result, err := registered.Handler(session(f.worktree), makeReq(tool, args))
			require.NoError(t, err, tool)
			out[tool] = result
		}
		return out
	}

	for _, lang := range unprojectedReadLanguages {
		for _, tc := range []struct{ name, file, method, absent string }{
			{"unchanged file", "same", "steady", "from_main"},
			{"file of the worktree's own commit", "own", "from_branch", "from_main"},
		} {
			t.Run(lang.name+", "+tc.name, func(t *testing.T) {
				for tool, result := range answers(t, "repo/"+tc.file+lang.ext, tc.method) {
					text := viewResultText(t, result)
					require.False(t, result.IsError, "%s: %s", tool, text)
					require.Contains(t, text, tc.method, tool)
					require.NotContains(t, text, tc.absent, tool)
					if tool == "get_symbol_source" {
						require.Contains(t, text, lang.declared+tc.method)
					}
					requireWithdrawnTreeAnswer(t, f, tool, result)
				}
			})
		}
	}

	// reads lists what one file's check reads from the selected view.
	reads := func(t *testing.T, file string) []string {
		t.Helper()
		recorder := &selectedReadRecorder{}
		result, err := f.srv.wrapToolHandler(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			view := requestViewFromContext(ctx)
			selected := view.reader
			recorder.Reader = selected
			view.reader, view.materialized.Reader = recorder, recorder
			defer func() { view.reader, view.materialized.Reader = selected, selected }()
			checked, err := f.srv.ensureProjected(ctx, []string{file})
			require.NoError(t, err)
			require.Empty(t, requestProjectionLayers(checked), "the selected view answers")
			require.Empty(t, requestDeferredProjectionFiles(checked))
			return mcplib.NewToolResultText(`{"ok":true}`), nil
		})(session(f.worktree), makeReq("get_file_summary", map[string]any{"path": file}))
		require.NoError(t, err)
		require.False(t, result.IsError, viewResultText(t, result))
		return recorder.reads
	}
	t.Run("a projected language is checked as before", func(t *testing.T) {
		require.Equal(t, []string{"inventory", "nodes", "inventory", "inventory"}, reads(t, "repo/same.go"))
		require.Equal(t, []string{"inventory"}, reads(t, "repo/same.rb"))
	})

	t.Run("changed on disk and not indexed yet", func(t *testing.T) {
		holdWorktreePublication(t, gate)
		for _, lang := range unprojectedReadLanguages {
			file := "repo/edited" + lang.ext
			write(f.worktree, "edited"+lang.ext, "\n\n"+lang.source("unpublished"))
			for tool, result := range answers(t, file, "indexed") {
				text := viewResultText(t, result)
				require.True(t, result.IsError, "%s answered with old lines: %s", tool, text)
				require.Contains(t, text, "file graph pending for "+file, tool)
			}
			require.Nil(t, liveEntry(pendingFileProjections, filepath.Join(f.worktree, "edited"+lang.ext)))
		}
	})
}

// selectedReadRecorder notes the checked reads of one selected view.
type selectedReadRecorder struct {
	graph.Reader
	reads []string
}

func (r *selectedReadRecorder) ReadConstantValueProjectionContext(ctx context.Context, ids []string, files []graph.ConstantFileKey) (graph.ConstantValueProjection, error) {
	r.reads = append(r.reads, "inventory")
	return r.Reader.(graph.ConstantValueProjectionReader).ReadConstantValueProjectionContext(ctx, ids, files)
}

func (r *selectedReadRecorder) LayerContractFileNodesContext(ctx context.Context, repo string, paths []string) (map[string][]*graph.Node, error) {
	r.reads = append(r.reads, "nodes")
	return graph.ContractFileNodesContext(ctx, r.Reader, repo, paths)
}
