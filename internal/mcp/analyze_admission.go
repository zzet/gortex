package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	maxConcurrentExpensiveAnalyses   = 1
	analysisBusyRetryWithoutDeadline = 5 * time.Second
)

var (
	errAnalysisBusy        = errors.New("expensive analysis already running")
	errAnalysisWarmup      = errors.New("expensive analysis unavailable until daemon enrichment completes; retry after workspace readiness reaches a terminal phase (enrichment_complete or warmup_incomplete)")
	expensiveAnalysisSlots = make(chan struct{}, maxConcurrentExpensiveAnalyses)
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
	select {
	case expensiveAnalysisSlots <- struct{}{}:
	default:
		return nil, runningAnalysis.busyError()
	}
	runningAnalysis.record(ctx, kind)
	release := sync.OnceFunc(func() { <-expensiveAnalysisSlots })
	// A caller abandoned at its deadline frees the slot now; its bound reads stop on the same context.
	stop := context.AfterFunc(ctx, release)
	return func() { stop(); release() }, nil
}

// runningAnalysis describes the slot holder so a refused caller learns when to retry.
var runningAnalysis analysisHolder

type analysisHolder struct {
	mu       sync.Mutex
	kind     string
	started  time.Time
	deadline time.Time
}

func (h *analysisHolder) record(ctx context.Context, kind string) {
	deadline, _ := ctx.Deadline()
	h.mu.Lock()
	h.kind, h.started, h.deadline = kind, time.Now(), deadline
	h.mu.Unlock()
}

func (h *analysisHolder) busyError() error {
	h.mu.Lock()
	kind, started, deadline := h.kind, h.started, h.deadline
	h.mu.Unlock()
	retry := analysisBusyRetryWithoutDeadline
	if !deadline.IsZero() {
		retry = max(time.Until(deadline), time.Second)
	}
	return fmt.Errorf("%w (%q, started %s ago); retry after %ds",
		errAnalysisBusy, kind, time.Since(started).Round(time.Second), int((retry+time.Second-1)/time.Second))
}
