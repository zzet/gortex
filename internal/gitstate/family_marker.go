package gitstate

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/pathkey"
)

// FamilyMarker names one checkout and its family the way Git spells them:
// absolute, with symlinks resolved.
type FamilyMarker struct {
	// Root is the checkout's working-tree root, the directory holding .git.
	Root string
	// GitDir is the checkout's own Git directory: CommonDir for the main
	// checkout, <CommonDir>/worktrees/<AdminName> for a linked one.
	GitDir string
	// CommonDir is the family's shared Git directory.
	CommonDir string
	// AdminName is MainAdminName for the main checkout, otherwise the
	// basename of GitDir.
	AdminName string
}

// discoveryEnv lists the environment variables that change which repository
// Git discovers from a directory, or which configuration it reads while
// doing so. When any is set the marker files alone cannot predict Git.
var discoveryEnv = [...]string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES",
	"GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_CONFIG_PARAMETERS",
}

// markerEnvSafe is checked at discovery and again before reusing a pinned
// HEAD. Numbered Git overrides can redirect discovery or alter the tree a
// commit names. Allow only known maintenance settings with plain values;
// leave all other keys, missing entries and ambiguous syntax to Git.
func markerEnvSafe() bool {
	for _, key := range discoveryEnv {
		if _, set := os.LookupEnv(key); set {
			return false
		}
	}
	raw, set := os.LookupEnv("GIT_CONFIG_COUNT")
	if !set {
		return true
	}
	// Bound the scan at each lease fence. Git handles larger lists.
	count, err := strconv.ParseUint(raw, 10, 8)
	if err != nil {
		return false
	}
	for i := range count {
		suffix := strconv.FormatUint(i, 10)
		value := os.Getenv("GIT_CONFIG_VALUE_" + suffix)
		switch os.Getenv("GIT_CONFIG_KEY_" + suffix) {
		case "maintenance.auto":
			switch value {
			case "true", "false", "on", "off", "yes", "no", "1", "0":
			default:
				return false
			}
		case "gc.auto":
			if _, err := strconv.ParseInt(value, 10, 32); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// maxMarkerConfigBytes bounds a config file the marker resolver will scan.
// A larger file is not an error; it just sends the caller to Git.
const maxMarkerConfigBytes = 1 << 20

// ResolveFamilyDirsFromMarker reads, without running Git, the checkout that
// holds dir: the nearest .git at or above dir, the Git directory it names,
// that directory's commondir and the gitdir back-link that proves the admin
// entry belongs to this checkout. ok is false whenever the files alone
// cannot be trusted to give Git's answer, and the caller must ask Git: a
// submodule, a broken back-link, an environment that redirects discovery,
// core.worktree or an include in the family's configuration, an object
// owned by another user, an oversized marker, and always on Windows, whose
// path spellings (drive letters, short names) only Git can settle.
func ResolveFamilyDirsFromMarker(dir string) (FamilyMarker, bool) {
	if !markerResolutionSupported || !markerEnvSafe() {
		return FamilyMarker{}, false
	}
	root, ok := checkoutMarkerRoot(dir)
	if !ok {
		return FamilyMarker{}, false
	}
	root, err := pathkey.EvalSymlinks(root)
	if err != nil {
		return FamilyMarker{}, false
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !ownedByCaller(rootInfo) {
		return FamilyMarker{}, false
	}
	dotGit := filepath.Join(root, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil || !ownedByCaller(info) {
		return FamilyMarker{}, false
	}
	var m FamilyMarker
	switch {
	case info.IsDir():
		m, ok = mainCheckoutMarker(root, dotGit)
	case info.Mode().IsRegular():
		m, ok = linkedCheckoutMarker(root, dotGit)
	default:
		return FamilyMarker{}, false
	}
	if !ok {
		return FamilyMarker{}, false
	}
	for _, path := range []string{m.GitDir, m.CommonDir} {
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || !ownedByCaller(info) {
			return FamilyMarker{}, false
		}
	}
	configs := []string{filepath.Join(m.CommonDir, "config"), filepath.Join(m.GitDir, "config.worktree")}
	for _, path := range configs {
		if configRedirectsDiscovery(path) {
			return FamilyMarker{}, false
		}
	}
	return m, true
}

// mainCheckoutMarker reads a .git directory: the family's common directory,
// which never carries a commondir file of its own.
func mainCheckoutMarker(root, dotGit string) (FamilyMarker, bool) {
	gitDir, err := pathkey.EvalSymlinks(dotGit)
	if err != nil {
		return FamilyMarker{}, false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "commondir")); !errors.Is(err, os.ErrNotExist) {
		return FamilyMarker{}, false
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		return FamilyMarker{}, false
	}
	return FamilyMarker{Root: root, GitDir: gitDir, CommonDir: gitDir, AdminName: MainAdminName}, true
}

// linkedCheckoutMarker reads a gitfile. It must name an admin entry directly
// under <commondir>/worktrees whose commondir names the family and whose
// gitdir names this checkout's .git again.
func linkedCheckoutMarker(root, dotGit string) (FamilyMarker, bool) {
	target, ok := markerLine(dotGit, "gitdir: ")
	if !ok {
		return FamilyMarker{}, false
	}
	gitDir, err := pathkey.EvalSymlinks(resolveAgainst(root, target))
	if err != nil || filepath.Base(filepath.Dir(gitDir)) != "worktrees" {
		return FamilyMarker{}, false // a submodule's modules/<name>, or no admin entry
	}
	common, ok := markerLine(filepath.Join(gitDir, "commondir"), "")
	if !ok {
		return FamilyMarker{}, false
	}
	commonDir, err := pathkey.EvalSymlinks(resolveAgainst(gitDir, common))
	if err != nil || !pathkey.SamePathIdentity(filepath.Dir(gitDir), filepath.Join(commonDir, "worktrees")) {
		return FamilyMarker{}, false
	}
	backlink, ok := markerLine(filepath.Join(gitDir, "gitdir"), "")
	if !ok {
		return FamilyMarker{}, false
	}
	back, err := pathkey.EvalSymlinks(resolveAgainst(gitDir, backlink))
	if err != nil || filepath.Base(back) != ".git" || !pathkey.SamePathIdentity(filepath.Dir(back), root) {
		return FamilyMarker{}, false
	}
	return FamilyMarker{Root: root, GitDir: gitDir, CommonDir: commonDir, AdminName: filepath.Base(gitDir)}, true
}

// markerLine reads a one-line marker file and returns its value after
// prefix. Git strips only the trailing line ending, so any other line break
// makes the marker unreadable here.
func markerLine(path, prefix string) (string, bool) {
	raw, err := readWorktreeMarkerBytes(path)
	if err != nil {
		return "", false
	}
	line := strings.TrimRight(string(raw), "\r\n")
	if strings.ContainsAny(line, "\r\n\x00") {
		return "", false
	}
	value, ok := strings.CutPrefix(line, prefix)
	if !ok || value == "" {
		return "", false
	}
	return value, true
}

// configRedirectsDiscovery reports whether a config file could make Git's
// answer differ from the marker files: it sets core.worktree, includes
// another file, or cannot be scanned. A missing file redirects nothing.
func configRedirectsDiscovery(path string) bool {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMarkerConfigBytes {
		return true
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > maxMarkerConfigBytes {
		return true
	}
	section := ""
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 4096), maxMarkerConfigBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			name := strings.ToLower(strings.TrimLeft(line, "[ \t"))
			if end := strings.IndexAny(name, " \t\"]."); end >= 0 {
				name = name[:end]
			}
			section = name
			if section == "include" || section == "includeif" {
				return true
			}
			// A key may follow the header on the same line.
			if close := strings.IndexByte(line, ']'); close >= 0 {
				line = strings.TrimSpace(line[close+1:])
				if line == "" {
					continue
				}
			} else {
				return true
			}
		}
		key := strings.ToLower(strings.TrimSpace(strings.SplitN(line, "=", 2)[0]))
		if section == "core" && key == "worktree" {
			return true
		}
	}
	return scanner.Err() != nil
}

// ResolveFamilyMarker returns dir's checkout and family. It reads the
// marker files when they can be trusted and otherwise asks Git once for the
// Git directory, the common directory and the working-tree root together.
func ResolveFamilyMarker(ctx context.Context, dir string) (FamilyMarker, error) {
	if m, ok := ResolveFamilyDirsFromMarker(dir); ok {
		return m, nil
	}
	abs, err := absDir(dir)
	if err != nil {
		return FamilyMarker{}, fmt.Errorf("gitstate: resolve %q: %w: %w", dir, ErrInventoryUnavailable, err)
	}
	if err := ctx.Err(); err != nil {
		return FamilyMarker{}, fmt.Errorf("gitstate: resolve git directories for %s: %w: %w", abs, ErrInventoryUnavailable, err)
	}
	m, err := resolveFamilyMarkerWithGit(ctx, abs)
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return FamilyMarker{}, fmt.Errorf("gitstate: resolve git directories for %s: %w: %w", abs, ErrInventoryUnavailable, err)
	}
	return m, nil
}

// ResolveFamilyMarkerAndHead resolves the marker via Git and samples HEAD in
// the same invocation when the marker files cannot be trusted. ok is false
// when the marker was trustworthy or the combined command failed or was
// ambiguous; callers then take ResolveFamilyMarker and SampleHEAD separately.
func ResolveFamilyMarkerAndHead(ctx context.Context, dir string) (FamilyMarker, HEADState, bool) {
	if _, ok := ResolveFamilyDirsFromMarker(dir); ok {
		return FamilyMarker{}, HEADState{}, false
	}
	abs, err := absDir(dir)
	if err != nil || ctx.Err() != nil {
		return FamilyMarker{}, HEADState{}, false
	}
	out, err := gitcmd.Output(ctx, abs, "rev-parse", "--path-format=absolute", "--absolute-git-dir", "--git-common-dir", "--show-toplevel", "HEAD^{commit}", "HEAD^{tree}", "--symbolic-full-name", "HEAD")
	if err != nil {
		return FamilyMarker{}, HEADState{}, false
	}
	lines, ok := pathLines(out, 6)
	if !ok {
		return FamilyMarker{}, HEADState{}, false
	}
	gitDir, commonDir, root := filepath.Clean(lines[0]), filepath.Clean(lines[1]), filepath.Clean(lines[2])
	commit, tree, ref := lines[3], lines[4], lines[5]
	if !isOID(commit) || isZeroOID(commit) || !isOID(tree) || isZeroOID(tree) {
		return FamilyMarker{}, HEADState{}, false
	}
	m := FamilyMarker{Root: root, GitDir: gitDir, CommonDir: commonDir}
	switch {
	case pathkey.EqualPaths(gitDir, commonDir):
		m.AdminName = MainAdminName
	case pathkey.EqualPaths(filepath.Dir(gitDir), filepath.Join(commonDir, "worktrees")):
		m.AdminName = filepath.Base(gitDir)
	}
	var state HEADState
	switch {
	case ref == "HEAD":
		state = HEADState{Detached: true, CommitOID: commit, TreeOID: tree}
	case validPackedRefName([]byte(ref)):
		state = HEADState{Ref: ref, CommitOID: commit, TreeOID: tree}
	default:
		return FamilyMarker{}, HEADState{}, false
	}
	return m, state, true
}

func resolveFamilyMarkerWithGit(ctx context.Context, dir string) (FamilyMarker, error) {
	var gitDir, commonDir, root string
	out, err := gitcmd.Output(ctx, dir, "rev-parse", "--path-format=absolute", "--absolute-git-dir", "--git-common-dir", "--show-toplevel")
	if paths, ok := pathLines(out, 3); err == nil && ok {
		gitDir, commonDir, root = filepath.Clean(paths[0]), filepath.Clean(paths[1]), filepath.Clean(paths[2])
	} else {
		out, fallbackErr := gitcmd.Output(ctx, dir, "rev-parse", "--absolute-git-dir", "--git-common-dir", "--show-toplevel")
		if fallbackErr != nil {
			return FamilyMarker{}, fallbackErr
		}
		paths, ok := pathLines(out, 3)
		if !ok {
			return FamilyMarker{}, fmt.Errorf("unexpected rev-parse output %q", out)
		}
		gitDir, commonDir, root = filepath.Clean(paths[0]), resolveAgainst(dir, paths[1]), filepath.Clean(paths[2])
	}
	m := FamilyMarker{Root: root, GitDir: gitDir, CommonDir: commonDir}
	switch {
	case pathkey.EqualPaths(gitDir, commonDir):
		m.AdminName = MainAdminName
	case pathkey.EqualPaths(filepath.Dir(gitDir), filepath.Join(commonDir, "worktrees")):
		m.AdminName = filepath.Base(gitDir)
	}
	return m, nil
}

// pathLines splits rev-parse output expected to carry exactly n path lines.
func pathLines(out string, n int) ([]string, bool) {
	var kept []string
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if l != "" {
			kept = append(kept, l)
		}
	}
	return kept, len(kept) == n
}
