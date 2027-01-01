//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/reach"
)

func callImpactFiles(t *testing.T, s *Server, files any, output map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
		"operation": "impact", "target": map[string]any{"files": files}, "output": output,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	return res
}

func TestChangeImpactFilesSharedCallersAndTests(t *testing.T) {
	s, root := newRelationFixture(t)
	const testID = "shared_test.go::TestBoth"
	s.graph.AddNode(&graph.Node{ID: testID, Kind: graph.KindFunction, Name: "TestBoth", FilePath: "shared_test.go"})
	for _, id := range []string{targetID(t, s), "other.go::Other"} {
		s.graph.AddEdge(&graph.Edge{From: testID, To: id, Kind: graph.EdgeCalls})
	}
	files := []any{"target.go", "other.go", "caller.go", "./target.go", filepath.Join(root, "other.go")}
	payload := func(output map[string]any) map[string]any {
		output["format"] = "json"
		return unmarshalResult(t, callImpactFiles(t, s, files, output))
	}
	p := payload(map[string]any{})
	require.Equal(t, true, p["complete"], p)
	require.Equal(t, float64(2), p["total_affected"], p)
	require.Equal(t, []any{"shared_test.go"}, p["test_files"])
	deps := p["by_depth"].(map[string]any)["1"].([]any)
	var ids []any
	for _, dep := range deps {
		ids = append(ids, dep.(map[string]any)["id"])
	}
	// Caller is also in a selected file. A single flat all-seeds walk
	// would incorrectly suppress it.
	require.ElementsMatch(t, []any{testID, "caller.go::Caller"}, ids)
	rows := p["files"].([]any)
	require.Len(t, rows, 3)
	for i, file := range []string{"target.go", "other.go", "caller.go"} {
		row := rows[i].(map[string]any)
		single := unmarshalResult(t, changeFileCall(t, s, "impact", file, nil))
		require.Equal(t, file, row["file"])
		require.Equal(t, "indexed", row["file_state"])
		for _, key := range []string{"risk", "total_affected", "complete"} {
			require.Equal(t, single[key], row[key], "%s %s", file, key)
		}
	}
	page := payload(map[string]any{"limit": 1, "offset": 1})
	require.Equal(t, float64(1), page["by_depth_returned"])
	require.Equal(t, rows, page["files"])
	summary := payload(map[string]any{"summary_only": true})
	require.NotContains(t, summary, "by_depth")
	require.Equal(t, p["by_depth_counts"], summary["by_depth_counts"])
	require.Equal(t, p["test_files"], summary["test_files"])
	require.Equal(t, rows, summary["files"])
}

func TestChangeImpactFilesMixedStates(t *testing.T) {
	s, root := newRelationFixture(t)
	writeUnindexed(t, root, "notes.md", "new notes")
	require.NoError(t, os.Remove(filepath.Join(root, "other.go")))
	s.graph.EvictFile("other.go")
	s.graph.AddNode(&graph.Node{ID: "empty.go", Kind: graph.KindFile, FilePath: "empty.go"})
	files := []string{"target.go", "new.go", "notes.md", "other.go", "empty.go"}
	for i := 0; i < 10; i++ {
		files = append(files, fmt.Sprintf("migration%02d.sql", i))
	}
	p := unmarshalResult(t, callImpactFiles(t, s, files, map[string]any{"format": "json"}))
	require.Equal(t, false, p["complete"])
	require.Equal(t, riskUnknown, p["risk"])
	require.Contains(t, p["summary"], "new file")
	require.NotContains(t, p["summary"], "LOW")
	require.Contains(t, fmt.Sprint(p["by_depth"]), "Caller")
	rows := p["files"].([]any)
	require.Len(t, rows, len(files))
	for i, want := range []string{"indexed", "absent", "not_indexed", "deleted", "no_symbols"} {
		row := rows[i].(map[string]any)
		require.Equal(t, files[i], row["file"])
		require.Equal(t, want, row["file_state"])
		require.Equal(t, i == 0, row["complete"])
		require.Equal(t, want == "absent", row["possible_new_file"] == true)
		if i != 0 {
			require.Equal(t, riskUnknown, row["risk"])
		}
	}
	for _, format := range []string{"json", "gcx", "toon"} {
		res := callImpactFiles(t, s, []string{"new.go"}, map[string]any{"format": format})
		text := toolResultText(res)
		for _, want := range []string{"new.go", "absent", riskUnknown, "possible_new_file", "false"} {
			require.Contains(t, text, want, format)
		}
	}
}

