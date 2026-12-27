//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/semantic"
)

// typecheckRepairFixture is a family whose base has type information and whose
// checkouts poll through whole cycles.
type typecheckRepairFixture struct {
	*committedBaseFixture
	manager *semantic.Manager
	gate    *ViewBuildGate
}

func newTypecheckRepairFixture(t *testing.T) *typecheckRepairFixture {
	t.Helper()
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	f := &typecheckRepairFixture{
		committedBaseFixture: newUnpublishedCommittedBaseFixture(t),
		manager:              goTypesManager(t),
		gate:                 NewViewBuildGate(),
	}
	f.gate.Open()
	f.newBuilder = func(store *store_sqlite.Store) *SparseGenerationBuilder {
		b := builderNewBuilder(store)
		b.Semantic = f.manager
		return b
	}
	builderWriteFile(t, f.primary, "go.mod", "module example.invalid/repair\n\ngo 1.24\n")
	builderWriteFile(t, f.primary, "types.go", "package fixture\n\ntype Runner struct{}\n\nfunc (Runner) Run() {}\n\nfunc MakeRunner() Runner { return Runner{} }\n")
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", "module base")
	f.publishBase(t)
	return f
}

// checkout adds a checkout whose first commit calls a method through a
// variable, which only the type checker binds.
func (f *typecheckRepairFixture) checkout(t *testing.T, name string) *nextCommitCheckout {
	t.Helper()
	b := newNextCommitCheckout(t, f.committedBaseFixture, name)
	b.gate = f.gate
	b.reopen(t)
	b.c.typecheck.quiet = -1
	builderWriteFile(t, b.root, "calls.go", "package fixture\n\nfunc CallsRun() {\n\tr := MakeRunner()\n\tr.Run()\n}\n")
	b.commit(t, "a call only the type checker binds")
	return b
}

// holdSlots takes every compiler slot the way edits of other checkouts do. A
// committed pass's slot would not do: an edit takes it away.
func (f *typecheckRepairFixture) holdSlots(t *testing.T) func() {
	t.Helper()
	workspaces := f.manager.CheckoutWorkspaces()
	var releases []func()
	for i := range workspaces.Cap() {
		release, ok := workspaces.Acquire("go", filepath.Join(t.TempDir(), fmt.Sprintf("other-%d", i)))
		if !ok {
			t.Fatalf("slot %d was not free", i)
		}
		releases = append(releases, release)
	}
	return func() {
		for _, release := range releases {
			release()
		}
	}
}

// poll runs one whole background cycle.
func (b *nextCommitCheckout) poll(t *testing.T) CheckoutCycle {
	t.Helper()
	var out CheckoutCycle
	b.c.cycleDone = func(done CheckoutCycle) { out = done }
	b.c.cycle(t.Context())
	b.c.cycleDone = nil
	return out
}

func (b *nextCommitCheckout) commitLayer(t *testing.T) (id int64, owed, complete bool) {
	t.Helper()
	id = b.f.routeOf(t, b.c.checkoutID).CommitGenerationID
	states, err := b.f.store.AtGeneration(id).ProducerStates()
	if err != nil {
		t.Fatal(err)
	}
	return id, typecheckOwed(states), typeChecked(states)
}

func (b *nextCommitCheckout) buildRefused(t *testing.T) int64 {
	t.Helper()
	if out := b.poll(t); out.Err != nil || !out.CommitBuilt {
		t.Fatalf("the commit was not built: %+v", out)
	}
	id, owed, complete := b.commitLayer(t)
	if !owed || complete {
		t.Fatalf("the refused layer %d says owed=%t complete=%t", id, owed, complete)
	}
	return id
}

func idle(out CheckoutCycle) bool {
	return out.Err == nil && !out.CommitBuilt && !out.DirtyBuilt && !out.Recomposed && !out.Rescheduled
}

