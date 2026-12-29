package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// ClaimedDedicatedBaseRequest is an initial full build reserved by the catalog.
// The effective configuration identity must include output-affecting workspace
// and project context. A caller must still adopt through the catalog guard after
// this method returns, including for ready reuse and flight followers.
type ClaimedDedicatedBaseRequest struct {
	Claim       store_sqlite.DedicatedBaseBuildClaim
	RootPath    string
	WorkspaceID string
	ProjectID   string
	PrePublish  func(context.Context, int64) error

	// BulkLoad brackets the reserved generation's payload write in the
	// bulk-load shape. nil resolves from the builder's own store, which is
	// what every production caller wants; a caller supplies one only to
	// observe or substitute the bracket.
	BulkLoad GenerationBulkLoader

	// CopySource is the row-level generation copy the clean-tree route writes
	// through. nil resolves from the builder's own store. When neither the
	// request nor the store offers one, every build re-parses the committed
	// tree exactly as it did before this route existed.
	CopySource GenerationPayloadCopier

	// HeldBy names the checkouts whose commit layer is being built or waits for
	// the build lane, and nothing once somebody waits for this base. Neither a
	// copy nor a re-parse starts while it names one: base and layer both write
	// for a long time, so a copy would keep yielding to the layer, a re-parse
	// would take the log space the layer needs to finish, and publishing the
	// base first would make that layer obsolete. nil never holds the base.
	HeldBy func() []string

	// InputsRenewed reports whether generation zero's contract inputs, should
	// they be pending, are about to be accepted, and false once somebody waits
	// for this base. A copy that nothing but pending inputs refuses waits while
	// it does. nil never waits.
	InputsRenewed func() bool
}

// generationZero names the mutable working-copy view every store carries.
//
// It is the only legal SOURCE for a first committed base's row copy, and it is
// never the base itself. The copy writes into the positive generation the
// catalog already reserved: that generation keeps its own view_generations row,
// its own identity columns (tree_oid, config_hash, extractor_versions,
// resolver_version, dependency_revision), its own replacement masks and its own
// adoption. Generation zero stays mutable, stays where it was routed, and is
// not relabelled committed — which is the one thing acceptance gate 9 forbids.
const generationZero int64 = 0

// GenerationBulkLoader is the generation-scoped bulk-load bracket.
//
// The cold-load fast path engages only when the WHOLE store is empty, so
// generation zero consumes it and every later generation — the committed base
// included — pays per-row B-tree maintenance and page-cache spill at the
// pooled cache size instead. The generation-scoped window's precondition is
// "THIS generation holds no rows". A separate optional managed-reparse
// capability admits initial Building reservations with partial payload; it
// changes cache shape, not replacement or publication authority. Where the
// window is opened and closed is documented on generationBulkWindow.
//
// What the window takes and what it deliberately leaves is the store's own
// decision, documented beside BeginGenerationBulkLoad: it takes the page cache
// and wal_autocheckpoint, and it does NOT drop the generation-blind secondary
// indexes or lower synchronous, because generation zero's published rows are
// underneath and its readers are live. This builder only brackets; it makes no
// claim about the shape.
//
// It is declared as an interface here rather than called on *store_sqlite.Store
// directly so the bracket is substitutable in a test. generationBulkLoader
// resolves it with a plain optional assertion against the builder's own store,
// which is what binds the production path; a test asserts the store still
// satisfies this interface so a signature drift cannot silently unbind it.
type GenerationBulkLoader interface {
	// BeginGenerationBulkLoad reports whether a window was opened. False with
	// a nil error is a refusal, not a failure — an in-memory store, or another
	// bulk window already owning the pinned writer — and the caller must not
	// close a window it does not hold.
	BeginGenerationBulkLoad(generationID int64) (bool, error)
	// EndGenerationBulkLoad restores the connection-local pragmas, releases
	// the pinned writer and hands the accumulated log to the residue gate. It
	// is idempotent and inert when no window is open, which is what makes it
	// safe on the failure and panic paths as well as the success path.
	EndGenerationBulkLoad() error
}

// GenerationPayloadCopier materialises one payload generation's rows as
// another generation's rows, without reading the tree they describe.
//
// The copy is row-level across every generation-keyed table — nodes, edges,
// the file/FTS/sidecar projections and the masks the registries declare — so
// the destination generation ends up carrying the same payload a re-parse of
// the same bytes would have produced, plus whatever post-ready enrichment
// generation zero has since received and a re-parse would not carry at all.
//
// Declared as an interface for the same reason as GenerationBulkLoader: the
// store-side primitive lands separately, and this file consumes it through an
// optional assertion so no edit here is needed to activate it.
type GenerationPayloadCopier interface {
	CopyPayloadGeneration(ctx context.Context, from, to int64, repoPrefix string) (GenerationCopyCounts, error)
}

// GenerationCopyCounts is what one row-level generation copy moved. The counts
// are for the build report and the log line; the authoritative description of
// what landed is the destination generation's own payload, which the caller
// reads back rather than trusting these numbers.
//
// It is an ALIAS of the store's own type rather than a second declaration of
// the same three fields, and that is what lets *store_sqlite.Store satisfy
// GenerationPayloadCopier: an interface method's result type must be identical,
// not merely identically shaped, so a separate struct here would leave the
// production copier permanently unbindable and the copy route permanently dead.
type GenerationCopyCounts = store_sqlite.GenerationCopyCounts

// BuildClaimedDedicatedBase consumes the positive reserved generation rather
// than allocating a second one. It is an initial-full-snapshot primitive, not
// the later incremental committed-base advancement path.
//
// A copy that yields to queued writers is retried after each delay in
// claimedBaseCopyRetryBackoff, once the writers have paused for
// claimedBaseCopyRetryQuiet: a retry started inside a burst of small writes
// yields again. All waits together take at most claimedBaseCopyRetryWaitLimit.
// They hold neither the write gate nor a bulk window, so no save waits for
// them. The build falls back to one cooperative re-parse only when the last
// retry yields too, or when the write-ahead log is already past
// claimedBaseCopyRetryLogCeiling. The fixed number of retries and the wait
// limit are what keep a busy store from starving the build; the re-parse
// writes in bounded batches and cannot be starved.
//
// Neither a copy nor the re-parse starts while the family builds a commit layer
// (request.HeldBy). That wait is not an attempt. It holds nothing but the
// reservation, and what the build does is decided again after it. All such
// waits together take at most claimedBaseCopyLayerWaitLimit; then the base
// competes with the layer.
//
// Pending contract inputs refuse the copy only when nobody is about to accept
// them (request.InputsRenewed): every first index leaves them pending for some
// seconds. That wait is no attempt and holds nothing either, and it takes at
// most claimedBaseCopyInputsWaitLimit.
func (b *SparseGenerationBuilder) BuildClaimedDedicatedBase(ctx context.Context, request ClaimedDedicatedBaseRequest) (int64, BuildReport, error) {
	return b.buildClaimedBaseWithRetry(ctx, request, "")
}

