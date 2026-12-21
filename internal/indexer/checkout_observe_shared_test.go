package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/search"
)

func newCheckoutObservationFixture(t testing.TB) (*CheckoutLifecycle, *store_sqlite.Catalog, string, string, string, func()) {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "observe")
	primary := filepath.Join(dir, "primary")
	if err := os.Mkdir(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	builderGit(t, primary, "init", "--initial-branch=main")
	builderWriteTree(t, primary, builderTreeA())
	builderGit(t, primary, "add", "-A")
	builderGit(t, primary, "commit", "-m", "primary")
	store := builderOpenStore(t, "observe")
	configPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(configPath)
	if err := gc.Save(); err != nil {
		t.Fatal(err)
	}
	cm, err := config.NewConfigManager(configPath)
	if err != nil {
		t.Fatal(err)
	}
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	lc, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{MultiIndexer: mi, ConfigManager: cm, Graph: store, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	closeFixture := func() { once.Do(func() { _ = lc.Close(); _ = mi.Close(context.Background()) }) }
	t.Cleanup(closeFixture)
	tracked, err := lc.Register(context.Background(), config.RepoEntry{Path: primary, Name: "primary"}, TrackSourceCLI)
	if err != nil || tracked.CatalogErr != nil {
		t.Fatalf("register primary: %v %v", err, tracked.CatalogErr)
	}
	// Only metadata is measured/asserted here. A closed TEST-LOCAL build gate
	// makes any accidental synchronous indexing observable as a stalled call.
	lc.SetBuildGate(NewViewBuildGate())
	return lc, store.Catalog(), primary, tracked.FamilyID, configPath, closeFixture
}

// checkoutObservationTestWait bounds how long a test waits for discovery work
// to settle. That work runs Git and may take up to its own work deadline, which
// a loaded machine (the full package in parallel, CI runners) can approach; a
// shorter fixed wait fails while the code is within its contract. What the
// tests assert is that each request returns within its bounded wait.
var checkoutObservationTestWait = testTimingSlack(checkoutObservationWorkTimeout)

// checkoutObservationTestWorkBudget replaces a job's work budget
// (observationWorkTimeout) in tests that need their jobs to stay live across
// several Git-backed steps. On a loaded machine those steps together can
// outlast the production budget, and the job would expire mid-test.
const checkoutObservationTestWorkBudget = time.Minute

// Slow Git startup may outlive a request's wait budget, but retries must join
// the same lifecycle-owned work. Only a typed pending outcome is retryable.
func observeCheckoutUntilSettled(t testing.TB, lc *CheckoutLifecycle, path string, authorize ...func(string) error) (store_sqlite.Checkout, bool, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), checkoutObservationTestWait)
	defer cancel()
	for {
		started := time.Now()
		checkout, found, err := lc.ObserveCheckoutPath(ctx, path, authorize...)
		if elapsed := time.Since(started); elapsed > testTimingSlack(time.Second) {
			t.Fatalf("discovery request exceeded bounded wait: %s", elapsed)
		}
		if !errors.Is(err, ErrCheckoutMutationBusy) || ctx.Err() != nil {
			return checkout, found, err
		}
		select {
		case <-ctx.Done():
			return store_sqlite.Checkout{}, false, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func checkoutObservationJobForTest(lc *CheckoutLifecycle, path string) *checkoutObservationJob {
	lc.observationMu.Lock()
	defer lc.observationMu.Unlock()
	return lc.observationJobs[pathkey.CanonicalExistingRoot(path)]
}
