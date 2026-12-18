package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
)

// Read only blobs from the selected tree because no working copy holds this ref.
func (s *Server) searchRefLiteral(ctx context.Context, req mcp.CallToolRequest, view *requestView, query string, limit, requestedLimit int, resolved ResolvedScope, paths []string, usage sourceTextUsage) (*mcp.CallToolResult, error) {
	if err := view.completeness().Evaluate([]graphview.CapabilityID{graphview.CapSyntaxGraph, graphview.CapSourceSnapshot}, nil); err != nil {
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	files := view.files
	idx := s.indexer
	repos := []string{files.repoPrefix}
	if s.multiIndexer != nil {
		idx = s.multiIndexer.GetIndexer(files.repoPrefix)
		repos = s.multiIndexer.RepoPrefixes()
	}
	if idx == nil || view.reader == nil {
		return viewTextUnavailable(view, "no scoped reader or indexer is available for the committed tree"), nil
	}
	tree, err := files.open(ctx)
	if err != nil {
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	session, bound := s.sessionScopeOptions(ctx)
	scope := queryOptionsForResolvedScope(resolved)
	shared, perRepo := splitPathFilterForRepos(normalizePathPrefixesWith(paths, filepath.ToSlash), repos)
	prefixes := append(shared, perRepo[files.repoPrefix]...)
	// A different repo's qualified filters select no paths here. An empty remainder selects this entire repo.
	filtered := (len(prefixes) > 0 || len(perRepo) > 0) && !slices.Contains(prefixes, "")
	var bounded bool
	matches := make([]enrichedTextMatch, 0)
	// The graph yields nodes in map order; scan by path so a bounded answer repeats.
	fileNodes := slices.SortedFunc(view.reader.NodesByKind(graph.KindFile), func(a, b *graph.Node) int {
		return strings.Compare(a.FilePath, b.FilePath)
	})
	for _, n := range fileNodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if n == nil || n.RepoPrefix != files.repoPrefix || (bound && !session.ScopeAllows(n)) || !scope.ScopeAllows(n) {
			continue
		}
		// The graph keeps metadata-only nodes for files outside the index's admission limits.
		if n.Meta["skipped_due_to_size"] == true || n.Meta["skipped_due_to_content"] == true {
			continue
		}
		rel := strings.TrimPrefix(filepath.ToSlash(n.FilePath), files.repoPrefix+"/")
		if filtered && !pathMatchesAnyPrefix(rel, prefixes) {
			continue
		}
		maxBytes, err := usage.nextReadLimit()
		if err != nil {
			bounded = true
			break
		}
		data, meta, err := tree.ReadRegularFile(ctx, rel, maxBytes)
		if err != nil {
			if meta.Symlink && errors.Is(err, source.ErrNotRegularFile) {
				continue
			}
			if errors.Is(err, source.ErrRegularFileTooLarge) {
				bounded = true
				break
			}
			if errors.Is(err, source.ErrObjectMissing) {
				files.withdraw()
				err = graphview.WrapViewError(graphview.CodeSourceObjectMissing, fmt.Sprintf("%s is gone from the local object store", files.uri(rel)), err)
			}
			return mcp.NewToolResultError("search_text: committed scan incomplete: " + err.Error()), nil
		}
		// UTF-16 can expand beyond either the per-file ceiling or the remaining scan budget.
		decoded := idx.DecodeSourceSearchText(rel, data)
		if int64(len(decoded)) > maxBytes {
			bounded = true
			break
		}
		usage.files++
		usage.bytes += int64(max(len(data), len(decoded)))
		hits, err := s.scanDecodedSourceText(ctx, rel, n.FilePath, decoded, query, nil, limit-len(matches), &usage)
		if err != nil {
			return nil, err
		}
		matches = append(matches, hits...)
		if len(matches) >= limit {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	incomplete := bounded || len(matches) >= limit
	resp := map[string]any{
		"query": query, "matches": matches, "count": len(matches), "symbols_enriched": false, "incomplete": incomplete,
		"source_evidence": map[string]any{"verified": true, "files_scanned": usage.files, "corpus_complete": !incomplete, "tree": files.treeOID},
	}
	if bounded {
		resp["count_is_exact"] = false
		resp["truncation_note"] = "committed scan reached its file or byte bound; narrow the path"
	} else if len(matches) >= limit {
		stampLimitTruncation(resp, requestedLimit, limit, searchTextTruncationNote)
	}
	return s.respondSearchText(ctx, req, resp, matches, resolved)
}
