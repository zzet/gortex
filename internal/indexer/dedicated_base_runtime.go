package indexer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

var errDedicatedBaseRuntimeInput = errors.New("invalid dedicated base runtime input")
var errDedicatedBaseAdvanceRequired = errors.New("dedicated base requires incremental advancement")

// dedicatedBaseAdvanceRequiredError leaves desire and the active pointer intact.
// The initial seed primitive must never become a full rebuild on every commit.
type dedicatedBaseAdvanceRequiredError struct {
	GraphID            string
	ActiveGenerationID int64
	Active, Observed   store_sqlite.DedicatedBaseIdentity
}

func (e *dedicatedBaseAdvanceRequiredError) Error() string {
	return fmt.Sprintf("%v: graph %s active generation %d", errDedicatedBaseAdvanceRequired, e.GraphID, e.ActiveGenerationID)
}

func (e *dedicatedBaseAdvanceRequiredError) Unwrap() error { return errDedicatedBaseAdvanceRequired }

// dedicatedBaseRuntime must live with the daemon/MultiIndexer, not a trigger or
// replaceable publisher. Its graph gates span authority replacement and all
// observation callers. It retains no observed config, builder or content source.
// Startup must call it directly, not through a gate that startup itself opens.
type dedicatedBaseRuntime struct {
	store *store_sqlite.Store
	// leases is the SHARED view-lease domain — the lifecycle's own manager,
	// the one request readers and retirement already agree on. It is held so
	// advancement triggers cannot invent a private one: ensureCurrent refuses a
	// nil manager outright (dedicated_base_advance.go), and a runtime-local
	// manager would leave every advance invisible to retirement while
	// ensureObserved's nil-lease branch degrades it to a full root.
	leases               *graphview.LeaseManager
	mu                   sync.Mutex
	gates                map[string]*dedicatedBaseObservationGate
	ownerAdmissions      map[string]*dedicatedBaseOwnerAdmission
	admittedActors       int
	admissionClosed      bool
	admissionDrain       chan struct{}
	admissionDrainClosed bool
}

// DedicatedBaseRuntime is the process-wide handle on that runtime: the single
// publisher owner a server stack constructs once, over the store it opened and
// the lease manager its lifecycle already shares with request readers and
// retirement. It is what CheckoutLifecycle.SetDedicatedBaseCleanupRuntime
// installs, and the same value every later publication trigger must reach —
// never a per-trigger or per-build value.
type DedicatedBaseRuntime struct {
	*dedicatedBaseRuntime

	// publicationMu guards the cancellation registry below. It is the outer
	// handle's own lock, deliberately separate from the runtime's: registering
	// a cancellation is not an admission and must not contend with one.
	publicationMu sync.Mutex
	// publicationStops cancels the publication drivers this runtime admitted.
	//
	// CheckoutLifecycle.Close closes publisher admission FIRST and joins the
	// publisher drain LAST, and an admitted publication counts as an admitted
	// actor for its whole length — the physical build included. Without a way
	// to tell a running publication to stop, that join is unbounded: a cold
	// start interrupted by a shutdown would hold teardown for the length of a
	// full index. Closing admission cancels every registered driver, so the
	// build unwinds and the drain completes.
	publicationStops map[uint64]context.CancelFunc
	publicationNext  uint64
	publicationsOff  bool
}

// publicationContext derives a context that is canceled when this runtime's
// admission closes. The returned release detaches the registration; both it
// and the cancel are idempotent.
func (r *DedicatedBaseRuntime) publicationContext(parent context.Context) (context.Context, context.CancelFunc, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if r == nil {
		cancel()
		return ctx, cancel, func() {}
	}
	r.publicationMu.Lock()
	if r.publicationsOff {
		r.publicationMu.Unlock()
		cancel()
		return ctx, cancel, func() {}
	}
	if r.publicationStops == nil {
		r.publicationStops = map[uint64]context.CancelFunc{}
	}
	r.publicationNext++
	id := r.publicationNext
	r.publicationStops[id] = cancel
	r.publicationMu.Unlock()
	release := func() {
		r.publicationMu.Lock()
		delete(r.publicationStops, id)
		r.publicationMu.Unlock()
	}
	return ctx, cancel, release
}

