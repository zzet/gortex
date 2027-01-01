package agentstest

import (
	"strings"

	"github.com/zzet/gortex/internal/toolref"
)

// BeforeTransientGuidance reconstructs the three shared policy lines present
// before #1030. Historical migration tests must compare genuinely old bytes
// against the frozen catalogs, rather than reinterpret today's text as shipped
// content. This helper never changes production ownership fingerprints.
//
// It also removes the later gortex-cli strict-read example (marked by its
// opening and closing sentences), which postdates the pre-worktree bodies:
// stripping it by marker keeps those frozen hashes matching genuinely
// pre-worktree bytes instead of blessing a new body/old-policy combination.
func BeforeTransientGuidance(body string) string {
	body = strings.Replace(body, toolref.TransportClause()+" "+toolref.DegradedModeLine(),
		"Native Gortex MCP is mandatory for this MCP-configured workflow. If its callable tools are missing, report a Gortex MCP integration failure and stop; do not start a daemon or switch to a CLI/shell fallback.", 1)
	body = strings.Replace(body, "- When Gortex can serve the step, do not substitute shell reads, file search, or Git plumbing.",
		"- Do not substitute shell reads, file search, or Git plumbing.", 1)
	body = strings.Replace(body, "- When Gortex can serve the step, use `change` before a mutation and again after it. Write only through `edit` or `refactor`.",
		"- Use `change` before a mutation and again after it. Write only through `edit` or `refactor`.", 1)
	body = strings.Replace(body, "gortex call change --arg operation=detect --arg source='{\"scope\":\"all\"}' --arg require_fresh=true --arg freshness_scope=relations --arg 'wait_deadline=<RFC3339>'", "gortex call change --arg operation=detect --arg source='{\"scope\":\"all\"}'", 1)
	const startMarker = "Strict dedicated read (supported operations only"
	const endMarker = "prints the full view/freshness rules.\n\n"
	if start := strings.Index(body, startMarker); start >= 0 {
		if end := strings.Index(body[start:], endMarker); end >= 0 {
			body = body[:start] + body[start+end+len(endMarker):]
		}
	}
	return body
}
