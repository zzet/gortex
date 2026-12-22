package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// contractRepairTestPeriod is the repair period the in-process pins run
// with: short enough for a test, long against a fixture apply.
const contractRepairTestPeriod = 500 * time.Millisecond

// contractRepairFixture is the route/constant job fixture with the real
// scheduler and the stuck repair wired to it the way the daemon wires them.
type contractRepairFixture struct {
	*contractJobFixture
	c    *ContractAnalysisCoordinator
	r    *ContractStuckRepair
	logs *observer.ObservedLogs
	// published counts the Published events per repository.
	published sync.Map
}

func newContractRepairFixture(t *testing.T, adjust func(*contractRepairFixture, *ContractStuckRepair)) *contractRepairFixture {
	t.Helper()
	job := newRouteConstantFixture(t)
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	f := &contractRepairFixture{contractJobFixture: job, logs: logs}
	var repair atomic.Pointer[ContractStuckRepair]
	capture := job.options
	capture.SuspectStuck = func(repo string, paths []string) { repair.Load().Suspect(repo, paths) }
	c, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{Store: job.store, Leases: job.options.Materializer.Leases, Registry: job.options.Registry, Config: job.options.Config, Logger: logger,
		Capture: NewContractFollowupSourceCapture(capture), Inputs: NewContractPrimaryInputCapture(job.options.Materializer), Yield: job.options.Yield})
	require.NoError(t, err)
	f.c = c
	job.mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: func(ctx context.Context, repo, checkout string) {
		count, _ := f.published.LoadOrStore(repo, new(atomic.Int64))
		count.(*atomic.Int64).Add(1)
		job.announce()
		c.Published(ctx, repo, checkout)
	}})
	// The test seams are set before the repair starts.
	r, err := newContractStuckRepair(ContractStuckRepairOptions{Store: job.store, MultiIndexer: job.mi, Baseline: job.options, Coordinator: c, Logger: logger, Period: contractRepairTestPeriod}, func(r *ContractStuckRepair) {
		if adjust != nil {
			adjust(f, r)
		}
	})
	require.NoError(t, err)
	repair.Store(r)
	f.r = r
	t.Cleanup(func() {
		r.Close()
		require.NoError(t, c.Close())
	})
	return f
}

func (f *contractRepairFixture) publishedCount(repo string) int64 {
	count, ok := f.published.Load(repo)
	if !ok {
		return 0
	}
	return count.(*atomic.Int64).Load()
}

// strict waits, the way the strict consumer does, until the attachment of
// the fixture's current inputs opens, within limit.
func (f *contractRepairFixture) strict(t *testing.T, limit time.Duration) map[string]*graph.Node {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	scheduleUntilAttached(t, ctx, f.c, f.options.Materializer, []string{"fixture"}, "fixture")
	return f.contracts()
}

// failBody runs one mutation of the fixture's repository lane whose body
// rewrites name and then fails: the file's receipt is staged, its window
// stays open and is marked orphaned.
func (f *contractRepairFixture) failBody(t *testing.T, name, text string) {
	t.Helper()
	m := newContractLaneMutation(t, f.contractJobFixture, "multi_indexer")
	_, apply := m.patch(t, name, text)
	// The body runs under the repository lane, as every primary mutation does.
	err := f.mi.withRepositoryMutationLanes(t.Context(), []string{"fixture"}, func() error {
		return m.run(t.Context(), func(func(*OutputSourceContent)) error {
			if err := apply(); err != nil {
				return err
			}
			return errors.New("injected body failure")
		})
	})
	require.ErrorContains(t, err, "injected body failure")
	require.NotEmpty(t, f.store.OrphanedContractCoreWindows("fixture"), "the failed body left its window open")
}

func repairCount(kind string) int64 {
	return contractCounter("views_contract_repair_total{kind=" + kind + "}")
}

