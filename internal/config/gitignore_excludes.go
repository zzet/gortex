package config

// Git's exclude sources beyond the `.gitignore` chain.
//
// gitignore(5) ranks three kinds of file. Lowest precedence first:
//
//	core.excludesFile      the user's global ignores
//	$GIT_DIR/info/exclude  this repository's private ignores
//	.gitignore             per directory; deeper beats shallower
//
// Gortex read only the last. The gap is not cosmetic: a checkout that keeps
// its scratch trees out of the index through `.git/info/exclude` — the one
// mechanism that names a directory the user never intended to commit, without
// editing a committed file — was walked in full. On the repository this was
// measured against, git tracks 8,510 files and Gortex walked 1,980,230, because
// 1,951,880 of them sat under a directory `.git/info/exclude` excluded and
// nothing else did.
//
// Both new sources are resolved from the filesystem alone. No `git` subprocess
// runs on the exclude path. The chain shape is discovered once per tracked root
// and cached (see excludeCache.chain), and every call re-stats the resolved
// files, so `.git/info/exclude` appearing after discovery is picked up without
// a rediscovery. What a shape change does need is a config or repo change to
// trigger excludeCache.forgetChain: editing `core.excludesFile` in the user's
// git config is seen the next time the repository is tracked, reindexed or
// reloaded, exactly as editing a `.gitignore` above the tracked root is today.

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// gitConfigMaxFiles bounds how many git config files one include chain may
// visit, so a self-referential include cannot spin.
const gitConfigMaxFiles = 32

// gitConfigLineLimit bounds one config line. Git's own limit is far higher;
// this only has to clear a long include path or an encrypted-file noise line.
const gitConfigLineLimit = 64 << 10

// extraExcludeLayers returns the exclude sources that live outside any
// `.gitignore`, lowest precedence first, for a repoPath inside the repository
// rooted at gitRoot. inRepo is false when no `.git` encloses repoPath, in
// which case git reads neither source and the answer is nil.
//
// Both layers name their file whether or not it exists yet. A layer whose stat
// reports "absent" contributes no patterns and costs one os.Stat, so the file
// can be created later without invalidating the cached shape.
func extraExcludeLayers(gitRoot string, inRepo bool, repoPath string) []gitignoreLayer {
	if !inRepo || gitRoot == "" {
		return nil
	}
	sub := trackedSub(gitRoot, repoPath)
	out := make([]gitignoreLayer, 0, 2)
	if path := globalExcludesFilePath(gitRoot); path != "" {
		out = append(out, gitignoreLayer{dir: gitRoot, file: path, sub: sub})
	}
	if path := gitInfoExcludePath(gitRoot); path != "" {
		out = append(out, gitignoreLayer{dir: gitRoot, file: path, sub: sub})
	}
	return out
}

// trackedSub is base's path relative to the tracked root's ancestor base —
// really, the tracked root's path relative to base, slash-separated, and empty
// when the tracked root *is* base.
func trackedSub(base, repoPath string) string {
	if base == "" || base == repoPath {
		return ""
	}
	rel, err := filepath.Rel(base, repoPath)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// gitInfoExcludePath returns the info/exclude file git reads for the
// repository rooted at gitRoot, or "" when `.git` names nothing readable.
//
// `.git` is a directory in a normal clone and a file in a linked worktree or
// submodule, naming the real Git directory. Git reads
// `$GIT_COMMON_DIR/info/exclude`, so a worktree's pointer is followed through
// to the common dir: the per-worktree `info/` directory is never consulted.
func gitInfoExcludePath(gitRoot string) string {
	dotGit := filepath.Join(gitRoot, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	gitDir := dotGit
	switch {
	case info.IsDir():
	case info.Mode().IsRegular():
		target, ok := readGitDirPointerFile(dotGit)
		if !ok {
			return ""
		}
		gitDir = target
		if common, ok := readCommonDirFile(gitDir); ok {
			gitDir = common
		}
	default:
		return ""
	}
	return filepath.Join(gitDir, "info", "exclude")
}

// readGitDirPointerFile parses a `.git` file's "gitdir: <path>" line,
// resolving a relative target against the file's directory.
func readGitDirPointerFile(path string) (string, bool) {
	line, ok := readIgnoreFirstLine(path)
	if !ok {
		return "", false
	}
	target, found := strings.CutPrefix(line, "gitdir:")
	if !found {
		return "", false
	}
	return resolveIgnoreRelative(filepath.Dir(path), strings.TrimSpace(target))
}

// readCommonDirFile returns the directory a gitdir's commondir file names,
// resolving a relative target against that gitdir. Its presence is what marks
// a gitdir as belonging to a linked worktree rather than a primary repository.
func readCommonDirFile(gitDir string) (string, bool) {
	line, ok := readIgnoreFirstLine(filepath.Join(gitDir, "commondir"))
	if !ok {
		return "", false
	}
	return resolveIgnoreRelative(gitDir, strings.TrimSpace(line))
}

// readIgnoreFirstLine reads a pointer file's first line. These files are one
// short line each, so anything larger is not a pointer and is refused rather
// than buffered.
func readIgnoreFirstLine(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<10 {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return "", false
	}
	return scanner.Text(), true
}

// resolveIgnoreRelative anchors target at base, expanding a leading `~/`, and
// cleans the result. It deliberately does not resolve symlinks: the caller
// compares paths, and a link that cannot be resolved would otherwise turn a
// working pointer into a missing file.
func resolveIgnoreRelative(base, target string) (string, bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", false
	}
	if target == "~" || strings.HasPrefix(target, "~/") || strings.HasPrefix(target, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", false
		}
		target = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(target, "~"), "/"))
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(base, target)
	}
	return filepath.Clean(target), true
}

