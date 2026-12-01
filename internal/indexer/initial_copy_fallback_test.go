package indexer

import (
	"context"
	"errors"
	"reflect"
	"testing"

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

// nativeYieldProbe stands in for the SQLite store on the route the builder
// takes for it: the cooperative copy yields once, and every copy must then go
// through the store's holding copy. Any other call fails the test.
type nativeYieldProbe struct {
	store                *store_sqlite.Store
	before               func()
	t                    *testing.T
	cooperative, holding int
	plain                int
}

func (p *nativeYieldProbe) CopyPayloadGeneration(context.Context, int64, int64, string) (GenerationCopyCounts, error) {
	p.plain++
	p.t.Error("the store's copy took the plain route")
	return GenerationCopyCounts{}, errors.New("plain copy")
}

func (p *nativeYieldProbe) CopyPayloadGenerationCooperatively(context.Context, int64, int64, string) (GenerationCopyCounts, error) {
	p.cooperative++
	if p.before != nil {
		p.before()
	}
	if p.cooperative > 1 {
		p.t.Error("a yielded copy was retried cooperatively; it could yield again")
	}
	return GenerationCopyCounts{}, store_sqlite.ErrGenerationCopyYielded
}

func (p *nativeYieldProbe) CopyPayloadGenerationHoldingWriter(ctx context.Context, from, to int64, repoPrefix string) (GenerationCopyCounts, error) {
	p.holding++
	if p.before != nil {
		p.before()
	}
	return p.store.CopyPayloadGenerationHoldingWriter(ctx, from, to, repoPrefix)
}

// TestClaimedInitialCopyYieldCopiesAgainHoldingTheWriter: a copy that yields to
// a queued writer is followed by a second copy, not by a re-parse of the tree.
// Generation zero carries enrichment a re-parse cannot reproduce — a semantic
// provider's compiler-grade edges — and every checkout composed over the base
// reads it from there. A re-parsed base dropped all of it: on a C# repository
// indexed with a compiler-made index, a worktree differing from the primary in
// one unrelated file answered who-calls with 1 guessed caller where the primary
// answered with 27 compiler-confirmed ones.
func TestClaimedInitialCopyYieldCopiesAgainHoldingTheWriter(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)

	// Enrichment generation zero received after its index pass: an edge only a
	// compiler-grade provider produces.
	from := req.RepoPrefix + "/base.go::Committed"
	if b.Store.AtGeneration(0).GetNode(from) == nil {
		t.Fatalf("fixture lacks %s", from)
	}
	enriched := &graph.Edge{From: from, To: from, Kind: graph.EdgeReferences, FilePath: req.RepoPrefix + "/base.go", Line: 1,
		Origin: graph.OriginLSPResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}
	b.Store.AtGeneration(0).AddBatch(nil, []*graph.Edge{enriched})

	// The store's own route: a cooperative copy that yields, then the holding
	// copy, which keeps the writer and the cooperative transaction lifetime.
	// (store_sqlite's TestHoldingCopyCompletesWithAWriterQueued queues a
	// writer inside that copy and shows it completes.)
	probe := &nativeYieldProbe{store: b.Store, t: t}
	probe.before = func() {
		row, ok, err := b.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
		if err != nil || !ok || row.State != store_sqlite.ViewGenerationBuilding {
			t.Errorf("copy was not building: %+v %v", row, err)
		}
	}
	id, report := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID, CopySource: probe})
	if id != claim.GenerationID || report.Coalesced || probe.cooperative != 1 || probe.holding != 1 || probe.plain != 0 {
		t.Fatalf("want one cooperative copy then one holding copy into the same reservation: id=%d report=%+v cooperative=%d holding=%d plain=%d",
			id, report, probe.cooperative, probe.holding, probe.plain)
	}
	plans := logs.FilterMessage("claimed dedicated base source plan").All()
	if len(plans) != 2 || plans[0].ContextMap()["route"] != "copy_generation_zero" || plans[1].ContextMap()["route"] != "copy_generation_zero" {
		t.Fatalf("wrong route sequence, want two copies: %+v", plans)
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
	wantN, wantE := claimedBasePayload(b.Store.AtGeneration(0))
	if !reflect.DeepEqual(gotN, wantN) || !reflect.DeepEqual(gotE, wantE) {
		t.Fatal("the base is not generation zero's payload")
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
