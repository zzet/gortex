package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

var errPhysicalSymbolNotFound = errors.New("physical symbol not found")

type physicalSymbolTarget struct {
	absPath      string
	graphPath    string
	rel          string
	canonicalID  string
	localPart    string
	virtualScope string
	owner        *indexer.Indexer
}

type physicalSymbolResolution struct {
	node           *graph.Node
	startLine      int
	endLine        int
	pendingReceipt string
}

type preverifiedPhysicalSymbolKey struct{}

// preverifiedPhysicalSymbol holds a read-only Stage 1/2/3 verification
// success computed before BeginCheckoutPhysicalMutation acquires
// checkout-wide cycleMu. A cached success depends only on target identity
// and bytes; refusals are never cached, and BeginCheckoutPhysicalMutation
// enforces checkout identity and incarnation under cycleMu.
type preverifiedPhysicalSymbol struct {
	target      physicalSymbolTarget
	contentHash [32]byte
	verified    physicalSymbolResolution
}

func withPreverifiedPhysicalSymbol(ctx context.Context, pre *preverifiedPhysicalSymbol) context.Context {
	if pre == nil {
		return ctx
	}
	return context.WithValue(ctx, preverifiedPhysicalSymbolKey{}, pre)
}

func preverifiedPhysicalSymbolFromContext(ctx context.Context) *preverifiedPhysicalSymbol {
	pre, _ := ctx.Value(preverifiedPhysicalSymbolKey{}).(*preverifiedPhysicalSymbol)
	return pre
}

func (p *preverifiedPhysicalSymbol) matches(target physicalSymbolTarget, content []byte) bool {
	if p == nil || p.verified.node == nil || p.verified.pendingReceipt != "" {
		return false
	}
	if p.target.absPath != target.absPath || p.target.canonicalID != target.canonicalID || p.target.graphPath != target.graphPath {
		return false
	}
	return blake3.Sum256(content) == p.contentHash
}

type familyScan struct {
	familyCount  int
	exactCount   int
	firstExact   *graph.Node
	onlyNode     *graph.Node
	resolvedBase string
}

