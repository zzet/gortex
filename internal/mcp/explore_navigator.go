package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/rerank"
)

const (
	navigatorCompact       = "compact"
	navigatorBodyLimit     = 3
	navigatorFileLineLimit = 900
	navigatorFullBodyLines = 32
	navigatorHeaderLines   = 8
	navigatorWindowRadius  = 12
	navigatorWindowLimit   = 3
)

type navigatorSourceWindow struct {
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Content   string `json:"content"`
}

type navigatorRelatedEvidence struct {
	File          string                  `json:"file"`
	Caller        string                  `json:"caller"`
	Callees       []string                `json:"callees"`
	SourceWindows []navigatorSourceWindow `json:"source_windows"`
}

type navigatorEvidencePlan struct {
	Mode          string                    `json:"mode"`
	RelatedSource *navigatorRelatedEvidence `json:"related_source,omitempty"`
}

func exploreNavigatorMode(req mcp.CallToolRequest, localize bool) (string, error) {
	raw, explicit := req.GetArguments()["navigator"]
	if localize {
		if explicit {
			return "", fmt.Errorf("navigator is available only on explore.task")
		}
		return "", nil
	}
	mode := strings.TrimSpace(os.Getenv("GORTEX_NAVIGATOR"))
	if explicit {
		var ok bool
		mode, ok = raw.(string)
		if !ok || (mode != navigatorCompact && mode != "off") {
			return "", fmt.Errorf("navigator must be compact or off")
		}
	}
	if mode != navigatorCompact {
		return "", nil
	}
	if format := req.GetString("format", ""); !hasDefaultFormatMeta(req) && format != "" && format != "json" {
		if explicit {
			return "", fmt.Errorf("navigator requires JSON output")
		}
		return "", nil
	}
	return mode, nil
}

// navigatorTargets reuses exploration's body priorities and reserves its
// leading sourced candidate. It never searches for a new symbol by name.
func navigatorTargets(task string, targets []exploreTarget, draft []exploreDraftEntry) []exploreTarget {
	intent := classifyExploreQueryIntent(task)
	candidates := make([]exploreTarget, 0, len(targets))
	for _, target := range targets {
		n := target.node
		if n == nil || n.ID == "" || n.FilePath == "" || n.StartLine <= 0 ||
			(n.Kind != graph.KindFunction && n.Kind != graph.KindMethod) ||
			target.source == "" || (!intent.test && exploreDraftIsTestNode(n)) {
			continue
		}
		candidates = append(candidates, target)
	}
	if len(candidates) == 0 {
		return nil
	}

	// Give the existing draft body priorities first use of the source budget.
	priority := explorePreferredFullBodyIDs(task, candidates, draft, navigatorBodyLimit)
	for _, target := range candidates {
		priority = append(priority, exploreDraftNodeKey(target.node))
	}
	return navigatorTargetsByKey(priority, candidates)
}

func navigatorTargetsByKey(keys []string, candidates []exploreTarget) []exploreTarget {
	byKey := make(map[string]exploreTarget, len(candidates))
	for _, target := range candidates {
		byKey[exploreDraftNodeKey(target.node)] = target
	}
	selected := make([]exploreTarget, 0, navigatorBodyLimit)
	for _, key := range keys {
		if target, ok := byKey[key]; ok {
			selected = append(selected, target)
			delete(byKey, key)
			if len(selected) == navigatorBodyLimit {
				break
			}
		}
	}
	return selected
}