// view runs read over what the checkout answers with now.
func (b *nextCommitCheckout) view(t *testing.T, read func(graph.Reader)) {
	t.Helper()
	view, err := (&graphview.Materializer{Store: b.f.store, Catalog: b.f.catalog, Leases: b.f.leases}).
		MaterializeCheckout(t.Context(), b.c.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	read(view.Reader)
}

// runBinding is the origin of CallsRun's call to Runner.Run. The resolver
// guesses the target from the name; only the type checker proves it.
func (b *nextCommitCheckout) runBinding(t *testing.T) (origin string) {
	t.Helper()
	b.view(t, func(reader graph.Reader) {
		origin = builderCallTargets(reader, builderRepoPrefix+"/calls.go::CallsRun")[builderRepoPrefix+"/types.go::Runner.Run"]
	})
	return origin
}

// requireSymbols fails for every symbol (file::name) the checkout does not
// answer with.
func (b *nextCommitCheckout) requireSymbols(t *testing.T, when string, symbols ...string) {
	t.Helper()
	b.view(t, func(reader graph.Reader) {
		var missing []string
		for _, symbol := range symbols {
			if reader.GetNode(builderRepoPrefix+"/"+symbol) == nil {
				missing = append(missing, symbol)
			}
		}
		if len(missing) > 0 {
			t.Fatalf("%s: %d of %d symbols are missing: %v", when, len(missing), len(symbols), missing)
		}
	})
}

// requireOneTree fails when the routed layers describe different commits.
func (b *nextCommitCheckout) requireOneTree(t *testing.T) {
	t.Helper()
	route := b.f.routeOf(t, b.c.checkoutID)
	commit, dirty := mustGeneration(t, b.f, route.CommitGenerationID), mustGeneration(t, b.f, route.DirtyGenerationID)
	if commit.TreeOID != dirty.TreeOID {
		t.Fatalf("the commit layer describes tree %s and the working-tree layer %s", commit.TreeOID, dirty.TreeOID)
	}
}

// duringRepair runs do once, inside the next commit layer build.
func (b *nextCommitCheckout) duringRepair(do func(context.Context)) {
	b.c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
		if stage == commitStagePassDone {
			b.c.builder.commitStageReached = nil
			do(ctx)
		}
	}
}

// interruptRepair calls arrive inside the next commit layer build, which must
// then end before it publishes.
func (b *nextCommitCheckout) interruptRepair(t *testing.T, arrive func()) {
	t.Helper()
	b.duringRepair(func(ctx context.Context) {
		arrive()
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Error("the repair did not give way")
		}
	})
}

// betweenPlanAndLane runs do once, when the next poll has decided what to build
// and before it asks for the lane.
func (b *nextCommitCheckout) betweenPlanAndLane(do func()) {
	b.c.cyclePreflight = func(ctx context.Context) (CheckoutCycle, bool) {
		b.c.cyclePreflight = nil
		out, settled := b.c.settledWithoutBuild(ctx)
		// The first sample after the decision.
		b.c.cycleSampleHook = func(context.Context) error {
			b.c.cycleSampleHook = nil
			do()
			return nil
		}
		return out, settled
	}
}

// skipRest lets the next repair of b start at once.
func (f *typecheckRepairFixture) skipRest(b *nextCommitCheckout) {
	f.gate.mu.Lock()
	f.gate.repairsRest = time.Time{}
	f.gate.mu.Unlock()
	b.c.typecheck.notBefore = time.Time{}
}

// refuseRepair runs one poll whose repair finds the slots free when it starts
// and gone when it asks for one.
func (f *typecheckRepairFixture) refuseRepair(t *testing.T, b *nextCommitCheckout) (out CheckoutCycle, started bool) {
	t.Helper()
	var retake func()
	b.c.cycleBarrier = func(context.Context) { retake = f.holdSlots(t) }
	out = b.poll(t)
	b.c.cycleBarrier = nil
	if retake == nil {
		return out, false
	}
	retake()
	f.gate.mu.Lock()
	rests := f.gate.repairsRest.After(time.Now())
	f.gate.mu.Unlock()
	if !rests {
		t.Fatal("the daemon does not rest after a repair")
	}
	f.skipRest(b)
	return out, true
}

