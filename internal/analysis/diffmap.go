package analysis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
)

// ErrNotInWorkTree reports a diff root from which Git found no repository.
//
// Git cannot answer a diff for such a root, but Gortex indexes one normally, so
// callers separate this from a diff that ran and found nothing: the caller can
// point the agent at `ranges`, which reads the graph instead of git.
var ErrNotInWorkTree = errors.New("not inside a git work tree")

// GitDiffRoot preserves path whitespace and reports a non-repository like a failed diff.
func GitDiffRoot(ctx context.Context, dir string) (string, error) {
	out, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), dir, "rev-parse", "--show-toplevel")
	if err != nil {
		if failure := gitDiffFailure(ctx, dir, err); errors.Is(failure, ErrNotInWorkTree) {
			return "", failure
		}
		return "", fmt.Errorf("git repository discovery failed: %w", err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// gitDiffFailure classifies a failed diff only when Git positively reports
// that discovery found no repository under the same directory and environment.
func gitDiffFailure(ctx context.Context, dir string, diffErr error) error {
	var exitErr *exec.ExitError
	if ctx.Err() == nil && !errors.Is(diffErr, context.Canceled) && !errors.Is(diffErr, context.DeadlineExceeded) &&
		errors.As(diffErr, &exitErr) && (exitErr.ExitCode() == 128 || exitErr.ExitCode() == 129) {
		if gitRepositoryMissing(ctx, dir) && ctx.Err() == nil {
			return fmt.Errorf("%w: %s", ErrNotInWorkTree, dir)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(diffErr, ctxErr) {
		return fmt.Errorf("git diff failed: %w (%w)", diffErr, ctxErr)
	}
	return fmt.Errorf("git diff failed: %w", diffErr)
}

func gitRepositoryMissing(ctx context.Context, dir string) bool {
	var stderr bytes.Buffer
	err := gitcmd.RunCommand(gitcmd.WithClass(ctx, gitcmd.Interactive), dir, []string{"rev-parse", "--git-dir"}, func(cmd *exec.Cmd) {
		cmd.Stderr = &stderr
		// Stabilize the private probe's diagnostic. The original diff keeps
		// the user's locale, and any unrecognized probe leaves that error intact.
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 128 {
		return false
	}
	first, tail, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
	first = strings.TrimSuffix(first, "\r")
	missing := first == "fatal: not a git repository (or any of the parent directories): .git" ||
		(strings.HasPrefix(first, "fatal: not a git repository (or any parent up to mount point ") &&
			strings.TrimSpace(tail) == "Stopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set).")
	return missing && noGitMarker(ctx, dir)
}

// Git can report no repository when it cannot read an existing .git entry.
// Check for those markers only after Git's negative discovery result.
func noGitMarker(ctx context.Context, dir string) bool {
	if dir == "" {
		dir = "."
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(root) {
		root, err = filepath.Abs(root)
		if err != nil {
			return false
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return false
		}
	}
	for ctx.Err() == nil {
		if _, err := os.Lstat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(root)
		if parent == root {
			return true
		}
		root = parent
	}
	return false
}

// DiffHunk represents a changed range in a file.
//
// StartLine/EndLine are new-side (post-change) line numbers, except when
// Deleted is set: a deleted file has no new side at all, so its range is the
// old-side span the file occupied before it was removed. That is the span
// that joins the still-indexed pre-delete symbols.
type DiffHunk struct {
	FilePath  string `json:"file_path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Deleted   bool   `json:"deleted,omitempty"`
}

// FileChangeKind classifies one file entry in a diff.
type FileChangeKind string

const (
	FileAdded    FileChangeKind = "added"
	FileModified FileChangeKind = "modified"
	FileDeleted  FileChangeKind = "deleted"
	FileRenamed  FileChangeKind = "renamed"
)

// FileChange is one file-level entry in a diff, carried independently of the
// hunks. Two common change kinds carry no usable hunk at all — a deleted file
// (new side is /dev/null) and a 100%-similar rename (no @@ header is emitted) —
// so a hunk-only view of a diff reports them as no change whatsoever.
// Path is the file's post-change path, or its pre-change path when the change
// removed it; PreviousPath is set only for a rename.
type FileChange struct {
	Path          string         `json:"path"`
	PreviousPath  string         `json:"previous_path,omitempty"`
	Kind          FileChangeKind `json:"change_kind"`
	Untracked     bool           `json:"untracked,omitempty"`
	SkipGraphJoin bool           `json:"-"`
}

// ChangedSymbol is a symbol affected by a git diff hunk.
type ChangedSymbol struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	FilePath  string `json:"file_path"`
	Line      int    `json:"start_line"`
	Untracked bool   `json:"untracked,omitempty"`
}

// DiffResult is the output of git diff → symbol mapping.
//
// FileChanges is the file-granular view and is authoritative for *what* the
// diff touched: ChangedSymbols is empty for any file the graph does not index
// (docs, manifests, fixtures) and for deletes/renames the graph still indexes
// under the old path, so an empty ChangedSymbols never means "nothing changed".
type DiffResult struct {
	Hunks              []DiffHunk      `json:"hunks"`
	ChangedSymbols     []ChangedSymbol `json:"changed_symbols"`
	ChangedFiles       []string        `json:"changed_files"`
	FileChanges        []FileChange    `json:"file_changes"`
	UntrackedTruncated bool            `json:"untracked_truncated,omitempty"`
	// UntrackedAtLeast is a strict lower bound on the number of non-ignored
	// untracked files when UntrackedTruncated is true; each unexpanded
	// collapsed directory contributes 1 (git --no-empty-directory guarantees
	// at least one non-ignored file inside it).
	UntrackedAtLeast int `json:"untracked_at_least,omitempty"`
	// PartialFiles have an indexed file node but incomplete declarations.
	// Keep them separate from a cancelled join and from unindexed files.
	PartialFiles []string `json:"partial_files,omitempty"`
	matchSpans   []MatchSpan
}

// WriteIdentity writes everything the symbol join reads from the diff. Two
// diffs that write the same bytes join to the same symbols of the same graph.
// The report hunks alone do not tell a deleted line from a changed one.
func (d *DiffResult) WriteIdentity(w io.Writer) {
	for _, hunk := range d.Hunks {
		fmt.Fprintf(w, "%#v\n", hunk)
	}
	for _, span := range d.matchSpans {
		fmt.Fprintf(w, "%#v\n", span)
	}
	for _, change := range d.FileChanges {
		fmt.Fprintf(w, "%#v\n", change)
	}
	fmt.Fprintf(w, "%t %d\n", d.UntrackedTruncated, d.UntrackedAtLeast)
}

// MapGitDiff parses git diff output and maps changed lines to symbols in the graph.
// scope: "unstaged", "staged", "all", "compare"
// baseRef: used when scope is "compare" (e.g., "main")
// repoRoot: absolute path to the repository root
// repoPrefix: the graph repo prefix anchoring repoRoot's indexed nodes.
// The daemon keys every file path as "<prefix>/<rel>" while git emits
// repo-relative paths; empty only for the standalone Indexer, which
// mints unprefixed paths.
// A nil reader requests file-only metadata from the same Git diff: hunks,
// changed files and file changes are preserved, but symbols are not mapped.
// This does not add changes that Git diff itself does not report.
func MapGitDiff(g graph.Reader, repoRoot, repoPrefix, scope, baseRef string) (*DiffResult, error) {
	return MapGitDiffContext(context.Background(), g, repoRoot, repoPrefix, scope, baseRef)
}

// MapGitDiffContext preserves the Git timeout inside the request lifetime.
func MapGitDiffContext(ctx context.Context, g graph.Reader, repoRoot, repoPrefix, scope, baseRef string) (*DiffResult, error) {
	return mapGitDiffContext(ctx, g, repoRoot, repoPrefix, scope, baseRef, "")
}

// MapGitFileChangesContext reports file-only metadata for one literal path
// relative to repoRoot. As with MapGitWorktreeChangesContext, join symbols
// only after the caller has checked freshness for the returned paths.
func MapGitFileChangesContext(ctx context.Context, repoRoot, scope, baseRef, file string) (*DiffResult, error) {
	if file == "" || file == "." || isUnsafeDiffPath(file) || cleanDiffPath(file) != file {
		return nil, fmt.Errorf("invalid repository-relative file %q", file)
	}
	diff, err := mapGitDiffContext(ctx, nil, repoRoot, "", scope, baseRef, file)
	if err != nil || len(diff.ChangedFiles) != 0 || scope == "staged" || scope == "compare" {
		return diff, err
	}
	// Ask about the file itself, not the capped repo-wide untracked list:
	// a named file can be inside an otherwise collapsed directory.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot,
		"ls-files", "--others", "--exclude-standard", "--directory", "--no-empty-directory", "-z", "--", ":(literal)"+file)
	if err != nil {
		return nil, gitDiffFailure(ctx, repoRoot, err)
	}
	if string(out) == file+"\x00" {
		diff.ChangedFiles = []string{file}
		diff.FileChanges = []FileChange{{Path: file, Kind: FileAdded, Untracked: true}}
	}
	return diff, nil
}

func mapGitDiffContext(ctx context.Context, g graph.Reader, repoRoot, repoPrefix, scope, baseRef, file string) (*DiffResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := gitcmd.ValidateRef(baseRef); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := buildDiffArgs(scope, baseRef)
	if file != "" {
		args = append(args, "--", ":(literal)"+file)
	}
	// gitcmd runs `git -C repoRoot args...`; use Run (raw stdout, no trailing
	// trim) so the parsed diff stays byte-identical to the pre-gitcmd output.
	output, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, args...)
	if err != nil {
		// A failed `git diff` is not an empty diff. Swallowing the error
		// whenever stdout happened to be empty is how an unknown base ref, a
		// repo root that is not a work tree, or a git that never ran at all
		// became a confident "no changes" answer.
		return nil, gitDiffFailure(ctx, repoRoot, err)
	}

	parsed := ParseUnifiedDiff(string(output))
	if file != "" {
		// Git applies pathspecs before rename detection. A rename therefore
		// looks like an add or a delete from either end. Only in that case
		// consult rename metadata and request the patch for the pair.
		for i := range parsed {
			if parsed[i].Path() != file || (parsed[i].Kind != FileAdded && parsed[i].Kind != FileDeleted) {
				continue
			}
			other, err := gitRenamePartner(ctx, repoRoot, scope, baseRef, file)
			if err != nil {
				return nil, err
			}
			if other != "" {
				output, err = gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, append(args, ":(literal)"+other)...)
				if err != nil {
					return nil, gitDiffFailure(ctx, repoRoot, err)
				}
				parsed = ParseUnifiedDiff(string(output))
			}
			break
		}
		// Even a literal directory pathspec can match descendants. Retain
		// only the exact file record, before deriving hunks or match spans.
		matched := parsed[:0]
		for i := range parsed {
			f := &parsed[i]
			if f.Path() == file || (f.Kind == FileRenamed && f.OldPath == file) {
				matched = append(matched, *f)
			}
		}
		parsed = matched
	}
	hunks, files := ReportHunksAndChanges(parsed)
	spans := MatchSpansFromParsed(parsed)
	res, _, err := MapDiffSpansContext(ctx, g, repoPrefix, spans, hunks, files)
	return res, err
}

func gitRenamePartner(ctx context.Context, root, scope, baseRef, file string) (string, error) {
	args := append(buildDiffArgs(scope, baseRef), "--name-status", "--diff-filter=R", "-z")
	out, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), root, args...)
	if err != nil {
		return "", gitDiffFailure(ctx, root, err)
	}
	// -z emits status, old path, new path as three NUL-delimited fields.
	for len(out) > 0 {
		_, rest, _ := bytes.Cut(out, []byte{0})
		old, rest, _ := bytes.Cut(rest, []byte{0})
		next, rest, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			return "", errors.New("incomplete git rename record")
		}
		if string(old) == file && !isUnsafeDiffPath(string(next)) {
			return string(next), nil
		}
		if string(next) == file && !isUnsafeDiffPath(string(old)) {
			return string(old), nil
		}
		out = rest
	}
	return "", nil
}

const (
	// MaxUntrackedWorktreeFiles caps how many untracked working-tree files
	// MapGitWorktreeChangesContext admits so an unignored build/, target/,
	// .venv/, or node_modules/ tree cannot flood changed_files, file_changes,
	// or downstream lookups.
	MaxUntrackedWorktreeFiles = 64

	// maxUntrackedDirScanEntries bounds the pure-Go probe used to decide
	// whether a collapsed untracked directory is small enough to expand via
	// git ls-files; large trees abort after reading a handful of entries.
	maxUntrackedDirScanEntries      = 64
	maxUntrackedTotalDirScanEntries = 256

	// maxUntrackedDirIgnoreChecks bounds lazy git check-ignore invocations
	// when a collapsed directory hits its probe budget so ignored subtrees
	// (such as a new folder containing node_modules/) can be pruned without
	// spawning unbounded git subprocesses.
	maxUntrackedDirIgnoreChecks   = 2
	maxUntrackedTotalIgnoreChecks = 4
)

// readDirBounded reads at most limit+1 directory entries without enumerating
// or sorting an entire large flat directory.
func readDirBounded(dir string, limit int) ([]os.DirEntry, bool, error) {
	if limit <= 0 {
		return nil, true, nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if len(entries) > limit {
		return entries[:limit], true, nil
	}
	return entries, false, nil
}

// gitCheckIgnored queries `git check-ignore -z --stdin` for repo-relative
// paths (directories should carry a trailing "/" so directory-only ignore rules
// match). Returns a set keyed by both raw and trailing-slash-trimmed paths, or
// nil when none are ignored or on git error (fail-closed).
func gitCheckIgnored(ctx context.Context, repoRoot string, relPaths []string) map[string]bool {
	if len(relPaths) == 0 || ctx.Err() != nil {
		return nil
	}
	var stdin, stdout, stderr bytes.Buffer
	for _, p := range relPaths {
		if p == "" {
			continue
		}
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}
	if stdin.Len() == 0 {
		return nil
	}
	err := gitcmd.RunCommand(
		gitcmd.WithClass(ctx, gitcmd.Interactive),
		repoRoot,
		[]string{"check-ignore", "-z", "--stdin"},
		func(cmd *exec.Cmd) {
			cmd.Stdin = &stdin
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
		},
	)
	if err != nil {
		// Exit code 1 means none of the paths are ignored; any other error
		// fails closed so unprobed directories remain bounded.
		return nil
	}
	if stdout.Len() == 0 {
		return nil
	}
	ignored := make(map[string]bool)
	for _, raw := range strings.Split(stdout.String(), "\x00") {
		if raw == "" {
			continue
		}
		ignored[raw] = true
		ignored[strings.TrimSuffix(raw, "/")] = true
	}
	return ignored
}

func ancestorRelDirs(rootRel, curRel string) []string {
	if curRel == "" || curRel == rootRel {
		return nil
	}
	// "." is a repoRoot that is itself untracked; its descendants carry no prefix.
	prefix, acc := rootRel+"/", rootRel
	if rootRel == "." {
		prefix, acc = "", ""
	}
	if !strings.HasPrefix(curRel, prefix) {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(curRel, prefix), "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		acc = path.Join(acc, part)
		out = append(out, acc)
	}
	return out
}

func relPathInSubtree(rel, prefix string) bool {
	return rel == prefix || strings.HasPrefix(rel, prefix+"/")
}

type scannedDirRecord struct {
	dir   string
	count int
}

// isSmallUntrackedDir performs a bounded BFS over rootRel (repo-relative slash
// path under repoRoot) to decide whether a collapsed untracked directory is
// small enough to expand with git ls-files. Symlinks and nested .git
// directories are skipped. On budget overflow, it lazily queries
// `git check-ignore` on seen subdirectories (or files) so gitignored subtrees
// such as node_modules/ inside a new folder are pruned and refunded without
// walking large unignored trees.
func isSmallUntrackedDir(ctx context.Context, repoRoot, rootRel string, maxFiles int, totalScanBudget, totalIgnoreChecks *int) (observedFiles int, small bool) {
	if maxFiles <= 0 || totalScanBudget == nil || *totalScanBudget <= 0 {
		return 0, false
	}
	queue := []string{rootRel}
	dirEntriesScanned := 0
	dirIgnoreChecks := 0
	var countedFiles []string
	var scannedRecords []scannedDirRecord
	ignoredDirs := make(map[string]bool)
	checkedNonIgnored := make(map[string]bool)

	isIgnored := func(rel string) bool {
		for ign := range ignoredDirs {
			if relPathInSubtree(rel, ign) {
				return true
			}
		}
		return false
	}

	pruneIgnoredDirs := func(curRel string) bool {
		if dirIgnoreChecks >= maxUntrackedDirIgnoreChecks || totalIgnoreChecks == nil || *totalIgnoreChecks <= 0 {
			return false
		}
		seenCand := make(map[string]bool)
		var candidates []string
		addAncestors := func(rel string) {
			for _, anc := range ancestorRelDirs(rootRel, rel) {
				if seenCand[anc] || checkedNonIgnored[anc] || isIgnored(anc) {
					continue
				}
				seenCand[anc] = true
				candidates = append(candidates, anc)
			}
		}
		addAncestors(curRel)
		for _, rec := range scannedRecords {
			addAncestors(rec.dir)
		}
		for _, q := range queue {
			addAncestors(q)
		}
		if len(candidates) == 0 {
			return false
		}
		query := make([]string, len(candidates))
		for i, c := range candidates {
			query[i] = c + "/"
		}
		dirIgnoreChecks++
		*totalIgnoreChecks--
		ignored := gitCheckIgnored(ctx, repoRoot, query)
		var newlyIgnored []string
		for _, c := range candidates {
			if ignored[c] || ignored[c+"/"] {
				if !isIgnored(c) {
					ignoredDirs[c] = true
					newlyIgnored = append(newlyIgnored, c)
				}
			} else {
				checkedNonIgnored[c] = true
			}
		}
		if len(newlyIgnored) == 0 {
			return false
		}
		// Purge queued descendants, counted files, and refunded scan entries
		// belonging to any newly pruned ignored subtree.
		keptQueue := queue[:0]
		for _, q := range queue {
			if !isIgnored(q) {
				keptQueue = append(keptQueue, q)
			}
		}
		queue = keptQueue

		keptFiles := countedFiles[:0]
		for _, f := range countedFiles {
			if !isIgnored(f) {
				keptFiles = append(keptFiles, f)
			}
		}
		countedFiles = keptFiles

		keptRecords := scannedRecords[:0]
		for _, rec := range scannedRecords {
			if isIgnored(rec.dir) {
				dirEntriesScanned -= rec.count
				*totalScanBudget += rec.count
				continue
			}
			keptRecords = append(keptRecords, rec)
		}
		scannedRecords = keptRecords
		if dirEntriesScanned < 0 {
			dirEntriesScanned = 0
		}
		return true
	}

	pruneIgnoredFiles := func() bool {
		if dirIgnoreChecks >= maxUntrackedDirIgnoreChecks || totalIgnoreChecks == nil || *totalIgnoreChecks <= 0 {
			return false
		}
		var query []string
		for _, f := range countedFiles {
			if !checkedNonIgnored[f] && !isIgnored(f) {
				query = append(query, f)
			}
		}
		if len(query) == 0 {
			return false
		}
		dirIgnoreChecks++
		*totalIgnoreChecks--
		ignored := gitCheckIgnored(ctx, repoRoot, query)
		removed := 0
		keptFiles := countedFiles[:0]
		for _, f := range countedFiles {
			if ignored[f] {
				removed++
				continue
			}
			checkedNonIgnored[f] = true
			keptFiles = append(keptFiles, f)
		}
		countedFiles = keptFiles
		return removed > 0
	}

	for len(queue) > 0 {
		if ctx.Err() != nil {
			return len(countedFiles), false
		}
		curRel := queue[0]
		queue = queue[1:]
		if isIgnored(curRel) {
			continue
		}
		rem := min(maxUntrackedDirScanEntries-dirEntriesScanned, *totalScanBudget)
		if rem <= 0 {
			if !pruneIgnoredDirs(curRel) {
				return max(1, len(countedFiles)), false
			}
			if isIgnored(curRel) {
				continue
			}
			rem = min(maxUntrackedDirScanEntries-dirEntriesScanned, *totalScanBudget)
			if rem <= 0 {
				return max(1, len(countedFiles)), false
			}
		}
		osDir := filepath.Join(repoRoot, filepath.FromSlash(curRel))
		entries, more, err := readDirBounded(osDir, rem)
		if err != nil {
			if pruneIgnoredDirs(curRel) && isIgnored(curRel) {
				continue
			}
			return len(countedFiles), false
		}
		if more {
			if !pruneIgnoredDirs(curRel) {
				*totalScanBudget -= rem
				return max(1, len(countedFiles)), false
			}
			if isIgnored(curRel) {
				continue
			}
			rem2 := min(maxUntrackedDirScanEntries-dirEntriesScanned, *totalScanBudget)
			if rem2 <= rem {
				*totalScanBudget -= rem
				return max(1, len(countedFiles)), false
			}
			entries, more, err = readDirBounded(osDir, rem2)
			if err != nil {
				return len(countedFiles), false
			}
			if more {
				*totalScanBudget -= rem2
				return max(1, len(countedFiles)), false
			}
		}
		dirEntriesScanned += len(entries)
		*totalScanBudget -= len(entries)
		scannedRecords = append(scannedRecords, scannedDirRecord{dir: curRel, count: len(entries)})
		for _, entry := range entries {
			name := entry.Name()
			if name == ".git" || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			childRel := path.Join(curRel, name)
			if isIgnored(childRel) {
				continue
			}
			if entry.IsDir() {
				queue = append(queue, childRel)
				continue
			}
			countedFiles = append(countedFiles, childRel)
		}
		if len(countedFiles) > maxFiles {
			pruneIgnoredDirs(curRel)
			if len(countedFiles) > maxFiles {
				pruneIgnoredFiles()
			}
			if len(countedFiles) > maxFiles {
				return len(countedFiles), false
			}
		}
	}
	return len(countedFiles), true
}

// MapGitWorktreeChangesContext maps tracked git diff changes and, for
// working-tree scopes ("" / "unstaged" / "all"), a bounded set of non-ignored
// untracked files. Git enumerates with --directory --no-empty-directory so
// large unignored trees (.venv/, target/, build/) stay collapsed without a full
// tree walk; only small collapsed directories are expanded, and lists exceeding
// MaxUntrackedWorktreeFiles set UntrackedTruncated and UntrackedAtLeast.
func MapGitWorktreeChangesContext(ctx context.Context, g graph.Reader, repoRoot, repoPrefix, scope, baseRef string) (*DiffResult, error) {
	diff, err := MapGitDiffContext(ctx, g, repoRoot, repoPrefix, scope, baseRef)
	if err != nil || scope == "staged" || scope == "compare" {
		return diff, err
	}
	gitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := gitcmd.Run(
		gitcmd.WithClass(gitCtx, gitcmd.Interactive),
		repoRoot,
		"ls-files", "--others", "--exclude-standard", "--directory", "--no-empty-directory", "-z",
	)
	if err != nil {
		return nil, gitDiffFailure(gitCtx, repoRoot, err)
	}
	if len(output) == 0 {
		return diff, nil
	}
	existing := make(map[string]bool, len(diff.ChangedFiles)+len(diff.FileChanges))
	for _, f := range diff.ChangedFiles {
		existing[f] = true
	}
	for _, fc := range diff.FileChanges {
		if fc.Path != "" {
			existing[fc.Path] = true
		}
		if fc.PreviousPath != "" {
			existing[fc.PreviousPath] = true
		}
	}
	var directFiles []string
	var collapsedDirs []string
	seenDirs := make(map[string]bool)
	for _, raw := range strings.Split(string(output), "\x00") {
		if raw == "" {
			continue
		}
		if strings.HasSuffix(raw, "/") {
			trimmed := strings.TrimSuffix(raw, "/")
			if trimmed == "" || isUnsafeDiffPath(trimmed) {
				continue
			}
			cleanDir := cleanDiffPath(trimmed)
			if cleanDir == "" || cleanDir == ".." || strings.HasPrefix(cleanDir, "../") || strings.HasPrefix(cleanDir, "/") || seenDirs[cleanDir] {
				continue
			}
			seenDirs[cleanDir] = true
			collapsedDirs = append(collapsedDirs, cleanDir)
			continue
		}
		if isUnsafeDiffPath(raw) {
			continue
		}
		clean := cleanDiffPath(raw)
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || existing[clean] {
			continue
		}
		existing[clean] = true
		directFiles = append(directFiles, clean)
	}
	if len(directFiles) == 0 && len(collapsedDirs) == 0 {
		return diff, nil
	}
	sort.Strings(directFiles)
	sort.Strings(collapsedDirs)

	var kept []string
	untrackedAtLeast := len(directFiles)
	if len(directFiles) > MaxUntrackedWorktreeFiles {
		kept = append(kept, directFiles[:MaxUntrackedWorktreeFiles]...)
		diff.UntrackedTruncated = true
		untrackedAtLeast += len(collapsedDirs)
	} else {
		kept = append(kept, directFiles...)
		if len(collapsedDirs) > 0 {
			remaining := MaxUntrackedWorktreeFiles - len(kept)
			if remaining <= 0 {
				diff.UntrackedTruncated = true
				untrackedAtLeast += len(collapsedDirs)
			} else {
				probeBudget := remaining
				scanBudget := maxUntrackedTotalDirScanEntries
				ignoreCheckBudget := maxUntrackedTotalIgnoreChecks
				var smallDirs []string
				for _, dir := range collapsedDirs {
					if probeBudget <= 0 || scanBudget <= 0 {
						diff.UntrackedTruncated = true
						untrackedAtLeast++
						continue
					}
					obs, small := isSmallUntrackedDir(gitCtx, repoRoot, dir, probeBudget, &scanBudget, &ignoreCheckBudget)
					if !small {
						diff.UntrackedTruncated = true
						untrackedAtLeast++
						continue
					}
					smallDirs = append(smallDirs, dir+"/")
					probeBudget -= obs
				}
				if len(smallDirs) > 0 {
					args := make([]string, 0, 5+len(smallDirs))
					args = append(args, "ls-files", "--others", "--exclude-standard", "-z", "--")
					args = append(args, smallDirs...)
					expandedOut, expErr := gitcmd.Run(gitcmd.WithClass(gitCtx, gitcmd.Interactive), repoRoot, args...)
					if expErr != nil {
						return nil, gitDiffFailure(gitCtx, repoRoot, expErr)
					}
					var expanded []string
					for _, raw := range strings.Split(string(expandedOut), "\x00") {
						if raw == "" || strings.HasSuffix(raw, "/") || isUnsafeDiffPath(raw) {
							continue
						}
						clean := cleanDiffPath(raw)
						if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || existing[clean] {
							continue
						}
						existing[clean] = true
						expanded = append(expanded, clean)
					}
					sort.Strings(expanded)
					untrackedAtLeast += len(expanded)
					room := MaxUntrackedWorktreeFiles - len(kept)
					if len(expanded) > room {
						kept = append(kept, expanded[:room]...)
						diff.UntrackedTruncated = true
					} else {
						kept = append(kept, expanded...)
					}
				}
			}
		}
	}
	if diff.UntrackedTruncated {
		diff.UntrackedAtLeast = untrackedAtLeast
	}
	if len(kept) == 0 {
		return diff, nil
	}
	sort.Strings(kept)
	for _, clean := range kept {
		diff.FileChanges = append(diff.FileChanges, FileChange{
			Path:      clean,
			Kind:      FileAdded,
			Untracked: true,
		})
		diff.ChangedFiles = append(diff.ChangedFiles, clean)
	}
	sort.Strings(diff.ChangedFiles)
	if g != nil {
		symbolSeen := make(map[string]bool, len(diff.ChangedSymbols))
		for _, cs := range diff.ChangedSymbols {
			symbolSeen[cs.ID] = true
		}
		for _, clean := range kept {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, n := range joinFileNodesContext(ctx, g, repoPrefix, clean) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if n == nil || n.Kind == graph.KindFile || isSharedAnnotation(n) || symbolSeen[n.ID] {
					continue
				}
				symbolSeen[n.ID] = true
				diff.ChangedSymbols = append(diff.ChangedSymbols, ChangedSymbol{
					ID:        n.ID,
					Name:      n.Name,
					Kind:      string(n.Kind),
					FilePath:  n.FilePath,
					Line:      n.StartLine,
					Untracked: true,
				})
			}
		}
	}
	return diff, nil
}

// JoinDiffSymbolsContext maps a file-only diff (MapGitDiffContext or
// MapGitWorktreeChangesContext with a nil reader) to the symbols g indexes,
// without running git again. A caller that needs the changed files before it
// can pick its reader diffs once this way.
func JoinDiffSymbolsContext(ctx context.Context, g graph.Reader, repoPrefix string, diff *DiffResult) (*DiffResult, error) {
	if diff == nil {
		return &DiffResult{}, nil
	}
	var res *DiffResult
	var err error
	if len(diff.matchSpans) > 0 || len(diff.Hunks) == 0 {
		res, _, err = MapDiffSpansContext(ctx, g, repoPrefix, diff.matchSpans, diff.Hunks, diff.FileChanges)
	} else {
		res, err = joinHunksToSymbolsContext(ctx, g, repoPrefix, diff.Hunks, diff.FileChanges)
	}
	if err == nil && res != nil {
		res.UntrackedTruncated = diff.UntrackedTruncated
		res.UntrackedAtLeast = diff.UntrackedAtLeast
	}
	return res, err
}

// JoinDiffSymbolsPartialContext is JoinDiffSymbolsContext for a caller with a
// budget. When ctx ends mid-join it returns the symbols joined so far (a prefix
// in diff order), the repo-relative files whose symbols it did not finish
// joining, and ctx's error. The partial result keeps diff's file-granular
// fields, which git already reported in full. When ctx ends after every file
// was joined, the result is complete and the error is dropped.
func JoinDiffSymbolsPartialContext(ctx context.Context, g graph.Reader, repoPrefix string, diff *DiffResult) (*DiffResult, []string, error) {
	if diff == nil {
		return &DiffResult{}, nil, nil
	}
	spans := diff.matchSpans
	if len(spans) == 0 && len(diff.Hunks) > 0 {
		spans = spansFromHunks(diff.Hunks)
	}
	res, _, unjoined, err := mapDiffSpans(ctx, g, repoPrefix, spans, diff.Hunks, diff.FileChanges, nil)
	res.UntrackedTruncated = diff.UntrackedTruncated
	res.UntrackedAtLeast = diff.UntrackedAtLeast
	if err != nil {
		// Git already established the complete file list before lowering.
		res.ChangedFiles = diff.ChangedFiles
	}
	if len(unjoined) == 0 {
		// A deadline after the last join does not make the result incomplete.
		return res, nil, nil
	}
	return res, unjoined, err
}

// PathDomain names the vocabulary a file path is spelled in. The two overlap,
// so the domain has to travel with the path rather than be recovered from it:
// in a repo whose tree carries a top-level directory named like the repo
// prefix, "repo-a/pkg/widget.go" is a well-formed path in BOTH domains — a
// git-relative path naming the nested file, and the graph key of the entirely
// different top-level "pkg/widget.go".
type PathDomain int

const (
	// RepoRelativePath is git's and a forge's spelling, relative to the work
	// tree. Every changed-file list in this package is this domain.
	RepoRelativePath PathDomain = iota
	// GraphKeyedPath is the graph's own node key: "<prefix>/<rel>" in
	// multi-repo mode, the bare relative path when no prefix applies.
	GraphKeyedPath
)

// GraphKey renders path as the graph keys it. A repo-relative path is prefixed
// unconditionally — never conditionally on how it happens to be spelled — so a
// path that merely looks prefixed cannot be resolved against the wrong file.
func GraphKey(repoPrefix, path string, domain PathDomain) string {
	if domain == GraphKeyedPath {
		return path
	}
	// A repo-relative path is always converted, prefix or not. The key's shape
	// is "<prefix>/" + the remainder, and the indexer keys every graph path
	// with forward slashes on every platform (Indexer.relKey folds through
	// filepath.ToSlash), so the remainder stays '/'-spelled. Re-spelling it
	// natively here produced "repo-a/pkg\widget.go" on Windows and missed
	// every file node below the repo root — the diff joined no symbols at
	// all. ToSlash is the identity on POSIX, where a backslash is an
	// ordinary filename byte and must survive.
	key := filepath.ToSlash(path)
	if repoPrefix == "" {
		return key
	}
	return repoPrefix + "/" + key
}

// RepoRelPath is GraphKey's inverse: the repo-relative '/' spelling that
// CODEOWNERS rules, forge comment APIs and report rows speak. Stripping the
// prefix is safe here and only here, because a GraphKeyedPath carries it by
// construction — the same strip applied to a repo-relative path is the
// prefix-shadow bug.
func RepoRelPath(repoPrefix, path string, domain PathDomain) string {
	rel := filepath.ToSlash(path)
	if domain == GraphKeyedPath && repoPrefix != "" {
		rel = strings.TrimPrefix(rel, repoPrefix+"/")
	}
	return rel
}

// JoinFileNodes maps one changed-file path to the graph nodes its file
// defines. domain states which vocabulary path is in; see PathDomain for why
// it cannot be inferred.
//
// The previous contract tried the raw key first and the prefixed key second,
// which resolved a legitimate git-relative "<prefix>/<rel>" against the
// same-named top-level file instead — and returned nil when that shadow did
// not exist, never trying the real key.
func JoinFileNodes(g graph.Reader, repoPrefix, path string, domain PathDomain) []*graph.Node {
	return g.GetFileNodes(GraphKey(repoPrefix, path, domain))
}

// joinHunksToSymbols builds the hunk→symbol/file join shared by MapGitDiff
// and MapGitDiffWithLines: every symbol whose line range overlaps a changed
// hunk in its file, deduped, plus the changed-file set. ChangedFiles keeps
// the diff-relative paths (callers re-join them with git pathspecs); only
// the node lookup is prefix-aware.
func joinHunksToSymbols(g graph.Reader, repoPrefix string, hunks []DiffHunk, files []FileChange) *DiffResult {
	result, _ := joinHunksToSymbolsContext(context.Background(), g, repoPrefix, hunks, files)
	return result
}

func joinFileNodesContext(ctx context.Context, g graph.Reader, repoPrefix, file string) []*graph.Node {
	if reader, ok := g.(interface {
		GetFileNodesContext(context.Context, string) []*graph.Node
	}); ok {
		return reader.GetFileNodesContext(ctx, GraphKey(repoPrefix, file, RepoRelativePath))
	}
	return JoinFileNodes(g, repoPrefix, file, RepoRelativePath)
}

// isSharedAnnotation distinguishes a synthetic name index from a real
// annotation declaration. The index's line is a use site, not a definition.
func isSharedAnnotation(n *graph.Node) bool {
	synthetic, _ := n.Meta["synthetic"].(bool)
	return synthetic && n.Meta["kind"] == "annotation"
}

// MapDiffSpansContext maps diff MatchSpans and FileChanges to symbols in g
// while keeping clean reportHunks on the returned DiffResult.
//
// File node lookups are memoized per unique file path so multi-hunk diffs and
// vanished entries query g at most once per file. lookedUpIndexed records every
// file path queried against g (value true iff g returned at least one node), so
// callers can distinguish "queried and absent" from "not queried".
func MapDiffSpansContext(
	ctx context.Context,
	g graph.Reader,
	repoPrefix string,
	matchSpans []MatchSpan,
	reportHunks []DiffHunk,
	files []FileChange,
) (*DiffResult, map[string]bool, error) {
	res, lookedUpIndexed, _, err := mapDiffSpans(ctx, g, repoPrefix, matchSpans, reportHunks, files, nil)
	if err != nil {
		return nil, nil, err
	}
	return res, lookedUpIndexed, nil
}

// VisitDiffSpanSymbols visits each (span index, symbol ID) overlap without
// collapsing a symbol's occurrences across hunks. It shares the file lookup
// cache, annotation sites and cancellation rules of MapDiffSpansContext.
func VisitDiffSpanSymbols(ctx context.Context, g graph.Reader, repoPrefix string, spans []MatchSpan, visit func(int, string)) (map[string]bool, error) {
	_, indexed, _, err := mapDiffSpans(ctx, g, repoPrefix, spans, nil, nil, visit)
	return indexed, err
}

// mapDiffSpans is MapDiffSpansContext's body. When ctx ends mid-join it also
// returns, next to ctx's error, the result joined so far and the files whose
// symbols it did not finish joining; a file that was being joined counts as
// unfinished. The result is never nil.
func mapDiffSpans(
	ctx context.Context,
	g graph.Reader,
	repoPrefix string,
	matchSpans []MatchSpan,
	reportHunks []DiffHunk,
	files []FileChange,
	visit func(int, string),
) (*DiffResult, map[string]bool, []string, error) {
	result := &DiffResult{Hunks: reportHunks, FileChanges: files, matchSpans: matchSpans}

	fileSet := make(map[string]bool)
	symbolSeen := make(map[string]bool)
	nodesByFile := make(map[string][]*graph.Node)
	lookedUpIndexed := make(map[string]bool)

	// stop returns the partial result with the files from span index span
	// and file-change index file onward as unjoined.
	stop := func(span, file int, err error) (*DiffResult, map[string]bool, []string, error) {
		if g == nil {
			return result, lookedUpIndexed, nil, err
		}
		seen := make(map[string]bool)
		var unjoined []string
		add := func(path string) {
			if path != "" && !seen[path] {
				seen[path] = true
				unjoined = append(unjoined, path)
			}
		}
		for _, sp := range matchSpans[span:] {
			add(sp.FilePath)
		}
		for _, fc := range files[file:] {
			if fc.SkipGraphJoin {
				continue
			}
			path := fc.PreviousPath
			if fc.Kind == FileDeleted || fc.Untracked {
				path = fc.Path
			}
			add(path)
		}
		sort.Strings(unjoined)
		return result, lookedUpIndexed, unjoined, err
	}
	if err := ctx.Err(); err != nil {
		return stop(0, 0, err)
	}

	lookupFile := func(file string) ([]*graph.Node, error) {
		if nodes, ok := nodesByFile[file]; ok {
			return nodes, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nodes := joinFileNodesContext(ctx, g, repoPrefix, file)
		if strings.HasSuffix(file, ".rs") {
			for _, node := range nodes {
				if node.Kind == graph.KindFile {
					if node.Meta["rust_verus_incomplete"] == true {
						result.PartialFiles = append(result.PartialFiles, file)
					}
					break
				}
			}
		}
		nodesByFile[file] = nodes
		lookedUpIndexed[file] = len(nodes) > 0
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nodes, nil
	}

	type annotationSite struct{ start, end int }
	annotationSites := make(map[string]map[string][]annotationSite)

	addSymbol := func(n *graph.Node, untracked bool) {
		if n == nil || n.Kind == graph.KindFile || isSharedAnnotation(n) || symbolSeen[n.ID] {
			return
		}
		symbolSeen[n.ID] = true
		result.ChangedSymbols = append(result.ChangedSymbols, ChangedSymbol{
			ID:        n.ID,
			Name:      n.Name,
			Kind:      string(n.Kind),
			FilePath:  n.FilePath,
			Line:      n.StartLine,
			Untracked: untracked,
		})
	}

	for _, h := range reportHunks {
		if h.FilePath != "" {
			fileSet[h.FilePath] = true
		}
	}

	addMatch := func(index int, n *graph.Node) {
		if visit != nil {
			visit(index, n.ID)
		} else {
			addSymbol(n, false)
		}
	}
	for spanIndex, span := range matchSpans {
		if err := ctx.Err(); err != nil {
			return stop(spanIndex, 0, err)
		}
		if span.FilePath != "" {
			fileSet[span.FilePath] = true
		}
		// A nil reader requests file-only metadata, not a substitute graph.
		if g == nil || span.FilePath == "" {
			continue
		}
		// Find symbols whose line range overlaps the span.
		fileKey := GraphKey(repoPrefix, span.FilePath, RepoRelativePath)
		nodes, err := lookupFile(span.FilePath)
		if err != nil {
			return stop(spanIndex, 0, err)
		}
		for _, n := range nodes {
			if err := ctx.Err(); err != nil {
				return stop(spanIndex, 0, err)
			}
			if n.Kind == graph.KindFile || isSharedAnnotation(n) || symbolSeen[n.ID] {
				continue
			}
			if span.Overlaps(n.StartLine, n.EndLine) {
				addMatch(spanIndex, n)
				continue
			}
			// An attribute may precede the declaration range. Walk from the
			// owner: a shared annotation index node can live in another file.
			byOwner, ok := annotationSites[fileKey]
			if !ok {
				byOwner = make(map[string][]annotationSite)
				ids := make([]string, 0, len(nodes))
				for _, owner := range nodes {
					if owner.Kind != graph.KindFile && !isSharedAnnotation(owner) && !symbolSeen[owner.ID] {
						ids = append(ids, owner.ID)
					}
				}
				for id, edges := range g.GetOutEdgesByNodeIDs(ids) {
					if err := ctx.Err(); err != nil {
						return stop(spanIndex, 0, err)
					}
					for _, e := range edges {
						if e != nil && e.Kind == graph.EdgeAnnotated && e.FilePath == fileKey {
							end := e.Line
							switch n := e.Meta["annotation_end_line"].(type) {
							case int:
								end = max(end, n)
							case int64:
								end = max(end, int(n))
							case float64:
								end = max(end, int(n))
							}
							byOwner[id] = append(byOwner[id], annotationSite{e.Line, end})
						}
					}
				}
				annotationSites[fileKey] = byOwner
			}
			for _, site := range byOwner[n.ID] {
				if span.Overlaps(site.start, site.end) {
					addMatch(spanIndex, n)
					break
				}
			}
		}
	}

	// A file record reaches ChangedFiles even when it carried no hunk, which
	// is how a delete of an empty file or a 100%-similar rename stays visible.
	// Removing or moving a file affects every symbol the graph still indexes
	// under its old path, and no line range in the diff describes that — so
	// those symbols are taken whole rather than by overlap.
	for fileIndex, fc := range files {
		if err := ctx.Err(); err != nil {
			return stop(len(matchSpans), fileIndex, err)
		}
		if fc.Path != "" {
			fileSet[fc.Path] = true
		}
		if fc.Untracked {
			if g != nil && !fc.SkipGraphJoin && fc.Path != "" {
				nodes, err := lookupFile(fc.Path)
				if err != nil {
					return stop(len(matchSpans), fileIndex, err)
				}
				for _, n := range nodes {
					if err := ctx.Err(); err != nil {
						return stop(len(matchSpans), fileIndex, err)
					}
					addSymbol(n, true)
				}
			}
			continue
		}
		vanished := fc.PreviousPath
		if fc.Kind == FileDeleted {
			vanished = fc.Path
		}
		if vanished == "" {
			continue
		}
		fileSet[vanished] = true
		if g == nil || fc.SkipGraphJoin {
			continue
		}
		nodes, err := lookupFile(vanished)
		if err != nil {
			return stop(len(matchSpans), fileIndex, err)
		}
		for _, n := range nodes {
			if err := ctx.Err(); err != nil {
				return stop(len(matchSpans), fileIndex, err)
			}
			addSymbol(n, false)
		}
	}

	for f := range fileSet {
		result.ChangedFiles = append(result.ChangedFiles, f)
	}
	sort.Strings(result.ChangedFiles)

	if err := ctx.Err(); err != nil {
		// Every file was joined; a caller with a budget keeps the result.
		return result, lookedUpIndexed, nil, err
	}
	return result, lookedUpIndexed, nil, nil
}

func spansFromHunks(hunks []DiffHunk) []MatchSpan {
	spans := make([]MatchSpan, len(hunks))
	for i, h := range hunks {
		spans[i] = MatchSpan{
			FilePath:  h.FilePath,
			StartLine: h.StartLine,
			EndLine:   h.EndLine,
			Deleted:   h.Deleted,
		}
	}
	return spans
}

func joinHunksToSymbolsContext(ctx context.Context, g graph.Reader, repoPrefix string, hunks []DiffHunk, files []FileChange) (*DiffResult, error) {
	res, _, err := MapDiffSpansContext(ctx, g, repoPrefix, spansFromHunks(hunks), hunks, files)
	return res, err
}

// GitDiffArgs builds the `git diff` argv for a scope ("unstaged", "staged",
// "all", "compare") with the given context width. The -c overrides pin the
// diff header prefixes to git's standard a/ b/ form: parseDiffHunks and
// parseDiffLines anchor on "+++ b/", which a developer's diff.mnemonicPrefix
// (c/ w/ headers on worktree-side diffs) or diff.noprefix config would
// otherwise silently zero out — every hunk drops, every diff-driven tool
// reports an empty changeset.
func GitDiffArgs(scope, baseRef string, unified int) []string {
	// --relative scopes output and paths to the directory git runs in (the
	// indexed root, via -C), so a root that is a subfolder of a larger
	// repository sees only its own changes, with root-relative paths. At the
	// repository top level it changes nothing. A colored diff (color.diff) is
	// no text the parsers read.
	return append(gitDiffScopeArgs(scope, baseRef), fmt.Sprintf("--unified=%d", unified), "--relative", "--no-color")
}

// gitDiffScopeArgs is the part of the argv that chooses what is compared,
// without an output format.
func gitDiffScopeArgs(scope, baseRef string) []string {
	args := []string{
		"-c", "diff.mnemonicPrefix=false",
		"-c", "diff.noprefix=false",
		"diff",
	}
	switch scope {
	case "staged":
		args = append(args, "--cached")
	case "all":
		args = append(args, "HEAD")
	case "compare":
		// A hostile base degrades to the documented default rather than
		// reaching argv: the token is baseRef+"...HEAD", so a value
		// starting with "-" is still an option to git, and GitDiffArgs
		// has no error return to surface it through. MapGitDiff rejects
		// it loudly before calling here; this is the backstop for the
		// other callers that build args directly.
		baseRef = gitcmd.SafeRef(baseRef)
		if baseRef == "" {
			baseRef = "main"
		}
		args = append(args, baseRef+"...HEAD")
	default: // unstaged — bare `git diff`
	}
	return args
}

func buildDiffArgs(scope, baseRef string) []string {
	return GitDiffArgs(scope, baseRef, 0)
}

// buildDiffArgsWithContext mirrors buildDiffArgs but emits a context window so
// the new-side line text survives into the hunk body for snippet grounding.
func buildDiffArgsWithContext(scope, baseRef string) []string {
	return GitDiffArgs(scope, baseRef, 3)
}

// HunkLine is a single new-side line carried out of a unified diff: added lines
// (Side "+") and context lines (Side " "), each tagged with its line number in
// the post-change file. Removed lines never appear (they have no new-side line).
type HunkLine struct {
	NewLine int    `json:"new_line"`
	Side    string `json:"side"`
	Text    string `json:"text"`
}

// ParseDiffHunks parses unified git-diff output into per-file changed ranges.
// It is the exported entry point over the same parser MapGitDiff uses and
// returns results identical to the internal parser.
func ParseDiffHunks(output string) []DiffHunk {
	return parseDiffHunks(output)
}

// parseDiffLines walks unified diff output and returns, per new-side file path,
// the added and context lines with their post-change line numbers. Removed
// lines are skipped; the new-side line counter only advances on added/context.
// Keys match DiffHunk.FilePath (cleaned, relative) so a hunk and its lines join.
func parseDiffLines(output string) map[string][]HunkLine {
	return NewSideLinesFromParsed(ParseUnifiedDiff(output))
}

// MapGitDiffWithLines mirrors MapGitDiff but uses a context-bearing diff so it
// can additionally return, per file, the new-side lines (added + context) with
// their post-change line numbers — the substrate snippet grounding anchors on.
// The returned *DiffResult is computed with the same logic as MapGitDiff (only
// the diff's context width differs), so symbol overlap is unaffected.
// repoPrefix anchors the node join exactly as in MapGitDiff.
func MapGitDiffWithLines(g graph.Reader, repoRoot, repoPrefix, scope, baseRef string) (*DiffResult, map[string][]HunkLine, error) {
	if err := gitcmd.ValidateRef(baseRef); err != nil {
		return nil, nil, err
	}
	args := buildDiffArgsWithContext(scope, baseRef)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Run (raw stdout) keeps the trailing newline so the final hunk line is
	// never dropped; gitcmd injects `-C repoRoot` for us.
	output, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, args...)
	if err != nil {
		// See MapGitDiff: an error here means the diff was never observed,
		// which is not the same answer as "the diff was empty".
		return nil, nil, gitDiffFailure(ctx, repoRoot, err)
	}

	parsed := ParseUnifiedDiff(string(output))
	hunks, files := ReportHunksAndChanges(parsed)
	spans := MatchSpansFromParsed(parsed)
	lines := NewSideLinesFromParsed(parsed)
	res, _, err := MapDiffSpansContext(ctx, g, repoPrefix, spans, hunks, files)
	if err != nil {
		return nil, nil, err
	}
	return res, lines, nil
}

// parseDiffHunks returns only the changed line ranges. Callers that need to
// know a file changed at all — including the deletes and renames that carry no
// hunk — want parseDiffFiles instead.
func parseDiffHunks(output string) []DiffHunk {
	hunks, _ := parseDiffFiles(output)
	return hunks
}

// parseDiffFiles walks unified diff output and returns the changed line ranges
// together with a file-level record for every entry in the diff — including
// the entries that carry no hunk at all.
func parseDiffFiles(output string) ([]DiffHunk, []FileChange) {
	return ReportHunksAndChanges(ParseUnifiedDiff(output))
}

// cleanDiffPath normalizes a path lifted out of a diff header. It is the one
// cleaner every diff path goes through — the hunk header, the "+++ b/" file
// header and the file records — so a hunk and its file record always join.
//
// Git spells diff paths with forward slashes on every platform, and so does
// every consumer of DiffHunk.FilePath: a graph key is '/'-spelled (GraphKey
// folds through filepath.ToSlash), and forge review comments and report rows
// are a '/'-separated API. filepath.Clean would therefore be wrong on Windows —
// it hands back "internal\forge\forge.go" and misses every join — so the
// clean is path.Clean over the slash spelling. filepath.ToSlash is the
// identity on POSIX, where a backslash is an ordinary filename byte.
func cleanDiffPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return path.Clean(filepath.ToSlash(p))
}

// parseDiffGitRawPath recovers the raw (uncleaned) path from a same-path
// "diff --git a/P b/P" header so path-safety checks can run before cleanDiffPath.
func parseDiffGitRawPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	// Git quotes paths containing control or non-ASCII bytes; decoding that
	// quoting here would be guesswork, and every quoted entry that matters
	// also carries an explicit header below.
	if !strings.HasPrefix(rest, "a/") || strings.Contains(rest, `"`) {
		return ""
	}
	// len("a/") + len(P) + len(" ") + len("b/") + len(P)
	pathLen := (len(rest) - 5) / 2
	if pathLen <= 0 || len(rest) != 2*pathLen+5 {
		return ""
	}
	old, next := rest[2:2+pathLen], rest[2+pathLen:]
	if !strings.HasPrefix(next, " b/") || next[3:] != old {
		return ""
	}
	return old
}

// parseDiffGitPaths recovers the cleaned path from a "diff --git a/P b/P" header.
func parseDiffGitPaths(line string) string {
	return cleanDiffPath(parseDiffGitRawPath(line))
}
