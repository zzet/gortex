package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type currentReceiptParseSpy struct {
	parser.Extractor
	reads  atomic.Int64
	forbid atomic.Bool
	// fail, when set, answers a path with its error instead of parsing it.
	fail atomic.Pointer[func(path string) error]
}

func (s *currentReceiptParseSpy) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	return s.ExtractWithOptions(path, src, parser.ExtractionOptions{})
}

func (s *currentReceiptParseSpy) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	s.reads.Add(1)
	if fail := s.fail.Load(); fail != nil {
		if err := (*fail)(path); err != nil {
			return nil, err
		}
	}
	if s.forbid.Load() {
		return nil, errors.New("current accepted receipt must not be extracted again")
	}
	return parser.Extract(s.Extractor, path, src, opts)
}

func currentReceiptBaselineFixture(t *testing.T, helpers []string) (ContractFollowupCaptureOptions, *currentReceiptParseSpy, *Indexer, *graph.ContractBoundaryReceipt) {
	t.Helper()
	return currentReceiptBaselineFixtureWith(t, helpers, nil)
}

// currentReceiptBaselineFixtureWith also indexes extra files (relative path to
// source) next to routes.go.
func currentReceiptBaselineFixtureWith(t *testing.T, helpers []string, extra map[string]string) (ContractFollowupCaptureOptions, *currentReceiptParseSpy, *Indexer, *graph.ContractBoundaryReceipt) {
	t.Helper()
	ctx := t.Context()
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("fixture")
	opts := parser.NewExtractionOptions(helpers)
	idx.extractionOptions.Store(&opts)
	ext, ok := idx.registry.GetByLanguage("go")
	require.True(t, ok)
	spy := &currentReceiptParseSpy{Extractor: ext}
	idx.registry.Register(spy)
	root := t.TempDir()
	idx.initializeExtractionOptions(root)
	idx.extractionOptions.Store(&opts)
	writeFile(t, filepath.Join(root, "routes.go"), "package fixture\nconst route = \"/reused-current\"\nfunc register(router *Router) { router.GET(route, serve) }\nfunc serve() {}\n")
	for rel, content := range extra {
		writeFile(t, filepath.Join(root, rel), content)
	}
	backend, err := newPrimaryContractCoreStorageBackend(ctx, store, "fixture")
	require.NoError(t, err)
	idx.contractCoreInputs, err = newContractCoreInputJournal(ctx, backend)
	require.NoError(t, err)
	result, err := idx.IndexCtx(ctx, root)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	original, known, err := store.ContractBoundaryReceiptContext(ctx, "fixture", "", "fixture/routes.go")
	require.NoError(t, err)
	require.True(t, known)
	require.True(t, original.Accepted)
	require.True(t, original.Scope.Unknown, "fresh current payload can carry historical unknown discovery scope")
	mi := NewMultiIndexer(store, idx.registry, search.NewNull(), nil, zap.NewNop())
	mi.repos["fixture"] = &RepoMetadata{RepoPrefix: "fixture", RootPath: root}
	mi.indexers["fixture"] = idx
	// A tracked Indexer runs on its MultiIndexer's lane, as SetRepoPrefix
	// attaches it in production; the header repair checks that attachment
	// before each baseline write.
	idx.attachRepositoryMutationCoordinator(mi.repositoryMutationCoordinator("fixture"))
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: "fixture", RootIdentity: root, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(ctx, registration, "accepted-current-source")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	options := ContractFollowupCaptureOptions{Context: ctx, Store: store, Materializer: &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}, MultiIndexer: mi, Registry: idx.registry, Config: idx.config, Logger: zap.NewNop(), Yield: func(ctx context.Context) error { return ctx.Err() }}
	spy.reads.Store(0)
	return options, spy, idx, original
}

func TestContractBaselineReusesCurrentAcceptedReceiptThroughAttachment(t *testing.T) {
	for _, helpers := range [][]string{nil, {" corpEnv ", "corpEnv", "otherEnv"}} {
		name := "default"
		if len(helpers) != 0 {
			name = "parser_options"
		}
		t.Run(name, func(t *testing.T) {
			options, spy, idx, original := currentReceiptBaselineFixture(t, helpers)
			spy.forbid.Store(true)
			require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"), "valid current receipts should not be reparsed")
			require.Zero(t, spy.reads.Load())
			current, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", original.FilePath)
			require.NoError(t, err)
			require.JSONEq(t, string(original.Payload), string(current.Payload), "all local records and public dependencies must survive reuse")
			inputs, err := options.Materializer.CaptureContractInputs(t.Context(), nil, "fixture", "")
			require.NoError(t, err)
			require.True(t, inputs.State.Accepted)
			snapshot, targets, err := NewContractFollowupCapture(options)(t.Context(), nil, inputs, "fixture", "")
			require.NoError(t, err)
			defer snapshot.Release()
			require.Len(t, targets, 1)
			require.Equal(t, "fixture", targets[0].Key.RepoPrefix)
			require.Equal(t, parser.NewExtractionOptions(helpers).TemporalEnvHelpers(), snapshot.RepoExtractionOptions["fixture"].TemporalEnvHelpers())
			policy, err := contractBoundaryPolicy(idx, "go", 0)
			require.NoError(t, err)
			require.Equal(t, policy, snapshot.Files[0].Policy)
			snapshot.Release()
			var admission sync.Mutex
			var jobs sync.WaitGroup
			options.BaselineAdmissionMu, options.BaselineJobs = &admission, &jobs
			coordinator, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{Store: options.Store, Leases: options.Materializer.Leases, Registry: options.Registry, Config: options.Config, Capture: NewContractFollowupSourceCapture(options), Inputs: NewContractPrimaryInputCapture(options.Materializer), ReconcileBaseline: NewContractBaselineReconciler(options), Yield: options.Yield})
			require.NoError(t, err)
			defer coordinator.Close()
			// This test proves receipt reuse through real asynchronous publication,
			// not a latency bound. Wait on its promise with an ordinary hang guard;
			// give the subsequent checked read its own independent hang guard.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			defer func() {
				if t.Failed() {
					t.Logf("receipt attachment actor status: %+v", coordinator.Status(NewContractActor("", []string{"fixture"})))
				}
			}()
			attached := scheduleUntilAttached(t, ctx, coordinator, options.Materializer, []string{"fixture"}, "fixture")
			cancel()
			require.Equal(t, inputs.State, attached.State)
			readCtx, cancelRead := context.WithTimeout(t.Context(), time.Minute)
			defer cancelRead()
			analysis, err := options.Materializer.OpenContractAnalysisForInputs(readCtx, nil, inputs)
			require.NoError(t, err)
			nodes, err := analysis.NodesByKindsContext(readCtx, []graph.NodeKind{graph.KindContract})
			require.NoError(t, err)
			var ids []string
			for _, node := range nodes {
				ids = append(ids, node.ID)
			}
			require.Contains(t, ids, "http::GET::/reused-current")
			require.NoError(t, analysis.Validate(readCtx))
			analysis.Close()
			require.Zero(t, spy.reads.Load(), "worker must use accepted core evidence and the frozen helper policy")
		})
	}
}

