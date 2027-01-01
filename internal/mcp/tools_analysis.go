package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reach"
	"go.uber.org/zap"
)

// detectDiffError gives failed repository discovery its own code and points
// the caller to `ranges`, which reads the graph.
func detectDiffError(err error, repoRoot string) *mcp.CallToolResult {
	if errors.Is(err, analysis.ErrNotInWorkTree) {
		return NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeNotGitRepository,
			Message:   fmt.Sprintf("detect compares against git, and Git could not discover a repository from %s", repoRoot),
			Data: map[string]any{
				"repo_root": repoRoot,
				"hint":      `call change(operation:"ranges") on the paths you edited instead; it reads the graph and answers on a non-git root`,
			},
		})
	}
	return mcp.NewToolResultError(err.Error())
}

const detectWaitOptions = `require_fresh:true, freshness_scope:"relations" and a future RFC3339 wait_deadline`
const detectWaitHint = "For current symbols, repeat this call with " + detectWaitOptions + "."

func (s *Server) registerAnalysisTools() {
	s.addTool(
		mcp.NewTool("get_communities",
			mcp.WithDescription("Returns functional clusters discovered by community detection. Without id: list all communities with summaries. With id: full details of a specific community (members, files, cohesion). Members and files are clamped to the session workspace."),
			mcp.WithString("id", mcp.Description("Optional community ID (e.g. community-0). When set, returns full details of that community instead of the list.")),
			mcp.WithString("repo", mcp.Description("Narrow to a single repository prefix (tracked name or path). The partition is computed over the whole index, so this is clamped and widened to the session workspace; the response discloses it.")),
			mcp.WithString("project", mcp.Description("Narrow to the repositories in a project. Clamped and widened to the session workspace like repo.")),
			mcp.WithString("workspace", mcp.Description("Restrict to the active workspace slug; daemon sessions may only name their own workspace.")),
			mcp.WithString("scope", mcp.Description("Name of a saved scope (see save_scope). Clamped and widened to the session workspace like repo.")),
			withScopeParams("ref"),
		),
		s.handleGetCommunities,
	)

	s.addTool(
		mcp.NewTool("get_processes",
			mcp.WithDescription("Returns discovered execution flows — named chains of function calls starting from entry points. Without id: list all processes. With id: full step-by-step call chain for that process."),
			mcp.WithString("id", mcp.Description("Optional process ID (e.g. process-0). When set, returns the full step-by-step call chain for that process instead of the list.")),
			mcp.WithString("repo", mcp.Description("Narrow to a single repository prefix (tracked name or path), clamped to the session workspace. Steps outside it are excised from the chains.")),
			mcp.WithString("project", mcp.Description("Narrow to the repositories in a project, clamped to the session workspace.")),
			mcp.WithString("workspace", mcp.Description("Restrict to the active workspace slug; daemon sessions may only name their own workspace.")),
			mcp.WithString("scope", mcp.Description("Name of a saved scope (see save_scope) — its repositories narrow the flows, clamped to the session workspace.")),
			mcp.WithString("format", mcp.Description("Output format: json (default), gcx (GCX1 compact wire format), or toon")),
			mcp.WithNumber("max_bytes", mcp.Description("Cap the marshaled response at this many bytes; truncation metadata rides on the response.")),
			withScopeParams("ref"),
		),
		s.handleGetProcesses,
	)

	s.addTool(
		mcp.NewTool("detect_changes",
			mcp.WithDescription("Map Git changes to symbols and impact; wait using after_receipt or after_transaction. Check changed_files even without symbols. Only unstaged/all include untracked; ignored files are excluded."),
			mcp.WithString("scope", mcp.Description("unstaged, staged, all, or compare. Defaults to compare with base_ref, otherwise unstaged.")),
			mcp.WithString("path", mcp.Description("One literal file in the selected working tree (either path of a rename).")),
			mcp.WithString("base_ref", mcp.Description("Branch/commit for compare scope (default: main). Omit scope or set it to compare.")),
			mcp.WithString("repo", mcp.Description("Repository prefix or path (multi-repo mode); defaults to the lone tracked repo or the session's cwd-bound repo")),
			mcp.WithBoolean("summary_only", mcp.Description("Return only by_depth_counts and drop the per-depth row lists — the cheapest blast-radius shape.")),
			mcp.WithNumber("offset", mcp.Description("Skip affected rows in depth order; page by_depth with limit.")),
			mcp.WithNumber("limit", mcp.Description("Max affected rows to return in by_depth (default 100). by_depth_counts always reports the full per-depth totals.")),
			mcp.WithString("after_receipt", mcp.Description("Wait for mutation_receipt or reindex_receipt (5s or wait_deadline).")),
			mcp.WithString("after_transaction", mcp.Description("Wait for a batch transaction_id instead.")),
			mcp.WithString("answer_deadline", mcp.Description("Opt-in RFC3339 deadline: past it, return a partial (complete:false, files_pending:true) and cancel. Set after wait_deadline.")),
			withCompactParam(),
		),
		s.handleDetectChanges,
	)

	s.addTool(
		mcp.NewTool("suggest_queries",
			mcp.WithDescription("Cold-start helper: returns 5-10 starter exploration queries for an unfamiliar repository, derived from its entry points, load-bearing hubs, community bridges, and largest subsystems. Run at session start to orient before reaching for search_symbols / smart_context."),
			mcp.WithNumber("limit", mcp.Description("Max suggestions to return (default 8, capped at 20).")),
			mcp.WithString("format", mcp.Description("Output format: json (default), gcx (GCX1 compact wire format), or toon")),
		),
		s.handleSuggestQueries,
	)

	s.addTool(
		mcp.NewTool("search_text",
			mcp.WithDescription("Trigram-accelerated literal (or regexp) code search across the indexed repository — the alt grep backbone. Each hit carries the enclosing graph symbol (symbol_id / symbol_name) so you see which function or method a match landed in without a follow-up call. A trigram index narrows the candidate files, so a repo-wide search costs roughly the size of the matching files, not the whole tree. Use for literal-string / regexp lookups; use search_symbols for symbol-name / concept queries."),
			mcp.WithString("query", mcp.Description("Literal substring (case-sensitive) to search for — or a regular expression when regexp=true.")),
			mcp.WithBoolean("regexp", mcp.Description("Treat query as a regular expression instead of a literal substring. An invalid pattern is returned as a tool error. Default false.")),
			mcp.WithNumber("limit", mcp.Description("Max matching lines to return (default 100, capped at 1000). A bound result sets _truncated_by_limit.")),
			mcp.WithString("path", mcp.Description(searchPathDescription)),
			mcp.WithString("repo", mcp.Description("Restrict matches to a single repository prefix.")),
			mcp.WithString("project", mcp.Description("Restrict matches to repositories in a specific project.")),
			mcp.WithString("workspace", mcp.Description("Restrict matches to the active workspace slug; daemon sessions may only name their own workspace.")),
			mcp.WithString("scope", mcp.Description("Name of a saved scope (see save_scope) -- its repositories and paths narrow the matches. Ignored for repositories when an explicit repo / project / ref is also given.")),
			mcp.WithString("format", mcp.Description("Output format: json (default), text (line-addressable), gcx, or toon")),
			withScopeParams("ref"),
		),
		s.handleSearchText,
	)
}

