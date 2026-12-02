package mcp

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/secretredact"
)

type scopedFileGrant struct {
	config.FileGrant
	node graph.Node
	idx  *indexer.Indexer
}

func (s *Server) fileGrants(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, exact string) iter.Seq[scopedFileGrant] {
	return func(yield func(scopedFileGrant) bool) {
		if s.configManager == nil {
			return
		}
		if view := requestViewFromContext(ctx); view != nil && (viewReadsCommittedTree(view) || view.rider == nil || !view.selectedAutomatically || !view.rider.Exact) {
			return
		}
		entries := s.configManager.Global().GrantedFileRepos()
		if len(entries) == 0 {
			return
		}
		if exact != "" {
			var err error
			scope, err = s.resolveScopeForRequest(ctx, req, IntentLocate)
			if err != nil {
				return
			}
		}
		var scopePaths []string
		if name := req.GetString("scope", ""); name != "" {
			saved, ok := s.lookupScope(name)
			if !ok {
				return
			}
			scopePaths = saved.Paths
		}
		allowed, bound := s.sessionWorkspaceRepoSet(ctx)
		if s.multiIndexer != nil && !bound {
			return
		}
		session, sessionBound := s.sessionScopeOptions(ctx)
		for _, entry := range entries {
			prefix := config.ResolvePrefix(entry)
			if bound && !allowed[prefix] {
				continue
			}
			idx := s.indexer
			if s.multiIndexer != nil {
				idx = s.multiIndexer.GetIndexer(prefix)
			}
			if idx == nil || !pathkey.SamePathIdentity(entry.Path, idx.RootPath()) {
				continue
			}
			node := graph.Node{Kind: graph.KindFile, RepoPrefix: prefix, WorkspaceID: idx.WorkspaceID(), ProjectID: idx.ProjectID()}
			if (sessionBound && !session.ScopeAllows(&node)) || !resolvedScopeAllowsNode(scope, &node) {
				continue
			}
			for _, grant := range entry.FileGrants {
				if ctx.Err() != nil {
					return
				}
				if exact != "" && exact != grant.Path {
					continue
				}
				if len(scopePaths) > 0 && !pathMatchesAnyPrefix(filepath.ToSlash(grant.Path), scopePaths) {
					continue
				}
				current, err := config.InspectFileGrant(grant.Path)
				if err != nil || current != grant {
					continue
				}
				node.FilePath = filepath.ToSlash(grant.Path)
				node.Name = filepath.Base(grant.Path)
				node.ID = prefix + "::granted-file::" + node.FilePath
				if !yield(scopedFileGrant{grant, node, idx}) {
					return
				}
			}
		}
	}
}

func (s *Server) fileGrant(ctx context.Context, req mcp.CallToolRequest, path string) (scopedFileGrant, bool) {
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return scopedFileGrant{}, false
	}
	for grant := range s.fileGrants(ctx, req, ResolvedScope{}, path) {
		return grant, true
	}
	return scopedFileGrant{}, false
}

func (g scopedFileGrant) read(maxBytes int64) ([]byte, physicalReadEvidence, error) {
	f, err := openPhysicalEvidenceFile(g.Target)
	if err != nil {
		return nil, physicalReadEvidence{}, err
	}
	defer f.Close()
	if id := gitstate.OpenFileIdentity(f); id == "" || id != g.Identity {
		return nil, physicalReadEvidence{}, errPhysicalFileMoved
	}
	raw, evidence, info, err := readPhysicalEvidenceDescriptor(f, nil, maxBytes, nil)
	if err != nil {
		return nil, physicalReadEvidence{}, err
	}
	target, err := pathguard.EvalLinks(g.Path)
	if err != nil || target != g.Target {
		return nil, physicalReadEvidence{}, errPhysicalFileMoved
	}
	current, err := os.Stat(target)
	if err != nil || !samePhysicalFileVersion(info, current) {
		return nil, physicalReadEvidence{}, errPhysicalFileMoved
	}
	evidence.resolvedPath = target
	linkInfo, err := os.Lstat(g.Path)
	if err != nil {
		return nil, physicalReadEvidence{}, err
	}
	evidence.symlinkResolved = linkInfo.Mode()&os.ModeSymlink != 0
	return raw, evidence, nil
}

func (g scopedFileGrant) redact(s *Server, source []byte, allowSecrets bool) (string, bool) {
	body := string(source)
	if allowSecrets {
		return body, false
	}
	head := source[:min(512, len(source))]
	apply := func(path string) (string, bool) {
		language := s.detectLanguageForContent(path, head)
		red, changed := s.maybeRedactConfigLeaf(language, path, false, body)
		return red, changed && isConfigLeafContent(language, path, body)
	}
	original, originalConfig := apply(g.Path)
	if g.Target == g.Path {
		return original, originalConfig
	}
	target, targetConfig := apply(g.Target)
	gateDigest := originalConfig || targetConfig
	switch {
	case original == body:
		return target, gateDigest
	case target == body || target == original:
		return original, gateDigest
	}
	// Both names require masking: withhold a whole line when the rules change different parts of it.
	rawLines := strings.Split(body, "\n")
	originalLines := strings.Split(original, "\n")
	targetLines := strings.Split(target, "\n")
	if len(originalLines) != len(rawLines) || len(targetLines) != len(rawLines) {
		return secretredact.Placeholder, gateDigest
	}
	for i := range rawLines {
		switch {
		case originalLines[i] == rawLines[i]:
			originalLines[i] = targetLines[i]
		case targetLines[i] != rawLines[i] && originalLines[i] != targetLines[i]:
			originalLines[i] = secretredact.Placeholder
		}
	}
	return strings.Join(originalLines, "\n"), gateDigest
}

// Keep grant nodes out of the index so revocation takes effect on reload.
func (s *Server) grantFileNodes(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, indexed iter.Seq[*graph.Node]) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		for node := range indexed {
			if !yield(node) {
				return
			}
		}
		for grant := range s.fileGrants(ctx, req, scope, "") {
			if !yield(&grant.node) {
				return
			}
		}
	}
}

func (s *Server) grantTextMatches(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, pathFilter []string, query string, useRegexp bool, limit int) ([]enrichedTextMatch, int, error) {
	var matches []enrichedTextMatch
	scanned := 0
	var expression *regexp.Regexp
	for grant := range s.fileGrants(ctx, req, scope, "") {
		if limit <= len(matches) {
			break
		}
		if len(pathFilter) > 0 && !pathMatchesAnyPrefix(grant.node.FilePath, pathFilter) {
			continue
		}
		if useRegexp && expression == nil {
			var err error
			expression, err = regexp.Compile(query)
			if err != nil {
				return nil, scanned, err
			}
		}
		raw, _, err := grant.read(64 << 20)
		if err != nil {
			if errors.Is(err, errPhysicalFileMoved) || errors.Is(err, os.ErrNotExist) || errors.Is(err, indexer.ErrSourceSearchBudget) {
				continue
			}
			return nil, scanned, err
		}
		scanned++
		raw, _ = decodedSourceForRead(raw)
		source := grant.idx.DecodeSourceSearchText(grant.Path, raw)
		if len(source) == 0 || len(source) > 64<<20 || trigram.IsBinary(source) {
			continue
		}
		red, _ := grant.redact(s, source, false)
		body := string(source)
		rows, err := scanSourceLines(ctx, grant.node.FilePath, body, compareFileRedaction(body, red), query, expression, limit-len(matches))
		if err != nil {
			return nil, scanned, err
		}
		matches = append(matches, rows...)
	}
	return matches, scanned, ctx.Err()
}
