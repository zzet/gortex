package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/audit"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// registerPRReviewContextTool wires pr_review_context — a one-call,
// LLM-free, deterministic rollup of the analysis-layer review gates for a
// changeset. It composes the existing diff-context, signature-verification,
// agent-config-audit, and (optionally) simulation passes into a single
// envelope with a top-level verdict tying them together. Side-effect free:
// the simulation path layers a shadow view on top of the base graph and
// never writes disk or mutates the base graph.
//
// It is the lightweight sibling of review_pack: where review_pack runs the
// full review engine (LLM findings, per-symbol classification, the pack),
// pr_review_context answers the cheap question "what do the deterministic
// gates say about this diff" with no LLM round-trip. Deferred: it lands in
// the lazy catalog unless lazy tools are disabled.
func (s *Server) registerPRReviewContextTool() {
	s.addTool(
		mcp.NewTool("pr_review_context",
			mcp.WithDescription("Assemble a deterministic, LLM-free PR-review rollup for a changeset in one call. Composes up to five sections: diff_context (graph-enriched changed-symbol context — signatures, callers, callees, community, per-file risk), verify_change (broken callers / interface implementors a signature edit would introduce), simulate_chain (impact of an optional edit chain — gated: only runs when an explicit overlay session id is supplied), audit_agent_config (stale-symbol / dead-path / bloat drift in the repo's agent-config files), plus a composite verdict (PASS / WARN / BLOCK) derived from the worst section. Pass `base` (a git ref — diff scopes against it) or `scope`/`base_ref`; `edits` (a JSON array of LSP WorkspaceEdit objects) plus `session_id` (the overlay session to layer them on) to enable the simulation section. Side-effect free: disk and the base graph are never mutated. The cheap deterministic counterpart to review_pack — escalate to review_pack for LLM-grade inline findings."),
			mcp.WithString("base", mcp.Description("Base git ref (e.g. main). Diffs HEAD against it (compare scope). Convenience alias for scope=compare + base_ref.")),
			mcp.WithString("scope", mcp.Description("Diff scope: unstaged (default), staged, all, or compare. Ignored when `base` is set.")),
			mcp.WithString("base_ref", mcp.Description("Base ref for compare scope (default main). Ignored when `base` is set.")),
			mcp.WithString("ids", mcp.Description("Comma-separated changed symbol IDs to scope the rollup to. Takes precedence over the git diff when supplied.")),
			mcp.WithString("repo", mcp.Description("Repository prefix to resolve the working tree (multi-repo mode).")),
			mcp.WithBoolean("verify", mcp.Description("Include the verify_change section — broken callers / implementors a signature edit would introduce (default true).")),
			mcp.WithBoolean("audit_config", mcp.Description("Include the audit_agent_config section — stale-symbol / dead-path / bloat drift in the repo's agent-config files (default true).")),
			mcp.WithString("edits", mcp.Description("JSON array of LSP WorkspaceEdit objects. With `session_id` set, the simulation section runs the chain against that overlay session and reports the per-step impact. Without a session id the simulation section is omitted with a note (no synthesized session).")),
			mcp.WithString("session_id", mcp.Description("Overlay session id the edit chain layers on top of. Required to enable the simulate_chain section — it gates the simulation behind an explicit, caller-supplied session so it never runs against a synthesized or empty session.")),
			mcp.WithString("sections", mcp.Description("Comma-separated subset of {diff_context,verify,simulate,audit_config} to emit. Omit for all requested sections. Drops heavy blocks an agent does not need.")),
			mcp.WithString("format", mcp.Description("Output format: json (default), gcx (GCX1 compact wire format), or toon")),
			mcp.WithNumber("max_bytes", mcp.Description("Cap the marshaled response at this many bytes. The longest list is trimmed; truncation metadata rides on the response. Omit for no cap.")),
			mcp.WithNumber("max_tokens", mcp.Description("Cap the marshaled response at approximately this many tokens. Composable with max_bytes — tighter wins. Omit for no cap.")),
		),
		s.handlePRReviewContext,
	)
}

// PR-review verdict tokens. The worst section sets the overall verdict.
const (
	prReviewPass  = "PASS"
	prReviewWarn  = "WARN"
	prReviewBlock = "BLOCK"
)

// reviewGate is one named deterministic gate's outcome — the section name,
// its PASS/WARN/BLOCK status, and a one-line human-readable detail.
type reviewGate struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// prReviewContext is the one-call rollup envelope. Each optional section is
// populated only when requested and when there is something to report; the
// gates slice always carries one row per evaluated section so the verdict is
// auditable.
type prReviewContext struct {
	Verdict              string                    `json:"verdict"`
	Complete             bool                      `json:"complete"`
	Gates                []reviewGate              `json:"gates"`
	ChangedFiles         []string                  `json:"changed_files"`
	UnverifiedFiles      []string                  `json:"unverified_files,omitempty"`
	MalformedDiffEntries bool                      `json:"malformed_diff_entries,omitempty"`
	ChangedSymbols       int                       `json:"changed_symbols"`
	DiffContext          []diffContextSymbol       `json:"diff_context,omitempty"`
	Impact               *prReviewImpact           `json:"impact,omitempty"`
	Contracts            *contractImpact           `json:"contracts,omitempty"`
	Verify               *analysis.VerifyResult    `json:"verify,omitempty"`
	Guards               []analysis.GuardViolation `json:"guards,omitempty"`
	Simulation           *prReviewSimulation       `json:"simulation,omitempty"`
	ConfigAudit          *audit.Report             `json:"config_audit,omitempty"`
}

// diffContextSymbol is the graph-enriched view of one changed symbol: its
// signature, depth-1 callers/callees, community, affected processes, the
// file it lives in, and that file's blast-radius risk tier.
type diffContextSymbol struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	File      string   `json:"file"`
	Line      int      `json:"start_line"`
	Risk      string   `json:"risk"`
	Signature string   `json:"signature,omitempty"`
	Callers   []string `json:"callers,omitempty"`
	Callees   []string `json:"callees,omitempty"`
	Community string   `json:"community,omitempty"`
	Processes []string `json:"processes,omitempty"`
}