func TestContractCaptureWorkerCountChangePublishesAcceptedReceipts(t *testing.T) {
	options, spy, _, original := currentReceiptBaselineFixture(t, nil)
	spy.forbid.Store(true)
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	// A restart can see a different CPU quota without changing source bytes.
	options.Config.Workers++
	inputs, err := options.Materializer.CaptureContractInputs(t.Context(), nil, "fixture", "")
	require.NoError(t, err)
	snapshot, targets, err := NewContractFollowupCapture(options)(t.Context(), nil, inputs, "fixture", "")
	require.NoError(t, err, "worker-count changes must not strand accepted inputs as stale")
	defer snapshot.Release()
	require.Len(t, targets, 1)
	snapshot.Release()
	coordinator, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{
		Store: options.Store, Leases: options.Materializer.Leases, Registry: options.Registry,
		Config: options.Config, Capture: NewContractFollowupSourceCapture(options),
		Inputs: NewContractPrimaryInputCapture(options.Materializer), Yield: options.Yield,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, coordinator.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	attached := scheduleUntilAttached(t, ctx, coordinator, options.Materializer, []string{"fixture"}, "fixture")
	require.Equal(t, inputs.State, attached.State)
	analysis, err := options.Materializer.OpenContractAnalysisForInputs(ctx, nil, attached)
	require.NoError(t, err)
	defer analysis.Close()
	nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
	require.NoError(t, err)
	var ids []string
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	require.Contains(t, ids, "http::GET::/reused-current")
	require.NoError(t, analysis.Validate(ctx))
	current, _, err := options.Store.ContractBoundaryReceiptContext(ctx, "fixture", "", original.FilePath)
	require.NoError(t, err)
	require.JSONEq(t, string(original.Payload), string(current.Payload))
	require.Zero(t, spy.reads.Load(), "accepted receipts must remain reusable without reparsing")
}

func TestContractPolicyUpgradeRepairsAcceptedBaseline(t *testing.T) {
	for _, pendingHeader := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending_%t", pendingHeader), func(t *testing.T) {
			options, spy, _, original := currentReceiptBaselineFixture(t, nil)
			require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
			baseline, err := options.Store.ContractBoundaryReceiptBaselineContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.NotNil(t, baseline)
			if pendingHeader {
				current, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
				require.NoError(t, err)
				pending := current
				pending.InputFingerprint += "-policy"
				pending.Accepted = false
				require.NoError(t, options.Store.BeginContractInputMutationContext(t.Context(), &current, pending, nil))
			}
			// Keep the accepted receipts and baseline, then start the new runtime
			// with a different extraction policy and unchanged source bytes.
			options.Config.HTTPClientAliases = []string{"apiGet"}
			// The existing core indexer can still carry the previous configuration.
			var repair atomic.Pointer[ContractStuckRepair]
			options.SuspectStuck = func(repo string, paths []string) { repair.Load().Suspect(repo, paths) }
			coordinator, err := NewContractAnalysisCoordinator(ContractAnalysisCoordinatorOptions{
				Store: options.Store, Leases: options.Materializer.Leases, Registry: options.Registry,
				Config: options.Config, Capture: NewContractFollowupSourceCapture(options),
				Inputs: NewContractPrimaryInputCapture(options.Materializer), Yield: options.Yield,
			})
			require.NoError(t, err)
			options.MultiIndexer.SetContractCoreRuntime(ContractCoreRuntimeHooks{Published: coordinator.Published})
			runner, err := NewContractStuckRepair(ContractStuckRepairOptions{
				Store: options.Store, MultiIndexer: options.MultiIndexer, Baseline: options,
				Coordinator: coordinator, Period: 50 * time.Millisecond,
			})
			require.NoError(t, err)
			repair.Store(runner)
			t.Cleanup(func() { runner.Close(); require.NoError(t, coordinator.Close()) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			attached := scheduleUntilAttached(t, ctx, coordinator, options.Materializer, []string{"fixture"}, "fixture")
			require.True(t, attached.State.Accepted)
			analysis, err := options.Materializer.OpenContractAnalysisForInputs(ctx, nil, attached)
			require.NoError(t, err)
			defer analysis.Close()
			nodes, err := analysis.NodesByKindsContext(ctx, []graph.NodeKind{graph.KindContract})
			require.NoError(t, err)
			require.NotEmpty(t, nodes)
			current, _, err := options.Store.ContractBoundaryReceiptContext(ctx, "fixture", "", original.FilePath)
			require.NoError(t, err)
			require.True(t, current.Accepted)
			require.NotEqual(t, original.Payload, current.Payload)
			require.Equal(t, original.SourceFingerprint, current.SourceFingerprint)
			require.Positive(t, spy.reads.Load(), "policy upgrades reconstruct only contract receipts from accepted source")
		})
	}
}

