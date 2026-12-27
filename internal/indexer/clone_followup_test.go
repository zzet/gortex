//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
)

const cloneFollowupOtherBody = `	product := 1
	for i, x := range xs {
		if x < 0 {
			product -= x * (i + 7)
		} else {
			product += x + i + 11
		}
		if product > 10000 {
			product = product / 3
		}
	}
	return product
`

func cloneFollowupTree(body string) map[string]string {
	tree := kindParityTree()
	old := "func CloneB(xs []int) int {\n" + kindParityCloneBody + "}\n\n"
	if !strings.Contains(tree["prod/producers.go"], old) {
		panic("kind-parity CloneB fixture changed")
	}
	tree["prod/producers.go"] = strings.Replace(tree["prod/producers.go"], old, "", 1)
	tree["prod/clone_b.go"] = cloneFollowupBSource(body)
	tree["extra/stable.go"] = "package extra\n\nfunc StableA(xs []int) int {\n" + cloneFollowupOtherBody +
		"}\n\nfunc StableB(xs []int) int {\n" + cloneFollowupOtherBody + "}\n"
	return tree
}

func cloneFollowupBSource(body string) string {
	return "package prod\n\nfunc CloneB(xs []int) int {\n" + body + "}\n"
}

func cloneFollowupPairEdges(reader graph.Reader, a, b string) []string {
	var got []string
	for edge := range reader.EdgesByKind(graph.EdgeSimilarTo) {
		if edge == nil || (edge.From != a && edge.From != b) || (edge.To != a && edge.To != b) {
			continue
		}
		got = append(got, fmt.Sprintf("%s>%s@%s:%d", edge.From, edge.To, edge.FilePath, edge.Line))
	}
	sort.Strings(got)
	return got
}

func cloneFollowupAllRelations(reader graph.Reader) []string {
	var out []string
	for _, kind := range []graph.EdgeKind{graph.EdgeSimilarTo, graph.EdgeSemanticallyRelated} {
		for edge := range reader.EdgesByKind(kind) {
			if cloneFollowupDerivedEdge(edge) {
				out = append(out, fmt.Sprintf("%s|%s>%s@%s:%d|%g", kind, edge.From, edge.To,
					edge.FilePath, edge.Line, edge.Confidence))
			}
		}
	}
	sort.Strings(out)
	return out
}

func cloneFollowupCorpusRow(t *testing.T, store *store_sqlite.Store, id string) graph.CloneCorpusRow {
	t.Helper()
	after := ""
	for {
		page, err := store.CloneCorpusPage(builderRepoPrefix, after, cloneCorpusFinalizeBatch)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page {
			if row.NodeID == id {
				return row
			}
		}
		if len(page) < cloneCorpusFinalizeBatch {
			break
		}
		after = page[len(page)-1].NodeID
	}
	t.Fatalf("clone corpus row %s absent", id)
	return graph.CloneCorpusRow{}
}

