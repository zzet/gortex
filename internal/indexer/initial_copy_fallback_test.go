//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// TestClaimedBaseReasonNamesYield: a copy that yields on every attempt is
// retried after each backoff, then the build re-parses into the same
// reservation, and the re-parse's plan names the yield, not a missing copier.
func TestClaimedBaseReasonNamesYield(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff, b.copyRetryQuiet = shortCopyRetryBackoff, time.Millisecond
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	probe := &initialYieldCopyProbe{err: &store_sqlite.GenerationCopyYield{QueuedWriters: 2}}
	probe.before = func() {
		row, ok, err := b.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
		if err != nil || !ok || row.State != store_sqlite.ViewGenerationBuilding {
			t.Errorf("copy was not building: %+v %v", row, err)
		}
	}
	id, report := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe})
	attempts := len(shortCopyRetryBackoff) + 1
	if id != claim.GenerationID || report.Coalesced || probe.calls != attempts {
		t.Fatalf("want %d copy attempts into the same reservation: id=%d report=%+v calls=%d", attempts, id, report, probe.calls)
	}
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(plans) != attempts+1 {
		t.Fatalf("want %d copy plans then the re-parse, got %d: %+v", attempts, len(plans), plans)
	}
	for i, plan := range plans[:attempts] {
		if plan.ContextMap()["route"] != "copy_generation_zero" {
			t.Fatalf("plan %d is not a copy: %+v", i, plan.ContextMap())
		}
	}
	last := plans[attempts].ContextMap()
	reason, _ := last["reason"].(string)
	if last["route"] != "reparse_git_tree" || !strings.Contains(reason, "yielded to queued writers") ||
		!strings.Contains(reason, fmt.Sprint(attempts)) || strings.Contains(reason, "no generation copy primitive") {
		t.Fatalf("re-parse plan does not name the yield: %+v", last)
	}
	retries := logs.FilterMessage("initial committed base copy yielded; retrying the copy").All()
	if len(retries) != len(shortCopyRetryBackoff) {
		t.Fatalf("want %d retry lines, got %d", len(shortCopyRetryBackoff), len(retries))
	}
	for i, line := range retries {
		fields := line.ContextMap()
		if fields["attempt"] != int64(i+1) || fields["backoff"] != shortCopyRetryBackoff[i] || fields["yield"] != "2 writer(s) queued" {
			t.Fatalf("retry line %d: %+v", i, fields)
		}
	}
	reference, rreq, rclaim, _ := claimedCopyFixture(t)
	rid, _ := buildClaimedBaseWithReport(t, reference, ClaimedDedicatedBaseRequest{Claim: rclaim, RootPath: rreq.RootPath, WorkspaceID: rreq.WorkspaceID, ProjectID: rreq.ProjectID})
	gotN, gotE := claimedBasePayload(materializeClaimedBase(t, b, req.Identity.GraphID, id).Reader)
	wantN, wantE := claimedBasePayload(materializeClaimedBase(t, reference, rreq.Identity.GraphID, rid).Reader)
	if !reflect.DeepEqual(gotN, wantN) || !reflect.DeepEqual(gotE, wantE) {
		t.Fatal("fallback differs from independent committed-tree reparse")
	}
}

func TestClaimedInitialCopyParentCancellationDoesNotStartFallback(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := &initialYieldCopyProbe{err: store_sqlite.ErrGenerationCopyYielded, before: cancel}
	_, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe})
	if !errors.Is(err, context.Canceled) || errors.Is(err, store_sqlite.ErrGenerationCopyYielded) || probe.calls != 1 || logs.FilterMessage("claimed dedicated base source plan").Len() != 1 {
		t.Fatalf("cancellation retried: %v calls=%d", err, probe.calls)
	}
	row, ok, stateErr := b.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
	if stateErr != nil || !ok || row.State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("canceled reservation lost: %+v %v", row, stateErr)
	}
}

