//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestRestartLostReceiptsReturnWithoutWaiting(t *testing.T) {
	for _, key := range []string{"receipt", "mutation_id"} {
		t.Run(key, func(t *testing.T) {
			s := newMutationServer()
			req := mcp.CallToolRequest{}
			req.Params.Name = "mutation_status"
			req.Params.Arguments = map[string]any{key: "mutation-100", "require_fresh": true,
				"wait_deadline": time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
			res, err := s.handleMutationStatus(context.Background(), req)
			require.NoError(t, err)
			payload := resultJSON(t, res)
			require.Equal(t, "lost", payload["state"])
			require.Equal(t, false, payload["found"])
			require.Equal(t, true, payload["graph_status_terminal"])
			require.NotContains(t, payload, "graph_freshness")
		})
	}
}

func TestFreshnessFieldsHaveOneProducer(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	keys := map[string]bool{"graph_freshness": true, "file_graph_at": true, "relations_at": true, "derived_at": true}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "freshness_rider.go" {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
				key, _ := strconv.Unquote(literal.Value)
				require.False(t, keys[key], "%s produces tier field %s outside the shared rider", name, key)
			}
			return true
		})
	}
}

func TestRequireFreshWaitsForRelationsOnWatchedPrimary(t *testing.T) {
	s, root := newRelationFixture(t)
	path := filepath.Join(root, "caller.go")
	watcher := &watchedTierFixture{paths: map[string]indexer.MutationTierState{
		path: {Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()},
	}}
	s.SetWatcher(watcher)
	req := mcp.CallToolRequest{}
	req.Params.Name = "get_callers"
	req.Params.Arguments = map[string]any{"id": targetID(t, s), "require_fresh": true, "freshness_scope": "relations"}
	finished := make(chan *mcp.CallToolResult, 1)
	go func() {
		finished <- s.awaitWatchedFreshness(t.Context(), req.Params.Name, req, takeRequestFreshness(&req))
	}()
	select {
	case <-finished:
		t.Fatal("file publication incorrectly certified pending relations")
	case <-time.After(35 * time.Millisecond):
	}
	watcher.mu.Lock()
	state := watcher.paths[path]
	state.RelationsAt = time.Now()
	watcher.paths[path] = state
	watcher.mu.Unlock()
	select {
	case refusal := <-finished:
		require.Nil(t, refusal, "relations are visible even while derived is unfinished")
	case <-time.After(time.Second):
		t.Fatal("relations publication did not release the primary wait")
	}
	require.Empty(t, s.freshnessFor(t.Context(), "relations", []string{targetID(t, s)}, nil).state)
	require.Equal(t, "pending", s.freshnessFor(t.Context(), "derived", []string{targetID(t, s)}, nil).state)
}

func TestFailedPatchLabelsOnlyItsFile(t *testing.T) {
	s, root := newRelationFixture(t)
	s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{
		filepath.Join(root, "other.go"): {Generation: 1, Failed: true},
	}})
	require.Empty(t, s.freshnessFor(t.Context(), "relations", []string{targetID(t, s)}, nil).state)
	label := s.freshnessFor(t.Context(), "relations", nil, []string{"other.go"})
	require.Equal(t, "failed", label.state)
	require.Equal(t, []string{"other.go"}, label.files)
}

func TestVerifyChangeCompactCarriesFreshnessFirstLine(t *testing.T) {
	s, root := newRelationFixture(t)
	s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{
		filepath.Join(root, "caller.go"): {Generation: 1, AckAt: time.Now()},
	}})
	req := mcp.CallToolRequest{}
	req.Params.Name = "verify_change"
	req.Params.Arguments = map[string]any{"changes": `[{"symbol_id":"` + targetID(t, s) + `","new_signature":"func Target()"}]`, "compact": true}
	result, err := s.wrapToolHandler(s.handleVerifyChange)(t.Context(), req)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	require.True(t, strings.HasPrefix(resultText(result), "relations: pending (1 files)\n"), resultText(result))
}

func TestIdleFreshnessIsANoOp(t *testing.T) {
	s, _ := newRelationFixture(t)
	s.SetWatcher(&watchedTierFixture{})
	req := mcp.CallToolRequest{}
	req.Params.Name = "get_callers"
	req.Params.Arguments = map[string]any{"id": targetID(t, s)}
	for _, body := range []string{`{"nodes":[]}`, "no callers", "callers[0]:"} {
		original := mcp.NewToolResultText(body)
		actual := s.decorateToolFreshness(t.Context(), req.Params.Name, req, original)
		require.Same(t, original, actual)
		require.Equal(t, body, resultText(actual))
	}
}

func TestFreshnessRiderLabelsEveryOutputMode(t *testing.T) {
	rider := map[string]any{"freshness_scope": "relations", "graph_freshness": "pending",
		"pending_file_count": 2, "pending_files": []string{"caller.go", "target.go"}}
	for _, body := range []string{"clean: checked 2 callers", "callers[1]{name}:\n  Caller", "[1,2]"} {
		res := decorateResultWithFreshness(mcp.NewToolResultText(body), rider)
		require.Equal(t, "relations: pending (2 files)\n"+body, resultText(res))
	}
	jsonResult := decorateResultWithFreshness(mcp.NewToolResultText(`{"ok":true}`), rider)
	require.Equal(t, "pending", resultJSON(t, jsonResult)["freshness"].(map[string]any)["graph_freshness"])
}