// handleGetCommunities lists (or details) the cached community partition,
// clamped to the caller's workspace.
//
// `analyze kind=communities` is a facade alias that forwards straight to
// this tool, so the analyze dispatcher's resolveScope never runs here — the
// clamp has to be applied by the handler, exactly as PR #395 did for
// audit_health and find_clones. Community detection runs one partition over
// the whole index, so the clamp is the same workspace-only shape the sibling
// kinds use (analyze clusters / concepts / suggest_boundaries): a repo /
// project / scope narrowing is resolved for the response's scope_applied and
// then widened to the workspace, which workspaceScopeBlock discloses in the
// body. Repo-narrowing the members of a partition cell would return a
// "community" of no graph the caller can name, and would make this kind
// disagree with `analyze kind=clusters` over the very same cached partition.
func (s *Server) handleGetCommunities(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	resolved, errResult := s.resolveScope(ctx, req, IntentAnalyze)
	if errResult != nil {
		return errResult, nil
	}
	if pending := s.ensureAnalysis(); !pending.Ready {
		return s.respondScopedJSONOrTOON(ctx, req, analysisPendingPayload(pending, "communities"), resolved)
	}
	// Clamp before the id branch: an out-of-workspace id then reports the
	// same "not found" as a fabricated one, so the boundary is not
	// probeable, and a community that straddles the boundary still has its
	// foreign members dropped.
	comms := s.communitiesInSessionScope(ctx, s.getCommunities())
	// The partition is the server-wide one, computed over the base corpus
	// rather than through this request's reader, so under a view every answer
	// built from it describes the base.
	annotateBaseScoped(ctx, graphview.CapSyntaxGraph)

	// If id is provided, return the single community in detail.
	if id := req.GetString("id", ""); id != "" {
		if comms == nil {
			return mcp.NewToolResultError("no communities detected yet"), nil
		}
		for _, c := range comms.Communities {
			if c.ID == id {
				return s.respondScopedJSONOrTOON(ctx, req, c, resolved)
			}
		}
		return mcp.NewToolResultError("community not found: " + id), nil
	}

	// Otherwise return the list of summaries.
	if comms == nil || len(comms.Communities) == 0 {
		empty := map[string]any{
			"communities": []any{},
			"message":     "no communities detected yet — run index_repository first",
		}
		if blk := s.workspaceScopeBlock(ctx, req, "communities"); blk != nil {
			empty["scope"] = blk
		}
		return s.respondScopedJSONOrTOON(ctx, req, empty, resolved)
	}

	// List mode deliberately omits per-community `files` (can be hundreds
	// of paths each). Callers who want that drill into a specific
	// community via `id`; the detail response includes the full member
	// set. `file_count` preserves size signal without the string array.
	// `repo_prefix` is the majority repo of the community's members so
	// UIs can render a badge without paging through every member id.
	type summary struct {
		ID         string  `json:"id"`
		Label      string  `json:"label"`
		Size       int     `json:"size"`
		FileCount  int     `json:"file_count"`
		Cohesion   float64 `json:"cohesion"`
		RepoPrefix string  `json:"repo_prefix"`
		ParentID   string  `json:"parent_id,omitempty"`
	}
	var summaries []summary
	for _, c := range comms.Communities {
		summaries = append(summaries, summary{
			ID:         c.ID,
			Label:      c.Label,
			Size:       c.Size,
			FileCount:  len(c.Files),
			Cohesion:   c.Cohesion,
			RepoPrefix: majorityRepoPrefix(c.Members),
			ParentID:   c.ParentID,
		})
	}
	// `modularity` and the per-row `cohesion` are the global partition's
	// scores — the clamp drops members, it does not re-run detection — so
	// they are labelled rather than silently re-reported as if they had
	// been recomputed for the narrowed set.
	payload := map[string]any{
		"communities":      summaries,
		"total":            len(summaries),
		"modularity":       comms.Modularity,
		"modularity_scope": "global-partition",
	}
	if blk := s.workspaceScopeBlock(ctx, req, "communities"); blk != nil {
		payload["scope"] = blk
	}
	return s.respondScopedJSONOrTOON(ctx, req, payload, resolved)
}

// handleGetProcesses lists (or details) the discovered execution flows,
// clamped to the caller's scope.
//
// `analyze kind=processes` is a facade alias that forwards straight to this
// tool, so the analyze dispatcher's resolveScope never runs here. Unlike the
// community partition, a flow's rows are per-step and every step is
// attributable to exactly one repo, so this kind honours the full
// repo/project/scope narrowing on top of the workspace ceiling — see
// processesInSessionScope for the subtree-excision rule that keeps a
// filtered chain honest.
func (s *Server) handleGetProcesses(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	resolved, errResult := s.resolveScope(ctx, req, IntentAnalyze)
	if errResult != nil {
		return errResult, nil
	}
	ctx = withRepoAllow(ctx, resolved.RepoAllow)
	if pending := s.ensureAnalysis(); !pending.Ready {
		return s.respondScopedJSONOrTOON(ctx, req, analysisPendingPayload(pending, "processes"), resolved)
	}
	// Clamp before the id branch so an out-of-scope process id reports the
	// same "not found" as a fabricated one.
	procs := s.processesInSessionScope(ctx, s.getProcesses())
	// Process discovery is the server-wide pass over the base corpus, not a
	// walk of this request's reader, so under a view every answer built from
	// it describes the base.
	annotateBaseScoped(ctx, graphview.CapSyntaxGraph)

	// If id is provided, return the single process in detail.
	if id := req.GetString("id", ""); id != "" {
		if procs == nil {
			return mcp.NewToolResultError("no processes discovered yet"), nil
		}
		for _, p := range procs.Processes {
			if p.ID == id {
				return s.respondScopedJSONOrTOON(ctx, req, p, resolved)
			}
		}
		return mcp.NewToolResultError("process not found: " + id), nil
	}

	// Otherwise return the list of summaries.
	if procs == nil || len(procs.Processes) == 0 {
		return s.respondScopedJSONOrTOON(ctx, req, map[string]any{
			"processes": []any{},
			"message":   "no processes discovered yet — run index_repository first",
		}, resolved)
	}

	// `repo_prefixes` is the ordered set of distinct "owner/repo" prefixes
	// the flow's steps cross — the UI renders these as trail badges
	// without needing the full step id list.
	type summary struct {
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		EntryPoint   string   `json:"entry_point"`
		StepCount    int      `json:"step_count"`
		FileCount    int      `json:"file_count"`
		Score        float64  `json:"score"`
		RepoPrefixes []string `json:"repo_prefixes"`
	}
	var summaries []summary
	for _, p := range procs.Processes {
		summaries = append(summaries, summary{
			ID:           p.ID,
			Name:         p.Name,
			EntryPoint:   p.EntryPoint,
			StepCount:    p.StepCount,
			FileCount:    len(p.Files),
			Score:        p.Score,
			RepoPrefixes: uniqueRepoPrefixesFromSteps(p.Steps),
		})
	}
	return s.respondScopedJSONOrTOON(ctx, req, map[string]any{
		"processes": summaries,
		"total":     len(summaries),
	}, resolved)
}

// repoPrefixOf extracts the repo prefix from a node ID of the form
// "<repoPrefix>/<file-path>::<symbol>". The first `/` separates the
// repo name from the file path, and `::` separates the file from the
// symbol. IDs that don't contain `/` before the `::` (e.g.
// "unresolved::OSTRACE") have no repo prefix and return empty.
func repoPrefixOf(id string) string {
	pathPart := id
	if i := strings.Index(id, "::"); i >= 0 {
		pathPart = id[:i]
	}
	if j := strings.Index(pathPart, "/"); j >= 0 {
		return pathPart[:j]
	}
	return ""
}

