package mcp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
)

// errGitMetadataMutation marks a mutation an agent session may not make
// because its target lies inside a repository's Git metadata.
var errGitMetadataMutation = errors.New("agent sessions cannot modify Git metadata")

// errAgentConfigMutation marks a mutation an agent session may not make
// because its target is agent or editor configuration that runs commands or
// registers tools.
var errAgentConfigMutation = errors.New("agent or editor configuration is not writable from agent sessions")

// guardGitMetadataMutation refuses an agent-session mutation (write, edit,
// move, delete, rename, generated output) whose target resolves inside Git
// metadata, or onto agent / editor configuration that runs commands
// (agentConfigTarget). Git executes hooks and honours configuration such as
// core.hooksPath, core.sshCommand and aliases from that directory, so a write
// there turns the next git command the user runs into code execution — a
// different class of change from editing source the user reviews.
//
// It is a no-op for the operator channel (IsOperatorRole; see
// confineCallerPaths): an operator naming such a path asks in their own name.
// An agent session without a cwd (an HTTP client that sent no cwd header) is
// still guarded: the target's own enclosing .git entries anchor the check.
func guardGitMetadataMutation(ctx context.Context, path string) error {
	return guardGitMetadataMutationWalk(ctx, path, nil)
}

// guardGitMetadataMutationWalk shares Git pointer and referenced-config
// discovery across one read-only authorization pass. The walk is discarded
// before any payload I/O; each write, retry and new proof starts a fresh one.
func guardGitMetadataMutationWalk(ctx context.Context, path string, walk *gitMetadataWalk) error {
	if path == "" || IsOperatorRole(ctx) {
		return nil
	}
	target := resolveWriteGuardPath(path)
	target.walk = walk
	return guardResolvedWriteTarget(ctx, path, target)
}

func guardResolvedWriteTarget(ctx context.Context, path string, target writeGuardPath) error {
	// The session's own checkout is an anchor too: a linked worktree's gitdir
	// and common dir live outside the worktree, so walking up from the target
	// alone cannot find the .git file that names them.
	cwd := SessionCWDFromContext(ctx)
	var anchorBuf [2]string
	anchors := anchorBuf[:0]
	for _, anchor := range [...]string{cwd, requestViewPathRoot(ctx).root} {
		if anchor != "" && !slices.Contains(anchors, anchor) {
			anchors = append(anchors, anchor)
		}
	}
	if cwd == "" {
		anchors = append(anchors, guardRepoRootsFor(ctx, target)...)
	}
	if gitPath, ok := gitMetadataTarget(target, anchors...); ok {
		return fmt.Errorf("%w: %q resolves to %q, inside a Git directory or a hooks/include path its config names. "+
			"Gortex does not let agent sessions modify Git hooks or configuration; ask the user to make this change or use your editor's file tool, which asks the user",
			errGitMetadataMutation, path, gitPath)
	}
	if cfgPath, ok := userConfigTarget(target); ok {
		return fmt.Errorf("%w: Gortex does not write agent or editor configuration (%s, the user's own Gortex config) for agent sessions; "+
			"ask the user, or use your editor's own file tool, which asks the user", errAgentConfigMutation, cfgPath)
	}
	if cfgPath, ok := agentConfigTarget(target, anchors...); ok {
		return fmt.Errorf("%w: Gortex does not write agent or editor configuration (%s) for agent sessions; "+
			"ask the user, or use your editor's own file tool, which asks the user", errAgentConfigMutation, cfgPath)
	}
	return nil
}

// agentWriteTarget is the last check before an agent session's write or
// remove reaches the disk. Admission ran guardGitMetadataMutation on the path
// as it resolved then; a parent directory swapped for a link since would carry
// the I/O somewhere admission never saw. It re-runs the Git-metadata and
// agent-config refusal on the symlink-resolved parent joined with the leaf as
// spelled, and returns that path for the I/O to use, so the write does not
// follow a parent link that was in place when this check resolved it. A
// component swapped for a link after this check is still followed: no
// portable API closes that last window. The leaf is not resolved: writing
// replaces a link at the leaf rather than following it, and removing one
// removes the link. The operator channel (IsOperatorRole) gets absPath back
// unchanged; an agent session without a cwd is re-checked like any other.
func agentWriteTarget(ctx context.Context, absPath string) (string, error) {
	if absPath == "" || IsOperatorRole(ctx) {
		return absPath, nil
	}
	clean := filepath.Clean(absPath)
	target := filepath.Join(resolveNearestExistingAncestor(filepath.Dir(clean)), filepath.Base(clean))
	if err := guardGitMetadataMutation(ctx, target); err != nil {
		return "", err
	}
	return target, nil
}