func TestContractBaselineRepairStopsWithoutHeader(t *testing.T) {
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	r := &ContractStuckRepair{options: ContractStuckRepairOptions{Store: store, Logger: zap.NewNop()}}
	state := &contractRepoRepair{repo: "fixture", rebuildBaseline: true, pendingKey: "obsolete", headerBackoff: time.Hour, headerRetryAt: time.Now().Add(time.Hour)}
	r.repairHeld(t.Context(), state)
	require.False(t, state.rebuildBaseline, "a removed namespace has no baseline to rebuild")
	require.Empty(t, state.pendingKey)
	require.False(t, state.retry, "a removed namespace must leave the periodic watch")
	require.Zero(t, state.headerBackoff)
	require.Zero(t, state.headerRetryAt)
}

func TestContractBaselineRepairBacksOffAfterFailure(t *testing.T) {
	options, _, _, _ := currentReceiptBaselineFixture(t, nil)
	attempts := 0
	failing := true
	options.Yield = func(context.Context) error {
		if !failing {
			return nil
		}
		attempts++
		return errors.New("injected persistent baseline failure")
	}
	r := &ContractStuckRepair{options: ContractStuckRepairOptions{Store: options.Store, MultiIndexer: options.MultiIndexer, Baseline: options, Logger: zap.NewNop()}, ctx: t.Context(), period: time.Hour}
	current, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, found)
	state := &contractRepoRepair{repo: "fixture", rebuildBaseline: true, pendingKey: current.InputVersion + "\x00" + current.InputFingerprint}
	// One production pass: the held part under the repair's lane, then the
	// header reconstruction after that lane is released.
	admitted := func() {
		t.Helper()
		release, ok := options.MultiIndexer.TryRepositoryMutationLanesFor(OutputEntryContractRepair, []string{"fixture"})
		require.True(t, ok)
		r.runAdmittedPass(state, release)
	}
	pass := func() {
		t.Helper()
		current, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		if state.pendingKey != current.InputVersion+"\x00"+current.InputFingerprint {
			admitted() // Observe the failed reconcile's new key.
		}
		state.pendingSince = time.Now().Add(-2 * r.period)
		admitted()
	}
	pass()
	require.Equal(t, 1, attempts)
	require.True(t, state.retry, "a failed baseline must remain repairable")
	pass()
	require.Equal(t, 1, attempts, "repeated repair passes must respect the failure backoff")
	for i, periods := range []int{1, 2, 4, 8, 16, 16} {
		if i > 0 {
			state.headerRetryAt = time.Now().Add(-time.Second)
			pass()
		}
		require.Equal(t, i+1, attempts)
		require.Equal(t, time.Duration(periods)*r.period, state.headerBackoff)
		require.InDelta(t, float64(state.headerBackoff), float64(time.Until(state.headerRetryAt)), float64(time.Minute))
		pass()
		require.Equal(t, i+1, attempts, "even a newly pending header must respect the delay")
	}
	failing = false
	state.headerRetryAt = time.Now().Add(-time.Second)
	pass()
	current, found, err = options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, found && current.Accepted, "a later successful retry must accept the baseline")
	require.False(t, state.retry)
	require.False(t, state.rebuildBaseline)
	require.Zero(t, state.headerBackoff)
	require.Zero(t, state.headerRetryAt)
}

func TestContractBaselineCurrentReceiptRefusesUnprovedEnvelope(t *testing.T) {
	options, _, idx, original := currentReceiptBaselineFixture(t, nil)
	snapshot, err := captureAcceptedContractFiles(t.Context(), options, nil, []string{"fixture"})
	require.NoError(t, err)
	defer snapshot.Release()
	file := snapshot.Files[0]
	accepted, err := snapshot.ReadAccepted(t.Context(), file)
	require.NoError(t, err)
	for _, mode := range []string{"missing", "pending_previous", "deleted", "repo", "checkout", "path", "version", "fingerprint", "source", "payload_version", "payload_source", "language", "policy", "parser_options", "unknown_envelope", "record_proof", "memberships"} {
		t.Run(mode, func(t *testing.T) {
			encoded, err := json.Marshal(original)
			require.NoError(t, err)
			var row *graph.ContractBoundaryReceipt
			require.NoError(t, json.Unmarshal(encoded, &row))
			var payload contractBoundaryReceipt
			require.NoError(t, json.Unmarshal(row.Payload, &payload))
			switch mode {
			case "missing":
				row = nil
			case "pending_previous":
				row.Accepted = false
				row.Previous = original
			case "deleted":
				row.Deleted = true
			case "repo":
				row.RepoPrefix = "other"
			case "checkout":
				row.CheckoutID = "other"
			case "path":
				row.FilePath = "fixture/other.go"
			case "version":
				row.Version = "old"
			case "fingerprint":
				row.Fingerprint = "wrong"
			case "source":
				row.SourceFingerprint = "old"
			case "payload_version":
				payload.Version = "old"
			case "payload_source":
				payload.Source = "old"
			case "language":
				payload.Language = "python"
			case "policy":
				payload.Policy = "old"
			case "parser_options":
				opts := parser.NewExtractionOptions([]string{"corpEnv"})
				idx.extractionOptions.Store(&opts)
				defer func() { opts := parser.ExtractionOptions{}; idx.extractionOptions.Store(&opts) }()
			case "unknown_envelope":
				payload = contractBoundaryReceipt{Version: contractBoundaryReceiptVersion, FilePath: file.Path}
				row.Scope.Unknown = true
			case "record_proof":
				payload.Records.Full = ""
			case "memberships":
				row.LookupKeys = []string{"extra"}
			}
			if row != nil && (mode == "payload_version" || mode == "payload_source" || mode == "language" || mode == "policy" || mode == "unknown_envelope" || mode == "record_proof") {
				row.Payload, err = json.Marshal(payload)
				require.NoError(t, err)
				row.Fingerprint = contractInputHash(row.Payload)
			}
			_, reused := reuseContractBaselineCurrentReceipt(idx, file, accepted, row)
			require.False(t, reused)
		})
	}
	receipt, reused := reuseContractBaselineCurrentReceipt(idx, file, accepted, original)
	require.True(t, reused, "valid current historical Unknown scope is not an uncertainty envelope")
	var want contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(original.Payload, &want))
	require.Equal(t, want, receipt)
	changed := accepted
	changed.Bytes = append(append([]byte(nil), accepted.Bytes...), '\n')
	_, reused = reuseContractBaselineCurrentReceipt(idx, file, changed, original)
	require.False(t, reused, "unchanged envelope cannot certify changed accepted bytes")
}

