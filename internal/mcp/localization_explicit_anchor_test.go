//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestExploreSyntacticAnchorsDoNotSpendBudgetOnHTTPRouteMethods(t *testing.T) {
	task := `HandleMethodNotAllowed with r.GET("/base/metrics"), r.DELETE("/base/v1/organizations/:id"), then panic in tree.go getValue`
	anchors := exploreSyntacticAnchors(task)
	if len(anchors) != 3 {
		t.Fatalf("anchors = %#v, want three implementation anchors", anchors)
	}
	got := []string{anchors[0].compact, anchors[1].compact, anchors[2].compact}
	want := []string{"handlemethodnotallowed", "tree", "getvalue"}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("anchor %d = %q, want %q (all=%v)", index, got[index], want[index], got)
		}
	}
}

func TestExploreSyntacticAnchorsPreserveQualifiedMemberAlongsideOwner(t *testing.T) {
	anchors := exploreSyntacticAnchors(`Find HipChatHandler and HipChatHandler::buildContent()`)
	if len(anchors) != 2 {
		t.Fatalf("anchors = %#v, want owner and qualified member", anchors)
	}
	if anchors[0].compact != "hipchathandler" || anchors[1].compact != "hipchathandlerbuildcontent" {
		t.Fatalf("anchor compacts = [%s, %s], want owner then qualified member", anchors[0].compact, anchors[1].compact)
	}
	if anchors[1].query != "HipChatHandler buildContent" {
		t.Fatalf("qualified member lookup = %q, want literal owner and member", anchors[1].query)
	}
	if anchors[1].qualifiedName != "HipChatHandler.buildContent" {
		t.Fatalf("qualified graph name = %q, want parser owner.member name", anchors[1].qualifiedName)
	}
}

func TestExploreSyntacticAnchorsKeepQualifiedMemberInLongIssue(t *testing.T) {
	anchors := exploreSyntacticAnchors(`Title: HipChatHandler: Parameter validation/handling
The HipChat API at https://www.hipchat.com/docs/api/method/rooms/message limits the from parameter.
When a HipChatHandler is instantiated with a longer name it should fail.
Similarly, strip longer messages within HipChatHandler::buildContent().`)
	for _, anchor := range anchors {
		if anchor.qualifiedName == "HipChatHandler.buildContent" {
			return
		}
	}
	t.Fatalf("anchors = %#v, qualified member was displaced from bounded issue anchors", anchors)
}

func TestExploreSyntacticAnchorQualifiedMemberDoesNotReuseOwner(t *testing.T) {
	anchors := exploreSyntacticAnchors(`Find HipChatHandler and HipChatHandler::buildContent()`)
	if len(anchors) != 2 {
		t.Fatalf("anchors = %#v, want owner and qualified member", anchors)
	}
	owner := &rerank.Candidate{Node: &graph.Node{
		ID: "HipChatHandler.php::HipChatHandler", Name: "HipChatHandler",
		QualName: "Monolog.Handler.HipChatHandler", Kind: graph.KindType,
	}}
	member := &rerank.Candidate{Node: &graph.Node{
		ID: "HipChatHandler.php::HipChatHandler.buildContent", Name: "HipChatHandler.buildContent",
		Kind: graph.KindMethod,
	}}
	wrongOwner := &graph.Node{
		ID: "OtherHandler.php::OtherHandler.buildContent", Name: "buildContent",
		Kind: graph.KindMethod,
	}
	if !exploreSyntacticAnchorMatchesNode(anchors[1], member.Node) {
		t.Fatal("qualified member did not match its parser ID when QualName was empty")
	}
	if exploreSyntacticAnchorMatchesNode(anchors[1], wrongOwner) {
		t.Fatal("qualified member matched the same method name under a different owner")
	}
	candidates := []*rerank.Candidate{owner, member}
	if got := exploreSyntacticAnchorReusesProtected(anchors[0], candidates, map[string]struct{}{owner.Node.ID: {}}); got != owner.Node.ID {
		t.Fatalf("owner reuse = %q, want %q", got, owner.Node.ID)
	}
	used := map[string]struct{}{owner.Node.ID: {}, member.Node.ID: {}}
	if got := exploreSyntacticAnchorReusesProtected(anchors[1], candidates, used); got != member.Node.ID {
		t.Fatalf("qualified member reuse = %q, want %q instead of owner", got, member.Node.ID)
	}
}

func TestExploreExactQualifiedAnchorCandidateFindsParserName(t *testing.T) {
	anchors := exploreSyntacticAnchors(`Find HipChatHandler and HipChatHandler::buildContent()`)
	if len(anchors) != 2 {
		t.Fatalf("anchors = %#v, want owner and qualified member", anchors)
	}
	g := graph.New()
	member := &graph.Node{
		ID:   "src/Monolog/Handler/HipChatHandler.php::HipChatHandler.buildContent",
		Name: "buildContent", Kind: graph.KindMethod,
		FilePath: "src/Monolog/Handler/HipChatHandler.php", StartLine: 89,
	}
	g.AddNode(member)
	g.AddNode(&graph.Node{
		ID:   "src/Monolog/Handler/OtherHandler.php::OtherHandler.buildContent",
		Name: "OtherHandler.buildContent", Kind: graph.KindMethod,
		FilePath: "src/Monolog/Handler/OtherHandler.php", StartLine: 42,
	})
	server := &Server{graph: g}
	got := server.exploreExactQualifiedAnchorCandidate(
		context.Background(), anchors[1], nil, query.QueryOptions{},
		map[string]struct{}{}, map[string]struct{}{},
	)
	if got == nil || got.Node == nil {
		t.Fatal("exact qualified lookup returned no candidate")
	}
	if got.Node.ID != member.ID {
		t.Fatalf("exact qualified lookup = %q, want %q", got.Node.ID, member.ID)
	}
}