// guardRootsCtxKey carries the tracked repository roots for a request whose
// session has no cwd, so the Git-metadata and agent-config guards can anchor
// on the repository that holds the target. Set by withGuardRepoRoots.
type guardRootsCtxKey struct{}

// withGuardRepoRoots attaches a lazy tracked-root lookup to an agent request
// that carries no session cwd (an HTTP client without a cwd header, a raw
// socket client). The lookup runs only if a mutation guard needs it.
func (s *Server) withGuardRepoRoots(ctx context.Context) context.Context {
	if s == nil || IsOperatorRole(ctx) || SessionCWDFromContext(ctx) != "" {
		return ctx
	}
	base := ctx
	return context.WithValue(ctx, guardRootsCtxKey{}, func() []string { return s.guardRepoRoots(base) })
}

// writeGuardPath is shared only inside one authorization check. The final
// write guard samples the filesystem again after admission and locking.
type writeGuardPath struct {
	clean, resolved, lenient, entry string
	walk                            *gitMetadataWalk
}

// A read-only authorization pass may cover sibling files. Walk the Git
// pointers and referenced configs once for identical resolved start directories,
// and reuse the per-pass directory and guard-root observations. Discard the
// walk before hashing any payload or doing any writes; a new proof starts a
// fresh walk.
type gitMetadataWalk struct {
	dirs, pointed []string
	gitDirs       map[string]bool
	trackedRoots  []string
	trackedReady  bool
	guardRoots    []string
	guardKnown    bool
	guardReady    bool
	configDir     string
	configRoots   []string
	configReady   bool
	configInfo    os.FileInfo
	configDirs    map[string]bool
}

func (w *gitMetadataWalk) targets(dirs []string) []string {
	if w == nil {
		return gitDirPointerTargets(dirs)
	}
	if !slices.Equal(w.dirs, dirs) {
		w.dirs = append(w.dirs[:0], dirs...)
		w.pointed = gitDirPointerTargets(dirs)
	}
	return w.pointed
}

func (w *gitMetadataWalk) underGitDirectory(p string) bool {
	for dir := p; ; dir = filepath.Dir(dir) {
		if w.isGitDirectory(dir) {
			return true
		}
		if parent := filepath.Dir(dir); parent == dir {
			return false
		}
	}
}

func (w *gitMetadataWalk) isGitDirectory(dir string) bool {
	if w == nil {
		return isGitDirectory(dir)
	}
	if v, ok := w.gitDirs[dir]; ok {
		return v
	}
	v := isGitDirectory(dir)
	if w.gitDirs == nil {
		w.gitDirs = make(map[string]bool)
	}
	w.gitDirs[dir] = v
	return v
}

func (w *gitMetadataWalk) userConfigRoots() (string, []string) {
	if w != nil && w.configReady {
		return w.configDir, w.configRoots
	}
	dir := platform.ConfigDir()
	var roots []string
	if strings.TrimSpace(dir) != "" {
		clean := filepath.Clean(dir)
		roots = []string{clean, resolveLinksLenient(clean)}
	}
	if w != nil {
		w.configDir, w.configRoots, w.configReady = dir, roots, true
	}
	return dir, roots
}

func resolveWriteGuardPath(path string) writeGuardPath {
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) {
		if resolved, ok := pathkey.EvalSymlinksPlain(clean); ok && resolved == clean && clean == path {
			return writeGuardPath{clean: clean, resolved: clean, lenient: clean, entry: clean}
		}
	}
	return writeGuardPath{
		clean:    clean,
		resolved: resolveNearestExistingAncestor(clean),
		lenient:  resolveLinksLenient(clean),
		entry:    filepath.Join(resolveNearestExistingAncestor(filepath.Dir(clean)), filepath.Base(clean)),
	}
}

