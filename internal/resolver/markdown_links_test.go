package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

func TestMarkdownLinkTargetStaysInCallerRepo(t *testing.T) {
	nodes := map[string]*graph.Node{
		"repo/docs/b.md":   {ID: "repo/docs/b.md", Kind: graph.KindFile, RepoPrefix: "repo"},
		"repo/docs":        {ID: "repo/docs", Kind: graph.KindPackage, RepoPrefix: "repo"},
		"other/README.md":  {ID: "other/README.md", Kind: graph.KindFile, RepoPrefix: "other"},
		"docs/b.md":        {ID: "docs/b.md", Kind: graph.KindFile},
		"repo/nested/c.md": {ID: "repo/nested/c.md", Kind: graph.KindFile, RepoPrefix: "repo/nested"},
	}
	getNode := func(id string) *graph.Node { return nodes[id] }
	marked := &graph.Edge{Meta: map[string]any{graph.MarkdownPathLinkMeta: true}}

	for _, tc := range []struct {
		name, caller, repo, target, want string
		edge                             *graph.Edge
	}{
		{"same folder", "repo/docs/a.md", "repo", "b.md", "repo/docs/b.md", marked},
		{"dot segments", "repo/docs/x/a.md", "repo", "./../b.md", "repo/docs/b.md", marked},
		{"no prefix", "docs/a.md", "", "b.md", "docs/b.md", marked},
		{"wiki or frontmatter edge", "repo/docs/a.md", "repo", "b.md", "", &graph.Edge{}},
		{"absolute path", "repo/a.md", "repo", "/docs/b.md", "", marked},
		{"not a file node", "repo/a.md", "repo", "docs", "", marked},
		{"escapes into another repo", "repo/docs/a.md", "repo", "../../other/README.md", "", marked},
		{"escapes above the root", "docs/a.md", "", "../../docs/b.md", "", marked},
		{"file of a nested repo", "repo/a.md", "repo", "nested/c.md", "", marked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, markdownLinkTarget(getNode, tc.edge, tc.caller, tc.repo, tc.target))
		})
	}
}
