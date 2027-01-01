package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	analysisBusyRetryWithoutDeadline = 5 * time.Second
	// An analysis usually ends long before its limit, which can be minutes away.
	analysisBusyRetryMax = time.Minute
)

var (
	errAnalysisBusy   = errors.New("expensive analysis already running")
	errAnalysisWarmup = errors.New("expensive analysis unavailable until daemon enrichment completes; retry after workspace readiness reaches a terminal phase (enrichment_complete or warmup_incomplete)")
	analyses          struct {
		sync.Mutex
		current, abandoned *analysisHolder
	}
)

// expensiveAnalyzeKinds gates whole-corpus scans separately from the general dispatcher.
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

// Allow one replacement while a cancelled handler finishes a scan that ignores ctx.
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
	analyses.Lock()
	defer analyses.Unlock()
	if current := analyses.current; current != nil {
		if current.ctx.Err() == nil || analyses.abandoned != nil {
			return nil, current.busyError()
		}
		analyses.abandoned = current
	}
	holder := &analysisHolder{ctx: ctx, kind: kind, started: time.Now()}
	analyses.current = holder
	return func() {
		analyses.Lock()
		defer analyses.Unlock()
		switch holder {
		case analyses.current:
			analyses.current = nil
		case analyses.abandoned:
			analyses.abandoned = nil
		}
	}, nil
}

type analysisHolder struct {
	ctx     context.Context
	kind    string
	started time.Time
}

func (h *analysisHolder) busyError() error {
	deadline, _ := h.ctx.Deadline()
	retry := analysisBusyRetryWithoutDeadline
	if !deadline.IsZero() && h.ctx.Err() == nil {
		retry = min(max(time.Until(deadline), time.Second), analysisBusyRetryMax)
	}
	return fmt.Errorf("%w (%q, started %s ago); retry after %ds",
		errAnalysisBusy, h.kind, time.Since(h.started).Round(time.Second), int((retry+time.Second-1)/time.Second))
}
