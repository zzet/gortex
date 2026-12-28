package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/pathkey"
)

// errSymbolRemoved reports that a symbol the graph still lists is no longer
// declared in the file's current bytes: an edit removed it before the index
// caught up.
var errSymbolRemoved = errors.New("symbol was removed from the file since it was indexed")

// errSymbolAmbiguous reports that a symbol's ID was derived from its position
// and declarations sharing that ID were added or removed since the file was
// indexed, so the current bytes cannot say which of them it is.
var errSymbolAmbiguous = errors.New("symbol cannot be told apart from same-named declarations added or removed since the file was indexed")

// symbolProjectionAmbiguity retains the exact projection used by the resolver.
type symbolProjectionAmbiguity struct {
	error
	entry *projectionEntry
}

func (e *symbolProjectionAmbiguity) Unwrap() error { return e.error }

// Rust locations start at the name, not at a preceding attribute or the
// beginning of a multiline header. Use the complete source for reads and
// edits, from the node verified against these bytes (not the caller's copy).
func symbolSourceLine(n *graph.Node) int {
	if n.Language == "rust" {
		if line := metaInt(n, "rust_source_line"); line > 0 && line < n.StartLine {
			return line
		}
	}
	return n.StartLine
}

// nodeLinesIn returns node's 1-based line range within content, the bytes
// the caller read for node's file. The stored range is used only while the
// index records exactly these bytes and still holds that range; otherwise the
// bytes are parsed once and the symbol is located again, so a range read from
// one version of a file is never applied to another.
func (s *Server) nodeLinesIn(ctx context.Context, node *graph.Node, content []byte) (int, int, error) {
	owner, rel := s.indexerForRel(node.FilePath)
	if owner == nil || rel == "" {
		return 0, 0, fmt.Errorf("no indexer owns %s", node.FilePath)
	}
	if !requestViewFromContext(ctx).routed() && owner.IndexedContentMatches(rel, content) {
		// A reindex writes a file's nodes before its content identity, so
		// the node read now belongs to these bytes. node may have been read
		// before that reindex committed.
		if live := owner.Graph().GetNode(node.ID); live != nil &&
			live.StartLine == node.StartLine && live.EndLine == node.EndLine {
			return symbolSourceLine(live), live.EndLine, nil
		}
	}
	if requestViewFromContext(ctx).routed() {
		if allowance, ok := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance); ok && allowance.tool == "get_symbol_source" {
			abs, err := s.resolveNodePath(ctx, node)
			if err != nil {
				return 0, 0, err
			}
			if live, matched := s.readIndexedSymbolSource(ctx, abs, node.FilePath, content, node.ID, node); matched {
				return symbolSourceLine(live), live.EndLine, nil
			}
		}
	}

	s.noteAcknowledgementParser(ctx, "source_extraction_for_symbol_location")
	parseLap := s.beginAcknowledgementLap(ctx, editAckParseGate)
	extracted, err := owner.ExtractSource(ctx, rel, content)
	parseLap.finish()
	if err != nil {
		return 0, 0, fmt.Errorf("locate %s in the current file: %w", node.ID, err)
	}
	defer extracted.ReleaseTree()
	return s.declarationLinesIn(ctx, node, extracted.Nodes)
}

func (s *Server) declarationLinesIn(ctx context.Context, node *graph.Node, nodes []*graph.Node) (int, int, error) {
	_, local, ok := strings.Cut(node.ID, "::")
	if !ok {
		return 0, 0, fmt.Errorf("symbol %s has no file-local id", node.ID)
	}
	// A declaration is located by its order among the declarations that
	// share its ID base, as the reader that produced node listed them. An
	// ID with no position in it is unique, so that is an exact match; a
	// positional one pairs only while the count holds.
	base := declarationBase(local)
	current := declarationsSharing(nodes, base)
	if len(current) == 0 {
		return 0, 0, errSymbolRemoved
	}
	stored := declarationsSharing(s.readerFor(ctx).GetFileNodes(node.FilePath), base)
	at := slices.IndexFunc(stored, func(n *graph.Node) bool { return n.ID == node.ID })
	if at < 0 || len(stored) != len(current) {
		return 0, 0, fmt.Errorf("%w: %s", errSymbolAmbiguous, node.ID)
	}
	return symbolSourceLine(current[at]), current[at].EndLine, nil
}