// globalExcludesFilePath returns the file git reads as core.excludesFile for
// the repository rooted at gitRoot, or git's default location when the key is
// unset, or "" when neither can be determined.
//
// An explicitly set key that names a missing file yields that path and nothing
// else: git does not fall back to the default, and neither do we.
func globalExcludesFilePath(gitRoot string) string {
	if path, ok := coreExcludesFileSetting(gitRoot); ok {
		return path
	}
	return defaultExcludesFilePath()
}

// defaultExcludesFilePath is git's built-in location for the global ignores:
// $XDG_CONFIG_HOME/git/ignore, else $HOME/.config/git/ignore.
func defaultExcludesFilePath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "git", "ignore")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "git", "ignore")
	}
	return ""
}

// gitConfigFiles returns the config files git reads for the repository rooted
// at gitRoot, in ascending precedence: system, global, local, worktree. The
// caller scans them in order and lets the last assignment win.
func gitConfigFiles(gitRoot string) []string {
	var out []string
	if p := strings.TrimSpace(os.Getenv("GIT_CONFIG_SYSTEM")); p != "" {
		out = append(out, p)
	} else if p := "/etc/gitconfig"; isRegularFile(p) {
		out = append(out, p)
	}
	if p := globalGitConfigPath(); p != "" {
		out = append(out, p)
	}
	dotGit := filepath.Join(gitRoot, ".git")
	if info, err := os.Lstat(dotGit); err == nil && info.Mode().IsRegular() {
		if target, ok := readGitDirPointerFile(dotGit); ok {
			// A linked worktree shares the repository config in the common
			// dir, with its own config.worktree layered on top. A submodule's
			// .git file has no commondir and keeps its config in target.
			if common, ok := readCommonDirFile(target); ok {
				out = append(out, filepath.Join(common, "config"))
				out = append(out, filepath.Join(target, "config.worktree"))
			} else {
				out = append(out, filepath.Join(target, "config"))
			}
			return out
		}
	}
	out = append(out, filepath.Join(gitRoot, ".git", "config"))
	return out
}

// globalGitConfigPath is the user's git config: $GIT_CONFIG_GLOBAL, else
// $XDG_CONFIG_HOME/git/config, else ~/.gitconfig.
func globalGitConfigPath() string {
	if p := strings.TrimSpace(os.Getenv("GIT_CONFIG_GLOBAL")); p != "" {
		return p
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "git", "config")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".gitconfig")
	}
	return ""
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// coreExcludesFileSetting returns the core.excludesFile value git would use
// for the repository rooted at gitRoot, following include.path and
// includeIf.*.path. Every includeIf is honoured whatever its condition, the
// same trade-off internal/mcp's Git-metadata guard makes: a condition Gortex
// cannot evaluate cheaply is treated as matching.
//
// A relative value is anchored at gitRoot. Git resolves it against the working
// directory of the git process it ran, and Gortex's own git invocations run
// from the repository root, so that is the base that agrees with them.
func coreExcludesFileSetting(gitRoot string) (string, bool) {
	value, found := "", false
	seen := make(map[string]bool, gitConfigMaxFiles)
	queue := append([]string(nil), gitConfigFiles(gitRoot)...)
	for len(queue) > 0 && len(seen) < gitConfigMaxFiles {
		file := filepath.Clean(queue[0])
		queue = queue[1:]
		if file == "" || seen[file] {
			continue
		}
		seen[file] = true
		v, set, includes := gitConfigCoreKeys(file)
		if set {
			value, found = v, true
		}
		for _, inc := range includes {
			if p, ok := resolveIgnoreRelative(filepath.Dir(file), inc); ok {
				queue = append(queue, p)
			}
		}
	}
	if !found || value == "" {
		return "", false
	}
	return resolveIgnoreRelative(gitRoot, value)
}

// gitConfigCoreKeys reads one git config file and returns its core.excludesFile
// value (and whether the key was assigned at all, so an explicit empty value
// overrides an earlier file) plus every include path it names.
func gitConfigCoreKeys(file string) (value string, set bool, includes []string) {
	f, err := os.Open(file)
	if err != nil {
		return "", false, nil
	}
	defer f.Close()

	section := ""
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), gitConfigLineLimit)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// Git matches section names regardless of case, as in `[includeIf`.
			section = strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimPrefix(line, "["), "]")))
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		raw = strings.Trim(strings.TrimSpace(raw), `"'`)
		switch {
		case section == "core" && key == "excludesfile":
			value, set = raw, true
		case key == "path" && (section == "include" || strings.HasPrefix(section, "includeif")):
			if raw != "" {
				includes = append(includes, raw)
			}
		}
	}
	return value, set, includes
}
