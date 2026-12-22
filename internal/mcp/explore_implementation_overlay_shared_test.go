package mcp

import "github.com/zzet/gortex/internal/graph"

type exploreImplementationStoreFixture struct {
	owner     *graph.Node
	seed      *graph.Node
	impl      *graph.Node
	member    *graph.Node
	foldOwner *graph.Node
	foldA     *graph.Node
	foldB     *graph.Node
	nodes     []*graph.Node
	edges     []*graph.Edge
}

func newExploreImplementationStoreFixture() exploreImplementationStoreFixture {
	fixture := exploreImplementationStoreFixture{
		owner:     &graph.Node{ID: "implementation-owner", Kind: graph.KindInterface, Name: "Runner", FilePath: "repo/api/runner.go"},
		seed:      &graph.Node{ID: "implementation-seed", Kind: graph.KindMethod, Name: "run", FilePath: "repo/api/method.go"},
		impl:      &graph.Node{ID: "implementation-type", Kind: graph.KindType, Name: "ConcreteRunner", FilePath: "repo/impl/runner.go"},
		member:    &graph.Node{ID: "implementation-member", Kind: graph.KindMethod, Name: "run", FilePath: "repo/impl/runner.go"},
		foldOwner: &graph.Node{ID: "fold-owner", Kind: graph.KindType, Name: "Options", FilePath: "repo/options/options.go"},
		foldA:     &graph.Node{ID: "fold-member-a", Kind: graph.KindMethod, Name: "encode", FilePath: "repo/options/encode.go"},
		foldB:     &graph.Node{ID: "fold-member-b", Kind: graph.KindMethod, Name: "decode", FilePath: "repo/options/decode.go"},
	}
	fixture.nodes = []*graph.Node{
		fixture.owner, fixture.seed, fixture.impl, fixture.member,
		fixture.foldOwner, fixture.foldA, fixture.foldB,
	}
	fixture.edges = []*graph.Edge{
		{From: fixture.seed.ID, To: fixture.owner.ID, Kind: graph.EdgeMemberOf},
		{From: fixture.impl.ID, To: fixture.owner.ID, Kind: graph.EdgeImplements},
		{From: fixture.member.ID, To: fixture.impl.ID, Kind: graph.EdgeMemberOf},
		{From: fixture.foldA.ID, To: fixture.foldOwner.ID, Kind: graph.EdgeMemberOf},
		{From: fixture.foldB.ID, To: fixture.foldOwner.ID, Kind: graph.EdgeMemberOf},
	}
	return fixture
}

func addExploreImplementationFixtureToStore(store graph.Store, fixture exploreImplementationStoreFixture) {
	store.AddBatch(fixture.nodes, fixture.edges)
}