func TestRequireFreshErrorNamesStartupRelationsBlocker(t *testing.T) {
	s, _ := newRelationFixture(t)
	mi := &indexer.MultiIndexer{}
	s.multiIndexer = mi
	mi.BeginParallelBatch()
	defer mi.CompleteStartupRelations()
	ctx := t.Context()
	id := targetID(t, s)

	label := s.freshnessFor(ctx, "relations", []string{id}, nil)
	require.Equal(t, "pending", label.state)
	require.Empty(t, label.files)
	require.True(t, label.crossRepoPending)

	fields := map[string]any{}
	label.apply(fields)
	require.Equal(t, "cross_repo_relations_pending", fields["reason"])
	require.Equal(t, 0, fields["pending_file_count"])

	// A deadline already passed labels with the current elapsed time and
	// no wait: the refusal names the startup blocker instead of ending
	// in an empty file list.
	waited := s.awaitRelationFreshness(ctx, []string{id}, nil, time.Now().Add(-time.Second))
	require.Equal(t, "pending", waited.state)
	text := resultText(waited.requireFreshError())
	require.Contains(t, text, "after waiting")
	require.Contains(t, text, "waiting for cross-repository relations from startup or recovery")
	require.False(t, strings.HasSuffix(text, ": ") || strings.HasSuffix(text, ":") || strings.HasSuffix(text, ";"), text)

	// File scope measures the file tier only; the relations blocker does
	// not leak into it.
	require.Empty(t, s.freshnessFor(ctx, "file", nil, []string{"target.go"}).state)
}

func TestRequireFreshErrorNamesCrossRepoRelationsFromSnapshot(t *testing.T) {
	s, _ := newRelationFixture(t)
	mi := &indexer.MultiIndexer{}
	s.multiIndexer = mi
	finishRecovery := mi.BeginRecoveryRelations()
	captured := s.captureToolFreshness(t.Context())

	// The live blocker clears after capture; the snapshot taken at
	// request admission must still name it.
	finishRecovery()
	require.False(t, mi.RelationsPending())

	id := targetID(t, s)
	label := s.freshnessFor(captured, "relations", []string{id}, nil, []*mutationReceipt{})
	require.Equal(t, "pending", label.state)
	require.Empty(t, label.files)
	require.True(t, label.crossRepoPending)

	fields := map[string]any{}
	label.apply(fields)
	require.Equal(t, "cross_repo_relations_pending", fields["reason"])
	text := resultText(label.requireFreshError())
	require.Contains(t, text, "cross-repository relations")
	require.False(t, strings.HasSuffix(text, ": ") || strings.HasSuffix(text, ":"), text)

	require.Empty(t, s.freshnessFor(t.Context(), "relations", []string{id}, nil).state)
}

func TestRequireFreshErrorKeepsFileBackedAndFailedBlockers(t *testing.T) {
	s, root := newRelationFixture(t)
	s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{
		filepath.Join(root, "caller.go"): {Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()},
		filepath.Join(root, "other.go"):  {Generation: 1, Failed: true},
	}})

	pending := s.freshnessFor(t.Context(), "relations", nil, []string{"caller.go"})
	require.Equal(t, "pending", pending.state)
	require.Equal(t, []string{"caller.go"}, pending.files)
	require.False(t, pending.crossRepoPending)
	pending.waited = 41 * time.Millisecond
	text := resultText(pending.requireFreshError())
	require.Contains(t, text, "after waiting 41 ms: caller.go")
	require.NotContains(t, text, "cross-repository relations")
	require.True(t, strings.HasSuffix(text, "caller.go"), text)

	failed := s.freshnessFor(t.Context(), "relations", nil, []string{"other.go"})
	require.Equal(t, "failed", failed.state)
	require.Equal(t, []string{"other.go"}, failed.files)
	failed.waited = 41 * time.Millisecond
	text = resultText(failed.requireFreshError())
	require.Contains(t, text, "other.go")
	require.Contains(t, text, "terminally failed generations do not recover by waiting")
	require.NotContains(t, text, "cross-repository relations")
	require.NotContains(t, text, ": ;")
}

func TestRequireFreshErrorMergedLabelsKeepBlockers(t *testing.T) {
	fileLabel := func() relationFreshness {
		return relationFreshness{scope: "relations", state: "pending", files: []string{"caller.go"}, waited: 5 * time.Millisecond}
	}

	merged := fileLabel().merge(relationFreshness{scope: "relations", state: "pending", crossRepoPending: true, waited: 7 * time.Millisecond})
	require.Equal(t, 12*time.Millisecond, merged.waited)
	require.Equal(t, []string{"caller.go"}, merged.files)
	require.True(t, merged.crossRepoPending)
	text := resultText(merged.requireFreshError())
	require.Contains(t, text, "after waiting 12 ms")
	require.Contains(t, text, "caller.go")
	require.Contains(t, text, "cross-repository relations")

	// A pending label with no known blocker at all ends at the elapsed
	// time — no trailing colon, list separator, or guessed cause.
	bare := relationFreshness{scope: "relations", state: "pending", waited: 9 * time.Millisecond}
	text = resultText(bare.requireFreshError())
	require.True(t, strings.HasSuffix(text, "after waiting 9 ms"), text)
	require.NotContains(t, text, "cross-repository relations")
}

func TestMutationIDsAreEpochSeeded(t *testing.T) {
	// Counters beginning at one can reuse a previous process's receipt after a
	// restart, turning an explicitly lost write into an unrelated live write.
	const plausibleEpoch = uint64(1_000_000_000_000_000_000)
	require.Greater(t, mutationReceiptSequence.Load(), plausibleEpoch)
	require.Greater(t, mutationCommitSequence.Load(), plausibleEpoch)
}
