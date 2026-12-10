package lsp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// pyFixture builds the Python file / import nodes and the per-name import
// edges scriptImportDirs reads, for a repo under prefix ("" = single repo).
type pyFixture struct {
	prefix string
	nodes  []*graph.Node
	edges  []*graph.Edge
	lines  map[string]int // next import line per file
}

func (f *pyFixture) id(rel string) string {
	if f.prefix == "" {
		return rel
	}
	return f.prefix + "/" + rel
}

func (f *pyFixture) file(rel string) {
	f.nodes = append(f.nodes, &graph.Node{ID: f.id(rel), Kind: graph.KindFile, FilePath: f.id(rel),
		RepoPrefix: f.prefix, Language: "python"})
}

// importName records `from <module> import <name>` in file rel. target is
// the definition the resolver landed the per-name edge on ("" when it
// could not bind it, as for a relative import, which emits no such edge).
//
// Each call is its own statement on the file's next line; the per-name
// edge sits one line below it, as a name in `from m import (\n name)` does.
func (f *pyFixture) importName(rel, module, target string) {
	if f.lines == nil {
		f.lines = map[string]int{}
	}
	f.lines[rel] += 2
	line := f.lines[rel]
	f.nodes = append(f.nodes, &graph.Node{ID: f.id(rel) + "::import::" + module, Kind: graph.KindImport,
		FilePath: f.id(rel), RepoPrefix: f.prefix, Language: "python", StartLine: line,
		Meta: map[string]any{"path": module}})
	if target != "" {
		f.edges = append(f.edges, &graph.Edge{From: f.id(rel), To: f.id(target), Kind: graph.EdgeImports,
			FilePath: f.id(rel), Line: line + 1})
	}
}

func TestScriptImportDirs(t *testing.T) {
	for _, prefix := range []string{"", "repo-a"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			f := &pyFixture{prefix: prefix}
			// gen/draw: a script imports its sibling module by bare name.
			f.file("gen/draw/icons.py")
			f.file("gen/draw/shapes.py")
			f.importName("gen/draw/icons.py", "shapes", "gen/draw/shapes.py::svg")
			// tools/gen: a script imports a sibling package's submodule.
			f.file("tools/gen/run.py")
			f.file("tools/gen/helpers/text.py")
			f.importName("tools/gen/run.py", "helpers.text", "tools/gen/helpers/text.py::wrap")
			// pkg: a real package importing itself absolutely, and relative
			// imports whose import nodes carry no dots. Neither qualifies.
			f.file("pkg/__init__.py")
			f.file("pkg/a.py")
			f.file("pkg/b.py")
			f.importName("pkg/a.py", "pkg.b", "pkg/b.py::f")
			f.importName("pkg/a.py", "b", "")
			// A script at the repo root never qualifies.
			f.file("main.py")
			f.file("util.py")
			f.importName("main.py", "util", "util.py::helper")

			assert.Equal(t, []string{"gen/draw", "tools/gen"}, scriptImportDirs(f.nodes, f.edges))
		})
	}
}

// A directory is dropped when adding it as a workspace-wide search path
// could rebind an import elsewhere: a module some file imports that is
// named like the standard library, like a top-level first-party module, or
// like a module of another qualifying directory. A shared name nobody
// imports (every script directory here holds a main.py) is harmless.
func TestScriptImportDirs_DropsShadowingDirs(t *testing.T) {
	f := &pyFixture{}
	script := func(dir, sibling string) {
		f.file(dir + "/main.py")
		f.file(dir + "/" + sibling + ".py")
		f.importName(dir+"/main.py", sibling, dir+"/"+sibling+".py::f")
	}
	script("keep", "keepmod")
	script("keep2", "keepmod2")
	script("stdlib", "json")  // shadows the standard library
	script("first", "app")    // shadows the root package app/
	script("srcclash", "lib") // shadows src/lib.py
	script("twin1", "shared") // two script dirs with one imported name
	script("twin2", "shared") // ...are both ambiguous
	f.file("app/__init__.py")
	f.file("src/lib.py")
	// A stdlib-named module nobody imports does not block its directory.
	f.file("keep2/types.py")

	assert.Equal(t, []string{"keep", "keep2"}, scriptImportDirs(f.nodes, f.edges))
}

// thirdPartyImport records `import <module>` in file rel that the resolver
// bound to a third-party module (to is the edge target it wrote).
func (f *pyFixture) thirdPartyImport(rel, module, to string) {
	if f.lines == nil {
		f.lines = map[string]int{}
	}
	f.lines[rel] += 2
	line := f.lines[rel]
	f.nodes = append(f.nodes, &graph.Node{ID: f.id(rel) + "::import::" + module, Kind: graph.KindImport,
		FilePath: f.id(rel), RepoPrefix: f.prefix, Language: "python", StartLine: line,
		Meta: map[string]any{"path": module}})
	f.edges = append(f.edges, &graph.Edge{From: f.id(rel), To: to, Kind: graph.EdgeImports,
		FilePath: f.id(rel), Line: line})
}

