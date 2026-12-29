package resolver

import (
	"iter"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

type inferenceProjectionRecordingStore struct {
	graph.Store
	memberProjectionCalls int
	parentProjectionCalls int
	edgeKindScans         map[graph.EdgeKind]int
}

func (s *inferenceProjectionRecordingStore) MemberMethodsByType() map[string][]graph.MemberMethodInfo {
	s.memberProjectionCalls++
	return s.Store.(graph.MemberMethodsByType).MemberMethodsByType()
}

func (s *inferenceProjectionRecordingStore) StructuralParentEdges() []graph.StructuralParentEdgeRow {
	s.parentProjectionCalls++
	return s.Store.(graph.StructuralParentEdges).StructuralParentEdges()
}

func (s *inferenceProjectionRecordingStore) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	if s.edgeKindScans == nil {
		s.edgeKindScans = make(map[graph.EdgeKind]int)
	}
	s.edgeKindScans[kind]++
	return s.Store.EdgesByKind(kind)
}

type inferenceProjectionOpaqueStore struct{ graph.Store }

type structuralInferenceFixture struct {
	graph        *graph.Graph
	childType    *graph.Node
	iface        *graph.Node
	childOld     *graph.Node
	childWinner  *graph.Node
	parentMethod *graph.Node
}

func newStructuralInferenceFixture() structuralInferenceFixture {
	g := graph.New()
	fixture := structuralInferenceFixture{
		graph: g,
		childType: &graph.Node{
			ID: "repo::Child", Kind: graph.KindType, Name: "Child",
			FilePath: "child.go", StartLine: 10, RepoPrefix: "repo",
		},
		iface: &graph.Node{
			ID: "repo::Runner", Kind: graph.KindInterface, Name: "Runner",
			FilePath: "runner.go", StartLine: 2, RepoPrefix: "repo",
			Meta: map[string]any{"methods": []string{"Run"}},
		},
		childOld: &graph.Node{
			ID: "repo::Child.Run.old", Kind: graph.KindMethod, Name: "Run",
			FilePath: "child_old.go", StartLine: 20, RepoPrefix: "repo",
		},
		childWinner: &graph.Node{
			ID: "repo::Child.Run", Kind: graph.KindMethod, Name: "Run",
			FilePath: "child.go", StartLine: 30, RepoPrefix: "repo",
		},
		parentMethod: &graph.Node{
			ID: "repo::Runner.Run", Kind: graph.KindMethod, Name: "Run",
			FilePath: "runner.go", StartLine: 3, RepoPrefix: "repo",
		},
	}
	g.AddBatch(
		[]*graph.Node{
			fixture.childType, fixture.iface, fixture.childOld,
			fixture.childWinner, fixture.parentMethod,
		},
		[]*graph.Edge{
			{From: fixture.childOld.ID, To: fixture.childType.ID, Kind: graph.EdgeMemberOf},
			// The stable edge-order contract makes this same-name method the
			// last winner for override inference.
			{From: fixture.childWinner.ID, To: fixture.childType.ID, Kind: graph.EdgeMemberOf},
			{From: fixture.parentMethod.ID, To: fixture.iface.ID, Kind: graph.EdgeMemberOf},
		},
	)
	return fixture
}

func TestFullInferenceUsesCompactStructuralProjections(t *testing.T) {
	fixture := newStructuralInferenceFixture()
	store := &inferenceProjectionRecordingStore{Store: fixture.graph}
	resolver := New(store)

	if got := resolver.InferImplements(); got != 1 {
		t.Fatalf("InferImplements added %d edges, want 1", got)
	}
	if got := resolver.InferOverrides(); got != 1 {
		t.Fatalf("InferOverrides added %d edges, want 1", got)
	}
	if store.memberProjectionCalls != 2 {
		t.Fatalf("MemberMethodsByType calls = %d, want 2 (one per pass)", store.memberProjectionCalls)
	}
	if store.parentProjectionCalls != 1 {
		t.Fatalf("StructuralParentEdges calls = %d, want 1", store.parentProjectionCalls)
	}
	for _, kind := range []graph.EdgeKind{
		graph.EdgeMemberOf, graph.EdgeExtends, graph.EdgeComposes,
	} {
		if got := store.edgeKindScans[kind]; got != 0 {
			t.Errorf("legacy full edge scans for %s = %d, want 0", kind, got)
		}
	}
	if !hasEdgeKind(fixture.graph, fixture.childType.ID, fixture.iface.ID, graph.EdgeImplements) {
		t.Fatal("missing inferred implements edge")
	}
	if !hasEdgeKind(fixture.graph, fixture.childWinner.ID, fixture.parentMethod.ID, graph.EdgeOverrides) {
		t.Fatal("missing override edge from stable last-name winner")
	}
	if hasEdgeKind(fixture.graph, fixture.childOld.ID, fixture.parentMethod.ID, graph.EdgeOverrides) {
		t.Fatal("earlier duplicate-name method incorrectly won override inference")
	}
	var override *graph.Edge
	for edge := range fixture.graph.EdgesByKind(graph.EdgeOverrides) {
		override = edge
	}
	if override == nil || override.FilePath != fixture.childWinner.FilePath ||
		override.Line != fixture.childWinner.StartLine {
		t.Fatalf("override location = (%q,%d), want (%q,%d)",
			override.FilePath, override.Line,
			fixture.childWinner.FilePath, fixture.childWinner.StartLine)
	}
}