// The follow-up must compare a changed body with a clone partner that lives
// outside its file mask. Creation needs both directed edges; removal must
// hide the old partner-to-changed reverse edge as well.
func TestEnrichmentFollowupCloneCrossFilePairs(t *testing.T) {
	for _, tc := range []struct {
		name, before, after    string
		beforeEdges, wantEdges int
	}{
		{name: "create", before: cloneFollowupOtherBody, after: kindParityCloneBody, beforeEdges: 0, wantEdges: 2},
		{name: "remove", before: kindParityCloneBody, after: cloneFollowupOtherBody, beforeEdges: 2, wantEdges: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
			f, c, mgr := semanticChainFixtureProduct(t, cloneFollowupTree(tc.before))
			c.followup.quiet = -1
			coordinatorReconcile(t, c)
			ctx := context.Background()
			a := builderGraphPath(builderRepoPrefix, "prod/producers.go") + "::CloneA"
			b := builderGraphPath(builderRepoPrefix, "prod/clone_b.go") + "::CloneB"
			stableA := builderGraphPath(builderRepoPrefix, "extra/stable.go") + "::StableA"
			stableB := builderGraphPath(builderRepoPrefix, "extra/stable.go") + "::StableB"
			initial := chainMaterialize(t, f)
			if got := cloneFollowupPairEdges(initial.Reader, a, b); len(got) != tc.beforeEdges {
				initial.Close()
				t.Fatalf("initial directed clone edges = %v, want %d", got, tc.beforeEdges)
			}
			if got := cloneFollowupPairEdges(initial.Reader, stableA, stableB); len(got) != 2 {
				initial.Close()
				t.Fatalf("stable clone fixture has %d directed edges, want 2: %v", len(got), got)
			}
			initial.Close()
			builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(tc.after))
			coordinatorReconcile(t, c)
			debt, _, err := c.PendingDerived(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !containsString(debt[graphview.CapSimilarity].Paths, builderGraphPath(builderRepoPrefix, "prod/clone_b.go")) {
				t.Fatalf("changed clone file has no similarity debt: %+v", debt)
			}
			if outcome := c.runEnrichmentFollowup(ctx); outcome != followupLanded {
				t.Fatalf("follow-up: %s", outcome)
			}

			view := chainMaterialize(t, f)
			defer view.Close()
			clean := builderOpenStore(t, "clone-followup-cross-file-"+tc.name)
			builderIndexSemantic(mgr)(t, clean, f.worktree)
			want := cloneFollowupPairEdges(clean, a, b)
			got := cloneFollowupPairEdges(view.Reader, a, b)
			if len(want) != tc.wantEdges || len(got) != len(want) {
				t.Fatalf("directed clone edges: clean=%v composed=%v; want %d", want, got, tc.wantEdges)
			}
			for _, edge := range want {
				if !containsString(got, edge) {
					t.Errorf("composed clone edges %v omit clean edge %s", got, edge)
				}
			}
			for _, edge := range got {
				if !containsString(want, edge) {
					t.Errorf("composed clone edges %v retain stale edge %s", got, edge)
				}
			}
			if actual, expected := cloneFollowupAllRelations(view.Reader), cloneFollowupAllRelations(clean); !reflect.DeepEqual(actual, expected) {
				t.Errorf("clone-derived relations: composed=%v clean=%v", actual, expected)
			}
			for _, id := range []string{a, b} {
				actual, expected := view.Reader.GetNode(id), clean.GetNode(id)
				if actual == nil || expected == nil {
					t.Fatalf("clone endpoint %s missing: composed=%v clean=%v", id, actual, expected)
				}
				if actual.Meta[cloneSigMetaKey] != expected.Meta[cloneSigMetaKey] {
					t.Errorf("%s clone_sig: composed=%v clean=%v", id, actual.Meta[cloneSigMetaKey], expected.Meta[cloneSigMetaKey])
				}
			}
			followup := f.store.AtGeneration(f.route().DirtyGenerationID)
			repoNodes := followup.RepoMemoryEstimate(builderRepoPrefix).NodeCount
			if state, found, err := followup.GetRepoIndexState(builderRepoPrefix); err != nil {
				t.Fatal(err)
			} else if !found || state.NodeCount != repoNodes {
				t.Errorf("follow-up repo node count: index state=%d found=%t repo=%d generation=%d",
					state.NodeCount, found, repoNodes, followup.NodeCount())
			}
			fromFollowup := cloneFollowupCorpusRow(t, followup, b)
			fromClean := cloneFollowupCorpusRow(t, clean, b)
			if !fromFollowup.Finalized || fromFollowup.Signature != fromClean.Signature || fromFollowup.TokenCount != fromClean.TokenCount {
				t.Errorf("CloneB corpus row: follow-up=%+v clean=%+v", fromFollowup, fromClean)
			}
			masks, err := followup.FileMasksContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, mask := range masks {
				if mask.FilePath == builderGraphPath(builderRepoPrefix, "prod/producers.go") ||
					mask.FilePath == builderGraphPath(builderRepoPrefix, "prod/sib_e.go") ||
					mask.FilePath == builderGraphPath(builderRepoPrefix, "extra/stable.go") {
					t.Errorf("follow-up claimed untouched file %s", mask.FilePath)
				}
			}
			states, err := followup.ProducerStates()
			if err != nil {
				t.Fatal(err)
			}
			complete := false
			for _, row := range states {
				if row.Producer == string(graphview.CapSimilarity) && row.State == store_sqlite.ProducerStateComplete {
					complete = true
				}
			}
			if !complete {
				t.Errorf("follow-up did not declare graph.similarity complete: %+v", states)
			}
			if after, _, err := c.PendingDerived(ctx); err != nil || len(after[graphview.CapSimilarity].Paths) > 0 {
				t.Errorf("similarity debt after successful follow-up = %+v, %v", after, err)
			}
		})
	}
}

