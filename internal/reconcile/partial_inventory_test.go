package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A partial inventory lists every record but annotates one. Fed to a
// whole-family pass, the others would read as removed; the pass must refuse
// before it moves LastSeen, any clock, or any path evidence.
func TestReconcileFamilyRefusesPartialInventoryWithoutChanges(t *testing.T) {
	clock := &steppedClock{now: time.Unix(1900000000, 0)}
	f := newFixture(t, Default(), WithClock(clock.Now))
	f.seedPrimaryGraph("graph-primary")
	f.seedCheckout("present", "inc-present", "present", store_sqlite.CheckoutModeAutomatic)
	f.seedCheckout("unreachable", "inc-unreachable", "unreachable", store_sqlite.CheckoutModeAutomatic)
	f.seedCheckout("graced", "inc-graced", "graced", store_sqlite.CheckoutModeAutomatic)
	f.git.setRecords(mainWorktreeRecord("/repo"), presentRecord("present", "/repo/present"),
		presentRecord("unreachable", "/repo/unreachable"), presentRecord("graced", "/repo/graced"))
	for _, root := range []string{"/repo/present", "/repo/unreachable", "/repo/graced"} {
		f.git.samples[root] = gitSampleExisting(volumeA)
	}
	f.reconcile()
	// Start one availability clock and one removal clock, so a refused pass
	// has clocks it could wrongly advance as well as start.
	f.git.samples["/repo/unreachable"] = gitSampleAbsent(volumeA)
	f.git.setRecords(mainWorktreeRecord("/repo"), presentRecord("present", "/repo/present"), presentRecord("unreachable", "/repo/unreachable"))
	f.reconcile()

	rowsBefore := f.checkouts()
	evidenceBefore := map[string]store_sqlite.CheckoutPathEvidence{}
	for _, row := range rowsBefore {
		evidence, _, err := f.catalog.GetCheckoutPathEvidence(t.Context(), row.CheckoutID)
		if err != nil {
			t.Fatal(err)
		}
		evidenceBefore[row.CheckoutID] = evidence
	}
	journalBefore := f.journal()

	// The partial inventory annotates only "present": the others have no admin
	// name and an unknown root, exactly what InventorySelected returns.
	partial := func(context.Context, string) (*gitstate.FamilyInventory, error) {
		records := []gitstate.WorktreeRecord{mainWorktreeRecord("/repo"), presentRecord("present", "/repo/present"),
			{Path: "/repo/unreachable"}, {Path: "/repo/graced"}}
		return &gitstate.FamilyInventory{CommonDir: testCommonDir, GitDir: testCommonDir + "/worktrees/present", Records: records, Partial: true, Selected: 1}, nil
	}
	WithInventory(partial)(f.rec)
	// Far past both graces: a pass that read the partial inventory would
	// expire the clocks it started, or start new ones.
	clock.advance(48 * time.Hour)
	for _, probes := range [][]string{{"/repo/present"}, {"/repo/present", "/repo"}} {
		report, err := f.rec.ReconcileFamilyCandidates(t.Context(), f.familyID, probes...)
		if !errors.Is(err, gitstate.ErrPartialInventory) {
			t.Fatalf("partial inventory was not refused: report=%+v err=%v", report, err)
		}
		if len(report.Checkouts) != 0 {
			t.Fatalf("refused pass still reported checkouts: %+v", report.Checkouts)
		}
	}
	rowsAfter := f.checkouts()
	if !slices.Equal(rowsBefore, rowsAfter) {
		t.Fatalf("refused pass changed checkout rows:\nbefore=%+v\nafter=%+v", rowsBefore, rowsAfter)
	}
	for _, row := range rowsAfter {
		evidence, _, err := f.catalog.GetCheckoutPathEvidence(t.Context(), row.CheckoutID)
		if err != nil {
			t.Fatal(err)
		}
		if evidence != evidenceBefore[row.CheckoutID] {
			t.Fatalf("refused pass changed path evidence of %s: before=%+v after=%+v", row.CheckoutID, evidenceBefore[row.CheckoutID], evidence)
		}
	}
	if journal := f.journal(); len(journal) != len(journalBefore) {
		t.Fatalf("refused pass journalled cleanup: before=%d after=%d", len(journalBefore), len(journal))
	}

	// The same rows are still reconciled by a whole-family inventory.
	WithInventory(f.git.inventory)(f.rec)
	if _, err := f.rec.ReconcileFamily(t.Context(), f.familyID, "/repo"); err != nil {
		t.Fatalf("whole-family pass after a refused partial one: %v", err)
	}
}

