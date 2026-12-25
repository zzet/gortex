package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
	"go.uber.org/zap"
)

// NewContractBaselineReconciler admits bounded contract-only reconstruction of
// accepted primary sources. Legacy sealed positive payloads require the existing
// core rebuild path; this constructor never edits their immutable rows. It
// answers whether a job for the repository runs or waits. It does not when the
// baseline is current, or when another job would end as the last one did.
func NewContractBaselineReconciler(options ContractFollowupCaptureOptions) func(context.Context, *graphview.RepoView, string, string) (bool, error) {
	var jobsMu sync.Mutex
	jobs := make(map[string]bool)
	// holds says, by repository, why its last job did not complete the
	// baseline. Another job is refused while that stands, so a consumer that
	// asks again after every job does not order the same one forever.
	holds := make(map[string]contractBaselineHold)
	slots := make(chan struct{}, 2)
	return func(ctx context.Context, view *graphview.RepoView, repo, checkout string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if options.Context == nil || options.BaselineAdmissionMu == nil || options.BaselineJobs == nil || options.Store == nil || options.Materializer == nil || options.Materializer.Leases == nil || options.MultiIndexer == nil || options.Yield == nil {
			return false, fmt.Errorf("contract baseline: incomplete runtime owner")
		}
		if view != nil || checkout != "" {
			return false, nil
		}
		options.BaselineAdmissionMu.Lock()
		defer options.BaselineAdmissionMu.Unlock()
		if err := options.Context.Err(); err != nil {
			return false, err
		}
		jobsMu.Lock()
		running, last := jobs[repo], holds[repo]
		jobsMu.Unlock()
		if running {
			countContractBaseline(viewmetrics.ContractBaselineCoalesced)
			return true, nil
		}
		// No job of this repository runs, and none starts during this
		// admission: the reads below see what the last one left.
		if last.stands(ctx, options, repo) {
			countContractBaseline(viewmetrics.ContractBaselineRefused)
			return false, nil
		}
		// No raw-source pin gates admission: a never-mutated or interrupted
		// owner has no accepted witness, and refusing on that kept a cold
		// store's consumers waiting on a producer that never started. The job
		// runs its census and every write under the repository lanes and
		// fences on the pending input state instead.
		live := options.Store.AtGeneration(0)
		baseline, err := live.ContractBoundaryReceiptBaselineContext(ctx, repo, "")
		if err != nil {
			return false, err
		}
		if baseline != nil && baseline.Version == contractBoundaryReceiptVersion {
			countContractBaseline(viewmetrics.ContractBaselineCurrent)
			return false, nil
		}
		before, _, err := live.ContractInputStateContext(ctx, repo, "")
		if err != nil {
			return false, err
		}
		jobsMu.Lock()
		jobs[repo] = true
		jobsMu.Unlock()
		started := false
		select {
		case slots <- struct{}{}:
			started = true
			countContractBaseline(viewmetrics.ContractBaselineAdmitted)
		default:
			// The job waits for a slot: the jobs that hold them announce their
			// own repositories only, so a consumer of this one would wait for
			// an announcement nobody owes it.
			countContractBaseline(viewmetrics.ContractBaselineSaturated)
		}
		lease := options.Materializer.Leases.Acquire(0)
		options.BaselineJobs.Add(1)
		go func() {
			defer options.BaselineJobs.Done()
			// Admission capacity must be available before waking a consumer
			// that may need to repair another namespace in the same cohort.
			defer func() {
				if hooks := options.MultiIndexer.contractCoreRuntime.Load(); hooks != nil && hooks.Published != nil {
					hooks.Published(options.Context, repo, "")
				}
			}()
			defer lease.Release()
			failure := errContractBaselineUnfinished // stays when the rebuild panics
			defer func() {
				hold := contractBaselineHoldAfter(options, repo, before, last, failure)
				jobsMu.Lock()
				defer jobsMu.Unlock()
				delete(jobs, repo)
				holds[repo] = hold
			}()
			if !started {
				select {
				case slots <- struct{}{}:
				case <-options.Context.Done():
					return
				}
			}
			defer func() { <-slots }()
			// A panicking job still releases its slot, lease and waiters above.
			defer func() {
				if recovered := recover(); recovered != nil {
					countContractBaseline(viewmetrics.ContractBaselinePanic)
					if options.Logger != nil {
						options.Logger.Error("contract baseline reconstruction panicked", zap.String("repo", repo), zap.Any("panic", recovered))
					}
				}
			}()
			failure = reconcilePrimaryContractBaseline(options.Context, options, repo)
			if failure != nil {
				countContractBaseline(viewmetrics.ContractBaselineFailed)
			} else {
				countContractBaseline(viewmetrics.ContractBaselinePublished)
			}
			if failure != nil && options.Context.Err() == nil && options.Logger != nil {
				options.Logger.Warn("contract baseline reconstruction refused", zap.String("repo", repo), zap.Error(failure))
			}
		}()
		return true, nil
	}
}

