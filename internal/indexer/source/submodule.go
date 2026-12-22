package source

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/gitcmd"
)

// Submodules: the content of a commit, including the repositories it pins.
//
// A committed tree records a submodule as a gitlink — a path plus the commit
// id of another repository — and nothing else. A checkout of that commit with
// its submodules initialized holds the submodule's files under the gitlink's
// path, and that is the corpus a working-tree index sees. A source built from
// the tree alone therefore describes LESS than the checkout of the very same
// commit, and every view composed on it silently loses the submodules.
//
// WithSubmodules closes that gap without a checkout: each gitlink is resolved
// to a local repository that holds the pinned commit, and that commit's tree
// is mounted at the gitlink's path — recursively, for nested submodules. The
// mounted entries are served by a cat-file child of their own repository, so
// nothing here ever reads the working tree's files, fetches, or writes.
//
// A gitlink no local repository can serve is NOT treated as empty. It stays an
// opaque entry and is reported through MissingSubtrees, so a caller can record
// that its corpus lacks the submodule instead of publishing the absence as a
// fact. The same resolution backs DiffTrees and ListTree, so a change set and
// the target source it is planned against always agree on which submodule
// files exist.

// maxSubmoduleDepth bounds nested submodule resolution. Real projects nest a
// few levels; the bound exists so a pathological (or cyclic) layout cannot
// recurse without end.
const maxSubmoduleDepth = 8

// MissingSubtree is a submodule the committed tree names but no local
// repository can serve.
type MissingSubtree struct {
	// Path is the gitlink's repo-relative path in the outermost tree.
	Path string
	// Commit is the commit id the gitlink records.
	Commit string
	// Reason says why it could not be served.
	Reason string
}

// MountedSubtree is a submodule served from a local repository.
type MountedSubtree struct {
	// Path is the gitlink's repo-relative path in the outermost tree.
	Path string
	// Commit is the commit id the gitlink records, and Tree its tree.
	Commit string
	Tree   string
	// GitDir is the absolute git directory the content is read from.
	GitDir string
}

// TreeOption configures how a committed tree is enumerated.
type TreeOption func(*treeConfig)

type treeConfig struct {
	submodules   bool
	checkoutRoot string
}

// WithSubmodules mounts every resolvable submodule at its gitlink path.
//
// checkoutRoot is the working tree of the repository the tree belongs to, or
// empty when there is none. It is used only to find the checkout's own
// submodule repositories (`<checkoutRoot>/<path>/.git`); no file content is
// read from it.
func WithSubmodules(checkoutRoot string) TreeOption {
	return func(c *treeConfig) {
		c.submodules = true
		c.checkoutRoot = checkoutRoot
	}
}

func newTreeConfig(opts []TreeOption) treeConfig {
	var cfg treeConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// SubtreeReporter is implemented by a content source that can say which
// submodules its namespace lacks. Sources that wrap another source forward
// it, so the question reaches the committed tree underneath.
type SubtreeReporter interface {
	MissingSubtrees() []MissingSubtree
}

// MissingSubtreesOf reports the submodules src could not serve, or nil when
// src serves every submodule or does not know about submodules at all.
func MissingSubtreesOf(src ContentSource) []MissingSubtree {
	if reporter, ok := src.(SubtreeReporter); ok {
		return reporter.MissingSubtrees()
	}
	return nil
}

// gitLoc names a repository git is run against. A checkout directory is
// addressed with -C, like every other git call in this package. A submodule's
// git directory is addressed directly, with the git directory itself as the
// work tree: its configured core.worktree points at a checkout that may have
// been removed or replaced by a file, and git refuses to start at all when it
// cannot chdir there. Only plumbing that reads the object database is ever run
// against a gitLoc, so the substituted work tree is never consulted.
type gitLoc struct {
	dir    string
	gitDir bool
}

func checkoutLoc(dir string) gitLoc { return gitLoc{dir: dir} }
func gitDirLoc(dir string) gitLoc   { return gitLoc{dir: dir, gitDir: true} }

// command builds `git args...` against l through the hardened
// gitcmd.CommandEnv: a checkout is its -C directory, a git directory is
// named with --git-dir/--work-tree global options (which the hardening's
// subcommand detection skips like any other global option).
func (l gitLoc) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	if l.gitDir {
		full := append([]string{"--git-dir=" + l.dir, "--work-tree=" + l.dir}, args...)
		return gitcmd.CommandEnv(ctx, "", gitEnv(), full...)
	}
	return gitcmd.CommandEnv(ctx, l.dir, gitEnv(), args...)
}

