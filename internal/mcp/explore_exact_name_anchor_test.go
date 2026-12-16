package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func exactNameAnchorServer(t *testing.T, nodes ...*graph.Node) *Server {
	t.Helper()
	g := graph.New()
	for _, node := range nodes {
		g.AddNode(node)
	}
	return &Server{graph: g}
}

func TestExploreTaskAnchorsAdmitLowercaseProseSymbolName(t *testing.T) {
	vprintf := &graph.Node{
		ID: "src/print.c::vprintf", Name: "vprintf",
		Kind: graph.KindFunction, FilePath: "src/print.c", StartLine: 40, EndLine: 88,
	}
	server := exactNameAnchorServer(t, vprintf)
	task := "printing garbles output when the width is negative in vprintf"
	anchors := server.exploreTaskAnchors(context.Background(), task, nil, query.QueryOptions{})
	if len(anchors) != 1 {
		t.Fatalf("anchors = %#v, want the indexed lowercase name", anchors)
	}
	if anchors[0].compact != "vprintf" {
		t.Fatalf("anchor compact = %q, want vprintf", anchors[0].compact)
	}
	got := server.exploreExactAnchorCandidate(
		context.Background(), anchors[0], nil, query.QueryOptions{},
		map[string]struct{}{}, map[string]struct{}{},
	)
	if got == nil || got.Node == nil || got.Node.ID != vprintf.ID {
		t.Fatalf("exact name candidate = %#v, want %q", got, vprintf.ID)
	}
}

func TestReserveExploreSyntacticAnchorCandidatesKeepsGraphResolvedAnchor(t *testing.T) {
	candidates := []*rerank.Candidate{
		{Node: &graph.Node{ID: "semantic", Name: "print_width", Kind: graph.KindFunction, FilePath: "src/fmt.c"}},
		{Node: &graph.Node{ID: "noise-a", Name: "pad_left", Kind: graph.KindFunction, FilePath: "src/pad.c"}},
		{Node: &graph.Node{ID: "noise-b", Name: "pad_right", Kind: graph.KindFunction, FilePath: "src/pad.c"}},
		{Node: &graph.Node{ID: "vprintf", Name: "vprintf", Kind: graph.KindFunction, FilePath: "src/print.c"}},
	}
	// The task carries no code-shaped token, so the graph-resolved anchor is
	// recorded past the task-shaped anchor list and can only be reserved by ID.
	got := reserveExploreSyntacticAnchorCandidates(
		"printing garbles output when the width is negative in vprintf",
		candidates, map[int]string{0: "vprintf"}, 2,
	)
	if len(got) < 2 {
		t.Fatalf("reserved = %#v, want the semantic head plus the anchor", got)
	}
	if got[0].Node.ID != "semantic" || got[1].Node.ID != "vprintf" {
		t.Fatalf("reserved order = [%s, %s], want semantic head then vprintf", got[0].Node.ID, got[1].Node.ID)
	}
}

func TestExploreTaskAnchorsSkipAmbiguousPlainName(t *testing.T) {
	nodes := make([]*graph.Node, 0, 33)
	for index := 0; index < 32; index++ {
		nodes = append(nodes, &graph.Node{
			ID:   fmt.Sprintf("pkg/a-%02d.go::handle", index),
			Name: "handle", Kind: graph.KindFunction,
			FilePath: fmt.Sprintf("pkg/a-%02d.go", index),
		})
	}
	rankedHandle := &graph.Node{
		ID: "pkg/z-ranked.go::handle", Name: "handle", Kind: graph.KindFunction,
		FilePath: "pkg/z-ranked.go",
	}
	nodes = append(nodes, rankedHandle)
	server := exactNameAnchorServer(t, nodes...)
	task := "requests handle poorly under sustained load"
	if anchors := server.exploreTaskAnchors(context.Background(), task, nil, query.QueryOptions{}); len(anchors) != 0 {
		t.Fatalf("anchors = %#v, want no anchor for a name shared by too many symbols", anchors)
	}

	pool := []*rerank.Candidate{{Node: &graph.Node{
		ID: "pkg/z-ranked.go::serve", Name: "serve", Kind: graph.KindFunction,
		FilePath: rankedHandle.FilePath,
	}}}
	anchors := server.exploreTaskAnchors(context.Background(), task, pool, query.QueryOptions{})
	if len(anchors) != 1 || anchors[0].compact != "handle" {
		t.Fatalf("anchors = %#v, want the ranked-pool file to disambiguate handle", anchors)
	}
	if len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != rankedHandle.ID {
		t.Fatalf("exact nodes = %#v, want ranked declaration %q beyond the bounded page", anchors[0].exactNodes, rankedHandle.ID)
	}
}

func TestExploreTaskAnchorsKeepCodeShapedAnchorsAhead(t *testing.T) {
	vprintf := &graph.Node{
		ID: "src/print.c::vprintf", Name: "vprintf",
		Kind: graph.KindFunction, FilePath: "src/print.c",
	}
	server := exactNameAnchorServer(t, vprintf)

	full := server.exploreTaskAnchors(
		context.Background(),
		"buildContent then flushBuffer then handleBatch all break vprintf",
		nil, query.QueryOptions{},
	)
	if len(full) != exploreSyntacticAnchorMaxTerms {
		t.Fatalf("anchors = %#v, want the three code-shaped anchors", full)
	}
	for _, anchor := range full {
		if anchor.compact == "vprintf" {
			t.Fatalf("plain exact name displaced a code-shaped anchor: %#v", full)
		}
	}

	partial := server.exploreTaskAnchors(
		context.Background(),
		"buildContent then flushBuffer both break vprintf",
		nil, query.QueryOptions{},
	)
	if len(partial) != exploreSyntacticAnchorMaxTerms {
		t.Fatalf("anchors = %#v, want the plain exact name to fill the free slot", partial)
	}
	if partial[2].compact != "vprintf" {
		t.Fatalf("anchor order = %#v, want vprintf last", partial)
	}
}

func TestExploreExactNameAnchorTokensDeduplicateCaseFoldedSpellings(t *testing.T) {
	got := exploreExactNameAnchorTokens("Mount mount MOUNT latch")
	if fmt.Sprint(got) != fmt.Sprint([]string{"Mount", "latch"}) {
		t.Fatalf("tokens = %#v, want first spelling plus latch", got)
	}
}

func TestExploreExactNameAnchorTokensAreBoundedAndDeduplicated(t *testing.T) {
	words := []string{
		"alpha", "bravo", "delta", "gamma", "kappa", "sigma", "theta", "omega",
		"cargo", "flare", "gauge", "hover", "index", "joint", "knurl", "latch",
		"mount", "nudge", "orbit", "plumb",
	}
	got := exploreExactNameAnchorTokens(strings.Join(words, " "))
	if len(got) != exploreExactNameAnchorMaxTokens {
		t.Fatalf("tokens = %d, want the %d-token cap", len(got), exploreExactNameAnchorMaxTokens)
	}
	if deduped := exploreExactNameAnchorTokens("mount mount latch"); len(deduped) != 2 {
		t.Fatalf("tokens = %#v, want deduplicated candidates", deduped)
	}
	if short := exploreExactNameAnchorTokens("the fix is in fmt and the tests"); len(short) != 0 {
		t.Fatalf("tokens = %#v, want short, generic and stopword tokens rejected", short)
	}
	if shaped := exploreExactNameAnchorTokens("buildContent and mount"); len(shaped) != 1 || shaped[0] != "mount" {
		t.Fatalf("tokens = %#v, want only the plain token — code-shaped tokens own the syntactic lane", shaped)
	}
}