// contractBaselinePause is how long a repository gets no new baseline job
// after one that failed for no file.
const contractBaselinePause = time.Minute

// contractBaselineOvertakenMax is how many baseline jobs in a row a save may
// overtake before the next one waits for the pause too.
const contractBaselineOvertakenMax = 5

// errContractBaselineUnfinished stands for a job that did not return.
var errContractBaselineUnfinished = errors.New("contract baseline: the job did not return")

// contractBaselineHold is why a repository's last baseline job did not
// complete: a file it could not renew, in the state it had then, or, for no
// file, how many jobs in a row ended so and the end of the pause after them.
// The zero hold never stands.
type contractBaselineHold struct {
	path, state string
	jobs        int
	until       time.Time
}

// stands reports whether another job would end like the last one.
func (h contractBaselineHold) stands(ctx context.Context, options ContractFollowupCaptureOptions, repo string) bool {
	if h.path == "" {
		return time.Now().Before(h.until)
	}
	return options.MultiIndexer.contractFileState(ctx, options.Store.AtGeneration(0), repo, h.path) == h.state
}

// contractBaselineHoldAfter is the hold left by a job that was admitted at the
// inputs before, after the hold last, and ended with err.
func contractBaselineHoldAfter(options ContractFollowupCaptureOptions, repo string, before graph.ContractInputState, last contractBaselineHold, err error) contractBaselineHold {
	var kept *contractBaselineKeptReceiptError
	var failed *contractBaselineFileError
	switch {
	case err == nil:
		return contractBaselineHold{}
	case errors.As(err, &kept):
		return contractBaselineHold{path: kept.Path, state: kept.State}
	case errors.As(err, &failed):
		return contractBaselineHold{path: failed.Path, state: options.MultiIndexer.contractFileState(options.Context, options.Store.AtGeneration(0), repo, failed.Path)}
	}
	// Such a job has mostly moved the inputs already, and a consumer orders a
	// job for moved inputs: without a pause they would follow each other.
	limit := 1
	switch {
	case errors.Is(err, graph.ErrContractProjectionStale):
		// A save overtook the job. The next one starts at once and has less to
		// do. It has a limit because the stuck repair moves the inputs too, and
		// repeats that while it fails.
		limit = contractBaselineOvertakenMax
	case !before.Accepted:
		limit = 2 // inputs that were pending before get one more at once
	}
	hold := contractBaselineHold{jobs: last.jobs + 1}
	if hold.jobs >= limit {
		hold.until = time.Now().Add(contractBaselinePause)
	}
	return hold
}

func reconcilePrimaryContractBaseline(ctx context.Context, options ContractFollowupCaptureOptions, repo string) error {
	return reconcilePrimaryContractBaselineWithAdmission(ctx, options, repo, func(write func(OutputMutationEntry) error) error {
		return options.MultiIndexer.withRepositoryMutationLanesFor(ctx, OutputEntryContractBaseline, []string{repo}, func() error {
			return write(OutputEntryContractBaseline)
		})
	}, nil)
}

// contractBaselineAdmission runs one lane-held step of the baseline and names
// the output entry the step's write runs under.
type contractBaselineAdmission func(write func(OutputMutationEntry) error) error

