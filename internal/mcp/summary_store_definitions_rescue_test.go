//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
)

// summaryRescueScope records one checked store scope opened while armed.
type summaryRescueScope struct {
	budget     time.Duration // the scope's own deadline at entry
	windowLeft time.Duration // what was left of the projection window
	hasWindow  bool
}

// summaryRescueStore stalls the first checked store scope of an armed read
// past its 30ms cap and through the rest of the projection window, so no
// canonical parse fits what is left of it. Later scopes go to second, or to
// the real store.
type summaryRescueStore struct {
	*store_sqlite.Store
	mu       sync.Mutex
	armed    bool
	scopes   []summaryRescueScope
	selected context.Context
	firstErr error
	inFirst  func(context.Context)
	second   func(context.Context, func(context.Context, graph.FileEditingContextRows) error) error
}

func (s *summaryRescueStore) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	s.mu.Lock()
	if !s.armed {
		s.mu.Unlock()
		return s.Store.WithFileEditingContextReader(ctx, fn)
	}
	scope := summaryRescueScope{}
	if deadline, ok := ctx.Deadline(); ok {
		scope.budget = time.Until(deadline)
	}
	window, hasWindow := ctx.Value(projectedSourceDeadlineKey{}).(time.Time)
	scope.windowLeft, scope.hasWindow = time.Until(window), hasWindow
	s.scopes = append(s.scopes, scope)
	n := len(s.scopes)
	second := s.second
	s.mu.Unlock()
	if n == 1 {
		s.selected = ctx
		if s.inFirst != nil {
			s.inFirst(ctx)
		}
		<-ctx.Done()
		if hasWindow {
			time.Sleep(time.Until(window) + time.Millisecond)
		}
		s.firstErr = ctx.Err()
		return s.firstErr
	}
	if n == 2 && second != nil {
		return second(ctx, fn)
	}
	return s.Store.WithFileEditingContextReader(ctx, fn)
}

func (s *summaryRescueStore) arm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = true
}

func (s *summaryRescueStore) recorded() []summaryRescueScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = false
	return append([]summaryRescueScope(nil), s.scopes...)
}

// A full-ACK edit publishes and retires its projection, so the next summary
// reads SQLite with no request-local layer. When that read cannot finish in
// its 30ms scope and the canonical parse does not fit what is left of the
// projection window, the request still holds proof that the bytes equal the
// index. The file's own published definitions answer from a second checked
// store scope with its own budget, without edges or dependents, labelled
// pending/store_busy. Without that proof, or when the second scope is
// refused, no rows are served, and get_editing_context is unchanged.
func TestFullAckSummaryServesOwnStoreDefinitionsWhenWindowExpires(t *testing.T) {
	for _, scenario := range []string{"own_definition", "refused_stale_scope", "refused_deadline_scope", "bytes_changed_same_stamp", "no_content_match_proof", "editing_context_unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			testFullAckSummaryStoreDefinitions(t, scenario)
		})
	}
}

// Many editors on one file: another editor's write lands after this editor's
// full ACK, so the next summary defers its projection of the file and holds no
// content-match proof, and its 30ms store read expires too. The summary must
// still carry the file's last published definitions, labelled pending with the
// deferral and store_busy, rather than an empty node list.
func TestFullAckSummaryServesPublishedDefinitionsWhenProjectionDeferred(t *testing.T) {
	testFullAckSummaryStoreDefinitions(t, "deferred_other_editor_write")
}