// TestClaimedInitialCopyCancellationDuringBackoffStopsRetrying: a build
// cancelled while it waits to retry a yielded copy returns the cancellation at
// once, without another copy or a re-parse, and keeps its reservation.
func TestClaimedInitialCopyCancellationDuringBackoffStopsRetrying(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff = []time.Duration{time.Hour}
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := &initialYieldCopyProbe{err: store_sqlite.ErrGenerationCopyYielded, before: func() {
		time.AfterFunc(50*time.Millisecond, cancel)
	}}
	started := time.Now()
	_, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe})
	if !errors.Is(err, context.Canceled) || probe.calls != 1 || logs.FilterMessage("claimed dedicated base source plan").Len() != 1 {
		t.Fatalf("cancellation during the backoff: %v calls=%d", err, probe.calls)
	}
	if waited := time.Since(started); waited > time.Minute {
		t.Fatalf("the build waited out the backoff: %s", waited)
	}
	row, ok, stateErr := b.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
	if stateErr != nil || !ok || row.State != store_sqlite.ViewGenerationBuilding {
		t.Fatalf("canceled reservation lost: %+v %v", row, stateErr)
	}
}

// TestClaimedBaseCopyRetriesBeforeReparse runs on the native store. A writer
// queues every 100 ms for 3 s while each copy is held open after writing its
// payload, so every copy in that window yields; a retry after the writers stop
// commits. No re-parse runs, and the base keeps what only a copy carries:
// generation zero's edges from a compiler-grade provider, which a re-parse of
// the committed tree does not reproduce.
func TestClaimedBaseCopyRetriesBeforeReparse(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff = []time.Duration{
		500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
	}
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	from := req.RepoPrefix + "/base.go::Committed"
	if b.Store.AtGeneration(0).GetNode(from) == nil {
		t.Fatalf("fixture lacks %s", from)
	}
	enriched := &graph.Edge{From: from, To: from, Kind: graph.EdgeReferences, FilePath: req.RepoPrefix + "/base.go", Line: 1,
		Origin: graph.OriginLSPResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}
	b.Store.AtGeneration(0).AddBatch(nil, []*graph.Edge{enriched})
	// The repository's payload, before the writers add theirs to another one.
	wantN, wantE := claimedBasePayload(b.Store.AtGeneration(0))

	// Each copy stays open 150 ms after writing its payload, longer than the
	// writers' 100 ms period, so while they run a writer always queues behind
	// it and the copy yields.
	restore := b.Store.SetInitialCopyHookForTest(func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(150 * time.Millisecond):
		}
	})
	defer restore()
	stopWriters := make(chan struct{})
	writersDone := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.After(3 * time.Second)
		for i := 0; ; i++ {
			select {
			case <-stopWriters:
				writersDone <- nil
				return
			case <-deadline:
				writersDone <- nil
				return
			case <-ticker.C:
				id := fmt.Sprintf("other/edit.go::W%d", i)
				node := &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "other/edit.go", RepoPrefix: "other"}
				if err := b.Store.AddBatchChecked([]*graph.Node{node}, nil); err != nil {
					writersDone <- err
					return
				}
			}
		}
	}()
	defer close(stopWriters)

	id, report := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID})
	if err := <-writersDone; err != nil {
		t.Fatalf("queued writer: %v", err)
	}
	if id != claim.GenerationID || report.Coalesced {
		t.Fatalf("not the same reservation: id=%d report=%+v", id, report)
	}
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(plans) < 2 {
		t.Fatalf("the first copy did not yield, so no retry ran: %+v", plans)
	}
	for i, plan := range plans {
		if plan.ContextMap()["route"] != "copy_generation_zero" {
			t.Fatalf("plan %d is not a copy, a re-parse ran: %+v", i, plan.ContextMap())
		}
	}
	if got := logs.FilterMessage("initial committed base copy yielded; retrying the copy").Len(); got != len(plans)-1 {
		t.Fatalf("%d copies but %d retry lines", len(plans), got)
	}

	base := materializeClaimedBase(t, b, req.Identity.GraphID, id).Reader
	found := false
	for _, e := range base.GetOutEdges(from) {
		if e.Kind == graph.EdgeReferences && e.To == from && e.Origin == graph.OriginLSPResolved {
			found = true
		}
	}
	if !found {
		t.Fatal("the base lost generation zero's compiler-grade edge")
	}
	gotN, gotE := claimedBasePayload(base)
	if !reflect.DeepEqual(gotN, wantN) || !reflect.DeepEqual(gotE, wantE) {
		t.Fatal("the base is not generation zero's payload")
	}
}