// reconcilePrimaryContractBaselineWithAdmission runs each lane-held step of
// the baseline through admit: the janitor's admit waits for the lane, the
// stuck-input repair's admits only if the lane is free now.
func reconcilePrimaryContractBaselineWithAdmission(ctx context.Context, options ContractFollowupCaptureOptions, repo string, admit contractBaselineAdmission, onAccepted func()) error {
	end := options.MultiIndexer.beginContractBaseline(repo)
	defer end()
	store := options.Store.AtGeneration(0)
	var pending graph.ContractInputState
	var snapshot ContractFollowupSnapshot
	defer func() {
		if snapshot.Release != nil {
			snapshot.Release()
		}
	}()
	// The census and the pending marker share one lane interval, so no core
	// write of this repository lands between the inventory and the marker.
	//
	// The baseline takes its lanes without batch admission, unlike other
	// janitors. It cannot deadlock against a gate holder (a topology batch, or
	// the startup resolve retry), because it holds no part of the gate and
	// never waits on it. Under the lane it takes the output receipt's source
	// witness and SQLite, as every lane holder does after its lane, plus mi.mu's
	// read side briefly and a non-blocking generation-zero lease; nothing that
	// holds mi.mu waits for a lane.
	// So it can only delay a gate holder's step on this repository's lane,
	// never wait in a cycle with it. Running between such a holder's steps is
	// also harmless: it writes only the generation contract receipt,
	// input-state and baseline tables, never nodes or edges, and each write
	// rechecks the pending input state and the prior rows first. Taking the
	// gate's read side would hold it across the census. A queued writer would
	// then stop every later reader, which means every edit in the workspace.
	err := admit(func(entry OutputMutationEntry) error {
		return options.MultiIndexer.withContractBaselineOutput(ctx, options.Store, repo, entry, func() error {
			var err error
			snapshot, err = captureAcceptedContractFiles(ctx, options, nil, []string{repo})
			if err != nil {
				return err
			}
			current, found, err := store.ContractInputStateContext(ctx, repo, "")
			if err != nil {
				return err
			}
			baseline, err := store.ContractBoundaryReceiptBaselineContext(ctx, repo, "")
			if err != nil {
				return err
			}
			if found && current.Accepted && baseline != nil && baseline.Version == contractBoundaryReceiptVersion && !options.rebuildBaseline {
				return nil
			}
			var previous *graph.ContractInputState
			if found {
				previous = &current
			}
			changes := []contractCoreInputChange{{FilePath: repo + "/", Delta: contractBoundaryDelta{Scope: graph.ContractWorkScope{Unknown: true, Causes: []string{"namespace_baseline_reconciliation"}}}}}
			pending, _, err = nextContractCoreInputState(previous, repo, "", changes)
			if err != nil {
				return err
			}
			work, err := contractCoreWorkForChanges(0, pending, changes)
			if err != nil {
				return err
			}
			if err := store.BeginContractInputMutationContext(ctx, previous, pending, work); err != nil {
				return err
			}
			// The fences below compare the whole stored state, and the store sets
			// the predecessor itself: the inputs above, once they were published.
			pending, _, err = store.ContractInputStateContext(ctx, repo, "")
			return err
		})
	})
	if err != nil {
		return err
	}
	if pending.InputFingerprint == "" {
		return nil
	}
	digest := sha256.New()
	yield := options.Yield
	// kept is the first file this rebuild leaves without a receipt a capture
	// can use, because the file could not be read. The others are still renewed.
	var kept *contractBaselineKeptReceiptError
	for start := 0; start < len(snapshot.Files); start += 64 {
		end := min(start+64, len(snapshot.Files))
		files := snapshot.Files[start:end]
		paths := make([]string, 0, len(files))
		for _, file := range files {
			paths = append(paths, file.Path)
		}
		prior, err := store.ContractBoundaryReceiptsForPathsContext(ctx, repo, "", paths)
		if err != nil {
			return err
		}
		rows := make([]graph.ContractBoundaryReceipt, 0, len(files))
		reconstructed := make(map[string][]byte, len(files))
		// exclude writes a failure envelope for path, as the cold and
		// incremental paths do, so one file cannot hold the whole namespace
		// header pending.
		exclude := func(path string, timeout bool) error {
			row, err := contractCoreStoredReceipt(repo, "", contractFailureEnvelopeChange(path))
			if err != nil {
				return contractBaselineFileFailure(ctx, path, err)
			}
			if timeout {
				// Tag the scope only: the payload, and so the envelope's
				// fingerprint, stays the one every envelope of path has.
				row.Scope.Causes = appendUniqueSorted(row.Scope.Causes, contractFileParseTimeout)
			}
			rows = append(rows, row)
			reconstructed[path] = row.Payload
			return nil
		}
		for _, file := range files {
			if err := yield(ctx); err != nil {
				return err
			}
			before := prior[file.Path]
			current := before != nil && before.Version == contractBoundaryReceiptVersion
			if before != nil && before.Accepted && contractReceiptIsFailureEnvelope(before) && !slices.Contains(before.Scope.Causes, contractFileParseTimeout) {
				// An accepted failure envelope stays: the file is excluded, and
				// its envelope is folded as it stands below. A timeout envelope
				// is parsed again: its cause was load, not the file's bytes. An
				// envelope of an earlier version is written again, because a
				// capture reads the current version only.
				if !current {
					if err := exclude(file.Path, false); err != nil {
						return err
					}
				}
				continue
			}
			accepted, err := snapshot.ReadAccepted(ctx, file)
			if err != nil && ctx.Err() == nil {
				// The file moved after the census, and its save owns its receipt,
				// or it cannot be read. The chunk folds whatever receipt stands
				// for it at write time.
				moved := errors.Is(err, graph.ErrContractProjectionStale)
				if current && !moved && !contractReceiptServes(before, file) {
					// Its receipt has another policy. Only the stuck repair tries
					// such a rebuild again, after growing pauses.
					return contractBaselineFileFailure(ctx, file.Path, err)
				}
				if !current && (before != nil || !moved) && kept == nil {
					kept = &contractBaselineKeptReceiptError{Path: file.Path, State: options.MultiIndexer.contractFileState(ctx, store, repo, file.Path), Err: err}
				}
				continue
			}
			if err != nil {
				return contractBaselineFileFailure(ctx, file.Path, err)
			}
			cfg, ok := snapshot.RepoConfigs[repo]
			if !ok {
				return fmt.Errorf("contract baseline: accepted configuration unavailable")
			}
			opts, ok := snapshot.RepoExtractionOptions[repo]
			if !ok {
				return fmt.Errorf("contract baseline: accepted parser options unavailable")
			}
			idx := &Indexer{config: cfg, registry: options.Registry, repoPrefix: repo, workspaceID: file.WorkspaceID, projectID: file.ProjectID, logger: options.Logger}
			idx.extractionOptions.Store(&opts)
			if reuseContractBaselineOverflowReceipt(idx, file, accepted, before) {
				idx.Close()
				continue // Fold the standing bounded Unknown row, not empty facts.
			}
			receipt, reused := reuseContractBaselineCurrentReceipt(idx, file, accepted, before)
			var collectErr error
			if !reused {
				receipt, collectErr = collectContractBaselineAcceptedReceipt(ctx, idx, file, accepted)
			}
			idx.Close()
			uncertainty := ""
			var factsErr *contractReceiptFactsError
			if errors.As(collectErr, &factsErr) {
				// The same bytes fail again on every attempt. Extraction succeeded,
				// so the file's contracts stay in the answers; only its receipt
				// cannot say what they depend on.
				if options.Logger != nil {
					options.Logger.Warn("contract baseline: file accepted without dependency facts", zap.String("repo", repo), zap.String("path", file.Path), zap.Error(factsErr))
				}
				uncertainty, collectErr = contractReceiptOpaque, nil
			}
			if collectErr != nil {
				eligible, timeout := contractBaselineEnvelopeEligible(ctx, collectErr)
				if !eligible {
					return contractBaselineFileFailure(ctx, file.Path, collectErr)
				}
				// The file's own bytes failed to extract.
				if err := exclude(file.Path, timeout); err != nil {
					return err
				}
				if options.Logger != nil {
					options.Logger.Warn("contract baseline: file excluded as a failure envelope", zap.String("repo", repo), zap.String("path", file.Path), zap.Error(collectErr))
				}
				continue
			}
			row, err := contractCoreStoredReceipt(repo, "", contractCoreInputChange{FilePath: file.Path, Current: &receipt, SourceFingerprint: accepted.SourceFingerprint, Uncertainty: uncertainty})
			if err != nil {
				return contractBaselineFileFailure(ctx, file.Path, err)
			}
			if row.Scope.Unknown {
				if _, overflow := contractReceiptOverflowPolicy(&row); !overflow {
					return fmt.Errorf("contract baseline: incomplete receipt %q", file.Path)
				}
				rows = append(rows, row)
				reconstructed[file.Path] = row.Payload
				continue // Fold the exact bounded source/policy marker.
			}
			rows = append(rows, row)
			receipt.Source = "" // Source bytes certify eligibility, not contract identity.
			encoded, err := json.Marshal(receipt)
			if err != nil {
				return err
			}
			reconstructed[file.Path] = encoded
		}
		err = admit(func(entry OutputMutationEntry) error {
			return options.MultiIndexer.withContractBaselineOutput(ctx, options.Store, repo, entry, func() error {
				// The fence is the pending input state alone: a key-moving save
				// rewrote it, and only that supersedes the baseline.
				current, found, err := store.ContractInputStateContext(ctx, repo, "")
				if err != nil {
					return err
				}
				if !found || !reflect.DeepEqual(current, pending) {
					return graph.ErrContractProjectionStale
				}
				actual, err := store.ContractBoundaryReceiptsForPathsContext(ctx, repo, "", paths)
				if err != nil {
					return err
				}
				// Per-row CAS: a row a concurrent save rewrote since the chunk
				// read it is skipped and folded as it stands; the save's own
				// acceptance settles it. Only unchanged rows are certified.
				var write []graph.ContractBoundaryReceipt
				for _, row := range rows {
					if reflect.DeepEqual(actual[row.FilePath], prior[row.FilePath]) {
						write = append(write, row)
					}
				}
				for _, path := range paths {
					encoded, rebuilt := reconstructed[path]
					if rebuilt && reflect.DeepEqual(actual[path], prior[path]) {
						_, _ = digest.Write(encoded)
					} else if standing := actual[path]; standing != nil {
						_, _ = digest.Write([]byte("standing:" + standing.Fingerprint + ":" + standing.SourceFingerprint))
					} else {
						_, _ = digest.Write([]byte("absent:" + path))
					}
					_, _ = digest.Write([]byte{0})
				}
				if len(write) == 0 {
					return nil
				}
				if err := store.SetContractBoundaryReceiptsContext(ctx, write); err != nil {
					return err
				}
				return store.AcceptContractBoundaryReceiptsContext(ctx, write)
			})
		})
		if err != nil {
			return err
		}
	}
	accept := func(entry OutputMutationEntry) error {
		err := options.MultiIndexer.withContractBaselineOutput(ctx, options.Store, repo, entry, func() error {
			current, found, err := store.ContractInputStateContext(ctx, repo, "")
			if err != nil {
				return err
			}
			if !found || !reflect.DeepEqual(current, pending) {
				return graph.ErrContractProjectionStale
			}
			if options.MultiIndexer.catchupParked(repo) {
				return errContractBaselineParked
			}
			next := pending
			next.InputFingerprint = contractInputHash([]byte(pending.InputFingerprint + ":" + hex.EncodeToString(digest.Sum(nil))))
			changes := []contractCoreInputChange{{FilePath: repo + "/", Delta: contractBoundaryDelta{Scope: graph.ContractWorkScope{Unknown: true, Causes: []string{"namespace_baseline_complete"}}}}}
			work, err := contractCoreWorkForChanges(0, next, changes)
			if err != nil {
				return err
			}
			if err := store.BeginContractInputMutationContext(ctx, &pending, next, work); err != nil {
				return err
			}
			if kept != nil {
				// The baseline stays as it was: it cannot certify a receipt
				// this rebuild did not renew.
				return store.AcceptContractInputMutationContext(ctx, next)
			}
			return store.AcceptContractInputMutationWithBaselineContext(ctx, next, graph.ContractBoundaryReceiptBaseline{RepoPrefix: repo, Version: contractBoundaryReceiptVersion, Fingerprint: hex.EncodeToString(digest.Sum(nil))})
		})
		if err == nil && onAccepted != nil {
			onAccepted()
		}
		return err
	}
	for {
		err := admit(accept)
		if err == nil && kept != nil {
			return kept
		}
		if !errors.Is(err, errContractBaselineParked) {
			return err
		}
		// The catch-up needs the lane, so wait for it without the lane.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(contractRepairLanePoll):
		}
	}
}

