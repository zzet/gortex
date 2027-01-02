//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/reconcile"
)

func TestCheckoutControlReceiptBypassesUnreadyGraph(t *testing.T) {
	for _, ownCWD := range []bool{false, true} {
		name := "explicit_checkout"
		if ownCWD {
			name = "own_cwd"
		}
		t.Run(name, func(t *testing.T) {
			stack := newViewStack(t)
			require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(context.Background(), viewTestWorktree))
			cwd, args := stack.repoRoot, worktreeViewArgs()
			if ownCWD {
				cwd, args = stack.worktreeRoot, nil
			}
			ran := false
			res, err := stack.callWithView(t, cwd, "mutation_status", args,
				func(ctx context.Context) (*mcp.CallToolResult, error) {
					ran = true
					scope := checkoutControlFromContext(ctx)
					require.NotNil(t, scope)
					require.True(t, scope.CheckoutScoped)
					require.Equal(t, viewTestWorktree, scope.Checkout.CheckoutID)
					require.Equal(t, "inc-worktree", scope.Checkout.Incarnation)
					require.Nil(t, scope.Route)
					require.Nil(t, requestViewFromContext(ctx), "receipt metadata must not claim an exact graph")
					return mcp.NewToolResultText(`{"receipts":[]}`), nil
				})
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			require.True(t, ran)
			graphResult, err := stack.callWithView(t, stack.repoRoot, "get_symbol", worktreeViewArgs(), captureReader(stack.srv, new(graph.Reader)))
			require.NoError(t, err)
			assertToolError(t, graphResult, graphview.CodeViewBuilding)
		})
	}
}

func TestCheckoutControlScopesBeforeReadiness(t *testing.T) {
	for _, state := range []store_sqlite.CheckoutState{store_sqlite.CheckoutStateReady, store_sqlite.CheckoutStateUnavailable} {
		t.Run(string(state), func(t *testing.T) {
			stack := newViewStack(t)
			stack.setWorktreeState(t, state)
			require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(context.Background(), viewTestWorktree))
			for _, tool := range []string{"mutation_status", "reindex_repository", "detect_changes", changeToolName} {
				ran := false
				args := worktreeViewArgs()
				if tool == changeToolName {
					args["action"], args["scope"] = "validate", "all"
				}
				res, err := stack.callWithView(t, stack.otherRoot, tool, args,
					func(context.Context) (*mcp.CallToolResult, error) {
						ran = true
						return mcp.NewToolResultText(`{"ok":true}`), nil
					})
				require.NoError(t, err)
				assertToolError(t, res, graphview.CodeSelectorOutOfScope)
				require.False(t, ran, tool)
			}
		})
	}
}

func TestCheckoutControlDistinguishesCanonicalAndSelectedWorktree(t *testing.T) {
	stack := newViewStack(t)
	res, err := stack.callWithView(t, stack.repoRoot, "mutation_status", nil,
		func(ctx context.Context) (*mcp.CallToolResult, error) {
			scope := checkoutControlFromContext(ctx)
			require.NotNil(t, scope)
			require.False(t, scope.CheckoutScoped)
			require.Equal(t, viewTestPrimary, scope.Checkout.CheckoutID)
			return mcp.NewToolResultText(`{"ok":true}`), nil
		})
	require.NoError(t, err)
	require.False(t, res.IsError)
}

func TestCheckoutControlDoesNotAdmitImmutableRecovery(t *testing.T) {
	stack := newViewStack(t)
	for _, kind := range []string{"git_ref", "commit"} {
		value := "refs/heads/main"
		if kind == "commit" {
			value = strings.Repeat("a", 40)
		}
		ran := false
		res, err := stack.callWithView(t, stack.repoRoot, "reindex_repository",
			map[string]any{"view": map[string]any{"kind": kind, "value": value}},
			func(context.Context) (*mcp.CallToolResult, error) {
				ran = true
				return mcp.NewToolResultText(`{"ok":true}`), nil
			})
		require.NoError(t, err)
		assertToolError(t, res, graphview.CodeViewReadOnly)
		require.False(t, ran)
	}
}

