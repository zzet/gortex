//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A revision sampled before PrePublish is insufficient. Neither unchanged
// Git HEAD nor a byte-identical source after an edit and revert proves that
// the copied rows all came from a single revision.
func TestInitialCopyPublicationRechecksRepository(t *testing.T) {
	for _, scenario := range []string{"unrelated", "source", "revert", "leased", "content"} {
		t.Run(scenario, func(t *testing.T) {
			runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
			core, logs := observer.New(zap.InfoLevel)
			observation.Builder.Logger = zap.New(core)
			indexGenerationZero(t, &observation.Builder, req)
			runtime.leases = graphview.NewLeaseManager()
			s := runtime.store
			state, ok, err := s.GetRepoIndexState(req.RepoPrefix)
			require.NoError(t, err)
			require.True(t, ok)
			require.False(t, state.Dirty)
			id := req.RepoPrefix + "/base.go::Committed"
			before := s.GetNode(id)
			require.NotNil(t, before)
			writeBody := func(body string) error {
				path := req.RepoPrefix + "/base.go"
				return s.ReconcileContentFTSFiles(req.RepoPrefix, []graph.ContentFTSFileReplacement{{
					FilePath: path, Items: []graph.ContentFTSItem{{NodeID: id, FilePath: path, Body: body}},
				}})
			}
			if scenario == "content" {
				require.NoError(t, writeBody("before"))
			}
			var first int64
			observation.PrePublish = func(ctx context.Context, generation int64) error {
				if first != 0 {
					return nil
				}
				first = generation
				if scenario == "unrelated" {
					return s.SetFileMtime("foreign", "other.go", 1)
				}
				if scenario == "content" {
					return writeBody("after")
				}
				if scenario == "leased" {
					t.Cleanup(runtime.leases.Acquire(first).Release)
				}
				replacement := *before
				replacement.Name = "ChangedDuringCopy"
				if err := s.AddBatchChecked([]*graph.Node{&replacement}, nil); err != nil {
					return err
				}
				if scenario == "revert" {
					return s.AddBatchChecked([]*graph.Node{before}, nil)
				}
				return nil
			}
			result, err := publisher.ensureInitial(t.Context(), dedicatedRuntimeObserver(runtime, publisher, observation))
			require.NoError(t, err)
			require.Positive(t, first)
			ready := result.Adoption.GenerationID
			require.Positive(t, ready)
			if scenario == "unrelated" {
				require.Equal(t, first, ready)
				requireClaimedRoutes(t, logs, "copy_generation_zero")
			} else {
				require.NotEqual(t, first, ready)
				requireClaimedRoutes(t, logs, "copy_generation_zero", "reparse_git_tree")
				failed, found, err := s.Catalog().GetViewGeneration(t.Context(), first)
				require.NoError(t, err)
				if scenario == "leased" {
					require.True(t, found)
					require.Equal(t, store_sqlite.ViewGenerationFailed, failed.State)
					require.NotNil(t, s.AtGeneration(first).GetNode(id))
				} else {
					require.False(t, found, "unreferenced failed copy should be retired at replacement")
					require.Empty(t, s.AtGeneration(first).GetRepoNodesLight(req.RepoPrefix))
				}
			}
			node := s.AtGeneration(ready).GetNode(id)
			require.NotNil(t, node)
			require.Equal(t, before.Name, node.Name)
			rec, found, err := s.Catalog().GetDedicatedGraph(t.Context(), req.Identity.GraphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, ready, rec.ActiveGenerationID)
		})
	}
}

