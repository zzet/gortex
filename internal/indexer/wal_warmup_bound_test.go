package indexer

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// walBoundCorpus is a synthetic Go repository: packages of files whose
// functions call each other inside a file and across files, so the cold
// index, its resolve and a sparse generation build all write real graph rows.
// variant changes every function body, so the generation build rewrites
// every file.
func walBoundCorpus(packages, files, funcs int, variant string) map[string]string {
	tree := make(map[string]string, packages*files+1)
	tree["go.mod"] = "module example.com/walbound\n\ngo 1.22\n"
	for p := range packages {
		for f := range files {
			var b strings.Builder
			fmt.Fprintf(&b, "package p%d\n\n", p)
			for k := range funcs {
				next := fmt.Sprintf("F%d_%d", f, (k+1)%funcs)
				other := fmt.Sprintf("F%d_%d", (f+1)%files, k)
				fmt.Fprintf(&b, "// F%d_%d is generated (%s).\nfunc F%d_%d(x int) int {\n\tif x > %d {\n\t\treturn %s(x-1) + %s(x-2)\n\t}\n\treturn x + %d\n}\n\n",
					f, k, variant, f, k, k, next, other, len(variant)+k)
			}
			fmt.Fprintf(&b, "type T%d struct{ V int }\n\nfunc (t T%d) M%s() int { return F%d_0(t.V) }\n", f, f, variant, f)
			tree[fmt.Sprintf("p%d/f%d.go", p, f)] = b.String()
		}
	}
	return tree
}

// walPeakSampler samples the store's -wal file every few milliseconds on a
// goroutine the case joins, and the log frames appended (frames across
// resets count from the reset, a lower bound).
type walPeakSampler struct {
	store   *store_sqlite.Store
	walPath string
	stop    chan struct{}
	done    sync.WaitGroup

	mu      sync.Mutex
	phase   string
	peak    map[string]int64
	written map[string]int64
}

func startWALPeakSampler(store *store_sqlite.Store, dbPath string) *walPeakSampler {
	s := &walPeakSampler{store: store, walPath: dbPath + "-wal", stop: make(chan struct{}),
		peak: map[string]int64{}, written: map[string]int64{}}
	s.done.Add(1)
	go func() {
		defer s.done.Done()
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		last := store.WALWriteMark()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
			}
			mark := store.WALWriteMark()
			delta := store_sqlite.WALWrittenBetween(last, mark)
			last = mark
			size := int64(0)
			if info, err := os.Stat(s.walPath); err == nil {
				size = info.Size()
			}
			s.mu.Lock()
			s.written[s.phase] += delta.Bytes
			s.peak[s.phase] = max(s.peak[s.phase], size)
			s.mu.Unlock()
		}
	}()
	return s
}

func (s *walPeakSampler) enter(phase string) {
	s.mu.Lock()
	s.phase = phase
	s.mu.Unlock()
}

func (s *walPeakSampler) finish() {
	close(s.stop)
	s.done.Wait()
}

func TestColdIndexAndResolveKeepWALUnderBound(t *testing.T) {
	// The bound sits above the largest single transaction these phases commit
	// (an index seal, a generation chunk: about 20-30 MiB here), since a
	// transaction already inside the gate always writes all its frames.
	const thresholdMB, boundMB = 8, 16
	const bound = int64(boundMB) << 20
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", fmt.Sprint(thresholdMB))
	t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", fmt.Sprint(boundMB))
	packages, files, funcs := 10, 40, 30
	if testing.Short() {
		t.Skip("writes several hundred megabytes of WAL")
	}

	builderIsolateGit(t)
	repoDir := builderTempDir(t, "walbound-repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, walBoundCorpus(packages, files, funcs, "a"))
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	treeA := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	baseDir := builderTempDir(t, "walbound-base")
	builderWriteTree(t, baseDir, walBoundCorpus(packages, files, funcs, "a"))
	builderWriteTree(t, repoDir, walBoundCorpus(packages, files, funcs, "bb"))
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	treeB := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	commitB := builderGit(t, repoDir, "rev-parse", "HEAD")

	dbPath := builderTempDir(t, "walbound-store") + "/walbound.sqlite"
	store := builderOpenStoreAt(t, dbPath)
	t.Cleanup(func() { _ = store.Close() })
	sampler := startWALPeakSampler(store, dbPath)
	var finished atomic.Bool
	t.Cleanup(func() {
		if finished.CompareAndSwap(false, true) {
			sampler.finish()
		}
	})

	// Cold index of the base checkout, with its resolve.
	sampler.enter("cold_index_resolve")
	builderIndex(t, store, baseDir)

	// The dedicated base generation build over every changed file.
	sampler.enter("generation_build")
	changes, err := diffTreeChanges(context.Background(), repoDir, treeA, treeB)
	if err != nil {
		t.Fatalf("diff trees: %v", err)
	}
	target, err := source.NewGitTreeSource(context.Background(), repoDir, treeB)
	if err != nil {
		t.Fatalf("open target tree: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	var windowOpen atomic.Bool
	request := BuildRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-walbound", LayerID: "layer-" + treeB,
			CheckoutID: "checkout-walbound", GenerationKind: CommitLayerGenerationKind,
			TreeOID: treeB, ProvenanceCommitOID: commitB, CreatedAt: time.Now().Unix(),
		},
		Base: store, Target: target, Changes: changes, RootPath: baseDir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		PrePublish: func(context.Context, int64) error {
			_, open := store.InGenerationBulkLoad()
			windowOpen.Store(open)
			return nil
		},
	}
	if _, _, err := builderNewBuilder(store).Build(context.Background(), request); err != nil {
		t.Fatalf("build generation: %v", err)
	}
	finished.Store(true)
	sampler.finish()

	st := store.WALReclaimStats()
	for _, phase := range []string{"cold_index_resolve", "generation_build"} {
		t.Logf("phase=%s written=%d peak=%d bound=%d", phase, sampler.written[phase], sampler.peak[phase], bound)
	}
	t.Logf("reclaim resets=%d observed_peak=%d last=%s/%s", st.Resets, st.ObservedPeakWALBytes, st.LastOutcome, st.LastReason)
	if !windowOpen.Load() {
		t.Fatal("the generation build did not run inside its generation bulk window")
	}
	for _, phase := range []string{"cold_index_resolve", "generation_build"} {
		if w := sampler.written[phase]; w < 10*bound {
			t.Fatalf("phase %s wrote %d bytes of log, want at least ten times the bound (%d): the corpus is too small to test the bound", phase, w, 10*bound)
		}
		if p := sampler.peak[phase]; p > 3*bound {
			t.Fatalf("phase %s: -wal peak %d over three times the bound %d", phase, p, 3*bound)
		}
	}
}
