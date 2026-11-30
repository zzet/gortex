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
	class, home := classifyRoot(abs)
	switch class {
	case rootFilesystem, rootDrive, rootHome:
		return exactRootReason(class, abs)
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

// HomeOrFilesystemRootReason returns a reason when path is the filesystem
// root, a drive root, or the home directory itself — by spelling or by
// filesystem identity — and "" otherwise, ancestors of home included. It is
// the part of the broad-root rule no exemption can lift.
func HomeOrFilesystemRootReason(path string) string {
	abs, ok := cleanAbs(path)
	if !ok {
		return ""
	}
	class, _ := classifyRoot(abs)
	if class >= rootHome {
		return exactRootReason(class, abs)
	}
	return ""
}

func exactRootReason(class rootClass, abs string) string {
	switch class {
	case rootFilesystem:
		return "refusing to index the filesystem root " + abs + " — this would crawl the entire machine"
	case rootDrive:
		return "refusing to index the drive root " + abs + " — this would crawl the entire drive"
	default:
		return "refusing to index the home directory " + abs + " — this would crawl every project and dotfile under it"
	}
}

// classifyRoot returns the strongest broad-root class of abs across its
// spellings and its filesystem identity, with the home directory involved.
func classifyRoot(abs string) (rootClass, string) {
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
	return class, home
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
// track path, or "" when it may. Refused: anything that is, or lies inside, a
// hidden directory directly under home (~/.config, ~/.ssh, ~/.oh-my-zsh,
// ~/.password-store, ...), and anything inside a system or tool tree (/etc,
// /usr/bin, /var/lib, /System, /Library, Homebrew, %ProgramFiles%,
// %WINDIR%, ...). Those trees hold configuration, credentials and
// executables, so putting them inside the file-access boundary hands an agent
// a code-execution primitive even when they contain a git repository.
//
// The rules run in this order, so ordinary layouts stay trackable:
//
//  1. Hidden directory under home: refused — unless path is a registered
//     linked worktree (agent tools keep these under ~/.cursor/worktrees,
//     ~/.codex/worktrees, ...) of a repository that is not itself in a
//     protected tree.
//  2. Inside a non-hidden part of a home directory: allowed, even when home
//     sits under a system-looking prefix (/root, /var/home/<u>). A home that
//     is a filesystem root or contains a system tree does not count.
//  3. Inside the OS temp directory: allowed (macOS keeps it under /var).
//  4. Inside a system or tool tree: refused.
//
// Spellings, the symlink-resolved path and filesystem identity are all
// checked; the allowances in steps 2 and 3 are decided on the resolved path
// only, so a symlink from home or the temp dir into /etc is /etc.
func AgentProtectedTreeReason(path string) string {
	return agentProtectedTreeReason(path, true)
}

func agentProtectedTreeReason(path string, allowToolWorktree bool) string {
	abs, ok := cleanAbs(path)
	if !ok {
		return ""
	}
	homes := homeDirs()
	spellings := spellingsOf(abs)
	resolved := spellings[len(spellings)-1]
	chain := ancestorChain(resolved)
	roots := expandSpellings(systemTreeRoots())
	rootInfos := statAll(roots)

	if reason := hiddenUnderHome(abs, spellings, chain, homes); reason != "" {
		if allowToolWorktree {
			if common, ok := registeredLinkedWorktreeCommon(resolved); ok {
				main := common
				if filepath.Base(common) == ".git" {
					main = filepath.Dir(common)
				}
				if agentProtectedTreeReason(main, false) == "" {
					return ""
				}
			}
		}
		return reason
	}

	for _, anchors := range [][]string{qualifyingAnchors(homes, roots, rootInfos), qualifyingAnchors(spellingsOf(cleanTempDir()), roots, rootInfos)} {
		if below, ok := belowAnchor(chain, anchors); ok {
			// Nothing between the path and its anchor may itself be a system
			// tree (a bind mount of /etc into home, say).
			if r := systemRootIn(chain[:below], roots, rootInfos); r != "" {
				return systemTreeReason(abs, r)
			}
			return ""
		}
	}

	for _, s := range spellings {
		for _, r := range roots {
			if pathkey.HasPathPrefix(s, r) {
				return systemTreeReason(abs, r)
			}
		}
	}
	if r := systemRootIn(chain, roots, rootInfos); r != "" {
		return systemTreeReason(abs, r)
	}
	return ""
}

// hiddenUnderHome returns the refusal when abs is, or lies inside, a
// dot-directory directly under a home directory — by any spelling, or by
// identity (the parent of some dot-named ancestor of the resolved path is a
// home directory).
func hiddenUnderHome(abs string, spellings []string, chain []chainLink, homes []string) string {
	for _, s := range spellings {
		for _, h := range homes {
			if dot := hiddenHomeChild(s, h); dot != "" {
				return hiddenHomeReason(abs, filepath.Join(h, dot))
			}
		}
	}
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

// qualifyingAnchors keeps the directories that may vouch for the paths below
// them: not a filesystem or drive root, not equal to or above a system tree
// root by any spelling, and not the same directory as one (a HOME or TMPDIR
// of /, /usr, /var or /var/lib must not unlock it). roots carries every
// spelling of each system tree root.
func qualifyingAnchors(anchors, roots []string, rootInfos []os.FileInfo) []string {
	var out []string
	for _, a := range anchors {
		if a == "" || filepath.Dir(a) == a {
			continue
		}
		ok := true
		for _, r := range roots {
			if pathkey.HasPathPrefix(r, a) {
				ok = false
				break
			}
		}
		if ok {
			if ai, err := os.Stat(a); err == nil {
				for _, ri := range rootInfos {
					if ri != nil && os.SameFile(ai, ri) {
						ok = false
						break
					}
				}
			}
		}
		if ok {
			out = append(out, a)
		}
	}
	return out
}

// expandSpellings returns paths followed by the symlink-resolved spelling of
// each that differs (macOS: /var/lib -> /private/var/lib), without duplicates.
func expandSpellings(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		for _, s := range spellingsOf(p) {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// belowAnchor reports whether the resolved path whose ancestor chain is given
// lies strictly below one of anchors, by spelling or by identity, and how many
// chain entries sit below that anchor.
func belowAnchor(chain []chainLink, anchors []string) (below int, ok bool) {
	if len(anchors) == 0 {
		return 0, false
	}
	infos := statAll(anchors)
	for k := 1; k < len(chain); k++ {
		for j, a := range anchors {
			if pathkey.EqualPaths(chain[k].path, a) ||
				(chain[k].info != nil && infos[j] != nil && os.SameFile(chain[k].info, infos[j])) {
				return k, true
			}
		}
	}
	return 0, false
}

// systemRootIn returns the system tree root that one of links is, by spelling
// or identity, or "".
func systemRootIn(links []chainLink, roots []string, rootInfos []os.FileInfo) string {
	for _, link := range links {
		for j, r := range roots {
			if pathkey.EqualPaths(link.path, r) ||
				(link.info != nil && rootInfos[j] != nil && os.SameFile(link.info, rootInfos[j])) {
				return r
			}
		}
	}
	return ""
}

// cleanTempDir is the clean absolute OS temp directory, or "".
func cleanTempDir() string {
	tmp, _ := cleanAbs(os.TempDir())
	return tmp
}

// registeredLinkedWorktreeCommon returns the common git dir of the linked
// worktree rooted at dir. dir's .git file must name an admin dir
// <common>/worktrees/<name> that is a git dir, whose commondir is <common>,
// and whose gitdir back-pointer is this very .git file — so a hand-written
// pointer in some other directory does not qualify.
func registeredLinkedWorktreeCommon(dir string) (string, bool) {
	marker := filepath.Join(dir, ".git")
	content, err := readSmallFile(marker)
	if err != nil {
		return "", false
	}
	line, _, _ := strings.Cut(content, "\n")
	admin, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	admin = strings.TrimSpace(admin)
	if !ok || admin == "" {
		return "", false
	}
	if !filepath.IsAbs(admin) {
		admin = filepath.Join(dir, admin)
	}
	admin = filepath.Clean(admin)
	if filepath.Base(filepath.Dir(admin)) != "worktrees" || !isGitDir(admin) {
		return "", false
	}
	common, err := readSmallFile(filepath.Join(admin, "commondir"))
	if err != nil || common == "" {
		return "", false
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(admin, common)
	}
	common = filepath.Clean(common)
	if !sameDir(common, filepath.Dir(filepath.Dir(admin))) || !hasObjectsAndRefs(common) {
		return "", false
	}
	back, err := readSmallFile(filepath.Join(admin, "gitdir"))
	if err != nil || back == "" {
		return "", false
	}
	if !filepath.IsAbs(back) {
		back = filepath.Join(admin, back)
	}
	bi, berr := os.Stat(back)
	mi, merr := os.Stat(marker)
	if berr != nil || merr != nil || !os.SameFile(bi, mi) {
		return "", false
	}
	return common, true
}

// systemTreeRoots lists the system and tool trees an agent session may not
// track into: the places that hold the OS, its configuration and installed
// tools. Project roots that merely sit under a system-looking prefix
// (/usr/src, /usr/local/src, /var/www, /opt/<app>) are deliberately absent.
// Entries that do not exist never match by identity.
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
		"/etc", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
		"/boot", "/dev", "/proc", "/sys", "/run", "/snap",
		"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib32", "/usr/lib64", "/usr/libexec",
		"/usr/share", "/usr/include",
		"/usr/local/bin", "/usr/local/etc", "/usr/local/Homebrew", "/opt/homebrew",
		"/home/linuxbrew/.linuxbrew",
		"/var/lib", "/var/db", "/var/log", "/var/spool", "/var/run",
		"/private/etc", "/private/var/db",
		"/System", "/Library", "/Applications",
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
