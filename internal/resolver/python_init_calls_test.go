package resolver

import (
	"iter"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func indexPythonInitTestGraph(t *testing.T, files map[string]string) *graph.Graph {
	t.Helper()
	ext := languages.NewPythonExtractor()
	g := graph.New()
	for filePath, src := range files {
		res, err := ext.Extract(filePath, []byte(src))
		require.NoError(t, err, "extract %s", filePath)
		for _, n := range res.Nodes {
			g.AddNode(n)
		}
		for _, e := range res.Edges {
			g.AddEdge(e)
		}
	}
	r := New(g)
	r.ResolveAll()
	RunFrameworkSynthesizers(g)
	return g
}

func findCallEdges(g graph.Reader, from, to string) []*graph.Edge {
	var out []*graph.Edge
	for _, e := range g.GetOutEdges(from) {
		if e != nil && e.Kind == graph.EdgeCalls && e.To == to {
			out = append(out, e)
		}
	}
	return out
}

func TestResolvePythonInitCalls_DirectCrossFileAndNonCalls(t *testing.T) {
	files := map[string]string{
		"pkg/__init__.py": "",
		"pkg/models.py": `class SameFile:
    def __init__(self, x=0):
        self.x = x


def make_same():
    return SameFile(1)


class CrossFile:
    def __init__(self, x=0):
        self.x = x

    def ping(self):
        return self.x


class NoInit:
    def ping(self):
        return 0
`,
		"pkg/consumer.py": `from .models import CrossFile


def make_relative():
    return CrossFile(3)
`,
		"pkg/tests/test_models.py": `from pkg.models import CrossFile, NoInit


def test_direct():
    v = CrossFile(2)
    v.ping()
    n = NoInit()
    n.ping()


def annotate_only(x: CrossFile) -> CrossFile:
    return x


class DerivedOnly(CrossFile):
    pass
`,
	}

	g := indexPythonInitTestGraph(t, files)

	// Same-file constructor call reaches SameFile.__init__ and keeps class edge intact.
	sameClassCalls := findCallEdges(g, "pkg/models.py::make_same", "pkg/models.py::SameFile")
	require.Len(t, sameClassCalls, 1, "original call edge to class node must remain intact")
	sameInitCalls := findCallEdges(g, "pkg/models.py::make_same", "pkg/models.py::SameFile.__init__")
	require.Len(t, sameInitCalls, 1, "same-file constructor call must synthesize edge to __init__")
	assert.Equal(t, SynthPythonInit, sameInitCalls[0].Meta[MetaSynthesizedBy])
	assert.Equal(t, ProvenanceFramework, sameInitCalls[0].Meta[MetaProvenance])
	assert.Equal(t, "constructor", sameInitCalls[0].Meta["via"])
	assert.Equal(t, ConfidenceTyped, sameInitCalls[0].Confidence)
	assert.Equal(t, graph.OriginASTInferred, sameInitCalls[0].Origin)

	// Cross-file `from pkg.models import CrossFile; CrossFile(2)` reaches CrossFile.__init__.
	crossClassCalls := findCallEdges(g, "pkg/tests/test_models.py::test_direct", "pkg/models.py::CrossFile")
	require.Len(t, crossClassCalls, 1)
	crossInitCalls := findCallEdges(g, "pkg/tests/test_models.py::test_direct", "pkg/models.py::CrossFile.__init__")
	require.Len(t, crossInitCalls, 1)

	// Cross-file relative import `from .models import CrossFile; CrossFile(3)` reaches CrossFile.__init__.
	relInitCalls := findCallEdges(g, "pkg/consumer.py::make_relative", "pkg/models.py::CrossFile.__init__")
	require.Len(t, relInitCalls, 1)

	// NoInit defines no __init__, so only its class call edge exists.
	noInitClassCalls := findCallEdges(g, "pkg/tests/test_models.py::test_direct", "pkg/models.py::NoInit")
	require.Len(t, noInitClassCalls, 1)
	assert.Nil(t, g.GetNode("pkg/models.py::NoInit.__init__"))

	// Type annotations, inheritance, and imports must NOT synthesize __init__ calls.
	assert.Empty(t, findCallEdges(g, "pkg/tests/test_models.py::annotate_only", "pkg/models.py::CrossFile.__init__"),
		"type annotation must not synthesize a call to __init__")
	assert.Empty(t, findCallEdges(g, "pkg/tests/test_models.py::DerivedOnly", "pkg/models.py::CrossFile.__init__"),
		"inheritance must not synthesize a call to __init__")
	assert.Empty(t, findCallEdges(g, "pkg/tests/test_models.py", "pkg/models.py::CrossFile.__init__"),
		"import statement must not synthesize a call to __init__")

	// Idempotency: re-running framework synthesizers must not duplicate synthesized edges.
	before := len(g.GetInEdges("pkg/models.py::CrossFile.__init__"))
	rep := RunFrameworkSynthesizers(g)
	after := len(g.GetInEdges("pkg/models.py::CrossFile.__init__"))
	assert.Equal(t, before, after, "repeated runs must not duplicate __init__ edges")
	byName := map[string]int{}
	for _, row := range rep.Per {
		byName[row.Name] = row.Edges
	}
	assert.Equal(t, 3, byName[SynthPythonInit], "report count should reflect existing synthesized edges")
}

func TestResolvePythonInitCalls_InheritanceAndOverride(t *testing.T) {
	files := map[string]string{
		"hierarchy.py": `class Base:
    def __init__(self, x=0):
        self.x = x


class Child(Base):
    def ping(self):
        return self.x


class GrandChild(Child):
    pass


class OverrideChild(Base):
    def __init__(self, y=1):
        self.y = y


def call_child():
    return Child(1)


def call_grandchild():
    return GrandChild(2)


def call_override():
    return OverrideChild(3)
`,
	}

	g := indexPythonInitTestGraph(t, files)

	// Subclass without __init__ inherits Base.__init__.
	assert.Len(t, findCallEdges(g, "hierarchy.py::call_child", "hierarchy.py::Base.__init__"), 1,
		"Child() must reach inherited Base.__init__")
	assert.Len(t, findCallEdges(g, "hierarchy.py::call_grandchild", "hierarchy.py::Base.__init__"), 1,
		"GrandChild() must reach inherited Base.__init__")

	// Subclass overriding __init__ resolves only to its own __init__, not Base.__init__.
	assert.Len(t, findCallEdges(g, "hierarchy.py::call_override", "hierarchy.py::OverrideChild.__init__"), 1,
		"OverrideChild() must reach OverrideChild.__init__")
	assert.Empty(t, findCallEdges(g, "hierarchy.py::call_override", "hierarchy.py::Base.__init__"),
		"OverrideChild() must not synthesize a direct call to Base.__init__")
}

func TestResolvePythonInitCalls_CycleAndNilSafe(t *testing.T) {
	assert.Equal(t, 0, ResolvePythonInitCalls(nil))

	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "cycle.py::A", Kind: graph.KindType, Name: "A", FilePath: "cycle.py", Language: "python"},
		{ID: "cycle.py::B", Kind: graph.KindType, Name: "B", FilePath: "cycle.py", Language: "python"},
		{ID: "cycle.py::caller", Kind: graph.KindFunction, Name: "caller", FilePath: "cycle.py", Language: "python"},
	}, []*graph.Edge{
		{From: "cycle.py::A", To: "cycle.py::B", Kind: graph.EdgeExtends, FilePath: "cycle.py", Line: 1},
		{From: "cycle.py::B", To: "cycle.py::A", Kind: graph.EdgeExtends, FilePath: "cycle.py", Line: 4},
		{From: "cycle.py::caller", To: "cycle.py::A", Kind: graph.EdgeCalls, FilePath: "cycle.py", Line: 8},
	})

	assert.Equal(t, 0, ResolvePythonInitCalls(g))
}

