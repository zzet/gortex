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

func TestSolidityRemappingsParseAndApply(t *testing.T) {
	rules := ParseSolidityRemappingsTxt([]byte(`
# comment line
// another comment
@openzeppelin/=lib/oz/
@openzeppelin/contracts/=contracts/
@openzeppelin/contracts/utils/=custom/utils
test/special/:@openzeppelin/contracts/=mocks/
`))
	require.Len(t, rules, 4)

	// Longest matching prefix wins.
	require.Equal(t, "custom/utils/Bytes.sol",
		ApplySolidityRemappings(rules, "test/utils/Bytes.t.sol", "@openzeppelin/contracts/utils/Bytes.sol"))
	require.Equal(t, "contracts/access/AccessControl.sol",
		ApplySolidityRemappings(rules, "test/utils/Bytes.t.sol", "@openzeppelin/contracts/access/AccessControl.sol"))
	require.Equal(t, "lib/oz/other/Foo.sol",
		ApplySolidityRemappings(rules, "test/utils/Bytes.t.sol", "@openzeppelin/other/Foo.sol"))

	// Context tie-breaker on equal prefix length.
	require.Equal(t, "mocks/access/AccessControl.sol",
		ApplySolidityRemappings(rules, "test/special/Foo.t.sol", "@openzeppelin/contracts/access/AccessControl.sol"))

	// Relative imports are never remapped.
	require.Empty(t, ApplySolidityRemappings(rules, "test/utils/Bytes.t.sol", "./Bytes.sol"))
	require.Empty(t, ApplySolidityRemappings(rules, "test/utils/Bytes.t.sol", "../Bytes.sol"))

	// Resolver applies installed remapping before falling back to external::.
	g := graph.New()
	bytesFile := &graph.Node{ID: "oz/contracts/utils/Bytes.sol", Kind: graph.KindFile, Name: "Bytes.sol", FilePath: "oz/contracts/utils/Bytes.sol", RepoPrefix: "oz", Language: "solidity"}
	lastIndexOf := &graph.Node{ID: bytesFile.ID + "::lastIndexOf", Kind: graph.KindMethod, Name: "lastIndexOf", FilePath: bytesFile.FilePath, RepoPrefix: "oz", Language: "solidity"}
	testFile := &graph.Node{ID: "oz/test/utils/Bytes.t.sol", Kind: graph.KindFile, Name: "Bytes.t.sol", FilePath: "oz/test/utils/Bytes.t.sol", RepoPrefix: "oz", Language: "solidity"}
	testFn := &graph.Node{ID: testFile.ID + "::testSymbolicLastIndexOf", Kind: graph.KindMethod, Name: "testSymbolicLastIndexOf", FilePath: testFile.FilePath, RepoPrefix: "oz", Language: "solidity"}

	g.AddBatch(
		[]*graph.Node{bytesFile, lastIndexOf, testFile, testFn},
		[]*graph.Edge{
			{From: testFile.ID, To: "unresolved::import::@openzeppelin/contracts/utils/Bytes.sol", Kind: graph.EdgeImports, FilePath: testFile.FilePath, Line: 3},
			{From: testFn.ID, To: "unresolved::lastIndexOf", Kind: graph.EdgeCalls, FilePath: testFile.FilePath, Line: 8},
		},
	)

	ozRules := ParseSolidityRemappingsTxt([]byte("@openzeppelin/contracts/=contracts/\n"))
	r := New(g)
	r.SetSolidityRemappingResolver(func(callerFile, spec string) string {
		return ApplySolidityRemappings(ozRules, callerFile, spec)
	})
	r.ResolveAll()

	imp := storedOutEdge(t, g, testFile.ID, graph.EdgeImports)
	require.Equal(t, bytesFile.ID, imp.To)
	require.Equal(t, graph.OriginASTResolved, imp.Origin)

	call := storedOutEdge(t, g, testFn.ID, graph.EdgeCalls)
	require.Equal(t, lastIndexOf.ID, call.To)
	require.Equal(t, graph.OriginASTInferred, call.Origin)
}

