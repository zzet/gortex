package mcp

// graphNeed is what a tool needs from the graph to give a complete answer. It
// decides how a call is answered in the searchable warmup stage, after the
// cold bulk load committed every symbol row and the search index but before
// references are resolved (see readiness_stage.go).
type graphNeed uint8

const (
	// graphNeedEdge: the answer follows calls, references, imports or other
	// resolved relations, or a whole-graph pass built from them. In the
	// searchable stage the call is refused with the retryable resolving code
	// instead of answering from a graph whose relations are still landing.
	// It is the zero value, so a tool missing from the table fails closed.
	graphNeedEdge graphNeed = iota
	// graphNeedNone: the answer does not come from the graph at all (session
	// control, subscriptions, memories, the checkout catalog, file writes by
	// path). Complete in the searchable stage.
	graphNeedNone
	// graphNeedNode: the answer comes from symbol rows, file contents or the
	// search index only. Complete in the searchable stage.
	graphNeedNode
	// graphNeedMixed: node parts answer in full, relation parts are partial.
	// In the searchable stage the result keeps the warming envelope and adds
	// complete:false and the pending sections.
	graphNeedMixed
)

func (n graphNeed) String() string {
	switch n {
	case graphNeedNone:
		return "none"
	case graphNeedNode:
		return "node"
	case graphNeedMixed:
		return "mixed"
	default:
		return "edge"
	}
}