// run runs `git args...` against l through internal/gitcmd's RunEnv, so the
// call takes the same limiter slot and hardening as every other git child. A
// git directory runs with no -C directory, as command does.
func (l gitLoc) run(ctx context.Context, args ...string) ([]byte, error) {
	if l.gitDir {
		full := append([]string{"--git-dir=" + l.dir, "--work-tree=" + l.dir}, args...)
		return gitcmd.RunEnv(ctx, "", gitEnv(), full...)
	}
	return gitcmd.RunEnv(ctx, l.dir, gitEnv(), args...)
}

// gitlinkRecord is one submodule pointer of a tree listing.
type gitlinkRecord struct {
	path   string // relative to the listed tree
	commit string
}

// treeInventory is the enumeration of a committed tree, with any mounted
// submodules flattened into it.
type treeInventory struct {
	order      []string
	entries    map[string]*treeEntry
	nonContent map[string]fs.FileMode
	mounted    []MountedSubtree
	missing    []MissingSubtree
}

// TreeListing is the file namespace of a committed tree.
type TreeListing struct {
	// Paths lists every regular file and symlink, sorted, including those of
	// mounted submodules.
	Paths   []string
	Mounted []MountedSubtree
	Missing []MissingSubtree
}

// ListTree enumerates the files of a committed tree without reading any
// blob. With WithSubmodules the listing includes the content of every
// resolvable submodule, exactly as NewGitTreeSource would serve it.
func ListTree(ctx context.Context, repoDir, treeOID string, opts ...TreeOption) (TreeListing, error) {
	abs, resolved, err := resolveGitTreeOID(ctx, repoDir, treeOID)
	if err != nil {
		return TreeListing{}, err
	}
	inv, err := loadTreeInventory(ctx, abs, resolved, newTreeConfig(opts))
	if err != nil {
		return TreeListing{}, err
	}
	return TreeListing{Paths: inv.order, Mounted: inv.mounted, Missing: inv.missing}, nil
}

// loadTreeInventory lists the tree at resolved in the checkout repo, mounting
// submodules when cfg asks for it.
func loadTreeInventory(ctx context.Context, repo, resolved string, cfg treeConfig) (*treeInventory, error) {
	root := checkoutLoc(repo)
	listing, err := listTree(ctx, root, resolved)
	if err != nil {
		return nil, err
	}
	order, entries, nonContent, gitlinks, err := parseTreeInventory(listing, true)
	if err != nil {
		return nil, fmt.Errorf("git tree source: list %s: %w", resolved, err)
	}
	for _, e := range entries {
		e.repo = repo
	}
	inv := &treeInventory{order: order, entries: entries, nonContent: nonContent}
	if cfg.submodules && len(gitlinks) > 0 {
		r := newSubmoduleResolver()
		r.mountAll(ctx, inv, root, resolved, "", cfg.checkoutRoot, r.rootBases(ctx, root), gitlinks, 1)
		slices.Sort(inv.order)
	}
	return inv, nil
}

// listTree runs the recursive tree listing every inventory is parsed from,
// telling a locally missing tree apart from any other failure.
func listTree(ctx context.Context, loc gitLoc, resolved string) ([]byte, error) {
	listing, err := runGitAt(ctx, loc, "ls-tree", "-r", "-t", "-l", "-z", "--full-tree", resolved)
	if err == nil {
		return listing, nil
	}
	missing, probeErr := gitTreeHasMissingObjectsAt(ctx, loc, resolved, true)
	switch {
	case probeErr != nil:
		return nil, fmt.Errorf("git tree source: list %s: %w (local missing-tree probe failed: %v)", resolved, err, probeErr)
	case missing:
		return nil, fmt.Errorf("git tree source: list %s: %w", resolved, ErrObjectMissing)
	default:
		return nil, fmt.Errorf("git tree source: list %s: %w", resolved, err)
	}
}