// majorityRepoPrefix returns the most common repo prefix from a list of
// node IDs. Empty when no ID carries a prefix.
func majorityRepoPrefix(ids []string) string {
	counts := make(map[string]int, 4)
	for _, id := range ids {
		if p := repoPrefixOf(id); p != "" {
			counts[p]++
		}
	}
	best := ""
	bestN := 0
	for k, n := range counts {
		if n > bestN {
			best = k
			bestN = n
		}
	}
	return best
}

// uniqueRepoPrefixesFromSteps returns the ordered set of distinct repo
// prefixes touched by a process flow, preserving DFS order so the UI
// renders "crosses" badges in call sequence rather than alphabetical.
func uniqueRepoPrefixesFromSteps(steps []analysis.Step) []string {
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	for _, s := range steps {
		p := repoPrefixOf(s.ID)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// detectUnobservedNote names what working-tree detection does not observe, so a
// caller reading an empty or short result knows which changes this tool does
// not report rather than concluding the working tree is clean.
const detectUnobservedNote = "ignored files are not observed; staged and compare scopes read tracked git diff entries only"

// detectEmptySymbolSummary distinguishes the causes of an empty symbol set.
// Files that carry no indexed symbol — docs, manifests, fixtures — and files
// deleted or moved wholesale are real changes with a real blast radius, and a
// collapsed untracked directory means untracked content exists even when zero
// paths were expanded into changed_files.
func detectEmptySymbolSummary(changedFiles int, untrackedTruncated bool) string {
	if changedFiles == 0 {
		if untrackedTruncated {
			return "untracked content present (truncated/collapsed — see untracked_truncated)"
		}
		return "no changes detected"
	}
	return fmt.Sprintf("%d changed file(s), none mapping to indexed symbols — see changed_files and file_changes", changedFiles)
}

// detectFreshnessKeys returns the graph file keys that relation freshness
// waits must cover for diff. It mirrors ChangedFiles (including both the old
// and new paths of a tracked rename) while excluding untracked paths, which
// are not part of tracked-commit publication and are projected on demand.
func detectFreshnessKeys(repoPrefix string, diff *analysis.DiffResult) []string {
	if diff == nil || len(diff.ChangedFiles) == 0 {
		return nil
	}
	var untracked map[string]bool
	for _, fc := range diff.FileChanges {
		if fc.Untracked && fc.Path != "" {
			if untracked == nil {
				untracked = make(map[string]bool)
			}
			untracked[fc.Path] = true
		}
	}
	keys := make([]string, 0, len(diff.ChangedFiles))
	for _, file := range diff.ChangedFiles {
		if untracked[file] {
			continue
		}
		keys = append(keys, analysis.GraphKey(repoPrefix, file, analysis.RepoRelativePath))
	}
	return keys
}

func (s *Server) handleDetectChanges(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	target, err := s.resolveDetectTarget(ctx, req)
	if err != nil {
		return NewStructuredErrorResult(StructuredError{ErrorCode: ErrCodeInvalidArgument, Message: err.Error()}), nil
	}
	if detectPublicationRequested(req) {
		publication, _ := ctx.Value(detectPublicationKey{}).(*detectPublication)
		if publication == nil {
			// Embedded handlers can run without request middleware. Never wait
			// through an already selected reader on that path.
			if requestViewFromContext(ctx) != nil {
				return invalidDetectPublication("publication must be awaited before view selection"), nil
			}
			var refusal *mcp.CallToolResult
			publication, refusal = s.prepareDetectPublication(ctx, req, takeRequestFreshness(&req))
			if refusal != nil {
				return refusal, nil
			}
			ctx = context.WithValue(ctx, detectPublicationKey{}, publication)
		}
		if target != publication.target || !s.detectPublicationScopeCurrent(ctx) {
			return invalidDetectPublication("selected repository or checkout changed during the publication wait"), nil
		}
	}
	if result, answered := s.detectChangesByDeadline(ctx, req, target); answered {
		return result, nil
	}
	return s.detectChanges(ctx, req, target)
}

// checkEmbeddedDiffRoot refuses a diff of an explicit embedded index whose
// root git would answer for from another repository or another index. It
// accepts every root the server did not pin.
func (s *Server) checkEmbeddedDiffRoot(ctx context.Context, repoRoot string) error {
	if s.embeddedIndexRoot == "" {
		return nil
	}
	// A foreign Git directory can select its own index even when --show-toplevel matches.
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE", "GIT_REPLACE_REF_BASE", "GIT_NAMESPACE"} {
		if _, set := os.LookupEnv(key); set {
			return errors.New("unset " + key + " before detecting changes in an explicit embedded index")
		}
	}
	top, err := analysis.GitDiffRoot(ctx, repoRoot)
	if err != nil {
		return err
	}
	if !embeddedRootWithin(repoRoot, top) {
		return errors.New("embedded index is outside the Git working tree " + top + ", so changes cannot be detected")
	}
	if !embeddedIndexMatches(repoRoot) {
		return errors.New("GIT_INDEX_FILE must identify the embedded working tree's own index; unset it to use the default")
	}
	return nil
}

// checkoutGraphStatus reports whether the request's graph can speak for the
// working copy it selected: "ready", or "pending" or "failed" with the reason.
// A request that selected no checkout is always ready.
func checkoutGraphStatus(ctx context.Context, pending bool, freshnessErr error) (status, detail string) {
	status = "ready"
	if pending {
		status, detail = "pending", "checkout changes are committed but graph publication is pending"
	}
	if freshnessErr != nil {
		status, detail = "failed", freshnessErr.Error()
	}
	if control := checkoutControlFromContext(ctx); control != nil && control.CheckoutScoped {
		view := requestViewFromContext(ctx)
		if view == nil || view.rider == nil || !view.rider.Exact || !view.routed() {
			if status == "ready" {
				status, detail = "pending", "the selected checkout has no exact published graph view"
			}
		}
	}
	return status, detail
}

func (s *Server) detectChanges(ctx context.Context, req mcp.CallToolRequest, target detectTarget) (*mcp.CallToolResult, error) {
	scope, baseRef := target.scope, target.baseRef
	repoRoot, repoPrefix := target.root, target.prefix
	budget := newDetectBudget(ctx)
	control := checkoutControlFromContext(ctx)
	checkoutScoped := control != nil && control.CheckoutScoped
	publication, _ := ctx.Value(detectPublicationKey{}).(*detectPublication)
	var freshness requestFreshness
	if publication != nil {
		freshness = publication.freshness
		budget.add(detectPhaseFreshness, publication.waited)
	} else if !checkoutScoped {
		// Capture the admitted deadline before Git discovery or diffing can outlast it.
		freshness = takeRequestFreshness(&req)
	}
	// Discovery runs inside the cancellable run, so it needs no cap of its own.
	if err := s.checkEmbeddedDiffRoot(ctx, repoRoot); err != nil {
		return detectDiffError(err, repoRoot), nil
	}
	var pending bool
	var freshnessErr error
	var label relationFreshness
	var keys []string
	var relationsBy time.Time
	var diff *analysis.DiffResult
	var err error
	if publication != nil && publication.status != mutationGraphFresh {
		// The requested write did not publish. Only Git can answer.
		pending = publication.status == mutationGraphPending
		if !pending {
			freshnessErr = fmt.Errorf("requested publication %s", publication.status)
		}
	} else if checkoutScoped {
		started := time.Now()
		pending, freshnessErr = s.mutationFreshnessSummaryForRepos(ctx, repoPrefix)
		budget.record(detectPhaseFreshness, started)
	} else {
		// Diff the files first: they are the relation scope the wait below
		// is bounded to, so an edit elsewhere in the repository neither
		// delays nor labels this answer.
		diff, err = s.detectGitDiff(ctx, budget, target, scope, baseRef)
		if err != nil {
			return detectDiffError(err, repoRoot), nil
		}
		// Keep untracked paths out of relation waits, while retaining both
		// sides of a tracked rename.
		keys = detectFreshnessKeys(repoPrefix, diff)
		// The walk's own relation wait (detectCompute) ends at the same time.
		relationsBy = relationWaitDeadline(ctx, freshness)
		if len(keys) > 0 {
			label = s.awaitRelationFreshness(ctx, nil, keys, budget.bound(relationsBy))
			if freshness.requireFresh && label.state != "" {
				return label.requireFreshError(), nil
			}
			// A derived-tier request is not answered by the relations wait:
			// wait for the requested tier under the same deadline (the
			// budget bound still caps it at the answer deadline). The
			// mandatory relations wait above is unchanged.
			if freshness.requireFresh && freshness.scope == "derived" {
				derived := s.awaitScopedFreshness(ctx, "derived", nil, keys, budget.bound(relationsBy))
				budget.add(detectPhaseFreshness, derived.waited)
				label.waited += derived.waited
				if derived.state != "" {
					return derived.requireFreshError(), nil
				}
			}
		}
		if freshness.requireFresh {
			// The witnesses taken before the handler predate this wait: an edit
			// published during it would void them, although the read below
			// starts from the graph that holds it.
			var release func()
			if ctx, release = s.captureExplicitFreshness(ctx, req); release != nil {
				defer release()
			}
		}
	}
	if diff == nil {
		diff, err = s.detectGitDiff(ctx, budget, target, scope, baseRef)
		if err != nil {
			return detectDiffError(err, repoRoot), nil
		}
	}
	graphStatus, graphDetail := checkoutGraphStatus(ctx, pending, freshnessErr)
	var unjoined, symbolIDs []string
	respond := func(result map[string]any) (*mcp.CallToolResult, error) {
		result["impact_seed_ids"] = symbolIDs
		if len(diff.PartialFiles) != 0 {
			markPartialVerusImpact(result, diff.PartialFiles)
		}
		if target.file != "" {
			result["target_file"] = target.file
		}
		if diff.UntrackedTruncated {
			result["untracked_truncated"] = true
			result["untracked_at_least"] = diff.UntrackedAtLeast
			result["complete"] = false
		}
		if len(unjoined) > 0 {
			result["lowering_truncated"] = true
			result["unjoined_files"] = capStrings(unjoined, detectMaxUnjoinedFiles)
			result["complete"] = false
		}
		if !checkoutScoped {
			result["barrier_wait_ms"] = label.waited.Milliseconds()
			label.apply(result)
			budget.add(detectPhaseFreshness, label.waited)
			if label.state == "pending" {
				result["detail"] = detectWaitHint
			}
		}
		result["timings_ms"] = budget.timingsMS()
		publication.apply(result, graphStatus == "pending" || label.state == "pending")
		var res *mcp.CallToolResult
		var err error
		if isCompact(req) {
			files, _ := result["changed_files"].([]string)
			symbols, _ := result["changed_symbols"].([]analysis.ChangedSymbol)
			res = mcp.NewToolResultText(compactDetectConsumer(result, files, symbols, label))
		} else {
			res, err = s.respondJSONOrTOON(ctx, req, result)
		}
		res = label.decorate(res)
		if err == nil && !checkoutScoped && freshness.requireFresh && !isCompact(req) && label.state == "" && result["complete"] == true {
			res = s.proveConsumerFreshness(ctx, req, freshness, symbolIDs, keys, label.waited, res)
		}
		s.logDetect(repoPrefix, scope, result, budget)
		return res, err
	}
	reader := s.readerFor(ctx)
	if graphStatus != "ready" {
		// Git can still report file changes, but stale/base symbols must not
		// impersonate the selected checkout's changed symbols or impact.
		reader = nil
	}

	comp := &detectComputation{diff: diff}
	var coalesced bool
	var coalescedAge time.Duration
	if reader != nil {
		// The symbol join and impact walk are shared with identical calls
		// already running (detect_singleflight.go).
		key, shareable := s.detectFlightKeyFor(ctx, checkoutScoped, repoRoot, repoPrefix, scope, baseRef, freshness.requireFresh, diff)
		var err error
		comp, coalesced, coalescedAge, err = s.detectComputeShared(ctx, budget, key, shareable, detectComputeInput{
			reader: reader, repoPrefix: repoPrefix, diff: diff,
			canonical: !checkoutScoped, keys: keys, relationsBy: relationsBy, freshness: freshness,
		})
		if err != nil {
			return detectDiffError(err, repoRoot), nil
		}
		diff = comp.diff
	}
	unjoined = comp.unjoined
	loweringTruncated := len(unjoined) > 0
	// Only a call that joined another's computation says so; the caller that
	// started it answers exactly as an unshared call does.
	markCoalesced := func(result map[string]any) {
		if coalesced {
			result["coalesced"] = true
			result["coalesced_age_ms"] = coalescedAge.Milliseconds()
		}
	}

	changedFiles := diff.ChangedFiles
	if changedFiles == nil {
		// Never answer with a null file list: a caller cannot tell a null
		// apart from "the field was omitted", and this branch is exactly
		// where that reads as "nothing changed".
		changedFiles = []string{}
	}
	fileChanges := diff.FileChanges
	if fileChanges == nil {
		fileChanges = []analysis.FileChange{}
	}
	// Without a graph reader the Git diff is file-only, so there are no seeds.
	// Untracked files and symbols stay in the inventory but never seed the
	// impact walk or relation-freshness waits.
	symbolIDs = comp.impactIDs
	if symbolIDs == nil {
		symbolIDs = []string{}
	}
	counts := func(affected int) map[string]int {
		return map[string]int{
			"repos":        1,
			"hunks":        len(diff.Hunks),
			"files":        len(changedFiles),
			"seed_symbols": len(symbolIDs),
			"affected":     affected,
		}
	}
	if graphStatus != "ready" {
		if graphStatus == "pending" && !requestBoolArg(&req, requireFreshArgName) {
			graphDetail += ". " + detectWaitHint
		}
		return respond(map[string]any{
			"changed_symbols": []any{}, "changed_files": changedFiles, "file_changes": fileChanges,
			"risk": "UNKNOWN", "complete": false, "graph_status": graphStatus,
			"summary": "Git file changes are available; symbol mapping and impact await an exact published graph",
			"detail":  graphDetail, "scope": scope, "repo": repoPrefix, "repo_root": repoRoot,
			"counts": counts(0),
		})
	}

	if len(diff.ChangedSymbols) == 0 {
		summary := detectEmptySymbolSummary(len(changedFiles), diff.UntrackedTruncated)
		if target.file != "" && len(changedFiles) == 0 {
			summary = fmt.Sprintf("no changes detected for %q in this scope", target.file)
		}
		result := map[string]any{
			"changed_symbols": []any{},
			"changed_files":   changedFiles,
			"file_changes":    fileChanges,
			"risk":            "NONE",
			// git answered and every changed file was joined; a stale label
			// applied by respond still turns this false.
			"complete": true,
			// An empty symbol set has two very different causes, and calling
			// both of them "no changes" is what makes a delete-only or
			// docs-only change look like a clean tree.
			"summary": summary,
			"note":    detectUnobservedNote,
			// Echo the resolved scope so a caller can name the tree it got
			// answered about. diffRepoScope prefers an explicit selector, then
			// the lone tracked repo, then the session cwd — so the caller
			// cannot derive this from its own cwd without risking a wrong name.
			"scope":     scope,
			"repo":      repoPrefix,
			"repo_root": repoRoot,
			"counts":    counts(0),
		}
		if loweringTruncated {
			// No symbol was joined before the budget ran out: that is not
			// "nothing changed".
			result["risk"] = "UNKNOWN"
			result["complete"] = false
			result["summary"] = fmt.Sprintf("%d changed file(s); symbol mapping stopped at its time budget before any symbol was joined — see unjoined_files", len(changedFiles))
			if coalesced && comp.waitCut {
				result["summary"] = fmt.Sprintf("%d changed file(s); this call joined an identical detect still running, which did not finish before this call's deadline — see unjoined_files", len(changedFiles))
			}
		}
		markCoalesced(result)
		return respond(result)
	}

	if len(symbolIDs) == 0 {
		detectResult := map[string]any{
			"changed_symbols":      diff.ChangedSymbols,
			"changed_files":        changedFiles,
			"file_changes":         fileChanges,
			"risk":                 "NONE",
			"summary":              "no tracked structural symbols to assess — 0 direct dependents, 0 indirect dependents, 0 total affected, 0 test files, risk: NONE",
			"by_depth":             map[int][]analysis.ImpactEntry{},
			"affected_processes":   []string{},
			"affected_communities": []string{},
			"test_files":           []string{},
			"total_affected":       0,
			"inferred_count":       0,
			"note":                 detectUnobservedNote,
			"scope":                scope,
			"repo":                 repoPrefix,
			"repo_root":            repoRoot,
			"complete":             !loweringTruncated,
			"counts":               counts(0),
		}
		if loweringTruncated {
			detectResult["risk"] = "UNKNOWN"
			detectResult["summary"] = "symbol mapping stopped at its time budget before all tracked files were joined — see unjoined_files"
		}
		markCoalesced(detectResult)
		return respond(detectResult)
	}
	if !checkoutScoped {
		// The walk waited for edits that can change the changed symbols'
		// callers (detectCompute). A call that joined another's walk also
		// labels what is lagging now, in its own scope.
		label = label.merge(comp.walkLabel)
		label.waited += comp.derivedLabel.waited
		if coalesced {
			label = label.merge(s.freshnessFor(ctx, "relations", symbolIDs, keys))
		}
		if freshness.requireFresh && label.state != "" {
			return label.requireFreshError(), nil
		}
		if freshness.requireFresh && comp.derivedLabel.state != "" {
			return comp.derivedLabel.requireFreshError(), nil
		}
	}
	impact, enrichment := comp.impact, comp.enrichment
	if impact == nil {
		// Only a require_fresh walk stops before impact, and the label check
		// above has refused it; keep the refusal if that ever changes.
		return label.requireFreshError(), nil
	}
	if !checkoutScoped {
		if comp.cutShort && ctx.Err() == nil {
			label = label.publicationPending()
		}
		if impact.Pending {
			label = label.relationsPending()
		}
		if freshness.requireFresh && (label.publishing || label.catchingUp) {
			return label.requireFreshError(), nil
		}
	}

	detectResult := map[string]any{
		"changed_symbols":      diff.ChangedSymbols,
		"changed_files":        changedFiles,
		"file_changes":         fileChanges,
		"risk":                 string(impact.Risk),
		"summary":              impact.Summary,
		"by_depth":             impact.ByDepth,
		"affected_processes":   impact.AffectedProcesses,
		"affected_communities": impact.AffectedCommunities,
		"test_files":           impact.TestFiles,
		"total_affected":       impact.TotalAffected,
		// See the zero-symbol branch above: the resolved scope rides along so
		// callers can report which working tree these changes came from.
		"scope":     scope,
		"repo":      repoPrefix,
		"repo_root": repoRoot,
		// The same completeness rule change.impact publishes, narrowed by
		// every phase that stopped at its budget.
		"complete": impactComplete(impact) && !loweringTruncated && !enrichment.cut &&
			len(budget.budgetHits()) == 0,
		"truncated":      impact.Truncated,
		"lower_bound":    impact.LowerBound,
		"inferred_count": impact.InferredCount,
		"enrichment":     enrichment.state,
		"counts":         counts(impact.TotalAffected),
	}
	impactResultIssues(impact).applyLowerBound(detectResult)
	if impact.ReachMode != "" {
		detectResult["reach_mode"] = impact.ReachMode
	}
	if len(impact.Boundaries) > 0 {
		detectResult["boundaries"] = impact.Boundaries[:min(detectMaxBoundaries, len(impact.Boundaries))]
	}
	markCoalesced(detectResult)
	applyImpactDepthPaging(detectResult, impact.ByDepth,
		req.GetBool("summary_only", false),
		req.GetInt("offset", 0),
		req.GetInt("limit", 100))
	return respond(detectResult)
}

// detectGitDiff runs the file-only git diff under its phase budget. A git
// failure, including one that ran out of budget, stays a tool error: a failed
// `git diff` is not an empty diff.
func (s *Server) detectGitDiff(ctx context.Context, budget *detectBudget, target detectTarget, scope, baseRef string) (*analysis.DiffResult, error) {
	// Until Git gives us the file list, the explicit answer timer is the
	// fallback. The caller deadline and the normal Git cap still bound Git.
	gitCtx, cancel := detectPhaseContext(ctx, budget.gitSoft, detectGitCap, detectGitShare)
	defer cancel()
	started := time.Now()
	var files *analysis.DiffResult
	var err error
	if target.file != "" {
		files, err = analysis.MapGitFileChangesContext(gitCtx, target.root, scope, baseRef, target.file)
	} else {
		files, err = detectGitDiffFn(gitCtx, target.root, target.prefix, scope, baseRef)
	}
	budget.record(detectPhaseGitDiff, started)
	if err != nil && softExpired(gitCtx, ctx) {
		budget.hit(detectPhaseGitDiff)
		return nil, fmt.Errorf("git diff did not finish within its time budget: %w", err)
	}
	return files, err
}

// detectLower joins the diff's hunks to graph symbols under the lowering
// budget. When the budget runs out first it returns the symbols joined so far
// and the files it did not reach; a caller's cancel is returned as an error.
func (s *Server) detectLower(ctx context.Context, budget *detectBudget, reader graph.Reader, repoPrefix string, diff *analysis.DiffResult) (*analysis.DiffResult, []string, error) {
	lowerCtx, cancel := budget.phaseContext(ctx, detectLowerCap, detectLowerShare)
	defer cancel()
	started := time.Now()
	lowerCtx, reader = s.projectUntrackedDetectFiles(lowerCtx, reader, repoPrefix, diff.FileChanges)
	joined, unjoined, err := analysis.JoinDiffSymbolsPartialContext(lowerCtx, reader, repoPrefix, diff)
	budget.record(detectPhaseLower, started)
	if callerErr := ctx.Err(); callerErr != nil {
		return nil, nil, callerErr
	}
	if err == nil {
		return joined, nil, nil
	}
	if !softExpired(lowerCtx, ctx) {
		return nil, nil, err
	}
	budget.hit(detectPhaseLower)
	return joined, unjoined, nil
}

// logDetect writes one bounded debug line per detect call.
func (s *Server) logDetect(repo, scope string, result map[string]any, budget *detectBudget) {
	if s.logger == nil {
		return
	}
	if entry := s.logger.Check(zap.DebugLevel, "detect_changes answered"); entry != nil {
		timings := budget.timingsMS()
		entry.Write(
			zap.String("repo", repo),
			zap.String("scope", scope),
			zap.Any("complete", result["complete"]),
			zap.Any("risk", result["risk"]),
			zap.Any("counts", result["counts"]),
			zap.Strings("budget_hits", budget.budgetHits()),
			zap.Any("timings_ms", timings),
			zap.Any("coalesced", result["coalesced"]),
			zap.Int64("flights_started", s.detectFlights.started.Load()),
			zap.Int64("calls_coalesced", s.detectFlights.coalesced.Load()),
		)
	}
}

// tryImpactAnalysisSnapshots reads optional cached enrichments without waiting
// behind a background community/process rebuild. Impact is a mandatory safety
// gate; cached labels must never determine whether the core blast radius can
// return within its deadline.
func (s *Server) tryImpactAnalysisSnapshots() (*analysis.CommunityResult, *analysis.ProcessResult) {
	if !s.analysisMu.TryRLock() {
		return nil, nil
	}
	defer s.analysisMu.RUnlock()
	return s.communities, s.processes
}

type impactTargetFileKey struct{}

func withImpactTargetFile(ctx context.Context, selected fileSymbols) context.Context {
	return context.WithValue(ctx, impactTargetFileKey{}, selected)
}

func impactTargetFileFromContext(ctx context.Context) fileSymbols {
	selected, _ := ctx.Value(impactTargetFileKey{}).(fileSymbols)
	return selected
}

// Keep known dependents and any observed elevated risk. A file-only
// result is not proof that unsupported Verus declarations have no users.
func markPartialVerusImpact(result map[string]any, files []string) {
	result["partial_files"] = capStrings(files, detectMaxUnjoinedFiles)
	result["complete"] = false
	result["lower_bound"] = true
	const note = "Verus declaration coverage is incomplete; inspect the changed source and check references with the language server."
	switch fmt.Sprint(result["risk"]) {
	case "NONE", "LOW":
		result["risk"] = riskUnknown
		result["summary"] = note
	default:
		result["summary"] = fmt.Sprint(result["summary"]) + " " + note
	}
}

const maxProjectedUntrackedDetectFiles = 8

func (s *Server) projectUntrackedDetectFiles(
	ctx context.Context,
	reader graph.Reader,
	repoPrefix string,
	changes []analysis.FileChange,
) (context.Context, graph.Reader) {
	if reader == nil || len(changes) == 0 || requestReadsCommittedTree(ctx) {
		return ctx, reader
	}
	hasUntracked := false
	for _, fc := range changes {
		if fc.Untracked && fc.Path != "" {
			hasUntracked = true
			break
		}
	}
	if !hasUntracked {
		return ctx, reader
	}
	deadline := projectedReadDeadline(ctx, time.Now())
	if existing, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); ok && existing.Before(deadline) {
		deadline = existing
	} else {
		ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, deadline)
	}
	probeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	projectedCount := 0
	for _, fc := range changes {
		if !fc.Untracked || fc.Path == "" {
			continue
		}
		if projectedCount >= maxProjectedUntrackedDetectFiles || !time.Now().Before(deadline) || probeCtx.Err() != nil {
			break
		}
		gk := analysis.GraphKey(repoPrefix, fc.Path, analysis.RepoRelativePath)
		idx, rel := s.indexerForRel(gk)
		if idx == nil || !idx.CanProjectPath(rel) {
			continue
		}
		var existingNodes []*graph.Node
		if ctxReader, ok := reader.(interface {
			GetFileNodesContext(context.Context, string) []*graph.Node
		}); ok {
			existingNodes = ctxReader.GetFileNodesContext(probeCtx, gk)
		} else {
			existingNodes = reader.GetFileNodes(gk)
		}
		if len(existingNodes) > 0 {
			continue
		}
		if !time.Now().Before(deadline) || probeCtx.Err() != nil {
			break
		}
		projectedCount++
		nextCtx, err := s.ensureProjected(ctx, []string{gk})
		if err == nil {
			ctx = nextCtx
			reader = s.readerFor(ctx)
		} else if ctx.Err() != nil {
			break
		}
	}
	return ctx, reader
}

