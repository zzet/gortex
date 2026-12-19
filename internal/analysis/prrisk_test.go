package analysis

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// fanInGraph builds a hub symbol with `callers` inbound call edges plus a
// covering test, and returns the graph.
func fanInGraph(t *testing.T, hubID, hubFile string, callers int) *graph.Graph {
	t.Helper()
	g := graph.New()
	g.AddNode(&graph.Node{ID: hubID, Kind: graph.KindFunction, Name: "Hub", FilePath: hubFile, StartLine: 1, EndLine: 10})
	for i := 0; i < callers; i++ {
		cid := hubFile + "::caller" + itoaTest(i)
		g.AddNode(&graph.Node{ID: cid, Kind: graph.KindFunction, Name: "caller" + itoaTest(i), FilePath: hubFile})
		g.AddEdge(&graph.Edge{From: cid, To: hubID, Kind: graph.EdgeCalls})
	}
	return g
}

func itoaTest(n int) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{digits[n%10]}, b...)
		n /= 10
	}
	return string(b)
}

func factorByAxis(factors []PRRiskFactor, axis string) (PRRiskFactor, bool) {
	for _, f := range factors {
		if f.Axis == axis {
			return f, true
		}
	}
	return PRRiskFactor{}, false
}

func TestScorePRRisk_WideFanInDrivesFlow(t *testing.T) {
	hubID := "pkg/hub.go::Hub"
	g := fanInGraph(t, hubID, "pkg/hub.go", 25)

	res := ScorePRRisk(g, PRRiskInput{
		SymbolIDs:    []string{hubID},
		ChangedFiles: []string{"pkg/hub.go"},
	})

	if res.TotalAffected < 20 {
		t.Fatalf("expected wide blast radius, got TotalAffected=%d", res.TotalAffected)
	}
	flow, ok := factorByAxis(res.Factors, "flow")
	if !ok {
		t.Fatal("flow factor missing")
	}
	if flow.Score < 50 {
		t.Fatalf("expected high flow axis for a 25-caller hub, got %.1f", flow.Score)
	}
	callers, ok := factorByAxis(res.Factors, "callers")
	if !ok {
		t.Fatal("callers factor missing")
	}
	if callers.Score < 50 {
		t.Fatalf("expected high caller axis for a 25-caller hub, got %.1f", callers.Score)
	}
	// A 25-caller, untested hub should land at least HIGH.
	if res.Risk != RiskHigh && res.Risk != RiskCritical {
		t.Fatalf("expected >=HIGH for a wide-fan-in untested hub, got %s (score %.1f)", res.Risk, res.Score)
	}
}

func TestScorePRRisk_SecurityKeywordRaisesRisk(t *testing.T) {
	// A small change with no callers, but in an auth path.
	symID := "internal/auth/login.go::ValidateToken"
	g := graph.New()
	g.AddNode(&graph.Node{ID: symID, Kind: graph.KindFunction, Name: "ValidateToken", FilePath: "internal/auth/login.go", StartLine: 1, EndLine: 5})

	res := ScorePRRisk(g, PRRiskInput{
		SymbolIDs:    []string{symID},
		ChangedFiles: []string{"internal/auth/login.go"},
	})

	if len(res.SecurityHits) == 0 {
		t.Fatalf("expected security hits for an auth path, got none")
	}
	sec, ok := factorByAxis(res.Factors, "security")
	if !ok {
		t.Fatal("security factor missing")
	}
	if sec.Score < 70 {
		t.Fatalf("expected high security axis, got %.1f", sec.Score)
	}
	if res.Risk != RiskHigh && res.Risk != RiskCritical {
		t.Fatalf("expected >=HIGH when a changed path is security-sensitive, got %s (score %.1f)", res.Risk, res.Score)
	}
}