// submoduleResolver locates the local repository that holds a gitlink's
// commit. It caches per-repository facts for the life of one enumeration.
type submoduleResolver struct {
	names map[string]map[string]string // "repo@tree" -> gitlink path -> submodule name
}

func newSubmoduleResolver() *submoduleResolver {
	return &submoduleResolver{names: map[string]map[string]string{}}
}

// rootBases lists the directories under which the outermost repository's
// submodule repositories live (as modules/<name>): its own git directory, the
// common directory, and every linked worktree's administrative directory —
// each worktree initializes its submodules into a repository of its own.
func (r *submoduleResolver) rootBases(ctx context.Context, root gitLoc) []string {
	out, err := runGitAt(ctx, root, "rev-parse", "--absolute-git-dir", "--git-common-dir")
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 || !filepath.IsAbs(lines[0]) {
		return nil
	}
	gitDir, commonDir := filepath.Clean(lines[0]), lines[1]
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(root.dir, commonDir)
	}
	commonDir = filepath.Clean(commonDir)
	bases := []string{gitDir, commonDir}
	if worktrees, err := os.ReadDir(filepath.Join(commonDir, "worktrees")); err == nil {
		for _, wt := range worktrees {
			if wt.IsDir() {
				bases = append(bases, filepath.Join(commonDir, "worktrees", wt.Name()))
			}
		}
	}
	return dedupePaths(bases)
}

type resolvedSubmodule struct {
	gitDir, tree, checkoutRoot string
	// bases are the directories under which this submodule's own nested
	// submodule repositories may live: every local clone of it.
	bases []string
}

type resolveOutcome struct {
	mounted bool
	reason  string
}

// mountAll resolves each gitlink of the tree at (repo, tree) and flattens the
// resolvable ones into inv under prefix.
func (r *submoduleResolver) mountAll(
	ctx context.Context, inv *treeInventory,
	repo gitLoc, tree, prefix, checkoutRoot string, bases []string, gitlinks []gitlinkRecord, depth int,
) {
	for _, link := range gitlinks {
		full := joinRel(prefix, link.path)
		child, res := r.resolve(ctx, repo, tree, checkoutRoot, bases, link, depth)
		if !res.mounted {
			inv.missing = append(inv.missing, MissingSubtree{Path: full, Commit: link.commit, Reason: res.reason})
			continue
		}
		childLoc := gitDirLoc(child.gitDir)
		listing, err := listTree(ctx, childLoc, child.tree)
		var (
			order      []string
			entries    map[string]*treeEntry
			nonContent map[string]fs.FileMode
			nested     []gitlinkRecord
		)
		if err == nil {
			order, entries, nonContent, nested, err = parseTreeInventory(listing, true)
		}
		if err != nil {
			inv.missing = append(inv.missing, MissingSubtree{Path: full, Commit: link.commit,
				Reason: fmt.Sprintf("listing the submodule tree in %s failed: %v", child.gitDir, err)})
			continue
		}
		inv.nonContent[full] = fs.ModeDir
		inv.mounted = append(inv.mounted, MountedSubtree{Path: full, Commit: link.commit, Tree: child.tree, GitDir: child.gitDir})
		for _, rel := range order {
			e := entries[rel]
			p := joinRel(full, rel)
			e.meta.Path = p
			e.repo = child.gitDir
			if _, dup := inv.entries[p]; !dup {
				inv.order = append(inv.order, p)
			}
			inv.entries[p] = e
		}
		for rel, mode := range nonContent {
			inv.nonContent[joinRel(full, rel)] = mode
		}
		if len(nested) > 0 {
			r.mountAll(ctx, inv, childLoc, child.tree, full, child.checkoutRoot, child.bases, nested, depth+1)
		}
	}
}