func TestContractBaselineCurrentReceiptFallbackReconstructsAcceptedFacts(t *testing.T) {
	for _, mode := range []string{"pending_previous", "policy", "parser_options", "unknown_envelope", "corrupt_hash"} {
		t.Run(mode, func(t *testing.T) {
			options, spy, idx, original := currentReceiptBaselineFixture(t, nil)
			row := *original
			row.Accepted = false
			var payload contractBoundaryReceipt
			require.NoError(t, json.Unmarshal(row.Payload, &payload))
			switch mode {
			case "pending_previous":
				row.Accepted = false
				row.Previous = original
			case "policy":
				payload.Policy = "old-policy"
			case "parser_options":
				opts := parser.NewExtractionOptions([]string{"corpEnv"})
				idx.extractionOptions.Store(&opts)
			case "unknown_envelope":
				payload = contractBoundaryReceipt{Version: contractBoundaryReceiptVersion, FilePath: row.FilePath}
				row.Scope.Unknown = true
			case "corrupt_hash":
				row.Fingerprint = "wrong"
			}
			if mode == "policy" || mode == "unknown_envelope" {
				var err error
				row.Payload, err = json.Marshal(payload)
				require.NoError(t, err)
				row.Fingerprint = contractInputHash(row.Payload)
			}
			require.NoError(t, options.Store.SetContractBoundaryReceiptsContext(t.Context(), []graph.ContractBoundaryReceipt{row}))
			if mode != "pending_previous" {
				require.NoError(t, options.Store.AcceptContractBoundaryReceiptsContext(t.Context(), []graph.ContractBoundaryReceipt{row}))
			}
			require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
			require.EqualValues(t, 1, spy.reads.Load(), "unproved current must fall back to one actual accepted extraction")
			repaired, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", row.FilePath)
			require.NoError(t, err)
			require.True(t, repaired.Accepted)
			var got contractBoundaryReceipt
			require.NoError(t, json.Unmarshal(repaired.Payload, &got))
			policy, err := contractBoundaryPolicy(idx, "go", 0)
			require.NoError(t, err)
			require.Equal(t, policy, got.Policy)
			var want contractBoundaryReceipt
			require.NoError(t, json.Unmarshal(original.Payload, &want))
			want.Policy = got.Policy
			require.Equal(t, want, got, "fallback preserves all accepted local and public dependency facts")
		})
	}
}

// The baseline fences on its pending input state, not on a raw-source pin or a
// whole-inventory comparison: cancellation and a key-moving input write
// refuse it; a concurrent receipt rewrite of a file it read is skipped and
// kept as it stands; census metadata and raw-source movement do not refuse it.
func TestContractBaselineCurrentReceiptRetainsCancellationAndCensusCAS(t *testing.T) {
	for _, mode := range []string{"canceled", "receipt_changed", "census_changed", "source_changed", "key_moved"} {
		t.Run(mode, func(t *testing.T) {
			options, spy, _, original := currentReceiptBaselineFixture(t, nil)
			spy.forbid.Store(true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			changed := false
			options.Yield = func(ctx context.Context) error {
				if !changed {
					changed = true
					switch mode {
					case "canceled":
						cancel()
					case "receipt_changed":
						row := *original
						row.Accepted = false
						row.Scope.Causes = []string{"newer-receipt"}
						if err := options.Store.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}); err != nil {
							return err
						}
						if err := options.Store.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}); err != nil {
							return err
						}
					case "census_changed":
						rows, err := options.Store.FileMetasByPaths("fixture", []string{original.FilePath})
						if err != nil {
							return err
						}
						row, exists := rows[original.FilePath]
						require.True(t, exists)
						row.Size++
						if err := options.Store.SetFileMetas("fixture", []graph.FileMetaRow{row}); err != nil {
							return err
						}
					case "source_changed":
						lease, err := options.Materializer.Leases.AcquireBaseCorpusMutation(ctx, "fixture", options.MultiIndexer.repoRootPath("fixture"))
						if err != nil {
							return err
						}
						err = lease.Complete("newer-accepted-source")
						lease.Release()
						if err != nil {
							return err
						}
					case "key_moved":
						current, found, err := options.Store.ContractInputStateContext(ctx, "fixture", "")
						if err != nil {
							return err
						}
						require.True(t, found)
						next := current
						next.InputFingerprint = contractInputHash([]byte("concurrent-boundary-save"))
						if err := options.Store.BeginContractInputMutationContext(ctx, &current, next, nil); err != nil {
							return err
						}
					}
				}
				return ctx.Err()
			}
			err := reconcilePrimaryContractBaseline(ctx, options, "fixture")
			require.True(t, changed)
			require.Zero(t, spy.reads.Load())
			baseline, baselineErr := options.Store.ContractBoundaryReceiptBaselineContext(t.Context(), "fixture", "")
			require.NoError(t, baselineErr)
			switch mode {
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, baseline, "reuse must never bypass cancellation")
			case "key_moved":
				require.ErrorIs(t, err, graph.ErrContractProjectionStale, "a key-moving save supersedes the baseline")
				require.Nil(t, baseline, "a superseded baseline certifies nothing")
			default:
				require.NoError(t, err)
				require.NotNil(t, baseline)
				state, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
				require.NoError(t, err)
				require.True(t, found)
				require.True(t, state.Accepted)
			}
			if mode == "receipt_changed" {
				kept, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", original.FilePath)
				require.NoError(t, err)
				require.Equal(t, []string{"newer-receipt"}, kept.Scope.Causes, "the concurrently rewritten row is skipped and kept as it stands")
			}
		})
	}
}

