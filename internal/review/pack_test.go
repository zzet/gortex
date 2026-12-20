package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// newPackFixture builds a synthetic changeset for the review-pack tiers:
//
//   - app/svc.go::Handle   — the CHANGED symbol (lines 1..6), diff hunk in tier 1
//   - app/svc.go::Caller   — a d=1 caller (lines 8..12), full source in tier 2
//   - app/api.go::Outer    — a d=2 symbol (lines 1..4), outline-only in tier 3
//
// The on-disk files under repoRoot back the tier-2 full-source read; the diff
// text backs the tier-1 hunk slicing.
func newPackFixture(t *testing.T) (graph.Store, *ChangeView, *analysis.DiffResult, *analysis.ImpactResult, string) {
	t.Helper()
	repoRoot := t.TempDir()

	svc := "package svc\n\nfunc Handle() {\n\tdoChanged()\n}\n\nfunc Caller() {\n\tHandle()\n\tlogIt()\n}\n"
	api := "package api\n\nfunc Outer() {\n\tCaller()\n}\n"
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "app/svc.go"), []byte(svc), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "app/api.go"), []byte(api), 0o644))

	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "app/svc.go::Handle", Kind: graph.KindFunction, Name: "Handle",
		FilePath: "app/svc.go", Language: "go", StartLine: 3, EndLine: 5,
		Meta: map[string]any{"signature": "func Handle()"},
	})
	g.AddNode(&graph.Node{
		ID: "app/svc.go::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: "app/svc.go", Language: "go", StartLine: 7, EndLine: 10,
		Meta: map[string]any{"signature": "func Caller()"},
	})
	g.AddNode(&graph.Node{
		ID: "app/api.go::Outer", Kind: graph.KindFunction, Name: "Outer",
		FilePath: "app/api.go", Language: "go", StartLine: 3, EndLine: 5,
		Meta: map[string]any{"signature": "func Outer()"},
	})

	// A unified diff that changes the body of Handle (lines 3..5 new-side).
	diffText := strings.Join([]string{
		"diff --git a/app/svc.go b/app/svc.go",
		"--- a/app/svc.go",
		"+++ b/app/svc.go",
		"@@ -3,3 +3,3 @@ package svc",
		" func Handle() {",
		"-\tdoOld()",
		"+\tdoChanged()",
		" }",
		"",
	}, "\n")
	view := ChangeViewFromDiff(repoRoot, diffText)

	diff := &analysis.DiffResult{
		ChangedSymbols: []analysis.ChangedSymbol{
			{ID: "app/svc.go::Handle", Name: "Handle", Kind: "function", FilePath: "app/svc.go", Line: 3},
		},
		ChangedFiles: []string{"app/svc.go"},
	}

	impact := &analysis.ImpactResult{
		ByDepth: map[int][]analysis.ImpactEntry{
			1: {{ID: "app/svc.go::Caller", Name: "Caller", Kind: "function", FilePath: "app/svc.go", Line: 7}},
			2: {{ID: "app/api.go::Outer", Name: "Outer", Kind: "function", FilePath: "app/api.go", Line: 3}},
		},
	}

	return g, view, diff, impact, repoRoot
}

func TestBuildReviewPack_InferredSignaturesAreNotCallers(t *testing.T) {
	g, view, diff, impact, _ := newPackFixture(t)
	impact.ByDepth[1][0].InferredParameterType = true
	impact.ByDepth[2][0].InferredParameterType = true
	impact.TotalAffected, impact.InferredCount = 2, 2
	pack := BuildReviewPack(g, view, diff, impact, 0)
	require.Empty(t, pack.Callers)
	require.Empty(t, pack.Outline)

	// A second changed symbol reaches the same caller normally. Confidence
	// alone must not demote that edge or let the tentative path mask it.
	ordinary := impact.ByDepth[1][0]
	ordinary.InferredParameterType = false
	ordinary.ConfidenceLabel = "INFERRED"
	merged := MergeImpact(map[string]*analysis.ImpactResult{
		"one": impact,
		"two": {ByDepth: map[int][]analysis.ImpactEntry{1: {ordinary}}},
	})
	pack = BuildReviewPack(g, view, diff, merged, 0)
	require.Len(t, pack.Callers, 1)
	require.Equal(t, ordinary.ID, pack.Callers[0].ID)
	require.Contains(t, pack.Callers[0].Source, "func Caller()")
	require.Empty(t, pack.Outline)
}