// errContractBaselineParked holds a baseline's accept back while an edit's
// relations are parked: an accepted header says they are final.
var errContractBaselineParked = errors.New("contract baseline: relations are still being caught up")

// catchupParked reports whether relations of repo wait for a later lane hold.
func (mi *MultiIndexer) catchupParked(repo string) bool {
	idx := mi.GetIndexer(repo)
	return idx != nil && idx.catchup.parked()
}

// contractBaselineFileError names the file whose reconstruction failed, so a
// refused baseline logs which file holds it.
type contractBaselineFileError struct {
	Path string
	Err  error
}

func (e *contractBaselineFileError) Error() string {
	return fmt.Sprintf("contract baseline: %s: %v", e.Path, e.Err)
}

func (e *contractBaselineFileError) Unwrap() error { return e.Err }

// contractBaselineKeptReceiptError reports a rebuild that ended, with its
// inputs accepted, and left Path without a usable receipt. State is the file's
// state then.
type contractBaselineKeptReceiptError struct {
	Path, State string
	Err         error
}

func (e *contractBaselineKeptReceiptError) Error() string {
	return fmt.Sprintf("contract baseline: the receipt of %s could not be renewed: %v", e.Path, e.Err)
}

func (e *contractBaselineKeptReceiptError) Unwrap() error { return e.Err }