func TestExploreSourceRangeSpecsPairPathsWithFollowingLines(t *testing.T) {
	task := `monolog/src/Monolog/Handler/FingersCrossedHandler.php
		Lines 185 to 187
		monolog/tests/Monolog/Handler/FingersCrossedHandlerTest.php
		Lines 253 to 265`
	specs := exploreSourceRangeSpecs(task)
	if len(specs) != 2 {
		t.Fatalf("source range specs = %#v, want production and test ranges", specs)
	}
	if specs[0].File != "monolog/src/Monolog/Handler/FingersCrossedHandler.php" || specs[0].StartLine != 185 || specs[0].EndLine != 187 {
		t.Fatalf("production range = %#v", specs[0])
	}
	if specs[1].File != "monolog/tests/Monolog/Handler/FingersCrossedHandlerTest.php" || specs[1].StartLine != 253 || specs[1].EndLine != 265 {
		t.Fatalf("test range = %#v", specs[1])
	}
}

func TestExploreSourceRangeSpecsAcceptCompactUnicodeBounds(t *testing.T) {
	tests := []struct {
		name string
		task string
	}{
		{name: "compact ASCII", task: "src/Handler.php lines 185-187"},
		{name: "en dash", task: "src/Handler.php lines 185–187"},
		{name: "em dash", task: "src/Handler.php lines 185—187"},
		{name: "inline en dash", task: "src/Handler.php:185–187"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			specs := exploreSourceRangeSpecs(test.task)
			if len(specs) != 1 || specs[0].StartLine != 185 || specs[0].EndLine != 187 {
				t.Fatalf("source range specs = %#v, want 185-187", specs)
			}
		})
	}
}

func TestExploreSourceRangeDefinitionsCoverEveryDeclarationInRange(t *testing.T) {
	idx := &fileSymbolIndex{}
	first := &graph.Node{ID: "handler.php::before", Name: "before", Kind: graph.KindMethod, StartLine: 250, EndLine: 255}
	second := &graph.Node{ID: "handler.php::testPassthruOnClose", Name: "testPassthruOnClose", Kind: graph.KindMethod, StartLine: 256, EndLine: 270}
	idx.add(first)
	idx.add(second)
	idx.finalise()
	got := exploreSourceRangeDefinitions(idx, 253, 265)
	if len(got) != 2 || got[0].ID != first.ID || got[1].ID != second.ID {
		t.Fatalf("source range definitions = %#v, want both declarations in cited range", got)
	}
}

func TestExploreSourceRangeDefinitionsPreferNamedOwnerOverClosure(t *testing.T) {
	idx := &fileSymbolIndex{}
	idx.add(&graph.Node{ID: "handler.php::flushBuffer", Name: "flushBuffer", Kind: graph.KindMethod, StartLine: 170, EndLine: 200})
	idx.add(&graph.Node{ID: "handler.php::flushBuffer#closure", Name: "closure", Kind: graph.KindClosure, StartLine: 185, EndLine: 187})
	idx.finalise()
	got := exploreSourceRangeDefinitions(idx, 185, 187)
	if len(got) != 1 || got[0].ID != "handler.php::flushBuffer" {
		t.Fatalf("source range definitions = %#v, want named enclosing method", got)
	}
}

func TestPromoteExploreSourceRangeCandidatesMapsToEnclosingMethod(t *testing.T) {
	server, store := setupNavServer(t)
	start := store.GetNode(navFindMethod(t, store, "Start"))
	stop := store.GetNode(navFindMethod(t, store, "Stop"))
	task := fmt.Sprintf("svc.go\nLines %d to %d", start.StartLine, start.EndLine)
	ordinary := []*rerank.Candidate{{Node: stop, TextRank: 0, VectorRank: -1}}
	got := server.promoteExploreSourceRangeCandidates(context.Background(), task, ordinary, store, query.QueryOptions{})
	if len(got) != 2 || got[0].Node.ID != start.ID || got[1].Node.ID != stop.ID {
		t.Fatalf("promoted candidates = %#v, want cited Start then ordinary Stop", got)
	}
	if got[0].Signals[exploreSyntacticAnchorSignal] != 1 || got[0].Signals[exploreConceptComplementSignal] != 1 {
		t.Fatalf("cited candidate signals = %#v, want protected syntactic evidence", got[0].Signals)
	}
}

func TestPromoteExploreSourceRangeCandidatesStripsIsolatedRepoLabel(t *testing.T) {
	server, store := setupNavServer(t)
	start := store.GetNode(navFindMethod(t, store, "Start"))
	stop := store.GetNode(navFindMethod(t, store, "Stop"))
	task := fmt.Sprintf("monolog/svc.go\nLines %d to %d", start.StartLine, start.EndLine)
	ordinary := []*rerank.Candidate{{Node: stop, TextRank: 0, VectorRank: -1}}
	got := server.promoteExploreSourceRangeCandidates(context.Background(), task, ordinary, store, query.QueryOptions{})
	if len(got) != 2 || got[0].Node.ID != start.ID || got[1].Node.ID != stop.ID {
		t.Fatalf("promoted candidates = %#v, want repo-prefixed citation to resolve indexed svc.go", got)
	}
}