func TestChangeImpactFilesFreshnessIncludesPathsWithoutIDs(t *testing.T) {
	s, root := newRelationFixture(t)
	for i, file := range []string{"caller.go", "new.go", "other.go"} {
		path := writeUnindexed(t, root, file, "package p\n")
		pendingFreshnessReceipt(s, file, "", path, uint64(i+1))
	}
	p := unmarshalResult(t, callImpactFiles(t, s, []string{"target.go", "new.go"}, map[string]any{"format": "json"}))
	require.Equal(t, []any{"caller.go", "new.go"}, p["pending_files"], p)
	require.Equal(t, "pending", p["graph_freshness"])
	require.Equal(t, false, p["complete"])
	require.Equal(t, false, p["files"].([]any)[0].(map[string]any)["complete"])
}

func TestChangeImpactFilesRechecksDefinitionsAfterWait(t *testing.T) {
	s, root := newRelationFixture(t)
	path := writeUnindexed(t, root, "new.go", "package p\nfunc New(){}\n")
	receipt := pendingFreshnessReceipt(s, "new", "", path, 1)
	s.freshnessWaitHook = func() {
		s.freshnessWaitHook = nil
		s.graph.AddNode(&graph.Node{ID: "new.go::New", Kind: graph.KindFunction, Name: "New", FilePath: "new.go"})
		s.graph.AddEdge(&graph.Edge{From: "caller.go::Caller", To: "new.go::New", Kind: graph.EdgeCalls})
		completeFreshnessReceipt(receipt, indexer.MutationResult{Reindexed: true})
	}
	res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
		"operation": "impact", "target": map[string]any{"files": []string{"new.go", "other.go"}},
		"require_fresh": true, "freshness_scope": "relations", "output": map[string]any{"format": "json"},
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	p := unmarshalResult(t, res)
	require.Equal(t, true, p["complete"], p)
	require.Contains(t, fmt.Sprint(p["by_depth"]), "Caller")
}

func TestChangeImpactFilesValidationAndSchema(t *testing.T) {
	s, _ := newRelationFixture(t)
	listed := facadeToolDefinition("change").InputSchema.Properties["target"].(map[string]any)["properties"].(map[string]any)
	require.Equal(t, "array", listed["files"].(map[string]any)["type"])
	for _, spec := range s.capabilityOperations("change") {
		capability := s.facadeCapability(spec, "schema")
		if spec.Hidden || capability["available"] != true {
			continue
		}
		schema := facadeSchemaMapForTest(t, capability["input_schema"])
		target, _ := schema["properties"].(map[string]any)["target"].(map[string]any)
		selectors, _ := target["properties"].(map[string]any)
		for key := range selectors {
			require.Contains(t, listed, key, spec.Operation)
		}
		require.Equal(t, spec.Operation == "impact", selectors["files"] != nil, spec.Operation)
		if spec.Operation == "impact" {
			require.NoError(t, validateFacadeSchema(schema, map[string]any{"operation": "impact", "target": map[string]any{"files": []any{"target.go"}}}, "$"))
		}
	}
	refuse := func(op string, target, opts map[string]any) {
		t.Helper()
		res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{"operation": op, "target": target, "options": opts}))
		require.NoError(t, err)
		require.True(t, res.IsError, "accepted %s %v %v", op, target, opts)
		require.Contains(t, toolResultText(res), "invalid_argument")
	}
	tooMany := make([]string, maxImpactFiles+1)
	for i := range tooMany {
		tooMany[i] = "target.go"
	}
	for _, bad := range []any{nil, "target.go", []any{}, []any{"target.go", nil}, []any{1}, []any{" "}, []any{"../outside"}, []any{filepath.Join(t.TempDir(), "a.go")}, tooMany} {
		refuse("impact", map[string]any{"files": bad}, nil)
	}
	for _, op := range []string{"detect", "guards", "tests", "contract"} {
		refuse(op, map[string]any{"files": []string{"target.go"}}, nil)
	}
	for _, field := range []string{"file", "path", "symbol", "symbols", "id", "ids", "files"} {
		refuse("impact", map[string]any{"files": []string{"target.go"}}, map[string]any{field: "other.go"})
	}
	refuse("impact", map[string]any{"files": []string{"target.go"}, "file": "other.go"}, nil)
}