func repairStuckReceipt(t *testing.T, observe func(time.Duration)) {
	t.Helper()
	f := newContractRepairFixture(t, nil)
	f.strict(t, time.Minute)
	repaired := repairCount("stuck_receipt")
	consts := jobConsts + "// a failed apply\n"
	f.failBody(t, "consts.go", consts)
	var failedAt time.Time
	if observe != nil {
		failedAt = time.Now()
	}
	routes := "package fixture\nfunc register(r Router) { r.GET(RoutePath, users); r.POST(\"/edited\", users) }\nfunc users() {}\n"
	f.save("routes.go", routes)
	got := f.strict(t, 20*time.Second)
	require.Equal(t, contractIDs(coldContracts(t, map[string]string{"routes.go": routes, "consts.go": consts, "helper.go": jobHelper})), contractIDs(got))
	require.Equal(t, repaired+1, repairCount("stuck_receipt"), "one forced reindex repaired the window")
	lines := f.logs.FilterMessage("contract stuck repair").FilterField(zap.String("kind", "stuck_receipt")).All()
	require.NotEmpty(t, lines)
	if observe != nil {
		observe(lines[0].Time.Sub(failedAt))
	}
	require.Empty(t, f.store.OpenContractCoreWindows("fixture"))
}

// saveQuiet saves a file through the real door, off the test goroutine.
func (f *contractJobFixture) saveQuiet(name, text string) error {
	path := filepath.Join(f.root, name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		return err
	}
	future := time.Now().Add(time.Duration(f.epoch.Load()+1) * time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		return err
	}
	_, err := f.mi.IncrementalReindexRepo("fixture", []string{path})
	return err
}

func repairUnderSteadyEvents(t *testing.T, observe func(time.Duration)) {
	t.Helper()
	// The repair takes the failed body's window once its orphan grace
	// passed, a second after the failure. Once armed, a pass waits for the
	// first save, so that save always lands over the open window.
	var armed atomic.Bool
	firstSaved := make(chan struct{})
	f := newContractRepairFixture(t, func(f *contractRepairFixture, r *ContractStuckRepair) {
		r.beforeLane = func(string) {
			if armed.Load() {
				select {
				case <-firstSaved:
				case <-r.ctx.Done():
				}
			}
		}
	})
	f.strict(t, time.Minute)
	repaired := repairCount("stuck_receipt")
	consts := jobConsts + "// a failed apply\n"
	armed.Store(true)
	f.failBody(t, "consts.go", consts)
	var failedAt time.Time
	if observe != nil {
		failedAt = time.Now()
	}
	var helper atomic.Value
	save := func() error {
		text := jobHelper + "// tick " + time.Now().Format(time.RFC3339Nano) + "\n"
		if err := f.saveQuiet("helper.go", text); err != nil {
			return err
		}
		helper.Store(text)
		return nil
	}
	announced := f.publishedCount("fixture")
	require.NoError(t, save())
	require.Greater(t, f.publishedCount("fixture"), announced, "the save was announced")
	require.NotEmpty(t, f.store.OrphanedContractCoreWindows("fixture"), "the save left the failed body's window open and orphaned")
	close(firstSaved)
	stop := make(chan struct{})
	var written sync.WaitGroup
	written.Add(1)
	go func() {
		defer written.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
			}
			if err := save(); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	var stopOnce sync.Once
	stopWriter := func() {
		stopOnce.Do(func() {
			close(stop)
			written.Wait()
		})
	}
	t.Cleanup(stopWriter)
	routes := "package fixture\nfunc register(r Router) { r.GET(RoutePath, users); r.POST(\"/edited\", users) }\nfunc users() {}\n"
	f.save("routes.go", routes)
	require.Eventually(t, func() bool {
		return len(f.logs.FilterMessage("contract stuck repair").FilterField(zap.String("kind", "stuck_receipt")).All()) > 0
	}, 20*time.Second, 10*time.Millisecond, "the repair ran while the writer was saving")
	lines := f.logs.FilterMessage("contract stuck repair").FilterField(zap.String("kind", "stuck_receipt")).All()
	if observe != nil {
		observe(lines[0].Time.Sub(failedAt))
	}
	stopWriter()
	require.Equal(t, repaired+1, repairCount("stuck_receipt"))
	got := f.strict(t, 20*time.Second)
	require.Contains(t, contractIDs(got), "http::POST::/edited")
	require.Equal(t, contractIDs(coldContracts(t, map[string]string{"routes.go": routes, "consts.go": consts, "helper.go": helper.Load().(string)})), contractIDs(got))
}

