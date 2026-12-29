//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/gitstate"
)

// A checkout whose index is racily clean when its coordinator starts (a fresh
// `git worktree add`, every entry stamped in the index's own second) is healed
// by the coordinator's start, before any edit samples it.
// racifyWorktreeIndex puts the fixture worktree's index in the racily clean
// state a fresh `git worktree add` leaves: every entry recorded in the index
// file's own second. It returns the index file's path.
func racifyWorktreeIndex(t *testing.T, f *coordinatorFixture) string {
	t.Helper()
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	err := filepath.WalkDir(f.worktree, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == ".git" {
			return err
		}
		return os.Chtimes(path, past, past)
	})
	if err != nil {
		t.Fatal(err)
	}
	builderGit(t, f.worktree, "update-index", "-q", "--refresh")
	index := strings.TrimSpace(builderGit(t, f.worktree, "rev-parse", "--path-format=absolute", "--git-path", "index"))
	if err := os.Chtimes(index, past, past); err != nil {
		t.Fatal(err)
	}
	probe, err := gitstate.NewDirtySampler(f.worktree, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if report := probe.RacyIndex(); !report.NeedsRefresh() {
		t.Fatalf("the fixture's index is not racily clean: %+v", report)
	}
	return index
}

// onRacyIndexRefresh calls hook after every attempt to refresh an index.
func onRacyIndexRefresh(t *testing.T, hook func()) {
	t.Helper()
	old := racyIndexRefresh
	racyIndexRefresh = func(ctx context.Context, s *gitstate.DirtySampler) (gitstate.RacyIndexReport, gitstate.RacyIndexReport, bool, error) {
		defer hook()
		return old(ctx, s)
	}
	t.Cleanup(func() { racyIndexRefresh = old })
}

// hastenRacyIndexRetry shortens the pause between two attempts and how long a
// coordinator keeps trying.
func hastenRacyIndexRetry(t *testing.T, every, giveUp time.Duration) {
	t.Helper()
	oldEvery, oldGiveUp := racyIndexRetryEvery, racyIndexGiveUp
	racyIndexRetryEvery, racyIndexGiveUp = every, giveUp
	t.Cleanup(func() { racyIndexRetryEvery, racyIndexGiveUp = oldEvery, oldGiveUp })
}

func worktreeIndexRacy(t *testing.T, f *coordinatorFixture) bool {
	t.Helper()
	probe, err := gitstate.NewDirtySampler(f.worktree, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return probe.RacyIndex().NeedsRefresh()
}

func awaitWorktreeIndexHealed(t *testing.T, f *coordinatorFixture, what string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for worktreeIndexRacy(t, f) {
		if time.Now().After(deadline) {
			t.Fatalf("%s left the index racily clean", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A checkout whose index is racily clean when its coordinator starts is
// healed by the coordinator's start.
func TestCheckoutCoordinatorStartHealsARacilyCleanIndex(t *testing.T) {
	f := newCoordinatorFixture(t)
	racifyWorktreeIndex(t, f)
	f.coordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, debounceDemand: true})
	awaitWorktreeIndexHealed(t, f, "the coordinator's start")
}

// The start-time refresh waits for an edit admitted on the checkout (a
// coordinator activated by an edit starts while that edit is admitted), and
// runs once the edit is done.
func TestCheckoutCoordinatorIndexRefreshWaitsForTheEdit(t *testing.T) {
	f := newCoordinatorFixture(t)
	// Control the start-time refresh precondition independently of whether
	// fixture creation and the index rewrite land in the same wall-clock second.
	racifyWorktreeIndex(t, f)
	c := f.coordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, debounceDemand: true})
	awaitWorktreeIndexHealed(t, f, "the coordinator's start")
	racifyWorktreeIndex(t, f)
	if !c.admitSourceMutation() {
		t.Fatal("could not admit a source mutation")
	}
	done := make(chan struct{})
	go func() { c.healRacyIndex(t.Context()); close(done) }()
	time.Sleep(300 * time.Millisecond)
	if !worktreeIndexRacy(t, f) {
		c.releaseSourceMutation()
		t.Fatal("the index was refreshed while an edit was admitted")
	}
	c.releaseSourceMutation()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the refresh never ran after the edit")
	}
	if worktreeIndexRacy(t, f) {
		t.Fatal("the refresh after the edit left the index racily clean")
	}
}