func TestScopedInferenceKeepsRepoBoundedPaths(t *testing.T) {
	fixture := newStructuralInferenceFixture()
	fixture.graph.RemoveEdge(fixture.childOld.ID, fixture.childType.ID, graph.EdgeMemberOf)
	store := &inferenceProjectionRecordingStore{Store: fixture.graph}
	resolver := New(store)
	scope := map[string]bool{fixture.childType.ID: true, fixture.iface.ID: true}

	if got := resolver.InferImplementsScoped(scope, scope); got != 1 {
		t.Fatalf("InferImplementsScoped added %d edges, want 1", got)
	}
	if got := resolver.InferOverridesScoped(scope); got != 1 {
		t.Fatalf("InferOverridesScoped added %d edges, want 1", got)
	}
	if store.memberProjectionCalls != 0 || store.parentProjectionCalls != 0 {
		t.Fatalf("scoped inference used global projections: member=%d parent=%d",
			store.memberProjectionCalls, store.parentProjectionCalls)
	}
}

func TestFullInferencePreservesOpaqueAdapterFallback(t *testing.T) {
	fixture := newStructuralInferenceFixture()
	// Keep this fallback assertion single-winner: opaque adapter iteration is
	// allowed to differ from the native projection's stable duplicate ordering.
	fixture.graph.RemoveEdge(fixture.childOld.ID, fixture.childType.ID, graph.EdgeMemberOf)
	resolver := New(&inferenceProjectionOpaqueStore{Store: fixture.graph})

	if got := resolver.InferImplements(); got != 1 {
		t.Fatalf("InferImplements fallback added %d edges, want 1", got)
	}
	if got := resolver.InferOverrides(); got != 1 {
		t.Fatalf("InferOverrides fallback added %d edges, want 1", got)
	}
	if !hasEdgeKind(fixture.graph, fixture.childType.ID, fixture.iface.ID, graph.EdgeImplements) {
		t.Fatal("fallback missing inferred implements edge")
	}
	if !hasEdgeKind(fixture.graph, fixture.childWinner.ID, fixture.parentMethod.ID, graph.EdgeOverrides) {
		t.Fatal("fallback missing inferred override edge")
	}
}

func TestRustOverrideInferenceRequiresExplicitMethodEdge(t *testing.T) {
	for _, mode := range []string{"projection", "opaque", "scoped", "frontier"} {
		t.Run(mode, func(t *testing.T) {
			g, typ, iface := declaredImplementsGraph("rust")
			inherent := "repo/other::Worker<Vec<T>>.Run"
			g.AddNode(&graph.Node{ID: inherent, Name: "Run", Kind: graph.KindMethod, Language: "rust", FilePath: "other.rs", RepoPrefix: "repo"})
			g.AddBatch(nil, []*graph.Edge{
				{From: inherent, To: typ, Kind: graph.EdgeMemberOf},
				{From: typ, To: iface, Kind: graph.EdgeImplements},
				{From: typ + ".Run", To: iface + ".Run", Kind: graph.EdgeOverrides, Origin: graph.OriginASTResolved},
			})
			scope := map[string]bool{typ: true, iface: true}
			var added int
			switch mode {
			case "opaque":
				added = New(&inferenceProjectionOpaqueStore{Store: g}).InferOverrides()
			case "scoped":
				added = New(g).InferOverridesScoped(scope)
			case "frontier":
				added = New(g).InferOverridesForFrontier(scope)
			default:
				added = New(g).InferOverrides()
			}
			if added != 0 || hasOverrides(g, inherent) || !hasEdgeKind(g, typ+".Run", iface+".Run", graph.EdgeOverrides) {
				t.Fatalf("generic inference added %d edges or changed explicit Rust override", added)
			}
		})
	}
}

