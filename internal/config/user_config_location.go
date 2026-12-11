package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

// The user config is found through HOME and XDG_CONFIG_HOME, which whatever
// launches Gortex can set. A file that resolves to a place inside a
// repository — the one Gortex serves, a tracked one, or the directory it was
// started in — is repository content, not the user's own config, so the
// settings that let Gortex run more code (lsp.build_trust, mcp.allow_embedded)
// are not read from it.

// AccountHomeDir returns the home directory the account database records
// for the current user. Without an entry there the lookup falls back to $HOME,
// so it is used only to exempt the working directory. Swappable in tests.
var AccountHomeDir = func() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.HomeDir
}

// UserConfigInsideRoot returns the directory, among roots and the current
// working directory, that contains the user config at path, or "" when none
// does. Both are compared as spelled and with symbolic links resolved, case-
// insensitively where the filesystem is, and by file identity, so a
// differently-spelled or linked path to the same place still counts.
//
// The working directory is not counted when it is the account's home
// directory or one of its ancestors (such as "/", a service's working
// directory), where the user's own config lives. roots — the served and
// tracked repositories — get no such exemption: the account lookup falls back
// to $HOME when the account database has no entry, so "home" can be whatever
// the launching process chose.
func UserConfigInsideRoot(path string, roots ...string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		root = expandHome(root)
		if pathInside(path, root) {
			return root
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if home := AccountHomeDir(); home != "" && pathInside(home, wd) {
		return ""
	}
	if pathInside(path, wd) {
		return wd
	}
	return ""
}

// pathInside reports whether p is dir or lies below it: lexically (folded as
// pathkey compares paths), after resolving symbolic links, or because one of
// p's resolved ancestors is the same directory as dir.
func pathInside(p, dir string) bool {
	p, dir = absClean(p), absClean(dir)
	if pathkey.HasPathPrefix(p, dir) {
		return true
	}
	realP, realDir := pathkey.CanonicalPath(p), pathkey.CanonicalPath(dir)
	if pathkey.HasPathPrefix(realP, realDir) {
		return true
	}
	di, err := os.Stat(realDir)
	if err != nil || !di.IsDir() {
		return false
	}
	for cur := realP; ; {
		if fi, err := os.Stat(cur); err == nil && os.SameFile(fi, di) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func absClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}
