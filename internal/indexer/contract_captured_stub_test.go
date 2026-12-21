//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestContractCapturedCoreRoutesRepositoryStubs(t *testing.T) {
	for _, kind := range []string{graph.StubKindStdlib, graph.StubKindBuiltin, graph.StubKindExternalCall, graph.StubKindModule} {
		t.Run(kind, func(t *testing.T) {
			selected := graph.New()
			handler := &graph.Node{ID: "repo/routes.go::handle", Name: "handle", Kind: graph.KindFunction, FilePath: "repo/routes.go", RepoPrefix: "repo"}
			stub := &graph.Node{ID: graph.StubID("repo", kind, "net/http::HandlerFunc"), Name: "HandlerFunc", Kind: graph.KindFunction, RepoPrefix: "repo"}
			selected.AddBatch([]*graph.Node{handler, stub}, nil)
			core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{"repo": selected}}

			// A handler hydration batch may mix file-based IDs with resolver stubs.
			// One valid stub must not discard every ordinary handler in the batch.
			rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{handler.ID, stub.ID})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.Equal(t, handler.ID, rows[handler.ID].ID)
			require.Equal(t, stub.ID, rows[stub.ID].ID)
		})
	}
}

func TestContractCapturedCoreStubScopeRemainsSelected(t *testing.T) {
	primary := graph.New()
	missing := graph.StubID("repo", graph.StubKindStdlib, "net/http::HandlerFunc")
	primary.AddNode(&graph.Node{ID: missing, Name: "HandlerFunc", Kind: graph.KindFunction, RepoPrefix: "repo"})
	core := &contractCapturedCore{Reader: primary, readers: map[string]graph.Reader{"repo": graph.New()}}
	rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{missing})
	require.NoError(t, err)
	require.Empty(t, rows, "a selected-reader negative must never substitute the primary")

	for _, id := range []string{
		"outside::stdlib::net/http::HandlerFunc", "repo::arbitrary::secret",
		"repo2::stdlib::x", "stdlib::net/http::HandlerFunc", "repo-other/file.go::handle",
	} {
		_, err := graph.ContractSourceNodesContext(t.Context(), core, []string{id})
		require.Error(t, err, id)
	}
}

func TestContractCapturedCoreStubKeepsLegacyFallback(t *testing.T) {
	legacy := graph.New()
	stub := &graph.Node{ID: graph.StubID("", graph.StubKindStdlib, "net/http::HandlerFunc"), Name: "HandlerFunc", Kind: graph.KindFunction}
	legacy.AddNode(stub)
	core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{"": legacy, "repo": graph.New()}}
	rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{stub.ID})
	require.NoError(t, err)
	require.Equal(t, stub.ID, rows[stub.ID].ID)
}

func TestContractCapturedCoreStubChecksReturnedOwner(t *testing.T) {
	selected := graph.New()
	id := graph.StubID("repo", graph.StubKindStdlib, "net/http::HandlerFunc")
	selected.AddNode(&graph.Node{ID: id, Name: "HandlerFunc", Kind: graph.KindFunction, RepoPrefix: "outside"})
	core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{"repo": selected}}
	rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{id})
	require.ErrorIs(t, err, graph.ErrContractProjectionIncomplete)
	require.Empty(t, rows)
}

func TestContractCapturedCoreStubUsesLongestAdmittedPrefix(t *testing.T) {
	parent, child := graph.New(), graph.New()
	id := graph.StubID("repo/nested", graph.StubKindStdlib, "net/http::HandlerFunc")
	child.AddNode(&graph.Node{ID: id, Name: "HandlerFunc", Kind: graph.KindFunction, RepoPrefix: "repo/nested"})
	core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{"repo": parent, "repo/nested": child}}
	rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{id})
	require.NoError(t, err)
	require.NotNil(t, rows[id])
	require.Equal(t, "repo/nested", rows[id].RepoPrefix)
}

func TestContractCapturedCoreKindNamedRepository(t *testing.T) {
	for _, repo := range []string{graph.StubKindStdlib, graph.StubKindBuiltin, graph.StubKindExternalCall, graph.StubKindModule} {
		t.Run(repo, func(t *testing.T) {
			selected, legacy := graph.New(), graph.New()
			core := &contractCapturedCore{Reader: graph.New(), readers: map[string]graph.Reader{repo: selected}}
			_, err := graph.ContractSourceNodesContext(t.Context(), core, []string{repo + "::arbitrary::secret"})
			require.Error(t, err)
			id := graph.StubID(repo, graph.StubKindBuiltin, "go::len")
			selected.AddNode(&graph.Node{ID: id, Name: "len", Kind: graph.KindFunction, RepoPrefix: repo})
			rows, err := graph.ContractSourceNodesContext(t.Context(), core, []string{id})
			require.NoError(t, err)
			require.NotNil(t, rows[id])
			require.Equal(t, repo, rows[id].RepoPrefix)

			legacyID := graph.StubID("", repo, "net/http::HandlerFunc")
			legacy.AddNode(&graph.Node{ID: legacyID, Name: "HandlerFunc", Kind: graph.KindFunction})
			core.readers[""] = legacy
			rows, err = graph.ContractSourceNodesContext(t.Context(), core, []string{legacyID})
			require.NoError(t, err)
			require.NotNil(t, rows[legacyID])
			require.Empty(t, rows[legacyID].RepoPrefix)

			// This same ID can encode a legacy or repository-owned stub.
			legacy.AddNode(&graph.Node{ID: id, Name: "len", Kind: graph.KindFunction})
			_, err = graph.ContractSourceNodesContext(t.Context(), core, []string{id})
			require.ErrorContains(t, err, "ambiguous legacy and repository stub")
		})
	}
}