func TestExploreSourceRangeIndexRejectsAmbiguousSuffixes(t *testing.T) {
	exact := &fileSymbolIndex{}
	first := &fileSymbolIndex{}
	second := &fileSymbolIndex{}
	aliases := []string{"repo/pkg/svc.go", "pkg/svc.go", "svc.go"}
	if got := exploreSourceRangeIndex(map[string]*fileSymbolIndex{aliases[0]: exact, aliases[1]: first, aliases[2]: second}, aliases); got != exact {
		t.Fatalf("exact index = %p, want %p", got, exact)
	}
	if got := exploreSourceRangeIndex(map[string]*fileSymbolIndex{aliases[1]: first, aliases[2]: second}, aliases); got != nil {
		t.Fatalf("ambiguous suffix index = %p, want nil", got)
	}
	if got := exploreSourceRangeIndex(map[string]*fileSymbolIndex{aliases[1]: first}, aliases); got != first {
		t.Fatalf("unique suffix index = %p, want %p", got, first)
	}
}

func TestExploreLocalizationTestLaneCandidateKeepsCitedTestRange(t *testing.T) {
	node := &graph.Node{
		ID: "tests/HandlerTest.php::testPassthruOnClose", Name: "testPassthruOnClose",
		Kind: graph.KindMethod, FilePath: "tests/HandlerTest.php", Meta: map[string]any{"is_test": true},
	}
	candidate := &rerank.Candidate{Node: node, Signals: map[string]float64{exploreSourceRangeSignal: 1}}
	if exploreLocalizationTestLaneCandidate("passthru level failure", candidate) {
		t.Fatal("explicitly cited test range was demoted")
	}
	delete(candidate.Signals, exploreSourceRangeSignal)
	if !exploreLocalizationTestLaneCandidate("passthru level failure", candidate) {
		t.Fatal("ordinary test candidate was not demoted")
	}
}

func TestExploreSyntacticAnchorsCollapseAssignedAndBareFlags(t *testing.T) {
	anchors := exploreSyntacticAnchors(`rg panic caused by --replace, --multiline, a particular pattern, and search text containing repeats and newlines. Panic message: "slice index starts at x but ends at y" where x and y are integers and y < x. Reproduction: rg "(^|[^a-z])((([a-z]+)?)\s)?b(\s([a-z]+)?)($|[^a-z])" --replace=x --multiline lines2.txt where lines2.txt contains " b b b b b b b b\nc". Also reproduces with lines5.txt containing " b\nb\nb\nb\nc". Bug is very sensitive to exact pattern and text.`)
	if len(anchors) != 2 {
		t.Fatalf("anchors = %#v, want one replace lane and one multiline lane", anchors)
	}
	if anchors[0].compact != "replace" || anchors[1].compact != "multiline" {
		t.Fatalf("anchor compacts = [%s, %s], want replace then multiline", anchors[0].compact, anchors[1].compact)
	}
}

func TestExploreSyntacticAnchorCompetitionIsScopedToBareCompoundCallable(t *testing.T) {
	anchor, ok := newExploreSyntacticAnchor("--replace")
	if !ok {
		t.Fatal("replace flag did not produce a syntactic anchor")
	}
	separator := &rerank.Candidate{Node: &graph.Node{
		ID: "crates/printer/src/util.rs::replace_separator", Name: "replace_separator",
		QualName: "replace_separator", Kind: graph.KindFunction, FilePath: "crates/printer/src/util.rs",
		StartLine: 10, EndLine: 210,
	}}
	replacement := &rerank.Candidate{Node: &graph.Node{
		ID: "crates/printer/src/util.rs::Replacer.replacement", Name: "replacement",
		QualName: "Replacer.replacement", Kind: graph.KindMethod, FilePath: "crates/printer/src/util.rs",
		StartLine: 113, EndLine: 124,
	}}
	replaceAll := &rerank.Candidate{Node: &graph.Node{
		ID: "crates/printer/src/util.rs::Replacer.replace_all", Name: "replace_all",
		QualName: "Replacer.replace_all", Kind: graph.KindMethod, FilePath: "crates/printer/src/util.rs",
		StartLine: 55, EndLine: 111,
	}}
	candidates := []*rerank.Candidate{separator, replacement, replaceAll}
	usedIDs, usedFiles := map[string]struct{}{}, map[string]struct{}{}
	if !exploreSyntacticAnchorNeedsLexicalCompetition(anchor, separator) {
		t.Fatal("bare replace anchor prematurely settled on compound replace_separator")
	}
	ordinary := exploreSyntacticAnchorCandidate(
		anchor, candidates, query.QueryOptions{}, usedIDs, usedFiles,
	)
	if ordinary == nil || ordinary.Node.ID != separator.Node.ID {
		t.Fatalf("ordinary selection = %#v, want stable first candidate", ordinary)
	}
	competing := exploreSyntacticAnchorCompetingCandidate(
		anchor, candidates, query.QueryOptions{}, usedIDs, usedFiles,
	)
	if competing == nil || competing.Node.ID != replaceAll.Node.ID {
		t.Fatalf("competing selection = %#v, want specific replace_all implementation despite larger generic body", competing)
	}

	explicit, ok := newExploreSyntacticAnchor("replace_separator")
	if !ok {
		t.Fatal("explicit replace_separator did not produce an anchor")
	}
	if exploreSyntacticAnchorNeedsLexicalCompetition(explicit, separator) {
		t.Fatal("multi-term explicit replace_separator was treated as ambiguous")
	}
	exact := &rerank.Candidate{Node: &graph.Node{
		ID: "crates/printer/src/util.rs::replace", Name: "replace",
		Kind: graph.KindFunction, FilePath: "crates/printer/src/util.rs",
	}}
	if exploreSyntacticAnchorNeedsLexicalCompetition(anchor, exact) {
		t.Fatal("atomic exact replace match was treated as ambiguous")
	}
	if got := exploreSyntacticAnchorFetchLimit(anchor, separator); got != exploreSyntacticAnchorCompetitionFetch {
		t.Fatalf("ambiguous replace fetch = %d, want %d", got, exploreSyntacticAnchorCompetitionFetch)
	}
	if got := exploreSyntacticAnchorFetchLimit(explicit, separator); got != exploreSyntacticAnchorFetch {
		t.Fatalf("exact replace_separator fetch = %d, want %d", got, exploreSyntacticAnchorFetch)
	}
}

