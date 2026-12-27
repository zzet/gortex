package indexer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/semantic"
)

// Completing a commit layer that was published without the type checker.
//
// The workspace cap can refuse a committed build's type-check stage, and an edit
// can end it. The layer is published either way and says that graph.semantic is
// incomplete, but nothing asked for the stage again: every later poll finds the
// checkout settled. So the files a branch changed answered without types until
// its next commit.
//
// A poll that finds the checkout settled on such a layer now builds the same
// layer once more, as soon as a slot is free. It is an ordinary background cycle
// through recomposeOverAdvancedBase: it gives the build lane up to every edit,
// continues a parked build, carries the working-tree chain over by copy, and
// installs both slots in one compare-and-set, so the old stack serves until the
// new one is complete. A checkout that shares the layer adopts the completed one
// without a build.
//
// What bounds it: only a checkout with a running coordinator asks; one build
// lane runs one repair at a time; a checkout gives a layer that is refused again
// up after typecheckRepairAttempts builds of its own; and after a repair, finished
// or not, the daemon starts no other one for typecheckRepairRest times as long as
// it held the lane.

const (
	// typecheckRepairQuiet is how long a checkout must have built nothing
	// before its layer is repaired. An agent that commits and goes on editing
	// is not made to share the lane with its own repair.
	typecheckRepairQuiet = 30 * time.Second
	// typecheckRepairAttempts bounds one checkout's builds of a layer that end
	// without the type checker's rows. Checkouts that share the layer count for
	// themselves; typecheckRepairRest bounds what they cost together.
	typecheckRepairAttempts = 3
	// typecheckRepairPause is the pause after the first such build. It doubles.
	typecheckRepairPause = 5 * time.Minute
	// typecheckRepairBudget is how long parked builds of one layer may hold the
	// lane in total before the repair has to rest without having finished.
	typecheckRepairBudget = 5 * time.Minute
	// typecheckRepairRest keeps repairs under a tenth of the daemon's time.
	typecheckRepairRest = 9
)

// typecheckRepair is what one coordinator knows of its routed commit layer's
// missing type information. Nothing is stored: the layer's own producer row is
// the debt, so a restart finds it again.
type typecheckRepair struct {
	mu sync.Mutex
	// layer is the routed commit layer the other fields describe.
	layer     int64
	owed      bool
	attempts  int
	notBefore time.Time
	// held is the lane time the daemon has not rested for yet.
	held time.Duration
	// quiet is a test seam: the quiet interval (<0: none, 0: the default).
	quiet time.Duration

	// lane is how the repair now on the build lane is told to give it up.
	lane atomic.Pointer[backgroundLaneYield]
}

// typecheckRepairRun is one cycle that may rebuild a settled commit layer.
type typecheckRepairRun struct {
	layer int64
	// began is when the repair got the lane.
	began time.Time
	// built is set once the cycle has started to build a commit layer.
	built bool
}

type typecheckRepairKey struct{}

func typecheckRepairFrom(ctx context.Context) *typecheckRepairRun {
	run, _ := ctx.Value(typecheckRepairKey{}).(*typecheckRepairRun)
	return run
}

// replaces reports whether this cycle is to rebuild the given layer although
// nothing it was built from has changed.
func (run *typecheckRepairRun) replaces(layer int64) bool {
	return run != nil && run.layer == layer
}

// typecheckOwed reports whether a generation lacks the type checker's rows for a
// reason that the daemon sees pass: the workspace cap refused the stage, or an
// edit ended it. Every other reason waits for the next commit. Most would end the
// same way again: no Go provider, a tree that cannot be loaded. One can pass, a
// module manifest that only the working copy holds, but nothing tells the
// checkout when, and each try would cost a build.
func typecheckOwed(states []store_sqlite.ProducerCompleteness) bool {
	for _, state := range states {
		if state.Producer == string(graphview.CapSemantic) {
			return state.State == store_sqlite.ProducerStateIncomplete &&
				(strings.Contains(state.Reason, semantic.ReasonOverWorkspaceCap) ||
					strings.Contains(state.Reason, semantic.ErrCommittedPassPreempted.Error()))
		}
	}
	return false
}

