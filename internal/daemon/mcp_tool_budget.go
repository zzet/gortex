package daemon

import (
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// MCPToolBudget is the time-budget class of an effective tool call. It is
// independent of the admission lane (MCPDispatchClass): a long call can be
// mutating or slow, and it only changes how long the call may run and whether
// it may hold the mutation reserve.
type MCPToolBudget uint8

const (
	// MCPToolBudgetDefault keeps the per-request bound every tool had before
	// budget classes existed (DefaultMCPToolCallTimeout on the daemon socket,
	// the tool firewall's own bound elsewhere).
	MCPToolBudgetDefault MCPToolBudget = iota
	// MCPToolBudgetLong is for index, whole-graph, LLM and checkout-admin
	// tools whose honest run time can exceed a minute.
	MCPToolBudgetLong
)

func (b MCPToolBudget) String() string {
	if b == MCPToolBudgetLong {
		return "long"
	}
	return "default"
}

// MCPLongToolCallTimeoutEnv overrides DefaultMCPLongToolCallTimeout with any
// Go duration. "0" / "off" removes the bound for long calls, an operator
// choice for slow machines. The daemon reads it from its own environment, so
// it applies to the daemon socket and to the tool firewall alike.
const MCPLongToolCallTimeoutEnv = "GORTEX_MCP_LONG_TOOL_TIMEOUT"

// DefaultMCPLongToolCallTimeout bounds one long-class call. It is far above
// the default per-request bound and below the idle timeouts of common hosts.
const DefaultMCPLongToolCallTimeout = 15 * time.Minute

// MCPLongToolCallTimeout resolves the long-class budget from the environment.
// Zero means unbounded.
func MCPLongToolCallTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(MCPLongToolCallTimeoutEnv))
	if raw == "" {
		return DefaultMCPLongToolCallTimeout
	}
	switch strings.ToLower(raw) {
	case "0", "off", "false", "none":
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultMCPLongToolCallTimeout
	}
	return d
}

// MCPToolCallBudget returns the bound for a call of the given class, given
// the bound default-class calls get. A non-positive result means unbounded.
// An unbounded default stays unbounded for every class, and a long bound is
// never shorter than the default one.
func MCPToolCallBudget(budget MCPToolBudget, fallback time.Duration) time.Duration {
	if budget != MCPToolBudgetLong || fallback <= 0 {
		return fallback
	}
	long := MCPLongToolCallTimeout()
	if long <= 0 {
		return 0
	}
	return max(long, fallback)
}

// longBudgetTools are the canonical tools whose every call is long.
//
// track_repository is not one of them. Its first index already goes on after
// the call, which answers "accepted" shortly before its deadline. The long
// bound would hold that answer back until a host with a one-minute limit has
// given up on the call.
var longBudgetTools = map[string]struct{}{
	// Index and enrichment.
	"index_repository":   {},
	"reindex_repository": {},
	"enrich_churn":       {},
	"enrich_releases":    {},
	// Checkout administration.
	"reconcile_checkouts":  {},
	"set_primary_checkout": {},
	"untrack_repository":   {},
	// Whole-graph generation and scans.
	"generate_wiki":   {},
	"generate_docs":   {},
	"export_graph":    {},
	"find_clones":     {},
	"run_inspections": {},
	"audit_health":    {},
	// LLM loops.
	"ask":             {},
	"critique_review": {},
}

// longBudgetAnalyzeKinds are the analyze kinds that scan or materialize the
// whole graph. Every kind the analyze admission gate treats as expensive is
// here (a test pins that), plus the rule-pack scanners.
var longBudgetAnalyzeKinds = map[string]struct{}{
	"bottlenecks": {},
	"clusters":    {},
	"components":  {},
	"cycles":      {},
	"dead_code":   {},
	"hotspots":    {},
	"kcore":       {},
	"louvain":     {},
	"pagerank":    {},
	"scc":         {},
	"wcc":         {},

	"connectivity_health":         {},
	"constructors_missing_fields": {},
	"doc_staleness":               {},
	"drupal_hooks":                {},
	"edge_audit":                  {},
	"external_calls":              {},
	"role":                        {},
	"swiftui_views":               {},
	"uikit_classes":               {},

	"sast":         {},
	"hygiene":      {},
	"review":       {},
	"domain":       {},
	"health_score": {},
}

