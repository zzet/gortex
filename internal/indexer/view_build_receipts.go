package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"
)

// BuildLaneRequest identifies a request, not a promise of admission. IDs are
// local to one gate. TargetID is a checkout or ref-view ID, never a path/ref.
type BuildLaneRequest struct {
	AttemptID        uint64 `json:"attempt_id"`
	Kind             string `json:"kind"`
	TargetID         string `json:"target_id"`
	OriginalPriority string `json:"original_priority"`
	PromotedBy       string `json:"promoted_by,omitempty"`
	PromotedAtUnixMS int64  `json:"promoted_at_unix_ms,omitempty"`
}

// BuildPayloadStatus separates observed work from committed milestones.
// Neither a phase nor a reservation is a cursor or evidence of suspension.
type BuildPayloadStatus struct {
	GenerationID   int64  `json:"generation_id,omitempty"`
	BaseGeneration int64  `json:"base_generation"`
	Tree           string `json:"tree,omitempty"`
	InputID        string `json:"input_id"`
	Phase          string `json:"phase"`
	PhaseAtUnixMS  int64  `json:"phase_at_unix_ms"`
	CommittedStage string `json:"committed_stage,omitempty"`
	Failure        string `json:"failure,omitempty"`
	RestartOf      uint64 `json:"restart_of,omitempty"`
}

// BuildAttemptStatus is one admitted attempt. Route IDs are set only after
// adoption, not on publication of a private payload or an unchanged view hit.
type BuildAttemptStatus struct {
	BuildLaneRequest
	GrantedAtUnixMS        int64                `json:"granted_at_unix_ms"`
	YieldRequestedAtUnixMS int64                `json:"yield_requested_at_unix_ms,omitempty"`
	YieldRequestedBy       *BuildLaneRequest    `json:"yield_requested_by,omitempty"`
	Outcome                string               `json:"outcome"`
	Cause                  string               `json:"cause,omitempty"`
	Commit                 *BuildPayloadStatus  `json:"commit,omitempty"`
	ParentRefused          *CommitParentRefusal `json:"parent_refused,omitempty"`
	Dirty                  *BuildPayloadStatus  `json:"dirty,omitempty"`
	RouteCommit            int64                `json:"route_commit,omitempty"`
	RouteDirty             int64                `json:"route_dirty,omitempty"`
}

// CommitParentRefusal names a committed layer that was closer to the target than
// the base the attempt built over, and why the attempt could not use it.
type CommitParentRefusal struct {
	GenerationID int64  `json:"generation_id"`
	Reason       string `json:"reason"`
}

const recentBuildLimit = 8

type buildAttemptKey struct{}

type buildAttempt struct {
	// Demand is the same one-place, coalescing token consumed by the gate.
	// The token itself carries the source, so a later ticket cannot relabel it.
	demand <-chan string
	// Set under the gate lock. Reacquisition can refresh promotion evidence.
	request BuildLaneRequest
	granted int64

	// Never hold mu over formatting, callbacks or gate operations.
	mu          sync.Mutex
	requestedBy *BuildLaneRequest
	requestedAt int64
	outcome     string
	cause       string
	commit      *payloadProgress
	dirty       *payloadProgress
	routeCommit int64
	routeDirty  int64
	refused     *CommitParentRefusal
}

type payloadProgress struct {
	identity   GenerationIdentity
	generation int64
	phase      string
	phaseAt    int64
	committed  string
	failure    string
	adopted    bool
}

func (g *ViewBuildGate) withAttempt(ctx context.Context, kind, target string, demand <-chan string) context.Context {
	if g == nil {
		return ctx
	}
	a := &buildAttempt{request: BuildLaneRequest{Kind: kind, TargetID: target}, demand: demand, outcome: "admitted"}
	return context.WithValue(ctx, buildAttemptKey{}, a)
}

func attemptFrom(ctx context.Context) *buildAttempt {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(buildAttemptKey{}).(*buildAttempt)
	return a
}

func (g *ViewBuildGate) identifyLocked(a *buildAttempt, priority ViewBuildPriority) {
	if a != nil && a.request.AttemptID == 0 {
		g.nextAttempt++
		a.request.AttemptID = g.nextAttempt
		a.request.OriginalPriority = viewBuildPriorityLabel(priority)
	}
}

