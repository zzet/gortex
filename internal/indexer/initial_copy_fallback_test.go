package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

func TestClaimedBaseReasonNamesYield(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	probe := &initialYieldCopyProbe{err: store_sqlite.ErrGenerationCopyYielded}
	probe.before = func() {
		row, ok, err := b.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
		if err != nil || !ok || row.State != store_sqlite.ViewGenerationBuilding {
			t.Errorf("copy was not building: %+v %v", row, err)
		}
	}
	var delays []time.Duration
	wait := func(ctx context.Context, delay time.Duration) error { delays = append(delays, delay); return ctx.Err() }
	id, report := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{retryWait: wait, Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe})
	if id != claim.GenerationID || report.Coalesced || probe.calls != 6 || !reflect.DeepEqual(delays, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}) {
		t.Fatalf("not six copies and same reservation: id=%d report=%+v calls=%d", id, report, probe.calls)
	}
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(plans) != 7 || plans[0].ContextMap()["route"] != "copy_generation_zero" || plans[6].ContextMap()["route"] != "reparse_git_tree" || !strings.Contains(plans[6].ContextMap()["reason"].(string), "yielded to queued writers after 6 attempts") {
		t.Fatalf("wrong route sequence: %+v", plans)
	}
	reference, rreq, rclaim, _ := claimedCopyFixture(t)
	rid, _ := buildClaimedBaseWithReport(t, reference, ClaimedDedicatedBaseRequest{Claim: rclaim, RootPath: rreq.RootPath, WorkspaceID: rreq.WorkspaceID, ProjectID: rreq.ProjectID})
	gotN, gotE := claimedBasePayload(materializeClaimedBase(t, b, req.Identity.GraphID, id).Reader)
	wantN, wantE := claimedBasePayload(materializeClaimedBase(t, reference, rreq.Identity.GraphID, rid).Reader)
	if !reflect.DeepEqual(gotN, wantN) || !reflect.DeepEqual(gotE, wantE) {
		t.Fatal("fallback differs from independent committed-tree reparse")
	}
}

func TestClaimedBaseRechecksDirtyTreeAfterYield(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	probe := &initialYieldCopyProbe{err: store_sqlite.ErrGenerationCopyYielded}
	wait := func(context.Context, time.Duration) error {
		return os.WriteFile(filepath.Join(req.RootPath, "dirty.go"), []byte("package dedicated"), 0600)
	}
	buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe, retryWait: wait})
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if probe.calls != 1 || len(plans) != 2 || plans[1].ContextMap()["route"] != "reparse_git_tree" || plans[1].ContextMap()["reason"] != "the working tree has uncommitted changes" {
		t.Fatalf("did not revalidate changed source: %+v", plans)
	}
}

