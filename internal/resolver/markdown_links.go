package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// markdownLinkTarget returns the same-repository file a relative Markdown path link names, or "".
func markdownLinkTarget(getNode func(string) *graph.Node, e *graph.Edge, callerFile, callerRepo, target string) string {
	if marked, _ := e.Meta[graph.MarkdownPathLinkMeta].(bool); !marked || strings.HasPrefix(target, "/") {
		return ""
	}
	rel := callerFile
	if callerRepo != "" {
		rel = strings.TrimPrefix(rel, callerRepo+"/")
	}
	dir := ""
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		dir = rel[:i]
	}
	joined := joinRelativePath(dir, target)
	if joined == "" {
		return ""
	}
	if callerRepo != "" {
		joined = callerRepo + "/" + joined
	}
	if n := getNode(joined); n != nil && n.Kind == graph.KindFile && n.RepoPrefix == callerRepo {
		return n.ID
	}
	return ""
}
