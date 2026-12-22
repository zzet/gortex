//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
)

// The scope half of the routed-view fixture. newViewStack registers a worktree
// of the indexed repository as an automatic checkout, and that worktree lies
// inside no tracked repository — so the session binding for a cwd there is
// decided by the view catalog, not by the repository registry.

// TestAutomaticCheckoutScope_MatchesThePrimaryRootBinding is the decided rule
// stated as an equality: in scope terms an automatic checkout occupies its
// family primary's repository, so a session inside the worktree resolves the
// same ResolvedScope as one sitting at the primary's own root. Anything less
// is a blind session; anything more is a widening.
func TestAutomaticCheckoutScope_MatchesThePrimaryRootBinding(t *testing.T) {
	v := newViewStack(t)
	inWorktree := sessionCtx("s-worktree", v.worktreeRoot)
	atPrimary := sessionCtx("s-primary", v.repoRoot)

	wsWT, projWT, boundWT := v.srv.sessionScope(inWorktree)
	wsRoot, projRoot, boundRoot := v.srv.sessionScope(atPrimary)
	require.True(t, boundRoot, "the primary root must bind")
	require.True(t, boundWT, "a cwd inside a registered automatic checkout must bind")
	assert.Equal(t, "main-ws", wsWT, "the checkout carries the primary's workspace identity")
	assert.Equal(t, wsRoot, wsWT)
	assert.Equal(t, projRoot, projWT)

	assert.Equal(t, v.srv.sessionRepoCeiling(atPrimary), v.srv.sessionRepoCeiling(inWorktree),
		"the checkout must not carry a ceiling of its own")

	optsWT, _ := v.srv.sessionScopeOptions(inWorktree)
	optsRoot, _ := v.srv.sessionScopeOptions(atPrimary)
	assert.Equal(t, optsRoot, optsWT, "the per-node gate must apply one boundary, not two")

	for _, tc := range []struct {
		name   string
		tool   string
		intent ToolIntent
	}{
		{"locate", "search_symbols", IntentLocate},
		{"reach", "get_callers", IntentReach},
		{"analyze", "analyze", IntentAnalyze},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fromWT, err := v.srv.resolveScopeForRequest(inWorktree, makeReq(tc.tool, nil), tc.intent)
			require.NoError(t, err)
			fromRoot, err := v.srv.resolveScopeForRequest(atPrimary, makeReq(tc.tool, nil), tc.intent)
			require.NoError(t, err)
			assert.Equal(t, fromRoot, fromWT,
				"a %s call from the worktree must resolve the primary root's scope", tc.name)
		})
	}
}

// TestAutomaticCheckoutScope_NestedWorktreeBindsItsFamily covers a worktree
// folder inside another tracked repository's root. The catalog knows the
// folder as an automatic checkout, so it must bind the checkout family's
// primary scope, not the enclosing repository's workspace.
func TestAutomaticCheckoutScope_NestedWorktreeBindsItsFamily(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	inWorktree := sessionCtx("s-nested", v.worktreeRoot)
	atPrimary := sessionCtx("s-primary", v.repoRoot)

	wsWT, _, boundWT := v.srv.sessionScope(inWorktree)
	require.True(t, boundWT)
	assert.Equal(t, "main-ws", wsWT, "the nested checkout must carry its family's workspace")
	optsWT, _ := v.srv.sessionScopeOptions(inWorktree)
	optsRoot, _ := v.srv.sessionScopeOptions(atPrimary)
	assert.Equal(t, optsRoot, optsWT)

	atOther := sessionCtx("s-other", v.otherRoot)
	wsOther, _, _ := v.srv.sessionScope(atOther)
	assert.Equal(t, "other-ws", wsOther, "the enclosing repository's own root keeps its workspace")
}

// TestAutomaticCheckoutScope_AdmitsTheRepoAndNothingElse proves the binding is
// a real boundary rather than an unfiltered one: the sibling repository in
// another workspace stays invisible from inside the worktree, exactly as it is
// from the primary root.
func TestAutomaticCheckoutScope_AdmitsTheRepoAndNothingElse(t *testing.T) {
	v := newViewStack(t)
	ctx := sessionCtx("s-worktree", v.worktreeRoot)

	opts, bound := v.srv.sessionScopeOptions(ctx)
	require.True(t, bound)
	require.True(t, opts.WorkspaceID != "" || len(opts.RepoAllow) > 0,
		"a bound session with no filter at all is the global graph")

	assert.True(t, v.srv.nodeInSessionScope(ctx, searchNode(searchKeeperID, "Keeper", "repo/keep.go", 3)),
		"the repository the checkout belongs to must be visible")

	outsider := searchNode("other/other.go::Other", "Other", "other/other.go", 3)
	outsider.RepoPrefix = "other"
	outsider.WorkspaceID = "other-ws"
	outsider.ProjectID = "other"
	assert.False(t, v.srv.nodeInSessionScope(ctx, outsider),
		"a sibling workspace must stay outside a checkout-bound session")
}