// prReviewImpact is the composite blast-radius summary over the whole
// changeset — the worst risk tier and the total affected count.
type prReviewImpact struct {
	Risk                    string `json:"risk"`
	TotalAffected           int    `json:"total_affected"`
	InferredCount           int    `json:"inferred_count,omitempty"`
	Summary                 string `json:"summary,omitempty"`
	LowerBound              bool   `json:"lower_bound,omitempty"`
	Truncated               bool   `json:"truncated,omitempty"`
	UnverifiedParameterType bool   `json:"unverified_parameter_type,omitempty"`
}

// prReviewSimulation carries the simulation section. When the section could
// not run (no overlay session, no edits, or a build error) Ran is false and
// Note explains why so the caller sees an omitted-with-note section rather
// than a panic or a silent drop.
type prReviewSimulation struct {
	Ran            bool             `json:"ran"`
	Complete       bool             `json:"complete"`
	Note           string           `json:"note,omitempty"`
	SessionID      string           `json:"session_id,omitempty"`
	TotalSteps     int              `json:"total_steps,omitempty"`
	Steps          []map[string]any `json:"steps,omitempty"`
	Cumulative     map[string]any   `json:"cumulative,omitempty"`
	GraphUntouched bool             `json:"graph_untouched"`
}

// changedSymbolsToSignatureChanges derives the verify_change input from the
// changeset: for every changed function or method with an indexed signature, a
// SignatureChange echoing the current signature. Echoing the existing
// signature lets VerifyChanges walk the caller / implementor surface for the
// changed set without the caller having to hand-author proposed signatures —
// the broken-edge gate is "does this symbol's surface still hold for everyone
// who depends on it". Everything else is skipped.
func changedSymbolsToSignatureChanges(g graph.Reader, changed []analysis.ChangedSymbol) []analysis.SignatureChange {
	if g == nil {
		return nil
	}
	var out []analysis.SignatureChange
	for _, cs := range changed {
		if cs.ID == "" {
			continue
		}
		node := g.GetNode(cs.ID)
		if !analysis.HasCallSignature(node) || node.Meta == nil {
			continue
		}
		sig, ok := node.Meta["signature"].(string)
		if !ok || strings.TrimSpace(sig) == "" {
			continue
		}
		out = append(out, analysis.SignatureChange{
			SymbolID:     cs.ID,
			NewSignature: sig,
		})
	}
	return out
}

// maxPRReviewRecomputeRounds bounds fixed-point recomputation when concurrent
// file drift occurs during pr_review_context. Overridable in tests.
var maxPRReviewRecomputeRounds = 4

// precomputedPRReviewVerify holds per-changed-symbol VerifyChanges outputs
// captured once BEFORE Pass 1's AnalyzeImpact / brief engine queries can
// mutate node.Meta in place, allowing exact filtering to any surviving symbol
// subset without re-reading node.Meta.
type precomputedPRReviewVerify struct {
	bySymbol map[string]*analysis.VerifyResult
	repoByID map[string]string
}

func precomputePRReviewVerify(reader graph.Reader, engine *query.Engine, changed []analysis.ChangedSymbol) *precomputedPRReviewVerify {
	if reader == nil || len(changed) == 0 {
		return nil
	}
	changes := changedSymbolsToSignatureChanges(reader, changed)
	if len(changes) == 0 {
		return nil
	}
	pre := &precomputedPRReviewVerify{
		bySymbol: make(map[string]*analysis.VerifyResult, len(changes)),
		repoByID: make(map[string]string, len(changes)),
	}
	for _, ch := range changes {
		if _, dup := pre.bySymbol[ch.SymbolID]; dup {
			continue
		}
		if n := reader.GetNode(ch.SymbolID); n != nil && n.RepoPrefix != "" {
			pre.repoByID[ch.SymbolID] = n.RepoPrefix
		}
		pre.bySymbol[ch.SymbolID] = analysis.VerifyChanges(reader, engine, []analysis.SignatureChange{ch})
	}
	return pre
}

func assemblePRReviewVerify(pre *precomputedPRReviewVerify, kept []analysis.ChangedSymbol) (*analysis.VerifyResult, reviewGate) {
	if pre == nil || len(pre.bySymbol) == 0 || len(kept) == 0 {
		return nil, reviewGate{
			Name: "verify_change", Status: prReviewPass,
			Detail: "no signature-bearing changed symbols to verify",
		}
	}
	type vKey struct {
		symbolID    string
		kind        string
		description string
	}
	merged := &analysis.VerifyResult{}
	seenSym := make(map[string]struct{}, len(kept))
	seenViol := make(map[vKey]struct{})
	changedRepos := make(map[string]bool)
	included := 0
	for _, cs := range kept {
		if cs.ID == "" {
			continue
		}
		if _, dup := seenSym[cs.ID]; dup {
			continue
		}
		seenSym[cs.ID] = struct{}{}
		res, ok := pre.bySymbol[cs.ID]
		if !ok || res == nil {
			continue
		}
		included++
		if rp := pre.repoByID[cs.ID]; rp != "" {
			changedRepos[rp] = true
		}
		merged.CheckedCallers += res.CheckedCallers
		merged.CallersLowerBound = merged.CallersLowerBound || res.CallersLowerBound
		merged.CheckedImpls += res.CheckedImpls
		merged.ReturnUsage = append(merged.ReturnUsage, res.ReturnUsage...)
		for _, e := range res.Errors {
			if !slices.Contains(merged.Errors, e) {
				merged.Errors = append(merged.Errors, e)
			}
		}
		for _, v := range res.Violations {
			k := vKey{symbolID: v.SymbolID, kind: v.Kind, description: v.Description}
			if _, dup := seenViol[k]; !dup {
				seenViol[k] = struct{}{}
				merged.Violations = append(merged.Violations, v)
			}
		}
	}
	if included == 0 {
		return nil, reviewGate{
			Name: "verify_change", Status: prReviewPass,
			Detail: "no signature-bearing changed symbols to verify",
		}
	}
	for _, v := range merged.Violations {
		if v.RepoPrefix != "" && !changedRepos[v.RepoPrefix] {
			merged.CrossRepoViolations = true
			break
		}
	}
	merged.Clean = len(merged.Violations) == 0 && len(merged.Errors) == 0
	return merged, prReviewVerifyGate(merged)
}

