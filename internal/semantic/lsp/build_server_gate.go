package lsp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.uber.org/zap"
)

// AllowLocalBuildServersEnv, when set to a truthy value ("1" / "true") in the
// daemon's own environment, lets sourcekit-lsp start in a workspace that
// carries a Build Server Protocol config (buildServer.json, or a file in a
// .bsp directory). OFF by default: sourcekit-lsp launches the argv such a
// file names as soon as it initializes, so the file is code execution from
// the indexed repository. It is read from the daemon's environment only —
// never from repository or user config files, and not by an embedded
// `gortex mcp` (see IgnoreTrustEnvironment) — and only for repositories you
// trust.
const AllowLocalBuildServersEnv = "GORTEX_ALLOW_LOCAL_BUILD_SERVERS"

// ErrLocalBuildServerRefused is returned when sourcekit-lsp would start in, or
// open a document under, a directory that carries a Build Server Protocol
// config and the operator has not opted in through AllowLocalBuildServersEnv.
var ErrLocalBuildServerRefused = errors.New("lsp: sourcekit-lsp not started: workspace has a build server config")

// sourceKitServerName is the registry name (and executable) of the Swift
// server whose Build Server Protocol discovery this gate covers.
const sourceKitServerName = "sourcekit-lsp"

// isSourceKitServer reports whether a provider launches sourcekit-lsp: by its
// registry name, by the executable's base name, or by any argument's base name
// when the executable is a launcher (`xcrun --toolchain … sourcekit-lsp`,
// `env FOO=1 sourcekit-lsp`, `swiftly run sourcekit-lsp`). Providers that
// serve Swift are gated by Provider.gatesBuildServers as well, whatever they
// launch.
func isSourceKitServer(specName, command string, args []string) bool {
	if specName == sourceKitServerName || commandBase(command) == sourceKitServerName {
		return true
	}
	return slices.ContainsFunc(args, func(a string) bool { return commandBase(a) == sourceKitServerName })
}