// pollUntilIdle runs cycles until one finds nothing to do.
func (b *nextCommitCheckout) pollUntilIdle(t *testing.T) {
	t.Helper()
	for range 10 {
		if out := b.poll(t); out.Err != nil {
			t.Fatalf("a cycle failed: %+v", out)
		} else if idle(out) {
			return
		}
	}
	t.Fatal("the checkout does not settle")
}

// numbered names the functions nextCommitCheckout.write creates.
func numbered(prefix string, count int) []string {
	symbols := make([]string, count)
	for i := range symbols {
		symbols[i] = fmt.Sprintf("%s%03d.go::%s%03d", prefix, i, prefix, i)
	}
	return symbols
}

func TestARefusedCommitLayerIsCompletedOnceASlotIsFree(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	builderWriteFile(t, b.root, "edited.go", "package fixture\n\nfunc Edited() { CallsRun() }\n")
	if out := b.poll(t); out.Err != nil || !out.DirtyBuilt {
		t.Fatalf("the edit was not built: %+v", out)
	}

	if origin := b.runBinding(t); origin == graph.OriginLSPResolved {
		t.Fatal("the refused layer already has the type checker's binding")
	}

	// While every slot is held a poll costs no build.
	for range 3 {
		if out := b.poll(t); !idle(out) {
			t.Fatalf("a poll built without a free slot: %+v", out)
		}
	}
	release()

	out := b.poll(t)
	if out.Err != nil || !out.Recomposed || !out.CommitBuilt || out.DirtyBuilt || !out.DirtyReparented {
		t.Fatalf("the layer was not completed with its working tree carried over: %+v", out)
	}
	repaired, owed, complete := b.commitLayer(t)
	if repaired == refused || owed || !complete {
		t.Fatalf("the routed layer %d says owed=%t complete=%t", repaired, owed, complete)
	}
	if before, _ := f.generation(refused); before.BaseGenerationID != mustGeneration(t, f.committedBaseFixture, repaired).BaseGenerationID {
		t.Fatal("the completed layer stands on another base")
	}
	if origin := b.runBinding(t); origin != graph.OriginLSPResolved {
		t.Fatalf("CallsRun calls Runner.Run by origin %q, want %q", origin, graph.OriginLSPResolved)
	}
	b.requireSymbols(t, "after the repair", "edited.go::Edited")
	for range 3 {
		if out := b.poll(t); !idle(out) {
			t.Fatalf("a completed layer was built again: %+v", out)
		}
	}

	// Returning to the commit later must not find the refused layer first.
	head := builderGit(t, b.root, "rev-parse", "HEAD")
	b.moveTo(t, builderGit(t, f.primary, "rev-parse", "HEAD"))
	b.poll(t)
	b.moveTo(t, head)
	if out := b.poll(t); out.Err != nil || out.CommitBuilt {
		t.Fatalf("the return built the commit again: %+v", out)
	}
	if _, _, complete := b.commitLayer(t); !complete {
		t.Fatal("the return routed the refused layer")
	}
}

func mustGeneration(t *testing.T, f *committedBaseFixture, id int64) store_sqlite.ViewGeneration {
	t.Helper()
	row, found := f.generation(id)
	if !found {
		t.Fatalf("generation %d is not in the catalog", id)
	}
	return row
}

// Two checkouts that share the refused layer cost one build between them.
func TestASharedRefusedLayerIsCompletedOnce(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	sibling := f.checkout(t, "sibling")
	sibling.moveTo(t, builderGit(t, b.root, "rev-parse", "HEAD"))
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	if out := sibling.poll(t); out.Err != nil || out.CommitBuilt {
		t.Fatalf("the sibling did not adopt the layer: %+v", out)
	}
	release()
	if out := b.poll(t); !out.Recomposed || !out.CommitBuilt {
		t.Fatalf("the layer was not completed: %+v", out)
	}
	if id, _, _ := sibling.commitLayer(t); id != refused {
		t.Fatalf("the sibling is routed to %d, want the refused layer %d", id, refused)
	}

	// Nothing but the daemon's rest keeps the sibling from its turn. The rest
	// after so short a build could end at any moment here, so it is made longer.
	if !f.gate.repairsRest.After(time.Now()) {
		t.Fatal("the daemon does not rest after a repair")
	}
	f.gate.restRepairs(time.Now().Add(time.Hour))
	if out := sibling.poll(t); !idle(out) {
		t.Fatalf("a repair started while the daemon rests: %+v", out)
	}
	if id, _, _ := sibling.commitLayer(t); id != refused {
		t.Fatalf("the sibling moved to %d while the daemon rests", id)
	}
	f.gate.repairsRest = time.Time{}
	if out := sibling.poll(t); !out.Recomposed || out.CommitBuilt || !out.CommitReused {
		t.Fatalf("the sibling did not adopt the completed layer: %+v", out)
	}
	mine, _, _ := b.commitLayer(t)
	if id, _, complete := sibling.commitLayer(t); id != mine || !complete {
		t.Fatalf("the sibling is routed to %d, want the completed layer %d", id, mine)
	}
}

