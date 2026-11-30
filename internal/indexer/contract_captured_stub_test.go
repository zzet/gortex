package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestContractCapturedCoreRoutesAdmittedRepositoryStubs(t *testing.T) {
	selected := graph.New()
	handler := &graph.Node{ID: "repo/routes.go::handle", Name: "handle", Kind: graph.KindFunction, FilePath: "repo/routes.go", RepoPrefix: "repo"}
	stub := &graph.Node{ID: graph.StubID("repo", graph.StubKindStdlib, "net/http::HandlerFunc"), Name: "HandlerFunc", Kind: graph.KindType, RepoPrefix: "repo"}
	selected.AddBatch([]*graph.Node{handler, stub}, nil)
	core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{"repo": selected}}
	rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{handler.ID, stub.ID})
	require.NoError(t, err)
	require.Equal(t, handler.ID, rows[handler.ID].ID)
	require.Equal(t, stub.ID, rows[stub.ID].ID)
}

func TestContractCapturedCoreRejectsForeignAndUnknownStubNamespaces(t *testing.T) {
	selected := graph.New()
	core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{"repo": selected}}
	for _, id := range []string{"outside::stdlib::net/http::HandlerFunc", "repo::arbitrary::secret", "repo2::stdlib::x", "stdlib::net/http::HandlerFunc", "repo-other/file.go::handle"} {
		_, err := graph.ContractSourceNodesContext(t.Context(), core, []string{id})
		require.Error(t, err, id)
	}
	missing := graph.StubID("repo", graph.StubKindBuiltin, "missing")
	rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{missing})
	require.NoError(t, err)
	require.Empty(t, rows, "a missing selected stub must not substitute a primary")
}
