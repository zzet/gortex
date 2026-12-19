//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// Issue #931: in a linked worktree every edit_file was refused as a stale
// mutation view while reads of the same file stayed exact. reconcile_checkouts
// reported success without clearing it, and only a new MCP session did.
//
// Both tests keep one MCP session for the whole run. The session reads and
// edits the automatic linked checkout first, so it is bound before the
// checkout changes under it. After the change, edit_file must either be
// admitted, or be refused once with a typed error that names a recovery, and
// then be admitted after reconcile_checkouts and the fresh view it promises.
// A second refusal, or a view that never refreshes, is the reported bug.

// The reported first variant: the checkout's HEAD moves through plain
// `git commit`s made outside Gortex (docs files only, as reported).
func TestLinkedCheckoutEditRecoversAfterExternalCommitsInTheSameSession(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	session := linkedMutationSession(f, "linked-mutation-external-commits")

	session.bindWithReadAndEdit(t, "func New() {}", "func BeforeTheCommits() {}")

	// Plain commits outside Gortex move HEAD under the bound session.
	before := linkedHeadTree(t, f.worktree)
	for i, name := range []string{"notes.md", "changes.md"} {
		dir := filepath.Join(f.worktree, "docs")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(fmt.Sprintf("# note %d\n", i)), 0o644))
		checkoutMutationGit(t, f.worktree, "add", "docs/"+name)
		checkoutMutationGit(t, f.worktree, "commit", "-q", "-m", "docs: "+name)
	}
	require.NotEqual(t, before, linkedHeadTree(t, f.worktree), "setup: the external commits did not move HEAD")

	session.editRecovers(t, "func BeforeTheCommits() {}", "func AfterTheCommits() {}")
}

// The reported second variant: the family's primary is moved away and back
// with set-primary, and the worktree's own corpus is then untracked, which
// demotes it to an automatic checkout again. The session that was bound to
// the automatic checkout before the mode change keeps going.
func TestLinkedCheckoutEditRecoversAfterSetPrimaryAndUntrackInTheSameSession(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	session := linkedMutationSession(f, "linked-mutation-mode-change")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	overview, err := f.srv.lifecycle.FamiliesOverview(ctx, "")
	require.NoError(t, err)
	mainGraph := ""
	for _, family := range overview.Families {
		for _, checkout := range family.Checkouts {
			if checkout.CheckoutID == f.checkoutID {
				mainGraph = family.PrimaryGraphID
			}
		}
	}
	require.NotEmpty(t, mainGraph, "setup: the family has no primary graph")

	session.bindWithReadAndEdit(t, "func New() {}", "func BeforeTheModeChange() {}")
	// A committed tree, so the worktree's own corpus can serve as a base.
	checkoutMutationGit(t, f.worktree, "commit", "-q", "-am", "worktree edit")

	// Track the worktree: it gets a dedicated corpus of its own.
	tracked, err := f.srv.lifecycle.Register(ctx, config.RepoEntry{Path: f.worktree}, indexer.TrackSourceCLI)
	require.NoError(t, err, "setup: track the worktree")
	require.NoError(t, tracked.CatalogErr, "setup: track the worktree")
	require.Equal(t, f.checkoutID, tracked.CheckoutID, "setup: tracking re-keyed the checkout")
	require.NotEqual(t, mainGraph, tracked.GraphID)

	// Make the worktree's corpus the family primary (the wrong primary the
	// report started from), then move the primary back to the main corpus.
	for _, graphID := range []string{tracked.GraphID, mainGraph} {
		preview, err := f.srv.lifecycle.PreviewSetPrimary(ctx, graphID)
		require.NoError(t, err, "setup: preview set-primary %s", graphID)
		require.True(t, preview.Ready, "setup: set-primary %s is blocked: %v", graphID, preview.Blockers)
		moved, err := f.srv.lifecycle.SetPrimary(ctx, graphID)
		require.NoError(t, err, "setup: set-primary %s", graphID)
		require.Empty(t, moved.Errors, "setup: set-primary %s", graphID)
	}

	// Untrack the worktree: its corpus is retired and it is automatic again.
	untracked, err := f.srv.lifecycle.Untrack(ctx, f.worktree)
	require.NoError(t, err, "setup: untrack the worktree")
	require.True(t, untracked.Demoted, "setup: untrack did not demote the worktree: %+v", untracked)

	// What `repos explain-view` showed in the report: an automatic checkout
	// with an active route. Only then does the session edit.
	session.awaitServedCheckout(t, linkedHeadTree(t, f.worktree))

	session.editRecovers(t, "func BeforeTheModeChange() {}", "func AfterTheModeChange() {}")
}

