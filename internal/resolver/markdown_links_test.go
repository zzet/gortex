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
	for _, tc := range []struct {
		name, caller, repo, target, want string
	}{
		{"same folder", "repo/docs/a.md", "repo", "b.md", "repo/docs/b.md"},
		{"dot segments", "repo/docs/x/a.md", "repo", "./../b.md", "repo/docs/b.md"},
		{"no prefix", "docs/a.md", "", "b.md", "docs/b.md"},
		{"absolute path", "repo/a.md", "repo", "/docs/b.md", ""},
		{"not a file node", "repo/a.md", "repo", "docs", ""},
		{"escapes into another repo", "repo/docs/a.md", "repo", "../../other/README.md", ""},
		{"escapes above the root", "docs/a.md", "", "../../docs/b.md", ""},
		{"file of a nested repo", "repo/a.md", "repo", "nested/c.md", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, relativeFileLinkTarget(getNode, tc.caller, tc.repo, tc.target))
		})
	}
}