func TestChangeImpactFilesStrictView(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, _ := dedicatedRelationFixture(t)
	stack.initWorktreeGit(t)
	ctx := WithSessionCWD(t.Context(), stack.repoRoot)
	require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "two,defs.go"), []byte("package repo\nfunc CallsOld() { Old() }\n"), 0644))
	call := func(files ...string) map[string]any {
		t.Helper()
		res, err := stack.srv.mcpServer.GetTool("change").Handler(ctx, makeReq("change", map[string]any{
			"operation": "impact", "target": map[string]any{"files": files},
			"options": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": "json"},
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))
		return resultJSON(t, res)
	}
	both := call("repo/edit.go", "repo/two,defs.go")
	require.Equal(t, true, both["complete"], both)
	require.Contains(t, fmt.Sprint(both["by_depth"]), "CallsOld")
	require.Equal(t, true, both["freshness"].(map[string]any)["fresh"])
	for _, files := range [][]string{{"repo/planned.go"}, {"repo/planned.go", "repo/edit.go"}} {
		p := call(files...)
		require.Equal(t, false, p["complete"], p)
		require.Equal(t, false, p["freshness"].(map[string]any)["fresh"], p)
		require.Equal(t, true, p["files"].([]any)[0].(map[string]any)["possible_new_file"], p)
	}
}

// Publish after the inventory has been read but before settlement sees
// any pending receipts. Keeping the old definition defeats an ID-miss check.
type publishDuringImpactExpansion struct {
	*graph.Graph
	publish func()
}

func (g *publishDuringImpactExpansion) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	rows := g.Graph.GetFileNodesByPaths(paths)
	if g.publish != nil {
		g.publish()
		g.publish = nil
	}
	return rows
}

func TestChangeImpactFilesPublicationBeforeSettlement(t *testing.T) {
	s, root := newRelationFixture(t)
	receipt := pendingFreshnessReceipt(s, "edit", "", filepath.Join(root, "target.go"), 1)
	g := &publishDuringImpactExpansion{Graph: s.graph.(*graph.Graph)}
	g.publish = func() {
		g.AddNode(&graph.Node{ID: "target.go::New", Kind: graph.KindFunction, Name: "New", FilePath: "target.go"})
		g.AddEdge(&graph.Edge{From: "namer.go::Namer", To: "target.go::New", Kind: graph.EdgeCalls})
		completeFreshnessReceipt(receipt, indexer.MutationResult{Reindexed: true})
	}
	s.graph = g
	p := unmarshalResult(t, callImpactFiles(t, s, []string{"target.go", "other.go"}, map[string]any{"format": "json"}))
	require.Nil(t, g.publish)
	require.Equal(t, true, p["complete"], p)
	require.Contains(t, fmt.Sprint(p["by_depth"]), "namer.go::Namer")
	require.Equal(t, float64(2), p["files"].([]any)[0].(map[string]any)["total_affected"])
}