func TestExploreSyntacticAnchorsResolveDottedOwnerMember(t *testing.T) {
	anchors := exploreSyntacticAnchors("strip long messages in HipChatHandler.buildContent")
	if len(anchors) != 1 {
		t.Fatalf("anchors = %#v, want the dotted qualified member", anchors)
	}
	if anchors[0].qualifiedName != "HipChatHandler.buildContent" {
		t.Fatalf("qualified graph name = %q, want HipChatHandler.buildContent", anchors[0].qualifiedName)
	}
	if anchors[0].query != "HipChatHandler buildContent" {
		t.Fatalf("qualified member lookup = %q, want literal owner and member", anchors[0].query)
	}
	for _, anchor := range exploreSyntacticAnchors("panic in tree.go getValue and package.json") {
		if anchor.qualifiedName != "" {
			t.Fatalf("file mention became a qualified member: %#v", anchor)
		}
	}
}

func TestExploreDottedQualifiedMentionResolvesMemberAndOwner(t *testing.T) {
	member := &graph.Node{
		ID:   "src/Handler/HipChatHandler.php::HipChatHandler.buildContent",
		Name: "buildContent", Kind: graph.KindMethod,
		FilePath: "src/Handler/HipChatHandler.php", StartLine: 89,
	}
	owner := &graph.Node{
		ID:   "src/Handler/HipChatHandler.php::HipChatHandler",
		Name: "HipChatHandler", Kind: graph.KindType,
		FilePath: "src/Handler/HipChatHandler.php", StartLine: 20,
	}
	elsewhere := &graph.Node{
		ID:   "src/Handler/Legacy/HipChatHandler.php::HipChatHandler",
		Name: "HipChatHandler", Kind: graph.KindType,
		FilePath: "src/Handler/Legacy/HipChatHandler.php", StartLine: 12,
	}
	server := exactNameAnchorServer(t, member, owner, elsewhere)
	anchors := exploreSyntacticAnchors("strip long messages in HipChatHandler.buildContent")
	if len(anchors) != 1 {
		t.Fatalf("anchors = %#v, want the dotted qualified member", anchors)
	}
	got := server.exploreExactAnchorCandidate(
		context.Background(), anchors[0], nil, query.QueryOptions{},
		map[string]struct{}{}, map[string]struct{}{},
	)
	if got == nil || got.Node == nil || got.Node.ID != member.ID {
		t.Fatalf("dotted member candidate = %#v, want %q", got, member.ID)
	}
	ownerCandidate := server.exploreQualifiedAnchorOwnerCandidate(
		context.Background(), anchors[0], got.Node, query.QueryOptions{}, map[string]struct{}{},
	)
	if ownerCandidate == nil || ownerCandidate.Node == nil || ownerCandidate.Node.ID != owner.ID {
		t.Fatalf("owner candidate = %#v, want the owner declared beside the member", ownerCandidate)
	}
}