func TestResolvePythonInitCalls_ScopedForFiles(t *testing.T) {
	buildGraph := func() *graph.Graph {
		g := graph.New()
		g.AddBatch([]*graph.Node{
			{ID: "repo/mod.py", Kind: graph.KindFile, Name: "mod.py", FilePath: "repo/mod.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/mod.py::Svc", Kind: graph.KindType, Name: "Svc", FilePath: "repo/mod.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/mod.py::Svc.__init__", Kind: graph.KindMethod, Name: "__init__", FilePath: "repo/mod.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/test_mod.py", Kind: graph.KindFile, Name: "test_mod.py", FilePath: "repo/test_mod.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/test_mod.py::test_svc", Kind: graph.KindFunction, Name: "test_svc", FilePath: "repo/test_mod.py", RepoPrefix: "repo", Language: "python"},
		}, []*graph.Edge{
			{From: "repo/mod.py::Svc.__init__", To: "repo/mod.py::Svc", Kind: graph.EdgeMemberOf, FilePath: "repo/mod.py", Line: 2},
			{From: "repo/test_mod.py::test_svc", To: "repo/mod.py::Svc", Kind: graph.EdgeCalls, FilePath: "repo/test_mod.py", Line: 5},
		})
		return g
	}

	t.Run("caller file changed", func(t *testing.T) {
		trap := &frameworkScopeTrapStore{Store: buildGraph()}
		RunFrameworkSynthesizersScopedForFiles(trap, map[string]bool{"repo": true}, []string{"repo/test_mod.py"}, false)
		requireNoFrameworkGlobalScans(t, trap)
		assert.Len(t, findCallEdges(trap.Store, "repo/test_mod.py::test_svc", "repo/mod.py::Svc.__init__"), 1)
	})

	t.Run("class file changed", func(t *testing.T) {
		trap := &frameworkScopeTrapStore{Store: buildGraph()}
		RunFrameworkSynthesizersScopedForFiles(trap, map[string]bool{"repo": true}, []string{"repo/mod.py"}, false)
		requireNoFrameworkGlobalScans(t, trap)
		assert.Len(t, findCallEdges(trap.Store, "repo/test_mod.py::test_svc", "repo/mod.py::Svc.__init__"), 1)
	})

	t.Run("base class file changed updates unchanged subclass callers", func(t *testing.T) {
		g := graph.New()
		g.AddBatch([]*graph.Node{
			{ID: "repo/base.py", Kind: graph.KindFile, Name: "base.py", FilePath: "repo/base.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/base.py::Base", Kind: graph.KindType, Name: "Base", FilePath: "repo/base.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/base.py::Base.__init__", Kind: graph.KindMethod, Name: "__init__", FilePath: "repo/base.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/child.py", Kind: graph.KindFile, Name: "child.py", FilePath: "repo/child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/child.py::Child", Kind: graph.KindType, Name: "Child", FilePath: "repo/child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/test_child.py", Kind: graph.KindFile, Name: "test_child.py", FilePath: "repo/test_child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/test_child.py::test_child", Kind: graph.KindFunction, Name: "test_child", FilePath: "repo/test_child.py", RepoPrefix: "repo", Language: "python"},
		}, []*graph.Edge{
			{From: "repo/base.py::Base.__init__", To: "repo/base.py::Base", Kind: graph.EdgeMemberOf, FilePath: "repo/base.py", Line: 2},
			{From: "repo/child.py::Child", To: "repo/base.py::Base", Kind: graph.EdgeExtends, FilePath: "repo/child.py", Line: 3},
			{From: "repo/test_child.py::test_child", To: "repo/child.py::Child", Kind: graph.EdgeCalls, FilePath: "repo/test_child.py", Line: 6},
		})
		trap := &frameworkScopeTrapStore{Store: g}
		RunFrameworkSynthesizersScopedForFiles(trap, map[string]bool{"repo": true}, []string{"repo/base.py"}, false)
		requireNoFrameworkGlobalScans(t, trap)
		assert.Len(t, findCallEdges(trap.Store, "repo/test_child.py::test_child", "repo/base.py::Base.__init__"), 1)
	})

	t.Run("subclass adding direct init drops stale inherited init edge", func(t *testing.T) {
		g := graph.New()
		stale := &graph.Edge{
			From: "repo/test_child.py::test_child", To: "repo/base.py::Base.__init__",
			Kind: graph.EdgeCalls, FilePath: "repo/test_child.py", Line: 6,
			Meta: map[string]any{"via": "constructor"},
		}
		StampSynthesizedTyped(stale, SynthPythonInit)
		g.AddBatch([]*graph.Node{
			{ID: "repo/base.py", Kind: graph.KindFile, Name: "base.py", FilePath: "repo/base.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/base.py::Base", Kind: graph.KindType, Name: "Base", FilePath: "repo/base.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/base.py::Base.__init__", Kind: graph.KindMethod, Name: "__init__", FilePath: "repo/base.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/child.py", Kind: graph.KindFile, Name: "child.py", FilePath: "repo/child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/child.py::Child", Kind: graph.KindType, Name: "Child", FilePath: "repo/child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/child.py::Child.__init__", Kind: graph.KindMethod, Name: "__init__", FilePath: "repo/child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/test_child.py", Kind: graph.KindFile, Name: "test_child.py", FilePath: "repo/test_child.py", RepoPrefix: "repo", Language: "python"},
			{ID: "repo/test_child.py::test_child", Kind: graph.KindFunction, Name: "test_child", FilePath: "repo/test_child.py", RepoPrefix: "repo", Language: "python"},
		}, []*graph.Edge{
			{From: "repo/base.py::Base.__init__", To: "repo/base.py::Base", Kind: graph.EdgeMemberOf, FilePath: "repo/base.py", Line: 2},
			{From: "repo/child.py::Child", To: "repo/base.py::Base", Kind: graph.EdgeExtends, FilePath: "repo/child.py", Line: 3},
			{From: "repo/child.py::Child.__init__", To: "repo/child.py::Child", Kind: graph.EdgeMemberOf, FilePath: "repo/child.py", Line: 4},
			{From: "repo/test_child.py::test_child", To: "repo/child.py::Child", Kind: graph.EdgeCalls, FilePath: "repo/test_child.py", Line: 6},
			stale,
		})
		trap := &frameworkScopeTrapStore{Store: g}
		RunFrameworkSynthesizersScopedForFiles(trap, map[string]bool{"repo": true}, []string{"repo/child.py"}, false)
		requireNoFrameworkGlobalScans(t, trap)
		assert.Empty(t, findCallEdges(trap.Store, "repo/test_child.py::test_child", "repo/base.py::Base.__init__"))
		assert.Len(t, findCallEdges(trap.Store, "repo/test_child.py::test_child", "repo/child.py::Child.__init__"), 1)
	})

	t.Run("parked synthesized init call is exempt from bare-name resolution", func(t *testing.T) {
		parked := &graph.Edge{
			From: "repo/test_child.py::test_child", To: "unresolved::__init__",
			Kind: graph.EdgeCalls, FilePath: "repo/test_child.py", Line: 6,
			Meta: map[string]any{"via": "constructor"},
		}
		StampSynthesizedTyped(parked, SynthPythonInit)
		assert.True(t, resolutionExempt(parked))
	})
}

