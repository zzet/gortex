package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// markdownLinkTarget returns the same-repository file a relative Markdown path link names, or "".
func markdownLinkTarget(getNode func(string) *graph.Node, callerFile, callerRepo, target string) string {
	if strings.HasPrefix(target, "/") {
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