func (a *buildAttempt) promotedLocked(cause string, at time.Time) {
	if a == nil {
		return
	}
	// After the first grant the attempt is also visible to status readers.
	if a.granted != 0 {
		a.mu.Lock()
		defer a.mu.Unlock()
	}
	a.request.PromotedBy = cause
	a.request.PromotedAtUnixMS = at.UnixMilli()
}

func (g *ViewBuildGate) grantedLocked(a *buildAttempt) {
	g.activeAttempt = a
	// A detached import can reacquire the lane within the same cycle.
	if a == nil || a.granted != 0 {
		return
	}
	a.granted = g.activeSince.UnixMilli()
	g.recent[g.recentNext] = a
	g.recentNext = (g.recentNext + 1) % recentBuildLimit
}

func (a *buildAttempt) requestYieldLocked(waiter *viewBuildWaiter) {
	if a == nil {
		return
	}
	r := BuildLaneRequest{Kind: "unknown", OriginalPriority: viewBuildPriorityLabel(waiter.priority)}
	if waiter.attempt != nil {
		r = waiter.attempt.request
	}
	a.mu.Lock()
	a.requestedBy, a.requestedAt = &r, time.Now().UnixMilli()
	a.mu.Unlock()
}

func (a *buildAttempt) yieldFields() []zap.Field {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	r := a.requestedBy
	a.mu.Unlock()
	if r == nil {
		return nil
	}
	return []zap.Field{zap.Uint64("attempt_id", a.request.AttemptID), zap.Uint64("requester_id", r.AttemptID),
		zap.String("requester_kind", r.Kind), zap.String("requester_target", r.TargetID),
		zap.String("original_priority", r.OriginalPriority), zap.String("promoted_by", r.PromotedBy)}
}

func (a *buildAttempt) payload(identity GenerationIdentity, generation int64, adopted bool) {
	if a == nil {
		return
	}
	p := payloadProgress{identity: identity, generation: generation, adopted: adopted, phase: "planning", phaseAt: time.Now().UnixMilli()}
	if generation > 0 {
		p.phase, p.committed = "reserved", "reserved"
	}
	a.mu.Lock()
	slot := &a.dirty
	if identity.GenerationKind == CommitLayerGenerationKind {
		slot = &a.commit
	}
	if *slot == nil {
		*slot = new(payloadProgress)
	}
	**slot = p
	a.outcome = "progressing"
	a.mu.Unlock()
}

// A cycle can publish both layers and replace a dirty batch with a fold.
// A late mark for a superseded generation must not advance its replacement.
func (a *buildAttempt) payloadLocked(generation int64) *payloadProgress {
	if a.commit != nil && a.commit.generation == generation {
		return a.commit
	}
	if a.dirty != nil && a.dirty.generation == generation {
		return a.dirty
	}
	return nil
}

func (a *buildAttempt) phase(generation int64, phase PublicationPhase, at time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	p := a.payloadLocked(generation)
	if p == nil {
		a.mu.Unlock()
		return
	}
	p.phase, p.phaseAt = string(phase), at.UnixMilli()
	if phase == PublicationPayloadFlushed || phase == PublicationPublished {
		p.committed = p.phase
	}
	a.mu.Unlock()
}

func (a *buildAttempt) failed(generation int64, cause error) {
	if a == nil {
		return
	}
	// Use the producer's cancellation cause, not arbitrary error text (which
	// can contain paths or source). The full reason stays on the generation.
	label := checkoutCycleFailureClass(cause)
	switch {
	case errors.Is(cause, errBackgroundLaneYield):
		label = laneYieldedToInteractive
	case errors.Is(cause, errByteMutationHandoff):
		label = "source_mutation"
	case errors.Is(cause, errCommitTargetMoved):
		label = "head_moved"
	}
	switch cause.(type) {
	case *semanticMotionAttempt:
		label = "working_tree_moved"
	case *contractSemanticDemand:
		label = "contract_demand"
	}
	a.mu.Lock()
	if p := a.payloadLocked(generation); p != nil {
		p.failure = label
	}
	a.mu.Unlock()
}

// parentRefused records the last committed layer the attempt could not build
// over.
func (a *buildAttempt) parentRefused(generation int64, reason string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.refused = &CommitParentRefusal{GenerationID: generation, Reason: reason}
	a.mu.Unlock()
}

func (a *buildAttempt) routed(commit, dirty int64) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.routeCommit, a.routeDirty = commit, dirty
	a.mu.Unlock()
}