// declarationBase strips the position an extractor appends to a file-local
// ID to keep same-named declarations apart: _L<line> on a redeclaration
// (the first keeps the bare ID), @<line> on an object member or anonymous
// class, and @+<offset> on a local binding.
func declarationBase(local string) string {
	trimmed := strings.TrimRight(local, "0123456789")
	if len(trimmed) == len(local) {
		return local
	}
	for _, marker := range []string{"_L", "@+", "@"} {
		if base, ok := strings.CutSuffix(trimmed, marker); ok {
			return base
		}
	}
	return local
}

// declarationsSharing returns the nodes whose file-local ID has base, in
// source order, keeping one node per ID.
func declarationsSharing(nodes []*graph.Node, base string) []*graph.Node {
	var out []*graph.Node
	for _, n := range nodes {
		if _, local, ok := strings.Cut(n.ID, "::"); ok && declarationBase(local) == base {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b *graph.Node) int {
		return cmp.Or(cmp.Compare(a.StartLine, b.StartLine), cmp.Compare(a.StartColumn, b.StartColumn), strings.Compare(a.ID, b.ID))
	})
	return slices.CompactFunc(out, func(a, b *graph.Node) bool { return a.ID == b.ID })
}

// nodeSource is a node's current line range and the content it indexes into.
type nodeSource struct {
	content   string // UTF-16 sources decoded, as the index reads them
	startLine int
	endLine   int
}

// readNodeSource reads the file at absPath that declares node and resolves
// node's range against exactly the bytes it read. An editor overlay is served
// with the node's own range, since the overlay view parsed that content.
func (s *Server) readNodeSource(ctx context.Context, node *graph.Node, absPath string) (nodeSource, error) {
	caller := ctx
	if deadline, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	if content, ok := s.overlayContentFor(ctx, absPath); ok {
		return nodeSource{content: content, startLine: symbolSourceLine(node), endLine: node.EndLine}, nil
	}
	owner, _ := s.indexerForRel(node.FilePath)
	if owner == nil {
		return nodeSource{}, fmt.Errorf("no indexer owns %s", node.FilePath)
	}
	if reason := requestDeferredProjectionFiles(ctx)[node.FilePath]; reason == "storm" || reason == "external_write" {
		return nodeSource{}, errProjectedSourceDeferred
	}
	root, rel, key, err := selectedProjectionReadPath(ctx, owner.RootPath(), owner.RepoPrefix(), absPath)
	if err != nil {
		return nodeSource{}, err
	}
	files, err := source.NewFilesystemSource(root)
	if err != nil {
		return nodeSource{}, err
	}
	defer files.Close()
	raw, _, err := func() ([]byte, source.FileMeta, error) {
		release := s.beginEditedFileRead(ctx, absPath)
		defer release()
		return files.ReadRegularFile(ctx, filepath.ToSlash(rel), 1<<20)
	}()
	if err != nil {
		if caller.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nodeSource{}, errProjectedSourceDeferred
		}
		return nodeSource{}, err
	}
	var entry *projectionEntry
	if view := requestViewFromContext(ctx); view != nil && view.linkedSymbolSource != nil {
		selected := view.linkedSymbolSource
		if node.ID != selected.node.ID || key != selected.entry.key {
			return nodeSource{}, errProjectedSourceMoved
		}
		entry = selected.entry
	} else if facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts); ok {
		facts.mu.RLock()
		entry = facts.entries[key]
		facts.mu.RUnlock()
	}
	if entry != nil {
		if !liveProjectionForAcknowledgement(entry) || entry.rawHash != blake3.Sum256(raw) {
			return nodeSource{}, invalidateProjectedSource(entry)
		}
		current := entry.layer.NodeByID(node.ID)
		if current == nil {
			return nodeSource{}, errSymbolRemoved
		}
		return nodeSource{content: string(indexer.DecodeUTF16Source(raw)), startLine: symbolSourceLine(current), endLine: current.EndLine}, nil
	}
	start, end, err := s.nodeLinesIn(ctx, node, raw)
	if err != nil {
		if caller.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nodeSource{}, errProjectedSourceDeferred
		}
		return nodeSource{}, err
	}
	return nodeSource{content: string(indexer.DecodeUTF16Source(raw)), startLine: start, endLine: end}, nil
}