func TestScorePRRisk_ZeroImpactIsLow(t *testing.T) {
	// A leaf symbol with no callers, no security keyword, and a covering
	// test should read as LOW.
	symID := "pkg/util.go::Helper"
	g := graph.New()
	g.AddNode(&graph.Node{ID: symID, Kind: graph.KindFunction, Name: "Helper", FilePath: "pkg/util.go", StartLine: 1, EndLine: 5})
	g.AddNode(&graph.Node{ID: "pkg/util_test.go::TestHelper", Kind: graph.KindFunction, Name: "TestHelper", FilePath: "pkg/util_test.go"})
	g.AddEdge(&graph.Edge{From: "pkg/util_test.go::TestHelper", To: symID, Kind: graph.EdgeTests})

	res := ScorePRRisk(g, PRRiskInput{
		SymbolIDs:    []string{symID},
		ChangedFiles: []string{"pkg/util.go"},
	})

	if res.Risk != RiskLow {
		t.Fatalf("expected LOW for a covered leaf change, got %s (score %.1f)", res.Risk, res.Score)
	}
	if res.UncoveredSymbols != 0 {
		t.Fatalf("expected 0 uncovered symbols, got %d", res.UncoveredSymbols)
	}
}

func TestScorePRRisk_FactorsNonEmptyAndSortedDesc(t *testing.T) {
	hubID := "pkg/hub.go::Hub"
	g := fanInGraph(t, hubID, "internal/auth/hub.go", 10)

	res := ScorePRRisk(g, PRRiskInput{
		SymbolIDs:    []string{hubID},
		ChangedFiles: []string{"internal/auth/hub.go"},
	})

	if len(res.Factors) == 0 {
		t.Fatal("review_priorities must be non-empty")
	}
	if !sort.SliceIsSorted(res.Factors, func(i, j int) bool {
		return res.Factors[i].Score > res.Factors[j].Score
	}) {
		t.Fatalf("review_priorities must be sorted descending by score: %+v", res.Factors)
	}
	// Every factor must carry a non-empty reason.
	for _, f := range res.Factors {
		if f.Reason == "" {
			t.Fatalf("factor %s has empty reason", f.Axis)
		}
	}
}

func TestScorePRRisk_UncoveredCounted(t *testing.T) {
	covered := "pkg/a.go::Covered"
	uncovered := "pkg/b.go::Uncovered"
	g := graph.New()
	g.AddNode(&graph.Node{ID: covered, Kind: graph.KindFunction, Name: "Covered", FilePath: "pkg/a.go"})
	g.AddNode(&graph.Node{ID: uncovered, Kind: graph.KindFunction, Name: "Uncovered", FilePath: "pkg/b.go"})
	g.AddNode(&graph.Node{ID: "pkg/a_test.go::TestCovered", Kind: graph.KindFunction, Name: "TestCovered", FilePath: "pkg/a_test.go"})
	g.AddEdge(&graph.Edge{From: "pkg/a_test.go::TestCovered", To: covered, Kind: graph.EdgeTests})

	res := ScorePRRisk(g, PRRiskInput{
		SymbolIDs:    []string{covered, uncovered},
		ChangedFiles: []string{"pkg/a.go", "pkg/b.go"},
	})
	if res.UncoveredSymbols != 1 {
		t.Fatalf("expected exactly 1 uncovered symbol, got %d", res.UncoveredSymbols)
	}
}