// TestAutomaticCheckoutScope_UnknownCWDStaysUnresolved is the non-widening
// guard. The catalog probe runs on exactly the cwds that used to fail closed,
// so a directory it does not recognise must come back with the same
// unresolved-workspace form it had before — not a workspace, and not nothing.
func TestAutomaticCheckoutScope_UnknownCWDStaysUnresolved(t *testing.T) {
	v := newViewStack(t)
	stranger := t.TempDir()
	ctx := sessionCtx("s-stranger", stranger)

	ws, _, bound := v.srv.sessionScope(ctx)
	require.True(t, bound, "an uncovered cwd binds — blind, not unbound")
	assert.Contains(t, ws, unresolvedWorkspacePrefix)
	assert.Nil(t, v.srv.sessionRepoCeiling(ctx))
	assert.False(t, v.srv.nodeInSessionScope(ctx, searchNode(searchKeeperID, "Keeper", "repo/keep.go", 3)),
		"an unresolved cwd must see nothing, not everything")

	// A directory under the worktree's own parent is still unknown: the
	// binding is containment in a REGISTERED checkout, not proximity to one.
	sibling := filepath.Join(filepath.Dir(v.worktreeRoot), "not-a-checkout")
	wsSibling, _, bound := v.srv.sessionScope(sessionCtx("s-sibling", sibling))
	require.True(t, bound)
	assert.Contains(t, wsSibling, unresolvedWorkspacePrefix)
}

// TestAutomaticCheckoutScope_OnlyLiveAutomaticCheckoutsBind covers the two
// states the shared lane does not answer for. A dedicated checkout is read
// from the indexed corpus under its own repository entry, and a checkout that
// is not ready has no view to occupy — neither may borrow the primary's scope.
func TestAutomaticCheckoutScope_OnlyLiveAutomaticCheckoutsBind(t *testing.T) {
	t.Run("a checkout that is not live falls back to unresolved", func(t *testing.T) {
		v := newViewStack(t)
		v.setWorktreeState(t, store_sqlite.CheckoutStateUnavailable)

		ws, _, bound := v.srv.sessionScope(sessionCtx("s-unavailable", v.worktreeRoot))
		require.True(t, bound)
		assert.Contains(t, ws, unresolvedWorkspacePrefix)
	})

	t.Run("no view catalog keeps the previous behaviour", func(t *testing.T) {
		v := newViewStack(t)
		v.srv.SetMaterializer(nil)

		ws, _, bound := v.srv.sessionScope(sessionCtx("s-no-materializer", v.worktreeRoot))
		require.True(t, bound)
		assert.Contains(t, ws, unresolvedWorkspacePrefix)
	})
}

// TestAutomaticCheckoutScope_CachedAndInvalidated pins the binding to the same
// cache the rest of scope resolution uses: resolved once per cwd, dropped by
// InvalidateSessionScopes so a checkout registered after the session bound is
// picked up on the next call rather than latched away.
func TestAutomaticCheckoutScope_CachedAndInvalidated(t *testing.T) {
	v := newViewStack(t)
	const id = "s-lifecycle"
	ctx := sessionCtx(id, v.worktreeRoot)

	// Bind while the checkout is live, then take it away: the cached binding
	// survives until something invalidates it.
	ws, _, bound := v.srv.sessionScope(ctx)
	require.True(t, bound)
	require.Equal(t, "main-ws", ws)

	v.setWorktreeState(t, store_sqlite.CheckoutStateUnavailable)
	ws, _, _ = v.srv.sessionScope(ctx)
	assert.Equal(t, "main-ws", ws, "precondition: the binding is cached, not re-read per call")

	v.srv.InvalidateSessionScopes()
	ws, _, bound = v.srv.sessionScope(ctx)
	require.True(t, bound)
	assert.Contains(t, ws, unresolvedWorkspacePrefix,
		"InvalidateSessionScopes must drop the checkout binding with every other one")

	// And the reverse direction: a session that bound blind sees the
	// checkout once it exists again.
	v.setWorktreeState(t, store_sqlite.CheckoutStateReady)
	ws, _, _ = v.srv.sessionScope(ctx)
	require.Contains(t, ws, unresolvedWorkspacePrefix, "precondition: still cached")
	v.srv.InvalidateSessionScopes()
	ws, _, _ = v.srv.sessionScope(ctx)
	assert.Equal(t, "main-ws", ws)

	// A revised cwd re-resolves on its own, as it does for every other shape.
	ws, _, _ = v.srv.sessionScope(sessionCtx(id, v.otherRoot))
	assert.Equal(t, "other-ws", ws)
}

