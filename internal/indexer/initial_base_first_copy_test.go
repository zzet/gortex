//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// TestInitialBasePublisherJoinFirstCopyAttempts: the join refuses an
// unreleased queue, honours its deadline, counts each request once however
// often its settler runs, and returns when every request queued on entry has
// settled.
func TestInitialBasePublisherJoinFirstCopyAttempts(t *testing.T) {
	p := &InitialBasePublisher{ctx: t.Context(), logger: zap.NewNop(), changed: make(chan struct{})}
	p.enqueueLocked(basePublishRequest{prefix: "first"})
	p.enqueueLocked(basePublishRequest{prefix: "second"})
	require.ErrorContains(t, p.JoinFirstCopyAttempts(t.Context()), "has not been released")

	p.drainReleased = true
	expired, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, p.JoinFirstCopyAttempts(expired), context.DeadlineExceeded)

	done := make(chan error, 1)
	go func() { done <- p.JoinFirstCopyAttempts(t.Context()) }()

	// The build settles the first request's copy attempt, then the worker
	// records the outcome with the same settler: one request, one count.
	settle := p.firstCopySettler()
	settle()
	settle()
	p.record(InitialBasePublication{RepoPrefix: "first", GenerationID: 1}, nil, settle)
	p.mu.Lock()
	require.Equal(t, 1, p.firstSettled)
	p.mu.Unlock()
	select {
	case err := <-done:
		t.Fatalf("the join returned with one of two requests settled: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	// A publication that never reached a build settles when it is recorded.
	p.record(InitialBasePublication{RepoPrefix: "second", Skipped: "no dependent checkout"}, nil, nil)
	require.NoError(t, <-done)
}

// TestClaimedBaseSettlesTheFirstCopyAttemptWhenItYields: watcher start waits
// only for the first copy attempt, so the build reports it settled when that
// attempt yields, not after the retries or the re-parse that follow.
func TestClaimedBaseSettlesTheFirstCopyAttemptWhenItYields(t *testing.T) {
	b, req, claim, _ := claimedCopyFixture(t)
	b.copyRetryBackoff, b.copyRetryQuiet = shortCopyRetryBackoff, time.Millisecond
	indexGenerationZero(t, b, req)
	probe := &initialYieldCopyProbe{err: &store_sqlite.GenerationCopyYield{QueuedWriters: 1}}
	var settledAfter atomic.Int64
	settledAfter.Store(-1)
	ctx := withFirstCopySettled(t.Context(), func() {
		settledAfter.CompareAndSwap(-1, int64(probe.calls))
	})
	if _, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath,
		WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe}); err != nil {
		t.Fatalf("build: %v", err)
	}
	if got := settledAfter.Load(); got != 1 {
		t.Fatalf("first copy attempt reported settled after %d copy attempt(s), want 1", got)
	}
}

// TestClaimedBaseSettlesBeforeAReparse: a build that will not copy reports the
// first copy attempt settled when it chooses its route, so watcher start never
// waits through a re-parse.
func TestClaimedBaseSettlesBeforeAReparse(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	var published, settledBeforePublish atomic.Bool
	ctx := withFirstCopySettled(t.Context(), func() {
		if !published.Load() {
			settledBeforePublish.Store(true)
		}
	})
	request := ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID,
		PrePublish: func(context.Context, int64) error {
			published.Store(true)
			return nil
		}}
	if _, _, err := b.buildClaimedDedicatedBase(ctx, request, "the test refuses the copy"); err != nil {
		t.Fatalf("build: %v", err)
	}
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(plans) != 1 || plans[0].ContextMap()["route"] != "reparse_git_tree" {
		t.Fatalf("want one re-parse plan, got %+v", plans)
	}
	if !published.Load() || !settledBeforePublish.Load() {
		t.Fatalf("re-parse published=%v, first copy attempt settled before it=%v", published.Load(), settledBeforePublish.Load())
	}
}