func TestStructuralImpactIDsRetainUnknownAndNonCacheableSymbols(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "one", Kind: graph.KindParam})
	g.AddNode(&graph.Node{ID: "two", Kind: graph.KindLocal})
	g.AddNode(&graph.Node{ID: "module", Kind: graph.KindFile})
	ids := []string{"one", "module", "gone#local:x", "two", "", "module", "gone#local:x"}
	got, err := StructuralImpactIDs(t.Context(), g, ids)
	require.NoError(t, err)
	require.Equal(t, []string{"module", "gone#local:x"}, got)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = StructuralImpactIDs(ctx, g, ids)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPRRisk_StructuralAxesIgnoreBindingsAndReturnedHelpers(t *testing.T) {
	// Keep the declaration, call chain and covering test fixed. The same
	// direct consumer calls and references Seed, and also exercises it.
	g := graph.New()
	node := func(id string, kind graph.NodeKind) {
		g.AddNode(&graph.Node{ID: id, Name: id, Kind: kind, FilePath: "work.go"})
	}
	edge := func(from, to string, kind graph.EdgeKind) {
		g.AddEdge(&graph.Edge{From: from, To: to, Kind: kind, Confidence: 1})
	}
	for _, id := range []string{"Seed", "Caller", "Middle", "Outer"} {
		node(id, graph.KindFunction)
	}
	edge("Caller", "Seed", graph.EdgeCalls)
	edge("Caller", "Seed", graph.EdgeReferences)
	edge("Caller", "Seed", graph.EdgeTests)
	edge("Middle", "Caller", graph.EdgeCalls)
	edge("Outer", "Middle", graph.EdgeCalls)
	in := PRRiskInput{SymbolIDs: []string{"Seed"}, NodeToComm: map[string]string{"Seed": "core"}}
	want := ScorePRRisk(g, in)
	require.False(t, want.Incomplete)
	require.Equal(t, 3, want.TotalAffected)
	for axis, expected := range map[string]float64{"flow": 25, "callers": 11.11, "community": 25, "coverage": 0, "security": 0} {
		f, ok := factorByAxis(want.Factors, axis)
		require.True(t, ok)
		require.Equal(t, expected, f.Score, axis)
	}
	for i := range 40 {
		id := "v" + itoaTest(i)
		if i < 28 {
			node(id, graph.KindLocal)
			edge(id, "Seed", graph.EdgeMemberOf)
			edge(id, "Seed", graph.EdgeReferences)
		} else {
			node(id, graph.KindParam)
			edge(id, "Seed", graph.EdgeParamOf)
			edge(id, "Seed", graph.EdgeCalls)
		}
		in.NodeToComm[id] = id
		in.SymbolIDs = append(in.SymbolIDs, id)
	}
	in.SymbolIDs = append(in.SymbolIDs, "Seed", "v2")
	for _, id := range []string{"Producer", "Other"} {
		node(id, graph.KindFunction)
		edge(id, "Seed", graph.EdgeValueFlow)
		for i := range 12 {
			caller := id + itoaTest(i)
			node(caller, graph.KindFunction)
			edge(caller, id, graph.EdgeCalls)
			edge(caller, "v2", graph.EdgeReferences)
		}
	}
	require.Equal(t, want, ScorePRRisk(g, in))
	reach.BuildIndex(g)
	require.Equal(t, want, ScorePRRisk(g, in))
	fan, err := ImpactFanIn(t.Context(), g, []string{"Seed"})
	require.NoError(t, err)
	require.False(t, fan.Truncated)
	require.Equal(t, 1, fan.Counts["Seed"])
}

func TestPRRisk_InferredSignaturesDoNotScoreOrCover(t *testing.T) {
	const seed = "model.go::Request"
	g := graph.New()
	g.AddNode(&graph.Node{ID: seed, Kind: graph.KindType, Name: "Request", FilePath: "model.go"})
	in := PRRiskInput{SymbolIDs: []string{seed}, IncludeBlast: true}
	baseline := ScorePRRisk(g, in)
	for i := range 10 {
		owner := "handler.go::Handle" + itoaTest(i)
		arg := owner + "#param:r"
		g.AddBatch([]*graph.Node{
			{ID: owner, Name: "Handle", Kind: graph.KindFunction, FilePath: "handler.go"},
			{ID: arg, Name: "r", Kind: graph.KindParam, FilePath: "handler.go", Meta: map[string]any{"type": "Request"}},
		}, []*graph.Edge{
			{From: arg, To: seed, Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred, FilePath: "handler.go", Confidence: .8},
			{From: arg, To: owner, Kind: graph.EdgeParamOf, Origin: graph.OriginASTResolved, FilePath: "handler.go", Confidence: 1},
		})
	}
	g.AddNode(&graph.Node{ID: "test", Name: "TestHandle", Kind: graph.KindFunction, FilePath: "handler_test.go"})
	g.AddEdge(&graph.Edge{From: "test", To: "handler.go::Handle0", Kind: graph.EdgeTests, Confidence: 1})
	got := ScorePRRisk(g, in)
	require.False(t, got.Incomplete)
	require.True(t, got.UnverifiedParameterType)
	require.Equal(t, 10, got.TotalAffected)
	require.Equal(t, 10, got.InferredCount)
	require.Equal(t, baseline.Score, got.Score)
	require.Equal(t, baseline.Blast, got.Blast)
	require.Equal(t, 1, got.UncoveredSymbols)
	require.Equal(t, actionAddTests, BuildReviewReceipt(got, "", false, false).NextSafeAction)
	flow, ok := factorByAxis(got.Factors, "flow")
	require.True(t, ok)
	require.Zero(t, flow.Score)
	require.Contains(t, flow.Reason, "10 inferred")
	require.Contains(t, flow.Reason, "callers not followed")
	require.NotContains(t, flow.Reason, "lower bound")
	community, ok := factorByAxis(got.Factors, "community")
	require.True(t, ok)
	require.NotContains(t, community.Reason, "local")

	// Independent coverage and unresolved dispatch both survive the caveat.
	g.AddEdge(&graph.Edge{From: "test", To: seed, Kind: graph.EdgeTests, Confidence: 1})
	g.AddNode(&graph.Node{ID: "api", Name: "API", Kind: graph.KindInterface, FilePath: "api.go"})
	g.AddEdge(&graph.Edge{From: seed, To: "api", Kind: graph.EdgeImplements, Confidence: 1})
	partial := ScorePRRisk(g, in)
	require.True(t, partial.Incomplete)
	require.Zero(t, partial.UncoveredSymbols)
	flow, ok = factorByAxis(partial.Factors, "flow")
	require.True(t, ok)
	require.Contains(t, flow.Reason, "lower bound")
	require.Contains(t, flow.Reason, "dispatch")
	require.Contains(t, flow.Reason, "10 inferred")
	require.Equal(t, actionReviewImpact, BuildReviewReceipt(partial, "", false, false).NextSafeAction)
}

