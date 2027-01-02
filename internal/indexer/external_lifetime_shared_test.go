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

func externalPackageTree() map[string]string {
	return map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n",
		"a/a.go":     "package a\n\nimport \"example.com/m/b\"\n\nfunc Run() int { return b.Missing() }\n\nfunc Again() int { return b.Later() }\n",
		"a/log.go":   "package a\n\nimport \"example.com/dep/z\"\n\nfunc Log() { z.Info(z.Name()) }\n",
		"b/b.go":     "package b\n\nfunc There() int { return 1 }\n",
		"c/c.go":     "package c\n\nimport \"example.com/dep/y\"\n\nfunc Open() { y.Open() }\n",
		"web/app.py": "import numpy\n\n\ndef run():\n    return numpy.zeros(3)\n",
	}
}

// externalPackageSteps change one file each, and with it which packages
// outside the index are still called. No content deletes the file.
var externalPackageSteps = []struct{ name, file, content string }{
	{"declare the missing functions", "b/missing.go", "package b\n\nfunc Missing() int { return 2 }\n\nfunc Later() int { return 3 }\n"},
	{"drop the last call", "a/log.go", "package a\n\nimport _ \"example.com/dep/z\"\n\nfunc Log() {}\n"},
	{"delete the last caller", "c/c.go", ""},
	{"drop the last call in Python", "web/app.py", "import numpy\n\n\ndef run():\n    return 1\n"},
	{"call it again", "a/log.go", "package a\n\nimport \"example.com/dep/z\"\n\nfunc Log() { z.Info(z.Name()) }\n"},
	{"remove the functions", "b/missing.go", ""},
}

func externalPackageRequireFresh(t *testing.T, step string, got, clean graph.Reader) {
	t.Helper()
	externalLifetimeRows(t, step+": nodes", builderRenderNodes(got.AllNodes()), builderRenderNodes(clean.AllNodes()))
	externalLifetimeRows(t, step+": edges", builderRenderEdges(got.AllEdges()), builderRenderEdges(clean.AllEdges()))
}