func TestClaimedBaseCancellationDuringBackoff(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: &initialYieldCopyProbe{err: store_sqlite.ErrGenerationCopyYielded}, retryWait: func(ctx context.Context, _ time.Duration) error {
			close(waiting)
			return waitForCopyRetry(ctx, time.Hour)
		}})
		done <- err
	}()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("no backoff: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no backoff")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || logs.FilterMessage("claimed dedicated base source plan").Len() != 1 {
			t.Fatalf("cancellation retried: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt backoff")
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

type nativeCopyTurn func(context.Context, int64, int64, string) (GenerationCopyCounts, error)

func (turn nativeCopyTurn) CopyPayloadGeneration(ctx context.Context, from, to int64, prefix string) (GenerationCopyCounts, error) {
	return turn(ctx, from, to, prefix)
}

func TestClaimedBaseCopyUnderPeriodicWrites(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	// Give the native INSERT ... SELECT enough indexed rows to overlap the
	// periodic foreground writer; it is SQLite, not the probe, that yields.
	nodes := make([]*graph.Node, 20000)
	for i := range nodes {
		id := fmt.Sprintf("%s:bulk:%d", req.RepoPrefix, i)
		nodes[i] = &graph.Node{ID: id, Name: id, RepoPrefix: req.RepoPrefix, Kind: graph.KindFunction, FilePath: "bulk.go"}
	}
	if err := b.Store.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	start := sync.OnceFunc(func() { close(started) })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		select {
		case <-started:
		case <-ctx.Done():
			done <- ctx.Err()
			return
		}
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case <-ctx.Done():
				done <- ctx.Err()
				return
			case <-deadline.C:
				done <- nil
				return
			case <-ticker.C:
				if err := b.Store.AddBatchCheckedContext(ctx, []*graph.Node{{ID: "foreground", Name: "foreground", RepoPrefix: "other", Kind: graph.KindFunction}}, nil); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	turn := nativeCopyTurn(func(ctx context.Context, from, to int64, prefix string) (GenerationCopyCounts, error) {
		start()
		return b.Store.CopyPayloadGenerationCooperatively(ctx, from, to, prefix)
	})
	id, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: turn})
	if err != nil {
		t.Fatal(err)
	}
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(plans) < 1 || len(plans) > 6 {
		t.Fatalf("expected a successful copy within the attempt cap, got %d plans", len(plans))
	}
	for _, p := range plans {
		if p.ContextMap()["route"] != "copy_generation_zero" {
			t.Fatalf("reparsed: %v", p.ContextMap())
		}
	}
	// A fast copy may beat the first tick; retain the full writer window so
	// that is success, not a timing-dependent test failure. Retry sequencing
	// is tested separately with an injected yield.
	select {
	case writeErr := <-done:
		done <- writeErr
		if writeErr != nil {
			t.Fatal(writeErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("periodic writer did not finish")
	}
	if b.Store.AtGeneration(id).GetNode(nodes[len(nodes)-1].ID) == nil || b.Store.GetNode("foreground") == nil {
		t.Fatal("retry lost copied payload or foreground write")
	}
}

// Inject only the cooperative yield result; copy success still uses SQLite.
// This pins the first-turn handoff without relying on how long 20k rows take.
func TestClaimedBaseCopyRetriesBeforeReparse(t *testing.T) {
	for _, cancelBackoff := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelBackoff), func(t *testing.T) {
			b, req, claim, logs := claimedCopyFixture(t)
			indexGenerationZero(t, b, req)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			loader := &bulkLoadProbe{}
			handoff := make(chan struct{})
			backoff := make(chan struct{})
			resume := make(chan struct{})
			result := make(chan error, 1)
			calls := 0
			turn := nativeCopyTurn(func(ctx context.Context, from, to int64, prefix string) (GenerationCopyCounts, error) {
				calls++
				if calls == 1 {
					return GenerationCopyCounts{}, store_sqlite.ErrGenerationCopyYielded
				}
				return b.Store.CopyPayloadGenerationCooperatively(ctx, from, to, prefix)
			})
			done := sync.OnceFunc(func() { close(handoff) })
			go func() {
				_, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: turn, BulkLoad: loader, firstCopyDone: done, retryWait: func(ctx context.Context, _ time.Duration) error {
					close(backoff)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-resume:
						return nil
					}
				}})
				result <- err
			}()
			select {
			case <-backoff:
			case err := <-result:
				t.Fatalf("never waited: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("no backoff")
			}
			select {
			case <-handoff:
			default:
				t.Fatal("watchers wait through backoff")
			}
			if loader.isOpen() || calls != 1 {
				t.Fatalf("handoff before close or after retry: open=%t calls=%d", loader.isOpen(), calls)
			}
			if cancelBackoff {
				cancel()
			} else {
				close(resume)
			}
			select {
			case err := <-result:
				if cancelBackoff {
					if !errors.Is(err, context.Canceled) || calls != 1 {
						t.Fatalf("cancellation retried: %v calls=%d", err, calls)
					}
				} else if err != nil || calls != 2 {
					t.Fatalf("retry failed: %v calls=%d", err, calls)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("build did not finish")
			}
			for _, p := range logs.FilterMessage("claimed dedicated base source plan").All() {
				if p.ContextMap()["route"] != "copy_generation_zero" {
					t.Fatal("reparsed after transient yield")
				}
			}
		})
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