// handleEnhancedChangeImpact replaces the original explain_change_impact with risk tiering
// and cross-community warnings.
func (s *Server) handleEnhancedChangeImpact(ctx context.Context, req mcp.CallToolRequest) (out *mcp.CallToolResult, outErr error) {
	ctx, waits := withImpactCoordinationWaits(ctx)
	defer func() { out = attachImpactCoordinationWaits(out, waits) }()
	batch := impactFilesFromContext(ctx)
	idsStr, err := req.RequireString("ids")
	if err != nil && batch == nil {
		return mcp.NewToolResultError("ids is required"), nil
	}

	var ids []string
	if batch != nil {
		// These are canonical IDs just read from the selected graph, not
		// user-supplied names. Avoid several point lookups per declaration.
		ids = batch.ids
	} else {
		var ambiguous *ambiguousSymbolTarget
		ids, ambiguous = s.resolveImpactTargets(ctx, splitSymbolIDField(idsStr))
		if ambiguous != nil {
			return s.symbolDisambiguationResult(ctx, req, "explain_change_impact", ambiguous.name, ambiguous.candidates)
		}
	}

	// Wait briefly for the edits these symbols' relations depend on, then
	// answer; whatever is still lagging is labelled, not refused.
	var freshness requestFreshness
	var label relationFreshness
	started := time.Now()
	if batch != nil {
		// A valid deadline can have expired in the facade barrier. Re-parsing
		// it now would discard the caller's bound and restart the clock.
		freshness, label = batch.freshness, batch.label
	} else {
		freshness = takeRequestFreshness(&req)
		label = s.awaitImpactRelationFreshness(ctx, ids, freshness)
	}
	if freshness.requireFresh && label.state != "" {
		return label.requireFreshError(), nil
	}

	// Keep the mandatory pre-edit safety gate well below host transport
	// timeouts. Every lower layer receives this deadline and must return a
	// conservative truncated result rather than leaving the daemon busy after
	// the client has already abandoned the call.
	impactCtx, cancelImpact := context.WithTimeout(ctx, 3*time.Second)
	defer cancelImpact()
	communities, processes := s.tryImpactAnalysisSnapshots()
	walkCtx := impactWalkContext(impactCtx, freshness)
	if batch != nil {
		walkCtx = reach.WithCoordinationDeadline(walkCtx, batch.deadline)
	}
	impactReader := s.readerFor(walkCtx)
	splitTargets := func() ([]string, []string) {
		if batch == nil {
			return splitUnresolvedImpactIDs(impactReader, ids)
		}
		return splitImpactFileIDs(walkCtx, impactReader, ids)
	}
	known, unknown := splitTargets()
	// A save can take a symbol away and bring it back, so an id that is missing
	// is looked up again once no save is running.
	if len(unknown) > 0 && reach.AwaitMutations(walkCtx) {
		if batch == nil {
			var ambiguous *ambiguousSymbolTarget
			if ids, ambiguous = s.resolveImpactTargets(ctx, ids); ambiguous != nil {
				return s.symbolDisambiguationResult(ctx, req, "explain_change_impact", ambiguous.name, ambiguous.candidates)
			}
		}
		impactReader = s.readerFor(walkCtx)
		known, unknown = splitTargets()
	}
	// An id still waiting on a pending edit is labelled by the barrier, not
	// reported as unknown. Neither is one that a running save or the limit kept
	// from being read.
	var unresolved []string
	if label.state == "" && !waits.cutShort() && impactCtx.Err() == nil {
		ids, unresolved = known, unknown
	}
	if batch == nil && !freshness.requireFresh && !freshness.hasDeadline {
		// A save holds the gate for seconds. Beyond the usual wait, read what is
		// there and say that a save was running. The last part of the deadline
		// is spent only on a walk that found no callers.
		deadline := started.Add(relationFreshnessWait)
		if retry := time.Now().Add(reach.HeldRetryWait); retry.After(deadline) {
			deadline = retry
		}
		walkCtx = reach.WithCoordinationDeadline(walkCtx, deadline)
	}
	target := impactTargetFileFromContext(ctx)
	if target.File == "" && batch == nil {
		if refusal := refuseBindingImpactTargets(walkCtx, impactReader, ids); refusal != nil {
			return refusal, nil
		}
	}
	var impact *analysis.ImpactResult
	var rows []impactFileRow
	if batch != nil {
		impact, rows = batch.analyze(walkCtx, impactReader, unresolved, communities, processes)
		// A second publication during re-expansion or the walk invalidates
		// the inventory even if every old ID still resolves.
		if batch.changed(s.unboundReaderFor(ctx)) {
			label = label.relationsPending()
		}
	} else {
		impact = analyzeImpactTarget(walkCtx, impactReader, ids, target.File, communities, processes)
	}
	if waits.cutShort() && ctx.Err() == nil {
		label = label.publicationPending()
	}
	if impact.Pending {
		label = label.relationsPending()
	}
	if freshness.requireFresh && (label.publishing || label.catchingUp) {
		return label.requireFreshError(), nil
	}

	// Contract impact — if any of the changed symbols is referenced
	// as a request/response body by a declared contract, surface the
	// full list so the reviewer sees "this struct backs N routes"
	// before the edit lands. Live validate pass runs on the affected
	// contracts so existing breaking drift is reported alongside the
	// pending-change blast radius.
	ci := s.computeContractImpactContext(impactCtx, ids)
	if ci == nil && impactCtx.Err() != nil {
		if refusal := shortenImpactAtLimit(ctx, impact); refusal != nil {
			return refusal, nil
		}
	}

	result := map[string]any{
		"by_depth":             impact.ByDepth,
		"affected_processes":   impact.AffectedProcesses,
		"affected_communities": impact.AffectedCommunities,
		"test_files":           impact.TestFiles,
		"total_affected":       impact.TotalAffected,
		"cross_repo_impact":    impact.CrossRepoImpact,
		"barrier_wait_ms":      label.waited.Milliseconds(),
	}
	applyImpactStatus(result, impact)
	label.apply(result)
	if len(unresolved) > 0 {
		// The ids that didn't resolve have an unknown blast radius, so the
		// answer covers only part of the change.
		result["unresolved_ids"] = unresolved
		result["complete"] = false
	}

	// GNX-3: by_depth_counts is the headline; the heavy by_depth rows are
	// paged (offset / limit) or dropped (summary_only) so the agent gets the
	// "47 affected, 3 at depth-1" summary by default and the rows on demand.
	applyImpactDepthPaging(result, impact.ByDepth,
		req.GetBool("summary_only", false),
		req.GetInt("offset", 0),
		req.GetInt("limit", 100))

	// Repo groups must not reveal rows omitted by summary_only or paging.
	if page, ok := result["by_depth"].(map[int][]analysis.ImpactEntry); ok && impact.CrossRepoImpact {
		byRepo := impact.ByRepo
		if _, paged := result["by_depth_offset"]; paged {
			byRepo = analysis.ImpactByRepo(page)
		}
		result["by_repo"] = byRepo
	}

	// Cross-community warning
	if len(impact.AffectedCommunities) >= 2 {
		warning := s.computeCrossCommunityWarning(impact.AffectedCommunities, communities)
		result["cross_community_warning"] = warning
	} else {
		result["cross_community_warning"] = nil
		if len(impact.AffectedCommunities) == 1 {
			if result["complete"] == true && knownImpactCommunities(ids, impact, communities) {
				result["community_note"] = "change is community-local"
			} else {
				result["community_scope"] = "community locality is unknown — membership evidence is incomplete"
			}
		}
	}

	if status := contractConsumerStatusFromContext(ctx); status != nil && status.consulted {
		result["contract_analysis"] = optionalContractFacts(status)
	}
	if ci != nil {
		result["contract_impact"] = ci
		if ci.Breaking > 0 && (impact.Risk == analysis.RiskLow || impact.Risk == analysis.RiskMedium) {
			impact.Risk = analysis.RiskHigh
			impact.RefreshSummary()
			result["contract_risk_upgrade"] = "risk raised to HIGH — type is a contract boundary with breaking drift"
		}
	}
	if len(unresolved) > 0 && impact.Risk == analysis.RiskLow {
		impact.Risk = analysis.RiskMedium
		impact.RefreshSummary()
		result["unresolved_risk_upgrade"] = "risk raised to MEDIUM — some ids could not be resolved, so their impact is unknown"
	}
	result["risk"] = impact.Risk
	result["summary"] = impact.Summary
	if target.Partial {
		markPartialVerusImpact(result, []string{target.File})
	}
	if batch != nil {
		batch.apply(result, impact, rows, ci, label.state != "" || impactCtx.Err() != nil)
	}

	// Only diagnose an exact zero, after any contract upgrade. Optional
	// evidence can strengthen the warning but cannot change completeness.
	if impact.TotalAffected == 0 {
		var caveats []graph.ZeroImpactCaveat
		var diagnosed bool
		if result["complete"] == true && !impact.UnverifiedParameterType {
			caveats, diagnosed = graph.CaveatsForZeroImpactContext(walkCtx, impactReader, ids)
		}
		if len(caveats) > 0 {
			result["zero_impact_caveat"] = caveats
		}
		if !diagnosed {
			result["zero_impact_warning"] = zeroDependentsCaveat
		}
	}

	if refusal := s.fitImpactResult(ctx, req, result, label, max(0, req.GetInt("offset", 0))); refusal != nil {
		return refusal, nil
	}
	// The producer knows completeness (lower-bound walk, unresolved ids)
	// without parsing the encoded body: record it in _meta for every
	// format so the final rider cannot claim fresh:true over a
	// complete:false answer. Graph freshness itself is independent and
	// is preserved as-is.
	incomplete := false
	if complete, ok := result["complete"].(bool); ok && !complete {
		incomplete = true
	}

	var res *mcp.CallToolResult
	switch {
	case s.isGCX(ctx, req):
		// encodeChangeImpact reads the same map shape we'd return as
		// JSON; routing through it keeps a single source of truth for
		// field names and avoids divergence on the next analyzer
		// addition.
		res, err = s.gcxResponseWithBudget(req)(encodeChangeImpact(result))
	case s.isTOON(ctx, req):
		res, err = returnTOON(result)
	default:
		res, err = s.respondJSONOrTOON(ctx, req, result)
	}
	res = label.decorate(res)
	if incomplete && freshness.requireFresh && res != nil && !res.IsError {
		res = mergeFreshnessResultMeta(res, map[string]any{"complete": false})
	}
	return res, err
}

