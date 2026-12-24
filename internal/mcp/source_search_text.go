package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/search/trigram"
)

type sourceTextUsage struct {
	// Resource accounting includes verified buffers even after a full page.
	files int
	bytes int64

	scanned int
	partial bool
}

// beginScan counts eligible text files and reports whether there are lines
// to search. Empty files are complete negatives, not a synthetic blank line.
func (u *sourceTextUsage) beginScan(source []byte) bool {
	if trigram.IsBinary(source) {
		return false
	}
	u.scanned++
	return len(source) != 0
}

func (u sourceTextUsage) nextReadLimit() (int64, error) {
	if u.files >= sourceSearchMaxFiles {
		return 0, fmt.Errorf("%w: admitted file bound", indexer.ErrSourceSearchBudget)
	}
	if u.bytes >= sourceSearchMaxBytes {
		return 0, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
	}
	return min(64<<20, sourceSearchMaxBytes-u.bytes), nil
}

type sourceTextScannedFile struct {
	path     string
	proof    sourceSearchProof
	rows     []enrichedTextMatch
	overlay  bool
	verified bool
}

type sourceTextOutcome struct {
	matches        []enrichedTextMatch
	scanned        int
	verified       bool
	coverage       string
	partialReason  string
	effectiveFiles int
	effectiveBytes int64
	rootInfo       os.FileInfo
	rootResolved   string
}

func sourceSearchVerificationFailure(parent, phase context.Context, err error) (bool, error) {
	if parentErr := parent.Err(); parentErr != nil {
		return false, parentErr
	}
	if sourceSearchPhaseCutoff(parent, phase, err) ||
		(phase != nil && phase.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))) {
		return true, nil
	}
	if errors.Is(err, indexer.ErrSourceSearchBudget) {
		return false, err
	}
	if sourceSearchMovedError(err) {
		return false, errSourceSnapshotMoved
	}
	if errors.Is(err, graphview.ErrCheckoutInaccessible) {
		return false, err
	}
	return false, fmt.Errorf("source search verification: %w", err)
}

func (o *sourceTextOutcome) evidence() map[string]any {
	evidence := map[string]any{
		"verified":        o.verified,
		"files_scanned":   o.scanned,
		"corpus_complete": o.coverage == "complete",
		"coverage":        o.coverage,
	}
	if o.partialReason != "" {
		evidence["partial_reason"] = o.partialReason
	}
	return evidence
}

func (o *sourceTextOutcome) dropCheckoutRows(reason string) *sourceTextOutcome {
	o.matches = nil
	o.verified = false
	o.coverage = "partial"
	o.partialReason = reason
	return o
}

