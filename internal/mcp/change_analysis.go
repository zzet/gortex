package mcp

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// Shared change analysis. A prediction is one change set lowered once: a
// caller that needs several answers about the same change passes the same
// prediction to each computation, and the impact walk and the guard evaluation
// run once between them. A prediction belongs to one request, reads one graph
// view, and is not safe for concurrent use.

// contractGitDiffFn is change_contract's git discovery: a test seam, like
// detectGitDiffFn.
var contractGitDiffFn = analysis.MapGitWorktreeChangesContext

// diffPrediction lowers a diff that was already discovered and joined to the
// graph. It reads neither git nor the graph. Untracked symbols and bindings
// stay in the inventory but never seed an impact walk.
func diffPrediction(repoPrefix string, diff *analysis.DiffResult) *prediction {
	ids := make([]string, 0, len(diff.ChangedSymbols))
	impactIDs := make([]string, 0, len(diff.ChangedSymbols))
	changed := make([]changedSymbolRef, 0, len(diff.ChangedSymbols))
	for _, cs := range diff.ChangedSymbols {
		ids = append(ids, cs.ID)
		if !cs.Untracked && !reach.IsImpactBinding(graph.NodeKind(cs.Kind)) {
			impactIDs = append(impactIDs, cs.ID)
		}
		changed = append(changed, changedSymbolRef{ID: cs.ID, Name: cs.Name, Kind: cs.Kind, File: cs.FilePath})
	}
	return &prediction{
		source:       "diff",
		changed:      changed,
		changedIDs:   dedupeStrings(ids),
		impactIDs:    dedupeStrings(impactIDs),
		touchedFiles: diff.ChangedFiles,
		repoPrefixes: []string{repoPrefix},
	}
}

// predictDiff completes a lowered diff with what the change contract scores:
// the seed nodes and their labelled impact. No seeds means no impact.
func (s *Server) predictDiff(ctx context.Context, p *prediction) {
	p.nodes = s.nodesForIDs(ctx, p.impactIDs)
	if len(p.impactIDs) > 0 {
		s.predictImpact(ctx, p)
	}
}

// Keep the request alive for guard evaluation and the envelope. Reach has
// its own lookup timeout; allow time to hydrate tiers it finished before
// that timeout, even when the remaining frontier was cut off.
func (s *Server) predictImpact(ctx context.Context, p *prediction) {
	walkCtx, cancel := withDiffImpactBudget(ctx, s.diffImpactBudgetCap()+diffImpactSerializeReserve)
	defer cancel()
	p.impact = s.labelImpact(p.impactIDs, p.impactWalk(walkCtx, s.readerFor(ctx)))
}

// impactWalk returns the blast radius of the prediction's seeds. Every caller
// gets its own copy, without community or process labels, to label or grade;
// the depth rows are shared and must not be modified.
//
// A truncated walk is returned but not kept: a later caller may have the budget
// to finish it, or find the graph settled. The status does not say which bound
// cut it, so a walk that only hit a size cap is repeated too.
func (p *prediction) impactWalk(ctx context.Context, reader graph.Reader) *analysis.ImpactResult {
	walk := p.walk
	if walk == nil {
		walk = detectImpactFn(ctx, reader, p.impactIDs, nil, nil)
		if ctx.Err() == nil && !walk.Truncated {
			p.walk = walk
		}
	}
	own := *walk
	own.AffectedCommunities, own.AffectedProcesses = nil, nil
	own.TestFiles = slices.Clip(own.TestFiles)
	return &own
}

// guardFindings evaluates the guard and architecture rules over the whole
// inventory at once: a co-change rule can only be satisfied by a set that
// holds both of its sides.
func (s *Server) guardFindings(ctx context.Context, p *prediction) []analysis.GuardViolation {
	if !p.guarded {
		findings := s.evaluateGuardRules(s.readerFor(ctx), p.changedIDs)
		if ctx.Err() != nil {
			return findings
		}
		p.guards, p.guarded = findings, true
	}
	return slices.Clip(p.guards)
}
