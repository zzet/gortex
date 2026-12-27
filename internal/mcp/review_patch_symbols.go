package mcp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

type patchGraph struct {
	Status   string   `json:"status"`
	Complete *bool    `json:"complete,omitempty"`
	Reasons  []string `json:"reasons,omitempty"`
}

func (g *patchGraph) incomplete(reason string) {
	if !slices.Contains(g.Reasons, reason) {
		g.Status, g.Complete = "incomplete", new(false)
		g.Reasons = append(g.Reasons, reason)
	}
}

func copyPatchArg(req mcp.CallToolRequest, dst map[string]any, key string) {
	if value, ok := req.GetArguments()[key]; ok {
		dst[key] = value
	}
}

// A retry must retain the user's source and path boundaries. In particular,
// replacing a paste with an implicit working-tree request is never safe.
func patchSymbolRefusal(req mcp.CallToolRequest, filters patchFilters, reasons []string) *mcp.CallToolResult {
	source, options := map[string]any{}, map[string]any{}
	copyPatchArg(req, source, "scope")
	copyPatchArg(req, source, "base")
	copyPatchArg(req, source, "head")
	copyPatchArg(req, source, "diff")
	copyPatchArg(req, options, "base_ref")
	copyPatchArg(req, options, "context_lines")
	copyPatchArg(req, options, "repo")
	copyPatchArg(req, options, "project")
	copyPatchArg(req, options, "workspace")
	copyPatchArg(req, options, "ref")
	if len(filters.Paths) > 0 {
		options["paths"] = filters.Paths
	}
	if len(filters.ExcludePaths) > 0 {
		options["exclude_paths"] = filters.ExcludePaths
	}
	retry := map[string]any{"operation": "patch", "source": source, "options": options}
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeInvalidArgument,
		Message:   "Cannot verify the entire source.symbols selection (" + strings.Join(reasons, ", ") + "). Retry review.patch in the same view with options.paths, without source.symbols, hunk_ids or cursor.",
		Data:      map[string]any{"reasons": reasons, "path_only_request": retry},
	})
}

// selectSymbols compacts the already path- and hunk-filtered stream in place.
// Bind each selected (hunk, ID) pair, not just the number or union of hunks:
// moving a requested ID between two surviving hunks invalidates continuation.
func (s *patchStream) selectSymbols(ids []string) {
	wanted := setOfStrings(ids)
	digest := sha256.New()
	digest.Write(s.fingerprint[:]) // includes normalized selectors
	kept := s.items[:0]
	s.files, s.hunks = 0, 0
	var header patchItem
	for _, item := range s.items {
		if item.hunk == nil {
			header = item
			continue
		}
		matched := false
		for _, id := range item.symbols {
			if wanted[id] {
				fmt.Fprintf(digest, "%s:%q\n", item.id, id)
				matched = true
			}
		}
		if !matched {
			continue
		}
		if header.file != nil {
			kept = append(kept, header)
			s.files++
			header = patchItem{}
		}
		kept = append(kept, item)
		s.hunks++
	}
	s.items = kept
	digest.Sum(s.fingerprint[:0])
}

// One patch can contain several entries for the same path. A proof for one
// entry or one side is not evidence for the others.
type patchSide struct {
	file *analysis.UnifiedFileDiff
	old  bool
}

func (side patchSide) path() string {
	if side.old {
		return side.file.OldPath
	}
	return side.file.NewPath
}

// Replacements and additions use new coordinates. For a deletion-only block
// the parser emits a gap, not new lines. Use its actual old range instead.
// The two lists have one span per edit block except for a gap before line 1
// (no preceding line) or an entirely missing side. Align from the end.
func patchEditedSpans(h *analysis.UnifiedHunk, visit func(analysis.MatchSpan, bool)) {
	for _, span := range h.EditedNewSpans {
		if span.StrictInsertAfter == 0 {
			visit(span, false)
		}
	}
	for i, span := range h.EditedOldSpans {
		j := i + len(h.EditedNewSpans) - len(h.EditedOldSpans)
		if span.StrictInsertAfter == 0 && (j < 0 || h.EditedNewSpans[j].StrictInsertAfter != 0) {
			visit(span, true)
		}
	}
}

// Resolve exact IDs once on the selected reader. A nil path set requests
// annotation of every file. Otherwise only these repo-relative paths can
// contribute a match, even if an unrelated file has no source proof.
type patchSymbolScope struct {
	reader graph.Reader
	paths  map[string]bool
	reason string
}