func (s *Server) handleSourceSearchText(ctx context.Context, req mcp.CallToolRequest, view *requestView, query string, useRegexp bool, limit, requestedLimit int, resolved ResolvedScope, pathFilter []string) (*mcp.CallToolResult, error) {
	var expression *regexp.Regexp
	if useRegexp {
		var err error
		expression, err = regexp.Compile(query)
		if err != nil {
			return mcp.NewToolResultError("search_text: invalid regexp: " + err.Error()), nil
		}
	}
	started := time.Now()
	deadline, _ := s.sourceSearchDeadline(started, ctx, view)
	scanDeadline, finalizeDeadline := sourceSearchPhaseDeadlines(deadline, started)
	scanCtx, cancelScan := context.WithDeadline(ctx, scanDeadline)
	defer cancelScan()
	finalizeCtx, cancelFinalize := context.WithDeadline(ctx, finalizeDeadline)
	defer cancelFinalize()
	publishCtx, cancelPublish := context.WithDeadline(ctx, deadline)
	defer cancelPublish()

	if hook, _ := ctx.Value(sourceSearchPhaseHookKey{}).(func(sourceSearchPhaseControls)); hook != nil {
		hook(sourceSearchPhaseControls{
			Scan: scanCtx, Finalize: finalizeCtx, Publish: publishCtx,
			CancelScan: cancelScan, CancelFinalize: cancelFinalize, CancelPublish: cancelPublish,
		})
	}

	domain, err := s.sourceSearchDomainFor(view, pathFilter, resolved)
	if err != nil {
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	outcome, err := s.runSourceSearchText(ctx, scanCtx, finalizeCtx, view, domain, query, expression, limit)
	if err != nil {
		if perr := ctx.Err(); perr != nil {
			return nil, perr
		}
		if errors.Is(err, indexer.ErrSourceSearchBudget) {
			return s.fallbackSourceSearch(withSourceSearchFallbackDeadline(ctx, deadline), req, view, func(fbCtx context.Context, fbReq mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if fbView := requestViewFromContext(fbCtx); fbView != nil && view != nil && view.requestedSelector.Kind != "" {
					fbView.requestedSelector = view.requestedSelector
				}
				return s.handleSearchText(fbCtx, fbReq)
			})
		}
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}

	usage := sourceTextUsage{files: outcome.effectiveFiles, bytes: outcome.effectiveBytes}
	grantOutcome, grantErr := s.grantTextMatchesSource(ctx, finalizeCtx, req, resolved, pathFilter, query, useRegexp, limit-len(outcome.matches), &usage)
	if grantErr != nil {
		if perr := ctx.Err(); perr != nil {
			return nil, perr
		}
		if errors.Is(grantErr, context.Canceled) || errors.Is(grantErr, context.DeadlineExceeded) {
			return nil, grantErr
		}
		return mcp.NewToolResultError("search_text: " + grantErr.Error()), nil
	}
	matches := make([]enrichedTextMatch, 0, len(outcome.matches)+len(grantOutcome.matches))
	matches = append(matches, outcome.matches...)
	matches = append(matches, grantOutcome.matches...)
	deadlineMissed := outcome.partialReason == "deadline_exceeded" || grantOutcome.interrupted

	if err := runSourceSearchHook(publishCtx, sourceSearchStageBeforePublish, ""); err != nil {
		if perr := ctx.Err(); perr != nil {
			return nil, perr
		}
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	if err := s.validateSourceTextPublication(publishCtx, view, outcome); err != nil {
		if perr := ctx.Err(); perr != nil {
			return nil, perr
		}
		if (deadlineMissed || publishCtx.Err() != nil) && view != nil && view.sourceRequestFreshness.requireFresh && view.sourceRequestFreshness.requireExact && errors.Is(err, context.DeadlineExceeded) {
			return mcp.NewToolResultError(freshnessDeadlineRefusal(deadline, time.Since(started)).Error()), nil
		}
		return mcp.NewToolResultError(err.Error()), nil
	}
	if perr := ctx.Err(); perr != nil {
		return nil, perr
	}

	if deadlineMissed {
		if view != nil && view.freshness != nil {
			view.freshness.fresh = false
			view.freshness.reason = freshReasonDeadlineExceeded
		}
		if view != nil && view.sourceRequestFreshness.requireFresh && view.sourceRequestFreshness.requireExact {
			return mcp.NewToolResultError(freshnessDeadlineRefusal(deadline, time.Since(started)).Error()), nil
		}
	} else if view != nil && view.freshness != nil {
		view.freshness.fresh = true
	}

	resp := map[string]any{
		"query": query, "matches": matches, "count": len(matches),
		"symbols_enriched": false,
		"source_evidence":  outcome.evidence(),
	}
	if outcome.coverage == "partial" {
		if len(matches) == 0 {
			resp["partial_note"] = fmt.Sprintf("coverage is partial (%s); zero matches does not establish absence", outcome.partialReason)
		} else {
			resp["partial_note"] = fmt.Sprintf("coverage is partial (%s); returned matches are a verified prefix, not a complete result", outcome.partialReason)
		}
	} else if grantOutcome.interrupted {
		if grantOutcome.sawGrant {
			if len(matches) == 0 {
				resp["partial_note"] = fmt.Sprintf("grant coverage is partial (%s); zero matches does not establish absence", grantOutcome.partialReason)
			} else {
				resp["partial_note"] = fmt.Sprintf("grant coverage is partial (%s); returned grant matches are a verified prefix", grantOutcome.partialReason)
			}
		} else if len(matches) == 0 {
			resp["partial_note"] = fmt.Sprintf("grant coverage is incomplete (%s); grant eligibility was not fully checked, so zero matches does not establish absence", grantOutcome.partialReason)
		} else {
			resp["partial_note"] = fmt.Sprintf("grant coverage is incomplete (%s); grant eligibility was not fully checked", grantOutcome.partialReason)
		}
	}
	grantEvidencePresent := usage.files > outcome.effectiveFiles || (grantOutcome.interrupted && grantOutcome.sawGrant)
	if grantEvidencePresent {
		grantEvidence := map[string]any{
			"verified_per_file": true,
			"snapshot":          false,
			"files_scanned":     grantOutcome.scanned,
		}
		if grantOutcome.interrupted {
			grantEvidence["coverage"] = "partial"
			grantEvidence["partial_reason"] = grantOutcome.partialReason
		}
		resp["grant_evidence"] = grantEvidence
	}
	limitCut := outcome.coverage == "limit_reached" || (len(matches) >= limit && outcome.partialReason != "deadline_exceeded" && !grantOutcome.interrupted)
	if limitCut {
		resp["_truncated_by_limit"] = true
		resp["_limit_applied"] = limit
		resp["truncation_note"] = "the scoped source search stopped at limit; narrow path scope or raise limit to see more matches"
		if requestedLimit > limit {
			resp["_limit_requested"] = requestedLimit
		}
	}
	if limitCut || outcome.coverage == "limit_reached" || outcome.coverage == "partial" || grantOutcome.interrupted {
		resp["count_is_exact"] = false
	}
	return s.respondSearchText(ctx, req, resp, matches, resolved)
}

func (s *Server) validateSourceTextPublication(ctx context.Context, view *requestView, outcome *sourceTextOutcome) error {
	if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
		return err
	}
	if outcome == nil || outcome.rootInfo == nil || view == nil {
		return nil
	}
	info, err := indexer.SourceRootFileInfo(view.viewRoot)
	resolved, resolveErr := pathguard.EvalLinks(view.viewRoot)
	if err != nil || resolveErr != nil || !os.SameFile(outcome.rootInfo, info) || filepath.Clean(resolved) != filepath.Clean(outcome.rootResolved) {
		return sourceCheckoutRootChangedError()
	}
	return nil
}

func (s *Server) runSourceSearchText(parent, scanCtx, finalizeCtx context.Context, view *requestView, domain *sourceSearchDomain, query string, expression *regexp.Regexp, limit int) (*sourceTextOutcome, error) {
	for {
		if err := parent.Err(); err != nil {
			return nil, err
		}
		if scanCtx.Err() != nil {
			return &sourceTextOutcome{coverage: "partial", partialReason: "deadline_exceeded"}, nil
		}
		outcome, err := s.sourceSearchTextAttempt(parent, scanCtx, finalizeCtx, view, domain, query, expression, limit)
		if errors.Is(err, errSourceSnapshotMoved) {
			if scanCtx.Err() != nil {
				return &sourceTextOutcome{coverage: "partial", partialReason: "deadline_exceeded"}, nil
			}
			deadline, _ := scanCtx.Deadline()
			if waitErr := waitFreshnessRetry(scanCtx, deadline); waitErr != nil {
				if perr := parent.Err(); perr != nil {
					return nil, perr
				}
				return &sourceTextOutcome{coverage: "partial", partialReason: "deadline_exceeded"}, nil
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return outcome, nil
	}
}

func (s *Server) sourceSearchTextAttempt(parent, scanCtx, finalizeCtx context.Context, view *requestView, domain *sourceSearchDomain, query string, expression *regexp.Regexp, limit int) (*sourceTextOutcome, error) {
	root, err := s.openSourceSearchRoot(parent, view)
	if err != nil {
		return nil, err
	}
	if hook, _ := parent.Value(sourceSearchRootHookKey{}).(func(*sourceSearchRoot)); hook != nil {
		hook(root)
	}
	outcome, attemptErr := s.sourceSearchTextAttemptWithRoot(parent, scanCtx, finalizeCtx, root, view, domain, query, expression, limit)
	if outcome != nil {
		outcome.rootInfo = root.handle
		outcome.rootResolved = root.canonical
	}
	closeErr := root.close()
	if closeErr != nil {
		if errors.Is(closeErr, graphview.ErrCheckoutInaccessible) {
			return nil, closeErr
		}
		if attemptErr == nil {
			switch {
			case errors.Is(closeErr, context.Canceled), errors.Is(closeErr, context.DeadlineExceeded):
				return nil, closeErr
			case sourceSearchMovedError(closeErr):
				return nil, errSourceSnapshotMoved
			default:
				return nil, closeErr
			}
		}
	}
	return outcome, attemptErr
}

func (s *Server) sourceSearchTextAttemptWithRoot(parent, scanCtx, finalizeCtx context.Context, root *sourceSearchRoot, view *requestView, domain *sourceSearchDomain, query string, expression *regexp.Regexp, limit int) (*sourceTextOutcome, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if err := runSourceSearchHook(scanCtx, sourceSearchStageBeforeInventory, ""); err != nil {
		if perr := parent.Err(); perr != nil {
			return nil, perr
		}
		if sourceSearchPhaseCutoff(parent, scanCtx, err) {
			return &sourceTextOutcome{coverage: "partial", partialReason: "deadline_exceeded"}, nil
		}
		return nil, s.classifySourceSearchError(err)
	}
	inv, err := s.sourceSearchInventory(scanCtx, view, root.canonical, domain.idx, domain.allow, domain.allowDir, s.sourceSearchPatterns(view))
	if err != nil {
		if perr := parent.Err(); perr != nil {
			return nil, perr
		}
		if sourceSearchPhaseCutoff(parent, scanCtx, err) || (scanCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))) {
			return &sourceTextOutcome{coverage: "partial", partialReason: "deadline_exceeded"}, nil
		}
		return nil, s.classifySourceSearchError(err)
	}
	outcome := &sourceTextOutcome{effectiveFiles: len(inv.files), effectiveBytes: inv.totalBytes}
	scannedFiles := make([]sourceTextScannedFile, 0, len(inv.files))
	scannedText := 0
	totalMatches := 0
	var bytesRead int64
	oversizeSkipped := false
	scanInterrupted := false
	limitReached := false

	for _, entry := range inv.files {
		if totalMatches >= limit {
			limitReached = true
			break
		}
		if err := parent.Err(); err != nil {
			return nil, err
		}
		if scanCtx.Err() != nil {
			scanInterrupted = true
			break
		}
		if err := runSourceSearchHook(scanCtx, sourceSearchStageBeforeScanFile, entry.path); err != nil {
			if perr := parent.Err(); perr != nil {
				return nil, perr
			}
			if sourceSearchPhaseCutoff(parent, scanCtx, err) {
				scanInterrupted = true
				break
			}
			return nil, s.classifySourceSearchError(err)
		}
		if err := parent.Err(); err != nil {
			return nil, err
		}
		if scanCtx.Err() != nil {
			scanInterrupted = true
			break
		}
		abs := filepath.Join(view.viewRoot, filepath.FromSlash(entry.path))
		var raw []byte
		var proof sourceSearchProof
		overlay := entry.overlay
		if overlay {
			overlayFile := inv.overlays[entry.path]
			if overlayFile.abs != "" {
				abs = overlayFile.abs
			}
			raw = []byte(overlayFile.content)
			proof = overlayFile.proof
			if bytesRead > sourceSearchMaxBytes-int64(len(raw)) {
				return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
			}
		} else {
			remaining := sourceSearchMaxBytes - bytesRead
			if remaining <= 0 {
				return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
			}
			var readErr error
			raw, proof, readErr = root.readProvisional(scanCtx, entry.path, entry.size, remaining)
			if readErr != nil {
				if perr := parent.Err(); perr != nil {
					return nil, perr
				}
				if sourceSearchPhaseCutoff(parent, scanCtx, readErr) {
					scanInterrupted = true
					break
				}
				if errors.Is(readErr, indexer.ErrSourceSearchBudget) {
					return nil, readErr
				}
				if sourceSearchMovedError(readErr) {
					return nil, errSourceSnapshotMoved
				}
				if errors.Is(readErr, graphview.ErrCheckoutInaccessible) {
					return nil, readErr
				}
				return nil, fmt.Errorf("source search verification: %w", readErr)
			}
		}
		if bytesRead > sourceSearchMaxBytes-int64(len(raw)) {
			return nil, fmt.Errorf("%w: byte bound", indexer.ErrSourceSearchBudget)
		}
		bytesRead += int64(len(raw))
		if err := parent.Err(); err != nil {
			return nil, err
		}
		if scanCtx.Err() != nil {
			scanInterrupted = true
			break
		}

		if len(raw) > 64<<20 {
			oversizeSkipped = true
			scannedFiles = append(scannedFiles, sourceTextScannedFile{path: entry.path, proof: proof, overlay: overlay})
			continue
		}
		source := domain.idx.DecodeSourceSearchText(abs, raw)
		if len(source) > 64<<20 {
			oversizeSkipped = true
			scannedFiles = append(scannedFiles, sourceTextScannedFile{path: entry.path, proof: proof, overlay: overlay})
			continue
		}
		if trigram.IsBinary(source) {
			scannedFiles = append(scannedFiles, sourceTextScannedFile{path: entry.path, proof: proof, overlay: overlay})
			continue
		}
		graphPath := sourceSearchGraphPath(view, entry.path)
		var rows []enrichedTextMatch
		fileLimitReached := false
		if len(source) > 0 && (expression != nil || bytes.Contains(source, []byte(query))) {
			body, redaction := s.prepareSourceSearchText(abs, graphPath, source, expression)
			var scanErr error
			rows, fileLimitReached, scanErr = scanSourceLinesStreaming(scanCtx, graphPath, body, redaction, query, expression, limit-totalMatches)
			if scanErr != nil {
				if perr := parent.Err(); perr != nil {
					return nil, perr
				}
				if sourceSearchPhaseCutoff(parent, scanCtx, scanErr) || (scanCtx.Err() != nil && (errors.Is(scanErr, context.Canceled) || errors.Is(scanErr, context.DeadlineExceeded))) {
					scanInterrupted = true
					break
				}
				return nil, fmt.Errorf("source search verification: %w", scanErr)
			}
		}
		if err := parent.Err(); err != nil {
			return nil, err
		}
		if scanCtx.Err() != nil {
			scanInterrupted = true
			break
		}
		scannedFiles = append(scannedFiles, sourceTextScannedFile{path: entry.path, proof: proof, rows: rows, overlay: overlay})
		scannedText++
		totalMatches += len(rows)
		if fileLimitReached || totalMatches >= limit {
			limitReached = true
			break
		}
	}
	outcome.scanned = scannedText

	scratch := make([]byte, sourceSearchVerifyScratch)
	preverifiedMatches := make([]enrichedTextMatch, 0, totalMatches)
	preverifiedAny := false
	admission := domain.idx.NewSourceSearchAdmission(root.canonical, domain.allow, domain.allowDir, s.sourceSearchPatterns(view))
	for i := range scannedFiles {
		file := &scannedFiles[i]
		if len(file.rows) == 0 {
			continue
		}
		if err := runSourceSearchHook(finalizeCtx, sourceSearchStageBeforeFileAdmission, file.path); err != nil {
			if perr := parent.Err(); perr != nil {
				return nil, perr
			}
			if sourceSearchPhaseCutoff(parent, finalizeCtx, err) {
				break
			}
			return nil, err
		}
		admitted := true
		if !file.overlay {
			var err error
			admitted, err = admission.Admit(finalizeCtx, file.path)
			if err != nil {
				if perr := parent.Err(); perr != nil {
					return nil, perr
				}
				if sourceSearchPhaseCutoff(parent, finalizeCtx, err) {
					break
				}
				return nil, fmt.Errorf("source search file admission: %w", err)
			}
		}
		if !admitted {
			continue
		}
		if err := s.verifyScannedTextFile(parent, finalizeCtx, root, file, scratch); err != nil {
			interrupted, failure := sourceSearchVerificationFailure(parent, finalizeCtx, err)
			if failure != nil {
				return nil, failure
			}
			if interrupted {
				break
			}
		}
		file.verified = true
		preverifiedAny = true
		preverifiedMatches = append(preverifiedMatches, file.rows...)
	}
	partialHitOutcome := func(reason string) *sourceTextOutcome {
		outcome.matches = preverifiedMatches
		outcome.verified = preverifiedAny
		outcome.coverage = "partial"
		outcome.partialReason = reason
		return outcome
	}

	// Second admission walk: mandatory before any checkout row or conclusive
	// coverage classification is published.
	if err := runSourceSearchHook(finalizeCtx, sourceSearchStageBeforeSecondInventory, ""); err != nil {
		if perr := parent.Err(); perr != nil {
			return nil, perr
		}
		if sourceSearchPhaseCutoff(parent, finalizeCtx, err) {
			return partialHitOutcome("deadline_exceeded"), nil
		}
		return nil, err
	}
	if finalizeCtx.Err() != nil {
		if perr := parent.Err(); perr != nil {
			return nil, perr
		}
		return partialHitOutcome("deadline_exceeded"), nil
	}
	patterns := s.sourceSearchPatterns(view)
	second, err := s.sourceSearchInventory(finalizeCtx, view, root.canonical, domain.idx, domain.allow, domain.allowDir, patterns)
	if err != nil {
		if perr := parent.Err(); perr != nil {
			return nil, perr
		}
		if sourceSearchPhaseCutoff(parent, finalizeCtx, err) || (finalizeCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))) {
			return partialHitOutcome("deadline_exceeded"), nil
		}
		if errors.Is(err, indexer.ErrSourceSearchBudget) {
			return nil, err
		}
		if errors.Is(err, errSourceSnapshotMoved) || sourceSearchMovedError(err) {
			return nil, errSourceSnapshotMoved
		}
		if errors.Is(err, graphview.ErrCheckoutInaccessible) {
			return nil, err
		}
		return nil, fmt.Errorf("source search verification: %w", err)
	}
	if !sourceSearchInventorySameScope(inv, second) {
		return nil, errSourceSnapshotMoved
	}

	verifiedMatches := make([]enrichedTextMatch, 0, totalMatches)
	verifiedAny := false
	hitVerifyInterrupted := false
	for i := range scannedFiles {
		file := &scannedFiles[i]
		if len(file.rows) == 0 {
			continue
		}
		if file.verified {
			// The second inventory confirms path and size; the pre-walk read
			// confirms content, so already verified hits need no second read.
			verifiedAny = true
			verifiedMatches = append(verifiedMatches, file.rows...)
			continue
		}
		verifyErr := s.verifyScannedTextFile(parent, finalizeCtx, root, file, scratch)
		if verifyErr != nil {
			interrupted, failure := sourceSearchVerificationFailure(parent, finalizeCtx, verifyErr)
			if failure != nil {
				return nil, failure
			}
			if interrupted {
				hitVerifyInterrupted = true
				break
			}
		}
		file.verified = true
		verifiedAny = true
		verifiedMatches = append(verifiedMatches, file.rows...)
	}
	if hitVerifyInterrupted {
		outcome.matches = verifiedMatches
		outcome.verified = verifiedAny
		outcome.coverage = "partial"
		outcome.partialReason = "deadline_exceeded"
		return outcome, nil
	}
	if scanInterrupted {
		outcome.matches = verifiedMatches
		outcome.verified = verifiedAny
		outcome.coverage = "partial"
		outcome.partialReason = "deadline_exceeded"
		return outcome, nil
	}
	if limitReached {
		outcome.matches = verifiedMatches
		outcome.verified = verifiedAny
		outcome.coverage = "limit_reached"
		return outcome, nil
	}

	nonHitInterrupted := false
	for i := range scannedFiles {
		file := &scannedFiles[i]
		if len(file.rows) > 0 {
			continue
		}
		verifyErr := s.verifyScannedTextFile(parent, finalizeCtx, root, file, scratch)
		if verifyErr != nil {
			interrupted, failure := sourceSearchVerificationFailure(parent, finalizeCtx, verifyErr)
			if failure != nil {
				return nil, failure
			}
			if interrupted {
				nonHitInterrupted = true
				break
			}
		}
		file.verified = true
		verifiedAny = true
	}
	outcome.matches = verifiedMatches
	outcome.verified = verifiedAny
	if nonHitInterrupted {
		outcome.coverage = "partial"
		outcome.partialReason = "deadline_exceeded"
		return outcome, nil
	}
	if oversizeSkipped {
		outcome.coverage = "partial"
		outcome.partialReason = "oversized_file"
		return outcome, nil
	}
	switch {
	case len(inv.files) == 0:
		if domain.target != "" && domain.idx.SourceSearchPolicyExcludes(view.viewRoot, domain.target, patterns) {
			outcome.coverage = "excluded_by_policy"
		} else {
			outcome.coverage = "no_eligible_files"
		}
	case scannedText == 0:
		outcome.coverage = "no_eligible_files"
	default:
		outcome.coverage = "complete"
	}
	return outcome, nil
}