// contractReceiptServes reports whether a capture can use row for file: it has
// the version and the policy of this release, or it excludes the file.
func contractReceiptServes(row *graph.ContractBoundaryReceipt, file ContractFollowupFile) bool {
	if row == nil || row.Version != contractBoundaryReceiptVersion {
		return false
	}
	if contractReceiptIsFailureEnvelope(row) {
		return true
	}
	policy, _ := contractReceiptOverflowPolicy(row)
	if receipt, _, err := contractCorePriorReceipt(row, true); err == nil && receipt != nil {
		policy = receipt.Policy
	}
	return policy == file.Policy
}

// contractFileState names the stored row and the disk content of a file, to
// tell whether either changed since.
func (mi *MultiIndexer) contractFileState(ctx context.Context, store *store_sqlite.Store, repo, path string) string {
	rows, err := store.FileMetasByPathsContext(ctx, repo, []string{path})
	if err != nil {
		return "no answer from the store"
	}
	row, disk := "no row", "unreadable"
	if meta, found := rows[path]; found {
		row = meta.ContentHash
	}
	if root := mi.repoRootPath(repo); root != "" {
		rel := filepath.FromSlash(strings.TrimPrefix(path, repo+"/"))
		if raw, err := readFileWithinRoot(root, filepath.Join(root, rel)); err == nil {
			disk = contentHashForSource(raw)
		}
	}
	return row + " " + disk
}

