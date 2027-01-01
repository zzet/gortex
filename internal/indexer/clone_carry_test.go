//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A delta reports the files holding a changed body (their clone rows are owed
// to the follow-up), carries the clone rows of a file it re-derives unchanged,
// and carries nothing for a path the request names for recomputation.
func TestCloneCarryReportsChangedBodiesAndRecomputesNamedPaths(t *testing.T) {
	ctx := context.Background()
	const producers = "prod/producers.go"
	rename := kindParityEdits()[2] // re-derives prod/producers.go unchanged
	if rename.name != "rename" {
		t.Fatalf("edit 2 is %q, want the rename", rename.name)
	}

	// An unchanged re-derivation carries CloneA's clone_sig and reports nothing.
	repoDir, store := kindParityRepo(t, "clone-carry-unchanged")
	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, false)
	applyKindParityEdit(t, repoDir, rename)
	id, report, err := builder.BuildDirtyLayer(ctx, h.request())
	if err != nil {
		t.Fatal(err)
	}
	view := dirtyChainComposed(t, store, []int64{id})
	if n := view.GetNode(builderRepoPrefix + "/" + producers + "::CloneA"); n == nil || n.Meta[cloneSigMetaKey] == nil {
		t.Fatalf("an unchanged re-derivation did not carry CloneA's clone_sig: %+v", n)
	}
	// The renamed file's function is a new identity, so it is owed; the file
	// re-derived unchanged is not.
	if slices.Contains(report.ChangedBodyFiles, builderRepoPrefix+"/"+producers) ||
		!slices.Contains(report.ChangedBodyFiles, builderRepoPrefix+"/prod/sib_c2.go") {
		t.Fatalf("changed bodies %v, want the renamed file only", report.ChangedBodyFiles)
	}

	// The same edit with the path named for recomputation carries nothing
	// there and reports it as owed.
	repoDir, store = kindParityRepo(t, "clone-carry-recompute")
	builder = builderNewBuilder(store)
	h = newDirtyChainBuilder(t, builder, store, repoDir, false)
	applyKindParityEdit(t, repoDir, rename)
	req := h.request()
	req.RecomputeDerivedPaths = []string{producers}
	id, report, err = builder.BuildDirtyLayer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	view = dirtyChainComposed(t, store, []int64{id})
	if n := view.GetNode(builderRepoPrefix + "/" + producers + "::CloneA"); n == nil || n.Meta[cloneSigMetaKey] != nil {
		t.Fatalf("a path named for recomputation carried CloneA's clone_sig: %+v", n)
	}
	if !slices.Contains(report.ChangedBodyFiles, builderRepoPrefix+"/"+producers) {
		t.Fatalf("changed bodies %v, want %s owed", report.ChangedBodyFiles, producers)
	}

	// A new body in an edited file is reported as owed.
	repoDir, store = kindParityRepo(t, "clone-carry-new-body")
	builder = builderNewBuilder(store)
	h = newDirtyChainBuilder(t, builder, store, repoDir, false)
	src, err := os.ReadFile(filepath.Join(repoDir, producers))
	if err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, repoDir, producers, string(src)+"\n// Fresh is new.\nfunc Fresh(xs []int) int {\n\ttotal := 0\n\tfor _, x := range xs {\n\t\ttotal += x * 3\n\t}\n\treturn total\n}\n")
	_, report, err = builder.BuildDirtyLayer(ctx, h.request())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(report.ChangedBodyFiles, builderRepoPrefix+"/"+producers) {
		t.Fatalf("changed bodies %v, want the file with a new body", report.ChangedBodyFiles)
	}
}

// A generation holding a changed body records graph.similarity incomplete with
// the deferral token; one without keeps the sparse generation's reason.
func TestSimilarityRowCarriesTheDeferralTokenOnlyForChangedBodies(t *testing.T) {
	ctx := context.Background()
	similarityReason := func(t *testing.T, report BuildReport) string {
		t.Helper()
		for _, row := range report.Producers {
			if row.Producer == string(graphview.CapSimilarity) {
				if row.State != store_sqlite.ProducerStateIncomplete {
					t.Fatalf("similarity state %q, want incomplete", row.State)
				}
				return row.Reason
			}
		}
		t.Fatal("no similarity row")
		return ""
	}
	repoDir, store := kindParityRepo(t, "similarity-token-unchanged")
	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, false)
	applyKindParityEdit(t, repoDir, kindParityEdits()[3]) // delete: no body owed
	_, report, err := builder.BuildDirtyLayer(ctx, h.request())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.ChangedBodyFiles) == 0 && similarityReason(t, report) == graphview.ReasonDeferredToFollowup {
		t.Fatal("a generation owing no clone rows carries the deferral token")
	}

	repoDir, store = kindParityRepo(t, "similarity-token-changed")
	builder = builderNewBuilder(store)
	h = newDirtyChainBuilder(t, builder, store, repoDir, false)
	src, err := os.ReadFile(filepath.Join(repoDir, "prod/producers.go"))
	if err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, repoDir, "prod/producers.go", string(src)+"\nfunc Fresh(xs []int) int {\n\ttotal := 0\n\tfor _, x := range xs {\n\t\ttotal += x * 3\n\t}\n\treturn total\n}\n")
	_, report, err = builder.BuildDirtyLayer(ctx, h.request())
	if err != nil {
		t.Fatal(err)
	}
	if got := similarityReason(t, report); got != graphview.ReasonDeferredToFollowup {
		t.Fatalf("similarity reason %q with changed bodies %v, want the deferral token", got, report.ChangedBodyFiles)
	}
}

