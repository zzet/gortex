package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

const untrackBoundarySymbol = "notes/main.go::UntrackBoundaryNote"

// Observe the first existing vector replacement in the untrack call. The
// underlying SQLite store still performs the actual purge and replacement.
type untrackBoundaryStore struct {
	*store_sqlite.Store
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *untrackBoundaryStore) ReplaceVectorCorpus(
	ctx context.Context, prefix string, dims int, items []graph.VectorCorpusItem,
) (graph.VectorCorpusStats, error) {
	if prefix == "notes" && len(items) == 0 && s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.Store.ReplaceVectorCorpus(ctx, prefix, dims, items)
}

type untrackBoundaryFixture struct {
	store      *untrackBoundaryStore
	dispatcher *mcpDispatcher
	session    *daemon.Session
	path       string
	configPath string
	untrack    []byte
	mayClose   bool
}

func setupUntrackBoundary(t *testing.T, extraSource string) *untrackBoundaryFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	t.Setenv("GORTEX_TOOLS", "full")

	notes := filepath.Join(root, "notes")
	require.NoError(t, os.Mkdir(notes, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(notes, "main.go"), []byte("package notes\n\nfunc UntrackBoundaryNote() {}\n"+extraSource), 0o600))
	cfgPath := filepath.Join(root, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	raw, err := store_sqlite.Open(filepath.Join(root, "store.sqlite"))
	require.NoError(t, err)
	store := &untrackBoundaryStore{Store: raw, entered: make(chan struct{}), release: make(chan struct{})}
	f := &untrackBoundaryFixture{store: store, path: notes, configPath: cfgPath, mayClose: true}
	var idx *indexer.Indexer
	var mi *indexer.MultiIndexer
	var lifecycle *indexer.CheckoutLifecycle
	t.Cleanup(func() {
		if !f.mayClose {
			return // the bounded join already reported the still-active owner
		}
		if lifecycle != nil {
			assert.NoError(t, lifecycle.Close())
		}
		if mi != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			assert.NoError(t, mi.Close(ctx))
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
	tracked, err := lifecycle.Register(t.Context(), config.RepoEntry{Path: notes, Name: "notes"}, indexer.TrackSourceMCP)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	require.NotNil(t, store.GetNode(untrackBoundarySymbol))
	preview, err := lifecycle.PreviewUntrack(t.Context(), notes)
	require.NoError(t, err)
	require.Empty(t, preview.CheckoutID)
	require.Equal(t, indexer.UntrackPlanEvict, preview.Plan)

	srv := gortexmcp.NewServer(query.NewEngine(store), store, idx, nil, logger, nil, gortexmcp.MultiRepoOptions{
		MultiIndexer: mi, ConfigManager: cm, CheckoutLifecycle: lifecycle,
	})
	srv.PublishReadiness("ready", true, nil)
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      "untrack_repository",
			"arguments": map[string]any{"path": notes, "confirm": true, "format": "json"},
		},
	})
	require.NoError(t, err)
	f.dispatcher = newMCPDispatcher(srv, mi, logger)
	f.untrack = frame
	f.session = &daemon.Session{ID: "untrack-boundary", CWD: notes}
	require.Contains(t, string(f.search(t)), untrackBoundarySymbol, "fixture must be publicly searchable before teardown")
	require.True(t, f.configured(t))
	return f
}

func (f *untrackBoundaryFixture) search(t *testing.T) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	wire, err := f.dispatcher.Dispatch(ctx, f.session, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_symbols","arguments":{"query":"UntrackBoundaryNote","format":"json"}}}`))
	require.NoError(t, err)
	return wire
}

func (f *untrackBoundaryFixture) configured(t *testing.T) bool {
	t.Helper()
	persisted, err := config.LoadGlobal(f.configPath)
	require.NoError(t, err)
	return persisted.FindRepoByPath(f.path) != nil
}

func (f *untrackBoundaryFixture) startConfirmed(
	t *testing.T, release func(),
) (cancel context.CancelFunc, canceledReply func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reply := make(chan string, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		wire, err := f.dispatcher.Dispatch(ctx, f.session, f.untrack)
		if err != nil {
			reply <- err.Error()
		} else {
			reply <- string(wire)
		}
	}()
	t.Cleanup(func() {
		cancel()
		release()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("owned MCP dispatch did not join")
			f.mayClose = false
		}
		if !assert.Eventually(t, func() bool {
			return !janitorOwnedStackContains("(*Server).handleUntrackRepository")
		}, 5*time.Second, 5*time.Millisecond, "owned untrack handler did not join") {
			f.mayClose = false
		}
	})
	return cancel, func() {
		t.Helper()
		select {
		case got := <-reply:
			require.Contains(t, strings.ToLower(got), "cancel")
		case <-time.After(2 * time.Second):
			t.Fatal("canceled MCP response did not return")
		}
	}
}