// A repair gives the lane to another checkout's build, survives an edit
// published meanwhile, and goes on from where it stopped.
func TestATypecheckRepairGivesWayToAnEdit(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	release()

	var edit func()
	b.c.builder.commitStageReached = func(ctx context.Context, stage commitBuildStage) {
		if stage != commitStagePassDone || edit != nil {
			return
		}
		admitted := make(chan func(), 1)
		go func() {
			lane, err := f.gate.Acquire(context.Background(), ViewBuildInteractive)
			if err != nil {
				t.Error(err)
			}
			admitted <- lane
		}()
		edit = func() { (<-admitted)() }
		<-ctx.Done()
	}
	out := b.poll(t)
	if edit == nil {
		t.Fatal("the repair never reached the stage where the edit arrives")
	}
	if out.Err != nil || !out.Rescheduled || out.YieldedTo != laneYieldedToInteractive {
		t.Fatalf("the repair did not give the lane up: %+v", out)
	}
	if id, _, _ := b.commitLayer(t); id != refused {
		t.Fatalf("the interrupted repair moved the route to %d", id)
	}
	parked := b.c.suspendedCommit
	if parked == nil {
		t.Fatal("the interrupted repair was not parked")
	}

	// The edit holds the lane: a poll must neither queue behind it nor give the
	// parked build up.
	if out := b.poll(t); !idle(out) || b.c.suspendedCommit != parked {
		t.Fatalf("a poll beside the edit: %+v, parked build kept: %t", out, b.c.suspendedCommit == parked)
	}
	edit()

	// An edit of this checkout is published first, over the layer it has.
	builderWriteFile(t, b.root, "edited.go", "package fixture\n\nfunc Edited() { CallsRun() }\n")
	if out := b.poll(t); out.Err != nil || !out.DirtyBuilt || out.CommitBuilt || out.CommitGenerationID != refused {
		t.Fatalf("the edit was not published over the refused layer: %+v", out)
	}
	if b.c.suspendedCommit != parked {
		t.Fatal("publishing the edit gave the parked repair up")
	}
	b.requireSymbols(t, "beside the parked repair", "edited.go::Edited")

	if out := b.poll(t); !out.Recomposed || out.CommitGenerationID != parked.generationID {
		t.Fatalf("the repair did not go on with generation %d: %+v", parked.generationID, out)
	}
	b.requireSymbols(t, "after the resumed repair", "edited.go::Edited")
	if _, _, complete := b.commitLayer(t); !complete {
		t.Fatal("the resumed repair is not complete")
	}
}

// An edit made while the layer is being completed must not cost the edits that
// were published before it.
func TestATypecheckRepairKeepsThePublishedEdits(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	// One file more makes the change set an import, which is built file by file.
	b.write(t, "Edit", 0, importInteractivePaths, "Helper()")
	b.pollUntilIdle(t)
	published := numbered("Edit", importInteractivePaths)
	b.requireSymbols(t, "before the repair", published...)
	release()

	b.duringRepair(func(context.Context) { b.write(t, "Edit", importInteractivePaths, 1, "Helper()") })
	b.poll(t)
	b.requireSymbols(t, "after the repair", published...)
	b.requireOneTree(t)
	if id, _, complete := b.commitLayer(t); id == refused || !complete {
		t.Fatalf("the edit cost the repair: the route is on %d, complete=%t", id, complete)
	}
	b.pollUntilIdle(t)
	b.requireSymbols(t, "after the edit", numbered("Edit", importInteractivePaths+1)...)
}