func TestCheckoutControlPathAndScopeConfinement(t *testing.T) {
	stack := newViewStack(t)
	scope := &checkoutControlScope{RepoPrefix: "repo", Checkout: store_sqlite.Checkout{RootPath: stack.worktreeRoot}}
	for _, paths := range [][]string{{"../repo/edit.go"}, {filepath.Join(stack.repoRoot, "edit.go")}, {filepath.Join(stack.otherRoot, "other.go")}} {
		require.Error(t, scope.validateReindexPaths("", paths))
	}
	require.NoError(t, scope.validateReindexPaths(stack.worktreeRoot, []string{"repo/edit.go", "new/subdir.go"}))
	require.NoError(t, scope.validateRepoSelector("repo"))
	require.NoError(t, scope.validateRepoSelector(stack.worktreeRoot))
	require.Error(t, scope.validateRepoSelector(stack.repoRoot))
	require.Error(t, scope.validateReindexPaths(stack.repoRoot, nil))
	alias := filepath.Join(t.TempDir(), "checkout-alias")
	require.NoError(t, os.Symlink(stack.worktreeRoot, alias))
	require.NoError(t, scope.validateReindexPaths(alias, []string{filepath.Join(alias, "new/subdir.go")}))
	escape := filepath.Join(stack.worktreeRoot, "escape")
	require.NoError(t, os.Symlink(stack.otherRoot, escape))
	require.Error(t, scope.validateReindexPaths("", []string{filepath.Join(escape, "not-created.go")}))
}

func TestCheckoutControlBaseNeverFallsBackToCWDWorkingTree(t *testing.T) {
	stack := newViewStack(t)
	route, found, err := stack.store.Catalog().GetCheckoutRoute(context.Background(), viewTestWorktree)
	require.NoError(t, err)
	require.True(t, found)
	for _, operation := range []string{"reindex_repository", "detect_changes", "mutation_status", changeToolName} {
		t.Run(operation, func(t *testing.T) {
			ran := false
			args := map[string]any{"view": map[string]any{"kind": "base", "graph_id": route.GraphID}}
			if operation == changeToolName {
				args["action"], args["scope"] = "validate", "all"
			}
			res, err := stack.callWithView(t, stack.worktreeRoot, operation, args,
				func(context.Context) (*mcp.CallToolResult, error) {
					ran = true
					return mcp.NewToolResultText(`{"ok":true}`), nil
				})
			require.NoError(t, err)
			assertToolError(t, res, graphview.CodeViewReadOnly)
			require.False(t, ran)
		})
	}
}

func TestCheckoutControlNeverRecoversUnregisteredNestedCheckoutAsParent(t *testing.T) {
	stack := newViewStack(t)
	nested := filepath.Join(stack.repoRoot, "nested")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: /not-yet-cataloged"), 0o644))
	for _, tc := range []struct {
		name, cwd, operation string
		args                 map[string]any
	}{
		{"reindex-path", stack.repoRoot, "reindex_repository", map[string]any{"path": nested}},
		{"receipt-cwd", nested, "mutation_status", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran := false
			deadline := time.Now().Add(10 * time.Second)
			for {
				res, err := stack.callWithView(t, tc.cwd, tc.operation, tc.args,
					func(context.Context) (*mcp.CallToolResult, error) {
						ran = true
						return mcp.NewToolResultText(`{"ok":true}`), nil
					})
				require.NoError(t, err)
				require.False(t, ran, "nested checkout must never invoke the parent handler")
				require.True(t, res.IsError, viewResultText(t, res))
				// Git discovery may outlast the short per-request admission budget.
				// Retry pending discovery, but retain isolation on every attempt
				// and require the same terminal error once discovery completes.
				if strings.Contains(viewResultText(t, res), indexer.ErrCheckoutMutationBusy.Error()) {
					require.True(t, time.Now().Before(deadline), "checkout discovery did not finish: %s", viewResultText(t, res))
					continue
				}
				assertToolError(t, res, graphview.CodeCheckoutInaccessible)
				break
			}
		})
	}
}