func testFullAckSummaryStoreDefinitions(t *testing.T, scenario string) {
	t.Helper()
	selectedProjectionRegistry(t)
	require.True(t, tokens.EncoderReady())
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "main.go")
	const before = "package probe\n\nfunc BeforeRescue() int { return 1 }\n"
	const own = "func OwnRescueEdit() int { return 2 }"
	const ownID = "main.go::OwnRescueEdit"
	require.NoError(t, os.WriteFile(path, []byte(before), 0600))
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "rescue.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	idx := newProjectionTestIndexer(t, sql)
	_, err = idx.Index(root)
	require.NoError(t, err)
	backend := &summaryRescueStore{Store: sql}
	s := NewServer(query.NewEngine(backend), backend, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckFull
	t.Cleanup(func() {
		s.DrainBackground()
		s.queryLog.Close()
	})
	const session = "full-ack-summary-store-rescue"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	base := s.WithClientSession(WithSessionID(t.Context(), session), session)
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"summary-store-rescue","version":"1"}}}`)))
	s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

	ack := snapshotRegisteredCall(t, s, base, 2, "edit", snapshotEditArgs(path, "func BeforeRescue() int { return 1 }", own))
	require.False(t, ack.IsError, resultText(ack))
	commit := extractTextResult(t, ack)
	require.Equal(t, "full", commit["ack_mode"])
	require.Equal(t, mutationGraphFresh, commit["graph_status"])
	require.NotNil(t, sql.GetNode(ownID))
	require.Nil(t, liveEntry(pendingFileProjections, path), "full ACK retires the edit's projection at publication")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	matches, err := idx.IndexedContentMatchesContext(t.Context(), "main.go", raw)
	require.NoError(t, err)
	require.True(t, matches)
	stamp, err := statDiskStamp(path)
	require.NoError(t, err)

	readRows := 0
	switch scenario {
	case "refused_stale_scope":
		// The second scope reads the rows, then its revision check fails.
		backend.second = func(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
			return sql.WithFileEditingContextReader(ctx, func(ctx context.Context, rows graph.FileEditingContextRows) error {
				consumeErr := fn(ctx, rows)
				readRows = len(rows.GetFileNodes("main.go"))
				if consumeErr != nil {
					return consumeErr
				}
				return graph.ErrContractProjectionStale
			})
		}
	case "refused_deadline_scope":
		// The store stays busy through the second scope's own budget too.
		backend.second = func(ctx context.Context, _ func(context.Context, graph.FileEditingContextRows) error) error {
			<-ctx.Done()
			return ctx.Err()
		}
	case "bytes_changed_same_stamp":
		changed := bytes.Replace(raw, []byte("OwnRescueEdit"), []byte("NewRescueEdit"), 1)
		require.Len(t, changed, len(raw))
		backend.inFirst = func(context.Context) {
			require.NoError(t, os.WriteFile(path, changed, 0600))
			require.NoError(t, os.Chtimes(path, stamp.info.ModTime(), stamp.info.ModTime()))
			after, stampErr := statDiskStamp(path)
			require.NoError(t, stampErr)
			require.True(t, stamp.matches(after), "content changed without a disk stamp change")
		}
	case "no_content_match_proof":
		// The request holds no proof that its bytes equal the index.
		backend.inFirst = func(ctx context.Context) {
			proof, ok := ctx.Value(canonicalSummarySourceKey{}).(*canonicalSummarySource)
			require.True(t, ok)
			require.NotNil(t, proof.registry, "the full ACK read captured a content-match proof")
			*proof = canonicalSummarySource{}
		}
	}

	operation := "summary"
	if scenario == "editing_context_unchanged" {
		operation = "editing_context"
	}
	read := base
	const otherID = "main.go::OtherEditorEdit"
	if scenario == "deferred_other_editor_write" {
		// Another editor's write is on disk but not yet indexed, and the
		// projection allowance is spent before this file is reached, as on a
		// saturated host. The request defers the file with no proof.
		require.NoError(t, os.WriteFile(path, bytes.Replace(raw, []byte("OwnRescueEdit"), []byte("OtherEditorEdit"), 1), 0600))
		read = context.WithValue(base, projectedReadBudgetKey{}, time.Nanosecond)
	}
	backend.arm()
	result := snapshotRegisteredCall(t, s, read, 3, "read", map[string]any{
		"operation": operation, "target": map[string]any{"file": path},
		"output": map[string]any{"format": "json", "max_bytes": 0},
	})
	scopes := backend.recorded()
	require.False(t, result.IsError, resultText(result))
	reply := extractTextResult(t, result)

	require.ErrorIs(t, backend.firstErr, context.DeadlineExceeded)
	require.NotEmpty(t, scopes)
	require.Positive(t, scopes[0].budget)
	require.LessOrEqual(t, scopes[0].budget, 30*time.Millisecond)
	require.True(t, scopes[0].hasWindow)
	require.NotNil(t, backend.selected)
	require.Empty(t, requestProjectionLayers(backend.selected), "no request-local layer can answer")
	if scenario == "deferred_other_editor_write" {
		require.Equal(t, "external_write", requestDeferredProjectionFiles(backend.selected)["main.go"])
	} else {
		require.Empty(t, requestDeferredProjectionFiles(backend.selected))
	}

	freshness, ok := reply["freshness"].(map[string]any)
	require.True(t, ok, "%v", reply)
	require.Equal(t, "pending", freshness["graph_freshness"])
	require.Equal(t, "store_busy", freshness["reason"])
	require.Equal(t, false, freshness["complete"])
	require.NotEqual(t, true, freshness["readback_exact"])

	if scenario == "editing_context_unchanged" {
		require.Len(t, scopes, 1, "get_editing_context opens no second store scope")
		require.Empty(t, reply["defines"])
		return
	}
	require.Equal(t, "relations", freshness["freshness_scope"])
	require.Empty(t, reply["edges"])
	require.EqualValues(t, 0, reply["total_edges"])
	require.Empty(t, reply["dependents"])
	nodes, ok := reply["nodes"].([]any)
	require.True(t, ok)
	ids := map[string]map[string]any{}
	for _, row := range nodes {
		node := row.(map[string]any)
		ids[node["id"].(string)] = node
	}

	if scenario == "no_content_match_proof" {
		require.Len(t, scopes, 1, "without a content-match proof no second store scope opens")
		require.Empty(t, nodes)
		return
	}
	if scenario == "deferred_other_editor_write" {
		require.Contains(t, ids, ownID, "a deferred file must keep its last published definitions, not an empty summary: %v", reply)
		require.NotContains(t, ids, otherID, "the unindexed bytes do not answer")
		require.Equal(t, "external_write", freshness["file_reason"], "the published rows stay labelled with the deferral")
		require.Contains(t, freshness["pending_files"], "main.go")
	}
	if scenario == "own_definition" {
		require.Contains(t, ids, ownID, "the summary after a full ACK must contain the edited file's own definition: %v", reply)
		require.Equal(t, "main.go", ids[ownID]["file_path"])
		require.EqualValues(t, 3, ids[ownID]["start_line"])
	}
	require.Len(t, scopes, 2, "the file's own rows are read in one second checked store scope")
	rescue := scopes[1]
	require.Positive(t, rescue.budget)
	require.LessOrEqual(t, rescue.budget, 100*time.Millisecond)
	require.True(t, rescue.hasWindow)
	require.LessOrEqual(t, rescue.windowLeft, time.Duration(0), "the rescue does not depend on the projection window")
	if scenario == "own_definition" || scenario == "deferred_other_editor_write" {
		return
	}
	if scenario == "refused_stale_scope" {
		require.Positive(t, readRows, "the refused scope did read the file's rows")
	}
	require.Empty(t, nodes, "a refused scope or a changed file serves no rows")
}