func (b *SparseGenerationBuilder) buildClaimedBaseWithRetry(ctx context.Context, request ClaimedDedicatedBaseRequest, refused string) (int64, BuildReport, error) {
	generationID := request.Claim.GenerationID
	retryBackoff := claimedBaseCopyRetryBackoff
	if b != nil && b.copyRetryBackoff != nil {
		retryBackoff = b.copyRetryBackoff
	}
	waitLeft := claimedBaseCopyRetryWaitLimit
	if b != nil && b.copyRetryWaitLimit > 0 {
		waitLeft = b.copyRetryWaitLimit
	}
	layerWaitLeft := claimedBaseCopyLayerWaitLimit
	if b != nil && b.copyLayerWaitLimit > 0 {
		layerWaitLeft = b.copyLayerWaitLimit
	}
	inputsWaitLeft := claimedBaseCopyInputsWaitLimit
	if b != nil && b.copyInputsWaitLimit > 0 {
		inputsWaitLeft = b.copyInputsWaitLimit
	}
	attempts := 0
	for {
		generation, report, err := b.buildClaimedDedicatedBase(ctx, request, refused)
		if errors.Is(err, errBaseHeldByCommitLayer) {
			if err := b.awaitCommitLayers(ctx, &request, &layerWaitLeft); err != nil {
				return generation, report, err
			}
			continue
		}
		if errors.Is(err, errCopyHeldByContractInputs) {
			if err := b.awaitContractInputs(ctx, &request, &inputsWaitLeft); err != nil {
				return generation, report, err
			}
			continue
		}
		attempts++
		if !errors.Is(err, store_sqlite.ErrGenerationCopyYielded) {
			return generation, report, err
		}
		if err := ctx.Err(); err != nil {
			return generation, report, err
		}
		// The attempt has synchronously rolled back and closed its bulk window.
		// Every retry re-enters all claim and source guards on the same
		// reservation.
		fields := []zap.Field{zap.Int64("generation", generationID), zap.Int("attempt", attempts),
			zap.String("yield", claimedBaseYieldReason(err))}
		if attempts > len(retryBackoff) {
			refused = fmt.Sprintf("the copy yielded to queued writers on all %d attempts", attempts)
			b.Logger.Info("initial committed base copy yielded on its last attempt; reparse in cooperative batches", fields...)
			continue
		}
		if err := b.awaitCommitLayers(ctx, &request, &layerWaitLeft); err != nil {
			return generation, report, err
		}
		if refused = b.claimedBaseLogRefusal(attempts, fields); refused != "" {
			continue
		}
		backoff := retryBackoff[attempts-1]
		b.Logger.Info("initial committed base copy yielded; retrying the copy", append(fields, zap.Duration("backoff", backoff))...)
		// Each retry may use an equal share of the time left, so a wait that
		// ends early leaves more to the later ones and every retry still runs.
		started := time.Now()
		quiet, err := b.awaitQuietWriters(ctx, backoff, waitLeft/time.Duration(len(retryBackoff)-attempts+1))
		if err != nil {
			return generation, report, err
		}
		waited := time.Since(started)
		waitLeft = max(0, waitLeft-waited)
		b.Logger.Info("initial committed base copy waited for the writers",
			zap.Int64("generation", generationID), zap.Int("attempt", attempts),
			zap.Duration("waited", waited), zap.Bool("quiet", quiet))
		// The writers went on committing during the wait.
		refused = b.claimedBaseLogRefusal(attempts, fields)
	}
}

// claimedBaseLogRefusal says why a yielded copy is not retried when the
// write-ahead log is past claimedBaseCopyRetryLogCeiling, and is empty below it.
func (b *SparseGenerationBuilder) claimedBaseLogRefusal(attempts int, fields []zap.Field) string {
	logBytes := b.Store.WALWriteMark().LogBytes()
	if logBytes <= claimedBaseCopyRetryLogCeiling {
		return ""
	}
	b.Logger.Info("initial committed base copy yielded and the write-ahead log is over the retry ceiling; reparse in cooperative batches",
		append(fields, zap.Int64("wal_bytes", logBytes))...)
	return fmt.Sprintf("the copy yielded to queued writers after %d attempts, and the write-ahead log holds %d bytes, over the %d-byte retry ceiling",
		attempts, logBytes, claimedBaseCopyRetryLogCeiling)
}

// errBaseHeldByCommitLayer reports that an attempt would copy or re-parse, and
// that HeldBy names a checkout. The attempt has written nothing.
var errBaseHeldByCommitLayer = errors.New("indexer: the committed base waits for a commit layer")