// CloseDedicatedBaseAdmission shadows the embedded runtime's method so the
// shutdown path reaches the publication cancellations before it starts waiting
// on the drain, and so a typed-nil handle degrades instead of panicking.
//
// A typed nil cannot be produced by NewDedicatedBaseRuntime, but the
// installation seam compares an INTERFACE to nil, so a caller that hands it
// (*DedicatedBaseRuntime)(nil) passes that guard and would otherwise promote a
// method through a nil embedded pointer at shutdown.
func (r *DedicatedBaseRuntime) CloseDedicatedBaseAdmission() <-chan struct{} {
	if r == nil {
		return repositoryAlreadyDrained
	}
	r.publicationMu.Lock()
	r.publicationsOff = true
	stops := make([]context.CancelFunc, 0, len(r.publicationStops))
	for _, stop := range r.publicationStops {
		stops = append(stops, stop)
	}
	r.publicationStops = nil
	r.publicationMu.Unlock()
	for _, stop := range stops {
		stop()
	}
	if r.dedicatedBaseRuntime == nil {
		return repositoryAlreadyDrained
	}
	drain := r.dedicatedBaseRuntime.CloseDedicatedBaseAdmission()
	// Whether shutdown has to WAIT here is the fact worth counting, and this
	// is the only place it is observable: the channel is closed under the
	// runtime's lock before it is returned, so a drain that is already closed
	// when we look had no admitted actors left. A publication that finishes
	// between the return and this select is labelled "waited", which
	// over-reports the slow case and never under-reports it — the direction a
	// shutdown-latency counter has to err in.
	select {
	case <-drain:
		viewmetrics.Count(viewmetrics.DedicatedBaseDrainTotal, viewmetrics.DrainImmediate)
	default:
		viewmetrics.Count(viewmetrics.DedicatedBaseDrainTotal, viewmetrics.DrainWaited)
	}
	return drain
}

// RegisterDedicatedBaseOwner, CloseDedicatedBaseOwner and
// FinalizeDedicatedBaseOwner shadow their promoted counterparts for the same
// typed-nil reason. Each refuses rather than degrading: registering or closing
// an owner against a handle that carries no runtime is a wiring defect, and a
// silent success would leave the publisher half unowned exactly as a nil
// installation would.
func (r *DedicatedBaseRuntime) RegisterDedicatedBaseOwner(graphID string, owner store_sqlite.DedicatedBaseOwner) error {
	if r == nil || r.dedicatedBaseRuntime == nil {
		return fmt.Errorf("%w: registration requires an installed runtime", errDedicatedBaseRuntimeInput)
	}
	return r.dedicatedBaseRuntime.RegisterDedicatedBaseOwner(graphID, owner)
}

func (r *DedicatedBaseRuntime) CloseDedicatedBaseOwner(graphID string, owner store_sqlite.DedicatedBaseOwner) (<-chan struct{}, error) {
	if r == nil || r.dedicatedBaseRuntime == nil {
		return nil, fmt.Errorf("%w: closing requires an installed runtime", errDedicatedBaseRuntimeInput)
	}
	return r.dedicatedBaseRuntime.CloseDedicatedBaseOwner(graphID, owner)
}

func (r *DedicatedBaseRuntime) FinalizeDedicatedBaseOwner(graphID string, owner store_sqlite.DedicatedBaseOwner, drained <-chan struct{}) error {
	if r == nil || r.dedicatedBaseRuntime == nil {
		return fmt.Errorf("%w: finalization requires an installed runtime", errDedicatedBaseRuntimeInput)
	}
	return r.dedicatedBaseRuntime.FinalizeDedicatedBaseOwner(graphID, owner, drained)
}