func TestBuildReviewPack_Tiers(t *testing.T) {
	g, view, diff, impact, _ := newPackFixture(t)

	pack := BuildReviewPack(g, view, diff, impact, 0) // no budget — every tier kept

	// Tier 1: the changed symbol, as diff-hunk text.
	require.Len(t, pack.Changed, 1)
	c := pack.Changed[0]
	require.Equal(t, "app/svc.go::Handle", c.ID)
	require.Equal(t, TierChanged, c.Tier)
	require.Contains(t, c.Diff, "+\tdoChanged()", "tier-1 entry must carry the added line")
	require.Contains(t, c.Diff, "-\tdoOld()", "tier-1 entry must carry the removed line")
	require.Empty(t, c.Source, "tier-1 entry must not carry full source")

	// Tier 2: the d=1 caller, as FULL source (not a hunk, not an outline).
	require.Len(t, pack.Callers, 1)
	cl := pack.Callers[0]
	require.Equal(t, "app/svc.go::Caller", cl.ID)
	require.Equal(t, TierCaller, cl.Tier)
	require.Contains(t, cl.Source, "func Caller()", "tier-2 entry must carry full source")
	require.Contains(t, cl.Source, "Handle()", "tier-2 full source spans the caller body")
	require.Empty(t, cl.Diff)

	// Tier 3: the d=2 symbol, as an OUTLINE (signature only).
	require.Len(t, pack.Outline, 1)
	o := pack.Outline[0]
	require.Equal(t, "app/api.go::Outer", o.ID)
	require.Equal(t, TierOutline, o.Tier)
	require.Equal(t, "func Outer()", o.Signature, "tier-3 entry must carry the signature")
	require.Empty(t, o.Source)
	require.Empty(t, o.Diff)

	require.False(t, pack.Truncated, "an unbounded pack is never truncated")
}

// TestBuildReviewPack_ModuleLevelCallerIsOutline proves a depth-1 caller that is
// a whole file (code at module level) is listed as an outline entry: its graph
// span is the entire file, so rendering it as caller source would spend the
// budget on the whole module.
func TestBuildReviewPack_ModuleLevelCallerIsOutline(t *testing.T) {
	g, view, diff, impact, repoRoot := newPackFixture(t)
	script := "package main\n\nvar _ = svc.Handle\n\nfunc init() { svc.Handle() }\n"
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "app/script.go"), []byte(script), 0o644))
	g.AddNode(&graph.Node{
		ID: "app/script.go", Kind: graph.KindFile, Name: "script.go",
		FilePath: "app/script.go", Language: "go", StartLine: 1, EndLine: 5,
	})
	impact.ByDepth[1] = append(impact.ByDepth[1], analysis.ImpactEntry{
		ID: "app/script.go", Name: "script.go", Kind: string(graph.KindFile), FilePath: "app/script.go", Line: 1,
	})

	pack := BuildReviewPack(g, view, diff, impact, 0)

	require.Len(t, pack.Callers, 1)
	require.Equal(t, "app/svc.go::Caller", pack.Callers[0].ID)
	require.Len(t, pack.Outline, 2)
	var file PackEntry
	for _, e := range pack.Outline {
		if e.ID == "app/script.go" {
			file = e
		}
	}
	require.Equal(t, TierOutline, file.Tier, "a module-level caller is listed in the outline tier")
	require.Equal(t, "script.go", file.Signature)
	require.Empty(t, file.Source, "the whole file is never rendered as caller source")
}