// awaitCommitLayers waits until request.HeldBy has named no checkout for
// claimedBaseCopyRetryQuiet, which spans the pause between two cycles of one
// build, or until left is used up; the base is not held again after that. The
// caller holds no gate and no bulk window. Without a checkout to wait for it
// returns at once.
func (b *SparseGenerationBuilder) awaitCommitLayers(ctx context.Context, request *ClaimedDedicatedBaseRequest, left *time.Duration) error {
	if request.HeldBy == nil {
		return nil
	}
	holders := request.HeldBy()
	if len(holders) == 0 {
		return nil
	}
	// Watcher start must not wait for a copy that has not begun.
	firstCopySettled(ctx)()
	generation := zap.Int64("generation", request.Claim.GenerationID)
	b.Logger.Info("initial committed base waits for a commit layer build",
		generation, zap.Strings("checkouts", holders), zap.Duration("at_most", *left))
	quiet := claimedBaseCopyRetryQuiet
	if b.copyRetryQuiet > 0 {
		quiet = b.copyRetryQuiet
	}
	started := time.Now()
	held := started
	for {
		now := time.Now()
		if len(request.HeldBy()) > 0 {
			held = now
		}
		waited := now.Sub(started)
		built := now.Sub(held) >= quiet
		if built || waited >= *left {
			*left = max(0, *left-waited)
			if !built {
				request.HeldBy = nil
			}
			b.Logger.Info("initial committed base waited for a commit layer build",
				generation, zap.Duration("waited", waited), zap.Bool("built", built))
			return nil
		}
		timer := time.NewTimer(min(quiet, claimedBaseCopyRetryPoll))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// errCopyHeldByContractInputs reports that nothing but pending contract inputs
// refuses the copy, and that InputsRenewed says they are about to be accepted.
// The attempt has written nothing.
var errCopyHeldByContractInputs = errors.New("indexer: the base copy waits for the contract inputs")

// awaitContractInputs waits until generation zero's contract inputs are not
// pending any more, until request.InputsRenewed says that nobody renews them,
// or until left is used up; the copy does not wait for them again after that.
// The caller holds no gate and no bulk window.
func (b *SparseGenerationBuilder) awaitContractInputs(ctx context.Context, request *ClaimedDedicatedBaseRequest, left *time.Duration) error {
	// Watcher start must not wait for a copy that has not begun.
	firstCopySettled(ctx)()
	generation := zap.Int64("generation", request.Claim.GenerationID)
	b.Logger.Info("initial committed base copy waits for the contract inputs",
		generation, zap.Duration("at_most", *left))
	zero := b.Store.AtGeneration(generationZero)
	started := time.Now()
	for {
		// Asked in this order, inputs that are accepted in between are seen.
		renewed := request.InputsRenewed()
		pending := errors.Is(claimedContractCopyBaseline(ctx, zero, request.Claim.Desire.Authority.RepoPrefix), errCopiedContractInputPending)
		waited := time.Since(started)
		if !pending || !renewed || waited >= *left {
			*left = max(0, *left-waited)
			if pending {
				request.InputsRenewed = nil
			}
			b.Logger.Info("initial committed base copy waited for the contract inputs",
				generation, zap.Duration("waited", waited), zap.Bool("accepted", !pending))
			return nil
		}
		timer := time.NewTimer(claimedBaseCopyInputsPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// awaitQuietWriters waits at least atLeast, then until no writer has queued
// for, or finished with, the write gate for claimedBaseCopyRetryQuiet, and
// never longer than limit in all. It reports whether the writers paused. The
// caller holds no gate, so writers run freely meanwhile. Counting finished
// turns matters: a burst of small writes is rarely caught in the queue.
func (b *SparseGenerationBuilder) awaitQuietWriters(ctx context.Context, atLeast, limit time.Duration) (bool, error) {
	quiet := claimedBaseCopyRetryQuiet
	if b.copyRetryQuiet > 0 {
		quiet = b.copyRetryQuiet
	}
	started := time.Now()
	turns, since := b.Store.WriterTurns(), started
	poll := min(quiet, claimedBaseCopyRetryPoll)
	for {
		now := time.Now()
		if seen := b.Store.WriterTurns(); seen != turns || b.Store.CompetingWriteWanted() {
			turns, since = seen, now
		}
		waited := now.Sub(started)
		if waited >= atLeast && now.Sub(since) >= quiet {
			return true, nil
		}
		if waited >= limit {
			return false, nil
		}
		timer := time.NewTimer(min(poll, limit-waited))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
	}
}

// claimedBaseCopyRetryBackoff is the least wait before each retry of a claimed
// base copy that yielded to queued writers: five retries, so six copy attempts
// in all, before the re-parse.
var claimedBaseCopyRetryBackoff = []time.Duration{
	time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
}

const (
	// claimedBaseCopyRetryQuiet is how long the writers must pause before a
	// yielded copy is retried.
	claimedBaseCopyRetryQuiet = time.Second
	// claimedBaseCopyRetryWaitLimit bounds all waits before the retries of one
	// build together, the backoff included.
	claimedBaseCopyRetryWaitLimit = 3 * time.Minute
	// claimedBaseCopyRetryPoll is how often a wait looks at the writers.
	claimedBaseCopyRetryPoll = 25 * time.Millisecond
	// claimedBaseCopyLayerWaitLimit bounds all waits of one build for commit
	// layer builds together. The first layer of a very large project takes more
	// than half an hour, and a copy that starts before it is done yields to it.
	claimedBaseCopyLayerWaitLimit = time.Hour
	// claimedBaseCopyInputsWaitLimit bounds all waits of one build for the
	// contract inputs together. After the first index of a project with 3,650
	// files they are accepted within 40 seconds; most of that time grows with
	// the number of files.
	claimedBaseCopyInputsWaitLimit = 5 * time.Minute
	// claimedBaseCopyInputsPoll is how often that wait looks at the inputs.
	claimedBaseCopyInputsPoll = 250 * time.Millisecond
)

// claimedBaseCopyRetryLogCeiling: no copy is retried when the committed
// write-ahead log since its last reset is already past this. A yielded copy
// rolls back and adds nothing to it (the next writer reuses the space its
// frames took), so the figure grows with other writers' commits, not with
// the number of attempts.
const claimedBaseCopyRetryLogCeiling int64 = 2 << 30

// claimedBaseYieldReason names why a copy yielded, for the attempt's log line.
func claimedBaseYieldReason(err error) string {
	var yield *store_sqlite.GenerationCopyYield
	if errors.As(err, &yield) {
		return fmt.Sprintf("%d writer(s) queued", yield.QueuedWriters)
	}
	return "queued writer"
}

// buildClaimedDedicatedBase runs one attempt. copyRefused, when not empty, is
// why the copy route may not be taken (the copy yielded on every attempt); the
// attempt then re-parses and logs that reason.
func (b *SparseGenerationBuilder) buildClaimedDedicatedBase(ctx context.Context, request ClaimedDedicatedBaseRequest, copyRefused string) (builtGeneration int64, builtReport BuildReport, buildErr error) {
	started := time.Now()
	claim := request.Claim
	if ctx == nil || b == nil || b.Store == nil || b.Registry == nil || b.Logger == nil {
		return 0, BuildReport{}, fmt.Errorf("indexer: claimed base requires context, store, registry and logger")
	}
	// A startup publication's watcher start waits for this; see
	// InitialBasePublisher.JoinFirstCopyAttempts.
	settleFirstCopy := firstCopySettled(ctx)
	if err := ctx.Err(); err != nil {
		return 0, BuildReport{}, err
	}
	if claim.GenerationID <= 0 || claim.AttemptToken == "" || claim.BaseGenerationID != 0 || claim.LayerID != "" || claim.LowerViewFingerprint != "" {
		return 0, BuildReport{}, fmt.Errorf("indexer: initial base requires a positive full-snapshot reservation")
	}
	p, found, err := b.Store.Catalog().DedicatedBasePublication(ctx, claim.Desire.Authority.GraphID)
	if err != nil {
		return 0, BuildReport{}, err
	}
	if !found || p.Desire != claim.Desire || p.Claim.AttemptToken != claim.AttemptToken ||
		p.Claim.GenerationID != claim.GenerationID || p.Claim.BaseGenerationID != claim.BaseGenerationID ||
		p.Claim.LayerID != claim.LayerID || p.Claim.LowerViewFingerprint != claim.LowerViewFingerprint ||
		p.Claim.ExpectedActiveGenerationID != claim.ExpectedActiveGenerationID ||
		(p.AttemptState != "building" && p.AttemptState != "ready" && p.AttemptState != "adopted") {
		return 0, BuildReport{}, fmt.Errorf("%w: initial base reservation changed", store_sqlite.ErrCatalogStaleGuard)
	}
	row, found, err := b.Store.Catalog().GetViewGeneration(ctx, claim.GenerationID)
	if err != nil {
		return 0, BuildReport{}, err
	}
	identity := claim.Desire.Identity
	if !found || row.GenerationID <= claim.Desire.Authority.GenerationFloor ||
		row.OwnerKind != "dedicated_graph" || row.GenerationKind != "dedicated" ||
		row.GraphID != claim.Desire.Authority.GraphID || row.CheckoutID != claim.Desire.Authority.Owner.CheckoutID ||
		row.BaseGenerationID != 0 || row.LayerID != "" || row.LowerViewFingerprint != "" ||
		row.TreeOID != identity.TreeOID || row.ConfigHash != identity.ConfigHash ||
		row.ExtractorVersions != identity.ExtractorVersions || row.ResolverVersion != identity.ResolverVersion || row.DependencyRevision != identity.DependencyRevision {
		return 0, BuildReport{}, fmt.Errorf("%w: initial base reservation has incompatible payload identity", store_sqlite.ErrDedicatedBaseCandidate)
	}
	if row.State == store_sqlite.ViewGenerationReady || row.State == store_sqlite.ViewGenerationSuperseded {
		// Never call BeginPayloadGeneration or reopen a payload seal on this path.
		// A ready snapshot must not need a Git subprocess, parse, or payload write.
		// As with the existing sparse ready/follower path, this reports reuse,
		// not freshly measured physical work. Do not scan payload to fill counts.
		return row.GenerationID, BuildReport{GenerationID: row.GenerationID, Coalesced: true,
			Duration: time.Since(started)}, nil
	}
	if row.State != store_sqlite.ViewGenerationBuilding || request.RootPath == "" {
		return 0, BuildReport{}, fmt.Errorf("%w: initial base is not a buildable reservation", store_sqlite.ErrDedicatedBaseCandidate)
	}
	// Revalidate current availability and namespace before joining expensive
	// work. This reuses the existing claim without allocating or rewriting it.
	validated, err := b.Store.Catalog().ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		ExistingGenerationID: claim.GenerationID,
		Desire:               claim.Desire, ExpectedActiveGenerationID: claim.ExpectedActiveGenerationID,
		AttemptToken: claim.AttemptToken, BaseGenerationID: claim.BaseGenerationID,
		LayerID: claim.LayerID, LowerViewFingerprint: claim.LowerViewFingerprint,
	})
	if err != nil {
		return 0, BuildReport{}, err
	}
	if validated.GenerationID != claim.GenerationID || validated.AttemptToken != claim.AttemptToken {
		return 0, BuildReport{}, fmt.Errorf("%w: initial base reservation was replaced", store_sqlite.ErrCatalogStaleGuard)
	}
	req := BuildRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GenerationKind: "dedicated",
			GraphID: row.GraphID, CheckoutID: row.CheckoutID, TreeOID: row.TreeOID,
			ProvenanceCommitOID: row.ProvenanceCommitOID, ConfigHash: row.ConfigHash,
			ExtractorVersions: row.ExtractorVersions, ResolverVersion: row.ResolverVersion, DependencyRevision: row.DependencyRevision, CreatedAt: row.CreatedAt},
		Base: graph.New(), RootPath: request.RootPath, contractFullCensus: true,
		RepoPrefix: claim.Desire.Authority.RepoPrefix, WorkspaceID: request.WorkspaceID,
		ProjectID: request.ProjectID, PrePublish: request.PrePublish,
	}
	handle, err := b.Store.AtManagedGeneration(claim.GenerationID)
	if err != nil {
		return 0, BuildReport{}, err
	}
	adopted := validated.Status != "allocated"
	reparse := func(ctx context.Context) (source.ContentSource, buildPlan, BuildReport, error) {
		target, err := source.NewGitTreeSource(ctx, request.RootPath, identity.TreeOID)
		if err != nil {
			return nil, buildPlan{}, BuildReport{}, fmt.Errorf("indexer: open claimed base snapshot: %w", err)
		}
		validation := req
		validation.Target = target
		return prepareOwnedDedicatedSnapshot(ctx, target, func() error { return b.validate(ctx, &validation) })
	}
	route := reparse
	routeName := claimedBaseRouteName(false)
	copier, hasCopier := b.generationCopier(request)
	// An interrupted build that left the complete payload continues after it
	// (builder_dedicated_claimed_resume.go).
	resume, why := claimedBaseResumable(handle, req.RepoPrefix, row)
	takeCopy := false
	var zeroState graph.RepoIndexState
	if resume {
		route = b.prepareResumedDedicatedBase(req.RepoPrefix, claim.GenerationID, handle)
		routeName = claimedBaseResumeRoute
		// The payload is complete: no pass may re-derive (or purge) it.
		adopted = false
	} else {
		// Asked before the plan reads the inputs: whoever accepts them in
		// between is still seen as renewing them, and the plan is made again.
		renewed := request.InputsRenewed != nil && request.InputsRenewed()
		// InputsRenewed may itself finish accepting the baseline. Start
		// watching after that callback but before trusting any source read.
		if native, ok := copier.(*store_sqlite.Store); ok && copyRefused == "" {
			// Don't install triggers for an already dirty or absent corpus.
			// The plan repeats this cheap probe under the witness.
			if _, copyRefused = cleanInitialCopyState(native, req.RepoPrefix); copyRefused == "" {
				witness, err := native.CaptureInitialCopyWitness(ctx, req.RepoPrefix)
				if err != nil {
					return 0, BuildReport{}, err
				}
				req.initialCopyWitness = witness
				defer func() {
					if req.initialCopyWitness != nil {
						if err := witness.ReleaseInitialCopyWitness(native); err != nil {
							b.Logger.Warn("release initial copy witness", zap.Int64("generation", claim.GenerationID), zap.Error(err))
						}
					}
				}()
			}
		}
		takeCopy, zeroState, why = b.claimedBaseCopyPlan(ctx, handle, request.RootPath, req.RepoPrefix,
			identity.TreeOID, identity.ExtractorVersions, hasCopier, copyRefused)
		if renewed && why == copyRefusedByPendingInputs {
			return 0, BuildReport{}, errCopyHeldByContractInputs
		}
	}
	// A resumed build has written its payload already.
	if !resume && request.HeldBy != nil && len(request.HeldBy()) > 0 {
		return 0, BuildReport{}, errBaseHeldByCommitLayer
	}
	if !takeCopy {
		if req.initialCopyWitness != nil {
			witness := req.initialCopyWitness
			req.initialCopyWitness = nil
			if err := witness.ReleaseInitialCopyWitness(b.Store); err != nil {
				return 0, BuildReport{}, err
			}
		}
	} else {
		route = b.prepareCopiedDedicatedBase(copier, req.RepoPrefix, claim.GenerationID, handle, zeroState, req.initialCopyWitness)
		// The copy route re-derives the whole generation from generation zero
		// and has just proved the reservation carries no rows of its own, which
		// is exactly the property the runner's recovery gate protects: an
		// "adopted" generation runs an index pass because it may hold partial
		// payload from a writer that vanished. Here there is none to complete,
		// and a pass over an empty file set would purge the rows the copy just
		// landed. The flag has no other behaviour at this call site — the build
		// flight reads it only to label an error message.
		adopted = false
		routeName = claimedBaseRouteName(true)
	}
	// The type checker's rows: the re-parse route runs the stage over the
	// committed tree; the copy route carries the corpus's; a resumed payload
	// cannot tell whether the interrupted build's stage finished.
	switch {
	case resume:
		req.committedTypes = committedTypesCarried{set: true,
			reason: "the build resumed an interrupted payload whose type checker's stage is not known to have finished"}
	case takeCopy:
		req.committedTypes = b.copiedCorpusTypes(req.RepoPrefix, row.ProvenanceCommitOID)
	default:
		req.committedTypecheck = &committedTypecheckStage{CheckoutID: row.CheckoutID}
	}
	b.Logger.Info("claimed dedicated base source plan",
		zap.Int64("generation", claim.GenerationID),
		zap.String("graph", claim.Desire.Authority.GraphID),
		zap.String("route", routeName),
		zap.String("reason", why))
	if !takeCopy {
		// Neither a re-parse nor a resumed payload copies generation 0, and
		// holding the watchers through either would only delay live edits.
		settleFirstCopy()
	}
	// A shutdown inside this build keeps the reservation for the next start
	// (builder_dedicated_claimed_resume.go).
	// Cancel only this attempt after an internally yielded copy, preserving its
	// empty Building reservation. The wrapper retries with the live parent.
	attemptCtx, cancelAttempt := context.WithCancelCause(ctx)
	defer cancelAttempt(nil)
	ctx = attemptCtx
	ctx = withKeepReservationOnCancel(ctx)
	// A waiting checkout can require this base before it can write. Yield to
	// real gate waiters and ordinary mutations, not that dependent ticket.
	ctx = withInitialDrainCooperation(ctx, b.Store.CompetingWriteWanted)

	// A stepped copy must hand the writer back between transactions and
	// leave checkpoints free to reclaim WAL space while it waits.
	loader, _ := b.generationBulkLoader(request)
	if req.initialCopyWitness != nil && request.BulkLoad == nil {
		loader = nil
	}
	if resume {
		// The generation already holds its payload; a bulk window opens only
		// over an empty generation.
		loader = nil
	}
	// Only the initial reparse may replace a populated Building reservation.
	// Bind the production capability to its already-qualified managed handle;
	// injected loaders keep observing the same open/close bracket.
	var reparseLoader generationReparseBulkLoader
	if !resume && !takeCopy {
		if request.BulkLoad == nil {
			loader = handle
		}
		reparseLoader, _ = loader.(generationReparseBulkLoader)
	}
	window := &generationBulkWindow{
		loader: loader, generationID: claim.GenerationID, logger: b.Logger,
		reparseLoader:   reparseLoader,
		wholeGeneration: takeCopy,
	}
	defer func() {
		closeErr := window.close()
		if closeErr == nil {
			return
		}
		if errors.Is(buildErr, store_sqlite.ErrGenerationCopyYielded) {
			// A failed close must not be hidden by the retry sentinel: the next
			// attempt must never run beside an unreleased bulk owner.
			buildErr = fmt.Errorf("copy yielded (%v), but bulk close failed: %w", buildErr, closeErr)
			return
		}
		if buildErr != nil {
			// The build already failed; the close failure is recorded beside
			// it rather than substituted for it.
			b.Logger.Warn("close generation bulk load after a failed claimed base build",
				zap.Int64("generation", claim.GenerationID), zap.Error(closeErr))
			return
		}
		buildErr = closeErr
	}()
	prepare := func(ctx context.Context) (source.ContentSource, buildPlan, BuildReport, error) {
		if err := window.openSettling(ctx); err != nil {
			return nil, buildPlan{}, BuildReport{}, err
		}
		target, plan, report, err := route(ctx)
		if takeCopy {
			// The copy has committed, yielded or failed.
			settleFirstCopy()
		}
		if errors.Is(err, store_sqlite.ErrGenerationCopyYielded) {
			cancelAttempt(err)
			// Close before the build flight wakes followers: every retry must
			// observe the released bulk owner, not merely the rolled-back tx.
			if closeErr := window.close(); closeErr != nil {
				return target, plan, report, fmt.Errorf("copy yielded (%v), but bulk close failed: %w", err, closeErr)
			}
		}
		return target, plan, report, err
	}
	callerPrePublish := request.PrePublish
	req.PrePublish = func(ctx context.Context, generationID int64) error {
		// The publication is the heaviest catalog write this build makes and
		// the one whose latency a waiting reader feels, so the pinned writer
		// goes back to the pool before it rather than after. close is
		// idempotent: the deferred close above still covers every path that
		// never reaches a publication, including a caller's hook that refuses
		// one.
		//
		// The caller's own hook runs FIRST, so it still observes the state the
		// build had while it was writing — a hook is the last place a caller
		// can look at the generation it reserved, and moving the close in front
		// of it would change what that hook sees for no gain.
		if callerPrePublish != nil {
			if err := callerPrePublish(ctx, generationID); err != nil {
				return err
			}
		}
		return window.close()
	}
	failed := func(ctx context.Context, cause error) error {
		return b.Store.Catalog().FailDedicatedBaseBuild(ctx, store_sqlite.FailDedicatedBaseBuildRequest{
			Claim: claim, Error: cause.Error(),
		})
	}
	return b.buildReservedGenerationWithCallbacks(ctx, req, buildPlan{}, BuildReport{}, started, claim.GenerationID,
		handle, adopted, prepare, failed)
}

// claimedBaseRouteName is the stable log token for the plan that was taken.
func claimedBaseRouteName(copied bool) string {
	if copied {
		return "copy_generation_zero"
	}
	return "reparse_git_tree"
}

// Until this function returns the source, the physical runner cannot own it.
// Close locally on panic; transfer both successful and error returns to the
// runner for deferred closure.
func prepareOwnedDedicatedSnapshot(ctx context.Context, target source.ContentSource, validate func() error) (source.ContentSource, buildPlan, BuildReport, error) {
	transferred := false
	defer func() {
		if !transferred {
			_ = target.Close()
		}
	}()
	if err := validate(); err != nil {
		transferred = true
		return target, buildPlan{}, BuildReport{}, err
	}
	started := time.Now()
	plan, report, err := planDedicatedSnapshot(ctx, target)
	report.PlanningDuration = time.Since(started)
	transferred = true
	return target, plan, report, err
}

// planDedicatedSnapshot visits the source inventory once. It does not open
// blobs or query an existing graph. Ordinary index admission remains in the
// index pass, so this cannot accidentally omit a supported source language.
func planDedicatedSnapshot(ctx context.Context, target source.ContentSource) (buildPlan, BuildReport, error) {
	var plan buildPlan
	var report BuildReport
	err := target.Walk(ctx, func(meta source.FileMeta) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		plan.indexed = append(plan.indexed, meta.Path)
		if meta.Size > 0 {
			report.SourceBytes += meta.Size
		}
		return nil
	})
	if err != nil {
		return buildPlan{}, BuildReport{}, fmt.Errorf("indexer: enumerate dedicated base snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return buildPlan{}, BuildReport{}, err
	}
	report.AddedFiles = len(plan.indexed)
	report.IndexedPaths = plan.indexed
	return plan, report, nil
}

// generationBulkLoader resolves the bulk-load bracket for this build: the
// caller's, else the builder's own store when it carries the entry point.
//
// This is the single wiring point for the store-side primitive. Nothing else
// in this package needs to change when it lands.
func (b *SparseGenerationBuilder) generationBulkLoader(request ClaimedDedicatedBaseRequest) (GenerationBulkLoader, bool) {
	if request.BulkLoad != nil {
		return request.BulkLoad, true
	}
	loader, ok := any(b.Store).(GenerationBulkLoader)
	if !ok {
		return nil, false
	}
	return loader, true
}

// generationCopier resolves the row-level copy primitive for this build.
func (b *SparseGenerationBuilder) generationCopier(request ClaimedDedicatedBaseRequest) (GenerationPayloadCopier, bool) {
	if request.CopySource != nil {
		return request.CopySource, true
	}
	copier, ok := any(b.Store).(GenerationPayloadCopier)
	if !ok {
		return nil, false
	}
	return copier, true
}

type generationReparseBulkLoader interface {
	BeginManagedDedicatedReparseBulkLoad(context.Context, int64) (bool, error)
}

// generationBulkWindow is one claimed-base build's generation-scoped bulk-load
// bracket. It exists as a small object rather than a `with...(run func())`
// wrapper because its two halves belong at two different depths of the build,
// and no single call frame spans exactly the payload write.
//
// # Where it opens: inside the payload preparation, leader-only
//
// The window is a store-level singleton: opening it pins one writer connection
// (store_sqlite/bulk_load.go, BeginGenerationBulkLoad — `s.bulkConn` plus
// `s.generationBulkLoad`), and the store refuses a second one while it is held.
// A build joins a payload flight, and only the physical LEADER writes rows; the
// coalescing followers run the same function and then wait. Opening from the
// call's own frame would let a follower win the window and hold the pinned
// writer across its wait while the leader — the only goroutine that writes —
// is refused and writes unbracketed. The payload preparation is the first thing
// the flight runs for the leader and for nobody else, so that is where open()
// is called from.
//
// # Where it closes: a deferred close on the build, plus the pre-publication one
//
// The close is DEFERRED on BuildClaimedDedicatedBase, so it runs on every exit
// the build has: the ordinary return, an error return, a panic, and a
// runtime.Goexit. Only a deferred close covers the last two, and any missed
// close leaves the store holding a pinned writer connection with automatic
// checkpoints disabled — an unbounded WAL nobody owns, which the next foreign
// FlushBulk would then adopt and pay for.
//
// A successful build closes earlier than that, from the pre-publication hook,
// so the publication's catalog transaction — the heaviest write the build makes
// and the one a waiting reader feels — runs on the ordinary pool rather than
// behind the pinned writer. close is idempotent, so the deferred close is a
// no-op after it and the "closed on every exit" property is unchanged.
//
// Either way it closes through EndGenerationBulkLoad, which is the store's
// DEFERRED drain door: one bounded PASSIVE (which never waits for a reader) and
// the follow-up TRUNCATE handed to the maintenance lane
// (store_sqlite/bulk_load.go, EndGenerationBulkLoad → scheduleWALDrainAboveLine).
// The other door — FlushBulk — runs the TRUNCATE inline, waiting out the live
// readers of the generations underneath, which is exactly the wait a committed
// base's publication must not take.
//
// # Why it now covers the re-parse route too
//
// It used to cover the copy route only, because the re-parse route's payload
// write is not this builder's: it happens inside the index pass, which brackets
// its own shadow drain with the store's cold window (indexer.go,
// `bl.BeginBulkLoad()` … `bl.FlushBulk()`). BeginBulkLoad was already a no-op
// inside a held window, but FlushBulk closed whatever bulk connection it found
// — taking the window from its owner mid-payload, leaving EndGenerationBulkLoad
// inert so the residue gate never ran, and charging the pass a synchronous
// TRUNCATE. FlushBulk now leaves a generation-scoped window to its owner
// (store_sqlite/bulk_load.go, the `s.generationBulkLoad != 0` arm), so the
// bracket spans the pass as well and both routes get the shape.
//
// # A populated destination is a refusal only when the build writes the whole
// generation
//
// ErrGenerationBulkLoadPopulated says the destination already holds rows. On
// the COPY route that contradicts the predicate that chose the route — the
// store's check covers nodes AND edges, which is strictly wider than the
// builder's node probe, so an edges-only residue from a writer that vanished
// reaches here — and a whole-generation copy on top of that residue would
// publish a base that is neither generation zero's payload nor a re-parse of
// the tree. So the build fails and the reservation is retried from a clean
// generation. On the RE-PARSE route a populated destination is the ordinary
// recovery case (an adopted generation carrying partial payload from a vanished
// writer, which the pass re-derives in full), so it costs the window and
// nothing else.
//
// Every other refused begin is not an error either: an in-memory store has no
// log to spare and another bulk window may already own the pinned writer. In
// both cases the ordinary write path is correct, and losing a build because the
// store could not take a cheaper shape would be a worse answer than a slower
// build.
//
// It is not safe for concurrent use and does not need to be: open runs in the
// leader's payload preparation and close runs in the leader's own pre-publish
// hook or in its deferred build exit, all on one goroutine.
type generationBulkWindow struct {
	reparseLoader generationReparseBulkLoader
	loader        GenerationBulkLoader
	generationID  int64
	logger        *zap.Logger

	// wholeGeneration says this build materialises the destination generation
	// in one piece, which is what makes a populated destination a contradiction
	// rather than a recovery.
	wholeGeneration bool

	opened bool
}

// open takes the window for this build's generation, or reports why the build
// must stop. A refusal that is not a contradiction leaves opened false and the
// ordinary unbracketed write path in place.
type generationBulkCloserByID interface {
	EndGenerationBulkLoadFor(generationID int64) error
}

func (w *generationBulkWindow) open() error {
	return w.openContext(context.Background())
}

func (w *generationBulkWindow) openContext(ctx context.Context) error {
	if w == nil || w.loader == nil || w.opened {
		return nil
	}
	var opened bool
	var err error
	if w.reparseLoader != nil {
		opened, err = w.reparseLoader.BeginManagedDedicatedReparseBulkLoad(ctx, w.generationID)
	} else {
		opened, err = w.loader.BeginGenerationBulkLoad(w.generationID)
	}
	if err != nil {
		if w.reparseLoader != nil {
			return fmt.Errorf("indexer: managed reparse bulk admission: %w", err)
		}
		// A periodic PASSIVE checkpoint that did not yield inside its bound is
		// not an optional bulk-shape refusal: falling back would run the same
		// writes beside that checkpoint. Abort this physical attempt so the
		// coordinator's next poll can retry after the checkpoint has settled.
		if errors.Is(err, store_sqlite.ErrGenerationBulkCheckpointBusy) {
			return fmt.Errorf("indexer: generation bulk checkpoint coordination: %w", err)
		}
		if w.wholeGeneration && errors.Is(err, store_sqlite.ErrGenerationBulkLoadPopulated) {
			return fmt.Errorf("indexer: refuse to copy into generation %d over existing payload: %w",
				w.generationID, err)
		}
		if w.logger != nil {
			w.logger.Warn("generation bulk load refused",
				zap.Int64("generation", w.generationID), zap.Error(err))
		}
	}
	w.opened = opened
	return nil
}

// generationWindowSettleBudget bounds how long openSettling waits out bulk
// checkpoint coordination before it aborts the attempt after all: about two of
// the periodic PASSIVE's one-second windows.
const generationWindowSettleBudget = 2 * time.Second

// openSettling is openContext for a build that has written nothing yet, where
// a coordination refusal costs a pause rather than the attempt.
//
// The refusal is usually not a checkpoint at all. Every other build's open and
// close holds the store's checkpoint lease for a moment without an installed
// writer, so two builds that reach their windows together — a ref view and the
// committed-base publication its selection asked for, or a checkout's commit
// layer beside either — refuse each other for the millisecond or so the winner
// spends installing. Aborting there would throw the pass away, and the two
// drivers with no poll to retry on, a ref view's selection and the
// committed-base publisher, would report a failed selection and a failed
// publication. A retry moments later finds the winner installed (this build
// writes beside it, as on any refused begin) or gone (this build takes the
// window). Only a refusal that outlasts the budget aborts, for the reason
// openContext gives.
func (w *generationBulkWindow) openSettling(ctx context.Context) error {
	deadline := time.Now().Add(generationWindowSettleBudget)
	pause := 10 * time.Millisecond
	for {
		err := w.openContext(ctx)
		if !errors.Is(err, store_sqlite.ErrGenerationBulkCheckpointBusy) || time.Now().Add(pause).After(deadline) {
			return err
		}
		retry := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			retry.Stop()
			return ctx.Err()
		case <-retry.C:
		}
		pause = min(2*pause, 250*time.Millisecond)
	}
}

