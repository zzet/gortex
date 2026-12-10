package lsp

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/semantic"
)

// stubInstalledCommands swaps the registry's PATH lookup so tests can
// simulate exactly which server binaries are installed. Restores the
// real lookup (and clears the cache) on cleanup.
func stubInstalledCommands(t *testing.T, installed ...string) {
	t.Helper()
	have := make(map[string]bool, len(installed))
	for _, c := range installed {
		have[c] = true
	}
	orig := lookPath
	lookPath = func(cmd string) (string, error) {
		if have[cmd] {
			return "/stub/bin/" + cmd, nil
		}
		return "", exec.ErrNotFound
	}
	resetCommandAvailabilityCache()
	t.Cleanup(func() {
		lookPath = orig
		resetCommandAvailabilityCache()
	})
}

// TestSpecForExtension verifies the per-extension lookup table is
// populated for every claimed extension and that case is normalised.
// No binaries are "installed", so every extension reports its priority
// winner.
func TestSpecForExtension(t *testing.T) {
	stubInstalledCommands(t)
	cases := []struct {
		ext      string
		wantName string
	}{
		{".go", "gopls"},
		{".ts", "tsgo"},
		{".tsx", "tsgo"},
		{".py", "pyright"},
		{".pyi", "pyright"},
		{".rs", "rust-analyzer"},
		{".cpp", "clangd"},
		{".HPP", "clangd"}, // case folding
		{".java", "jdtls"},
		{".kt", "kotlin-language-server"},
		{".cs", "omnisharp"},
		{".rb", "ruby-lsp"},
		{".php", "phpactor"},
		{".lua", "lua-language-server"},
		{".swift", "sourcekit-lsp"},
		{".hs", "haskell-language-server"},
		{".ex", "elixir-ls"},
		{".ml", "ocamllsp"},
		{".zig", "zls"},
	}
	for _, c := range cases {
		t.Run(c.ext, func(t *testing.T) {
			s := SpecForExtension(c.ext)
			if s == nil {
				t.Fatalf("no spec for %q", c.ext)
			}
			if s.Name != c.wantName {
				t.Fatalf("ext %q: got %s, want %s", c.ext, s.Name, c.wantName)
			}
		})
	}
	if SpecForExtension(".unknown_ext") != nil {
		t.Fatal("expected nil for unknown ext")
	}
	if SpecForExtension("") != nil {
		t.Fatal("empty ext should not map")
	}
}

// TestSpecForPath verifies path-based routing extracts the extension
// even from messy paths.
func TestSpecForPath(t *testing.T) {
	if s := SpecForPath("/abs/path/to/main.go"); s == nil || s.Name != "gopls" {
		t.Fatalf("unexpected spec for go path: %v", s)
	}
	if s := SpecForPath("README.md"); s != nil {
		t.Fatalf("expected nil spec for markdown, got %v", s)
	}
	if s := SpecForPath("/x.RS"); s == nil || s.Name != "rust-analyzer" {
		t.Fatalf("uppercase rust path: %v", s)
	}
}

// TestLanguageIDForPath checks per-extension languageId resolution.
func TestLanguageIDForPath(t *testing.T) {
	cases := map[string]string{
		"app.tsx":  "typescriptreact",
		"main.ts":  "typescript",
		"a.jsx":    "javascriptreact",
		"foo.py":   "python",
		"pkg/x.rs": "rust",
		"a.cpp":    "cpp",
		"a.h":      "c", // mapping wins
	}
	for path, want := range cases {
		got := LanguageIDForPath(path)
		if got != want {
			t.Errorf("path %q: got %q, want %q", path, got, want)
		}
	}
	if LanguageIDForPath("README.md") != "" {
		t.Fatal("expected empty languageId for unknown ext")
	}
}

// TestSpecByName ensures every entry in Servers is reachable by name.
func TestSpecByName(t *testing.T) {
	for _, want := range Servers {
		got := SpecByName(want.Name)
		if got == nil {
			t.Errorf("SpecByName(%q) = nil", want.Name)
			continue
		}
		if got.Name != want.Name {
			t.Errorf("SpecByName(%q).Name = %q", want.Name, got.Name)
		}
	}
	if SpecByName("nope") != nil {
		t.Fatal("unknown name should return nil")
	}
}