// progressPhase names the layer the attempt worked on last and the phase that
// layer had reached.
func (a *buildAttempt) progressPhase() string {
	if a == nil {
		return "waiting"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	layer, p := "commit:", a.commit
	if a.dirty != nil && (p == nil || a.dirty.phaseAt >= p.phaseAt) {
		layer, p = "working_tree:", a.dirty
	}
	if p == nil {
		return "planning"
	}
	return layer + p.phase
}

func (a *buildAttempt) finish(out *CheckoutCycle, err error) {
	if a == nil {
		return
	}
	outcome, cause := "unchanged", ""
	switch {
	case out.YieldedTo != "":
		outcome, cause = "yielded", out.YieldedTo
	case err != nil:
		outcome, cause = "failed", checkoutCycleFailureClass(err)
	case out.Rescheduled:
		outcome, cause = "rescheduled", out.rescheduledBy
	case out.Deferred:
		outcome = "deferred"
	}
	a.mu.Lock()
	if outcome == "unchanged" && a.routeCommit != 0 {
		outcome = "published"
	}
	a.outcome, a.cause = outcome, cause
	a.mu.Unlock()
}

func (a *buildAttempt) finishRef(result RefViewResult, err error) {
	if a == nil {
		return
	}
	cause := checkoutCycleFailureClass(err)
	a.mu.Lock()
	switch {
	case err != nil:
		a.outcome, a.cause = "failed", cause
	case result.GenerationID != 0:
		a.outcome, a.routeCommit = "published", result.GenerationID
	default:
		a.outcome = "superseded"
	}
	a.mu.Unlock()
}

func (p payloadProgress) status(targetID string, history []BuildAttemptStatus) *BuildPayloadStatus {
	if p.phase == "" {
		return nil
	}
	// Compute opaque identity only on status reads. Include dependency and
	// lower-view inputs, not just HEAD, and never serialize the raw key.
	digest := sha256.Sum256([]byte(generationIdentityKey(p.identity)))
	status := &BuildPayloadStatus{GenerationID: p.generation, BaseGeneration: p.identity.BaseGenerationID,
		Tree: p.identity.TreeOID, InputID: hex.EncodeToString(digest[:16]), Phase: p.phase,
		PhaseAtUnixMS: p.phaseAt, CommittedStage: p.committed, Failure: p.failure}
	// Only a fresh reservation on identical inputs after a failed payload
	// is evidence of a restart. Compare the last observation of this slot.
	if p.adopted || p.generation == 0 {
		return status
	}
	for i := len(history) - 1; i >= 0; i-- {
		prev := &history[i]
		if prev.TargetID != targetID {
			continue
		}
		prior := prev.Dirty
		if p.identity.GenerationKind == CommitLayerGenerationKind {
			prior = prev.Commit
		}
		if prior == nil {
			continue
		}
		if prior.InputID == status.InputID && prior.Failure != "" && prior.GenerationID != p.generation {
			status.RestartOf = prev.AttemptID
		}
		break
	}
	return status
}

// RecentBuilds snapshots grants oldest first. Only the pointer ring is copied
// under the scheduling lock. No promotion, lease, database or Git access.
func (g *ViewBuildGate) RecentBuilds() []BuildAttemptStatus {
	g.mu.Lock()
	recent, next := g.recent, g.recentNext
	g.mu.Unlock()
	if recent[0] == nil {
		return nil
	}
	out := make([]BuildAttemptStatus, 0, recentBuildLimit)
	for i := range recent {
		a := recent[(next+i)%recentBuildLimit]
		if a == nil {
			continue
		}
		a.mu.Lock()
		s := BuildAttemptStatus{BuildLaneRequest: a.request, GrantedAtUnixMS: a.granted,
			YieldRequestedBy: a.requestedBy, YieldRequestedAtUnixMS: a.requestedAt,
			Outcome: a.outcome, Cause: a.cause, ParentRefused: a.refused, RouteCommit: a.routeCommit, RouteDirty: a.routeDirty}
		var commit, dirty payloadProgress
		if a.commit != nil {
			commit = *a.commit
		}
		if a.dirty != nil {
			dirty = *a.dirty
		}
		a.mu.Unlock()
		s.Commit = commit.status(s.TargetID, out)
		s.Dirty = dirty.status(s.TargetID, out)
		out = append(out, s)
	}
	return out
}
