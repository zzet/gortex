package mcp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/config"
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
	if idx == nil {
		return viewTextUnavailable(view, "no scoped indexer is available for the committed tree"), nil
	}
	tree, err := files.open(ctx)
	if err != nil {
		return mcp.NewToolResultError("search_text: " + err.Error()), nil
	}
	// End the scan before the tool deadline: a reply after that deadline is discarded, with the matches found so far.
	if deadline, ok := ctx.Deadline(); ok {
		scanDeadline, _ := sourceSearchPhaseDeadlines(deadline, time.Now())
		scanCtx, cancel := context.WithDeadline(ctx, scanDeadline)
		defer cancel()
		ctx = scanCtx
	}
	// Every file of the tree carries the repository's scope, so one check answers for all of them.
	owner := &graph.Node{RepoPrefix: files.repoPrefix, WorkspaceID: idx.WorkspaceID(), ProjectID: idx.ProjectID()}
	session, bound := s.sessionScopeOptions(ctx)
	inScope := queryOptionsForResolvedScope(resolved).ScopeAllows(owner) && (!bound || session.ScopeAllows(owner))
	// Admit files under the same configuration the ref view's own build reads.
	var cfg *config.IndexConfig
	if s.configManager != nil {
		cfg = &s.configManager.GetRepoConfig(files.repoPrefix).Index
	}
	admitPath, admitContent := idx.TreeSearchAdmission(cfg)
	shared, perRepo := splitPathFilterForRepos(normalizePathPrefixesWith(paths, filepath.ToSlash), repos)
	prefixes := slices.Concat(shared, perRepo[files.repoPrefix])
	// A different repo's qualified filters select no paths here. An empty remainder selects this entire repo.
	filtered := (len(prefixes) > 0 || len(perRepo) > 0) && !slices.Contains(prefixes, "")
	var partialReason string
	matches := make([]enrichedTextMatch, 0)
	incompleteRead := func(rel string, err error) error {
		if errors.Is(err, source.ErrObjectMissing) {
			files.withdraw()
			err = graphview.WrapViewError(graphview.CodeSourceObjectMissing, fmt.Sprintf("%s is gone from the local object store", files.uri(rel)), err)
		}
		return fmt.Errorf("search_text: committed scan incomplete: %w", err)
	}
	// The walk is in path order, so a bounded answer repeats.
	scan := func(entry source.FileMeta) error {
		rel := entry.Path
		if filtered && !pathMatchesAnyPrefix(rel, prefixes) {
			return nil
		}
		admitted, probeBytes := admitPath(rel, entry.Size)
		if !admitted {
			return nil
		}
		if err := runSourceSearchHook(ctx, sourceSearchStageBeforeScanFile, rel); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A read the content gate rejects still spends the file and byte bounds.
		maxBytes, err := usage.nextReadLimit()
		if err != nil {
			partialReason = "byte_limit"
			if usage.files >= sourceSearchMaxFiles {
				partialReason = "file_limit"
			}
			return fs.SkipAll
		}
		var probe func([]byte) bool
		if probeBytes > 0 {
			probe = func(prefix []byte) bool { return admitContent(rel, prefix) }
		}
		data, _, err := tree.ReadRegularFileWithProbe(ctx, rel, maxBytes, probeBytes, probe)
		if err != nil {
			if errors.Is(err, source.ErrPrefixRejected) {
				usage.files++
				usage.bytes += probeBytes
				return nil
			}
			if errors.Is(err, source.ErrRegularFileTooLarge) {
				partialReason = "oversized_file"
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return incompleteRead(rel, err)
		}
		usage.files++
		usage.bytes += int64(len(data))
		if !admitContent(rel, data) {
			return nil
		}
		// UTF-16 can expand beyond either the per-file ceiling or the remaining scan budget.
		decoded := idx.DecodeSourceSearchText(rel, data)
		if int64(len(decoded)) > maxBytes {
			partialReason = "oversized_file"
			return nil
		}
		usage.bytes += int64(max(0, len(decoded)-len(data)))
		hits, err := s.scanDecodedSourceText(ctx, rel, files.graphPath(rel), decoded, query, nil, limit-len(matches), &usage)
		if err != nil {
			return err
		}
		matches = append(matches, hits...)
		if len(matches) >= limit {
			return fs.SkipAll
		}
		return nil
	}
	if inScope {
		err = tree.WalkRegularFiles(ctx, scan)
	}
	// A deadline or cancellation keeps the matches found so far.
	interrupted := ctx.Err() != nil
	if err != nil && !interrupted && !errors.Is(err, fs.SkipAll) {
		if errors.Is(err, source.ErrObjectMissing) && graphview.CodeOf(err) == "" {
			err = incompleteRead("", err)
		}
		return mcp.NewToolResultError(err.Error()), nil
	}
	outcome := sourceTextOutcome{verified: true, scanned: usage.scanned, coverage: "complete"}
	switch {
	case interrupted:
		outcome.coverage, outcome.partialReason = "partial", "deadline_exceeded"
		if errors.Is(ctx.Err(), context.Canceled) {
			outcome.partialReason = "cancelled"
		}
	case partialReason != "":
		outcome.coverage, outcome.partialReason = "partial", partialReason
	case len(matches) >= limit:
		outcome.coverage = "limit_reached"
	}
	evidence := outcome.evidence()
	evidence["tree"] = files.treeOID
	resp := map[string]any{
		"query": query, "matches": matches, "count": len(matches), "symbols_enriched": false, "incomplete": outcome.coverage != "complete",
		"source_evidence": evidence,
	}
	switch {
	case interrupted:
		resp["count_is_exact"] = false
		resp["truncation_note"] = "committed scan was cancelled or reached its deadline; narrow the path"
	case partialReason != "":
		resp["count_is_exact"] = false
		resp["truncation_note"] = "committed scan reached its file or byte bound; narrow the path"
	case len(matches) >= limit:
		stampLimitTruncation(resp, requestedLimit, limit, searchTextTruncationNote)
	}
	return s.respondSearchText(context.WithoutCancel(ctx), req, resp, matches, resolved)
}