func TestContractBaselineCurrentProjectionReceiptRequiresCurrentRecognition(t *testing.T) {
	idx := newTestIndexer(graph.New())
	idx.SetRepoPrefix("fixture")
	idx.registry.Register(languages.NewCExtractor())
	t.Cleanup(idx.Close)
	file := ContractFollowupFile{RepoPrefix: "fixture", Path: "fixture/src/parser.c", Language: "c"}
	src := generatedParserTestSource("\nTS_PUBLIC const TSLanguage *tree_sitter_demo(void) { return &language; }\n")
	result, recognized := generatedTreeSitterParserProjection("src/parser.c", "c", src)
	require.True(t, recognized)
	receipt, err := idx.collectContractBoundaryReceipt(t.Context(), file.Path, file.Language, src, result)
	require.NoError(t, err)
	row, err := contractCoreStoredReceipt("fixture", "", contractCoreInputChange{FilePath: file.Path, Current: &receipt, SourceFingerprint: contractInputHash(src)})
	require.NoError(t, err)
	row.Accepted = true
	accepted := ContractAcceptedSource{Bytes: src, SourceFingerprint: row.SourceFingerprint}
	got, reused := reuseContractBaselineCurrentReceipt(idx, file, accepted, &row)
	require.True(t, reused)
	var stored contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(row.Payload, &stored))
	require.Equal(t, stored, got, "reuse preserves the entire durable payload, including omitted empty maps")
	idx.config.IndexGeneratedParsers = true
	_, reused = reuseContractBaselineCurrentReceipt(idx, file, accepted, &row)
	require.False(t, reused, "full-parser opt-in cannot reuse a projection policy")
	idx.config.IndexGeneratedParsers = false
	malformed := []byte("int ordinary_c_source(void) { return 1; }\n")
	receipt.Source = contractInputHash(malformed)
	row, err = contractCoreStoredReceipt("fixture", "", contractCoreInputChange{FilePath: file.Path, Current: &receipt, SourceFingerprint: receipt.Source})
	require.NoError(t, err)
	row.Accepted = true
	_, reused = reuseContractBaselineCurrentReceipt(idx, file, ContractAcceptedSource{Bytes: malformed, SourceFingerprint: receipt.Source}, &row)
	require.False(t, reused, "even internally matching source envelopes need the current strict projection recognizer")
}

func TestContractReceiptPolicyIncludesNormalizedFrozenParserOptions(t *testing.T) {
	idx := newTestIndexer(graph.New())
	t.Cleanup(idx.Close)
	defaultPolicy, err := contractBoundaryPolicy(idx, "go", 0)
	require.NoError(t, err)
	opts := parser.NewExtractionOptions([]string{" corpEnv ", "corpEnv", "otherEnv"})
	idx.extractionOptions.Store(&opts)
	configured, err := contractBoundaryPolicy(idx, "go", 0)
	require.NoError(t, err)
	require.NotEqual(t, defaultPolicy, configured, "old helper-agnostic policies cannot certify a configured parser")
	opts = parser.NewExtractionOptions([]string{"otherEnv", "corpEnv"})
	idx.extractionOptions.Store(&opts)
	normalized, err := contractBoundaryPolicy(idx, "go", 0)
	require.NoError(t, err)
	require.Equal(t, configured, normalized)
	opts = parser.NewExtractionOptions([]string{"differentEnv"})
	idx.extractionOptions.Store(&opts)
	changed, err := contractBoundaryPolicy(idx, "go", 0)
	require.NoError(t, err)
	require.NotEqual(t, configured, changed)
	opts = parser.ExtractionOptions{}
	idx.extractionOptions.Store(&opts)
	restored, err := contractBoundaryPolicy(idx, "go", 0)
	require.NoError(t, err)
	require.Equal(t, defaultPolicy, restored)
}

// slowBaselineFixture indexes routes.go and slow.go, accepts their baseline,
// then changes the extraction policy so the next baseline must reparse both
// files from accepted source.
func slowBaselineFixture(t *testing.T) (ContractFollowupCaptureOptions, *currentReceiptParseSpy, *graph.ContractBoundaryReceipt) {
	t.Helper()
	options, spy, _, original := currentReceiptBaselineFixtureWith(t, nil, map[string]string{"slow.go": "package fixture\nfunc slow() {}\n"})
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	options.Config.HTTPClientAliases = []string{"apiGet"}
	options.rebuildBaseline = true
	spy.reads.Store(0)
	return options, spy, original
}

// failSlowParse makes the spy answer slow.go with the parser's own timeout
// error after running hook, and counts those parses.
func failSlowParse(spy *currentReceiptParseSpy, hook func()) *atomic.Int64 {
	var reads atomic.Int64
	fail := func(path string) error {
		if filepath.Base(path) != "slow.go" {
			return nil
		}
		reads.Add(1)
		if hook != nil {
			hook()
		}
		return fmt.Errorf("tree-sitter parse: %w", context.DeadlineExceeded)
	}
	spy.fail.Store(&fail)
	return &reads
}

// A file whose parse hits the parser's own timeout while the caller's context
// is live is excluded as a failure envelope; the other files are rebuilt and
// the header is accepted instead of the whole baseline failing.
func TestContractBaselineExcludesFileWithParserTimeout(t *testing.T) {
	options, spy, original := slowBaselineFixture(t)
	slowReads := failSlowParse(spy, nil)
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.EqualValues(t, 1, slowReads.Load())
	state, found, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, state.Accepted, "one slow file must not hold the namespace header pending")
	slow, known, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/slow.go")
	require.NoError(t, err)
	require.True(t, known)
	require.True(t, slow.Accepted)
	require.True(t, contractReceiptIsFailureEnvelope(slow), "the timed-out file is excluded as a failure envelope")
	routes, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", original.FilePath)
	require.NoError(t, err)
	require.True(t, routes.Accepted)
	require.False(t, contractReceiptIsFailureEnvelope(routes))
	var before, after contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(original.Payload, &before))
	require.NoError(t, json.Unmarshal(routes.Payload, &after))
	require.NotEqual(t, before.Policy, after.Policy, "the other file carries the new policy")
	require.Contains(t, slow.Scope.Causes, contractFileParseTimeout, "a timeout envelope says so")
	// Without a rebuild trigger the accepted baseline stands and nothing is
	// parsed again; only a later reconstruction retries the timed-out file.
	options.rebuildBaseline = false
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.EqualValues(t, 1, slowReads.Load(), "an accepted envelope is not parsed again")
	state, _, err = options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, state.Accepted)
}

