package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

const (
	analysisBusyRetryWithoutDeadline = 5 * time.Second
)

var (
	errAnalysisBusy   = errors.New("expensive analysis already running")
	errAnalysisWarmup = errors.New("expensive analysis unavailable until daemon enrichment completes; retry after workspace readiness reaches a terminal phase (enrichment_complete or warmup_incomplete)")
	runningAnalysis   atomic.Pointer[analysisHolder]
)

// expensiveAnalyzeKinds identifies operations that scan or materialize a
// substantial fraction of the graph. They have dedicated admission so editor
// background audits cannot consume every general MCP dispatcher slot, and so
// two of them cannot run concurrently and double the peak footprint.
//
// Membership is decided by one question: does the kind materialize the whole
// node or edge corpus? The second group below all do — via scopedNodes (which
// is AllNodes with a Go-side filter) or a direct AllEdges — and were missing,
// so a pair of them could overlap the graph-sized allocation the first group
// is gated against.
var expensiveAnalyzeKinds = map[string]struct{}{
	"bottlenecks": {},
	"clusters":    {},
	"components":  {},
	"cycles":      {},
	"dead_code":   {},
	"hotspots":    {},
	"kcore":       {},
	"louvain":     {},
	"pagerank":    {},
	"scc":         {},
	"wcc":         {},

	// Whole-corpus scanners reached through the same dispatcher.
	"connectivity_health":         {}, // scopedNodes
	"constructors_missing_fields": {}, // scopedNodes
	"doc_staleness":               {}, // AllEdges
	"drupal_hooks":                {}, // AllNodes
	"edge_audit":                  {}, // AllEdges + AllNodes
	"external_calls":              {}, // scopedNodes, three passes
	"role":                        {}, // scopedNodes
	"swiftui_views":               {}, // AllNodes
	"uikit_classes":               {}, // AllNodes
}

// A cancelled holder's slot is free at once, so a phase of it that ignores ctx
// (an in-memory pass, say) can overlap the next analysis. That is intended.
func (s *Server) acquireAnalyzeAdmission(ctx context.Context, kind string) (func(), error) {
	if _, expensive := expensiveAnalyzeKinds[kind]; !expensive {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s != nil && s.warmupSnapshot().enrichmentIncomplete() {
		return nil, errAnalysisWarmup
	}
	holder := &analysisHolder{ctx: ctx, kind: kind, started: time.Now()}
	for {
		current := runningAnalysis.Load()
		if current != nil && current.ctx.Err() == nil {
			return nil, current.busyError()
		}
		// Cancellation callbacks can run after the next request arrives.
		if runningAnalysis.CompareAndSwap(current, holder) {
			break
		}
	}
	release := func() { runningAnalysis.CompareAndSwap(holder, nil) }
	stop := context.AfterFunc(ctx, release)
	return func() { stop(); release() }, nil
}

type analysisHolder struct {
	ctx     context.Context
	kind    string
	started time.Time
}

func (h *analysisHolder) busyError() error {
	deadline, _ := h.ctx.Deadline()
	retry := analysisBusyRetryWithoutDeadline
	if !deadline.IsZero() {
		retry = max(time.Until(deadline), time.Second)
	}
	return fmt.Errorf("%w (%q, started %s ago); retry after %ds",
		errAnalysisBusy, h.kind, time.Since(h.started).Round(time.Second), int((retry+time.Second-1)/time.Second))
}