// navigatorWindows retains line-addressed source rather than synthesizing a
// summary. A long body gets its declaration and bounded question-aligned spans.
func navigatorWindows(source string, firstLine int, terms map[string]struct{}) []navigatorSourceWindow {
	if source == "" || firstLine < 1 {
		return nil
	}
	lines := strings.SplitN(strings.TrimSuffix(source, "\n"), "\n", navigatorFileLineLimit+1)
	lines = lines[:min(len(lines), navigatorFileLineLimit)]
	window := func(start, end int) navigatorSourceWindow {
		return navigatorSourceWindow{
			StartLine: firstLine + start,
			EndLine:   firstLine + end - 1,
			Content:   strings.Join(lines[start:end], "\n"),
		}
	}
	if len(lines) <= navigatorFullBodyLines {
		return []navigatorSourceWindow{window(0, len(lines))}
	}
	windows := []navigatorSourceWindow{window(0, navigatorHeaderLines)}
	used := make([]bool, len(lines))
	for i := range navigatorHeaderLines {
		used[i] = true
	}
	scores := make([]int, len(lines))
	for i, line := range lines {
		for term := range exploreTerminalTerms(line) {
			if _, matched := terms[term]; matched {
				scores[i]++
			}
		}
	}
	for range navigatorWindowLimit {
		center, score := -1, 0
		for i, candidate := range scores {
			if !used[i] && candidate > score {
				center, score = i, candidate
			}
		}
		if center < 0 {
			break
		}
		start, end := center, center+1
		for start > max(navigatorHeaderLines, center-navigatorWindowRadius) && !used[start-1] {
			start--
		}
		for end < min(len(lines), center+navigatorWindowRadius+1) && !used[end] {
			end++
		}
		for i := start; i < end; i++ {
			used[i] = true
		}
		windows = append(windows, window(start, end))
	}
	return windows
}

// navigatorSharedCaller finds one unseen caller when two distinct ranked
// callables in its file supply different query terms. Generic shared names
// give neither path corroboration nor an evidence-selection tie-breaker.
func navigatorSharedCaller(task string, targets, selected []exploreTarget, allows func(*graph.Node) bool) (*graph.Node, []string) {
	terms := exploreTerminalTerms(task)
	shown := make(map[string]bool, len(selected))
	for _, target := range selected {
		shown[target.node.ID] = true
	}

	type candidate struct {
		node    *graph.Node
		matches []map[string]bool
		callees []string
	}
	candidates := make(map[string]*candidate)
	for _, target := range targets {
		n := target.node
		if !navigatorCallable(n) || !allows(n) {
			continue
		}
		matches := make(map[string]bool)
		for term := range exploreTerminalTerms(n.Name) {
			if _, found := terms[term]; found {
				matches[term] = true
			}
		}
		if len(matches) == 0 {
			continue
		}
		for _, caller := range target.callers {
			if !navigatorCallable(caller) || caller.ID == n.ID || shown[caller.ID] ||
				caller.FilePath != n.FilePath || caller.RepoPrefix != n.RepoPrefix || !allows(caller) {
				continue
			}
			entry := candidates[caller.ID]
			if entry == nil {
				entry = &candidate{node: caller}
				candidates[caller.ID] = entry
			}
			if slices.Contains(entry.callees, n.ID) {
				continue
			}
			entry.callees = append(entry.callees, n.ID)
			entry.matches = append(entry.matches, matches)
		}
	}
	var best *candidate
	var bestCallees []string
	bestScore, tied := 0, false
	for _, entry := range candidates {
		score, i, j := navigatorComplementaryPair(entry.matches)
		if score == 0 {
			continue
		}
		if score == bestScore {
			tied = true
		}
		if score > bestScore {
			best, bestScore, tied = entry, score, false
			bestCallees = []string{entry.callees[i], entry.callees[j]}
		}
	}
	if best == nil || tied {
		return nil, nil
	}
	return best.node, bestCallees
}

func navigatorComplementaryPair(matches []map[string]bool) (best, first, second int) {
	for i, left := range matches {
		for j := i + 1; j < len(matches); j++ {
			right := matches[j]
			union := len(left)
			for term := range right {
				if !left[term] {
					union++
				}
			}
			if union > max(len(left), len(right)) && union > best {
				best, first, second = union, i, j
			}
		}
	}
	return best, first, second
}

