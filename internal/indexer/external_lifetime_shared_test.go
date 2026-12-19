package indexer

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func externalLifetimeTree(call string) map[string]string {
	return map[string]string{
		"go.mod":  "module example.com/fixture\n\ngo 1.22\n",
		"util.go": "package fixture\n\nimport \"strings\"\n\nfunc NormalizeID(id string) string { return strings." + call + "(strings.TrimSpace(id)) }\n",
	}
}

func externalLifetimeIndexer(t *testing.T, store graph.Store) *Indexer {
	t.Helper()
	idx := newTestIndexer(store)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	return idx
}

func externalLifetimeRequireBase(t *testing.T, reader graph.Reader) {
	t.Helper()
	id := builderRepoPrefix + "::stdlib::strings::ToLower"
	require.NotNil(t, reader.GetNode(id), "fixture must create ToLower")
	require.True(t, slices.ContainsFunc(reader.GetOutEdges(id), func(e *graph.Edge) bool { return e.Kind == graph.EdgeMemberOf }), "fixture must create its membership")
}

func externalLifetimeCompare(t *testing.T, got, clean graph.Reader) {
	t.Helper()
	id := builderRepoPrefix + "::stdlib::strings::ToLower"
	require.Nil(t, clean.GetNode(id), "independent clean build must never create old symbol")
	for _, name := range []string{"ToUpper", "TrimSpace"} {
		require.NotNil(t, clean.GetNode(builderRepoPrefix+"::stdlib::strings::"+name))
		if got.GetNode(builderRepoPrefix+"::stdlib::strings::"+name) == nil {
			t.Errorf("current stdlib symbol %s missing", name)
		}
	}
	if got.GetNode(id) != nil {
		t.Errorf("stale ToLower node: %s", builderRenderNode(got.GetNode(id)))
	}
	externalLifetimeRows(t, "nodes", builderRenderNodes(got.AllNodes()), builderRenderNodes(clean.AllNodes()))
	externalLifetimeRows(t, "edges", builderRenderEdges(got.AllEdges()), builderRenderEdges(clean.AllEdges()))
}

// externalLifetimeRows diffs two sorted row multisets and prints every
// differing row.
func externalLifetimeRows(t *testing.T, kind string, got, want []string) {
	t.Helper()
	var extra, missing []string
	i, j := 0, 0
	for i < len(got) && j < len(want) {
		switch strings.Compare(got[i], want[j]) {
		case -1:
			extra = append(extra, got[i])
			i++
		case 1:
			missing = append(missing, want[j])
			j++
		default:
			i++
			j++
		}
	}
	extra = append(extra, got[i:]...)
	missing = append(missing, want[j:]...)
	if len(extra)+len(missing) > 0 {
		t.Errorf("%s differ from a clean index (incremental=%d clean=%d):\n extra:\n%s\n missing:\n%s", kind, len(got), len(want), strings.Join(extra, "\n"), strings.Join(missing, "\n"))
	}
}