// The checkout can commit at any moment. The route must never pair the layer of
// one commit with a working tree of the next.
func TestATypecheckRepairNeverPairsTwoCommits(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	// The commit comes right after the repair's last look at HEAD: at the
	// barrier behind the copied working tree, or, for a repair that builds the
	// working tree instead, when it says so.
	var commit func()
	core, _ := observer.New(zap.DebugLevel)
	b.c.logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if commit != nil && entry.Message == "checkout coordinator: working-tree chain rebuilt instead of carried over" {
			commit()
		}
		return nil
	}))
	release := f.holdSlots(t)
	b.buildRefused(t)
	release()

	b.duringRepair(func(context.Context) {
		b.write(t, "Late", 0, 1, "Helper()")
		commit = sync.OnceFunc(func() { b.commit(t, "a commit beside the repair") })
	})
	b.c.dirtyBarrier = func() {
		if commit != nil {
			commit()
		}
	}
	b.poll(t)
	if head := builderGit(t, b.root, "log", "-1", "--format=%s"); head != "a commit beside the repair" {
		t.Fatalf("the checkout did not commit beside the repair: HEAD is %q", head)
	}
	b.requireOneTree(t)
	b.pollUntilIdle(t)
	b.requireOneTree(t)
	b.requireSymbols(t, "after the commit", numbered("Late", 1)...)
}

