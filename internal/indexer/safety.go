package indexer

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/pathkey"
)

// UnsafeIndexRootReason returns a human-readable reason when indexing or
// tracking the given path from an operator channel (the CLI, the control
// socket) would be dangerous, or "" when the path is safe. Refused: the
// filesystem root, a drive root, the user's home directory, and any ancestor
// of home (/home, /Users, C:\Users) that is not itself a git work-tree root.
// Such a location walks an unbounded tree — every repo, cache and dotfile
// under home — and a tracked root is also the file-access boundary for the
// path-taking tools, so the caller should require an explicit override.
//
// An ancestor of home that IS a git work-tree root is allowed: that is a
// devcontainer or CI workspace with HOME set inside the checkout.
//
// The path is compared with the home directory both by spelling (lexical,
// symlink-resolved, case-folded where the volume is case-insensitive) and by
// filesystem identity (os.SameFile), so a second spelling that symlink
// resolution does not see — a macOS firmlink such as /System/Volumes/Data,
// a bind mount, a Windows \\?\ or UNC path — is refused like the original.
func UnsafeIndexRootReason(path string) string {
	return broadRootReason(path, false)
}

// AgentUnsafeRootReason is UnsafeIndexRootReason for an agent session: it
// refuses every ancestor of home, including one that is a git work-tree root.
// There is no override on the agent channel.
func AgentUnsafeRootReason(path string) string {
	return broadRootReason(path, true)
}

// unsafeRootBlocked reports the refusal reason for indexing or tracking path,
// or ("", false) when the path is safe or the caller explicitly forced the
// operation. It is the shared gate behind the index and track entry points.
func unsafeRootBlocked(path string, force bool) (reason string, blocked bool) {
	if force {
		return "", false
	}
	if r := UnsafeIndexRootReason(path); r != "" {
		return r, true
	}
	return "", false
}

// broadRootRemedy is the operator remedy appended to a broad-root refusal on
// the track path.
func broadRootRemedy(path string) string {
	return "to track it anyway, run `gortex track --force " + path +
		"` from a terminal or set `allow_broad_root: true` on its repos entry in the global config"
}

// rootClass orders what a candidate root is, broadest last, so the
// strongest match across every spelling wins.
type rootClass int

const (
	rootSafe rootClass = iota
	rootHomeAncestor
	rootHome
	rootDrive
	rootFilesystem
)

func broadRootReason(path string, strict bool) string {
	abs, ok := cleanAbs(path)
	if !ok {
		return ""
	}
	homes := homeDirs()
	class, home := rootSafe, ""
	for _, spelling := range spellingsOf(abs) {
		if c, h := lexicalRootClass(spelling, homes); c > class {
			class, home = c, h
		}
	}
	if c, h := identityRootClass(abs, homes); c > class {
		class, home = c, h
	}
	switch class {
	case rootFilesystem:
		return "refusing to index the filesystem root " + abs + " — this would crawl the entire machine"
	case rootDrive:
		return "refusing to index the drive root " + abs + " — this would crawl the entire drive"
	case rootHome:
		return "refusing to index the home directory " + abs + " — this would crawl every project and dotfile under it"
	case rootHomeAncestor:
		if strict {
			return "refusing to index " + abs + " — it contains the home directory " + home +
				", so this would crawl every project and dotfile under it"
		}
		if IsGitWorkTreeRoot(abs) {
			return ""
		}
		return "refusing to index " + abs + " — it contains the home directory " + home +
			" and is not a git repository root, so this would crawl every project and dotfile under it"
	}
	return ""
}

// lexicalRootClass classifies one clean absolute spelling by comparing
// strings only, so it also covers paths that do not exist.
func lexicalRootClass(abs string, homes []string) (rootClass, string) {
	if isFilesystemRoot(abs) {
		return rootFilesystem, ""
	}
	if isDriveRoot(abs) {
		return rootDrive, ""
	}
	class, home := rootSafe, ""
	for _, h := range homes {
		switch {
		case pathkey.EqualPaths(abs, h):
			return rootHome, h
		case pathkey.HasPathPrefix(h, abs): // home lies below abs
			class, home = rootHomeAncestor, h
		}
	}
	return class, home
}

