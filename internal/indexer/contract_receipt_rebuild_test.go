//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const earlierReceiptVersion = "contract-boundary-v2"

// receiptUpgradeFixture is a runtime over the repositories of one workspace,
// wired as in the daemon: the scheduler asks for their baselines itself, and
// the stuck-input repair runs beside it.
type receiptUpgradeFixture struct {
	t         *testing.T
	store     *store_sqlite.Store
	mi        *MultiIndexer
	options   ContractFollowupCaptureOptions
	c         *ContractAnalysisCoordinator
	repair    *ContractStuckRepair
	logs      *observer.ObservedLogs
	repos     []string
	roots     map[string]string
	saves     atomic.Int64
	jobsFirst int64
	step      atomic.Pointer[func() error]
}

func newReceiptUpgradeFixture(t *testing.T, repos ...string) *receiptUpgradeFixture {
	t.Helper()
	ctx := t.Context()
	_, store := newSQLiteIndexer(t)
	core, logs := observer.New(zapcore.InfoLevel)
	f := &receiptUpgradeFixture{t: t, store: store, logs: logs, repos: repos, roots: make(map[string]string)}
	cfg := &config.GlobalConfig{}
	for _, repo := range repos {
		root := t.TempDir()
		f.roots[repo] = root
		writeFile(t, filepath.Join(root, "routes.go"), receiptUpgradeRoutes(repo, 0))
		writeFile(t, filepath.Join(root, "helper.go"), "package server\nfunc helper() {}\n")
		writeFile(t, filepath.Join(root, "other.go"), "package server\nfunc other() {}\n")
		cfg.Repos = append(cfg.Repos, config.RepoEntry{Name: repo, Path: root, Workspace: "shared"})
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg.SetConfigPath(path)
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(path)
	require.NoError(t, err)
	registry := newTestRegistry()
	f.mi = NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { _ = f.mi.Close(context.Background()) })
	f.mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: func(context.Context, string, string) {}})
	_, err = f.mi.IndexAll()
	require.NoError(t, err)

	var admission sync.Mutex
	var jobs sync.WaitGroup
	leases := graphview.NewLeaseManager()
	f.options = ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}, MultiIndexer: f.mi, Registry: registry, Config: config.Default().Index, Logger: zap.New(core), Yield: f.yield, BaselineAdmissionMu: &admission, BaselineJobs: &jobs}
	for _, repo := range repos {
		require.NoError(t, reconcilePrimaryContractBaseline(ctx, f.options, repo))
	}
	var repair atomic.Pointer[ContractStuckRepair]
	capture := f.options
	capture.SuspectStuck = func(repo string, paths []string) { repair.Load().Suspect(repo, paths) }
	f.c, err = NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{Store: store, Leases: leases, Registry: registry, Config: f.options.Config, Logger: f.options.Logger, Capture: NewContractFollowupSourceCapture(capture), Inputs: NewContractPrimaryInputCapture(f.options.Materializer), ReconcileBaseline: NewContractBaselineReconciler(f.options), Yield: func(ctx context.Context) error { return ctx.Err() }})
	require.NoError(t, err)
	f.mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: f.c.Published})
	r, err := NewContractStuckRepair(ContractStuckRepairOptions{Store: store, MultiIndexer: f.mi, Baseline: capture, Coordinator: f.c, Logger: f.options.Logger, Period: contractRepairTestPeriod})
	require.NoError(t, err)
	repair.Store(r)
	f.repair = r
	t.Cleanup(func() {
		r.Close()
		require.NoError(t, f.c.Close())
		jobs.Wait()
	})
	f.jobsFirst = receiptRebuildJobs()
	return f
}

// duringRebuilds runs step before each file of the rebuilds from now on, which
// fail with its error.
func (f *receiptUpgradeFixture) duringRebuilds(step func() error) { f.step.Store(&step) }

