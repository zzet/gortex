package source

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/gitcmd"
)

// submoduleFixture is a superproject with a submodule lib/sub, which itself
// pins a nested submodule deps/leaf, all initialized in the checkout.
type submoduleFixture struct {
	t       *testing.T
	tmp     string
	super   string
	sub     string
	leaf    string
	subName string
}

func (f *submoduleFixture) git(dir string, args ...string) string {
	f.t.Helper()
	full := append([]string{"-c", "protocol.file.allow=always", "-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *submoduleFixture) write(p, body string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *submoduleFixture) commitAll(dir, msg string) {
	f.t.Helper()
	f.git(dir, "add", "-A")
	f.git(dir, "commit", "-qm", msg)
}

func (f *submoduleFixture) tree(dir string) string {
	f.t.Helper()
	return f.git(dir, "rev-parse", "HEAD^{tree}")
}

// newSubmoduleFixture builds the fixture. The submodule is added under the
// name "renamed" so the .gitmodules name differs from its path.
func newSubmoduleFixture(t *testing.T) *submoduleFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	f := &submoduleFixture{t: t, tmp: t.TempDir(), subName: "renamed"}
	f.leaf = filepath.Join(f.tmp, "leaf")
	f.write(filepath.Join(f.leaf, "leaf.go"), "package leaf\n\nfunc Leaf() {}\n")
	f.git(f.tmp, "init", "-q", f.leaf)
	f.commitAll(f.leaf, "leaf")

	f.sub = filepath.Join(f.tmp, "sub")
	f.write(filepath.Join(f.sub, "sub.go"), "package sub\n\nfunc SubmoduleOnlySymbol() {}\n")
	f.git(f.tmp, "init", "-q", f.sub)
	f.commitAll(f.sub, "sub")
	f.git(f.sub, "submodule", "add", "-q", f.leaf, "deps/leaf")
	f.commitAll(f.sub, "sub: nest leaf")

	f.super = filepath.Join(f.tmp, "super")
	f.write(filepath.Join(f.super, "main.go"), "package main\n\nfunc main() {}\n")
	f.git(f.tmp, "init", "-q", f.super)
	f.commitAll(f.super, "super")
	f.git(f.super, "submodule", "add", "-q", "--name", f.subName, f.sub, "lib/sub")
	f.git(f.super, "submodule", "update", "-q", "--init", "--recursive")
	f.commitAll(f.super, "add submodule")
	if status := f.git(f.super, "status", "--porcelain", "--ignore-submodules=none"); status != "" {
		t.Fatalf("fixture checkout is not clean:\n%s", status)
	}
	return f
}

func walkContentPaths(t *testing.T, src ContentSource) []string {
	t.Helper()
	var paths []string
	if err := src.Walk(context.Background(), func(m FileMeta) error {
		// .gitmodules is superproject content in both; a submodule's .git
		// gitfile is git metadata the indexer's admission drops anyway.
		if filepath.Base(m.Path) != ".gitmodules" && filepath.Base(m.Path) != ".git" {
			paths = append(paths, m.Path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return paths
}

// For a clean checkout, the committed snapshot with submodules mounted holds
// exactly the files a working-tree index sees — including nested submodules.
// Without the option the historical blob-only namespace is unchanged.
func TestGitTreeSourceMountsSubmodulesLikeTheCheckout(t *testing.T) {
	f := newSubmoduleFixture(t)
	ctx := context.Background()

	fsSrc, err := NewFilesystemSource(f.super)
	if err != nil {
		t.Fatal(err)
	}
	defer fsSrc.Close()
	working := walkContentPaths(t, fsSrc)

	mounted, err := NewGitTreeSource(ctx, f.super, f.tree(f.super), WithSubmodules(f.super))
	if err != nil {
		t.Fatal(err)
	}
	defer mounted.Close()
	if got := walkContentPaths(t, mounted); !slices.Equal(got, working) {
		t.Fatalf("mounted committed snapshot differs from the clean checkout:\n working   %v\n committed %v", working, got)
	}
	if want := []string{"lib/sub/deps/leaf/leaf.go", "lib/sub/sub.go", "main.go"}; !slices.Equal(working, want) {
		t.Fatalf("fixture working tree = %v, want %v", working, want)
	}
	if missing := mounted.MissingSubtrees(); len(missing) != 0 {
		t.Fatalf("missing subtrees = %+v, want none", missing)
	}
	if got := len(mounted.MountedSubtrees()); got != 2 {
		t.Fatalf("mounted subtrees = %d, want 2 (lib/sub and its nested deps/leaf)", got)
	}
	if !strings.HasPrefix(mounted.Identity(), "git+submodules:") {
		t.Errorf("identity %q does not mark the mounted namespace", mounted.Identity())
	}

	// Content is read out of the submodule repositories, not the checkout.
	for p, want := range map[string]string{
		"lib/sub/sub.go":            "SubmoduleOnlySymbol",
		"lib/sub/deps/leaf/leaf.go": "func Leaf()",
	} {
		rc, meta, err := mounted.Open(p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !strings.Contains(string(data), want) || meta.Path != p {
			t.Errorf("Open(%s) = %q (meta path %q), want content containing %q", p, data, meta.Path, want)
		}
		data, _, err = ReadRegularFile(ctx, mounted, p, 1<<20)
		if err != nil || !strings.Contains(string(data), want) {
			t.Errorf("ReadRegularFile(%s) = %q, %v", p, data, err)
		}
	}
	// The gitlink itself is a directory of the mounted namespace.
	if _, _, err := ReadRegularFile(ctx, mounted, "lib/sub", 1<<20); !errors.Is(err, ErrNotRegularFile) {
		t.Errorf("ReadRegularFile(lib/sub) err = %v, want ErrNotRegularFile", err)
	}
	if _, _, err := ReadRegularFile(ctx, mounted, "lib/sub/absent.go", 1<<20); !errors.Is(err, ErrNotInSource) {
		t.Errorf("ReadRegularFile(lib/sub/absent.go) err = %v, want ErrNotInSource", err)
	}

	plain, err := NewGitTreeSource(ctx, f.super, f.tree(f.super))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if got := walkContentPaths(t, plain); !slices.Equal(got, []string{"main.go"}) {
		t.Errorf("default namespace = %v, want only the superproject's blobs", got)
	}
	if plain.MissingSubtrees() != nil {
		t.Errorf("a source without submodules claims missing subtrees")
	}

	listing, err := ListTree(ctx, f.super, f.tree(f.super), WithSubmodules(f.super))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".gitmodules", "lib/sub/.gitmodules", "lib/sub/deps/leaf/leaf.go", "lib/sub/sub.go", "main.go"}; !slices.Equal(listing.Paths, want) {
		t.Errorf("ListTree = %v, want %v", listing.Paths, want)
	}
}

// A linked worktree that checked its submodule out at a commit only its own
// submodule repository holds is served from that repository.
func TestGitTreeSourceMountsWorktreeOnlySubmoduleCommit(t *testing.T) {
	f := newSubmoduleFixture(t)
	ctx := context.Background()
	wt := filepath.Join(f.tmp, "wt")
	f.git(f.super, "worktree", "add", "-q", wt, "-b", "dev")
	f.git(wt, "submodule", "update", "-q", "--init")
	// Commit inside the worktree's submodule only; the main checkout's
	// submodule repository never sees this commit.
	sub := filepath.Join(wt, "lib", "sub")
	f.write(filepath.Join(sub, "only_dev.go"), "package sub\n\nfunc OnlyInDev() {}\n")
	f.git(sub, "checkout", "-q", "-b", "dev-work")
	f.commitAll(sub, "dev only")
	f.commitAll(wt, "bump submodule on dev")
	devCommit := f.git(sub, "rev-parse", "HEAD")
	if err := exec.Command("git", "-C", filepath.Join(f.super, ".git", "modules", f.subName), "cat-file", "-e", devCommit).Run(); err == nil {
		t.Fatal("fixture: the main submodule repository already holds the dev commit")
	}

	src, err := NewGitTreeSource(ctx, wt, f.tree(wt), WithSubmodules(wt))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if missing := src.MissingSubtrees(); len(missing) != 0 {
		t.Fatalf("missing = %+v", missing)
	}
	if _, err := src.Stat("lib/sub/only_dev.go"); err != nil {
		t.Fatalf("worktree-only submodule file not served: %v", err)
	}

	// Without the worktree's checkout to point at its own submodule
	// repository, the commit is still found through the common directory's
	// per-worktree modules.
	noCheckout, err := NewGitTreeSource(ctx, f.super, f.tree(wt), WithSubmodules(""))
	if err != nil {
		t.Fatal(err)
	}
	defer noCheckout.Close()
	if _, err := noCheckout.Stat("lib/sub/only_dev.go"); err != nil {
		t.Fatalf("worktree-only commit not found via worktrees/*/modules: %v (missing %+v)", err, noCheckout.MissingSubtrees())
	}
}

// A submodule nothing local can serve is reported, never silently dropped
// and never served as empty.
func TestGitTreeSourceReportsUnavailableSubmodule(t *testing.T) {
	f := newSubmoduleFixture(t)
	ctx := context.Background()
	clone := filepath.Join(f.tmp, "clone")
	f.git(f.tmp, "clone", "-q", f.super, clone) // submodules not initialized

	src, err := NewGitTreeSource(ctx, clone, f.tree(clone), WithSubmodules(clone))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	missing := src.MissingSubtrees()
	if len(missing) != 1 || missing[0].Path != "lib/sub" || missing[0].Commit == "" || missing[0].Reason == "" {
		t.Fatalf("missing = %+v, want lib/sub with a commit and a reason", missing)
	}
	if got := walkContentPaths(t, src); !slices.Equal(got, []string{"main.go"}) {
		t.Errorf("namespace = %v", got)
	}
	// The unresolved gitlink keeps its opaque, non-directory status.
	if _, _, err := ReadRegularFile(ctx, src, "lib/sub/sub.go", 1<<20); !errors.Is(err, ErrNotRegularFile) {
		t.Errorf("read below an unresolved gitlink: err = %v, want ErrNotRegularFile", err)
	}
	if got := MissingSubtreesOf(src); len(got) != 1 {
		t.Errorf("MissingSubtreesOf = %+v", got)
	}
}

func renderTreeChanges(changes []TreeChange) string {
	var parts []string
	for _, c := range changes {
		kind := "M"
		switch {
		case !c.InBase():
			kind = "A"
		case !c.InTarget():
			kind = "D"
		}
		parts = append(parts, kind+" "+c.Path)
	}
	return strings.Join(parts, ", ")
}

// DiffTrees expands submodule changes into the files they change, and keeps
// the historical gitlink-blind answer without the option.
func TestDiffTreesExpandsSubmodules(t *testing.T) {
	f := newSubmoduleFixture(t)
	ctx := context.Background()
	sub := filepath.Join(f.super, "lib", "sub")
	t0 := f.tree(f.super)

	// Bump the submodule: modify one file, add one, and bump the nested leaf.
	f.write(filepath.Join(sub, "sub.go"), "package sub\n\nfunc SubmoduleOnlySymbol() int { return 1 }\n")
	f.write(filepath.Join(sub, "extra.go"), "package sub\n")
	leaf := filepath.Join(sub, "deps", "leaf")
	f.write(filepath.Join(leaf, "leaf2.go"), "package leaf\n")
	f.commitAll(leaf, "leaf 2")
	f.commitAll(sub, "sub 2")
	f.commitAll(f.super, "bump")
	t1 := f.tree(f.super)

	changes, err := DiffTrees(ctx, f.super, t0, t1, WithSubmodules(f.super))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := renderTreeChanges(changes), "A lib/sub/deps/leaf/leaf2.go, A lib/sub/extra.go, M lib/sub/sub.go"; got != want {
		t.Errorf("bump = %q, want %q", got, want)
	}
	if changes, _ := DiffTrees(ctx, f.super, t0, t1); len(changes) != 0 {
		t.Errorf("without submodules a bump must change nothing, got %q", renderTreeChanges(changes))
	}

	// Remove the submodule and put a file where it was.
	f.git(f.super, "rm", "-q", "lib/sub")
	f.write(filepath.Join(f.super, "lib", "sub"), "now a file\n")
	f.commitAll(f.super, "replace submodule by a file")
	t2 := f.tree(f.super)
	changes, err = DiffTrees(ctx, f.super, t1, t2, WithSubmodules(f.super))
	if err != nil {
		t.Fatal(err)
	}
	want := "M .gitmodules, A lib/sub, D lib/sub/.gitmodules, D lib/sub/deps/leaf/leaf.go, D lib/sub/deps/leaf/leaf2.go, D lib/sub/extra.go, D lib/sub/sub.go"
	if got := renderTreeChanges(changes); got != want {
		t.Errorf("submodule replaced by file = %q, want %q", got, want)
	}
	// And back: the reverse diff adds every submodule file and deletes the file.
	changes, err = DiffTrees(ctx, f.super, t2, t1, WithSubmodules(f.super))
	if err != nil {
		t.Fatal(err)
	}
	want = "M .gitmodules, D lib/sub, A lib/sub/.gitmodules, A lib/sub/deps/leaf/leaf.go, A lib/sub/deps/leaf/leaf2.go, A lib/sub/extra.go, A lib/sub/sub.go"
	if got := renderTreeChanges(changes); got != want {
		t.Errorf("file replaced by submodule = %q, want %q", got, want)
	}
	if changes, _ := DiffTrees(ctx, f.super, t2, t1); renderTreeChanges(changes) != "M .gitmodules, D lib/sub" {
		t.Errorf("without submodules = %q", renderTreeChanges(changes))
	}
	for _, c := range changes {
		if c.InTarget() && c.NewMode == "" || c.InBase() && c.OldMode == "" {
			t.Errorf("change %+v carries an oid without a mode", c)
		}
	}
}

func TestValidSubmoduleName(t *testing.T) {
	for name, want := range map[string]bool{
		"lib/sub": true, "renamed": true, "a..b": true,
		"": false, "../escape": false, "a/../../b": false, "/abs": false, `a\..\b`: false,
	} {
		if got := validSubmoduleName(name); got != want {
			t.Errorf("validSubmoduleName(%q) = %v, want %v", name, got, want)
		}
	}
}

// Weighing base candidates runs one comparison each, so a comparison that meets
// no gitlink must cost one git process: no revision or directory probes, even
// in a repository that has submodules.
func TestDiffTreesWithoutGitlinkChangeRunsOneGitProcess(t *testing.T) {
	f := newSubmoduleFixture(t)
	t0 := f.tree(f.super)
	f.write(filepath.Join(f.super, "main.go"), "package main\n\nfunc main() { println() }\n")
	f.commitAll(f.super, "ordinary edit")
	t1 := f.tree(f.super)

	var spawns atomic.Int64
	ctx := gitcmd.WithSpawnCounter(context.Background(), &spawns)
	diff, err := DiffTreesDetailed(ctx, f.super, t0, t1, WithSubmodules(f.super))
	if err != nil {
		t.Fatal(err)
	}
	if got := renderTreeChanges(diff.Changes); got != "M main.go" {
		t.Fatalf("changes = %q, want M main.go", got)
	}
	if got := spawns.Load(); got != 1 {
		t.Errorf("the comparison started %d git processes, want 1", got)
	}
}

// Handing the ids to git unresolved must not lose the distinction between a
// tree that is missing locally and any other failure.
func TestDiffTreesReportsMissingTree(t *testing.T) {
	f := newSubmoduleFixture(t)
	absent := strings.Repeat("1", 40)
	for _, pair := range [][2]string{{absent, f.tree(f.super)}, {f.tree(f.super), absent}} {
		if _, err := DiffTreesDetailed(context.Background(), f.super, pair[0], pair[1], WithSubmodules(f.super)); !errors.Is(err, ErrObjectMissing) {
			t.Errorf("diff %v: err = %v, want ErrObjectMissing", pair, err)
		}
	}
	if _, err := DiffTreesDetailed(context.Background(), f.super, "HEAD", "--output=x"); err == nil {
		t.Error("a revision that is not an object id was accepted")
	}
}