func (s *Server) verifyScannedTextFile(parent, finalizeCtx context.Context, root *sourceSearchRoot, file *sourceTextScannedFile, scratch []byte) error {
	if err := parent.Err(); err != nil {
		return err
	}
	if err := finalizeCtx.Err(); err != nil {
		return err
	}
	if file.overlay {
		if err := runSourceSearchHook(finalizeCtx, sourceSearchStageBeforeVerifyRead, file.path); err != nil {
			return err
		}
		return finalizeCtx.Err()
	}
	return root.verify(finalizeCtx, file.path, file.proof, scratch)
}

// Shared by the automatic source lane and canonical pending-file merge. Keep
// the byte decoder, binary guard, redaction and line semantics identical.
func (s *Server) scanSourceSearchText(ctx context.Context, idx *indexer.Indexer, abs, path string, raw []byte, query string, expression *regexp.Regexp, limit int, usage *sourceTextUsage) ([]enrichedTextMatch, error) {
	if len(raw) > 64<<20 {
		usage.partial = true
		return nil, nil
	}
	return s.scanDecodedSourceText(ctx, abs, path, idx.DecodeSourceSearchText(abs, raw), query, expression, limit, usage)
}

// The committed-tree scan shares the decoded-byte guards and redaction with the source lane.
func (s *Server) scanDecodedSourceText(ctx context.Context, abs, path string, source []byte, query string, expression *regexp.Regexp, limit int, usage *sourceTextUsage) ([]enrichedTextMatch, error) {
	if len(source) > 64<<20 {
		usage.partial = true
		return nil, nil
	}
	if !usage.beginScan(source) {
		return nil, nil
	}
	if len(source) == 0 {
		return nil, nil
	}
	return s.scanDecodedSourceLines(ctx, abs, path, source, query, expression, limit)
}

