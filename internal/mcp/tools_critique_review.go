package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/review"
)

// registerCritiqueReviewTool wires critique_review — a second, adversarial LLM
// pass over a PRIOR review's findings. Given the findings of an earlier review /
// review_pack call (or a re-run of the deterministic review over the changeset)
// plus the changeset diff as grounding, it asks the model which findings are
// false positives or low-value, drops those, and returns the kept set, the
// dropped findings each annotated with the reason it was removed, and a revised
// worst-of verdict over what survived.
//
// The pass is conservative by construction: it keeps a finding unless the model
// explicitly and confidently drops it, so a disabled / failing / unparseable LLM
// is a no-op pass-through (every finding kept). Deferred: it lands in the lazy
// catalog unless lazy tools are disabled.
func (s *Server) registerCritiqueReviewTool() {
	s.addTool(
		mcp.NewTool("critique_review",
			mcp.WithDescription("Run a second, adversarial self-critique pass over a PRIOR review's findings to catch false positives and low-value noise. Takes the findings from an earlier `review` / `review_pack` call as a JSON array (the `findings` argument) — or, when omitted, re-runs the deterministic review rulepack over the changeset (`base`/`scope`/`diff`) to produce them — then asks the configured LLM, grounded in the changeset diff, which findings are genuine versus false positives or too speculative to act on. Returns the kept findings (the filtered set), the dropped findings each with the reason it was removed, the count of uncertain-but-kept findings, and a revised BLOCK/REVIEW/APPROVE verdict recomputed over the kept set. Conservative: a finding is kept unless the model explicitly drops it, so a disabled or failing LLM is a no-op pass-through that keeps everything. Requires a configured LLM provider; without one the findings are returned unfiltered with llm_used=false and an 'llm not configured' summary."),
			mcp.WithString("findings", mcp.Description("JSON array of prior review findings to critique (from a `review` / `review_pack` call). When omitted, the deterministic review rulepack runs over the changeset to produce findings.")),
			mcp.WithString("prior_review", mcp.Description("Alias for `findings`: a JSON array of prior findings. Accepted for parity with callers that name the prior review explicitly.")),
			mcp.WithString("base", mcp.Description("Base git ref (e.g. main) selecting the changeset when deriving findings or grounding the critique. Alias for scope=compare + base_ref=base.")),
			mcp.WithString("base_ref", mcp.Description("Base ref to compare with (default: main); omit scope or use compare.")),
			mcp.WithString("scope", mcp.Description("Changeset scope: unstaged (default), staged, all, or compare. Ignored when `base` or `diff` is set.")),
			mcp.WithString("diff", mcp.Description("Raw unified-diff text to ground the critique and derive findings when `findings` is omitted (no git runs; `scope`/`base` ignored).")),
			mcp.WithString("repo", mcp.Description("Repository prefix to resolve the working tree (multi-repo mode).")),
			mcp.WithNumber("max_tokens", mcp.Description("Cap the critique LLM request at approximately this many tokens (default 1500).")),
			mcp.WithString("format", mcp.Description("Output format: json (default), gcx (GCX1 compact wire format), or toon")),
			mcp.WithNumber("max_bytes", mcp.Description("Cap the marshaled response at this many bytes. The longest list is trimmed; truncation metadata rides on the response. Omit for no cap.")),
			withScopeParams("project", "ref", "workspace"),
		),
		s.handleCritiqueReview,
	)
}

// critiqueReviewResult is the wire shape of a critique_review call: the kept
// findings, the dropped findings each with its critique reason, the count of
// uncertain-but-kept findings, the revised verdict, a one-line summary, and the
// elapsed LLM time. LLMUsed reports whether the model actually adjudicated (vs.
// the no-op pass-through).
type critiqueReviewResult struct {
	Verdict   string                    `json:"verdict"`
	Summary   string                    `json:"summary"`
	Kept      []review.Finding          `json:"kept"`
	Dropped   []review.CritiquedFinding `json:"dropped"`
	Uncertain int                       `json:"uncertain"`
	KeptCount int                       `json:"kept_count"`
	Total     int                       `json:"total"`
	LLMUsed   bool                      `json:"llm_used"`
	ElapsedMs int64                     `json:"elapsed_ms"`
}