func (f *receiptUpgradeFixture) yield(ctx context.Context) error {
	if step := f.step.Load(); step != nil {
		if err := (*step)(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func receiptUpgradeRoutes(repo string, revision int64) string {
	return fmt.Sprintf("package server\nfunc register(r Router) { r.GET(\"/%s/%d\", users) }\nfunc users() {}\n", repo, revision)
}

// receiptRebuildJobs counts the baseline jobs that ended in this process.
func receiptRebuildJobs() int64 {
	return contractCounter("views_contract_baseline_total{outcome=published}") + contractCounter("views_contract_baseline_total{outcome=failed}")
}

func (f *receiptUpgradeFixture) rebuilds() int64 { return receiptRebuildJobs() - f.jobsFirst }

// requireRebuilds waits until want jobs are counted, which happens as each
// ends, and fails when there was another one.
func (f *receiptUpgradeFixture) requireRebuilds(want int64, message string) {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return f.rebuilds() >= want }, 10*time.Second, time.Millisecond)
	if f.rebuilds() != want {
		for _, entry := range f.logs.FilterMessageSnippet("contract baseline").All() {
			f.t.Log(entry.Message, entry.ContextMap())
		}
	}
	require.Equal(f.t, want, f.rebuilds(), message)
}

// upgrade leaves the named files of repo as an upgrade in place does: with the
// receipts of the earlier release, below accepted inputs.
func (f *receiptUpgradeFixture) upgrade(repo string, names ...string) {
	f.t.Helper()
	f.upgradeAdjusted(repo, nil, names...)
}

// upgradeAdjusted is upgrade with adjust applied to each receipt. It holds the
// repository's lane, as every writer of receipts does: the repair, which looks
// for the first time as the test starts, reads a file again whose receipt it
// finds half written while the lane is free, and that has the inputs pending.
func (f *receiptUpgradeFixture) upgradeAdjusted(repo string, adjust func(*graph.ContractBoundaryReceipt), names ...string) {
	f.t.Helper()
	require.NoError(f.t, f.mi.withRepositoryMutationLanesFor(f.t.Context(), OutputEntryContractBaseline, []string{repo}, func() error {
		leaveEarlierReceipts(f.t, f.store, repo, adjust, names...)
		return nil
	}))
}

func leaveEarlierReceipts(t *testing.T, store *store_sqlite.Store, repo string, adjust func(*graph.ContractBoundaryReceipt), names ...string) {
	t.Helper()
	var rows []graph.ContractBoundaryReceipt
	for _, name := range names {
		row, _, err := store.ContractBoundaryReceiptContext(t.Context(), repo, "", repo+"/"+name)
		require.NoError(t, err)
		require.NotNil(t, row)
		if adjust != nil {
			adjust(row)
		}
		row.Version, row.Accepted, row.Previous = earlierReceiptVersion, false, nil
		rows = append(rows, *row)
	}
	require.NoError(t, store.SetContractBoundaryReceiptsContext(t.Context(), rows))
	require.NoError(t, store.AcceptContractBoundaryReceiptsContext(t.Context(), rows))
	require.NoError(t, store.SetContractBoundaryReceiptBaselineContext(t.Context(), graph.ContractBoundaryReceiptBaseline{RepoPrefix: repo, Version: earlierReceiptVersion, Fingerprint: "earlier"}))
}

func (f *receiptUpgradeFixture) receipt(repo, name string) *graph.ContractBoundaryReceipt {
	f.t.Helper()
	row, _, err := f.store.ContractBoundaryReceiptContext(f.t.Context(), repo, "", repo+"/"+name)
	require.NoError(f.t, err)
	require.NotNil(f.t, row)
	return row
}

// save moves the inputs of repo: it gives its route file another route.
func (f *receiptUpgradeFixture) save(repo string) string {
	f.t.Helper()
	revision := f.saves.Add(1)
	f.write(repo, "routes.go", receiptUpgradeRoutes(repo, revision))
	return fmt.Sprintf("http::GET::/%s/%d", repo, revision)
}

func (f *receiptUpgradeFixture) write(repo, name, text string) {
	f.t.Helper()
	path := filepath.Join(f.roots[repo], name)
	writeFile(f.t, path, text)
	future := time.Now().Add(time.Duration(f.saves.Load()) * time.Minute)
	require.NoError(f.t, os.Chtimes(path, future, future))
	_, err := f.mi.IncrementalReindexRepo(repo, []string{path})
	require.NoError(f.t, err)
}

// complete waits for the analysis of every repository's current inputs and
// returns the contracts in it.
func (f *receiptUpgradeFixture) complete() []string {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), time.Minute)
	defer cancel()
	var ids []string
	for _, repo := range f.repos {
		inputs := scheduleUntilAttached(f.t, ctx, f.c, f.options.Materializer, f.repos, repo)
		analysis, err := f.options.Materializer.OpenContractAnalysisForInputs(ctx, nil, inputs)
		require.NoError(f.t, err)
		nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
		analysis.Close()
		require.NoError(f.t, err)
		for _, node := range nodes {
			ids = append(ids, node.ID)
		}
	}
	return ids
}

