//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestExploreSyntacticAnchorsNormalizeFlagsAndIdentifiers(t *testing.T) {
	anchors := exploreSyntacticAnchors("replacement breaks when --replace --only-matching use replace_all through DevtoolsOptions; ignore `quoted_name`")
	require.Len(t, anchors, 3)
	require.Equal(t, "replace", anchors[0].compact)
	require.Equal(t, "onlymatching", anchors[1].compact)
	require.Equal(t, "devtoolsoptions", anchors[2].compact)
}

func TestExploreSyntacticAnchorIdentifierPrefixMorphology(t *testing.T) {
	anchors := exploreSyntacticAnchors("the --replace path fails")
	require.Len(t, anchors, 1)
	anchor := anchors[0]
	for _, identifier := range []string{"Replacer", "replace_all", "replaceAll"} {
		require.True(t, exploreSyntacticAnchorMatchesIdentifier(anchor, identifier), identifier)
	}
	require.False(t, exploreSyntacticAnchorMatchesIdentifier(anchor, "configure_context"))
}

func TestReserveExploreSyntacticAnchorCandidatesPreservesHeadAndDiversity(t *testing.T) {
	makeCandidate := func(id, name, file string) *rerank.Candidate {
		return &rerank.Candidate{Node: &graph.Node{
			ID: id, Name: name, QualName: name, Kind: graph.KindFunction, FilePath: file,
		}}
	}
	candidates := []*rerank.Candidate{
		makeCandidate("semantic", "search_execution", "search.rs"),
		makeCandidate("noise-a", "configure_output", "args.rs"),
		makeCandidate("noise-b", "print_match", "printer.rs"),
		makeCandidate("replace", "replace_all", "util.rs"),
		makeCandidate("only", "only_matching", "config.rs"),
	}

	got := reserveExploreSyntacticAnchorCandidates(
		"interaction between --replace and --only-matching",
		candidates,
		map[int]string{0: "replace", 1: "only"},
		3,
	)
	require.Equal(t, "semantic", got[0].Node.ID)
	window := map[string]bool{}
	for _, candidate := range got[:3] {
		window[candidate.Node.ID] = true
	}
	require.True(t, window["replace"])
	require.True(t, window["only"])
}

func TestExploreSyntacticAnchorCandidatePrefersCallableExactStem(t *testing.T) {
	anchor := exploreSyntacticAnchors("failure in --replace")[0]
	candidates := []*rerank.Candidate{
		{Node: &graph.Node{ID: "replacement", Name: "Replacement", Kind: graph.KindType, FilePath: "args.rs"}},
		{Node: &graph.Node{ID: "replacer", Name: "Replacer", Kind: graph.KindType, FilePath: "replacer.rs"}},
		{Node: &graph.Node{ID: "replace-all", Name: "replace_all", Kind: graph.KindMethod, FilePath: "util.rs"}},
	}

	got := exploreSyntacticAnchorCandidate(anchor, candidates, query.QueryOptions{}, map[string]struct{}{}, map[string]struct{}{})
	require.NotNil(t, got)
	require.Equal(t, "replace-all", got.Node.ID)
}

func TestExploreSyntacticAnchorEvidenceBlocksMissingImplementation(t *testing.T) {
	target := exploreTarget{
		node: &graph.Node{
			ID: "repo/config.rs::multi_line", Name: "multi_line", QualName: "Config.multi_line",
			Kind: graph.KindMethod, FilePath: "repo/config.rs",
		},
		source:                "fn multi_line(&mut self, yes: bool) { if yes { self.multi_line = true; } }",
		conceptImplementation: true,
	}
	require.False(t, exploreSyntacticAnchorEvidenceReady("replacement fails with --replace and --multiline", []exploreTarget{target}))
}