// resolve finds a local repository holding link's commit. Candidates, in
// order: the checkout's own submodule repository, then modules/<name> under
// every base — the parent's git directory, its common directory and each
// linked worktree's, or for a nested submodule every local clone of its
// parent. The first that holds the commit's tree wins.
func (r *submoduleResolver) resolve(
	ctx context.Context, parent gitLoc, tree, checkoutRoot string, bases []string, link gitlinkRecord, depth int,
) (resolvedSubmodule, resolveOutcome) {
	if depth > maxSubmoduleDepth {
		return resolvedSubmodule{}, resolveOutcome{reason: fmt.Sprintf("submodules nest deeper than %d levels", maxSubmoduleDepth)}
	}
	if !oidPattern.MatchString(link.commit) {
		return resolvedSubmodule{}, resolveOutcome{reason: fmt.Sprintf("gitlink records %q, not an object id", link.commit)}
	}
	var childCheckout string
	var candidates []string
	if checkoutRoot != "" {
		childCheckout = filepath.Join(checkoutRoot, filepath.FromSlash(link.path))
		if dir, ok := dotGitDir(filepath.Join(childCheckout, ".git")); ok {
			candidates = append(candidates, dir)
		}
	}
	name := r.submoduleName(ctx, parent, tree, link.path)
	var clones []string
	if validSubmoduleName(name) {
		rel := filepath.FromSlash(name)
		for _, base := range bases {
			clones = append(clones, filepath.Join(base, "modules", rel))
		}
		candidates = append(candidates, clones...)
	}
	candidates = dedupePaths(candidates)
	tried := 0
	for _, cand := range candidates {
		if info, err := os.Stat(cand); err != nil || !info.IsDir() {
			continue
		}
		tried++
		out, err := runGitAt(ctx, gitDirLoc(cand), "rev-parse", "--verify", "--quiet", link.commit+"^{tree}")
		if err != nil {
			continue
		}
		childTree := strings.TrimSpace(string(out))
		if !oidPattern.MatchString(childTree) {
			continue
		}
		// Every local clone of this submodule may hold its nested
		// submodules; the chosen one first.
		childBases := []string{cand}
		for _, clone := range candidates {
			if info, err := os.Stat(clone); err == nil && info.IsDir() {
				childBases = append(childBases, clone)
			}
		}
		return resolvedSubmodule{gitDir: cand, tree: childTree, checkoutRoot: childCheckout, bases: dedupePaths(childBases)},
			resolveOutcome{mounted: true}
	}
	if tried == 0 {
		return resolvedSubmodule{}, resolveOutcome{reason: "no local repository for the submodule (not initialized)"}
	}
	return resolvedSubmodule{}, resolveOutcome{reason: "no local repository for the submodule holds the recorded commit"}
}

// submoduleName maps a gitlink path to its submodule name through the
// .gitmodules blob of the same tree, falling back to the path itself — which
// is the name `git submodule add` gives by default.
func (r *submoduleResolver) submoduleName(ctx context.Context, repo gitLoc, tree, gitlinkPath string) string {
	key := repo.dir + "@" + tree
	names, ok := r.names[key]
	if !ok {
		names = map[string]string{}
		// tree is a validated object id and the path a constant, so the blob
		// spec cannot be read as an option or a revision expression.
		// --get-regexp precedes every operand so the hardening classifies
		// the call as a config read and skips its driver lookup.
		out, err := runGitAt(ctx, repo, "config", "--blob="+tree+":.gitmodules", "-z", "--get-regexp", `^submodule\..*\.path$`)
		if err == nil {
			for _, rec := range bytes.Split(out, []byte{0}) {
				k, v, found := bytes.Cut(rec, []byte{'\n'})
				if !found {
					continue
				}
				name, isSection := strings.CutPrefix(string(k), "submodule.")
				name, isPath := strings.CutSuffix(name, ".path")
				if isSection && isPath && name != "" {
					names[path.Clean(string(v))] = name
				}
			}
		}
		r.names[key] = names
	}
	if name, ok := names[gitlinkPath]; ok {
		return name
	}
	return gitlinkPath
}

// validSubmoduleName applies git's own rule for submodule names that may be
// turned into a path under modules/: no empty name, no absolute name and no
// ".." component (CVE-2018-11235).
func validSubmoduleName(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) || strings.HasPrefix(name, "/") || filepath.IsAbs(name) {
		return false
	}
	for _, part := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return false
		}
	}
	return true
}

