package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/elide"
	"github.com/zzet/gortex/internal/graph"
)

const (
	exploreTaskOutlineBudgetShare     = 4
	exploreTaskOutlineHeading         = "## File outlines"
	exploreTaskMinimumOutlineTokens   = 64
	exploreTaskSectionSeparatorTokens = 2
)

type exploreTaskOutlineProvider func([]exploreTarget) *localizationPageOutline

// newExploreTaskPageOutlineProvider returns the same bounded declaration index
// used by localize pages. It captures the reader selected for this request, so
// session overlays cannot fall back to the server's base engine. Enumeration is
// deferred until the renderer proves a useful outline can fit.
func newExploreTaskPageOutlineProvider(
	ctx context.Context,
	reader graph.Reader,
	task string,
	scope graph.LocalizationNodeScope,
) exploreTaskOutlineProvider {
	if reader == nil {
		return nil
	}
	terms := exploreTerminalTerms(task)
	return func(targets []exploreTarget) *localizationPageOutline {
		declarations := newLocalizationFileDeclarationCache(ctx, reader, scope)
		provider := localizationPageOutlineProvider(nil, targets, terms, declarations.outlineDefinitions)
		if provider == nil {
			return nil
		}
		return provider()
	}
}

// renderExploreTask appends task-mode terminal guidance and, when the remaining
// budget can carry a useful index, lazily loads bounded file outlines. Ordinary
// task mode deliberately retains no authorization state.
func (s *Server) renderExploreTask(
	task string,
	targets []exploreTarget,
	budget int,
	outlineProvider exploreTaskOutlineProvider,
) string {
	completion := renderExploreTaskCompletion()
	completionTokens := estimateTokens(completion)
	fullBaseBudget := max(budget-completionTokens-exploreTaskSectionSeparatorTokens, 0)
	renderWithoutOutline := func() string {
		base := s.renderExplore(task, targets, fullBaseBudget)
		return joinExploreTaskSections(base, "", completion)
	}
	if outlineProvider == nil || budget <= completionTokens+exploreTaskMinimumOutlineTokens {
		return renderWithoutOutline()
	}

	// Reserve source-packing space for an outline, never candidate space.
	// renderExplore always keeps every ranked location and signature even when
	// those mandatory rows exceed its approximate source budget.
	outlineReserve := min(
		budget/exploreTaskOutlineBudgetShare,
		budget-completionTokens-exploreTaskSectionSeparatorTokens,
	)
	if outlineReserve < exploreTaskMinimumOutlineTokens {
		return renderWithoutOutline()
	}
	baseBudget := max(fullBaseBudget-outlineReserve, 0)
	base := s.renderExplore(task, targets, baseBudget)
	withoutOutline := joinExploreTaskSections(base, "", completion)
	remaining := budget - estimateTokens(withoutOutline)
	if remaining < exploreTaskMinimumOutlineTokens {
		return renderWithoutOutline()
	}

	outlineBudget := min(remaining, outlineReserve)
	outlines := renderExploreTaskOutlines(outlineProvider(targets), outlineBudget)
	withOutline := joinExploreTaskSections(base, outlines, completion)
	if outlines == "" || estimateTokens(withOutline) > budget {
		// The optional index did not use its allowance. Re-render with the full
		// source budget so a nil or over-budget outline cannot make task mode
		// poorer than the same request with outlines disabled.
		return renderWithoutOutline()
	}
	return withOutline
}

// exploreTaskReserveBytes pre-funds post-handler additions that stay visible
// in content: the view rider and bare-owner exclusions (Markdown note, or
// the JSON incomplete/excluded_repositories keys). Warming, arg-guard, and
// momentum notes go to meta/diagnostics for marked tasks instead.
func exploreTaskReserveBytes(ctx context.Context, asJSON bool) int {
	reserve := 0
	if asJSON {
		reserve += routedViewJSONReserve(ctx, false)
	} else if view := requestViewFromContext(ctx); view != nil && view.rider != nil && view.textReadResponse {
		reserve += viewRiderReserveBytes(ctx)
	}
	if excluded := bareOwnerExclusions(ctx); len(excluded) > 0 {
		if asJSON {
			probe := map[string]any{}
			applyBareOwnerExclusionsJSON(probe, excluded)
			if encoded, err := json.Marshal(probe); err == nil {
				// Strip both braces, add back one comma for the nonempty task object.
				reserve += len(encoded) - 1
			}
		} else {
			note, _ := bareOwnerExclusionNote(excluded)
			reserve += len(note)
		}
	}
	return reserve
}

