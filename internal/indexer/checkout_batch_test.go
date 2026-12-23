//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestCheckoutBatchRefreshBindsWholeSetAndCompletesAfterLeaseRelease(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc BatchedHelper() {}\n")
	builderWriteFile(t, f.worktree, "extra.go", "package fixture\n\nfunc BatchExtra() {}\n")
	files := []CheckoutBatchFile{{Path: filepath.Join(f.worktree, "helper.go"), SHA256: checkoutBatchHash(t, filepath.Join(f.worktree, "helper.go"))}, {Path: filepath.Join(f.worktree, "extra.go"), SHA256: checkoutBatchHash(t, filepath.Join(f.worktree, "extra.go"))}}
	committedCtx, cancel := context.WithCancel(t.Context())
	cancel()
	// A completed disk transaction must publish even after its client cancels.
	ticket, err := m.EnqueueBatchRefresh(committedCtx, files)
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	if ticket.CheckoutID != f.checkoutID || ticket.Ticket.Path != f.worktree {
		t.Fatalf("wrong root authority: %+v", ticket)
	}
	if _, err := m.EnqueueBatchRefresh(t.Context(), files); !errors.Is(err, ErrCheckoutMutationStale) {
		t.Fatalf("second admission: %v", err)
	}
	m.Close()
	through := c.checkoutRefreshHighWater()
	out := c.reconcile(t.Context())
	c.completeCheckoutRefreshTickets(t.Context(), through, out)
	result := <-ticket.Ticket.Done
	if !result.Reindexed || result.Err != nil || result.AppliedGeneration == 0 {
		t.Fatalf("batch did not publish: %+v cycle=%+v", result, out)
	}
}