// TestRegistryContributesDefaultProviders proves that initialisation
// adds an entry per spec to the semantic.DefaultConfig provider list.
func TestRegistryContributesDefaultProviders(t *testing.T) {
	cfg := semantic.DefaultConfig()
	names := make(map[string]bool, len(cfg.Providers))
	for _, p := range cfg.Providers {
		names[p.Name] = true
	}
	for _, s := range Servers {
		if !names[s.Name] {
			t.Errorf("DefaultConfig missing %q", s.Name)
		}
	}
}

// TestExtensionsCoverEverySpec asserts every spec lists at least one
// extension — a spec with no extensions can't be routed to.
func TestExtensionsCoverEverySpec(t *testing.T) {
	for _, s := range Servers {
		if len(s.Extensions) == 0 {
			t.Errorf("spec %q has no extensions", s.Name)
		}
		for _, e := range s.Extensions {
			if !strings.HasPrefix(e, ".") {
				t.Errorf("spec %q ext %q must start with '.'", s.Name, e)
			}
		}
	}
}

// TestPyreflyAndTsgoSpecs verifies the pyrefly and tsgo LSP servers are
// registered as first-class specs: tsgo is the default TypeScript
// routing winner, pyrefly stays a fallback behind pyright.
func TestPyreflyAndTsgoSpecs(t *testing.T) {
	pyrefly := SpecByName("pyrefly")
	if pyrefly == nil {
		t.Fatal("pyrefly spec not registered")
	}
	if pyrefly.Command != "pyrefly" || len(pyrefly.Args) == 0 {
		t.Errorf("pyrefly invocation: %s %v", pyrefly.Command, pyrefly.Args)
	}
	if len(pyrefly.Languages) == 0 || pyrefly.Languages[0] != "python" {
		t.Errorf("pyrefly should cover python, got %v", pyrefly.Languages)
	}

	tsgo := SpecByName("tsgo")
	if tsgo == nil {
		t.Fatal("tsgo spec not registered")
	}
	if tsgo.Command != "tsgo" || len(tsgo.Args) == 0 {
		t.Errorf("tsgo invocation: %s %v", tsgo.Command, tsgo.Args)
	}

	// tsgo outranks typescript-language-server by default; pyright
	// keeps outranking pyrefly.
	tls := SpecByName("typescript-language-server")
	if tls == nil || tsgo.Priority >= tls.Priority {
		t.Errorf("tsgo (prio %d) must outrank typescript-language-server (%v)", tsgo.Priority, tls)
	}
	pyright := SpecByName("pyright")
	if pyright == nil || pyright.Priority >= pyrefly.Priority {
		t.Errorf("pyright (%v) must outrank pyrefly (prio %d)", pyright, pyrefly.Priority)
	}

	// Both must be contributed to the default provider list.
	cfg := semantic.DefaultConfig()
	have := map[string]bool{}
	for _, p := range cfg.Providers {
		have[p.Name] = true
	}
	if !have["pyrefly"] || !have["tsgo"] {
		t.Errorf("pyrefly/tsgo missing from DefaultConfig providers")
	}
}