// dotGitDir resolves a checkout's `.git` entry to a git directory: the
// directory itself, or the target of a `gitdir:` file. A symlink is not
// followed.
func dotGitDir(dotGit string) (string, bool) {
	info, err := os.Lstat(dotGit)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return dotGit, true
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", false
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return "", false
	}
	line, _, _ := bufio.NewReader(bytes.NewReader(data)).ReadLine()
	target, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "gitdir:")
	if !ok {
		return "", false
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(dotGit), target)
	}
	return filepath.Clean(target), true
}

func dedupePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func joinRel(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	return prefix + "/" + rel
}

// TreeChange is one path two committed trees differ by. OldOID / NewOID are
// the blob ids on each side and OldMode / NewMode their git modes, all empty
// where the side does not hold the path.
type TreeChange struct {
	Path           string
	OldMode        string
	NewMode        string
	OldOID, NewOID string
}

// InBase reports whether the base side holds the path.
func (c TreeChange) InBase() bool { return c.OldOID != "" }

// InTarget reports whether the target side holds the path.
func (c TreeChange) InTarget() bool { return c.NewOID != "" }

// DiffTrees lists the paths the trees base and target differ by, with
// renames split into a deletion and an addition.
//
// Without WithSubmodules a gitlink is not content: a submodule bump changes
// nothing, a file replaced by a submodule is a deletion and the reverse an
// addition. With it, a gitlink side contributes the files of the commit it
// pins (resolved exactly as NewGitTreeSource resolves it), so a bump becomes
// the per-file difference between the two submodule commits and an added or
// removed submodule becomes the addition or deletion of every file in it. A
// target side that cannot be resolved contributes nothing; the target source
// reports it as missing. A base side that cannot be resolved contributes
// nothing either, because git can no longer list it: DiffTreesDetailed names
// it, so a caller holding the generation built from the base can remove what
// that generation holds there.
func DiffTrees(ctx context.Context, repoDir, baseTree, targetTree string, opts ...TreeOption) ([]TreeChange, error) {
	diff, err := DiffTreesDetailed(ctx, repoDir, baseTree, targetTree, opts...)
	return diff.Changes, err
}

// TreeDiff is DiffTreesDetailed's answer.
type TreeDiff struct {
	// Changes is what DiffTrees returns.
	Changes []TreeChange
	// UnresolvedBase lists, sorted, the base-side gitlinks the diff replaces
	// or removes but no local repository can serve anymore: the submodule was
	// deinitialized, or its repository deleted, before the change. Their files
	// are NOT in Changes. Whatever a generation built from the base holds
	// under these paths is stale unless Changes names it again, and only a
	// caller holding that generation can list it.
	UnresolvedBase []string
}

// DiffTreesDetailed is DiffTrees that also reports the base-side submodules
// it could not enumerate (TreeDiff.UnresolvedBase).
func DiffTreesDetailed(ctx context.Context, repoDir, baseTree, targetTree string, opts ...TreeOption) (TreeDiff, error) {
	for _, oid := range []string{baseTree, targetTree} {
		if !oidPattern.MatchString(oid) {
			return TreeDiff{}, fmt.Errorf("git tree diff: %q is not a full hexadecimal object id", oid)
		}
	}
	if strings.TrimSpace(repoDir) == "" {
		return TreeDiff{}, errors.New("git tree diff: empty repository directory")
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return TreeDiff{}, fmt.Errorf("git tree diff: resolve %s: %w", repoDir, err)
	}
	// A coordinator weighs one diff per base candidate, so a comparison that
	// meets no gitlink runs git exactly once: the ids are handed to diff-tree
	// unresolved, and the submodule directories are looked up at the first
	// gitlink (treeDiffer.basesOf).
	d := &treeDiffer{cfg: newTreeConfig(opts), resolver: newSubmoduleResolver()}
	side := diffSide{loc: checkoutLoc(abs), root: true, checkoutRoot: d.cfg.checkoutRoot}
	if err := d.diff(ctx, side, baseTree, side, targetTree, "", 1); err != nil {
		// Only a failed diff pays for telling a locally missing tree
		// (ErrObjectMissing) apart from any other failure.
		for _, oid := range []string{baseTree, targetTree} {
			if _, _, resolveErr := resolveGitTreeOID(ctx, abs, oid); resolveErr != nil {
				return TreeDiff{}, resolveErr
			}
		}
		return TreeDiff{}, err
	}
	slices.SortFunc(d.out, func(a, b TreeChange) int { return strings.Compare(a.Path, b.Path) })
	slices.Sort(d.unresolvedBase)
	return TreeDiff{Changes: d.out, UnresolvedBase: slices.Compact(d.unresolvedBase)}, nil
}