// NewDedicatedBaseRuntime builds that one runtime. Both inputs are mandatory
// and neither has a safe default: a nil store cannot acquire authority, and a
// substituted lease manager silently degrades advancement (see the leases
// field). Callers install the result before any owner can be registered —
// SetDedicatedBaseCleanupRuntime refuses a late installation.
func NewDedicatedBaseRuntime(store *store_sqlite.Store, leases *graphview.LeaseManager) (*DedicatedBaseRuntime, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: publisher runtime requires the stack's store", errDedicatedBaseRuntimeInput)
	}
	if leases == nil {
		return nil, fmt.Errorf("%w: publisher runtime requires the shared view leases", errDedicatedBaseRuntimeInput)
	}
	return &DedicatedBaseRuntime{dedicatedBaseRuntime: &dedicatedBaseRuntime{store: store, leases: leases}}, nil
}

// ViewLeases exposes the shared lease domain this runtime was installed with,
// so a caller can prove it is the lifecycle's manager rather than a private one.
func (r *DedicatedBaseRuntime) ViewLeases() *graphview.LeaseManager {
	if r == nil || r.dedicatedBaseRuntime == nil {
		return nil
	}
	return r.leases
}

type dedicatedBaseObservationGate struct {
	token chan struct{}
	refs  int
}

type dedicatedBasePublisher struct {
	runtime   *dedicatedBaseRuntime
	authority store_sqlite.DedicatedBaseAuthority
	admission *dedicatedBaseOwnerAdmission
}

// All fields must come from one fresh observation made inside ensureInitial's
// callback. Builder.Config (including referenced slices/maps) must remain an
// immutable snapshot for this call's build; copying its struct is not a freeze.
// Identity must include all output-affecting workspace/project configuration.
type dedicatedBaseObservation struct {
	Identity                   store_sqlite.DedicatedBaseIdentity
	ExpectedActiveGenerationID int64
	RootPath                   string
	WorkspaceID                string
	ProjectID                  string
	ProvenanceCommitOID        string
	CreatedAt                  int64
	Builder                    SparseGenerationBuilder
	PrePublish                 func(context.Context, int64) error
	// HeldBy is ClaimedDedicatedBaseRequest.HeldBy.
	HeldBy func() []string
	// InputsRenewed is ClaimedDedicatedBaseRequest.InputsRenewed.
	InputsRenewed func() bool
}

type dedicatedBaseResult struct {
	Claim    store_sqlite.DedicatedBaseBuildClaim
	Report   BuildReport
	Adoption store_sqlite.DedicatedBaseAdoption
}

