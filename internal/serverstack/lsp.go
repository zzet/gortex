package serverstack

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// IsFalsyEnv reports whether the named env var holds a falsy value
// (0/false/no/off/n, case-insensitive). Empty/unset is NOT falsy.
func IsFalsyEnv(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "0", "false", "no", "off", "n":
		return true
	default:
		return false
	}
}

// LspDisabledSet builds the set of LSP spec names that should NOT be
// auto-registered by Router.RegisterAvailable, merging per-spec config
// opt-outs (semantic.providers with enabled:false that resolve to a
// known LSP spec) with the comma-separated GORTEX_LSP_DISABLE env var.
// The special key "__all__" (from the literal "all"/"*") signals
// "skip auto-register everywhere" and is checked separately by callers.
func LspDisabledSet(providers []config.SemanticProviderConfig, envVar string) map[string]bool {
	out := map[string]bool{}
	for _, pc := range providers {
		if pc.Enabled {
			continue
		}
		if lsp.SpecByName(pc.Name) != nil {
			out[pc.Name] = true
		}
	}
	for _, raw := range strings.Split(envVar, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, "all") || name == "*" {
			out["__all__"] = true
			continue
		}
		out[name] = true
	}
	return out
}

// RepoLikelyHasTypeScriptIntent reports whether a root marker applies to the
// whole checkout. Repositories without one can still have nested TS projects.
func RepoLikelyHasTypeScriptIntent(absRoot string) bool {
	return hasProjectFile(absRoot, "tsconfig.json", "jsconfig.json", "package.json")
}

