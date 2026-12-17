package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// restampStoreFixture tracks repo "hostile", which claims workspace "victim"
// while that name is free, on a SQLite store, then restarts. With
// victimJoins, repo "victim" is added to the operator config while the daemon
// is down, so after the restart hostile's stored names are stale and it needs
// a re-stamp; without it nothing changed. seed runs on the store before the
// restart, to leave what an earlier process would have left.
func restampStoreFixture(t *testing.T, victimJoins bool, seed func(*store_sqlite.Store)) (*MultiIndexer, *store_sqlite.Store) {
	t.Helper()
	mk := func(name, yaml string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if yaml != "" {
			if err := os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	h, v := mk("hostile", "workspace: victim\n"), mk("victim", "")
	dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
	gp := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n", h)), 0o644); err != nil {
		t.Fatal(err)
	}
	open := func() (*MultiIndexer, *store_sqlite.Store, *config.ConfigManager) {
		st, err := store_sqlite.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		cm, err := config.NewConfigManager(gp)
		if err != nil {
			t.Fatal(err)
		}
		return NewMultiIndexer(st, newTestRegistry(), search.NewNull(), cm, zap.NewNop()), st, cm
	}
	mi, st, cm := open()
	if _, err := mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0]); err != nil {
		t.Fatal(err)
	}
	prior := mi.repos["hostile"].FileMtimes
	if seed != nil {
		seed(st)
	}
	_ = mi.Close(context.Background())
	_ = st.Close()

	if victimJoins {
		if err := os.WriteFile(gp, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n  - path: %q\n    name: victim\n", h, v)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mi, st, cm = open()
	t.Cleanup(func() { _ = mi.Close(context.Background()); _ = st.Close() })
	if _, err := mi.ReconcileRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0], prior); err != nil {
		t.Fatal(err)
	}
	return mi, st
}

func restampRecord(st *store_sqlite.Store, prefix string) (graph.RepoWork, bool) {
	return graph.FindRepoWork(st.RepoWork(prefix), graph.RepoWorkRestamp)
}

// setRestampReindexHook installs the re-index seam for one test.
func setRestampReindexHook(t *testing.T, fn func(prefix string) error) {
	t.Helper()
	restampReindexHook.Store(&fn)
	t.Cleanup(func() { restampReindexHook.Store(nil) })
}

// waitSlugReconcileIdle waits for the background re-stamp loop to stop.
func waitSlugReconcileIdle(t *testing.T, mi *MultiIndexer) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		mi.slugRec.mu.Lock()
		running := mi.slugRec.running
		mi.slugRec.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the re-stamp loop did not stop")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// While a re-stamp re-indexes a repository the store holds a running
// re-stamp record for it, so a reader without a daemon connection sees the
// re-stamp; the record goes when the re-index succeeds.
func TestRestampRecordIsHeldWhileTheReStampRuns(t *testing.T) {
	mi, st := restampStoreFixture(t, true, nil)
	if stale := mi.staleSlugRepos(); len(stale) != 1 || stale[0] != "hostile" {
		t.Fatalf("hostile's stored names are stale after the restart: %v", stale)
	}
	var (
		seen    graph.RepoWork
		seenOK  bool
		reindex int
	)
	setRestampReindexHook(t, func(prefix string) error {
		reindex++
		seen, seenOK = restampRecord(st, prefix)
		_, err := mi.IndexRepo(prefix)
		return err
	})
	if n := mi.ReconcileSlugAssignments(); n != 1 {
		t.Fatalf("hostile must be re-stamped: %d", n)
	}
	if reindex != 1 {
		t.Fatalf("one re-index expected, got %d", reindex)
	}
	if !seenOK || seen.Phase != graph.RestampPhaseRunning {
		t.Fatalf("a running re-stamp record must be held during the re-index: %+v (held %v)", seen, seenOK)
	}
	if !strings.Contains(seen.Summary(), "re-stamping") {
		t.Errorf("summary of a running re-stamp: %q", seen.Summary())
	}
	if row, ok := restampRecord(st, "hostile"); ok {
		t.Fatalf("the record must end with a successful re-stamp: %+v", row)
	}
}

// A re-stamp whose retries all fail leaves a failed record, and only once the
// retries ran out: between retries it still reads running. The next pass
// sets it back to running and its success removes it.
func TestRestampRecordTurnsFailedWhenRetriesRunOut(t *testing.T) {
	prevDelay := slugRetryDelay
	slugRetryDelay = time.Millisecond
	t.Cleanup(func() { slugRetryDelay = prevDelay })

	mi, st := restampStoreFixture(t, true, nil)
	var (
		mu     sync.Mutex
		phases []string
	)
	setRestampReindexHook(t, func(prefix string) error {
		row, _ := restampRecord(st, prefix)
		mu.Lock()
		phases = append(phases, row.Phase)
		mu.Unlock()
		return errors.New("re-index refused")
	})
	mi.RefreshSlugAssignments()
	waitSlugReconcileIdle(t, mi)

	mu.Lock()
	got := append([]string(nil), phases...)
	mu.Unlock()
	if len(got) < 2 {
		t.Fatalf("the failed re-stamp must be retried: %v", got)
	}
	for i, phase := range got {
		if phase != graph.RestampPhaseRunning {
			t.Fatalf("attempt %d saw phase %q; a re-stamp between retries is running: %v", i, phase, got)
		}
	}
	row, ok := restampRecord(st, "hostile")
	if !ok || !row.RestampFailed() {
		t.Fatalf("retries ran out, so the record must say failed: %+v (held %v)", row, ok)
	}
	if row.RecoveryExhausted() {
		t.Error("a failed re-stamp is not a stopped recovery")
	}
	if !strings.Contains(row.Summary(), "failed") {
		t.Errorf("summary of a failed re-stamp: %q", row.Summary())
	}

	// The cause is fixed and the operator reloads.
	var rerunPhase string
	setRestampReindexHook(t, func(prefix string) error {
		row, _ := restampRecord(st, prefix)
		rerunPhase = row.Phase
		_, err := mi.IndexRepo(prefix)
		return err
	})
	mi.RefreshSlugAssignments()
	waitSlugReconcileIdle(t, mi)
	if rerunPhase != graph.RestampPhaseRunning {
		t.Fatalf("a new pass puts the failed record back to running: %q", rerunPhase)
	}
	if row, ok := restampRecord(st, "hostile"); ok {
		t.Fatalf("the record must end with the successful re-stamp: %+v", row)
	}
	if stale := mi.staleSlugRepos(); len(stale) != 0 {
		t.Fatalf("nothing stale after the re-stamp: %v", stale)
	}
}

// A re-stamp record an earlier process left behind (here a failed one) is
// removed by the first check that finds the stored names already match the
// grant, so it cannot outlive the condition it reports.
func TestRestampRecordLeftByAnEarlierProcessEndsWhenNamesMatch(t *testing.T) {
	mi, st := restampStoreFixture(t, false, func(st *store_sqlite.Store) {
		if err := st.BeginRepoWork(graph.RepoWork{
			RepoPrefix: "hostile",
			Kind:       graph.RepoWorkRestamp,
			Phase:      graph.RestampPhaseFailed,
		}); err != nil {
			t.Fatal(err)
		}
	})
	if _, ok := restampRecord(st, "hostile"); !ok {
		t.Fatal("the record survives the restart until a check runs")
	}
	if stale := mi.staleSlugRepos(); len(stale) != 0 {
		t.Fatalf("hostile's names did not change: %v", stale)
	}
	if row, ok := restampRecord(st, "hostile"); ok {
		t.Fatalf("matching stored names end the leftover record: %+v", row)
	}
}