// shortenImpactAtLimit marks an impact whose own limit ran out before its
// contract section was done. While the request itself is still live it also
// drops the read errors that limit left behind: the marked answer already says
// it is partial, and the middleware would replace it with the bare error.
// A request that requires contracts gets the refusal returned here instead.
func shortenImpactAtLimit(ctx context.Context, impact *analysis.ImpactResult) *mcp.CallToolResult {
	impact.Truncated, impact.LowerBound = true, true
	if impact.Risk == analysis.RiskLow {
		impact.Risk = analysis.RiskMedium
	}
	impact.RefreshSummary()
	if ctx.Err() != nil {
		return nil
	}
	dropContractCoreDeadline(ctx)
	contractAnalysisFromContext(ctx).dropDeadline()
	status := contractConsumerStatusFromContext(ctx)
	if status == nil || !status.consulted {
		return nil
	}
	status.state, status.reason, status.fresh = graphview.StateIncomplete, "deadline_exceeded", false
	if status.mode != contractConsumerRequired {
		return nil
	}
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrorCode(graphview.CodeRequiredCapabilityIncomplete),
		Message:   "the time limit of the impact analysis ran out before its graph.contracts section was done; retry",
		Retriable: true,
		Data:      map[string]any{"capability": graphview.CapContracts, "state": status.state, "reason": status.reason},
	})
}