// A working tree that cannot be carried over keeps the stack it is served by.
func TestATypecheckRepairLeavesAChainItCannotCarryOver(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	b.write(t, "Edit", 0, 3, "Helper()")
	b.pollUntilIdle(t)
	release()

	db, err := sql.Open("sqlite", f.storePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b.c.cycleBarrier = func(context.Context) {
		if _, err := db.Exec(`UPDATE view_generations SET resolver_version = 'another' WHERE generation_id = ?`,
			f.routeOf(t, b.c.checkoutID).DirtyGenerationID); err != nil {
			t.Error(err)
		}
	}
	out := b.poll(t)
	b.c.cycleBarrier = nil
	if out.Err != nil || out.Recomposed || out.CommitGenerationID != refused {
		t.Fatalf("the repair replaced a stack it could not carry over: %+v", out)
	}
	b.requireSymbols(t, "after the refused copy", numbered("Edit", 3)...)
	for _, row := range commitGenerationsForCheckout(t, f.catalog, b.c.checkoutID) {
		if row.GenerationID != refused && row.State == store_sqlite.ViewGenerationReady {
			t.Fatalf("the repair left generation %d behind", row.GenerationID)
		}
	}
}

// A selection or a refresh that found nothing to build leaves its claim to the
// lane behind. The next repair must not take it, or it gives way to nobody.
func TestATypecheckRepairDoesNotTakeOverALeftSelection(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	b.c.PrioritizeSelection()
	if out := b.poll(t); !idle(out) {
		t.Fatalf("a selection of a settled checkout built: %+v", out)
	}
	release()

	admitted := make(chan struct{})
	b.interruptRepair(t, func() {
		go func() {
			defer close(admitted)
			lane, err := f.gate.Acquire(context.Background(), ViewBuildInteractive)
			if err != nil {
				t.Error(err)
				return
			}
			lane()
		}()
	})
	if out := b.poll(t); !out.Rescheduled || out.YieldedTo != laneYieldedToInteractive {
		t.Fatalf("the repair did not give the lane up: %+v", out)
	}
	<-admitted
	if id, _, _ := b.commitLayer(t); id != refused {
		t.Fatalf("the interrupted repair moved the route to %d", id)
	}
}

// Two checkouts can find the lane free at the same moment. The second must
// neither follow the first without the rest between them nor wait for the lane.
func TestATypecheckRepairNeverQueues(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	late := f.checkout(t, "late")
	release := f.holdSlots(t)
	b.buildRefused(t)
	refused := late.buildRefused(t)
	release()

	refusedLate := func(when string) {
		t.Helper()
		out := late.poll(t)
		if late.c.cycleSampleHook != nil {
			t.Fatalf("the poll did not decide to repair %s", when)
		}
		if !idle(out) {
			t.Fatalf("a repair started %s: %+v", when, out)
		}
		if id, _, _ := late.commitLayer(t); id != refused {
			t.Fatalf("the route moved to %d %s", id, when)
		}
	}
	late.betweenPlanAndLane(func() {
		if out := b.poll(t); !out.Recomposed || !out.CommitBuilt {
			t.Fatalf("the first repair did not run: %+v", out)
		}
		f.gate.restRepairs(time.Now().Add(time.Hour))
	})
	refusedLate("while the daemon rests")

	f.gate.repairsRest = time.Time{}
	var lane func()
	late.betweenPlanAndLane(func() {
		var err error
		if lane, err = f.gate.Acquire(t.Context(), ViewBuildBackground); err != nil {
			t.Fatal(err)
		}
		// A repair that queues gets its turn, and fails the test instead of
		// hanging it.
		time.AfterFunc(3*time.Second, lane)
	})
	refusedLate("behind another build")
	lane()

	kept := &buildAttempt{}
	late.betweenPlanAndLane(func() {
		f.gate.keepLaneFor(kept)
		time.AfterFunc(3*time.Second, func() { f.gate.letLaneGo(kept) })
	})
	refusedLate("while the lane is kept for another build")
}

// A save that stopped one commit build waits for the next one. A repair is not
// that next one: the checkout is served without it.
func TestEverySaveStopsATypecheckRepair(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	release()
	for _, stopped := range []bool{true, false} {
		b.c.commitStopped = stopped
		b.interruptRepair(t, func() {
			if idle, _ := b.c.acquirePhysicalDemand(); idle {
				t.Error("no repair was running")
				b.c.cycleMu.Unlock()
				return
			}
			b.c.decrementByteDemand()
		})
		if out := b.poll(t); out.Err != nil || !out.Rescheduled || out.YieldedTo != "byte_mutation" {
			t.Fatalf("commitStopped=%t: the save did not stop the repair: %+v", stopped, out)
		}
		if b.c.commitStopped != stopped {
			t.Fatalf("the repair changed commitStopped from %t", stopped)
		}
		if id, _, _ := b.commitLayer(t); id != refused {
			t.Fatalf("the stopped repair moved the route to %d", id)
		}
		f.skipRest(b)
	}
	if out := b.poll(t); !out.Recomposed || !out.CommitBuilt {
		t.Fatalf("the repair did not run after the saves: %+v", out)
	}
}

// Without room in the write-ahead log a repair waits. The checkout is up to
// date meanwhile: it is not stalled, and its polls go on as before.
func TestATypecheckRepairWaitsForLogSpaceUnnoticed(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	release()
	room := false
	b.c.refreshWALReadyCheck = func() bool { return room }
	poll := func(when string, check func(CheckoutCycle) bool) {
		t.Helper()
		var out CheckoutCycle
		b.c.cycleDone = func(done CheckoutCycle) { out = done }
		walPaused, notStarted := b.c.cycle(t.Context())
		b.c.cycleDone = nil
		if !check(out) {
			t.Fatalf("%s: %+v", when, out)
		}
		if walPaused || notStarted || b.c.failedCycles.Load() != 0 {
			t.Fatalf("%s: the polls slow down: paused=%t not started=%t failed=%d", when, walPaused, notStarted, b.c.failedCycles.Load())
		}
		if stall, stalled := b.c.publicationStall(time.Now()); stalled {
			t.Fatalf("%s: the checkout is reported as stalled: %+v", when, stall)
		}
		if id, _, _ := b.commitLayer(t); id != refused {
			t.Fatalf("%s: the route moved to %d", when, id)
		}
	}
	poll("a full log", idle)

	room = true
	b.betweenPlanAndLane(func() { room = false })
	poll("a log that fills up after the decision", func(out CheckoutCycle) bool {
		return out.Err == nil && out.Rescheduled && !out.CommitBuilt
	})

	room = true
	f.skipRest(b)
	if out := b.poll(t); !out.Recomposed || !out.CommitBuilt {
		t.Fatalf("the repair did not run with room in the log: %+v", out)
	}
}

// Only the time on the lane is charged, not a wait before it.
func TestATypecheckRepairRestsForItsLaneTime(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	b.buildRefused(t)
	release()
	const wait = 500 * time.Millisecond
	b.betweenPlanAndLane(func() { time.Sleep(wait) })
	started := time.Now()
	if out := b.poll(t); !out.Recomposed {
		t.Fatalf("the repair did not run: %+v", out)
	}
	most := typecheckRepairRest * (time.Since(started) - wait)
	if rest := time.Until(f.gate.repairsRest); rest > most {
		t.Fatalf("the daemon rests for %s, more than %d times the lane time (%s)", rest, typecheckRepairRest, most)
	}
}

// A cycle that ends before it builds says nothing about the layer.
func TestATypecheckRepairThatNeverBuiltIsNotAnAttempt(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	b.buildRefused(t)
	release()
	for range typecheckRepairAttempts {
		b.c.cycleBarrier = func(context.Context) {
			b.c.cycleSampleHook = func(context.Context) error { return errors.New("the working copy cannot be read") }
		}
		out := b.poll(t)
		b.c.cycleBarrier, b.c.cycleSampleHook = nil, nil
		if out.Err == nil || out.CommitBuilt {
			t.Fatalf("the cycle did not fail before its build: %+v", out)
		}
		f.skipRest(b)
	}
	if out := b.poll(t); !out.Recomposed || !out.CommitBuilt {
		t.Fatalf("the layer was given up without a build: %+v", out)
	}
}

// A checkout that has given its layer up still takes over what another checkout
// completed.
func TestAGivenUpLayerIsAdoptedOnceItIsCompleted(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	sibling := f.checkout(t, "sibling")
	sibling.moveTo(t, builderGit(t, b.root, "rev-parse", "HEAD"))
	release := f.holdSlots(t)
	b.buildRefused(t)
	if out := sibling.poll(t); out.Err != nil || out.CommitBuilt {
		t.Fatalf("the sibling did not adopt the layer: %+v", out)
	}
	release()
	for range typecheckRepairAttempts {
		if out, started := f.refuseRepair(t, b); !started || out.Recomposed {
			t.Fatalf("the repair was not refused: started=%t %+v", started, out)
		}
	}
	if out := b.poll(t); !idle(out) {
		t.Fatalf("a layer that was given up was built again: %+v", out)
	}
	f.skipRest(b)
	if out := sibling.poll(t); !out.Recomposed || !out.CommitBuilt {
		t.Fatalf("the sibling did not complete the layer: %+v", out)
	}
	f.skipRest(b)
	// Taking the layer over needs no compiler slot either.
	defer f.holdSlots(t)()
	if out := b.poll(t); !out.Recomposed || out.CommitBuilt || !out.CommitReused {
		t.Fatalf("the completed layer was not adopted: %+v", out)
	}
	mine, _, complete := b.commitLayer(t)
	if theirs, _, _ := sibling.commitLayer(t); mine != theirs || !complete {
		t.Fatalf("the checkout is routed to %d, want the completed layer %d", mine, theirs)
	}
}

// The checkout's own work ends its repair like any other checkout's does. The
// cycle holds the checkout's lock, so an edit would run into its deadline behind
// a build nobody asked for.
func TestATypecheckRepairGivesWayToItsOwnCheckout(t *testing.T) {
	for name, arrive := range map[string]func(*testing.T, *typecheckRepairFixture, *nextCommitCheckout) error{
		"routed edit": func(t *testing.T, f *typecheckRepairFixture, b *nextCommitCheckout) error {
			lifecycle := &CheckoutLifecycle{catalog: f.catalog, store: f.store,
				coordinators: map[string]*CheckoutCoordinator{b.c.checkoutID: b.c}}
			lease, err := lifecycle.BeginCheckoutMutation(t.Context(), b.c.checkoutID, b.root, f.routeOf(t, b.c.checkoutID).RouteEpoch)
			if err != nil {
				return err
			}
			defer lease.Close()
			if err := lease.Prepare(t.Context()); err != nil {
				return err
			}
			b.write(t, "Own", 0, 1, "Helper()")
			_, err = lease.Refresh(t.Context())
			return err
		},
		"refresh": func(t *testing.T, f *typecheckRepairFixture, b *nextCommitCheckout) error {
			b.write(t, "Own", 0, 1, "Helper()")
			checkout, found, err := f.catalog.GetCheckout(t.Context(), b.c.checkoutID)
			if err != nil || !found {
				return fmt.Errorf("read the checkout: found=%t: %w", found, err)
			}
			info, err := checkoutRootFileInfo(checkout.RootPath)
			if err != nil {
				return err
			}
			request, err := b.c.captureCheckoutRefresh(t.Context(), checkout, info, "")
			if err != nil {
				return err
			}
			_, err = b.c.enqueueCheckoutRefresh(request, false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTypecheckRepairFixture(t)
			b := f.checkout(t, "alpha")
			release := f.holdSlots(t)
			b.buildRefused(t)
			release()

			arrived := make(chan error, 1)
			b.interruptRepair(t, func() { go func() { arrived <- arrive(t, f, b) }() })
			if out := b.poll(t); out.Err != nil || !out.Rescheduled {
				t.Fatalf("the repair did not give way: %+v", out)
			}
			if b.c.suspendedCommit == nil {
				t.Fatal("the interrupted repair was not parked")
			}
			if err := <-arrived; err != nil {
				t.Fatalf("the checkout's own work failed beside its repair: %v", err)
			}
			b.pollUntilIdle(t)
			b.requireSymbols(t, "after the interruption", numbered("Own", 1)...)
			if _, _, complete := b.commitLayer(t); !complete {
				t.Fatal("the repair never finished")
			}
		})
	}
}

// A layer that keeps being refused is given up, and every try is followed by a
// rest in proportion to what it cost.
func TestTypecheckRepairsAreBounded(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	refused := b.buildRefused(t)
	release()

	builds := 0
	for range 10 {
		out, started := f.refuseRepair(t, b)
		if !started {
			continue
		}
		builds++
		if out.Err != nil || out.Recomposed || out.CommitGenerationID != refused {
			t.Fatalf("a refused repair changed the checkout: %+v", out)
		}
	}
	if !f.manager.CheckoutWorkspaces().CommittedRoom("go") {
		t.Fatal("the test left a slot taken")
	}
	if builds != typecheckRepairAttempts {
		t.Fatalf("the layer was built %d times, want %d", builds, typecheckRepairAttempts)
	}
	if id, _, _ := b.commitLayer(t); id != refused {
		t.Fatalf("the route moved to %d", id)
	}
	for _, row := range commitGenerationsForCheckout(t, f.catalog, b.c.checkoutID) {
		if row.GenerationID != refused && row.State == store_sqlite.ViewGenerationReady {
			t.Fatalf("a refused repair left generation %d behind", row.GenerationID)
		}
	}
}

// A layer without a type checker at all is not owed anything.
func TestALayerThatCannotBeTypeCheckedIsNotRepaired(t *testing.T) {
	incomplete := func(reason string) []store_sqlite.ProducerCompleteness {
		return []store_sqlite.ProducerCompleteness{{
			Producer: string(graphview.CapSemantic), State: store_sqlite.ProducerStateIncomplete, Reason: reason,
		}}
	}
	for reason, want := range map[string]bool{
		"the type checker did not run over this committed tree: " + semantic.ReasonOverWorkspaceCap: true,
		semantic.ErrCommittedPassPreempted.Error():                                                  true,
		"no semantic enrichment manager is installed":                                               false,
		"the type checker was cut short before it finished this committed tree":                     false,
		graphview.ReasonDeferredToFollowup:                                                          false,
	} {
		if got := typecheckOwed(incomplete(reason)); got != want {
			t.Errorf("owed(%q) = %t, want %t", reason, got, want)
		}
	}
	if typecheckOwed(nil) {
		t.Error("a layer without a semantic row is owed a repair")
	}
}