func TestMarkExploreSyntacticAnchorCandidateCarriesDedicatedProvenanceSignal(t *testing.T) {
	shared := map[string]float64{"existing": 1}
	candidate := &rerank.Candidate{Node: &graph.Node{ID: "pkg/util.rs::Replacer.replace_all"}, Signals: shared}
	sibling := &rerank.Candidate{Node: &graph.Node{ID: "pkg/lines.rs::lines"}, Signals: shared}
	markExploreSyntacticAnchorCandidate(candidate)
	if candidate.Signals[exploreConceptComplementSignal] != 1 || candidate.Signals[exploreSyntacticAnchorSignal] != 1 {
		t.Fatalf("signals = %#v, want concept retention plus syntactic provenance", candidate.Signals)
	}
	if sibling.Signals[exploreConceptComplementSignal] != 0 || sibling.Signals[exploreSyntacticAnchorSignal] != 0 {
		t.Fatalf("syntactic provenance leaked to unselected sibling: %#v", sibling.Signals)
	}
	if candidate.Signals["existing"] != 1 {
		t.Fatalf("existing signal was lost: %#v", candidate.Signals)
	}
}

func TestExploreQueryPathAnchorsIgnoreHTTPRouteExamples(t *testing.T) {
	query := `HandleMethodNotAllowed r.GET("/base/metrics") r.GET("/base/v1/:id/devices") panic in github.com/gin-gonic/gin.(*node).getValue at tree.go:637`
	syntactic := exploreSyntacticAnchors(query)
	if len(syntactic) != 3 || syntactic[2].compact != "tree" {
		t.Fatalf("stack source location anchor = %#v, want trailing tree", syntactic)
	}
	anchors, hasDirectory := exploreQueryPathAnchors(query)
	if hasDirectory || len(anchors) != 0 {
		t.Fatalf("runtime routes became source paths: anchors=%v hasDirectory=%v", anchors, hasDirectory)
	}
	node := &graph.Node{
		ID:       "tree.go::node.getValue",
		Name:     "getValue",
		QualName: "node.getValue",
		Kind:     graph.KindMethod,
		FilePath: "tree.go",
	}
	if !exploreLocalizationExplicitAnchor(query, node) {
		t.Fatal("explicit tree.go/getValue anchor was hidden by HTTP route examples")
	}
}

func TestLocalizationEvidenceTargetsPreserveProtectedSyntacticAnchorBeforeDraftRelations(t *testing.T) {
	head := exploreTarget{node: &graph.Node{
		ID: "crates/core/flags/hiargs.rs::suggest_multiline", Name: "suggest_multiline",
		QualName: "suggest_multiline", Kind: graph.KindFunction, FilePath: "crates/core/flags/hiargs.rs",
	}}
	unrelated := exploreTarget{node: &graph.Node{
		ID: "crates/core/flags/hiargs.rs::BinaryMode.Auto", Name: "Auto",
		QualName: "BinaryMode.Auto", Kind: graph.KindMethod, FilePath: "crates/core/flags/hiargs.rs",
	}}
	replaceAll := exploreTarget{
		node: &graph.Node{
			ID: "crates/printer/src/util.rs::Replacer.replace_all", Name: "replace_all",
			QualName: "Replacer.replace_all", Kind: graph.KindMethod, FilePath: "crates/printer/src/util.rs",
		},
		conceptComplement: true,
	}
	targets := []exploreTarget{head, unrelated, replaceAll}
	selected := localizationEvidenceTargetsFromDraft(
		"--replace with --multiline panics while replacing repeated matches",
		"",
		targets,
		[]exploreDraftEntry{{node: head.node}, {node: unrelated.node}, {node: replaceAll.node}},
	)
	if len(selected) != len(targets) {
		t.Fatalf("selected = %#v, want all targets", selected)
	}
	if selected[0].node.ID != head.node.ID || selected[1].node.ID != replaceAll.node.ID {
		t.Fatalf("selected order = [%s, %s], want retrieval head then protected replace anchor", selected[0].node.ID, selected[1].node.ID)
	}
}

