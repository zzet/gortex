//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// setupUntestedFixture builds an indexed repo with one covered symbol, one
// uncovered symbol, and a test file so reachableFromTests has something to
// walk. Isolated from setupTestServer because the base fixture has no test
// files — every symbol would be trivially uncovered there.
func setupUntestedFixture(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()

	write := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}

	write("lib.go", `package lib

// Covered is called by TestCovered — test-reachable.
func Covered() int { return 42 }

// Uncovered has no test reaching it; should be flagged.
func Uncovered() int { return 7 }

// FanInTarget is called by Covered and Uncovered; useful for fan_in assertions.
func FanInTarget() int { return 1 }
`)
	write("lib_helpers.go", `package lib

func caller1() int { return FanInTarget() }
func caller2() int { return FanInTarget() + Covered() }
`)
	write("lib_test.go", `package lib

import "testing"

func TestCovered(t *testing.T) {
	if Covered() != 42 {
		t.Fatal("bad")
	}
}
`)

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()
	return srv
}

type untestedEntry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line"`
	FanIn    int    `json:"fan_in"`
}

type untestedResp struct {
	Untested        []untestedEntry `json:"untested"`
	TotalCandidates int             `json:"total_candidates"`
	TotalUncovered  int             `json:"total_uncovered"`
	CoverageRatio   float64         `json:"coverage_ratio"`
	Truncated       bool            `json:"truncated"`
}

func decodeUntested(t *testing.T, result *mcplib.CallToolResult) untestedResp {
	t.Helper()
	var resp untestedResp
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcplib.TextContent).Text), &resp))
	return resp
}

func TestGetUntestedSymbols_FlagsUncoveredSymbols(t *testing.T) {
	srv := setupUntestedFixture(t)

	result := callTool(t, srv, "get_untested_symbols", nil)
	require.False(t, result.IsError)
	resp := decodeUntested(t, result)

	// Uncovered must appear; Covered must NOT (TestCovered reaches it).
	names := make(map[string]bool)
	for _, e := range resp.Untested {
		names[e.Name] = true
	}
	assert.True(t, names["Uncovered"], "Uncovered function must be flagged; got: %+v", resp.Untested)
	assert.False(t, names["Covered"], "Covered function must NOT be flagged; got: %+v", resp.Untested)
}

func TestGetUntestedSymbols_ExcludesTestCodeItself(t *testing.T) {
	srv := setupUntestedFixture(t)

	result := callTool(t, srv, "get_untested_symbols", nil)
	resp := decodeUntested(t, result)

	// TestCovered is defined in a *_test.go file — it's test code, not a
	// candidate. It must never appear in the uncovered list.
	for _, e := range resp.Untested {
		assert.NotEqual(t, "TestCovered", e.Name,
			"test functions must be excluded from candidates")
		assert.NotContains(t, e.FilePath, "_test.go",
			"entries from test files leaked through: %+v", e)
	}
}

func TestGetUntestedSymbols_RankedByFanIn(t *testing.T) {
	srv := setupUntestedFixture(t)

	result := callTool(t, srv, "get_untested_symbols", nil)
	resp := decodeUntested(t, result)

	// Ranking contract: fan_in strictly non-increasing.
	for i := 0; i+1 < len(resp.Untested); i++ {
		assert.GreaterOrEqual(t,
			resp.Untested[i].FanIn,
			resp.Untested[i+1].FanIn,
			"entries must be sorted by fan_in descending")
	}
}

func TestGetUntestedSymbols_MinFanInFilter(t *testing.T) {
	srv := setupUntestedFixture(t)

	result := callTool(t, srv, "get_untested_symbols", map[string]any{
		"min_fan_in": 1,
	})
	resp := decodeUntested(t, result)

	for _, e := range resp.Untested {
		assert.GreaterOrEqual(t, e.FanIn, 1,
			"min_fan_in=1 must exclude symbols with fan_in=0")
	}
}