// TestBuildReviewPack_BudgetDemotesOutlineFirst proves the budget fills tier 1,
// then tier 2, then tier 3 — and demotes tier 3 before tier 2 when tight.
func TestBuildReviewPack_BudgetDemotesOutlineFirst(t *testing.T) {
	g, view, diff, impact, _ := newPackFixture(t)

	full := BuildReviewPack(g, view, diff, impact, 0)
	changedCost := 0
	for _, e := range full.Changed {
		changedCost += entryTokens(e)
	}
	callerCost := 0
	for _, e := range full.Callers {
		callerCost += entryTokens(e)
	}

	// A budget that fits tier 1 + tier 2 but leaves no room for tier 3.
	budget := changedCost + callerCost + 1
	pack := BuildReviewPack(g, view, diff, impact, budget)

	require.Len(t, pack.Changed, 1, "tier 1 always survives")
	require.Len(t, pack.Callers, 1, "tier 2 fits and survives")
	require.Empty(t, pack.Outline, "tier 3 is demoted first when the budget is tight")
	require.True(t, pack.Truncated, "dropping any entry sets truncated")
}

// TestBuildReviewPack_BudgetDemotesCallerNext proves tier 2 is demoted after
// tier 3 but before tier 1: a budget that only fits tier 1 keeps the change and
// drops both callers and outline.
func TestBuildReviewPack_BudgetDemotesCallerNext(t *testing.T) {
	g, view, diff, impact, _ := newPackFixture(t)

	full := BuildReviewPack(g, view, diff, impact, 0)
	changedCost := 0
	for _, e := range full.Changed {
		changedCost += entryTokens(e)
	}

	// A budget that fits only tier 1.
	budget := changedCost + 1
	pack := BuildReviewPack(g, view, diff, impact, budget)

	require.Len(t, pack.Changed, 1, "tier 1 always survives")
	require.Empty(t, pack.Callers, "tier 2 is demoted when only tier 1 fits")
	require.Empty(t, pack.Outline, "tier 3 is demoted first")
	require.True(t, pack.Truncated)
}

// TestBuildReviewPack_ChangedSurvivesTinyBudget proves the change itself is never
// dropped, even when a single changed entry overruns the whole budget.
func TestBuildReviewPack_ChangedSurvivesTinyBudget(t *testing.T) {
	g, view, diff, impact, _ := newPackFixture(t)

	pack := BuildReviewPack(g, view, diff, impact, 1) // budget smaller than any entry

	require.Len(t, pack.Changed, 1, "the change is kept even over budget")
	require.Empty(t, pack.Callers)
	require.Empty(t, pack.Outline)
	require.True(t, pack.Truncated)
}

// TestBuildReviewPack_RenderDeterministic proves the rendered pack is byte-stable
// across builds — entries are pre-sorted by id.
func TestBuildReviewPack_RenderDeterministic(t *testing.T) {
	g, view, diff, impact, _ := newPackFixture(t)

	a := BuildReviewPack(g, view, diff, impact, 0).Render()
	b := BuildReviewPack(g, view, diff, impact, 0).Render()
	require.Equal(t, a, b, "render must be deterministic")

	// The render places the tiers in order with their headers.
	require.Contains(t, a, "## changed (diff)")
	require.Contains(t, a, "## callers (full source)")
	require.Contains(t, a, "## outline (signatures)")
	require.True(t,
		strings.Index(a, "## changed") < strings.Index(a, "## callers") &&
			strings.Index(a, "## callers") < strings.Index(a, "## outline"),
		"tiers render in changed→callers→outline order")
}

// TestBuildReviewPack_OutlineSortedDeterministic proves multiple tier-3 entries
// are emitted in a stable id order regardless of impact-map iteration order.
func TestBuildReviewPack_OutlineSortedDeterministic(t *testing.T) {
	g, view, diff, _, _ := newPackFixture(t)

	g.AddNode(&graph.Node{
		ID: "app/api.go::Alpha", Kind: graph.KindFunction, Name: "Alpha",
		FilePath: "app/api.go", Language: "go", StartLine: 7, EndLine: 8,
		Meta: map[string]any{"signature": "func Alpha()"},
	})

	impact := &analysis.ImpactResult{
		ByDepth: map[int][]analysis.ImpactEntry{
			2: {
				{ID: "app/api.go::Outer", Name: "Outer", FilePath: "app/api.go", Line: 3},
				{ID: "app/api.go::Alpha", Name: "Alpha", FilePath: "app/api.go", Line: 7},
			},
		},
	}

	pack := BuildReviewPack(g, view, diff, impact, 0)
	require.Len(t, pack.Outline, 2)
	require.Equal(t, "app/api.go::Alpha", pack.Outline[0].ID, "outline sorted by id")
	require.Equal(t, "app/api.go::Outer", pack.Outline[1].ID)
}