// `git worktree add` writes the index last. A coordinator that starts before
// that heals the index once it is there, and not while an edit runs.
func TestCheckoutCoordinatorHealsAnIndexGitWritesAfterItsStart(t *testing.T) {
	f := newCoordinatorFixture(t)
	index := racifyWorktreeIndex(t, f)
	hastenRacyIndexRetry(t, 10*time.Millisecond, time.Minute)
	// The first attempt ends only once the edit is admitted, so every later
	// one meets the edit.
	tried := make(chan struct{})
	edit, admitted := context.WithCancel(context.Background())
	defer admitted()
	var first sync.Once
	onRacyIndexRefresh(t, func() {
		first.Do(func() {
			close(tried)
			<-edit.Done()
		})
	})
	if err := os.Rename(index, index+".unfinished"); err != nil {
		t.Fatal(err)
	}
	c := f.coordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, debounceDemand: true})
	select {
	case <-tried:
	case <-time.After(20 * time.Second):
		t.Fatal("the coordinator's start never looked at the index")
	}
	if !c.admitSourceMutation() {
		t.Fatal("could not admit a source mutation")
	}
	admitted()
	if err := os.Rename(index+".unfinished", index); err != nil {
		c.releaseSourceMutation()
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	racy := worktreeIndexRacy(t, f)
	c.releaseSourceMutation()
	if !racy {
		t.Fatal("the index was refreshed while an edit was admitted")
	}
	awaitWorktreeIndexHealed(t, f, "a coordinator that started before the index was written")
}

// Another attempt than the first leaves an index alone that git wrote a moment
// ago: the refresh would hold its lock when the next git command wants it.
func TestRacyIndexRetryLeavesAFreshIndexAlone(t *testing.T) {
	f := newCoordinatorFixture(t)
	index := racifyWorktreeIndex(t, f)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	refreshes := 0
	onRacyIndexRefresh(t, func() { refreshes++ })
	for _, step := range []struct {
		what      string
		written   time.Duration
		again     bool
		refreshes int
	}{
		{"another attempt on a fresh index", time.Hour, true, 0},
		{"the first attempt on a fresh index", time.Hour, false, 1},
		{"another attempt on an older index", -time.Hour, true, 1},
	} {
		written := time.Now().Add(step.written)
		if err := os.Chtimes(index, written, written); err != nil {
			t.Fatal(err)
		}
		refreshes = 0
		obstacle := c.tryHealRacyIndex(t.Context(), step.again)
		if refreshes != step.refreshes || (obstacle == "") != (step.refreshes == 1) {
			t.Fatalf("%s: %d refreshes, want %d; obstacle %q", step.what, refreshes, step.refreshes, obstacle)
		}
	}
}

// A worktree that never gets an index (`git worktree add --no-checkout`) is
// not tried forever, and the log says so once.
func TestRacyIndexRetryGivesUpAndSaysWhy(t *testing.T) {
	f := newCoordinatorFixture(t)
	if err := os.Remove(racifyWorktreeIndex(t, f)); err != nil {
		t.Fatal(err)
	}
	hastenRacyIndexRetry(t, time.Millisecond, 50*time.Millisecond)
	core, logs := observer.New(zap.InfoLevel)
	c := f.coordinatorWithLogger(t, CheckoutCoordinatorConfig{Debounce: time.Hour, debounceDemand: true}, zap.New(core))
	if !c.awaitRacyIndexHeal(20 * time.Second) {
		t.Fatal("the coordinator still looks for an index")
	}
	left := logs.FilterMessage("checkout coordinator: racily clean index left for the next activation").All()
	if len(left) != 1 || left[0].ContextMap()["reason"] != "git has not written the index yet" {
		t.Fatalf("log lines about the index: %+v", left)
	}
}

// At daemon start every ready checkout of a family is healed, dormant ones
// (no coordinator) included.
func TestLifecycleStartHealsDormantCheckoutIndexes(t *testing.T) {
	f := newCoordinatorFixture(t)
	racifyWorktreeIndex(t, f)
	l := &CheckoutLifecycle{catalog: f.catalog}
	l.healFamilyRacyIndexes(t.Context(), f.familyID)
	if worktreeIndexRacy(t, f) {
		t.Fatal("the start-time sweep left a registered checkout racily clean")
	}
}