func TestChangeImpactFilesSharesWaitDeadlineWithWalk(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			s, root := newRelationFixture(t)
			synctest.Test(t, func(t *testing.T) {
				pendingFreshnessReceipt(s, "edit", "", filepath.Join(root, "target.go"), 1)
				finish := reach.BeginTopologyMutation(s.graph)
				defer finish(false)
				args := map[string]any{"operation": "impact", "target": map[string]any{"files": []string{"target.go", "other.go"}}, "output": map[string]any{"format": "json"}}
				started := time.Now()
				wait := relationFreshnessWait
				if explicit {
					// Expire before the first fallback poll. The handler must
					// not parse the now-expired deadline as an absent one.
					wait = 20 * time.Millisecond
					args["wait_deadline"] = started.Add(wait).Format(time.RFC3339Nano)
				}
				res, err := s.handleFacade(t.Context(), "change", makeReq("change", args))
				require.NoError(t, err)
				require.False(t, res.IsError, toolResultText(res))
				p := unmarshalResult(t, res)
				require.Equal(t, "pending", p["graph_freshness"], p)
				require.Equal(t, "publication_in_flight", p["reason"], p)
				// Optional polling may leave the last interval for the walk.
				barrier := p["barrier_wait_ms"].(float64)
				require.Positive(t, barrier)
				if explicit {
					require.Equal(t, float64(wait.Milliseconds()), barrier)
				}
				require.Equal(t, wait, time.Since(started), "gate must not start a second wait")
			})
		})
	}
}

func TestChangeImpactFilesUnstartedWalkIsUnknown(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	synctest.Test(t, func(t *testing.T) {
		f := newImpactLimitFixture(t, false, nil)
		// With no usable result from the shared read, no file is scored.
		f.slowWalk = true
		shared := unmarshalResult(t, callImpactFiles(t, f.srv, []string{"repo/handler.go", "repo/types.go"}, map[string]any{"format": "json"}))
		require.Equal(t, true, shared["truncated"], shared)
		for _, row := range shared["files"].([]any) {
			require.Equal(t, riskUnknown, row.(map[string]any)["risk"])
			require.Equal(t, false, row.(map[string]any)["complete"])
		}
		// A lone package uses the live-walk fallback, so the first walk
		// starts and is interrupted while the second never starts.
		f.store.AddNode(&graph.Node{ID: "repo/pkg.go::P", Name: "P", Kind: graph.KindPackage, FilePath: "repo/pkg.go", RepoPrefix: "repo"})
		p := unmarshalResult(t, callImpactFiles(t, f.srv, []string{"repo/handler.go", "repo/pkg.go"}, map[string]any{"format": "json"}))
		rows := p["files"].([]any)
		require.Equal(t, true, p["truncated"], p)
		require.Equal(t, "MEDIUM", rows[0].(map[string]any)["risk"])
		last := rows[1].(map[string]any)
		require.Equal(t, "indexed", last["file_state"])
		require.Equal(t, riskUnknown, last["risk"])
		require.Equal(t, false, last["complete"])
		require.Contains(t, p["summary"], "Files with unknown impact: 1")
	})
}

func TestChangeImpactFilesGCXHashPath(t *testing.T) {
	s, _ := newRelationFixture(t)
	res := callImpactFiles(t, s, []string{"#planned.go", "target.go"}, map[string]any{"format": "gcx"})
	for _, section := range gcxSections(t, toolResultText(res)) {
		if section.Header.Tool == "explain_change_impact.files" {
			require.Len(t, section.Rows, 2)
			require.Equal(t, "#planned.go", section.Rows[0]["file"])
			require.Equal(t, "true", section.Rows[0]["possible_new_file"])
			require.Equal(t, "target.go", section.Rows[1]["file"])
			return
		}
	}
	t.Fatal("missing file verdict section")
}

