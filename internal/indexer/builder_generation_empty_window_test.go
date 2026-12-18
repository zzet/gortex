//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// emptyLayerFixture is a base corpus at tree A and a request for a commit
// layer at the same tree: no changes, so the build plans no file to index.
type emptyLayerFixture struct {
	store   *store_sqlite.Store
	builder *SparseGenerationBuilder
	repoDir string
	baseDir string
	treeA   string
	commitA string
}

func newEmptyLayerFixture(t testing.TB) emptyLayerFixture {
	t.Helper()
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "empty-layer-repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, builderTreeA())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	treeA := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	commitA := builderGit(t, repoDir, "rev-parse", "HEAD")

	baseDir := builderTempDir(t, "empty-layer-base")
	builderWriteTree(t, baseDir, builderTreeA())
	store := builderOpenStore(t, "empty-layer-base")
	builderIndex(t, store, baseDir)
	return emptyLayerFixture{
		store: store, builder: builderNewBuilder(store),
		repoDir: repoDir, baseDir: baseDir, treeA: treeA, commitA: commitA,
	}
}

// request is a no-change commit layer; layer names a distinct layer so
// repeated builds do not coalesce onto one published generation.
func (f emptyLayerFixture) request(t testing.TB, layer string) BuildRequest {
	t.Helper()
	target, err := source.NewGitTreeSource(context.Background(), f.repoDir, f.treeA)
	if err != nil {
		t.Fatalf("open target tree: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	return BuildRequest{
		Identity: GenerationIdentity{
			OwnerKind:           "dedicated_graph",
			GraphID:             "graph-empty-layer",
			LayerID:             layer,
			CheckoutID:          "checkout-empty-layer",
			GenerationKind:      CommitLayerGenerationKind,
			TreeOID:             f.treeA,
			ProvenanceCommitOID: f.commitA,
			CreatedAt:           time.Now().Unix(),
		},
		Base:        f.store,
		Target:      target,
		RootPath:    f.baseDir,
		RepoPrefix:  builderRepoPrefix,
		WorkspaceID: builderRepoPrefix,
		ProjectID:   builderRepoPrefix,
	}
}

// TestEmptyLayerBuildDoesNotOpenTheBulkWindow: a layer with no file to index
// writes no payload rows, so it must not take the generation bulk window (and
// the store's checkpoint lease and pinned writer that come with it).
func TestEmptyLayerBuildDoesNotOpenTheBulkWindow(t *testing.T) {
	fixture := newEmptyLayerFixture(t)
	req := fixture.request(t, "empty-layer")
	prePublishRan := false
	req.PrePublish = func(context.Context, int64) error {
		prePublishRan = true
		if active, open := fixture.store.InGenerationBulkLoad(); open {
			return fmt.Errorf("empty layer opened the bulk window for generation %d", active)
		}
		return nil
	}
	generationID, report, err := fixture.builder.Build(context.Background(), req)
	if err != nil {
		t.Fatalf("build empty layer: %v", err)
	}
	if !prePublishRan {
		t.Fatal("pre-publish hook did not run")
	}
	if generationID == 0 || report.GenerationID != generationID {
		t.Fatalf("generation = %d, report generation = %d", generationID, report.GenerationID)
	}
	if len(report.IndexedPaths) != 0 || report.ChangedFiles != 0 {
		t.Fatalf("fixture is not empty: indexed %v, changed %d", report.IndexedPaths, report.ChangedFiles)
	}
}

// TestDeletionOnlyLayerBuildOpensTheBulkWindow: a layer that only deletes
// files still writes delete masks and orphaned pathless-stub tombstones
// proportional to the deletion, so it must keep the generation bulk window.
func TestDeletionOnlyLayerBuildOpensTheBulkWindow(t *testing.T) {
	fixture := newEmptyLayerFixture(t)
	builderGit(t, fixture.repoDir, "rm", "gone.go")
	builderGit(t, fixture.repoDir, "commit", "-m", "delete gone.go")
	treeDel := builderGit(t, fixture.repoDir, "rev-parse", "HEAD^{tree}")
	commitDel := builderGit(t, fixture.repoDir, "rev-parse", "HEAD")

	target, err := source.NewGitTreeSource(context.Background(), fixture.repoDir, treeDel)
	if err != nil {
		t.Fatalf("open deletion target tree: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })

	req := fixture.request(t, "deletion-only-layer")
	req.Identity.TreeOID = treeDel
	req.Identity.ProvenanceCommitOID = commitDel
	req.Target = target
	req.Changes = []LayerPathChange{{Path: "gone.go", Kind: LayerPathDeleted}}
	prePublishRan := false
	req.PrePublish = func(_ context.Context, genID int64) error {
		prePublishRan = true
		active, open := fixture.store.InGenerationBulkLoad()
		if !open || active != genID {
			return fmt.Errorf("deletion-only layer bulk window open=%v active=%d, want open=true active=%d", open, active, genID)
		}
		return nil
	}
	generationID, report, err := fixture.builder.Build(context.Background(), req)
	if err != nil {
		t.Fatalf("build deletion-only layer: %v", err)
	}
	if !prePublishRan {
		t.Fatal("pre-publish hook did not run")
	}
	if generationID == 0 || report.GenerationID != generationID {
		t.Fatalf("generation = %d, report generation = %d", generationID, report.GenerationID)
	}
	if len(report.IndexedPaths) != 0 || report.DeletedFiles == 0 {
		t.Fatalf("fixture is not deletion-only: indexed=%v deleted=%d", report.IndexedPaths, report.DeletedFiles)
	}
}

// BenchmarkEmptyLayerBuild times one no-change layer build. "idle" builds
// on a quiet store. "beside_window_churn" builds while another goroutine
// keeps opening and closing a generation bulk window on a second generation,
// as concurrent builds do: each open holds the store's checkpoint lease for a
// moment before it installs its writer, and a build that opens its own window
// meanwhile is refused and pauses before it retries. failed/op counts
// builds that gave up on the window and failed.
func BenchmarkEmptyLayerBuild(b *testing.B) {
	for _, churn := range []bool{false, true} {
		name := "idle"
		if churn {
			name = "beside_window_churn"
		}
		b.Run(name, func(b *testing.B) {
			fixture := newEmptyLayerFixture(b)
			stop := func() {}
			if churn {
				other := fixture.request(b, "churn-layer")
				otherID, _, err := fixture.store.BeginPayloadGeneration(context.Background(), payloadRequestForBuild(other))
				if err != nil {
					b.Fatalf("begin churn generation: %v", err)
				}
				done := make(chan struct{})
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					for {
						select {
						case <-done:
							return
						default:
						}
						opened, err := fixture.store.BeginGenerationBulkLoad(otherID)
						if err == nil && opened {
							_ = fixture.store.EndGenerationBulkLoadFor(otherID)
						}
					}
				}()
				stop = func() { close(done); <-finished }
			}
			failed := 0
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := fixture.request(b, fmt.Sprintf("empty-layer-%s-%d", name, i))
				if _, _, err := fixture.builder.Build(context.Background(), req); err != nil {
					failed++
					b.Logf("build empty layer: %v", err)
				}
			}
			b.StopTimer()
			stop()
			b.ReportMetric(float64(failed)/float64(b.N), "failed/op")
		})
	}
}