type pythonInitWalkSpyStore struct {
	graph.Store
	globalCallScans int
	scopedFilePaths []string
}

func (s *pythonInitWalkSpyStore) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	if kind == graph.EdgeCalls {
		s.globalCallScans++
	}
	return s.Store.EdgesByKind(kind)
}

func (s *pythonInitWalkSpyStore) GetFileNodesByPaths(filePaths []string) map[string][]*graph.Node {
	s.scopedFilePaths = append(s.scopedFilePaths, filePaths...)
	return s.Store.GetFileNodesByPaths(filePaths)
}

func TestResolvePythonInitCalls_NarrowsWalkToPythonFiles(t *testing.T) {
	t.Run("non-python repo skips call walk", func(t *testing.T) {
		g := graph.New()
		g.AddBatch([]*graph.Node{
			{ID: "main.go", Kind: graph.KindFile, Name: "main.go", FilePath: "main.go", Language: "go"},
			{ID: "main.go::Svc", Kind: graph.KindType, Name: "Svc", FilePath: "main.go", Language: "go"},
			{ID: "main.go::main", Kind: graph.KindFunction, Name: "main", FilePath: "main.go", Language: "go"},
		}, []*graph.Edge{
			{From: "main.go::main", To: "main.go::Svc", Kind: graph.EdgeCalls, FilePath: "main.go", Line: 10},
		})
		spy := &pythonInitWalkSpyStore{Store: g}
		assert.Equal(t, 0, ResolvePythonInitCalls(spy))
		assert.Equal(t, 0, spy.globalCallScans, "non-Python repo must not run a global EdgeCalls scan")
		assert.Empty(t, spy.scopedFilePaths, "non-Python repo must not walk any file call edges")
	})

	t.Run("mixed repo walks only python files", func(t *testing.T) {
		g := graph.New()
		g.AddBatch([]*graph.Node{
			{ID: "main.go", Kind: graph.KindFile, Name: "main.go", FilePath: "main.go", Language: "go"},
			{ID: "main.go::GoSvc", Kind: graph.KindType, Name: "GoSvc", FilePath: "main.go", Language: "go"},
			{ID: "main.go::main", Kind: graph.KindFunction, Name: "main", FilePath: "main.go", Language: "go"},
			{ID: "app.py", Kind: graph.KindFile, Name: "app.py", FilePath: "app.py", Language: "python"},
			{ID: "app.py::PySvc", Kind: graph.KindType, Name: "PySvc", FilePath: "app.py", Language: "python"},
			{ID: "app.py::PySvc.__init__", Kind: graph.KindMethod, Name: "__init__", FilePath: "app.py", Language: "python"},
			{ID: "app.py::run", Kind: graph.KindFunction, Name: "run", FilePath: "app.py", Language: "python"},
		}, []*graph.Edge{
			{From: "main.go::main", To: "main.go::GoSvc", Kind: graph.EdgeCalls, FilePath: "main.go", Line: 10},
			{From: "app.py::PySvc.__init__", To: "app.py::PySvc", Kind: graph.EdgeMemberOf, FilePath: "app.py", Line: 2},
			{From: "app.py::run", To: "app.py::PySvc", Kind: graph.EdgeCalls, FilePath: "app.py", Line: 6},
		})
		spy := &pythonInitWalkSpyStore{Store: g}
		assert.Equal(t, 1, ResolvePythonInitCalls(spy))
		assert.Equal(t, 0, spy.globalCallScans, "mixed repo must not run a global EdgeCalls scan")
		assert.Equal(t, []string{"app.py"}, spy.scopedFilePaths, "mixed repo must walk only Python files")
		assert.Len(t, findCallEdges(g, "app.py::run", "app.py::PySvc.__init__"), 1)
	})
}

