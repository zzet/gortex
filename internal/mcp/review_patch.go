package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graphpath"
)

func (s *Server) handleReviewPatch(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	filters, err := parsePatchFilters(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	capture, err := s.reviewPatchSource(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	includeSymbols := req.GetBool("include_symbols", false)
	mapSymbols := includeSymbols || len(filters.Symbols) > 0
	var symbols patchSymbolScope
	if mapSymbols {
		symbols = s.resolvePatchSymbols(ctx, capture.prefix, filters.Symbols)
		if err := ctx.Err(); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}
	stream, err := filters.selectPatch(capture, symbols)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	stream.includeSymbols = includeSymbols
	root := capture.root
	if capture.scope == "pasted" {
		root = ""
	}
	stream.redact = func(files []*analysis.UnifiedFileDiff) { s.redactPatch(ctx, root, files) }
	stream.redacted = make(map[*analysis.UnifiedFileDiff]bool)
	if mapSymbols {
		if err := s.mapPatchSymbols(ctx, capture, &stream, symbols); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if len(filters.Symbols) > 0 {
			if len(stream.graph.Reasons) > 0 {
				return patchSymbolRefusal(req, filters, stream.graph.Reasons), nil
			}
			stream.selectSymbols(filters.Symbols)
		}
	}
	start, err := stream.resume(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if err := ctx.Err(); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	asGCX, asTOON := s.isGCX(ctx, req), s.isTOON(ctx, req)
	budget := effectiveBudget(req)
	if budget > 0 {
		budget = max(1, budget-routedViewJSONReserve(ctx, asTOON))
	}
	body, err := stream.render(start, budget, func(page patchPage) ([]byte, error) {
		return encodePatch(page, asGCX, asTOON)
	})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(body)), nil
}

type patchFilters struct {
	Paths, ExcludePaths, HunkIDs []string
	Symbols                      []string `json:"Symbols,omitempty"`
}

// Treat selectors as sets. Never silently discard a malformed selector: in
// particular, dropping an exclusion would widen the returned patch. Each
// selector is read by its literal name so the argument lint can check it
// against the tool's schema.
func parsePatchFilters(req mcp.CallToolRequest) (patchFilters, error) {
	var filters patchFilters
	var err error
	if filters.Paths, err = parsePatchSelector(req, "paths"); err != nil {
		return filters, err
	}
	if filters.ExcludePaths, err = parsePatchSelector(req, "exclude_paths"); err != nil {
		return filters, err
	}
	if filters.HunkIDs, err = parsePatchSelector(req, "hunk_ids"); err != nil {
		return filters, err
	}
	if filters.Symbols, err = parsePatchSelector(req, "symbols"); err != nil {
		return filters, err
	}
	if requestHasArg(req, "symbols") && len(filters.Symbols) == 0 {
		return filters, errors.New("source.symbols requires at least one exact symbol ID; omit it for path-only selection")
	}
	return filters, nil
}

// parsePatchSelector returns the sorted, deduplicated strings of the array
// argument name, or nil when it is absent or empty. Only path selectors
// contain repository-relative glob patterns.
func parsePatchSelector(req mcp.CallToolRequest, name string) ([]string, error) {
	raw, ok := req.GetArguments()[name]
	if !ok {
		return nil, nil
	}
	// Bound both typed requests and JSON arrays before copying or sorting,
	// including repetitions of the same symbol ID.
	checkSize := func(n int) error {
		if n > 64 {
			switch name {
			case "symbols":
				return errors.New("source.symbols accepts at most 64 IDs")
			case "paths", "exclude_paths":
				return fmt.Errorf("%s accepts at most 64 patterns", name)
			}
		}
		return nil
	}
	var values []string
	switch v := raw.(type) {
	case []string:
		if err := checkSize(len(v)); err != nil {
			return nil, err
		}
		values = slices.Clone(v)
	case []any:
		if err := checkSize(len(v)); err != nil {
			return nil, err
		}
		values = make([]string, 0, len(v))
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s must contain strings", name)
			}
			values = append(values, str)
		}
	default:
		return nil, fmt.Errorf("%s must be an array of strings", name)
	}
	if name == "paths" || name == "exclude_paths" {
		for _, pattern := range values {
			if len(pattern) > graphpath.MaxGlobBytes || strings.Count(pattern, "/") >= graphpath.MaxGlobSegments || !fs.ValidPath(pattern) || pattern == "." || strings.ContainsAny(pattern, "\\\x00") || (len(pattern) > 1 && pattern[1] == ':') {
				return nil, fmt.Errorf("%s requires safe repository-relative path patterns", name)
			}
			if _, err := path.Match(pattern, ""); err != nil {
				return nil, fmt.Errorf("invalid %s pattern: %w", name, err)
			}
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	slices.Sort(values)
	return slices.Compact(values), nil
}

type patchGlobs []graphpath.Glob

func newPatchGlobs(patterns []string) patchGlobs {
	globs := make(patchGlobs, len(patterns))
	for i, p := range patterns {
		globs[i] = graphpath.CompileGlob(p)
	}
	return globs
}

func (globs patchGlobs) matches(name string) bool {
	if name == "" {
		return false
	}
	for _, g := range globs {
		if g.Match(name) {
			return true
		}
	}
	return false
}

// Headers are stream items too: a file may have no hunks, or its metadata
// alone may exceed the page budget. Indexes refer to the unfiltered input.
type patchItem struct {
	file    *analysis.UnifiedFileDiff
	index   int
	hunk    *analysis.UnifiedHunk
	id      string
	symbols []string
}

// text returns the diff text of item i with secret values withheld. Symbols
// are matched on the original lines before. Files are redacted when a page
// comes to them, with those that follow, so a page does not pay for the
// whole patch.
func (s patchStream) text(i int) string {
	item := s.items[i]
	if s.redact != nil && item.hunk != nil && !s.redacted[item.file] {
		var files []*analysis.UnifiedFileDiff
		for _, next := range s.items[i:] {
			if next.hunk == nil || s.redacted[next.file] {
				continue
			}
			if len(files) == max(32, len(s.redacted)) {
				break
			}
			s.redacted[next.file] = true
			files = append(files, next.file)
		}
		s.redact(files)
	}
	if item.hunk != nil {
		return item.hunk.RawDiff
	}
	return item.file.RawHeader
}

type patchStream struct {
	id, scope                 string
	fingerprint               [32]byte
	items                     []patchItem
	files, hunks, unavailable int
	graph                     patchGraph
	includeSymbols            bool
	omitSymbols               bool
	redact                    func([]*analysis.UnifiedFileDiff)
	redacted                  map[*analysis.UnifiedFileDiff]bool
}

func (filters patchFilters) selectPatch(capture patchCapture, symbols patchSymbolScope) (patchStream, error) {
	include, exclude := newPatchGlobs(filters.Paths), newPatchGlobs(filters.ExcludePaths)
	matches := func(old, new string) bool {
		if !symbols.contains(old) && !symbols.contains(new) {
			return false
		}
		match := func(globs patchGlobs) bool {
			return globs.matches(new) || old != new && globs.matches(old)
		}
		return (len(include) == 0 || match(include)) && !match(exclude)
	}
	var wantSpans func(string, string) bool
	if symbols.reader != nil {
		wantSpans = matches
	}
	files, err := analysis.ParseReviewPatch(capture.text, wantSpans)
	if err != nil {
		return patchStream{}, err
	}
	id := capture.id
	query, _ := json.Marshal([]any{id, filters})
	stream := patchStream{id: id, scope: capture.scope, fingerprint: sha256.Sum256(query)}
	wanted := setOfStrings(filters.HunkIDs)
	for i := range files {
		file := &files[i]
		selected := matches(file.OldPath, file.NewPath)
		if !selected && len(wanted) == 0 {
			continue
		}
		begin := len(stream.items)
		if selected {
			stream.items = append(stream.items, patchItem{file: file, index: i})
		}
		for j := range file.Hunks {
			digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", id, i, j)))
			hid := fmt.Sprintf("h_%x", digest[:12])
			if len(filters.HunkIDs) > 0 {
				if !wanted[hid] {
					continue
				}
				delete(wanted, hid)
			}
			if selected {
				stream.items = append(stream.items, patchItem{file: file, index: i, hunk: &file.Hunks[j], id: hid})
				stream.hunks++
			}
		}
		if selected {
			if len(filters.HunkIDs) > 0 && len(stream.items) == begin+1 {
				stream.items = stream.items[:begin]
			} else {
				stream.files++
				if file.Malformed {
					stream.unavailable++
				}
			}
		}
	}
	if len(wanted) > 0 {
		return stream, errors.New("unknown or stale hunk_ids; request the patch again without hunk_ids")
	}
	return stream, nil
}

type patchPosition struct{ item, offset int }

func (s patchStream) cursor(pos patchPosition) string {
	if pos.item == len(s.items) {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("patch2:%x:%d:%d", s.fingerprint, pos.item, pos.offset)))
	return encodeResumeCursor(pos.item, fmt.Sprintf("patch2:%d:%x", pos.offset, sum[:12]))
}

func (s patchStream) resume(req mcp.CallToolRequest) (patchPosition, error) {
	raw, present := req.GetArguments()["cursor"]
	if !present {
		return patchPosition{}, nil
	}
	token, _ := raw.(string)
	i, tag := decodeTaggedCursor(token)
	_, rest, _ := strings.Cut(tag, ":")
	offset, _, _ := strings.Cut(rest, ":")
	n, err := strconv.Atoi(offset)
	pos := patchPosition{i, n}
	// Canonical round trip also rejects the shared decoder's malformed-token
	// fallback, extra fields, and changes to either coordinate.
	if err != nil || i >= len(s.items) || n < 0 || (n > 0 && (n >= len(s.text(i)) || !utf8.RuneStart(s.text(i)[n]))) || s.cursor(pos) != token {
		return patchPosition{}, errors.New("invalid or stale patch cursor; restart without cursor")
	}
	return pos, nil
}