// TestTySpec verifies Astral's ty is registered as a Python server
// started with `ty server`, contributed to the default provider list, and
// ranked behind pyright and pyrefly so existing routing is unchanged.
func TestTySpec(t *testing.T) {
	ty := SpecByName("ty")
	if ty == nil {
		t.Fatal("ty spec not registered")
	}
	if ty.Command != "ty" || len(ty.Args) != 1 || ty.Args[0] != "server" {
		t.Errorf("ty invocation: %s %v, want ty [server]", ty.Command, ty.Args)
	}
	if len(ty.Languages) != 1 || ty.Languages[0] != "python" {
		t.Errorf("ty should cover python only, got %v", ty.Languages)
	}
	for _, ext := range []string{".py", ".pyi"} {
		if ty.LanguageIDs[ext] != "python" {
			t.Errorf("ty languageId for %s = %q, want python", ext, ty.LanguageIDs[ext])
		}
	}
	// ty runs no project code, so it is on without a build trust opt-in,
	// as pyright is; pyrefly, which runs the project's interpreter, is not.
	if gatesBuild(ty) || ty.TrustBuildEnv != "" {
		t.Errorf("ty must not be build gated: TrustBuildEnv %q, gated %v", ty.TrustBuildEnv, gatesBuild(ty))
	}
	if reason, refused := NewProviderFromSpec(ty, nil).buildTrustRefusal(t.TempDir(), ""); refused {
		t.Errorf("ty refused without an opt-in: %s", reason)
	}
	for _, other := range []string{"pyright", "pyrefly"} {
		s := SpecByName(other)
		if s == nil || s.Priority >= ty.Priority {
			t.Errorf("%s (%v) must outrank ty (prio %d)", other, s, ty.Priority)
		}
	}
	found := false
	for _, s := range SpecsForExtension(".py") {
		if s.Name == "ty" {
			found = true
		}
	}
	if !found {
		t.Error("ty missing from the .py candidates")
	}
	have := false
	for _, p := range semantic.DefaultConfig().Providers {
		if p.Name == "ty" {
			have = true
			if p.Command != "ty" || p.Priority != ty.Priority {
				t.Errorf("ty default provider: command %q prio %d", p.Command, p.Priority)
			}
		}
	}
	if !have {
		t.Error("ty missing from DefaultConfig providers")
	}
}

// TestSpecForExtensionPrefersInstalledPriorityWinner pins the
// multi-spec extension ladder: the highest-priority spec whose binary
// is installed wins, and the priority winner is reported when none is.
func TestSpecForExtensionPrefersInstalledPriorityWinner(t *testing.T) {
	t.Run("both TS servers installed → tsgo", func(t *testing.T) {
		stubInstalledCommands(t, "tsgo", "typescript-language-server")
		if s := SpecForExtension(".ts"); s == nil || s.Name != "tsgo" {
			t.Errorf(".ts with both installed: got %v, want tsgo", s)
		}
	})
	t.Run("only node server installed → fallback", func(t *testing.T) {
		stubInstalledCommands(t, "typescript-language-server")
		if s := SpecForExtension(".ts"); s == nil || s.Name != "typescript-language-server" {
			t.Errorf(".ts without tsgo: got %v, want typescript-language-server", s)
		}
	})
	t.Run("only tsgo installed → tsgo", func(t *testing.T) {
		stubInstalledCommands(t, "tsgo")
		if s := SpecForExtension(".tsx"); s == nil || s.Name != "tsgo" {
			t.Errorf(".tsx with only tsgo: got %v, want tsgo", s)
		}
	})
	t.Run("none installed → priority winner", func(t *testing.T) {
		stubInstalledCommands(t)
		if s := SpecForExtension(".ts"); s == nil || s.Name != "tsgo" {
			t.Errorf(".ts with nothing installed: got %v, want priority winner tsgo", s)
		}
	})
	t.Run("python default unchanged when both installed", func(t *testing.T) {
		stubInstalledCommands(t, "pyright-langserver", "pyrefly")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyright" {
			t.Errorf(".py with both installed: got %v, want pyright", s)
		}
	})
	t.Run("python falls back to pyrefly when pyright missing", func(t *testing.T) {
		stubInstalledCommands(t, "pyrefly")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyrefly" {
			t.Errorf(".py with only pyrefly: got %v, want pyrefly", s)
		}
	})
	t.Run("python default unchanged when ty is also installed", func(t *testing.T) {
		stubInstalledCommands(t, "pyright-langserver", "pyrefly", "ty")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyright" {
			t.Errorf(".py with all three installed: got %v, want pyright", s)
		}
	})
	t.Run("trusted pyrefly keeps outranking ty", func(t *testing.T) {
		clearBuildTrustEnv(t)
		t.Setenv(PyreflyTrustBuildEnv, "1")
		stubInstalledCommands(t, "pyrefly", "ty")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyrefly" {
			t.Errorf(".py with trusted pyrefly and ty: got %v, want pyrefly", s)
		}
	})
	t.Run("pyrefly trusted for every build keeps outranking ty", func(t *testing.T) {
		clearBuildTrustEnv(t)
		t.Setenv(TrustAllBuildsEnv, "1")
		stubInstalledCommands(t, "pyrefly", "ty")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyrefly" {
			t.Errorf(".py with pyrefly trusted by %s and ty: got %v, want pyrefly", TrustAllBuildsEnv, s)
		}
	})
	t.Run("pyrefly trusted in the user config keeps outranking ty", func(t *testing.T) {
		trustInUserConfig(t, clearBuildTrustEnv(t), "    global: [pyrefly]\n")
		stubInstalledCommands(t, "pyrefly", "ty")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyrefly" {
			t.Errorf(".py with pyrefly trusted globally and ty: got %v, want pyrefly", s)
		}
	})
	t.Run("untrusted pyrefly falls through to ty", func(t *testing.T) {
		clearBuildTrustEnv(t)
		stubInstalledCommands(t, "pyrefly", "ty")
		if s := SpecForExtension(".py"); s == nil || s.Name != "ty" {
			t.Errorf(".py with untrusted pyrefly and ty: got %v, want ty", s)
		}
	})
	t.Run("untrusted pyrefly alone is still reported", func(t *testing.T) {
		clearBuildTrustEnv(t)
		stubInstalledCommands(t, "pyrefly")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyrefly" {
			t.Errorf(".py with only untrusted pyrefly: got %v, want pyrefly, whose start reports why it is off", s)
		}
	})
	t.Run("python falls back to ty when pyright and pyrefly missing", func(t *testing.T) {
		stubInstalledCommands(t, "ty")
		if s := SpecForExtension(".pyi"); s == nil || s.Name != "ty" {
			t.Errorf(".pyi with only ty: got %v, want ty", s)
		}
	})
	t.Run("pyright alternates still outrank ty", func(t *testing.T) {
		stubInstalledCommands(t, "jedi-language-server", "ty")
		if s := SpecForExtension(".py"); s == nil || s.Name != "pyright" {
			t.Errorf(".py with jedi-language-server and ty: got %v, want pyright (via its alternate)", s)
		}
	})
}

