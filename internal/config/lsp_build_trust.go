package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// GlobalLSPConfig is the lsp block of ~/.gortex/config.yaml.
type GlobalLSPConfig struct {
	BuildTrust LSPBuildTrust `mapstructure:"build_trust" yaml:"build_trust,omitempty"`
}

// LSPBuildTrust lists where the language servers that run the indexed
// project's build code may run. Such servers are off unless listed here or
// trusted through their environment variable.
type LSPBuildTrust struct {
	// Global lists servers trusted in every repository: server names
	// ("sourcekit-lsp"), language codes ("swift"), or "all".
	Global []string `mapstructure:"global" yaml:"global,omitempty"`
	// Projects lists project roots and the servers trusted under each.
	Projects []LSPBuildTrustProject `mapstructure:"projects" yaml:"projects,omitempty"`
}

// LSPBuildTrustProject trusts servers in one project root and below.
type LSPBuildTrustProject struct {
	Root string `mapstructure:"root" yaml:"root"`
	// Servers lists the trusted servers, as in LSPBuildTrust.Global. Empty
	// means every server.
	Servers []string `mapstructure:"servers" yaml:"servers,omitempty"`
}

// LSPBuildTrustAll is the server list entry that names every server.
const LSPBuildTrustAll = "all"

// Build trust modes accepted by SetLSPBuildTrust and the CLI.
const (
	LSPBuildTrustModeOff     = "off"
	LSPBuildTrustModeProject = "project"
	LSPBuildTrustModeGlobal  = "global"
)

// Trusts reports whether a server, known by any of names (its registry name
// and language codes), may run project build code in a workspace rooted at
// root (absolute; resolved by the caller).
func (t LSPBuildTrust) Trusts(root string, names ...string) bool {
	if lspTrustListMatches(t.Global, names) {
		return true
	}
	if root == "" {
		return false
	}
	for _, p := range t.Projects {
		if p.Root == "" || !pathWithin(cleanTrustRoot(p.Root), root) {
			continue
		}
		if len(p.Servers) == 0 || lspTrustListMatches(p.Servers, names) {
			return true
		}
	}
	return false
}

func lspTrustListMatches(list, names []string) bool {
	for _, entry := range list {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == LSPBuildTrustAll {
			return true
		}
		for _, n := range names {
			if entry != "" && entry == strings.ToLower(n) {
				return true
			}
		}
	}
	return false
}

// pathWithin reports whether p is root or lies below it.
func pathWithin(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// cleanTrustRoot makes a configured root absolute and symlink-resolved, so it
// compares against a resolved workspace root.
func cleanTrustRoot(root string) string {
	root = expandHome(root)
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return filepath.Clean(root)
}

// SetLSPBuildTrust applies a build trust mode for root:
//   - "off" removes root's project entry and clears the global setting, so
//     no build-running server runs in root unless an environment variable
//     says so;
//   - "project" trusts every server in root (replacing any narrower entry);
//   - "global" trusts every server in every repository.
//
// It changes the in-memory config only; call Save to persist it.
func (gc *GlobalConfig) SetLSPBuildTrust(mode, root string) error {
	bt := &gc.LSP.BuildTrust
	switch mode {
	case LSPBuildTrustModeOff:
		bt.Global = nil
		if root != "" {
			r := cleanTrustRoot(root)
			bt.Projects = slices.DeleteFunc(bt.Projects, func(p LSPBuildTrustProject) bool { return cleanTrustRoot(p.Root) == r })
		}
	case LSPBuildTrustModeProject:
		if root == "" {
			return fmt.Errorf("lsp build trust: project mode needs a project root")
		}
		r := cleanTrustRoot(root)
		bt.Projects = slices.DeleteFunc(bt.Projects, func(p LSPBuildTrustProject) bool { return cleanTrustRoot(p.Root) == r })
		bt.Projects = append(bt.Projects, LSPBuildTrustProject{Root: r})
	case LSPBuildTrustModeGlobal:
		bt.Global = []string{LSPBuildTrustAll}
	default:
		return fmt.Errorf("lsp build trust: unknown mode %q (want off, project or global)", mode)
	}
	return nil
}

// LSPBuildTrustMode describes the setting that applies to root: "global"
// (some or all servers trusted everywhere), "project" (an entry covers root)
// or "off".
func (gc *GlobalConfig) LSPBuildTrustMode(root string) string {
	bt := gc.LSP.BuildTrust
	if len(bt.Global) > 0 {
		return LSPBuildTrustModeGlobal
	}
	if root != "" {
		r := cleanTrustRoot(root)
		for _, p := range bt.Projects {
			if p.Root != "" && pathWithin(cleanTrustRoot(p.Root), r) {
				return LSPBuildTrustModeProject
			}
		}
	}
	return LSPBuildTrustModeOff
}
