package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

type incompleteRepoInfo struct {
	Prefix string `json:"prefix"`
	Reason string `json:"reason"`
}

// incompleteIndexExemptTools lists tools that must not be decorated with an
// incomplete-index warning (subscriptions, session controls, indexing tools,
// and index_health which reports completeness in its own schema).
var incompleteIndexExemptTools = map[string]bool{
	"index_health":       true,
	"untrack_repository": true,
	"list_repos":         true,
	"list_workspaces":    true,
	"list_scopes":        true,
	"save_scope":         true,
	"delete_scope":       true,
}

func (s *Server) isIncompleteIndexExemptTool(name string) bool {
	return warmupExemptTools[name] || incompleteIndexExemptTools[name]
}

// allIncompleteRepoIndexes reads the store's in-memory RepoWork mirror and
// returns every tracked/configured repository with an unfinished whole-repo
// replacement (RepoWorkRetrack).
func (s *Server) allIncompleteRepoIndexes() []incompleteRepoInfo {
	if s == nil || s.graph == nil {
		return nil
	}
	if fast, ok := s.graph.(interface{ HasRepoWorkRetrack() bool }); ok && !fast.HasRepoWorkRetrack() {
		return nil
	}
	ws, ok := s.graph.(graph.RepoWorkStore)
	if !ok || ws == nil {
		return nil
	}
	var scopeFn func(string) bool
	scopeComputed := false
	var out []incompleteRepoInfo
	for _, row := range ws.AllRepoWork() {
		if row.Kind != graph.RepoWorkRetrack || row.RepoPrefix == "" {
			continue
		}
		if !scopeComputed {
			scopeFn = s.workOutstandingScope()
			scopeComputed = true
		}
		if scopeFn != nil && !scopeFn(row.RepoPrefix) {
			continue
		}
		reason := ""
		if s.multiIndexer != nil && s.multiIndexer.ReplacementFailure(row.RepoPrefix) != "" {
			reason = "index rebuild failed"
		} else {
			reason = row.Summary()
		}
		out = append(out, incompleteRepoInfo{
			Prefix: row.RepoPrefix,
			Reason: reason,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix < out[j].Prefix })
	return out
}

func (s *Server) knownRepoPrefixes(incomplete []incompleteRepoInfo) []string {
	seen := make(map[string]struct{}, len(incomplete))
	var prefixes []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			prefixes = append(prefixes, p)
		}
	}
	if s.multiIndexer != nil {
		for _, p := range s.multiIndexer.RepoPrefixes() {
			add(p)
		}
	}
	if s.indexer != nil {
		add(s.indexer.RepoPrefix())
	}
	for _, inc := range incomplete {
		add(inc.Prefix)
	}
	// Longest prefix first so nested or hyphenated prefixes match specifically.
	sort.Slice(prefixes, func(i, j int) bool {
		if len(prefixes[i]) != len(prefixes[j]) {
			return len(prefixes[i]) > len(prefixes[j])
		}
		return prefixes[i] < prefixes[j]
	})
	return prefixes
}

func matchRepoPrefix(path string, prefixes []string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	for _, p := range prefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return p
		}
	}
	return ""
}

// isCrossRepoTraversalTool reports whether name can traverse edges across
// repositories in scope (e.g. callers/usages/hierarchy/impact in another repo
// pointing at a target symbol in a healthy repo). It derives from the shared
// toolIntent mapping for IntentReach tools plus additional cross-repo analysis
// traversals, so target IDs never narrow away other in-scope incomplete repos.
func isCrossRepoTraversalTool(name string) bool {
	if toolIntentForName(name) == IntentReach {
		return true
	}
	switch name {
	case "trace_call_chain", "explain_change_impact", "impact_analysis",
		"trace_flow", "flow_between", "get_edit_plan", "check_guards",
		"get_test_targets", "verify_change", "taint_paths":
		return true
	default:
		return false
	}
}