func TestCheckoutControlResolvesLegacyReindexPathToAutomaticCheckout(t *testing.T) {
	stack := newViewStack(t)
	require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(context.Background(), viewTestWorktree))
	res, err := stack.callWithView(t, stack.repoRoot, "reindex_repository",
		map[string]any{"path": stack.worktreeRoot}, func(ctx context.Context) (*mcp.CallToolResult, error) {
			scope := checkoutControlFromContext(ctx)
			require.NotNil(t, scope)
			require.Equal(t, viewTestWorktree, scope.Checkout.CheckoutID)
			require.True(t, scope.CheckoutScoped)
			return mcp.NewToolResultText(`{"ok":true}`), nil
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
}

func TestCheckoutControlOwnCWDRepoPrefixNeverReindexesPrimary(t *testing.T) {
	stack := newViewStack(t)
	require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(context.Background(), viewTestWorktree))
	res, err := stack.callWithView(t, stack.worktreeRoot, "reindex_repository",
		map[string]any{"path": "repo"}, func(ctx context.Context) (*mcp.CallToolResult, error) {
			scope := checkoutControlFromContext(ctx)
			require.NotNil(t, scope)
			require.Equal(t, viewTestWorktree, scope.Checkout.CheckoutID)
			require.True(t, scope.CheckoutScoped)
			return mcp.NewToolResultText(`{"ok":true}`), nil
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
}

func TestCheckoutBindingUnknownFamilyDoesNotInventScope(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	ctx := context.Background()
	before, err := f.store.Catalog().ListRepositoryFamilies(ctx)
	require.NoError(t, err)
	unknown := t.TempDir()
	checkoutMutationGit(t, unknown, "init")
	require.False(t, f.srv.CheckoutServesCWD(ctx, unknown))
	_, found, err := f.srv.checkoutForRequestPath(ctx, unknown)
	require.NoError(t, err)
	require.False(t, found)
	after, err := f.store.Catalog().ListRepositoryFamilies(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after, "ordinary request binding must not track an unknown Git family")
}

func TestCheckoutAdmissionContentionIsRetryableWithoutInventingScope(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	f := newRealCheckoutMutationFixture(t)
	root := filepath.Join(filepath.Dir(f.primary), "admission-busy")
	checkoutMutationGit(t, f.primary, "worktree", "add", "-b", "admission-busy", root)
	ctx := WithSessionCWD(WithSessionID(context.Background(), "real-checkout-lifecycle"), root)
	rec := f.srv.lifecycle.Reconciler()
	release := make(chan struct{})
	samplerEntered := make(chan struct{})
	samplerFinished := make(chan struct{})
	var releaseOnce, samplerOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	reconcile.WithHEADSampler(func(ctx context.Context, root string) (gitstate.HEADState, error) {
		first := false
		samplerOnce.Do(func() {
			first = true
			close(samplerEntered)
		})
		if first {
			defer close(samplerFinished)
		}
		select {
		case <-ctx.Done():
			return gitstate.HEADState{}, errors.New("injected Git subprocess killed")
		case <-release:
			return gitstate.SampleHEAD(ctx, root)
		}
	})(rec)
	t.Cleanup(unblock)
	started := time.Now()
	served, err := f.srv.CheckoutServesCWDChecked(ctx, root)
	require.False(t, served, "pending observation is not a scoped checkout")
	require.ErrorIs(t, err, indexer.ErrCheckoutMutationBusy)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, time.Since(started), 200*time.Millisecond)
	require.Less(t, time.Since(started), time.Second)
	_, found, lookupErr := f.srv.registeredCheckoutForPath(context.Background(), root)
	require.NoError(t, lookupErr)
	require.False(t, found, "timed-out metadata observation must not invent a catalog identity")

	// Exercise the same session's scope cache during the failed observation.
	// It must not remain unresolved once a retry can establish the checkout.
	for _, exact := range []bool{false, true} {
		before := f.facade(t, root, "search", map[string]any{
			"operation": "symbols", "query": "Old", "require_exact": exact,
		})
		assertToolError(t, before, graphview.CodeViewBuilding)
	}
	select {
	case <-samplerEntered:
	default:
		t.Fatal("the controlled discovery never entered the blocked Git sampler")
	}
	select {
	case <-samplerFinished:
		t.Fatal("the facade must finish both requests while the discovery sampler is still blocked")
	default:
	}
	unblock()
	awaitCheckoutAdmission(t, f.srv, ctx, root, time.Now().Add(2*time.Second))
	var exact *mcp.CallToolResult
	require.Eventually(t, func() bool {
		exact = f.facade(t, root, "search", map[string]any{
			"operation": "symbols", "query": "Old", "require_exact": true,
		})
		return !exact.IsError && resultFreshness(t, exact)["exact"] == true
	}, 10*time.Second, 20*time.Millisecond)
	payload := lifecycleResultPayload(t, exact)
	require.NotEmpty(t, payload["results"], "retry must recover the session's selected primary scope, not return silent zeros")
}

func TestCheckoutAdmissionPreservesPrefixCatalogFailure(t *testing.T) {
	stack := newViewStack(t)
	var catalogErr error
	called := false
	scope, err := stack.srv.scopeForAutomaticCheckoutWithPrefix(
		context.Background(), stack.worktreeRoot, func(_ context.Context, checkout store_sqlite.Checkout) (string, error) {
			called = true
			require.Equal(t, viewTestWorktree, checkout.CheckoutID, "checkout lookup must succeed before this injected catalog failure")
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			// Execute the real ListDedicatedGraphs read with a failing context,
			// rather than failing the earlier checkout/family lookup.
			result, lookupErr := stack.srv.repoPrefixForCheckoutChecked(canceled, checkout)
			catalogErr = lookupErr
			require.ErrorIs(t, catalogErr, context.Canceled)
			return result, lookupErr
		})
	require.True(t, called)
	require.True(t, scope.registered, "a failed family lookup still preserves checkout ownership")
	require.Equal(t, cwdScope{}, scope.cwdScope)
	require.Equal(t, catalogErr, err, "catalog failure must not become false,nil/untracked")
	served, err := stack.srv.CheckoutServesCWDChecked(context.Background(), stack.worktreeRoot)
	require.NoError(t, err)
	require.True(t, served)
}

func TestCheckoutLookupFailureRequiresIndependentCanonicalOwnership(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	nested := filepath.Join(f.primary, "unregistered-nested")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: /not-yet-registered"), 0o644))
	lookupErr := errors.New("injected catalog or proof read failure")
	for _, tc := range []struct {
		name, cwd string
		fallback  bool
	}{
		{"canonical", f.primary, true},
		{"automatic_sibling", f.worktree, false},
		{"nested_checkout", nested, false},
		{"unknown", t.TempDir(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view, err := f.srv.viewForCWDLookupError(tc.cwd, lookupErr)
			if tc.fallback {
				require.NoError(t, err)
				require.NotNil(t, view)
				defer view.close()
				require.NotNil(t, view.rider)
				require.False(t, view.rider.Exact, "canonical catalog fallback must remain labeled")
				return
			}
			require.Nil(t, view, "a failed proof must not hand out any base reader or fallback")
			require.Equal(t, graphview.CodeCheckoutInaccessible, graphview.CodeOf(err))
			require.ErrorIs(t, err, lookupErr)
		})
	}
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"stale", indexer.ErrCheckoutMutationStale, graphview.CodeCheckoutInaccessible},
		{"stopped", indexer.ErrCheckoutRefreshStopped, graphview.CodeCheckoutInaccessible},
		{"busy", indexer.ErrCheckoutMutationBusy, graphview.CodeViewBuilding},
		{"canceled", context.Canceled, graphview.CodeCheckoutInaccessible},
		{"deadline", context.DeadlineExceeded, graphview.CodeCheckoutInaccessible},
		{"denied", graphview.NewViewError(graphview.CodeSelectorOutOfScope, "scope denied"), graphview.CodeSelectorOutOfScope},
		{"wrapped_stale", graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "catalog unavailable", indexer.ErrCheckoutMutationStale), graphview.CodeCheckoutInaccessible},
		{"wrapped_busy", graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "catalog unavailable", indexer.ErrCheckoutMutationBusy), graphview.CodeViewBuilding},
		{"wrapped_denied", graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "catalog unavailable", graphview.NewViewError(graphview.CodeSelectorOutOfScope, "scope denied")), graphview.CodeCheckoutInaccessible},
		{"wrapped_unknown", graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "catalog unavailable", graphview.NewViewError(graphview.CodeInvalidViewSelector, "unknown selector")), graphview.CodeCheckoutInaccessible},
		{"joined_denied", errors.Join(graphview.NewViewError(graphview.CodeCheckoutInaccessible, "catalog unavailable"), graphview.NewViewError(graphview.CodeSelectorOutOfScope, "scope denied")), graphview.CodeCheckoutInaccessible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, cwd := range []string{f.primary, f.worktree} {
				view, err := f.srv.viewForCWDLookupError(cwd, tc.err)
				require.Nil(t, view, "an explicit admission failure cannot use even a canonical fallback")
				require.Equal(t, tc.code, graphview.CodeOf(err))
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
}

func TestCheckoutStaleDiscoveryProofNeverReturnsBaseData(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	f := newRealCheckoutMutationFixture(t)
	root := filepath.Join(filepath.Dir(f.primary), "stale-proof")
	checkoutMutationGit(t, f.primary, "worktree", "add", "-b", "stale-proof", root)
	var changed atomic.Bool
	reconcile.WithHEADSampler(func(ctx context.Context, observedRoot string) (gitstate.HEADState, error) {
		head, err := gitstate.SampleHEAD(ctx, observedRoot)
		if err != nil || filepath.Clean(observedRoot) != filepath.Clean(root) || !changed.CompareAndSwap(false, true) {
			return head, err
		}
		// Proof captured the marker before this sampler. A newline keeps Git's
		// target valid but changes the proof bytes before final admission.
		marker := filepath.Join(root, ".git")
		data, err := os.ReadFile(marker)
		if err != nil {
			return gitstate.HEADState{}, err
		}
		if err := os.WriteFile(marker, append(data, '\n'), 0o644); err != nil {
			return gitstate.HEADState{}, err
		}
		return head, nil
	})(f.srv.lifecycle.Reconciler())
	deadline := time.Now().Add(2 * time.Second)
	for {
		started := time.Now()
		result := f.facade(t, root, "search", map[string]any{
			"operation": "symbols", "query": "Old", "options": map[string]any{"limit": 10},
		})
		// Each discovery wait is capped at 250ms, but one facade call can wait
		// at several admission points plus catalog and Git work. 5s keeps a
		// hang check without failing loaded CI runners.
		require.Less(t, time.Since(started), 5*time.Second)
		require.True(t, result.IsError, "stale proof must not expose the primary's Old symbol: %+v", result.Content)
		if strings.Contains(viewResultText(t, result), graphview.CodeViewBuilding) {
			require.True(t, time.Now().Before(deadline), "stale proof was never resolved")
			time.Sleep(10 * time.Millisecond)
			continue
		}
		assertToolError(t, result, graphview.CodeCheckoutInaccessible)
		require.True(t, changed.Load(), "the real post-proof Git marker mutation must execute")
		require.Contains(t, viewResultText(t, result), indexer.ErrCheckoutMutationStale.Error())
		break
	}
}

func TestCheckoutControlClassifiesOnlySupportedOperations(t *testing.T) {
	stack := newViewStack(t)
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"mutation_status", nil, "mutation_status"},
		{"change", map[string]any{"operation": "receipt"}, "mutation_status"},
		{"change", map[string]any{"operation": "detect"}, "detect_changes"},
		{"session", map[string]any{"operation": "change", "arguments": map[string]any{"action": "begin"}}, changeToolName},
		{"session", map[string]any{"operation": "workflow"}, ""},
		{"workspace_admin", map[string]any{"operation": "reindex"}, "reindex_repository"},
		{"edit", map[string]any{"target": map[string]any{"file": "edit.go"}, "match": "a", "replacement": "b"}, ""},
		{"change", map[string]any{"operation": "impact"}, ""},
		{"search_symbols", nil, ""},
	} {
		req := mcp.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = tc.name, tc.args
		require.Equal(t, tc.want, stack.srv.checkoutControlOperation(&req), tc.name)
	}
}

