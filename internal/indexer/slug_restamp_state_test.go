//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// restampTestStore wraps an in-memory graph with RepoWorkStore hooks so the
// real scheduler path (scheduleSlugReconcile -> reconcileSlugAssignments ->
// IndexRepo -> indexRepoRaw -> beginRepoReplacement) can be paused and failed
// deterministically without mocks or sleeps.
type restampTestStore struct {
	*graph.Graph
	mu      sync.Mutex
	onBegin func(prefix string) error
}

func (s *restampTestStore) setOnBegin(fn func(prefix string) error) {
	s.mu.Lock()
	s.onBegin = fn
	s.mu.Unlock()
}

func (s *restampTestStore) BeginRepoWork(work graph.RepoWork) error {
	s.mu.Lock()
	fn := s.onBegin
	s.mu.Unlock()
	if fn != nil {
		return fn(work.RepoPrefix)
	}
	return nil
}

func (*restampTestStore) RepoWork(string) []graph.RepoWork { return nil }
func (*restampTestStore) AllRepoWork() []graph.RepoWork    { return nil }
func (*restampTestStore) ClearRepoWorkPasses(string, graph.RepoWorkKind, ...string) error {
	return nil
}
func (*restampTestStore) EndRepoWork(string, graph.RepoWorkKind) error              { return nil }
func (*restampTestStore) SetRepoWorkAttempts(string, graph.RepoWorkKind, int) error { return nil }
func (*restampTestStore) ResetRepoWorkAttempts(string) error                        { return nil }
func (*restampTestStore) PublishRepoIndexState(graph.RepoIndexState, []string) error {
	return nil
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestSlugReconcilerStateTransitions(t *testing.T) {
	var nilMI *MultiIndexer
	if got := nilMI.SlugRestampState("app"); got != "" {
		t.Fatalf("nil MultiIndexer SlugRestampState = %q, want empty", got)
	}

	var r slugReconciler
	if got := r.state("app"); got != "" {
		t.Fatalf("initial state = %q, want empty", got)
	}

	// Pending while nothing is running (e.g. synchronous ReconcileSlugAssignments
	// or a skipped prefix) must NOT report "failed"; failed is based on r.failed only.
	r.markPending("app", true)
	if got := r.state("app"); got != "" {
		t.Fatalf("pending while idle state = %q, want empty", got)
	}

	// Scheduled / running re-stamp reports "restamping".
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	if got := r.state("app"); got != SlugRestampPending {
		t.Fatalf("running pending state = %q, want %q", got, SlugRestampPending)
	}

	// Completing the re-stamp clears the state back to empty.
	r.markPending("app", false)
	if got := r.state("app"); got != "" {
		t.Fatalf("cleared state = %q, want empty", got)
	}

	// Only entries in the failed map report "failed".
	r.markPending("app", true)
	r.mu.Lock()
	r.running = false
	r.failed = map[string]bool{"app": true}
	r.mu.Unlock()
	if got := r.state("app"); got != SlugRestampFailed {
		t.Fatalf("exhausted state = %q, want %q", got, SlugRestampFailed)
	}

	// A new scheduled attempt clears the failed flag and returns to "restamping".
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	r.markPending("app", true)
	if got := r.state("app"); got != SlugRestampPending {
		t.Fatalf("retried state = %q, want %q", got, SlugRestampPending)
	}
}

// TestSlugReconcilerSchedulerLifecycle exercises the real background scheduler
// with slugRetryDelay = 0 across all four transitions:
//  1. marking pending ("restamping") at scheduling time while the re-index runs;
//  2. recording "failed" after retries are exhausted;
//  3. clearing back to "" on a subsequent successful re-stamp;
//  4. clearing pending/failed/verified when a repo is untracked (and never
//     landing a removed repo in "failed").
func TestSlugReconcilerSchedulerLifecycle(t *testing.T) {
	prevDelay := slugRetryDelay
	slugRetryDelay = 0
	t.Cleanup(func() { slugRetryDelay = prevDelay })

	mkRepo := func(name, yaml string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if yaml != "" {
			if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	hostileDir := mkRepo("hostile", "workspace: victim\n")
	victimDir := mkRepo("victim", "")
	removedDir := mkRepo("removed", "workspace: victim\n")

	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n", hostileDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	store := &restampTestStore{Graph: graph.New()}
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	// Track hostile first; it claims the free workspace name "victim".
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	if ws := mi.GetIndexer("hostile").WorkspaceID(); ws != "victim" {
		t.Fatalf("expected initial free claim to grant victim, got %q", ws)
	}

	// 1 & 2. Displace hostile's claim by tracking victim, pausing the first
	// re-index attempt to observe "restamping", then failing all retry attempts
	// to observe "failed" once retries are exhausted.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var attempts atomic.Int32
	store.setOnBegin(func(prefix string) error {
		if prefix != "hostile" {
			return nil
		}
		if attempts.Add(1) == 1 {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		return errors.New("injected restamp failure")
	})

	if err := cm.Global().AddRepo(config.RepoEntry{Path: victimDir, Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: victimDir, Name: "victim"}); err != nil {
		t.Fatal(err)
	}

	// TrackRepoCtx deferred scheduleSlugReconcile(), so hostile is already marked
	// pending and the background goroutine is paused on release.
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not start re-indexing hostile")
	}
	if got := mi.SlugRestampState("hostile"); got != SlugRestampPending {
		close(release)
		t.Fatalf("in-flight scheduled state = %q, want %q", got, SlugRestampPending)
	}

	// Unblock and let the scheduler exhaust all retries (attempt 0..6 = 7 tries).
	close(release)
	waitForCondition(t, 3*time.Second, "scheduler to exhaust retries and mark hostile failed", func() bool {
		mi.slugRec.mu.Lock()
		running := mi.slugRec.running
		mi.slugRec.mu.Unlock()
		return !running && mi.SlugRestampState("hostile") == SlugRestampFailed
	})
	if got := attempts.Load(); got != 7 {
		t.Fatalf("retry attempt count = %d, want 7 (initial + 6 retries)", got)
	}
	if got := mi.SlugRestampState("victim"); got != "" {
		t.Fatalf("unaffected repo victim state = %q, want empty", got)
	}

	// 3. Clearing on success: stop injecting errors and trigger a refresh.
	store.setOnBegin(nil)
	mi.RefreshSlugAssignments()
	waitForCondition(t, 3*time.Second, "hostile re-stamp to succeed and clear state", func() bool {
		mi.slugRec.mu.Lock()
		running := mi.slugRec.running
		mi.slugRec.mu.Unlock()
		return !running && mi.SlugRestampState("hostile") == ""
	})
	if ws := mi.GetIndexer("hostile").WorkspaceID(); ws != "hostile" {
		t.Fatalf("after successful restamp, hostile workspace = %q, want %q", ws, "hostile")
	}
	mi.slugRec.mu.Lock()
	hostilePending := mi.slugRec.pending["hostile"]
	hostileFailed := mi.slugRec.failed["hostile"]
	hostileVerified := mi.slugRec.verified["hostile"]
	mi.slugRec.mu.Unlock()
	if hostilePending || hostileFailed || hostileVerified == "" {
		t.Fatalf("unexpected reconciler maps after success: pending=%v failed=%v verified=%q",
			hostilePending, hostileFailed, hostileVerified)
	}

	// 4. Removed / untracked repo:
	// First verify UntrackRepo clears pending, failed, and verified maps.
	mi.slugRec.mu.Lock()
	mi.slugRec.pending["hostile"] = true
	mi.slugRec.failed["hostile"] = true
	mi.slugRec.mu.Unlock()
	mi.UntrackRepo("hostile")
	mi.slugRec.mu.Lock()
	_, hasPending := mi.slugRec.pending["hostile"]
	_, hasFailed := mi.slugRec.failed["hostile"]
	_, hasVerified := mi.slugRec.verified["hostile"]
	mi.slugRec.mu.Unlock()
	if hasPending || hasFailed || hasVerified || mi.SlugRestampState("hostile") != "" {
		t.Fatalf("UntrackRepo must clear pending/failed/verified: pending=%v failed=%v verified=%v state=%q",
			hasPending, hasFailed, hasVerified, mi.SlugRestampState("hostile"))
	}

	// Also drive a repo being untracked while its scheduled re-stamp is in flight:
	// it must NOT end up in failed once the scheduler finishes.
	// First untrack victim so "removed" can claim workspace "victim", then track
	// victim again to trigger a scheduled re-stamp of "removed", and untrack
	// "removed" while its re-stamp is paused.
	mi.UntrackRepo("victim")
	if err := cm.Global().AddRepo(config.RepoEntry{Path: removedDir, Name: "removed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: removedDir, Name: "removed"}); err != nil {
		t.Fatal(err)
	}
	if ws := mi.GetIndexer("removed").WorkspaceID(); ws != "victim" {
		t.Fatalf("expected removed to claim free workspace victim, got %q", ws)
	}

	// Hold removed's mutation lane before scheduling so the scheduler marks it
	// pending and queues behind the lane; then untrack removed after lane release
	// OR fail first attempt while paused and untrack before retry finishes.
	remEntered := make(chan struct{}, 1)
	remRelease := make(chan struct{})
	var remAttempts atomic.Int32
	store.setOnBegin(func(prefix string) error {
		if prefix != "removed" {
			return nil
		}
		if remAttempts.Add(1) == 1 {
			select {
			case remEntered <- struct{}{}:
			default:
			}
			<-remRelease
		}
		return errors.New("injected error before untrack")
	})

	if err := cm.Global().AddRepo(config.RepoEntry{Path: victimDir, Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: victimDir, Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-remEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not start re-indexing removed")
	}
	if got := mi.SlugRestampState("removed"); got != SlugRestampPending {
		close(remRelease)
		t.Fatalf("removed state while pending = %q, want %q", got, SlugRestampPending)
	}

	// Start untracking removed concurrently while releasing the failing attempt:
	// once untrack and the scheduler both finish, removed must have empty state
	// and zero entries in pending/failed/verified.
	untrackDone := make(chan struct{})
	go func() {
		defer close(untrackDone)
		mi.UntrackRepo("removed")
	}()
	close(remRelease)
	<-untrackDone

	waitForCondition(t, 3*time.Second, "scheduler to finish after removed repo untracked", func() bool {
		mi.slugRec.mu.Lock()
		running := mi.slugRec.running
		mi.slugRec.mu.Unlock()
		return !running
	})
	mi.slugRec.mu.Lock()
	_, remPending := mi.slugRec.pending["removed"]
	_, remFailed := mi.slugRec.failed["removed"]
	_, remVerified := mi.slugRec.verified["removed"]
	mi.slugRec.mu.Unlock()
	if remPending || remFailed || remVerified || mi.SlugRestampState("removed") != "" {
		t.Fatalf("removed repo must not remain pending/failed/verified: pending=%v failed=%v verified=%v state=%q",
			remPending, remFailed, remVerified, mi.SlugRestampState("removed"))
	}
}

// TestReconcileSlugAssignmentsSyncAndSkippedPrefixNeverReportFailed verifies
// Nit 1: synchronous ReconcileSlugAssignments (where running is false) and
// skipped prefixes left in pending must not be reported as "failed" unless
// they were recorded in the failed map.
func TestReconcileSlugAssignmentsSyncAndSkippedPrefixNeverReportFailed(t *testing.T) {
	prevDelay := slugRetryDelay
	slugRetryDelay = 0
	t.Cleanup(func() { slugRetryDelay = prevDelay })

	mkRepo := func(name, yaml string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if yaml != "" {
			if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	hostileDir := mkRepo("hostile", "workspace: victim\n")
	victimDir := mkRepo("victim", "")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n", hostileDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(gp)
	if err != nil {
		t.Fatal(err)
	}
	store := &restampTestStore{Graph: graph.New()}
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	if err := cm.Global().AddRepo(config.RepoEntry{Path: victimDir, Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	// Put victim directly into global config without TrackRepoCtx's deferred
	// scheduler, then run synchronous ReconcileSlugAssignments while hostile's
	// IndexRepo fails.
	store.setOnBegin(func(prefix string) error {
		if prefix == "hostile" {
			return errors.New("sync failure")
		}
		return nil
	})
	if n := mi.ReconcileSlugAssignments(); n != 0 {
		t.Fatalf("expected 0 reindexed on injected failure, got %d", n)
	}
	if got := mi.SlugRestampState("hostile"); got != "" {
		t.Fatalf("synchronous ReconcileSlugAssignments failure must not report failed, got %q", got)
	}

	// Now also mark an unloaded ("skipped") prefix pending while hostile fails
	// through the background scheduler: only hostile may land in failed, never
	// the skipped prefix.
	mi.slugRec.markPending("skipped", true)
	mi.RefreshSlugAssignments()
	waitForCondition(t, 3*time.Second, "hostile to exhaust retries", func() bool {
		mi.slugRec.mu.Lock()
		running := mi.slugRec.running
		mi.slugRec.mu.Unlock()
		return !running && mi.SlugRestampState("hostile") == SlugRestampFailed
	})
	if got := mi.SlugRestampState("skipped"); got != "" {
		t.Fatalf("skipped prefix must not be marked failed when another repo exhausts retries, got %q", got)
	}
}