// handleCritiqueReview resolves the prior findings (explicit JSON or a re-run of
// the deterministic review), runs the self-critique pass grounded in the
// changeset diff, and returns the kept / dropped envelope with a revised verdict.
func (s *Server) handleCritiqueReview(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.graph == nil {
		return mcp.NewToolResultError("no graph available — index a repo first"), nil
	}

	diffText, diffProvided, err := parseDiffArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// gen is nil without a configured LLM; the pass then keeps every finding
	// and the verdict is computed over all of them.
	gen := s.critiqueLLMGen()

	repoRoot, repoPrefix := s.prReviewRepoRoot(ctx, req)

	findings, prepDiff, haveRawDiff, err := s.critiqueFindingsWithDiff(ctx, req, repoRoot, repoPrefix)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// Ground the critique on the changeset diff. An explicit pasted diff is used
	// as-is; a changeset already diffed by critiqueFindingsWithDiff is reused
	// without spawning git a second time; otherwise check reviewAccessPolicy
	// before reading live disk via changesetRawDiff (never reading disk on
	// committed-tree git_ref views or disallowed repos).
	grounding := diffText
	if gen != nil && !diffProvided {
		if haveRawDiff {
			grounding = prepDiff
		} else if repoRoot != "" {
			_, _, diskReadAllowed, policyErr := s.reviewAccessPolicy(ctx, req, repoRoot, repoPrefix)
			if policyErr == nil && diskReadAllowed {
				scope, baseRef, err := siblingDiffScope(req)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				grounding, err = s.changesetRawDiff(ctx, repoRoot, scope, baseRef)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
			}
		}
	}

	if gen != nil {
		diffRoot := repoRoot
		if diffProvided {
			diffRoot = ""
		}
		grounding = s.redactDiff(ctx, diffRoot, grounding)
	}

	maxTokens := req.GetInt("max_tokens", 1500)

	t0 := time.Now()
	res := review.Critique(ctx, gen, findings, grounding, maxTokens)
	elapsed := time.Since(t0).Milliseconds()

	out := critiqueReviewResult{
		Verdict:   string(res.Verdict),
		Summary:   res.Summary,
		Kept:      res.Kept,
		Dropped:   res.Dropped,
		Uncertain: res.Uncertain,
		KeptCount: len(res.Kept),
		Total:     len(findings),
		LLMUsed:   res.LLMUsed,
		ElapsedMs: elapsed,
	}
	if gen == nil {
		out.Summary = "llm not configured — critique skipped; no findings dropped"
	}
	if out.Kept == nil {
		out.Kept = []review.Finding{}
	}
	if out.Dropped == nil {
		out.Dropped = []review.CritiquedFinding{}
	}

	if s.isGCX(ctx, req) {
		return s.gcxResponseWithBudget(req)(encodeCritiqueReview(out))
	}
	if s.isTOON(ctx, req) {
		return returnTOON(critiqueReviewPayload(out))
	}
	return s.respondJSONOrTOON(ctx, req, critiqueReviewPayload(out))
}

// critiqueLLMGen returns the critique pass's LLM seam: the test-only override
// when set, else a closure over the LLM service's Generate when one is enabled,
// else nil (the handler then returns the findings unfiltered, with an 'llm not
// configured' summary). Mirrors the review tool's LLM seam.
func (s *Server) critiqueLLMGen() review.LLMGen {
	if s.critiqueLLMGenOverride != nil {
		return s.critiqueLLMGenOverride()
	}
	if s.llmService == nil || !s.llmService.Enabled() {
		return nil
	}
	return func(ctx context.Context, prompt string, maxTokens int) (string, error) {
		return s.llmService.Generate(ctx, prompt, maxTokens)
	}
}

// critiqueFindingsFor resolves the findings to critique: an explicit `findings`
// (or `prior_review`) JSON array takes precedence; otherwise the deterministic
// review rulepack runs over the changeset / pasted diff and its report findings
// are used. Mirrors postReviewFindingsFor.
func (s *Server) critiqueFindingsFor(ctx context.Context, req mcp.CallToolRequest, repoRoot, repoPrefix string) ([]review.Finding, error) {
	findings, _, _, err := s.critiqueFindingsWithDiff(ctx, req, repoRoot, repoPrefix)
	return findings, err
}

// parseCritiqueFindingsArg reads the optional `findings` argument (or its
// `prior_review` alias) as either a JSON-encoded array string or a JSON array
// value directly. Any other non-nil, non-string value returns an error naming
// the argument instead of silently falling back to the review rulepack.
func parseCritiqueFindingsArg(req mcp.CallToolRequest) (findings []review.Finding, provided bool, err error) {
	args := req.GetArguments()
	if args == nil {
		return nil, false, nil
	}
	for _, arg := range []struct {
		name string
		val  any
	}{
		{"findings", args["findings"]},
		{"prior_review", args["prior_review"]},
	} {
		name, val := arg.name, arg.val
		if val == nil {
			continue
		}
		if s, isStr := val.(string); isStr {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				continue
			}
			var parsed []review.Finding
			if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return nil, true, fmt.Errorf("invalid %s JSON: %v", name, err)
			}
			return parsed, true, nil
		}
		if _, isBytes := val.([]byte); !isBytes {
			if rv := reflect.ValueOf(val); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
				encoded, err := json.Marshal(val)
				if err != nil {
					return nil, true, fmt.Errorf("invalid %s JSON: %v", name, err)
				}
				var parsed []review.Finding
				if err := json.Unmarshal(encoded, &parsed); err != nil {
					return nil, true, fmt.Errorf("invalid %s JSON: %v", name, err)
				}
				return parsed, true, nil
			}
		}
		return nil, true, fmt.Errorf("%s must be a JSON array or JSON array string", name)
	}
	return nil, false, nil
}