// close releases a window this build holds. It is idempotent and inert for a
// window that was never opened, which is what makes it safe both as the
// pre-publication release and as the deferred catch-all.
func (w *generationBulkWindow) close() error {
	if w == nil || !w.opened {
		return nil
	}
	w.opened = false
	var err error
	if closer, ok := w.loader.(generationBulkCloserByID); ok {
		err = closer.EndGenerationBulkLoadFor(w.generationID)
	} else {
		err = w.loader.EndGenerationBulkLoad()
	}
	if err != nil {
		return fmt.Errorf("indexer: close generation %d bulk load: %w", w.generationID, err)
	}
	return nil
}

// claimedBaseCopyPlan decides whether this initial committed base can be
// materialised by copying generation zero's rows instead of re-parsing the
// committed tree, and says why in one bounded, path-free sentence.
//
// Every clause is a refusal, and the order is cheapest-first: the whole
// predicate costs nothing at all on a store with no copy primitive, and at most
// two git shell-outs plus one inventory read otherwise. Pending contract inputs
// are the exception: they pass by themselves, so that refusal is given last, and
// only a copy that nothing else refuses waits for them. A false negative costs
// the re-parse this route exists to avoid; a false positive would publish a
// committed base that does not describe the committed tree, so each clause is
// written to refuse whenever it cannot prove its half.
//
// The five things that together make the copy sound:
//
//  1. a copy primitive exists at all, and the reserved generation is still
//     empty — a writer that vanished part way may have left rows behind, and
//     the copy materialises a whole generation rather than completing a
//     partial one. This clause reads nodes only, because it is a cheap
//     predicate and not the authority: the store re-proves emptiness over
//     nodes AND edges when the bulk window opens, and generationBulkWindow
//     turns that refusal into a failed build rather than an unbracketed write
//     onto the residue. Retained contract input state also requires reparse:
//     a copied primary actor must not coexist with an interrupted owner input;
//
//  2. generation zero recorded a CLEAN index at a known commit — the indexer
//     stamps repo_index_state.dirty at the end of every pass, so this is the
//     index's own statement about the bytes it read;
//
//     2a. generation zero's rows were produced by the EXTRACTOR VERSIONS this
//     reservation's identity claims. repo_index_state.extractor_versions and
//     the reservation identity are the same string from the same function
//     (index_state.go persistRepoIndexState marshals extractorVersionsSnapshot;
//     checkout_coordinator.go extractorVersionsFingerprint marshals the same
//     map), and they disagree exactly when generation zero is behind a version
//     bump — the window extractorVersionStaleLangSet exists to detect, in
//     which generation zero is still clean at HEAD and every other clause
//     passes. Copying then would publish old-extractor rows into a generation
//     whose catalog row claims the new versions, and the reuse guards compare
//     that identity, so the mislabelled base would be reused as current. The
//     re-parse route cannot have the problem: it extracts with the running
//     process's extractors. Neither ResolverVersion, ConfigHash nor
//     DependencyRevision is recorded in repo_index_state, so only this one
//     component of the identity can be proved from generation zero's row.
//     The installed async producer marker is separate: an accepted complete
//     primary receipt baseline can prove it, and is carried and rechecked by
//     the copy rather than invented from an extractor-version string;
//
//  3. the working tree still sits on exactly that commit and is PROVABLY
//     unmodified — git status --porcelain lists untracked files too, so an
//     untracked source file that generation zero indexed shows up here. The
//     probe reports "clean", "dirty" and "could not tell" as three distinct
//     answers, and only the first admits the copy: repoHeadAndDirty, which the
//     indexer's own freshness stamp uses, reports a failed status as NOT dirty
//     because a freshness stamp must never block indexing. That default is
//     wrong here — a status that timed out on a contended index lock would
//     admit a copy over a tracked-file edit made after generation zero's clean
//     pass — so this predicate uses its own prove-or-refuse probe;
//
//  4. the commit's tree is the tree this base reserved, and generation zero
//     carries payload at no path outside it.
//
// Clauses 2 and 3 are not redundant. The first says what generation zero read;
// the second says what is on disk now. Only both together say that the rows in
// generation zero describe the tree named by identity.TreeOID.
//
// There is deliberately NO "freshly allocated reservation" clause. Every claimed
// initial base arrives on a reservation an earlier call allocated — the
// revalidation at the head of this build returns the publication's own attempt
// state, never "allocated" — so such a clause would refuse the route in every
// case. Partial payload from a writer that vanished is handled where it is
// already handled: the runner abandons a generation that did not publish, and
// the copy itself re-derives the whole source generation rather than a delta of
// it.
// The returned index state is generation zero's own freshness provenance, and
// it is meaningful only when the copy is taken: it is what the copied
// generation records as its own, in place of the row an index pass would have
// written at the end of the pass the copy route does not run.
func (b *SparseGenerationBuilder) claimedBaseCopyPlan(
	ctx context.Context,
	handle *store_sqlite.Store,
	rootPath, repoPrefix, treeOID, extractorVersions string,
	copierPresent bool,
	copyRefused string,
) (bool, graph.RepoIndexState, string) {
	var none graph.RepoIndexState
	switch {
	case copyRefused != "":
		return false, none, copyRefused
	case !copierPresent:
		return false, none, "no generation copy primitive on this store"
	case rootPath == "" || treeOID == "":
		return false, none, "the reservation names no root or no tree"
	}
	if err := ctx.Err(); err != nil {
		return false, none, "the build was cancelled before the source plan"
	}
	if len(handle.GetRepoNodesLight(repoPrefix)) > 0 {
		return false, none, "the reserved generation already carries payload"
	}
	inputs, err := handle.ContractInputStatesForRepoContext(ctx, repoPrefix)
	if err != nil {
		return false, none, "the reserved generation contract input is unreadable"
	}
	if len(inputs) != 0 {
		return false, none, "the reserved generation carries interrupted contract input"
	}
	inputsPending := false
	state, reason := cleanInitialCopyState(b.Store, repoPrefix)
	if reason != "" {
		return false, none, reason
	}
	switch {
	case state.ExtractorVersions == "" || extractorVersions == "":
		return false, none, "generation zero recorded no extractor versions"
	case state.ExtractorVersions != extractorVersions:
		refusal := b.claimedContractCopyRefusal(ctx, state, extractorVersions)
		inputsPending = refusal == copyRefusedByPendingInputs
		if refusal != "" && !inputsPending {
			return false, none, refusal
		}
	}
	// A cut-short replacement, or a resolve or contract pass that never
	// ran, leaves a freshness row that does not describe generation zero's
	// graph. Owed enrichment alone does not: the copy is the same graph,
	// enriched later like generation zero.
	if generationZeroOwesStructure(b.Store.RepoWork(repoPrefix)) {
		return false, none, "generation zero has outstanding work"
	}
	head, clean, proved := claimedBaseWorkingTreeState(ctx, rootPath)
	switch {
	case head == "":
		return false, none, "the checkout has no readable HEAD"
	case !proved:
		return false, none, "the working tree's state could not be read"
	case !clean:
		return false, none, "the working tree has uncommitted changes"
	case head != state.IndexedSHA:
		return false, none, "the working tree moved since generation zero was indexed"
	}
	headTree, err := gitcmd.Output(ctx, rootPath, "rev-parse", "--verify", head+"^{tree}")
	switch {
	case err != nil || headTree == "":
		return false, none, "the committed tree of HEAD is unreadable"
	case headTree != treeOID:
		return false, none, "generation zero covers a different tree"
	}
	outside, err := b.generationZeroPathsOutsideTree(ctx, rootPath, repoPrefix, treeOID)
	switch {
	case err != nil:
		return false, none, "generation zero inventory is unreadable"
	case outside > 0:
		return false, none, "generation zero carries payload outside the committed tree"
	case inputsPending:
		return false, none, copyRefusedByPendingInputs
	}
	return true, state, "the working tree is clean at the reserved tree"
}