// The follow-up holds the lane every worktree build waits for, so it reads the
// view's functions and methods and never lists the whole repository. The narrow
// read must still be the composed view's: a body the worktree changed, one it
// added and none it deleted, whether a published layer or the delta itself
// carries the edit.
func TestEnrichmentFollowupReadsOnlyVisibleBodies(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
	f, c, mgr := semanticChainFixtureProduct(t, cloneFollowupTree(cloneFollowupOtherBody))
	c.followup.quiet = -1
	coordinatorReconcile(t, c)
	ctx := t.Context()
	stable := func(name string) string {
		return "package extra\n\nfunc " + name + "(xs []int) int {\n" + cloneFollowupOtherBody + "}\n"
	}
	builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(kindParityCloneBody))
	builderWriteFile(t, f.worktree, "extra/stable.go", stable("StableA")) // StableB is gone
	builderWriteFile(t, f.worktree, "extra/added.go", stable("StableC"))
	coordinatorReconcile(t, c)
	recordLastEditDelta(nil)
	if outcome := c.runEnrichmentFollowup(ctx); outcome != followupLanded {
		t.Fatalf("follow-up: %s", outcome)
	}
	if report := LastEditDeltaReport(); report == nil {
		t.Fatal("the follow-up was not built as an edit delta")
	} else if len(report.SlowReads) > 0 {
		t.Errorf("the follow-up scanned the whole view: %v", report.SlowReads)
	}

	view := chainMaterialize(t, f)
	defer view.Close()
	clean := builderOpenStore(t, "clone-followup-visible-bodies")
	builderIndexSemantic(mgr)(t, clean, f.worktree)
	if got, want := cloneFollowupAllRelations(view.Reader), cloneFollowupAllRelations(clean); len(want) == 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("clone relations after a change, a delete and an add: composed=%v clean=%v", got, want)
	}

	dw := graph.NewDeltaWriter(view.Reader, nil)
	id := func(path, name string) string { return builderGraphPath(builderRepoPrefix, path) + "::" + name }
	assertBodies := func(label string, present, absent []string) {
		t.Helper()
		nodes, err := dw.NodesInScopeContext(ctx, []string{builderRepoPrefix}, nil, graph.KindFunction, graph.KindMethod)
		if err != nil {
			t.Fatal(err)
		}
		got, want := map[string]*graph.Node{}, map[string]*graph.Node{}
		methods := 0
		for _, n := range nodes {
			got[n.ID] = n
			if n.Kind == graph.KindMethod {
				methods++
			}
		}
		for _, n := range dw.GetRepoNodes(builderRepoPrefix) {
			if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
				want[n.ID] = n
			}
		}
		if len(nodes) != len(want) || methods == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %d bodies (%d methods), the repository listing has %d", label, len(nodes), methods, len(want))
		}
		for _, n := range present {
			if got[n] == nil {
				t.Errorf("%s: %s is missing", label, n)
			}
		}
		for _, n := range absent {
			if got[n] != nil {
				t.Errorf("%s: %s is still listed", label, n)
			}
		}
	}
	changed, added, deleted := id("prod/clone_b.go", "CloneB"), id("extra/added.go", "StableC"), id("extra/stable.go", "StableB")
	assertBodies("published layers", []string{changed, added}, []string{deleted})

	// The same three edits held by the delta itself, over those layers.
	kept := *view.Reader.GetNode(id("extra/stable.go", "StableA"))
	kept.StartLine += 7
	fresh := kept
	fresh.ID, fresh.Name = id("extra/stable.go", "StableD"), "StableD"
	dw.EvictFiles([]string{builderGraphPath(builderRepoPrefix, "extra/stable.go"), builderGraphPath(builderRepoPrefix, "extra/added.go")})
	dw.AddBatch([]*graph.Node{&kept, &fresh}, nil)
	assertBodies("own rows", []string{changed, kept.ID, fresh.ID}, []string{added, deleted})
}