// commandBase is the executable's base name without a Windows .exe suffix,
// lower-cased. It splits on both separators so a Windows path is classified
// the same on every host.
func commandBase(command string) string {
	command = strings.TrimSpace(command)
	if i := strings.LastIndexAny(command, `/\`); i >= 0 {
		command = command[i+1:]
	}
	command = strings.ToLower(command)
	return strings.TrimSuffix(command, ".exe")
}

// dirBuildServerConfig returns the dir-relative name of a Build Server
// Protocol config sourcekit-lsp would read in dir — buildServer.json, or any
// non-directory entry of a .bsp directory (sourcekit-lsp applies no extension
// filter there) — or "" when there is none. Links are followed, so a .bsp
// that is a symlink to a directory is read like one.
func dirBuildServerConfig(dir string) string {
	if fi, err := os.Stat(filepath.Join(dir, "buildServer.json")); err == nil && !fi.IsDir() {
		return "buildServer.json"
	}
	bsp := filepath.Join(dir, ".bsp")
	if fi, err := os.Stat(bsp); err == nil && fi.IsDir() {
		if entries, err := os.ReadDir(bsp); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					return ".bsp/" + e.Name()
				}
			}
		}
	}
	return ""
}

// resolvedDir symlink-resolves dir, falling back to its clean form.
func resolvedDir(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

// rootBuildServerConfig returns the config sourcekit-lsp would read at a
// workspace root, checked through the root's symlink-resolved path, or "".
// Only the root is checked: sourcekit-lsp's own search for a document's build
// system stops at the workspace root, and a config in a subdirectory is caught
// per document (buildServerConfigInAncestors) before a file under it is
// opened — so one nested config does not disable Swift for the whole
// repository.
func rootBuildServerConfig(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	return dirBuildServerConfig(resolvedDir(root))
}

// localBuildServerRefusal decides whether starting the given server in root
// must be refused. It returns a human-readable reason (naming the config file
// and the opt-in variable) and true when the server is sourcekit-lsp, the root
// carries a Build Server Protocol config, and AllowLocalBuildServersEnv is not
// set. Every other server, and every workspace without such a config, is
// allowed. It is evaluated on every spawn so a config that appears after the
// daemon started is still caught on the next start or restart.
func localBuildServerRefusal(specName, command string, args []string, root string) (string, bool) {
	if !isSourceKitServer(specName, command, args) || trustEnv(AllowLocalBuildServersEnv) {
		return "", false
	}
	cfg := rootBuildServerConfig(root)
	if cfg == "" {
		return "", false
	}
	return buildServerRefusalReason(cfg), true
}

// buildServerRefusalReason is the skip reason surfaced in logs, enrichment
// status and on-demand errors.
func buildServerRefusalReason(cfg string) string {
	return fmt.Sprintf("sourcekit-lsp skipped: the workspace has a build server config (%s) that sourcekit-lsp would run; set %s=1 in the daemon environment to allow it for trusted repositories",
		cfg, AllowLocalBuildServersEnv)
}

// buildServerConfigInAncestors returns the root-relative path of a Build
// Server Protocol config in absPath's directory or any directory above it up
// to and including root, or "" when there is none. A running sourcekit-lsp
// looks for a build system in exactly these directories when a document is
// opened, so a config written after the server started, or one in a
// subdirectory, is caught before the document that would reach it is sent.
// The chain is checked as spelled and symlink-resolved, so a root or document
// reached through a link cannot route around it. memo, when non-nil, caches
// the directories found to hold a config for the length of one pass.
func buildServerConfigInAncestors(root, absPath string, memo map[string]string) string {
	dir := filepath.Dir(filepath.Clean(absPath))
	if cfg := ancestorChainConfig(filepath.Clean(root), dir, memo); cfg != "" {
		return cfg
	}
	return ancestorChainConfig(resolvedDir(root), resolvedDir(dir), memo)
}

// ancestorChainConfig walks dir up to root (inclusive) and returns the first
// config found, as a root-relative slash path. A dir outside root has no
// chain to walk.
func ancestorChainConfig(root, dir string, memo map[string]string) string {
	for {
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ""
		}
		// Only finds are memoised: a directory found clean is checked again,
		// so a config written into it later in the pass is still caught.
		cfg := memo[dir]
		if cfg == "" {
			cfg = dirBuildServerConfig(dir)
			if cfg != "" && memo != nil {
				memo[dir] = cfg
			}
		}
		if cfg != "" {
			return filepath.ToSlash(filepath.Join(rel, cfg))
		}
		if rel == "." {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// buildServerWarned remembers the workspace roots whose refusal was already
// logged, so the warning appears once per root rather than on every retry.
var buildServerWarned sync.Map

// specName is the provider's registry name, or "" without a spec.
func (p *Provider) specName() string {
	if p.spec != nil {
		return p.spec.Name
	}
	return ""
}

// gatesBuildServers reports whether this provider is subject to the build
// server gate: it launches sourcekit-lsp, or it serves Swift (whose servers
// read the same configs) through any launcher.
func (p *Provider) gatesBuildServers() bool {
	if trustEnv(AllowLocalBuildServersEnv) {
		return false
	}
	return isSourceKitServer(p.specName(), p.command, p.args) || slices.Contains(p.languages, "swift")
}

// localBuildServerRefusal applies the spawn-time decisions to this provider —
// the primary root and every additional workspace folder it advertises to the
// server: the build server gate (a Build Server Protocol config at the root),
// then the build trust gate (build_trust_gate.go). The first refusal per root
// is logged at warn level. err wraps the refusing gate's sentinel.
func (p *Provider) localBuildServerRefusal(root string) (string, error) {
	roots := append([]string{root}, p.workspaceFolders...)
	if p.gatesBuildServers() {
		for _, r := range roots {
			if cfg := rootBuildServerConfig(r); cfg != "" {
				reason := buildServerRefusalReason(cfg)
				p.warnBuildServerRefusal(r, reason)
				return reason, fmt.Errorf("%w: %s", ErrLocalBuildServerRefused, reason)
			}
		}
	}
	for _, r := range roots {
		if reason, refused := p.buildTrustRefusal(r, ""); refused {
			return reason, fmt.Errorf("%w: %s", ErrUntrustedBuild, reason)
		}
	}
	return "", nil
}

// documentBuildServerRefusal applies the per-document decisions before
// absPath is opened on a running server: a Build Server Protocol config in
// its directory chain, then build files that are not committed. memo (may be
// nil) caches the build server finds for one pass.
func (p *Provider) documentBuildServerRefusal(root, absPath string, memo map[string]string) error {
	if p.gatesBuildServers() {
		if cfg := buildServerConfigInAncestors(root, absPath, memo); cfg != "" {
			reason := buildServerRefusalReason(cfg)
			p.warnBuildServerRefusal(root, reason)
			return fmt.Errorf("%w: %s", ErrLocalBuildServerRefused, reason)
		}
	}
	if reason, refused := p.buildTrustRefusal(root, absPath); refused {
		return fmt.Errorf("%w: %s", ErrUntrustedBuild, reason)
	}
	return nil
}

// warnBuildServerRefusal logs the first refusal per workspace root.
func (p *Provider) warnBuildServerRefusal(root, reason string) {
	if p.logger == nil {
		return
	}
	if _, seen := buildServerWarned.LoadOrStore(root, struct{}{}); seen {
		return
	}
	p.logger.Warn("lsp: sourcekit-lsp not started, workspace has a build server config",
		zap.String("workspace", root),
		zap.String("reason", reason),
		zap.String("opt_in_env", AllowLocalBuildServersEnv))
}
