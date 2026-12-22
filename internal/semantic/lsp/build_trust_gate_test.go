package lsp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// The trust variables are spelled out here so these tests pin the names the
// documentation gives operators.
const (
	swiftTrustEnvName  = "GORTEX_LSP_SWIFT_TRUST_BUILD"
	rustTrustEnvName   = "GORTEX_LSP_RUST_TRUST_BUILD"
	kotlinTrustEnvName = "GORTEX_LSP_KOTLIN_TRUST_BUILD"
	elixirTrustEnvName = "GORTEX_LSP_ELIXIR_TRUST_BUILD"
	allTrustEnvName    = "GORTEX_LSP_TRUST_BUILD"
)

// clearBuildTrustEnv unsets every trust variable for the test and points the
// user config at an empty file of the test's own, so no machine setting leaks
// in. It returns that config path.
func clearBuildTrustEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	cfg := filepath.Join(dir, "gortex", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg), 0o700))
	for _, name := range []string{
		swiftTrustEnvName, rustTrustEnvName, kotlinTrustEnvName, elixirTrustEnvName, allTrustEnvName,
		"GORTEX_LSP_RUBY_TRUST_BUILD", "GORTEX_LSP_CSHARP_TRUST_BUILD", "GORTEX_LSP_ZIG_TRUST_BUILD",
		"GORTEX_LSP_OCAML_TRUST_BUILD", "GORTEX_LSP_LUA_TRUST_BUILD", "GORTEX_LSP_HASKELL_TRUST_BUILD",
		"GORTEX_LSP_PHP_TRUST_BUILD", PyreflyTrustBuildEnv, buildServerOptInEnv,
	} {
		t.Setenv(name, "")
	}
	return cfg
}

// trustInUserConfig writes an lsp.build_trust block to the test's user config.
func trustInUserConfig(t *testing.T, cfg, block string) {
	t.Helper()
	require.NoError(t, os.WriteFile(cfg, []byte("lsp:\n  build_trust:\n"+block), 0o600))
}

// gitRepo makes a git work tree at a fresh directory, writes files and
// commits them. It returns the symlink-resolved root.
func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	runGitIn(t, root, "init", "-q")
	writeFiles(t, root, files)
	runGitIn(t, root, "add", "-A")
	runGitIn(t, root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "-q", "-m", "init")
	return root
}

func runGitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
}

const (
	testManifest = "// swift-tools-version:5.9\nimport PackageDescription\nlet package = Package(name: \"App\")\n"
	testSource   = "public func app() -> Int { 1 }\n"
)

// sourceKitProvider is a provider wired to an in-memory server, built from
// the registry's sourcekit-lsp spec.
func sourceKitProvider(t *testing.T) (*Provider, *instrumentedServer) {
	t.Helper()
	server := newInstrumentedServer()
	p, cleanup := providerWithInstrumentedServer(t, server, []string{"swift"}, 2)
	t.Cleanup(cleanup)
	p.spec = SpecByName("sourcekit-lsp")
	require.NotNil(t, p.spec)
	return p, server
}

// TestSourceKitOpenGate pins the per-document gate once the user has turned
// sourcekit-lsp on for the project: a Swift file is still not opened while a
// package manifest or sourcekit-lsp config that governs it is not the
// committed version, wherever it came from; committed, unchanged ones work.
func TestSourceKitOpenGate(t *testing.T) {
	cases := []struct {
		name    string
		after   map[string]string // written after the commit
		open    string
		refused string // the build file the refusal names; "" = allowed
	}{
		{name: "committed package", open: "Sources/App/a.swift"},
		{name: "untracked nested package", open: "tools/gen/Sources/Gen/gen.swift",
			after:   map[string]string{"tools/gen/Package.swift": testManifest, "tools/gen/Sources/Gen/gen.swift": testSource},
			refused: "tools/gen/Package.swift"},
		{name: "modified root manifest", open: "Sources/App/a.swift",
			after:   map[string]string{"Package.swift": testManifest + "// changed\n"},
			refused: "Package.swift"},
		{name: "version-specific manifest beside a committed one", open: "Sources/App/a.swift",
			after:   map[string]string{"Package@swift-6.0.swift": testManifest},
			refused: "Package@swift-6.0.swift"},
		{name: "lower-case manifest spelling", open: "tools/x/Sources/X/x.swift",
			after:   map[string]string{"tools/x/package.swift": testManifest, "tools/x/Sources/X/x.swift": testSource},
			refused: "tools/x/package.swift"},
		{name: "sourcekit-lsp config in an ancestor", open: "Sources/App/a.swift",
			after:   map[string]string{".sourcekit-lsp/config.json": `{"swiftPM":{"disableSandbox":true}}`},
			refused: ".sourcekit-lsp/config.json"},
		{name: "config written before its package, in a fixture tree", open: "examples/demo/Sources/D/d.swift",
			after: map[string]string{
				"examples/demo/.sourcekit-lsp/config.json": `{}`, "examples/demo/Sources/D/d.swift": testSource,
			},
			refused: "examples/demo/.sourcekit-lsp/config.json"},
		{name: "modified package another one may depend on by path", open: "Sources/App/a.swift",
			after:   map[string]string{"Packages/Shared/Package.swift": testManifest + "// changed\n"},
			refused: "Packages/Shared/Package.swift"},
		{name: "untracked resolved pins", open: "Sources/App/a.swift",
			after:   map[string]string{"Package.resolved": `{"pins":[]}`},
			refused: "Package.resolved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clearBuildTrustEnv(t)
			root := gitRepo(t, map[string]string{
				"Package.swift":                 testManifest,
				"Sources/App/a.swift":           testSource,
				"Packages/Shared/Package.swift": testManifest,
			})
			trustInUserConfig(t, cfg, "    projects:\n      - root: "+root+"\n        servers: [swift]\n")
			writeFiles(t, root, tc.after)
			p, server := sourceKitProvider(t)

			err := p.openDocument(root, tc.open)
			if tc.refused == "" {
				require.NoError(t, err)
				require.Eventually(t, func() bool { return server.wasOpened(pathToURI(filepath.Join(root, tc.open))) },
					2*time.Second, 10*time.Millisecond)
				return
			}
			require.Error(t, err, "the document must not reach sourcekit-lsp")
			assert.Contains(t, err.Error(), tc.refused)
			assert.False(t, server.wasOpened(pathToURI(filepath.Join(root, tc.open))))

			// The gate is a second layer: trusting the build through the
			// environment does not lift it either.
			t.Setenv(swiftTrustEnvName, "1")
			require.Error(t, p.openDocument(root, tc.open))
		})
	}
}