type treeDiffer struct {
	cfg      treeConfig
	resolver *submoduleResolver
	out      []TreeChange
	// unresolvedBase collects base-side gitlinks no local repository could
	// serve (TreeDiff.UnresolvedBase).
	unresolvedBase []string
	// rootBases caches the outermost repository's submodule directories once
	// a gitlink asked for them (basesOf).
	rootBases       []string
	rootBasesLoaded bool
}

// basesOf returns the directories side's submodules resolve against. The
// outermost repository's are discovered on first use: a diff without gitlinks
// never asks.
func (d *treeDiffer) basesOf(ctx context.Context, side diffSide) []string {
	if !side.root {
		return side.bases
	}
	if !d.rootBasesLoaded {
		d.rootBases, d.rootBasesLoaded = d.resolver.rootBases(ctx, side.loc), true
	}
	return d.rootBases
}

// diffSide is the repository one side of a comparison is read from, with what
// its submodules resolve against.
type diffSide struct {
	loc gitLoc
	// root marks the outermost repository, whose bases basesOf discovers;
	// a submodule side carries its own.
	root         bool
	bases        []string
	checkoutRoot string
}

type sideEntry struct{ mode, oid string }

// diff emits the difference between base (read from baseSide) and target
// (read from targetSide) under prefix. When both live in one repository git
// computes it; otherwise the two listings are compared.
func (d *treeDiffer) diff(ctx context.Context, baseSide diffSide, base string, targetSide diffSide, target, prefix string, depth int) error {
	if baseSide.loc != targetSide.loc {
		old, err := d.sideFiles(ctx, baseSide, base, prefix, depth, true)
		if err != nil {
			return err
		}
		next, err := d.sideFiles(ctx, targetSide, target, prefix, depth, false)
		if err != nil {
			return err
		}
		d.merge(old, next)
		return nil
	}
	if base == target {
		return nil
	}
	out, err := runGitAt(ctx, baseSide.loc, "diff-tree", "-r", "--no-renames", "-z", base, target)
	if err != nil {
		return fmt.Errorf("git tree diff %s..%s in %s: %w", base, target, baseSide.loc.dir, err)
	}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		header := fields[i]
		if header == "" {
			continue
		}
		parts := strings.Fields(strings.TrimPrefix(header, ":"))
		if !strings.HasPrefix(header, ":") || len(parts) < 5 || i+1 >= len(fields) {
			return fmt.Errorf("git tree diff: unexpected record %q", header)
		}
		i++
		rel := path.Clean(fields[i])
		full := joinRel(prefix, rel)
		oldMode, newMode, oldOID, newOID := parts[0], parts[1], parts[2], parts[3]
		oldLink, newLink := oldMode == "160000", newMode == "160000"
		if !oldLink && !newLink {
			d.out = append(d.out, TreeChange{Path: full,
				OldMode: presentMode(oldMode), NewMode: presentMode(newMode),
				OldOID: presentOID(oldMode, oldOID), NewOID: presentOID(newMode, newOID)})
			continue
		}
		if !d.cfg.submodules {
			// A gitlink side is not content: keep only the file side.
			change := TreeChange{Path: full}
			if !oldLink {
				change.OldMode, change.OldOID = presentMode(oldMode), presentOID(oldMode, oldOID)
			}
			if !newLink {
				change.NewMode, change.NewOID = presentMode(newMode), presentOID(newMode, newOID)
			}
			if change.OldOID != "" || change.NewOID != "" {
				d.out = append(d.out, change)
			}
			continue
		}
		var oldChild, newChild resolvedSubmodule
		var oldOK, newOK bool
		if oldLink {
			var res resolveOutcome
			oldChild, res = d.resolver.resolve(ctx, baseSide.loc, base, baseSide.checkoutRoot, d.basesOf(ctx, baseSide), gitlinkRecord{path: rel, commit: oldOID}, depth)
			oldOK = res.mounted
			if !oldOK {
				d.unresolvedBase = append(d.unresolvedBase, full)
			}
		}
		if newLink {
			var res resolveOutcome
			newChild, res = d.resolver.resolve(ctx, targetSide.loc, target, targetSide.checkoutRoot, d.basesOf(ctx, targetSide), gitlinkRecord{path: rel, commit: newOID}, depth)
			newOK = res.mounted
		}
		if oldOK && newOK {
			if err := d.diff(ctx, oldChild.side(), oldChild.tree, newChild.side(), newChild.tree, full, depth+1); err != nil {
				return err
			}
			continue
		}
		old := map[string]sideEntry{}
		next := map[string]sideEntry{}
		switch {
		case oldOK:
			if old, err = d.sideFiles(ctx, oldChild.side(), oldChild.tree, full, depth+1, true); err != nil {
				return err
			}
		case !oldLink && oldMode != "000000":
			old[full] = sideEntry{mode: oldMode, oid: oldOID}
		}
		switch {
		case newOK:
			if next, err = d.sideFiles(ctx, newChild.side(), newChild.tree, full, depth+1, false); err != nil {
				return err
			}
		case !newLink && newMode != "000000":
			next[full] = sideEntry{mode: newMode, oid: newOID}
		}
		d.merge(old, next)
	}
	return nil
}