// contractBaselineFileFailure returns the caller's own context error once its
// context is done, and otherwise err named with path.
func contractBaselineFileFailure(ctx context.Context, path string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return &contractBaselineFileError{Path: path, Err: err}
}

// beginContractBaseline records a live reconstruction before it asks for a
// repository lane. Overlapping reconstructions each retain their own claim.
func (mi *MultiIndexer) beginContractBaseline(repo string) func() {
	mi.contractBaselineMu.Lock()
	if mi.contractBaselines == nil {
		mi.contractBaselines = make(map[string]int)
	}
	mi.contractBaselines[repo]++
	mi.contractBaselineMu.Unlock()
	return func() {
		mi.contractBaselineMu.Lock()
		defer mi.contractBaselineMu.Unlock()
		mi.contractBaselines[repo]--
		if mi.contractBaselines[repo] == 0 {
			delete(mi.contractBaselines, repo)
		}
	}
}

func (mi *MultiIndexer) contractBaselineActive(repo string) bool {
	return mi.contractBaselineOwnerCount(repo) > 0
}

// contractInputsRenewed reports whether repo's contract inputs, should they be
// pending, are about to be accepted: a rebuild runs, or the stuck repair, which
// accepts them after a first index, has it ahead.
func (mi *MultiIndexer) contractInputsRenewed(repo string) bool {
	return mi.contractBaselineActive(repo) || mi.contractRepair.Load().renews(repo)
}