// renderExploreTaskCapped tries the full Markdown first under the explicit
// byte cap; on overflow it falls back to the compact rendering. ok=false
// reports the mandatory minimum size for refusal.
func (s *Server) renderExploreTaskCapped(
	ctx context.Context,
	task string,
	targets []exploreTarget,
	budget int,
	maxBytes int,
	outlineProvider exploreTaskOutlineProvider,
	emptyText string,
) (text string, minimum int, ok bool) {
	reserve := exploreTaskReserveBytes(ctx, false)
	handlerBudget := maxBytes - reserve
	full := emptyText
	if len(targets) > 0 {
		tokenBudget := min(budget, max(1, bytesToTokens(max(handlerBudget, 1))))
		full = s.renderExploreTask(task, targets, tokenBudget, outlineProvider)
	}
	if len(full) <= handlerBudget {
		return full, 0, true
	}
	if len(targets) == 0 {
		return "", len(full) + reserve, false
	}
	compact := compactExploreTaskText(task, targets)
	if handlerBudget <= 0 || len(compact) > handlerBudget {
		return "", len(compact) + reserve, false
	}
	return compact, 0, true
}

// truncateOneLineSafe whitespace-normalizes s onto one line, then cuts at a
// byte boundary that does not split a rune (unlike truncateOneLine).
func truncateOneLineSafe(s string, maxBytes int) string {
	normalized := truncateOneLine(s, len(s))
	if len(normalized) <= maxBytes {
		return normalized
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(normalized[cut]) {
		cut--
	}
	return normalized[:cut] + "…"
}

// compactExploreTaskText is the minimum viable task Markdown for a byte cap:
// heading, omission notice, one ranked ID+location line per target, completion.
func compactExploreTaskText(task string, targets []exploreTarget) string {
	var b strings.Builder
	fmt.Fprintf(&b, "EXPLORE — %s\n", truncateOneLineSafe(task, 200))
	b.WriteString("Compact rendering under your byte budget: source bodies, answer draft, and outlines omitted; ranked IDs and locations follow.\n")
	rank := 0
	for _, t := range targets {
		if t.node == nil {
			continue
		}
		rank++
		fmt.Fprintf(&b, "\n%d. %s · %s", rank, t.node.ID, nodeLoc(t.node))
	}
	b.WriteString("\n\n")
	b.WriteString(renderExploreTaskCompletion())
	return b.String()
}

func joinExploreTaskSections(base, outlines, completion string) string {
	var b strings.Builder
	b.Grow(len(base) + len(outlines) + len(completion) + 3)
	b.WriteString(base)
	if base != "" && !strings.HasSuffix(base, "\n") {
		b.WriteByte('\n')
	}
	if outlines != "" {
		b.WriteByte('\n')
		b.WriteString(outlines)
	}
	if completion != "" {
		b.WriteByte('\n')
		b.WriteString(completion)
	}
	return b.String()
}

func exploreTaskCompletionContract() localizationTerminalContract {
	completion := localizationCompletion{
		State:            localizationStateLocalized,
		Scope:            "task",
		RequiredAction:   "continue_task",
		Instruction:      "Continue the requested diagnosis or implementation from the ranked evidence and file outlines above. Editing, navigation, building, and testing remain available.",
		FinalResponse:    "Use the ranked evidence and file outlines above to continue the requested task.",
		AllowedToolCalls: 0,
		ContractVersion:  localizationTerminalContractV2,
	}
	return localizationContractFor(completion)
}

func renderExploreTaskCompletion() string {
	contract := exploreTaskCompletionContract()
	encoded, err := json.MarshalIndent(contract, "", "  ")
	if err != nil {
		return ""
	}
	return "## Completion\n```json\n" + string(encoded) + "\n```\n"
}

type exploreTaskEnvelope struct {
	Task        string                     `json:"task"`
	Files       []string                   `json:"files"`
	Symbols     []string                   `json:"symbols"`
	AnswerDraft []exploreTaskDraftRow      `json:"answer_draft"`
	Targets     []exploreTaskTargetRow     `json:"targets"`
	Outline     *localizationFileOutline   `json:"outline,omitempty"`
	Outlines    []*localizationFileOutline `json:"outlines,omitempty"`
	Completion  localizationCompletion     `json:"completion"`
	Terminal    bool                       `json:"terminal"`
	Truncated   bool                       `json:"truncated"`
	Message     string                     `json:"message,omitempty"`
}

type exploreTaskDraftRow struct {
	File     string `json:"file"`
	Location string `json:"location"`
	Symbol   string `json:"symbol"`
	ID       string `json:"id,omitempty"`
	Evidence string `json:"evidence"`
}

type exploreTaskTargetRow struct {
	Rank          int      `json:"rank"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	File          string   `json:"file"`
	Line          int      `json:"line"`
	EndLine       int      `json:"end_line,omitempty"`
	Location      string   `json:"location"`
	Callers       []string `json:"callers,omitempty"`
	Callees       []string `json:"callees,omitempty"`
	Source        string   `json:"source,omitempty"`
	SignatureOnly bool     `json:"signature_only,omitempty"`
}

func compressExploreTargetSignature(t exploreTarget) string {
	if t.source == "" {
		return ""
	}
	lang := ""
	if t.node != nil {
		lang = t.node.Language
	}
	if sig, err := elide.CompressString(t.source, lang); err == nil && sig != "" {
		return strings.TrimRight(sig, "\n")
	}
	return strings.TrimRight(firstLines(t.source, 3), "\n")
}

func fitExploreTaskJSONOutlines(page *localizationPageOutline, tokenBudget int) *localizationPageOutline {
	if page == nil || page.empty() || tokenBudget <= 0 {
		return nil
	}
	page = page.clone()
	for !page.empty() {
		encoded, err := json.Marshal(struct {
			Outline  *localizationFileOutline   `json:"outline,omitempty"`
			Outlines []*localizationFileOutline `json:"outlines,omitempty"`
		}{Outline: page.Leading, Outlines: page.Others})
		if err == nil && estimateTokens(string(encoded)) <= tokenBudget {
			return page
		}
		before := exploreTaskOutlineWeight(page)
		page.relieve()
		if exploreTaskOutlineWeight(page) >= before {
			return nil
		}
	}
	return nil
}

// buildExploreTaskEnvelope builds the machine-readable JSON representation of
// explore(operation:"task") when JSON is explicitly requested. It preserves the
// same target selection, source-body packing, and nil-outline fallback rules as
// renderExploreTask while self-fitting against explicit maxBytes without
// splitting symbols vs. targets.
func (s *Server) buildExploreTaskEnvelope(
	task string,
	targets []exploreTarget,
	budget int,
	maxBytes int,
	fields []string,
	outlineProvider exploreTaskOutlineProvider,
) any {
	contract := exploreTaskCompletionContract()
	env := exploreTaskEnvelope{
		Task:        truncateOneLine(task, 200),
		Files:       make([]string, 0),
		Symbols:     make([]string, 0),
		AnswerDraft: make([]exploreTaskDraftRow, 0),
		Targets:     make([]exploreTaskTargetRow, 0),
		Completion:  contract.Completion,
		Terminal:    contract.Terminal,
	}
	if len(targets) == 0 {
		env.Message = "No ranked symbols matched this request. Widen the wording, use search(operation:\"text\", query:\"<literal>\") for a literal lead, or search(operation:\"files\", query:\"<filename>\") for a path lead."
		return applyFieldsFilter(env, fields)
	}
	if maxBytes > 0 {
		budget = min(budget, max(1, bytesToTokens(maxBytes)))
	}

	draft := exploreAnswerDraft(task, targets)
	for _, entry := range draft {
		if entry.node == nil {
			continue
		}
		env.AnswerDraft = append(env.AnswerDraft, exploreTaskDraftRow{
			File:     nodeDisplayPath(entry.node),
			Location: nodeLoc(entry.node),
			Symbol:   exploreDraftSymbol(entry.node),
			ID:       entry.node.ID,
			Evidence: entry.evidence,
		})
	}
	fullBodyIDs := make(map[string]struct{}, exploreFullBodyLimit)
	for _, id := range explorePreferredFullBodyIDs(task, targets, draft, exploreFullBodyLimit) {
		fullBodyIDs[id] = struct{}{}
	}

	validTargets := make([]exploreTarget, 0, len(targets))
	seenFiles := make(map[string]struct{}, len(targets))
	baseRows := make([]exploreTaskTargetRow, 0, len(targets))
	for _, t := range targets {
		if t.node == nil {
			continue
		}
		n := t.node
		path := nodeDisplayPath(n)
		if _, exists := seenFiles[path]; !exists {
			seenFiles[path] = struct{}{}
			env.Files = append(env.Files, path)
		}
		env.Symbols = append(env.Symbols, n.ID)
		validTargets = append(validTargets, t)
		baseRows = append(baseRows, exploreTaskTargetRow{
			Rank:     len(baseRows) + 1,
			ID:       n.ID,
			Name:     n.Name,
			Kind:     string(n.Kind),
			File:     path,
			Line:     n.StartLine,
			EndLine:  n.EndLine,
			Location: nodeLoc(n),
			Callers:  localizationNeighborIDs(t.callers),
			Callees:  localizationNeighborIDs(t.callees),
		})
	}

	measureProjected := func(candidate exploreTaskEnvelope) (any, int) {
		projected := applyFieldsFilter(candidate, fields)
		raw, err := json.Marshal(projected)
		if err != nil {
			return projected, 0
		}
		return projected, len(raw)
	}

	completionBytes, _ := json.Marshal(contract)
	completionTokens := estimateTokens(string(completionBytes))
	fullBaseBudget := max(budget-completionTokens-exploreTaskSectionSeparatorTokens, 0)

	skeletonEnv := env
	skeletonEnv.Targets = baseRows
	_, skeletonSize := measureProjected(skeletonEnv)
	skeletonTokens := skeletonSize / exploreCharsPerToken

	packTargets := func(packBudget int) ([]exploreTaskTargetRow, bool) {
		rows := make([]exploreTaskTargetRow, len(baseRows))
		copy(rows, baseRows)
		used := skeletonTokens
		truncated := false
		for i, t := range validTargets {
			if t.source == "" {
				continue
			}
			cost := estimateTokens(t.source)
			_, preferred := fullBodyIDs[exploreDraftNodeKey(t.node)]
			if preferred && used+cost <= packBudget && cost <= packBudget/exploreBodyBudgetShare {
				rows[i].Source = strings.TrimRight(t.source, "\n")
				used += cost
			} else {
				sig := compressExploreTargetSignature(t)
				rows[i].SignatureOnly = true
				truncated = true
				if sig != "" && used+estimateTokens(sig) <= packBudget {
					rows[i].Source = sig
					used += estimateTokens(sig)
				}
			}
		}
		return rows, truncated
	}

	packWithoutOutline := func() {
		env.Outline = nil
		env.Outlines = nil
		env.Targets, env.Truncated = packTargets(budget)
	}

	outlineReserve := min(budget/exploreTaskOutlineBudgetShare, fullBaseBudget)
	if outlineProvider == nil || budget <= completionTokens+exploreTaskMinimumOutlineTokens || outlineReserve < exploreTaskMinimumOutlineTokens {
		packWithoutOutline()
	} else {
		env.Targets, env.Truncated = packTargets(max(budget-outlineReserve, 0))
		_, withoutSize := measureProjected(env)
		remaining := budget - withoutSize/exploreCharsPerToken
		if remaining < exploreTaskMinimumOutlineTokens {
			packWithoutOutline()
		} else {
			outlineBudget := min(remaining, outlineReserve)
			fitted := fitExploreTaskJSONOutlines(outlineProvider(targets), outlineBudget)
			if fitted == nil || fitted.empty() {
				packWithoutOutline()
			} else {
				env.Outline = fitted.Leading
				env.Outlines = fitted.Others
				if _, withSize := measureProjected(env); withSize/exploreCharsPerToken > budget {
					packWithoutOutline()
				}
			}
		}
	}

	projected, size := measureProjected(env)
	if maxBytes <= 0 || size <= maxBytes {
		return projected
	}

	// Self-fit against explicit maxBytes in priority order:
	// (a) relieve/drop outlines then outline;
	// (b) demote/clear target sources from lowest rank upward;
	// (c) clear optional target callers/callees from lowest rank upward.
	// Mandatory floor: ranked files, symbols, answer_draft, and target identity
	// rows are never dropped.
	if env.Outline != nil || len(env.Outlines) > 0 {
		page := &localizationPageOutline{Leading: env.Outline, Others: env.Outlines}
		page = page.clone()
		for size > maxBytes && !page.empty() {
			before := exploreTaskOutlineWeight(page)
			page.relieve()
			if exploreTaskOutlineWeight(page) >= before {
				if len(page.Others) > 0 {
					page.Others = nil
				} else {
					page.Leading = nil
				}
			}
			env.Outline = page.Leading
			env.Outlines = page.Others
			env.Truncated = true
			projected, size = measureProjected(env)
		}
	}
	for i := len(env.Targets) - 1; i >= 0 && size > maxBytes; i-- {
		if env.Targets[i].Source == "" {
			continue
		}
		if !env.Targets[i].SignatureOnly {
			if sig := compressExploreTargetSignature(validTargets[i]); sig != "" && len(sig) < len(env.Targets[i].Source) {
				env.Targets[i].Source = sig
				env.Targets[i].SignatureOnly = true
				env.Truncated = true
				projected, size = measureProjected(env)
				if size <= maxBytes {
					break
				}
			}
		}
		env.Targets[i].Source = ""
		env.Targets[i].SignatureOnly = true
		env.Truncated = true
		projected, size = measureProjected(env)
	}
	for i := len(env.Targets) - 1; i >= 0 && size > maxBytes; i-- {
		if len(env.Targets[i].Callers) == 0 && len(env.Targets[i].Callees) == 0 {
			continue
		}
		env.Targets[i].Callers = nil
		env.Targets[i].Callees = nil
		env.Truncated = true
		projected, size = measureProjected(env)
	}
	return projected
}

// renderExploreTaskOutlines applies the shared rank-aware relief policy until
// the declaration index fits its fixed allowance. Ranked rows and source bodies
// are never displaced, and the original cached outline is never mutated.
func renderExploreTaskOutlines(page *localizationPageOutline, tokenBudget int) string {
	if page == nil || page.empty() || tokenBudget <= 0 {
		return ""
	}
	page = page.clone()
	for !page.empty() {
		text := formatExploreTaskOutlines(page)
		if estimateTokens(text) <= tokenBudget {
			return text
		}
		before := exploreTaskOutlineWeight(page)
		page.relieve()
		if exploreTaskOutlineWeight(page) >= before {
			return ""
		}
	}
	return ""
}

func formatExploreTaskOutlines(page *localizationPageOutline) string {
	if page == nil || page.empty() {
		return ""
	}
	var b strings.Builder
	b.WriteString(exploreTaskOutlineHeading + "\n")
	appendOutline := func(outline *localizationFileOutline) {
		if outline == nil {
			return
		}
		if outline.Truncated {
			fmt.Fprintf(&b, "\n### %s — at least %d declaration(s)", outline.File, outline.Declared)
		} else {
			fmt.Fprintf(&b, "\n### %s — %d declaration(s)", outline.File, outline.Declared)
		}
		if outline.Elided > 0 {
			if outline.Truncated {
				fmt.Fprintf(&b, ", at least %d elided", outline.Elided)
			} else {
				fmt.Fprintf(&b, ", %d elided", outline.Elided)
			}
		}
		b.WriteByte('\n')
		for _, row := range outline.Rows {
			name := truncateOneLine(row.Name, localizationMaxNameRunes)
			if row.Kind != "" {
				fmt.Fprintf(&b, "- %d: %s [%s]\n", row.Line, name, row.Kind)
			} else {
				fmt.Fprintf(&b, "- %d: %s\n", row.Line, name)
			}
		}
	}
	appendOutline(page.Leading)
	for _, outline := range page.Others {
		appendOutline(outline)
	}
	return b.String()
}

func exploreTaskOutlineWeight(page *localizationPageOutline) int {
	if page == nil {
		return 0
	}
	weight := 0
	if page.Leading != nil {
		weight += 1 + len(page.Leading.Rows)
	}
	for _, outline := range page.Others {
		if outline != nil {
			weight += 1 + len(outline.Rows)
		}
	}
	return weight
}
