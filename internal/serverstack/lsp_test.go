package serverstack

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/lspuri"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// TestPreferredSpecName pins the resolve-time helper's server choice:
// the highest-priority spec the router reports available wins, with
// the node-based TypeScript server serving only when tsgo is absent.
func TestPreferredSpecName(t *testing.T) {
	availableSet := func(names ...string) func(*lsp.ServerSpec) bool {
		have := make(map[string]bool, len(names))
		for _, n := range names {
			have[n] = true
		}
		return func(s *lsp.ServerSpec) bool { return s != nil && have[s.Name] }
	}

	if got := preferredSpecName(availableSet("tsgo", "typescript-language-server"), ".ts"); got != "tsgo" {
		t.Errorf("both available: got %q, want tsgo", got)
	}
	if got := preferredSpecName(availableSet("typescript-language-server"), ".ts"); got != "typescript-language-server" {
		t.Errorf("tsgo absent: got %q, want typescript-language-server", got)
	}
	if got := preferredSpecName(availableSet(), ".ts"); got != "tsgo" {
		t.Errorf("none available: got %q, want priority winner tsgo", got)
	}
	if got := preferredSpecName(availableSet("pyright", "pyrefly"), ".py"); got != "pyright" {
		t.Errorf("python default: got %q, want pyright", got)
	}
	if got := preferredSpecName(availableSet(), ".unknown_ext"); got != "" {
		t.Errorf("unknown extension: got %q, want empty", got)
	}
}

// TestResolverLSPHelperForRepoSkipsRefusedPythonServer pins the Python
// resolve-time helper's choice: an installed pyrefly that the build trust
// gate refuses, or that GORTEX_LSP_DISABLE leaves out, gives the repo to ty.
func TestResolverLSPHelperForRepoSkipsRefusedPythonServer(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"pyrefly", "ty"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte{}, 0o755))
	}
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(lsp.PyreflyTrustBuildEnv, "")
	t.Setenv(lsp.TrustAllBuildsEnv, "")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte("[project]\n"), 0o600))

	specsFor := func(disabled map[string]bool) []string {
		t.Helper()
		router := lsp.NewRouter(root, nil)
		t.Cleanup(func() { require.NoError(t, router.Close()) })
		router.RegisterAvailable(disabled)
		_, specs := BuildResolverLSPHelperForRepo(router, root, 1, nil)
		require.Empty(t, router.Stats(), "building the helper must not start a server")
		return specs
	}

	assert.Equal(t, []string{"ty"}, specsFor(nil), "untrusted pyrefly falls through to ty")
	t.Setenv(lsp.PyreflyTrustBuildEnv, "1")
	assert.Equal(t, []string{"pyrefly"}, specsFor(nil), "trusted pyrefly keeps outranking ty")
	assert.Equal(t, []string{"ty"}, specsFor(map[string]bool{"pyrefly": true}), "a disabled pyrefly is skipped")
}

type pythonOnlyLSPHelper struct{}

func (pythonOnlyLSPHelper) SupportsPath(path string) bool { return filepath.Ext(path) == ".py" }

func (pythonOnlyLSPHelper) Definition(string, int, string) (string, int, bool) {
	return "", 0, false
}