// TestAutomaticCheckoutScope_UnboundSessionStaysUnbound: the probe must not
// turn a session with no cwd into a bound one. An embedded stdio client has no
// working directory to bind, and inventing one would clamp the server-default
// scope.
func TestAutomaticCheckoutScope_UnboundSessionStaysUnbound(t *testing.T) {
	v := newViewStack(t)

	_, _, bound := v.srv.sessionScope(WithSessionID(context.Background(), "s-no-cwd"))
	assert.False(t, bound)

	ok, err := v.srv.CheckoutServesCWDChecked(context.Background(), "")
	require.NoError(t, err)
	assert.False(t, ok, "an empty path names no checkout")
}

// TestAutomaticCheckoutScope_NestedWorktreeCatalogErrorIsNotCached covers a
// catalog read that fails for a nested worktree. The session must not fall
// back to the enclosing repository's scope, and must not keep any answer from
// the failed read: the next call binds the checkout's family.
func TestAutomaticCheckoutScope_NestedWorktreeCatalogErrorIsNotCached(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	inWorktree := sessionCtx("s-nested-error", v.worktreeRoot)
	failed, cancel := context.WithCancel(inWorktree)
	cancel()

	wsFailed, _, boundFailed := v.srv.sessionScope(failed)
	require.True(t, boundFailed)
	assert.NotEqual(t, "other-ws", wsFailed, "a failed catalog read must not widen to the enclosing repository")
	assert.NotEqual(t, "main-ws", wsFailed, "a failed catalog read cannot have bound the family")

	assert.Equal(t, "keep.go::Keeper", v.srv.resolveSymbolID(failed, "keep.go::Keeper"), "an unresolved session must not borrow the enclosing repository's prefix")
	root, prefix := v.srv.trackedDiffRepoScope(failed, "")
	assert.Empty(t, prefix)
	assert.Empty(t, root, "an unresolved session must not diff the enclosing repository")

	wsLive, _, boundLive := v.srv.sessionScope(inWorktree)
	require.True(t, boundLive)
	assert.Equal(t, "main-ws", wsLive, "the failed read must not be cached")
}

// TestAutomaticCheckoutScope_PlainNestedCloneKeepsTheEnclosingRepository covers
// a folder with its own .git inside a tracked repository that no family
// registers, such as a vendored clone. The catalog's answer is definite, so
// the session binds to the enclosing repository as it did before the catalog
// was asked first.
func TestAutomaticCheckoutScope_PlainNestedCloneKeepsTheEnclosingRepository(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	clone := filepath.Join(v.repoRoot, "vendor", "clone")
	require.NoError(t, os.MkdirAll(filepath.Join(clone, ".git"), 0o755))

	_, _, err := v.srv.checkoutForRequestPath(sessionCtx("s-plain-nested-probe", clone), clone)
	require.Error(t, err, "the fixture must reach the catalog's definite refusal")

	ws, _, bound := v.srv.sessionScope(sessionCtx("s-plain-nested", clone))
	require.True(t, bound)
	assert.Equal(t, "main-ws", ws)
}

// TestAutomaticCheckoutScope_NestedWorktreeResolvesRelativeIDs covers the two
// path lookups that add a repository prefix for a session: a bare symbol id
// and the diff root. Both must use the checkout family's repository, not the
// enclosing one.
func TestAutomaticCheckoutScope_NestedWorktreeResolvesRelativeIDs(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	inWorktree := sessionCtx("s-nested-ids", v.worktreeRoot)

	assert.Equal(t, "repo/keep.go::Keeper", v.srv.resolveSymbolID(inWorktree, "keep.go::Keeper"))

	root, prefix := v.srv.trackedDiffRepoScope(inWorktree, "")
	assert.Equal(t, "repo", prefix)
	assert.Equal(t, v.repoRoot, root)
}