func TestGetUntestedSymbols_CoverageRatioInRange(t *testing.T) {
	srv := setupUntestedFixture(t)

	result := callTool(t, srv, "get_untested_symbols", nil)
	resp := decodeUntested(t, result)

	assert.GreaterOrEqual(t, resp.CoverageRatio, 0.0)
	assert.LessOrEqual(t, resp.CoverageRatio, 1.0)
	assert.Greater(t, resp.TotalCandidates, 0)
}

func TestGetUntestedSymbols_FilePrefix(t *testing.T) {
	srv := setupUntestedFixture(t)

	// Prefix that matches nothing should yield zero candidates and zero
	// uncovered — still a valid well-shaped response.
	result := callTool(t, srv, "get_untested_symbols", map[string]any{
		"file_prefix": "nonexistent/",
	})
	resp := decodeUntested(t, result)
	assert.Equal(t, 0, resp.TotalCandidates)
	assert.Equal(t, 0, resp.TotalUncovered)
	assert.Empty(t, resp.Untested)
}

// Test code is classified the way the indexer classifies it (graph.NodeIsTest:
// the is_test stamp, then testpath.IsTestFile), not by a substring of the path.
// So a pytest helper under tests/ is test code whose calls prove coverage, a
// production package whose name merely contains "test_" (a pytest plugin) is
// still a candidate, and a Rust #[test] function in a production file is a test
// rather than an untested candidate.
func TestGetUntestedSymbols_ClassifiesTestCodeLikeTheIndexer(t *testing.T) {
	cases := []struct {
		name           string
		files          map[string]string
		wantCandidates int
		wantFlagged    []string
	}{
		{
			name: "python tests/ helper and pytest_ package",
			files: map[string]string{
				"pytest_demo/__init__.py": "",
				"pytest_demo/plugin.py":   "def make_default():\n    return {}\n\n\ndef unused():\n    return 1\n",
				"tests/conftest.py":       "from pytest_demo.plugin import make_default\n\n\ndef default_model():\n    return make_default()\n",
				"tests/test_plugin.py":    "def test_model(default_model):\n    assert default_model == {}\n",
			},
			wantCandidates: 2,
			wantFlagged:    []string{"pytest_demo/plugin.py::unused"},
		},
		{
			name: "rust #[test] in a production file",
			files: map[string]string{
				"src/lib.rs": "pub fn parse() -> i32 {\n    1\n}\n\npub fn unused() -> i32 {\n    2\n}\n\n" +
					"#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn parses_one() {\n        assert_eq!(parse(), 1);\n    }\n}\n",
			},
			wantCandidates: 2,
			wantFlagged:    []string{"src/lib.rs::unused"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range tc.files {
				path := filepath.Join(dir, filepath.FromSlash(name))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
			}
			g := graph.New()
			idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)
			srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

			resp := decodeUntested(t, callTool(t, srv, "get_untested_symbols", nil))
			var flagged []string
			for _, e := range resp.Untested {
				flagged = append(flagged, e.FilePath+"::"+e.Name)
			}
			assert.Equal(t, tc.wantCandidates, resp.TotalCandidates, "flagged: %v", flagged)
			assert.Equal(t, tc.wantFlagged, flagged)
		})
	}
}

// The issue's reproduction: stdlib symbols the external-call pass mints for
// the calls in lib.go are not first-party code, so they are neither listed
// nor counted, and coverage_ratio covers only the repository's functions.
func TestGetUntestedSymbols_SkipsExternalSymbols(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	write("go.mod", "module example.com/lib\n\ngo 1.22\n")
	write("lib.go", `package lib

import (
	"fmt"
	"strings"
)

func Covered() int { return 42 }

func Uncovered() { fmt.Println(strings.ToUpper("x")) }
`)
	write("lib_test.go", `package lib

import "testing"

func TestCovered(t *testing.T) { _ = Covered() }
`)
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()

	externals := 0
	for _, n := range g.AllNodes() {
		if n.Kind == graph.KindFunction && graph.IsExternalOrStub(n) {
			externals++
		}
	}
	require.Positive(t, externals, "the fixture must produce external symbols for this test to mean anything")

	resp := decodeUntested(t, callTool(t, srv, "get_untested_symbols", nil))
	var names []string
	for _, e := range resp.Untested {
		names = append(names, e.Name)
	}
	assert.Equal(t, []string{"Uncovered"}, names)
	assert.Equal(t, 2, resp.TotalCandidates)
	assert.Equal(t, 1, resp.TotalUncovered)
	assert.InDelta(t, 0.5, resp.CoverageRatio, 1e-9)
}

