package lsp

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/semantic"
)

// deferredRefTarget is one confirm target whose textDocument/references
// request was still answered ContentModified after the client's retries.
// rel / line / col locate the referent declaration the request asks about.
type deferredRefTarget struct {
	rel    string
	line   int
	col    int
	target enrichTarget
}

// deferredRefSettle is the pause before each later round of deferred
// references requests. Client.Call already retries ContentModified within
// about 70 ms; these rounds run after the concurrent confirm phase has
// stopped opening and closing documents, so the server has nothing left to
// cancel the query for.
var deferredRefSettle = []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 800 * time.Millisecond}

// retryDeferredReferences asks the deferred references requests again,
// serially, once the concurrent confirm phase has finished. Targets that
// share a referent share one request. apply receives every target whose
// request was answered, with the confirm verdict for its call site; it runs
// on the calling goroutine. A request still unanswered after the last round
// stays counted in reqStats, and markContentModifiedLoss marks the pass
// partial.
func (p *Provider) retryDeferredReferences(ctx context.Context, absRoot, repoPrefix string, session *docSession, items []deferredRefTarget, apply func(t enrichTarget, confirmed bool)) {
	type refKey struct {
		rel, to string
	}
	type pendingReq struct {
		rel       string
		line, col int
		targets   []enrichTarget
	}
	var order []refKey
	byKey := make(map[refKey]*pendingReq)
	for _, it := range items {
		k := refKey{it.rel, it.target.edge.To}
		req := byKey[k]
		if req == nil {
			req = &pendingReq{rel: it.rel, line: it.line, col: it.col}
			byKey[k] = req
			order = append(order, k)
		}
		req.targets = append(req.targets, it.target)
	}
	pending := make([]*pendingReq, 0, len(order))
	for _, k := range order {
		pending = append(pending, byKey[k])
	}
	requests := len(pending)

	for _, settle := range deferredRefSettle {
		if len(pending) == 0 || ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(settle)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		if ctx.Err() != nil {
			break
		}
		var still []*pendingReq
		for _, req := range pending {
			if ctx.Err() != nil {
				still = append(still, req)
				continue
			}
			_, release, err := session.acquire(p.Client(), filepath.Join(absRoot, req.rel))
			if err != nil {
				still = append(still, req)
				continue
			}
			refs, err := p.findReferences(absRoot, req.rel, req.line, req.col)
			release()
			// This attempt replaces the lost one: a ContentModified answer
			// counts itself again through noteContentModified.
			p.reqStats.contentModifiedRedone.Add(1)
			if isContentModified(err) {
				still = append(still, req)
				continue
			}
			if err != nil {
				// Answered with another failure: the targets stay
				// unconfirmed, so the request stays counted as lost.
				p.reqStats.contentModifiedLost.Add(1)
				continue
			}
			for _, t := range req.targets {
				apply(t, p.confirmRefMatchesSite(refs, absRoot, repoPrefix, t))
			}
		}
		pending = still
	}

	if p.logger == nil {
		return
	}
	edges := 0
	targets := make([]string, 0, len(pending))
	for _, req := range pending {
		edges += len(req.targets)
		if len(targets) < 10 {
			targets = append(targets, req.targets[0].edge.To)
		}
	}
	p.logger.Info("LSP enrich: deferred references after ContentModified",
		zap.String("repo_prefix", repoPrefix),
		zap.Int("requests", requests),
		zap.Int("answered", requests-len(pending)),
		zap.Int("unanswered", len(pending)),
		zap.Int("unconfirmed_edges", edges),
		zap.Strings("unanswered_targets", targets),
	)
}

// markContentModifiedLoss marks the pass partial when any request it sent
// ended ContentModified and was never answered on a later attempt. The edges
// behind such a request stay unconfirmed, and a pass reported complete would
// write the completion marker and keep the next pass from asking again. The
// bound reason is content_modified, not budget, so index_health does not
// advise a longer deadline; a deadline that also cuts the pass overrides it.
func (p *Provider) markContentModifiedLoss(repoPrefix string, result *semantic.EnrichResult) {
	n := p.reqStats.contentModifiedUnanswered()
	if n <= 0 {
		return
	}
	reason := fmt.Sprintf("%d LSP request(s) still answered ContentModified after retries; the edges behind them are unconfirmed", n)
	if p.logger != nil {
		p.logger.Warn("LSP enrich: requests lost to ContentModified; pass marked partial",
			zap.String("repo_prefix", repoPrefix),
			zap.Int64("unanswered", n),
		)
	}
	if !result.Partial {
		result.Partial = true
		result.AbortReason = reason
		result.BoundReason = semantic.EnrichBoundContentModified
	}
}