func mergeKnownFileRisk(dst, src map[string]string) {
	for fp, risk := range src {
		if fp == "" || risk == "" || risk == riskUnknown {
			continue
		}
		if prReviewRiskRank(risk) > prReviewRiskRank(dst[fp]) {
			dst[fp] = risk
		}
	}
}

func survivingFilePaths(diff *analysis.DiffResult, reader graph.Reader) []string {
	if diff == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(diff.ChangedSymbols))
	out := make([]string, 0, len(diff.ChangedSymbols))
	for _, cs := range diff.ChangedSymbols {
		if reach.IsImpactBinding(graph.NodeKind(cs.Kind)) {
			continue
		}
		fp := cs.FilePath
		if fp == "" && cs.ID != "" && reader != nil {
			if n := reader.GetNode(cs.ID); n != nil {
				fp = n.FilePath
			}
		}
		if fp == "" {
			continue
		}
		if _, dup := seen[fp]; !dup {
			seen[fp] = struct{}{}
			out = append(out, fp)
		}
	}
	return out
}

func shouldPreserveCriticalImpact(survivingFiles []string, knownFileRisk map[string]string, prevCompositeCritical bool) bool {
	hasUnscored := false
	for _, fp := range survivingFiles {
		risk := knownFileRisk[fp]
		if risk == string(analysis.RiskCritical) {
			return true
		}
		if risk == "" || risk == riskUnknown {
			hasUnscored = true
		}
	}
	return prevCompositeCritical && hasUnscored
}

func applyCriticalImpactLowerBound(out *prReviewContext, summary string) {
	if out.Impact == nil {
		out.Impact = &prReviewImpact{}
	}
	out.Impact.Risk = string(analysis.RiskCritical)
	out.Impact.LowerBound = true
	out.Impact.Summary = summary
	critGate := prReviewImpactGate(analysis.RiskCritical)
	critGate.Detail = summary
	replaced := false
	for i := range out.Gates {
		if out.Gates[i].Name == "impact" {
			out.Gates[i] = critGate
			replaced = true
			break
		}
	}
	if !replaced {
		out.Gates = append(out.Gates, critGate)
	}
}