func (r *dedicatedBaseRuntime) acquire(ctx context.Context, graphID string) (func(), error) {
	if r == nil || ctx == nil || graphID == "" {
		return nil, fmt.Errorf("%w: graph gate requires runtime, context and graph", errDedicatedBaseRuntimeInput)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.gates == nil {
		r.gates = make(map[string]*dedicatedBaseObservationGate)
	}
	g := r.gates[graphID]
	if g == nil {
		g = &dedicatedBaseObservationGate{token: make(chan struct{}, 1)}
		g.token <- struct{}{}
		r.gates[graphID] = g
	}
	g.refs++ // Includes queued waiters, preventing idle cleanup from splitting a gate.
	r.mu.Unlock()
	drop := func() {
		r.mu.Lock()
		g.refs--
		if g.refs == 0 {
			delete(r.gates, graphID)
		}
		r.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case <-g.token:
		if err := ctx.Err(); err != nil {
			g.token <- struct{}{}
			drop()
			return nil, err
		}
	}
	var once sync.Once
	return func() { once.Do(func() { g.token <- struct{}{}; drop() }) }, nil
}

// install is an owner-installation operation, NEVER a per-poll operation. The
// canonical owner and explicit expected authority fence come from its caller.
func (r *dedicatedBaseRuntime) install(ctx context.Context, req store_sqlite.AcquireDedicatedBaseAuthorityRequest) (*dedicatedBasePublisher, error) {
	if r == nil || r.store == nil {
		return nil, fmt.Errorf("%w: installation requires a store", errDedicatedBaseRuntimeInput)
	}
	actorRelease, admission, err := r.admitOwnerState(ctx, req.GraphID, req.Owner, nil)
	if err != nil {
		return nil, err
	}
	defer actorRelease()
	release, err := r.acquire(ctx, req.GraphID)
	if err != nil {
		return nil, err
	}
	defer release()
	authority, err := r.store.Catalog().AcquireDedicatedBaseAuthority(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := r.confirmOwner(req.GraphID, authority.Owner); err != nil {
		return nil, err
	}
	return &dedicatedBasePublisher{runtime: r, authority: authority, admission: admission}, nil
}

func (p *dedicatedBasePublisher) ensureObserved(ctx context.Context, observe func(context.Context) (dedicatedBaseObservation, error), leases *graphview.LeaseManager) (dedicatedBaseResult, error) {
	var out dedicatedBaseResult
	if p == nil || p.runtime == nil || p.runtime.store == nil || observe == nil {
		return out, fmt.Errorf("%w: ensure requires publisher, store and observer", errDedicatedBaseRuntimeInput)
	}
	r := p.runtime
	actorRelease, _, err := r.admitOwnerState(ctx, p.authority.GraphID, p.authority.Owner, p.admission)
	if err != nil {
		return out, err
	}
	defer actorRelease()
	release, err := r.acquire(ctx, p.authority.GraphID)
	if err != nil {
		return out, err
	}
	// Idempotent release also handles errors and panics in caller observation.
	defer release()
	catalog := r.store.Catalog()
	publication, found, err := catalog.DedicatedBasePublication(ctx, p.authority.GraphID)
	if err != nil {
		return out, err
	}
	if !found || publication.Desire.Authority != p.authority {
		return out, fmt.Errorf("%w: publisher authority changed", store_sqlite.ErrCatalogStaleGuard)
	}
	if err := r.confirmOwner(p.authority.GraphID, p.authority.Owner); err != nil {
		return out, err
	}
	observation, err := observe(ctx)
	if err != nil {
		return out, err
	}
	identity := observation.Identity
	if identity.TreeOID == "" || identity.ConfigHash == "" || identity.ExtractorVersions == "" || identity.ResolverVersion == "" ||
		observation.Builder.Store != r.store || observation.Builder.Registry == nil || observation.Builder.Logger == nil {
		return out, fmt.Errorf("%w: observation requires complete identity and a builder on this store", errDedicatedBaseRuntimeInput)
	}
	graph, found, err := catalog.GetDedicatedGraph(ctx, p.authority.GraphID)
	if err != nil {
		return out, err
	}
	if !found || graph.ActiveGenerationID != observation.ExpectedActiveGenerationID {
		return out, fmt.Errorf("%w: observed active generation changed", store_sqlite.ErrCatalogStaleGuard)
	}
	var parentID int64
	if graph.ActiveGenerationID > 0 {
		active, found, err := catalog.GetViewGeneration(ctx, graph.ActiveGenerationID)
		if err != nil {
			return out, err
		}
		if !found {
			return out, fmt.Errorf("%w: active generation missing", store_sqlite.ErrDedicatedBaseCandidate)
		}
		activeIdentity := store_sqlite.DedicatedBaseIdentity{TreeOID: active.TreeOID, ConfigHash: active.ConfigHash,
			ExtractorVersions: active.ExtractorVersions, ResolverVersion: active.ResolverVersion,
			DependencyRevision: active.DependencyRevision}
		if activeIdentity != identity && leases == nil {
			return out, &dedicatedBaseAdvanceRequiredError{GraphID: p.authority.GraphID,
				ActiveGenerationID: active.GenerationID, Active: activeIdentity, Observed: identity}
		}
		if leases == nil && (active.BaseGenerationID != 0 || active.LayerID != "" || active.LowerViewFingerprint != "") {
			return out, fmt.Errorf("%w: initial runtime cannot consume active ancestry", store_sqlite.ErrDedicatedBaseCandidate)
		}
		if activeIdentity != identity && !bareOwnerRecovery(ctx, p.authority.RepoPrefix) {
			parentID, err = dedicatedBaseParentForAdvance(ctx, catalog, p.authority, active, identity)
			if err != nil {
				return out, err
			}
		}
	}
	// The runtime gate covers its own adoption calls, but external publishers
	// still require the catalog's authority/desire/active-pointer CAS fences.
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: p.authority, ExpectedDesiredEpoch: publication.Desire.Epoch, Identity: identity,
	})
	if err != nil {
		return out, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return out, fmt.Errorf("indexer: generate dedicated base attempt token: %w", err)
	}
	claimRequest := store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, ExpectedActiveGenerationID: graph.ActiveGenerationID, AttemptToken: hex.EncodeToString(token[:]),
		ProvenanceCommitOID: observation.ProvenanceCommitOID, CreatedAt: observation.CreatedAt,
		BaseGenerationID: parentID,
	}
	if parentID > 0 {
		claimRequest.LayerID = fmt.Sprintf("dedicated-delta:%d", parentID)
		claimRequest.LowerViewFingerprint = fmt.Sprintf("dedicated:%s:%d", p.authority.GraphID, parentID)
	}
	out.Claim, err = catalog.ClaimDedicatedBaseBuild(ctx, claimRequest)
	if err != nil {
		return out, err
	}
	// Both the ordinary claim and the copy fallback can drop the last
	// reference to a failed generation. Retire only after a successful bind.
	retirePrevious := func(previous store_sqlite.DedicatedBaseBuildClaim, state string, current store_sqlite.DedicatedBaseBuildClaim) {
		var inUse func(int64) bool
		if r.leases != nil {
			inUse = r.leases.InUse
		}
		if retired, retireErr := retireReplacedDedicatedClaim(ctx, r.store, previous, state, current, inUse); retireErr != nil {
			observation.Builder.Logger.Warn("dedicated base: could not retire a replaced failed claim; the retirement sweep collects it",
				zap.Int64("generation", previous.GenerationID), zap.Error(retireErr))
		} else if retired {
			observation.Builder.Logger.Info("dedicated base: retired a replaced failed claim",
				zap.Int64("generation", previous.GenerationID), zap.Int64("claim", current.GenerationID))
		}
	}
	retirePrevious(publication.Claim, publication.AttemptState, out.Claim)
	if leases == nil && (out.Claim.BaseGenerationID != 0 || out.Claim.LayerID != "" || out.Claim.LowerViewFingerprint != "") {
		return out, fmt.Errorf("%w: initial runtime cannot consume a claimed delta", store_sqlite.ErrDedicatedBaseCandidate)
	}
	release() // No graph observation gate across physical work or follower waits.
	id, report, err := p.buildObservedClaim(ctx, observation, out.Claim, leases)
	if errors.Is(err, store_sqlite.ErrInitialCopyAbandoned) && ctx.Err() == nil && out.Claim.BaseGenerationID == 0 {
		// The flight failed its generation before waking followers. Rebind
		// once under the original desire and active-pointer guards. Never
		// re-index over partial pages, or retry on a new owner or desire.
		observation.Builder.Logger.Info("discarding interrupted or stale initial copy",
			zap.Int64("generation", out.Claim.GenerationID), zap.Error(err))
		if _, err := rand.Read(token[:]); err != nil {
			return out, fmt.Errorf("indexer: generate replacement base token: %w", err)
		}
		claimRequest.AttemptToken = hex.EncodeToString(token[:])
		claimRequest.BaseGenerationID, claimRequest.LayerID, claimRequest.LowerViewFingerprint = 0, "", ""
		fresh, claimErr := catalog.ClaimDedicatedBaseBuild(ctx, claimRequest)
		if claimErr != nil {
			return out, claimErr
		}
		if fresh.GenerationID == out.Claim.GenerationID {
			return out, err
		}
		retirePrevious(out.Claim, "failed", fresh)
		out.Claim = fresh
		if fresh.BaseGenerationID != 0 {
			id, report, err = p.buildObservedClaim(ctx, observation, fresh, leases)
		} else {
			request := p.initialBaseRequest(observation, fresh)
			id, report, err = observation.Builder.buildClaimedBaseWithRetry(ctx, request, "the previous initial copy lost its source or cursor")
		}
	}
	out.Report = report
	if err != nil {
		// A canceled flight follower does not own the physical attempt. Never
		// blanket-call FailDedicatedBaseBuild here; return the claim for diagnosis.
		return out, err
	}
	if id != out.Claim.GenerationID {
		return out, fmt.Errorf("%w: builder returned a different generation", store_sqlite.ErrDedicatedBaseCandidate)
	}
	adoptRelease, err := r.acquire(ctx, p.authority.GraphID)
	if err != nil {
		return out, err
	}
	defer adoptRelease()
	// Every successful path, including ready replay and followers, reaches this
	// same guard. A PrePublish callback cannot replace final adoption fencing.
	out.Adoption, err = catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: out.Claim})
	if err != nil {
		return out, err
	}
	recordDedicatedBaseAdoption(out)
	return out, nil
}