// TestClaimedBaseCopySurvivesCreatedEventBurst: created events for files the
// index already read keep arriving for as long as the base is being copied.
// They change nothing, so they must not queue writers and force a re-parse.
func TestClaimedBaseCopySurvivesCreatedEventBurst(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff, b.copyRetryQuiet, b.copyRetryWaitLimit = shortCopyRetryBackoff, 10*time.Millisecond, time.Second
	cold := b.Store.AtGeneration(0)
	idx := New(cold, b.Registry, b.Config, b.Logger)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix(req.RepoPrefix)
	idx.SetWorkspaceID(req.WorkspaceID)
	idx.SetProjectID(req.ProjectID)
	if _, err := idx.IndexCtx(t.Context(), req.RootPath); err != nil {
		t.Fatal(err)
	}
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	path := filepath.Join(req.RootPath, "base.go")
	if !idx.indexedFileReceiptMatches(path) {
		t.Fatal("the index left no receipt for the file; the fixture is not a positive control")
	}
	watcher, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	watcher.degradedNoFsnotify = true
	t.Cleanup(func() { _ = watcher.Stop() })

	// Each copy stays open until the burst has delivered several more events
	// or a writer queued behind it.
	var events atomic.Int64
	restore := b.Store.SetInitialCopyHookForTest(func(ctx context.Context) {
		target := events.Load() + 5
		for events.Load() < target && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	})
	defer restore()
	stop, burst := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				burst <- nil
				return
			default:
			}
			if err := watcher.patchGraph(path, ChangeCreated); err != nil {
				burst <- err
				return
			}
			events.Add(1)
			time.Sleep(time.Millisecond)
		}
	}()
	// A burst that fails must not leave the hook waiting for it.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	id, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID})
	close(stop)
	if err := <-burst; err != nil {
		t.Fatalf("created event: %v", err)
	}
	if err != nil || id != claim.GenerationID {
		t.Fatalf("build: id=%d err=%v", id, err)
	}
	requireClaimedRoutes(t, logs, "copy_generation_zero")
}

// TestClaimedBaseCopyWaitsForWritersToPause: a burst of small writes outlasts
// every backoff. The retry waits until the writers pause and then copies,
// where retries started inside the burst would all yield.
func TestClaimedBaseCopyWaitsForWritersToPause(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff, b.copyRetryQuiet, b.copyRetryWaitLimit = shortCopyRetryBackoff, 500*time.Millisecond, 5*time.Minute
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	stopWriters := startClaimedCopyWriters(t, b, 1500*time.Millisecond)
	id, _ := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID})
	stopWriters()
	if id != claim.GenerationID {
		t.Fatalf("not the same reservation: %d", id)
	}
	requireClaimedRoutes(t, logs, "copy_generation_zero", "copy_generation_zero")
}