// typeChecked reports whether a generation carries the type checker's rows for
// every Go file in it.
func typeChecked(states []store_sqlite.ProducerCompleteness) bool {
	return slices.ContainsFunc(states, func(state store_sqlite.ProducerCompleteness) bool {
		return state.Producer == string(graphview.CapSemantic) && state.State == store_sqlite.ProducerStateComplete
	})
}

// planTypecheckRepair decides whether a poll that found the checkout settled goes
// on to rebuild its commit layer, and returns the context that lets it. Every
// check before the slot probe is in memory, except one read of the layer's
// producer rows when the routed layer changes. A checkout that has given its layer
// up reads the catalog instead, once per typecheckRepairPause.
func (c *CheckoutCoordinator) planTypecheckRepair(ctx context.Context, out CheckoutCycle) (context.Context, bool) {
	if c.builder == nil || c.builder.Semantic == nil || c.gate == nil || out.CommitGenerationID <= 0 {
		return ctx, false
	}
	r := &c.typecheck
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.layer != out.CommitGenerationID {
		states, err := c.store.AtGeneration(out.CommitGenerationID).ProducerStates()
		if err != nil {
			return ctx, false
		}
		c.restTypecheckRepairLocked(now)
		r.layer, r.owed, r.attempts = out.CommitGenerationID, typecheckOwed(states), 0
		r.notBefore = now.Add(r.quietInterval())
	}
	// Without log headroom the build would be refused before it starts.
	if !r.owed || now.Before(r.notBefore) || c.checkoutForegroundActivity() != "" ||
		!c.gate.repairAllowed(now) || !c.refreshWALReady() {
		return ctx, false
	}
	repair := context.WithValue(ctx, typecheckRepairKey{}, &typecheckRepairRun{layer: r.layer})
	switch {
	case r.attempts < typecheckRepairAttempts:
		if !c.builder.Semantic.CheckoutWorkspaces().CommittedRoom("go") {
			return ctx, false
		}
	case !c.typecheckedElsewhere(repair, r.layer):
		r.notBefore = now.Add(typecheckRepairPause)
		return ctx, false
	}
	return repair, true
}

// typecheckedElsewhere reports whether another checkout has a layer with the type
// checker's rows for the state the given one describes. Adopting it costs no
// build, so a checkout that has given its own layer up still looks for one.
func (c *CheckoutCoordinator) typecheckedElsewhere(repair context.Context, layer int64) bool {
	row, found, err := c.catalog.GetViewGeneration(repair, layer)
	if err != nil || !found {
		return false
	}
	_, found = c.sharedCommitWithPolicy(repair, GenerationIdentity{
		OwnerKind: row.OwnerKind, GraphID: row.GraphID, GenerationKind: row.GenerationKind,
		CheckoutID: c.checkoutID, BaseGenerationID: row.BaseGenerationID,
		LowerViewFingerprint: row.LowerViewFingerprint, TreeOID: row.TreeOID,
		ProvenanceCommitOID: row.ProvenanceCommitOID, ConfigHash: row.ConfigHash,
		ExtractorVersions: row.ExtractorVersions, ResolverVersion: row.ResolverVersion,
		DependencyRevision: row.DependencyRevision,
	}, true)
	return found
}

// yieldRepairToOwnWork lets the checkout's own work end its repair until the
// returned function runs. The cycle holds the checkout's lock, so an edit or a
// refresh of the same checkout would otherwise wait for the whole build.
func (c *CheckoutCoordinator) yieldRepairToOwnWork(ctx context.Context) func() {
	lane, _ := ctx.Value(buildCommitPointKey{}).(*backgroundLaneYield)
	c.typecheck.lane.Store(lane)
	// What arrived before could not end it.
	c.mu.Lock()
	editing := c.sourceMutations > 0
	c.mu.Unlock()
	if editing || c.checkoutRefreshHighWater() != 0 {
		c.interruptTypecheckRepair()
	}
	return func() { c.typecheck.lane.Store(nil) }
}

