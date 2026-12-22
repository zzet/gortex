package lsp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

const buildServerOptInEnv = "GORTEX_ALLOW_LOCAL_BUILD_SERVERS"

// writeBuildServerConfig drops a Build Server Protocol config at rel under root.
func writeBuildServerConfig(t *testing.T, root, rel string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"name":"x","argv":["x"],"version":"1","bspVersion":"2.0","languages":["swift"]}`), 0o644))
}

// TestDialOrSpawn_SourceKitBuildServerGate pins the spawn path: sourcekit-lsp is
// not started in a workspace that carries a build server config unless the
// operator opted in, and the check runs on every spawn so a config that appears
// after a successful start is caught on the next restart.
func TestDialOrSpawn_SourceKitBuildServerGate(t *testing.T) {
	root := t.TempDir()
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	useHelper(t, helperLSPGraceful, 0)
	p := NewProvider(helperCommand(t), helperArgs, []string{"swift"}, true, 2, zap.NewNop())
	p.spec = &ServerSpec{Name: "sourcekit-lsp", Languages: []string{"swift"}, Extensions: []string{".swift"}}

	// No config: the server starts as before.
	c, err := p.dialOrSpawn(root)
	require.NoError(t, err)
	_ = c.Shutdown()
	require.NotNil(t, c.transport.(*SpawnTransport).cmd.ProcessState)

	// The config appears after the first start: the restart is refused.
	writeBuildServerConfig(t, root, "buildServer.json")
	c, err = p.dialOrSpawn(root)
	if c != nil {
		_ = c.Shutdown()
	}
	require.Error(t, err, "sourcekit-lsp must not start beside a build server config")
	assert.Contains(t, err.Error(), buildServerOptInEnv, "the refusal must name the opt-in variable")

	// The operator opt-in restores the spawn.
	t.Setenv(buildServerOptInEnv, "1")
	c, err = p.dialOrSpawn(root)
	require.NoError(t, err)
	_ = c.Shutdown()
	require.NotNil(t, c.transport.(*SpawnTransport).cmd.ProcessState)

	// A config in an additional workspace folder is refused the same way.
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	clean, extra := t.TempDir(), t.TempDir()
	writeBuildServerConfig(t, extra, ".bsp/x.json")
	p.workspaceFolders = []string{extra}
	c, err = p.dialOrSpawn(clean)
	if c != nil {
		_ = c.Shutdown()
	}
	require.Error(t, err, "an advertised workspace folder is searched too")

	// Other servers are never gated by the file.
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	other := NewProvider(helperCommand(t), helperArgs, []string{"go"}, true, 2, zap.NewNop())
	other.spec = &ServerSpec{Name: "gopls", Languages: []string{"go"}, Extensions: []string{".go"}}
	c, err = other.dialOrSpawn(root)
	require.NoError(t, err)
	_ = c.Shutdown()
	require.NotNil(t, c.transport.(*SpawnTransport).cmd.ProcessState)
}

// swiftFixture is a one-file Swift repo with a single function node.
func swiftFixture(t *testing.T, rel string) (string, graph.Store) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("func target() {}\n"), 0o644))
	g := graph.New()
	g.AddNode(&graph.Node{ID: rel + "::target", Kind: graph.KindFunction, Name: "target",
		FilePath: rel, StartLine: 1, EndLine: 1, Language: "swift"})
	return root, g
}

// TestLSP_Enrich_SkipsSourceKitWithBuildServerConfig pins the enrichment
// preflight: the pass reports itself skipped with a reason instead of failing,
// and nothing reaches the server.
func TestLSP_Enrich_SkipsSourceKitWithBuildServerConfig(t *testing.T) {
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	root, g := swiftFixture(t, "Sources/a.swift")
	writeBuildServerConfig(t, root, ".bsp/tool.json")

	server := newInstrumentedServer()
	p, cleanup := providerWithInstrumentedServer(t, server, []string{"swift"}, 2)
	defer cleanup()
	p.spec = &ServerSpec{Name: "sourcekit-lsp", Languages: []string{"swift"}, Extensions: []string{".swift"}}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, err := p.EnrichRepoContext(ctx, g, "", root, nil)
	require.NoError(t, err, "a refused build server config skips the pass, it does not fail it")
	require.NotNil(t, result)
	assert.Contains(t, result.DegradedReason, buildServerOptInEnv)
	assert.Contains(t, result.DegradedReason, ".bsp/tool.json")
	_, opens, _ := server.stats()
	assert.Zero(t, opens, "no document may be opened while the pass is skipped")
}

// TestOpenDocument_SourceKitRefusesBesideNewBuildServerConfig pins the
// per-document check: a config written into a subdirectory after the server
// started is caught before a Swift file under it is opened, since opening it
// would make the running server discover that directory as a workspace.
func TestOpenDocument_SourceKitRefusesBesideNewBuildServerConfig(t *testing.T) {
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	root, _ := swiftFixture(t, "pkg/sub/a.swift")
	require.NoError(t, os.WriteFile(filepath.Join(root, "b.swift"), []byte("func b() {}\n"), 0o644))

	server := newInstrumentedServer()
	p, cleanup := providerWithInstrumentedServer(t, server, []string{"swift"}, 2)
	defer cleanup()
	p.spec = &ServerSpec{Name: "sourcekit-lsp", Languages: []string{"swift"}, Extensions: []string{".swift"}}

	writeBuildServerConfig(t, root, "pkg/buildServer.json")
	err := p.openDocument(root, "pkg/sub/a.swift")
	require.Error(t, err)
	assert.Contains(t, err.Error(), buildServerOptInEnv)

	// A file outside the config's directory still opens.
	require.NoError(t, p.openDocument(root, "b.swift"))

	require.Eventually(t, func() bool { _, opens, _ := server.stats(); return opens >= 1 }, 2*time.Second, 10*time.Millisecond)
	assert.False(t, server.wasOpened(pathToURI(filepath.Join(root, "pkg", "sub", "a.swift"))))
}

// TestLocalBuildServerRefusal pins the spawn decision: only sourcekit-lsp is
// gated, only by a Build Server Protocol config anywhere in the workspace
// outside .git, and the daemon-environment opt-in lifts it.
func TestLocalBuildServerRefusal(t *testing.T) {
	cases := []struct {
		name    string
		files   []string
		spec    string
		command string
		args    []string
		optIn   string
		refused bool
		cfg     string
	}{
		{name: "no config", spec: "sourcekit-lsp", command: "sourcekit-lsp"},
		{name: "root buildServer.json", files: []string{"buildServer.json"}, spec: "sourcekit-lsp", command: "sourcekit-lsp", refused: true, cfg: "buildServer.json"},
		{name: "bsp connection file", files: []string{".bsp/tool.json"}, command: "sourcekit-lsp", refused: true, cfg: ".bsp/tool.json"},
		{name: "any file in .bsp", files: []string{".bsp/README.md"}, command: "sourcekit-lsp", refused: true, cfg: ".bsp/README.md"},
		{name: "nested config is left to the per-document check", files: []string{"Packages/App/buildServer.json"}, command: "sourcekit-lsp"},
		{name: "inside .git ignored", files: []string{".git/buildServer.json"}, command: "sourcekit-lsp"},
		{name: "absolute command path", files: []string{"buildServer.json"}, command: "/usr/bin/sourcekit-lsp", refused: true, cfg: "buildServer.json"},
		{name: "windows command path", files: []string{"buildServer.json"}, command: `C:\Swift\bin\sourcekit-lsp.exe`, refused: true, cfg: "buildServer.json"},
		{name: "xcrun launcher", files: []string{"buildServer.json"}, command: "xcrun", args: []string{"sourcekit-lsp"}, refused: true, cfg: "buildServer.json"},
		{name: "xcrun with a toolchain flag", files: []string{"buildServer.json"}, command: "xcrun", args: []string{"--toolchain", "swift", "sourcekit-lsp"}, refused: true, cfg: "buildServer.json"},
		{name: "env launcher", files: []string{"buildServer.json"}, command: "/usr/bin/env", args: []string{"FOO=1", "/opt/swift/bin/sourcekit-lsp"}, refused: true, cfg: "buildServer.json"},
		{name: "swiftly launcher", files: []string{"buildServer.json"}, command: "swiftly", args: []string{"run", "sourcekit-lsp"}, refused: true, cfg: "buildServer.json"},
		{name: "opt-in", files: []string{"buildServer.json"}, command: "sourcekit-lsp", optIn: "1"},
		{name: "opt-in true", files: []string{"buildServer.json"}, command: "sourcekit-lsp", optIn: "true"},
		{name: "opt-in other value ignored", files: []string{"buildServer.json"}, command: "sourcekit-lsp", optIn: "yes please", refused: true, cfg: "buildServer.json"},
		{name: "other server", files: []string{"buildServer.json", ".bsp/x.json"}, spec: "clangd", command: "clangd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(AllowLocalBuildServersEnv, tc.optIn)
			root := t.TempDir()
			for _, f := range tc.files {
				writeBuildServerConfig(t, root, f)
			}
			reason, refused := localBuildServerRefusal(tc.spec, tc.command, tc.args, root)
			assert.Equal(t, tc.refused, refused)
			if tc.refused {
				assert.Contains(t, reason, tc.cfg)
				assert.Contains(t, reason, AllowLocalBuildServersEnv)
			} else {
				assert.Empty(t, reason)
			}
		})
	}
}

// TestBuildServerConfigInAncestors pins the per-document lookup: the file's
// directory and every directory above it up to the root, nothing beside or
// above the root.
func TestBuildServerConfigInAncestors(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "repo")
	file := filepath.Join(root, "a", "b", "x.swift")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))

	writeBuildServerConfig(t, parent, "buildServer.json") // above the root: not this repo's
	writeBuildServerConfig(t, root, "c/buildServer.json") // a sibling directory
	assert.Empty(t, buildServerConfigInAncestors(root, file, nil))

	writeBuildServerConfig(t, root, "a/.bsp/s.json")
	assert.Equal(t, "a/.bsp/s.json", buildServerConfigInAncestors(root, file, nil))

	writeBuildServerConfig(t, root, "a/b/buildServer.json")
	assert.Equal(t, "a/b/buildServer.json", buildServerConfigInAncestors(root, file, nil))

	other := filepath.Join(root, "top.swift")
	writeBuildServerConfig(t, root, "buildServer.json")
	assert.Equal(t, "buildServer.json", buildServerConfigInAncestors(root, other, nil))
}

// TestBuildServerConfigInAncestorsThroughLinks pins that a root passed as a
// symlink and a document spelled through its resolved path (or the other way
// round) still find the config, and that the per-pass memo is filled.
func TestBuildServerConfigInAncestorsThroughLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need elevated rights on Windows")
	}
	real, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeBuildServerConfig(t, real, "pkg/.bsp/conn")
	require.NoError(t, os.MkdirAll(filepath.Join(real, "pkg", "src"), 0o755))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(real, link))

	memo := map[string]string{}
	assert.Equal(t, "pkg/.bsp/conn", buildServerConfigInAncestors(link, filepath.Join(real, "pkg", "src", "a.swift"), memo))
	assert.NotEmpty(t, memo)
	assert.Equal(t, "pkg/.bsp/conn", buildServerConfigInAncestors(real, filepath.Join(link, "pkg", "src", "a.swift"), nil))
}

// TestBuildServerMemoKeepsOnlyPositives pins that a directory checked once and
// found clean is checked again: a config written into it later in the same
// pass is still caught.
func TestBuildServerMemoKeepsOnlyPositives(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "pkg", "a.swift")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	memo := map[string]string{}
	assert.Empty(t, buildServerConfigInAncestors(root, file, memo))
	writeBuildServerConfig(t, root, "pkg/buildServer.json")
	assert.Equal(t, "pkg/buildServer.json", buildServerConfigInAncestors(root, file, memo))
}

// TestSourceKitSpecIsGated keeps the shipped registry entry on the gated name.
func TestSourceKitSpecIsGated(t *testing.T) {
	for i := range Servers {
		if Servers[i].Languages[0] == "swift" {
			assert.True(t, isSourceKitServer(Servers[i].Name, Servers[i].Command, Servers[i].Args))
			return
		}
	}
	t.Fatal("no swift server in the registry")
}

// spawnRefused reports whether dialOrSpawn refused to start p in root.
func spawnRefused(t *testing.T, p *Provider, root string) bool {
	t.Helper()
	c, err := p.dialOrSpawn(root)
	if c != nil {
		_ = c.Shutdown()
		require.NotNil(t, c.transport.(*SpawnTransport).cmd.ProcessState)
	}
	if err != nil {
		require.Contains(t, err.Error(), buildServerOptInEnv)
		return true
	}
	return false
}

// TestDialOrSpawn_BuildServerConfigShapes pins the shapes sourcekit-lsp itself
// reads: any file in .bsp/ (no extension filter), a .bsp that is a symlink to
// a directory, and a workspace root passed through a symlink. A server is
// gated when it serves Swift, whatever its launcher.
func TestDialOrSpawn_BuildServerConfigShapes(t *testing.T) {
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	useHelper(t, helperLSPGraceful, 0)
	swift := func() *Provider {
		p := NewProvider(helperCommand(t), helperArgs, []string{"swift"}, true, 2, zap.NewNop())
		p.spec = &ServerSpec{Name: "sourcekit-lsp", Languages: []string{"swift"}, Extensions: []string{".swift"}}
		return p
	}

	t.Run("non-json file in .bsp", func(t *testing.T) {
		root := t.TempDir()
		writeBuildServerConfig(t, root, ".bsp/connection")
		assert.True(t, spawnRefused(t, swift(), root))
	})
	t.Run("symlinked .bsp directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory symlinks need elevated rights on Windows")
		}
		root := t.TempDir()
		writeBuildServerConfig(t, root, "conf/tool.json")
		require.NoError(t, os.Symlink(filepath.Join(root, "conf"), filepath.Join(root, ".bsp")))
		assert.True(t, spawnRefused(t, swift(), root))
	})
	t.Run("root passed through a symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory symlinks need elevated rights on Windows")
		}
		real := t.TempDir()
		writeBuildServerConfig(t, real, "buildServer.json")
		link := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(real, link))
		assert.True(t, spawnRefused(t, swift(), link))
	})
	t.Run("any server that serves swift", func(t *testing.T) {
		root := t.TempDir()
		writeBuildServerConfig(t, root, "buildServer.json")
		p := NewProvider(helperCommand(t), helperArgs, []string{"swift"}, true, 2, zap.NewNop())
		assert.True(t, spawnRefused(t, p, root), "a launcher that does not name sourcekit-lsp is still gated by language")
	})
	t.Run("nested config does not gate the whole workspace", func(t *testing.T) {
		root := t.TempDir()
		writeBuildServerConfig(t, root, "testdata/pkg/buildServer.json")
		assert.False(t, spawnRefused(t, swift(), root), "a nested config is handled per document, not by refusing the server")
	})
}

// TestLSP_Enrich_NestedBuildServerConfigSkipsOnlyThatSubtree pins the
// enrichment path's per-document check: the documents the pass opens go
// through the doc session, so a Swift file under a directory with its own
// build server config is never opened, while the rest of the repository is
// still enriched.
func TestLSP_Enrich_NestedBuildServerConfigSkipsOnlyThatSubtree(t *testing.T) {
	t.Setenv(buildServerOptInEnv, "")
	t.Setenv(SwiftTrustBuildEnv, "1") // the build server gate applies to a server the user turned on
	t.Setenv("GORTEX_LSP_SWEEP", "full")
	root := t.TempDir()
	g := graph.New()
	for _, rel := range []string{"App/main.swift", "Vendor/pkg/lib.swift"} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("func target() {}\n"), 0o644))
		g.AddNode(&graph.Node{ID: rel + "::target", Kind: graph.KindFunction, Name: "target",
			FilePath: rel, StartLine: 1, EndLine: 1, Language: "swift"})
	}
	writeBuildServerConfig(t, root, "Vendor/.bsp/x")

	server := newInstrumentedServer()
	server.handle("textDocument/hover", func(json.RawMessage) (any, *jsonRPCError) { return nil, nil })
	p, cleanup := providerWithInstrumentedServer(t, server, []string{"swift"}, 2)
	defer cleanup()
	p.spec = &ServerSpec{Name: "sourcekit-lsp", Languages: []string{"swift"}, Extensions: []string{".swift"}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := p.EnrichRepoContext(ctx, g, "", root, nil)
	require.NoError(t, err)
	assert.True(t, server.wasOpened(pathToURI(filepath.Join(root, "App", "main.swift"))), "the rest of the repository is still enriched")
	assert.False(t, server.wasOpened(pathToURI(filepath.Join(root, "Vendor", "pkg", "lib.swift"))), "a file under a nested build server config is never opened")
}