// A single observed community proves locality only when every member is
// accounted for. Inferred signatures are not part of community expansion.
func knownImpactCommunities(ids []string, impact *analysis.ImpactResult, communities *analysis.CommunityResult) bool {
	if impact.UnverifiedParameterType {
		return false
	}
	for _, id := range ids {
		if communities.NodeToComm[id] == "" {
			return false
		}
	}
	for _, tier := range impact.ByDepth {
		for _, entry := range tier {
			if communities.NodeToComm[entry.ID] == "" {
				return false
			}
		}
	}
	return true
}

// Apply before freshness can independently mark a response incomplete.
func applyImpactStatus(result map[string]any, impact *analysis.ImpactResult) {
	result["inferred_count"] = impact.InferredCount
	result["complete"] = impactComplete(impact)
	result["truncated"] = impact.Truncated
	impactResultIssues(impact).applyLowerBound(result)
	if len(impact.Boundaries) > 0 {
		result["boundaries"] = impact.Boundaries
	}
}

func impactComplete(impact *analysis.ImpactResult) bool {
	return impact != nil && !impact.LowerBound
}

// -----------------------------------------------------------------------------
// Contract impact helper
// -----------------------------------------------------------------------------

// contractImpact enumerates the contracts that reference one of the
// input type IDs as a request or response body, and rolls up the
// current validation issues for that subset so change-review sees
// breaking drift in the same payload as community / risk info.
type contractImpact struct {
	Affected          []contractImpactEntry     `json:"affected"`
	Breaking          int                       `json:"breaking"`
	Warning           int                       `json:"warning"`
	Info              int                       `json:"info"`
	SampleIssues      []contracts.ContractIssue `json:"sample_issues,omitempty"`
	breakingContracts map[string]bool           // before sample truncation, for per-file risk
}