// symbolLinesUnderLock is the write-side resolver. The source snapshot and
// declaration identity are checked only while this request owns the path.
func (s *Server) symbolLinesUnderLock(ctx context.Context, node *graph.Node, absPath string, content []byte) (int, int, error) {
	if !mutationPathAdmitted(ctx, pathkey.MutationKey(absPath)) {
		return 0, 0, fmt.Errorf("%w: symbol path is not held", errMutationNotApplied)
	}
	key := pathkey.MutationKey(absPath)
	entry := pendingFileProjections.snap.Load().entries[key]
	if entry != nil && !entry.tombstone && entry.graphPath == node.FilePath && entry.rawHash == blake3.Sum256(content) {
		start, end, err := s.declarationLinesIn(ctx, node, entry.layer.FileNodes(node.FilePath))
		if err != nil && errors.Is(err, errSymbolAmbiguous) {
			// An ID the graph has no row for, while the projection of exactly
			// these bytes declares it, names that declaration. This is the
			// answer the graph gives once the pending edit publishes.
			if projected := entry.layer.NodeByID(node.ID); projected != nil && s.readerFor(ctx).GetNode(node.ID) == nil {
				start, end, err = symbolSourceLine(projected), projected.EndLine, nil
			}
		}
		if pendingFileProjections.snap.Load().entries[key] == entry {
			if err != nil && errors.Is(err, errSymbolAmbiguous) {
				return 0, 0, &symbolProjectionAmbiguity{error: err, entry: entry}
			}
			return start, end, err
		}
	}
	return s.nodeLinesIn(ctx, node, content)
}

// pendingSymbolEditReceipt ties the exact projection to its own publication.
// A receipt for another commit, even on the same path, cannot explain the
// ambiguity this resolver found.
func (s *Server) pendingSymbolEditReceipt(ctx context.Context, node *graph.Node, entry *projectionEntry) string {
	if ctx.Err() != nil || entry.repoPrefix != node.RepoPrefix || !s.nodeInSessionScope(ctx, node) {
		return ""
	}
	receipt := s.pendingRecordReceipt(ctx, s.mutationCommits.physicalProjectionRecord(entry), entry.repoPrefix, entry.graphPath, entry.key)
	if receipt == "" || pendingFileProjections.snap.Load().entries[entry.key] != entry {
		return ""
	}
	return receipt
}

// pendingPathReceipt returns the receipt of the latest tool write to the file
// while that write's graph publication is still pending. It explains a lookup
// that found no projection to read the file's current bytes from.
func (s *Server) pendingPathReceipt(ctx context.Context, node *graph.Node, absPath string) string {
	if ctx.Err() != nil || !s.nodeInSessionScope(ctx, node) {
		return ""
	}
	record, ok := s.mutationCommits.recentForPath(node.FilePath)
	if !ok {
		return ""
	}
	return s.pendingRecordReceipt(ctx, record, node.RepoPrefix, node.FilePath, pathkey.MutationKey(absPath))
}

// pendingRecordReceipt returns record's publication receipt while it is owned
// by this server, belongs to the caller's checkout, names exactly this file
// and has not completed.
func (s *Server) pendingRecordReceipt(ctx context.Context, record *mutationCommitRecord, repo, graphPath, key string) string {
	if record == nil {
		return ""
	}
	checkoutID, incarnation := mutationCheckoutScope(ctx)
	record.mu.RLock()
	receiptID, generation := record.publicationReceipt, record.reindexGeneration
	owned := record.owner == s && record.relPath == graphPath && record.graph == mutationGraphPending &&
		mutationCheckoutScopeMatches(checkoutID, incarnation, record.checkoutID, record.checkoutIncarnation)
	record.mu.RUnlock()
	if !owned || receiptID == "" || generation == 0 {
		return ""
	}
	value, _ := s.mutationReceipts.Load(receiptID)
	receipt, ok := value.(*mutationReceipt)
	if !ok || receipt.id != receiptID || receipt.generation != generation || receipt.repo != repo ||
		pathkey.MutationKey(receipt.path) != key ||
		!mutationCheckoutScopeMatches(checkoutID, incarnation, receipt.checkoutID, receipt.checkoutIncarnation) {
		return ""
	}
	receipt.mu.RLock()
	pending := !receipt.completed
	receipt.mu.RUnlock()
	if !pending || ctx.Err() != nil {
		return ""
	}
	return receipt.id
}