func (p writeGuardPath) appendSpellings(dst []string) []string {
	for _, spelling := range [...]string{p.clean, p.resolved, p.lenient} {
		if !slices.Contains(dst, spelling) {
			dst = append(dst, spelling)
		}
	}
	return dst
}

// guardRepoRootsFor returns the tracked roots that contain path, as spelled
// or symlink-resolved.
func guardRepoRootsFor(ctx context.Context, path writeGuardPath) []string {
	lookup, _ := ctx.Value(guardRootsCtxKey{}).(func() []string)
	if lookup == nil {
		return nil
	}
	var roots []string
	if path.walk != nil && path.walk.trackedReady {
		roots = path.walk.trackedRoots
	} else {
		roots = lookup()
		if path.walk != nil {
			path.walk.trackedRoots, path.walk.trackedReady = roots, true
		}
	}
	var out []string
	for _, root := range roots {
		if pathContainedIn(path.clean, root) || pathContainedIn(path.resolved, root) {
			out = append(out, root)
		}
	}
	return out
}

// gitMetadataTarget reports whether path — as spelled, with its parent
// directories symlink-resolved, or fully symlink-resolved — lies inside Git
// metadata, returning the spelling that matched. A path is Git metadata when
//
//   - any component is ".git" (compared case-insensitively, plus the NTFS
//     aliases Windows resolves to the same entry),
//   - it is under the gitdir a ".git" file points at (linked worktrees,
//     submodules, --separate-git-dir) or that gitdir's commondir, for any
//     ".git" file enclosing the target or one of the anchor directories, or
//   - any ancestor directory is itself a Git directory (HEAD plus objects/
//     and refs/, or a commondir file), which covers bare and separated
//     repositories wherever they live.
func gitMetadataTarget(path writeGuardPath, anchors ...string) (string, bool) {
	clean := path.clean
	candidateBuf := [4]string{clean}
	candidates := candidateBuf[:1]
	if path.entry != clean {
		candidates = append(candidates, path.entry)
	}
	candidates = path.appendSpellings(candidates)
	var dirBuf [6]string
	dirs := dirBuf[:0]
	for _, c := range candidates {
		dirs = append(dirs, filepath.Dir(c))
	}
	for _, anchor := range anchors {
		// The entry spelling already resolved this exact parent. Other
		// anchors, including aliases into a different checkout, still walk.
		if anchor != "" && filepath.IsAbs(anchor) && (path.entry != clean || anchor != filepath.Dir(clean)) {
			dirs = append(dirs, resolveNearestExistingAncestor(anchor))
		}
	}
	pointed := path.walk.targets(dirs)
	for _, c := range candidates {
		if hasGitComponent(c) || path.walk.underGitDirectory(c) || completesGitDirectory(c) {
			return c, true
		}
		for _, dir := range pointed {
			if pathkey.HasPathPrefix(c, dir) {
				return c, true
			}
		}
	}
	return "", false
}

// hasGitComponent reports whether any component of p names a .git entry.
func hasGitComponent(p string) bool {
	vol := filepath.VolumeName(p)
	for _, part := range strings.FieldsFunc(p[len(vol):], func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if isGitComponent(part) {
			return true
		}
	}
	return false
}

func isGitComponent(name string) bool {
	if runtime.GOOS == "windows" {
		// NTFS resolves ".git." / ".git " / ".git::$INDEX_ALLOCATION" to the
		// same directory entry, and "GIT~1" is the usual 8.3 short name.
		if i := strings.IndexByte(name, ':'); i >= 0 {
			name = name[:i]
		}
		name = strings.TrimRight(name, ". ")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "GIT~") && len(upper) > 4 && strings.Trim(upper[4:], "0123456789") == "" {
			return true
		}
	}
	return strings.EqualFold(name, ".git")
}

