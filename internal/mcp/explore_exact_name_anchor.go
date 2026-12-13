package mcp

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

const (
	exploreExactNameAnchorMaxTokens = 16
	exploreExactNameAnchorMinChars  = 4
	exploreExactNameAnchorMaxChars  = 64
	// A name this widely shared describes a convention (handle, execute, run),
	// not the task's subject, so it cannot anchor on its own.
	exploreExactNameAnchorMaxShared    = 8
	exploreExactNameAnchorMaxNodes     = 10
	exploreExactNameAnchorOwnerScan    = 32
	exploreExactNameAnchorOwnerRawScan = 4 * exploreExactNameAnchorOwnerScan
	// Case folding is a miss-only recovery lane. Four tokens, three alternate
	// indexed spellings each, and four ranked files are hard request-wide caps.
	exploreExactNameAnchorCaseFoldMaxTokens = 4
	exploreExactNameAnchorCaseVariantMax    = 4
	exploreExactNameAnchorCaseFoldMaxFiles  = 4
)

// exploreTaskAnchors is the anchor lane the retrieval side uses: the
// task-shaped anchors first, then plain prose tokens that name an indexed
// symbol exactly. Spelling alone cannot recognise an all-lowercase identifier
// (vprintf, mount), so the graph decides — but only for the slots the
// code-shaped lane left unclaimed.
func (s *Server) exploreTaskAnchors(
	ctx context.Context,
	task string,
	ordinary []*rerank.Candidate,
	scope query.QueryOptions,
) []exploreSyntacticAnchor {
	return s.exploreTaskAnchorsWithIntent(ctx, task, ordinary, scope, classifyExploreQueryIntent(task))
}

func (s *Server) exploreTaskAnchorsWithIntent(
	ctx context.Context,
	task string,
	ordinary []*rerank.Candidate,
	scope query.QueryOptions,
	intent exploreQueryIntent,
) []exploreSyntacticAnchor {
	anchors := exploreSyntacticAnchorsWithIntent(task, intent)
	slots := exploreSyntacticAnchorMaxTerms - len(anchors)
	if slots <= 0 {
		return anchors
	}
	return append(anchors, s.exploreExactNameAnchorsWithIntent(ctx, task, anchors, ordinary, scope, slots, intent)...)
}

// exploreExactNameAnchorsWithIntent resolves plain task tokens against the graph
// name index. Cost is fixed by construction: sixteen exact lookups plus at most
// three spelling variants for four misses and four ranked-file reads. The
// recovery lane never scans the corpus or hydrates source.
func (s *Server) exploreExactNameAnchorsWithIntent(
	ctx context.Context,
	task string,
	shaped []exploreSyntacticAnchor,
	ordinary []*rerank.Candidate,
	scope query.QueryOptions,
	slots int,
	intent exploreQueryIntent,
) []exploreSyntacticAnchor {
	if s == nil || slots <= 0 || ctx.Err() != nil {
		return nil
	}
	reader := s.readerFor(ctx)
	if reader == nil {
		return nil
	}
	tokens := exploreExactNameAnchorTaggedTokens(task)
	if len(tokens) == 0 {
		return nil
	}
	lookup := newExploreExactNameAnchorLookup(ctx, reader, ordinary)
	groups := exploreConceptQueryGroups(task)
	allGroupsMask := exploreConceptAllGroupsMask(groups)
	var coveredByStrongProd uint64
	if len(groups) >= 6 && len(lookup.rankedNodes) > 0 {
		coveredByStrongProd = exploreArchitecturalStrongCoverage(groups, allGroupsMask, lookup.rankedNodes)
	}
	strongArchitecturalPool := len(groups) >= 6 && coveredByStrongProd != 0
	out := make([]exploreSyntacticAnchor, 0, slots)
	for _, item := range tokens {
		if ctx.Err() != nil {
			break
		}
		protectedProvenance := item.fenced || item.explicitCall
		requireCorroboration := strongArchitecturalPool && !protectedProvenance
		var tokenGroupBit uint64
		if requireCorroboration {
			tokenGroupBit = exploreConceptGroupsMask(item.token, groups) & allGroupsMask
			if (tokenGroupBit & coveredByStrongProd) != 0 {
				continue
			}
		}
		nodes := s.exploreExactNameAnchorNodes(
			ctx, task, intent, item.token, scope, lookup,
			requireCorroboration, groups, allGroupsMask, tokenGroupBit,
		)
		if len(nodes) == 0 {
			continue
		}
		anchor, ok := newExploreSyntacticAnchor(item.token)
		if !ok || exploreExactNameAnchorDuplicate(anchor, shaped, out) {
			continue
		}
		anchor.task = task
		anchor.intent = intent
		anchor.exactNodes = nodes
		out = append(out, anchor)
		if len(out) == slots {
			break
		}
	}
	return out
}