// TestPreferredSpecSkipsRefusedServerInAnyOrder pins that the walk
// depends only on the ladder order: an untrusted build-running server is
// passed over wherever it sits, and trusted it keeps its place.
func TestPreferredSpecSkipsRefusedServerInAnyOrder(t *testing.T) {
	pyright, pyrefly, ty := SpecByName("pyright"), SpecByName("pyrefly"), SpecByName("ty")
	all := func(*ServerSpec) bool { return true }
	names := func(specs ...*ServerSpec) []string {
		out := make([]string, len(specs))
		for i, s := range specs {
			out[i] = s.Name
		}
		return out
	}
	ladders := []struct {
		specs     []*ServerSpec
		untrusted string
		trusted   string
	}{
		{[]*ServerSpec{pyright, pyrefly, ty}, "pyright", "pyright"},
		{[]*ServerSpec{pyrefly, ty, pyright}, "ty", "pyrefly"},
		{[]*ServerSpec{ty, pyrefly, pyright}, "ty", "ty"},
		{[]*ServerSpec{pyrefly, pyright, ty}, "pyright", "pyrefly"},
	}
	for _, l := range ladders {
		t.Run(strings.Join(names(l.specs...), ","), func(t *testing.T) {
			clearBuildTrustEnv(t)
			if got := PreferredSpec(l.specs, "", all); got.Name != l.untrusted {
				t.Errorf("untrusted pyrefly: got %s, want %s", got.Name, l.untrusted)
			}
			t.Setenv(PyreflyTrustBuildEnv, "1")
			if got := PreferredSpec(l.specs, "", all); got.Name != l.trusted {
				t.Errorf("trusted pyrefly: got %s, want %s", got.Name, l.trusted)
			}
		})
	}

	t.Run("project trust counts only under its root", func(t *testing.T) {
		cfg := clearBuildTrustEnv(t)
		trusted, other := t.TempDir(), t.TempDir()
		trustInUserConfig(t, cfg, "    projects:\n      - root: "+trusted+"\n        servers: [pyrefly]\n")
		ladder := []*ServerSpec{pyrefly, ty}
		if got := PreferredSpec(ladder, trusted, all); got.Name != "pyrefly" {
			t.Errorf("trusted project: got %s, want pyrefly", got.Name)
		}
		if got := PreferredSpec(ladder, other, all); got.Name != "ty" {
			t.Errorf("other project: got %s, want ty", got.Name)
		}
	})

	t.Run("missing and refused fall back in order", func(t *testing.T) {
		clearBuildTrustEnv(t)
		none := func(*ServerSpec) bool { return false }
		if got := PreferredSpec([]*ServerSpec{pyright, pyrefly, ty}, "", none); got.Name != "pyright" {
			t.Errorf("nothing installed: got %s, want the priority winner pyright", got.Name)
		}
		onlyPyrefly := func(s *ServerSpec) bool { return s == pyrefly }
		if got := PreferredSpec([]*ServerSpec{pyright, pyrefly, ty}, "", onlyPyrefly); got.Name != "pyrefly" {
			t.Errorf("only refused pyrefly installed: got %s, want pyrefly", got.Name)
		}
		if PreferredSpec(nil, "", all) != nil {
			t.Error("empty ladder must return nil")
		}
	})
}