// incompleteReposForTargets filters incomplete repositories to those that the
// request's resolved scope and (for single-target tools) explicit symbol/file
// targets depend on.
func (s *Server) incompleteReposForTargets(ctx context.Context, resolved ResolvedScope, ids, files []string, crossRepo bool) []incompleteRepoInfo {
	all := s.allIncompleteRepoIndexes()
	if len(all) == 0 {
		return nil
	}
	return s.filterIncompleteReposForTargets(ctx, all, resolved, ids, files, crossRepo)
}

func (s *Server) filterIncompleteReposForTargets(ctx context.Context, all []incompleteRepoInfo, resolved ResolvedScope, ids, files []string, crossRepo bool) []incompleteRepoInfo {
	if len(all) == 0 {
		return nil
	}
	scope := query.QueryOptions{
		WorkspaceID: resolved.WorkspaceID,
		ProjectID:   resolved.ProjectID,
		RepoAllow:   resolved.RepoAllow,
	}
	var scoped []incompleteRepoInfo
	for _, inc := range all {
		node := &graph.Node{RepoPrefix: inc.Prefix}
		if s.multiIndexer != nil {
			if owner := s.multiIndexer.GetIndexer(inc.Prefix); owner != nil {
				node.WorkspaceID, node.ProjectID = owner.WorkspaceID(), owner.ProjectID()
			}
		}
		if indexFailureScopeAllows(scope, node) {
			scoped = append(scoped, inc)
		}
	}
	if len(scoped) == 0 {
		return nil
	}
	if crossRepo || (len(ids) == 0 && len(files) == 0) {
		return scoped
	}

	prefixes := s.knownRepoPrefixes(all)
	targetRepos := make(map[string]bool)
	ambiguous := false
	for _, id := range ids {
		file := graph.IDFile(strings.TrimSpace(id))
		if p := matchRepoPrefix(file, prefixes); p != "" {
			targetRepos[p] = true
		} else {
			ambiguous = true
		}
	}
	for _, file := range files {
		rel := s.graphRelPath(ctx, strings.TrimSpace(file))
		if p := matchRepoPrefix(rel, prefixes); p != "" {
			targetRepos[p] = true
		} else {
			ambiguous = true
		}
	}
	if ambiguous || len(targetRepos) == 0 {
		return scoped
	}
	var matched []incompleteRepoInfo
	for _, inc := range scoped {
		if targetRepos[inc.Prefix] {
			matched = append(matched, inc)
		}
	}
	return matched
}

func incompleteRepoWarningPayload(repos []incompleteRepoInfo) map[string]any {
	if len(repos) == 0 {
		return nil
	}
	names := make([]string, len(repos))
	reasons := make([]string, 0, len(repos))
	for i, r := range repos {
		names[i] = r.Prefix
		if r.Reason != "" {
			reasons = append(reasons, fmt.Sprintf("%s: %s", r.Prefix, r.Reason))
		}
	}
	msg := fmt.Sprintf(
		"Repository index is incomplete for %s (%s). Results may be empty or omit symbols and callers; call index_repository again to rebuild it.",
		strings.Join(names, ", "),
		strings.Join(reasons, "; "),
	)
	return map[string]any{
		"code":             "index_incomplete",
		"incomplete_repos": names,
		"reason":           strings.Join(reasons, "; "),
		"action":           "call index_repository again",
		"message":          msg,
	}
}

func (s *Server) incompleteIndexWarningForRequest(ctx context.Context, name string, req mcp.CallToolRequest) map[string]any {
	if s.isIncompleteIndexExemptTool(name) {
		return nil
	}
	all := s.allIncompleteRepoIndexes()
	if len(all) == 0 {
		return nil
	}
	intent := toolIntentForName(name)
	crossRepo := isCrossRepoTraversalTool(name)
	if crossRepo {
		intent = IntentReach
	}
	resolved, err := s.resolveScopeForRequest(ctx, req, intent)
	if err != nil {
		return nil
	}
	_, ids, files := freshnessTargets(name, req)
	if path := strings.TrimSpace(req.GetString("path", "")); path != "" {
		files = append(files, path)
	}
	for _, p := range req.GetStringSlice("paths", nil) {
		if p = strings.TrimSpace(p); p != "" {
			files = append(files, p)
		}
	}
	matched := s.filterIncompleteReposForTargets(ctx, all, resolved, ids, files, crossRepo)
	return incompleteRepoWarningPayload(matched)
}