func exploreExactNameAnchorDuplicate(anchor exploreSyntacticAnchor, groups ...[]exploreSyntacticAnchor) bool {
	for _, group := range groups {
		for _, existing := range group {
			if exploreSyntacticAnchorEquivalent(existing, anchor) {
				return true
			}
		}
	}
	return false
}

type exploreExactNameFileNodes struct {
	nodes    []*graph.Node
	complete bool
}

type exploreExactNameAnchorLookup struct {
	reader         graph.Reader
	fileBudget     *localizationFileRequestBudget
	rankedNodes    []*graph.Node
	rankedFiles    []string
	pooledFiles    map[string]struct{}
	pooledFilePeer map[string]string
	fallbackTokens int
	fileNodes      map[string]exploreExactNameFileNodes
}

func newExploreExactNameAnchorLookup(
	ctx context.Context,
	reader graph.Reader,
	ordinary []*rerank.Candidate,
) *exploreExactNameAnchorLookup {
	lookup := &exploreExactNameAnchorLookup{
		reader:         reader,
		fileBudget:     localizationFileBudgetFor(ctx),
		pooledFiles:    exploreRankedPoolFiles(ordinary),
		pooledFilePeer: make(map[string]string, len(ordinary)),
		fileNodes:      make(map[string]exploreExactNameFileNodes, exploreExactNameAnchorCaseFoldMaxFiles),
	}
	seenFiles := make(map[string]struct{}, exploreExactNameAnchorCaseFoldMaxFiles)
	for _, candidate := range ordinary {
		if candidate == nil || candidate.Node == nil {
			continue
		}
		node := candidate.Node
		lookup.rankedNodes = append(lookup.rankedNodes, node)
		if node.FilePath != "" && node.ID != "" &&
			exploreCodeDefinitionKind(node.Kind) && !exploreDraftIsTestNode(node) {
			if first, exists := lookup.pooledFilePeer[node.FilePath]; !exists {
				lookup.pooledFilePeer[node.FilePath] = node.ID
			} else if first != node.ID {
				lookup.pooledFilePeer[node.FilePath] = "*"
			}
		}
		path := node.FilePath
		if path == "" || len(lookup.rankedFiles) == exploreExactNameAnchorCaseFoldMaxFiles {
			continue
		}
		if _, duplicate := seenFiles[path]; duplicate {
			continue
		}
		seenFiles[path] = struct{}{}
		lookup.rankedFiles = append(lookup.rankedFiles, path)
	}
	return lookup
}

func (lookup *exploreExactNameAnchorLookup) hasOtherPooledNodeInFile(node *graph.Node) bool {
	if lookup == nil || node == nil || node.FilePath == "" || node.ID == "" {
		return false
	}
	first, ok := lookup.pooledFilePeer[node.FilePath]
	return ok && first != node.ID
}

func (lookup *exploreExactNameAnchorLookup) boundedFileNodes(
	ctx context.Context,
	path string,
	scope graph.LocalizationNodeScope,
) ([]*graph.Node, bool) {
	if lookup == nil {
		return nil, false
	}
	if cached, ok := lookup.fileNodes[path]; ok {
		return cached.nodes, cached.complete
	}
	page, complete := boundedLocalizationFileNodes(
		ctx, lookup.reader, lookup.fileBudget, path, scope, localizationFileNodeLimit,
	)
	cached := exploreExactNameFileNodes{complete: complete}
	if complete {
		cached.nodes = page.Nodes
	}
	lookup.fileNodes[path] = cached
	return cached.nodes, cached.complete
}