// TestClaimedBaseCopyWaitIsBounded: writers that never pause cannot hold the
// build back. Every retry still runs, the waits stay inside their limit, and
// the build ends in the re-parse while the writers keep writing.
func TestClaimedBaseCopyWaitIsBounded(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	limit := time.Second
	b.copyRetryBackoff, b.copyRetryQuiet, b.copyRetryWaitLimit = shortCopyRetryBackoff, time.Minute, limit
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	stopWriters := startClaimedCopyWriters(t, b, 0)
	id, _ := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID})
	stopWriters()
	if id != claim.GenerationID {
		t.Fatalf("not the same reservation: %d", id)
	}
	routes := slices.Repeat([]string{"copy_generation_zero"}, len(shortCopyRetryBackoff)+1)
	requireClaimedRoutes(t, logs, append(routes, "reparse_git_tree")...)
	var waited time.Duration
	waits := logs.FilterMessage("initial committed base copy waited for the writers").All()
	for _, line := range waits {
		fields := line.ContextMap()
		spent, _ := fields["waited"].(time.Duration)
		waited += spent
		if fields["quiet"] != false {
			t.Fatalf("a wait took busy writers for a pause: %+v", fields)
		}
	}
	// The slack is for a slow host's timers; the limit itself is one second.
	if len(waits) != len(shortCopyRetryBackoff) || waited < limit/2 || waited > limit+30*time.Second {
		t.Fatalf("%d waits took %s in all, limit %s", len(waits), waited, limit)
	}
}

// startClaimedCopyWriters keeps each copy open until a writer queues behind it
// while writers run: one small write every 5 ms to another repository, for the
// given time after the first copy starts, or until stopped when it is zero.
func startClaimedCopyWriters(t *testing.T, b *SparseGenerationBuilder, lasting time.Duration) (stop func()) {
	t.Helper()
	copying, done := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	var once, stopOnce sync.Once
	var writing atomic.Bool
	writing.Store(true)
	restore := b.Store.SetInitialCopyHookForTest(func(ctx context.Context) {
		once.Do(func() { close(copying) })
		for writing.Load() && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	})
	go func() {
		defer writing.Store(false)
		select {
		case <-copying:
		case <-done:
			finished <- nil
			return
		}
		started := time.Now()
		for i := 0; lasting == 0 || time.Since(started) < lasting; i++ {
			select {
			case <-done:
				finished <- nil
				return
			case <-time.After(5 * time.Millisecond):
			}
			id := fmt.Sprintf("other/edit.go::W%d", i)
			node := &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "other/edit.go", RepoPrefix: "other"}
			if err := b.Store.AddBatchChecked([]*graph.Node{node}, nil); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	stop = func() {
		stopOnce.Do(func() {
			close(done)
			if err := <-finished; err != nil {
				t.Errorf("queued writer: %v", err)
			}
			restore()
		})
	}
	t.Cleanup(stop)
	return stop
}

// requireClaimedRoutes checks the route of every source plan the build logged.
func requireClaimedRoutes(t *testing.T, logs *observer.ObservedLogs, want ...string) {
	t.Helper()
	var got []string
	for _, plan := range logs.FilterMessage("claimed dedicated base source plan").All() {
		route, _ := plan.ContextMap()["route"].(string)
		got = append(got, route)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("source plans %v, want %v", got, want)
	}
}

type initialCopyCloseFailure struct {
	bulkLoadProbe
	failure error
}

func (p *initialCopyCloseFailure) EndGenerationBulkLoad() error {
	_ = p.bulkLoadProbe.EndGenerationBulkLoad()
	return p.failure
}

func TestClaimedInitialCopyCloseFailureDoesNotStartFallback(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	broken := errors.New("bulk close refused")
	loader := &initialCopyCloseFailure{failure: broken}
	probe := &initialYieldCopyProbe{err: store_sqlite.ErrGenerationCopyYielded}
	_, _, err := b.BuildClaimedDedicatedBase(t.Context(), ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe, BulkLoad: loader})
	if !errors.Is(err, broken) || errors.Is(err, store_sqlite.ErrGenerationCopyYielded) || probe.calls != 1 || logs.FilterMessage("claimed dedicated base source plan").Len() != 1 {
		t.Fatalf("close failure hidden by fallback: %v calls=%d", err, probe.calls)
	}
}