func forEachExactNameAnchorStore(t *testing.T, test func(*testing.T, graph.Store)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) {
		test(t, graph.New())
	})
	t.Run("sqlite", func(t *testing.T) {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		if err != nil {
			t.Fatalf("open SQLite store: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		})
		test(t, store)
	})
}

func TestExploreTaskAnchorsRecoverCaseFoldedExactNameAcrossStores(t *testing.T) {
	forEachExactNameAnchorStore(t, func(t *testing.T, store graph.Store) {
		mount := &graph.Node{
			ID: "pkg/router.go::Mount", Name: "Mount",
			Kind: graph.KindFunction, FilePath: "pkg/router.go", StartLine: 12,
		}
		store.AddNode(mount)
		server := &Server{graph: store}
		anchors := server.exploreTaskAnchors(
			context.Background(), "mount", nil, query.QueryOptions{},
		)
		if len(anchors) != 1 || anchors[0].compact != "mount" {
			t.Fatalf("anchors = %#v, want lowercase prose to recover Mount", anchors)
		}
		if len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != mount.ID {
			t.Fatalf("exact nodes = %#v, want %q", anchors[0].exactNodes, mount.ID)
		}
	})
}

func TestExploreTaskAnchorsKeepExactCaseBucketAuthoritativeAcrossStores(t *testing.T) {
	forEachExactNameAnchorStore(t, func(t *testing.T, store graph.Store) {
		lower := &graph.Node{
			ID: "pkg/lower.go::mount", Name: "mount",
			Kind: graph.KindFunction, FilePath: "pkg/lower.go", StartLine: 8,
		}
		upper := &graph.Node{
			ID: "pkg/upper.go::Mount", Name: "Mount",
			Kind: graph.KindFunction, FilePath: "pkg/upper.go", StartLine: 9,
		}
		store.AddNode(lower)
		store.AddNode(upper)
		server := &Server{graph: store}
		anchors := server.exploreTaskAnchors(
			context.Background(), "mount", nil, query.QueryOptions{},
		)
		if len(anchors) != 1 || len(anchors[0].exactNodes) != 1 {
			t.Fatalf("anchors = %#v, want one exact-case declaration", anchors)
		}
		if got := anchors[0].exactNodes[0].ID; got != lower.ID {
			t.Fatalf("exact node = %q, want authoritative exact-case node %q", got, lower.ID)
		}
	})
}

func TestExploreTaskAnchorsCaseFoldedFallbackSkipsOutOfScopeVariant(t *testing.T) {
	foreign := &graph.Node{
		ID: "foreign/router.go::Mount", Name: "Mount", Kind: graph.KindFunction,
		FilePath: "foreign/router.go", RepoPrefix: "foreign", WorkspaceID: "foreign", StartLine: 4,
	}
	local := &graph.Node{
		ID: "local/router.go::MOUNT", Name: "MOUNT", Kind: graph.KindFunction,
		FilePath: "local/router.go", RepoPrefix: "local", WorkspaceID: "local", StartLine: 8,
	}
	ranked := &graph.Node{
		ID: "local/router.go::serve", Name: "serve", Kind: graph.KindFunction,
		FilePath: "local/router.go", RepoPrefix: "local", WorkspaceID: "local", StartLine: 2,
	}
	server := exactNameAnchorServer(t, foreign, local, ranked)
	anchors := server.exploreTaskAnchors(
		context.Background(), "mount", []*rerank.Candidate{{Node: ranked}},
		query.QueryOptions{WorkspaceID: "local", RepoAllow: map[string]bool{"local": true}},
	)
	if len(anchors) != 1 || len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != local.ID {
		t.Fatalf("anchors = %#v, want scoped fallback %q", anchors, local.ID)
	}
}

func TestExploreTaskAnchorsCaseFoldedFallbackHonorsSessionScope(t *testing.T) {
	foreign := &graph.Node{
		ID: "foreign/router.go::Mount", Name: "Mount", Kind: graph.KindFunction,
		FilePath: "foreign/router.go", WorkspaceID: "foreign", StartLine: 4,
	}
	local := &graph.Node{
		ID: "local/router.go::MOUNT", Name: "MOUNT", Kind: graph.KindFunction,
		FilePath: "local/router.go", WorkspaceID: "local", StartLine: 8,
	}
	ranked := &graph.Node{
		ID: "local/router.go::serve", Name: "serve", Kind: graph.KindFunction,
		FilePath: "local/router.go", WorkspaceID: "local", StartLine: 2,
	}
	server := exactNameAnchorServer(t, foreign, local, ranked)
	server.session = &sessionState{scopeResolved: true, scopeBound: true, scopeWorkspaceID: "local"}
	anchors := server.exploreTaskAnchors(
		context.Background(), "mount", []*rerank.Candidate{{Node: ranked}}, query.QueryOptions{},
	)
	if len(anchors) != 1 || len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != local.ID {
		t.Fatalf("anchors = %#v, want session-scoped fallback %q", anchors, local.ID)
	}
}

func TestExploreTaskAnchorsPushSessionScopeBeforeBoundedLookup(t *testing.T) {
	nodes := make([]*graph.Node, 0, 162)
	for index := 0; index < 160; index++ {
		nodes = append(nodes, &graph.Node{
			ID: fmt.Sprintf("a-foreign/%03d.go::MOUNT", index), Name: "MOUNT",
			Kind: graph.KindFunction, FilePath: fmt.Sprintf("a-foreign/%03d.go", index),
			RepoPrefix: "foreign", WorkspaceID: "foreign",
		})
	}
	local := &graph.Node{
		ID: "z-local/router.go::MOUNT", Name: "MOUNT", Kind: graph.KindFunction,
		FilePath: "z-local/router.go", RepoPrefix: "local", WorkspaceID: "local",
	}
	ranked := &graph.Node{
		ID: "z-local/router.go::serve", Name: "serve", Kind: graph.KindFunction,
		FilePath: local.FilePath, RepoPrefix: "local", WorkspaceID: "local",
	}
	nodes = append(nodes, local, ranked)
	server := exactNameAnchorServer(t, nodes...)
	server.session = &sessionState{
		scopeResolved: true, scopeBound: true, scopeWorkspaceID: "local",
		scopeRepoAllow: map[string]bool{"local": true},
	}
	anchors := server.exploreTaskAnchors(
		context.Background(), "mount", []*rerank.Candidate{{Node: ranked}}, query.QueryOptions{},
	)
	if len(anchors) != 1 || len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != local.ID {
		t.Fatalf("anchors = %#v, want session-local declaration %q beyond foreign homonyms", anchors, local.ID)
	}
}

func TestExploreTaskAnchorsRecoverInteriorCaseOnlyFromRankedFile(t *testing.T) {
	target := &graph.Node{
		ID: "pkg/render.go::buildContent", Name: "buildContent",
		Kind: graph.KindFunction, FilePath: "pkg/render.go", StartLine: 31,
	}
	ranked := &graph.Node{
		ID: "pkg/render.go::render", Name: "render",
		Kind: graph.KindFunction, FilePath: "pkg/render.go", StartLine: 7,
	}
	server := exactNameAnchorServer(t, target, ranked)
	ordinary := []*rerank.Candidate{{Node: ranked}}
	anchors := server.exploreTaskAnchors(
		context.Background(), "buildcontent", ordinary, query.QueryOptions{},
	)
	if len(anchors) != 1 || len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != target.ID {
		t.Fatalf("anchors = %#v, want ranked-file evidence for %q", anchors, target.ID)
	}
	if anchors := server.exploreTaskAnchors(
		context.Background(), "buildcontent", nil, query.QueryOptions{},
	); len(anchors) != 0 {
		t.Fatalf("anchors = %#v, want no global interior-case guess without ranking evidence", anchors)
	}
}

func TestExploreExactNameCaseVariantsAreBoundedAndUnicodeSafe(t *testing.T) {
	for _, test := range []struct {
		token string
		want  []string
	}{
		{token: "mount", want: []string{"mount", "Mount", "MOUNT"}},
		{token: "über", want: []string{"über", "Über", "ÜBER"}},
	} {
		got := exploreExactNameCaseVariants(test.token)
		if len(got) > exploreExactNameAnchorCaseVariantMax {
			t.Fatalf("variants(%q) = %#v, exceeds cap %d", test.token, got, exploreExactNameAnchorCaseVariantMax)
		}
		if fmt.Sprint(got) != fmt.Sprint(test.want) {
			t.Fatalf("variants(%q) = %#v, want %#v", test.token, got, test.want)
		}
	}
}

type exactNameAnchorCountingReader struct {
	graph.Reader
	nameLookups    []string
	fileLookups    []string
	fileLimits     []int
	fileScopes     []graph.LocalizationNodeScope
	fileProjection func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error)
}

func (reader *exactNameAnchorCountingReader) FindNodesByName(string) []*graph.Node {
	panic("localization must not use the legacy unbounded exact-name reader")
}

func (reader *exactNameAnchorCountingReader) FindNodesByNameBounded(
	ctx context.Context,
	name string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	reader.nameLookups = append(reader.nameLookups, name)
	bounded, ok := reader.Reader.(graph.BoundedExactNameReader)
	if !ok {
		return graph.BoundedNodeProjection{}, graph.ErrBoundedLocalizationUnavailable
	}
	return bounded.FindNodesByNameBounded(ctx, name, scope, limit)
}

func (*exactNameAnchorCountingReader) GetFileNodes(string) []*graph.Node {
	panic("ranked-file localization must not use full-row GetFileNodes")
}

func (reader *exactNameAnchorCountingReader) FindFileNodesBounded(
	ctx context.Context,
	path string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	reader.fileLookups = append(reader.fileLookups, path)
	reader.fileLimits = append(reader.fileLimits, limit)
	reader.fileScopes = append(reader.fileScopes, scope)
	if reader.fileProjection != nil {
		return reader.fileProjection(ctx, path, scope, limit)
	}
	bounded, ok := reader.Reader.(graph.BoundedFileNodeReader)
	if !ok {
		return graph.BoundedNodeProjection{}, graph.ErrBoundedLocalizationUnavailable
	}
	return bounded.FindFileNodesBounded(ctx, path, scope, limit)
}

func (*exactNameAnchorCountingReader) FindNodesByNameContaining(string, int) []*graph.Node {
	panic("case-folded exact-name recovery must not scan names")
}

func (*exactNameAnchorCountingReader) AllNodes() []*graph.Node {
	panic("case-folded exact-name recovery must not scan the corpus")
}