// gitDirPointerTargets walks from dir to the filesystem root and returns, for
// every repository on the way, the Git metadata that lives outside a .git
// path component: the gitdir a ".git" file names and that gitdir's commondir,
// plus the paths the repository's own config points at — core.hooksPath and
// every include.path / includeIf.*.path (gitConfigReferencedPaths). The
// pointed-at directory need not be a valid Git directory yet, so a tree cannot
// be grown into one file by file.
func gitDirPointerTargets(dirs []string) []string {
	var out []string
	// Each start walks all the way to the root. When two starts meet, the
	// first walk already checked their shared ancestors in this invocation.
	var visited map[string]struct{}
	if len(dirs) > 1 {
		visited = make(map[string]struct{})
	}
	for _, start := range dirs {
		for dir := start; ; dir = filepath.Dir(dir) {
			if visited != nil {
				if _, ok := visited[dir]; ok {
					break
				}
				visited[dir] = struct{}{}
			}
			gitDir, pointer := gitDirectoryAt(filepath.Join(dir, ".git"))
			if gitDir != "" {
				common := gitDir
				if pointer {
					out = append(out, gitDir)
					if c, ok := readCommonDir(gitDir); ok {
						common = c
						out = append(out, c)
					}
				}
				out = append(out, gitConfigReferencedPaths(dir,
					filepath.Join(common, "config"), filepath.Join(gitDir, "config.worktree"))...)
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return out
}

// underGitDirectory reports whether p or any ancestor is a Git directory.
func underGitDirectory(p string) bool {
	return (*gitMetadataWalk)(nil).underGitDirectory(p)
}

// isGitDirectory reports a directory git would treat as a Git directory, or
// one partway to becoming one: a HEAD file next to objects/, refs/, a
// commondir file or a config file. git itself needs HEAD plus objects/ and
// refs/ (or commondir); accepting any one of them keeps a Git directory from
// being assembled one agent write at a time.
func isGitDirectory(dir string) bool {
	if !isGitHEAD(filepath.Join(dir, "HEAD")) {
		return false
	}
	return isDir(filepath.Join(dir, "objects")) || isDir(filepath.Join(dir, "refs")) ||
		isRegularFile(filepath.Join(dir, "commondir")) || isRegularFile(filepath.Join(dir, "config"))
}

// completesGitDirectory reports a write that supplies the last file a Git
// directory needs: HEAD into a directory that already holds objects/ and
// refs/ or a commondir file, or commondir / gitdir next to an existing HEAD
// (a linked-worktree Git directory is HEAD + commondir + gitdir).
func completesGitDirectory(p string) bool {
	dir, base := filepath.Dir(p), filepath.Base(p)
	switch {
	case strings.EqualFold(base, "HEAD"):
		return (isDir(filepath.Join(dir, "objects")) && isDir(filepath.Join(dir, "refs"))) ||
			isRegularFile(filepath.Join(dir, "commondir"))
	case strings.EqualFold(base, "commondir"), strings.EqualFold(base, "gitdir"):
		return isGitHEAD(filepath.Join(dir, "HEAD"))
	}
	return false
}

// isGitHEAD reports a regular file that reads like a HEAD git would accept: a
// symbolic ref ("ref: refs/...") or an object id. Checking the content keeps
// an ordinary file named head (or HEAD) from making its directory look like a
// Git directory, notably on case-insensitive filesystems.
func isGitHEAD(p string) bool {
	if !isRegularFile(p) {
		return false
	}
	f, err := openRegularFile(p)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 256)
	n, _ := io.ReadFull(f, buf)
	head := strings.TrimSpace(string(buf[:n]))
	if strings.HasPrefix(head, "ref:") {
		return strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(head, "ref:")), "refs/")
	}
	if len(head) != 40 && len(head) != 64 {
		return false
	}
	return strings.Trim(strings.ToLower(head), "0123456789abcdef") == ""
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// resolveLinksLenient resolves every symlink along p, like EvalSymlinks, but
// keeps going when a link (or anything after it) does not exist: the result
// is where a write through p would land. Relative link targets resolve
// against the link's directory; resolution gives up after 40 links.
func resolveLinksLenient(p string) string {
	p = filepath.Clean(p)
	// An existing link-free path stops the walk below at its first step.
	if pathkey.NoSymlinks(p) {
		return p
	}
	for hops := 0; hops < 40; hops++ {
		next, followed := followFirstLink(p)
		if !followed {
			return p
		}
		p = next
	}
	return p
}

// followFirstLink replaces the first symlinked component of p with its target.
func followFirstLink(p string) (string, bool) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	cur := vol
	if strings.HasPrefix(rest, string(filepath.Separator)) {
		cur += string(filepath.Separator)
	}
	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == filepath.Separator })
	for i, part := range parts {
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if err != nil {
			return p, false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(next)
			if err != nil {
				return p, false
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(cur, target)
			}
			return filepath.Clean(filepath.Join(append([]string{target}, parts[i+1:]...)...)), true
		}
		cur = next
	}
	return p, false
}