// TestAutomaticCheckoutScope_NestedWorktreeCatalogFailureStaysUnresolved covers
// a catalog failure that is not retryable, here a closed store. It is not a
// definite answer about the checkout, so the session must not take the
// enclosing repository's workspace.
func TestAutomaticCheckoutScope_NestedWorktreeCatalogFailureStaysUnresolved(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	require.NoError(t, v.store.Close())

	ws, _, bound := v.srv.sessionScope(sessionCtx("s-nested-closed", v.worktreeRoot))
	require.True(t, bound)
	assert.NotEqual(t, "other-ws", ws, "a catalog failure must not widen to the enclosing repository")
	assert.NotEqual(t, "main-ws", ws, "a catalog failure cannot have bound the family")
}

// TestAutomaticCheckoutScope_TrackedRepoBindsDespiteCatalogFailure covers a
// plain tracked repository folder with no nested checkout. A failed catalog
// read says nothing new about it, so the session binds as it always did.
func TestAutomaticCheckoutScope_TrackedRepoBindsDespiteCatalogFailure(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	require.NoError(t, v.store.Close())

	ws, _, bound := v.srv.sessionScope(sessionCtx("s-tracked-closed", v.otherRoot))
	require.True(t, bound)
	assert.Equal(t, "other-ws", ws)
	assert.Equal(t, ws, v.srv.workspaceIDForCWD(v.otherRoot))
	assert.Contains(t, v.srv.stateAwareInstructions(v.otherRoot), "`other`")
}

// TestAutomaticCheckoutScope_ParentFolderKeepsContainedReposDespiteCatalogFailure
// covers a folder above the tracked repositories, such as a workspace root. It
// lies inside no tracked repository, so it cannot be a nested checkout, and a
// failed catalog read must not cost it the contained repository set it bound to
// before.
func TestAutomaticCheckoutScope_ParentFolderKeepsContainedReposDespiteCatalogFailure(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	require.NoError(t, v.store.Close())

	ctx := sessionCtx("s-parent-closed", filepath.Dir(v.repoRoot))
	ws, _, bound := v.srv.sessionScope(ctx)
	require.True(t, bound)
	assert.NotContains(t, ws, unresolvedWorkspacePrefix)
	ss := v.srv.sessionFor(ctx)
	require.NotNil(t, ss)
	assert.True(t, ss.scopeRepoAllow["repo"], "the contained repository stays in scope")
	assert.True(t, ss.scopeRepoAllow["other"], "the contained repository stays in scope")
}

func TestAutomaticCheckoutScope_ParentFolderKeepsSingleContainedRepoDespiteCatalogFailure(t *testing.T) {
	v := newViewStackWithRepos(t, false)
	require.NoError(t, v.store.Close())

	cwd := filepath.Dir(v.repoRoot)
	ws, _, bound := v.srv.sessionScope(sessionCtx("s-parent-with-one-repo", cwd))
	require.True(t, bound)
	require.Equal(t, "main-ws", ws)
	require.Equal(t, ws, v.srv.workspaceIDForCWD(cwd))
	require.Contains(t, v.srv.stateAwareInstructions(cwd), "`repo`")
}

// TestAutomaticCheckoutScope_NestedWorktreeInstructionsNameItsFamily keeps the
// session instructions in step with the scope: a worktree nested inside another
// tracked repository is told about its family's repositories, not the enclosing
// repository's workspace.
func TestAutomaticCheckoutScope_NestedWorktreeInstructionsNameItsFamily(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)

	got := v.srv.stateAwareInstructions(v.worktreeRoot)
	assert.Contains(t, got, "`repo`")
	assert.NotContains(t, got, "`other`")
}