func (s *Server) scanDecodedSourceLines(ctx context.Context, abs, path string, source []byte, query string, expression *regexp.Regexp, limit int) ([]enrichedTextMatch, error) {
	// A literal the file does not hold cannot match, so skip redaction and line splitting.
	if expression == nil && !bytes.Contains(source, []byte(query)) {
		return nil, nil
	}
	body, redaction := s.prepareSourceSearchText(abs, path, source, expression)
	return scanSourceLines(ctx, path, body, redaction, query, expression, limit)
}

// prepareSourceSearchText is the one redaction preparation used by the live
// checkout lane and canonical pending-file lane. Regex searches match the
// whole-file-redacted text, as main did, so a sanitized line can still answer
// a pattern that reads it and cannot confirm a withheld value. Literal
// searches scan raw bytes with the per-line redaction map so placeholder-only
// and withheld-value probes stay unsupported.
func (s *Server) prepareSourceSearchText(abs, path string, source []byte, expression *regexp.Regexp) (string, fileRedaction) {
	if len(source) == 0 {
		return "", fileRedaction{}
	}
	body := string(source)
	lang := s.detectLanguageForContent(abs, source[:min(512, len(source))])
	red, _ := s.maybeRedactConfigLeaf(lang, path, false, body)
	if expression != nil {
		return red, fileRedaction{}
	}
	return body, compareFileRedaction(body, red)
}