func TestCheckoutControlDoesNotRelaxExactAutoCWDQueries(t *testing.T) {
	// Before the boundary guard, auto-CWD ignored require_exact and invoked
	// the leaf successfully with an exact:false base fallback.
	for _, tc := range []struct {
		name, operation string
		args            map[string]any
	}{
		{"legacy-source", "get_symbol", map[string]any{"require_exact": true}},
		{"facade-source", "read", map[string]any{"operation": "source", "target": map[string]any{"symbol": "repo/edit.go::New"}, "require_exact": true}},
		// A lexical name request proves its own current source scope. Require
		// graph syntax here to keep this whole-view boundary regression strict.
		{"facade-search-options", "search", map[string]any{"operation": "symbols", "query": "New", "required_capabilities": []any{"graph.syntax"}, "options": map[string]any{"require_exact": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.operation != "get_symbol" {
				t.Setenv("GORTEX_TOOLS", "facade-v1")
			}
			stack := newViewStack(t)
			require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(context.Background(), viewTestWorktree))
			ran := false
			res, err := stack.callWithView(t, stack.worktreeRoot, tc.operation, tc.args,
				func(context.Context) (*mcp.CallToolResult, error) {
					ran = true
					return mcp.NewToolResultText(`{"ok":true}`), nil
				})
			require.NoError(t, err)
			assertToolError(t, res, graphview.CodeViewBuilding)
			require.False(t, ran)
		})
	}
}

