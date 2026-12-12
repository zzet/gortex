package hooks

import (
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/toolref"
)

// Graph tools default to the view selected by the session CWD. A redirect can
// name the target checkout explicitly when its view needs to be selected.

// worktreeRemedyRoot names linked targets outside the session's checkout and
// worktrees admitted by the tracked-family fallback. An empty target means
// the call searches its cwd.
func (lookup *hookRepoLookup) worktreeRemedyRoot(cwd, target string) string {
	if strings.TrimSpace(target) == "" {
		target = cwd
	}
	abs, ok := hookAbsScopePath(target, cwd)
	if !ok {
		return ""
	}
	return lookup.worktreeViewForPath(cwd, abs)
}

func (lookup *hookRepoLookup) worktreeViewForPath(cwd, abs string) string {
	checkout := lookup.linkedCheckout(abs)
	if checkout.commonDir == "" {
		return ""
	}
	if cwdAbs, ok := hookAbsScopePath(cwd, ""); ok && pathkey.CanonicalHasPathPrefix(cwdAbs, checkout.root) {
		// Embedded and directly configured worktrees keep the existing
		// same-checkout remedy. Family fallback admissions name the view
		// explicitly because the MCP session may have started elsewhere.
		repo, root := lookup.resolve(abs)
		if root == "" || repo.Path == root {
			return ""
		}
	}
	return checkout.root
}

// worktreeViewSelector is the explicit view selection for an automatic
// worktree overlay, in the shape the `view` parameter documents.
func worktreeViewSelector(root string) string {
	return fmt.Sprintf("view:{kind:\"worktree\",path:%q}", root)
}

// worktreeViewNote explains why the target needs an explicit view and how to
// tell whether that view was actually served.
func worktreeViewNote(root string, view *daemon.ProbeView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  The target is in the linked worktree %s. Pass `%s` on each graph call to select its view.\n", hookLabel(root), worktreeViewSelector(root))
	if view != nil && !view.Exact {
		reason := view.FallbackReason
		if reason == "" {
			reason = "fallback"
		}
		fmt.Fprintf(&b, "  The worktree's own view is not being served right now (%s): responses will carry `exact:false`. Pass `require_exact:true` to refuse substitute content.\n", reason)
	} else {
		b.WriteString("  A response with freshness `exact:false` means the worktree's view was not served.\n")
	}
	return b.String()
}

// withWorktreeView adds the explicit selector to an existing remedy.
func withWorktreeView(result enrichResult, root string) enrichResult {
	if root == "" || (result.reason == "" && result.context == "") {
		return result
	}
	note := "\n" + worktreeViewNote(root, nil)
	if result.reason != "" {
		result.reason += note
	}
	if result.context != "" {
		result.context += note
	}
	return result
}

// worktreeReadDeny is the Read deny for an indexed file in a linked
// worktree: the same redirect, with every call carrying the view selector.
func worktreeReadDeny(filePath, root string, st fileIndexStatus) string {
	sel := worktreeViewSelector(root)
	var b strings.Builder
	fmt.Fprintf(&b, "[Gortex] BLOCKED: Read of %s (%d symbols indexed). Call `explore` first, then use `read` instead — both with the worktree's view:\n", hookLabel(filePath), st.Count)
	b.WriteString(worktreeViewNote(root, st.View))
	fmt.Fprintf(&b, "  - `read(target:{symbol:\"<id>\"}, %s)` — one symbol\n", sel)
	fmt.Fprintf(&b, "  - `read(target:{symbols:[\"<id>\"]}, %s)` — several symbols\n", sel)
	fmt.Fprintf(&b, "  - `read(operation:\"editing_context\", target:{file:\"<path>\"}, %s)` — full editing context\n", sel)
	b.WriteString(gcxTip)
	b.WriteString(toolref.MCPRequiredLine())
	return b.String()
}

// worktreeReadAdvisory replaces the "use explore first" advisory for a file in
// a linked worktree that its view does not hold yet — typically a
// branch-new file, or a worktree whose view is still being built. The native
// Read proceeds; the advice is what to do once the view answers.
func worktreeReadAdvisory(filePath, root string, st fileIndexStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Gortex] %s is not in the graph yet; this Read proceeds.\n", hookLabel(filePath))
	b.WriteString(worktreeViewNote(root, st.View))
	fmt.Fprintf(&b, "  - once indexed: `read(operation:\"summary\", target:{file:\"<path>\"}, %s)`\n", worktreeViewSelector(root))
	b.WriteString(toolref.MCPRequiredLine())
	return b.String()
}

// worktreeSearchDeny is formatTrackedSearchDeny for a search scoped into a
// linked worktree: the indexed search surface, with the view selector.
func worktreeSearchDeny(tool, query, root string) string {
	sel := worktreeViewSelector(root)
	var b strings.Builder
	fmt.Fprintf(&b, "[Gortex] BLOCKED: %s `%s` targets indexed source. Use the indexed search surface instead, with the worktree's view:\n", tool, hookLabel(query))
	b.WriteString(worktreeViewNote(root, nil))
	fmt.Fprintf(&b, "  - `search(operation:\"text\", query:\"<literal>\", %s)` — literal or regex-related source lookup\n", sel)
	fmt.Fprintf(&b, "  - `search(operation:\"symbols\", query:\"<name>\", %s)` — symbol lookup\n", sel)
	b.WriteString(gcxTip)
	b.WriteString(toolref.MCPRequiredLine())
	return b.String()
}