// A partial inventory may stand only for its own selected record.
func TestObserveCheckoutAcceptsPartialInventoryOnlyForItsSelectedRecord(t *testing.T) {
	f := newFixture(t, Default())
	f.seedPrimaryGraph("graph-primary")
	f.git.samples["/repo/selected"] = gitSampleExisting(volumeA)
	f.git.samples["/repo/other"] = gitSampleExisting(volumeA)
	f.git.heads["/repo/selected"] = gitstate.HEADState{Ref: "refs/heads/selected", CommitOID: strings.Repeat("a", 40), TreeOID: strings.Repeat("b", 40)}
	partial := &gitstate.FamilyInventory{CommonDir: testCommonDir, GitDir: testCommonDir + "/worktrees/selected", Partial: true, Selected: 1,
		Records: []gitstate.WorktreeRecord{mainWorktreeRecord("/repo"), presentRecord("selected", "/repo/selected"), {Path: "/repo/other"}}}
	if _, err := f.rec.ObserveCheckout(t.Context(), f.familyID, "/repo/other", partial); !errors.Is(err, gitstate.ErrPartialInventory) {
		t.Fatalf("partial inventory stood for an unannotated record: %v", err)
	}
	entry, err := f.rec.ObserveCheckout(t.Context(), f.familyID, "/repo/selected", partial)
	if err != nil || !entry.Durable || entry.Action != ActionIdentityAllocated {
		t.Fatalf("selected record: %+v %v", entry, err)
	}
	if rows := f.checkouts(); len(rows) != 1 || rows[0].AdminName != "selected" {
		t.Fatalf("partial observation touched other checkouts: %+v", rows)
	}
}

// With a commit landing between the listing and the allocation, the row's
// commit and tree still name one commit: both come from the listing.
func TestObserveCheckoutPairsListedCommitWithItsTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	for _, key := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		t.Setenv(key, os.DevNull)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "reconcile test")
	t.Setenv("GIT_AUTHOR_EMAIL", "reconcile@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "reconcile test")
	t.Setenv("GIT_COMMITTER_EMAIL", "reconcile@example.invalid")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(cwd string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", cwd}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	primary := filepath.Join(dir, "primary")
	if err := os.Mkdir(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	run(primary, "init", "-q", "-b", "main")
	run(primary, "commit", "-q", "--allow-empty", "-m", "seed")
	commonDir := filepath.Join(primary, ".git")

	f := newFixture(t, Default())
	f.seedPrimaryGraph("graph-primary")
	if err := f.catalog.UpsertRepositoryFamily(t.Context(), store_sqlite.RepositoryFamily{FamilyID: f.familyID, CommonDirIdentity: commonDir, State: "family_ready"}); err != nil {
		t.Fatal(err)
	}
	WithPathSampler(gitstate.SamplePathEvidence)(f.rec)
	f.rec.sampleHEAD, f.rec.sampleListedHEAD = gitstate.SampleHEAD, gitstate.SampleListedHEAD

	const runs = 100
	for i := range runs {
		root := filepath.Join(dir, "wt", fmt.Sprintf("wt-%03d", i))
		run(primary, "worktree", "add", "-q", "-b", filepath.Base(root), root)
		// ResolveFamilyMarker, not the marker reader alone: Windows always
		// resolves through Git.
		marker, err := gitstate.ResolveFamilyMarker(t.Context(), root)
		if err != nil {
			t.Fatalf("run %d: resolve checkout: %v", i, err)
		}
		inv, err := gitstate.InventorySelected(t.Context(), marker, root)
		if err != nil {
			t.Fatal(err)
		}
		landed := false
		_, err = f.rec.ObserveCheckoutWithAdmission(t.Context(), f.familyID, root, func() error {
			// A commit lands after the listing and before the allocation.
			run(root, "commit", "-q", "--allow-empty", "-m", "landed")
			landed = true
			return nil
		}, inv)
		if err != nil || !landed {
			t.Fatalf("run %d: observe: landed=%v err=%v", i, landed, err)
		}
		var row store_sqlite.Checkout
		for _, candidate := range f.checkouts() {
			if candidate.AdminName == marker.AdminName {
				row = candidate
			}
		}
		if row.HeadCommit == "" || row.HeadTree == "" {
			t.Fatalf("run %d: row has no head: %+v", i, row)
		}
		if tree := run(root, "rev-parse", row.HeadCommit+"^{tree}"); tree != row.HeadTree {
			t.Fatalf("run %d: HeadCommit %s has tree %s, row says %s", i, row.HeadCommit, tree, row.HeadTree)
		}
	}
}