func navigatorCallable(n *graph.Node) bool {
	return n != nil && n.ID != "" && n.FilePath != "" && n.StartLine > 0 &&
		(n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) && !exploreDraftIsTestNode(n)
}

func (s *Server) navigatorRelatedSource(ctx context.Context, task string, selection *exploreSelection, selected []exploreTarget) *navigatorRelatedEvidence {
	opts := selection.opts
	caller, callees := navigatorSharedCaller(task, selection.targets, selected, func(n *graph.Node) bool {
		return opts.ScopeAllows(n) && s.nodeInSessionScope(ctx, n) &&
			(opts.SearchNodeFilter == nil || opts.SearchNodeFilter(n))
	})
	if caller == nil || ctx.Err() != nil {
		return nil
	}
	absPath, err := s.resolveNodePath(ctx, caller)
	if err != nil {
		return nil
	}
	// The additional read is expendable. Return the ranked packet promptly if
	// the projected source would take too long to open or validate.
	readCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	source, err := s.readNodeSource(readCtx, caller, absPath)
	if err != nil || readCtx.Err() != nil || source.startLine < 1 || source.endLine < source.startLine {
		return nil
	}
	readable := s.readableFile(caller.Language, caller.FilePath, false, source.content)
	code, first, _, err := extractLinesFromContent(readable, source.startLine, source.endLine, 0)
	if err != nil || code == "" {
		return nil
	}
	return &navigatorRelatedEvidence{
		File: caller.FilePath, Caller: caller.ID, Callees: callees,
		SourceWindows: navigatorWindows(s.redactNodeForRead(caller, code), first, exploreTerminalTerms(task)),
	}
}

func (s *Server) renderNavigatorTask(ctx context.Context, req mcp.CallToolRequest, task string, selection *exploreSelection, mode string, budget int) (*mcp.CallToolResult, error) {
	// The facade lowers a public path anchor to the legacy repo selector.
	if requestReadsCommittedTree(ctx) || strings.TrimSpace(req.GetString("repo", "")) != "" ||
		len(selection.artifacts.targets) != 0 || selection.queryClass != rerank.QueryClassConcept || !exploreAllowsStructuralBody(task) {
		return nil, nil
	}
	draft := exploreAnswerDraft(task, selection.targets)
	selected := navigatorTargets(task, selection.targets, draft)
	if len(selected) == 0 {
		return nil, nil
	}
	plan := &navigatorEvidencePlan{Mode: mode, RelatedSource: s.navigatorRelatedSource(ctx, task, selection, selected)}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	contract := exploreTaskCompletionContract()
	contract.Completion.Instruction = "Continue from the ranked locations and source excerpts. If evidence is incomplete, read the relevant symbol or line range. Editing, building, and testing remain available."
	contract.Completion.FinalResponse = "Use the ranked evidence to continue the requested task."
	env := exploreTaskEnvelope{
		Task: truncateOneLine(task, 200), Completion: contract.Completion, Terminal: contract.Terminal, Navigator: plan,
	}
	files := make(map[string]bool)
	addFile := func(file string) {
		if file != "" && !files[file] {
			files[file] = true
			env.Files = append(env.Files, file)
		}
	}
	terms := exploreTerminalTerms(task)
	windowsByID := make(map[string][]navigatorSourceWindow, len(selected))
	for _, target := range selected {
		windows := navigatorWindows(target.source, target.node.StartLine, terms)
		windowsByID[target.node.ID] = windows
		if len(windows) != 1 || windows[0].Content != strings.TrimSuffix(target.source, "\n") {
			env.Truncated = true
		}
	}
	for _, target := range selection.targets {
		n := target.node
		if n == nil || n.FilePath == "" {
			continue
		}
		addFile(n.FilePath)
		env.Symbols = append(env.Symbols, n.ID)
		windows := windowsByID[n.ID]
		env.Truncated = env.Truncated || (len(windows) == 0 && target.source != "")
		env.Targets = append(env.Targets, exploreTaskTargetRow{
			Rank: len(env.Targets) + 1, ID: n.ID, Name: n.Name, Kind: string(n.Kind), File: n.FilePath,
			Line: n.StartLine, EndLine: n.EndLine, SourceWindows: windows,
		})
	}
	env.AnswerDraft = make([]exploreTaskDraftRow, 0, len(selected))
	for _, entry := range draft {
		if entry.node == nil {
			continue
		}
		addFile(entry.node.FilePath)
		env.AnswerDraft = append(env.AnswerDraft, exploreTaskDraftRow{
			File: nodeDisplayPath(entry.node), Location: nodeLoc(entry.node),
			Symbol: exploreDraftSymbol(entry.node), ID: entry.node.ID, Evidence: entry.evidence,
		})
	}

	maxBytes := budget * exploreCharsPerToken
	if explicit := explicitBudget(ctx, req); explicit > 0 {
		maxBytes = min(maxBytes, explicit)
	}
	body, err := marshalNavigatorEvidence(env, parseFields(req.GetString("fields", "")), maxBytes)
	if err != nil {
		return mcp.NewToolResultError("encode navigator evidence: " + err.Error()), nil
	}
	if env.Navigator.RelatedSource == nil && !slices.ContainsFunc(env.Targets, func(row exploreTaskTargetRow) bool {
		return len(row.SourceWindows) > 0
	}) {
		return nil, nil
	}
	return mcp.NewToolResultText(string(body)), nil
}