func TestExploreAnswerReadyRequiresAllSyntacticAnchors(t *testing.T) {
	target := exploreTarget{
		node: &graph.Node{
			ID: "repo/util.rs::replace_multiline", Name: "replace_multiline", QualName: "util.replace_multiline",
			Kind: graph.KindFunction, FilePath: "repo/util.rs",
		},
		source: `fn replace_multiline(input: &str) -> String {
		if input.contains('\n') { perform_replacement(input) } else { input.to_owned() }
	}`,
		conceptImplementation: true,
	}
	require.True(t, exploreAnswerReady("replacement behavior for --replace and --multiline", []exploreTarget{target}))

	missing := target
	missing.node = &graph.Node{
		ID: "repo/config.rs::multi_line", Name: "multi_line", QualName: "Config.multi_line",
		Kind: graph.KindMethod, FilePath: "repo/config.rs",
	}
	missing.source = "fn multi_line(&mut self, yes: bool) { if yes { self.multi_line = true; } }"
	require.False(t, exploreAnswerReady("replacement behavior for --replace and --multiline", []exploreTarget{missing}))
}

func TestExploreDraftGenericCandidateRecognizesOneStepForwarders(t *testing.T) {
	fixtures := []struct {
		name   string
		source string
	}{
		{
			name: "rust tail expression",
			source: `fn replace_with_captures_at(&self, caps: &Captures, dst: &mut Vec<u8>, at: usize) {
				(*self).replace_with_captures_at(caps, dst, at)
			}`,
		},
		{name: "csharp expression body", source: "string Replace(string value) => inner.Replace(value);"},
		{name: "kotlin expression body", source: "fun replace(value: String) = delegate.replace(value)"},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			node := &graph.Node{ID: fixture.name, Name: "replace_with_captures_at", Kind: graph.KindMethod}
			require.True(t, exploreDraftGenericCandidate(node, fixture.source))
		})
	}
}

func TestExploreAnswerReadyRejectsGenericAnchorForwarder(t *testing.T) {
	target := exploreTarget{
		node: &graph.Node{
			ID: "repo/replacer.rs::replace_with_captures_at", Name: "replace_with_captures_at",
			QualName: "ReplacerRef.replace_with_captures_at", Kind: graph.KindMethod, FilePath: "repo/replacer.rs",
		},
		source: `fn replace_with_captures_at(&self, caps: &Captures, dst: &mut Vec<u8>, at: usize) {
			(*self).replace_with_captures_at(caps, dst, at)
		}`,
		conceptImplementation: true,
	}
	require.False(t, exploreAnswerReady("locate replacement implementation for --replace", []exploreTarget{target}))
}

func TestRefinementPrefersConcreteAnchorOwnerOverForwarder(t *testing.T) {
	wrapper := exploreTarget{
		node: &graph.Node{
			ID: "repo/replacer.rs::ref_forwarder", Name: "replace_with_captures_at",
			QualName: "ReplacerRef.replace_with_captures_at", Kind: graph.KindMethod, FilePath: "repo/replacer.rs",
		},
		source: `fn replace_with_captures_at(&self, caps: &Captures, dst: &mut Vec<u8>, at: usize) {
			(*self).replace_with_captures_at(caps, dst, at)
		}`,
	}
	implementation := exploreTarget{
		node: &graph.Node{
			ID: "repo/util.rs::Replacer.replace_all", Name: "replace_all",
			QualName: "Replacer.replace_all", Kind: graph.KindMethod, FilePath: "repo/util.rs",
		},
		source: `fn replace_all(&self, haystack: &[u8], dst: &mut Vec<u8>) {
			for captures in self.captures_iter(haystack) { self.append(captures, dst); }
		}`,
	}

	require.Equal(t, implementation.node.ID, explorePreferredRefinementSymbol(
		"replacement implementation for --replace", []exploreTarget{wrapper, implementation},
	))
}

func indexSyntacticAnchorFixture(t *testing.T, root string) (*store_sqlite.Store, *indexer.Indexer, *query.Engine) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	idx := indexer.New(store, registry, config.IndexConfig{}, zap.NewNop())
	_, err = idx.IndexCtx(context.Background(), root)
	require.NoError(t, err)
	engine := query.NewEngine(store)
	engine.SetSearchProvider(idx.Search)
	return store, idx, engine
}