type nodeSpanKey struct {
	id        string
	startLine int
	endLine   int
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// splitVirtualSymbolScope peels embedded-script virtual scopes emitted by
// inline_script.go (#script:<digits> on Vue/Svelte/Astro/HTML) and razor.go
// (#code on Razor/CSHTML) from a symbol ID's file segment.
func splitVirtualSymbolScope(filePart string) (diskFile, virtualScope string) {
	idx := strings.LastIndexByte(filePart, '#')
	if idx <= 0 {
		return filePart, ""
	}
	base, scope := filePart[:idx], filePart[idx:]
	ext := strings.ToLower(path.Ext(strings.ReplaceAll(base, "\\", "/")))
	if scope == "#code" && (ext == ".razor" || ext == ".cshtml") {
		return base, scope
	}
	if rest, ok := strings.CutPrefix(scope, "#script:"); ok && isASCIIDigits(rest) {
		switch ext {
		case ".vue", ".svelte", ".astro", ".html", ".htm":
			return base, scope
		}
	}
	return filePart, ""
}

func physicalScopeNode(target physicalSymbolTarget) *graph.Node {
	node := &graph.Node{
		ID:       target.canonicalID,
		FilePath: target.graphPath,
	}
	if target.owner != nil {
		node.RepoPrefix = target.owner.RepoPrefix()
		node.WorkspaceID = target.owner.WorkspaceID()
		node.ProjectID = target.owner.ProjectID()
	}
	return node
}

// resolvePhysicalSymbolPath resolves and confines a symbol ID strictly against
// the selected checkout's physical root without consulting primary s.graph.
func (s *Server) resolvePhysicalSymbolPath(ctx context.Context, view *requestView, rawID string) (physicalSymbolTarget, error) {
	if view == nil || view.viewRoot == "" {
		return physicalSymbolTarget{}, fmt.Errorf("checkout mutation requires a selected working copy")
	}
	_, diskFile, virtualScope, localPart, ok := parsePhysicalSymbolID(rawID)
	if !ok {
		return physicalSymbolTarget{}, errPhysicalSymbolNotFound
	}
	absPath, _, err := s.resolveFilePath(withRequestView(ctx, view), diskFile)
	if err != nil {
		return physicalSymbolTarget{}, err
	}
	if err := guardCheckoutMutationRootPath(view.viewRoot, absPath); err != nil {
		return physicalSymbolTarget{}, err
	}
	resolvedRoot := pathkey.NormalizeVolume(resolveNearestExistingAncestor(view.viewRoot))
	canonAbs := pathkey.NormalizeVolume(filepath.Clean(filepath.Join(resolveNearestExistingAncestor(filepath.Dir(absPath)), filepath.Base(absPath))))
	if !pathkey.HasPathPrefix(canonAbs, resolvedRoot) || pathkey.EqualPaths(canonAbs, resolvedRoot) {
		return physicalSymbolTarget{}, fmt.Errorf("checkout mutation target %q is outside selected working copy %q", absPath, view.viewRoot)
	}
	rel, err := filepath.Rel(resolvedRoot, canonAbs)
	if err != nil {
		return physicalSymbolTarget{}, err
	}
	absPath = canonAbs
	rel = pathkey.Normalize(filepath.ToSlash(rel))
	graphPath := rel
	if view.sourceRepoPrefix != "" {
		graphPath = view.sourceRepoPrefix + "/" + rel
	}
	canonicalID := graphPath + virtualScope + "::" + localPart
	owner, ownerRel := s.indexerForRel(graphPath)
	if owner == nil || ownerRel == "" || owner.RepoPrefix() != view.sourceRepoPrefix {
		return physicalSymbolTarget{}, errPhysicalSymbolNotFound
	}
	ownerRel = pathkey.Normalize(filepath.ToSlash(ownerRel))
	target := physicalSymbolTarget{
		absPath:      absPath,
		graphPath:    graphPath,
		rel:          ownerRel,
		canonicalID:  canonicalID,
		localPart:    localPart,
		virtualScope: virtualScope,
		owner:        owner,
	}
	if !s.nodeInSessionScope(ctx, physicalScopeNode(target)) {
		return physicalSymbolTarget{}, errPhysicalSymbolNotFound
	}
	return target, nil
}

// selectPhysicalSymbolPath is resolvePhysicalSymbolPath for the id a caller
// wrote. Only when the file it names does not exist, the id is read as a path
// in a top folder with the repository's name (relativeSymbolID).
func (s *Server) selectPhysicalSymbolPath(ctx context.Context, view *requestView, rawID string) (physicalSymbolTarget, error) {
	target, err := s.resolvePhysicalSymbolPath(ctx, view, rawID)
	if err != nil || mayExist(target.absPath) {
		return target, err
	}
	if inFolder, ok := s.physicalFolderTarget(ctx, view, rawID); ok {
		return inFolder, nil
	}
	return target, nil
}

func (s *Server) physicalFolderTarget(ctx context.Context, view *requestView, rawID string) (physicalSymbolTarget, bool) {
	candidate := s.relativeSymbolID(withRequestView(ctx, view), rawID)
	if candidate == "" {
		return physicalSymbolTarget{}, false
	}
	target, err := s.resolvePhysicalSymbolPath(ctx, view, candidate)
	return target, err == nil && mayExist(target.absPath)
}

// physicalFolderHint names the symbol of the folder for an edit that did not
// find it in the file named first. It is empty when the folder has none.
func (s *Server) physicalFolderHint(ctx context.Context, view *requestView, rawID string) string {
	target, ok := s.physicalFolderTarget(ctx, view, rawID)
	if !ok {
		return ""
	}
	ctx = withRequestView(ctx, view)
	content, err := s.readFileWithinRepo(ctx, target.absPath)
	if err != nil {
		return ""
	}
	lineCount := bytes.Count(content, []byte{'\n'}) + 1
	state, err := s.verifyPhysicalEditSymbolIndexed(ctx, view, target, content, lineCount)
	if err == nil && state.stage == 0 {
		_, err = s.verifyPhysicalEditSymbolExtracted(ctx, target, content, lineCount, state, false)
	}
	if err != nil {
		return ""
	}
	return folderSymbolHint(target.canonicalID)
}

func matCoversFileImmutable(mat *graphview.RepoView, graphPath string) bool {
	if mat == nil || graphPath == "" {
		return false
	}
	for _, src := range mat.GenerationSources() {
		if src.Layer != nil && src.Layer.HasFile(graphPath) {
			return true
		}
	}
	return false
}

func (s *Server) openCheckoutVerificationView(ctx context.Context, view *requestView) (*graphview.RepoView, bool, func()) {
	noop := func() {}
	if s == nil || s.materializer == nil || s.materializer.Catalog == nil || view == nil || view.rider == nil || view.rider.CheckoutID == "" {
		return nil, false, noop
	}
	route, found, err := s.materializer.Catalog.GetCheckoutRoute(ctx, view.rider.CheckoutID)
	if err != nil {
		return nil, false, noop
	}
	noPublishedGen := !found || (route.CommitGenerationID == 0 && route.DirtyGenerationID == 0)
	if !found {
		return nil, noPublishedGen, noop
	}
	var mat *graphview.RepoView
	switch {
	case graphview.RouteReady(route):
		candidate, err := s.materializer.MaterializeCheckout(ctx, view.rider.CheckoutID)
		if err == nil && candidate != nil {
			if candidate.ServesReadyRoute() {
				mat = candidate
			} else {
				candidate.Close()
			}
		}
	case linkedPendingRoute(route) && s.lifecycle != nil:
		withdrawn, ok := s.lifecycle.WithdrawnWorkingTree(view.rider.CheckoutID)
		if ok && withdrawn.Route == route && withdrawn.Incarnation == view.sourceCheckoutIncarnation {
			candidate, err := s.materializer.MaterializeWithdrawnCheckout(ctx, view.rider.CheckoutID, route, withdrawn.DirtyGenerationID)
			if err == nil && candidate != nil {
				if candidate.ServesWithdrawnRoute() {
					mat = candidate
				} else {
					candidate.Close()
				}
			}
		}
	}
	if mat == nil {
		return nil, noPublishedGen, noop
	}
	var basePin *graphview.BasePin
	if s.materializer.Leases != nil && mat.ComposesBaseCorpus() {
		basePin = s.materializer.Leases.AcquireBaseCorpus(mat.ID.RepoPrefix)
	}
	return mat, noPublishedGen, func() {
		mat.Close()
		basePin.Release()
	}
}

func (s *Server) beginMatFileRead(ctx context.Context, mat *graphview.RepoView, owner *indexer.Indexer, graphPath string) (validate func() bool, immutable bool, ok bool) {
	if mat == nil {
		return nil, false, false
	}
	if !mat.ComposesBaseCorpus() || matCoversFileImmutable(mat, graphPath) {
		return func() bool { return true }, true, true
	}
	if owner == nil {
		return nil, false, false
	}
	repoPrefix := owner.RepoPrefix()
	witness, witnessOK := s.captureFileWitness(ctx, owner, repoPrefix, graphPath)
	if !witnessOK {
		return nil, false, false
	}
	return func() bool {
		return s.witnessStillValid(witness, repoPrefix, graphPath, false)
	}, false, true
}

func isEditablePhysicalNode(n *graph.Node) bool {
	if n == nil || externalNode(n) || n.Kind == graph.KindFile {
		return false
	}
	if n.Meta == nil {
		return true
	}
	if synthesized, _ := n.Meta["synthesized"].(bool); synthesized {
		return false
	}
	if n.Meta["synthetic"] != nil {
		return false
	}
	if rtkHook, _ := n.Meta["rtk_generated_hook"].(bool); rtkHook {
		return false
	}
	if n.Meta["virtual"] != nil {
		return false
	}
	if _, isCell := n.Meta["cell_kind"]; isCell {
		return false
	}
	if _, isArchive := n.Meta["archive_member"]; isArchive {
		return false
	}
	return true
}

func stripLineColSuffix(comp string) string {
	t1 := strings.TrimRight(comp, "0123456789")
	if len(t1) == len(comp) {
		return comp
	}
	t2, ok := strings.CutSuffix(t1, "C")
	if !ok {
		return comp
	}
	t3 := strings.TrimRight(t2, "0123456789")
	if len(t3) == len(t2) {
		return comp
	}
	base, ok := strings.CutSuffix(t3, "_L")
	if !ok {
		return comp
	}
	return base
}

func stripPositionalComponent(comp string) string {
	for comp != "" {
		next := comp
		if stripped := stripLineColSuffix(next); stripped != next {
			next = stripped
		} else if trimmed := strings.TrimRight(next, "0123456789"); len(trimmed) < len(next) && strings.HasSuffix(trimmed, "@anonymous:") {
			next = strings.TrimSuffix(trimmed, ":")
		} else {
			next = declarationBase(next)
		}
		if next == comp {
			return comp
		}
		comp = next
	}
	return comp
}

func endsWithAtPlusDigits(comp string) bool {
	trimmed := strings.TrimRight(comp, "0123456789")
	return len(trimmed) < len(comp) && strings.HasSuffix(trimmed, "@+")
}

func physicalDeclarationBase(local string) string {
	if rest, ok := strings.CutPrefix(local, "run-line-"); ok && isASCIIDigits(rest) {
		return "run-line-"
	}
	var b strings.Builder
	b.Grow(len(local))
	i := 0
	prevSep := ""
	prevAtPlus := false
	for i <= len(local) {
		start := i
		sep := ""
		for i < len(local) {
			if local[i] == '.' || local[i] == '#' {
				sep = local[i : i+1]
				break
			}
			if local[i] == ':' && i+1 < len(local) && local[i+1] == ':' {
				sep = "::"
				break
			}
			i++
		}
		comp := local[start:i]
		if prevSep == "#" && prevAtPlus && isASCIIDigits(comp) {
			prevAtPlus = false
		} else {
			if prevSep != "" {
				b.WriteString(prevSep)
			}
			b.WriteString(stripPositionalComponent(comp))
			prevAtPlus = endsWithAtPlusDigits(comp)
		}
		if sep == "" {
			break
		}
		prevSep = sep
		i += len(sep)
	}
	return b.String()
}

func proseSlug(s string) string {
	var b strings.Builder
	lastHyphen := true
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastHyphen = false
			continue
		}
		if !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func proseDocCanonicalLocal(n *graph.Node) (string, bool) {
	if n == nil || n.Kind != graph.KindDoc || n.Meta == nil || n.FilePath == "" {
		return "", false
	}
	raw, ok := n.Meta["heading_path"]
	if !ok {
		return "", false
	}
	var crumbs []string
	switch v := raw.(type) {
	case nil:
	case []string:
		crumbs = v
	case []any:
		crumbs = make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return "", false
			}
			crumbs = append(crumbs, s)
		}
	default:
		return "", false
	}
	slug := proseSlug(path.Base(strings.ReplaceAll(n.FilePath, "\\", "/")))
	for _, c := range crumbs {
		if s := proseSlug(c); s != "" {
			slug += "-" + s
		}
	}
	return "doc:" + slug, true
}