func TestExploreTaskAnchorsCaseFoldedRecoveryHasRequestWideBudgets(t *testing.T) {
	base := graph.New()
	ordinary := make([]*rerank.Candidate, 0, 6)
	for index := 0; index < 6; index++ {
		node := &graph.Node{
			ID:   fmt.Sprintf("pkg/f%d.go::candidate%d", index, index),
			Name: fmt.Sprintf("candidate%d", index), Kind: graph.KindFunction,
			FilePath: fmt.Sprintf("pkg/f%d.go", index), StartLine: index + 1,
		}
		base.AddNode(node)
		ordinary = append(ordinary, &rerank.Candidate{Node: node})
	}
	reader := &exactNameAnchorCountingReader{Reader: base}
	view := graph.NewOverlaidView(reader, graph.NewOverlayLayer())
	ctx := WithOverlayView(context.Background(), view)
	server := &Server{graph: base}
	words := []string{
		"alpha", "bravo", "delta", "gamma", "kappa", "sigma", "theta", "omega",
		"cargo", "flare", "gauge", "hover", "index", "joint", "knurl", "latch",
		"mount", "nudge", "orbit", "plumb",
	}
	if anchors := server.exploreTaskAnchors(
		ctx, strings.Join(words, " "), ordinary, query.QueryOptions{},
	); len(anchors) != 0 {
		t.Fatalf("anchors = %#v, want no matches", anchors)
	}
	maxNameLookups := exploreExactNameAnchorMaxTokens +
		exploreExactNameAnchorCaseFoldMaxTokens*(exploreExactNameAnchorCaseVariantMax-1)
	if len(reader.nameLookups) <= exploreExactNameAnchorMaxTokens || len(reader.nameLookups) > maxNameLookups {
		t.Fatalf("name lookups = %d (%#v), want fallback use bounded to (%d, %d]",
			len(reader.nameLookups), reader.nameLookups, exploreExactNameAnchorMaxTokens, maxNameLookups)
	}
	if len(reader.fileLookups) != exploreExactNameAnchorCaseFoldMaxFiles {
		t.Fatalf("file lookups = %d (%#v), want request-wide cap %d",
			len(reader.fileLookups), reader.fileLookups, exploreExactNameAnchorCaseFoldMaxFiles)
	}
	totalLimit := 0
	for index, limit := range reader.fileLimits {
		if limit <= 0 || limit > localizationFileNodeLimit {
			t.Fatalf("file limit[%d] = %d, want (0, %d]", index, limit, localizationFileNodeLimit)
		}
		totalLimit += limit
		scope := reader.fileScopes[index]
		if !scope.ExcludeTests || len(scope.Kinds) != 4 ||
			!scope.Kinds[graph.KindFunction] || !scope.Kinds[graph.KindMethod] ||
			!scope.Kinds[graph.KindType] || !scope.Kinds[graph.KindMacro] {
			t.Fatalf("file scope[%d] = %#v, want production function/method/type/macro declarations", index, scope)
		}
	}
	if totalLimit > localizationFileRequestLimit {
		t.Fatalf("aggregate file limit = %d, want <= %d", totalLimit, localizationFileRequestLimit)
	}
}

type exactNameOnlyBoundedReader struct {
	graph.Reader
}

func (reader *exactNameOnlyBoundedReader) FindNodesByNameBounded(
	ctx context.Context,
	name string,
	scope graph.LocalizationNodeScope,
	limit int,
) (graph.BoundedNodeProjection, error) {
	return reader.Reader.(graph.BoundedExactNameReader).FindNodesByNameBounded(ctx, name, scope, limit)
}

func TestExploreTaskAnchorsRankedFileProjectionFailsClosed(t *testing.T) {
	target := &graph.Node{
		ID: "pkg/render.go::buildContent", Name: "buildContent",
		Kind: graph.KindFunction, FilePath: "pkg/render.go", StartLine: 31,
	}
	ranked := &graph.Node{
		ID: "pkg/render.go::render", Name: "render",
		Kind: graph.KindFunction, FilePath: "pkg/render.go", StartLine: 7,
	}
	tests := []struct {
		name       string
		readerBase func(*graph.Graph) graph.Reader
		projection func(context.CancelFunc) func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error)
	}{
		{
			name:       "truncated",
			readerBase: func(base *graph.Graph) graph.Reader { return base },
			projection: func(context.CancelFunc) func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
				return func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
					return graph.BoundedNodeProjection{Nodes: []*graph.Node{target}, Total: 2, Truncated: true}, nil
				}
			},
		},
		{
			name: "unsupported",
			readerBase: func(base *graph.Graph) graph.Reader {
				return &exactNameOnlyBoundedReader{Reader: base}
			},
		},
		{
			name:       "canceled",
			readerBase: func(base *graph.Graph) graph.Reader { return base },
			projection: func(cancel context.CancelFunc) func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
				return func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
					cancel()
					return graph.BoundedNodeProjection{}, context.Canceled
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := graph.New()
			base.AddNode(target)
			base.AddNode(ranked)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reader := &exactNameAnchorCountingReader{Reader: test.readerBase(base)}
			if test.projection != nil {
				reader.fileProjection = test.projection(cancel)
			}
			ctx = WithOverlayView(ctx, graph.NewOverlaidView(reader, graph.NewOverlayLayer()))
			server := &Server{graph: base}
			anchors := server.exploreTaskAnchors(
				ctx, "buildcontent", []*rerank.Candidate{{Node: ranked}}, query.QueryOptions{},
			)
			if len(anchors) != 0 {
				t.Fatalf("anchors = %#v, want incomplete ranked-file lane to fail closed", anchors)
			}
			if len(reader.fileLookups) != 1 {
				t.Fatalf("file lookups = %#v, want one bounded attempt", reader.fileLookups)
			}
		})
	}
}

