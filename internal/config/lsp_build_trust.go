package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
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
	cleanRoot := cleanTrustRoot(root)
	for _, p := range t.Projects {
		if p.Root == "" || !pathWithin(cleanTrustRoot(p.Root), cleanRoot) {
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

// pathWithin reports whether p is root or lies below it. Exact matches are
// accepted without touching the filesystem. A match that appears only after
// Unicode-form or case folding is accepted only when os.SameFile confirms
// that the directory at root's depth is the stored root; any stat error
// trusts nothing.
func pathWithin(root, p string) bool {
	if root == "" || p == "" {
		return false
	}
	root = filepath.Clean(root)
	p = filepath.Clean(p)
	if pathWithinExact(root, p) {
		return true
	}
	prefix, ok := foldedPrefixAtDepth(root, p)
	if !ok {
		return false
	}
	return sameExistingFile(root, prefix)
}

// pathWithinExact compares byte for byte. filepath.Rel is not used: on
// Windows it compares components case-insensitively, which would let a
// differently-cased spelling through without the os.SameFile check.
func pathWithinExact(root, p string) bool {
	if p == root {
		return true
	}
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		root += string(filepath.Separator)
	}
	return strings.HasPrefix(p, root)
}

// sameTrustRoot reports whether a and b refer to the same root directory: an
// exact match, or folded-equal paths confirmed by os.SameFile.
func sameTrustRoot(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	if !foldedPathsEqual(a, b) {
		return false
	}
	return sameExistingFile(a, b)
}

func splitAbsCleanPath(clean string) (vol, base string, elems []string, ok bool) {
	if !filepath.IsAbs(clean) {
		return "", "", nil, false
	}
	sep := string(filepath.Separator)
	vol = filepath.VolumeName(clean)
	rest := clean[len(vol):]
	if strings.HasPrefix(rest, sep) {
		base = vol + sep
		rest = strings.TrimPrefix(rest, sep)
	} else {
		base = vol
	}
	if rest != "" {
		elems = strings.Split(rest, sep)
	}
	return vol, base, elems, true
}

func foldSegmentEqual(a, b string) bool {
	if a == b {
		return true
	}
	return strings.EqualFold(pathkey.Normalize(a), pathkey.Normalize(b))
}

// foldedPrefixAtDepth checks whether p matches root (or lies below it) once
// volume names and path components are NFC- and case-folded, and returns the
// prefix of p at root's depth.
func foldedPrefixAtDepth(root, p string) (string, bool) {
	rVol, _, rElems, rOK := splitAbsCleanPath(root)
	pVol, pBase, pElems, pOK := splitAbsCleanPath(p)
	if !rOK || !pOK || !foldSegmentEqual(rVol, pVol) || len(pElems) < len(rElems) {
		return "", false
	}
	for i, re := range rElems {
		if !foldSegmentEqual(re, pElems[i]) {
			return "", false
		}
	}
	if len(rElems) == 0 {
		return filepath.Clean(pBase), true
	}
	return pBase + strings.Join(pElems[:len(rElems)], string(filepath.Separator)), true
}

func foldedPathsEqual(a, b string) bool {
	aVol, _, aElems, aOK := splitAbsCleanPath(a)
	bVol, _, bElems, bOK := splitAbsCleanPath(b)
	if !aOK || !bOK || len(aElems) != len(bElems) || !foldSegmentEqual(aVol, bVol) {
		return false
	}
	for i, ae := range aElems {
		if !foldSegmentEqual(ae, bElems[i]) {
			return false
		}
	}
	return true
}

func sameExistingFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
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

// SetLSPBuildTrust applies a build trust mode for root, so that afterwards
// the setting for root is exactly what the mode says:
//   - "off" clears the global setting and removes every project entry that
//     covers root — root's own and any parent's, since a parent entry would
//     keep root trusted — so no build-running server runs in root unless an
//     environment variable says so;
//   - "project" trusts every server in root (replacing any entry for root)
//     and clears the global setting, which would otherwise trust every other
//     repository too;
//   - "global" trusts every server in every repository.
//
// It changes the in-memory config only; call Save to persist it. It is for
// explicit user commands: Save writes a change made here even when the config
// file is missing, while a background save of trust loaded earlier does not.
func (gc *GlobalConfig) SetLSPBuildTrust(mode, root string) error {
	_, err := gc.SetLSPBuildTrustReport(mode, root)
	return err
}

// SetLSPBuildTrustReport is SetLSPBuildTrust that also returns the project
// roots it removed.
func (gc *GlobalConfig) SetLSPBuildTrustReport(mode, root string) ([]string, error) {
	bt := &gc.LSP.BuildTrust
	var removed []string
	drop := func(match func(entry string) bool) {
		bt.Projects = slices.DeleteFunc(bt.Projects, func(p LSPBuildTrustProject) bool {
			if p.Root != "" && match(cleanTrustRoot(p.Root)) {
				removed = append(removed, cleanTrustRoot(p.Root))
				return true
			}
			return false
		})
	}
	switch mode {
	case LSPBuildTrustModeOff:
		bt.Global = nil
		if root != "" {
			r := cleanTrustRoot(root)
			drop(func(entry string) bool { return pathWithin(entry, r) })
		}
	case LSPBuildTrustModeProject:
		if root == "" {
			return nil, fmt.Errorf("lsp build trust: project mode needs a project root")
		}
		r := cleanTrustRoot(root)
		bt.Global = nil
		drop(func(entry string) bool { return sameTrustRoot(entry, r) })
		removed = nil // replaced by the new entry, not removed
		bt.Projects = append(bt.Projects, LSPBuildTrustProject{Root: r})
	case LSPBuildTrustModeGlobal:
		bt.Global = []string{LSPBuildTrustAll}
	default:
		return nil, fmt.Errorf("lsp build trust: unknown mode %q (want off, project or global)", mode)
	}
	gc.buildTrustSet = true
	return removed, nil
}

// LSPBuildTrustMode describes the setting that applies to root: "global"
// (every server trusted everywhere), "global: <servers>" for a narrower
// global list, "project" (an entry covering root trusts every server),
// "project: <servers>" for a narrower entry, or "off".
func (gc *GlobalConfig) LSPBuildTrustMode(root string) string {
	bt := gc.LSP.BuildTrust
	if len(bt.Global) > 0 {
		if lspTrustListMatches(bt.Global, nil) {
			return LSPBuildTrustModeGlobal
		}
		return LSPBuildTrustModeGlobal + ": " + strings.Join(bt.Global, ", ")
	}
	if root != "" {
		r := cleanTrustRoot(root)
		var narrow []string
		for _, p := range bt.Projects {
			if p.Root == "" || !pathWithin(cleanTrustRoot(p.Root), r) {
				continue
			}
			if len(p.Servers) == 0 || lspTrustListMatches(p.Servers, nil) {
				return LSPBuildTrustModeProject
			}
			narrow = append(narrow, p.Servers...)
		}
		if len(narrow) > 0 {
			return LSPBuildTrustModeProject + ": " + strings.Join(narrow, ", ")
		}
	}
	return LSPBuildTrustModeOff
}