// outcome asks for the analysis of the current inputs until it is answered.
func (f *receiptUpgradeFixture) outcome() ContractActorResult {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), time.Minute)
	defer cancel()
	for {
		epoch := f.c.InputEpoch()
		inputs, err := NewContractPrimaryInputCapture(f.options.Materializer)(ctx, f.repos, f.repos[0])
		if err != nil {
			require.Equal(f.t, graphview.CodeRequiredCapabilityIncomplete, graphview.CodeOf(err), "%v", err)
			inputs = nil // a rebuild has them pending
		}
		_, status := scheduleAndWait(f.t, ctx, f.c, f.repos, f.repos[0], inputs)
		switch status.Result {
		case ContractActorKeyMoved:
		case ContractActorInputsStale:
			require.NoError(f.t, waitInputsFor(ctx, f.c, epoch, time.Second))
		default:
			return status.Result
		}
	}
}

// request asks for the analysis of the current inputs and does not wait for it.
func (f *receiptUpgradeFixture) request() {
	f.t.Helper()
	epoch := f.c.InputEpoch()
	inputs := f.inputs()
	_, err := f.c.Schedule(f.t.Context(), ContractScheduleRequest{Actor: NewContractActor("", f.repos), Key: graph.ContractAttachmentKey{RepoPrefix: f.repos[0], InputVersion: inputs.State.InputVersion, InputFingerprint: inputs.State.InputFingerprint}, Inputs: inputs, Epoch: epoch})
	require.NoError(f.t, err)
}

func (f *receiptUpgradeFixture) inputs() *graphview.SelectedContractInputs {
	f.t.Helper()
	inputs, err := NewContractPrimaryInputCapture(f.options.Materializer)(f.t.Context(), f.repos, f.repos[0])
	require.NoError(f.t, err)
	return inputs
}

// waitsForRebuild reports whether the analysis of the current inputs waits for
// a rebuild.
func (f *receiptUpgradeFixture) waitsForRebuild() bool {
	key := contractInputsKey(f.inputs())
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	a := f.c.actors[NewContractActor("", f.repos)]
	return a != nil && a.want.key == key && a.state == contractActorDeferred && a.deferred == contractDeferredBaseline
}

// An upgrade in place can leave files whose receipts the new release does not
// read. The first capture that meets them has each of their repositories
// rebuilt, once, and then completes. A store without such files asks for
// nothing.
func TestContractReceiptsOfAnEarlierReleaseAreRebuiltOnce(t *testing.T) {
	for _, repos := range [][]string{{"repo-a"}, {"repo-a", "repo-b"}, {"repo-a", "repo-b", "repo-c", "repo-d"}} {
		t.Run(fmt.Sprintf("%d repositories", len(repos)), func(t *testing.T) {
			f := newReceiptUpgradeFixture(t, repos...)
			f.complete()
			f.save("repo-a")
			f.complete()
			require.Zero(t, f.rebuilds(), "receipts of this release ask for no rebuild")

			f.upgrade("repo-a", "helper.go", "other.go")
			for _, repo := range repos[1:] {
				f.upgrade(repo, "helper.go")
			}
			route := f.save("repo-a")
			require.Contains(t, f.complete(), route)
			f.requireRebuilds(int64(len(repos)), "one rebuild for each repository")
			require.Equal(t, contractBoundaryReceiptVersion, f.receipt("repo-a", "other.go").Version)
			for _, repo := range repos {
				require.Equal(t, contractBoundaryReceiptVersion, f.receipt(repo, "helper.go").Version)
				baseline, err := f.store.ContractBoundaryReceiptBaselineContext(t.Context(), repo, "")
				require.NoError(t, err)
				require.Equal(t, contractBoundaryReceiptVersion, baseline.Version)
			}
			route = f.save("repo-a")
			require.Contains(t, f.complete(), route)
			f.requireRebuilds(int64(len(repos)), "a later save asks for no rebuild")
		})
	}
}

