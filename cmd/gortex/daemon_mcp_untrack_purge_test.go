package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

type mcpUntrackPurgeCall struct {
	prefix      string
	contextual  bool
	cancellable bool
}

type mcpUntrackPurgeObserver struct {
	*store_sqlite.Store
	started  atomic.Bool
	entered  chan mcpUntrackPurgeCall
	finished chan struct{}
	err      error
}

func (s *mcpUntrackPurgeObserver) PurgeRepo(prefix string) error {
	s.started.Store(true)
	s.entered <- mcpUntrackPurgeCall{prefix: prefix}
	s.err = s.Store.PurgeRepo(prefix)
	close(s.finished)
	return s.err
}

func (s *mcpUntrackPurgeObserver) PurgeRepoContext(ctx context.Context, prefix string) error {
	s.started.Store(true)
	s.entered <- mcpUntrackPurgeCall{prefix: prefix, contextual: true, cancellable: ctx.Done() != nil}
	s.err = s.Store.PurgeRepoContext(ctx, prefix)
	close(s.finished)
	return s.err
}

func (s *mcpUntrackPurgeObserver) PurgeUncatalogedRepoWithRestubsContext(
	ctx context.Context, prefix string, witness store_sqlite.PayloadInputRevision, restubs [][]graph.EdgeReindex,
) (bool, error) {
	s.started.Store(true)
	s.entered <- mcpUntrackPurgeCall{prefix: prefix, contextual: true, cancellable: ctx.Done() != nil}
	committed, err := s.Store.PurgeUncatalogedRepoWithRestubsContext(ctx, prefix, witness, restubs)
	s.err = err
	close(s.finished)
	return committed, err
}

// Use the public tool dispatcher, including its abandonable-response wrapper.
// A canceled reply alone is insufficient: the real handler and writer waiter
// must leave before the retained gate is released.
func TestMCPUntrackNonGitCancellationStopsParkedSQLiteAdmission(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) { testMCPUntrackParkedPurge(t, false) })
	t.Run("canceled", func(t *testing.T) { testMCPUntrackParkedPurge(t, true) })
}