func decorateIncompleteIndexResult(result *mcp.CallToolResult, warning map[string]any) *mcp.CallToolResult {
	if result == nil || warning == nil {
		return result
	}
	fields := map[string]any{"index_complete": false, "index_warning": warning}
	result = mergeResultMeta(result, fields)
	text, ok := singleTextContent(result)
	if !ok || text == "" {
		return result
	}
	var asObj map[string]any
	if json.Unmarshal([]byte(text), &asObj) == nil && asObj != nil {
		if _, exists := asObj["index_complete"]; !exists {
			asObj["index_complete"] = false
		}
		if _, exists := asObj["index_warning"]; !exists {
			asObj["index_warning"] = warning
		}
		if body, err := json.Marshal(asObj); err == nil {
			return rebuildTextResult(result, string(body))
		}
	}
	gcxFields := map[string]any{
		"index_complete":        false,
		"index_warning":         "index_incomplete",
		"index_warning_message": warning["message"],
	}
	if body, isGCX := injectGCXHeaderMeta(text, gcxFields); isGCX {
		return rebuildTextResult(result, body)
	}
	message, _ := warning["message"].(string)
	quotedMessage, _ := json.Marshal(message)
	return rebuildTextResult(result, strings.TrimRight(text, "\n")+"\nindex_incomplete: "+string(quotedMessage)+"\n")
}

// incompleteIndexCaveatForID returns a ZeroEdgeCoverageIncomplete caveat when
// id (or the active scope) depends on a repository whose index replacement did
// not complete, replacing any mistyped-id or likely-unused claim.
func (s *Server) incompleteIndexCaveatForID(ctx context.Context, resolved ResolvedScope, id string) *graph.ZeroEdgeCaveat {
	if s == nil {
		return nil
	}
	var ids []string
	if strings.TrimSpace(id) != "" {
		ids = []string{id}
	}
	matched := s.incompleteReposForTargets(ctx, resolved, ids, nil, false)
	if len(matched) == 0 {
		return nil
	}
	warning := incompleteRepoWarningPayload(matched)
	msg, _ := warning["message"].(string)
	return &graph.ZeroEdgeCaveat{
		Class:   graph.ZeroEdgeCoverageIncomplete,
		Message: msg,
	}
}

// symbolNotFoundGuidanceFor returns an incomplete-index guidance result when
// the target symbol's repository has an unfinished replacement, replacing the
// mistyped-id guidance. Otherwise it falls back to symbolNotFoundGuidance.
func (s *Server) symbolNotFoundGuidanceFor(ctx context.Context, resolved ResolvedScope, id string) *mcp.CallToolResult {
	if caveat := s.incompleteIndexCaveatForID(ctx, resolved, id); caveat != nil {
		return newRecoverableResult(RecoverableGuidance{
			Condition:      ErrCodeIndexIncomplete,
			Message:        caveat.Message,
			SuggestedTools: []string{"index_repository", "search_text"},
			Data:           map[string]any{"id": id},
		})
	}
	return symbolNotFoundGuidance(id)
}

func (s *Server) symbolLookupMissFor(ctx context.Context, resolved ResolvedScope, requested, id, full string) *mcp.CallToolResult {
	if caveat := s.incompleteIndexCaveatForID(ctx, resolved, id); caveat != nil {
		return newRecoverableResult(RecoverableGuidance{
			Condition:      ErrCodeIndexIncomplete,
			Message:        caveat.Message,
			SuggestedTools: []string{"index_repository", "search_text"},
			Data:           map[string]any{"id": id},
		})
	}
	return symbolLookupMiss(requested, id, full)
}