func TestInitialCopyPublishesDuringForeignFileSave(t *testing.T) {
	runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
	core, logs := observer.New(zap.InfoLevel)
	b := &observation.Builder
	b.Logger = zap.New(core)
	indexGenerationZero(t, b, req)

	root := t.TempDir()
	builderWriteTree(t, root, map[string]string{
		"go.mod":  "module example.invalid/foreign\n\ngo 1.24\n",
		"edit.go": "package foreign\n\nfunc Use(s string) string { return s }\n",
	})
	s := runtime.store.AtGeneration(0)
	idx := New(s, b.Registry, b.Config, b.Logger)
	defer idx.Close()
	idx.SetRepoPrefix("foreign")
	_, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	const dep = "dep::example.invalid/widget::Decorate"
	const stdlib = "foreign::stdlib::strings::ToUpper"
	require.Nil(t, s.GetNode(dep))
	builderWriteFile(t, root, "edit.go", `package foreign

import (
	"strings"
	"example.invalid/widget"
)

func Use(s string) string { return widget.Decorate(strings.ToUpper(s)) }
`)

	// Queue the actual save behind page two. Its first write makes the
	// page yield; join the rest of the save outside the writer gate before
	// the copy rechecks its witness and retries that page.
	var steps int
	var saveErr error
	saved := make(chan struct{})
	restore := s.SetInitialCopyHookForTest(func(ctx context.Context) {
		steps++
		if steps != 2 {
			return
		}
		go func() {
			saveErr = idx.IndexFile("edit.go")
			close(saved)
		}()
		select {
		case <-ctx.Done():
		case <-saved:
		}
	})
	defer restore()
	ctx := withFirstCopySettled(t.Context(), func() {
		if steps == 2 {
			<-saved
		}
	})
	result, err := publisher.ensureInitial(ctx, dedicatedRuntimeObserver(runtime, publisher, observation))
	require.GreaterOrEqual(t, steps, 2)
	<-saved
	require.NoError(t, saveErr)
	require.NoError(t, err)
	requireClaimedRoutes(t, logs, "copy_generation_zero")
	require.NotEmpty(t, logs.FilterMessage("initial committed base copy yielded a page").All())

	stub := s.GetNode(dep)
	require.NotNil(t, stub)
	require.Empty(t, stub.RepoPrefix)
	var calls []string
	for _, edge := range s.GetOutEdges("foreign/edit.go::Use") {
		if edge.Kind != graph.EdgeCalls {
			continue
		}
		// External-call synthesis redirects the edge to a package node
		// but preserves the dependency symbol that the save materialized.
		target := edge.To
		if symbol, ok := edge.Meta["go_extern_target"].(string); ok {
			target = symbol
		}
		calls = append(calls, target)
	}
	require.Contains(t, calls, dep)
	require.Contains(t, calls, stdlib)
	ready := result.Adoption.GenerationID
	require.Positive(t, ready)
	base := s.AtGeneration(ready)
	require.NotNil(t, base.GetNode(req.RepoPrefix+"/base.go::Committed"))
	require.Nil(t, base.GetNode(dep))
	require.Nil(t, base.GetNode(stdlib))
}

// A reparse may have flushed a late failure key before writing any graph
// rows. Such a key must never be used as the cursor of a new source page.
func TestInitialCopyReplacesSidecarOnlyReservation(t *testing.T) {
	runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
	core, logs := observer.New(zap.InfoLevel)
	observation.Builder.Logger = zap.New(core)
	indexGenerationZero(t, &observation.Builder, req)
	ctx := t.Context()
	catalog := runtime.store.Catalog()
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{Authority: publisher.authority, Identity: observation.Identity})
	require.NoError(t, err)
	interrupted, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "interrupted", ProvenanceCommitOID: observation.ProvenanceCommitOID, CreatedAt: observation.CreatedAt})
	require.NoError(t, err)
	target, err := runtime.store.AtManagedGeneration(interrupted.GenerationID)
	require.NoError(t, err)
	require.NoError(t, target.ReplaceFileIndexFailures(req.RepoPrefix, []graph.FileIndexFailure{{Path: "z.go", Error: "interrupted blob read"}}))
	require.Empty(t, target.AllNodes())
	require.Empty(t, target.AllEdges())
	result, err := publisher.ensureInitial(ctx, dedicatedRuntimeObserver(runtime, publisher, observation))
	require.NoError(t, err)
	requireClaimedRoutes(t, logs, "copy_generation_zero", "reparse_git_tree")
	require.NotEqual(t, interrupted.GenerationID, result.Adoption.GenerationID)
	ready := runtime.store.AtGeneration(result.Adoption.GenerationID)
	require.NotNil(t, ready.GetNode(req.RepoPrefix+"/base.go::Committed"))
	failures, err := ready.FileIndexFailuresForRepo(req.RepoPrefix)
	require.NoError(t, err)
	require.Empty(t, failures)
	_, found, err := catalog.GetViewGeneration(ctx, interrupted.GenerationID)
	require.NoError(t, err)
	require.False(t, found)
}