// gitDirectoryAt recognizes a .git directory or a .git file with a gitdir
// pointer. A true second result means the directory was reached by a pointer.
func gitDirectoryAt(dotGit string) (string, bool) {
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return dotGit, false
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return "", false
	}
	line, ok := readFirstLine(dotGit)
	if !ok {
		return "", false
	}
	target, found := strings.CutPrefix(line, "gitdir:")
	if !found {
		return "", false
	}
	return resolveGitRelative(filepath.Dir(dotGit), strings.TrimSpace(target))
}

// readCommonDir returns the directory a gitdir's commondir file names.
func readCommonDir(gitDir string) (string, bool) {
	file := filepath.Join(gitDir, "commondir")
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return "", false
	}
	line, ok := readFirstLine(file)
	if !ok {
		return "", false
	}
	return resolveGitRelative(gitDir, strings.TrimSpace(line))
}

func resolveGitRelative(base, target string) (string, bool) {
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(base, target)
	}
	return resolveNearestExistingAncestor(target), true
}

func readFirstLine(path string) (string, bool) {
	f, err := openRegularFile(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	// .git and commondir are typically single short pointer lines.
	sc.Buffer(make([]byte, 256), bufio.MaxScanTokenSize)
	if !sc.Scan() {
		return "", false
	}
	return strings.TrimSpace(sc.Text()), true
}

// mutationLockError formats an acquireMutationPaths failure for a tool
// response: a refusal is reported as-is, anything else as the wait it was.
func mutationLockError(op string, err error) string {
	if errors.Is(err, errGitMetadataMutation) || errors.Is(err, errAgentConfigMutation) {
		return err.Error()
	}
	return op + " cancelled while waiting for exclusive file access: " + err.Error()
}

// userConfigTarget reports whether path lies in the user's Gortex config
// directory, which holds settings only the user may grant (language server
// build trust, tracked repositories). Agent sessions are confined to tracked
// roots already; this keeps the directory out of reach even when a tracked
// root contains it (a dotfiles repository the directory links into). The
// path is compared as spelled and symlink-resolved — case-insensitively where
// the filesystem usually is (macOS, Windows) — and by identity: any existing
// ancestor that is the config directory itself, however it is reached.
func userConfigTarget(path writeGuardPath) (string, bool) {
	dir, roots := path.walk.userConfigRoots()
	if strings.TrimSpace(dir) == "" {
		return "", false
	}
	var candidateBuf [3]string
	cands := path.appendSpellings(candidateBuf[:0])
	for _, c := range cands {
		for _, r := range roots {
			if pathWithinFold(r, c) {
				return c, true
			}
		}
	}
	if matched, decided := userConfigCanonicalTarget(cands, dir); decided {
		if matched != "" {
			return matched, true
		}
		return "", false
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return "", false
	}
	walk := path.walk
	if walk != nil && (walk.configInfo == nil || !os.SameFile(walk.configInfo, dirInfo)) {
		walk.configInfo, walk.configDirs = dirInfo, make(map[string]bool)
	}
	for _, c := range cands {
		for d := c; ; {
			matched, cached := false, false
			if walk != nil {
				matched, cached = walk.configDirs[d]
			}
			if !cached {
				if fi, err := os.Stat(d); err == nil && os.SameFile(fi, dirInfo) {
					matched = true
				}
				if walk != nil {
					walk.configDirs[d] = matched
				}
			}
			if matched {
				return c, true
			}
			parent := filepath.Dir(d)
			if parent == d {
				break
			}
			d = parent
		}
	}
	return "", false
}

// pathWithinFold reports whether p is root or lies below it, ignoring case on
// the platforms whose filesystems usually do.
func pathWithinFold(root, p string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		root, p = strings.ToLower(root), strings.ToLower(p)
	}
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