// pendingSymbolTarget resolves a symbol-targeted edit's id that the graph has
// no row for. It runs only after the graph lookup missed, so an edit whose
// target the graph holds never waits here. It first takes the file's edit
// order, as the text-matching edit tools do, so an earlier edit of the file
// that has written but not yet returned is complete before the lookup.
//
// The projection of the file's latest tool-written bytes then answers: a
// declaration it holds is returned, and one it does not hold is missing. With
// no projection, a pending publication of the file is returned as receipt so
// the caller can refuse with a typed, retryable error. Otherwise both results
// are empty and the symbol is not found.
//
// waitErr reports a request that ended while it waited for the file. The
// lookup did not run then, so the symbol is not known to be missing.
func (s *Server) pendingSymbolTarget(ctx context.Context, id string) (node *graph.Node, receipt string, waitErr error) {
	id = s.graphRelID(ctx, id)
	_, graphPath, _, _, ok := parsePhysicalSymbolID(id)
	if !ok || graphPath == "ext" {
		return nil, "", nil
	}
	absPath, err := s.resolveGraphPath(ctx, graphPath)
	if err != nil {
		return nil, "", nil
	}
	lockCtx, release, err := acquireMutationPath(ctx, absPath)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, errMutationLockBusy) {
			return nil, "", err
		}
		return nil, "", nil
	}
	defer release()
	if live := s.readerFor(ctx).GetNode(id); live != nil {
		return live, "", nil
	}
	key := pathkey.MutationKey(absPath)
	if entry := pendingFileProjections.snap.Load().entries[key]; entry != nil {
		if entry.tombstone || entry.graphPath != graphPath {
			return nil, "", nil
		}
		projected := entry.layer.NodeByID(id)
		if projected == nil {
			return nil, "", nil
		}
		resolved := *projected
		if resolved.RepoPrefix == "" {
			resolved.RepoPrefix = entry.repoPrefix
		}
		if resolved.FilePath != graphPath || resolved.RepoPrefix != entry.repoPrefix || !s.nodeInSessionScope(lockCtx, &resolved) {
			return nil, "", nil
		}
		return &resolved, "", nil
	}
	owner, _ := s.indexerForRel(graphPath)
	if owner == nil {
		return nil, "", nil
	}
	// The pending declaration has no graph row yet. Its owner supplies the
	// real workspace, which need not have the same name as the repository.
	target := physicalScopeNode(physicalSymbolTarget{canonicalID: id, graphPath: graphPath, owner: owner})
	return nil, s.pendingPathReceipt(lockCtx, target, absPath), nil
}

// pendingReferenceTarget resolves the target of a refactor that also needs
// the symbol's graph references, after the graph lookup missed. The pending
// projection can place the declaration but not its references, so a target
// only the projection holds is refused until the file publishes. Both results
// are nil when the symbol is not found.
func (s *Server) pendingReferenceTarget(ctx context.Context, id, op string) (*graph.Node, *mcp.CallToolResult) {
	id = s.graphRelID(ctx, id)
	node, receipt, waitErr := s.pendingSymbolTarget(ctx, id)
	if waitErr != nil {
		return nil, mutationLockToolResult(op, waitErr)
	}
	if receipt != "" {
		return nil, symbolEditPendingResult(id, receipt)
	}
	if node == nil {
		return nil, nil
	}
	if live := s.readerFor(ctx).GetNode(id); live != nil {
		return live, nil
	}
	if absPath, err := s.resolveNodePath(ctx, node); err == nil {
		receipt = s.pendingPathReceipt(ctx, node, absPath)
	}
	return nil, symbolEditPendingResult(id, receipt)
}

// pendingLocateReceipt returns the receipt of the pending publication that
// explains locateErr, an ambiguity symbolLinesUnderLock reported for node. It
// is empty when no pending edit explains the error.
func (s *Server) pendingLocateReceipt(ctx context.Context, node *graph.Node, absPath string, locateErr error) string {
	var ambiguity *symbolProjectionAmbiguity
	if errors.As(locateErr, &ambiguity) {
		return s.pendingSymbolEditReceipt(ctx, node, ambiguity.entry)
	}
	if errors.Is(locateErr, errSymbolAmbiguous) {
		// No projection of these bytes answered, and the graph rows the
		// bytes were compared with may predate a publication in flight.
		return s.pendingPathReceipt(ctx, node, absPath)
	}
	return ""
}

// symbolEditPendingResult is the typed, retryable refusal for a symbol edit
// whose target cannot be resolved while an earlier edit of the same file is
// still publishing. Nothing was written. receipt is omitted when it is empty.
func symbolEditPendingResult(id, receipt string) *mcp.CallToolResult {
	data := map[string]any{
		"symbol":           id,
		"disk_status":      mutationDiskNotApplied,
		"delivery_unknown": false,
	}
	if receipt != "" {
		data["reindex_receipt"] = receipt
	}
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeSymbolEditPending,
		Message:   "Wait for the earlier edit of this file to publish, then retry resolving the symbol.",
		Retriable: true,
		Data:      data,
	})
}