// TestSpecWithOverrides verifies .gortex.yaml command / args / env
// overrides are applied to a copy without mutating the built-in spec —
// the path by which jdtls gets a pinned JRE and launcher args.
func TestSpecWithOverrides(t *testing.T) {
	if SpecWithOverrides(nil, "x", nil, nil) != nil {
		t.Error("nil base must return nil")
	}

	base := SpecByName("jdtls")
	if base == nil {
		t.Fatal("jdtls spec missing")
	}

	// No overrides → a copy with inherited values.
	cp := SpecWithOverrides(base, "", nil, nil)
	if cp == base {
		t.Error("must return a copy, not the same pointer")
	}
	if cp.Command != base.Command {
		t.Errorf("command should be inherited, got %q", cp.Command)
	}

	// Overrides applied.
	cp = SpecWithOverrides(base, "/opt/jdtls/bin/jdtls",
		[]string{"--jvm-arg=-Xmx4G"}, []string{"JAVA_HOME=/opt/jdk21"})
	if cp.Command != "/opt/jdtls/bin/jdtls" {
		t.Errorf("command override not applied: %q", cp.Command)
	}
	if len(cp.Args) != 1 || cp.Args[0] != "--jvm-arg=-Xmx4G" {
		t.Errorf("args override not applied: %v", cp.Args)
	}
	if len(cp.Env) != 1 || cp.Env[0] != "JAVA_HOME=/opt/jdk21" {
		t.Errorf("env override not applied: %v", cp.Env)
	}

	// The built-in spec must stay pristine.
	if len(base.Env) != 0 || base.Command != "jdtls" {
		t.Errorf("base spec mutated: command=%q env=%v", base.Command, base.Env)
	}
}

// TestClangdDisablesClangTidy pins that the clangd enrichment spec turns off
// clang-tidy: Gortex consumes semantic graph signal, not lint diagnostics, and
// a broad repo .clang-tidy can crash clangd into a reconnect/high-CPU loop.
func TestClangdDisablesClangTidy(t *testing.T) {
	spec := SpecByName("clangd")
	if spec == nil {
		t.Fatal("clangd spec missing")
	}
	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--clang-tidy=false") {
		t.Errorf("clangd args must disable clang-tidy, got %v", spec.Args)
	}
	// Cross-file references still need the background index — it must NOT be
	// disabled.
	if strings.Contains(joined, "--background-index=false") {
		t.Errorf("clangd must keep --background-index for cross-file references, got %v", spec.Args)
	}
}