func testMCPUntrackParkedPurge(t *testing.T, cancelRequest bool) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_TOOLS", "full")

	notes, survivor := filepath.Join(root, "notes"), filepath.Join(root, "survivor")
	for path, content := range map[string]string{
		notes:    "package notes\n\nfunc CancellableUntrackNote() {}\n",
		survivor: "package survivor\n\nfunc CancellableUntrackSurvivor() {}\n",
	} {
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "main.go"), []byte(content), 0o600))
	}
	cfgPath := filepath.Join(root, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	raw, err := store_sqlite.Open(filepath.Join(root, "store.sqlite"))
	require.NoError(t, err)
	store := &mcpUntrackPurgeObserver{
		Store: raw, entered: make(chan mcpUntrackPurgeCall, 1), finished: make(chan struct{}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	var releaseWriter func()
	var dispatchJoined chan struct{}
	var idx *indexer.Indexer
	var mi *indexer.MultiIndexer
	var lifecycle *indexer.CheckoutLifecycle
	actualInFlight := func() bool {
		return janitorOwnedStackContains("(*Server).handleUntrackRepository")
	}
	t.Cleanup(func() {
		cancel()
		if releaseWriter != nil {
			releaseWriter()
		}
		if dispatchJoined != nil {
			select {
			case <-dispatchJoined:
			case <-time.After(5 * time.Second):
				t.Error("owned MCP dispatch did not join after cancellation and writer release")
				return
			}
		}
		if store.started.Load() {
			select {
			case <-store.finished:
			case <-time.After(5 * time.Second):
				t.Error("owned MCP purge did not join after cancellation and writer release")
				return
			}
		}
		if !assert.Eventually(t, func() bool { return !actualInFlight() },
			5*time.Second, 5*time.Millisecond, "owned MCP tool handler did not return") {
			return
		}
		if lifecycle != nil {
			assert.NoError(t, lifecycle.Close())
		}
		if mi != nil {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			assert.NoError(t, mi.Close(closeCtx))
		}
		if idx != nil {
			idx.Close()
		}
		assert.NoError(t, raw.Close())
	})

	logger := zap.NewNop()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx = indexer.New(store, reg, config.Default().Index, logger)
	mi = indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
	lifecycle, err = indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer: mi, ConfigManager: cm, Graph: store, Logger: logger,
	})
	require.NoError(t, err)
	for _, entry := range []config.RepoEntry{{Path: notes, Name: "notes"}, {Path: survivor, Name: "survivor"}} {
		tracked, err := lifecycle.Register(t.Context(), entry, indexer.TrackSourceMCP)
		require.NoError(t, err)
		require.NoError(t, tracked.CatalogErr)
		require.NotNil(t, mi.GetMetadata(entry.Name))
	}
	const notesID = "notes/main.go::CancellableUntrackNote"
	const survivorID = "survivor/main.go::CancellableUntrackSurvivor"
	require.NotNil(t, raw.GetNode(notesID))
	require.NotNil(t, raw.GetNode(survivorID))
	preview, err := lifecycle.PreviewUntrack(t.Context(), notes)
	require.NoError(t, err)
	require.Empty(t, preview.CheckoutID)
	require.Equal(t, indexer.UntrackPlanEvict, preview.Plan)

	srv := gortexmcp.NewServer(query.NewEngine(store), store, idx, nil, logger, nil, gortexmcp.MultiRepoOptions{
		MultiIndexer: mi, ConfigManager: cm, CheckoutLifecycle: lifecycle,
	})
	srv.PublishReadiness("ready", true, nil)
	disp := newMCPDispatcher(srv, mi, logger)
	notesSession := &daemon.Session{ID: "confirmed-untrack", CWD: notes}
	survivorSession := &daemon.Session{ID: "confirmed-untrack-survivor", CWD: survivor}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      "untrack_repository",
			"arguments": map[string]any{"path": notes, "confirm": true, "format": "json"},
		},
	})
	require.NoError(t, err)
	releaseWriter, err = raw.HoldWriteGate(t.Context())
	require.NoError(t, err)
	type dispatchResult struct {
		wire []byte
		err  error
	}
	reply := make(chan dispatchResult, 1)
	dispatchJoined = make(chan struct{})
	go func() {
		defer close(dispatchJoined)
		wire, err := disp.Dispatch(ctx, notesSession, frame)
		reply <- dispatchResult{wire, err}
	}()
	require.Eventually(t, func() bool {
		return janitorOwnedStackContains("(*Server).handleUntrackRepository", "(*Store).shouldDrainBaseRepoRows", "(*sqliteWriteGate).lockContext")
	}, 2*time.Second, 5*time.Millisecond, "public tool never parked at the actual SQLite writer gate")
	require.NotNil(t, raw.GetNode(notesID), "waiting for the writer must precede destructive SQL")
	before, err := config.LoadGlobal(cfgPath)
	require.NoError(t, err)
	require.NotNil(t, before.FindRepoByPath(notes), "waiting for the writer must precede durable withdrawal")

	probeCtx, probeCancel := context.WithTimeout(t.Context(), 2*time.Second)
	sibling, err := disp.Dispatch(probeCtx, survivorSession, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search_symbols","arguments":{"query":"CancellableUntrackSurvivor","format":"json"}}}`))
	probeCancel()
	require.NoError(t, err)
	var siblingReply map[string]any
	require.NoError(t, json.Unmarshal(sibling, &siblingReply))
	require.Empty(t, errorCode(siblingReply))
	require.Contains(t, toolResultText(t, siblingReply), survivorID, "an unrelated public scoped search must answer while the purge is parked")

	var got dispatchResult
	if cancelRequest {
		cancel()
		select {
		case got = <-reply:
		case <-time.After(2 * time.Second):
			t.Fatal("canceled MCP reply was not bounded")
		}
		require.Eventually(t, func() bool { return !actualInFlight() },
			5*time.Second, 5*time.Millisecond, "canceled tool did not release its writer wait before the gate reopened")
		require.False(t, store.started.Load(), "cancellation before withdrawal must never reach the purge")
	}
	releaseWriter()
	if !cancelRequest {
		select {
		case got = <-reply:
		case <-time.After(5 * time.Second):
			t.Fatal("ordinary confirmed untrack did not complete after writer release")
		}
	}
	if !cancelRequest {
		select {
		case entered := <-store.entered:
			require.Equal(t, "notes", entered.prefix)
			require.True(t, entered.contextual && entered.cancellable,
				"the reversible purge must carry the request lifetime")
		case <-time.After(5 * time.Second):
			t.Fatal("ordinary confirmed untrack did not enter the actual purge")
		}
		select {
		case <-store.finished:
		case <-time.After(5 * time.Second):
			t.Fatal("owned purge did not join after writer release")
		}
	}
	select {
	case <-dispatchJoined:
	case <-time.After(5 * time.Second):
		t.Fatal("owned MCP dispatch did not join")
	}
	require.Eventually(t, func() bool { return !actualInFlight() },
		5*time.Second, 5*time.Millisecond, "owned handler remained after writer release")

	persisted, err := config.LoadGlobal(cfgPath)
	require.NoError(t, err)
	require.NotNil(t, raw.GetNode(survivorID))
	require.NotNil(t, persisted.FindRepoByPath(survivor))
	if cancelRequest {
		errorText := string(got.wire)
		if got.err != nil {
			errorText = got.err.Error()
		}
		require.Contains(t, strings.ToLower(errorText), "cancel")
		assert.False(t, store.started.Load(), "writer release must not run a stale canceled purge")
		assert.NotNil(t, raw.GetNode(notesID), "gate release must not run a stale canceled purge")
		assert.NotNil(t, persisted.FindRepoByPath(notes), "canceled deletion must not persist a later untrack")
		return
	}
	require.NoError(t, got.err)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(got.wire, &parsed))
	require.Empty(t, errorCode(parsed))
	var outcome struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(t, parsed)), &outcome))
	require.Equal(t, "untracked", outcome.Status)
	require.NoError(t, store.err)
	require.Nil(t, raw.GetNode(notesID), "ordinary untrack removes its original corpus")
	require.Nil(t, persisted.FindRepoByPath(notes), "ordinary untrack removes its durable config entry")
}