// LongBudgetTools lists the tools whose every call is long, for catalogue
// tests and documentation.
func LongBudgetTools() []string {
	out := make([]string, 0, len(longBudgetTools))
	for name := range longBudgetTools {
		out = append(out, name)
	}
	return out
}

// IsLongBudgetAnalyzeKind reports whether an analyze kind is long.
func IsLongBudgetAnalyzeKind(kind string) bool {
	_, long := longBudgetAnalyzeKinds[strings.ToLower(strings.TrimSpace(kind))]
	return long
}

// ToolBudget classifies a canonical (non-facade) tool call. Arguments decide
// the class only for tools whose cost depends on them: the analyze kind, the
// deep assist pass of search_symbols, and the LLM phase of review and triage.
func ToolBudget(name string, arguments map[string]any) MCPToolBudget {
	if _, long := longBudgetTools[name]; long {
		return MCPToolBudgetLong
	}
	switch name {
	case "analyze":
		if kind, _ := arguments["kind"].(string); IsLongBudgetAnalyzeKind(kind) {
			return MCPToolBudgetLong
		}
	case "search_symbols":
		if assist, _ := arguments["assist"].(string); strings.EqualFold(strings.TrimSpace(assist), "deep") {
			return MCPToolBudgetLong
		}
	case "review", "review_pack", "triage_prs":
		if budgetBoolArgument(arguments["use_llm"]) {
			return MCPToolBudgetLong
		}
	}
	return MCPToolBudgetDefault
}

func budgetBoolArgument(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

// MCPToolBudgetClassifier lowers a tools/call (including facade calls) to its
// budget class without running it. A dispatcher that does not implement it
// gets ToolBudget on the wire name.
type MCPToolBudgetClassifier interface {
	ToolBudget(name string, arguments map[string]any) MCPToolBudget
}

func classifyMCPToolBudget(classifier any, name string, arguments map[string]any) MCPToolBudget {
	if c, ok := classifier.(MCPToolBudgetClassifier); ok && c != nil {
		return c.ToolBudget(name, arguments)
	}
	return ToolBudget(name, arguments)
}

// Outcome labels shared by the daemon and the tool firewall.
const (
	MCPToolOutcomeOK        = "ok"
	MCPToolOutcomeError     = "error"
	MCPToolOutcomeTimeout   = "timeout"
	MCPToolOutcomeAbandoned = "abandoned"
	MCPToolOutcomeRefused   = "refused"
)

// MCPToolOutcome is one tools/call the daemon ended before any tool handler
// saw it: an admission refusal, or a request lifetime that ran out or was
// cancelled before dispatch started. Calls that reach the tool firewall are
// recorded there instead, so a call is never recorded twice.
type MCPToolOutcome struct {
	Tool    string
	Outcome string
	Elapsed time.Duration
	Budget  MCPToolBudget
	Limit   time.Duration
	Session string
}

var mcpToolOutcomeSink atomic.Pointer[func(MCPToolOutcome)]

// SetMCPToolOutcomeSink installs the process-wide recorder for calls the
// daemon ends itself. nil removes it.
func SetMCPToolOutcomeSink(sink func(MCPToolOutcome)) {
	if sink == nil {
		mcpToolOutcomeSink.Store(nil)
		return
	}
	mcpToolOutcomeSink.Store(&sink)
}

func reportMCPToolOutcome(outcome MCPToolOutcome) {
	if outcome.Tool == "" {
		return
	}
	if sink := mcpToolOutcomeSink.Load(); sink != nil {
		(*sink)(outcome)
	}
}