func isPositionalNode(n *graph.Node, localPart string) bool {
	if n == nil {
		return false
	}
	if n.Kind == graph.KindTodo {
		return true
	}
	if n.Meta == nil {
		return false
	}
	if pos, _ := n.Meta["positional"].(bool); pos {
		return true
	}
	if _, ok := n.Meta["code_language"]; ok {
		return true
	}
	if _, ok := n.Meta["block_type"]; ok {
		return true
	}
	if lang, ok := n.Meta["chunk_language"].(string); ok && lang != "" {
		if rest, ok := strings.CutPrefix(n.Name, "chunk-"+lang+"-"); ok && isASCIIDigits(rest) {
			return true
		}
	}
	if kind, ok := n.Meta["ansible_kind"].(string); ok && kind != "" {
		if rest, ok := strings.CutPrefix(n.Name, kind+"-"); ok && isASCIIDigits(rest) {
			return true
		}
		if module, ok := n.Meta["module"].(string); ok && module != "" {
			leaf := module
			if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
				leaf = leaf[idx+1:]
			}
			if rest, ok := strings.CutPrefix(n.Name, leaf+"-"); ok && isASCIIDigits(rest) {
				return true
			}
		}
	}
	if canon, ok := proseDocCanonicalLocal(n); ok {
		return canon != localPart
	}
	if dc, _ := n.Meta["data_class"].(string); dc == "content" {
		return true
	}
	return false
}