// Motion defers semantic work on a sparse manifest build. A subsequent
// ordinary edit can owe a clone pass before the checkout settles.
func TestEnrichmentFollowupManifestAfterMotion(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"semantic_only", cloneFollowupOtherBody, ""},
		{"create_clone", cloneFollowupOtherBody, kindParityCloneBody},
		{"remove_clone", kindParityCloneBody, cloneFollowupOtherBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "off")
			mixed := tc.after != ""
			tree := cloneFollowupTree(tc.before)
			tree["package.json"] = `{"name":"before"}`
			tree["obsolete.go"] = "package main\n\nfunc Obsolete() {}\n"
			f, c, mgr := semanticChainFixtureProduct(t, tree)
			c.followup.quiet = -1
			coordinatorReconcile(t, c)
			ctx := context.Background()
			c.noteBuildMotion()
			applyKindParityEdit(t, f.worktree, kindParityEdit{
				write: map[string]string{
					"package.json":        `{"name":"after"}`,
					"nested/package.json": `{"name":"nested"}`,
				},
				drop: []string{"obsolete.go"},
			})
			coordinatorReconcile(t, c)
			manifest := builderGraphPath(builderRepoPrefix, "package.json")
			debt, _, err := c.PendingDerived(ctx)
			if err != nil || !containsString(debt[graphview.CapSemantic].Paths, manifest) || len(debt[graphview.CapSimilarity].Paths) != 0 {
				t.Fatalf("sparse manifest should owe only semantic work: %+v, %v", debt, err)
			}
			if mixed {
				builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(tc.after))
				coordinatorReconcile(t, c)
				debt, _, err = c.PendingDerived(ctx)
				if err != nil || !containsString(debt[graphview.CapSemantic].Paths, manifest) ||
					!containsString(debt[graphview.CapSimilarity].Paths, builderGraphPath(builderRepoPrefix, "prod/clone_b.go")) {
					t.Fatalf("missing mixed producer debt: %+v, %v", debt, err)
				}
			}
			if outcome := c.runEnrichmentFollowup(ctx); outcome != followupLanded {
				t.Fatalf("manifest follow-up: %s", outcome)
			}
			after, top, err := c.PendingDerived(ctx)
			if err != nil || len(after) != 0 || c.enrichmentDeferredByMotion() {
				t.Fatalf("after landing: debt=%+v motion=%t err=%v", after, c.enrichmentDeferredByMotion(), err)
			}
			layers, err := c.derivedDebtLayers(ctx, top)
			if err != nil {
				t.Fatal(err)
			}
			landed := layers[len(layers)-1]
			for _, path := range []string{manifest, builderGraphPath(builderRepoPrefix, "nested/package.json")} {
				if !containsString(landed.covered, path) {
					t.Fatalf("landed generation does not cover %s: %v", path, landed.covered)
				}
			}
			similarity := landed.rows[string(graphview.CapSimilarity)]
			if mixed {
				if similarity.State != store_sqlite.ProducerStateComplete {
					t.Fatalf("composed clone pass not complete: %+v", similarity)
				}
			} else if similarity.State != store_sqlite.ProducerStateIncomplete || similarity.Reason == graphview.ReasonDeferredToFollowup {
				t.Fatalf("semantic replay changed sparse similarity into completion or debt: %+v", similarity)
			}
			view := chainMaterialize(t, f)
			defer view.Close()
			if view.Reader.GetNode(builderGraphPath(builderRepoPrefix, "obsolete.go")+"::Obsolete") != nil {
				t.Fatal("follow-up restored a deleted file")
			}
			if got := view.Completeness.State(graphview.CapSemantic); got != graphview.StateComplete {
				t.Fatalf("semantic state after follow-up: %s", got)
			}
			if mixed {
				clean := builderOpenStore(t, "manifest-clone-clean")
				builderIndexSemantic(mgr)(t, clean, f.worktree)
				if got, want := cloneFollowupAllRelations(view.Reader), cloneFollowupAllRelations(clean); !reflect.DeepEqual(got, want) {
					t.Errorf("clone relations after manifest: composed=%v clean=%v", got, want)
				}
				for _, endpoint := range []string{"prod/producers.go::CloneA", "prod/clone_b.go::CloneB"} {
					id := builderGraphPath(builderRepoPrefix, endpoint)
					got, want := view.Reader.GetNode(id), clean.GetNode(id)
					if got == nil || want == nil || got.Meta[cloneSigMetaKey] != want.Meta[cloneSigMetaKey] {
						t.Errorf("clone signature %s: composed=%v clean=%v", id, got, want)
					}
				}
			}
			for range 2 {
				coordinatorReconcile(t, c)
				if outcome := c.runEnrichmentFollowup(ctx); outcome != followupNotNeeded || f.route().DirtyGenerationID != top {
					t.Fatalf("settled checkout retried manifest work: %s, route=%+v", outcome, f.route())
				}
			}
		})
	}
}