type contractImpactEntry struct {
	ContractID string `json:"contract_id"`
	Position   string `json:"position"` // request | response
	Role       string `json:"role"`     // provider | consumer
	Repo       string `json:"repo"`
	TypeID     string `json:"type_id"`
}

// computeContractImpact walks every contract in the effective
// registry and returns the ones whose request_type or response_type
// matches any of the changed symbol IDs. Returns nil when nothing
// matches so the JSON payload stays compact.
type contractImpactNodeContextGetter interface {
	GetNodeContext(context.Context, string) (*graph.Node, error)
}

func (s *Server) computeContractImpactContext(ctx context.Context, changedIDs []string) *contractImpact {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || len(changedIDs) == 0 {
		return nil
	}
	reg := s.optionalContractRegistryForContext(ctx)
	if reg == nil || ctx.Err() != nil {
		return nil
	}
	allContracts := reg.All()
	changed := make(map[string]struct{}, len(changedIDs))
	for _, id := range changedIDs {
		changed[id] = struct{}{}
	}

	var entries []contractImpactEntry
	affectedIDs := make(map[string]struct{})
	for _, c := range allContracts {
		if ctx.Err() != nil {
			return nil
		}
		reqType := impactMetaString(c.Meta, "request_type")
		respType := impactMetaString(c.Meta, "response_type")
		if _, hit := changed[reqType]; hit && reqType != "" {
			entries = append(entries, contractImpactEntry{
				ContractID: c.ID, Position: "request",
				Role: string(c.Role), Repo: c.RepoPrefix, TypeID: reqType,
			})
			affectedIDs[c.ID] = struct{}{}
		}
		if _, hit := changed[respType]; hit && respType != "" {
			entries = append(entries, contractImpactEntry{
				ContractID: c.ID, Position: "response",
				Role: string(c.Role), Repo: c.RepoPrefix, TypeID: respType,
			})
			affectedIDs[c.ID] = struct{}{}
		}
	}
	if len(entries) == 0 {
		return nil
	}

	// Validate the affected subset only — Validate on the full
	// registry would drown the payload in unrelated drift.
	sub := contracts.NewRegistry()
	for _, c := range allContracts {
		if ctx.Err() != nil {
			return nil
		}
		if _, ok := affectedIDs[c.ID]; ok {
			sub.Add(c)
		}
	}
	aborted := false
	reader := s.readerFor(ctx)
	lookup := contracts.ShapeLookup(func(id string) *contracts.Shape {
		if ctx.Err() != nil || reader == nil {
			aborted = true
			return nil
		}
		var n *graph.Node
		if getter, ok := reader.(contractImpactNodeContextGetter); ok {
			var err error
			n, err = getter.GetNodeContext(ctx, id)
			if err != nil {
				aborted = true
				return nil
			}
		} else {
			// Third-party and in-memory stores retain the existing Store
			// contract. Check cancellation immediately around the fallback;
			// production SQLite implements GetNodeContext above.
			if ctx.Err() != nil {
				aborted = true
				return nil
			}
			n = reader.GetNode(id)
			if ctx.Err() != nil {
				aborted = true
				return nil
			}
		}
		if n == nil || n.Meta == nil {
			return nil
		}
		switch v := n.Meta["shape"].(type) {
		case *contracts.Shape:
			return v
		case contracts.Shape:
			return &v
		}
		return nil
	})
	if binding := contractAnalysisFromContext(ctx); binding != nil && len(binding.views) > 0 {
		lookup = binding.shapeLookup(ctx)
	}
	issues := contracts.Validate(sub, lookup)
	if binding := contractAnalysisFromContext(ctx); binding != nil && binding.readError() != nil {
		aborted = true
	}
	if aborted || ctx.Err() != nil {
		return nil
	}

	out := &contractImpact{Affected: entries}
	for _, is := range issues {
		switch is.Severity {
		case contracts.SeverityBreaking:
			out.Breaking++
			if out.breakingContracts == nil {
				out.breakingContracts = make(map[string]bool)
			}
			out.breakingContracts[is.ContractID] = true
		case contracts.SeverityWarning:
			out.Warning++
		case contracts.SeverityInfo:
			out.Info++
		}
	}
	// Keep the first 10 issues inline; full list is always one
	// `contracts validate` call away.
	if len(issues) > 10 {
		out.SampleIssues = issues[:10]
	} else {
		out.SampleIssues = issues
	}
	return out
}

func impactMetaString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// CrossCommunityWarning describes cross-community impact.
//
// It carries the affected community names and nothing else on purpose: the
// mandatory impact path must never perform a graph-wide coupling scan, so
// there is deliberately no field here for per-pair coupling scores.
type CrossCommunityWarning struct {
	AffectedCommunities []string `json:"affected_communities"`
}

// computeCrossCommunityWarning names the communities a change reaches.
//
// It deliberately reports no per-pair coupling score: scoring a pair requires
// the whole edge table, which is far too much work for an interactive safety
// gate that runs before every edit. Callers who want the numbers ask for the
// dedicated coupling analysis, which is scoped and budgeted for it.
func (s *Server) computeCrossCommunityWarning(affectedCommunities []string, _ *analysis.CommunityResult) *CrossCommunityWarning {
	return &CrossCommunityWarning{AffectedCommunities: affectedCommunities}
}