// linkedMutationSessionFixture is one MCP session (one session id, one cwd)
// working in the fixture's linked worktree.
type linkedMutationSessionFixture struct {
	f   *realCheckoutMutationFixture
	ctx context.Context
}

func linkedMutationSession(f *realCheckoutMutationFixture, sessionID string) *linkedMutationSessionFixture {
	return &linkedMutationSessionFixture{
		f:   f,
		ctx: WithSessionCWD(WithSessionID(context.Background(), sessionID), f.worktree),
	}
}

func (s *linkedMutationSessionFixture) call(t *testing.T, name string, handler mcpserver.ToolHandlerFunc, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	result, err := s.f.srv.wrapToolHandler(handler)(s.ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func (s *linkedMutationSessionFixture) edit(t *testing.T, oldText, newText string) *mcplib.CallToolResult {
	t.Helper()
	return s.call(t, "edit_file", s.f.srv.handleEditFile, map[string]any{
		"path": "repo/edit.go", "old_string": oldText, "new_string": newText,
	})
}

// bindWithReadAndEdit binds the session to the automatic checkout: an exact
// read, then one admitted edit whose graph refresh completes.
func (s *linkedMutationSessionFixture) bindWithReadAndEdit(t *testing.T, oldText, newText string) {
	t.Helper()
	read := s.call(t, "read_file", s.f.srv.handleReadFile, map[string]any{"path": "repo/edit.go"})
	require.False(t, read.IsError, "setup: read before the change: %s", viewResultText(t, read))
	if rider := linkedFreshnessRider(t, read); rider != nil {
		require.Equal(t, true, rider["exact"], "setup: the session's first read was not exact: %+v", rider)
	}
	written := s.edit(t, oldText, newText)
	require.False(t, written.IsError, "setup: edit before the change: %s", viewResultText(t, written))
	s.requireApplied(t, written, newText)
}

func (s *linkedMutationSessionFixture) requireApplied(t *testing.T, written *mcplib.CallToolResult, newText string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(data), newText)
	s.f.awaitMutation(t, s.f.worktree, written)
}

// editRecovers is the done-when of #931 for one session: the edit is
// admitted, or refused once with a typed error naming a recovery and then
// admitted after reconcile_checkouts and the fresh view, with no new session.
func (s *linkedMutationSessionFixture) editRecovers(t *testing.T, oldText, newText string) {
	t.Helper()
	first := s.edit(t, oldText, newText)
	if !first.IsError {
		s.requireApplied(t, first, newText)
		return
	}
	refusal := viewResultText(t, first)
	requireTypedRecoverableRefusal(t, refusal)
	data, err := os.ReadFile(filepath.Join(s.f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(data), oldText, "a refused edit changed the file: %s", refusal)

	reconciled := s.call(t, "reconcile_checkouts", s.f.srv.handleReconcileCheckouts, map[string]any{"family": s.f.worktree})
	require.False(t, reconciled.IsError, "reconcile_checkouts failed after the refusal %q: %s", refusal, viewResultText(t, reconciled))
	s.awaitServedCheckout(t, linkedHeadTree(t, s.f.worktree))

	second := s.edit(t, oldText, newText)
	require.False(t, second.IsError,
		"the edit was refused again after reconcile_checkouts and a fresh view, in the same session\nfirst refusal: %s\nsecond refusal: %s\ncheckout: %s",
		refusal, viewResultText(t, second), s.describeCheckout(t))
	s.requireApplied(t, second, newText)
}

// requireTypedRecoverableRefusal accepts a still-building view (retryable by
// its code), a read-only refusal at admission, or a write the pre-commit
// sample cancelled (disk_status=not_applied), as long as it wrote nothing and
// names a retry.
func requireTypedRecoverableRefusal(t *testing.T, refusal string) {
	t.Helper()
	switch {
	case strings.Contains(refusal, graphview.CodeViewBuilding):
	case strings.Contains(refusal, graphview.CodeViewReadOnly):
		require.Contains(t, refusal, "no files were changed", "the refusal does not say whether it wrote: %s", refusal)
		require.Contains(t, strings.ToLower(refusal), "retry", "the refusal names no recovery: %s", refusal)
	case strings.Contains(refusal, "disk_status=not_applied"):
		require.Contains(t, refusal, "nothing was written", "the refusal does not say whether it wrote: %s", refusal)
		require.Contains(t, strings.ToLower(refusal), "retry", "the refusal names no recovery: %s", refusal)
	default:
		t.Fatalf("the edit was refused without a typed view error: %s", refusal)
	}
}

// awaitServedCheckout waits until the checkout is an automatic, ready
// checkout with an active route whose commit layer was built for tree.
func (s *linkedMutationSessionFixture) awaitServedCheckout(t *testing.T, tree string) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(45 * time.Second)
	for {
		if s.servedAt(ctx, tree) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the checkout never served a fresh view for HEAD tree %s: %s", tree, s.describeCheckout(t))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *linkedMutationSessionFixture) servedAt(ctx context.Context, tree string) bool {
	catalog := s.f.store.Catalog()
	checkout, found, err := catalog.GetCheckout(ctx, s.f.checkoutID)
	if err != nil || !found || checkout.State != store_sqlite.CheckoutStateReady ||
		checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		return false
	}
	route, found, err := catalog.GetCheckoutRoute(ctx, s.f.checkoutID)
	if err != nil || !found || route.State != store_sqlite.RouteActive ||
		route.CommitGenerationID == 0 || route.DirtyGenerationID == 0 {
		return false
	}
	commit, found, err := catalog.GetViewGeneration(ctx, route.CommitGenerationID)
	return err == nil && found && commit.TreeOID == tree
}

// describeCheckout renders the catalog rows a refusal is decided from, so a
// failure shows which of them stayed stale.
func (s *linkedMutationSessionFixture) describeCheckout(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	catalog := s.f.store.Catalog()
	checkout, found, err := catalog.GetCheckout(ctx, s.f.checkoutID)
	if err != nil || !found {
		return fmt.Sprintf("checkout row unavailable (found=%v err=%v)", found, err)
	}
	out := fmt.Sprintf("state=%s desired=%s effective=%s transition=%q unavailable_since=%d removal_detected_at=%d head_commit=%s head_tree=%s",
		checkout.State, checkout.DesiredMode, checkout.EffectiveMode, checkout.ActiveIntentTransitionID,
		checkout.UnavailableSince, checkout.RemovalDetectedAt, checkout.HeadCommit, checkout.HeadTree)
	route, found, err := catalog.GetCheckoutRoute(ctx, s.f.checkoutID)
	if err != nil || !found {
		return out + fmt.Sprintf("; route unavailable (found=%v err=%v)", found, err)
	}
	out += fmt.Sprintf("; route graph=%s state=%s epoch=%d commit=%d dirty=%d",
		route.GraphID, route.State, route.RouteEpoch, route.CommitGenerationID, route.DirtyGenerationID)
	if commit, found, err := catalog.GetViewGeneration(ctx, route.CommitGenerationID); err == nil && found {
		out += fmt.Sprintf("; commit layer tree=%s state=%s", commit.TreeOID, commit.State)
	}
	return out
}

func linkedHeadTree(t *testing.T, root string) string {
	t.Helper()
	return checkoutMutationGit(t, root, "rev-parse", "HEAD^{tree}")
}

// linkedFreshnessRider returns the result's freshness rider, or nil when the
// result is not a JSON object carrying one.
func linkedFreshnessRider(t *testing.T, result *mcplib.CallToolResult) map[string]any {
	t.Helper()
	var payload map[string]any
	if json.Unmarshal([]byte(viewResultText(t, result)), &payload) != nil {
		return nil
	}
	rider, _ := payload["freshness"].(map[string]any)
	return rider
}