func TestAutomaticCheckoutScope_InstructionsUseObservedNestedCheckout(t *testing.T) {
	for _, state := range []store_sqlite.CheckoutState{store_sqlite.CheckoutStateUnavailable, store_sqlite.CheckoutStateReady} {
		t.Run(string(state), func(t *testing.T) {
			v := newViewStackWithNestedWorktree(t)
			v.setWorktreeState(t, state)
			calls := 0
			lookup := func(ctx context.Context, cwd string) (automaticCheckoutScope, error) {
				calls++
				scope, err := v.srv.scopeForAutomaticCheckoutChecked(ctx, cwd)
				require.NoError(t, err)
				// Setup was readable at admission. A later catalog read is unavailable.
				require.NoError(t, v.store.Close())
				return scope, nil
			}
			got := v.srv.stateAwareInstructionsWithCheckout(t.Context(), v.worktreeRoot, serverInstructions, lookup)
			require.Equal(t, 1, calls)
			require.NotContains(t, got, "`other`")
			if state == store_sqlite.CheckoutStateReady {
				require.Contains(t, got, "`repo`")
			} else {
				require.Contains(t, got, "checkout discovery is pending")
				require.NotContains(t, got, "Tracked repositories")
			}
		})
	}
}

// TestAutomaticCheckoutScope_NestedWorktreeCatalogFailureInstructions covers the
// catalog failure that leaves a nested worktree's scope unresolved: the
// instructions report the admission failure instead of describing the enclosing
// repository as live.
func TestAutomaticCheckoutScope_NestedWorktreeCatalogFailureInstructions(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	require.NoError(t, v.store.Close())

	got := v.srv.stateAwareInstructions(v.worktreeRoot)
	assert.NotContains(t, got, "`other`")
	assert.NotContains(t, got, "Tracked repositories")
}

// TestAutomaticCheckoutScope_NestedWorktreeRecordsItsFamilyWorkspace keeps the
// per-workspace learned tool record in the session's own workspace.
func TestAutomaticCheckoutScope_NestedWorktreeRecordsItsFamilyWorkspace(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)

	assert.Equal(t, "main-ws", v.srv.workspaceIDForCWD(v.worktreeRoot))
	assert.Equal(t, "other-ws", v.srv.workspaceIDForCWD(v.otherRoot))
}

// TestAutomaticCheckoutScope_NestedWorktreeWaitsUntilReady covers a session
// that starts in a nested worktree whose checkout is registered but not ready.
// The folder belongs to the family, so the session stays unresolved rather than
// borrowing the enclosing repository, its instructions say discovery is
// pending, and the next call after the checkout is ready binds the family.
func TestAutomaticCheckoutScope_NestedWorktreeWaitsUntilReady(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	ctx := sessionCtx("s-nested-late", v.worktreeRoot)

	v.setWorktreeState(t, store_sqlite.CheckoutStateUnavailable)
	ws, _, bound := v.srv.sessionScope(ctx)
	require.True(t, bound)
	assert.Contains(t, ws, unresolvedWorkspacePrefix)
	assert.Empty(t, v.srv.workspaceIDForCWD(v.worktreeRoot))
	got := v.srv.stateAwareInstructions(v.worktreeRoot)
	assert.Contains(t, got, "checkout discovery is pending")
	assert.NotContains(t, got, "`other`")

	v.setWorktreeState(t, store_sqlite.CheckoutStateReady)
	ws, _, _ = v.srv.sessionScope(ctx)
	assert.Equal(t, "main-ws", ws, "the unresolved scope is not cached")
}

func TestAutomaticCheckoutScope_RegisteredPendingCheckoutOutsideTrackedRoots(t *testing.T) {
	v := newViewStack(t)
	v.setWorktreeState(t, store_sqlite.CheckoutStateUnavailable)

	instructions := v.srv.stateAwareInstructions(v.worktreeRoot)
	require.Contains(t, instructions, "checkout discovery is pending")
	require.NotContains(t, instructions, "INACTIVE")
}

func TestAutomaticCheckoutScope_RegisteredPendingCheckoutKeepsItsScopeWithoutMarker(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	v.setWorktreeState(t, store_sqlite.CheckoutStateUnavailable)
	require.NoError(t, os.Remove(filepath.Join(v.worktreeRoot, ".git")))

	ctx := sessionCtx("s-registered-pending", v.worktreeRoot)
	ws, _, bound := v.srv.sessionScope(ctx)
	require.True(t, bound)
	require.Contains(t, ws, unresolvedWorkspacePrefix)
	require.Empty(t, v.srv.workspaceIDForCWD(v.worktreeRoot))
	instructions := v.srv.stateAwareInstructions(v.worktreeRoot)
	require.Contains(t, instructions, "checkout discovery is pending")
	require.NotContains(t, instructions, "`other`")

	require.NoError(t, v.store.Close())
	for _, readCtx := range []context.Context{ctx, sessionCtx("s-cold-catalog", v.worktreeRoot)} {
		ws, _, bound := v.srv.sessionScope(readCtx)
		require.True(t, bound)
		require.Contains(t, ws, unresolvedWorkspacePrefix)
	}
	require.Empty(t, v.srv.workspaceIDForCWD(v.worktreeRoot))
	instructions = v.srv.stateAwareInstructions(v.worktreeRoot)
	require.Contains(t, instructions, "checkout_inaccessible")
	require.NotContains(t, instructions, "`other`")
	view, err := v.srv.viewForSessionCWD(ctx)
	require.Nil(t, view, "an ambiguous descendant cannot use the enclosing base view")
	require.Equal(t, graphview.CodeCheckoutInaccessible, graphview.CodeOf(err))
}