func TestResolverLSPHelperForNestedTypeScriptProject(t *testing.T) {
	root := t.TempDir()
	write := func(path string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o755))
	}
	bin := t.TempDir()
	name := "tsgo"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	write(filepath.Join(bin, name))
	t.Setenv("PATH", bin)
	router := lsp.NewRouter(root, nil)
	t.Cleanup(func() { require.NoError(t, router.Close()) })
	router.RegisterSpec(lsp.SpecByName("tsgo"))

	write(filepath.Join(root, "packages", "sample", "tsconfig.json"))
	write(filepath.Join(root, "packages", "other", "package.json"))
	write(filepath.Join(root, "node_modules", "dependency", "tsconfig.json"))
	helper, _ := BuildResolverLSPHelperForRepo(router, root, 1, nil)
	require.NotNil(t, helper)
	require.True(t, helper.SupportsPath("packages/sample/src/app.ts"))
	require.False(t, helper.SupportsPath("packages/sample/src/app.go"))
	require.False(t, helper.SupportsPath("packages/other/src/app.ts"))
	require.False(t, helper.SupportsPath("node_modules/dependency/app.ts"))
	require.False(t, helper.SupportsPath("../outside.ts"))
	_, _, ok := helper.Definition("packages/other/src/app.ts", 1, "decode")
	require.False(t, ok)
	require.Empty(t, router.Stats())

	config := filepath.Join(root, "packages", "other", "jsconfig.json")
	write(config)
	require.True(t, helper.SupportsPath("packages/other/src/app.js"))
	require.NoError(t, os.Remove(config))
	require.False(t, helper.SupportsPath("packages/other/src/app.js"))

	newPass := func() resolver.LSPHelper {
		if scoped, ok := helper.(interface{ ForResolvePass() resolver.LSPHelper }); ok {
			return scoped.ForResolvePass()
		}
		return helper
	}
	pass := newPass()
	require.True(t, pass.SupportsPath("packages/sample/src/app.ts"))
	require.False(t, pass.SupportsPath("packages/other/src/app.js"))
	require.NoError(t, os.Remove(filepath.Join(root, "packages", "sample", "tsconfig.json")))
	write(config)
	require.True(t, pass.SupportsPath("packages/sample/src/sibling.ts"))
	require.False(t, pass.SupportsPath("packages/other/src/sibling.js"))
	_, _, ok = pass.Definition("packages/other/src/sibling.js", 1, "decode")
	require.False(t, ok)
	require.Empty(t, router.Stats())
	pass = newPass()
	require.False(t, pass.SupportsPath("packages/sample/src/app.ts"))
	require.True(t, pass.SupportsPath("packages/other/src/app.js"))
	require.NoError(t, os.Remove(config))

	for i := range maxCachedTypeScriptDirs + 1 {
		require.False(t, pass.SupportsPath(filepath.Join("tools", strconv.Itoa(i), "app.ts")))
	}
	bounded := pass.(*nestedTypeScriptHelper)
	require.Len(t, bounded.paths.dirs, maxCachedTypeScriptDirs)
	write(filepath.Join(root, "apps", "extra", "tsconfig.json"))
	require.True(t, pass.SupportsPath("apps/extra/src/app.ts"))
	require.False(t, pass.SupportsPath("apps/outside/src/app.ts"))
	require.Len(t, bounded.paths.dirs, maxCachedTypeScriptDirs)

	mixed := lsp.NewResolverHelperMux(helper, pythonOnlyLSPHelper{})
	mux := mixed.(resolver.LSPHelperWithPass)
	pass = mux.ForResolvePass()
	require.True(t, pass.SupportsPath("tools/app.py"))
	require.False(t, pass.SupportsPath("packages/other/src/app.ts"))
	write(config)
	require.False(t, pass.SupportsPath("packages/other/src/app.ts"))
	require.True(t, mux.ForResolvePass().SupportsPath("packages/other/src/app.ts"))
	require.NoError(t, os.Remove(config))

	write(filepath.Join(root, "package.json"))
	rootHelper, _ := BuildResolverLSPHelperForRepo(router, root, 1, nil)
	require.NotNil(t, rootHelper)
	require.True(t, rootHelper.SupportsPath("packages/other/src/app.ts"))
	_, scoped := rootHelper.(resolver.LSPHelperWithPass)
	require.False(t, scoped)
	disabled := lsp.NewRouter(root, nil)
	t.Cleanup(func() { require.NoError(t, disabled.Close()) })
	disabledHelper, _ := BuildResolverLSPHelperForRepo(disabled, root, 1, nil)
	require.Nil(t, disabledHelper, "an installed but disabled server must not be started")
}

func TestRepoLikelyHasPythonIntent(t *testing.T) {
	dir := t.TempDir()
	if RepoLikelyHasPythonIntent(dir) {
		t.Fatalf("empty temp dir should not look like a Python repo")
	}

	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname = \"demo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !RepoLikelyHasPythonIntent(dir) {
		t.Fatalf("pyproject.toml should mark a Python repo")
	}
}

func TestRepoLikelyHasPythonIntent_RootScript(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "script.py"), []byte("print('hello')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !RepoLikelyHasPythonIntent(dir) {
		t.Fatalf("root-level .py file should mark a Python repo")
	}
}

