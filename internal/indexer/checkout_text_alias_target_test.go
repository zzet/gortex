//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/search/trigram"
)

func TestCheckoutSearcherRefreshesUnchangedAliasAfterTargetCommit(t *testing.T) {
	const alias = "alias.go"
	const target = "helper.go"
	const oldMarker = "old-alias-copper"
	const newMarker = "new-target-zephyr"
	tree := builderTreeA()
	targetBody := tree[target]
	tree[target] = targetBody + "\n// " + oldMarker + "\n"
	f := newCoordinatorFixtureWithSetup(t, tree, func(t testing.TB, root string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(root, alias)); err != nil {
			t.Fatalf("link the in-checkout alias: %v", err)
		}
		// Git for Windows defaults core.symlinks to false when no system
		// config is read, and then checks the link out in the linked worktree
		// as a plain file holding the target name. Linked worktrees share the
		// repository config, so one setting covers both checkouts.
		builderGit(t, root, "config", "core.symlinks", "true")
	}, builderIndex)

	// Establish the fixture's committed link and both materializations before
	// asking the checkout searcher to admit or refresh the alias.
	failAliasFixture := func(format string, args ...any) {
		t.Helper()
		config := builderGit(t, f.primary, "config", "--local", "--default", "(unset)", "--get", "core.symlinks")
		t.Fatalf(format+"; repo-local core.symlinks=%q", append(args, config)...)
	}
	treeEntry := builderGit(t, f.primary, "ls-tree", "HEAD", "--", alias)
	fields := strings.Fields(treeEntry)
	if len(fields) != 4 || fields[0] != "120000" || fields[1] != "blob" || fields[3] != alias {
		failAliasFixture("initial committed alias must be a Git symlink: entry=%q", treeEntry)
	}
	blob := "HEAD:" + alias
	if size, content := builderGit(t, f.primary, "cat-file", "-s", blob), builderGit(t, f.primary, "cat-file", "blob", blob); size != strconv.Itoa(len(target)) || content != target {
		failAliasFixture("initial committed alias must encode %q: bytes=%s content=%q", target, size, content)
	}
	for _, checkout := range []struct{ name, root string }{{"primary", f.primary}, {"linked", f.worktree}} {
		if link, err := os.Readlink(filepath.Join(checkout.root, alias)); err != nil || link != target {
			failAliasFixture("%s checkout must materialize the Git symlink to %q: link=%q err=%v", checkout.name, target, link, err)
		}
	}

	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	ctx := t.Context()
	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	wantPaths := []string{alias, target}
	grep := func(query string) []trigram.Match {
		t.Helper()
		got, served, err := lifecycle.GrepCheckout(ctx, CheckoutTextQuery{CheckoutID: f.checkoutID, Query: query})
		if err != nil || !served {
			t.Fatalf("checkout search for %q: served=%v err=%v", query, served, err)
		}
		return got
	}

	commitA := builderGit(t, f.worktree, "rev-parse", "HEAD")
	worktreeWrite(t, f.worktree, "island.go", tree["island.go"]+"\n// keep the route dirty\n")
	coordinatorReconcile(t, c)
	before := f.route()
	if before.CommitGenerationID <= 0 || before.DirtyGenerationID <= 0 {
		t.Fatalf("initial route needs committed and dirty layers: %+v", before)
	}
	if got := grepPaths(grep(oldMarker)); !slices.Equal(got, wantPaths) {
		t.Fatalf("the warmed checkout must admit its in-root alias: got %v, want %v", got, wantPaths)
	}

	worktreeWrite(t, f.worktree, target, targetBody+"\n// "+newMarker+"\n")
	builderGit(t, f.worktree, "add", "--", target)
	builderGit(t, f.worktree, "commit", "-m", "change only the alias target")
	if changed := builderGit(t, f.worktree, "diff", "--name-only", commitA, "HEAD"); changed != target {
		t.Fatalf("the committed change must affect only %s, got %q", target, changed)
	}
	if link, err := os.Readlink(filepath.Join(f.worktree, alias)); err != nil || link != target {
		t.Fatalf("the working-copy alias must still name its in-root target: link=%q err=%v", link, err)
	}
	coordinatorReconcile(t, c)
	after := f.route()
	if after.CommitGenerationID <= 0 || after.DirtyGenerationID <= 0 || after.CommitGenerationID == before.CommitGenerationID {
		t.Fatalf("expected a real commit route flip with a dirty layer, previous=%+v next=%+v", before, after)
	}
	row, found, err := f.catalog.GetViewGeneration(ctx, after.CommitGenerationID)
	if treeB := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}"); err != nil || !found || row.TreeOID != treeB {
		t.Fatalf("the second route must serve the new tree: want=%s got=%s found=%v err=%v", treeB, row.TreeOID, found, err)
	}

	got := grep(newMarker)
	stats := c.textSearchStats()
	c.textMu.Lock()
	paths := c.textState.corpus.paths()
	c.textMu.Unlock()
	fresh := trigram.Build(f.worktree, paths).Grep(newMarker, 0)
	clean := textCleanSearcher(t, f, "alias-target").Grep(newMarker, 0)
	if !slices.Equal(grepPaths(fresh), wantPaths) || !slices.Equal(fresh, clean) {
		t.Fatalf("the independent and composed fresh corpora must agree on both files: fresh=%v clean=%v", fresh, clean)
	}
	if !slices.Equal(got, fresh) {
		t.Errorf("the routed search lost the alias after its target changed: got=%v want=%v stats=%+v", got, fresh, stats)
	}
	if got := grep(oldMarker); len(got) != 0 {
		t.Errorf("old target content matched after the commit moved: %v", got)
	}
	t.Logf("commit move search accounting: %+v", stats)
}