func (scope patchSymbolScope) contains(path string) bool {
	return scope.paths == nil || scope.paths[path]
}

func (s *Server) resolvePatchSymbols(ctx context.Context, prefix string, ids []string) patchSymbolScope {
	view := requestViewFromContext(ctx)
	if view != nil && (view.sourceGraphPending || view.checkoutRouteBuilding || view.checkoutRouteBehind || view.routeless || view.rider != nil && !view.rider.Exact) {
		return patchSymbolScope{reason: "pending"}
	}
	reader := s.readerFor(ctx)
	if reader == nil {
		return patchSymbolScope{reason: "missing_graph"}
	}
	if len(ids) == 0 {
		return patchSymbolScope{reader: reader}
	}
	paths := make(map[string]bool, len(ids))
	for _, id := range ids {
		if ctx.Err() != nil {
			return patchSymbolScope{}
		}
		n := reader.GetNode(id)
		if n == nil || n.ID != id || n.Kind == graph.KindFile || n.RepoPrefix != prefix || n.StartLine <= 0 || n.EndLine < n.StartLine {
			return patchSymbolScope{reason: "unknown_symbol"}
		}
		// Only graph keys carry a prefix. A diff path beginning with the
		// repository name is still a path inside that repository.
		rel := analysis.RepoRelPath(prefix, n.FilePath, analysis.GraphKeyedPath)
		if rel == "" || analysis.GraphKey(prefix, rel, analysis.RepoRelativePath) != n.FilePath {
			return patchSymbolScope{reason: "unknown_symbol"}
		}
		paths[rel] = true
	}
	return patchSymbolScope{reader: reader, paths: paths}
}

func (s *Server) mapPatchSymbols(ctx context.Context, capture patchCapture, stream *patchStream, symbols patchSymbolScope) error {
	coverage := &stream.graph
	coverage.Status, coverage.Complete = "complete", new(true)
	if stream.unavailable != 0 {
		coverage.incomplete("unavailable_file")
	}
	if symbols.reason != "" {
		coverage.incomplete(symbols.reason)
		return nil
	}
	reader := symbols.reader
	// Gather just the sides touched by the filtered hunks, before doing any
	// file reads. No file-change join: a rename is not a hit on every symbol.
	var sides []patchSide
	seen := make(map[patchSide]bool)
	for _, item := range stream.items {
		if item.hunk == nil {
			continue
		}
		patchEditedSpans(item.hunk, func(_ analysis.MatchSpan, old bool) {
			side := patchSide{item.file, old}
			if !seen[side] {
				seen[side] = true
				if symbols.contains(side.path()) {
					sides = append(sides, side)
				}
			}
		})
	}
	if len(sides) == 0 {
		return nil
	}
	verified, proofs := s.verifyPatchSides(ctx, capture, reader, sides, coverage)
	if err := ctx.Err(); err != nil {
		return err
	}
	var spans []analysis.MatchSpan
	var items []*patchItem
	for i := range stream.items {
		item := &stream.items[i]
		if item.hunk == nil {
			continue
		}
		patchEditedSpans(item.hunk, func(span analysis.MatchSpan, old bool) {
			if verified[patchSide{item.file, old}] {
				spans = append(spans, span)
				items = append(items, item)
			}
		})
	}
	indexed, err := analysis.VisitDiffSpanSymbols(ctx, reader, capture.prefix, spans, func(i int, id string) {
		items[i].symbols = append(items[i].symbols, id)
	})
	if err != nil {
		return err
	}
	dropped := s.reverifyFileProofs(ctx, reader, reader, proofs)
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, span := range spans {
		if !indexed[span.FilePath] {
			coverage.incomplete("unindexed")
		}
		if len(dropped) > 0 && dropped[analysis.GraphKey(capture.prefix, span.FilePath, analysis.RepoRelativePath)] {
			coverage.incomplete("stale")
			items[i].symbols = nil
		}
	}
	for i := range stream.items {
		item := &stream.items[i]
		slices.Sort(item.symbols)
		item.symbols = slices.Compact(item.symbols)
	}
	return nil
}