func cleanInitialCopyState(store *store_sqlite.Store, repoPrefix string) (graph.RepoIndexState, string) {
	state, found, err := store.AtGeneration(generationZero).GetRepoIndexState(repoPrefix)
	switch {
	case err != nil:
		return graph.RepoIndexState{}, "generation zero index provenance is unreadable"
	case !found || state.IndexedSHA == "":
		return graph.RepoIndexState{}, "generation zero recorded no index provenance"
	case state.Dirty:
		return graph.RepoIndexState{}, "generation zero indexed a dirty working tree"
	}
	return state, ""
}

// claimedBaseWorkingTreeState answers "what commit is this checkout on, and is
// it modified" with THREE outcomes rather than two: clean, modified, and could
// not tell.
//
// repoHeadAndDirty, the indexer's own probe, collapses the third into "clean"
// on purpose — it feeds a freshness stamp, and a stamp that refused to be
// written because git status timed out would block indexing for no gain. A
// route that publishes a committed base out of working-copy rows cannot take
// that default: `git --no-optional-locks status --porcelain` fails on a
// contended index lock, a permission error or its own timeout, and every one of
// those leaves a tracked-file edit invisible while HEAD, the tree and the
// containment check all still agree. So an unreadable status is reported as
// unproved and the caller refuses.
//
// proved is false whenever either shell-out failed. head is empty only when
// HEAD itself is unreadable, which the caller reports separately so the two
// refusals stay distinguishable in the log.
func claimedBaseWorkingTreeState(ctx context.Context, rootPath string) (head string, clean, proved bool) {
	probe, cancel := context.WithTimeout(ctx, claimedBaseGitProbeTimeout)
	defer cancel()
	head, err := gitcmd.Output(probe, rootPath, "rev-parse", "HEAD")
	if err != nil || head == "" {
		return "", false, false
	}
	changed, err := workingTreeChanged(probe, rootPath)
	if err != nil {
		return head, false, false
	}
	return head, !changed, true
}