// handlePRReviewContext runs the deterministic review gates for the
// changeset and returns the composite envelope.
func (s *Server) handlePRReviewContext(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.graph == nil {
		return mcp.NewToolResultError("no graph available — index a repo first"), nil
	}

	wantSection := prReviewSectionSet(req.GetString("sections", ""))
	wantVerify := req.GetBool("verify", true) && wantSection("verify")
	wantAudit := req.GetBool("audit_config", true) && wantSection("audit_config")
	wantDiffCtx := wantSection("diff_context")
	wantSimulate := wantSection("simulate")

	repoRoot, repoPrefix, extraAuthorityRoot, rootErr := s.resolveDiffRepoRoot(ctx, req, false)

	scope, baseRef, scopeErr := siblingDiffScope(req)

	// Enumerate the changeset. Caller-supplied ids take precedence; otherwise
	// map the git diff to changed symbols.
	baseReader := s.readerFor(ctx)
	reader := baseReader
	var (
		diff       *analysis.DiffResult
		verified   *verifiedGitDiff
		unresolved int
	)
	if idsArg := strings.TrimSpace(req.GetString("ids", "")); idsArg != "" {
		diff, unresolved = s.prReviewDiffFromIDs(ctx, idsArg)
	} else {
		if rootErr != nil {
			return mcp.NewToolResultError(rootErr.Error()), nil
		}
		if repoRoot == "" {
			return mcp.NewToolResultError("could not resolve a repository root for the changeset diff"), nil
		}
		if scopeErr != nil {
			return mcp.NewToolResultError(scopeErr.Error()), nil
		}
		var err error
		verified, err = s.mapVerifiedGitDiffContext(ctx, baseReader, repoRoot, repoPrefix, scope, baseRef, extraAuthorityRoot)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		diff = verified.diff
		reader = verified.reader
	}

	ids, impactIDs := reviewSymbolIDs(diff.ChangedSymbols)
	out := prReviewContext{
		Complete:       true,
		ChangedFiles:   diff.ChangedFiles,
		ChangedSymbols: len(diff.ChangedSymbols),
	}

	// Enrich the raw diff rows; only impactIDs seed the risk walks.
	communities, processes, err := s.analysisMembershipsForNodes(ctx, ids)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// Share one call-level impact budget across the composite impact walk and
	// every per-file walk in diff_context instead of renewing 3 s per file.
	impactCtx, cancelImpact := withDiffImpactBudget(ctx, s.diffImpactBudgetCap())
	defer cancelImpact()

	// Precompute verify_change ONCE before Pass 1's AnalyzeImpact / brief
	// queries can mutate node.Meta in place; recomputes filter this cache
	// cleanly to surviving verified symbols without re-reading node.Meta.
	var preVerify *precomputedPRReviewVerify
	if wantVerify {
		preVerify = precomputePRReviewVerify(reader, s.engineForReader(ctx, reader), diff.ChangedSymbols)
	}

	pass1FileRisk, _ := s.populatePRReviewSections(ctx, impactCtx, reader, diff, ids, impactIDs, preVerify, wantVerify, wantDiffCtx, communities, processes, &out)
	if unresolved > 0 {
		out.Complete = false
		out.Gates = append(out.Gates, reviewGate{
			Name: "diff_attribution", Status: prReviewWarn,
			Detail: detailf("%d changed symbol(s) not found in the selected graph; file attribution is incomplete", unresolved),
		})
	}

	// Post-section per-file witness and metadata validation before independent
	// simulate_chain / audit_agent_config sections append. Loops to a bounded
	// fixed point so consecutive drifts never downgrade a surviving verified
	// BLOCK gate to WARN.
	if verified != nil {
		knownFileRisk := make(map[string]string, len(pass1FileRisk))
		mergeKnownFileRisk(knownFileRisk, pass1FileRisk)
		curDiff := diff
		curIDs := ids
		prevCompositeCritical := out.Impact != nil && out.Impact.Risk == string(analysis.RiskCritical)

		// When diff_context was omitted and Pass 1 hit CRITICAL across multiple
		// files with remaining budget, record per-file risks so a later drift on
		// only the CRITICAL file does not force a false-positive BLOCK, while an
		// unscored surviving file still preserves CRITICAL fail-closed.
		if !wantDiffCtx && prevCompositeCritical && len(curIDs) > 0 && impactCtx.Err() == nil && len(survivingFilePaths(curDiff, reader)) > 1 {
			perFile, _ := computePerFileRisk(ctx, impactCtx, reader, curDiff, communities, processes)
			mergeKnownFileRisk(knownFileRisk, perFile)
		}

		revalidationExhausted := false
		for round := 0; ; round++ {
			dropped := s.reverifyDiffFiles(ctx, verified)
			if len(dropped) == 0 {
				break
			}

			nextDiff := &analysis.DiffResult{
				ChangedFiles: curDiff.ChangedFiles,
				FileChanges:  curDiff.FileChanges,
				Hunks:        curDiff.Hunks,
			}
			for _, cs := range curDiff.ChangedSymbols {
				if !dropped[cs.FilePath] {
					nextDiff.ChangedSymbols = append(nextDiff.ChangedSymbols, cs)
				}
			}
			nextIDs, nextImpactIDs := reviewSymbolIDs(nextDiff.ChangedSymbols)

			if len(out.DiffContext) > 0 {
				keptDC := out.DiffContext[:0]
				for _, sym := range out.DiffContext {
					if !dropped[sym.File] {
						keptDC = append(keptDC, sym)
					}
				}
				if len(keptDC) == 0 {
					out.DiffContext = nil
				} else {
					out.DiffContext = keptDC
				}
			}

			if len(nextIDs) == 0 {
				out.Gates = nil
				out.Verify = nil
				out.Impact = nil
				out.Contracts = nil
				out.Guards = nil
				out.DiffContext = nil
				out.ChangedSymbols = 0
				break
			}
			if len(nextIDs) == len(curIDs) {
				// Dropped file(s) contributed zero symbols to curIDs (e.g.,
				// comment-only drift): remaining verified files were just
				// checked by reverifyDiffFiles, so keep existing verified gates
				// including any BLOCK intact.
				out.ChangedSymbols = len(nextDiff.ChangedSymbols)
				break
			}

			curDiff = nextDiff
			curIDs = nextIDs
			survivingFiles := survivingFilePaths(curDiff, reader)

			if round >= maxPRReviewRecomputeRounds {
				// Bound reached under continuous concurrent drift: fail closed
				// without leaking drifted-file data or losing surviving BLOCKs.
				revalidationExhausted = true
				out.Complete = false
				out.ChangedSymbols = len(curDiff.ChangedSymbols)
				out.Gates = nil
				out.Verify = nil
				out.Impact = nil
				out.Contracts = nil
				out.Guards = nil
				if wantVerify {
					verifyRes, verifyGate := assemblePRReviewVerify(preVerify, curDiff.ChangedSymbols)
					out.Verify = verifyRes
					out.Gates = append(out.Gates, verifyGate)
				}
				if shouldPreserveCriticalImpact(survivingFiles, knownFileRisk, prevCompositeCritical) {
					applyCriticalImpactLowerBound(&out, "blast radius CRITICAL (verified lower bound; revalidation limit reached after repeated concurrent drift)")
				}
				if s.hasGuardRules(curIDs) || !s.architecture.IsEmpty() {
					guards := s.evaluateGuardRules(reader, curIDs)
					out.Guards = guards
					out.Gates = append(out.Gates, prReviewGuardGate(guards))
				}
				break
			}

			recomputed := prReviewContext{
				Complete:       true,
				ChangedFiles:   curDiff.ChangedFiles,
				ChangedSymbols: len(curDiff.ChangedSymbols),
			}
			reFileRisk, reIssues := s.populatePRReviewSections(ctx, impactCtx, reader, curDiff, curIDs, nextImpactIDs, preVerify, wantVerify, wantDiffCtx, communities, processes, &recomputed)
			mergeKnownFileRisk(knownFileRisk, reFileRisk)

			if reIssues.incomplete() && recomputed.Impact != nil && recomputed.Impact.Risk != string(analysis.RiskCritical) &&
				shouldPreserveCriticalImpact(survivingFiles, knownFileRisk, prevCompositeCritical) {
				applyCriticalImpactLowerBound(&recomputed, "blast radius CRITICAL (verified lower bound; recomputation incomplete: "+reIssues.reasons()+")")
			}
			for i := range recomputed.DiffContext {
				if prev, ok := knownFileRisk[recomputed.DiffContext[i].File]; ok {
					if recomputed.DiffContext[i].Risk == riskUnknown ||
						(!recomputed.Complete && prReviewRiskRank(prev) > prReviewRiskRank(recomputed.DiffContext[i].Risk)) {
						recomputed.DiffContext[i].Risk = prev
					}
				}
			}

			out.Gates = recomputed.Gates
			out.Verify = recomputed.Verify
			out.Impact = recomputed.Impact
			out.Contracts = recomputed.Contracts
			out.Guards = recomputed.Guards
			out.DiffContext = recomputed.DiffContext
			out.ChangedSymbols = recomputed.ChangedSymbols
			if !recomputed.Complete {
				out.Complete = false
			}
			prevCompositeCritical = out.Impact != nil && out.Impact.Risk == string(analysis.RiskCritical)
		}

		out.UnverifiedFiles = verified.unverifiedFiles
		out.MalformedDiffEntries = verified.hasMalformed
		var incompleteNotes []string
		if len(verified.unverifiedFiles) > 0 {
			incompleteNotes = append(incompleteNotes, detailf("%d changed file(s) have unverified graph revision; symbol attribution withheld (%s)",
				len(verified.unverifiedFiles), formatUnverifiedFileSummary(verified.unverifiedFiles)))
		}
		if verified.hasMalformed {
			incompleteNotes = append(incompleteNotes, "malformed diff entries skipped; symbol attribution incomplete")
		}
		if revalidationExhausted {
			incompleteNotes = append(incompleteNotes, "revalidation limit reached after repeated concurrent drift")
		}
		if len(incompleteNotes) > 0 {
			out.Complete = false
			note := strings.Join(incompleteNotes, "; ")
			if wantDiffCtx {
				updated := false
				for i := range out.Gates {
					if out.Gates[i].Name == "diff_context" {
						if out.Gates[i].Status == prReviewPass {
							out.Gates[i].Status = prReviewWarn
						}
						out.Gates[i].Detail += "; " + note
						updated = true
						break
					}
				}
				if !updated {
					out.Gates = append(out.Gates, reviewGate{
						Name:   "diff_context",
						Status: prReviewWarn,
						Detail: note,
					})
				}
			} else {
				out.Gates = append(out.Gates, reviewGate{
					Name:   "diff_attribution",
					Status: prReviewWarn,
					Detail: note,
				})
			}
		}
	}

	// --- section: simulate_chain (gated on an explicit overlay session) ---
	if wantSimulate {
		sim, gate, simErr := s.buildPRReviewSimulation(ctx, req)
		if simErr != nil {
			return nil, simErr
		}
		out.Simulation = sim
		if sim.Ran && !sim.Complete {
			out.Complete = false
		}
		out.Gates = append(out.Gates, gate)
	}

	// --- section: audit_agent_config ---
	if wantAudit {
		report := s.buildConfigAuditSection(ctx, repoRoot)
		out.ConfigAudit = report
		out.Gates = append(out.Gates, prReviewAuditGate(report))
	}

	if err := ctx.Err(); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	out.Verdict = worstVerdict(out.Gates)

	payload := prReviewContextPayload(out)

	if s.isGCX(ctx, req) {
		return s.gcxResponseWithBudget(req)(encodePRReviewContext(out))
	}
	return s.respondJSONOrTOON(ctx, req, payload)
}