// An anchor that names no indexed symbol falls back to a case-sensitive scan
// of the source, so the scan has to use the spelling the task used.
func TestSyntacticAnchorSourceFallbackKeepsTaskSpelling(t *testing.T) {
	root := t.TempDir()
	source := `package hooks

func wireHooks(on func(string)) {
	on("buildMutationBriefing")
}

func parseArgs(on func(string)) {
	on("--replace")
}

func readNotes(on func(string)) {
	on("TODO.md")
}

func observeWire(on func(string)) {
	on("Wire::sendFrame")
}
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "hooks.go"), []byte(source), 0o644))
	store, idx, engine := indexSyntacticAnchorFixture(t, root)

	for _, tc := range []struct {
		name, task, owner string
	}{
		{"camel case", "where does buildMutationBriefing run", "wireHooks"},
		{"two spellings of one name", "where do buildMutationBriefing and BuildMutationBriefing run", "wireHooks"},
		{"qualified name", "where is Wire::sendFrame observed", "observeWire"},
		{"flag", "why does --replace fail", "parseArgs"},
		{"file name", "who reads TODO.md at startup", "readNotes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			server := pinExploreSourceLiteralRecallBudget(
				&Server{graph: store, engine: engine, indexer: idx, logger: zap.New(core)},
			)

			candidates, protected := server.gatherExploreSyntacticAnchorCandidatesCollecting(
				context.Background(), tc.task, nil, engine, query.QueryOptions{}, nil, nil,
			)

			scans := logs.FilterMessageSnippet("explore source literal recall").All()
			require.Len(t, scans, 1, "symbol search must miss the anchor")
			require.EqualValues(t, 1, scans[0].ContextMap()["attempted_terms"], "one spelling, one scan")
			require.Len(t, candidates, 1)
			require.Equal(t, tc.owner, candidates[0].Node.Name)
			require.Equal(t, map[int]string{0: candidates[0].Node.ID}, protected)
			require.Positive(t, candidates[0].Signals[exploreSourceLiteralSignal])
		})
	}
}

// The scan takes the longest name first, so its hits arrive in another order
// than the task's names. Each name still has to get its own hits: here the
// second one needs its owner outside the file the first one already uses.
func TestSyntacticAnchorSourceFallbackCreditsEachName(t *testing.T) {
	root := t.TempDir()
	for name, source := range map[string]string{
		"a.go": `package hooks

func readTable(on func(string)) {
	on("csvDialect")
}

func wireHooks(on func(string)) {
	on("buildMutationBriefing")
}
`,
		"b.go": `package hooks

func replayHooks(on func(string)) {
	on("buildMutationBriefing")
}
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(source), 0o644))
	}
	store, idx, engine := indexSyntacticAnchorFixture(t, root)
	core, logs := observer.New(zap.DebugLevel)
	server := pinExploreSourceLiteralRecallBudget(
		&Server{graph: store, engine: engine, indexer: idx, logger: zap.New(core)},
	)

	_, protected := server.gatherExploreSyntacticAnchorCandidatesCollecting(
		context.Background(), "why do csvDialect and buildMutationBriefing disagree", nil, engine,
		query.QueryOptions{}, nil, nil,
	)

	scans := logs.FilterMessageSnippet("explore source literal recall").All()
	require.Len(t, scans, 1)
	require.EqualValues(t, 2, scans[0].ContextMap()["attempted_terms"], "symbol search must miss both names")
	names := make(map[int]string, len(protected))
	for index, id := range protected {
		names[index] = store.GetNode(id).Name
	}
	require.Equal(t, map[int]string{0: "readTable", 1: "replayHooks"}, names)
}

func TestSyntacticAnchorPathMatchIgnoresCase(t *testing.T) {
	anchors := exploreSyntacticAnchors("fix the open item in TODO.md")
	require.Len(t, anchors, 1)
	for _, path := range []string{"TODO.md", "docs/todo.md", "docs/Todo.MD"} {
		require.True(t, exploreSyntacticAnchorMatchesPath(anchors[0], &graph.Node{FilePath: path}), path)
	}
	require.False(t, exploreSyntacticAnchorMatchesPath(anchors[0], &graph.Node{FilePath: "docs/old-todo.md"}))
}