// The parser's timeout is only a content failure while the caller's context
// is live: a caller cancellation or deadline still aborts the baseline with
// the context's error and excludes nothing.
func TestContractBaselineParserTimeoutKeepsCallerCancellation(t *testing.T) {
	for _, mode := range []string{"canceled", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			options, spy, _ := slowBaselineFixture(t)
			// Both modes end the caller's context from inside the slow
			// file's parse, so setup time cannot end it earlier.
			var ctx context.Context
			var end func()
			want := context.Canceled
			if mode == "deadline" {
				expiring := newExpiringContext(t.Context())
				ctx, end, want = expiring, expiring.expire, context.DeadlineExceeded
			} else {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(t.Context())
				defer cancel()
				end = cancel
			}
			slowReads := failSlowParse(spy, end)
			err := reconcilePrimaryContractBaseline(ctx, options, "fixture")
			require.EqualValues(t, 1, slowReads.Load(), "the slow file's parse was reached")
			require.ErrorIs(t, err, want)
			require.Equal(t, ctx.Err(), err, "the caller's own context error is returned")
			slow, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/slow.go")
			require.NoError(t, err)
			require.False(t, contractReceiptIsFailureEnvelope(slow))
			state, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.False(t, state.Accepted)
		})
	}
}

// expiringContext reports a deadline once expire is called, so a test can end
// the caller's context at an exact point instead of after a wall-clock delay.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringContext(parent context.Context) *expiringContext {
	return &expiringContext{Context: parent, done: make(chan struct{})}
}

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *expiringContext) expire() { c.once.Do(func() { close(c.done) }) }

// A failure that is not the file's content still aborts the baseline, and the
// error names the file so the repair log shows which one.
func TestContractBaselineNonContentFailureNamesFile(t *testing.T) {
	options, spy, _ := slowBaselineFixture(t)
	fail := func(path string) error {
		if filepath.Base(path) == "slow.go" {
			panic("injected extractor panic")
		}
		return nil
	}
	spy.fail.Store(&fail)
	err := reconcilePrimaryContractBaseline(t.Context(), options, "fixture")
	require.Error(t, err)
	require.Contains(t, err.Error(), "fixture/slow.go")
	var panicked *extractorPanicError
	require.ErrorAs(t, err, &panicked, "the wrapped cause stays reachable")
	slow, _, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/slow.go")
	require.NoError(t, err)
	require.False(t, contractReceiptIsFailureEnvelope(slow))
	state, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.False(t, state.Accepted)
}

// slowEnvelope reads slow.go's stored receipt.
func slowEnvelope(t *testing.T, options ContractFollowupCaptureOptions) *graph.ContractBoundaryReceipt {
	t.Helper()
	slow, known, err := options.Store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/slow.go")
	require.NoError(t, err)
	require.True(t, known)
	require.True(t, slow.Accepted)
	return slow
}

// A timeout depends on load, not on the file's bytes, so a later baseline
// rebuild parses the file again and replaces its envelope with a real receipt.
func TestContractBaselineRebuildRetriesTimedOutEnvelope(t *testing.T) {
	options, spy, _ := slowBaselineFixture(t)
	slowReads := failSlowParse(spy, nil)
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.EqualValues(t, 1, slowReads.Load())
	slow := slowEnvelope(t, options)
	require.True(t, contractReceiptIsFailureEnvelope(slow))
	require.Contains(t, slow.Scope.Causes, contractFileParseTimeout)
	spy.fail.Store(nil)
	spy.reads.Store(0)
	options.rebuildBaseline = true
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.Positive(t, spy.reads.Load(), "the rebuild parses the timed-out file again")
	slow = slowEnvelope(t, options)
	require.False(t, contractReceiptIsFailureEnvelope(slow), "a parse that now succeeds replaces the envelope")
	var receipt contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(slow.Payload, &receipt))
	require.Equal(t, slow.SourceFingerprint, receipt.Source)
	state, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, state.Accepted)
}

// An envelope for a content failure that is not a timeout stays on a rebuild:
// the same bytes would fail the same way.
func TestContractBaselineRebuildKeepsContentEnvelope(t *testing.T) {
	options, spy, _ := slowBaselineFixture(t)
	var slowReads atomic.Int64
	fail := func(path string) error {
		if filepath.Base(path) != "slow.go" {
			return nil
		}
		slowReads.Add(1)
		return errors.New("unparseable bytes")
	}
	spy.fail.Store(&fail)
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.EqualValues(t, 1, slowReads.Load())
	slow := slowEnvelope(t, options)
	require.True(t, contractReceiptIsFailureEnvelope(slow))
	require.NotContains(t, slow.Scope.Causes, contractFileParseTimeout)
	options.rebuildBaseline = true
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.EqualValues(t, 1, slowReads.Load(), "a content envelope is not parsed again on a rebuild")
	require.True(t, contractReceiptIsFailureEnvelope(slowEnvelope(t, options)))
}