func (s resolvedSubmodule) side() diffSide {
	return diffSide{loc: gitDirLoc(s.gitDir), bases: s.bases, checkoutRoot: s.checkoutRoot}
}

// sideFiles lists every file of one tree, submodules mounted, under prefix.
// A tree that is missing locally contributes nothing; on the base side (base)
// it, and every nested gitlink that cannot be resolved, is recorded in
// unresolvedBase.
func (d *treeDiffer) sideFiles(ctx context.Context, side diffSide, tree, prefix string, depth int, base bool) (map[string]sideEntry, error) {
	files := map[string]sideEntry{}
	listing, err := listTree(ctx, side.loc, tree)
	if err != nil {
		if errors.Is(err, ErrObjectMissing) {
			if base && prefix != "" {
				d.unresolvedBase = append(d.unresolvedBase, prefix)
			}
			return files, nil
		}
		return nil, err
	}
	order, entries, _, gitlinks, err := parseTreeInventory(listing, false)
	if err != nil {
		return nil, err
	}
	for _, rel := range order {
		e := entries[rel]
		mode := "100644"
		switch {
		case e.meta.Symlink:
			mode = "120000"
		case e.meta.Mode&0o111 != 0:
			mode = "100755"
		}
		files[joinRel(prefix, rel)] = sideEntry{mode: mode, oid: e.oid}
	}
	if d.cfg.submodules {
		for _, link := range gitlinks {
			child, res := d.resolver.resolve(ctx, side.loc, tree, side.checkoutRoot, d.basesOf(ctx, side), link, depth)
			if !res.mounted {
				if base {
					d.unresolvedBase = append(d.unresolvedBase, joinRel(prefix, link.path))
				}
				continue
			}
			nested, err := d.sideFiles(ctx, child.side(), child.tree, joinRel(prefix, link.path), depth+1, base)
			if err != nil {
				return nil, err
			}
			for p, e := range nested {
				files[p] = e
			}
		}
	}
	return files, nil
}

func (d *treeDiffer) merge(old, next map[string]sideEntry) {
	for p, o := range old {
		n, ok := next[p]
		switch {
		case !ok:
			d.out = append(d.out, TreeChange{Path: p, OldMode: o.mode, OldOID: o.oid})
		case n != o:
			d.out = append(d.out, TreeChange{Path: p, OldMode: o.mode, NewMode: n.mode, OldOID: o.oid, NewOID: n.oid})
		}
	}
	for p, n := range next {
		if _, ok := old[p]; !ok {
			d.out = append(d.out, TreeChange{Path: p, NewMode: n.mode, NewOID: n.oid})
		}
	}
}

func presentMode(mode string) string {
	if mode == "000000" {
		return ""
	}
	return mode
}

func presentOID(mode, oid string) string {
	if mode == "000000" || strings.Trim(oid, "0") == "" {
		return ""
	}
	return oid
}