func (s *Server) verifyPatchSides(ctx context.Context, capture patchCapture, reader graph.Reader, sides []patchSide, coverage *patchGraph) (map[patchSide]bool, map[string]verifiedFileMeta) {
	if len(sides) > maxVerifiedDiffFiles {
		coverage.incomplete("verification_limit")
		sides = sides[:maxVerifiedDiffFiles]
	}
	owner := s.indexerForPrefix(capture.prefix)
	keys := make([]graph.ConstantFileKey, len(sides))
	witnesses := make([]fileWitnessSnapshot, len(sides))
	for i, side := range sides {
		gp := analysis.GraphKey(capture.prefix, side.path(), analysis.RepoRelativePath)
		keys[i] = graph.ConstantFileKey{RepoPrefix: capture.prefix, FilePath: gp}
		witnesses[i], _ = s.captureFileWitness(ctx, owner, capture.prefix, gp)
	}
	snapshot, _ := ctx.Value(toolFreshnessSnapshotKey{}).(toolFreshnessSnapshot)
	// These are already exact graph keys. Compare against pending paths
	// directly: resolving a pasted path as a working-copy selector would
	// probe the filesystem, and can even select a different repository.
	fresh := s.freshnessFor(ctx, "file", nil, nil, snapshot.receipts)
	rows, ok := readSelectedReviewFileVersions(ctx, fileVersionReader(reader), keys)
	if !ok {
		coverage.incomplete("missing_graph")
		return nil, nil
	}
	var confine *reviewDiskConfine
	if capture.scope != "pasted" {
		confine, _ = s.openDiffDiskConfine(ctx, capture.root, capture.extraRoot)
		if confine != nil {
			defer confine.Close()
		}
	}
	verified := make(map[patchSide]bool, len(sides))
	proofs := make(map[string]verifiedFileMeta, len(sides))
	for i, side := range sides {
		if ctx.Err() != nil {
			break
		}
		key, gp, witness := keys[i], keys[i].FilePath, witnesses[i]
		_, pending := slices.BinarySearch(fresh.files, gp)
		if witness.repoRebuilding || witness.fileEpoch.InFlight || pending {
			coverage.incomplete("pending")
			continue
		}
		row, ok := rows[key]
		if !ok || row.ContentHash == "" {
			coverage.incomplete("unindexed")
			continue
		}
		if !side.matches(ctx, owner, capture.scope == "pasted", confine, key, rows) {
			if side.old {
				coverage.incomplete("unverified_old")
			} else if capture.scope == "pasted" {
				coverage.incomplete("unverified_paste")
			} else {
				coverage.incomplete("stale")
			}
			continue
		}
		verified[side] = true
		proofs[gp] = verifiedFileMeta{key: key, witness: witness, matchedHash: row.ContentHash, matchedSize: row.Size}
	}
	return verified, proofs
}

// Git post-images must agree with the captured full blob ID as well as the
// selected reader's metadata. A paste never authorizes disk reads and its
// index header is not a source proof. For it and for vanished old lines,
// require the complete side in the patch to match the indexed file.
func (side patchSide) matches(ctx context.Context, owner *indexer.Indexer, pasted bool, confine *reviewDiskConfine, key graph.ConstantFileKey, rows map[graph.ConstantFileKey]graph.FileMetaRow) bool {
	rel, gp := side.path(), key.FilePath
	var raw []byte
	if side.file.IsSubmodule {
		return false
	}
	if !side.old && !pasted {
		f, stat, err := confine.openRegularWithinRoot(rel)
		if err != nil {
			return false
		}
		defer f.Close()
		if stat.Size() > astquery.DefaultMaxFileSize {
			proof, err := streamVerifyRegularFile(ctx, f, stat, owner, rel, gp, true, side.file.NewIndexOID)
			return err == nil && proof.gitBlobOK && (fileMetaMatches(rows, key, proof.contentHash, proof.contentSize) ||
				proof.hasLF && fileMetaMatches(rows, key, proof.lfHash, proof.lfSize))
		}
		raw, err = readAllSizedBounded(f, stat.Size(), astquery.DefaultMaxFileSize)
		if err != nil || !gitBlobMatchesRaw(raw, side.file.NewIndexOID) {
			return false
		}
	} else {
		next := 1
		for _, h := range side.file.Hunks {
			for _, line := range h.Lines {
				n := line.NewLine
				if side.old {
					n = line.OldLine
				}
				if n == 0 {
					continue
				}
				if n != next || len(raw)+len(line.Text)+1 > astquery.DefaultMaxFileSize {
					return false
				}
				raw = append(raw, line.Text...)
				raw = append(raw, '\n')
				next++
			}
			if len(raw) > 0 && (side.old && h.OldNoNewline || !side.old && h.NewNoNewline) {
				raw = raw[:len(raw)-1]
			}
		}
	}
	_, _, ok := matchFileMetaWithCRLF(rows, key, owner, rel, gp, raw)
	return ok
}