// The configured per-file extraction budget is a timeout too: with the
// caller's context live the file is excluded and tagged as a timeout.
func TestContractBaselineExcludesFileOverExtractBudget(t *testing.T) {
	options, spy, _ := slowBaselineFixture(t)
	options.Config.MaxExtractMillis = 200
	var slowReads atomic.Int64
	fail := func(path string) error {
		if filepath.Base(path) == "slow.go" {
			slowReads.Add(1)
			time.Sleep(800 * time.Millisecond)
		}
		return nil
	}
	spy.fail.Store(&fail)
	require.NoError(t, reconcilePrimaryContractBaseline(t.Context(), options, "fixture"))
	require.EqualValues(t, 1, slowReads.Load())
	slow := slowEnvelope(t, options)
	require.True(t, contractReceiptIsFailureEnvelope(slow))
	require.Contains(t, slow.Scope.Causes, contractFileParseTimeout)
	state, _, err := options.Store.ContractInputStateContext(t.Context(), "fixture", "")
	require.NoError(t, err)
	require.True(t, state.Accepted)
}

func TestContractBaselineEnvelopeEligible(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	budget := &extractBudgetError{budgetMS: 10, path: "slow.go"}
	for _, tc := range []struct {
		name          string
		ctx           context.Context
		err           error
		want, timeout bool
	}{
		{"nil", t.Context(), nil, false, false},
		{"plain", t.Context(), errors.New("boom"), false, false},
		{"content", t.Context(), contractContentFailure(errors.New("bad bytes")), true, false},
		{"content_parser_deadline", t.Context(), contractContentFailure(fmt.Errorf("parse: %w", context.DeadlineExceeded)), true, true},
		{"extract_budget", t.Context(), budget, true, true},
		{"content_version_changed", t.Context(), contractContentFailure(errFileVersionChanged), false, false},
		{"content_not_exist", t.Context(), contractContentFailure(fmt.Errorf("read: %w", fs.ErrNotExist)), false, false},
		{"content_journal_write", t.Context(), contractContentFailure(errContractJournalWrite), false, false},
		{"content_internal_canceled", t.Context(), contractContentFailure(fmt.Errorf("extract: %w", context.Canceled)), false, false},
		{"bare_deadline", t.Context(), context.DeadlineExceeded, false, false},
		{"caller_canceled", canceled, contractContentFailure(errors.New("bad bytes")), false, false},
		{"caller_canceled_budget", canceled, budget, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eligible, timeout := contractBaselineEnvelopeEligible(tc.ctx, tc.err)
			require.Equal(t, tc.want, eligible)
			require.Equal(t, tc.timeout, timeout)
		})
	}
}

func TestContractBaselineFileErrorPrefixOnce(t *testing.T) {
	idx := &Indexer{registry: parser.NewRegistry()}
	file := ContractFollowupFile{RepoPrefix: "fixture", Path: "fixture/a.unknown", Language: "unknown"}
	_, err := collectContractBaselineAcceptedReceipt(t.Context(), idx, file, ContractAcceptedSource{})
	require.Error(t, err)
	err = contractBaselineFileFailure(t.Context(), file.Path, err)
	require.Equal(t, 1, strings.Count(err.Error(), "contract baseline:"), err.Error())
	require.Equal(t, 1, strings.Count(err.Error(), file.Path), err.Error())
}

