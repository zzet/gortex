//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A save that lands on a file between its read and the chunk's read-receipt
// check, while a require_fresh ticket's chained working-tree delta is built
// under the daemon's contract-core runtime and an open build gate, tears that
// attempt and is rebuilt when the bytes the pass read were not the build's
// sample (an earlier save landed after the sample, before the read). It
// never fails the cycle or the ticket, and the settled tree is published
// within one more build. (When the bytes read are the sample's, the attempt
// is kept and published as the sample:
// TestASaveAfterTheParseIsPublishedAsTheBuildsSample.)
func TestASaveDuringAChainedDeltaParseTearsInsteadOfFailing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// tears is editDeltaVersionRaceTears: on, the pass reports the race
		// as a torn attempt; off, the engine retries the file in the same
		// generation and the contract journal must re-stage it.
		tears bool
	}{{"the pass tears the attempt", true}, {"the same-generation retry re-stages", false}} {
		t.Run(tc.name, func(t *testing.T) {
			was := editDeltaVersionRaceTears
			editDeltaVersionRaceTears = tc.tears
			t.Cleanup(func() { editDeltaVersionRaceTears = was })
			runSaveDuringChainedDeltaParse(t, tc.tears)
		})
	}
}

func runSaveDuringChainedDeltaParse(t *testing.T, tears bool) {
	f := newCoordinatorFixture(t)
	registry := builderRegistry()
	goExtractor, ok := registry.GetByLanguage("go")
	if !ok {
		t.Fatal("no Go extractor registered")
	}
	saver := &savingExtractor{Extractor: goExtractor, trigger: "island.go", early: "core.go", path: filepath.Join(f.worktree, "helper.go")}
	registry.Register(saver)
	core, logs := observer.New(zap.InfoLevel)
	builder := builderNewBuilder(f.store)
	builder.Registry = registry
	builder.Logger = zap.New(core)
	// The daemon installs the contract-core runtime on every builder.
	builder.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	gate := NewViewBuildGate()
	gate.Open()
	cycles := &motionFixtureCycles{}
	c := f.coordinator(t, CheckoutCoordinatorConfig{Builder: builder, Gate: gate, PollInterval: -1, cycleDone: cycles.record})
	c.Signal("initial")
	cycles.published(t, f, c, time.Time{}, 60*time.Second)

	// D1: helper.go's accepted contract receipt lives in a published
	// working-tree generation, the parent the next delta chains on and
	// carries the receipt from. caller.go keeps the next delta smaller than
	// the dirty set, so it chains.
	saved := time.Now()
	builderWriteFile(t, f.worktree, "caller.go", "package fixture\n\nfunc Run() {\n\tCompute(Options{})\n\t_ = 1\n}\n")
	builderWriteFile(t, f.worktree, "core.go", "package fixture\n\ntype Options struct{}\n\nfunc Compute(o Options) {\n\tHelper()\n\tIsland()\n}\n")
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 1\n}\n")
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() {\n\t_ = 1\n}\n")
	c.Signal("save")
	cycles.published(t, f, c, saved, 60*time.Second)
	parent := f.route().DirtyGenerationID
	if parent <= 0 {
		t.Fatal("the first save published no working-tree generation")
	}

	cycles.mu.Lock()
	mark := len(cycles.cycles)
	cycles.mu.Unlock()
	saver.armed.Store(true)
	// The pass parses core.go before helper.go: the early save there makes
	// the bytes it reads for helper.go newer than the build's sample.
	saver.earlyArmed.Store(true)
	edited := time.Now()
	builderWriteFile(t, f.worktree, "core.go", "package fixture\n\ntype Options struct{}\n\nfunc Compute(o Options) {\n\tIsland()\n\tHelper()\n}\n")
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 2\n}\n")
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() {\n\t_ = 2\n}\n")
	// A require_fresh request: the ticket is bound to the first state a sample
	// begun after its admission shows.
	lifecycle := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	ticket, err := lifecycle.requestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	var result MutationResult
	select {
	case result = <-ticket.Ticket.Done:
	case <-time.After(60 * time.Second):
		t.Fatal("the refresh ticket was never answered")
	}
	settled, saveErr := saver.saved()
	if saveErr != nil {
		t.Fatalf("the mid-pass save failed: %v", saveErr)
	}
	if settled.IsZero() {
		t.Fatal("the ticket's build never parsed island.go: the mid-pass save was not exercised")
	}
	cycles.mu.Lock()
	for _, out := range cycles.cycles[mark:] {
		if out.Err != nil {
			t.Errorf("cycle failed: %v", out.Err)
		}
	}
	cycles.mu.Unlock()
	if result.Err != nil {
		t.Fatalf("the refresh ticket failed: %v", result.Err)
	}
	cycles.published(t, f, c, settled, 60*time.Second)

	torn := 0
	var firstTorn time.Time
	for _, entry := range logs.FilterMessage("indexer: working-tree build phases").All() {
		if !entry.Time.After(edited) {
			continue
		}
		fields := entry.ContextMap()
		message, _ := fields["error"].(string)
		if message == "" {
			continue
		}
		if strings.Contains(message, store_sqlite.ErrCatalogStaleGuard.Error()) {
			t.Errorf("a build hit the contract carry guard: %s", message)
		}
		if got, _ := fields["parent"].(int64); got != parent {
			t.Errorf("torn attempt built over parent %v, want the chained parent %d", fields["parent"], parent)
		}
		if strings.Contains(message, ErrDirtySnapshotChanged.Error()) {
			torn++
			if firstTorn.IsZero() {
				firstTorn = entry.Time
			}
		}
		// The torn attempt's generation left building for failed and is
		// owed a retirement, whichever arm tore it.
		generation, _ := fields["generation"].(int64)
		if row, found := f.generation(generation); !found || row.State != store_sqlite.ViewGenerationFailed {
			t.Errorf("torn generation %d is %q, want failed", generation, row.State)
		}
		c.mu.Lock()
		_, owed := c.backlog[generation]
		c.mu.Unlock()
		if !owed {
			t.Errorf("torn generation %d is not owed a retirement", generation)
		}
		if tears && !strings.Contains(message, errFileVersionChanged.Error()) {
			t.Errorf("the attempt was torn at the fence, not by the pass's version race: %s", message)
		}
	}
	if torn == 0 {
		t.Fatal("no attempt was torn by the mid-pass save")
	}
	// The torn attempt never parsed helper.go's newer bytes: tearing replaces
	// the same-generation retry rather than following it. With the retry
	// kept, the attempt re-parses them before the fence tears it.
	rereads := saver.rereadsBefore(firstTorn)
	if tears && rereads != 0 {
		t.Errorf("the torn attempt re-parsed the saved helper.go %d time(s) in its own generation", rereads)
	}
	if !tears && rereads == 0 {
		t.Error("the same-generation retry never re-parsed the saved helper.go")
	}
}