// toolGraphNeeds classifies every local tool, keyed by the implementation
// name a facade call is lowered to. TestEveryRegisteredToolHasGraphNeed keeps
// it complete: a new tool must take an explicit row here, and until it does
// the lookup reads it as edge, which refuses rather than answering partially.
//
// The public facade names are rows too. A facade call that lowers to an
// operation is looked up by that operation; one that does not names no
// operation, and the facade answers its own argument error without the graph.
var toolGraphNeeds = map[string]graphNeed{
	// Public facades, consulted only when a call does not lower.
	"capabilities":    graphNeedNone,
	"change":          graphNeedNone,
	"edit":            graphNeedNone,
	"overlay":         graphNeedNone,
	"pr":              graphNeedNone,
	"publish_review":  graphNeedNone,
	"read":            graphNeedNone,
	"recall":          graphNeedNone,
	"refactor":        graphNeedNone,
	"relations":       graphNeedNone,
	"remember":        graphNeedNone,
	"response":        graphNeedNone,
	"search":          graphNeedNone,
	"session":         graphNeedNone,
	"trace":           graphNeedNone,
	"workspace":       graphNeedNone,
	"workspace_admin": graphNeedNone,

	// No graph read: session control, subscriptions, memories and notes, the
	// response ring, overlays, the checkout catalog, language-server and
	// linter passes over a file, and writes by path.
	"agent_registry":                  graphNeedNone,
	"apply_code_action":               graphNeedNone,
	"audit_agent_config":              graphNeedNone,
	"check_onboarding_performed":      graphNeedNone,
	"ctx_grep":                        graphNeedNone,
	"ctx_peek":                        graphNeedNone,
	"ctx_slice":                       graphNeedNone,
	"ctx_stats":                       graphNeedNone,
	"delete_scope":                    graphNeedNone,
	"distill_session":                 graphNeedNone,
	"edit_file":                       graphNeedNone,
	"edit_memory":                     graphNeedNone,
	"explain_view":                    graphNeedNone,
	"feedback":                        graphNeedNone,
	"fix_all_in_file":                 graphNeedNone,
	"forget_checkout":                 graphNeedNone,
	"get_active_project":              graphNeedNone,
	"get_code_actions":                graphNeedNone,
	"get_diagnostics":                 graphNeedNone,
	"get_symbol_history":              graphNeedNone,
	"grep_results":                    graphNeedNone,
	"head_results":                    graphNeedNone,
	"index_repository":                graphNeedNone,
	"lint_file":                       graphNeedNone,
	"list_checkouts":                  graphNeedNone,
	"list_inspections":                graphNeedNone,
	"list_repos":                      graphNeedNone,
	"list_scopes":                     graphNeedNone,
	"mutation_status":                 graphNeedNone,
	"notebook_find":                   graphNeedNone,
	"notebook_list":                   graphNeedNone,
	"notebook_save":                   graphNeedNone,
	"notebook_show":                   graphNeedNone,
	"notebook_used":                   graphNeedNone,
	"overlay_branches":                graphNeedNone,
	"overlay_delete":                  graphNeedNone,
	"overlay_drop":                    graphNeedNone,
	"overlay_drop_branch":             graphNeedNone,
	"overlay_fork":                    graphNeedNone,
	"overlay_keepalive":               graphNeedNone,
	"overlay_list":                    graphNeedNone,
	"overlay_merge":                   graphNeedNone,
	"overlay_push":                    graphNeedNone,
	"overlay_register":                graphNeedNone,
	"overlay_switch":                  graphNeedNone,
	"proxy_disable":                   graphNeedNone,
	"proxy_enable":                    graphNeedNone,
	"proxy_status":                    graphNeedNone,
	"query_memories":                  graphNeedNone,
	"query_notes":                     graphNeedNone,
	"reconcile_checkouts":             graphNeedNone,
	"reindex_repository":              graphNeedNone,
	"rename_memory":                   graphNeedNone,
	"save_scope":                      graphNeedNone,
	"set_active_project":              graphNeedNone,
	"set_planning_mode":               graphNeedNone,
	"set_primary_checkout":            graphNeedNone,
	"store_memory":                    graphNeedNone,
	"subscribe_daemon_health":         graphNeedNone,
	"subscribe_diagnostics":           graphNeedNone,
	"subscribe_graph_invalidated":     graphNeedNone,
	"subscribe_stale_refs":            graphNeedNone,
	"subscribe_workspace_readiness":   graphNeedNone,
	"suppress_finding":                graphNeedNone,
	"tool_profile":                    graphNeedNone,
	"tools_search":                    graphNeedNone,
	"track_repository":                graphNeedNone,
	"unsubscribe_daemon_health":       graphNeedNone,
	"unsubscribe_diagnostics":         graphNeedNone,
	"unsubscribe_graph_invalidated":   graphNeedNone,
	"unsubscribe_stale_refs":          graphNeedNone,
	"unsubscribe_workspace_readiness": graphNeedNone,
	"untrack_repository":              graphNeedNone,
	"verify_citation":                 graphNeedNone,
	"workflow":                        graphNeedNone,
	"write_file":                      graphNeedNone,

	// Symbol rows, file contents and the search index. search_symbols is
	// complete in the searchable stage; its ranking leaves out graph signals
	// until references resolve, so the order can differ.
	"batch_edit":         graphNeedNode,
	"edit_symbol":        graphNeedNode,
	"enrich_churn":       graphNeedNode,
	"enrich_releases":    graphNeedNode,
	"find_files":         graphNeedNode,
	"get_artifact":       graphNeedNode,
	"get_cfg":            graphNeedNode,
	"get_recent_changes": graphNeedNode,
	"get_symbol":         graphNeedNode,
	"get_symbol_source":  graphNeedNode,
	"index_health":       graphNeedNode,
	"query_project":      graphNeedNode,
	"read_file":          graphNeedNode,
	"save_note":          graphNeedNode,
	"search_artifacts":   graphNeedNode,
	"search_ast":         graphNeedNode,
	"search_symbols":     graphNeedNode,
	"search_text":        graphNeedNode,
	"surface_memories":   graphNeedNode,
	"symbols_for_ranges": graphNeedNode,
	"workspace_info":     graphNeedNode,

	// Definitions in full, relation sections pending (toolPendingSections).
	"batch_symbols":       graphNeedMixed,
	"get_editing_context": graphNeedMixed,
	"get_file_summary":    graphNeedMixed,
	"graph_stats":         graphNeedMixed,

	// Calls, references, imports, hierarchy, impact, and whole-graph passes.
	"analyze":                    graphNeedEdge,
	"api_impact":                 graphNeedEdge,
	"ask":                        graphNeedEdge,
	"audit_health":               graphNeedEdge,
	"change_contract":            graphNeedEdge,
	"check_guards":               graphNeedEdge,
	"check_references":           graphNeedEdge,
	"compare_branches":           graphNeedEdge,
	"compare_with_overlay":       graphNeedEdge,
	"conflicts_prs":              graphNeedEdge,
	"context_closure":            graphNeedEdge,
	"contracts":                  graphNeedEdge,
	"critique_review":            graphNeedEdge,
	"dead_code":                  graphNeedEdge,
	"detect_changes":             graphNeedEdge,
	"diff_context":               graphNeedEdge,
	"explain_change_impact":      graphNeedEdge,
	"explore":                    graphNeedEdge,
	"export_context":             graphNeedEdge,
	"export_graph":               graphNeedEdge,
	"find_clones":                graphNeedEdge,
	"find_co_changing_symbols":   graphNeedEdge,
	"find_declaration":           graphNeedEdge,
	"find_implementations":       graphNeedEdge,
	"find_import_path":           graphNeedEdge,
	"find_overrides":             graphNeedEdge,
	"find_usages":                graphNeedEdge,
	"flow_between":               graphNeedEdge,
	"generate_docs":              graphNeedEdge,
	"generate_skill":             graphNeedEdge,
	"generate_wiki":              graphNeedEdge,
	"get_architecture":           graphNeedEdge,
	"get_call_chain":             graphNeedEdge,
	"get_callers":                graphNeedEdge,
	"get_churn_rate":             graphNeedEdge,
	"get_class_hierarchy":        graphNeedEdge,
	"get_cluster":                graphNeedEdge,
	"get_communities":            graphNeedEdge,
	"get_coupling_metrics":       graphNeedEdge,
	"get_dependencies":           graphNeedEdge,
	"get_dependents":             graphNeedEdge,
	"get_edit_plan":              graphNeedEdge,
	"get_extraction_candidates":  graphNeedEdge,
	"get_knowledge_gaps":         graphNeedEdge,
	"get_pr_impact":              graphNeedEdge,
	"get_processes":              graphNeedEdge,
	"get_repo_outline":           graphNeedEdge,
	"get_surprising_connections": graphNeedEdge,
	"get_test_targets":           graphNeedEdge,
	"get_untested_symbols":       graphNeedEdge,
	"gortex_wakeup":              graphNeedEdge,
	"graph_completion_search":    graphNeedEdge,
	"graph_query":                graphNeedEdge,
	"inline_symbol":              graphNeedEdge,
	"list_prs":                   graphNeedEdge,
	"move_symbol":                graphNeedEdge,
	"nav":                        graphNeedEdge,
	"outline":                    graphNeedEdge,
	"plan_turn":                  graphNeedEdge,
	"post_review":                graphNeedEdge,
	"pr_review_context":          graphNeedEdge,
	"pr_risk":                    graphNeedEdge,
	"prefetch_context":           graphNeedEdge,
	"preview_edit":               graphNeedEdge,
	"rename_symbol":              graphNeedEdge,
	"replay_episode":             graphNeedEdge,
	"review":                     graphNeedEdge,
	"review_pack":                graphNeedEdge,
	"run_inspections":            graphNeedEdge,
	"safe_delete_symbol":         graphNeedEdge,
	"scaffold":                   graphNeedEdge,
	"sibling_diff_context":       graphNeedEdge,
	"simulate_chain":             graphNeedEdge,
	"smart_context":              graphNeedEdge,
	"suggest_pattern":            graphNeedEdge,
	"suggest_queries":            graphNeedEdge,
	"suggest_reviewers":          graphNeedEdge,
	"suggested_review_questions": graphNeedEdge,
	"taint_paths":                graphNeedEdge,
	"trace_path":                 graphNeedEdge,
	"triage_prs":                 graphNeedEdge,
	"verify_change":              graphNeedEdge,
	"walk_graph":                 graphNeedEdge,
	"why":                        graphNeedEdge,
	"winnow_symbols":             graphNeedEdge,
}

// toolPendingSections names the parts of a mixed tool's answer that stay
// partial until references resolve.
var toolPendingSections = map[string][]string{
	"batch_symbols":       {"callers", "callees"},
	"get_editing_context": {"callers", "callees", "dependents"},
	"get_file_summary":    {"edges", "dependents"},
	"graph_stats":         {"edges"},
}

// toolGraphNeed returns a tool's class and whether the table has a row for
// it. A missing row reads as edge.
func toolGraphNeed(name string) (graphNeed, bool) {
	need, known := toolGraphNeeds[name]
	return need, known
}
