package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/persistence"
)

// QRT-6: a risk-gated modification guard. Load-bearing symbols (high fan-in /
// high centrality) require a prior, acknowledged impact review with a TTL.
// The ack is not a side file — it is a development memory keyed on the symbol,
// so it is graph state that survives daemon restarts and surfaces for the next
// agent. The gate emits a refuse verdict; a pretooluse hook enforces it.

const (
	riskAckTag            = "risk-ack"
	riskGateCallerDefault = 8
	riskGatePRThreshold   = 0.66
	defaultRiskAckTTL     = 4 * time.Hour
	riskGateMemImportance = 4
)

// riskGateEnabled reports whether the per-symbol risk gate is active for this
// call — either the request opted in or GORTEX_RISK_GATE is set.
func riskGateEnabled(req mcp.CallToolRequest) bool {
	if req.GetBool("risk_gate", false) {
		return true
	}
	switch os.Getenv("GORTEX_RISK_GATE") {
	case "", "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// riskAckTTL is how long a recorded ack stays fresh. Overridable via
// GORTEX_RISK_ACK_TTL (a Go duration like "2h").
func riskAckTTL() time.Duration {
	if v := os.Getenv("GORTEX_RISK_ACK_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultRiskAckTTL
}

func riskGateCallerThreshold() int {
	if v := os.Getenv("GORTEX_RISK_GATE_MIN_CALLERS"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return riskGateCallerDefault
}

type riskGateTarget struct {
	id          string
	loadBearing bool
	incomplete  bool
}

// PageRank is optional until analysis is published. A failed query against
// a published generation, unlike an absent generation, must not clear a gate.
func (s *Server) riskGateCentrality(ids []string) (map[string]bool, error) {
	top, _, err := s.topAnalysisNodeMetrics(graph.AnalysisMetricPageRank, 1, nil)
	if errors.Is(err, errAnalysisGenerationUnavailable) {
		return nil, nil
	}
	if err != nil || len(top) == 0 || top[0].PageRank <= 0 {
		return nil, err
	}
	metrics, err := s.analysisNodeMetricsBatched(ids)
	if err != nil {
		return nil, err
	}
	central := make(map[string]bool)
	for _, metric := range metrics {
		if metric.PageRank/top[0].PageRank >= riskGatePRThreshold {
			central[metric.NodeID] = true
		}
	}
	return central, nil
}

// Use all structural IDs, not just resolved nodes: the shared scan can stop
// before reaching a target, including a declaration missing from this view.
func (s *Server) riskGatedSymbols(ctx context.Context, p *prediction) ([]riskGateTarget, error) {
	if p == nil || len(p.impactIDs) == 0 {
		return nil, ctx.Err()
	}
	fanIn, err := analysis.ImpactFanIn(ctx, s.readerFor(ctx), p.impactIDs)
	if err != nil {
		return nil, fmt.Errorf("caller fan-in: %w", err)
	}
	central, err := s.riskGateCentrality(p.impactIDs)
	if err != nil {
		return nil, fmt.Errorf("PageRank: %w", err)
	}
	threshold := riskGateCallerThreshold()
	var out []riskGateTarget
	for _, id := range p.impactIDs {
		loadBearing := fanIn.Counts[id] >= threshold || central[id]
		if loadBearing || fanIn.Truncated {
			out = append(out, riskGateTarget{id: id, loadBearing: loadBearing, incomplete: fanIn.Truncated})
		}
	}
	return out, ctx.Err()
}

// hasFreshAck reports whether a non-expired risk-ack memory exists for a symbol.
func (s *Server) hasFreshAck(id string) bool {
	store := s.resolveMemoryStore("workspace")
	if store == nil {
		return false
	}
	ttl := riskAckTTL()
	for _, m := range store.Query(MemoryQueryFilter{Tag: riskAckTag, SymbolID: id}) {
		// Memory queries also match incidental auto-links, not explicit acks.
		if slices.Contains(m.SymbolIDs, id) && time.Since(m.UpdatedAt) < ttl {
			return true
		}
	}
	return false
}

// recordRiskAck stores (or refreshes) the ack memory for a symbol.
func (s *Server) recordRiskAck(id, author string, risk changeRisk) (string, error) {
	store := s.resolveMemoryStore("workspace")
	if store == nil {
		return "", fmt.Errorf("no memory store available to record the ack")
	}
	body := fmt.Sprintf("Risk-gate ack for %s — change impact reviewed (risk score %d, blast %d). Valid for %s.",
		id, risk.Score, risk.BlastSize, riskAckTTL())
	return store.Save(persistence.MemoryEntry{
		Kind:        "constraint",
		Source:      "change_contract",
		Body:        body,
		Tags:        []string{riskAckTag},
		SymbolIDs:   []string{id},
		Importance:  riskGateMemImportance,
		AuthorAgent: author,
	})
}

// riskGateReasons checks each gated symbol for a fresh ack and returns refuse
// reasons for those lacking one.
func (s *Server) riskGateReasons(ctx context.Context, p *prediction, risk changeRisk) []changeReason {
	gated, err := s.riskGatedSymbols(ctx, p)
	if err != nil {
		return []changeReason{{Family: "risk_gate", Severity: "error", Message: "Cannot evaluate the risk gate: " + err.Error()}}
	}
	reasons := make([]changeReason, 0, len(gated))
	for _, target := range gated {
		basis := "load-bearing"
		if target.incomplete {
			basis = "caller scan incomplete; fan-in is a lower bound"
			if target.loadBearing {
				basis = "load-bearing; " + basis
			}
		}
		r := changeReason{Family: "risk_gate", Symbol: target.id}
		if s.hasFreshAck(target.id) {
			r.Severity, r.Confidence = "info", 1
			if target.incomplete {
				r.Severity = "warn"
			}
			r.Message = fmt.Sprintf("%s is risk-gated (%s) and has a fresh ack — cleared", target.id, basis)
		} else {
			r.Severity, r.Confidence = "error", 0.9
			r.Message = fmt.Sprintf("%s is risk-gated (%s) and has no fresh impact-review ack — acknowledge with `change_contract ack:true symbols:%s` (ack valid %s)", target.id, basis, target.id, riskAckTTL())
		}
		reasons = append(reasons, r)
	}
	return reasons
}

// handleRiskAck records acks for the changed set and returns a confirmation.
func (s *Server) handleRiskAck(ctx context.Context, req mcp.CallToolRequest, p *prediction) (*mcp.CallToolResult, error) {
	author := s.ackAuthor(ctx)
	risk := s.scoreChangeRisk(p)

	ids := p.changedIDs
	if len(ids) == 0 {
		return mcp.NewToolResultError("change_contract ack: no changed symbols to acknowledge"), nil
	}
	acked := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := s.recordRiskAck(id, author, risk); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		acked = append(acked, id)
	}
	sort.Strings(acked)
	return s.respondJSONOrTOON(ctx, req, map[string]any{
		"acked":      acked,
		"ttl":        riskAckTTL().String(),
		"expires_at": time.Now().Add(riskAckTTL()).UTC().Format(time.RFC3339),
		"note":       "Risk-gate acks recorded as development memories. They clear only the ack requirement for these symbols until expiry. Incomplete scans still warn; failed reads and other guards still apply.",
	})
}

// ackAuthor returns the MCP client name for ack provenance, or a default.
func (s *Server) ackAuthor(ctx context.Context) string {
	if sess := s.sessionFor(ctx); sess != nil {
		if n := sess.snapshotClientName(); n != "" {
			return n
		}
	}
	return "change_contract"
}