// identityRootClass classifies an existing path by filesystem identity: it is
// the filesystem root, or the same directory as a home directory or one of
// its ancestors, whatever spelling reached it.
func identityRootClass(abs string, homes []string) (rootClass, string) {
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return rootSafe, ""
	}
	if runtime.GOOS != "windows" {
		if root, err := os.Stat(string(filepath.Separator)); err == nil && os.SameFile(info, root) {
			return rootFilesystem, ""
		}
	}
	class, home := rootSafe, ""
	for _, h := range homes {
		for cur, depth := h, 0; ; depth++ {
			parent := filepath.Dir(cur)
			if ci, err := os.Stat(cur); err == nil && os.SameFile(info, ci) {
				c := rootHomeAncestor
				switch {
				case depth == 0:
					c = rootHome
				case parent == cur && runtime.GOOS == "windows":
					c = rootDrive
				case parent == cur:
					c = rootFilesystem
				}
				if c > class {
					class, home = c, h
				}
			}
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return class, home
}

// AgentProtectedTreeReason returns a reason when an agent session must not
// track path because it is, or lies inside, a hidden directory directly under
// home (~/.config, ~/.ssh, ~/.oh-my-zsh, ~/.password-store, ...) or a system
// or tool tree (/etc, /usr, /var, /opt, /System, /Library, Homebrew,
// %ProgramFiles%, %WINDIR%, ...). Those trees hold configuration, credentials
// and executables, so putting them inside the file-access boundary hands an
// agent a code-execution primitive even when they contain a git repository.
// "" means path is not in such a tree. Paths below the OS temp directory are
// not treated as system trees.
//
// Like UnsafeIndexRootReason, the check runs on the given, symlink-resolved
// and filesystem-identity forms of the path.
func AgentProtectedTreeReason(path string) string {
	abs, ok := cleanAbs(path)
	if !ok {
		return ""
	}
	homes := homeDirs()
	spellings := spellingsOf(abs)
	chain := ancestorChain(abs)

	// A hidden directory directly under home, by spelling ...
	for _, s := range spellings {
		for _, h := range homes {
			if dot := hiddenHomeChild(s, h); dot != "" {
				return hiddenHomeReason(abs, filepath.Join(h, dot))
			}
		}
	}
	// ... and by identity: the parent of some dot-named ancestor IS home.
	homeInfos := statAll(homes)
	for i := 0; i+1 < len(chain); i++ {
		name := filepath.Base(chain[i].path)
		if !strings.HasPrefix(name, ".") || chain[i+1].info == nil {
			continue
		}
		for j, hi := range homeInfos {
			if hi != nil && os.SameFile(chain[i+1].info, hi) {
				return hiddenHomeReason(abs, filepath.Join(homes[j], name))
			}
		}
	}

	roots := systemTreeRoots()
	if insideTempDir(spellings, chain, roots) {
		return ""
	}
	for _, s := range spellings {
		for _, r := range roots {
			if pathkey.HasPathPrefix(s, r) {
				return systemTreeReason(abs, r)
			}
		}
	}
	rootInfos := statAll(roots)
	for _, link := range chain {
		if link.info == nil {
			continue
		}
		for j, ri := range rootInfos {
			if ri != nil && os.SameFile(link.info, ri) {
				return systemTreeReason(abs, roots[j])
			}
		}
	}
	return ""
}

func hiddenHomeReason(abs, dir string) string {
	return "refusing to track " + abs + " from an agent session: it is inside " + dir +
		", a hidden directory in your home directory that holds configuration or credentials"
}

func systemTreeReason(abs, root string) string {
	return "refusing to track " + abs + " from an agent session: it is inside " + root +
		", a system or tool directory"
}

// hiddenHomeChild returns the first path component of abs below home when it
// is a dot-directory, or "" when abs is not inside a hidden child of home.
func hiddenHomeChild(abs, home string) string {
	if pathkey.EqualPaths(abs, home) || !pathkey.HasPathPrefix(abs, home) {
		return ""
	}
	rel, err := filepath.Rel(pathkey.IdentityKey(home), pathkey.IdentityKey(abs))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	if strings.HasPrefix(first, ".") {
		return first
	}
	return ""
}

// insideTempDir reports whether the path lies below the OS temp directory,
// provided that directory is not itself a system tree root or an ancestor of
// one (a TMPDIR of /var or / must not unlock /var).
func insideTempDir(spellings []string, chain []chainLink, roots []string) bool {
	tmp, ok := cleanAbs(os.TempDir())
	if !ok {
		return false
	}
	tmps := spellingsOf(tmp)
	for _, t := range tmps {
		for _, r := range roots {
			if pathkey.HasPathPrefix(r, t) {
				return false
			}
		}
	}
	for _, s := range spellings {
		for _, t := range tmps {
			if pathkey.HasPathPrefix(s, t) {
				return true
			}
		}
	}
	ti, err := os.Stat(tmp)
	if err != nil {
		return false
	}
	for _, link := range chain {
		if link.info != nil && os.SameFile(link.info, ti) {
			return true
		}
	}
	return false
}

// systemTreeRoots lists the system and tool trees an agent session may not
// track into. Only the host's own conventions are listed; entries that do not
// exist never match by identity.
func systemTreeRoots() []string {
	if runtime.GOOS == "windows" {
		var roots []string
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "ProgramData", "WINDIR", "SystemRoot"} {
			if v := os.Getenv(env); filepath.IsAbs(v) {
				roots = append(roots, filepath.Clean(v))
			}
		}
		return roots
	}
	return []string{
		"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
		"/boot", "/dev", "/proc", "/sys", "/var", "/opt", "/root", "/snap",
		"/System", "/Library", "/Applications", "/private/etc", "/private/var",
		"/opt/homebrew", "/usr/local/Homebrew",
	}
}