// TestBuildReviewPack_FallbackHunkWhenNoView proves a changed symbol still yields
// a +/- diff (a pure-addition unified diff) when the ChangeView has no lines for
// it — the off-disk / no-hunk fallback.
func TestBuildReviewPack_FallbackHunkWhenNoView(t *testing.T) {
	g, _, diff, impact, repoRoot := newPackFixture(t)

	// A view rooted at the real repo but with NO recorded diff lines for the
	// changed file forces the unified-diff fallback over the symbol's source.
	view := &ChangeView{RepoRoot: repoRoot, ByFile: map[string]*FileChange{}}

	pack := BuildReviewPack(g, view, diff, impact, 0)
	require.Len(t, pack.Changed, 1)
	require.NotEmpty(t, pack.Changed[0].Diff, "fallback must still produce hunk text")
	require.Contains(t, pack.Changed[0].Diff, "+func Handle()", "fallback renders the new source as additions")
}

func TestLineMap_MapSpanAndOldToNewSortLine(t *testing.T) {
	// Patch:
	//  - insert 3 lines at top (after old line 0 -> new 1..3)
	//  - insert 2 lines inside [10, 15] after old line 12 (new 16..17)
	//  - delete old lines 20..22 completely (no replacement)
	//  - replace old lines 30..31 with 3 new lines
	diff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -0,0 +1,3 @@",
		"+// hdr1",
		"+// hdr2",
		"+// hdr3",
		"@@ -12,2 +15,4 @@",
		" line12",
		"+ins1",
		"+ins2",
		" line13",
		"@@ -20,3 +24,0 @@",
		"-del20",
		"-del21",
		"-del22",
		"@@ -30,2 +32,3 @@",
		"-old30",
		"-old31",
		"+new32",
		"+new33",
		"+new34",
		"",
	}, "\n")
	parsed := analysis.ParseUnifiedDiff(diff)
	require.Len(t, parsed, 1)
	lm := NewLineMap(parsed[0].Hunks)
	require.NotNil(t, lm)

	// Pure insertion before [5, 8]: shifts both by +3.
	ns, ne, ok := lm.MapSpan(5, 8)
	require.True(t, ok)
	require.Equal(t, 8, ns)
	require.Equal(t, 11, ne)

	// Pure insertion strictly inside [10, 15]: start shifts by +3, end expands by +5.
	ns, ne, ok = lm.MapSpan(10, 15)
	require.True(t, ok)
	require.Equal(t, 13, ns)
	require.Equal(t, 20, ne)

	// Pure insertion right AFTER [10, 12] must NOT expand newEnd!
	ns, ne, ok = lm.MapSpan(10, 12)
	require.True(t, ok)
	require.Equal(t, 13, ns)
	require.Equal(t, 15, ne)

	// Deleted span [20, 22] returns ok=false.
	_, _, ok = lm.MapSpan(20, 22)
	require.False(t, ok)

	// Overlapping replacement on [28, 30]: spans surviving 28..29 (+2 => 30..31) plus replacement 32..34 => [30, 34].
	ns, ne, ok = lm.MapSpan(28, 30)
	require.True(t, ok)
	require.Equal(t, 30, ns)
	require.Equal(t, 34, ne)

	// OldToNewSortLine maps deleted old line 30 onto replacement new line 32.
	require.Equal(t, 32, lm.OldToNewSortLine(30))
	require.Equal(t, 8, lm.OldToNewSortLine(5))
}