func TestExploreTaskAnchorsPreserveFocusedExplicitCallAndFencedCluesWhileRejectingArchitecturalHijacks(t *testing.T) {
	t.Run("prose CRUD anchoring, explicit bare call under indented/inline/quoted go test, late test mention, and call-site spelling", func(t *testing.T) {
		storeDelete := &graph.Node{
			ID:   "internal/graph/store.go::Store.Delete",
			Name: "Delete", QualName: "Store.Delete", Kind: graph.KindMethod,
			FilePath: "internal/graph/store.go", StartLine: 88,
		}
		deleteServer := exactNameAnchorServer(t, storeDelete)
		deleteTask := "why does Delete leave orphaned edges"
		deleteAnchors := deleteServer.exploreTaskAnchors(context.Background(), deleteTask, nil, query.QueryOptions{})
		if len(deleteAnchors) != 1 || len(deleteAnchors[0].exactNodes) != 1 || deleteAnchors[0].exactNodes[0].ID != storeDelete.ID {
			t.Fatalf("prose CRUD Delete anchors = %#v, want %q", deleteAnchors, storeDelete.ID)
		}
		deletePool := []*rerank.Candidate{
			{Node: &graph.Node{ID: "pkg/a.go::edgeA", Name: "edgeA", Kind: graph.KindFunction, FilePath: "pkg/a.go"}, TextRank: 0, VectorRank: -1},
			{Node: &graph.Node{ID: "pkg/b.go::edgeB", Name: "edgeB", Kind: graph.KindFunction, FilePath: "pkg/b.go"}, TextRank: 1, VectorRank: -1},
			{Node: storeDelete, TextRank: 2, VectorRank: -1},
		}
		reservedDelete := reserveExploreSyntacticAnchorCandidates(deleteTask, deletePool, map[int]string{0: storeDelete.ID}, 2)
		if reservedDelete[1].Node.ID != storeDelete.ID {
			t.Fatalf("reservedDelete[1] = %q, want %q", reservedDelete[1].Node.ID, storeDelete.ID)
		}

		fixtureUpdate := &graph.Node{
			ID:   "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex::MyAppWeb.UserController.update",
			Name: "update", QualName: "MyAppWeb.UserController.update", Kind: graph.KindFunction,
			FilePath: "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex", StartLine: 12,
		}
		prodUpdate := &graph.Node{
			ID:   "internal/graph/store_sqlite/wal_reclaim.go::walReclaimState.update",
			Name: "update", QualName: "walReclaimState.update", Kind: graph.KindMethod,
			FilePath: "internal/graph/store_sqlite/wal_reclaim.go", StartLine: 44,
		}
		server := exactNameAnchorServer(t, fixtureUpdate, prodUpdate)

		longIndented := "WAL checkpoint contention causes update() to stall under concurrent write traffic.\n\n" +
			"Observed during sustained point reindexing while background checkpoint flushing holds the lock for several seconds and prevents readers from advancing cleanly.\n\n" +
			"Steps to reproduce:\n" +
			"    go test -race ./...\n" +
			"After running the reproducer above on a warm repository, checkpoint reclamation stops progressing until the process restarts."
		shortInline := "Why does update() fail when running `go test ./...` during WAL checkpoint busy state?"
		promptInline := "Why does update() fail when running `$ go test ./...` during WAL checkpoint busy state?"
		quotedInline := `Why does update() fail when running "go test ./..." during WAL checkpoint busy state?`
		for _, task := range []string{longIndented, shortInline, promptInline, quotedInline} {
			anchors := server.exploreTaskAnchors(context.Background(), task, nil, query.QueryOptions{})
			if len(anchors) != 1 || len(anchors[0].exactNodes) != 1 || anchors[0].exactNodes[0].ID != prodUpdate.ID {
				t.Fatalf("task=%q anchors=%#v, want production %q", task, anchors, prodUpdate.ID)
			}
			targets := []exploreTarget{{node: fixtureUpdate, source: "def update(conn, params)"}, {node: prodUpdate, source: "func (w *walReclaimState) update()"}}
			if got := exploreLocalizationExplicitTarget(task, targets); got != prodUpdate.ID {
				t.Fatalf("explicit target = %q, want %q", got, prodUpdate.ID)
			}
			ordered := localizationEvidenceTargets(task, "", targets)
			if ordered[0].node.ID != prodUpdate.ID {
				t.Fatalf("underfilled evidence head = %q, want %q", ordered[0].node.ID, prodUpdate.ID)
			}
		}

		// Long report with late test mention preserves stamped store_reindex_test.go anchor via localizationNodeScopeWithTests.
		stampedReindexTest := &graph.Node{
			ID:       "internal/graph/store_sqlite/store_reindex_test.go::verifyReindexReceipt",
			Name:     "verifyReindexReceipt",
			Kind:     graph.KindFunction,
			FilePath: "internal/graph/store_sqlite/store_reindex_test.go",
			Meta:     map[string]any{"is_test": true},
		}
		lateTestSrv := exactNameAnchorServer(t, stampedReindexTest, fixtureUpdate)
		lateTestReport := "SQLite reindex receipt validation fails under concurrent point reindex operations.\n\n" +
			strings.Repeat("The reindex pipeline coordinates batch replacement across storage handles while keeping concurrent readers isolated from uncommitted rows. ", 8) +
			"\n\nThe failing tests are in store_reindex_test.go inside verifyReindexReceipt."
		lateAnchors := lateTestSrv.exploreTaskAnchors(context.Background(), lateTestReport, nil, query.QueryOptions{})
		if len(lateAnchors) == 0 {
			t.Fatalf("late test report yielded no anchors")
		}
		var matchedStamped bool
		for _, a := range lateAnchors {
			if cand := exploreSyntacticAnchorCandidate(a, []*rerank.Candidate{{Node: stampedReindexTest}, {Node: fixtureUpdate}}, query.QueryOptions{}, map[string]struct{}{}, map[string]struct{}{}); cand != nil && cand.Node.ID == stampedReindexTest.ID {
				matchedStamped = true
			}
		}
		if !matchedStamped {
			t.Fatalf("stamped store_reindex_test.go node was not eligible under late test mention: %#v", lateAnchors)
		}
		// Plain exact-name lookup on stamped test function must also succeed when late test intent sets ExcludeTests=false.
		stampedPlainTest := &graph.Node{
			ID:       "internal/graph/store_sqlite/store_reindex_test.go::checkreindex",
			Name:     "checkreindex",
			Kind:     graph.KindFunction,
			FilePath: "internal/graph/store_sqlite/store_reindex_test.go",
			Meta:     map[string]any{"is_test": true},
		}
		latePlainSrv := exactNameAnchorServer(t, stampedPlainTest)
		latePlainReport := "checkreindex validation fails under concurrent point reindex operations.\n\n" +
			strings.Repeat("The reindex pipeline coordinates batch replacement across storage handles while keeping concurrent readers isolated from uncommitted rows. ", 8) +
			"\n\nThe failing tests are in store_reindex_test.go."
		latePlainAnchors := latePlainSrv.exploreTaskAnchors(context.Background(), latePlainReport, nil, query.QueryOptions{})
		var foundExactStamped bool
		for _, a := range latePlainAnchors {
			for _, n := range a.exactNodes {
				if n.ID == stampedPlainTest.ID {
					foundExactStamped = true
				}
			}
		}
		if !foundExactStamped {
			t.Fatalf("stamped exact-name test node was not reachable via localizationNodeScopeWithTests: %#v", latePlainAnchors)
		}

		lowerMount := &graph.Node{ID: "pkg/lower.go::mount", Name: "mount", Kind: graph.KindFunction, FilePath: "pkg/lower.go", StartLine: 10}
		upperMount := &graph.Node{ID: "pkg/upper.go::Mount", Name: "Mount", Kind: graph.KindFunction, FilePath: "pkg/upper.go", StartLine: 10}
		mountServer := exactNameAnchorServer(t, lowerMount, upperMount)
		mountAnchors := mountServer.exploreTaskAnchors(context.Background(), "Mount fails when mount() processes a nested route", nil, query.QueryOptions{})
		if len(mountAnchors) != 1 || len(mountAnchors[0].exactNodes) != 1 || mountAnchors[0].exactNodes[0].ID != lowerMount.ID {
			t.Fatalf("call-site spelling upgrade failed: %#v", mountAnchors)
		}
	})

	t.Run("vprintf baseline with search_qual_name and fenced clue under strong architectural pool", func(t *testing.T) {
		vprintf := &graph.Node{ID: "src/print.c::vprintf", Name: "vprintf", Kind: graph.KindFunction, FilePath: "src/print.c", StartLine: 40}
		vprintfWidth := &graph.Node{
			ID: "src/print.c::vprintfWidth", Name: "vprintfWidth", Kind: graph.KindFunction, FilePath: "src/print.c", StartLine: 12,
			Meta: map[string]any{"search_qual_name": "src.print.vprintfWidth"},
		}
		server := exactNameAnchorServer(t, vprintf, vprintfWidth)
		anchors := server.exploreTaskAnchors(
			context.Background(),
			"printing garbles output when the width is negative in vprintf",
			[]*rerank.Candidate{{Node: vprintfWidth}},
			query.QueryOptions{},
		)
		if len(anchors) != 1 || anchors[0].exactNodes[0].ID != vprintf.ID {
			t.Fatalf("indexed search_qual_name falsely suppressed vprintf: %#v", anchors)
		}

		strongProd := &graph.Node{
			ID:   "internal/graph/store_sqlite/reindex_receipt.go::Store.prepareSQLiteReindexReceiptTx",
			Name: "prepareSQLiteReindexReceiptTx", QualName: "Store.prepareSQLiteReindexReceiptTx",
			Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_receipt.go",
		}
		sealchunk := &graph.Node{ID: "pkg/codec.go::sealchunk", Name: "sealchunk", Kind: graph.KindFunction, FilePath: "pkg/codec.go"}
		fencedTask := "Atomic sealchunk replacement in SQLite on structural reindex receipt admission rollback alpha bravo delta gamma kappa sigma theta omega cargo flare\n```\ntrace: sealchunk returned -1\n```"
		tagged := exploreExactNameAnchorTaggedTokens(fencedTask)
		foundTaggedSeal := false
		for _, tok := range tagged {
			if tok.token == "sealchunk" {
				if !tok.fenced || tok.explicitCall {
					t.Fatalf("sealchunk provenance = %+v, want fenced=true explicitCall=false", tok)
				}
				foundTaggedSeal = true
			}
		}
		if !foundTaggedSeal {
			t.Fatalf("sealchunk missing from tagged tokens: %+v", tagged)
		}
		fencedServer := exactNameAnchorServer(t, strongProd, sealchunk)
		fencedAnchors := fencedServer.exploreTaskAnchors(
			context.Background(), fencedTask, []*rerank.Candidate{{Node: strongProd}}, query.QueryOptions{},
		)
		foundSeal := false
		for _, a := range fencedAnchors {
			if a.compact == "sealchunk" && len(a.exactNodes) == 1 && a.exactNodes[0].ID == sealchunk.ID {
				foundSeal = true
			}
		}
		if !foundSeal {
			t.Fatalf("fenced clue sealchunk lost protection under strongArchitecturalPool: %#v", fencedAnchors)
		}
	})

	t.Run("architectural covered skip, self-corroboration rejection, and complete vs truncated exact pages", func(t *testing.T) {
		task := "Atomic file-graph replacement in SQLite on structural point reindex, preserving incoming restubs, receipt admission and rollback"
		strongProd := &graph.Node{
			ID:   "internal/graph/store_sqlite/reindex_receipt.go::Store.prepareSQLiteReindexReceiptTx",
			Name: "prepareSQLiteReindexReceiptTx", QualName: "Store.prepareSQLiteReindexReceiptTx",
			Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_receipt.go",
		}
		uiPoint := &graph.Node{ID: "internal/server/constellation.go::point", Name: "point", Kind: graph.KindType, FilePath: "internal/server/constellation.go"}
		moveReindex := &graph.Node{ID: "internal/mcp/move.go::moveObservation.reindex", Name: "reindex", QualName: "moveObservation.reindex", Kind: graph.KindMethod, FilePath: "internal/mcp/move.go"}
		accumReceipt := &graph.Node{ID: "internal/graph/accum.go::acc.receipt", Name: "receipt", QualName: "acc.receipt", Kind: graph.KindMethod, FilePath: "internal/graph/accum.go"}
		selfRollback := &graph.Node{ID: "pkg/unrelated.go::rollback", Name: "rollback", Kind: graph.KindFunction, FilePath: "pkg/unrelated.go"}
		server := exactNameAnchorServer(t, strongProd, uiPoint, moveReindex, accumReceipt, selfRollback)
		ordinary := []*rerank.Candidate{{Node: strongProd}, {Node: selfRollback}}
		if anchors := server.exploreTaskAnchors(context.Background(), task, ordinary, query.QueryOptions{}); len(anchors) != 0 {
			t.Fatalf("covered/uncorroborated homonyms anchored: %#v", anchors)
		}

		// Complete rejected exact-case page (9 fixtures, !Truncated) recovers corroborated PascalCase Rollback.
		pageTask := "SQLite rollback receipt reindex admission restubs replacement"
		completeNodes := make([]*graph.Node, 0, 11)
		completeNodes = append(completeNodes, strongProd)
		for i := 0; i < 9; i++ {
			completeNodes = append(completeNodes, &graph.Node{
				ID: fmt.Sprintf("bench/fixtures/f%d.go::rollback", i), Name: "rollback",
				Kind: graph.KindFunction, FilePath: fmt.Sprintf("bench/fixtures/f%d.go", i),
			})
		}
		corrobRollback := &graph.Node{
			ID: "pkg/tx.go::Admission.Rollback", Name: "Rollback",
			Kind: graph.KindMethod, FilePath: "pkg/tx.go",
		}
		completeNodes = append(completeNodes, corrobRollback)
		completeSrv := exactNameAnchorServer(t, completeNodes...)
		recovered := completeSrv.exploreTaskAnchors(context.Background(), pageTask, []*rerank.Candidate{{Node: strongProd}}, query.QueryOptions{})
		if len(recovered) != 1 || len(recovered[0].exactNodes) != 1 || recovered[0].exactNodes[0].ID != corrobRollback.ID {
			t.Fatalf("complete rejected exact page did not recover %q: %#v", corrobRollback.ID, recovered)
		}

		// Truncated exact-case page (12 fixtures, Truncated==true) preserves ambiguity.
		truncNodes := append([]*graph.Node(nil), completeNodes...)
		for i := 9; i < 12; i++ {
			truncNodes = append(truncNodes, &graph.Node{
				ID: fmt.Sprintf("bench/fixtures/f%d.go::rollback", i), Name: "rollback",
				Kind: graph.KindFunction, FilePath: fmt.Sprintf("bench/fixtures/f%d.go", i),
			})
		}
		truncSrv := exactNameAnchorServer(t, truncNodes...)
		if ambig := truncSrv.exploreTaskAnchors(context.Background(), pageTask, []*rerank.Candidate{{Node: strongProd}}, query.QueryOptions{}); len(ambig) != 0 {
			t.Fatalf("truncated exact page must preserve ambiguity, got %#v", ambig)
		}
	})
}