func TestDetectChangesUsesSelectedCheckoutAndLabelsPendingGraph(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pending, wait bool
	}{
		{name: "ready"},
		{name: "pending", pending: true},
		{name: "wait_expired", pending: true, wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := newViewStack(t)
			for _, dir := range []string{stack.repoRoot, stack.worktreeRoot} {
				stack.initWorktreeGit(t)
				if dir == stack.worktreeRoot {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "edit.go"), []byte(primitiveWorktreeSource), 0o644))
				}
				checkoutMutationGit(t, dir, "add", "-A")
				checkoutMutationGit(t, dir, "commit", "-m", "before")
			}
			require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "keep.go"), []byte("package repo\nfunc PrimaryOnlyChanged() {}\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "edit.go"), []byte("package repo\n\nfunc New() { println(\"changed\") }\n"), 0o644))
			args := map[string]any{"scope": "unstaged", "format": "json"}
			if tc.wait {
				// The route is still readable, but the edit has not published.
				checkout, found, err := stack.store.Catalog().GetCheckout(t.Context(), viewTestWorktree)
				require.NoError(t, err)
				require.True(t, found)
				receipt := pendingFreshnessReceipt(stack.srv, "pending-edit", "repo", filepath.Join(stack.worktreeRoot, "edit.go"), 1)
				receipt.checkoutScoped, receipt.checkoutID, receipt.checkoutIncarnation = true, checkout.CheckoutID, checkout.Incarnation
				stack.srv.freshnessWaiter = &fakeFreshnessWaiter{
					answer: func(_ int, checkoutID, root string) (*indexer.CheckoutRefreshTicket, error) {
						return pendingTicket(checkoutID, root), nil
					},
				}
				args["require_fresh"] = true
				args["freshness_scope"] = "relations"
				args["wait_deadline"] = time.Now().Add(200 * time.Millisecond).Format(time.RFC3339Nano)
			} else if tc.pending {
				require.NoError(t, stack.store.Catalog().DeleteCheckoutRoute(t.Context(), viewTestWorktree))
			}
			res := stack.callRegisteredWithView(t, "detect_changes", args)
			payload := decodeFileOpsResult(t, res)
			require.Equal(t, stack.worktreeRoot, payload["repo_root"])
			files, ok := payload["changed_files"].([]any)
			require.True(t, ok)
			require.Len(t, files, 1)
			require.True(t, strings.HasSuffix(files[0].(string), "edit.go"))
			if tc.pending {
				require.Equal(t, false, payload["complete"])
				require.Equal(t, "pending", payload["graph_status"])
				if tc.wait {
					require.Equal(t, freshReasonDeadlineExceeded, resultFreshness(t, res)["fresh_reason"])
					require.Contains(t, payload["detail"], "publication is pending")
					require.NotContains(t, payload["detail"], "require_fresh:true")
				} else {
					require.Contains(t, payload["detail"], "require_fresh:true")
					require.Contains(t, payload["detail"], `freshness_scope:"relations"`)
					require.Contains(t, payload["detail"], "RFC3339 wait_deadline")
				}
				require.Equal(t, "UNKNOWN", payload["risk"])
				require.Empty(t, payload["changed_symbols"])
			} else {
				require.NotEmpty(t, payload["changed_symbols"])
				require.NotContains(t, viewResultText(t, res), "require_fresh:true")
			}
		})
	}
}