// exploreExactNameCaseVariants returns a small deterministic set of spellings
// that exact name indexes commonly contain. It never attempts the combinatorial
// interior-case search needed to invent arbitrary camelCase.
func exploreExactNameCaseVariants(token string) []string {
	if token == "" {
		return nil
	}
	variants := make([]string, 0, exploreExactNameAnchorCaseVariantMax)
	seen := make(map[string]struct{}, exploreExactNameAnchorCaseVariantMax)
	add := func(value string) {
		if value == "" || len(variants) == exploreExactNameAnchorCaseVariantMax {
			return
		}
		if _, exists := seen[value]; exists {
			return
		}
		seen[value] = struct{}{}
		variants = append(variants, value)
	}
	add(token)
	runes := []rune(token)
	if len(runes) == 0 {
		return variants
	}
	lowerFirst := append([]rune(nil), runes...)
	lowerFirst[0] = unicode.ToLower(lowerFirst[0])
	add(string(lowerFirst))
	upperFirst := append([]rune(nil), runes...)
	upperFirst[0] = unicode.ToUpper(upperFirst[0])
	add(string(upperFirst))

	lower := strings.ToLower(token)
	upper := strings.ToUpper(token)
	if token == lower || token == upper || token == string(upperFirst) {
		add(lower)
		title := []rune(lower)
		if len(title) > 0 {
			title[0] = unicode.ToUpper(title[0])
			add(string(title))
		}
		add(upper)
	}
	return variants
}

// caseFoldedMatches performs bounded miss recovery. Exact indexed spelling
// variants come first. Arbitrary interior-case matches are accepted only when
// the independent ordinary ranking already selected the node or its file.
func (lookup *exploreExactNameAnchorLookup) caseFoldedMatches(
	ctx context.Context,
	token string,
	scope graph.LocalizationNodeScope,
	eligible func(*graph.Node) bool,
) ([]*graph.Node, int) {
	if lookup == nil || lookup.reader == nil || ctx.Err() != nil ||
		lookup.fallbackTokens == exploreExactNameAnchorCaseFoldMaxTokens {
		return nil, 0
	}
	lookup.fallbackTokens++
	matches := make([]*graph.Node, 0, exploreExactNameAnchorMaxNodes)
	seen := make(map[string]struct{}, exploreExactNameAnchorMaxNodes)
	add := func(node *graph.Node) {
		if node == nil || node.ID == "" || len(matches) == exploreExactNameAnchorMaxNodes ||
			!strings.EqualFold(node.Name, token) || eligible == nil || !eligible(node) {
			return
		}
		if _, duplicate := seen[node.ID]; duplicate {
			return
		}
		seen[node.ID] = struct{}{}
		matches = append(matches, node)
	}

	variants := exploreExactNameCaseVariants(token)
	shared := 0
	for _, variant := range variants[1:] {
		if ctx.Err() != nil {
			return matches, shared
		}
		page, ok := boundedLocalizationExactName(
			ctx,
			lookup.reader,
			variant,
			scope,
			exploreExactNameAnchorMaxNodes,
		)
		if !ok {
			return matches, shared
		}
		shared += page.Total
		for _, node := range page.Nodes {
			add(node)
		}
	}
	if len(matches) > 0 {
		return matches, shared
	}

	for _, node := range lookup.rankedNodes {
		add(node)
	}
	if len(matches) > 0 {
		return matches, len(matches)
	}

	for _, path := range lookup.rankedFiles {
		if ctx.Err() != nil {
			return nil, 0
		}
		nodes, complete := lookup.boundedFileNodes(ctx, path, scope)
		if !complete {
			return nil, 0
		}
		for _, node := range nodes {
			add(node)
		}
		if len(matches) > 0 {
			break
		}
	}
	return matches, len(matches)
}