// spawnSpec starts the stand-in child under the named registry spec in root
// and reports the start error.
func spawnSpec(t *testing.T, spec, root string) error {
	t.Helper()
	p := NewProvider(helperCommand(t), helperArgs, SpecByName(spec).Languages, true, 2, zap.NewNop())
	p.spec = SpecByName(spec)
	c, err := p.dialOrSpawn(root)
	if c != nil {
		// dialOrSpawn returns before the re-exec'd child finishes startup, so on
		// a loaded runner Shutdown's 500ms handshake budget can expire before
		// the child reads stdin; Shutdown still closes stdin and reaps it.
		_ = c.Shutdown()
		require.NotNil(t, c.transport.(*SpawnTransport).cmd.ProcessState, "spawned helper must be reaped")
	}
	return err
}

// TestBuildRunningServersOffByDefault: a server that runs the project's build
// code is not started, even in a clean, committed repository, until the user
// turns it on — globally or for the project, in the user config, or through
// the environment. Trust for another project does not count.
func TestBuildRunningServersOffByDefault(t *testing.T) {
	useHelper(t, helperLSPGraceful, 0)
	other := gitRepo(t, map[string]string{"README.md": "x\n"})
	repos := []struct {
		name  string
		files map[string]string
	}{
		{"sourcekit-lsp", map[string]string{"Package.swift": testManifest, "Sources/App/a.swift": testSource}},
		{"kotlin-language-server", map[string]string{"settings.gradle.kts": "rootProject.name = \"app\"\n", "src/main/kotlin/A.kt": "fun a() = 1\n"}},
		{"omnisharp", map[string]string{"App.csproj": "<Project Sdk=\"Microsoft.NET.Sdk\" />\n", "A.cs": "class A {}\n"}},
		{"ruby-lsp", map[string]string{"Gemfile": "source \"https://rubygems.org\"\n", "a.rb": "1\n"}},
		{"zls", map[string]string{"build.zig": "pub fn build() void {}\n", "a.zig": "const a = 1;\n"}},
		{"ocamllsp", map[string]string{"dune-project": "(lang dune 3.0)\n", "a.ml": "let a = 1\n"}},
		{"lua-language-server", map[string]string{"a.lua": "local a = 1\n"}},
		{"haskell-language-server", map[string]string{"a.hs": "main = pure ()\n"}},
		{"elixir-ls", map[string]string{"mix.exs": "defmodule App.MixProject do\nend\n", "lib/app.ex": "defmodule App do\nend\n"}},
		{"pyrefly", map[string]string{"a.py": "a = 1\n"}},
	}
	for _, tc := range repos {
		name, files := tc.name, tc.files
		t.Run(name, func(t *testing.T) {
			cfg := clearBuildTrustEnv(t)
			root := gitRepo(t, files)

			err := spawnSpec(t, name, root)
			require.Error(t, err, "%s must be off by default", name)
			assert.Contains(t, err.Error(), "is off")
			assert.Contains(t, err.Error(), SpecByName(name).TrustBuildEnv)

			trustInUserConfig(t, cfg, "    projects:\n      - root: "+other+"\n")
			require.Error(t, spawnSpec(t, name, root), "trust for another project does not cover this one")

			trustInUserConfig(t, cfg, "    projects:\n      - root: "+root+"\n")
			require.NoError(t, spawnSpec(t, name, root), "turned on for this project")

			trustInUserConfig(t, cfg, "    global: [all]\n")
			require.NoError(t, spawnSpec(t, name, root), "turned on globally")

			trustInUserConfig(t, cfg, "")
			t.Setenv(SpecByName(name).TrustBuildEnv, "1")
			require.NoError(t, spawnSpec(t, name, root), "turned on through the environment")
		})
	}
}