func TestRustOverrideInferenceBindsOnlyOpenExplicitEdge(t *testing.T) {
	for _, mode := range []string{"projection", "opaque", "scoped", "frontier"} {
		t.Run(mode, func(t *testing.T) {
			g, typ, iface := declaredImplementsGraph("rust")
			inherent := "repo/other::Worker<Vec<T>>.Run"
			otherTrait := "repo/debug::Worker.Run"
			g.AddBatch([]*graph.Node{
				{ID: inherent, Name: "Run", Kind: graph.KindMethod, Language: "rust", FilePath: "other.rs", RepoPrefix: "repo"},
				{ID: otherTrait, Name: "Run", Kind: graph.KindMethod, Language: "rust", FilePath: "debug.rs", RepoPrefix: "repo"},
			}, []*graph.Edge{
				{From: typ, To: iface, Kind: graph.EdgeImplements},
				{From: typ + ".Run", To: "unresolved::IRunner.Run", Kind: graph.EdgeOverrides, FilePath: "worker", Line: 2},
				{From: inherent, To: typ, Kind: graph.EdgeMemberOf},
				{From: otherTrait, To: typ, Kind: graph.EdgeMemberOf},
				{From: otherTrait, To: "unresolved::Debug.Run", Kind: graph.EdgeOverrides, FilePath: "debug.rs", Line: 2},
			})
			scope := map[string]bool{typ: true, iface: true}
			infer := func() int {
				switch mode {
				case "opaque":
					return New(&inferenceProjectionOpaqueStore{Store: g}).InferOverrides()
				case "scoped":
					return New(g).InferOverridesScoped(scope)
				case "frontier":
					return New(g).InferOverridesForFrontier(scope)
				default:
					return New(g).InferOverrides()
				}
			}
			if added := infer(); added != 1 {
				t.Fatalf("bound %d overrides, want 1", added)
			}
			if !hasEdgeKind(g, typ+".Run", iface+".Run", graph.EdgeOverrides) || hasEdgeKind(g, typ+".Run", "unresolved::IRunner.Run", graph.EdgeOverrides) || hasOverrides(g, inherent) || hasEdgeKind(g, otherTrait, iface+".Run", graph.EdgeOverrides) || !hasEdgeKind(g, otherTrait, "unresolved::Debug.Run", graph.EdgeOverrides) {
				t.Fatal("expected only the matching explicit override to be bound")
			}
			if added := infer(); added != 0 {
				t.Fatalf("second inference bound %d overrides, want 0", added)
			}
		})
	}
}

func TestRustOverrideFallbackRefusesAmbiguousParentOutsideFrontier(t *testing.T) {
	for _, mode := range []string{"projection", "opaque", "scoped", "frontier"} {
		t.Run(mode, func(t *testing.T) {
			g, typ, iface := declaredImplementsGraph("rust")
			const other = "repo/other::IRunner"
			g.AddBatch([]*graph.Node{
				{ID: other, Kind: graph.KindInterface, Name: "IRunner", Language: "rust", FilePath: "other.rs", RepoPrefix: "repo"},
				{ID: other + ".Run", Kind: graph.KindMethod, Name: "Run", Language: "rust", FilePath: "other.rs", RepoPrefix: "repo"},
			}, []*graph.Edge{
				{From: typ, To: iface, Kind: graph.EdgeImplements},
				{From: typ, To: other, Kind: graph.EdgeImplements},
				{From: other + ".Run", To: other, Kind: graph.EdgeMemberOf},
				{From: typ + ".Run", To: "unresolved::IRunner.Run", Kind: graph.EdgeOverrides},
			})
			// Only the first parent is on the frontier. The second is still evidence
			// that the bare trait name is not enough to resolve the implementation.
			scope := map[string]bool{iface: true}
			var added int
			switch mode {
			case "projection":
				added = New(g).InferOverrides()
			case "opaque":
				added = New(&inferenceProjectionOpaqueStore{Store: g}).InferOverrides()
			case "scoped":
				added = New(g).InferOverridesScoped(scope)
			case "frontier":
				added = New(g).InferOverridesForFrontier(scope)
			}
			if added != 0 || !hasEdgeKind(g, typ+".Run", "unresolved::IRunner.Run", graph.EdgeOverrides) {
				t.Fatalf("ambiguous trait was bound (%d)", added)
			}
		})
	}
}

func TestRustOverrideFallbackRefusesUnreachableExample(t *testing.T) {
	g, typ, iface := declaredImplementsGraph("rust")
	for _, id := range []string{iface, iface + ".Run"} {
		node := g.GetNode(id)
		node.FilePath = "app/examples/decoy.rs"
		g.AddNode(node)
	}
	for _, id := range []string{typ, typ + ".Run"} {
		node := g.GetNode(id)
		node.FilePath = "app/src/lib.rs"
		g.AddNode(node)
	}
	g.AddBatch(nil, []*graph.Edge{
		{From: typ, To: iface, Kind: graph.EdgeImplements},
		{From: typ + ".Run", To: "unresolved::IRunner.Run", Kind: graph.EdgeOverrides},
	})
	if added := New(g).InferOverrides(); added != 0 || !hasEdgeKind(g, typ+".Run", "unresolved::IRunner.Run", graph.EdgeOverrides) {
		t.Fatalf("unreachable example override bound (%d)", added)
	}
}