func TestResolvePythonInitCalls_LocalShadowingDoesNotLinkSameFileClass(t *testing.T) {
	t.Run("local assignment and tuple unpack shadow same-file class", func(t *testing.T) {
		files := map[string]string{
			"pkg/test_transaction.py": `class TransactionTest:
    def test_tuple_unpack_shadow(self):
        User, Address = self.classes.User, self.classes.Address
        return User(name="u1")

    def test_simple_assign_shadow(self):
        User = self.classes.User
        return User(name="u2")

    def test_unshadowed_same_file_class(self):
        return User(name="ok")


class User:
    def __init__(self, name=""):
        self.name = name
`,
		}
		g := indexPythonInitTestGraph(t, files)
		sameFileClass := "pkg/test_transaction.py::User"
		sameFileInit := "pkg/test_transaction.py::User.__init__"

		for _, caller := range []string{
			"pkg/test_transaction.py::TransactionTest.test_tuple_unpack_shadow",
			"pkg/test_transaction.py::TransactionTest.test_simple_assign_shadow",
		} {
			assert.Empty(t, findCallEdges(g, caller, sameFileClass),
				"%s must not link shadowed User() to same-file class User", caller)
			assert.Empty(t, findCallEdges(g, caller, sameFileInit),
				"%s must not link shadowed User() to same-file User.__init__", caller)
		}

		unshadowed := "pkg/test_transaction.py::TransactionTest.test_unshadowed_same_file_class"
		assert.Len(t, findCallEdges(g, unshadowed, sameFileClass), 1)
		assert.Len(t, findCallEdges(g, unshadowed, sameFileInit), 1)
	})

	t.Run("function parameter shadows same-file class", func(t *testing.T) {
		files := map[string]string{
			"pkg/test_params.py": `def call_param(User):
    return User(name="p1")


def call_typed_default_param(User: type = None):
    return User(name="p2")


def call_unshadowed():
    return User(name="ok")


class User:
    def __init__(self, name=""):
        self.name = name
`,
		}
		g := indexPythonInitTestGraph(t, files)
		sameFileClass := "pkg/test_params.py::User"
		sameFileInit := "pkg/test_params.py::User.__init__"

		for _, caller := range []string{
			"pkg/test_params.py::call_param",
			"pkg/test_params.py::call_typed_default_param",
		} {
			assert.Empty(t, findCallEdges(g, caller, sameFileClass),
				"%s must not link parameter-shadowed User() to same-file class User", caller)
			assert.Empty(t, findCallEdges(g, caller, sameFileInit),
				"%s must not link parameter-shadowed User() to same-file User.__init__", caller)
		}

		assert.Len(t, findCallEdges(g, "pkg/test_params.py::call_unshadowed", sameFileClass), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_params.py::call_unshadowed", sameFileInit), 1)
	})

	t.Run("function-local import shadows same-file class without leaking to siblings", func(t *testing.T) {
		files := map[string]string{
			"pkg/__init__.py": "",
			"pkg/other.py": `class User:
    def __init__(self, name=""):
        self.name = name
`,
			"pkg/test_local_imports.py": `def call_abs_import():
    from pkg.other import User
    return User(name="i1")


def call_ext_import():
    from nonexistent_ext import User
    return User(name="i2")


def call_rel_import():
    from .other import User
    return User(name="i3")


def call_aliased_import():
    import pkg.other as User
    return User()


def call_unshadowed():
    return User(name="ok")


class User:
    def __init__(self, name=""):
        self.name = name
`,
		}
		g := indexPythonInitTestGraph(t, files)
		sameFileClass := "pkg/test_local_imports.py::User"
		sameFileInit := "pkg/test_local_imports.py::User.__init__"
		otherClass := "pkg/other.py::User"
		otherInit := "pkg/other.py::User.__init__"

		for _, caller := range []string{
			"pkg/test_local_imports.py::call_abs_import",
			"pkg/test_local_imports.py::call_ext_import",
			"pkg/test_local_imports.py::call_rel_import",
			"pkg/test_local_imports.py::call_aliased_import",
		} {
			assert.Empty(t, findCallEdges(g, caller, sameFileClass),
				"%s must not link locally imported User() to same-file class User", caller)
			assert.Empty(t, findCallEdges(g, caller, sameFileInit),
				"%s must not link locally imported User() to same-file User.__init__", caller)
		}

		// Local imports targeting pkg/other.py resolve to pkg/other.py::User and its __init__.
		assert.Len(t, findCallEdges(g, "pkg/test_local_imports.py::call_abs_import", otherClass), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_local_imports.py::call_abs_import", otherInit), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_local_imports.py::call_rel_import", otherClass), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_local_imports.py::call_rel_import", otherInit), 1)

		// Unshadowed sibling function still links cleanly to same-file User and User.__init__.
		assert.Len(t, findCallEdges(g, "pkg/test_local_imports.py::call_unshadowed", sameFileClass), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_local_imports.py::call_unshadowed", sameFileInit), 1)
	})

	t.Run("for, with, except, and comprehension bindings shadow same-file class", func(t *testing.T) {
		files := map[string]string{
			"pkg/test_bindings.py": `def call_for(factories):
    for User in factories:
        User(name="for")


def call_with(ctx):
    with ctx() as User:
        User(name="with")


def call_except():
    try:
        raise RuntimeError()
    except Exception as User:
        User()


def call_comp(factories):
    return [User(name="comp") for User in factories]


def call_unshadowed():
    return User(name="ok")


class User:
    def __init__(self, name=""):
        self.name = name
`,
		}
		g := indexPythonInitTestGraph(t, files)
		sameFileClass := "pkg/test_bindings.py::User"
		sameFileInit := "pkg/test_bindings.py::User.__init__"

		for _, caller := range []string{
			"pkg/test_bindings.py::call_for",
			"pkg/test_bindings.py::call_with",
			"pkg/test_bindings.py::call_except",
			"pkg/test_bindings.py::call_comp",
		} {
			assert.Empty(t, findCallEdges(g, caller, sameFileClass),
				"%s must not link bound User() to same-file class User", caller)
			assert.Empty(t, findCallEdges(g, caller, sameFileInit),
				"%s must not link bound User() to same-file User.__init__", caller)
		}

		assert.Len(t, findCallEdges(g, "pkg/test_bindings.py::call_unshadowed", sameFileClass), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_bindings.py::call_unshadowed", sameFileInit), 1)
	})

	t.Run("nested class does not leak to other functions or override relative import", func(t *testing.T) {
		files := map[string]string{
			"pkg/__init__.py": "",
			"pkg/models.py": `class User:
    def __init__(self, name=""):
        self.name = name
`,
			"pkg/test_nested_fixture.py": `from .models import User


def setup_classes():
    class User:
        def __init__(self, name=""):
            self.name = name
    return User(name="nested")


def test_uses_imported():
    return User(name="imported")
`,
			"pkg/test_nested_only.py": `def setup_classes():
    class User:
        def __init__(self, name=""):
            self.name = name
    return User(name="nested")


def test_unbound():
    return User(name="unbound")
`,
		}
		g := indexPythonInitTestGraph(t, files)

		assert.Empty(t, findCallEdges(g, "pkg/test_nested_fixture.py::test_uses_imported", "pkg/test_nested_fixture.py::User"))
		assert.Empty(t, findCallEdges(g, "pkg/test_nested_fixture.py::test_uses_imported", "pkg/test_nested_fixture.py::User.__init__"))
		assert.Len(t, findCallEdges(g, "pkg/test_nested_fixture.py::test_uses_imported", "pkg/models.py::User"), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_nested_fixture.py::test_uses_imported", "pkg/models.py::User.__init__"), 1)

		assert.Empty(t, findCallEdges(g, "pkg/test_nested_only.py::setup_classes", "pkg/test_nested_only.py::User"))
		assert.Empty(t, findCallEdges(g, "pkg/test_nested_only.py::test_unbound", "pkg/test_nested_only.py::User"))
		assert.Empty(t, findCallEdges(g, "pkg/test_nested_only.py::test_unbound", "pkg/test_nested_only.py::User.__init__"))
	})

	t.Run("global declaration keeps read-only module class and blocks reassigned global", func(t *testing.T) {
		files := map[string]string{
			"pkg/test_global_read.py": `def call_global():
    global User
    return User(name="ok")


class User:
    def __init__(self, name=""):
        self.name = name
`,
			"pkg/test_global_rebind.py": `def call_rebound(factory):
    global User
    User = factory
    return User(name="rebound")


class User:
    def __init__(self, name=""):
        self.name = name
`,
		}
		g := indexPythonInitTestGraph(t, files)

		assert.Len(t, findCallEdges(g, "pkg/test_global_read.py::call_global", "pkg/test_global_read.py::User"), 1)
		assert.Len(t, findCallEdges(g, "pkg/test_global_read.py::call_global", "pkg/test_global_read.py::User.__init__"), 1)

		assert.Empty(t, findCallEdges(g, "pkg/test_global_rebind.py::call_rebound", "pkg/test_global_rebind.py::User"))
		assert.Empty(t, findCallEdges(g, "pkg/test_global_rebind.py::call_rebound", "pkg/test_global_rebind.py::User.__init__"))
	})
}
