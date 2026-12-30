package artifacts

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type allNodesCountingStore struct {
	graph.Store
	allNodesCalls int
}

func (s *allNodesCountingStore) AllNodes() []*graph.Node {
	s.allNodesCalls++
	return s.Store.AllNodes()
}

func TestSymbolNameIndexStreamsExactKindsWithoutAllNodes(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repoA/a.go::SharedName", Kind: graph.KindFunction, Name: "SharedName", RepoPrefix: "repoA"},
		{ID: "repoB/z.go::SharedName", Kind: graph.KindMethod, Name: "SharedName", RepoPrefix: "repoB"},
		{ID: "repoA/t.go::UsefulType", Kind: graph.KindType, Name: "UsefulType", RepoPrefix: "repoA"},
		{ID: "repoB/i.go::UsefulIface", Kind: graph.KindInterface, Name: "UsefulIface", RepoPrefix: "repoB"},
		{ID: "repoA/f.go::SharedName", Kind: graph.KindField, Name: "SharedName", RepoPrefix: "repoA"},
		{ID: "repoA/a.go::abc", Kind: graph.KindFunction, Name: "abc", RepoPrefix: "repoA"},
	}, nil)

	wantGlobal := SymbolNameIndex(g, "")
	counting := &allNodesCountingStore{Store: g}
	gotGlobal := SymbolNameIndex(counting, "")
	require.Equal(t, wantGlobal, gotGlobal, "constant-query fallback must match the native projection")
	require.Zero(t, counting.allNodesCalls)
	idsOf := func(infos []SymbolInfo) []string {
		ids := make([]string, 0, len(infos))
		for _, info := range infos {
			ids = append(ids, info.ID)
		}
		return ids
	}
	require.Equal(t, []string{
		"repoA/a.go::SharedName",
		"repoB/z.go::SharedName",
	}, idsOf(gotGlobal["SharedName"]), "same-name declarations are deterministically ID-sorted")
	require.NotContains(t, gotGlobal, "abc", "short names retain the scanner floor")

	gotRepoA := SymbolNameIndex(counting, "repoA")
	require.Zero(t, counting.allNodesCalls)
	require.Equal(t, []string{"repoA/a.go::SharedName"}, idsOf(gotRepoA["SharedName"]))
	require.Equal(t, []string{"repoA/t.go::UsefulType"}, idsOf(gotRepoA["UsefulType"]))
	require.NotContains(t, gotRepoA, "UsefulIface")
}

func TestSymbolInfosForNames_ScopeKindsAndOwner(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repoA/pkg/a.go::Process", Kind: graph.KindFunction, Name: "Process", FilePath: "repoA/pkg/a.go", RepoPrefix: "repoA"},
		{ID: "repoB/pkg/b.go::Worker.Process", Kind: graph.KindMethod, Name: "Process", QualName: "Worker.Process", FilePath: "repoB/pkg/b.go", RepoPrefix: "repoB"},
		{ID: "repoA/pkg/c.go::HiddenField", Kind: graph.KindField, Name: "Process", FilePath: "repoA/pkg/c.go", RepoPrefix: "repoA"},
		{ID: "repoC/pkg/d.go::Foreign.Process", Kind: graph.KindMethod, Name: "Process", QualName: "Foreign.Process", FilePath: "repoC/pkg/d.go", RepoPrefix: "repoC"},
	}, nil)

	idsOf := func(infos []SymbolInfo) []string {
		ids := make([]string, 0, len(infos))
		for _, info := range infos {
			ids = append(ids, info.ID)
		}
		return ids
	}

	workspace := SymbolInfosForNames(g, []string{"Process"}, []string{"repoA", "repoB"})
	require.Equal(t, []string{"repoA/pkg/a.go::Process", "repoB/pkg/b.go::Worker.Process"},
		idsOf(workspace["Process"]),
		"scope keeps workspace mates, drops foreign repos and non-symbol kinds, sorted by ID")
	require.Equal(t, "Worker", workspace["Process"][1].Owner)
	require.Equal(t, "repoB/pkg/b.go", workspace["Process"][1].FilePath)

	wildcard := SymbolInfosForNames(g, []string{"Process"}, nil)
	require.Len(t, wildcard["Process"], 3, "empty scope unions every repo (field kind still filtered)")
}