// An exact detect whose selection already failed with the precise
// freshness refusal (the wait_deadline expired, or publication failed)
// must surface THAT refusal at the require_exact gate. The checkout-scoped
// detect/change fallback used to discard the selection error and answer
// with a generic "retry after publication" that named neither the
// deadline that expired nor the fresh_reason that failed — sending the
// caller to extend a wait that was not the problem, or to wait for a
// publication that had already happened. The same failure without
// require_exact keeps serving the handler the labelled fallback view.
func TestExactDetectPreservesViewFailureCause(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
		exact  bool
	}{
		{name: "deadline expiry", exact: true},
		{name: "publication failed", failed: true, exact: true},
		{name: "nonexact deadline expiry still answers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := newViewStack(t)
			if tc.failed {
				stack.srv.freshnessWaiter = &fakeFreshnessWaiter{
					answer: func(_ int, checkoutID, root string) (*indexer.CheckoutRefreshTicket, error) {
						return failedTicket(checkoutID, root), nil
					},
				}
			} else {
				stack.srv.freshnessWaiter = &fakeFreshnessWaiter{
					answer: func(_ int, checkoutID, root string) (*indexer.CheckoutRefreshTicket, error) {
						return pendingTicket(checkoutID, root), nil
					},
				}
			}
			deadline := time.Now().Add(250 * time.Millisecond)
			view := map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}
			if tc.exact {
				view[requireExactArgName] = true
			}
			args := map[string]any{
				"view": view,
				"options": map[string]any{
					requireFreshArgName:   true,
					freshnessScopeArgName: "relations",
					waitDeadlineArgName:   deadline.Format(time.RFC3339Nano),
				},
			}
			ran := false
			started := time.Now()
			res, err := stack.callWithView(t, stack.worktreeRoot, "detect_changes", args,
				func(context.Context) (*mcp.CallToolResult, error) {
					ran = true
					return mcp.NewToolResultText(`{"ok":true}`), nil
				})
			require.NoError(t, err)
			elapsed := time.Since(started)
			text := viewResultText(t, res)
			if !tc.exact {
				require.False(t, res.IsError, text)
				require.True(t, ran, "a nonexact caller still reads the labelled fallback view: %s", text)
				return
			}
			require.False(t, ran, "an exact caller must not be served the fallback view: %s", text)
			assertToolError(t, res, graphview.CodeViewBuilding)
			require.NotNil(t, res.Meta)
			meta, ok := res.Meta.AdditionalFields["freshness"].(map[string]any)
			require.True(t, ok, "%v", res.Meta)
			require.Contains(t, meta, "waited_ms")
			if tc.failed {
				require.Equal(t, "failed", meta["graph_freshness"])
				require.Equal(t, "publication_failed", meta["fresh_reason"])
			} else {
				require.Equal(t, "pending", meta["graph_freshness"])
				require.Equal(t, "deadline_exceeded", meta["fresh_reason"])
				require.Equal(t, deadline.UTC().Format(time.RFC3339), meta["wait_deadline"])
			}
			require.NotContains(t, text, "the requested exact checkout view is unavailable",
				"the gate discarded the selection failure's own cause: %s", text)
			switch {
			case tc.failed:
				require.Contains(t, text, freshReasonPublicationFailed,
					"the refusal must name the failed publication: %s", text)
			default:
				require.Contains(t, text,
					"did not reach the current working copy before wait_deadline "+deadline.UTC().Format(time.RFC3339),
					"the refusal must name the wait_deadline that expired: %s", text)
				require.Contains(t, text, "waited", "the refusal must report the wait: %s", text)
			}
			require.Less(t, elapsed, 15*time.Second,
				"an exact detect outran its wait_deadline by an unbounded margin: %s", text)
		})
	}
}

func BenchmarkCheckoutControlReceiptWhileGraphPending(b *testing.B) {
	fixture := newRealCheckoutMutationFixture(b)
	require.NoError(b, fixture.store.Catalog().DeleteCheckoutRoute(context.Background(), fixture.checkoutID))
	ctx := WithSessionCWD(WithSessionID(context.Background(), "benchmark-checkout-control"), fixture.primary)
	handler := fixture.srv.wrapControlToolHandler(fixture.srv.handleMutationStatus)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := mcp.CallToolRequest{}
		req.Params.Name = "mutation_status"
		req.Params.Arguments = map[string]any{"view": map[string]any{"kind": "worktree", "checkout_id": fixture.checkoutID}}
		result, err := handler(ctx, req)
		if err != nil || result == nil || result.IsError {
			b.Fatalf("receipt control failed: result=%+v error=%v", result, err)
		}
	}
}