// A file that cannot be read as it was indexed keeps its earlier receipt. The
// rebuild renews the others, and the analysis then ends with an error that
// names the file. No further rebuild is ordered until that file changes.
func TestContractReceiptThatCannotBeRenewedOrdersNoSecondRebuild(t *testing.T) {
	const helper = "package server\nfunc helper() {}\n"
	for name, tc := range map[string]struct {
		spoil    func(path string) error
		heal     func(f *receiptUpgradeFixture, path string)
		rebuilds int64
	}{
		"deleted": {
			spoil:    os.Remove,
			heal:     func(f *receiptUpgradeFixture, path string) { writeFile(f.t, path, helper) },
			rebuilds: 2,
		},
		"changed and not saved yet": {
			spoil:    func(path string) error { return os.WriteFile(path, []byte(helper+"func more() {}\n"), 0o644) },
			heal:     func(f *receiptUpgradeFixture, path string) { f.write("repo-a", "helper.go", helper+"func more() {}\n") },
			rebuilds: 1, // the save writes a new receipt itself
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReceiptUpgradeFixture(t, "repo-a", "repo-b")
			f.complete()
			repaired := repairCount("pending_header")
			f.upgrade("repo-a", "helper.go", "other.go")
			path := filepath.Join(f.roots["repo-a"], "helper.go")
			require.NoError(t, tc.spoil(path))
			for range 3 {
				f.save("repo-b")
				// The third failure in a row is reported as a stall.
				require.Contains(t, []ContractActorResult{ContractActorFailed, ContractActorStalled}, f.outcome())
				f.requireRebuilds(1, "a file that cannot be renewed orders no second rebuild")
			}
			// Nor does the repair, which runs beside the scheduler.
			require.Never(t, func() bool { return f.rebuilds() != 1 || repairCount("pending_header") != repaired }, 3*contractRepairTestPeriod, contractRepairTestPeriod/10)
			require.Equal(t, earlierReceiptVersion, f.receipt("repo-a", "helper.go").Version)
			require.Equal(t, contractBoundaryReceiptVersion, f.receipt("repo-a", "other.go").Version, "the other files are renewed")
			failed := f.logs.FilterMessage("contract analysis capture failed").All()
			require.NotEmpty(t, failed)
			require.Contains(t, failed[len(failed)-1].ContextMap()["error"], `1 of 6 files in 1 of 2 repositories have no usable boundary receipt, for example "repo-a/helper.go" in repository "repo-a"`)

			tc.heal(f, path)
			route := f.save("repo-b")
			require.Contains(t, f.complete(), route)
			f.requireRebuilds(tc.rebuilds, "the changed file allows another one")
		})
	}
}

// The failure envelope of a file the earlier release could not index is
// renewed too: the file stays out of the analysis instead of refusing it.
func TestContractFailureEnvelopeOfAnEarlierReleaseIsRenewed(t *testing.T) {
	f := newReceiptUpgradeFixture(t, "repo-a")
	f.upgradeAdjusted("repo-a", func(row *graph.ContractBoundaryReceipt) {
		envelope, err := contractCoreStoredReceipt("repo-a", "", contractFailureEnvelopeChange(row.FilePath))
		require.NoError(t, err)
		*row = envelope
	}, "helper.go")
	route := f.save("repo-a")
	require.Contains(t, f.complete(), route)
	f.requireRebuilds(1, "one rebuild")
	row := f.receipt("repo-a", "helper.go")
	require.Equal(t, contractBoundaryReceiptVersion, row.Version)
	require.True(t, contractReceiptIsFailureEnvelope(row))
}

// The repair's own rebuild ends the same way. It has accepted the inputs, and
// its next pass would find the same file.
func TestContractRepairDoesNotRetryAReceiptItCannotRenew(t *testing.T) {
	options, _, _, _ := currentReceiptBaselineFixtureWith(t, nil, map[string]string{"gone.go": "package fixture\nfunc gone() {}\n"})
	core, logs := observer.New(zapcore.InfoLevel)
	options.Logger = zap.New(core)
	leaveEarlierReceipts(t, options.Store, "fixture", nil, "gone.go")
	require.NoError(t, os.Remove(filepath.Join(options.MultiIndexer.repoRootPath("fixture"), "gone.go")))
	state := &contractRepoRepair{repo: "fixture", rebuildBaseline: true}
	repairPasses(t, options, state)
	require.Equal(t, 1, repairAttempts(logs))
	require.False(t, state.retry)
	header, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, found && header.Accepted)
}