// exploreExactNameAnchorNodes returns localizable declarations whose indexed
// name matches the task token. An exact case bucket is authoritative only when
// it contains a declaration eligible for this request's repo/session scope;
// foreign homonyms cannot suppress bounded case-fold recovery.
func (s *Server) exploreExactNameAnchorNodes(
	ctx context.Context,
	task string,
	intent exploreQueryIntent,
	token string,
	scope query.QueryOptions,
	lookup *exploreExactNameAnchorLookup,
	requireCorroboration bool,
	groups []exploreConceptGroup,
	allGroupsMask uint64,
	tokenGroupBit uint64,
) []*graph.Node {
	eligibleNode := func(node *graph.Node) bool {
		if node == nil || !exploreSyntacticAnchorEligibleNodeWithIntent(task, intent, node) ||
			!scope.ScopeAllows(node) || !s.nodeInSessionScope(ctx, node) {
			return false
		}
		if !requireCorroboration {
			return true
		}
		if lookup.hasOtherPooledNodeInFile(node) {
			return true
		}
		identMask := exploreConceptGroupsMask(node.Name, groups) |
			exploreConceptGroupsMask(exploreNodeQualName(node), groups) |
			exploreConceptGroupsMask(nodeDisplayPath(node), groups)
		return (identMask & allGroupsMask &^ tokenGroupBit) != 0
	}
	nodeScope := s.localizationNodeScopeWithTests(
		ctx, scope, !intent.test, graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindMacro,
	)
	selectMatches := func(matches []*graph.Node, exact bool, shared int, truncated bool) ([]*graph.Node, bool) {
		eligibleShared := 0
		eligible := make([]*graph.Node, 0, exploreExactNameAnchorMaxNodes)
		pooled := make([]*graph.Node, 0, exploreExactNameAnchorMaxNodes)
		for _, node := range matches {
			if node == nil || (exact && node.Name != token) || (!exact && !strings.EqualFold(node.Name, token)) ||
				!eligibleNode(node) {
				continue
			}
			eligibleShared++
			if len(eligible) < exploreExactNameAnchorMaxNodes {
				eligible = append(eligible, node)
			}
			if _, ranked := lookup.pooledFiles[node.FilePath]; ranked && len(pooled) < exploreExactNameAnchorMaxNodes {
				pooled = append(pooled, node)
			}
		}
		if shared > exploreExactNameAnchorMaxShared {
			// The ranked pool is independent evidence that one of the homonyms is
			// the one the task means; without it an ambiguous name stays unanchored.
			if len(pooled) > 0 {
				return pooled, true
			}
			if pref := lookup.preferredFileMatches(ctx, token, exact, nodeScope, eligibleNode); len(pref) > 0 {
				return pref, true
			}
			return nil, truncated || eligibleShared > 0
		}
		return eligible, eligibleShared > 0
	}

	page, ok := boundedLocalizationExactName(
		ctx,
		lookup.reader,
		token,
		nodeScope,
		exploreExactNameAnchorMaxNodes,
	)
	if ok {
		if exact, found := selectMatches(page.Nodes, true, page.Total, page.Truncated); found {
			return exact
		}
	}
	matches, shared := lookup.caseFoldedMatches(ctx, token, nodeScope, eligibleNode)
	selected, _ := selectMatches(matches, false, shared, false)
	return selected
}

// preferredFileMatches preserves the independent ranked-file evidence used to
// disambiguate a highly shared name even when its declaration sorts beyond the
// bounded exact-name page. rankedFiles is request-capped at four and fileNodes
// is shared with case-fold recovery, so this cannot grow into a corpus scan.
func (lookup *exploreExactNameAnchorLookup) preferredFileMatches(
	ctx context.Context,
	token string,
	exact bool,
	scope graph.LocalizationNodeScope,
	eligible func(*graph.Node) bool,
) []*graph.Node {
	if lookup == nil || lookup.reader == nil || eligible == nil {
		return nil
	}
	matches := make([]*graph.Node, 0, exploreExactNameAnchorMaxNodes)
	seen := make(map[string]struct{}, exploreExactNameAnchorMaxNodes)
	for _, path := range lookup.rankedFiles {
		if ctx.Err() != nil {
			return nil
		}
		if len(matches) == exploreExactNameAnchorMaxNodes {
			break
		}
		nodes, complete := lookup.boundedFileNodes(ctx, path, scope)
		if !complete {
			return nil
		}
		for _, node := range nodes {
			nameMatches := node != nil && strings.EqualFold(node.Name, token)
			if exact {
				nameMatches = node != nil && node.Name == token
			}
			if !nameMatches || !eligible(node) {
				continue
			}
			if _, duplicate := seen[node.ID]; duplicate {
				continue
			}
			seen[node.ID] = struct{}{}
			matches = append(matches, node)
			if len(matches) == exploreExactNameAnchorMaxNodes {
				break
			}
		}
	}
	return matches
}

func exploreRankedPoolFiles(candidates []*rerank.Candidate) map[string]struct{} {
	files := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil || candidate.Node == nil || candidate.Node.FilePath == "" {
			continue
		}
		files[candidate.Node.FilePath] = struct{}{}
	}
	return files
}

