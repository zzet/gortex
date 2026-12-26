package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func hasOutEdge(edges []*graph.Edge, kind graph.EdgeKind, to string) bool {
	for _, e := range edges {
		if e.Kind == kind && e.To == to {
			return true
		}
	}
	return false
}

// csharpType is a type declared `partial` at the top level of ns.
func csharpType(id, name, ns, file string) *graph.Node {
	return &graph.Node{
		ID: id, Kind: graph.KindType, Name: name,
		FilePath: file, Language: "csharp",
		Meta: map[string]any{"scope_ns": ns, graph.MetaPartialIdentity: ns + "||0"},
	}
}

// TestMergeCSharpPartialTypes_CollapsesFragments is the core case: a
// `partial class Foo` split across A.cs and B.cs (same namespace) must
// fold onto one canonical node, with members, defines, and the base
// list (declared on the non-canonical fragment) rebound onto it.
func TestMergeCSharpPartialTypes_CollapsesFragments(t *testing.T) {
	g := graph.New()
	const canonical = "A.cs::Foo" // lowest ID wins
	const fragment = "B.cs::Foo"

	g.AddNode(&graph.Node{ID: "A.cs", Kind: graph.KindFile, FilePath: "A.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "B.cs", Kind: graph.KindFile, FilePath: "B.cs", Language: "csharp"})
	g.AddNode(csharpType(canonical, "Foo", "App", "A.cs"))
	g.AddNode(csharpType(fragment, "Foo", "App", "B.cs"))
	g.AddNode(&graph.Node{ID: "A.cs::Foo.MethodA", Kind: graph.KindMethod, Name: "MethodA", FilePath: "A.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "B.cs::Foo.MethodB", Kind: graph.KindMethod, Name: "MethodB", FilePath: "B.cs", Language: "csharp"})

	// defines: each file defines its own fragment.
	g.AddEdge(&graph.Edge{From: "A.cs", To: canonical, Kind: graph.EdgeDefines, FilePath: "A.cs", Line: 1})
	definesB := &graph.Edge{From: "B.cs", To: fragment, Kind: graph.EdgeDefines, FilePath: "B.cs", Line: 1}
	g.AddEdge(definesB)

	// member_of: MethodA on canonical (same-file control), MethodB on fragment.
	g.AddEdge(&graph.Edge{From: "A.cs::Foo.MethodA", To: canonical, Kind: graph.EdgeMemberOf, FilePath: "A.cs", Line: 2})
	memberB := &graph.Edge{From: "B.cs::Foo.MethodB", To: fragment, Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 2}
	g.AddEdge(memberB)

	// implements: declared on the NON-canonical fragment (From: fragment).
	g.AddEdge(&graph.Edge{From: fragment, To: "unresolved::IBar", Kind: graph.EdgeImplements, FilePath: "B.cs", Line: 1})

	r := New(g)
	r.mergeCSharpPartialTypes()

	// To-rewrites: member + defines from the fragment land on canonical.
	assert.Equal(t, canonical, memberB.To, "fragment member_of must retarget to canonical")
	assert.Equal(t, canonical, definesB.To, "fragment defines must retarget to canonical")

	// From-rewrite: implements moves off the fragment onto canonical.
	assert.True(t, hasOutEdge(g.GetOutEdges(canonical), graph.EdgeImplements, "unresolved::IBar"),
		"implements declared on a fragment must be rebound onto canonical")
	assert.False(t, hasOutEdge(g.GetOutEdges(fragment), graph.EdgeImplements, "unresolved::IBar"),
		"implements must no longer originate from the merged-away fragment")

	// Markers (chosen design: leave the orphan node, stamp it).
	frag := g.GetNode(fragment)
	require.NotNil(t, frag)
	assert.Equal(t, canonical, frag.Meta["partial_merged_into"], "fragment must record where it merged")
	assert.Equal(t, true, g.GetNode(canonical).Meta["partial"], "canonical must be flagged partial")

	// Idempotent: a second run (incremental path re-runs the pass) is a no-op.
	r.mergeCSharpPartialTypes()
	assert.Equal(t, canonical, memberB.To, "second run must not corrupt the already-merged edge")
	assert.True(t, hasOutEdge(g.GetOutEdges(canonical), graph.EdgeImplements, "unresolved::IBar"),
		"second run must not drop or duplicate the rebound implements")
	require.Len(t, g.GetOutEdges(canonical), 1, "no duplicate implements after a second run; member_of/defines are in-edges, only implements is an out-edge")
}

// TestMergeCSharpPartialTypes_ThreeFragmentsAndIncomingRef exercises N>2
// fragments (canonical = lowest ID, not first-added) and confirms the
// documented "incoming references" case: an EdgeReferences pointing at a
// fragment is retargeted onto canonical, not just member_of / defines.
func TestMergeCSharpPartialTypes_ThreeFragmentsAndIncomingRef(t *testing.T) {
	g := graph.New()
	const canonical = "A.cs::Foo" // lowest of the three
	g.AddNode(csharpType("A.cs::Foo", "Foo", "App", "A.cs"))
	g.AddNode(csharpType("B.cs::Foo", "Foo", "App", "B.cs"))
	g.AddNode(csharpType("C.cs::Foo", "Foo", "App", "C.cs"))
	g.AddNode(&graph.Node{ID: "B.cs::Foo.MB", Kind: graph.KindMethod, Name: "MB", FilePath: "B.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "C.cs::Foo.MC", Kind: graph.KindMethod, Name: "MC", FilePath: "C.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "Other.cs::User.Use", Kind: graph.KindMethod, Name: "Use", FilePath: "Other.cs", Language: "csharp"})
	mB := &graph.Edge{From: "B.cs::Foo.MB", To: "B.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 1}
	mC := &graph.Edge{From: "C.cs::Foo.MC", To: "C.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "C.cs", Line: 1}
	ref := &graph.Edge{From: "Other.cs::User.Use", To: "C.cs::Foo", Kind: graph.EdgeReferences, FilePath: "Other.cs", Line: 9}
	g.AddEdge(mB)
	g.AddEdge(mC)
	g.AddEdge(ref)

	New(g).mergeCSharpPartialTypes()

	assert.Equal(t, canonical, mB.To, "fragment B member retargets to canonical")
	assert.Equal(t, canonical, mC.To, "fragment C member retargets to canonical")
	assert.Equal(t, canonical, ref.To, "incoming reference to a fragment retargets to canonical")
}

// TestMergeCSharpPartialTypes_DifferentNamespacesNotMerged is the
// reason the key is not the bare name: two same-named
// types in different namespaces are distinct and must NOT be fused.
func TestMergeCSharpPartialTypes_DifferentNamespacesNotMerged(t *testing.T) {
	g := graph.New()
	g.AddNode(csharpType("A.cs::Foo", "Foo", "App.Web", "A.cs"))
	g.AddNode(csharpType("B.cs::Foo", "Foo", "App.Data", "B.cs"))
	g.AddNode(&graph.Node{ID: "A.cs::Foo.MethodA", Kind: graph.KindMethod, Name: "MethodA", FilePath: "A.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "B.cs::Foo.MethodB", Kind: graph.KindMethod, Name: "MethodB", FilePath: "B.cs", Language: "csharp"})
	memberA := &graph.Edge{From: "A.cs::Foo.MethodA", To: "A.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "A.cs", Line: 2}
	memberB := &graph.Edge{From: "B.cs::Foo.MethodB", To: "B.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 2}
	g.AddEdge(memberA)
	g.AddEdge(memberB)

	New(g).mergeCSharpPartialTypes()

	assert.Equal(t, "A.cs::Foo", memberA.To, "different-namespace type must be left untouched")
	assert.Equal(t, "B.cs::Foo", memberB.To, "different-namespace type must be left untouched")
	assert.Nil(t, g.GetNode("A.cs::Foo").Meta["partial"], "a non-collided type must not be flagged partial")
}

// TestMergeCSharpPartialTypes_OtherTypesNotMerged: a shared namespace and
// name don't make two declarations one type. They must both be declared
// `partial` (only those carry an identity) and have the same enclosing types
// and number of type parameters.
func TestMergeCSharpPartialTypes_OtherTypesNotMerged(t *testing.T) {
	for _, tc := range []struct{ name, a, b string }{
		{"neither is partial", "", ""},
		{"only the first is partial", "App||0", ""},
		{"only the second is partial", "", "App||0"},
		{"different enclosing types", "App|One|0", "App|Two|0"},
		{"different type parameters", "App||0", "App||1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			for file, identity := range map[string]string{"A.cs": tc.a, "B.cs": tc.b} {
				n := csharpType(file+"::Foo", "Foo", "App", file)
				n.Meta[graph.MetaPartialIdentity] = identity
				g.AddNode(n)
			}
			g.AddNode(&graph.Node{ID: "B.cs::Foo.M", Kind: graph.KindMethod, Name: "M", FilePath: "B.cs", Language: "csharp"})
			memberB := &graph.Edge{From: "B.cs::Foo.M", To: "B.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 1}
			g.AddEdge(memberB)

			r := New(g)
			r.mergeCSharpPartialTypes()
			for _, file := range []string{"A.cs", "B.cs"} {
				r.mergeCSharpPartialTypesForFiles(map[string][]*graph.Node{file: g.GetFileNodes(file)})
			}

			assert.Equal(t, "B.cs::Foo", memberB.To)
			assert.Nil(t, g.GetNode("A.cs::Foo").Meta["partial"])
			assert.Nil(t, g.GetNode("B.cs::Foo").Meta["partial_merged_into"])
		})
	}
}

// TestMergeCSharpPartialTypes_InterfacesNotMerged: the v1 merge is scoped
// to class/struct/record. Partial INTERFACES are out of scope — InferImplements
// reads interface method sets from Meta["methods"] (not member edges), which the
// merge does not union, so merging interface fragments would corrupt interface
// satisfaction. Fragments must be left untouched.
func TestMergeCSharpPartialTypes_InterfacesNotMerged(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "A.cs::IFoo", Kind: graph.KindInterface, Name: "IFoo", FilePath: "A.cs", Language: "csharp", Meta: map[string]any{"scope_ns": "App", graph.MetaPartialIdentity: "App||0"}})
	g.AddNode(&graph.Node{ID: "B.cs::IFoo", Kind: graph.KindInterface, Name: "IFoo", FilePath: "B.cs", Language: "csharp", Meta: map[string]any{"scope_ns": "App", graph.MetaPartialIdentity: "App||0"}})
	g.AddNode(&graph.Node{ID: "B.cs::IFoo.M", Kind: graph.KindMethod, Name: "M", FilePath: "B.cs", Language: "csharp"})
	memberB := &graph.Edge{From: "B.cs::IFoo.M", To: "B.cs::IFoo", Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 1}
	g.AddEdge(memberB)

	New(g).mergeCSharpPartialTypes()

	assert.Equal(t, "B.cs::IFoo", memberB.To, "partial interface fragments must NOT be merged (out of scope)")
	assert.Nil(t, g.GetNode("A.cs::IFoo").Meta["partial"])
}

// TestMergeCSharpPartialTypes_LanguageGated guards the csharp gate: a
// same-(namespace,name) collision in another language must be ignored.
func TestMergeCSharpPartialTypes_LanguageGated(t *testing.T) {
	g := graph.New()
	tsA := &graph.Node{ID: "a.ts::Foo", Kind: graph.KindType, Name: "Foo", FilePath: "a.ts", Language: "typescript", Meta: map[string]any{"scope_ns": "App"}}
	tsB := &graph.Node{ID: "b.ts::Foo", Kind: graph.KindType, Name: "Foo", FilePath: "b.ts", Language: "typescript", Meta: map[string]any{"scope_ns": "App"}}
	g.AddNode(tsA)
	g.AddNode(tsB)
	g.AddNode(&graph.Node{ID: "b.ts::Foo.M", Kind: graph.KindMethod, Name: "M", FilePath: "b.ts", Language: "typescript"})
	memberB := &graph.Edge{From: "b.ts::Foo.M", To: "b.ts::Foo", Kind: graph.EdgeMemberOf, FilePath: "b.ts", Line: 1}
	g.AddEdge(memberB)

	New(g).mergeCSharpPartialTypes()

	assert.Equal(t, "b.ts::Foo", memberB.To, "non-csharp type collision must NOT be merged by the csharp pass")
	assert.Nil(t, g.GetNode("b.ts::Foo").Meta["partial_merged_into"])
}

// TestMergeCSharpPartialTypes_DifferentReposNotMerged: in a multi-repo
// workspace the same (namespace, name) can exist in two repositories —
// the repo prefix is part of the merge key, so they must not fuse.
func TestMergeCSharpPartialTypes_DifferentReposNotMerged(t *testing.T) {
	g := graph.New()
	a := csharpType("repoA/A.cs::Foo", "Foo", "App", "repoA/A.cs")
	a.RepoPrefix = "repoA"
	b := csharpType("repoB/B.cs::Foo", "Foo", "App", "repoB/B.cs")
	b.RepoPrefix = "repoB"
	g.AddNode(a)
	g.AddNode(b)
	g.AddNode(&graph.Node{ID: "repoB/B.cs::Foo.M", Kind: graph.KindMethod, Name: "M", FilePath: "repoB/B.cs", Language: "csharp"})
	memberB := &graph.Edge{From: "repoB/B.cs::Foo.M", To: "repoB/B.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "repoB/B.cs", Line: 1}
	g.AddEdge(memberB)

	New(g).mergeCSharpPartialTypes()

	assert.Equal(t, "repoB/B.cs::Foo", memberB.To, "same-namespace types in different repos must NOT be merged")
	assert.Nil(t, g.GetNode("repoA/A.cs::Foo").Meta["partial"])
}

// noCSharpStore reports "no csharp anywhere" the way the on-disk backend
// can (HasLanguage); the in-memory graph it wraps deliberately contains a
// mergeable fragment pair, so a merge happening at all proves the gate
// was ignored.
type noCSharpStore struct{ graph.Store }

func (noCSharpStore) HasLanguage(string) bool { return false }

// TestMergeCSharpPartialTypes_SkipsGraphWithoutCSharp locks the
// graphHasLanguage gate: on a store that answers false the pass must not
// scan or merge — the gate exists so polyglot workspaces without C# never
// pay for the KindType sweep.
func TestMergeCSharpPartialTypes_SkipsGraphWithoutCSharp(t *testing.T) {
	g := graph.New()
	g.AddNode(csharpType("A.cs::Foo", "Foo", "App", "A.cs"))
	g.AddNode(csharpType("B.cs::Foo", "Foo", "App", "B.cs"))
	g.AddNode(&graph.Node{ID: "B.cs::Foo.M", Kind: graph.KindMethod, Name: "M", FilePath: "B.cs", Language: "csharp"})
	memberB := &graph.Edge{From: "B.cs::Foo.M", To: "B.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 1}
	g.AddEdge(memberB)

	New(noCSharpStore{g}).mergeCSharpPartialTypes()

	assert.Equal(t, "B.cs::Foo", memberB.To, "gated-off pass must not merge")
	assert.Nil(t, g.GetNode("B.cs::Foo").Meta["partial_merged_into"])
}

// TestMergeCSharpPartialTypesForFile_ScopesToFileKeys: the per-file
// variant merges only groups keyed by a type the edited file defines,
// and leaves unrelated partial groups for the whole-graph sweep.
func TestMergeCSharpPartialTypesForFile_ScopesToFileKeys(t *testing.T) {
	g := graph.New()
	g.AddNode(csharpType("A.cs::Foo", "Foo", "App", "A.cs"))
	g.AddNode(csharpType("B.cs::Foo", "Foo", "App", "B.cs"))
	g.AddNode(csharpType("C.cs::Bar", "Bar", "App", "C.cs"))
	g.AddNode(csharpType("D.cs::Bar", "Bar", "App", "D.cs"))
	g.AddNode(&graph.Node{ID: "B.cs::Foo.M", Kind: graph.KindMethod, Name: "M", FilePath: "B.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "D.cs::Bar.M", Kind: graph.KindMethod, Name: "M", FilePath: "D.cs", Language: "csharp"})
	fooMember := &graph.Edge{From: "B.cs::Foo.M", To: "B.cs::Foo", Kind: graph.EdgeMemberOf, FilePath: "B.cs", Line: 1}
	barMember := &graph.Edge{From: "D.cs::Bar.M", To: "D.cs::Bar", Kind: graph.EdgeMemberOf, FilePath: "D.cs", Line: 1}
	g.AddEdge(fooMember)
	g.AddEdge(barMember)

	r := New(g)
	r.mergeCSharpPartialTypesForFiles(map[string][]*graph.Node{"B.cs": g.GetFileNodes("B.cs")})

	assert.Equal(t, "A.cs::Foo", fooMember.To, "the edited file's partial group must merge")
	assert.Equal(t, "D.cs::Bar", barMember.To, "an unrelated partial group must be left for the whole-graph sweep")

	// A file with no C# types is a cheap no-op.
	r.mergeCSharpPartialTypesForFiles(map[string][]*graph.Node{"unrelated.go": g.GetFileNodes("unrelated.go")})
	assert.Equal(t, "D.cs::Bar", barMember.To)
}

func TestMergeCSharpPartialTypesForFiles_UpdatesAndDropsStaleLinks(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "I.cs::IKeep", Kind: graph.KindInterface, Name: "IKeep", FilePath: "I.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "I.cs::IDrop", Kind: graph.KindInterface, Name: "IDrop", FilePath: "I.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "I.cs::IDrop.Run", Kind: graph.KindMethod, Name: "Run", FilePath: "I.cs", Language: "csharp"})
	g.AddEdge(&graph.Edge{From: "I.cs::IDrop.Run", To: "I.cs::IDrop", Kind: graph.EdgeMemberOf, FilePath: "I.cs", Line: 2})
	g.AddNode(&graph.Node{ID: "Base.cs::BaseOld", Kind: graph.KindType, Name: "BaseOld", FilePath: "Base.cs", Language: "csharp"})
	g.AddNode(&graph.Node{ID: "Base.cs::BaseNew", Kind: graph.KindType, Name: "BaseNew", FilePath: "Base.cs", Language: "csharp"})

	g.AddNode(csharpType("A.cs::Box", "Box", "App", "A.cs"))
	g.AddNode(&graph.Node{ID: "A.cs::Box.Run", Kind: graph.KindMethod, Name: "Run", FilePath: "A.cs", Language: "csharp"})
	g.AddEdge(&graph.Edge{From: "A.cs::Box.Run", To: "A.cs::Box", Kind: graph.EdgeMemberOf, FilePath: "A.cs", Line: 3})
	g.AddEdge(&graph.Edge{From: "A.cs::Box", To: "I.cs::IKeep", Kind: graph.EdgeImplements, FilePath: "A.cs", Line: 2})

	g.AddNode(csharpType("B.cs::Box", "Box", "App", "B.cs"))
	g.AddEdge(&graph.Edge{From: "B.cs::Box", To: "Base.cs::BaseOld", Kind: graph.EdgeExtends, FilePath: "B.cs", Line: 2})
	g.AddEdge(&graph.Edge{From: "B.cs::Box", To: "I.cs::IDrop", Kind: graph.EdgeImplements, FilePath: "B.cs", Line: 2})

	r := New(g)
	r.mergeCSharpPartialTypes()
	g.AddEdge(&graph.Edge{
		From: "A.cs::Box.Run", To: "I.cs::IDrop.Run",
		Kind: graph.EdgeOverrides, Origin: graph.OriginASTInferred, FilePath: "A.cs", Line: 3,
	})

	// Simulate saving B.cs after removing IDrop and replacing BaseOld with BaseNew on line 6.
	priorNodes := g.GetFileNodes("B.cs")
	outMap := g.GetOutEdgesByNodeIDs([]string{"B.cs::Box", "A.cs::Box"})
	prior := CollectPriorCSharpPartials(priorNodes, outMap, outMap)

	g.EvictFile("B.cs")
	g.AddNode(csharpType("B.cs::Box", "Box", "App", "B.cs"))
	g.AddEdge(&graph.Edge{From: "B.cs::Box", To: "Base.cs::BaseNew", Kind: graph.EdgeExtends, FilePath: "B.cs", Line: 6})

	r.SetPriorCSharpPartials(prior)
	affected, rebindNames := r.mergeCSharpPartialTypesForFiles(map[string][]*graph.Node{"B.cs": g.GetFileNodes("B.cs")})
	r.SetPriorCSharpPartials(nil)

	assert.Equal(t, []string{"A.cs::Box"}, affected)
	assert.Empty(t, rebindNames)
	out := g.GetOutEdges("A.cs::Box")
	assert.True(t, hasOutEdge(out, graph.EdgeImplements, "I.cs::IKeep"), "untouched canonical interface must stay")
	assert.False(t, hasOutEdge(out, graph.EdgeImplements, "I.cs::IDrop"), "removed fragment interface must be dropped")
	assert.False(t, hasOutEdge(out, graph.EdgeExtends, "Base.cs::BaseOld"), "replaced base class must be dropped")
	assert.True(t, hasOutEdge(out, graph.EdgeExtends, "Base.cs::BaseNew"), "new base class must fold onto canonical")
	for _, e := range out {
		if e.Kind == graph.EdgeExtends && e.To == "Base.cs::BaseNew" {
			assert.Equal(t, 6, e.Line, "updated base class line must match saved file")
		}
	}
	assert.False(t, hasOutEdge(g.GetOutEdges("A.cs::Box.Run"), graph.EdgeOverrides, "I.cs::IDrop.Run"),
		"derived overrides edge to removed interface must be dropped")
}

func TestMergeCSharpPartialTypesForFiles_DuplicateInterfaceShadowing(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "I.cs::IShared", Kind: graph.KindInterface, Name: "IShared", FilePath: "I.cs", Language: "csharp"})
	g.AddNode(csharpType("A.cs::Box", "Box", "App", "A.cs"))
	g.AddNode(csharpType("B.cs::Box", "Box", "App", "B.cs"))
	g.AddEdge(&graph.Edge{From: "A.cs::Box", To: "I.cs::IShared", Kind: graph.EdgeImplements, FilePath: "A.cs", Line: 2})
	g.AddEdge(&graph.Edge{From: "B.cs::Box", To: "I.cs::IShared", Kind: graph.EdgeImplements, FilePath: "B.cs", Line: 5})

	r := New(g)
	r.mergeCSharpPartialTypes()

	// Save A.cs removing IShared while B.cs still declares IShared.
	priorNodes := g.GetFileNodes("A.cs")
	outMap := g.GetOutEdgesByNodeIDs([]string{"A.cs::Box"})
	prior := CollectPriorCSharpPartials(priorNodes, outMap, nil)

	g.EvictFile("A.cs")
	g.AddNode(csharpType("A.cs::Box", "Box", "App", "A.cs"))

	r.SetPriorCSharpPartials(prior)
	r.mergeCSharpPartialTypesForFiles(map[string][]*graph.Node{"A.cs": g.GetFileNodes("A.cs")})
	r.SetPriorCSharpPartials(nil)

	out := g.GetOutEdges("A.cs::Box")
	require.Len(t, out, 1)
	assert.Equal(t, "I.cs::IShared", out[0].To)
	assert.Equal(t, "B.cs", out[0].FilePath)
	assert.Equal(t, 5, out[0].Line)
}

func TestReconcileCSharpPartialTypes_DeletionUnmergesAndPromotes(t *testing.T) {
	t.Run("two_parts_unmerges_to_standalone", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "I.cs::IA", Kind: graph.KindInterface, Name: "IA", FilePath: "I.cs", Language: "csharp"})
		g.AddNode(&graph.Node{ID: "I.cs::IB", Kind: graph.KindInterface, Name: "IB", FilePath: "I.cs", Language: "csharp"})
		g.AddNode(csharpType("A.cs::Box", "Box", "App", "A.cs"))
		g.AddNode(csharpType("B.cs::Box", "Box", "App", "B.cs"))
		g.AddEdge(&graph.Edge{From: "A.cs::Box", To: "I.cs::IA", Kind: graph.EdgeImplements, FilePath: "A.cs", Line: 2})
		g.AddEdge(&graph.Edge{From: "B.cs::Box", To: "I.cs::IB", Kind: graph.EdgeImplements, FilePath: "B.cs", Line: 4})

		r := New(g)
		r.mergeCSharpPartialTypes()

		prior := CollectPriorCSharpPartials(g.GetFileNodes("A.cs"), g.GetOutEdgesByNodeIDs([]string{"A.cs::Box"}), nil)
		g.EvictFile("A.cs")

		affected, rebindNames, err := r.ReconcileCSharpPartialTypes(prior)
		assert.NoError(t, err)
		assert.Equal(t, []string{"B.cs::Box"}, affected)
		assert.Equal(t, []string{"Box"}, rebindNames)
		assert.True(t, hasOutEdge(g.GetOutEdges("B.cs::Box"), graph.EdgeImplements, "I.cs::IB"))
		assert.False(t, hasOutEdge(g.GetOutEdges("B.cs::Box"), graph.EdgeImplements, "I.cs::IA"))
		bNode := g.GetNode("B.cs::Box")
		assert.Nil(t, bNode.Meta["partial"])
		assert.Nil(t, bNode.Meta["partial_merged_into"])
		assert.Nil(t, bNode.Meta["partial_out_edges"])
	})

	t.Run("three_parts_promotes_second_fragment", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "I.cs::IA", Kind: graph.KindInterface, Name: "IA", FilePath: "I.cs", Language: "csharp"})
		g.AddNode(&graph.Node{ID: "I.cs::IB", Kind: graph.KindInterface, Name: "IB", FilePath: "I.cs", Language: "csharp"})
		g.AddNode(&graph.Node{ID: "Base.cs::BaseC", Kind: graph.KindType, Name: "BaseC", FilePath: "Base.cs", Language: "csharp"})
		g.AddNode(csharpType("A.cs::Box", "Box", "App", "A.cs"))
		g.AddNode(csharpType("B.cs::Box", "Box", "App", "B.cs"))
		g.AddNode(csharpType("C.cs::Box", "Box", "App", "C.cs"))
		g.AddNode(&graph.Node{ID: "C.cs::Box.MC", Kind: graph.KindMethod, Name: "MC", FilePath: "C.cs", Language: "csharp"})
		mC := &graph.Edge{From: "C.cs::Box.MC", To: "C.cs::Box", Kind: graph.EdgeMemberOf, FilePath: "C.cs", Line: 3}
		g.AddEdge(mC)
		g.AddEdge(&graph.Edge{From: "A.cs::Box", To: "I.cs::IA", Kind: graph.EdgeImplements, FilePath: "A.cs", Line: 2})
		g.AddEdge(&graph.Edge{From: "B.cs::Box", To: "I.cs::IB", Kind: graph.EdgeImplements, FilePath: "B.cs", Line: 2})
		g.AddEdge(&graph.Edge{From: "C.cs::Box", To: "Base.cs::BaseC", Kind: graph.EdgeExtends, FilePath: "C.cs", Line: 2})

		r := New(g)
		r.mergeCSharpPartialTypes()

		prior := CollectPriorCSharpPartials(g.GetFileNodes("A.cs"), g.GetOutEdgesByNodeIDs([]string{"A.cs::Box"}), nil)
		// Mirror linkOffLostTarget moving C.cs's member_of back to C.cs::Box on eviction of A.cs.
		mC.To = "C.cs::Box"
		g.ReindexEdges([]graph.EdgeReindex{{Edge: mC, OldTo: "A.cs::Box"}})
		g.EvictFile("A.cs")

		affected, rebindNames, err := r.ReconcileCSharpPartialTypes(prior)
		assert.NoError(t, err)
		assert.Equal(t, []string{"B.cs::Box"}, affected)
		assert.Equal(t, []string{"Box"}, rebindNames)
		assert.True(t, hasOutEdge(g.GetOutEdges("B.cs::Box"), graph.EdgeImplements, "I.cs::IB"))
		assert.True(t, hasOutEdge(g.GetOutEdges("B.cs::Box"), graph.EdgeExtends, "Base.cs::BaseC"))
		assert.False(t, hasOutEdge(g.GetOutEdges("B.cs::Box"), graph.EdgeImplements, "I.cs::IA"))
		assert.Equal(t, true, g.GetNode("B.cs::Box").Meta["partial"])
		assert.Equal(t, "B.cs::Box", g.GetNode("C.cs::Box").Meta["partial_merged_into"])
		assert.Equal(t, "B.cs::Box", mC.To)
	})
}

func TestPartialSavedEdgeKeepsConfidenceAndStringMeta(t *testing.T) {
	live := &graph.Edge{
		From: "B.cs::Box", To: "Other.cs::IHalf", Kind: graph.EdgeImplements,
		FilePath: "B.cs", Line: 2, Origin: graph.OriginASTResolved, Tier: "ast",
		Confidence: 0.95, ConfidenceLabel: "confirmed", CrossRepo: false,
		Meta: map[string]any{
			"target_fqn":       "Other.IHalf",
			"target_type_args": "Crate",
			"dropped_int":      3,
			"dropped_list":     []string{"Crate"},
		},
	}
	encoded := encodePartialOutEdges([]*graph.Edge{live})
	require.NotEmpty(t, encoded)
	saved := decodePartialOutEdges(encoded)
	require.Len(t, saved, 1)
	restored := saved[0].toEdge("B.cs::Box", "B.cs")
	assert.Equal(t, live.To, restored.To)
	assert.Equal(t, live.Confidence, restored.Confidence)
	assert.Equal(t, live.ConfidenceLabel, restored.ConfidenceLabel)
	assert.Equal(t, live.CrossRepo, restored.CrossRepo)
	assert.Equal(t, "Other.IHalf", restored.Meta["target_fqn"])
	assert.Equal(t, "Crate", restored.Meta["target_type_args"])
	assert.Nil(t, restored.Meta["dropped_int"])
	assert.Nil(t, restored.Meta["dropped_list"])
	assert.True(t, partialOutEdgeEqual(live, restored))
}