func TestMCPUntrackPrecommitCancellationPreservesPublicOwner(t *testing.T) {
	f := setupUntrackBoundary(t, "")
	release, err := f.store.HoldWriteGate(t.Context())
	require.NoError(t, err)
	cancel, canceledReply := f.startConfirmed(t, release)
	require.Eventually(t, func() bool {
		return janitorOwnedStackContains("(*Server).handleUntrackRepository", "(*Store).shouldDrainBaseRepoRows", "(*sqliteWriteGate).lockContext")
	}, 3*time.Second, 5*time.Millisecond, "confirmed teardown did not park at the real writer gate")
	require.NotNil(t, f.store.GetNode(untrackBoundarySymbol), "gate wait must precede target deletion")
	require.True(t, f.configured(t), "gate wait must precede durable withdrawal")

	cancel()
	canceledReply()
	require.Eventually(t, func() bool {
		return !janitorOwnedStackContains("(*Server).handleUntrackRepository")
	}, 5*time.Second, 5*time.Millisecond, "owned canceled teardown did not join while the writer was held")
	release()
	assert.Contains(t, string(f.search(t)), untrackBoundarySymbol, "the same target must still serve exact public search after precommit cancellation")
	assert.True(t, f.configured(t), "cancellation must preserve the tracked config entry")

	ctx, cancelRetry := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRetry()
	wire, err := f.dispatcher.Dispatch(ctx, f.session, f.untrack)
	require.NoError(t, err)
	var message map[string]any
	require.NoError(t, json.Unmarshal(wire, &message))
	if assert.Empty(t, message["error"], "a fresh explicit untrack must be admitted for the same target") {
		var result struct {
			Status string `json:"status"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, message)), &result))
		assert.Equal(t, "untracked", result.Status)
	}
	assert.Nil(t, f.store.GetNode(untrackBoundarySymbol), "fresh explicit untrack must delete the target")
	assert.False(t, f.configured(t), "fresh explicit untrack must remove the tracked config entry")
}

func TestMCPUntrackPostcommitCancellationCompletesOwnedCleanup(t *testing.T) {
	f := setupUntrackBoundary(t, "")
	f.store.armed.Store(true)
	var released atomic.Bool
	release := func() {
		if released.CompareAndSwap(false, true) {
			close(f.store.release)
		}
	}
	cancel, canceledReply := f.startConfirmed(t, release)
	select {
	case <-f.store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmed teardown did not reach mandatory vector publication")
	}
	require.Nil(t, f.store.GetNode(untrackBoundarySymbol), "SQLite target deletion must have committed before cancellation")
	require.True(t, f.configured(t), "config cleanup must still be outstanding at the durable cut")

	cancel()
	canceledReply()
	release()
	require.Eventually(t, func() bool {
		return !janitorOwnedStackContains("(*Server).handleUntrackRepository")
	}, 5*time.Second, 5*time.Millisecond, "owned postcommit teardown did not join after release")
	assert.Nil(t, f.store.GetNode(untrackBoundarySymbol), "cancellation after commit leaves deletion in effect")
	assert.False(t, f.configured(t), "owned postcommit cleanup must finish durable config removal")
}

func TestMCPUntrackCancellationAfterCommittedDrainKeepsProgress(t *testing.T) {
	var source strings.Builder
	for n := range 1100 {
		fmt.Fprintf(&source, "func Node%04d() {}\n", n)
	}
	f := setupUntrackBoundary(t, source.String())
	before := len(f.store.GetRepoNodes("notes"))
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	pause := sync.OnceFunc(func() {
		close(entered)
		<-resume
	})
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, _ int) {
		if prefix == "notes" && phase == "unreferenced_nodes" {
			pause()
		}
	})
	t.Cleanup(restore)
	cancel, canceledReply := f.startConfirmed(t, unblock)
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("confirmed untrack did not commit a node chunk")
	}

	require.False(t, f.configured(t), "config withdrawal must precede committed deletion")
	remaining := len(f.store.GetRepoNodes("notes"))
	require.Positive(t, remaining, "the paused operation must still own cleanup")
	require.Less(t, remaining, before, "the first node chunk must already be visible")

	cancel()
	canceledReply()
	require.True(t, janitorOwnedStackContains("(*Server).handleUntrackRepository"),
		"the request can return while the daemon still owns the paused operation")
	unblock()
	require.Eventually(t, func() bool {
		return !janitorOwnedStackContains("(*Server).handleUntrackRepository")
	}, 15*time.Second, 5*time.Millisecond, "owned cleanup did not finish after request cancellation")
	require.Empty(t, f.store.GetRepoNodes("notes"), "cleanup must remove the remaining payload after cancellation")
	require.False(t, f.configured(t))
	require.NotContains(t, string(f.search(t)), untrackBoundarySymbol)
}