func hasProjectFile(dir string, markers ...string) bool {
	for _, marker := range markers {
		if info, err := os.Stat(filepath.Join(dir, marker)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// A mixed repository needs a TS resolver only for files inside a declared
// project. Check ancestors on demand so registering a repository does not walk it.
type nestedTypeScriptHelper struct {
	*lsp.ResolverHelper
	root  string
	paths *typeScriptProjectPaths
}

type typeScriptProjectPaths struct {
	mu   sync.Mutex
	dirs map[string]bool
}

// Keep the memo bounded even when a bulk pass visits a very large workspace.
const maxCachedTypeScriptDirs = 4096

func (h *nestedTypeScriptHelper) ForResolvePass() resolver.LSPHelper {
	return &nestedTypeScriptHelper{
		ResolverHelper: h.ResolverHelper,
		root:           h.root,
		paths:          &typeScriptProjectPaths{dirs: make(map[string]bool)},
	}
}

func (h *nestedTypeScriptHelper) SupportsPath(rel string) bool {
	if !h.ResolverHelper.SupportsPath(rel) || !filepath.IsLocal(rel) {
		return false
	}
	dir := filepath.Dir(filepath.Clean(rel))
	var dirs map[string]bool
	if h.paths != nil {
		h.paths.mu.Lock()
		defer h.paths.mu.Unlock()
		dirs = h.paths.dirs
		if supported, known := dirs[dir]; known {
			return supported
		}
	}
	for component := range strings.SplitSeq(filepath.ToSlash(dir), "/") {
		if tsalias.SkipDirName(component) {
			if dirs != nil && len(dirs) < maxCachedTypeScriptDirs {
				dirs[dir] = false
			}
			return false
		}
	}
	// Share both hits and misses across files and sibling directories. A
	// nearer config can change the verdict, so only memoize paths we visit.
	ancestor := dir
	var supported bool
	for {
		if cached, known := dirs[ancestor]; known {
			supported = cached
			break
		}
		if ancestor == "." {
			supported = RepoLikelyHasTypeScriptIntent(h.root)
			break
		}
		if hasProjectFile(filepath.Join(h.root, ancestor), "tsconfig.json", "jsconfig.json") {
			supported = true
			break
		}
		ancestor = filepath.Dir(ancestor)
	}
	if dirs != nil {
		for current := dir; len(dirs) < maxCachedTypeScriptDirs; current = filepath.Dir(current) {
			dirs[current] = supported
			if current == ancestor {
				break
			}
		}
	}
	return supported
}

func (h *nestedTypeScriptHelper) Definition(rel string, line int, name string) (string, int, bool) {
	if !h.SupportsPath(rel) {
		return "", 0, false
	}
	return h.ResolverHelper.Definition(rel, line, name)
}

// RepoLikelyHasPythonIntent reports whether a repo root carries one of the
// standard Python project markers, used to decide whether to wire the
// resolve-time pyright helper for a tracked repo.
func RepoLikelyHasPythonIntent(absRoot string) bool {
	for _, marker := range []string{
		"pyproject.toml",
		"setup.py",
		"setup.cfg",
		"requirements.txt",
		"requirements.in",
		"Pipfile",
		"poetry.lock",
		"uv.lock",
		"tox.ini",
		".python-version",
	} {
		if _, err := os.Stat(filepath.Join(absRoot, marker)); err == nil {
			return true
		}
	}
	if matches, err := filepath.Glob(filepath.Join(absRoot, "*.py")); err == nil && len(matches) > 0 {
		return true
	}
	return false
}

// RepoLikelyHasCSharpIntent reports whether a repo root carries a root-level
// .NET project marker (a solution or project file), used to decide whether to
// wire the resolve-time C# helper for a tracked repo. Root-level only, like
// the TS/Python probes.
func RepoLikelyHasCSharpIntent(absRoot string) bool {
	for _, pattern := range []string{"*.sln", "*.slnx", "*.csproj"} {
		if matches, err := filepath.Glob(filepath.Join(absRoot, pattern)); err == nil && len(matches) > 0 {
			return true
		}
	}
	return false
}

// CSharpResolverEnv opts the resolve-time C# LSP helper in. OFF by default —
// unlike tsserver/pyright, the Roslyn workspace load behind csharp-ls costs
// minutes and hundreds of MB on a large solution, so repos only pay it when
// the operator asks for LSP-grade C# resolution ("1" / "true").
const CSharpResolverEnv = "GORTEX_LSP_RESOLVER_CSHARP"

// csharpResolverHelperEnabled reports whether the resolve-time C# helper may
// be wired for repos with C# intent.
func csharpResolverHelperEnabled() bool {
	// Set-and-not-falsy, mirroring the sibling GORTEX_LSP_RESOLVER's
	// value vocabulary — "on"/"yes" enable instead of failing silently.
	return strings.TrimSpace(os.Getenv(CSharpResolverEnv)) != "" && !IsFalsyEnv(CSharpResolverEnv)
}

// BuildResolverLSPHelper constructs the resolve-time LSP helper for a
// workspace, choosing the router-cached lazy path (poolSize <= 1, reuses
// the router's idle reaper) or the fresh-spawn pool path (poolSize > 1,
// opt-in via GORTEX_LSP_POOL_SIZE; keeps every spawn alive, so only for
// small tracked-workspace counts).
func BuildResolverLSPHelper(router *lsp.Router, spec *lsp.ServerSpec, absRoot string, poolSize int, logger *zap.Logger) *lsp.ResolverHelper {
	if poolSize <= 1 {
		return lsp.NewLazyResolverHelper(
			func() (*lsp.Provider, func(), error) {
				return router.AcquireSpecWorkspace(spec, absRoot)
			},
			absRoot,
			spec.Extensions,
			0,
			logger,
		)
	}
	return lsp.NewPooledResolverHelper(
		func() (*lsp.Provider, error) {
			return lsp.SpawnProviderForResolver(spec, absRoot, logger)
		},
		absRoot,
		spec.Extensions,
		0,
		poolSize,
		logger,
	)
}

// BuildResolverLSPHelperForRepo constructs a per-repo helper that can route
// each file extension to the appropriate language server. The returned spec
// names are the helpers included in the mux, for logging and diagnostics.
func BuildResolverLSPHelperForRepo(router *lsp.Router, absRoot string, poolSize int, logger *zap.Logger) (resolver.LSPHelper, []string) {
	if router == nil {
		return nil, nil
	}

	var helpers []resolver.LSPHelper
	var specs []string
	tsSpec := preferredSpecName(func(spec *lsp.ServerSpec) bool {
		return router.SpecAvailable(spec.Name)
	}, ".ts")
	add := func(name string, enabled bool) {
		if !enabled {
			return
		}
		spec := lsp.SpecByName(name)
		if spec == nil || !router.Available(spec) {
			return
		}
		base := BuildResolverLSPHelper(router, spec, absRoot, poolSize, logger)
		var helper resolver.LSPHelper = base
		if name == tsSpec && !RepoLikelyHasTypeScriptIntent(absRoot) {
			helper = &nestedTypeScriptHelper{ResolverHelper: base, root: absRoot}
		}
		helpers = append(helpers, helper)
		specs = append(specs, name)
	}

	add(tsSpec, router.SpecAvailable(tsSpec))
	// Python skips a server left out by GORTEX_LSP_DISABLE, or one the build
	// trust gate would refuse in this repository, for the next one.
	if py := router.SpecForExtensionWorkspace(".py", absRoot); py != nil {
		add(py.Name, router.SpecAvailable(py.Name) && RepoLikelyHasPythonIntent(absRoot))
	}
	// C# is opt-in (CSharpResolverEnv): the Roslyn workspace load behind the
	// helper is far heavier than the TS/Python servers'.
	add(preferredSpecName(router.Available, ".cs"),
		csharpResolverHelperEnabled() && RepoLikelyHasCSharpIntent(absRoot))

	return lsp.NewResolverHelperMux(helpers...), specs
}

// preferredSpecName returns the name of the highest-priority registered
// spec covering ext that the given availability check reports live, so
// resolve-time helpers agree with the registry's routing preference
// (tsgo over typescript-language-server). Falls
// back to the priority winner when none is available — the caller
// re-checks availability and skips registration anyway.
func preferredSpecName(available func(*lsp.ServerSpec) bool, ext string) string {
	specs := lsp.SpecsForExtension(ext)
	for _, spec := range specs {
		if available(spec) {
			return spec.Name
		}
	}
	if len(specs) > 0 {
		return specs[0].Name
	}
	return ""
}