func TestPRRisk_StructuralFloorOnlyRaisesFlow(t *testing.T) {
	g := fanInGraph(t, "Seed", "work.go", 10)
	result := ScorePRRisk(g, PRRiskInput{SymbolIDs: []string{"Seed"}})
	flow, ok := factorByAxis(result.Factors, "flow")
	require.True(t, ok)
	require.Equal(t, 80.0, flow.Score, "critical structural threshold")
	require.Equal(t, RiskMedium, result.Risk, "the weighted PR score is not itself floored by structural risk")
}

func TestPRRisk_BindingSecurityAndReceipt(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "binding", Kind: graph.KindLocal, Name: "token", FilePath: "work.go"})
	g.AddNode(&graph.Node{ID: "arg", Kind: graph.KindParam, Name: "size", FilePath: "work.go"})
	g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction, Name: "Read", FilePath: "work.go"})
	g.AddEdge(&graph.Edge{From: "caller", To: "binding", Kind: graph.EdgeCalls})
	g.AddEdge(&graph.Edge{From: "caller", To: "arg", Kind: graph.EdgeReferences})

	for _, tt := range []struct {
		name     string
		in       PRRiskInput
		wantHits []string
	}{
		{"neutral", PRRiskInput{SymbolIDs: []string{"arg"}}, nil},
		{"name", PRRiskInput{SymbolIDs: []string{"binding"}}, []string{"token"}},
		{"path", PRRiskInput{SymbolIDs: []string{"arg"}, ChangedFiles: []string{"auth/check.go"}}, []string{"auth"}},
		{"not in base", PRRiskInput{ChangedSymbols: []ChangedSymbol{
			{ID: "new", Kind: string(graph.KindLocal), Name: "token"},
		}, SymbolIDs: []string{"new"}}, []string{"token"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.in.NodeToComm = map[string]string{"binding": "aux", "arg": "params", "new": "added"}
			result := ScorePRRisk(g, tt.in)
			require.True(t, result.Incomplete)
			require.Equal(t, tt.wantHits, result.SecurityHits)
			for _, f := range result.Factors {
				if f.Axis != "security" {
					require.Zero(t, f.Score, f.Axis)
					require.Contains(t, f.Reason, "not assessed")
				}
			}
			rec := BuildReviewReceipt(result, "SUCCESS", false, true)
			require.Zero(t, rec.AffectedCount)
			require.Zero(t, rec.UncoveredCount)
			require.Zero(t, rec.CommunitySpan)
			if len(tt.wantHits) != 0 {
				require.Equal(t, RiskHigh, rec.RiskTier)
				require.True(t, rec.SecurityFlagged)
				require.Equal(t, "review-security", rec.NextSafeAction)
			} else {
				require.False(t, rec.SecurityFlagged)
				require.Equal(t, "review-impact", rec.NextSafeAction)
			}
		})
	}
	// The independently flagged binding does not outrank a real coverage gap.
	res := ScorePRRisk(g, PRRiskInput{SymbolIDs: []string{"caller", "binding"}})
	require.Equal(t, 1, res.UncoveredSymbols)
	require.Equal(t, "add-tests", BuildReviewReceipt(res, "", false, false).NextSafeAction)
}