func declarationEdgeLineCount(inEdges, outEdges []*graph.Edge, graphPath string, targetKind graph.NodeKind) int {
	firstLine := 0
	record := func(line int) bool {
		if firstLine == 0 {
			firstLine = line
			return false
		}
		return line != firstLine
	}
	for _, e := range inEdges {
		if e == nil || e.FilePath != graphPath || e.Line <= 0 {
			continue
		}
		switch e.Kind {
		case graph.EdgeDefines, graph.EdgeContains:
			if record(e.Line) {
				return 2
			}
		case graph.EdgeAnnotated:
			if targetKind == graph.KindTodo && e.From == graphPath && record(e.Line) {
				return 2
			}
		}
	}
	for _, e := range outEdges {
		if e == nil || e.FilePath != graphPath || e.Line <= 0 || e.Kind != graph.EdgeMemberOf {
			continue
		}
		if record(e.Line) {
			return 2
		}
	}
	if firstLine > 0 {
		return 1
	}
	return 0
}

func nodeFamilyBase(n *graph.Node, local string) string {
	if canon, ok := proseDocCanonicalLocal(n); ok {
		return canon
	}
	return physicalDeclarationBase(local)
}

func scanDeclarationFamily(nodes []*graph.Node, expectedPrefix, base, exactID string) familyScan {
	var scan familyScan
	targetBase := base
	if strings.HasPrefix(base, "doc:") {
		for _, n := range nodes {
			if n != nil && n.ID == exactID && isEditablePhysicalNode(n) {
				if canon, ok := proseDocCanonicalLocal(n); ok {
					targetBase = canon
					scan.resolvedBase = canon
				}
				break
			}
		}
	}
	var firstKey nodeSpanKey
	var seen map[nodeSpanKey]struct{}
	for _, n := range nodes {
		if !isEditablePhysicalNode(n) {
			continue
		}
		prefix, local, ok := strings.Cut(n.ID, "::")
		if !ok || prefix != expectedPrefix || nodeFamilyBase(n, local) != targetBase {
			continue
		}
		key := nodeSpanKey{id: n.ID, startLine: n.StartLine, endLine: n.EndLine}
		if scan.familyCount == 0 {
			firstKey = key
			scan.familyCount = 1
			scan.onlyNode = n
		} else {
			if seen == nil {
				if key == firstKey {
					continue
				}
				seen = map[nodeSpanKey]struct{}{firstKey: {}, key: {}}
			} else {
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			scan.familyCount++
			scan.onlyNode = nil
		}
		if n.ID == exactID {
			if scan.exactCount == 0 {
				scan.firstExact = n
			}
			scan.exactCount++
		}
	}
	return scan
}

func projectionNameFamilyCount(names *projectionNameSearch, expectedPrefix, base string) int {
	if names == nil {
		return 0
	}
	count := 0
	for _, item := range names.names {
		prefix, local, ok := strings.Cut(item.id, "::")
		if ok && prefix == expectedPrefix && physicalDeclarationBase(local) == base {
			count++
		}
	}
	return count
}

func finishPhysicalSymbol(target physicalSymbolTarget, src *graph.Node, lineCount int) (physicalSymbolResolution, error) {
	if !isEditablePhysicalNode(src) || src.StartLine < 1 || src.EndLine < src.StartLine || src.EndLine > lineCount {
		return physicalSymbolResolution{}, errors.New(externalRefusal(src, target.canonicalID, "symbol has no line range: "+target.canonicalID))
	}
	resolved := *src
	resolved.ID = target.canonicalID
	resolved.FilePath = target.graphPath
	if target.owner != nil {
		resolved.RepoPrefix = target.owner.RepoPrefix()
		resolved.WorkspaceID = target.owner.WorkspaceID()
		resolved.ProjectID = target.owner.ProjectID()
	}
	return physicalSymbolResolution{
		node:      &resolved,
		startLine: symbolSourceLine(&resolved),
		endLine:   resolved.EndLine,
	}, nil
}

func (s *Server) physicalPendingReceipt(ctx context.Context, probe *graph.Node, absPath string, entry *projectionEntry) string {
	if entry != nil {
		if receipt := s.pendingSymbolEditReceipt(ctx, probe, entry); receipt != "" {
			return receipt
		}
	}
	if ctx.Err() != nil || !s.nodeInSessionScope(ctx, probe) {
		return ""
	}
	record, ok := s.mutationCommits.recentForPath(absPath)
	if !ok {
		return ""
	}
	return s.pendingRecordReceipt(ctx, record, probe.RepoPrefix, probe.FilePath, pathkey.MutationKey(absPath))
}

func (s *Server) physicalAmbiguityResult(ctx context.Context, probe *graph.Node, absPath string, entry *projectionEntry, canonicalID string) (physicalSymbolResolution, error) {
	if receipt := s.physicalPendingReceipt(ctx, probe, absPath, entry); receipt != "" {
		return physicalSymbolResolution{pendingReceipt: receipt}, nil
	}
	return physicalSymbolResolution{}, fmt.Errorf("%w: %s", errSymbolAmbiguous, canonicalID)
}

type indexedVerificationState struct {
	resolved      physicalSymbolResolution
	stage         int // 1 = Stage 1 mat+FileMetaRow, 2 = Stage 2 pending projection, 0 = needs Stage 3
	stage1Checked bool
	base          string
	positional    bool
	hadPriorNode  bool
	priorMulti    bool
	matMatched    bool
}

// verifyPhysicalEditSymbolIndexed executes read-only Stage 1 (active/withdrawn
// checkout FileMetaRow proof) and Stage 2 (live pending projection fast path).
// When stage == 0 and err == nil, callers proceed to Stage 3 ExtractSource.
func (s *Server) verifyPhysicalEditSymbolIndexed(ctx context.Context, view *requestView, target physicalSymbolTarget, content []byte, lineCount int) (indexedVerificationState, error) {
	key := pathkey.MutationKey(target.absPath)
	state := indexedVerificationState{
		base:       physicalDeclarationBase(target.localPart),
		positional: strings.HasPrefix(target.virtualScope, "#script:"),
	}
	state.positional = state.positional || state.base != target.localPart
	graphIDPrefix := target.graphPath + target.virtualScope
	probe := physicalScopeNode(target)

	// Stage 1: Active or withdrawn checkout view + cryptographic FileMetaRow proof.
	// stage1Checked proves priorMulti and hadPriorNode were evaluated against
	// Stage 1 (or no published generation existed for the checkout), preventing
	// pre-lock Stage 2/3 caching when an existing Stage 1 view was transiently unavailable.
	mat, noPublishedGen, closeMat := s.openCheckoutVerificationView(ctx, view)
	defer closeMat()
	state.stage1Checked = noPublishedGen
	if validate, immutable, ok := s.beginMatFileRead(ctx, mat, target.owner, target.graphPath); ok {
		metaKey := graph.ConstantFileKey{RepoPrefix: target.owner.RepoPrefix(), FilePath: target.graphPath}
		firstRows, firstOK := readSelectedReviewFileVersions(ctx, mat.Reader, []graph.ConstantFileKey{metaKey})
		matched := false
		if firstOK {
			_, _, matched = matchFileMetaWithCRLF(firstRows, metaKey, target.owner, target.rel, target.graphPath, content)
		}
		matNodes := mat.Reader.GetFileNodes(target.graphPath)
		matScan := scanDeclarationFamily(matNodes, graphIDPrefix, state.base, target.canonicalID)
		declLines := 0
		if matScan.exactCount == 1 && (matched || matScan.familyCount <= 1) {
			declLines = declarationEdgeLineCount(
				mat.Reader.GetInEdges(target.canonicalID),
				mat.Reader.GetOutEdges(target.canonicalID),
				target.graphPath,
				matScan.firstExact.Kind,
			)
		}
		metaStable := matched && immutable
		if matched && !immutable {
			lastRows, lastOK := readSelectedReviewFileVersions(ctx, mat.Reader, []graph.ConstantFileKey{metaKey})
			metaStable = lastOK && firstRows[metaKey] == lastRows[metaKey]
		}
		if validate() {
			state.stage1Checked = true
			if matScan.resolvedBase != "" {
				state.base = matScan.resolvedBase
				state.positional = state.positional || state.base != target.localPart
			}
			state.hadPriorNode = matScan.exactCount > 0
			state.priorMulti = matScan.familyCount > 1 || declLines > 1
			if metaStable {
				state.matMatched = true
				if matScan.exactCount == 0 {
					return state, errPhysicalSymbolNotFound
				}
				if matScan.exactCount > 1 || declLines > 1 {
					return state, fmt.Errorf("%w: %s", errSymbolAmbiguous, target.canonicalID)
				}
				if declLines == 1 && matScan.firstExact.FilePath == target.graphPath && matScan.firstExact.RepoPrefix == target.owner.RepoPrefix() {
					res, err := finishPhysicalSymbol(target, matScan.firstExact, lineCount)
					state.resolved = res
					state.stage = 1
					return state, err
				}
			} else if declLines == 0 && matScan.exactCount > 0 && target.virtualScope == "#code" {
				state.priorMulti = true
			}
		}
	}

	// Stage 2: Live pending projection (preserving prior ambiguity on drift +
	// zero-parse fast path on exact rawHash match).
	if !state.matMatched {
		entry := pendingFileProjections.snap.Load().entries[key]
		if entry != nil && !entry.tombstone && entry.graphPath == target.graphPath && entry.repoPrefix == target.owner.RepoPrefix() && entry.layer != nil {
			entryNodes := entry.layer.FileNodes(target.graphPath)
			entryScan := scanDeclarationFamily(entryNodes, graphIDPrefix, state.base, target.canonicalID)
			nameBase := state.base
			if entryScan.resolvedBase != "" {
				nameBase = entryScan.resolvedBase
			}
			nameCount := -1
			if entry.names != nil {
				nameCount = projectionNameFamilyCount(entry.names, graphIDPrefix, nameBase)
			}
			entryDeclLines := 0
			if entryScan.exactCount == 1 && entryScan.firstExact.Kind == graph.KindImport {
				entryDeclLines = declarationEdgeLineCount(
					entry.layer.InEdges(target.canonicalID),
					entry.layer.OutEdges(target.canonicalID),
					target.graphPath,
					graph.KindImport,
				)
			}
			entryMatches := entry.rawHash == blake3.Sum256(content)
			if pendingFileProjections.snap.Load().entries[key] == entry {
				if entryScan.resolvedBase != "" {
					state.base = entryScan.resolvedBase
					state.positional = state.positional || state.base != target.localPart
				}
				if entryScan.familyCount > 1 || nameCount > 1 || (entryScan.familyCount > 0 && nameCount < entryScan.familyCount && entryDeclLines != 1) {
					state.priorMulti = true
				}
				if entryScan.exactCount > 0 {
					state.hadPriorNode = true
				}
				if entryMatches {
					if entryScan.familyCount == 0 {
						if state.hadPriorNode {
							return state, errSymbolRemoved
						}
						return state, errPhysicalSymbolNotFound
					}
					if nameCount == 1 {
						res, err := s.verifyUnpublishedPhysicalSymbol(ctx, probe, target, entryScan, entry, state, lineCount)
						state.resolved = res
						state.stage = 2
						return state, err
					}
				}
			}
		}
	}
	return state, nil
}

func (s *Server) verifyUnpublishedPhysicalSymbol(
	ctx context.Context,
	probe *graph.Node,
	target physicalSymbolTarget,
	scan familyScan,
	entry *projectionEntry,
	state indexedVerificationState,
	lineCount int,
) (physicalSymbolResolution, error) {
	if scan.familyCount == 0 {
		if state.hadPriorNode {
			return physicalSymbolResolution{}, errSymbolRemoved
		}
		return physicalSymbolResolution{}, errPhysicalSymbolNotFound
	}
	if state.priorMulti || state.positional || scan.familyCount != 1 || isPositionalNode(scan.onlyNode, target.localPart) {
		return s.physicalAmbiguityResult(ctx, probe, target.absPath, entry, target.canonicalID)
	}
	if scan.exactCount != 1 || scan.firstExact == nil {
		return physicalSymbolResolution{}, errPhysicalSymbolNotFound
	}
	if entry != nil && scan.firstExact.FilePath != target.graphPath {
		return finishPhysicalSymbol(target, nil, lineCount)
	}
	return finishPhysicalSymbol(target, scan.firstExact, lineCount)
}

func (s *Server) verifyPhysicalEditSymbolExtracted(
	ctx context.Context,
	target physicalSymbolTarget,
	content []byte,
	lineCount int,
	state indexedVerificationState,
	observeParseLap bool,
) (physicalSymbolResolution, error) {
	if state.stage != 0 {
		return state.resolved, nil
	}
	extractIDPrefix := target.rel + target.virtualScope
	extractExactID := extractIDPrefix + "::" + target.localPart
	probe := physicalScopeNode(target)

	// Stage 3: Direct coordinate-stable single-file extraction.
	// Pre-lock verification passes observeParseLap=false because middleware wall
	// time before leafStarted is already billed to Middleware; starting a leaf
	// editAckParseGate lap there would double-count SubtotalMS.
	var parseLap editAcknowledgementLap
	if observeParseLap {
		s.noteAcknowledgementParser(ctx, "source_extraction_for_symbol_location")
		parseLap = s.beginAcknowledgementLap(ctx, editAckParseGate)
	}
	extracted, err := target.owner.ExtractSource(ctx, target.rel, content)
	if observeParseLap {
		parseLap.finish()
	}
	if err != nil {
		if receipt := s.physicalPendingReceipt(ctx, probe, target.absPath, nil); receipt != "" {
			return physicalSymbolResolution{pendingReceipt: receipt}, nil
		}
		return physicalSymbolResolution{}, fmt.Errorf("locate %s in the current file: %w", target.canonicalID, err)
	}
	defer extracted.ReleaseTree()

	curScan := scanDeclarationFamily(extracted.Nodes, extractIDPrefix, state.base, extractExactID)
	if state.matMatched {
		if curScan.exactCount == 0 {
			return physicalSymbolResolution{}, errPhysicalSymbolNotFound
		}
		if curScan.exactCount > 1 {
			return physicalSymbolResolution{}, fmt.Errorf("%w: %s", errSymbolAmbiguous, target.canonicalID)
		}
		return finishPhysicalSymbol(target, curScan.firstExact, lineCount)
	}
	return s.verifyUnpublishedPhysicalSymbol(ctx, probe, target, curScan, nil, state, lineCount)
}

// preverifyPhysicalEditSymbol speculatively runs read-only Stage 1/2/3
// verification before BeginCheckoutPhysicalMutation acquires checkout-wide
// cycleMu. It never refuses or mutates state; any miss or error returns nil so
// the authoritative under-lock path runs normally.
func (s *Server) preverifyPhysicalEditSymbol(ctx context.Context, selector graphview.Selector, control *checkoutControlScope, rawID string) *preverifiedPhysicalSymbol {
	if s == nil || control == nil || rawID == "" {
		return nil
	}
	preView, err := openPhysicalSourceView(selector, control, true, false)
	if err != nil {
		return nil
	}
	defer preView.close()
	preCtx := withRequestView(ctx, preView)
	target, err := s.selectPhysicalSymbolPath(preCtx, preView, rawID)
	if err != nil {
		return nil
	}
	content, err := s.readFileWithinRepo(preCtx, target.absPath)
	if err != nil || indexer.LooksUTF16Source(content) {
		return nil
	}
	lineCount := bytes.Count(content, []byte{'\n'}) + 1
	state, err := s.verifyPhysicalEditSymbolIndexed(preCtx, preView, target, content, lineCount)
	if err != nil {
		return nil
	}
	var resolved physicalSymbolResolution
	switch {
	case state.stage == 1:
		resolved = state.resolved
	case state.stage == 2 && state.stage1Checked:
		resolved = state.resolved
	case state.stage == 0 && state.stage1Checked:
		res, extractErr := s.verifyPhysicalEditSymbolExtracted(preCtx, target, content, lineCount, state, false)
		if extractErr != nil {
			return nil
		}
		resolved = res
	default:
		return nil
	}
	if resolved.node == nil || resolved.pendingReceipt != "" {
		return nil
	}
	return &preverifiedPhysicalSymbol{
		target:      target,
		contentHash: blake3.Sum256(content),
		verified:    resolved,
	}
}

func (s *Server) verifyPhysicalEditSymbol(ctx context.Context, view *requestView, target physicalSymbolTarget, content []byte) (physicalSymbolResolution, error) {
	key := pathkey.MutationKey(target.absPath)
	if !mutationPathAdmitted(ctx, key) {
		return physicalSymbolResolution{}, fmt.Errorf("%w: symbol path is not held", errMutationNotApplied)
	}
	lineCount := bytes.Count(content, []byte{'\n'}) + 1
	state, err := s.verifyPhysicalEditSymbolIndexed(ctx, view, target, content, lineCount)
	if err != nil || state.stage != 0 {
		return state.resolved, err
	}
	return s.verifyPhysicalEditSymbolExtracted(ctx, target, content, lineCount, state, true)
}