func TestGetUntestedSymbols_PythonConstructorCallsCoverInit(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"pkg/__init__.py": "",
		"pkg/models.py": `class Direct:
    def __init__(self, x=0):
        self.x = x

    def ping(self):
        return self.x


class Base:
    def __init__(self, label=""):
        self.label = label


class Child(Base):
    def describe(self):
        return self.label


class Uncalled:
    def __init__(self):
        self.ready = True
`,
		"pkg/tests/test_models.py": `from pkg.models import Child, Direct, Uncalled


def annotate_only(x: Uncalled):
    return x


def test_constructors():
    d = Direct(1)
    assert d.ping() == 1
    c = Child("ok")
    assert c.describe() == "ok"
`,
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	}

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)

	resp := decodeUntested(t, callTool(t, srv, "get_untested_symbols", nil))
	var flagged []string
	for _, e := range resp.Untested {
		flagged = append(flagged, e.ID)
	}
	assert.Equal(t, []string{"pkg/models.py::Uncalled.__init__"}, flagged,
		"Direct.__init__ and inherited Base.__init__ must be covered by constructor calls, while type-annotated Uncalled.__init__ stays uncovered")
}

func TestGetUntestedSymbols_PythonBaseInitIncrementalReindex(t *testing.T) {
	setup := func(t *testing.T) (string, string, string, *graph.Graph, *indexer.Indexer, *Server) {
		t.Helper()
		dir := t.TempDir()
		basePath := filepath.Join(dir, "pkg", "base.py")
		childPath := filepath.Join(dir, "pkg", "child.py")
		files := map[string]string{
			"pkg/__init__.py": "",
			"pkg/base.py": `class Base:
    def __init__(self, label=""):
        self.label = label


class LaterBase:
    pass
`,
			"pkg/child.py": `from pkg.base import Base, LaterBase


class Child(Base):
    def describe(self):
        return self.label


class LaterChild(LaterBase):
    def ping(self):
        return 1
`,
			"pkg/tests/test_child.py": `from pkg.child import Child, LaterChild


def test_subclasses():
    c = Child("ok")
    assert c.describe() == "ok"
    lc = LaterChild()
    assert lc.ping() == 1
`,
		}
		for name, body := range files {
			p := filepath.Join(dir, filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
		}

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
		return dir, basePath, childPath, g, idx, srv
	}

	callTargetsAtLine := func(g *graph.Graph, callerID string, line int) []string {
		var targets []string
		for _, e := range g.GetOutEdges(callerID) {
			if e != nil && e.Kind == graph.EdgeCalls && e.Line == line {
				targets = append(targets, e.To)
			}
		}
		return targets
	}

	assertNoUnresolvedInit := func(t *testing.T, g *graph.Graph) {
		t.Helper()
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e != nil {
				assert.NotEqual(t, "unresolved::__init__", e.To,
					"stale unresolved::__init__ edge from %s:%d", e.From, e.Line)
			}
		}
	}

	const callerID = "pkg/tests/test_child.py::test_subclasses"

	t.Run("modify_base_and_add_later_init", func(t *testing.T) {
		dir, basePath, _, g, idx, srv := setup(t)

		before := decodeUntested(t, callTool(t, srv, "get_untested_symbols", nil))
		assert.Empty(t, before.Untested, "Base.__init__ should be covered via Child() on initial index")

		// Modify Base.__init__ and add LaterBase.__init__ in pkg/base.py only, then
		// run an incremental re-index of pkg/base.py.
		updatedBase := `class Base:
    def __init__(self, label="", tag="v2"):
        self.label = label
        self.tag = tag


class LaterBase:
    def __init__(self):
        self.ready = True
`
		require.NoError(t, os.WriteFile(basePath, []byte(updatedBase), 0o644))
		_, err := idx.IncrementalReindexPaths(dir, []string{basePath})
		require.NoError(t, err)
		require.NotNil(t, g.GetNode("pkg/base.py::Base.__init__"))
		require.NotNil(t, g.GetNode("pkg/base.py::LaterBase.__init__"))

		assert.ElementsMatch(t,
			[]string{"pkg/child.py::Child", "pkg/base.py::Base.__init__"},
			callTargetsAtLine(g, callerID, 5),
			"line 5 Child() call must reach only Child and Base.__init__")
		assert.ElementsMatch(t,
			[]string{"pkg/child.py::LaterChild", "pkg/base.py::LaterBase.__init__"},
			callTargetsAtLine(g, callerID, 7),
			"line 7 LaterChild() call must reach only LaterChild and LaterBase.__init__")
		assertNoUnresolvedInit(t, g)

		after := decodeUntested(t, callTool(t, srv, "get_untested_symbols", nil))
		var flagged []string
		for _, e := range after.Untested {
			flagged = append(flagged, e.ID)
		}
		assert.Empty(t, flagged,
			"incremental re-index of pkg/base.py must preserve Base.__init__ coverage and synthesize LaterBase.__init__ coverage from unchanged subclass callers")
	})

	t.Run("remove_base_init", func(t *testing.T) {
		dir, basePath, _, g, idx, _ := setup(t)

		assert.ElementsMatch(t,
			[]string{"pkg/child.py::Child", "pkg/base.py::Base.__init__"},
			callTargetsAtLine(g, callerID, 5))

		// Remove Base.__init__ from pkg/base.py and incrementally re-index.
		removedBaseInit := `class Base:
    pass


class LaterBase:
    pass
`
		require.NoError(t, os.WriteFile(basePath, []byte(removedBaseInit), 0o644))
		_, err := idx.IncrementalReindexPaths(dir, []string{basePath})
		require.NoError(t, err)
		require.Nil(t, g.GetNode("pkg/base.py::Base.__init__"))

		assert.ElementsMatch(t,
			[]string{"pkg/child.py::Child"},
			callTargetsAtLine(g, callerID, 5),
			"removing Base.__init__ must leave Child() reaching no __init__")
		assertNoUnresolvedInit(t, g)
	})

	t.Run("add_child_init", func(t *testing.T) {
		dir, _, childPath, g, idx, _ := setup(t)

		assert.ElementsMatch(t,
			[]string{"pkg/child.py::Child", "pkg/base.py::Base.__init__"},
			callTargetsAtLine(g, callerID, 5))

		// Add Child.__init__ in pkg/child.py and incrementally re-index.
		updatedChild := `from pkg.base import Base, LaterBase


class Child(Base):
    def __init__(self, label=""):
        self.label = label

    def describe(self):
        return self.label


class LaterChild(LaterBase):
    def ping(self):
        return 1
`
		require.NoError(t, os.WriteFile(childPath, []byte(updatedChild), 0o644))
		_, err := idx.IncrementalReindexPaths(dir, []string{childPath})
		require.NoError(t, err)
		require.NotNil(t, g.GetNode("pkg/child.py::Child.__init__"))

		assert.ElementsMatch(t,
			[]string{"pkg/child.py::Child", "pkg/child.py::Child.__init__"},
			callTargetsAtLine(g, callerID, 5),
			"adding Child.__init__ must drop the old Base.__init__ edge and reach only Child and Child.__init__")
		assertNoUnresolvedInit(t, g)
	})
}
