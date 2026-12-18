package mcp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/indexer"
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

func (s *Server) handleSourceSearchText(ctx context.Context, req mcp.CallToolRequest, view *requestView, query string, useRegexp bool, limit, requestedLimit int, resolved ResolvedScope, pathFilter []string) (*mcp.CallToolResult, error) {
	var expression *regexp.Regexp
	if useRegexp {
		var err error
		expression, err = regexp.Compile(query)
		if err != nil {
			return mcp.NewToolResultError("search_text: invalid regexp: " + err.Error()), nil
		}
	}
	corpus, err := s.sourceSearchSnapshot(ctx, view, pathFilter, resolved)
	if err != nil {
		if errors.Is(err, indexer.ErrSourceSearchBudget) {
			return s.fallbackSourceSearch(ctx, req, view, func(fbCtx context.Context, fbReq mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if fbView := requestViewFromContext(fbCtx); fbView != nil && view != nil && view.requestedSelector.Kind != "" {
					fbView.requestedSelector = view.requestedSelector
				}
				return s.handleSearchText(fbCtx, fbReq)
			})
		}
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	matches := make([]enrichedTextMatch, 0)
	idx := s.sourceSearchIndexer(view)
	usage := sourceTextUsage{files: len(corpus.files), bytes: corpus.bytes}
	for _, file := range corpus.files {
		if len(matches) >= limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		current, err := s.scanSourceSearchText(ctx, idx, file.abs, sourceSearchGraphPath(view, file.path), file.content, query, expression, limit-len(matches), &usage)
		if err != nil {
			return nil, err
		}
		matches = append(matches, current...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	checkoutScanned := usage.scanned
	incomplete := ""
	if len(matches) >= limit {
		incomplete = "limit_reached"
	} else if usage.partial {
		incomplete = "partial"
	}
	grantMatches, err := s.grantTextMatches(ctx, req, resolved, pathFilter, query, useRegexp, limit-len(matches), &usage)
	if err != nil {
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	matches = append(matches, grantMatches...)
	if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if view.freshness != nil {
		view.freshness.fresh = true
	}
	resp := map[string]any{
		"query": query, "matches": matches, "count": len(matches), "symbols_enriched": false,
		"source_evidence": corpus.evidence(checkoutScanned, incomplete),
	}
	// Each grant is verified on its own, so the checkout snapshot claim does not cover grant matches.
	if usage.files > len(corpus.files) {
		resp["grant_evidence"] = map[string]any{"verified_per_file": true, "snapshot": false, "files_scanned": usage.scanned - checkoutScanned}
	}
	if len(matches) >= limit {
		resp["_truncated_by_limit"] = true
		resp["_limit_applied"] = limit
		resp["count_is_exact"] = false
		resp["truncation_note"] = "the scoped source search stopped at limit; narrow path scope or raise limit to see more matches"
		if requestedLimit > limit {
			resp["_limit_requested"] = requestedLimit
		}
	}
	return s.respondSearchText(ctx, req, resp, matches, resolved)
}

// Share decoding, binary exclusion and redaction across source, pending-file and committed scans.
func (s *Server) scanSourceSearchText(ctx context.Context, idx *indexer.Indexer, abs, path string, raw []byte, query string, expression *regexp.Regexp, limit int, usage *sourceTextUsage) ([]enrichedTextMatch, error) {
	if len(raw) > 64<<20 {
		usage.partial = true
		return nil, nil
	}
	return s.scanDecodedSourceText(ctx, abs, path, idx.DecodeSourceSearchText(abs, raw), query, expression, limit, usage)
}

func (s *Server) scanDecodedSourceText(ctx context.Context, abs, path string, source []byte, query string, expression *regexp.Regexp, limit int, usage *sourceTextUsage) ([]enrichedTextMatch, error) {
	if len(source) > 64<<20 {
		usage.partial = true
		return nil, nil
	}
	if !usage.beginScan(source) {
		return nil, nil
	}
	lang := s.detectLanguageForContent(abs, source[:min(512, len(source))])
	body := string(source)
	red := s.redactForRead(lang, path, body)
	return scanSourceLines(ctx, path, body, compareFileRedaction(body, red), query, expression, limit)
}

func scanSourceLines(ctx context.Context, path, content string, redaction fileRedaction, query string, expression *regexp.Regexp, limit int) ([]enrichedTextMatch, error) {
	matches := make([]enrichedTextMatch, 0)
	if redaction.all {
		return matches, nil
	}
	lines := strings.Split(content, "\n")
	if strings.HasSuffix(content, "\n") {
		lines = lines[:len(lines)-1]
	}
	for line, text := range lines {
		if line%256 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		text = strings.TrimSuffix(text, "\r")
		var found bool
		if red, ok := redaction.lines[line+1]; ok {
			text = red
			found = redactedLineSupportsQuery(text, query, expression != nil, strings.Contains)
		} else if expression != nil {
			found = expression.MatchString(text)
		} else {
			found = strings.Contains(text, query)
		}
		if found {
			matches = append(matches, enrichedTextMatch{Path: path, Line: line + 1, Text: text})
			if len(matches) >= limit {
				break
			}
		}
	}
	return matches, nil
}