func TestSolidityUnresolvedImportAllowsUniqueDeclaration(t *testing.T) {
	g := graph.New()
	bytesFile := &graph.Node{ID: "oz/contracts/utils/Bytes.sol", Kind: graph.KindFile, Name: "Bytes.sol", FilePath: "oz/contracts/utils/Bytes.sol", RepoPrefix: "oz", Language: "solidity"}
	lastIndexOf := &graph.Node{ID: bytesFile.ID + "::lastIndexOf", Kind: graph.KindMethod, Name: "lastIndexOf", FilePath: bytesFile.FilePath, RepoPrefix: "oz", Language: "solidity"}
	ambigA := &graph.Node{ID: bytesFile.ID + "::helper", Kind: graph.KindMethod, Name: "helper", FilePath: bytesFile.FilePath, RepoPrefix: "oz", Language: "solidity"}
	otherLib := &graph.Node{ID: "oz/contracts/other/Other.sol", Kind: graph.KindFile, Name: "Other.sol", FilePath: "oz/contracts/other/Other.sol", RepoPrefix: "oz", Language: "solidity"}
	ambigB := &graph.Node{ID: otherLib.ID + "::helper", Kind: graph.KindMethod, Name: "helper", FilePath: otherLib.FilePath, RepoPrefix: "oz", Language: "solidity"}

	// File with an unresolved import calling a unique-by-name declaration and an ambiguous declaration.
	unresolvedImpFile := &graph.Node{ID: "oz/test/utils/Bytes.t.sol", Kind: graph.KindFile, Name: "Bytes.t.sol", FilePath: "oz/test/utils/Bytes.t.sol", RepoPrefix: "oz", Language: "solidity"}
	unresolvedImpFn := &graph.Node{ID: unresolvedImpFile.ID + "::testSymbolicLastIndexOf", Kind: graph.KindMethod, Name: "testSymbolicLastIndexOf", FilePath: unresolvedImpFile.FilePath, RepoPrefix: "oz", Language: "solidity"}
	unresolvedImpAmbigFn := &graph.Node{ID: unresolvedImpFile.ID + "::testAmbig", Kind: graph.KindMethod, Name: "testAmbig", FilePath: unresolvedImpFile.FilePath, RepoPrefix: "oz", Language: "solidity"}

	// File with no imports (all 0 imports resolved) calling the same unique declaration.
	noImpFile := &graph.Node{ID: "oz/test/other/Isolated.t.sol", Kind: graph.KindFile, Name: "Isolated.t.sol", FilePath: "oz/test/other/Isolated.t.sol", RepoPrefix: "oz", Language: "solidity"}
	noImpFn := &graph.Node{ID: noImpFile.ID + "::testIsolated", Kind: graph.KindMethod, Name: "testIsolated", FilePath: noImpFile.FilePath, RepoPrefix: "oz", Language: "solidity"}

	// File with only resolved imports (not importing Bytes.sol) calling the same unique declaration.
	resolvedImpFile := &graph.Node{ID: "oz/test/other/ResolvedOnly.t.sol", Kind: graph.KindFile, Name: "ResolvedOnly.t.sol", FilePath: "oz/test/other/ResolvedOnly.t.sol", RepoPrefix: "oz", Language: "solidity"}
	resolvedImpFn := &graph.Node{ID: resolvedImpFile.ID + "::testResolvedOnly", Kind: graph.KindMethod, Name: "testResolvedOnly", FilePath: resolvedImpFile.FilePath, RepoPrefix: "oz", Language: "solidity"}

	g.AddBatch(
		[]*graph.Node{
			bytesFile, lastIndexOf, ambigA, otherLib, ambigB,
			unresolvedImpFile, unresolvedImpFn, unresolvedImpAmbigFn,
			noImpFile, noImpFn,
			resolvedImpFile, resolvedImpFn,
		},
		[]*graph.Edge{
			{From: unresolvedImpFile.ID, To: "unresolved::import::unmapped/utils/Bytes.sol", Kind: graph.EdgeImports, FilePath: unresolvedImpFile.FilePath, Line: 3},
			{From: unresolvedImpFn.ID, To: "unresolved::lastIndexOf", Kind: graph.EdgeCalls, FilePath: unresolvedImpFile.FilePath, Line: 8},
			{From: unresolvedImpAmbigFn.ID, To: "unresolved::helper", Kind: graph.EdgeCalls, FilePath: unresolvedImpFile.FilePath, Line: 12},
			{From: noImpFn.ID, To: "unresolved::lastIndexOf", Kind: graph.EdgeCalls, FilePath: noImpFile.FilePath, Line: 5},
			{From: resolvedImpFile.ID, To: "unresolved::import::../../contracts/other/Other.sol", Kind: graph.EdgeImports, FilePath: resolvedImpFile.FilePath, Line: 3},
			{From: resolvedImpFn.ID, To: "unresolved::lastIndexOf", Kind: graph.EdgeCalls, FilePath: resolvedImpFile.FilePath, Line: 8},
		},
	)

	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()

	require.Equal(t, lastIndexOf.ID, storedOutEdge(t, g, unresolvedImpFn.ID, graph.EdgeCalls).To,
		"file with unresolved import must not refuse a unique-by-name declaration")
	require.Equal(t, "unresolved::helper", storedOutEdge(t, g, unresolvedImpAmbigFn.ID, graph.EdgeCalls).To,
		"ambiguous declaration stays unresolved even when file has an unresolved import")
	require.Equal(t, "unresolved::lastIndexOf", storedOutEdge(t, g, noImpFn.ID, graph.EdgeCalls).To,
		"file with no unresolved imports still refuses unimported unique declaration")
	require.Equal(t, "unresolved::lastIndexOf", storedOutEdge(t, g, resolvedImpFn.ID, graph.EdgeCalls).To,
		"file whose imports all resolved still refuses unimported unique declaration")
}