// IsGitWorkTreeRoot reports whether dir is the root of a real git work tree:
// it holds a `.git` directory that is a git dir, or a `.git` file whose
// `gitdir:` line names one (a linked worktree or a submodule). A git dir has a
// HEAD that is a symbolic ref or an object id, plus objects/ and refs/ — its
// own, or those of the common dir a linked worktree points at. A bare marker
// (an empty .git directory, a garbage .git file) is not a work tree. No git
// subprocess is run.
func IsGitWorkTreeRoot(dir string) bool {
	marker := filepath.Join(dir, ".git")
	info, err := os.Stat(marker)
	if err != nil {
		return false
	}
	if info.IsDir() {
		return isGitDir(marker)
	}
	content, err := readSmallFile(marker)
	if err != nil {
		return false
	}
	line, _, _ := strings.Cut(content, "\n")
	target, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	target = strings.TrimSpace(target)
	if !ok || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return isGitDir(target)
}

func isGitDir(gitDir string) bool {
	head, err := readSmallFile(filepath.Join(gitDir, "HEAD"))
	if err != nil || !plausibleHead(head) {
		return false
	}
	if hasObjectsAndRefs(gitDir) {
		return true
	}
	common, err := readSmallFile(filepath.Join(gitDir, "commondir"))
	if err != nil || common == "" {
		return false
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitDir, common)
	}
	return hasObjectsAndRefs(common)
}

func hasObjectsAndRefs(gitDir string) bool {
	for _, sub := range []string{"objects", "refs"} {
		info, err := os.Stat(filepath.Join(gitDir, sub))
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// plausibleHead accepts what git itself writes to HEAD: a symbolic ref under
// refs/, or a SHA-1 / SHA-256 object id.
func plausibleHead(head string) bool {
	if ref, ok := strings.CutPrefix(head, "ref:"); ok {
		return strings.HasPrefix(strings.TrimSpace(ref), "refs/")
	}
	if len(head) != 40 && len(head) != 64 {
		return false
	}
	for _, c := range head {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// readSmallFile returns the trimmed content of a regular file of at most
// 4 KiB — git's HEAD, commondir and .git pointer files are a single line.
func readSmallFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", os.ErrInvalid
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// accountHomeDir is the home directory recorded for the running account. It
// does not change for the life of the process, so it is looked up once.
var accountHomeDir = sync.OnceValue(func() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.HomeDir
})

// homeDirs returns every spelling of the user's home directory the broad-root
// rules compare against: $HOME (USERPROFILE on Windows) and the account's
// recorded home directory — they can differ, and $HOME can be unset — plus
// the symlink-resolved form of each. A relative value is not a home directory
// and is ignored.
func homeDirs() []string {
	var out []string
	add := func(h string) {
		if h == "" || !filepath.IsAbs(h) {
			return
		}
		for _, s := range spellingsOf(filepath.Clean(h)) {
			dup := false
			for _, o := range out {
				if pathkey.EqualPaths(o, s) {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, s)
			}
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		add(h)
	}
	add(accountHomeDir())
	// macOS reaches the data volume through firmlinks, so home also lives at
	// /System/Volumes/Data<home>. Knowing that spelling lets the lexical arm
	// see that /System/Volumes/Data — which is not the same directory as any
	// ancestor of /Users/<u> — still contains home.
	if runtime.GOOS == "darwin" {
		for _, h := range out {
			if alias := darwinDataVolume + h; !strings.HasPrefix(h, darwinDataVolume+"/") && sameDir(alias, h) {
				add(alias)
			}
		}
	}
	return out
}

const darwinDataVolume = "/System/Volumes/Data"

// sameDir reports whether a and b both exist and are the same directory.
func sameDir(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// cleanAbs returns the clean absolute form of path.
func cleanAbs(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

// spellingsOf returns abs and, when it differs, its symlink-resolved form.
func spellingsOf(abs string) []string {
	if canonical := pathkey.CanonicalExistingRoot(abs); canonical != abs {
		return []string{abs, canonical}
	}
	return []string{abs}
}

type chainLink struct {
	path string
	info os.FileInfo // nil when the directory cannot be stat'd
}

// ancestorChain returns abs and each of its ancestors up to the volume root,
// innermost first, with their stat results.
func ancestorChain(abs string) []chainLink {
	var chain []chainLink
	for cur := abs; ; {
		var info os.FileInfo
		if fi, err := os.Stat(cur); err == nil {
			info = fi
		}
		chain = append(chain, chainLink{path: cur, info: info})
		parent := filepath.Dir(cur)
		if parent == cur {
			return chain
		}
		cur = parent
	}
}

func statAll(paths []string) []os.FileInfo {
	infos := make([]os.FileInfo, len(paths))
	for i, p := range paths {
		if info, err := os.Stat(p); err == nil {
			infos[i] = info
		}
	}
	return infos
}

// isFilesystemRoot reports whether abs is the POSIX filesystem root.
func isFilesystemRoot(abs string) bool {
	return abs == "/" || abs == string(filepath.Separator)
}

// isDriveRoot reports whether abs is a bare Windows drive root such as `C:\`.
func isDriveRoot(abs string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	vol := filepath.VolumeName(abs)
	if vol == "" {
		return false
	}
	rest := strings.TrimPrefix(abs, vol)
	return rest == "" || rest == "\\" || rest == "/" || rest == string(filepath.Separator)
}