// prReviewRepoRoot resolves the working-tree root for the changeset diff,
// mirroring the review tools' resolution order: an explicit repo selector
// (prefix or path), the lone tracked repo, or the session's cwd-bound repo.
// The prefix comes from that resolution, not from the root: a worktree view's
// root can sit outside every tracked root.
func (s *Server) prReviewRepoRoot(ctx context.Context, req mcp.CallToolRequest) (repoRoot, repoPrefix string) {
	return s.diffRepoScope(ctx, strings.TrimSpace(req.GetString("repo", "")))
}

// prReviewDiffFromIDs synthesises a DiffResult from caller-supplied symbol
// IDs so the rollup can run without a working tree. Each ID resolves to its
// graph node for the name / kind / file, and the file set is unioned.
func (s *Server) prReviewDiffFromIDs(ctx context.Context, idsArg string) (*analysis.DiffResult, int) {
	diff := &analysis.DiffResult{}
	unresolved := 0
	reader := s.readerFor(ctx)
	fileSet := map[string]bool{}
	seen := map[string]bool{}
	for _, raw := range strings.Split(idsArg, ",") {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		cs := analysis.ChangedSymbol{ID: id}
		if node := reader.GetNode(id); node != nil {
			cs.Name = node.Name
			cs.Kind = string(node.Kind)
			cs.FilePath = node.FilePath
			cs.Line = node.StartLine
			if node.FilePath != "" && !fileSet[node.FilePath] {
				fileSet[node.FilePath] = true
				diff.ChangedFiles = append(diff.ChangedFiles, node.FilePath)
			}
		} else {
			// A deleted declaration may still have indexed consumers.
			unresolved++
		}
		diff.ChangedSymbols = append(diff.ChangedSymbols, cs)
	}
	sort.Strings(diff.ChangedFiles)
	return diff, unresolved
}

// populatePRReviewSections populates Verify, Impact, DiffContext, Contracts,
// Guards, and Gates directly on out from reader and diff. Verify results are
// assembled from preVerify (computed once before Pass 1 while node.Meta is
// intact). Returns the per-file risk map (when diff_context ran) and any
// limits on the composite impact walk.
func (s *Server) populatePRReviewSections(
	ctx, impactCtx context.Context,
	reader graph.Reader,
	diff *analysis.DiffResult,
	ids, impactIDs []string,
	preVerify *precomputedPRReviewVerify,
	wantVerify, wantDiffCtx bool,
	communities *analysis.CommunityResult,
	processes *analysis.ProcessResult,
	out *prReviewContext,
) (map[string]string, diffImpactIssues) {
	var verifyGate *reviewGate
	if wantVerify {
		verifyResult, g := assemblePRReviewVerify(preVerify, diff.ChangedSymbols)
		out.Verify = verifyResult
		verifyGate = &g
	}

	// --- composite impact (verdict input; also exposed) ---
	var impactIssues diffImpactIssues
	if len(ids) > 0 {
		imp, issues := diffImpactWithinBudget(impactCtx, reader, impactIDs, communities, processes)
		impactIssues = issues
		if imp == nil {
			out.Impact = &prReviewImpact{Risk: riskUnknown, Summary: issues.detail()}
		} else {
			out.Impact = &prReviewImpact{
				Risk:                    string(imp.Risk),
				TotalAffected:           imp.TotalAffected,
				InferredCount:           imp.InferredCount,
				Summary:                 imp.Summary,
				LowerBound:              imp.LowerBound,
				Truncated:               imp.Truncated,
				UnverifiedParameterType: imp.UnverifiedParameterType,
			}
		}
		gate := prReviewImpactGate(analysis.RiskLevel(out.Impact.Risk))
		if issues.incomplete() {
			out.Complete = false
			if gate.Status == prReviewPass {
				gate.Status = prReviewWarn
			}
		}
		if issues != 0 {
			gate.Detail += " (" + issues.note() + ")"
		}
		out.Gates = append(out.Gates, gate)
	}

	// --- section: diff_context ---
	var fileRisk map[string]string
	if wantDiffCtx {
		dcSyms, dcFileRisk, dcIssues := s.buildDiffContextSection(ctx, impactCtx, reader, diff, communities, processes)
		fileRisk = dcFileRisk
		out.DiffContext = dcSyms
		dcStatus := prReviewPass
		dcDetail := detailf("%d changed symbol(s) across %d file(s)", len(out.DiffContext), len(diff.ChangedFiles))
		if dcIssues.incomplete() {
			out.Complete = false
			dcStatus = prReviewWarn
		}
		if dcIssues != 0 {
			dcDetail += " (" + dcIssues.note() + ")"
		}
		out.Gates = append(out.Gates, reviewGate{
			Name: "diff_context", Status: dcStatus, Detail: dcDetail,
		})
	}

	// --- contracts gate (always evaluated for the verdict) ---
	if len(ids) > 0 {
		contracts := s.computeContractImpactContext(ctx, ids)
		out.Contracts = contracts
		out.Gates = append(out.Gates, optionalContractReviewGate(contractConsumerStatusFromContext(ctx), contracts))
	}

	// --- section: verify_change gate (result assembled above) ---
	if verifyGate != nil {
		out.Gates = append(out.Gates, *verifyGate)
	}

	// --- guards gate (architecture + co-change / boundary rules) ---
	if len(ids) > 0 && (s.hasGuardRules(ids) || !s.architecture.IsEmpty()) {
		guards := s.evaluateGuardRules(reader, ids)
		out.Guards = guards
		out.Gates = append(out.Gates, prReviewGuardGate(guards))
	}
	return fileRisk, impactIssues
}