func TestLocalizationEvidenceTargetsPrioritizeExplicitConsumerBeforeCausalOwner(t *testing.T) {
	explicit := exploreTarget{node: &graph.Node{
		ID:       "src/Monolog/Handler/StreamHandler.php::StreamHandler.write",
		Name:     "write",
		QualName: "StreamHandler.write",
		Kind:     graph.KindMethod,
		FilePath: "src/Monolog/Handler/StreamHandler.php",
	}}
	owner := exploreTarget{
		node: &graph.Node{
			ID:       "src/Monolog/Handler/RotatingFileHandler.php::RotatingFileHandler.__construct",
			Name:     "__construct",
			QualName: "RotatingFileHandler.__construct",
			Kind:     graph.KindMethod,
			FilePath: "src/Monolog/Handler/RotatingFileHandler.php",
		},
		divergentDefaultOwner: true,
	}
	ownerType := exploreTarget{
		node: &graph.Node{
			ID:       "src/Monolog/Handler/RotatingFileHandler.php::RotatingFileHandler",
			Name:     "RotatingFileHandler",
			QualName: "RotatingFileHandler",
			Kind:     graph.KindType,
			FilePath: "src/Monolog/Handler/RotatingFileHandler.php",
		},
		divergentDefaultType: true,
	}
	targets := []exploreTarget{owner, ownerType, explicit}
	selected := localizationEvidenceTargetsFromDraft(
		"chmod failure in src/Monolog/Handler/StreamHandler.php::StreamHandler.write",
		owner.node.ID,
		targets,
		[]exploreDraftEntry{{node: owner.node}, {node: ownerType.node}, {node: explicit.node}},
	)
	if len(selected) < 2 {
		t.Fatalf("selected = %#v, want explicit target plus causal owner", selected)
	}
	if selected[0].node.ID != explicit.node.ID || selected[1].node.ID != owner.node.ID {
		t.Fatalf("selected order = [%s, %s], want explicit consumer then causal owner", selected[0].node.ID, selected[1].node.ID)
	}
}

func TestExploreDirectoryPathSyntaxAndSpecificity(t *testing.T) {
	for _, ext := range []string{".astro", ".cjs", ".cshtml", ".cts", ".mjs", ".mts", ".razor", ".svelte", ".vue"} {
		require.True(t, exploreSourceExtension(ext), "expected source extension: %s", ext)
	}
	_, ok := exploreDottedQualifiedMention("PaymentList.vue")
	require.False(t, ok, "SFC filename must not misparse as Owner.member")

	for _, prompt := range []string{
		"Inspect app/pages/account/payment/index.vue and fetchPayments",
		"Inspect app/pages/account/payment/index.vue:106. Then check fetchPayments",
		"Inspect `src/payments.ts`:42 and app/pages/account/payment/index.vue:106-120",
		"Inspect app/pages/[id]/index.vue and src/routes/account/+page.svelte",
		`r.GET("/base/metrics") r.DELETE("/base/v1/:id") app/pages/account/payment/index.vue::toEdit`,
	} {
		for _, a := range exploreSyntacticAnchors(prompt) {
			require.NotEqual(t, "index.vue", a.source, "prompt=%q leaked bare index.vue anchor", prompt)
			require.NotEqual(t, "page.svelte", a.source, "prompt=%q leaked bare page.svelte anchor", prompt)
			require.NotContains(t, a.source, "/", "prompt=%q leaked slash path into syntactic anchors", prompt)
		}
	}
	qualAnchors := exploreSyntacticAnchors(`r.GET("/base/metrics") r.DELETE("/base/v1/:id") app/pages/account/payment/index.vue::toEdit`)
	require.Len(t, qualAnchors, 1)
	require.Equal(t, "toedit", qualAnchors[0].source)
	require.Equal(t, "edit", qualAnchors[0].compact)

	specs := exploreSourceRangeSpecs("Check `src/payments.ts`:42 and app/pages/[id]/index.vue:106-120.")
	require.Len(t, specs, 2)
	require.Equal(t, rangeSpec{File: "src/payments.ts", StartLine: 42, EndLine: 42}, specs[0])
	require.Equal(t, rangeSpec{File: "app/pages/[id]/index.vue", StartLine: 106, EndLine: 120}, specs[1])

	// path::symbol sets hasDirectory without emitting a whole-file anchor and
	// refuses repo-prefix stripping by default (preventing unscoped multi-repo collisions).
	pathSymQuery := "Trace capture failure in `src/payments.ts::capture`."
	pathAnchors, hasDir := exploreQueryPathAnchors(pathSymQuery)
	require.True(t, hasDir)
	require.Empty(t, pathAnchors, "path::symbol must set hasDirectory without emitting a whole-file anchor")
	bareCapture := &graph.Node{ID: "src/payments.ts::capture", Name: "capture", Kind: graph.KindFunction, FilePath: "src/payments.ts"}
	siblingRefund := &graph.Node{ID: "src/payments.ts::refund", Name: "refund", Kind: graph.KindFunction, FilePath: "src/payments.ts"}
	otherRefund := &graph.Node{ID: "other/payments.ts::refund", Name: "refund", Kind: graph.KindFunction, FilePath: "other/payments.ts"}
	repoACapture := &graph.Node{ID: "repo-a/src/payments.ts::capture", Name: "capture", Kind: graph.KindFunction, FilePath: "repo-a/src/payments.ts", RepoPrefix: "repo-a"}
	repoBCapture := &graph.Node{ID: "repo-b/src/payments.ts::capture", Name: "capture", Kind: graph.KindFunction, FilePath: "repo-b/src/payments.ts", RepoPrefix: "repo-b"}
	require.True(t, exploreLocalizationExplicitAnchor(pathSymQuery, bareCapture))
	require.False(t, exploreLocalizationExplicitAnchor(pathSymQuery, siblingRefund))
	require.False(t, exploreLocalizationExplicitAnchor(pathSymQuery, otherRefund))
	require.True(t, exploreDraftExactAnchor(pathSymQuery, bareCapture))
	require.False(t, exploreDraftExactAnchor(pathSymQuery, siblingRefund))
	require.False(t, exploreDraftExactAnchor(pathSymQuery, otherRefund))
	require.False(t, exploreLocalizationExplicitAnchor(pathSymQuery, repoACapture), "unscoped path::symbol must not strip repo-a prefix")
	require.False(t, exploreLocalizationExplicitAnchor(pathSymQuery, repoBCapture), "unscoped path::symbol must not strip repo-b prefix")
	require.True(t, exploreLocalizationExplicitAnchor("Trace capture failure in `repo-a/src/payments.ts::capture`.", repoACapture))
	require.False(t, exploreLocalizationExplicitAnchor("Trace capture failure in `repo-a/src/payments.ts::capture`.", repoBCapture))

	inlineTestNode := &graph.Node{
		ID: "src/util.rs::test_replace", Name: "test_replace", Kind: graph.KindFunction,
		FilePath: "src/util.rs", Meta: map[string]any{"is_test": true},
	}
	require.False(t, exploreLocalizationExplicitAnchor("Check replacement logic in src/util.rs", inlineTestNode))
	require.True(t, exploreLocalizationExplicitAnchor("Check failing unit tests in src/util.rs", inlineTestNode))
}

