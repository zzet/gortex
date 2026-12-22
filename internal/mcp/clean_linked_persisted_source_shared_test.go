package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// These are real clean Git worktrees and a normally indexed/published SQLite
// store, not synthetic ready routes. Reopening preserves checkout identity.
type cleanLinkedSourceFixture struct {
	roots     []string
	symbol    string
	store     *store_sqlite.Store
	srv       *Server
	extractor *pendingBudgetExtractor
	ids       []store_sqlite.Checkout
	close     func()
	observed  map[string]any
	prepare   func(context.Context) context.Context // optional, applied to the call's context
}

func newCleanLinkedSourceFixture(t *testing.T) *cleanLinkedSourceFixture {
	t.Helper()
	return newCleanLinkedSourceFixtureWithSource(t, []byte("package sample\n\nfunc Target() string { return \"clean\" }\n"), "Target")
}

func newCleanLinkedSourceFixtureWithSource(t *testing.T, source []byte, symbol string) *cleanLinkedSourceFixture {
	t.Helper()
	_, err := exec.LookPath("git")
	require.NoError(t, err)
	base := t.TempDir()
	main := writeViewRepo(t, filepath.Join(base, "repo"), "clean-source", map[string]string{
		"main.go": string(source),
	})
	gitInit(t, main, "init", "-q", "-b", "main")
	gitInit(t, main, "config", "user.name", "Test")
	gitInit(t, main, "config", "user.email", "test@example.com")
	gitInit(t, main, "config", "commit.gpgsign", "false")
	gitInit(t, main, "add", ".")
	gitInit(t, main, "commit", "-q", "-m", "clean source")
	roots := []string{main, filepath.Join(base, "linked-a"), filepath.Join(base, "linked-b")}
	for _, root := range roots[1:] {
		gitInit(t, main, "worktree", "add", "-q", "--detach", root)
	}
	cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: main, Name: "repo"}}}
	cfgPath := filepath.Join(base, "config.yaml")
	cfg.SetConfigPath(cfgPath)
	require.NoError(t, cfg.Save())
	f := &cleanLinkedSourceFixture{roots: roots, symbol: symbol}
	open := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		store, err := store_sqlite.Open(filepath.Join(base, "store.sqlite"))
		require.NoError(t, err)
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)
		e := &pendingBudgetExtractor{base: languages.NewGoExtractor(), entered: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
		registry := parser.NewRegistry()
		registry.Register(e)
		mi := indexer.NewMultiIndexer(store, registry, search.NewNull(), cm, zap.NewNop())
		registerMCPFixtureRepos(t, mi, cm)
		eng := query.NewEngine(store)
		eng.SetSearch(search.NewNull())
		srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
		require.NotNil(t, srv.lifecycle)
		srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: srv.lifecycle.ViewLeases()})
		f.store, f.srv, f.extractor = store, srv, e
		f.close = sync.OnceFunc(func() {
			// The lifecycle owns discovery/build actors, but the supplied MI,
			// server background work and query logger are separately owned.
			srv.DrainBackground()
			lifecycleErr := srv.lifecycle.Close()
			multiErr := mi.Close(context.Background())
			srv.queryLog.Close()
			storeErr := store.Close()
			require.NoError(t, errors.Join(lifecycleErr, multiErr, storeErr))
		})
		t.Cleanup(f.close)
		require.NoError(t, srv.lifecycle.Seed(ctx))
		f.ids = nil
		for _, root := range roots {
			checkout, present, err := observeCleanLinkedSourceCheckout(ctx, root,
				func(ctx context.Context, path string) (store_sqlite.Checkout, bool, error) {
					return srv.lifecycle.ObserveCheckoutPath(ctx, path)
				}, func(err error) {
					t.Logf("ACTUAL_FIXTURE_DISCOVERY_PENDING root=%q error=%v", root, err)
				})
			require.NoError(t, err)
			require.True(t, present)
			f.ids = append(f.ids, checkout)
			if root == main {
				continue
			}
			srv.lifecycle.ActivateCheckout(checkout.CheckoutID, "clean persisted source test")
			for {
				route, found, err := store.Catalog().GetCheckoutRoute(ctx, checkout.CheckoutID)
				require.NoError(t, err)
				if found && graphview.RouteReady(route) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("normal clean linked route did not publish: %v", ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		idx := mi.GetIndexer("repo")
		require.NotNil(t, idx)
		raw, err := os.ReadFile(filepath.Join(main, "main.go"))
		require.NoError(t, err)
		matched, err := idx.IndexedContentMatchesContext(ctx, "main.go", raw)
		require.NoError(t, err)
		require.True(t, matched, "canonical content identity must be established before comparison")
	}
	open()
	before := append([]store_sqlite.Checkout(nil), f.ids...)
	f.close()
	open()
	for i := range before {
		require.Equal(t, before[i].CheckoutID, f.ids[i].CheckoutID)
		require.Equal(t, before[i].Incarnation, f.ids[i].Incarnation)
	}
	return f
}

// Discovery deliberately bounds each request to 250ms while its shared
// metadata worker continues. Fixture setup joins that work within its original
// context; only the API's typed pending refusal authorizes another attempt.
func observeCleanLinkedSourceCheckout(ctx context.Context, path string,
	observe func(context.Context, string) (store_sqlite.Checkout, bool, error),
	recordPending func(error),
) (store_sqlite.Checkout, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return store_sqlite.Checkout{}, false, err
		}
		checkout, found, err := observe(ctx, path)
		var pending *indexer.CheckoutDiscoveryPendingError
		if !errors.As(err, &pending) {
			return checkout, found, err
		}
		recordPending(err)
		select {
		case <-ctx.Done():
			return checkout, found, errors.Join(ctx.Err(), err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (f *cleanLinkedSourceFixture) call(t *testing.T, root string, requestID int, withoutSelectedProof ...bool) *mcplib.CallToolResult {
	t.Helper()
	leaf, ok := f.srv.facades.legacy("get_symbol_source")
	require.True(t, ok)
	f.srv.facades.capture(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		if len(withoutSelectedProof) > 0 && withoutSelectedProof[0] {
			// Exercise the existing unsupported-reader fallback, not a false
			// hash or fabricated generation/owner. No production state changes.
			view := *requestViewFromContext(ctx)
			view.reader = struct{ graph.Reader }{view.reader}
			ctx = withRequestView(ctx, &view)
		}
		result, callErr := leaf.handler(ctx, req)
		deadline, hasDeadline := ctx.Value(projectedSourceDeadlineKey{}).(time.Time)
		observation := map[string]any{"private_deadline_present": hasDeadline, "private_deadline_expired": hasDeadline && !time.Now().Before(deadline), "caller_error": fmt.Sprint(ctx.Err()), "deferred_files": requestDeferredProjectionFiles(ctx), "selected_root": requestViewPathRoot(ctx).root}
		// Observe only after the real leaf has already returned its answer.
		// This cannot spend the measured source read's allowance or supply data
		// to it. The caller's unchanged three-second context bounds observation.
		view := requestViewFromContext(ctx)
		if view != nil && view.materialized != nil {
			handoff := view.materialized.Handoff()
			if handoff != nil {
				defer handoff.Close()
				if checked, ok := handoff.Reader.(graph.ConstantValueProjectionReader); ok {
					key := graph.ConstantFileKey{RepoPrefix: "repo", FilePath: "repo/main.go"}
					proof, proofErr := checked.ReadConstantValueProjectionContext(ctx, []string{"repo/main.go::" + f.symbol}, []graph.ConstantFileKey{key})
					observation["selected_file_meta"] = proof.Files[key]
					observation["selected_node_file"] = proof.Nodes["repo/main.go::"+f.symbol]
					observation["selected_proof_error"] = fmt.Sprint(proofErr)
				}
			}
		}
		owners := []map[string]any{}
		pendingFileProjections.mu.Lock()
		for _, entry := range pendingFileProjections.snap.Load().entries {
			owners = append(owners, map[string]any{"path": entry.absPath, "graph_path": entry.graphPath, "commit_seq": entry.commitSeq, "source_commit_seq": entry.sourceCommitSeq, "source_events": entry.sourceEvents})
		}
		pendingFileProjections.mu.Unlock()
		observation["projection_owners"] = owners
		f.observed = observation
		return result, callErr
	})
	defer f.srv.facades.capture(leaf.tool, leaf.handler)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx = f.session(t, ctx, root, root)
	if f.prepare != nil {
		ctx = f.prepare(ctx)
	}
	return f.readSource(t, ctx, requestID)
}

// session connects and initializes a facade session whose working directory
// is root.
func (f *cleanLinkedSourceFixture) session(t *testing.T, base context.Context, root, session string) context.Context {
	t.Helper()
	require.NoError(t, f.srv.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { f.srv.DisconnectSession(session) })
	ctx := f.srv.WithClientSession(WithSessionCWD(WithSessionID(base, session), root), session)
	f.srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	require.NotNil(t, f.srv.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"gortex-load","version":"1"}}}`)))
	f.srv.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	return ctx
}

// readSource issues the registered read facade's source operation for the
// fixture symbol.
func (f *cleanLinkedSourceFixture) readSource(t *testing.T, ctx context.Context, requestID int) *mcplib.CallToolResult {
	t.Helper()
	args := map[string]any{"operation": "source", "target": map[string]any{"symbol": "repo/main.go::" + f.symbol}, "output": map[string]any{"format": "json", "max_bytes": 0}}
	result, err := externalVersionRegisteredCall(f.srv, ctx, requestID, "read", args)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}