type exploreExactNameToken struct {
	token        string
	fenced       bool
	explicitCall bool
}

// exploreExactNameAnchorTaggedTokens returns the bounded, deduplicated prose
// tokens worth one name lookup each, then the tokens mined from code blocks,
// annotated with fenced and explicit bare-call provenance. Tokens the author
// wrote as prose rank first and the shared budget is unchanged, so mining can
// only spend the lookups prose left over. Code-shaped tokens are excluded on
// purpose: they already own the syntactic lane, and re-admitting them here
// would spend the budget re-deriving anchors that exist.
func exploreExactNameAnchorTaggedTokens(task string) []exploreExactNameToken {
	hasParen := strings.IndexByte(task, '(') >= 0
	seen := make(map[string]int, exploreExactNameAnchorMaxTokens)
	var checkedCall map[string]bool
	if hasParen {
		checkedCall = make(map[string]bool, exploreExactNameAnchorMaxTokens)
	}
	callAnchor := func(token string) bool {
		if !hasParen {
			return false
		}
		if cached, ok := checkedCall[token]; ok {
			return cached
		}
		res := exploreQueryHasBareCallAnchor(task, token)
		checkedCall[token] = res
		return res
	}
	out := make([]exploreExactNameToken, 0, exploreExactNameAnchorMaxTokens)
	for laneIndex, lane := range [2][]string{exploreUnquotedCodeTokens(task), exploreFencedCodeTokens(task)} {
		isFenced := laneIndex > 0
		for _, raw := range lane {
			token := strings.Trim(raw, "-_.:()[]{}<>,;'\"")
			if !exploreExactNameAnchorBaseToken(token) {
				continue
			}
			key := strings.ToLower(token)
			if idx, dup := seen[key]; dup {
				if isFenced {
					out[idx].fenced = true
				}
				if hasParen && !out[idx].explicitCall && callAnchor(token) {
					out[idx].explicitCall = true
					out[idx].token = token
				}
				continue
			}
			if len(out) == exploreExactNameAnchorMaxTokens {
				continue
			}
			explicitCall := hasParen && callAnchor(token)
			seen[key] = len(out)
			out = append(out, exploreExactNameToken{
				token:        token,
				fenced:       isFenced,
				explicitCall: explicitCall,
			})
		}
	}
	return out
}

func exploreExactNameAnchorTokens(task string) []string {
	tagged := exploreExactNameAnchorTaggedTokens(task)
	out := make([]string, len(tagged))
	for i, item := range tagged {
		out[i] = item.token
	}
	return out
}