func computePerFileRisk(ctx, impactCtx context.Context, reader graph.Reader, diff *analysis.DiffResult, communities *analysis.CommunityResult, processes *analysis.ProcessResult) (map[string]string, diffImpactIssues) {
	fileIDs := map[string][]string{}
	for _, cs := range diff.ChangedSymbols {
		if ctx.Err() != nil {
			return nil, diffImpactSkipped
		}
		if cs.ID == "" {
			continue
		}
		fp := cs.FilePath
		if fp == "" {
			if node := reader.GetNode(cs.ID); node != nil {
				fp = node.FilePath
			}
		}
		if fp == "" {
			continue
		}
		ids := fileIDs[fp]
		if !reach.IsImpactBinding(graph.NodeKind(cs.Kind)) {
			ids = append(ids, cs.ID)
		}
		fileIDs[fp] = ids
	}
	filePaths := make([]string, 0, len(fileIDs))
	for fp := range fileIDs {
		filePaths = append(filePaths, fp)
	}
	sort.Strings(filePaths)

	fileRisk := make(map[string]string, len(filePaths))
	var issues diffImpactIssues
	for _, fp := range filePaths {
		if ctx.Err() != nil {
			return fileRisk, issues | diffImpactSkipped
		}
		imp, fileIssues := diffImpactWithinBudget(impactCtx, reader, fileIDs[fp], communities, processes)
		issues |= fileIssues
		if imp == nil {
			fileRisk[fp] = riskUnknown
			continue
		}
		fileRisk[fp] = string(imp.Risk)
	}
	return fileRisk, issues
}

// buildDiffContextSection builds the graph-enriched changed-symbol context —
// the same per-symbol enrichment diff_context surfaces (signature, depth-1
// callers/callees, community, processes) plus the per-file blast-radius risk
// tier, capped to keep the section bounded. Returns the full uncapped per-file
// risk map alongside the capped symbol list.
func (s *Server) buildDiffContextSection(ctx, impactCtx context.Context, reader graph.Reader, diff *analysis.DiffResult, communities *analysis.CommunityResult, processes *analysis.ProcessResult) ([]diffContextSymbol, map[string]string, diffImpactIssues) {
	const cap = 50
	if reader == nil {
		reader = s.readerFor(ctx)
	}
	engine := s.engineForReader(ctx, reader)

	fileRisk, issues := computePerFileRisk(ctx, impactCtx, reader, diff, communities, processes)
	var syms []diffContextSymbol
	for _, cs := range diff.ChangedSymbols {
		if ctx.Err() != nil {
			return nil, fileRisk, issues | diffImpactSkipped
		}
		if len(syms) >= cap {
			break
		}
		node := reader.GetNode(cs.ID)
		if node == nil {
			continue
		}
		info := diffContextSymbol{
			ID:   cs.ID,
			Name: cs.Name,
			Kind: cs.Kind,
			File: node.FilePath,
			Line: cs.Line,
			Risk: fileRisk[node.FilePath],
		}
		if sig, ok := node.Meta["signature"].(string); ok {
			info.Signature = sig
		}
		callers := engine.GetCallers(cs.ID, query.QueryOptions{Depth: 1, Limit: 10, Detail: "brief"})
		for _, cn := range callers.Nodes {
			if cn.ID != cs.ID {
				info.Callers = append(info.Callers, cn.ID)
			}
		}
		callees := engine.GetCallChain(cs.ID, query.QueryOptions{Depth: 1, Limit: 10, Detail: "brief"})
		for _, cn := range callees.Nodes {
			if cn.ID != cs.ID {
				info.Callees = append(info.Callees, cn.ID)
			}
		}
		if communities != nil {
			if cid, ok := communities.NodeToComm[cs.ID]; ok {
				info.Community = cid
			}
		}
		if processes != nil {
			info.Processes = processes.NodeToProcs[cs.ID]
		}
		syms = append(syms, info)
	}
	return syms, fileRisk, issues
}

// buildConfigAuditSection runs the agent-config drift audit over the repo's
// discovered config files. Returns nil when no root or no config files.
func (s *Server) buildConfigAuditSection(ctx context.Context, repoRoot string) *audit.Report {
	root := repoRoot
	if root == "" && s.indexer != nil {
		root = s.indexer.RootPath()
	}
	if root == "" {
		return nil
	}
	files := s.auditFilesWithinRepo(ctx, root, audit.DiscoverConfigFiles(root))
	if len(files) == 0 {
		return &audit.Report{Root: root, FilesScanned: 0}
	}
	return audit.AuditConfined(s.readerFor(ctx), root, files, s.auditMayStat(ctx))
}