// claimedBaseGitProbeTimeout bounds the predicate's own shell-outs. It matches
// the indexer's freshness probe: long enough for a large repository's status,
// short enough that a wedged git sends the build back to the re-parse instead
// of stalling it.
const claimedBaseGitProbeTimeout = 5 * time.Second

// generationZeroPathsOutsideTree counts the files generation zero carries
// payload for that the committed tree does not contain.
//
// A clean status is necessary but not sufficient: git says nothing about a
// path it ignores, and the working-copy index admits files by its own rules.
// A single such file would make the copied base claim a path the committed
// tree has no bytes for, so its presence sends the build back to the re-parse.
// The check reads names only — no blob is opened on either side.
func (b *SparseGenerationBuilder) generationZeroPathsOutsideTree(
	ctx context.Context,
	rootPath, repoPrefix, treeOID string,
) (int, error) {
	out, err := gitcmd.Output(ctx, rootPath, "ls-tree", "-r", "--name-only", "--full-tree", "-z", treeOID)
	if err != nil {
		return 0, err
	}
	tree := make(map[string]struct{})
	for _, name := range strings.Split(out, "\x00") {
		if name != "" {
			tree[name] = struct{}{}
		}
	}
	rows, err := b.Store.AtGeneration(generationZero).FileMetasForRepo(repoPrefix)
	if err != nil {
		return 0, err
	}
	outside := 0
	for _, row := range rows {
		rel, owned := builderRelPath(repoPrefix, row.FilePath)
		if !owned {
			outside++
			continue
		}
		if _, carried := tree[rel]; !carried {
			outside++
		}
	}
	return outside, nil
}

