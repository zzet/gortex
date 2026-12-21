package indexer

import "github.com/zzet/gortex/internal/graph"

// sentinelNode is one generation-zero row belonging to a repository, the
// smallest thing a pinned reader can lose when a public untrack purges payload
// out from under it.
func sentinelNode(prefix, name string) *graph.Node {
	return &graph.Node{
		ID:         prefix + "/" + name + ".go::" + name,
		Name:       name,
		Kind:       graph.KindFunction,
		FilePath:   prefix + "/" + name + ".go",
		RepoPrefix: prefix,
	}
}