func TestRepoLikelyHasCSharpIntent(t *testing.T) {
	dir := t.TempDir()
	if RepoLikelyHasCSharpIntent(dir) {
		t.Fatalf("empty temp dir should not look like a C# repo")
	}
	if err := os.WriteFile(filepath.Join(dir, "App.slnx"), []byte("<Solution/>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !RepoLikelyHasCSharpIntent(dir) {
		t.Fatalf("root-level .slnx should mark a C# repo")
	}

	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "App.csproj"), []byte("<Project/>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !RepoLikelyHasCSharpIntent(proj) {
		t.Fatalf("root-level .csproj should mark a C# repo")
	}

	nested := t.TempDir()
	if err := os.MkdirAll(filepath.Join(nested, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "src", "App.sln"), []byte("sln\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if RepoLikelyHasCSharpIntent(nested) {
		t.Fatalf("intent probes are root-level only, like the TS/Python ones")
	}
}

func TestCSharpResolverHelperOptIn(t *testing.T) {
	t.Setenv(CSharpResolverEnv, "")
	if csharpResolverHelperEnabled() {
		t.Fatalf("resolve-time C# LSP must be opt-in: unset means disabled")
	}
	// Any set, non-falsy value enables — the same value vocabulary
	// IsFalsyEnv uses, so "on"/"yes" behave like the sibling
	// GORTEX_LSP_RESOLVER instead of being silently ignored.
	for _, v := range []string{"1", "true", "TRUE", "on", "yes"} {
		t.Setenv(CSharpResolverEnv, v)
		if !csharpResolverHelperEnabled() {
			t.Fatalf("%q should enable the resolve-time C# helper", v)
		}
	}
	for _, v := range []string{"0", "false", "no", "off", "n"} {
		t.Setenv(CSharpResolverEnv, v)
		if csharpResolverHelperEnabled() {
			t.Fatalf("%q should disable the resolve-time C# helper", v)
		}
	}
}

// The router-backed resolver helper must hold its language server for the
// whole Definition call: a checkout eviction that lands mid-call used to close
// the server under the resolver, so the call came back empty.
func TestResolverLSPHelperKeepsItsServerAcrossAnEviction(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.ts"), []byte("target();\n"), 0o600))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	entered, resumeCh := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(resumeCh) })
	var conn net.Conn
	accepted, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		conn = c
		close(accepted)
		if err != nil {
			return
		}
		defer c.Close()
		reader := bufio.NewReader(c)
		for {
			size := 0
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if line == "\r\n" {
					break
				}
				if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
					size, _ = strconv.Atoi(strings.TrimSpace(v))
				}
			}
			body := make([]byte, size)
			if _, err := io.ReadFull(reader, body); err != nil {
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(body, &req) != nil {
				return
			}
			if len(req.ID) == 0 {
				continue
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"capabilities": map[string]any{"definitionProvider": true}}
			case "textDocument/definition":
				close(entered)
				<-resumeCh
				result = []lsp.Location{{URI: lspuri.PathToURI(filepath.Join(root, "main.ts"))}}
			}
			reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			if _, err := fmt.Fprintf(c, "Content-Length: %d\r\n\r\n%s", len(reply), reply); err != nil {
				return
			}
		}
	}()
	router := lsp.NewRouter(root, zap.NewNop())
	t.Cleanup(func() {
		resume()
		_ = router.Close()
		_ = ln.Close()
		<-accepted
		if conn != nil {
			_ = conn.Close()
		}
		<-done
	})
	spec := &lsp.ServerSpec{
		Name: "definition-pin-fixture", Languages: []string{"typescript"}, Extensions: []string{".ts"},
		Connect: &lsp.ConnectSpec{Network: "tcp", Address: ln.Addr().String()},
	}
	router.RegisterSpec(spec)
	helper := BuildResolverLSPHelper(router, spec, root, 1, zap.NewNop())

	type answer struct {
		path string
		ok   bool
	}
	answered := make(chan answer, 1)
	go func() {
		path, _, ok := helper.Definition("main.ts", 1, "target")
		answered <- answer{path, ok}
	}()
	select {
	case <-entered:
	case <-t.Context().Done():
		t.Fatal("Definition never reached the language server")
	}
	stats := router.Stats()
	require.Len(t, stats, 1)
	assert.Equal(t, 1, stats[0].InUse, "in-flight Definition must pin its server")
	assert.Zero(t, router.CloseCheckoutWorkspace("typescript", root), "eviction must skip an in-use server")
	resume()
	got := <-answered
	require.True(t, got.ok, "Definition failed after the eviction")
	require.Equal(t, "main.ts", got.path)
	require.Zero(t, router.Stats()[0].InUse, "finished Definition must release its pin")
}