func TestExploreSyntacticAnchorTaskAwareFixtureAndTestRecovery(t *testing.T) {
	t.Run("fixture rejection across anchors, owner resolution, name-only JS signature, and underfilled draft", func(t *testing.T) {
		fixtureStore := &graph.Node{ID: "bench/index-perf/testdata/fixture/store.go::Store", Name: "Store", Kind: graph.KindType, FilePath: "bench/index-perf/testdata/fixture/store.go", StartLine: 6}
		prodStore := &graph.Node{ID: "internal/graph/store_sqlite/store.go::Store", Name: "Store", Kind: graph.KindType, FilePath: "internal/graph/store_sqlite/store.go", StartLine: 659}
		member := &graph.Node{ID: "internal/graph/store_sqlite/reindex_set.go::Store.applySQLiteReindexSetTx", Name: "applySQLiteReindexSetTx", QualName: "Store.applySQLiteReindexSetTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_set.go"}
		ownerSrv := exactNameAnchorServer(t, fixtureStore, prodStore, member)
		anchors := exploreSyntacticAnchors("Fix Store.applySQLiteReindexSetTx rollback")
		ownerCand := ownerSrv.exploreQualifiedAnchorOwnerCandidate(context.Background(), anchors[0], member, query.QueryOptions{}, map[string]struct{}{})
		if ownerCand == nil || ownerCand.Node.ID != prodStore.ID {
			t.Fatalf("owner = %#v, want production %q over fixture", ownerCand, prodStore.ID)
		}

		fixtureJS := &graph.Node{
			ID: "internal/agents/opencode/testdata/gortex-v0.64.11.js::beforeTool", Name: "beforeTool",
			Kind: graph.KindFunction, FilePath: "internal/agents/opencode/testdata/gortex-v0.64.11.js",
			Meta: map[string]any{"signature": "beforeTool()"},
		}
		prodJS := &graph.Node{
			ID: "internal/agents/opencode/plugin/gortex.js::beforeTool", Name: "beforeTool",
			Kind: graph.KindFunction, FilePath: "internal/agents/opencode/plugin/gortex.js",
			Meta: map[string]any{"signature": "beforeTool()"},
		}
		for _, q := range []string{
			"Why does beforeTool() fail?",
			"Why does `beforeTool` in internal/agents/opencode/plugin/gortex.js fail?",
		} {
			if exploreLocalizationExplicitAnchor(q, fixtureJS) {
				t.Fatalf("fixture JS matched explicit anchor for %q", q)
			}
			if !exploreLocalizationExplicitAnchor(q, prodJS) {
				t.Fatalf("production JS missed explicit anchor for %q", q)
			}
		}

		fixtureDelete := &graph.Node{
			ID:   "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex::MyAppWeb.UserController.delete",
			Name: "delete", QualName: "MyAppWeb.UserController.delete", Kind: graph.KindFunction,
			FilePath: "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex",
		}
		prodDelete := &graph.Node{
			ID: "pkg/adapter.go::deleteFile", Name: "deleteFile", Kind: graph.KindFunction, FilePath: "pkg/adapter.go",
		}
		underfilledTask := "Why does delete() fail for a user configuration file?"
		underfilledTargets := []exploreTarget{
			{node: fixtureDelete, source: "def delete(conn, params) do end"},
			{node: prodDelete, source: "func deleteFile(path string) error { return nil }"},
		}
		draft := exploreAnswerDraft(underfilledTask, underfilledTargets)
		if draft[0].node.ID != prodDelete.ID {
			t.Fatalf("underfilled draft head = %q, want %q", draft[0].node.ID, prodDelete.ID)
		}
		pref := explorePreferredFullBodyIDs(underfilledTask, underfilledTargets, draft, 1)
		if len(pref) != 1 || pref[0] != prodDelete.ID {
			t.Fatalf("preferred full body = %v, want [%s]", pref, prodDelete.ID)
		}
		if cited, ok := localizationSecondaryTaskCitedTarget(
			underfilledTask,
			[]exploreTarget{{node: prodDelete}, {node: fixtureDelete}},
			[]exploreTarget{{node: prodDelete}},
		); ok {
			t.Fatalf("secondary task citation must skip demoted fixture, got %#v", cited.node)
		}
		prodOther := &graph.Node{
			ID: "pkg/config.go::loadConfig", Name: "loadConfig", Kind: graph.KindFunction, FilePath: "pkg/config.go",
		}
		underfilledThree := []exploreTarget{
			{node: prodDelete, source: "func deleteFile(path string) error { return nil }"},
			{node: prodOther, source: "func loadConfig(path string) error { return nil }"},
			{node: fixtureDelete, source: "def delete(conn, params) do end"},
		}
		evTargets := localizationEvidenceTargets(underfilledTask, "", underfilledThree)
		if len(evTargets) != 3 || evTargets[0].node.ID != prodDelete.ID || evTargets[1].node.ID != prodOther.ID || evTargets[2].node.ID != fixtureDelete.ID {
			t.Fatalf("underfilled evidence order = %v, want [%s %s %s]", exploreLocalizationTargetSymbols(evTargets), prodDelete.ID, prodOther.ID, fixtureDelete.ID)
		}
		compactDraft := exploreAnswerDraft("Why does delete() fail?", []exploreTarget{{node: fixtureDelete, source: "def delete(conn, params)"}})
		if compactDraft[0].exact {
			t.Fatal("compact bare delete() must deny fixture draft exactness")
		}
	})

	t.Run("owner-qualified calls and deliberate fixture prose", func(t *testing.T) {
		walUpdate := &graph.Node{ID: "pkg/wal.go::walReclaimState.update", Name: "update", QualName: "walReclaimState.update", Kind: graph.KindMethod, FilePath: "pkg/wal.go"}
		ctrlUpdate := &graph.Node{ID: "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex::MyAppWeb.UserController.update", Name: "update", QualName: "MyAppWeb.UserController.update", Kind: graph.KindFunction, FilePath: "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex"}
		q1 := "Why does UserController::update(conn, params) fail?"
		t1 := []exploreTarget{{node: walUpdate, source: "func (w *walReclaimState) update() {}"}, {node: ctrlUpdate, source: "def update(conn, params) do end"}}
		if got := exploreLocalizationExplicitTarget(q1, t1); got != ctrlUpdate.ID {
			t.Fatalf("UserController::update explicit target = %q, want %q", got, ctrlUpdate.ID)
		}
		d1 := exploreAnswerDraft(q1, t1)
		if d1[0].node.ID != ctrlUpdate.ID || !d1[0].exact {
			t.Fatalf("UserController::update draft = %#v, want exact %q first", d1, ctrlUpdate.ID)
		}
		if pref := explorePreferredFullBodyIDs(q1, t1, d1, 1); len(pref) != 1 || pref[0] != ctrlUpdate.ID {
			t.Fatalf("UserController::update preferred body = %v, want [%s]", pref, ctrlUpdate.ID)
		}

		eventString := &graph.Node{ID: "pkg/event.go::Event.String", Name: "String", QualName: "Event.String", Kind: graph.KindMethod, FilePath: "pkg/event.go", Meta: map[string]any{"signature": "String()"}}
		opString := &graph.Node{ID: "pkg/op.go::Op.String", Name: "String", QualName: "Op.String", Kind: graph.KindMethod, FilePath: "pkg/op.go", Meta: map[string]any{"signature": "String()"}}
		q2 := "Why does Op.String() fail?"
		t2 := []exploreTarget{{node: eventString, source: "func (Event) String() string {}"}, {node: opString, source: "func (Op) String() string {}"}}
		if got := exploreLocalizationExplicitTarget(q2, t2); got != opString.ID {
			t.Fatalf("Op.String() explicit target = %q, want %q", got, opString.ID)
		}
		d2 := exploreAnswerDraft(q2, t2)
		if d2[0].node.ID != opString.ID || !d2[0].exact {
			t.Fatalf("Op.String() draft = %#v, want exact %q first", d2, opString.ID)
		}
		if pref := explorePreferredFullBodyIDs(q2, t2, d2, 1); len(pref) != 1 || pref[0] != opString.ID {
			t.Fatalf("Op.String() preferred body = %v, want [%s]", pref, opString.ID)
		}

		fixtureProse := "Why does update() fail in the Phoenix controller fixture after validation?"
		if !exploreLocalizationExplicitAnchor(fixtureProse, ctrlUpdate) {
			t.Fatal("deliberate fixture prose must keep fixture explicit anchor")
		}
		dFix := exploreAnswerDraft(fixtureProse, []exploreTarget{{node: ctrlUpdate, source: "def update(conn, params)"}})
		if !dFix[0].exact {
			t.Fatal("deliberate fixture prose must keep fixture draft exactness")
		}
	})

	t.Run("backticked test symbol, cited test range, and LoadCases qualified recovery through handleExplore", func(t *testing.T) {
		g := graph.New()
		ob := newOrderedBackend()
		testFn := &graph.Node{
			ID:   "repo/internal/mcp/tools_explore_quality_test.go::TestRerankExploreConceptCoverageRespectsSemanticBarriers",
			Name: "TestRerankExploreConceptCoverageRespectsSemanticBarriers",
			Kind: graph.KindFunction, FilePath: "repo/internal/mcp/tools_explore_quality_test.go", RepoPrefix: "repo", StartLine: 156, EndLine: 184,
			Meta: map[string]any{"is_test": true},
		}
		loadCases := &graph.Node{
			ID:   "repo/Storage.Tests.Shared/LoadCases.cs::LoadCases.Truncated",
			Name: "LoadCases.Truncated", Kind: graph.KindMethod,
			FilePath: "repo/Storage.Tests.Shared/LoadCases.cs", RepoPrefix: "repo", StartLine: 20, EndLine: 45,
		}
		g.AddNode(testFn)
		g.AddNode(loadCases)
		for i := 0; i < 4; i++ {
			p := &graph.Node{
				ID: fmt.Sprintf("repo/pkg/p%d.go::prodFunc%d", i, i), Name: fmt.Sprintf("prodFunc%d", i),
				Kind: graph.KindFunction, FilePath: fmt.Sprintf("repo/pkg/p%d.go", i), RepoPrefix: "repo", StartLine: 1, EndLine: 10,
			}
			g.AddNode(p)
			ob.putDefault(p.ID)
		}
		ob.putDefault(testFn.ID)
		ob.putDefault(loadCases.ID)

		eng := query.NewEngine(g)
		eng.SetSearch(ob)
		srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)

		backtickTask := "Why does `TestRerankExploreConceptCoverageRespectsSemanticBarriers` fail?"
		if !exploreQuotedRecallHasExactSourceNode(backtickTask, []string{testFn.Name}, testFn, query.QueryOptions{}) {
			t.Fatal("backticked stamped test function must count as covered in exploreQuotedRecallHasExactSourceNode")
		}
		req := mcpgo.CallToolRequest{}
		req.Params.Arguments = map[string]any{"task": backtickTask, "max_symbols": 2, "repo": "repo"}
		res, err := srv.handleExplore(context.Background(), req)
		if err != nil || res.IsError {
			t.Fatalf("handleExplore backticked test failed: err=%v res=%#v", err, res)
		}
		if text := res.Content[0].(mcpgo.TextContent).Text; !strings.Contains(text, testFn.ID) {
			t.Fatalf("backticked test symbol missing from full production window:\n%s", text)
		}

		// Cited test source range survives handleExplore's final partition with a full production window.
		rangeReq := mcpgo.CallToolRequest{}
		rangeReq.Params.Arguments = map[string]any{
			"task": "investigate failure in repo/internal/mcp/tools_explore_quality_test.go:160", "max_symbols": 2, "repo": "repo",
		}
		rangeRes, rangeErr := srv.handleExplore(context.Background(), rangeReq)
		if rangeErr != nil || rangeRes.IsError {
			t.Fatalf("handleExplore cited range failed: err=%v res=%#v", rangeErr, rangeRes)
		}
		if text := rangeRes.Content[0].(mcpgo.TextContent).Text; !strings.Contains(text, testFn.ID) {
			t.Fatalf("cited test source range dropped by full production window:\n%s", text)
		}

		// LoadCases::Truncated resolves cold (empty ordinary pool) and survives multiline report shaping.
		coldAnchors := exploreSyntacticAnchors("Why does LoadCases::Truncated fail?")
		coldCand := srv.exploreExactQualifiedAnchorCandidate(context.Background(), coldAnchors[0], nil, query.QueryOptions{}, map[string]struct{}{}, map[string]struct{}{})
		if coldCand == nil || coldCand.Node.ID != loadCases.ID {
			t.Fatalf("cold LoadCases::Truncated resolution = %#v, want %q", coldCand, loadCases.ID)
		}
		dottedAnchors := exploreSyntacticAnchors("Why does LoadCases.Truncated fail?")
		dottedCand := exploreSyntacticAnchorCandidate(dottedAnchors[0], []*rerank.Candidate{{Node: loadCases}}, query.QueryOptions{}, map[string]struct{}{}, map[string]struct{}{})
		if dottedCand == nil || dottedCand.Node.ID != loadCases.ID {
			t.Fatalf("dotted LoadCases.Truncated syntactic selection = %#v, want %q", dottedCand, loadCases.ID)
		}
		longLoadCases := "Storage payload parser intermittently drops trailing bytes on partial reads.\n\n" +
			"The storage pipeline replays partial frames under sustained load and emits unexpected EOF diagnostics across multiple shards during recovery.\n\n" +
			"Additional context notes that buffer pooling and framing remain active while concurrent readers drain queued blocks.\n\n" +
			"Why does LoadCases::Truncated fail?"
		longReq := mcpgo.CallToolRequest{}
		longReq.Params.Arguments = map[string]any{"task": longLoadCases, "max_symbols": 3, "repo": "repo"}
		longRes, longErr := srv.handleExplore(context.Background(), longReq)
		if longErr != nil || longRes.IsError {
			t.Fatalf("handleExplore multiline LoadCases::Truncated failed: err=%v res=%#v", longErr, longRes)
		}
		if text := longRes.Content[0].(mcpgo.TextContent).Text; !strings.Contains(text, loadCases.ID) {
			t.Fatalf("LoadCases::Truncated stripped by multiline shaping/partition:\n%s", text)
		}
	})
}