// Warm-upgrade regression: before restricting non-Go by-name handler matches to
// callables, an accepted v2 receipt could retain a spanned non-callable node
// (such as a JS class referenced inside an Express handler trail) in
// HandlerInputs. The upgraded runtime must refuse to reuse that receipt and
// reconstruct a clean current-version baseline without the rejected entry.
func TestContractBaselineWarmUpgradeRejectsPreCallableFilterReceipt(t *testing.T) {
	ctx := t.Context()
	const (
		relPath       = "routes.js"
		graphPath     = "fixture/routes.js"
		handlerNodeID = "fixture/routes.js::express-handler@5"
		classNodeID   = "fixture/routes.js::Payload"
	)
	const source = `import { Router } from "express";
class Payload {}
export function makeRouter() {
  const router = Router();
  router.get("/demo", async (_req, res) => {
    res.json(new Payload());
  });
  return router;
}
`
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("fixture")
	jsExt, ok := idx.registry.GetByLanguage("javascript")
	require.True(t, ok)
	spy := &currentReceiptParseSpy{Extractor: jsExt}
	idx.registry.Register(spy)

	// Confirm the fixture emits a spanned non-callable Payload node that the
	// pre-change by-name non-Go filter would have accepted into HandlerInputs.
	parsed, err := jsExt.Extract(relPath, []byte(source))
	require.NoError(t, err)
	if parsed.Tree != nil {
		defer parsed.Tree.Release()
	}
	var payloadNode *graph.Node
	for _, node := range parsed.Nodes {
		if node != nil && node.Name == "Payload" && node.Kind != graph.KindFunction && node.Kind != graph.KindMethod && node.StartLine > 0 && node.EndLine >= node.StartLine {
			payloadNode = node
			break
		}
	}
	require.NotNil(t, payloadNode, "fixture must emit a spanned non-callable Payload node")
	lines := strings.Split(source, "\n")
	payloadDigest, err := contractBoundaryHandlerInputs("javascript", nil, payloadNode, lines)
	require.NoError(t, err)

	root := t.TempDir()
	idx.initializeExtractionOptions(root)
	writeFile(t, filepath.Join(root, relPath), source)
	backend, err := newPrimaryContractCoreStorageBackend(ctx, store, "fixture")
	require.NoError(t, err)
	idx.contractCoreInputs, err = newContractCoreInputJournal(ctx, backend)
	require.NoError(t, err)
	result, err := idx.IndexCtx(ctx, root)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)

	mi := NewMultiIndexer(store, idx.registry, search.NewNull(), nil, zap.NewNop())
	mi.repos["fixture"] = &RepoMetadata{RepoPrefix: "fixture", RootPath: root}
	mi.indexers["fixture"] = idx
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: "fixture", RootIdentity: root, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(ctx, registration, "accepted-warm-upgrade-source")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))

	var admission sync.Mutex
	var jobs sync.WaitGroup
	options := ContractFollowupCaptureOptions{
		Context:             ctx,
		Store:               store,
		Materializer:        &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases},
		MultiIndexer:        mi,
		Registry:            idx.registry,
		Config:              idx.config,
		Logger:              zap.NewNop(),
		BaselineAdmissionMu: &admission,
		BaselineJobs:        &jobs,
		Yield:               func(ctx context.Context) error { return ctx.Err() },
	}
	require.NoError(t, reconcilePrimaryContractBaseline(ctx, options, "fixture"))

	original, known, err := store.ContractBoundaryReceiptContext(ctx, "fixture", "", graphPath)
	require.NoError(t, err)
	require.True(t, known && original != nil && original.Accepted)
	var currentReceipt contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(original.Payload, &currentReceipt))
	require.NotEmpty(t, currentReceipt.HandlerInputs[handlerNodeID])
	require.NotContains(t, currentReceipt.HandlerInputs, classNodeID)
	require.Contains(t, currentReceipt.LookupKeys, contractBoundaryLookupKey("fixture", "symbol_name", "Payload"),
		"route handler trail must reference Payload so pre-change v2 would have matched it by name")

	baseline, err := store.ContractBoundaryReceiptBaselineContext(ctx, "fixture", "")
	require.NoError(t, err)
	require.NotNil(t, baseline)

	// Rewind the durable store to the exact accepted v2 state written before
	// the callable filter change, retaining the non-callable Payload entry in
	// HandlerInputs with unchanged source bytes and matching policy.
	legacyReceipt := currentReceipt
	legacyReceipt.Version = "contract-boundary-v2"
	legacyReceipt.HandlerInputs = make(map[string]string, len(currentReceipt.HandlerInputs)+1)
	for k, v := range currentReceipt.HandlerInputs {
		legacyReceipt.HandlerInputs[k] = v
	}
	legacyReceipt.HandlerInputs[classNodeID] = payloadDigest
	legacyPayload, err := json.Marshal(legacyReceipt)
	require.NoError(t, err)
	legacyRow := *original
	legacyRow.Version = "contract-boundary-v2"
	legacyRow.Payload = legacyPayload
	legacyRow.Fingerprint = contractInputHash(legacyPayload)
	legacyRow.Accepted = false
	require.NoError(t, store.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{legacyRow}))
	require.NoError(t, store.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{legacyRow}))
	require.NoError(t, store.SetContractBoundaryReceiptBaselineContext(ctx, graph.ContractBoundaryReceiptBaseline{
		RepoPrefix:  "fixture",
		Version:     "contract-boundary-v2",
		Fingerprint: baseline.Fingerprint,
	}))

	diff := diffContractBoundaryReceipts(&legacyReceipt, &currentReceipt)
	require.True(t, diff.Scope.Unknown, "v2 receipt must not diff cleanly against current receipt version")
	require.Contains(t, diff.Scope.Causes, "legacy_inputs_unknown")

	snapshot, err := captureAcceptedContractFiles(ctx, options, nil, []string{"fixture"})
	require.NoError(t, err)
	defer snapshot.Release()
	require.Len(t, snapshot.Files, 1)
	file := snapshot.Files[0]
	accepted, err := snapshot.ReadAccepted(ctx, file)
	require.NoError(t, err)
	storedLegacy, known, err := store.ContractBoundaryReceiptContext(ctx, "fixture", "", graphPath)
	require.NoError(t, err)
	require.True(t, known && storedLegacy != nil && storedLegacy.Accepted)

	// Direct reuse attempt must reject the pre-change accepted receipt.
	_, reused := reuseContractBaselineCurrentReceipt(idx, file, accepted, storedLegacy)
	require.False(t, reused, "warm upgrade must refuse to reuse a pre-change v2 receipt")

	// Baseline reconciliation must admit and rebuild the v2 baseline, re-parsing
	// routes.js from accepted source and dropping the non-callable handler input.
	spy.reads.Store(0)
	reconcile := NewContractBaselineReconciler(options)
	admitted, err := reconcile(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.True(t, admitted, "warm upgrade must admit baseline reconstruction for an older receipt version")
	jobs.Wait()
	require.EqualValues(t, 1, spy.reads.Load(), "warm upgrade must re-extract routes.js instead of reusing the v2 receipt")

	repaired, known, err := store.ContractBoundaryReceiptContext(ctx, "fixture", "", graphPath)
	require.NoError(t, err)
	require.True(t, known && repaired != nil && repaired.Accepted)
	require.Equal(t, contractBoundaryReceiptVersion, repaired.Version)
	require.Equal(t, original.SourceFingerprint, repaired.SourceFingerprint)
	var rebuilt contractBoundaryReceipt
	require.NoError(t, json.Unmarshal(repaired.Payload, &rebuilt))
	require.Equal(t, contractBoundaryReceiptVersion, rebuilt.Version)
	require.NotEmpty(t, rebuilt.HandlerInputs[handlerNodeID])
	require.NotContains(t, rebuilt.HandlerInputs, classNodeID, "rebuilt receipt must drop non-callable handler inputs rejected by the new filter")

	upgradedBaseline, err := store.ContractBoundaryReceiptBaselineContext(ctx, "fixture", "")
	require.NoError(t, err)
	require.NotNil(t, upgradedBaseline)
	require.Equal(t, contractBoundaryReceiptVersion, upgradedBaseline.Version)

	// Once upgraded, the rebuilt current-version receipt is reusable without reparsing.
	spy.reads.Store(0)
	spy.forbid.Store(true)
	got, reused := reuseContractBaselineCurrentReceipt(idx, file, accepted, repaired)
	require.True(t, reused)
	require.Equal(t, rebuilt, got)
	admitted, err = reconcile(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.False(t, admitted)
	inputs, err := options.Materializer.CaptureContractInputs(ctx, nil, "fixture", "")
	require.NoError(t, err)
	require.True(t, inputs.State.Accepted)
	captured, targets, err := NewContractFollowupCapture(options)(ctx, nil, inputs, "fixture", "")
	require.NoError(t, err)
	defer captured.Release()
	require.Len(t, targets, 1)
	require.Len(t, captured.Files, 1)
	require.Equal(t, repaired.SourceFingerprint, captured.Files[0].SourceFingerprint)
	require.Zero(t, spy.reads.Load())
}