// buildPRReviewSimulation runs the optional simulation section. It is gated
// behind an explicit overlay session id: buildSimulation can layer a shadow
// view on top of the base graph, but persisting / inheriting overlay state
// requires a real MCP session, and synthesising an empty one would silently
// diverge from the caller's actual buffers. So when no session id is supplied
// (via the `session_id` param or the request context) the section is omitted
// with a note rather than run against a phantom session. The base graph is
// never mutated regardless.
func (s *Server) buildPRReviewSimulation(ctx context.Context, req mcp.CallToolRequest) (*prReviewSimulation, reviewGate, error) {
	editsArg := strings.TrimSpace(req.GetString("edits", ""))
	if editsArg == "" {
		return &prReviewSimulation{
			Ran: false, GraphUntouched: true,
			Note: "no `edits` supplied — pass a JSON array of WorkspaceEdit objects to run the simulation section",
		}, reviewGate{
			Name: "simulate_chain", Status: prReviewPass,
			Detail: "skipped: no edits supplied",
		}, nil
	}

	sessionID := strings.TrimSpace(req.GetString("session_id", ""))
	if err := ValidateOverlaySessionID(sessionID); err != nil {
		// An explicit id is used as the overlay store key verbatim, so it
		// must not reach a cohort (`<session-id>/<cohort>`) directly. A
		// caller simulates on its own cohort via X-Gortex-Overlay-Session.
		return &prReviewSimulation{
			Ran: false, GraphUntouched: true,
			Note: "simulation section skipped: " + err.Error(),
		}, reviewGate{
			Name: "simulate_chain", Status: prReviewWarn,
			Detail: "skipped: " + string(ErrCodeInvalidArgument),
		}, nil
	}
	if sessionID == "" {
		if err := OverlayCohortError(ctx); err != nil {
			return &prReviewSimulation{
				Ran: false, GraphUntouched: true,
				Note: "simulation section skipped: " + err.Error(),
			}, reviewGate{
				Name: "simulate_chain", Status: prReviewWarn,
				Detail: "skipped: " + string(OverlayCohortErrorCode(err)),
			}, nil
		}
		sessionID = OverlayCohortIDFromContext(ctx)
	}
	if sessionID == "" {
		return &prReviewSimulation{
			Ran: false, GraphUntouched: true,
			Note: "simulation section skipped: pass an explicit `session_id` (an overlay session) — the simulation is not run against a synthesized or empty session",
		}, reviewGate{
			Name: "simulate_chain", Status: prReviewPass,
			Detail: "skipped: no overlay session id",
		}, nil
	}

	edits, err := parsePRReviewEdits(editsArg)
	if err != nil {
		return &prReviewSimulation{
			Ran: false, GraphUntouched: true, SessionID: sessionID,
			Note: "invalid edits: " + err.Error(),
		}, reviewGate{
			Name: "simulate_chain", Status: prReviewWarn,
			Detail: "invalid edits: " + err.Error(),
		}, nil
	}

	// Run the chain on top of the named session's overlay. buildSimulation
	// reads the overlay cohort via the request context, so thread the
	// resolved overlay store key onto the context it consumes verbatim
	// (it is already namespaced when it came from a cohort).
	simCtx := withOverlayStoreKey(ctx, sessionID)
	sim, simErr := s.buildSimulation(simCtx, edits, true)
	if simErr != nil {
		if ctxErr := requestContextError(simCtx, simErr); ctxErr != nil {
			return nil, reviewGate{}, ctxErr
		}
		return &prReviewSimulation{
			Ran: false, GraphUntouched: true, SessionID: sessionID,
			Note: "simulation failed: " + simErr.Error(),
		}, reviewGate{
			Name: "simulate_chain", Status: prReviewWarn,
			Detail: "simulation failed: " + simErr.Error(),
		}, nil
	}

	steps := make([]map[string]any, 0, len(sim.steps))
	brokenAny := false
	for i, step := range sim.steps {
		entry := map[string]any{
			"index":               i,
			"touched_files":       step.touchedFiles,
			"broken_callers":      step.brokenCallers,
			"broken_implementors": step.brokenImplementors,
			"summary":             step.summary,
		}
		step.issues.apply(entry)
		steps = append(steps, entry)
		if len(step.brokenCallers) > 0 || len(step.brokenImplementors) > 0 {
			brokenAny = true
		}
	}

	out := &prReviewSimulation{
		Ran:            true,
		Complete:       sim.issues == 0,
		SessionID:      sessionID,
		TotalSteps:     len(sim.steps),
		Steps:          steps,
		Cumulative:     sim.cumulative,
		GraphUntouched: true,
	}
	status := prReviewPass
	detail := detailf("%d step(s), no broken edges", len(sim.steps))
	if brokenAny {
		status = prReviewBlock
		detail = detailf("%d step(s) introduce broken callers / implementors", len(sim.steps))
	} else if sim.issues != 0 {
		status = prReviewWarn
		detail = "partial simulation: " + strings.Join(sim.issues.reasons(), "; ")
	}
	return out, reviewGate{Name: "simulate_chain", Status: status, Detail: detail}, nil
}

// parsePRReviewEdits parses the `edits` JSON array into WorkspaceEdits,
// reusing the same per-edit parser the simulate_chain handler uses.
func parsePRReviewEdits(raw string) ([]lsp.WorkspaceEdit, error) {
	if len(raw) > overlaySimulationInputMaxBytes {
		return nil, fmt.Errorf("edits input exceeds limit %d bytes", overlaySimulationInputMaxBytes)
	}
	var rawEdits []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &rawEdits); err != nil {
		return nil, errors.New("edits must be a JSON array of WorkspaceEdit objects: " + err.Error())
	}
	if len(rawEdits) == 0 {
		return nil, errors.New("edits array is empty")
	}
	if len(rawEdits) > overlaySimulationMaxSteps {
		return nil, fmt.Errorf("edits exceed limit %d", overlaySimulationMaxSteps)
	}
	edits := make([]lsp.WorkspaceEdit, 0, len(rawEdits))
	for i, re := range rawEdits {
		edit, err := parseWorkspaceEdit(string(re))
		if err != nil {
			return nil, fmt.Errorf("edit %d: %w", i, err)
		}
		if isEmptyEdit(edit) {
			return nil, fmt.Errorf("edit %d: workspace_edit contains no document changes", i)
		}
		edits = append(edits, edit)
	}
	return edits, nil
}