// TestAutomaticCheckoutScope_NestedWorktreeNotReadyRefusesToolCalls covers a
// tool call from a nested worktree whose checkout is not ready. The session
// scope is unresolved, so the call is refused as retryable instead of returning
// an empty result that looks real.
func TestAutomaticCheckoutScope_NestedWorktreeNotReadyRefusesToolCalls(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	v.setWorktreeState(t, store_sqlite.CheckoutStateUnavailable)

	res, err := v.callWithView(t, v.worktreeRoot, "get_symbol", nil, captureReader(v.srv, new(graph.Reader)))
	require.NoError(t, err)
	assertToolError(t, res, graphview.CodeViewBuilding)
}

// TestAutomaticCheckoutScope_NestedWorktreeCatalogFailureRecordsNoWorkspace
// keeps a learned tool record out of the enclosing workspace while the catalog
// cannot say which family owns the folder.
func TestAutomaticCheckoutScope_NestedWorktreeCatalogFailureRecordsNoWorkspace(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	require.NoError(t, v.store.Close())

	assert.Empty(t, v.srv.workspaceIDForCWD(v.worktreeRoot))
}

// TestAutomaticCheckoutScope_NestedWorktreeWaitsForItsPrimary covers a ready
// nested checkout whose family primary is not registered yet, as while
// repositories load after a restart. The session stays unresolved, its
// instructions and records do not name the enclosing repository, tool calls are
// refused as retryable, and the session binds the family once the primary is
// registered.
func TestAutomaticCheckoutScope_NestedWorktreeWaitsForItsPrimary(t *testing.T) {
	v := newViewStackWithNestedWorktree(t)
	setPrimaryPrefix := func(prefix string) {
		t.Helper()
		require.NoError(t, v.store.Catalog().UpsertDedicatedGraph(context.Background(), store_sqlite.DedicatedGraph{
			GraphID:         v.graphID,
			OwnerCheckoutID: viewTestPrimary,
			RepoPrefix:      prefix,
			FamilyID:        viewTestFamily,
			IsPrimaryBase:   true,
			State:           reconcile.GraphStateReady,
		}))
	}
	ctx := sessionCtx("s-nested-primary", v.worktreeRoot)

	setPrimaryPrefix("not-registered-yet")
	ws, _, bound := v.srv.sessionScope(ctx)
	require.True(t, bound)
	assert.Contains(t, ws, unresolvedWorkspacePrefix)
	assert.Empty(t, v.srv.workspaceIDForCWD(v.worktreeRoot))
	assert.NotContains(t, v.srv.stateAwareInstructions(v.worktreeRoot), "`other`")
	res, err := v.callWithView(t, v.worktreeRoot, "get_symbol", nil, captureReader(v.srv, new(graph.Reader)))
	require.NoError(t, err)
	assertToolError(t, res, graphview.CodeViewBuilding)

	setPrimaryPrefix("repo")
	ws, _, _ = v.srv.sessionScope(ctx)
	assert.Equal(t, "main-ws", ws)
}

func TestCheckoutAdmissionFailureUnsafeCWD(t *testing.T) {
	err := &UnsafeCWDAdmissionError{
		Path:   "/home/test",
		Reason: "path is the user's home directory",
	}

	code, retryable := CheckoutAdmissionFailure(err)

	require.Equal(t, "cwd_too_broad", code)
	require.False(t, retryable)
	require.ErrorContains(t, err, "too broad")
	instructions := CheckoutAdmissionInstructions("/home/test", err, "base")
	require.Contains(t, instructions, "Start the session in a repository")
	require.NotContains(t, instructions, "Retry after discovery")
}