func TestEnrichmentFollowupManifestProjectionRecovery(t *testing.T) {
	for _, recovery := range []string{"same_route", "new_route"} {
		t.Run(recovery, func(t *testing.T) {
			t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
			// Corrupt an untouched package: the sparse pass can repair the
			// sidecar of any file it happens to rederive itself.
			tree := cloneFollowupTree(cloneFollowupOtherBody)
			tree["other/donor.go"] = `package other
func Donor(xs []string) map[string]int {
	counts := make(map[string]int)
	for _, x := range xs {
		switch x {
		case "", "skip":
			continue
		default:
			counts[x]++
		}
	}
	return counts
}
`
			f, c, _ := semanticChainFixtureProduct(t, tree)
			c.followup.quiet = -1
			coordinatorReconcile(t, c)
			builderWriteFile(t, f.worktree, "package.json", `{"name":"example"}`)
			coordinatorReconcile(t, c)
			builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(kindParityCloneBody))
			coordinatorReconcile(t, c)

			ctx := t.Context()
			owed, top, err := c.PendingDerived(ctx)
			if err != nil || !containsString(owed[graphview.CapSemantic].Paths, builderGraphPath(builderRepoPrefix, "package.json")) ||
				!containsString(owed[graphview.CapSimilarity].Paths, builderGraphPath(builderRepoPrefix, "prod/clone_b.go")) {
				t.Fatalf("expected mixed debt: %+v, %v", owed, err)
			}
			donor := builderGraphPath(builderRepoPrefix, "other/donor.go") + "::Donor"
			row := cloneFollowupCorpusRow(t, f.store, donor)
			if err := f.store.DeleteCloneShingles([]string{donor}); err != nil {
				t.Fatal(err)
			}
			if got := c.runEnrichmentFollowup(ctx); got != followupFailed {
				t.Fatalf("incomplete corpus: %s", got)
			}
			generations := len(f.generations())
			for range 2 {
				coordinatorReconcile(t, c)
				if got := c.runEnrichmentFollowup(ctx); got != followupBackingOff {
					t.Fatalf("settled cycle with unchanged corpus: %s", got)
				}
			}
			if len(f.generations()) != generations {
				t.Fatal("settled cycles rebuilt the failed generation")
			}
			if debt, current, err := c.PendingDerived(ctx); err != nil || current != top || !reflect.DeepEqual(debt, owed) {
				t.Fatalf("failed projection changed route or debt: top=%d, debt=%+v, err=%v", current, debt, err)
			}

			if err := f.store.BulkSetCloneCorpus(builderRepoPrefix, []graph.CloneCorpusRow{row}); err != nil {
				t.Fatal(err)
			}
			if recovery == "new_route" {
				builderWriteFile(t, f.worktree, "other.go", "package main\n\nconst Other = 42\n")
				coordinatorReconcile(t, c)
			} else {
				// Advance the isolated coordinator past its retry deadline.
				c.followup.cloneRetryAfter = time.Time{}
			}
			if got := c.runEnrichmentFollowup(ctx); got != followupLanded {
				t.Fatalf("repaired corpus: %s", got)
			}
			if debt, _, err := c.PendingDerived(ctx); err != nil || len(debt) != 0 {
				t.Fatalf("after recovery: %+v, %v", debt, err)
			}
			view := chainMaterialize(t, f)
			defer view.Close()
			a := builderGraphPath(builderRepoPrefix, "prod/producers.go") + "::CloneA"
			b := builderGraphPath(builderRepoPrefix, "prod/clone_b.go") + "::CloneB"
			if got := cloneFollowupPairEdges(view.Reader, a, b); len(got) != 2 {
				t.Fatalf("missing directed clone pair after recovery: %v", got)
			}
		})
	}
}