// Deleting a file and re-adding it unchanged must leave its clone corpus rows
// and node signatures equal to a clean cold build, and a later unrelated save
// must keep them that way.
func TestCloneCarryIncrementalReadd(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	dir := t.TempDir()
	path := filepath.Join(dir, "main.go")
	other := filepath.Join(dir, "other.go")
	writeFile(t, path, cloneRepoSource)
	writeFile(t, other, "package main\nfunc Other() {}\n")
	store := newFTSStore(t)
	_, err := newTestIndexer(store).Index(dir)
	require.NoError(t, err)
	require.Len(t, similarToEdges(store), 2)
	cold := cloneCarryCorpus(t, store)
	require.Len(t, cold, 3)
	for _, row := range cold {
		require.True(t, row.Finalized)
		require.NotEmpty(t, row.Signature)
		require.Positive(t, row.TokenCount)
	}

	// Fresh incremental indexers delete, then re-add, the unchanged file.
	require.NoError(t, os.Remove(path))
	result, err := newTestIndexer(store).IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	require.Equal(t, 1, result.DeletedFileCount)
	require.Nil(t, store.GetNode("main.go::processItems"))
	writeFile(t, path, cloneRepoSource)
	result, err = newTestIndexer(store).IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)

	requireCorpus := func() {
		t.Helper()
		require.Equal(t, cold, cloneCarryCorpus(t, store))
		for _, row := range cold {
			node := store.GetNode(row.NodeID)
			require.NotNil(t, node)
			require.Equal(t, row.Signature, node.Meta[cloneSigMetaKey], row.NodeID)
		}
	}
	clean := newFTSStore(t)
	_, err = newTestIndexer(clean).Index(dir)
	require.NoError(t, err)
	require.Equal(t, cold, cloneCarryCorpus(t, clean))
	requireCorpus()

	// A later save of an unrelated file keeps every restored row and signature.
	bumpMtime(t, other, "package main\nfunc Other() { println(1) }\n")
	result, err = newTestIndexer(store).IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	requireCorpus()
}

// Two functions that are alike through a third one keep their
// semantically_related rows when their file is read again, and lose them when
// one end or the function between them changes.
func TestCloneCarryKeepsRelatedFunctions(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	const (
		items   = "main.go::processItems"
		records = "main.go::processRecords"
		scan    = "main.go::openAndScan"
		other   = "other.go::Other"
	)
	// A new function on top moves the others without changing them.
	moved := strings.Replace(cloneRepoSource, "package main\n", "package main\n\nfunc first() {}\n", 1)
	for _, tc := range []struct {
		name, source string
		want         []string
	}{
		{"unchanged bodies", moved, []string{
			"main.go::openAndScan main.go::processItems 35",
			"main.go::processItems main.go::openAndScan 5",
			"main.go::processItems other.go::Other 5",
			"other.go::Other main.go::processItems 2",
		}},
		{"changed end", strings.Replace(moved, "return rows.Err()", "println()\n\treturn rows.Err()", 1), []string{
			"main.go::processItems other.go::Other 5",
			"other.go::Other main.go::processItems 2",
		}},
		{"changed function between them", strings.Replace(moved, "sum = 0", "sum = -1", 1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "main.go")
			writeFile(t, path, cloneRepoSource)
			writeFile(t, filepath.Join(dir, "other.go"), "package main\nfunc Other() {}\n")
			store := newFTSStore(t)
			_, err := newTestIndexer(store).Index(dir)
			require.NoError(t, err)
			require.Len(t, similarToEdges(store), 2, "processItems and processRecords are alike")
			var rows []*graph.Edge
			link := func(kind graph.EdgeKind, a, b string) {
				from, to := store.GetNode(a), store.GetNode(b)
				require.NotNil(t, from, a)
				require.NotNil(t, to, b)
				rows = append(rows, cloneRelationEdge(kind, from, to, 0.9), cloneRelationEdge(kind, to, from, 0.9))
			}
			link(graph.EdgeSimilarTo, records, scan)
			link(graph.EdgeSimilarTo, records, other)
			link(graph.EdgeSemanticallyRelated, items, scan)
			link(graph.EdgeSemanticallyRelated, items, other)
			store.AddBatch(nil, rows)
			require.Len(t, semanticallyRelatedEdges(store), 4)

			bumpMtime(t, path, tc.source)
			result, err := newTestIndexer(store).IncrementalReindexPaths(dir, nil)
			require.NoError(t, err)
			require.Empty(t, result.FailedFiles)
			require.NotNil(t, store.GetNode("main.go::first"), "the file was not read again")

			var got []string
			for _, e := range semanticallyRelatedEdges(store) {
				got = append(got, fmt.Sprintf("%s %s %d", e.From, e.To, e.Line))
			}
			slices.Sort(got)
			require.Equal(t, tc.want, got)
		})
	}
}

func cloneCarryCorpus(t *testing.T, store graph.Store) []graph.CloneCorpusRow {
	t.Helper()
	rows, err := store.(graph.CloneCorpusPager).CloneCorpusPage("", "", 10)
	require.NoError(t, err)
	require.Less(t, len(rows), 10, "fixture must fit in one corpus page")
	return rows
}
