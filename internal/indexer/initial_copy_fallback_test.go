package indexer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type initialYieldCopyProbe struct {
	calls  int
	before func()
	err    error
}

func (p *initialYieldCopyProbe) CopyPayloadGeneration(context.Context, int64, int64, string) (GenerationCopyCounts, error) {
	p.calls++
	if p.before != nil {
		p.before()
	}
	return GenerationCopyCounts{}, p.err
}

// shortCopyRetryBackoff keeps the retry count of production with waits a test
// can afford.
var shortCopyRetryBackoff = []time.Duration{
	time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond, 8 * time.Millisecond, 16 * time.Millisecond,
}

// TestClaimedBaseReasonNamesYield: a copy that yields on every attempt is
// retried after each backoff, then the build re-parses into the same
// reservation, and the re-parse's plan names the yield, not a missing copier.
func TestClaimedBaseReasonNamesYield(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff = shortCopyRetryBackoff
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