// A changed file stops emitting a shared string. Too many possible emitters
// force an actual delta refusal, without a manifest in the change set.
func TestEnrichmentFollowupRefusedDeltaPromotesContextPartner(t *testing.T) {
	tree := sharedRowsTree()
	delete(tree, "b/b.go")
	for i := 0; i <= editDeltaSharedEmitterExtractions; i++ {
		tree[fmt.Sprintf("noise/file%d.go", i)] = "package noise\n\n// boom\n"
	}
	tree["prod/partner.go"] = "package prod\n\nfunc CloneA(xs []int) int {\n" + kindParityCloneBody + "}\n"
	tree["prod/clone_b.go"] = cloneFollowupBSource("\treturn 1\n")
	tree["other/twin.go"] = "package other\n\nfunc Twin(xs []int) int {\n" + cloneFollowupOtherBody + "}\n"
	f, c, _ := semanticChainFixtureProduct(t, tree)
	out := coordinatorReconcile(t, c)
	ctx := t.Context()
	partner := builderGraphPath(builderRepoPrefix, "prod/partner.go")
	a := partner + "::CloneA"
	// A pending signature makes the projection write an identity override
	// even though this partner's file is only read to resolve the new call.
	row := cloneFollowupCorpusRow(t, f.store, a)
	// Upserting the same shingles otherwise preserves the old signature.
	if err := f.store.DeleteCloneShingles([]string{a}); err != nil {
		t.Fatal(err)
	}
	row.Finalized, row.Signature = false, ""
	if err := f.store.BulkSetCloneCorpus(builderRepoPrefix, []graph.CloneCorpusRow{row}); err != nil {
		t.Fatal(err)
	}
	base, release, err := c.generationLayerReader(ctx, out.CommitGenerationID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	builderWriteFile(t, f.worktree, "a/a.go", strings.Replace(tree["a/a.go"], "boom", "changed", 1))
	builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(cloneFollowupOtherBody)+
		"\nfunc UsePartner(xs []int) int { return CloneA(xs) }\n")
	target, err := source.NewFilesystemSource(f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	sample, err := c.sampler.Sample(ctx)
	if err != nil {
		t.Fatal(err)
	}
	identity := StampDirtyLayerIdentity(c.dirtyIdentity(f.graphID, out.CommitGenerationID), sample)
	generation, report, err := c.builder.buildWorkingTreeLayer(ctx, BuildRequest{
		Identity: identity, Base: base, Target: target, RootPath: f.worktree,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		Changes: []LayerPathChange{
			{Path: "a/a.go", Kind: LayerPathModified},
			{Path: "prod/clone_b.go", Kind: LayerPathModified},
		},
		followup: true, RecomputeDerivedPaths: []string{"prod/clone_b.go"},
		Enrich: &EnrichmentStage{CheckoutID: identity.CheckoutID, Fingerprint: identity.LowerViewFingerprint},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(report.ClosureDeclaredPaths, "prod/partner.go") {
		t.Fatalf("sparse fallback did not read the partner as declared context: %v", report.ClosureDeclaredPaths)
	}
	handle := f.store.AtGeneration(generation)
	masks, err := handle.FileMasksContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, mask := range masks {
		if mask.FilePath == partner {
			t.Fatalf("partner identity conflicts with file mask: %+v", mask)
		}
	}
	claims, err := handle.NodeIdentityMasksContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	claimed := false
	for _, claim := range claims {
		if claim.NodeID == a && claim.Kind == store_sqlite.NodeIdentityMaskReplace {
			claimed = true
		}
	}
	if !claimed || !cloneFollowupCorpusRow(t, handle, a).Finalized {
		t.Fatalf("partner signature not finalized under an identity claim: %+v", claims)
	}
	layer, err := graphview.NewGenerationLayerContext(ctx, handle)
	if err != nil {
		t.Fatal(err)
	}
	if layer.OwnsOutEdges(a) {
		t.Fatal("signature-only override took over the context partner's adjacency")
	}
	view := graph.NewOverlaidViewWithLayer(base, layer)
	b := builderGraphPath(builderRepoPrefix, "prod/clone_b.go") + "::CloneB"
	twin := builderGraphPath(builderRepoPrefix, "other/twin.go") + "::Twin"
	if got := cloneFollowupPairEdges(view, twin, b); len(got) != 2 {
		t.Fatalf("sparse fallback did not publish the directed clone pair: %v", got)
	}
}

// A comment-only edit re-derives an unchanged partner into the first dirty
// generation. Its compact sidecar must retain the exact token count so a
// later follow-up can use it without guessing from unique shingles.
func TestEnrichmentFollowupCloneCarriedPartnerCorpus(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
	tree := cloneFollowupTree(cloneFollowupOtherBody)
	f, c, mgr := semanticChainFixtureProduct(t, tree)
	c.followup.quiet = -1
	coordinatorReconcile(t, c)
	ctx := context.Background()
	a := builderGraphPath(builderRepoPrefix, "prod/producers.go") + "::CloneA"
	b := builderGraphPath(builderRepoPrefix, "prod/clone_b.go") + "::CloneB"
	builderWriteFile(t, f.worktree, "prod/producers.go", "// unchanged clone body\n"+tree["prod/producers.go"])
	coordinatorReconcile(t, c)
	first := f.store.AtGeneration(f.route().DirtyGenerationID)
	if row := cloneFollowupCorpusRow(t, first, a); row.TokenCount <= 0 {
		t.Fatalf("carried clone partner lost normalized token count: %+v", row)
	}
	if outcome := c.runEnrichmentFollowup(ctx); outcome != followupLanded {
		t.Fatalf("settle comment edit's semantic debt: %s", outcome)
	}
	// The first edit also owes non-clone semantic work. Settle that debt so
	// the second follow-up has no legitimate reason to mask producers.go.
	if debt, _, err := c.PendingDerived(ctx); err != nil {
		t.Fatal(err)
	} else {
		for capability, pending := range debt {
			if containsString(pending.Paths, builderGraphPath(builderRepoPrefix, "prod/producers.go")) {
				t.Fatalf("first follow-up left %s debt on carried partner: %+v", capability, debt)
			}
		}
	}
	prior := f.store.AtGeneration(f.route().DirtyGenerationID)
	if row := cloneFollowupCorpusRow(t, prior, a); row.TokenCount <= 0 {
		t.Fatalf("first follow-up lost carried partner token count: %+v", row)
	}
	builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(kindParityCloneBody))
	coordinatorReconcile(t, c)
	if outcome := c.runEnrichmentFollowup(ctx); outcome != followupLanded {
		t.Fatalf("follow-up over carried partner: %s", outcome)
	}
	view := chainMaterialize(t, f)
	defer view.Close()
	clean := builderOpenStore(t, "clone-followup-carried-partner")
	builderIndexSemantic(mgr)(t, clean, f.worktree)
	if got, want := cloneFollowupAllRelations(view.Reader), cloneFollowupAllRelations(clean); !reflect.DeepEqual(got, want) {
		t.Errorf("clone relations after carried partner: composed=%v clean=%v", got, want)
	}
	if got, want := cloneFollowupPairEdges(view.Reader, a, b), cloneFollowupPairEdges(clean, a, b); len(want) != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("cross-layer directed pair: composed=%v clean=%v", got, want)
	}
	for _, id := range []string{a, b} {
		got, want := view.Reader.GetNode(id), clean.GetNode(id)
		if got == nil || want == nil || got.Meta[cloneSigMetaKey] != want.Meta[cloneSigMetaKey] {
			t.Errorf("cross-layer clone signature %s: composed=%v clean=%v", id, got, want)
		}
	}
	followup := f.store.AtGeneration(f.route().DirtyGenerationID)
	masks, err := followup.FileMasksContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, mask := range masks {
		if mask.FilePath == builderGraphPath(builderRepoPrefix, "prod/producers.go") {
			t.Errorf("follow-up claimed carried partner file %s", mask.FilePath)
		}
	}
}

// A shingled, visible partner with no authoritative corpus row cannot yield
// a complete similarity declaration. The failed follow-up leaves its debt and
// the routed generation unchanged.
func TestEnrichmentFollowupMissingCloneCorpusKeepsDebt(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
	f, c, _ := semanticChainFixtureProduct(t, cloneFollowupTree(cloneFollowupOtherBody))
	c.followup.quiet = -1
	coordinatorReconcile(t, c)
	ctx := context.Background()
	builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(kindParityCloneBody))
	coordinatorReconcile(t, c)
	before := f.route().DirtyGenerationID
	a := builderGraphPath(builderRepoPrefix, "prod/producers.go") + "::CloneA"
	_ = cloneFollowupCorpusRow(t, f.store, a)
	if err := f.store.DeleteCloneShingles([]string{a}); err != nil {
		t.Fatal(err)
	}
	if outcome := c.runEnrichmentFollowup(ctx); outcome != followupFailed {
		t.Fatalf("missing partner corpus row: follow-up = %s, want failed", outcome)
	}
	if after := f.route().DirtyGenerationID; after != before {
		t.Fatalf("failed follow-up moved route: %d -> %d", before, after)
	}
	debt, _, err := c.PendingDerived(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(debt[graphview.CapSimilarity].Paths, builderGraphPath(builderRepoPrefix, "prod/clone_b.go")) {
		t.Fatalf("failed follow-up cleared similarity debt: %+v", debt)
	}
}

func TestEnrichmentFollowupBodylessCloneCorpusKeepsDebt(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
	f, c, _ := semanticChainFixtureProduct(t, cloneFollowupTree(cloneFollowupOtherBody))
	c.followup.quiet = -1
	coordinatorReconcile(t, c)
	ctx := context.Background()
	a := builderGraphPath(builderRepoPrefix, "prod/producers.go") + "::CloneA"
	n := f.store.GetNode(a)
	if n == nil {
		t.Fatal("missing CloneA fixture node")
	}
	_ = cloneFollowupCorpusRow(t, f.store, a)
	corrupt := *n
	corrupt.Meta = make(map[string]any, len(n.Meta))
	for key, value := range n.Meta {
		if key != cloneBodyMetaKey {
			corrupt.Meta[key] = value
		}
	}
	if err := f.store.AddBatchChecked([]*graph.Node{&corrupt}, nil); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "prod/clone_b.go", cloneFollowupBSource(kindParityCloneBody))
	coordinatorReconcile(t, c)
	before := f.route().DirtyGenerationID
	if outcome := c.runEnrichmentFollowup(ctx); outcome != followupFailed {
		t.Fatalf("bodyless partner with corpus: follow-up = %s, want failed", outcome)
	}
	if after := f.route().DirtyGenerationID; after != before {
		t.Fatalf("failed follow-up moved route: %d -> %d", before, after)
	}
	debt, _, err := c.PendingDerived(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(debt[graphview.CapSimilarity].Paths, builderGraphPath(builderRepoPrefix, "prod/clone_b.go")) {
		t.Fatalf("failed follow-up cleared similarity debt: %+v", debt)
	}
}

// An untouched partner whose corpus-wide signature changed is projected as
// one identity override, not a replacement of its entire file or adjacency.
func TestCloneFollowupProjectionDetachedPartner(t *testing.T) {
	ctx := context.Background()
	store := builderOpenStore(t, "clone-followup-detached-partner")
	id := builderGraphPath(builderRepoPrefix, "prod/partner.go") + "::Partner"
	path := builderGraphPath(builderRepoPrefix, "prod/partner.go")
	parent := &graph.Node{
		ID: id, Kind: graph.KindFunction, RepoPrefix: builderRepoPrefix,
		FilePath: path, Name: "Partner", StartLine: 4,
		Meta: map[string]any{cloneSigMetaKey: "old", "unrelated": "keep"},
	}
	if err := store.AddBatchChecked([]*graph.Node{parent}, nil); err != nil {
		t.Fatal(err)
	}
	handle := builderContextDerivedHandle(t, store)
	projection := &cloneFollowupProjection{
		repo: builderRepoPrefix,
		rows: []cloneFollowupSignature{{
			filePath: path,
			row: graph.CloneCorpusRow{
				NodeID: id, RepoPrefix: builderRepoPrefix, Shingles: []uint64{1, 2, 3},
				Signature: "new", TokenCount: 61, Finalized: true,
			},
		}},
	}
	if detached, err := projection.apply(ctx, handle, store); err != nil || detached != 1 {
		t.Fatalf("detached partner projection = %d, %v; want 1", detached, err)
	}
	if handle.NodeCount() != 1 {
		t.Fatalf("projection wrote %d generation nodes, want 1", handle.NodeCount())
	}
	got := handle.GetNode(id)
	if got == nil || got.Meta[cloneSigMetaKey] != "new" || got.Meta["unrelated"] != "keep" {
		t.Fatalf("detached partner node = %+v", got)
	}
	if original := store.GetNode(id); original == nil || original.Meta[cloneSigMetaKey] != "old" || original.Meta["unrelated"] != "keep" {
		t.Fatalf("projection mutated parent node = %+v", original)
	}
	if row := cloneFollowupCorpusRow(t, handle, id); !row.Finalized || row.Signature != "new" || row.TokenCount != 61 {
		t.Errorf("detached partner corpus row = %+v", row)
	}
	if masks, err := handle.FileMasksContext(ctx); err != nil || len(masks) != 0 {
		t.Errorf("identity-only projection acquired file masks: %v, %v", masks, err)
	}
	if claims, err := handle.NodeIdentityMasksContext(ctx); err != nil || len(claims) != 1 ||
		claims[0].NodeID != id || claims[0].Kind != store_sqlite.NodeIdentityMaskReplace {
		t.Errorf("identity-only projection claims = %+v, %v", claims, err)
	}
}

func TestCloneFollowupRequiresNamedRepo(t *testing.T) {
	if _, err := prepareCloneFollowup(context.Background(), nil, nil, nil, nil, "", 0.82); err == nil ||
		!strings.Contains(err.Error(), "non-empty repository prefix") {
		t.Fatalf("empty-prefix clone follow-up = %v, want a fail-closed error", err)
	}
}