func TestExploreCitedFileCompletionAuthorityAndLongReportIsolation(t *testing.T) {
	prefixedSFC := &graph.Node{
		ID: "frontend/app/pages/account/payment/index.vue::index", Name: "index", Kind: graph.KindType,
		FilePath: "frontend/app/pages/account/payment/index.vue", RepoPrefix: "frontend", StartLine: 1, EndLine: 125,
	}
	// Unprefixed graph shape (as built by `gortex eval-server`): normalizedPath == anchor
	// even without repo stripping, so completion authority must still gate on query class / evidence.
	unprefixedSFC := &graph.Node{
		ID: "app/pages/account/payment/index.vue::index", Name: "index", Kind: graph.KindType,
		FilePath: "app/pages/account/payment/index.vue", StartLine: 1, EndLine: 125,
	}
	unprefixedCapture := &graph.Node{
		ID: "src/payments.ts::capture", Name: "capture", Kind: graph.KindFunction,
		FilePath: "src/payments.ts", StartLine: 10, EndLine: 25,
	}

	shortConcept := "Check app/pages/account/payment/index.vue where payment methods fail to refresh"
	longReport := "Payment page fails to refresh methods on account navigation\n\n" +
		strings.Repeat("Users navigating between account tabs observe stale state when reloading methods. ", 4) + "\n" +
		"Check `app/pages/account/payment/index.vue` where `useLazyAsyncData('fetch-payments')` runs.\n"
	fourFiles := "Compare app/pages/account/payment/index.vue, app/pages/account/billing/index.vue, app/pages/checkout/payment/index.vue, and app/pages/account/profile/index.vue"

	for _, tc := range []struct {
		name string
		node *graph.Node
	}{
		{name: "prefixed_graph", node: prefixedSFC},
		{name: "unprefixed_graph", node: unprefixedSFC},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Direct QueryClassPath query with unambiguously resolved citedFile may complete.
			require.True(t, exploreAnswerReady("app/pages/account/payment/index.vue", []exploreTarget{{node: tc.node, citedFile: true}}))
			require.Equal(t, tc.node.ID, exploreLocalizationExplicitTarget("app/pages/account/payment/index.vue", []exploreTarget{{node: tc.node, citedFile: true}}))

			// Concept tasks (short, long reports, and multi-file lists) must not gain
			// terminal completion authority from a bare file path or citedFile alone.
			for _, conceptTask := range []string{shortConcept, longReport, fourFiles} {
				require.False(t, exploreAnswerReady(conceptTask, []exploreTarget{{node: tc.node, citedFile: true}}), conceptTask)
				require.Empty(t, exploreLocalizationExplicitTarget(conceptTask, []exploreTarget{{node: tc.node, citedFile: true}}), conceptTask)
			}
			// Verified exact literal evidence still grants completion authority on concept tasks.
			require.True(t, exploreAnswerReady(shortConcept, []exploreTarget{{node: tc.node, citedFile: true, exactContent: true}}))
		})
	}
	// Explicit path::symbol on an unprefixed graph still grants completion authority.
	require.True(t, exploreAnswerReady("Trace failure in src/payments.ts::capture", []exploreTarget{{node: unprefixedCapture, citedFile: true}}))
	require.Equal(t, unprefixedCapture.ID, exploreLocalizationExplicitTarget("Trace failure in src/payments.ts::capture", []exploreTarget{{node: unprefixedCapture, citedFile: true}}))

	// Non-cited bare-basename lookups (single-token, file:line, and concept tasks)
	// must retain main's basename completion and explicit-target authority.
	watcherNode := &graph.Node{
		ID: "internal/indexer/watcher.go::Watcher.handleRename", Name: "handleRename",
		QualName: "Watcher.handleRename", Kind: graph.KindMethod, FilePath: "internal/indexer/watcher.go",
	}
	toolsNode := &graph.Node{
		ID: "internal/mcp/tools_explore.go::handleExplore", Name: "handleExplore",
		QualName: "Server.handleExplore", Kind: graph.KindMethod, FilePath: "internal/mcp/tools_explore.go",
	}
	for _, tc := range []struct {
		task string
		node *graph.Node
	}{
		{task: "watcher.go", node: watcherNode},
		{task: "tools_explore.go:120", node: toolsNode},
		{task: "Why does watcher.go drop rename events", node: watcherNode},
	} {
		require.True(t, exploreAnswerReady(tc.task, []exploreTarget{{node: tc.node}}), tc.task)
		require.Equal(t, tc.node.ID, exploreLocalizationExplicitTarget(tc.task, []exploreTarget{{node: tc.node}}), tc.task)
		require.Equal(t, tc.node.ID, exploreLocalizationExactTarget(tc.task, []exploreTarget{{node: tc.node}}), tc.task)
	}

	// A nonexistent backticked path in a long report must not disable structural
	// bodies or the bare-literal lane.
	missingPathReport := "Session token validation rejects valid refresh requests under concurrent rotation.\n\n" +
		strings.Repeat("Active workers observe stale refresh tokens after key rotation completes in background loops. ", 4) + "\n" +
		"Note: checked `does/not/exist/missing_handler.ts` earlier, see refresh_token_expired_v2.\n"
	require.True(t, exploreAllowsStructuralBody(missingPathReport))
	shaped := stripLeadingExploreDirective(shapeExploreQuery(missingPathReport))
	require.True(t, exploreBareLiteralLaneEligible(missingPathReport, shaped, true, false, nil, nil))
}