// interruptTypecheckRepair ends a repair of this checkout that has not published
// yet, the way another checkout's edit does: what it has built is parked.
func (c *CheckoutCoordinator) interruptTypecheckRepair() {
	if lane := c.typecheck.lane.Load(); lane != nil {
		lane.fire()
	}
}

// holdTypecheckRepair restarts the quiet interval: the checkout has just built
// something.
func (c *CheckoutCoordinator) holdTypecheckRepair() {
	r := &c.typecheck
	r.mu.Lock()
	defer r.mu.Unlock()
	if next := time.Now().Add(r.quietInterval()); next.After(r.notBefore) {
		r.notBefore = next
	}
}

func (r *typecheckRepair) quietInterval() time.Duration {
	if r.quiet == 0 {
		return typecheckRepairQuiet
	}
	return max(r.quiet, 0)
}

// restTypecheckRepairLocked charges the lane time spent so far to the daemon's
// repairs. The caller holds c.typecheck.mu.
func (c *CheckoutCoordinator) restTypecheckRepairLocked(now time.Time) {
	c.gate.restRepairs(now.Add(typecheckRepairRest * c.typecheck.held))
	c.typecheck.held = 0
}

// parksTypecheckRepair reports whether the parked build is a repair of the layer
// a cycle finds the checkout settled on. A settled checkout has no use for any
// other parked build and gives it up.
func (c *CheckoutCoordinator) parksTypecheckRepair(layer int64) bool {
	r := &c.typecheck
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.owed && r.held > 0 && r.layer == layer
}

// finishTypecheckRepair accounts for one repair cycle. out is the cycle's final
// outcome, so a build that gave the lane up already says so.
func (c *CheckoutCoordinator) finishTypecheckRepair(ctx context.Context, out CheckoutCycle) {
	run := typecheckRepairFrom(ctx)
	if run == nil {
		if out.DirtyBuilt || out.CommitBuilt {
			c.holdTypecheckRepair()
		}
		return
	}
	now := time.Now()
	r := &c.typecheck
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held += now.Sub(run.began)
	fields := []zap.Field{
		zap.String("checkout", c.checkoutID),
		zap.Int64("generation", run.layer),
		zap.Duration("lane_held", r.held),
	}
	switch {
	case out.Recomposed:
		c.restTypecheckRepairLocked(now)
		r.layer, r.owed = 0, false
		c.logger.Info("checkout coordinator: commit layer completed with the type checker", append(fields,
			zap.Int64("replaced_by", out.CommitGenerationID),
			zap.Bool("reused", out.CommitReused))...)
	case out.Rescheduled:
		// An edit took the lane. A parked build expires within minutes, so it
		// goes on at the next quiet poll. One that parked nothing, or has cost
		// enough already, rests.
		if c.suspendedDeadline.Load() == 0 || r.held >= typecheckRepairBudget {
			c.restTypecheckRepairLocked(now)
		}
		c.logger.Debug("checkout coordinator: type-check repair gave way", fields...)
	case !run.built:
		// The cycle ended before the build: the base could not be read, or a
		// dependency is not described yet. That says nothing about the layer.
		c.restTypecheckRepairLocked(now)
		r.notBefore = now.Add(r.quietInterval())
		c.logger.Debug("checkout coordinator: type-check repair ended before its build", append(fields, zap.Error(out.Err))...)
	default:
		r.attempts++
		r.notBefore = now.Add(typecheckRepairPause << (r.attempts - 1))
		c.restTypecheckRepairLocked(now)
		if out.Err != nil && !errors.Is(out.Err, context.Canceled) {
			fields = append(fields, zap.Error(out.Err))
		}
		c.logger.Info("checkout coordinator: commit layer still lacks the type checker's rows", append(fields,
			zap.Int("attempt", r.attempts),
			zap.Bool("given_up", r.attempts >= typecheckRepairAttempts))...)
	}
}