// prepareCopiedDedicatedBase is the copy route's payload production.
//
// It occupies exactly the slot the git-tree preparation occupies, which is why
// the rest of the reserved-generation lifecycle is untouched: the flight, the
// abandonment of a half-written generation, the failure notification, the mask
// derivation, the producer declaration and the publication all run as they do
// on the re-parse route. Only the bytes' origin changes.
//
// The returned plan is deliberately EMPTY. buildPlan.indexed is the file set a
// PASS walks, and this route runs no pass — the runner's own contract is that
// a freshly allocated generation with nothing to index skips runPass. The
// masks are not derived from the plan either: writeMasks reads the generation's
// own file inventory and node set back out of the handle, so the copied payload
// produces exactly the replacement claims its own rows justify.
// The native copier commits private pages without a long-lived bulk lease.
// Publication uses the same witness that admitted each of those pages.
func (b *SparseGenerationBuilder) prepareCopiedDedicatedBase(
	copier GenerationPayloadCopier,
	repoPrefix string,
	generationID int64,
	handle *store_sqlite.Store,
	zeroState graph.RepoIndexState,
	witness *store_sqlite.PayloadInputWitness,
) generationPayloadPreparation {
	return func(ctx context.Context) (source.ContentSource, buildPlan, BuildReport, error) {
		var counts GenerationCopyCounts
		var err error
		if native, ok := copier.(*store_sqlite.Store); ok {
			counts, err = native.CopyPayloadGenerationCooperatively(ctx, generationID, witness, func(y *store_sqlite.GenerationCopyYield) {
				firstCopySettled(ctx)()
				b.Logger.Info("initial committed base copy yielded a page",
					zap.Int64("generation", generationID), zap.String("operation", y.Operation),
					zap.String("queued_operation", y.Writer), zap.Int("queued_writers", y.QueuedWriters),
					zap.Int("committed_steps", y.Steps), zap.Int64("committed_rows", y.Rows))
			})
			if errors.Is(err, store_sqlite.ErrPayloadInputChanged) || errors.Is(err, store_sqlite.ErrWarmupWALPressure) {
				return nil, buildPlan{}, BuildReport{}, fmt.Errorf("%w: %w", store_sqlite.ErrInitialCopyAbandoned, err)
			}
		} else {
			counts, err = copier.CopyPayloadGeneration(ctx, generationZero, generationID, repoPrefix)
		}
		if err != nil {
			return nil, buildPlan{}, BuildReport{}, fmt.Errorf("indexer: copy generation %d into claimed base %d: %w",
				generationZero, generationID, err)
		}
		if err := ctx.Err(); err != nil {
			return nil, buildPlan{}, BuildReport{}, err
		}
		// The copied transaction, not the earlier source-plan observation,
		// must carry the accepted census used to bridge the producer marker.
		// A mutation racing the copy must fail, never publish a legacy positive.
		if b.contractCoreRuntime != nil {
			if err := claimedContractCopyBaseline(ctx, handle, repoPrefix); err != nil {
				return nil, buildPlan{}, BuildReport{}, err
			}
		}
		if err := writeCopiedGenerationIndexState(handle, repoPrefix, zeroState, counts); err != nil {
			return nil, buildPlan{}, BuildReport{}, err
		}
		report, err := copiedDedicatedBaseReport(handle, repoPrefix)
		if err != nil {
			return nil, buildPlan{}, BuildReport{}, err
		}
		report.NodeCount, report.EdgeCount = int(counts.Nodes), int(counts.Edges)
		return copiedGenerationSource{identity: fmt.Sprintf("generation-copy:%d->%d", generationZero, generationID)},
			buildPlan{}, report, nil
	}
}