// A file that cannot be read fails the rebuild only when its receipt has
// another policy than this release. The scheduler orders no second job for it
// then; the repair, whose pauses grow, tries again.
func TestContractBaselineWithAnUnreadableFileAndACurrentReceipt(t *testing.T) {
	const source = "package fixture\nfunc gone() {}\n"
	for name, aliases := range map[string][]string{"same policy": nil, "another policy": {"apiGet"}} {
		t.Run(name, func(t *testing.T) {
			options, _, _, _ := currentReceiptBaselineFixtureWith(t, nil, map[string]string{"gone.go": source})
			var admission sync.Mutex
			var jobs sync.WaitGroup
			options.BaselineAdmissionMu, options.BaselineJobs = &admission, &jobs
			options.Config.HTTPClientAliases = aliases
			reconcile := NewContractBaselineReconciler(options)
			rebuild := func(want bool) {
				t.Helper()
				admitted, err := reconcile(t.Context(), nil, "fixture", "")
				require.NoError(t, err)
				require.Equal(t, want, admitted)
				jobs.Wait()
			}
			accepted := func() bool {
				header, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
				require.NoError(t, err)
				return header.Accepted
			}
			path := filepath.Join(options.MultiIndexer.repoRootPath("fixture"), "gone.go")
			require.NoError(t, os.Remove(path))
			rebuild(true)
			require.Equal(t, aliases == nil, accepted())
			rebuild(false)
			writeFile(t, path, source)
			rebuild(aliases != nil)
			require.True(t, accepted())
		})
	}
}

