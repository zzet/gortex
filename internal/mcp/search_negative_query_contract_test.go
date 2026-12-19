//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
)

func TestRegisteredNameQueryKeepsRealPresenceControls(t *testing.T) {
	t.Run("native_backend", func(t *testing.T) { runRegisteredNameQueryPresenceControls(t, true) })
	t.Run("reader_fallback", func(t *testing.T) { runRegisteredNameQueryPresenceControls(t, false) })
}

func runRegisteredNameQueryPresenceControls(t *testing.T, native bool) {
	t.Helper()
	selectedProjectionRegistry(t)
	require.True(t, tokens.EncoderReady())
	const prefix = "query-fixture"
	const rel = "queries.go"
	const oldName = "QueryMarker014Before"
	const newName = "QueryMarker014"
	oldID := prefix + "/" + rel + "::" + oldName
	newID := prefix + "/" + rel + "::" + newName
	root := t.TempDir()
	path := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	var source strings.Builder
	source.WriteString("package probe\n\nfunc QueryFixtureRoot() int { return 0 }\n\n")
	var corpus strings.Builder
	corpus.WriteString("package probe\n\n")
	for ordinal := range 1000 {
		destination := &corpus
		if ordinal == 14 || ordinal == 15 {
			destination = &source
		}
		fmt.Fprintf(destination, "func QueryMarker%03dBefore() int { return %d }\n\n", ordinal, ordinal)
	}
	// The endpoint still searches all 1001 real declarations; only the file
	// that must gain a LOCAL projection contains the two controlled edits.
	require.NoError(t, os.WriteFile(filepath.Join(root, "corpus.go"), []byte(corpus.String()), 0o600))
	initialPositions := token.NewFileSet()
	initialAST, err := parser.ParseFile(initialPositions, path, source.String(), 0)
	require.NoError(t, err)
	expectedLine := 0
	for _, decl := range initialAST.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == oldName {
			expectedLine = initialPositions.Position(fn.Pos()).Line
		}
	}
	require.Positive(t, expectedLine)
	require.NoError(t, os.WriteFile(path, []byte(source.String()), 0o600))
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "query-contract.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	idx := newProjectionTestIndexer(t, store)
	idx.SetRepoPrefix(prefix)
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.NotNil(t, store.GetNode(oldID), "real indexed old identity must exist before any query")
	nativeSymbols, err := store.SymbolFTSCount()
	require.NoError(t, err)
	require.Equal(t, 1001, nativeSymbols, "the registered control must keep the full real native SQLite symbol corpus")
	engine := query.NewEngine(store)
	if native {
		engine.SetSearchProvider(idx.Search) // Same provider wiring as the normal daemon.
	}
	t.Logf("native_search_enabled=%t available_backend=%T native_symbol_FTS_count=%d", native, idx.Search(), nativeSymbols)
	s := NewServer(engine, store, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckLocal
	pending := make(chan indexer.MutationResult)
	s.SetWatcher(mutationTestWatcher{done: pending})
	t.Cleanup(func() { close(pending); s.DrainBackground() })
	const session = "name-query-registered"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	ctx := s.WithClientSession(WithSessionID(t.Context(), session), session)
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"gortex-load","version":"1"}}}`)))
	s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	forms := []struct{ name, query string }{{"plain", oldName}, {"name_clause_only", "name:" + oldName}}
	var observations [3][2]negativeQueryObservation
	queryArgs := func(q string) map[string]any {
		return map[string]any{"operation": "symbols", "query": q, "options": map[string]any{"repo": prefix, "path": rel, "query_class": "symbol", "expand": "off", "limit": 10000, "max_per_file": 0, "max_bytes": 0}, "output": map[string]any{"format": "json", "max_bytes": 0}}
	}
	queryPair := func(stage int) {
		for i, form := range forms {
			args := queryArgs(form.query)
			observations[stage][i] = negativeQueryRegisteredCall(s, ctx, 20+stage*10+i, "search", args, oldID, oldName)
			encoded, marshalErr := json.Marshal(observations[stage][i])
			require.NoError(t, marshalErr)
			t.Logf("stage=%d form=%s observation=%s", stage, form.name, encoded)
		}
	}
	queryPair(0)
	for i, form := range forms {
		require.True(t, observations[0][i].present(), "native backend before-present control failed for %s; empty absence cannot earn credit", form.name)
	}
	retained := negativeQueryRegisteredCall(s, ctx, 25, "edit", snapshotEditArgs(path, "QueryMarker015Before", "QueryMarker015"), oldID, oldName)
	queryPair(1) // No physical read/SQL check/poll between LOCAL ACK and this burst.
	firstBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	ackFields := func(o negativeQueryObservation) map[string]any {
		encoded, marshalErr := json.Marshal(o)
		require.NoError(t, marshalErr)
		t.Logf("ack_observation=%s", encoded)
		require.Empty(t, o.ProtocolError)
		require.NotNil(t, o.result)
		require.False(t, o.result.IsError, resultText(o.result))
		fields := extractTextResult(t, o.result)
		require.Equal(t, "local", fields["ack_mode"])
		require.Equal(t, true, fields["readback_exact"])
		return fields
	}
	firstACK := ackFields(retained)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(firstBytes)), firstACK["content_sha256"])
	require.Contains(t, string(firstBytes), "func "+oldName+"(", "unrelated committed edit must retain the old function physically")
	retainedOwner := liveEntry(pendingFileProjections, path)
	require.NotNil(t, retainedOwner)
	require.Positive(t, retainedOwner.sourceCommitSeq)
	t.Logf("retained_owner commit_seq=%d source_commit_seq=%d", retainedOwner.commitSeq, retainedOwner.sourceCommitSeq)
	renamed := negativeQueryRegisteredCall(s, ctx, 35, "edit", snapshotEditArgs(path, oldName, newName), oldID, oldName)
	positiveArgs := queryArgs("name:" + newName)
	delete(positiveArgs["options"].(map[string]any), "path") // The positive lookup is repo-scoped, without path narrowing.
	newPositive := negativeQueryRegisteredCall(s, ctx, 36, "search", positiveArgs, newID, newName)
	positiveJSON, err := json.Marshal(newPositive)
	require.NoError(t, err)
	t.Logf("immediate_new_target_after_rename observation=%s", positiveJSON)
	queryPair(2) // Physical afterimage observation follows the immediate burst.
	afterBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	secondACK := ackFields(renamed)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(afterBytes)), secondACK["content_sha256"])
	afterPositions := token.NewFileSet()
	parsed, err := parser.ParseFile(afterPositions, path, afterBytes, 0)
	require.NoError(t, err)
	oldCount, newCount := 0, 0
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			if fn.Name.Name == oldName {
				oldCount++
			}
			if fn.Name.Name == newName {
				newCount++
				require.Equal(t, expectedLine, afterPositions.Position(fn.Pos()).Line)
			}
		}
	}
	require.Zero(t, oldCount)
	require.Equal(t, 1, newCount)
	require.NotNil(t, store.GetNode(oldID), "canonical old row stays held: the real projection must mask it")
	finalOwner := liveEntry(pendingFileProjections, path)
	require.NotNil(t, finalOwner)
	require.Positive(t, finalOwner.sourceCommitSeq)
	t.Logf("renamed_owner commit_seq=%d source_commit_seq=%d", finalOwner.commitSeq, finalOwner.sourceCommitSeq)
	require.True(t, newPositive.present(), "the real immediate name-only new-target response must contain the exact new ID and name")
	require.True(t, newPositive.ChannelsAgree, "both returned data channels must agree when present")
	checkPositive := func(channel negativeQueryChannel) {
		found := 0
		rows, valid := channel.body["results"].([]any)
		require.True(t, valid)
		for _, rawRow := range rows {
			row, valid := rawRow.(map[string]any)
			require.True(t, valid)
			if row["id"] == newID || row["name"] == newName {
				found++
				require.Equal(t, newID, row["id"])
				require.Equal(t, newName, row["name"])
				require.Equal(t, prefix+"/"+rel, row["file_path"])
				require.Equal(t, float64(expectedLine), row["start_line"])
			}
		}
		require.Equal(t, 1, found)
	}
	checkPositive(newPositive.Text)
	if newPositive.Structured.Present {
		checkPositive(newPositive.Structured)
	}
	t.Logf("new_target_name_only_positive=true exact_id=%s exact_path=%s exact_line=%d structured_present=%t channels_agree=%t", newID, prefix+"/"+rel, expectedLine, newPositive.Structured.Present, newPositive.ChannelsAgree)
	for i, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			before, retained, after := observations[0][i], observations[1][i], observations[2][i]
			t.Logf("before_present=%t retained_after_local_ACK=%t after_rename=%s channels_agree=%t physical_after_sha256=%x", before.present(), retained.present(), after.afterState(), after.ChannelsAgree, sha256.Sum256(afterBytes))
			require.True(t, before.present(), "existing query form must find the real indexed target, not manufacture empty absence")
			require.True(t, retained.present(), "an actual unrelated LOCAL ACK must not make a retained old target disappear")
			require.NotEqual(t, "OLD_ID_OR_NAME_RETURNED", after.afterState(), "a physical rename with LOCAL ACK must hide the canonical old identity")
			require.Contains(t, []string{"COMPLETE_ABSENCE", "UNKNOWN"}, after.afterState(), "only complete absence earns absence credit; incomplete/error/ambiguous channels remain UNKNOWN")
			if form.name == "name_clause_only" {
				require.Equal(t, "COMPLETE_ABSENCE", after.afterState(), "driver binding requires the unchanged strict complete-negative contract")
			}
		})
	}
}