// Extra paths come before site-packages, so a script directory holding a
// module named like an installed package (its own yaml.py) would rebind
// every `import yaml` elsewhere in the repo. It is dropped when a file
// outside it imports that name as third-party. The sibling scripts' own
// statement-level `import yaml` lands on module::pypi:yaml too (the
// resolver cannot tell), so imports from inside the directory do not count.
func TestScriptImportDirs_DropsDirShadowingThirdPartyImport(t *testing.T) {
	for _, to := range []string{"module::pypi:yaml", "external::yaml", "external::yaml.loader"} {
		t.Run(to, func(t *testing.T) {
			f := &pyFixture{}
			f.file("scripts/run.py")
			f.file("scripts/yaml.py")
			f.importName("scripts/run.py", "yaml", "scripts/yaml.py::load")
			f.thirdPartyImport("scripts/run.py", "yaml", "module::pypi:yaml")
			f.file("tools/cfg.py")
			f.thirdPartyImport("tools/cfg.py", "yaml", to)
			assert.Empty(t, scriptImportDirs(f.nodes, f.edges))
		})
	}

	t.Run("only inside the dir", func(t *testing.T) {
		f := &pyFixture{}
		f.file("scripts/run.py")
		f.file("scripts/yaml.py")
		f.importName("scripts/run.py", "yaml", "scripts/yaml.py::load")
		f.thirdPartyImport("scripts/run.py", "yaml", "module::pypi:yaml")
		// A subdirectory runs with its own script dir, so it is outside.
		f.file("tools/cfg.py")
		f.thirdPartyImport("tools/cfg.py", "requests", "module::pypi:requests")
		assert.Equal(t, []string{"scripts"}, scriptImportDirs(f.nodes, f.edges))

		f.file("scripts/sub/x.py")
		f.thirdPartyImport("scripts/sub/x.py", "yaml", "module::pypi:yaml")
		assert.Empty(t, scriptImportDirs(f.nodes, f.edges), "a file in a subdirectory is outside the dir")
	})
}

func TestThirdPartyImportTop(t *testing.T) {
	for to, want := range map[string]string{
		"module::pypi:yaml":               "yaml",
		"external::yaml":                  "yaml",
		"external::google.protobuf":       "google",
		"external::.sibling":              "",
		"external::reader/src/pkg/cli":    "",
		"module::python:stdlib::json":     "",
		"unresolved::extern::shapes.D::D": "",
		"scripts/yaml.py::load":           "",
	} {
		assert.Equal(t, want, thirdPartyImportTop(to), to)
	}
}

func TestScriptImportDirs_ReadsModuleFromNodeIDWithoutMeta(t *testing.T) {
	f := &pyFixture{}
	f.file("scripts/run.py")
	f.file("scripts/common.py")
	f.importName("scripts/run.py", "common", "scripts/common.py::read")
	for _, n := range f.nodes {
		n.Meta = nil // a light store scan leaves Meta undecoded
	}
	assert.Equal(t, []string{"scripts"}, scriptImportDirs(f.nodes, f.edges))
}

func TestTyExtraPathsInitOptions(t *testing.T) {
	got := tyExtraPathsInitOptions(nil, []string{"/r/a", "/r/b"})
	assert.JSONEq(t, `{"configuration":{"environment":{"extra-paths":["/r/a","/r/b"]}}}`, string(got))

	// An operator's options are kept; an existing list keeps its order and
	// entries, and a directory already in it is not repeated.
	base := json.RawMessage(`{"logLevel":"debug","configuration":{"rules":{"x":"ignore"},"environment":{"python-version":"3.12","extra-paths":["/r/b","/own"]}}}`)
	got = tyExtraPathsInitOptions(base, []string{"/r/a", "/r/b"})
	assert.JSONEq(t, `{"logLevel":"debug","configuration":{"rules":{"x":"ignore"},"environment":{"python-version":"3.12","extra-paths":["/r/b","/own","/r/a"]}}}`, string(got))

	assert.Equal(t, base, tyExtraPathsInitOptions(base, nil), "no dirs leaves the options untouched")
	notObject := json.RawMessage(`["x"]`)
	assert.Equal(t, notObject, tyExtraPathsInitOptions(notObject, []string{"/r/a"}))
}

func TestTySpecTakesScriptSearchPaths(t *testing.T) {
	require.NotNil(t, SpecByName("ty").ScriptSearchPathOptions)
	for _, name := range []string{"pyright", "pyrefly"} {
		assert.Nil(t, SpecByName(name).ScriptSearchPathOptions, name)
	}
}