// Two baseline jobs run at a time. A further one waits for its turn: a
// workspace whose repositories get no job would wait for an announcement that
// nobody owes it.
func TestContractBaselineJobWaitsForASlot(t *testing.T) {
	f := newReceiptUpgradeFixture(t, "repo-a", "repo-b", "repo-c", "repo-d")
	options := f.options
	free := make(chan struct{})
	options.Yield = func(ctx context.Context) error {
		select {
		case <-free:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	reconcile := NewContractBaselineReconciler(options)
	for _, repo := range f.repos {
		f.upgrade(repo, "helper.go")
		admitted, err := reconcile(t.Context(), nil, repo, "")
		require.NoError(t, err)
		require.True(t, admitted)
	}
	close(free)
	options.BaselineJobs.Wait()
	for _, repo := range f.repos {
		require.Equal(t, contractBoundaryReceiptVersion, f.receipt(repo, "helper.go").Version, repo)
	}
	require.EqualValues(t, len(f.repos), f.rebuilds())
}

// A job that fails before it changes anything is not repeated at once either:
// it announces itself like every job, and a consumer that asked again would
// order the next one.
func TestContractBaselinePausesAfterAJobThatChangedNothing(t *testing.T) {
	f := newReceiptUpgradeFixture(t, "repo-a")
	f.upgrade("repo-a", "helper.go")
	reconcile := NewContractBaselineReconciler(f.options)
	f.mi.mu.Lock()
	f.mi.repos["repo-a"].RootPath = ""
	f.mi.mu.Unlock()
	admitted, err := reconcile(t.Context(), nil, "repo-a", "")
	require.NoError(t, err)
	require.True(t, admitted)
	f.options.BaselineJobs.Wait()
	require.EqualValues(t, 1, f.rebuilds())
	admitted, err = reconcile(t.Context(), nil, "repo-a", "")
	require.NoError(t, err)
	require.False(t, admitted)
}

// A job that fails for no file, as on a full disk, has mostly moved the inputs,
// and a consumer orders a job for moved inputs. One request stays interested
// for a minute, so without the pause there would be one job after the other.
// Only inputs that were pending before the job get a second one at once. The
// repair goes on beside it, with pauses of its own, and renews the receipts as
// soon as that works again.
func TestContractBaselinePausesAfterAJobThatFailedForNoFile(t *testing.T) {
	for name, tc := range map[string]struct {
		pending bool
		jobs    int64
	}{
		"accepted inputs": {jobs: 1},
		"pending inputs":  {pending: true, jobs: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReceiptUpgradeFixture(t, "repo-a")
			route := f.save("repo-a")
			f.complete()
			f.upgrade("repo-a", "helper.go")
			f.duringRebuilds(func() error {
				// This request waits for the rebuild that is about to fail.
				f.request()
				time.Sleep(20 * time.Millisecond)
				return errors.New("no space left on device")
			})
			if tc.pending {
				state := f.inputs().Witnesses[0].State
				next := state
				next.Accepted, next.InputFingerprint = false, contractInputHash([]byte("reopened"))
				require.NoError(t, f.store.BeginContractInputMutationContext(t.Context(), &state, next, nil))
			} else {
				route = f.save("repo-a")
			}
			f.request()
			require.Never(t, func() bool { return f.rebuilds() > tc.jobs }, 2*time.Second, 10*time.Millisecond, "the pause lasts a minute")
			for range 20 {
				f.request()
				time.Sleep(50 * time.Millisecond)
			}
			require.Equal(t, tc.jobs, f.rebuilds(), "new requests order no other job")

			f.duringRebuilds(func() error { return nil })
			require.Contains(t, f.complete(), route)
			require.Equal(t, contractBoundaryReceiptVersion, f.receipt("repo-a", "helper.go").Version)
			require.Equal(t, tc.jobs, f.rebuilds(), "the repair renewed the receipts itself")
		})
	}
}

// The pause holds for a request too that came while the job still ran and that
// waited for the admission until it had failed.
func TestContractBaselinePauseHoldsForAWaitingRequest(t *testing.T) {
	f := newReceiptUpgradeFixture(t, "repo-a")
	// Its first pass may come after the upgrade and leave the inputs pending,
	// and those get a second job without a pause.
	f.repair.Close()
	f.upgrade("repo-a", "helper.go")
	fail := make(chan struct{})
	f.duringRebuilds(func() error { <-fail; return errors.New("no space left on device") })
	reconcile := NewContractBaselineReconciler(f.options)
	admitted, err := reconcile(t.Context(), nil, "repo-a", "")
	require.NoError(t, err)
	require.True(t, admitted)
	f.options.BaselineAdmissionMu.Lock()
	second := make(chan bool, 1)
	go func() {
		admitted, err := reconcile(t.Context(), nil, "repo-a", "")
		second <- admitted || err != nil
	}()
	time.Sleep(50 * time.Millisecond) // it has reached the admission
	close(fail)
	f.options.BaselineJobs.Wait()
	f.options.BaselineAdmissionMu.Unlock()
	require.False(t, <-second)
}

// A save moves the inputs under a rebuild, which then fails. The analysis of
// the saved inputs waits for that same rebuild by then. Its end moves nothing
// any more, and still leads to the next one.
func TestContractBaselineOvertakenByASaveIsFollowedByAnother(t *testing.T) {
	f := newReceiptUpgradeFixture(t, "repo-a")
	f.complete()
	f.upgrade("repo-a", "helper.go")
	var route string
	var once sync.Once
	f.duringRebuilds(func() error {
		once.Do(func() {
			route = f.save("repo-a")
			for end := time.Now().Add(10 * time.Second); !f.waitsForRebuild() && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
		})
		return nil
	})
	f.save("repo-a")
	contracts := f.complete()
	require.Contains(t, contracts, route)
	f.requireRebuilds(2, "the overtaken one and the next")
}

// A rebuild that a save overtook is followed by the next one at once, but not
// without end: the repair moves the inputs too, and repeats that while it
// fails. Here a save overtakes every rebuild, those of the repair as well.
func TestContractBaselinePausesAfterTooManyOvertakenJobs(t *testing.T) {
	f := newReceiptUpgradeFixture(t, "repo-a")
	f.complete()
	f.upgrade("repo-a", "helper.go")
	var saving sync.Mutex
	var route string
	f.duringRebuilds(func() error {
		saving.Lock()
		defer saving.Unlock()
		route = f.save("repo-a")
		return nil
	})
	f.save("repo-a")
	require.Eventually(t, func() bool { return f.rebuilds() >= contractBaselineOvertakenMax }, 30*time.Second, 10*time.Millisecond)
	for range 20 {
		f.request()
		time.Sleep(50 * time.Millisecond)
	}
	require.EqualValues(t, contractBaselineOvertakenMax, f.rebuilds(), "the next one waits a minute")

	f.duringRebuilds(func() error { return nil })
	contracts := f.complete()
	saving.Lock()
	defer saving.Unlock()
	require.Contains(t, contracts, route)
	require.EqualValues(t, contractBaselineOvertakenMax, f.rebuilds(), "the repair went on by itself")
}