// writeCopiedGenerationIndexState gives the copied generation the freshness
// provenance every re-parsed generation gets.
//
// repo_index_state is a per-generation sidecar (`view_gen` is part of its key),
// and the only writer of a generation's row is the tail of an index pass. The
// copy route runs no pass, so without this the copied base would be the one
// committed base in the store that cannot say which commit it describes, how
// many rows it carries, or which extractor versions produced them — and that
// row is exactly what this route's own predicate reads out of generation zero
// to decide whether a later base may be copied again.
//
// The values are generation zero's, which is sound precisely because the copy
// was admitted: the predicate proved generation zero indexed a CLEAN tree at
// this checkout's current HEAD, and that HEAD's tree is the tree this
// reservation names. IndexedAt is re-stamped to now because it describes when
// these rows landed in THIS generation. The counts are the copier's report of
// what it moved rather than a re-count of the destination: a full re-count of a
// freshly written generation is the one read this route exists to avoid, and
// the file inventory the build report carries is read back from the destination
// either way.
//
// A store that cannot record index state (the in-memory graph does not
// implement the writer) is not an error here, exactly as it is not an error at
// the end of a pass.
func writeCopiedGenerationIndexState(
	handle *store_sqlite.Store,
	repoPrefix string,
	zeroState graph.RepoIndexState,
	counts GenerationCopyCounts,
) error {
	writer, ok := graph.Store(handle).(graph.RepoIndexStateWriter)
	if !ok {
		return nil
	}
	state := zeroState
	state.RepoPrefix = repoPrefix
	state.IndexedAt = time.Now().Unix()
	state.NodeCount, state.EdgeCount = int(counts.Nodes), int(counts.Edges)
	if err := writer.SetRepoIndexState(state); err != nil {
		return fmt.Errorf("indexer: record copied generation %d index state: %w", handle.ViewGeneration(), err)
	}
	return nil
}

// copiedDedicatedBaseReport describes what the copy actually landed, read back
// from the destination generation rather than taken from the copier's own
// counts. A report that says what the generation carries is the only kind a
// later reader can check.
func copiedDedicatedBaseReport(handle *store_sqlite.Store, repoPrefix string) (BuildReport, error) {
	rows, err := handle.FileMetasForRepo(repoPrefix)
	if err != nil {
		return BuildReport{}, fmt.Errorf("indexer: read copied generation inventory: %w", err)
	}
	report := BuildReport{IndexedPaths: make([]string, 0, len(rows))}
	for _, row := range rows {
		rel, owned := builderRelPath(repoPrefix, row.FilePath)
		if !owned {
			continue
		}
		report.IndexedPaths = append(report.IndexedPaths, rel)
		if row.Size > 0 {
			report.SourceBytes += int64(row.Size)
		}
	}
	report.AddedFiles = len(report.IndexedPaths)
	return report, nil
}

// copiedGenerationSource stands in for the content source a parse would have
// read. The copy route walks no files: the payload it publishes came out of
// generation zero's rows, not out of a tree. It exists because the runner
// requires a non-nil source to own and close, and it answers every content
// request with source.ErrNotInSource rather than pretending to hold bytes.
type copiedGenerationSource struct{ identity string }

func (s copiedGenerationSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	return nil, source.FileMeta{}, fmt.Errorf("%s: a copied generation holds no bytes: %w", path, source.ErrNotInSource)
}

func (s copiedGenerationSource) Stat(path string) (source.FileMeta, error) {
	return source.FileMeta{}, fmt.Errorf("%s: a copied generation holds no bytes: %w", path, source.ErrNotInSource)
}

func (s copiedGenerationSource) Walk(context.Context, func(source.FileMeta) error) error { return nil }

func (s copiedGenerationSource) Identity() string { return s.identity }

func (s copiedGenerationSource) Close() error { return nil }

// generationZeroOwesStructure reports whether a repository's records say its
// generation-zero graph is incomplete: a re-track record, or a deferred
// resolve or contract pass.
func generationZeroOwesStructure(rows []graph.RepoWork) bool {
	for _, row := range rows {
		switch row.Kind {
		case graph.RepoWorkRetrack:
			return true
		case graph.RepoWorkDeferredPasses:
			if row.HasPass(graph.DeferredPassResolve) || row.HasPass(graph.DeferredPassContracts) {
				return true
			}
		}
	}
	return false
}