func (mi *MultiIndexer) contractBaselineOwnerCount(repo string) int {
	mi.contractBaselineMu.Lock()
	defer mi.contractBaselineMu.Unlock()
	return mi.contractBaselines[repo]
}

// contractReceiptFactsError reports that an accepted, extracted file has no
// complete receipt. It depends on the file's bytes and the extraction policy
// alone, so another attempt cannot succeed before one of them changes.
type contractReceiptFactsError struct{ err error }

func (e *contractReceiptFactsError) Error() string { return e.err.Error() }
func (e *contractReceiptFactsError) Unwrap() error { return e.err }

// Durable core rows include resolver and enrichment output and may be ordered
// differently from the accepted parser result. Reconstruct parser-owned facts
// from the already verified extractor bytes, without indexing or resolving.
// With a contractReceiptFactsError, the receipt names the file's source and
// policy only.
func collectContractBaselineAcceptedReceipt(ctx context.Context, idx *Indexer, file ContractFollowupFile, accepted ContractAcceptedSource) (contractBoundaryReceipt, error) {
	if err := ctx.Err(); err != nil {
		return contractBoundaryReceipt{}, err
	}
	ext, ok := idx.registry.GetByLanguage(file.Language)
	if !ok || ext == nil {
		return contractBoundaryReceipt{}, fmt.Errorf("accepted extractor unavailable for %s", file.Language)
	}
	rel := strings.TrimPrefix(file.Path, file.RepoPrefix+"/")
	// A content skip (binary or minified) is a successful read with a nil
	// error; foreground indexing records a receipt for its skip node, so
	// reconstruction folds the same result. Failed skips return an error.
	result, _, err := idx.extractFileCtxWithRawLease(ctx, nil, nil, nil, nil, file.Path, rel, file.Language, ext, accepted.Bytes)
	if result != nil {
		defer result.ReleaseTree()
	}
	if err != nil {
		return contractBoundaryReceipt{}, err
	}
	if result == nil {
		return contractBoundaryReceipt{}, errors.New("accepted extraction incomplete")
	}
	receipt, err := idx.collectContractBoundaryReceipt(ctx, file.Path, file.Language, accepted.Bytes, result)
	if err == nil || ctx.Err() != nil {
		return receipt, err
	}
	policy, policyErr := contractBoundaryPolicy(idx, file.Language, 0)
	if policyErr != nil {
		return contractBoundaryReceipt{}, policyErr
	}
	return contractBoundaryReceipt{Version: contractBoundaryReceiptVersion, FilePath: file.Path, Language: file.Language, Source: accepted.SourceFingerprint, Policy: policy}, &contractReceiptFactsError{err}
}

// withContractBaselineOutput names the contract-only output after its repository
// lane is held. It deliberately avoids core-input journal/source mutation entry:
// the reconstruction's own accepted-source and sidecar CAS fences remain in fn.
// Callers pass the actual runtime Store used for these writes, not a temporary
// AtGeneration handle, and already own the repository mutation lane.
func (mi *MultiIndexer) withContractBaselineOutput(ctx context.Context, output *store_sqlite.Store, repo string, entry OutputMutationEntry, fn func() error) error {
	if fn == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if mi == nil || output == nil || output.SymbolSearchViewGeneration() != 0 || repo == "" {
		return fmt.Errorf("%w: contract baseline requires its generation-zero store and repository root", ErrOutputMutationTargetInvalid)
	}
	root := mi.repoRootPath(repo)
	if root == "" {
		return fmt.Errorf("%w: contract baseline requires its repository root", ErrOutputMutationTargetInvalid)
	}
	if entry != OutputEntryContractBaseline {
		return fmt.Errorf("%w: contract baseline entry %q", ErrOutputMutationEntryUnregistered, entry)
	}
	target := legacyOutputTargetFor(outputStoreIdentity(output), repo, root, "")
	target.OwnerKey += "|producer:contract-baseline"
	receipt, err := mi.outputGenerationAuthority().Begin(ctx, entry, target)
	if err != nil {
		return err
	}
	return runUnderOutputReceipt(receipt, fn)
}
