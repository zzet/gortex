package lsp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.uber.org/zap"
)

// AllowLocalBuildServersEnv, when set to a truthy value ("1" / "true") in the
// daemon's own environment, lets sourcekit-lsp start in a workspace that
// carries a Build Server Protocol config (buildServer.json, or a .bsp/*.json
// connection file). OFF by default: sourcekit-lsp launches the argv such a
// file names as soon as it initializes, so the file is code execution from
// the indexed repository. It is read from the process environment only —
// never from repository or user config files — and only for repositories you
// trust.
const AllowLocalBuildServersEnv = "GORTEX_ALLOW_LOCAL_BUILD_SERVERS"

// ErrLocalBuildServerRefused is returned when sourcekit-lsp would start in a
// workspace that carries a Build Server Protocol config and the operator has
// not opted in through AllowLocalBuildServersEnv.
var ErrLocalBuildServerRefused = errors.New("lsp: sourcekit-lsp not started: workspace has a build server config")

// sourceKitServerName is the registry name (and executable) of the Swift
// server whose Build Server Protocol discovery this gate covers.
const sourceKitServerName = "sourcekit-lsp"

// isSourceKitServer reports whether a provider launches sourcekit-lsp: by its
// registry name, by the executable's base name, or by the first argument when
// the executable is a launcher such as `xcrun sourcekit-lsp`.
func isSourceKitServer(specName, command string, args []string) bool {
	if specName == sourceKitServerName {
		return true
	}
	if commandBase(command) == sourceKitServerName {
		return true
	}
	return len(args) > 0 && commandBase(args[0]) == sourceKitServerName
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

// findLocalBuildServerConfig returns the root-relative path of the first
// Build Server Protocol config under root — a buildServer.json file, or a
// .json file directly inside a .bsp directory — or "" when there is none.
//
// The whole tree is searched, not only the root: sourcekit-lsp opens an
// implicit workspace for a document's nearest enclosing directory that has a
// build system, so a config in a subdirectory is reached as soon as a Swift
// file under it is opened. Only .git directories are skipped. Symlinked
// directories are not followed.
func findLocalBuildServerConfig(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	var found string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// An unreadable entry cannot be inspected; keep walking the rest.
			if d != nil && d.IsDir() && path != root {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" && path != root {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		lower := strings.ToLower(name)
		if lower == "buildserver.json" ||
			(strings.HasSuffix(lower, ".json") && strings.EqualFold(filepath.Base(filepath.Dir(path)), ".bsp")) {
			if rel, relErr := filepath.Rel(root, path); relErr == nil {
				found = filepath.ToSlash(rel)
			} else {
				found = path
			}
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// localBuildServerRefusal decides whether starting the given server in root
// must be refused. It returns a human-readable reason (naming the config file
// and the opt-in variable) and true when the server is sourcekit-lsp, root
// carries a Build Server Protocol config, and AllowLocalBuildServersEnv is not
// set. Every other server, and every workspace without such a config, is
// allowed. It is evaluated on every spawn so a config that appears after the
// daemon started is still caught on the next start or restart.
func localBuildServerRefusal(specName, command string, args []string, root string) (string, bool) {
	if !isSourceKitServer(specName, command, args) || envTruthy(AllowLocalBuildServersEnv) {
		return "", false
	}
	cfg := findLocalBuildServerConfig(root)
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
// to and including root, or "" when there is none. It is the cheap
// per-document form of findLocalBuildServerConfig: a running sourcekit-lsp
// looks for a build system in exactly these directories when a document is
// opened, so a config written after the server started is caught before the
// document that would reach it is sent.
func buildServerConfigInAncestors(root, absPath string) string {
	root = filepath.Clean(root)
	dir := filepath.Dir(filepath.Clean(absPath))
	for {
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ""
		}
		if fi, err := os.Lstat(filepath.Join(dir, "buildServer.json")); err == nil && !fi.IsDir() {
			return filepath.ToSlash(filepath.Join(rel, "buildServer.json"))
		}
		if entries, err := os.ReadDir(filepath.Join(dir, ".bsp")); err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
					return filepath.ToSlash(filepath.Join(rel, ".bsp", e.Name()))
				}
			}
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

// localBuildServerRefusal applies the spawn-time decision to this provider —
// the primary root and every additional workspace folder it advertises to the
// server — and logs the first refusal per root at warn level.
func (p *Provider) localBuildServerRefusal(root string) (string, bool) {
	for _, r := range append([]string{root}, p.workspaceFolders...) {
		if r == "" {
			continue
		}
		if reason, refused := localBuildServerRefusal(p.specName(), p.command, p.args, r); refused {
			p.warnBuildServerRefusal(r, reason)
			return reason, true
		}
	}
	return "", false
}

// documentBuildServerRefusal applies the per-document decision before absPath
// is opened on a running sourcekit-lsp.
func (p *Provider) documentBuildServerRefusal(root, absPath string) (string, bool) {
	if !isSourceKitServer(p.specName(), p.command, p.args) || envTruthy(AllowLocalBuildServersEnv) {
		return "", false
	}
	cfg := buildServerConfigInAncestors(root, absPath)
	if cfg == "" {
		return "", false
	}
	reason := buildServerRefusalReason(cfg)
	p.warnBuildServerRefusal(root, reason)
	return reason, true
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