func trimNavigatorWindows(windows []navigatorSourceWindow) ([]navigatorSourceWindow, bool) {
	switch len(windows) {
	case 0:
		return windows, false
	case 1:
		window := windows[0]
		lines := strings.Split(window.Content, "\n")
		if len(lines) <= 9 {
			return windows, false
		}
		width := max(9, len(lines)*2/3)
		start := (len(lines) - width) / 2
		return []navigatorSourceWindow{{
			StartLine: window.StartLine + start,
			EndLine:   window.StartLine + start + width - 1,
			Content:   strings.Join(lines[start:start+width], "\n"),
		}}, true
	case 2:
		// In a multi-window body the first window is the header and the
		// second is the best question-aligned excerpt.
		return windows[1:], true
	default:
		return windows[:len(windows)-1], true
	}
}

// Keep the same identity and contract floor as ordinary explore.task JSON.
// Prefer one useful excerpt per source before keeping supplemental windows.
func marshalNavigatorEvidence(env exploreTaskEnvelope, fields []string, maxBytes int) ([]byte, error) {
	for {
		body, err := json.Marshal(applyFieldsFilter(env, fields))
		if err != nil || len(body) <= maxBytes {
			return body, err
		}
		removed := false
		for i := len(env.Targets) - 1; i >= 0; i-- {
			if windows, trimmed := trimNavigatorWindows(env.Targets[i].SourceWindows); trimmed {
				env.Targets[i].SourceWindows = windows
				removed = true
				break
			}
		}
		if !removed && env.Navigator.RelatedSource != nil {
			related := env.Navigator.RelatedSource
			related.SourceWindows, removed = trimNavigatorWindows(related.SourceWindows)
		}
		if !removed {
			for i := len(env.Targets) - 1; i >= 1; i-- {
				if len(env.Targets[i].SourceWindows) != 0 {
					env.Targets[i].SourceWindows = nil
					removed = true
					break
				}
			}
		}
		if !removed {
			switch {
			case env.Navigator.RelatedSource != nil:
				env.Navigator.RelatedSource = nil
			case len(env.Targets) > 0 && len(env.Targets[0].SourceWindows) > 0:
				env.Targets[0].SourceWindows = nil
			default:
				return body, nil
			}
		}
		env.Truncated = true
	}
}
