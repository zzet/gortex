package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// linkFamily is a real repository whose family is in the catalog with a
// primary graph, reconciled through the real readers.
type linkFamily struct {
	t       *testing.T
	root    string
	repo    string
	catalog *store_sqlite.Catalog
	hooks   *recordingHooks
	rec     *Reconciler
	now     time.Time
}

func newLinkFamily(t *testing.T, opts ...Option) *linkFamily {
	t.Helper()
	f := &linkFamily{t: t, root: tempRoot(t), hooks: &recordingHooks{}, now: time.Unix(1_000_000, 0)}
	f.repo = filepath.Join(f.root, "repo")
	runGit(t, "", "init", "-q", "-b", "main", "--", f.repo)
	runGit(t, f.repo, "commit", "-q", "--allow-empty", "-m", "seed")
	store, err := store_sqlite.Open(filepath.Join(f.root, "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.catalog = store.Catalog()
	inv, err := gitstate.Inventory(context.Background(), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.catalog.UpsertRepositoryFamily(context.Background(), store_sqlite.RepositoryFamily{
		FamilyID: "fam", CommonDirIdentity: inv.CommonDir, State: "family_ready",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.catalog.UpsertDedicatedGraph(context.Background(), store_sqlite.DedicatedGraph{
		GraphID: "graph", RepoPrefix: "repo", FamilyID: "fam", IsPrimaryBase: true, State: "graph_ready",
	}); err != nil {
		t.Fatal(err)
	}
	opts = append([]Option{WithClock(func() time.Time { return f.now })}, opts...)
	if f.rec, err = New(f.catalog, f.hooks, Default(), opts...); err != nil {
		t.Fatal(err)
	}
	return f
}

// folder creates a directory that has nothing to do with the repository.
func (f *linkFamily) folder(name string) string {
	f.t.Helper()
	dir := filepath.Join(f.root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// entry writes a worktree entry by hand that records gitdir as its folder, with
// forward slashes on Windows too, as Git writes it.
func (f *linkFamily) entry(name, gitdir string) {
	f.t.Helper()
	admin := filepath.Join(f.repo, ".git", "worktrees", name)
	if err := os.MkdirAll(admin, 0o755); err != nil {
		f.t.Fatal(err)
	}
	// Git calls an unlocked entry without a .git file prunable.
	for file, content := range map[string]string{
		"gitdir": filepath.ToSlash(gitdir) + "\n", "commondir": "../..\n", "HEAD": "ref: refs/heads/main\n", "locked": "\n",
	} {
		if err := os.WriteFile(filepath.Join(admin, file), []byte(content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *linkFamily) reconcile(name string) CheckoutReport {
	f.t.Helper()
	report, err := f.rec.ReconcileFamily(context.Background(), "fam", f.repo)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range report.Checkouts {
		if entry.AdminName == name {
			return entry
		}
	}
	f.t.Fatalf("no entry %q in %+v", name, report.Checkouts)
	return CheckoutReport{}
}

func (f *linkFamily) stored(name string) (store_sqlite.Checkout, bool) {
	f.t.Helper()
	rows, err := f.catalog.ListCheckouts(context.Background(), "fam")
	if err != nil {
		f.t.Fatal(err)
	}
	for _, row := range rows {
		if row.AdminName == name {
			return row, true
		}
	}
	return store_sqlite.Checkout{}, false
}

func TestObserveNewNeedsTheFolderToNameItsEntry(t *testing.T) {
	f := newLinkFamily(t)
	target := f.folder("target")
	f.entry("absolute", filepath.Join(target, ".git"))
	f.entry("relative", "../../../../relative-target/.git")
	f.folder("relative-target")
	for _, name := range []string{"absolute", "relative"} {
		got := f.reconcile(name)
		if got.Durable || got.CheckoutID != "" || got.Action != ActionObserved {
			t.Fatalf("%s was registered: %+v", name, got)
		}
		if !strings.Contains(got.Detail, "has no .git file") {
			t.Fatalf("%s detail = %q", name, got.Detail)
		}
		if row, ok := f.stored(name); ok {
			t.Fatalf("%s is in the catalog: %+v", name, row)
		}
	}
}

func TestObserveNewKeepsGitWorktrees(t *testing.T) {
	f := newLinkFamily(t)
	hidden := filepath.Join(f.folder("home/.agent/worktrees"), "hidden")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "hidden", "--", hidden)
	alias := filepath.Join(f.root, "alias")
	if err := os.Symlink(f.folder("real"), alias); err == nil {
		runGit(t, f.repo, "worktree", "add", "-q", "-b", "aliased", "--", filepath.Join(alias, "aliased"))
		if got := f.reconcile("aliased"); got.Action != ActionIdentityAllocated {
			t.Fatalf("aliased = %+v", got)
		}
	}
	first := f.reconcile("hidden")
	if row, ok := f.stored("hidden"); !ok || row.State != store_sqlite.CheckoutStateReady {
		t.Fatalf("hidden = %+v", row)
	}
	moved := filepath.Join(f.root, "moved")
	runGit(t, f.repo, "worktree", "move", hidden, moved)
	got := f.reconcile("hidden")
	row, _ := f.stored("hidden")
	if got.Action != ActionReadyConfirmed || !samePathText(row.RootPath, moved) || first.CheckoutID != "" && row.CheckoutID != first.CheckoutID {
		t.Fatalf("moved = %+v, row %+v", got, row)
	}
}

func samePathText(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// storeOlderRow puts a checkout into the catalog as a version without the
// folder check left it.
func (f *linkFamily) storeOlderRow(name, root string) {
	f.t.Helper()
	if err := f.catalog.UpsertCheckout(context.Background(), store_sqlite.Checkout{
		CheckoutID: "co-" + name, Incarnation: "inc", FamilyID: "fam", RootPath: root,
		GitDir: filepath.Join(f.repo, ".git", "worktrees", name), AdminName: name,
		State:       store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func TestStoredCheckoutOfAnotherFolderIsRetired(t *testing.T) {
	f := newLinkFamily(t)
	target := f.folder("target")
	f.entry("x", filepath.Join(target, ".git"))
	f.storeOlderRow("x", target)

	got := f.reconcile("x")
	if got.Action != ActionAvailabilityGraceStarted || got.State != store_sqlite.CheckoutStateAvailabilityGrace {
		t.Fatalf("stored checkout = %+v", got)
	}
	if row, _ := f.stored("x"); !strings.Contains(row.LastError, "has no .git file") {
		t.Fatalf("last_error = %q", row.LastError)
	}
	f.now = f.now.Add(time.Hour)
	if got = f.reconcile("x"); got.Action != ActionForgotten {
		t.Fatalf("after the grace = %+v", got)
	}
	if row, ok := f.stored("x"); ok {
		t.Fatalf("the row is still stored: %+v", row)
	}
}

func TestUnreadableGitFileLeavesTheCheckoutAlone(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file the process cannot read")
	}
	f := newLinkFamily(t)
	worktree := filepath.Join(f.root, "wt")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "wt", "--", worktree)
	f.reconcile("wt")
	before, _ := f.stored("wt")
	marker := filepath.Join(worktree, ".git")
	if err := os.Chmod(marker, 0); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.now = f.now.Add(time.Hour)
		if got := f.reconcile("wt"); got.Action != ActionInventoryUnknown || got.RetryAt == 0 {
			t.Fatalf("unreadable = %+v", got)
		}
	}
	if err := os.Chmod(marker, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := f.reconcile("wt"); got.Action != ActionReadyConfirmed {
		t.Fatalf("readable again = %+v", got)
	}
	after, _ := f.stored("wt")
	if after.CheckoutID != before.CheckoutID || after.Incarnation != before.Incarnation || after.LastError != "" {
		t.Fatalf("row changed: %+v, was %+v", after, before)
	}
	if n := f.hooks.countPrefix("purge:"); n != 0 {
		t.Fatalf("layers purged %d times", n)
	}
}

func TestBroadWorktreeFolderIsRefused(t *testing.T) {
	var broad string
	f := newLinkFamily(t, WithRootRefusal(func(root string) string {
		if broad != "" && samePathText(root, broad) {
			return "it is the home directory"
		}
		return ""
	}))
	broad = filepath.Join(f.root, "home")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "home", "--", broad)
	got := f.reconcile("home")
	if got.Durable || !strings.Contains(got.Detail, "it is the home directory") {
		t.Fatalf("broad folder = %+v", got)
	}
}

// An entry with the reserved name of the main checkout neither replaces the
// main checkout nor becomes one.
func TestEntryNamedLikeTheMainCheckout(t *testing.T) {
	f := newLinkFamily(t)
	f.reconcile(gitstate.MainAdminName)
	target := f.folder("target")
	f.entry(gitstate.MainAdminName, filepath.Join(target, ".git"))
	f.reconcile(gitstate.MainAdminName)
	if row, ok := f.stored(gitstate.MainAdminName); !ok || !samePathText(row.RootPath, f.repo) {
		t.Fatalf("main checkout = %+v", row)
	}
}