func TestExploreCitedFilePreservesRustTypedAnchorProjection(t *testing.T) {
	rustSrv := newIndexedRustTypedAnchorLocalizationServer(t)
	rustTask := "--multiline with --replace in src/standard.rs causes duplicate output when a match spans multiple lines and printer prints the same match multiple times"
	replacerNode := rustSrv.graph.GetNode("rust-fixture/src/standard.rs::StandardSink.replacer")
	printMatchNode := rustSrv.graph.GetNode("rust-fixture/src/standard.rs::StandardSink.print_match")
	require.NotNil(t, replacerNode)
	require.NotNil(t, printMatchNode)

	promotedRust := rustSrv.promoteExploreSourceRangeCandidates(
		context.Background(),
		rustTask,
		[]*rerank.Candidate{{Node: replacerNode, Score: 1.2}, {Node: printMatchNode, Score: 0.8}},
		rustSrv.engineFor(context.Background()).Reader(),
		query.QueryOptions{RepoAllow: map[string]bool{"rust-fixture": true}},
	)
	require.NotEmpty(t, promotedRust)
	require.Equal(t, replacerNode.ID, promotedRust[0].Node.ID)

	rustEnv := callIndexedRustTypedAnchorLocalization(t, rustSrv, rustTask, 10)
	foundProjected := false
	for _, ev := range rustEnv.Evidence {
		if filepath.Base(ev.File) == "util.rs" && ev.Name == "replace_all" && ev.Provenance == localizationProvenanceTypedAnchorProjection {
			foundProjected = true
		}
	}
	require.True(t, foundProjected, "expected util.rs::replace_all typed-anchor projection, got %#v", rustEnv.Evidence)
}

func TestExploreHandleExploreRepoPrefixedVueSFC(t *testing.T) {
	vueRoot := t.TempDir()
	vueFiles := map[string]string{
		"app/pages/index.vue":                  "<script setup lang=\"ts\">\nconst home = true\n</script>\n<template><div>home</div></template>\n",
		"app/pages/account/payment/index.vue":  "<script setup lang=\"ts\">\nconst { data } = useLazyAsyncData('fetch-payments', () => fetchAccountPaymentMethods())\nfunction toEdit() { return data }\n</script>\n<template><div>payment</div></template>\n",
		"app/pages/account/billing/index.vue":  "<script setup lang=\"ts\">\nconst billing = true\n</script>\n<template><div>billing</div></template>\n",
		"app/pages/checkout/payment/index.vue": "<script setup lang=\"ts\">\nconst checkout = true\n</script>\n<template><div>checkout</div></template>\n",
		"app/composables/usePayments.ts":       "export function fetchAccountPaymentMethods() {\n  return ['card']\n}\n",
	}
	for rel, body := range vueFiles {
		full := filepath.Join(vueRoot, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	vueStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "vue.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vueStore.Close()) })
	reg := parser.NewRegistry()
	reg.Register(languages.NewVueExtractor())
	reg.Register(languages.NewTypeScriptExtractor())
	vueIdx := indexer.New(vueStore, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	vueIdx.SetRepoPrefix("frontend")
	vueIdx.SetWorkspaceID("frontend")
	vueIdx.SetProjectID("frontend")
	_, err = vueIdx.IndexCtx(context.Background(), vueRoot)
	require.NoError(t, err)
	vueEng := query.NewEngine(vueStore)
	vueEng.SetSearchProvider(vueIdx.Search)
	vueSrv := NewServer(vueEng, vueStore, vueIdx, nil, zap.NewNop(), nil)

	callLocalize := func(task string, maxSyms int) localizationExploreEnvelope {
		req := mcpgo.CallToolRequest{}
		req.Params.Arguments = map[string]any{
			"task": task, "localize": true, "max_symbols": maxSyms, "repository_id": "frontend",
		}
		res, callErr := vueSrv.handleExplore(context.Background(), req)
		require.NoError(t, callErr)
		require.False(t, res.IsError)
		var env localizationExploreEnvelope
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcpgo.TextContent).Text), &env))
		return env
	}

	oneSlot := callLocalize("Investigate fetch account payment methods in app/pages/account/payment/index.vue", 1)
	require.Equal(t, []string{"frontend/app/pages/account/payment/index.vue::index"}, oneSlot.Symbols)

	longReport := "Payment page fails to refresh methods on account navigation\n\n" +
		strings.Repeat("Users navigating between account tabs observe stale state when reloading methods. ", 4) + "\n" +
		"Check `app/pages/account/payment/index.vue` where `useLazyAsyncData('fetch-payments')` runs.\n"
	longEnv := callLocalize(longReport, 8)
	require.Contains(t, longEnv.Symbols, "frontend/app/pages/account/payment/index.vue::index")
	require.NotContains(t, longEnv.Symbols, "frontend/app/pages/index.vue::index")

	taskReq := mcpgo.CallToolRequest{}
	taskReq.Params.Arguments = map[string]any{
		"task": "Check app/pages/account/payment/index.vue and useLazyAsyncData('fetch-payments')", "repository_id": "frontend",
	}
	taskRes, err := vueSrv.handleExplore(context.Background(), taskReq)
	require.NoError(t, err)
	require.Contains(t, taskRes.Content[0].(mcpgo.TextContent).Text, "frontend/app/pages/account/payment/index.vue")

	threePages := callLocalize(
		"Compare app/pages/account/payment/index.vue, app/pages/account/billing/index.vue, and app/pages/checkout/payment/index.vue when fetching account payment methods",
		4,
	)
	require.Contains(t, threePages.Symbols, "frontend/app/pages/account/payment/index.vue::index")
	require.Contains(t, threePages.Symbols, "frontend/app/pages/account/billing/index.vue::index")
	require.Contains(t, threePages.Symbols, "frontend/app/pages/checkout/payment/index.vue::index")
	require.NotContains(t, threePages.Symbols, "frontend/app/pages/index.vue::index")
}