// Two imported files that declare one name leave a bare call of it open. It
// means one of them, so neither a file that is imported from farther away, nor
// one of the same folder, nor any other file may take it. A call that names the
// library is not open.
func TestSolidityCallWithEquallyNearImports(t *testing.T) {
	g := graph.New()
	var nodes []*graph.Node
	add := func(path string, declared map[string]graph.NodeKind) string {
		id := "repo/" + path
		nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFile, Name: path, FilePath: id, RepoPrefix: "repo", Language: "solidity"})
		for name, kind := range declared {
			nodes = append(nodes, &graph.Node{ID: id + "::" + name, Kind: kind, Name: name, FilePath: id, RepoPrefix: "repo", Language: "solidity"})
		}
		return id
	}
	library := func(name string) map[string]graph.NodeKind {
		return map[string]graph.NodeKind{name: graph.KindType, "slice": graph.KindMethod}
	}
	add("contracts/Arrays.sol", library("Arrays"))
	add("test/Neighbour.sol", library("Neighbour"))
	bytesLib := add("contracts/Bytes.sol", library("Bytes"))
	memory := add("contracts/Memory.sol", library("Memory"))
	caller := add("test/Memory.t.sol", map[string]graph.NodeKind{"open": graph.KindMethod, "named": graph.KindMethod, "far": graph.KindMethod})
	call := func(from string, meta map[string]any) *graph.Edge {
		return &graph.Edge{From: caller + "::" + from, To: "unresolved::slice", Kind: graph.EdgeCalls, FilePath: caller, Line: 9, Meta: meta}
	}
	g.AddBatch(nodes, []*graph.Edge{
		{From: caller, To: "unresolved::import::../contracts/Bytes.sol", Kind: graph.EdgeImports, FilePath: caller, Line: 1},
		{From: caller, To: "unresolved::import::../contracts/Memory.sol", Kind: graph.EdgeImports, FilePath: caller, Line: 2},
		{From: bytesLib, To: "unresolved::import::./Arrays.sol", Kind: graph.EdgeImports, FilePath: bytesLib, Line: 1},
		call("open", nil),
		call("named", map[string]any{"receiver_name": "Memory"}),
		call("far", map[string]any{"receiver_name": "Arrays"}),
	})

	New(g).ResolveAll()

	require.Equal(t, "unresolved::slice", storedOutEdge(t, g, caller+"::open", graph.EdgeCalls).To)
	named := storedOutEdge(t, g, caller+"::named", graph.EdgeCalls)
	require.Equal(t, memory+"::slice", named.To)
	require.Equal(t, graph.OriginASTInferred, named.Origin)
	require.Equal(t, "repo/contracts/Arrays.sol::slice", storedOutEdge(t, g, caller+"::far", graph.EdgeCalls).To)

	NewCrossRepo(g).ResolveAll()
	require.Equal(t, "unresolved::slice", storedOutEdge(t, g, caller+"::open", graph.EdgeCalls).To)
}