// detailf is a thin fmt.Sprintf alias keeping the gate detail call sites terse.
func detailf(format string, a ...any) string { return fmt.Sprintf(format, a...) }

// prReviewSectionSet returns a predicate over the optional sections honouring
// a comma-separated `sections` filter. An empty filter enables everything.
func prReviewSectionSet(arg string) func(string) bool {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return func(string) bool { return true }
	}
	want := map[string]bool{}
	for _, s := range strings.Split(arg, ",") {
		if s = strings.TrimSpace(s); s != "" {
			want[s] = true
		}
	}
	return func(name string) bool { return want[name] }
}

func prReviewRiskRank(risk string) int {
	switch risk {
	case string(analysis.RiskCritical):
		return 4
	case string(analysis.RiskHigh):
		return 3
	case string(analysis.RiskMedium):
		return 2
	case string(analysis.RiskLow):
		return 1
	default:
		return 0
	}
}

// prReviewImpactGate maps the composite blast-radius risk to a gate status:
// CRITICAL → BLOCK, HIGH / UNKNOWN → WARN, else PASS.
func prReviewImpactGate(risk analysis.RiskLevel) reviewGate {
	g := reviewGate{Name: "impact", Status: prReviewPass, Detail: "blast radius " + string(risk)}
	switch risk {
	case analysis.RiskCritical:
		g.Status = prReviewBlock
	case analysis.RiskHigh, analysis.RiskLevel(riskUnknown):
		g.Status = prReviewWarn
	}
	return g
}

// prReviewContractGate flags breaking contract drift as BLOCK, warnings as
// WARN.
func prReviewContractGate(c *contractImpact) reviewGate {
	g := reviewGate{Name: "contracts", Status: prReviewPass, Detail: "no contract-boundary impact"}
	if c == nil {
		return g
	}
	switch {
	case c.Breaking > 0:
		g.Status = prReviewBlock
		g.Detail = detailf("%d breaking contract change(s)", c.Breaking)
	case c.Warning > 0:
		g.Status = prReviewWarn
		g.Detail = detailf("%d contract warning(s)", c.Warning)
	default:
		g.Detail = detailf("%d affected contract(s)", len(c.Affected))
	}
	return g
}

// prReviewVerifyGate flags any signature violation as BLOCK.
func prReviewVerifyGate(r *analysis.VerifyResult) reviewGate {
	g := reviewGate{Name: "verify_change", Status: prReviewPass}
	if r != nil && len(r.Violations) == 0 && len(r.Errors) != 0 {
		g.Status = prReviewWarn
		g.Detail = detailf("verification incomplete: %s", r.Errors[0])
		return g
	}
	if r == nil || len(r.Violations) == 0 {
		g.Detail = "no signature violations"
		return g
	}
	g.Status = prReviewBlock
	g.Detail = detailf("%d signature violation(s)", len(r.Violations))
	return g
}

// prReviewGuardGate flags any guard / architecture violation as BLOCK.
func prReviewGuardGate(v []analysis.GuardViolation) reviewGate {
	g := reviewGate{Name: "guards", Status: prReviewPass, Detail: "no guard violations"}
	if len(v) > 0 {
		g.Status = prReviewBlock
		g.Detail = detailf("%d guard / architecture violation(s)", len(v))
	}
	return g
}

// prReviewAuditGate flags agent-config drift (stale refs / dead paths) as
// WARN — drift is advisory, never a merge blocker.
func prReviewAuditGate(r *audit.Report) reviewGate {
	g := reviewGate{Name: "audit_agent_config", Status: prReviewPass, Detail: "no agent-config drift"}
	if r == nil {
		g.Detail = "no agent-config files found"
		return g
	}
	drift := len(r.StaleRefs) + len(r.DeadPaths)
	if drift > 0 {
		g.Status = prReviewWarn
		g.Detail = detailf("%d stale ref(s) / dead path(s) across %d file(s)", drift, r.FilesScanned)
	}
	return g
}

// worstVerdict folds the gate statuses into the overall verdict: any BLOCK →
// BLOCK, else any WARN → WARN, else PASS.
func worstVerdict(gates []reviewGate) string {
	verdict := prReviewPass
	for _, g := range gates {
		switch g.Status {
		case prReviewBlock:
			return prReviewBlock
		case prReviewWarn:
			verdict = prReviewWarn
		}
	}
	return verdict
}

// prReviewContextPayload renders the envelope to a map so the JSON / TOON
// path and the GCX encoder share one field vocabulary. The struct already
// JSON-marshals cleanly; the map indirection keeps the budget degradation
// path (respondJSONOrTOON) able to trim the longest list.
func prReviewContextPayload(out prReviewContext) map[string]any {
	m := map[string]any{
		"verdict":         out.Verdict,
		"complete":        out.Complete,
		"gates":           out.Gates,
		"changed_files":   out.ChangedFiles,
		"changed_symbols": out.ChangedSymbols,
	}
	if len(out.UnverifiedFiles) > 0 {
		m["unverified_files"] = out.UnverifiedFiles
	}
	if out.MalformedDiffEntries {
		m["malformed_diff_entries"] = true
	}
	if out.DiffContext != nil {
		m["diff_context"] = out.DiffContext
	}
	if out.Impact != nil {
		m["impact"] = out.Impact
	}
	if out.Contracts != nil {
		m["contracts"] = out.Contracts
	}
	if out.Verify != nil {
		m["verify"] = out.Verify
	}
	if out.Guards != nil {
		m["guards"] = out.Guards
	}
	if out.Simulation != nil {
		m["simulation"] = out.Simulation
	}
	if out.ConfigAudit != nil {
		m["config_audit"] = out.ConfigAudit
	}
	return m
}