// busyLaneRepair holds the fixture repository's lane over a stuck window for
// longer than a repair period, checking that the repair waits and the
// dispatcher does not, then releases it after the busy outcome is observed.
// Performance tests can observe dispatch and repair latency.
func busyLaneRepair(t *testing.T, dispatchTime, repairTime func(time.Duration)) {
	t.Helper()
	f := newContractRepairFixture(t, nil)
	f.strict(t, time.Minute)
	repaired := repairCount("stuck_receipt")
	f.failBody(t, "consts.go", jobConsts+"// a failed apply\n")
	unlock, ok := f.mi.TryRepositoryMutationLanes([]string{"fixture"})
	require.True(t, ok)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(unlock) }
	defer release()
	held := time.Now()
	actor := NewContractActor("", []string{"fixture"})
	busy := func() bool {
		return len(f.logs.FilterMessage("contract stuck repair").FilterField(zap.String("outcome", "busy")).All()) > 0
	}
	for !busy() {
		require.Less(t, time.Since(held), testTimingSlack(20*time.Second), "a pass found the lane busy for its period")
		// A request is dispatched while the repair waits for the lane:
		// its inputs are pending, so the dispatcher parks it on their
		// acceptance at once.
		epoch := f.c.InputEpoch()
		inputs, err := NewContractPrimaryInputCapture(f.options.Materializer)(t.Context(), []string{"fixture"}, "fixture")
		require.NoError(t, err)
		var start time.Time
		if dispatchTime != nil {
			start = time.Now()
		}
		_, err = f.c.Schedule(t.Context(), ContractScheduleRequest{Actor: actor, Key: graph.ContractAttachmentKey{RepoPrefix: "fixture", InputVersion: inputs.State.InputVersion, InputFingerprint: inputs.State.InputFingerprint}, Inputs: inputs, Epoch: epoch})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			state := f.c.Status(actor).State
			return state != contractActorQueued.String() && state != contractActorCapturing.String()
		}, 10*time.Second, time.Millisecond, "dispatch is not held by the repair")
		if dispatchTime != nil {
			dispatchTime(time.Since(start))
		}
		require.Equal(t, repaired, repairCount("stuck_receipt"), "no repair while the lane is held")
		time.Sleep(100 * time.Millisecond)
	}
	release()
	var released time.Time
	if repairTime != nil {
		released = time.Now()
	}
	require.Eventually(t, func() bool { return repairCount("stuck_receipt") == repaired+1 }, 10*time.Second, time.Millisecond)
	if repairTime != nil {
		repairTime(time.Since(released))
	}
	require.Equal(t, contractIDs(coldContracts(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts + "// a failed apply\n", "helper.go": jobHelper})), contractIDs(f.strict(t, 20*time.Second)))
}

func stuckRepairMeasured(t *testing.T, stick func(*contractRepairFixture), observe func(time.Duration)) {
	t.Helper()
	f := newContractRepairFixture(t, nil)
	f.strict(t, time.Minute)
	repaired := repairCount("stuck_receipt")
	stick(f)
	var stuckAt time.Time
	if observe != nil {
		stuckAt = time.Now()
	}
	require.NotEmpty(t, f.store.OpenContractCoreWindows("fixture"))
	require.Empty(t, f.store.OrphanedContractCoreWindows("fixture"), "nothing marked the window")
	require.Eventually(t, func() bool { return len(f.store.OpenContractCoreWindows("fixture")) == 0 }, 20*time.Second, 10*time.Millisecond)
	if observe != nil {
		observe(time.Since(stuckAt))
	}
	require.Equal(t, repaired+1, repairCount("stuck_receipt"))
	require.Equal(t, contractIDs(coldContracts(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper})), contractIDs(f.strict(t, 20*time.Second)))
}