// TestBuildTrustSpawnGateAfterOptIn: once a server is on, it still does not
// start beside build files that are not committed, and starts again once
// they are.
func TestBuildTrustSpawnGateAfterOptIn(t *testing.T) {
	clearBuildTrustEnv(t)
	useHelper(t, helperLSPGraceful, 0)
	t.Setenv(swiftTrustEnvName, "1")
	t.Setenv(kotlinTrustEnvName, "1")

	root := gitRepo(t, map[string]string{"Sources/App/a.swift": testSource})
	writeFiles(t, root, map[string]string{"Package.swift": testManifest})
	err := spawnSpec(t, "sourcekit-lsp", root)
	require.Error(t, err, "sourcekit-lsp must not start beside an uncommitted root manifest")
	assert.Contains(t, err.Error(), "Package.swift")
	runGitIn(t, root, "add", "-A")
	runGitIn(t, root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "-q", "-m", "manifest")
	require.NoError(t, spawnSpec(t, "sourcekit-lsp", root), "a committed manifest is the user's own build code")

	kt := gitRepo(t, map[string]string{"settings.gradle.kts": "rootProject.name = \"app\"\n"})
	require.NoError(t, spawnSpec(t, "kotlin-language-server", kt))
	writeFiles(t, kt, map[string]string{"app/build.gradle.kts": "plugins { }\n"})
	err = spawnSpec(t, "kotlin-language-server", kt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app/build.gradle.kts")
}

// TestRepositoryConfigCannotTrustBuild: a repository's own .gortex.yaml
// carrying a build trust block changes nothing; only the user config counts.
func TestRepositoryConfigCannotTrustBuild(t *testing.T) {
	clearBuildTrustEnv(t)
	useHelper(t, helperLSPGraceful, 0)
	root := gitRepo(t, map[string]string{
		"Package.swift": testManifest, "Sources/App/a.swift": testSource,
		".gortex.yaml": "lsp:\n  build_trust:\n    global: [all]\n",
	})
	require.Error(t, spawnSpec(t, "sourcekit-lsp", root))
}

// TestRustAnalyzerInitializeDisablesBuildExecution pins the initialize request
// gortex sends rust-analyzer: build scripts, proc-macros and check-on-save off
// unless the operator trusts the build.
func TestRustAnalyzerInitializeDisablesBuildExecution(t *testing.T) {
	type rustOptions struct {
		Cargo struct {
			BuildScripts struct {
				Enable *bool `json:"enable"`
			} `json:"buildScripts"`
		} `json:"cargo"`
		ProcMacro struct {
			Enable *bool `json:"enable"`
		} `json:"procMacro"`
		CheckOnSave *bool `json:"checkOnSave"`
	}
	initOptions := func(t *testing.T) rustOptions {
		t.Helper()
		server, addr := newFakeLSPSocketServer(t, "tcp")
		var mu sync.Mutex
		var got json.RawMessage
		server.handler = func(method string, params json.RawMessage) (any, bool) {
			if method == "initialize" {
				var req struct {
					InitializationOptions json.RawMessage `json:"initializationOptions"`
				}
				_ = json.Unmarshal(params, &req)
				mu.Lock()
				got = req.InitializationOptions
				mu.Unlock()
			}
			return server.defaultHandler(method, params)
		}
		spec := SpecWithOverridesConnect(SpecByName("rust-analyzer"), "", nil, nil, &ConnectSpec{Network: "tcp", Address: addr})
		p := NewProviderFromSpec(spec, zap.NewNop())
		defer p.Close()
		require.NoError(t, p.EnsureClient(t.TempDir()))
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, got, "rust-analyzer must receive initialization options")
		var opts rustOptions
		require.NoError(t, json.Unmarshal(got, &opts))
		require.NotNil(t, opts.Cargo.BuildScripts.Enable)
		require.NotNil(t, opts.ProcMacro.Enable)
		require.NotNil(t, opts.CheckOnSave)
		return opts
	}

	_ = clearBuildTrustEnv(t)
	opts := initOptions(t)
	assert.False(t, *opts.Cargo.BuildScripts.Enable, "build scripts are project code")
	assert.False(t, *opts.ProcMacro.Enable, "proc-macros are project code")
	assert.False(t, *opts.CheckOnSave, "cargo check builds both")

	t.Setenv(rustTrustEnvName, "1")
	opts = initOptions(t)
	assert.True(t, *opts.Cargo.BuildScripts.Enable)
	assert.True(t, *opts.ProcMacro.Enable)
}
