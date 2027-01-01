package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/review"
)

// postReviewFindings is the package-level seam over review.PostFindings. It
// defaults to the real (forge-network-backed) post; a test swaps it for a
// closure that records the call and returns a canned result, so the post_review
// handler is exercised end-to-end with no network. Keep this the only
// indirection over the post call.
var postReviewFindings = review.PostFindings

// handlePostReview runs (or accepts) a review for a pull request and posts the
// findings as inline review comments. It honours the secret-redaction and
// public-repo gates in review.PostFindings:
//
//   - every comment body is run through RedactSecrets before any payload is
//     built or any request is sent;
//   - posting to a public / fork PR requires allow_public (config or the flag);
//   - dry_run returns the would-post (redacted) payloads without a network call.
//
// Findings are sourced either from an explicit `findings` JSON array (the gated
// findings from a prior review / review_pack call) or, when absent, by running
// the deterministic review rulepack over the changeset / pasted diff.
func (s *Server) handlePostReview(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.graph == nil {
		return mcp.NewToolResultError("no graph available — index a repo first"), nil
	}

	number := req.GetInt("number", 0)
	if number <= 0 {
		return mcp.NewToolResultError("number is required (the PR / MR number to post on)"), nil
	}

	repo := strings.TrimSpace(req.GetString("repo", ""))
	repoRoot, repoPrefix := s.diffRepoScope(ctx, repo)

	findings, err := s.postReviewFindingsFor(ctx, req, repoRoot, repoPrefix)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	target := review.PostTarget{
		Provider: strings.TrimSpace(req.GetString("provider", "github")),
		Owner:    strings.TrimSpace(req.GetString("owner", "")),
		Repo:     strings.TrimSpace(req.GetString("repo_name", "")),
		PRNumber: number,
		// Public / fork status is caller-supplied (the forge-identity lookup that
		// would derive it is a network call out of scope here). Default false →
		// the public-repo gate refuses unless the caller opts in.
		Public: req.GetBool("public", false),
	}

	opts := review.NewPostOptions()
	opts.DryRun = req.GetBool("dry_run", false)
	opts.Summary = strings.TrimSpace(req.GetString("summary", ""))
	opts.AsSingleReview = true
	// allow_public defaults to the configured review.post.allow_public, overridden
	// to true by an explicit confirm_public.
	opts.AllowPublic = s.reviewAllowPublic(repo) || req.GetBool("confirm_public", false)
	// refuse_on_secret defaults on (drop a finding that quoted a secret); a caller
	// can opt to post the redacted version instead.
	opts.RefuseOnSecret = req.GetBool("refuse_on_secret", true)

	res, err := postReviewFindings(ctx, repoRoot, target, findings, opts)
	if err != nil {
		// The public-repo gate is a structured refusal, not a tool failure.
		return s.respondJSONOrTOON(ctx, req, map[string]any{
			"error":  err.Error(),
			"posted": res.Posted,
		})
	}

	payload := map[string]any{
		"posted":   res.Posted,
		"skipped":  res.Skipped,
		"redacted": res.Redacted,
		"dry_run":  opts.DryRun,
		"total":    len(findings),
	}
	if res.ReviewURL != "" {
		payload["review_url"] = res.ReviewURL
	}
	if opts.DryRun {
		payload["payloads"] = res.Payloads
	}
	return s.respondJSONOrTOON(ctx, req, payload)
}

// reviewAllowPublic reports the operator's review.post.allow_public gate. It
// defaults to false — the safe default so a misconfigured token never leaks
// comments to a public PR — and ignores the repository's own config.
func (s *Server) reviewAllowPublic(string) bool {
	// Operator config only: a repository's own .gortex.yaml must not be able
	// to waive the public-repository gate for itself.
	return s.operatorReviewAllowPublic
}

// postReviewFindingsFor resolves the findings to post: an explicit `findings`
// JSON array (gated findings from a prior review call) takes precedence;
// otherwise the deterministic review rulepack runs over the changeset / pasted
// diff and its report findings are used.
func (s *Server) postReviewFindingsFor(ctx context.Context, req mcp.CallToolRequest, repoRoot, repoPrefix string) ([]review.Finding, error) {
	if raw := strings.TrimSpace(req.GetString("findings", "")); raw != "" {
		var findings []review.Finding
		if err := json.Unmarshal([]byte(raw), &findings); err != nil {
			return nil, fmt.Errorf("invalid findings JSON: %v", err)
		}
		return findings, nil
	}

	diffText, diffProvided, err := parseDiffArg(req)
	if err != nil {
		return nil, err
	}
	scope, baseRef, err := siblingDiffScope(req)
	if err != nil && !diffProvided {
		return nil, err
	}
	if repoRoot == "" && !diffProvided {
		return nil, fmt.Errorf("no findings supplied and no changeset to review (set `findings` or a repo / diff)")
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
		return nil, err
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
		return nil, err
	}
	if report == nil {
		return nil, nil
	}
	return report.Findings, nil
}
