//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestRefViewOverPublishedBaseMatchesColdBuild builds a ref view through the
// production manager over a full base and over bases that are themselves deltas,
// and requires the graph a clean index of the same tree produces.
//
// The files the change depends on exist only in the bottom generation. Reading
// the top one alone leaves Caller unresolved and drops Dependent's call, while
// still reporting resolution complete.
func TestRefViewOverPublishedBaseMatchesColdBuild(t *testing.T) {
	for _, deltas := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("%d deltas above the full base", deltas), func(t *testing.T) {
			f := newDedicatedDeltaFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			catalog := f.builder.Store.Catalog()
			graphID := f.baseClaim.Desire.Authority.GraphID
			ancestry := []int64{f.baseClaim.GenerationID}

			for i := range deltas {
				f.write(t, "stable.go", fmt.Sprintf("package dedicated\nfunc Unrelated() int { return %d }\n", 8+i))
				request := f.reserve(t, f.commit(t))
				id, _, err := f.builder.BuildClaimedDedicatedDelta(ctx, request)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: request.Claim}); err != nil {
					t.Fatal(err)
				}
				lower, err := f.materializer.MaterializeRefView(ctx, graphID, id)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(lower.Close)
				f.baseClaim = request.Claim
				f.request.Identity.TreeOID = request.Claim.Desire.Identity.TreeOID
				f.base = commitLayerBase{Reader: lower.Reader, corpus: f.builder.Store.AtGeneration(id)}
				ancestry = append(ancestry, id)
			}

			// A changed file gains a call into an unchanged one, and the
			// definition an unchanged file calls moves to a new file.
			f.write(t, "base.go", "package dedicated\nfunc Caller() bool { return Removed() }\n")
			f.write(t, "moved_def.go", "package dedicated\nfunc Committed() string { return \"moved\" }\n")
			targetTree := f.commit(t)

			leases := graphview.NewLeaseManager()
			manager, err := NewRefViewManager(RefViewManagerConfig{
				Store: f.builder.Store, Builder: f.builder, Config: f.builder.Config, Leases: leases, Logger: f.builder.Logger,
				buildBarrier: func() {
					for _, id := range ancestry {
						if !leases.InUse(id) {
							t.Errorf("base generation %d could be retired during the build", id)
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := manager.EnsureRefView(ctx, RefViewRequest{
				GraphID: graphID, SelectorKind: gitstate.ViewSelectorCommit, SelectorValue: f.git("rev-parse", "HEAD"),
				RepoDir: f.request.RootPath, RepoPrefix: f.request.RepoPrefix,
				WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID,
			})
			if err != nil || result.State != store_sqlite.RefViewReady {
				t.Fatalf("ref view = %+v, err = %v", result, err)
			}
			if held := leases.Held(); held != 0 {
				t.Fatalf("%d base generations are still leased after the build", held)
			}
			states, err := f.builder.Store.AtGeneration(result.GenerationID).ProducerStates()
			if err != nil {
				t.Fatal(err)
			}
			if i := slices.IndexFunc(states, func(state store_sqlite.ProducerCompleteness) bool {
				return state.Producer == string(graphview.CapResolutionLocal)
			}); i < 0 || states[i].State != store_sqlite.ProducerStateComplete {
				t.Fatalf("local resolution is not complete: %+v", states)
			}

			view, err := f.materializer.MaterializeRefView(ctx, graphID, result.GenerationID)
			if err != nil {
				t.Fatal(err)
			}
			defer view.Close()
			target := ClaimedDedicatedDeltaRequest{Claim: f.baseClaim}
			target.Claim.Desire.Identity.TreeOID = targetTree
			cold := f.coldPositive(t, ctx, target)
			gotNodes, gotEdges := dedicatedDeltaStructure(view.Reader)
			wantNodes, wantEdges := dedicatedDeltaStructure(cold)
			if !reflect.DeepEqual(gotNodes, wantNodes) || !reflect.DeepEqual(gotEdges, wantEdges) {
				t.Fatalf("ref view differs from a cold build:\nnodes got=%q\n     want=%q\nedges got=%q\n     want=%q",
					gotNodes, wantNodes, gotEdges, wantEdges)
			}
			dedicatedDeltaAssertFullPayload(t, view.Reader, cold)
		})
	}
}

// TestRefViewRebuildsPayloadFromBeforeComposedBases pins the upgrade: a payload
// stored under the previous layer key may be missing edges, so an unmoved ref is
// rebuilt once and then reused.
func TestRefViewRebuildsPayloadFromBeforeComposedBases(t *testing.T) {
	f := newRestartableRefViewFixture(t)
	ctx := context.Background()
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	old, err := f.manager(t, nil).EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil || !old.Built {
		t.Fatalf("first selection = %+v, err = %v", old, err)
	}

	row, found, err := f.catalog.GetViewGeneration(ctx, old.GenerationID)
	if err != nil || !found {
		t.Fatalf("read generation %d: found=%v err=%v", old.GenerationID, found, err)
	}
	identity := GenerationIdentity{
		OwnerKind: row.OwnerKind, GraphID: row.GraphID, LayerID: row.LayerID, CheckoutID: row.CheckoutID,
		GenerationKind: row.GenerationKind, BaseGenerationID: row.BaseGenerationID,
		LowerViewFingerprint: row.LowerViewFingerprint, TreeOID: row.TreeOID, ProvenanceCommitOID: row.ProvenanceCommitOID,
		ConfigHash: row.ConfigHash, ExtractorVersions: row.ExtractorVersions, ResolverVersion: row.ResolverVersion,
		DependencyRevision: row.DependencyRevision,
	}
	if got := f.view(old.RefViewID).ActiveBuildFingerprint; got != refViewBuildFingerprint(identity, defaultEnrichmentProfile) {
		t.Fatalf("the reconstructed identity does not produce the stored fingerprint %q", got)
	}
	identity.LayerID = "refview-layer-" + old.RefViewID
	fingerprint := refViewBuildFingerprint(identity, defaultEnrichmentProfile)

	if err := f.store.AwaitMaintenanceIdle(ctx); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", f.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE view_generations SET layer_id = ? WHERE generation_id = ?`, []any{identity.LayerID, old.GenerationID}},
		{`UPDATE ref_views SET desired_build_fingerprint = ?, active_build_fingerprint = ? WHERE ref_view_id = ?`,
			[]any{fingerprint, fingerprint, old.RefViewID}},
		{`UPDATE ref_view_builds SET build_fingerprint = ? WHERE ref_view_id = ?`, []any{fingerprint, old.RefViewID}},
	} {
		if _, err := db.ExecContext(ctx, update.query, update.args...); err != nil {
			t.Fatalf("%s: %v", update.query, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	f.reopen()
	manager := f.manager(t, nil)
	rebuilt, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil || !rebuilt.Built || rebuilt.GenerationID == old.GenerationID {
		t.Fatalf("selection after the upgrade = %+v, err = %v; want a new payload", rebuilt, err)
	}
	again, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil || again.Built || again.GenerationID != rebuilt.GenerationID {
		t.Fatalf("second selection = %+v, err = %v; want generation %d reused", again, err, rebuilt.GenerationID)
	}
}

// TestRefViewRetriesWhenItsBaseIsReplaced replaces the base of a build that is
// waiting for the lane. The selection must answer "building" and leave no failed
// view, and the next one must build over the replacement.
func TestRefViewRetriesWhenItsBaseIsReplaced(t *testing.T) {
	for _, name := range []string{"replaced", "retired", "retiring as the build opens it"} {
		t.Run(name, func(t *testing.T) {
			f := newDedicatedDeltaFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			store, catalog := f.builder.Store, f.builder.Store.Catalog()
			old := f.baseClaim.GenerationID
			f.write(t, "base.go", "package dedicated\nfunc Caller() bool { return Removed() }\n")
			f.commit(t)
			request := RefViewRequest{
				GraphID: f.baseClaim.Desire.Authority.GraphID, SelectorKind: gitstate.ViewSelectorCommit,
				SelectorValue: f.git("rev-parse", "HEAD"), RepoDir: f.request.RootPath, RepoPrefix: f.request.RepoPrefix,
				WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID,
			}
			leases := graphview.NewLeaseManager()
			gate := NewViewBuildGate()
			manager, err := NewRefViewManager(RefViewManagerConfig{
				Store: store, Builder: f.builder, Config: f.builder.Config, Leases: leases, Logger: f.builder.Logger,
				Gate: gate, buildGrace: time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			planned, fenced := make(chan struct{}), make(chan struct{})
			releaseFence := sync.OnceFunc(func() { close(fenced) })
			defer releaseFence()
			enterLane, answered := queueRefView(t, &atPlanned{Context: ctx, do: sync.OnceFunc(func() {
				close(planned)
				<-fenced
			})}, gate, manager, request)
			replacement := f.replaceBase(t, ctx)

			var first queuedRefView
			switch name {
			case "retiring as the build opens it":
				// Retirement finds no lease, the build then opens the base, and
				// only after that is the base marked as retiring.
				checks := 0
				err := store.RetirePayloadGeneration(ctx, old, func(id int64) bool {
					if checks++; checks > 1 {
						return leases.InUse(id)
					}
					enterLane()
					select {
					case <-planned:
					case first = <-answered:
					}
					return false
				})
				if err != nil && !errors.Is(err, store_sqlite.ErrPayloadGenerationInUse) {
					t.Fatal(err)
				}
			case "retired":
				if err := store.RetirePayloadGeneration(ctx, old, leases.InUse); err != nil {
					t.Fatal(err)
				}
			}
			releaseFence()
			enterLane()
			if first == (queuedRefView{}) {
				first = <-answered
			}
			requireRefViewRetry(t, catalog, leases, first)

			second, err := manager.EnsureRefView(ctx, request)
			if err != nil || second.State != store_sqlite.RefViewReady {
				t.Fatalf("next selection = %+v, err = %v", second, err)
			}
			row, found, err := catalog.GetViewGeneration(ctx, second.GenerationID)
			if err != nil || !found || row.BaseGenerationID != replacement {
				t.Fatalf("generation = %+v, found = %v, err = %v; want base %d", row, found, err, replacement)
			}
		})
	}
}

// TestRefViewRetriesWhenTheUnpublishedBaseMoves covers a graph with no published
// base: the corpus follows the owner's committed tree, and only that tree tells
// a waiting build that what it diffs against has changed.
func TestRefViewRetriesWhenTheUnpublishedBaseMoves(t *testing.T) {
	f := newRefViewFixture(t)
	ctx := context.Background()
	commit, _ := f.commitTree(builderTreeB(), "B")
	f.setRef("refs/heads/feature", commit)
	moved := builderTreeA()
	moved["NOTES.md"] = "moved\n"
	_, movedTree := f.commitTree(moved, "main moved")

	leases := graphview.NewLeaseManager()
	gate := NewViewBuildGate()
	manager := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) {
		cfg.Gate, cfg.Leases, cfg.buildGrace = gate, leases, time.Minute
	})
	enterLane, answered := queueRefView(t, ctx, gate, manager, f.request("refs/heads/feature"))
	owner, found, err := f.catalog.GetCheckout(ctx, f.checkoutID)
	if err != nil || !found {
		t.Fatalf("read the owner: found=%v err=%v", found, err)
	}
	owner.HeadTree = movedTree
	if err := f.catalog.UpsertCheckout(ctx, owner); err != nil {
		t.Fatal(err)
	}
	enterLane()
	requireRefViewRetry(t, f.catalog, leases, <-answered)

	second, err := manager.EnsureRefView(ctx, f.request("refs/heads/feature"))
	if err != nil || second.State != store_sqlite.RefViewReady {
		t.Fatalf("next selection = %+v, err = %v", second, err)
	}
	if got := f.generation(second.GenerationID).LowerViewFingerprint; got != movedTree {
		t.Fatalf("built over tree %s, want %s", got, movedTree)
	}
}

type queuedRefView struct {
	result RefViewResult
	err    error
}

// queueRefView selects a view while the lane is taken. It returns once the build
// is waiting, with the call that lets it run and the selection's answer.
func queueRefView(
	t *testing.T, ctx context.Context, gate *ViewBuildGate, manager *RefViewManager, request RefViewRequest,
) (func(), <-chan queuedRefView) {
	t.Helper()
	gate.Open()
	release, err := gate.Acquire(ctx, ViewBuildInteractive)
	if err != nil {
		t.Fatal(err)
	}
	enterLane := sync.OnceFunc(release)
	t.Cleanup(enterLane)
	answered := make(chan queuedRefView, 1)
	go func() {
		result, err := manager.EnsureRefView(ctx, request)
		answered <- queuedRefView{result: result, err: err}
	}()
	awaitCheckoutSelectionQueues(t, gate, 1, 0)
	return enterLane, answered
}

func requireRefViewRetry(
	t *testing.T, catalog *store_sqlite.Catalog, leases *graphview.LeaseManager, got queuedRefView,
) {
	t.Helper()
	if got.err != nil || got.result.State != store_sqlite.RefViewBuilding || got.result.BuildToken != "" || got.result.Built {
		t.Fatalf("selection = %+v, err = %v; want a retry", got.result, got.err)
	}
	view, found, err := catalog.GetRefView(context.Background(), got.result.RefViewID)
	if err != nil || !found || view.State == store_sqlite.RefViewFailed || view.LastError != "" {
		t.Fatalf("view = %+v, found = %v, err = %v; want no recorded failure", view, found, err)
	}
	builds, err := catalog.ListRefViewBuilds(context.Background(), got.result.RefViewID)
	if err != nil || len(builds) != 1 || builds[0].State != store_sqlite.ViewGenerationSuperseded || builds[0].GenerationID != 0 {
		t.Fatalf("builds = %+v, err = %v; want one superseded attempt with no payload", builds, err)
	}
	if held := leases.Held(); held != 0 {
		t.Fatalf("%d base generations are still leased", held)
	}
}

// atPlanned runs do when a build marks its first phase: its base is open and its
// plan is made, but its generation is not registered yet.
type atPlanned struct {
	context.Context
	do func()
}

func (c *atPlanned) Value(key any) any {
	if key == (publicationTargetKey{}) {
		c.do()
	}
	return c.Context.Value(key)
}

func (f dedicatedDeltaFixture) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.request.RootPath, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// replaceBase commits a change and publishes it as a new full base, so nothing
// stands on the previous one.
func (f dedicatedDeltaFixture) replaceBase(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	catalog, authority := f.builder.Store.Catalog(), f.baseClaim.Desire.Authority
	f.write(t, "stable.go", "package dedicated\nfunc Unrelated() int { return 8 }\n")
	identity := f.baseClaim.Desire.Identity
	identity.TreeOID = f.commit(t)
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority, ExpectedDesiredEpoch: f.baseClaim.Desire.Epoch, Identity: identity,
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, ExpectedActiveGenerationID: f.baseClaim.GenerationID, AttemptToken: "replacement-full", CreatedAt: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := f.builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: f.request.RootPath, WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err != nil {
		t.Fatal(err)
	}
	return id
}