func TestCheckoutBatchRefreshRejectsChangedSecondFileAndEscapingAbsence(t *testing.T) {
	f, _, l := newCheckoutMutationFixture(t)
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc BatchHelper() {}\n")
	path := filepath.Join(f.worktree, "helper.go")
	for _, files := range [][]CheckoutBatchFile{
		{{Path: path, SHA256: checkoutBatchHash(t, path)}, {Path: path, SHA256: "wrong"}},
		{{Path: filepath.Join(f.primary, "absent.go"), Absent: true}},
		{{Path: filepath.Join(f.worktree, ".git", "absent"), Absent: true}},
	} {
		if _, err := m.EnqueueBatchRefresh(t.Context(), files); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
			t.Fatalf("unguarded set admitted: %v", err)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(f.worktree, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EnqueueBatchRefresh(t.Context(), []CheckoutBatchFile{{Path: filepath.Join(f.worktree, "escape", "absent.go"), Absent: true}}); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("escaping absence admitted: %v", err)
	}
}

func TestCheckoutBatchRefreshRejectsSupersededOutputAuthority(t *testing.T) {
	f, l, authority := newCheckoutMutationAuthorityFixture(t)
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	newer, err := authority.Begin(t.Context(), OutputEntryCheckoutSourceMutation, m.Receipt().Target())
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Abandon()
	if _, err := m.EnqueueBatchRefresh(t.Context(), nil); !errors.Is(err, ErrOutputMutationReceiptSuperseded) {
		t.Fatalf("superseded batch admitted: %v", err)
	}
}

func TestCheckoutBatchRecoveryValidatesJournalIdentityAndPreservesRouteUntilPrepared(t *testing.T) {
	f, _, l := newCheckoutMutationFixture(t)
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	generation, _, _, _ := m.BatchAuthority()
	id, inc := m.Identity()
	m.Close()
	before := f.route()
	rootIdentity := gitstate.SamplePathEvidence(f.worktree).RootIdentity
	for _, bad := range []struct{ inc, root string }{{"new-incarnation", rootIdentity}, {inc, "replaced-root"}} {
		recovered, err := l.BeginCheckoutRecovery(t.Context(), id, bad.inc, f.worktree, bad.root, generation, "", "", "")
		if recovered != nil {
			recovered.Close()
		}
		if !errors.Is(err, ErrCheckoutMutationStale) {
			t.Fatalf("identity mismatch admitted: %v", err)
		}
	}
	recovered, err := l.BeginCheckoutRecovery(t.Context(), id, inc, f.worktree, rootIdentity, generation, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if f.route() != before {
		t.Fatal("recovery admission changed route before preflight")
	}
	recovered.Close()
	if f.route() != before {
		t.Fatal("recovery without write changed route")
	}
}

func TestCheckoutBatchRecoveryAdmissionPanicReleasesResources(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	checkout, _, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	catalog := c.catalog
	c.catalog = nil
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		m, _ := l.BeginCheckoutRecovery(context.Background(), f.checkoutID, checkout.Incarnation, f.worktree, gitstate.SamplePathEvidence(f.worktree).RootIdentity, f.route().DirtyGenerationID, "", "", "")
		if m != nil {
			m.Close()
		}
	}()
	c.catalog = catalog
	if panicked == nil {
		t.Fatal("fault injection did not panic")
	}
	if !c.cycleMu.TryLock() {
		t.Fatal("panic stranded cycle lease")
	}
	c.cycleMu.Unlock()
	c.mu.Lock()
	active := c.sourceMutations
	c.mu.Unlock()
	if active != 0 {
		t.Fatalf("panic leaked %d source admissions", active)
	}
}

func beginTestPhysicalBatch(t testing.TB, f *coordinatorFixture, l *CheckoutLifecycle) (*CheckoutMutation, CheckoutBatchProof) {
	t.Helper()
	checkout, ok, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
	if err != nil || !ok {
		t.Fatalf("read checkout: found=%v err=%v", ok, err)
	}
	m, err := l.BeginCheckoutPhysicalBatch(t.Context(), f.checkoutID, f.worktree, checkout.Incarnation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	proof, ok := m.PhysicalBatchAuthority()
	if !ok || !proof.Valid() || m.PhysicalBatchRecovery() {
		t.Fatalf("bad original authority: %+v", proof)
	}
	return m, proof
}

func requirePhysicalBatchReleased(t *testing.T, c *CheckoutCoordinator) {
	t.Helper()
	if !c.cycleMu.TryLock() {
		t.Fatal("physical batch stranded the cycle lock")
	}
	c.cycleMu.Unlock()
	c.mu.Lock()
	active := c.sourceMutations
	c.mu.Unlock()
	c.byteMu.Lock()
	demand := c.byteDemand
	c.byteMu.Unlock()
	c.refreshMu.Lock()
	reserved, waiters := c.refreshReserved, len(c.refreshWaiters)
	c.refreshMu.Unlock()
	if active != 0 || demand != 0 || reserved != 0 || waiters != 0 {
		t.Fatalf("leaked admissions=%d demand=%d reservations=%d tickets=%d", active, demand, reserved, waiters)
	}
}

func TestCheckoutPhysicalBatchRouteAndPublication(t *testing.T) {
	for _, slot := range []string{"active", "withdrawn", "absent", "new-active"} {
		t.Run(slot, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			ctx := t.Context()
			active := f.route()
			original := active.DirtyGenerationID
			if slot == "absent" || slot == "new-active" {
				if err := f.catalog.DeleteCheckoutRoute(ctx, f.checkoutID); err != nil {
					t.Fatal(err)
				}
				original = 0
			}
			m, p := beginTestPhysicalBatch(t, f, l)
			generation, ref, commit, tree := m.BatchAuthority()
			if generation != original || (m.Receipt() == nil) != (original == 0) || ref != "refs/heads/feature" || commit != builderGit(t, f.worktree, "rev-parse", "HEAD") || tree != f.treeA {
				t.Fatalf("physical authority: generation=%d HEAD=%s %s %s", generation, ref, commit, tree)
			}
			if err := m.PrepareRecovery(ctx); !errors.Is(err, ErrCheckoutMutationStale) {
				t.Fatalf("original got recovery authority: %v", err)
			}
			if slot == "withdrawn" {
				if err := m.Prepare(ctx); err != nil {
					t.Fatal(err)
				}
				if err := m.ValidatePhysicalBatch(ctx); err != nil {
					t.Fatal(err)
				}
			}
			m.Close()
			if err := m.ValidatePhysicalBatch(ctx); !errors.Is(err, ErrCheckoutMutationStale) {
				t.Fatalf("closed lease: %v", err)
			}
			requirePhysicalBatchReleased(t, c)
			if slot == "new-active" {
				if err := f.catalog.UpsertCheckoutRoute(ctx, active); err != nil {
					t.Fatal(err)
				}
			}
			before, exists, err := f.catalog.GetCheckoutRoute(ctx, f.checkoutID)
			if err != nil {
				t.Fatal(err)
			}
			disk, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var decoded CheckoutBatchProof
			if err := json.Unmarshal(disk, &decoded); err != nil {
				t.Fatal(err)
			}
			recovery, err := l.BeginPhysicalBatchRecovery(ctx, decoded)
			if err != nil {
				t.Fatal(err)
			}
			defer recovery.Close()
			if proof, ok := recovery.PhysicalBatchAuthority(); !ok || proof != p || !recovery.PhysicalBatchRecovery() {
				t.Fatalf("recovery authority %+v", proof)
			}
			if err := recovery.Prepare(ctx); !errors.Is(err, ErrCheckoutMutationStale) {
				t.Fatalf("recovery got forward authority: %v", err)
			}
			if current, found, err := f.catalog.GetCheckoutRoute(ctx, f.checkoutID); err != nil || current != before || found != exists {
				t.Fatalf("premature withdrawal: %+v %v", current, err)
			}
			generation, _, _, _ = recovery.BatchAuthority()
			if generation != before.DirtyGenerationID || (recovery.Receipt() == nil) != (generation == 0) {
				t.Fatalf("recovered generation %d from %+v", generation, before)
			}
			if err := recovery.PrepareRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := recovery.ValidatePhysicalBatch(ctx); err != nil {
				t.Fatal(err)
			}
			if current, found, err := f.catalog.GetCheckoutRoute(ctx, f.checkoutID); err != nil || found != exists || current.DirtyGenerationID != 0 {
				t.Fatalf("withdrawal: %+v %v", current, err)
			}
			path := filepath.Join(f.worktree, "helper.go")
			if _, err := recovery.EnqueueRefresh(ctx, path); !errors.Is(err, ErrCheckoutMutationStale) {
				t.Fatalf("recovery got single-file publication: %v", err)
			}
			ticket, err := recovery.EnqueueBatchRefresh(ctx, []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}})
			if err != nil {
				t.Fatal(err)
			}
			recovery.Close()
			through := c.checkoutRefreshHighWater()
			out := c.reconcile(ctx)
			c.completeCheckoutRefreshTickets(ctx, through, out)
			select {
			case got := <-ticket.Ticket.Done:
				if got.Err != nil || !got.Reindexed || got.AppliedGeneration == 0 {
					t.Fatalf("did not publish: %+v cycle=%+v", got, out)
				}
			default:
				t.Fatalf("ticket still pending: %+v", out)
			}
			requirePhysicalBatchReleased(t, c)
		})
	}
}

