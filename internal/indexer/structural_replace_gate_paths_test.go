//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestStructuralReplaceGateIsPerFile(t *testing.T) {
	var g structuralReplaceGate
	start, open, wake := g.openFor([]string{"a.go"})
	require.False(t, open)
	require.Nil(t, wake)

	endA := g.begin("a.go")
	_, open, _ = g.openFor([]string{"b.go"})
	require.False(t, open, "a window over a.go leaves b.go readable")
	_, open, wake = g.openFor([]string{"b.go", "a.go"})
	require.True(t, open)
	require.NotNil(t, wake)
	require.True(t, g.touchedSince(start, []string{"a.go"}))
	require.False(t, g.touchedSince(start, []string{"b.go"}), "a.go's window did not touch b.go")

	endA()
	select {
	case <-wake:
	default:
		t.Fatal("ending a window wakes its readers")
	}
	endA() // idempotent
	seq, open, _ := g.openFor([]string{"a.go"})
	require.False(t, open)
	require.Zero(t, g.inFlight)

	endAll := g.begin()
	_, open, _ = g.openFor([]string{"b.go"})
	require.True(t, open, "a window with no paths covers every file")
	endAll()
	require.True(t, g.touchedSince(seq, []string{"b.go"}))

	// A read spanning more events than the ring holds is answered true.
	seq, _, _ = g.openFor(nil)
	for range replaceEventRing {
		g.begin("c.go")()
	}
	require.True(t, g.touchedSince(seq, []string{"z.go"}), "past the ring, the answer is conservative")
	seq, _, _ = g.openFor(nil)
	g.begin("c.go")()
	require.False(t, g.touchedSince(seq, []string{"z.go"}))

	// safe_delete's whole-indexer view is unchanged.
	end := g.begin("d.go")
	_, idle := g.state()
	require.NotNil(t, idle)
	end()
	_, idle = g.state()
	require.Nil(t, idle)
}

func TestBaseReplaceScopeExcludesOnlyProvenDisjointWindows(t *testing.T) {
	owner := &Indexer{repoPrefix: "repo"}
	sibling := &Indexer{repoPrefix: "repo-two"}
	third := &Indexer{repoPrefix: "third"}
	mi := &MultiIndexer{indexers: map[string]*Indexer{"repo": owner, "repo-two": sibling, "third": third}}
	scope := mi.BaseReplaceScope("repo", []*Indexer{owner, sibling, third})
	for _, tc := range []struct {
		name  string
		paths []string
		block bool
	}{
		{"sibling only", []string{"repo-two/f.go"}, false},
		{"other endpoint", []string{"repo-two/f.go", "third/g.go"}, false},
		{"base endpoint", []string{"repo-two/f.go", "repo/g.go"}, true},
		{"no owner", []string{"repo-two/f.go", "g.go"}, true},
		{"unknown prefix", []string{"unknown/g.go"}, true},
		{"global", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, _ := scope.StructuralState(sibling)
			end := sibling.structuralReplace.begin(tc.paths...)
			_, wake := scope.StructuralState(sibling)
			require.Equal(t, tc.block, wake != nil, "open window")
			end()
			require.Equal(t, tc.block, scope.StructuralTouchedSince(sibling, start), "completed window")
		})
	}

	start, _ := scope.StructuralState(sibling)
	for range replaceEventRing {
		sibling.structuralReplace.begin("repo-two/f.go")()
	}
	require.True(t, scope.StructuralTouchedSince(sibling, start), "lost history cannot prove disjointness")

	replacement := &Indexer{repoPrefix: "repo-two"}
	mi.indexers["repo-two"] = replacement
	replacement.structuralReplace.begin("repo-two/h.go")()
	require.False(t, scope.InstalledIndexerTouched())
	replacement.structuralReplace.begin("repo-two/h.go", "repo/g.go")()
	require.True(t, scope.InstalledIndexerTouched(), "the new indexer already touched a base endpoint")
}

func TestBaseReindexEpochIncludesUnknownAndGlobalRebuilds(t *testing.T) {
	mi := &MultiIndexer{}
	scope := mi.BaseReplaceScope("repo", []*Indexer{{repoPrefix: "repo"}, {repoPrefix: "sibling"}})
	start, _ := mi.BaseReindexState(scope)
	end := mi.repositoryReindex.begin("sibling")
	_, busy := mi.BaseReindexState(scope)
	require.False(t, busy)
	_, active := mi.RepositoryReindexState()
	require.Equal(t, []string{"sibling"}, active, "unscoped readers still see the rebuild")
	end()
	after, _ := mi.BaseReindexState(scope)
	require.Equal(t, start, after, "a completed sibling rebuild cannot void the read")

	for _, prefix := range []string{"", "unknown", "repo"} {
		before, _ := mi.BaseReindexState(scope)
		end := mi.repositoryReindex.begin(prefix)
		_, busy := mi.BaseReindexState(scope)
		require.True(t, busy, "open rebuild of %q", prefix)
		end()
		after, busy := mi.BaseReindexState(scope)
		require.False(t, busy)
		require.NotEqual(t, before, after, "completed rebuild of %q", prefix)
	}
}

func TestOutgoingEndpointFilesNameCallees(t *testing.T) {
	out := map[string][]*graph.Edge{
		"caller.go::Remote": {
			{From: "caller.go::Remote", To: "main.go::Target", Kind: graph.EdgeCalls},
			{From: "caller.go::Remote", To: "stub-target", Kind: graph.EdgeCalls},
			nil,
		},
	}
	files := outgoingEndpointFiles(out, map[string]*graph.Node{"stub-target": {ID: "stub-target", FilePath: "lib.go"}})
	require.ElementsMatch(t, []string{"main.go", "lib.go"}, files)
	require.Empty(t, outgoingEndpointFiles(nil, nil))
}