// searchPathSpec is a ty-shaped spec whose server is the scripted helper
// process; every initialize it receives appends its initializationOptions
// to the returned file.
func searchPathSpec(t *testing.T) (*ServerSpec, string) {
	t.Helper()
	dir := t.TempDir()
	optsFile := filepath.Join(dir, "init-options")
	return &ServerSpec{
		Name: "ty-test", Command: helperCommand(t), Args: helperArgs, Languages: []string{"python"},
		Extensions: []string{".py"}, ScriptSearchPathOptions: tyExtraPathsInitOptions,
		Env: []string{
			helperModeEnv + "=" + helperLSPGraceful, helperTranscriptEnv + "=" + filepath.Join(dir, "methods"),
			helperInitOptionsEnv + "=" + optsFile, "GORACE=" + os.Getenv("GORACE") + " atexit_sleep_ms=0",
		},
	}, optsFile
}

func readInitOptions(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func scriptImportGraph() *graph.Graph {
	g := graph.New()
	f := &pyFixture{}
	f.file("gen/draw/icons.py")
	f.file("gen/draw/shapes.py")
	f.importName("gen/draw/icons.py", "shapes", "gen/draw/shapes.py::svg")
	for _, n := range f.nodes {
		g.AddNode(n)
	}
	g.AddNode(&graph.Node{ID: "gen/draw/shapes.py::svg", Kind: graph.KindFunction, Name: "svg",
		FilePath: "gen/draw/shapes.py", Language: "python", StartLine: 1})
	for _, e := range f.edges {
		g.AddEdge(e)
	}
	return g
}

func extraPathsJSON(t *testing.T, dirs ...string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"configuration": map[string]any{"environment": map[string]any{"extra-paths": dirs}}})
	require.NoError(t, err)
	return string(b)
}

// The server is started before the pass (the router spawns it on acquire),
// so the first pass that finds script-import directories restarts it once
// with them; a pass that finds the same set leaves it running.
func TestApplyScriptSearchPaths_RestartsOnceWithDirs(t *testing.T) {
	spec, optsFile := searchPathSpec(t)
	root := t.TempDir()
	p := NewProviderFromSpec(spec, zap.NewNop())
	t.Cleanup(func() { _ = p.Close() })

	require.NoError(t, p.EnsureClient(root))
	first := p.Client()
	require.Equal(t, []string{"null"}, readInitOptions(t, optsFile))

	g := scriptImportGraph()
	p.applyScriptSearchPaths(g, "", root)
	require.NoError(t, p.ensureClient(root))
	assert.NotSame(t, first, p.Client(), "a live client with a different set is replaced")
	want := extraPathsJSON(t, filepath.Join(root, "gen", "draw"))
	got := readInitOptions(t, optsFile)
	require.Len(t, got, 2)
	assert.JSONEq(t, want, got[1])

	second := p.Client()
	p.applyScriptSearchPaths(g, "", root)
	require.NoError(t, p.ensureClient(root))
	assert.Same(t, second, p.Client(), "an unchanged set does not restart the server")
	assert.Len(t, readInitOptions(t, optsFile), 2)
}

// Passive attach reaches a server Gortex did not start: its options are not
// Gortex's to set, and restarting would only re-dial the same server.
func TestApplyScriptSearchPaths_SkipsPassiveConnect(t *testing.T) {
	spec, _ := searchPathSpec(t)
	p := NewProviderFromSpec(spec, zap.NewNop())
	p.connect = &ConnectSpec{Network: "tcp", Address: "127.0.0.1:1"}
	p.applyScriptSearchPaths(scriptImportGraph(), "", t.TempDir())
	assert.Nil(t, p.pendingSearchPaths())
}

// A provider the router starts after the first one was reaped initializes
// with the directories the earlier pass derived, without a restart.
func TestRouter_RemembersScriptSearchPathsAcrossProviders(t *testing.T) {
	spec, optsFile := searchPathSpec(t)
	root := t.TempDir()
	r := NewRouter(root, zap.NewNop()).WithIdleTimeout(time.Nanosecond)
	t.Cleanup(func() { _ = r.Close() })
	r.RegisterSpec(spec)

	p1, err := r.ForSpecWorkspace(spec, root)
	require.NoError(t, err)
	p1.applyScriptSearchPaths(scriptImportGraph(), "", root)
	require.NoError(t, p1.ensureClient(root))
	require.Len(t, readInitOptions(t, optsFile), 2) // spawn + one restart

	require.Eventually(t, func() bool { r.Reap(); return len(r.Stats()) == 0 }, 3*time.Second, time.Millisecond)
	p2, err := r.ForSpecWorkspace(spec, root)
	require.NoError(t, err)
	require.NotSame(t, p1, p2)
	got := readInitOptions(t, optsFile)
	require.Len(t, got, 3)
	assert.JSONEq(t, extraPathsJSON(t, filepath.Join(root, "gen", "draw")), got[2])
}