func TestCheckoutPhysicalBatchDoesNotAdmitOtherLeaseKinds(t *testing.T) {
	f, _, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	m, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	_, incarnation := m.Identity()
	_, routed := m.PhysicalBatchAuthority()
	m.Close()
	m, err = l.BeginCheckoutPhysicalMutation(ctx, f.checkoutID, f.worktree, incarnation)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	_, single := m.PhysicalBatchAuthority()
	if single || routed {
		t.Fatal("non-batch lease granted physical batch authority")
	}
	if generation, ref, commit, tree := m.BatchAuthority(); generation <= 0 || ref != "" || commit != "" || tree != "" {
		t.Fatalf("ordinary physical lease unexpectedly pinned HEAD or lost receipt: %d %q %q %q", generation, ref, commit, tree)
	}
}

// Move every child back, including the original marker objects. Only the
// named directory's identity changes.
func replacePhysicalBatchDirectory(t *testing.T, path string) {
	t.Helper()
	moved := path + ".original"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(moved)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.Rename(filepath.Join(moved, entry.Name()), filepath.Join(path, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

func replacePhysicalBatchMarker(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckoutPhysicalBatchRejectsDriftBeforePrepareAndOnRestart(t *testing.T) {
	for _, kind := range []string{"sibling-at-identical-detached-HEAD", "gitfile-identity", "commondir-identity", "commondir-content", "root", "git-dir", "common-dir", "by-value-primary-moved", "same-commit-branch", "symbolic-branch-retargeted", "same-tree-commit", "new-tree", "unborn", "missing-HEAD"} {
		t.Run(kind, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			ctx := t.Context()
			before := f.route()
			if kind == "symbolic-branch-retargeted" {
				builderGit(t, f.worktree, "branch", "other", "HEAD")
				builderGit(t, f.worktree, "symbolic-ref", "refs/heads/alias", "refs/heads/feature")
				builderGit(t, f.worktree, "symbolic-ref", "HEAD", "refs/heads/alias")
			}
			var sibling string
			if kind == "sibling-at-identical-detached-HEAD" {
				builderGit(t, f.worktree, "checkout", "--detach")
				sibling = filepath.Join(t.TempDir(), "sibling")
				builderGit(t, f.primary, "worktree", "add", "--detach", sibling, "HEAD")
			}
			m, p := beginTestPhysicalBatch(t, f, l)
			switch kind {
			case "sibling-at-identical-detached-HEAD":
				data, err := os.ReadFile(filepath.Join(sibling, ".git"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(f.worktree, ".git"), data, 0o644); err != nil {
					t.Fatal(err)
				}
				h, err := gitstate.SampleHEAD(ctx, f.worktree)
				if err != nil || !p.HeadDetached || !h.Detached || p.HeadRef != "" || p.HeadCommit != h.CommitOID || p.HeadTree != h.TreeOID {
					t.Fatalf("HEAD changed in marker-only switch: %+v %v", h, err)
				}
			case "gitfile-identity":
				replacePhysicalBatchMarker(t, filepath.Join(p.Root, ".git"))
			case "commondir-identity":
				replacePhysicalBatchMarker(t, filepath.Join(p.GitDir, "commondir"))
			case "commondir-content":
				if err := os.WriteFile(filepath.Join(p.GitDir, "commondir"), []byte(filepath.ToSlash(p.CommonDir)+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "root":
				replacePhysicalBatchDirectory(t, p.Root)
			case "git-dir":
				replacePhysicalBatchDirectory(t, p.GitDir)
			case "common-dir":
				replacePhysicalBatchDirectory(t, p.CommonDir)
			case "by-value-primary-moved":
				usePhysicalBatchByValue(t, m)
				moved := f.primary + "-moved"
				if err := os.Rename(f.primary, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, f.primary); err != nil {
					t.Skipf("directory symlinks unavailable: %v", err)
				}
			case "symbolic-branch-retargeted":
				builderGit(t, f.worktree, "symbolic-ref", "refs/heads/alias", "refs/heads/other")
			case "same-commit-branch":
				builderGit(t, f.worktree, "checkout", "-b", "different")
			case "same-tree-commit":
				builderGit(t, f.worktree, "commit", "--allow-empty", "-m", "new commit")
			case "new-tree":
				builderWriteFile(t, f.worktree, "added.go", "package fixture\n")
				builderGit(t, f.worktree, "add", "added.go")
				builderGit(t, f.worktree, "commit", "-m", "new tree")
			case "unborn":
				builderGit(t, f.worktree, "symbolic-ref", "HEAD", "refs/heads/unborn")
			case "missing-HEAD":
				if err := os.Remove(filepath.Join(p.GitDir, "HEAD")); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.ValidatePhysicalBatch(ctx); !errors.Is(err, ErrPhysicalBatchConflict) {
				t.Fatalf("live lease accepted drift: %v", err)
			}
			if err := m.Prepare(ctx); !errors.Is(err, ErrPhysicalBatchConflict) {
				t.Fatalf("prepared despite drift: %v", err)
			}
			m.Close()
			if recovered, err := l.BeginPhysicalBatchRecovery(ctx, p); recovered != nil || !errors.Is(err, ErrPhysicalBatchConflict) {
				recovered.Close()
				t.Fatalf("restart accepted drift: %v", err)
			}
			if sibling != "" {
				if fresh, err := l.BeginCheckoutPhysicalBatch(ctx, p.CheckoutID, p.Root, p.Incarnation); fresh != nil || !errors.Is(err, ErrPhysicalBatchConflict) {
					fresh.Close()
					t.Fatalf("admitted sibling under wrong catalog admin name: %v", err)
				}
			}
			if f.route() != before {
				t.Fatal("drift withdrew the healthy route")
			}
			requirePhysicalBatchReleased(t, c)
		})
	}
}

func TestCheckoutPhysicalBatchProofAndCoordinatorRefusal(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	active := f.route()
	m, p := beginTestPhysicalBatch(t, f, l)
	m.Close()
	for name, change := range map[string]func(*CheckoutBatchProof){
		"wrong incarnation":    func(b *CheckoutBatchProof) { b.Incarnation += "-old" },
		"wrong root":           func(b *CheckoutBatchProof) { b.Root = f.primary },
		"root identity":        func(b *CheckoutBatchProof) { b.RootIdentity += "-replaced" },
		"admin name":           func(b *CheckoutBatchProof) { b.AdminName = "foreign" },
		"no checkout witness":  func(b *CheckoutBatchProof) { b.GitMarkerIdentity = "" },
		"no common marker":     func(b *CheckoutBatchProof) { b.CommonMarkerSHA256 = "" },
		"no commit":            func(b *CheckoutBatchProof) { b.HeadCommit = "" },
		"no tree":              func(b *CheckoutBatchProof) { b.HeadTree = "" },
		"missing attached ref": func(b *CheckoutBatchProof) { b.HeadRef = "" },
	} {
		bad := p
		change(&bad)
		if recovered, err := l.BeginPhysicalBatchRecovery(ctx, bad); recovered != nil || !errors.Is(err, ErrPhysicalBatchConflict) {
			recovered.Close()
			t.Fatalf("bad %s admitted: %v", name, err)
		}
	}
	l.coordMu.Lock()
	delete(l.coordinators, f.checkoutID)
	l.coordinatorActivating = map[string]struct{}{f.checkoutID: {}}
	l.coordMu.Unlock()
	failed, err := l.BeginPhysicalBatchRecovery(ctx, p)
	l.coordMu.Lock()
	delete(l.coordinatorActivating, f.checkoutID)
	l.coordinators[f.checkoutID] = c
	l.coordMu.Unlock()
	if failed != nil || !errors.Is(err, ErrCheckoutMutationBusy) || errors.Is(err, ErrPhysicalBatchConflict) {
		failed.Close()
		t.Fatalf("activating checkout not retryable: %v", err)
	}
	if f.route() != active {
		t.Fatal("refusal withdrew the active generation")
	}
	requirePhysicalBatchReleased(t, c)
	retry, err := l.BeginPhysicalBatchRecovery(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Close()
	retired := active
	retired.State = store_sqlite.RouteRetired
	if err := f.catalog.UpsertCheckoutRoute(ctx, retired); err != nil {
		t.Fatal(err)
	}
	if err := retry.PrepareRecovery(ctx); !errors.Is(err, ErrPhysicalBatchConflict) {
		t.Fatalf("prepared a retired route: %v", err)
	}
	retry.Close()
	if recovered, err := l.BeginPhysicalBatchRecovery(ctx, p); recovered != nil || !errors.Is(err, ErrPhysicalBatchConflict) || !errors.Is(err, ErrCheckoutMutationRouteRetired) {
		recovered.Close()
		t.Fatalf("reopened retired route: %v", err)
	}
	if f.route() != retired {
		t.Fatal("recovery changed retired route")
	}
	requirePhysicalBatchReleased(t, c)
}

func TestCheckoutPhysicalBatchSupersededReceipt(t *testing.T) {
	f, l, authority := newCheckoutMutationAuthorityFixture(t)
	m, p := beginTestPhysicalBatch(t, f, l)
	m.Close()
	ctx := t.Context()
	recovery, err := l.BeginPhysicalBatchRecovery(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()
	if err := recovery.PrepareRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	newer, err := authority.Begin(ctx, OutputEntryCheckoutSourceMutation, recovery.Receipt().Target())
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Abandon()
	if err := recovery.ValidatePhysicalBatch(ctx); !errors.Is(err, ErrOutputMutationReceiptSuperseded) || !errors.Is(err, ErrPhysicalBatchConflict) {
		t.Fatalf("superseded lease still owns restores: %v", err)
	}
	if ticket, err := recovery.EnqueueBatchRefresh(ctx, nil); ticket != nil || !errors.Is(err, ErrOutputMutationReceiptSuperseded) {
		t.Fatalf("superseded ticket: %v", err)
	}
	recovery.Close()
	requirePhysicalBatchReleased(t, recovery.coordinator)
}

func TestCheckoutPhysicalBatchTicketFencesLiveCheckout(t *testing.T) {
	for _, stage := range []string{"capture", "completion"} {
		for _, kind := range []string{"same-commit-branch", "commondir"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				f, c, l := newCheckoutMutationFixture(t)
				ctx := t.Context()
				m, p := beginTestPhysicalBatch(t, f, l)
				if err := m.Prepare(ctx); err != nil {
					t.Fatal(err)
				}
				builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc PublishedBatch() {}\n")
				path := filepath.Join(f.worktree, "helper.go")
				files := []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}}
				move := func() {
					if kind == "same-commit-branch" {
						builderGit(t, f.worktree, "checkout", "-b", "different")
					} else {
						replacePhysicalBatchMarker(t, filepath.Join(p.GitDir, "commondir"))
					}
				}
				if stage == "capture" {
					move()
					if err := m.ValidatePhysicalBatch(ctx); !errors.Is(err, ErrPhysicalBatchConflict) {
						t.Fatalf("ignored drift after Prepare: %v", err)
					}
					if ticket, err := m.EnqueueBatchRefresh(ctx, files); ticket != nil || !errors.Is(err, ErrPhysicalBatchConflict) {
						t.Fatalf("admitted drifted capture: %v", err)
					}
					m.Close()
				} else {
					ticket, err := m.EnqueueBatchRefresh(ctx, files)
					if err != nil {
						t.Fatal(err)
					}
					m.Close()
					through := c.checkoutRefreshHighWater()
					out := c.reconcile(ctx)
					if out.Err != nil || out.DirtyGenerationID == 0 {
						t.Fatalf("publication: %+v", out)
					}
					// The cycle has a real sample matching the ticket. Move the checkout
					// between sampling and completion, leaving all batch bytes alone.
					sample, started, err := c.sampler.SampleSinceStarted(ctx, time.Now())
					if err != nil {
						t.Fatal(err)
					}
					move()
					c.refreshSample = func(context.Context, time.Time) (gitstate.DirtySnapshot, time.Time, error) {
						return sample, started, nil
					}
					c.completeCheckoutRefreshTickets(ctx, through, out)
					select {
					case got := <-ticket.Ticket.Done:
						if got.Reindexed || !errors.Is(got.Err, ErrCheckoutRefreshSuperseded) {
							t.Fatalf("fresh on a different checkout: %+v", got)
						}
					default:
						t.Fatal("drifted publication was not decided")
					}
				}
				requirePhysicalBatchReleased(t, c)
			})
		}
	}
}

func TestCheckoutPhysicalBatchCleanupOnCancellationAndPanic(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	m, p := beginTestPhysicalBatch(t, f, l)
	m.Close()
	before := f.route()
	attempt, finish, ok := c.beginByteMutationAttempt(t.Context())
	if !ok {
		t.Fatal("could not start a coordinator attempt")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		lease, err := l.BeginPhysicalBatchRecovery(ctx, p)
		lease.Close()
		done <- err
	}()
	select {
	case <-attempt.Done():
		cancel()
	case err := <-done:
		finish()
		t.Fatalf("did not drain active cycle: %v", err)
	}
	err := <-done
	finish()
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrPhysicalBatchConflict) {
		t.Fatalf("cancelled admission: %v", err)
	}
	requirePhysicalBatchReleased(t, c)
	var caught any
	func() {
		catalog := c.catalog
		defer func() { c.catalog = catalog; caught = recover() }()
		c.catalog = nil // fail inside the cycle lease, after source admission
		lease, _ := l.BeginPhysicalBatchRecovery(t.Context(), p)
		lease.Close()
	}()
	if caught == nil {
		t.Fatal("fault injection did not reach admission")
	}
	if f.route() != before {
		t.Fatal("failed acquisition withdrew route")
	}
	requirePhysicalBatchReleased(t, c)
}

func TestCheckoutPhysicalBatchMainMarkerAbsence(t *testing.T) {
	f := newCoordinatorFixture(t)
	rootInfo, err := checkoutRootFileInfo(f.primary)
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(f.primary, ".git")
	p := CheckoutBatchProof{Root: f.primary, GitDir: gitDir, CommonDir: gitDir}
	if err := p.readAdministration(rootInfo); err != nil {
		t.Fatal(err)
	}
	if !p.CommonMarkerAbsent || p.GitMarkerIdentity != p.GitDirIdentity {
		t.Fatalf("main marker not bound: %+v", p)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte(".\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appeared := p
	if err := appeared.readAdministration(rootInfo); err != nil {
		t.Fatal(err)
	}
	if appeared.CommonMarkerAbsent || appeared.CommonMarkerIdentity == "" || appeared.CommonMarkerSHA256 == "" {
		t.Fatal("new commondir with identical destination went undetected")
	}
}

// Use a real packed-only HEAD plus enough ordinary tags to exercise streaming.
func packPhysicalBatchRefs(t testing.TB, f *coordinatorFixture, size int64) {
	t.Helper()
	builderGit(t, f.worktree, "pack-refs", "--all", "--prune")
	common := filepath.Join(f.primary, ".git")
	ref := builderGit(t, f.worktree, "symbolic-ref", "HEAD")
	if _, err := os.Lstat(filepath.Join(common, ref)); !os.IsNotExist(err) {
		t.Fatalf("HEAD still has a loose ref: %v", err)
	}
	if size == 0 {
		return
	}
	commit := builderGit(t, f.worktree, "rev-parse", "HEAD")
	file, err := os.OpenFile(filepath.Join(common, "packed-refs"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	w := bufio.NewWriter(file)
	for i := 0; size > 0; i++ {
		n, err := fmt.Fprintf(w, "%s refs/tags/tag-%08d\n", commit, i)
		if err != nil {
			t.Fatal(err)
		}
		size -= int64(n)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// Exercise the no-change-stamp path even on filesystems with reliable ctime.
// On Windows the real acquisition must have established it without assistance.
func usePhysicalBatchByValue(t testing.TB, m *CheckoutMutation) {
	t.Helper()
	if m.physicalBatch.head.Usable() {
		m.physicalBatch.head = gitstate.HeadEvidence{}
		m.physicalBatch.byValue = true
	} else if !m.physicalBatch.byValue {
		t.Fatal("acquisition failed to establish HEAD evidence by value")
	}
}

func TestCheckoutPhysicalBatchRechecksPinnedHeadByValue(t *testing.T) {
	for _, kind := range []string{"loose-branch-switch", "packed-branch-commit", "detached-commit"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
			f, _, l := newCheckoutMutationFixture(t)
			if kind == "packed-branch-commit" {
				packPhysicalBatchRefs(t, f, 1<<20)
			}
			if kind == "detached-commit" {
				builderGit(t, f.worktree, "checkout", "--detach")
			}
			m, p := beginTestPhysicalBatch(t, f, l)
			usePhysicalBatchByValue(t, m)
			var spawns atomic.Int64
			ctx := gitcmd.WithSpawnCounter(t.Context(), &spawns)
			if err := m.ValidatePhysicalBatch(ctx); err != nil {
				t.Fatal(err)
			}
			if n := spawns.Load(); n != 0 {
				t.Fatalf("unchanged pinned ref spawned Git %d times", n)
			}
			if kind == "loose-branch-switch" {
				builderGit(t, f.worktree, "branch", "same-commit", p.HeadCommit)
				builderGit(t, f.worktree, "symbolic-ref", "HEAD", "refs/heads/same-commit")
			} else {
				builderGit(t, f.worktree, "commit", "--allow-empty", "-m", "same tree, new commit")
			}
			// A failed fence must not cache the changed HEAD under the old proof.
			for range 2 {
				if err := m.ValidatePhysicalBatch(ctx); !errors.Is(err, ErrPhysicalBatchConflict) {
					t.Fatalf("HEAD drift accepted: %v", err)
				}
			}
		})
	}
}

func TestCheckoutPhysicalBatchRejectsReplacedHeadTree(t *testing.T) {
	for _, change := range []string{"add", "remove", "packed-disabled", "custom-base", "config-disabled"} {
		t.Run(change, func(t *testing.T) {
			t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
			f, _, l := newCheckoutMutationFixture(t)
			git := func(args ...string) string { return builderGit(t, f.worktree, args...) }
			commit := git("rev-parse", "HEAD")
			tree := git("mktree")
			other := git("commit-tree", tree, "-m", "different tree")
			switch change {
			case "remove", "packed-disabled", "config-disabled":
				git("replace", commit, other)
				if change == "packed-disabled" {
					git("pack-refs", "--all", "--prune")
					// Only the packed entry can rule out caching this sample.
					if err := os.Remove(filepath.Join(f.primary, ".git", "refs", "replace")); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
				}
			case "custom-base":
				git("update-ref", "refs/alternate/"+commit, other)
			}
			m, pinned := beginTestPhysicalBatch(t, f, l)
			// Confirm the fixture can supply unchanged stamps on platforms
			// that support them, independently of the lease's cache policy.
			marker := gitstate.FamilyMarker{GitDir: pinned.GitDir, CommonDir: pinned.CommonDir}
			stamps := marker.CaptureHeadEvidence()
			switch change {
			case "add":
				git("replace", commit, other)
			case "remove":
				// Remove the directory too: checking only the current layout
				// would now make the previously replaced tree look reusable.
				dir := filepath.Join(pinned.CommonDir, "refs", "replace")
				if err := os.Remove(filepath.Join(dir, commit)); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
			case "packed-disabled":
				t.Setenv("GIT_NO_REPLACE_OBJECTS", "1")
			case "custom-base":
				t.Setenv("GIT_REPLACE_REF_BASE", "refs/alternate/")
			case "config-disabled":
				git("config", "core.useReplaceRefs", "false")
			}
			if stamps.Usable() && !stamps.Unchanged() {
				t.Fatal("replacement change unexpectedly disturbed HEAD stamps")
			}
			fresh, err := gitstate.SampleHEAD(t.Context(), f.worktree)
			if err != nil || fresh.Ref != pinned.HeadRef || fresh.CommitOID != pinned.HeadCommit || fresh.TreeOID == "" || fresh.TreeOID == pinned.HeadTree {
				t.Fatalf("expected the same HEAD with a different tree: pinned=%+v fresh=%+v err=%v", pinned, fresh, err)
			}
			for range 2 {
				if err := m.ValidatePhysicalBatch(t.Context()); !errors.Is(err, ErrPhysicalBatchConflict) {
					t.Fatalf("accepted stale HEAD tree %s instead of detecting %s: %v", pinned.HeadTree, fresh.TreeOID, err)
				}
			}
		})
	}
}

func TestCheckoutPhysicalBatchMaintenanceOverridesKeepFencesGitFree(t *testing.T) {
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "maintenance.auto")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
	t.Setenv("GIT_CONFIG_KEY_1", "gc.auto")
	t.Setenv("GIT_CONFIG_VALUE_1", "0")
	f, _, l := newCheckoutMutationFixture(t)
	m, _ := beginTestPhysicalBatch(t, f, l)
	// Initial discovery and HEAD sampling differ by platform. Once pinned,
	// neither the stamped nor the by-value path should fork Git per rename.
	var spawns atomic.Int64
	ctx := gitcmd.WithSpawnCounter(t.Context(), &spawns)
	if err := m.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := m.ValidatePhysicalBatch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := spawns.Load(); n != 0 {
		t.Fatalf("unchanged lease spawned Git %d times", n)
	}
	// A later override invalidates the shortcut even with unchanged refs.
	t.Setenv("GIT_CONFIG_KEY_1", "core.useReplaceRefs")
	if err := m.ValidatePhysicalBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if spawns.Load() == 0 {
		t.Fatal("reused a pinned HEAD after replacement configuration changed")
	}
}

func TestCheckoutPhysicalBatchSamplesHeadAfterMarkerResolution(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires HEAD change stamps and a POSIX shell")
	}
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
	f, _, l := newCheckoutMutationFixture(t)
	builderGit(t, f.worktree, "branch", "after-marker", "HEAD")
	// An include forces marker discovery through Git even on a stamped filesystem.
	builderGit(t, f.worktree, "config", "include.path", filepath.Join(t.TempDir(), "extra.gitconfig"))

	// Move HEAD after Git has printed the marker but before the caller can
	// collect file stamps. The commit and tree stay the same.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	const shim = `#!/bin/sh
set -e
"$TEST_REAL_GIT" "$@"
for arg in "$@"; do
	if [ "$arg" = --show-toplevel ]; then
		"$TEST_REAL_GIT" -C "$TEST_WORKTREE" symbolic-ref HEAD refs/heads/after-marker
		break
	fi
done
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_REAL_GIT", realGit)
	t.Setenv("TEST_WORKTREE", f.worktree)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, proof := beginTestPhysicalBatch(t, f, l)
	if proof.HeadRef != "refs/heads/after-marker" {
		t.Fatalf("captured %q instead of the branch current at the HEAD stamp", proof.HeadRef)
	}
}

func TestCheckoutPhysicalBatchRefreshesHeadEvidence(t *testing.T) {
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
	f, _, l := newCheckoutMutationFixture(t)
	// Initially prevent by-value confirmation on no-stamp platforms. After
	// repacking, the first successful guard must acquire the new shortcut.
	replace := filepath.Join(f.primary, ".git", "refs", "replace")
	if err := os.MkdirAll(replace, 0o755); err != nil {
		t.Fatal(err)
	}
	m, p := beginTestPhysicalBatch(t, f, l)
	if err := os.Remove(replace); err != nil {
		t.Fatal(err)
	}
	packPhysicalBatchRefs(t, f, 1<<20)
	if m.physicalBatch.head.Unchanged() {
		t.Fatal("repack did not invalidate the original witness")
	}
	if err := m.ValidatePhysicalBatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	var spawns atomic.Int64
	ctx := gitcmd.WithSpawnCounter(t.Context(), &spawns)
	if err := m.ValidatePhysicalBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if n := spawns.Load(); n != 0 {
		t.Fatalf("unchanged repacked HEAD still spawned Git %d times", n)
	}
	if got, ok := m.PhysicalBatchAuthority(); !ok || got != p {
		t.Fatalf("repack changed durable proof: %+v", got)
	}
}

// A request that ends while its lease is checked says nothing about HEAD. A
// conflict there would leave the batch to manual recovery for no reason.
func TestCheckoutPhysicalBatchCancellationIsNotAConflict(t *testing.T) {
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
	f, _, l := newCheckoutMutationFixture(t)
	// Without change stamps, as on Windows, every check samples HEAD twice.
	if err := os.MkdirAll(filepath.Join(f.primary, ".git", "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, _ := beginTestPhysicalBatch(t, f, l)
	m.physicalBatch.byValue = false
	validate := func(cut int64) (int64, error) {
		m.physicalBatch.byValue = false
		var spawns atomic.Int64
		ctx, cancel := context.WithCancel(gitcmd.WithSpawnCounter(t.Context(), &spawns))
		defer cancel()
		done, watched := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(watched)
			for spawns.Load() < cut {
				select {
				case <-done:
					return
				default:
					runtime.Gosched()
				}
			}
			cancel()
		}()
		err := m.ValidatePhysicalBatch(ctx)
		close(done)
		<-watched
		return spawns.Load(), err
	}
	total, err := validate(1 << 30)
	if err != nil || total < 2 {
		t.Fatalf("uncancelled check: %d Git calls, %v", total, err)
	}
	for cut := int64(1); cut <= total; cut++ {
		if _, err := validate(cut); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled at Git call %d of %d: %v", cut, total, err)
		}
	}
	if err := m.ValidatePhysicalBatch(t.Context()); err != nil {
		t.Fatalf("lease unusable after cancelled checks: %v", err)
	}
}

func BenchmarkCheckoutPhysicalBatchPackedRefs(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int64
	}{{"small", 0}, {"1MiB", 1 << 20}, {"10MiB", 10 << 20}} {
		b.Run(tc.name, func(b *testing.B) {
			b.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
			f, _, l := newCheckoutMutationFixture(b)
			packPhysicalBatchRefs(b, f, tc.size)
			m, _ := beginTestPhysicalBatch(b, f, l)
			for _, mode := range []string{"default", "no-stamps"} {
				b.Run(mode, func(b *testing.B) {
					if mode == "no-stamps" {
						usePhysicalBatchByValue(b, m)
					}
					var spawns atomic.Int64
					ctx := gitcmd.WithSpawnCounter(b.Context(), &spawns)
					b.ReportAllocs()
					for b.Loop() {
						if err := m.ValidatePhysicalBatch(ctx); err != nil {
							b.Fatal(err)
						}
					}
					b.ReportMetric(float64(spawns.Load())/float64(b.N), "git-spawns/guard")
				})
			}
		})
	}
}