// recordDedicatedBaseAdoption is the committed-base path's counter seam.
//
// It sits after adoption rather than beside the claim on purpose: a claim that
// never reaches adoption published nothing, and counting it would make the
// reuse ratio count attempts instead of outcomes. It is also the ONE place
// this is emitted — ensureInitial and ensureCurrent both funnel through
// ensureObserved, so a second seam would double-count the warm path.
//
// The two series answer different questions and are both recorded for every
// adoption that is not a replay:
//
//   - DedicatedBaseClaimTotal is the cost axis. Reused is the catalog's
//     adopted-replay path (zero catalog DML, no build); coalesced joined a
//     build that was already running; built paid for a physical pass. Exactly
//     one is recorded, in that order, because a replay is also trivially
//     "not a physical build" and the stronger fact is the useful one.
//   - DedicatedBasePublishTotal is the shape axis, and a replay is excluded
//     from it deliberately: re-adopting the active generation publishes
//     nothing, so counting it as a root would report a full re-index that
//     never happened.
func recordDedicatedBaseAdoption(out dedicatedBaseResult) {
	switch {
	case out.Adoption.AlreadyAdopted:
		viewmetrics.Count(viewmetrics.DedicatedBaseClaimTotal, viewmetrics.DedicatedBaseReused)
		return
	case out.Report.Coalesced:
		viewmetrics.Count(viewmetrics.DedicatedBaseClaimTotal, viewmetrics.DedicatedBaseCoalesced)
	default:
		viewmetrics.Count(viewmetrics.DedicatedBaseClaimTotal, viewmetrics.DedicatedBaseBuilt)
	}
	shape := viewmetrics.DedicatedBaseRoot
	if out.Claim.BaseGenerationID != 0 {
		shape = viewmetrics.DedicatedBaseDelta
	}
	viewmetrics.Count(viewmetrics.DedicatedBasePublishTotal, shape)
	if out.Report.ClosureTruncated {
		// A knowingly incomplete committed generation: the affected closure
		// hit its dependent or declared cap (a closure cut, dependent or
		// declared — dependents past the cut keep stale payload from below,
		// and unread declared files may leave references unresolved). It rides
		// here rather than in a log line alone because the count is the only
		// way to see it happening across a sustained workload.
		viewmetrics.Count(viewmetrics.DedicatedBaseClosureTruncatedTotal)
	}
}