func (s *Server) critiqueFindingsWithDiff(ctx context.Context, req mcp.CallToolRequest, repoRoot, repoPrefix string) (findings []review.Finding, rawDiff string, haveRawDiff bool, err error) {
	parsed, provided, err := parseCritiqueFindingsArg(req)
	if err != nil {
		return nil, "", false, err
	}
	if provided {
		return parsed, "", false, nil
	}

	diffText, diffProvided, err := parseDiffArg(req)
	if err != nil {
		return nil, "", false, err
	}
	scope, baseRef, err := siblingDiffScope(req)
	if err != nil && !diffProvided {
		return nil, "", false, err
	}
	if repoRoot == "" && !diffProvided {
		return nil, "", false, errors.New("no findings supplied and no changeset to review (set `findings` or a repo / diff)")
	}

	prep, err := s.prepareReviewChangeset(ctx, req, reviewChangesetOpts{
		repoRoot:        repoRoot,
		repoPrefix:      repoPrefix,
		scope:           scope,
		baseRef:         baseRef,
		diffText:        diffText,
		diffProvided:    diffProvided,
		needImpact:      false,
		needChangeView:  false,
		needPackSources: false,
	})
	if err != nil {
		return nil, "", false, err
	}

	ruleRoot := ""
	if prep.diskReadAllowed {
		ruleRoot = repoRoot
	}
	suppStore, suppRepoKey := s.reviewSuppressions()
	report, err := review.Run(ctx, s.readerFor(ctx), nil, review.Options{
		RepoRoot:        ruleRoot,
		RepoPrefix:      repoPrefix,
		Scope:           scope,
		BaseRef:         baseRef,
		Diff:            diffText,
		DiffProvided:    diffProvided,
		DiffResult:      prep.diff,
		Checks:          prep.checks,
		RulepackMatches: prep.rulepack,
		Suppressions:    suppStore,
		RepoKey:         suppRepoKey,
	})
	if err != nil {
		return nil, "", false, err
	}
	if report == nil {
		return nil, prep.rawDiff, true, nil
	}
	return report.Findings, prep.rawDiff, true, nil
}

// changesetRawDiff returns the raw unified diff of the whole changeset (all
// changed files) used to ground the critique prompt. It reuses the same
// scope-aware git-diff arg selection the sibling-diff path uses, with no
// pathspec so every changed file is included.
func (s *Server) changesetRawDiff(ctx context.Context, repoRoot, scope, baseRef string) (string, error) {
	// Route through gitcmd. Use the handler ctx (cancelled on session teardown);
	// bound it at 30s when it carries no deadline. Run returns raw stdout so the
	// grounding text is byte-identical to the pre-gitcmd output.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	out, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, siblingDiffArgs(scope, baseRef)...)
	if err != nil {
		// Git exits 0 for an empty diff, so an error always means that the
		// diff was not read, with or without output.
		return "", fmt.Errorf("git diff failed: %w", err)
	}
	return string(out), nil
}

// critiqueReviewPayload projects the result onto the wire map shape so the JSON /
// TOON path and the byte/token budget machinery share one field vocabulary with
// the GCX encoder.
func critiqueReviewPayload(out critiqueReviewResult) map[string]any {
	kept := make([]map[string]any, 0, len(out.Kept))
	for _, f := range out.Kept {
		kept = append(kept, findingRowMap(f))
	}
	dropped := make([]map[string]any, 0, len(out.Dropped))
	for _, d := range out.Dropped {
		row := findingRowMap(d.Finding)
		row["critique_verdict"] = string(d.Verdict)
		row["critique_reason"] = d.Reason
		dropped = append(dropped, row)
	}
	return map[string]any{
		"verdict":    out.Verdict,
		"summary":    out.Summary,
		"kept":       kept,
		"dropped":    dropped,
		"uncertain":  out.Uncertain,
		"kept_count": out.KeptCount,
		"total":      out.Total,
		"llm_used":   out.LLMUsed,
		"elapsed_ms": out.ElapsedMs,
	}
}

// findingRowMap projects a finding onto the inline-comment field vocabulary used
// across the review surface.
func findingRowMap(f review.Finding) map[string]any {
	line := f.Line
	if line == 0 {
		line = f.StartLine
	}
	row := map[string]any{
		"file":     f.File,
		"line":     line,
		"severity": string(f.Severity),
		"message":  f.Message,
		"rule":     f.Rule,
		"category": f.Category,
	}
	if f.Source != "" {
		row["source"] = f.Source
	}
	if f.IdentityKey != "" {
		row["identity_key"] = f.IdentityKey
	}
	return row
}
