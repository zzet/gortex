package mcp

import (
	"context"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/reach"
)

type impactWaitPhase struct {
	observed, attempted, acquired, detached int
	total                                   time.Duration
}

type impactCoordinationWaits struct {
	mu            sync.Mutex
	gate, resolve impactWaitPhase
}

type impactCoordinationWaitsKey struct{}

func withImpactCoordinationWaits(ctx context.Context) (context.Context, *impactCoordinationWaits) {
	waits := new(impactCoordinationWaits)
	ctx = context.WithValue(ctx, impactCoordinationWaitsKey{}, waits)
	return reach.WithCoordinationWaitObserver(ctx, waits.observe), waits
}

// impactCoordinationWaitsFromContext returns the waits ctx already records, or
// nil. A second observer would hide them from the caller that asked first.
func impactCoordinationWaitsFromContext(ctx context.Context) *impactCoordinationWaits {
	waits, _ := ctx.Value(impactCoordinationWaitsKey{}).(*impactCoordinationWaits)
	return waits
}

func (w *impactCoordinationWaits) observe(wait reach.CoordinationWait) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var phase *impactWaitPhase
	switch wait.Phase {
	case "gate_wait":
		phase = &w.gate
	case "resolve_mutex_wait":
		phase = &w.resolve
	default:
		return
	}
	phase.observed++
	if !wait.Attempted {
		phase.detached++
		return
	}
	phase.attempted++
	phase.total += wait.Duration
	if wait.Acquired {
		phase.acquired++
	}
}

// cutShort reports whether a lookup's coordination wait ended unadmitted, so
// the walk read nothing behind that gate or mutex.
func (w *impactCoordinationWaits) cutShort() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.gate.attempted > w.gate.acquired || w.resolve.attempted > w.resolve.acquired
}

func impactWaitFields(phase impactWaitPhase) map[string]any {
	state := "not_observed"
	var ms any
	switch {
	case phase.attempted > phase.acquired:
		state = "censored"
		ms = float64(phase.total) / float64(time.Millisecond)
	case phase.attempted > 0:
		state = "observed"
		ms = float64(phase.total) / float64(time.Millisecond)
	case phase.detached > 0:
		state = "not_applicable_detached"
	}
	return map[string]any{"state": state, "total_ms": ms, "observations": phase.observed, "attempted": phase.attempted, "acquired": phase.acquired, "detached": phase.detached}
}

// Timing travels in the existing format-independent metadata envelope. The
// selected JSON/TOON/GCX payload is unchanged; no status registry is retained.
func attachImpactCoordinationWaits(result *mcp.CallToolResult, w *impactCoordinationWaits) *mcp.CallToolResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	return mergeResultMeta(result, map[string]any{"reach_coordination": map[string]any{"gate_wait": impactWaitFields(w.gate), "resolve_mutex_wait": impactWaitFields(w.resolve)}})
}
