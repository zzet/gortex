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

// A decorator (`@setup`) leaves a node of its name that every use shares and
// that carries the path of one of them. It isn't a class: the call of the
// decorator still ends at its function, in the file with that path and in one
// that imports from it.
func TestPythonDecoratorCallKeepsItsFunction(t *testing.T) {
	g := indexPythonInitTestGraph(t, map[string]string{
		"pkg/__init__.py": "",
		"pkg/scaffold.py": "def setup(f):\n    return f\n",
		"pkg/app.py":      "from .scaffold import setup\n\n\nclass App:\n    @setup\n    def run(self):\n        pass\n",
		"pkg/blue.py":     "from .app import App\nfrom .scaffold import setup\n\n\nclass Blue:\n    @setup\n    def run(self):\n        return App()\n",
	})
	require.NotNil(t, g.GetNode("annotation::python::setup"), "the case needs the shared node")
	for _, file := range []string{"pkg/app.py", "pkg/blue.py"} {
		var to []string
		for _, e := range g.GetOutEdges(file) {
			if e.Kind == graph.EdgeCalls {
				to = append(to, e.To)
			}
		}
		assert.Equal(t, []string{"pkg/scaffold.py::setup"}, to, "calls of %s", file)
	}
	assert.Len(t, findCallEdges(g, "pkg/blue.py::Blue.run", "pkg/app.py::App"), 1, "a class is still found")
}

// A file can import a function from one module (`from .testing import Column`)
// and something else from the module of a class with the same name. The import
// doesn't tell which of the two the file means, so the call isn't given to the
// class.
func TestPythonImportedFunctionKeepsItsCallNextToAClassOfTheName(t *testing.T) {
	g := indexPythonInitTestGraph(t, map[string]string{
		"pkg/__init__.py":     "",
		"pkg/sql/schema.py":   "BLANK = 1\n\n\nclass Column:\n    def __init__(self, name):\n        self.name = name\n",
		"pkg/testing.py":      "def Column(name):\n    return name\n",
		"pkg/suite/tables.py": "from ..sql.schema import BLANK\nfrom ..testing import Column\n\n\ndef define():\n    return Column(BLANK)\n",
		"pkg/plain.py":        "from .sql.schema import Column\n\n\ndef define():\n    return Column(1)\n",
	})
	assert.Empty(t, findCallEdges(g, "pkg/suite/tables.py::define", "pkg/sql/schema.py::Column"))
	assert.Empty(t, findCallEdges(g, "pkg/suite/tables.py::define", "pkg/sql/schema.py::Column.__init__"))
	assert.Len(t, findCallEdges(g, "pkg/suite/tables.py::define", "pkg/testing.py::Column"), 1)
	assert.Len(t, findCallEdges(g, "pkg/plain.py::define", "pkg/sql/schema.py::Column"), 1)
	assert.Len(t, findCallEdges(g, "pkg/plain.py::define", "pkg/sql/schema.py::Column.__init__"), 1)
}
