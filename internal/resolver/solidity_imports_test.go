package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSolidityImportAndCalleeResolution(t *testing.T) {
	g := graph.New()
	baseFile := &graph.Node{ID: "repo/contracts/access/AccessControl.sol", Kind: graph.KindFile, Name: "AccessControl.sol", FilePath: "repo/contracts/access/AccessControl.sol", RepoPrefix: "repo", Language: "solidity"}
	onlyRole := &graph.Node{ID: baseFile.ID + "::onlyRole", Kind: graph.KindMethod, Name: "onlyRole", FilePath: baseFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	decoyFile := &graph.Node{ID: "repo/contracts/a_mocks/FakeAccess.sol", Kind: graph.KindFile, Name: "FakeAccess.sol", FilePath: "repo/contracts/a_mocks/FakeAccess.sol", RepoPrefix: "repo", Language: "solidity"}
	decoyOnlyRole := &graph.Node{ID: decoyFile.ID + "::onlyRole", Kind: graph.KindMethod, Name: "onlyRole", FilePath: decoyFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	extFile := &graph.Node{ID: "repo/contracts/access/extensions/AccessControlEnumerable.sol", Kind: graph.KindFile, Name: "AccessControlEnumerable.sol", FilePath: "repo/contracts/access/extensions/AccessControlEnumerable.sol", RepoPrefix: "repo", Language: "solidity"}
	extFn := &graph.Node{ID: extFile.ID + "::revokeAll", Kind: graph.KindMethod, Name: "revokeAll", FilePath: extFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	govFile := &graph.Node{ID: "repo/contracts/governance/Governor.sol", Kind: graph.KindFile, Name: "Governor.sol", FilePath: "repo/contracts/governance/Governor.sol", RepoPrefix: "repo", Language: "solidity"}
	govFn := &graph.Node{ID: govFile.ID + "::execute", Kind: graph.KindMethod, Name: "execute", FilePath: govFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	unrelFile := &graph.Node{ID: "repo/contracts/other/Unrelated.sol", Kind: graph.KindFile, Name: "Unrelated.sol", FilePath: "repo/contracts/other/Unrelated.sol", RepoPrefix: "repo", Language: "solidity"}
	unrelFn := &graph.Node{ID: unrelFile.ID + "::run", Kind: graph.KindMethod, Name: "run", FilePath: unrelFile.FilePath, RepoPrefix: "repo", Language: "solidity"}

	g.AddBatch(
		[]*graph.Node{baseFile, onlyRole, decoyFile, decoyOnlyRole, extFile, extFn, govFile, govFn, unrelFile, unrelFn},
		[]*graph.Edge{
			{From: extFile.ID, To: "unresolved::import::../AccessControl.sol", Kind: graph.EdgeImports, FilePath: extFile.FilePath, Line: 3},
			{From: extFile.ID, To: "unresolved::import::@openzeppelin/external/Missing.sol", Kind: graph.EdgeImports, FilePath: extFile.FilePath, Line: 4},
			{From: extFn.ID, To: "unresolved::onlyRole", Kind: graph.EdgeCalls, FilePath: extFile.FilePath, Line: 7},
			// Repo-root style import (Foundry/Hardhat).
			{From: govFile.ID, To: "unresolved::import::contracts/access/extensions/AccessControlEnumerable.sol", Kind: graph.EdgeImports, FilePath: govFile.FilePath, Line: 3},
			{From: govFn.ID, To: "unresolved::onlyRole", Kind: graph.EdgeCalls, FilePath: govFile.FilePath, Line: 7},
			{From: unrelFn.ID, To: "unresolved::onlyRole", Kind: graph.EdgeCalls, FilePath: unrelFile.FilePath, Line: 5},
		},
	)

	New(g).ResolveAll()

	impTargets := map[string]string{}
	for _, e := range g.GetOutEdges(extFile.ID) {
		if e.Kind == graph.EdgeImports {
			impTargets[e.To] = string(e.Origin)
		}
	}
	require.Equal(t, map[string]string{
		baseFile.ID: "ast_resolved",
		"external::@openzeppelin/external/Missing.sol": "",
	}, impTargets)

	extCall := storedOutEdge(t, g, extFn.ID, graph.EdgeCalls)
	require.Equal(t, onlyRole.ID, extCall.To, "direct import beats unimported decoy")
	require.Equal(t, graph.OriginASTInferred, extCall.Origin)
	require.InDelta(t, 0.7, extCall.Confidence, 1e-9)

	govCall := storedOutEdge(t, g, govFn.ID, graph.EdgeCalls)
	require.Equal(t, onlyRole.ID, govCall.To, "transitive import beats unimported decoy")
	require.Equal(t, graph.OriginASTInferred, govCall.Origin)
	require.InDelta(t, 0.7, govCall.Confidence, 1e-9)

	require.Equal(t, "unresolved::onlyRole", storedOutEdge(t, g, unrelFn.ID, graph.EdgeCalls).To, "unimported caller stays unresolved")

	// CrossRepoResolver must not link the unimported Solidity caller either.
	NewCrossRepo(g).ResolveAll()
	require.Equal(t, "unresolved::onlyRole", storedOutEdge(t, g, unrelFn.ID, graph.EdgeCalls).To)
}

func TestSolidityStoredExternalImportAfterFileAdded(t *testing.T) {
	g := graph.New()
	extFile := &graph.Node{ID: "repo/contracts/access/extensions/AccessControlEnumerable.sol", Kind: graph.KindFile, Name: "AccessControlEnumerable.sol", FilePath: "repo/contracts/access/extensions/AccessControlEnumerable.sol", RepoPrefix: "repo", Language: "solidity"}
	extFn := &graph.Node{ID: extFile.ID + "::revokeAll", Kind: graph.KindMethod, Name: "revokeAll", FilePath: extFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	govFile := &graph.Node{ID: "repo/contracts/governance/Governor.sol", Kind: graph.KindFile, Name: "Governor.sol", FilePath: "repo/contracts/governance/Governor.sol", RepoPrefix: "repo", Language: "solidity"}
	govFn := &graph.Node{ID: govFile.ID + "::execute", Kind: graph.KindMethod, Name: "execute", FilePath: govFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	decoyFile := &graph.Node{ID: "repo/contracts/a_mocks/FakeAccess.sol", Kind: graph.KindFile, Name: "FakeAccess.sol", FilePath: "repo/contracts/a_mocks/FakeAccess.sol", RepoPrefix: "repo", Language: "solidity"}
	decoyOnlyRole := &graph.Node{ID: decoyFile.ID + "::onlyRole", Kind: graph.KindMethod, Name: "onlyRole", FilePath: decoyFile.FilePath, RepoPrefix: "repo", Language: "solidity"}

	// First index: AccessControl.sol is not in the graph yet, so extFile's
	// import is persisted as external::../AccessControl.sol and calls stay
	// unresolved (must not bind to the unimported decoy).
	g.AddBatch(
		[]*graph.Node{extFile, extFn, govFile, govFn, decoyFile, decoyOnlyRole},
		[]*graph.Edge{
			{From: extFile.ID, To: "unresolved::import::../AccessControl.sol", Kind: graph.EdgeImports, FilePath: extFile.FilePath, Line: 3},
			{From: extFn.ID, To: "unresolved::onlyRole", Kind: graph.EdgeCalls, FilePath: extFile.FilePath, Line: 7},
			{From: govFile.ID, To: "unresolved::import::../access/extensions/AccessControlEnumerable.sol", Kind: graph.EdgeImports, FilePath: govFile.FilePath, Line: 3},
			{From: govFn.ID, To: "unresolved::onlyRole", Kind: graph.EdgeCalls, FilePath: govFile.FilePath, Line: 7},
		},
	)
	New(g).ResolveAll()

	require.Equal(t, "external::../AccessControl.sol", storedOutEdge(t, g, extFile.ID, graph.EdgeImports).To)
	require.Equal(t, "unresolved::onlyRole", storedOutEdge(t, g, extFn.ID, graph.EdgeCalls).To)
	require.Equal(t, "unresolved::onlyRole", storedOutEdge(t, g, govFn.ID, graph.EdgeCalls).To)

	// Add AccessControl.sol afterwards without re-parsing extFile (so its
	// stored EdgeImports still points to external::../AccessControl.sol).
	baseFile := &graph.Node{ID: "repo/contracts/access/AccessControl.sol", Kind: graph.KindFile, Name: "AccessControl.sol", FilePath: "repo/contracts/access/AccessControl.sol", RepoPrefix: "repo", Language: "solidity"}
	onlyRole := &graph.Node{ID: baseFile.ID + "::onlyRole", Kind: graph.KindMethod, Name: "onlyRole", FilePath: baseFile.FilePath, RepoPrefix: "repo", Language: "solidity"}
	g.AddBatch([]*graph.Node{baseFile, onlyRole}, nil)

	New(g).ResolveAll()

	extCall := storedOutEdge(t, g, extFn.ID, graph.EdgeCalls)
	require.Equal(t, onlyRole.ID, extCall.To, "stored external:: import resolves once target file is added")
	require.Equal(t, graph.OriginASTInferred, extCall.Origin)

	govCall := storedOutEdge(t, g, govFn.ID, graph.EdgeCalls)
	require.Equal(t, onlyRole.ID, govCall.To, "transitive caller through stored external:: import resolves cleanly")
	require.Equal(t, graph.OriginASTInferred, govCall.Origin)
}