func scanSourceLines(ctx context.Context, path, content string, redaction fileRedaction, query string, expression *regexp.Regexp, limit int) ([]enrichedTextMatch, error) {
	matches, _, err := scanSourceLinesStreaming(ctx, path, content, redaction, query, expression, limit)
	return matches, err
}

// scanSourceLinesStreaming scans physical lines without materializing a
// per-file []string split. Retained match text is cloned so the file buffer is
// not kept alive by returned rows. A reached limit reports true so the caller
// knows the file supplied the page and counts as searched.
func scanSourceLinesStreaming(ctx context.Context, path, content string, redaction fileRedaction, query string, expression *regexp.Regexp, limit int) ([]enrichedTextMatch, bool, error) {
	if limit <= 0 || redaction.all {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if expression == nil && query != "" && len(redaction.lines) == 0 && !strings.Contains(content, query) {
		return nil, false, nil
	}
	matches := make([]enrichedTextMatch, 0)
	line := 0
	start := 0
	for start < len(content) {
		if line%256 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		next := strings.IndexByte(content[start:], '\n')
		end := len(content)
		hasNewline := next >= 0
		if hasNewline {
			end = start + next
		}
		text := content[start:end]
		if len(text) > 0 && text[len(text)-1] == '\r' {
			text = text[:len(text)-1]
		}
		line++
		safeText := text
		var found bool
		if redLine, ok := redaction.lines[line]; ok {
			safeText = redLine
			found = redactedLineSupportsQuery(safeText, query, expression != nil, strings.Contains)
		} else if expression != nil {
			found = expression.MatchString(text)
		} else {
			found = strings.Contains(text, query)
		}
		if found {
			matches = append(matches, enrichedTextMatch{Path: path, Line: line, Text: strings.Clone(safeText)})
			if len(matches) >= limit {
				return matches, true, nil
			}
		}
		if !hasNewline {
			break
		}
		start = end + 1
	}
	return matches, false, nil
}