func TestChangeImpactFilesRequiredTableBudget(t *testing.T) {
	s, root := newRelationFixture(t)
	var files []string
	for i := range 15 {
		file := fmt.Sprintf("%s_%02d.go", strings.Repeat("a", 75), i)
		files = append(files, file)
		s.graph.AddNode(&graph.Node{ID: file + "::F", Name: "F", Kind: graph.KindFunction, FilePath: file})
	}
	for _, state := range []string{"clean", "pending"} {
		if state == "pending" {
			// The retry crosses the compact-to-full freshness label threshold.
			pendingFreshnessReceipt(s, "edit", "", filepath.Join(root, "target.go"), 1)
			files[0] = "target.go"
		}
		for _, format := range []string{"toon", "gcx", "json"} {
			t.Run(state+"/"+format, func(t *testing.T) {
				output := map[string]any{"format": format, "max_bytes": 1024, "summary_only": true}
				res, err := s.handleFacade(t.Context(), "change", makeReq("change", map[string]any{
					"operation": "impact", "target": map[string]any{"files": files}, "output": output,
				}))
				require.NoError(t, err)
				require.True(t, res.IsError, toolResultText(res))
				_, hint, ok := strings.Cut(toolResultText(res), "retry with max_bytes of at least ")
				require.True(t, ok, toolResultText(res))
				var needed int
				_, err = fmt.Sscanf(hint, "%d", &needed)
				require.NoError(t, err)
				require.Greater(t, needed, 1024)
				output["max_bytes"] = needed
				body := toolResultText(callImpactFiles(t, s, files, output))
				require.LessOrEqual(t, len(body), needed)
				if state == "pending" {
					require.Contains(t, body, "pending")
				}
				for _, file := range files {
					require.Contains(t, body, file)
				}
			})
		}
	}
}

type expiredImpactProjection struct {
	*graph.Graph
	cancel     context.CancelFunc
	pointReads int
}

func (r *expiredImpactProjection) GetNodeKindsByIDsContext(ctx context.Context, _ []string) (map[string]graph.NodeKindRow, error) {
	if r.cancel == nil {
		return nil, fmt.Errorf("projection read failed")
	}
	r.cancel()
	return nil, ctx.Err()
}

func (r *expiredImpactProjection) GetNode(id string) *graph.Node {
	r.pointReads++
	return r.Graph.GetNode(id)
}

func TestChangeImpactFilesFailedProjectionDoesNotInventMissingIDs(t *testing.T) {
	reader := &expiredImpactProjection{Graph: graph.New()}
	ids := []string{"target.go::Target", "caller.go::Caller"}
	known, missing := splitImpactFileIDs(t.Context(), reader, ids)
	require.Equal(t, ids, known)
	require.Empty(t, missing)
	require.Zero(t, reader.pointReads)
}

func TestChangeImpactFilesNoPointReadsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := &expiredImpactProjection{Graph: graph.New(), cancel: cancel}
	ids := []string{"target.go::Target", "caller.go::Caller"}
	known, missing := splitImpactFileIDs(ctx, reader, ids)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Zero(t, reader.pointReads)
	require.Equal(t, ids, known)
	require.Empty(t, missing)
}

type cancelOnPackage struct {
	*graph.Graph
	cancel context.CancelFunc
}

func (r *cancelOnPackage) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if len(ids) == 1 && ids[0] == "pkg.go::P" {
		r.cancel()
	}
	return graph.ReadImpactEdges(ctx, r.Graph, ids, q)
}

func TestChangeImpactFilesFallbackKeepsVueTestsBeforeLaterTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := &cancelOnPackage{graph.New(), cancel}
	reader.AddNode(&graph.Node{ID: "panel.vue::Render", FilePath: "panel.vue", Kind: graph.KindFunction})
	reader.AddNode(&graph.Node{ID: "pkg.go::P", FilePath: "pkg.go", Kind: graph.KindPackage})
	reader.AddNode(&graph.Node{ID: "panel.spec.ts", FilePath: "panel.spec.ts", Kind: graph.KindFile})
	reader.AddEdge(&graph.Edge{From: "panel.spec.ts", To: "panel.vue", Kind: graph.EdgeImports})
	batch := &impactFileBatch{files: []fileSymbols{{File: "panel.vue", IDs: []string{"panel.vue::Render"}}, {File: "pkg.go", IDs: []string{"pkg.go::P"}}}}
	result, rows := batch.analyze(ctx, reader, nil, nil, nil)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Contains(t, result.TestFiles, "panel.spec.ts")
	require.True(t, rows[0].Complete)
	require.False(t, rows[1].Complete)
}