func TestExploreQuotedRecallTermsSingleQuotedCodeLiterals(t *testing.T) {
	positives := []struct {
		task string
		want []string
	}{
		{task: "Check useLazyAsyncData('fetch-payments') in payment page", want: []string{"fetch-payments"}},
		{task: "Inspect `useLazyAsyncData('fetch-payments', () => load())`", want: []string{"fetch-payments"}},
		{task: "Check useState<string>('mode') default", want: []string{"mode"}},
		{task: "Check why `index.vue`'s useLazyAsyncData('fetch-payments') fails", want: []string{"index.vue", "fetch-payments"}},
		{task: "Config object { key: 'simple' } overrides default", want: []string{"simple"}},
		{task: "Check keys ['fetch-payments', 'account-list'] in loader", want: []string{"fetch-payments", "account-list"}},
		{task: "Check roles [user, 'admin'] in middleware", want: []string{"admin"}},
		{task: "Check fallback [None, 'default'] value", want: []string{"default"}},
		{task: "Check pair [f(x), 'fallback'] result", want: []string{"fallback"}},
		{task: "Check why `\"` breaks useLazyAsyncData('fetch-payments')", want: []string{"fetch-payments"}},
		{task: `Unexpected " before useLazyAsyncData('fetch-payments')`, want: []string{"fetch-payments"}},
		{task: "Backticked key `'fetch-payments'` is stale", want: []string{"fetch-payments"}},
		{task: "Check `'pending'` status in payment loader", want: []string{"pending"}},
		{task: "Error `'connection reset by peer'` during fetch", want: []string{"connection reset by peer"}},
		{task: "Verify country code mapping in params('en')", want: []string{"en"}},
	}
	for _, tc := range positives {
		require.Equal(t, tc.want, exploreQuotedRecallTerms(tc.task), tc.task)
		require.Equal(t, tc.want, exploreQuotedRecallClaimTerms(tc.task), tc.task)
	}

	// Standalone plain-prose code keys aid retrieval without arming claim gates.
	retrievalOnly := []struct {
		task string
		want []string
	}{
		{task: "Cache key 'fetch_payments' expires early", want: []string{"fetch_payments"}},
		{task: "Event 'account.payment' or 'payment:selected' is dropped", want: []string{"account.payment", "payment:selected"}},
		{task: "See 'user_id' and 'update:modelValue' fields", want: []string{"user_id", "update:modelValue"}},
	}
	for _, tc := range retrievalOnly {
		require.Equal(t, tc.want, exploreQuotedRecallTerms(tc.task), tc.task)
		require.Empty(t, exploreQuotedRecallClaimTerms(tc.task), tc.task)
	}

	fencedTask := "Request fails during hydration:\n```ts\nuseLazyAsyncData('fetch-fenced-payments')\n```\n"
	require.Equal(t, []string{"fetch-fenced-payments"}, exploreQuotedRecallTerms(fencedTask))
	require.Empty(t, exploreQuotedRecallClaimTerms(fencedTask))

	for _, neg := range []string{
		"customer's card isn't saved",
		"customers' cards fail validation",
		"fn parse<'a>(input: &'a str) -> &'a str",
		"perform a ('soft') delete on the record",
		"modes: 'simple', 'advanced'",
		"user clicked 'Submit.' twice",
		"see [the docs, 'here'] for details",
		"use params('id') when fetching records",
		"Why does emit('a:b') not fire",
		"Trace useFetch('/api/payments') handler",
		"open the file in 'read-only' mode",
		"this is an 'either/or' choice",
		"fails on 'macOS' and 'iPhone' browsers",
		"for example, 'e.g.' should be ignored",
		"run sed 's/v1/v2/g' on the output",
		"keep a '16:9' aspect ratio",
	} {
		require.Empty(t, exploreQuotedRecallTerms(neg), neg)
		require.Empty(t, exploreQuotedRecallClaimTerms(neg), neg)
	}
}
