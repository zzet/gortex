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

// clearBuildTrustEnv unsets every trust variable for the test.
func clearBuildTrustEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		swiftTrustEnvName, rustTrustEnvName, kotlinTrustEnvName, elixirTrustEnvName, allTrustEnvName,
		"GORTEX_LSP_RUBY_TRUST_BUILD", "GORTEX_LSP_CSHARP_TRUST_BUILD", "GORTEX_LSP_ZIG_TRUST_BUILD",
		"GORTEX_LSP_OCAML_TRUST_BUILD", "GORTEX_LSP_LUA_TRUST_BUILD", "GORTEX_LSP_HASKELL_TRUST_BUILD",
		"GORTEX_LSP_PHP_TRUST_BUILD", buildServerOptInEnv,
	} {
		t.Setenv(name, "")
	}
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

// TestSourceKitOpenGate pins the per-document gate: a Swift file is not opened
// in sourcekit-lsp while a package manifest or sourcekit-lsp config that
// governs it is not the committed version, wherever it came from; committed,
// unchanged ones keep working; the operator variable lifts the gate.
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
			clearBuildTrustEnv(t)
			root := gitRepo(t, map[string]string{
				"Package.swift":                 testManifest,
				"Sources/App/a.swift":           testSource,
				"Packages/Shared/Package.swift": testManifest,
			})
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
			assert.Contains(t, err.Error(), swiftTrustEnvName, "the refusal must name the opt-in variable")
			assert.False(t, server.wasOpened(pathToURI(filepath.Join(root, tc.open))))

			// The operator opt-in lifts the gate.
			t.Setenv(swiftTrustEnvName, "1")
			require.NoError(t, p.openDocument(root, tc.open))
		})
	}
}

// TestSourceKitSpawnGate pins the start: sourcekit-lsp is not started in a
// workspace whose root manifest is not committed, since it loads the root
// package as it initializes, and starts again once it is committed.
func TestSourceKitSpawnGate(t *testing.T) {
	clearBuildTrustEnv(t)
	useHelper(t, helperCat, 0)
	root := gitRepo(t, map[string]string{"Sources/App/a.swift": testSource})
	writeFiles(t, root, map[string]string{"Package.swift": testManifest})
	p := NewProvider(helperCommand(t), helperArgs, []string{"swift"}, true, 2, zap.NewNop())
	p.spec = SpecByName("sourcekit-lsp")

	c, err := p.dialOrSpawn(root)
	if c != nil {
		_ = c.Shutdown()
	}
	require.Error(t, err, "sourcekit-lsp must not start beside an uncommitted root manifest")
	assert.Contains(t, err.Error(), "Package.swift")
	assert.Contains(t, err.Error(), swiftTrustEnvName)

	runGitIn(t, root, "add", "-A")
	runGitIn(t, root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "-q", "-m", "manifest")
	c, err = p.dialOrSpawn(root)
	require.NoError(t, err, "a committed manifest is the operator's own build code")
	_ = c.Shutdown()
}

// TestBuildRunningServersSpawnGate covers the other servers that run the
// project's build: kotlin-language-server is not started beside an
// uncommitted Gradle build file, and elixir-ls — whose load runs ordinary
// source — is not started at all unless trusted.
func TestBuildRunningServersSpawnGate(t *testing.T) {
	clearBuildTrustEnv(t)
	useHelper(t, helperCat, 0)
	spawn := func(spec string, root string) error {
		p := NewProvider(helperCommand(t), helperArgs, SpecByName(spec).Languages, true, 2, zap.NewNop())
		p.spec = SpecByName(spec)
		c, err := p.dialOrSpawn(root)
		if c != nil {
			_ = c.Shutdown()
		}
		return err
	}

	root := gitRepo(t, map[string]string{"settings.gradle.kts": "rootProject.name = \"app\"\n", "src/main/kotlin/A.kt": "fun a() = 1\n"})
	require.NoError(t, spawn("kotlin-language-server", root), "a committed build loads as before")
	writeFiles(t, root, map[string]string{"app/build.gradle.kts": "plugins { }\n"})
	err := spawn("kotlin-language-server", root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app/build.gradle.kts")
	assert.Contains(t, err.Error(), kotlinTrustEnvName)
	t.Setenv(kotlinTrustEnvName, "1")
	require.NoError(t, spawn("kotlin-language-server", root))

	ex := gitRepo(t, map[string]string{"mix.exs": "defmodule App.MixProject do\nend\n", "lib/app.ex": "defmodule App do\nend\n"})
	err = spawn("elixir-ls", ex)
	require.Error(t, err, "elixir-ls compiles the project, which runs its source")
	assert.Contains(t, err.Error(), elixirTrustEnvName)
	t.Setenv(allTrustEnvName, "1")
	require.NoError(t, spawn("elixir-ls", ex), "the all-servers variable trusts every build")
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

	clearBuildTrustEnv(t)
	opts := initOptions(t)
	assert.False(t, *opts.Cargo.BuildScripts.Enable, "build scripts are project code")
	assert.False(t, *opts.ProcMacro.Enable, "proc-macros are project code")
	assert.False(t, *opts.CheckOnSave, "cargo check builds both")

	t.Setenv(rustTrustEnvName, "1")
	opts = initOptions(t)
	assert.True(t, *opts.Cargo.BuildScripts.Enable)
	assert.True(t, *opts.ProcMacro.Enable)
}