func TestPRRisk_UnknownSeedPreservesEvidenceAndUncertainty(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction, Name: "Read", FilePath: "work.go"})
	g.AddEdge(&graph.Edge{From: "caller", To: "gone", Kind: graph.EdgeReferences, Confidence: 1})
	result := ScorePRRisk(g, PRRiskInput{SymbolIDs: []string{"gone", "gone"}})
	require.True(t, result.Incomplete)
	require.Equal(t, 1, result.TotalAffected)
	callers, ok := factorByAxis(result.Factors, "callers")
	require.True(t, ok)
	require.Equal(t, 11.11, callers.Score)
	require.Equal(t, "review-impact", BuildReviewReceipt(result, "", false, false).NextSafeAction)
}

func TestPRRisk_PartialScanKeepsObservedCallersAndTests(t *testing.T) {
	g := fanInGraph(t, "First", "work.go", 1)
	g.AddNode(&graph.Node{ID: "Second", Name: "Second", Kind: graph.KindFunction, FilePath: "work.go"})
	g.AddNode(&graph.Node{ID: "Test", Name: "Test", Kind: graph.KindFunction, FilePath: "work_test.go"})
	g.AddEdge(&graph.Edge{From: "Test", To: "First", Kind: graph.EdgeTests})
	// Neither target alone overflows. Together the first consumes the entire
	// physical budget before the second target's covering test is reached.
	for i := range ImpactNeighborLimit - 2 {
		g.AddEdge(&graph.Edge{From: "work.go::caller0", To: "First", Kind: graph.EdgeValueFlow, Line: i + 1})
	}
	g.AddEdge(&graph.Edge{From: "Test", To: "Second", Kind: graph.EdgeTests})

	result := ScorePRRisk(g, PRRiskInput{SymbolIDs: []string{"First", "Second"}, IncludeBlast: true})
	require.True(t, result.Incomplete)
	require.Zero(t, result.UncoveredSymbols)
	require.Equal(t, []string{"Test"}, result.Blast.TestIDs)
	require.True(t, result.Blast.CallersByFile["work.go"]["work.go::caller0"])
	callers, ok := factorByAxis(result.Factors, "callers")
	require.True(t, ok)
	require.Positive(t, callers.Score)
	require.Contains(t, callers.Reason, "incomplete")
	coverage, ok := factorByAxis(result.Factors, "coverage")
	require.True(t, ok)
	require.Contains(t, coverage.Reason, "incomplete")
	require.Equal(t, "review-impact", BuildReviewReceipt(result, "", false, false).NextSafeAction)
}

func TestPRRisk_CancelledCoverageDoesNotInventMissingTests(t *testing.T) {
	g := graph.New()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := ScorePRRiskContext(ctx, g, PRRiskInput{ChangedSymbols: []ChangedSymbol{
		{ID: "target", Name: "VerifyToken", Kind: string(graph.KindFunction)},
	}})
	require.True(t, result.Incomplete)
	require.Zero(t, result.UncoveredSymbols)
	require.Equal(t, "review-security", BuildReviewReceipt(result, "", false, false).NextSafeAction)
}

func TestSecurityKeywordHits(t *testing.T) {
	hits := securityKeywordHits(
		[]string{"internal/auth/session.go", "pkg/util.go"},
		[]string{"EncryptPayload", "PlainHelper"},
	)
	got := map[string]bool{}
	for _, h := range hits {
		got[h] = true
	}
	for _, want := range []string{"auth", "session", "encrypt"} {
		if !got[want] {
			t.Fatalf("expected hit %q in %v", want, hits)
		}
	}
	// No false positives from a clean path/name.
	if len(securityKeywordHits([]string{"pkg/util.go"}, []string{"Helper"})) != 0 {
		t.Fatal("expected no hits for clean inputs")
	}
}