func TestPack_PrefixCrossRepoSourcesLineMapDeletedAndReadCache(t *testing.T) {
	t.Run("multi_repo_prefix_cross_repo_guard_and_read_cache", func(t *testing.T) {
		g := graph.New()
		g.AddNode(&graph.Node{
			ID: "repo-a/pkg/a.go::Target", Kind: graph.KindFunction, Name: "Target",
			FilePath: "repo-a/pkg/a.go", RepoPrefix: "repo-a", StartLine: 3, EndLine: 5,
		})
		g.AddNode(&graph.Node{
			ID: "repo-a/pkg/caller.go::C1", Kind: graph.KindFunction, Name: "C1",
			FilePath: "repo-a/pkg/caller.go", RepoPrefix: "repo-a", StartLine: 1, EndLine: 2,
		})
		g.AddNode(&graph.Node{
			ID: "repo-a/pkg/caller.go::C2", Kind: graph.KindFunction, Name: "C2",
			FilePath: "repo-a/pkg/caller.go", RepoPrefix: "repo-a", StartLine: 3, EndLine: 4,
		})
		// Cross-repo callers: one with RepoPrefix="repo-b", one with empty RepoPrefix and "repo-b/..." path.
		g.AddNode(&graph.Node{
			ID: "repo-b/pkg/caller.go::Other1", Kind: graph.KindFunction, Name: "Other1",
			FilePath: "repo-b/pkg/caller.go", RepoPrefix: "repo-b", StartLine: 1, EndLine: 2,
		})
		g.AddNode(&graph.Node{
			ID: "repo-b/pkg/caller.go::Other2", Kind: graph.KindFunction, Name: "Other2",
			FilePath: "repo-b/pkg/caller.go", RepoPrefix: "", StartLine: 1, EndLine: 2,
		})

		diffText := "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -3,3 +3,3 @@\n func Target() {\n-\told()\n+\tnewFix()\n }\n"
		view := ChangeViewFromParsed("", "repo-a", analysis.ParseUnifiedDiff(diffText))
		reads := 0
		view.ReadFile = func(relPath string) ([]byte, bool) {
			reads++
			if relPath == "pkg/caller.go" {
				return []byte("func C1() {}\n// c1\nfunc C2() {}\n// c2\n"), true
			}
			return nil, false
		}

		diff := &analysis.DiffResult{
			ChangedSymbols: []analysis.ChangedSymbol{
				{ID: "repo-a/pkg/a.go::Target", Name: "Target", Kind: "function", FilePath: "repo-a/pkg/a.go", Line: 3},
			},
			ChangedFiles: []string{"pkg/a.go"},
		}
		impact := &analysis.ImpactResult{
			ByDepth: map[int][]analysis.ImpactEntry{
				1: {
					{ID: "repo-a/pkg/caller.go::C1", Name: "C1", FilePath: "repo-a/pkg/caller.go", Line: 1},
					{ID: "repo-a/pkg/caller.go::C2", Name: "C2", FilePath: "repo-a/pkg/caller.go", Line: 3},
					{ID: "repo-b/pkg/caller.go::Other1", Name: "Other1", FilePath: "repo-b/pkg/caller.go", Line: 1},
					{ID: "repo-b/pkg/caller.go::Other2", Name: "Other2", FilePath: "repo-b/pkg/caller.go", Line: 1},
				},
			},
		}

		pack := BuildReviewPack(g, view, diff, impact, 0)
		require.Len(t, pack.Changed, 1)
		require.Contains(t, pack.Changed[0].Diff, "+\tnewFix()")
		require.Equal(t, 1, reads, "two callers in same file must share a single ReadFile call")

		byID := map[string]PackEntry{}
		for _, e := range pack.Callers {
			byID[e.ID] = e
		}
		require.Contains(t, byID["repo-a/pkg/caller.go::C1"].Source, "func C1()")
		require.Contains(t, byID["repo-a/pkg/caller.go::C2"].Source, "func C2()")
		require.Empty(t, byID["repo-b/pkg/caller.go::Other1"].Source, "cross-repo caller with RepoPrefix must be blocked")
		require.Empty(t, byID["repo-b/pkg/caller.go::Other2"].Source, "cross-repo caller without RepoPrefix must be blocked")
	})

	t.Run("deleted_tier2a_symbol_and_unknown_span_and_deleted_file_oldlines", func(t *testing.T) {
		// Unapplied diff deleting lines 1..3 (old sym Gone) and adding lines elsewhere.
		diffText := strings.Join([]string{
			"diff --git a/pkg/a.go b/pkg/a.go",
			"--- a/pkg/a.go",
			"+++ b/pkg/a.go",
			"@@ -1,4 +1,2 @@",
			"-func Gone() {",
			"-\tdoGone()",
			"-}",
			" func Keep() {}",
			"+func Added() {}",
			"",
		}, "\n")
		parsed := analysis.ParseUnifiedDiff(diffText)
		view := ChangeViewFromParsed("", "", parsed)
		view.LineMaps = map[string]*LineMap{"pkg/a.go": NewLineMap(parsed[0].Hunks)}
		view.Sources = map[string][]byte{"pkg/a.go": []byte("func Keep() {}\nfunc Added() {}\n")}

		g := graph.New()
		g.AddNode(&graph.Node{ID: "pkg/a.go::Gone", Kind: graph.KindFunction, Name: "Gone", FilePath: "pkg/a.go", StartLine: 1, EndLine: 3})
		g.AddNode(&graph.Node{ID: "pkg/a.go::Unknown", Kind: graph.KindFunction, Name: "Unknown", FilePath: "pkg/a.go", StartLine: 0, EndLine: 0})

		// Deleted Tier 2a symbol: must render ONLY its '-' lines, NOT fc.Lines via inSpan(line, 0, 0).
		goneHunk := SymbolHunk(g, view, analysis.ChangedSymbol{ID: "pkg/a.go::Gone", FilePath: "pkg/a.go", Line: 1})
		require.Contains(t, goneHunk, "-func Gone() {")
		require.NotContains(t, goneHunk, "+func Added()", "deleted Tier 2a symbol must not leak new-side lines")
		require.Empty(t, symbolSource(g, view, "pkg/a.go::Gone", 1, 3), "deleted Tier 2a symbol must have empty symbolSource")

		// Unknown (0, 0) span with LineMap preserves wildcard fallback.
		unkHunk := SymbolHunk(g, view, analysis.ChangedSymbol{ID: "pkg/a.go::Unknown", FilePath: "pkg/a.go", Line: 0})
		require.Contains(t, unkHunk, "+func Added()")

		// Deleted file populates OldLines in ChangeViewFromParsed.
		delDiff := "diff --git a/pkg/del.go b/pkg/del.go\ndeleted file mode 100644\n--- a/pkg/del.go\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-package del\n-func Bye() {}\n"
		delView := ChangeViewFromParsed("", "", analysis.ParseUnifiedDiff(delDiff))
		require.NotNil(t, delView.ByFile["pkg/del.go"])
		require.Len(t, delView.ByFile["pkg/del.go"].OldLines, 2)
		delHunk := SymbolHunk(nil, delView, analysis.ChangedSymbol{ID: "pkg/del.go::Bye", FilePath: "pkg/del.go", Line: 2})
		require.Contains(t, delHunk, "-func Bye() {}")
	})

	t.Run("line_shifted_tier2a_symbol_source_and_hunk", func(t *testing.T) {
		diffText := strings.Join([]string{
			"diff --git a/pkg/s.go b/pkg/s.go",
			"--- a/pkg/s.go",
			"+++ b/pkg/s.go",
			"@@ -1,1 +1,3 @@",
			" package s",
			"+// line2",
			"+// line3",
			"@@ -5,3 +7,3 @@",
			" func Target() {",
			"-\toldCall()",
			"+\tnewCall()",
			" }",
			"",
		}, "\n")
		parsed := analysis.ParseUnifiedDiff(diffText)
		view := ChangeViewFromParsed("", "", parsed)
		view.LineMaps = map[string]*LineMap{"pkg/s.go": NewLineMap(parsed[0].Hunks)}
		view.Sources = map[string][]byte{
			"pkg/s.go": []byte("package s\n// line2\n// line3\n\n\n\nfunc Target() {\n\tnewCall()\n}\n"),
		}
		g := graph.New()
		g.AddNode(&graph.Node{ID: "pkg/s.go::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/s.go", StartLine: 5, EndLine: 7})

		hunk := SymbolHunk(g, view, analysis.ChangedSymbol{ID: "pkg/s.go::Target", FilePath: "pkg/s.go", Line: 5})
		require.Contains(t, hunk, "-\toldCall()")
		require.Contains(t, hunk, "+\tnewCall()")

		src := symbolSource(g, view, "pkg/s.go::Target", 5, 7)
		require.Equal(t, "func Target() {\n\tnewCall()\n}", src)
	})
}
