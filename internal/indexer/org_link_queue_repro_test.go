//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOrgRelativeFileLinkResolves(t *testing.T) {
	for _, tc := range []struct {
		name  string
		links string
	}{
		{"explicit relative link", "[[file:../notes/plan.org][plan]]"},
		{"explicit file after fuzzy link", "[[../notes/plan.org]]\n[[file:../notes/plan.org][plan]]"},
		{"fuzzy link after explicit file", "[[file:../notes/plan.org][plan]]\n[[../notes/plan.org]]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, idx, _ := indexMarkdownFiles(t, "repo", map[string]string{
				"docs/index.org": "* Index\n" + tc.links + "\n",
				"notes/plan.org": "* Plan\n",
			})
			source, target := idx.prefixPath("docs/index.org"), idx.prefixPath("notes/plan.org")
			require.NotNil(t, store.GetNode(source))
			require.NotNil(t, store.GetNode(target))
			assert.Equal(t, map[string]bool{target: true}, markdownImportTargets(store, source))
		})
	}
}