func exploreExactNameAnchorBaseToken(token string) bool {
	if len(token) < exploreExactNameAnchorMinChars || len(token) > exploreExactNameAnchorMaxChars {
		return false
	}
	first, _ := utf8.DecodeRuneInString(token)
	if !unicode.IsLetter(first) {
		return false
	}
	for _, r := range token {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	if exploreCodeShapedToken(token) {
		return false
	}
	lower := strings.ToLower(token)
	if _, stop := assistStopWords[lower]; stop {
		return false
	}
	if _, generic := exploreTerminalGenericTerms[exploreTerminalTermRoot(lower)]; generic {
		return false
	}
	return !exploreSyntacticAnchorNoise(lower)
}

// exploreDottedQualifiedMention recognises the dynamic-language spelling of a
// qualified member so Owner.member resolves through the same exact graph lookup
// as Owner::member. The owner segment must be type-shaped and the mention must
// not be a file: tree.go and package.json name files, not members.
func exploreDottedQualifiedMention(raw string) (string, bool) {
	if strings.Contains(raw, "::") || strings.ContainsAny(raw, "/\\ \t") {
		return "", false
	}
	dot := strings.LastIndexByte(raw, '.')
	if dot <= 0 || dot == len(raw)-1 {
		return "", false
	}
	if exploreSourceExtension(raw[dot:]) || exploreArtifactFile(raw) {
		return "", false
	}
	owner, member := raw[:dot], raw[dot+1:]
	if segment := strings.LastIndexByte(owner, '.'); segment >= 0 {
		owner = owner[segment+1:]
	}
	if !exploreQualifiedOwnerSegment(owner) || !exploreQualifiedMemberSegment(member) {
		return "", false
	}
	return owner + "." + member, true
}

func exploreQualifiedOwnerSegment(owner string) bool {
	first, _ := utf8.DecodeRuneInString(owner)
	return len(owner) >= 3 && unicode.IsUpper(first) && exploreIdentifierSegment(owner)
}

func exploreQualifiedMemberSegment(member string) bool {
	first, _ := utf8.DecodeRuneInString(member)
	// A capitalised tail is a nested namespace (Monolog.Handler.HipChatHandler),
	// not a member of the segment before it.
	return len(member) >= 3 && (unicode.IsLower(first) || first == '_') && exploreIdentifierSegment(member)
}

func exploreIdentifierSegment(segment string) bool {
	for _, r := range segment {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return segment != ""
}

// exploreExactAnchorCandidate resolves an anchor straight from the graph when
// the task spelled a name the index already carries — the exact-name nodes
// discovered during anchor selection, or the parser's member name for a
// qualified mention. Both routes still pass the ordinary scope, kind and
// diversity filters.
func (s *Server) exploreExactAnchorCandidate(
	ctx context.Context,
	anchor exploreSyntacticAnchor,
	ordinary []*rerank.Candidate,
	scope query.QueryOptions,
	usedIDs, usedFiles map[string]struct{},
) *rerank.Candidate {
	if len(anchor.exactNodes) > 0 {
		candidates := make([]*rerank.Candidate, 0, len(anchor.exactNodes))
		for _, node := range anchor.exactNodes {
			candidates = append(candidates, &rerank.Candidate{Node: node, VectorRank: -1})
		}
		if got := exploreSyntacticAnchorCandidate(anchor, candidates, scope, usedIDs, usedFiles); got != nil {
			return got
		}
	}
	return s.exploreExactQualifiedAnchorCandidate(ctx, anchor, ordinary, scope, usedIDs, usedFiles)
}

// exploreQualifiedAnchorOwnerCandidate resolves the declaring type named by a
// qualified mention that already resolved to its member. One bounded name-index
// lookup per qualified anchor (at most exploreSyntacticAnchorMaxTerms per task);
// the owner declared beside the member wins so a homonym elsewhere in the tree
// cannot displace it.
func (s *Server) exploreQualifiedAnchorOwnerCandidate(
	ctx context.Context,
	anchor exploreSyntacticAnchor,
	member *graph.Node,
	scope query.QueryOptions,
	usedIDs map[string]struct{},
) *rerank.Candidate {
	if s == nil || member == nil || anchor.qualifiedName == "" || ctx.Err() != nil {
		return nil
	}
	reader := s.readerFor(ctx)
	if reader == nil {
		return nil
	}
	dot := strings.LastIndexByte(anchor.qualifiedName, '.')
	if dot <= 0 {
		return nil
	}
	owner := anchor.qualifiedName[:dot]
	if segment := strings.LastIndexByte(owner, '.'); segment >= 0 {
		owner = owner[segment+1:]
	}
	if owner == "" || owner == member.Name {
		return nil
	}
	page, ok := boundedLocalizationExactName(
		ctx,
		reader,
		owner,
		s.localizationNodeScopeWithTests(ctx, scope, !anchor.intent.test, graph.KindType, graph.KindInterface),
		exploreExactNameAnchorOwnerRawScan,
	)
	if !ok {
		return nil
	}
	var best *graph.Node
	rawScanned, eligibleScanned := 0, 0
	for _, node := range page.Nodes {
		if rawScanned == exploreExactNameAnchorOwnerRawScan {
			break
		}
		rawScanned++
		if node == nil || node.Name != owner ||
			(node.Kind != graph.KindType && node.Kind != graph.KindInterface) {
			continue
		}
		if !scope.ScopeAllows(node) || !s.nodeInSessionScope(ctx, node) ||
			exploreLocalizationTestLaneNodeWithIntent(anchor.task, node, anchor.intent) {
			continue
		}
		if eligibleScanned == exploreExactNameAnchorOwnerScan {
			break
		}
		eligibleScanned++
		if _, used := usedIDs[node.ID]; used {
			continue
		}
		if best == nil || (node.FilePath == member.FilePath && best.FilePath != member.FilePath) {
			best = node
		}
	}
	if best == nil {
		return nil
	}
	return &rerank.Candidate{Node: best, VectorRank: -1}
}
