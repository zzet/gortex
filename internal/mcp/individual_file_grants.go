package mcp

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/secretredact"
)

type scopedFileGrant struct {
	config.FileGrant
	node    graph.Node
	idx     *indexer.Indexer
	overlay *daemon.OverlayFile
}

// fileGrantDiscoveryInterrupted distinguishes an incomplete grant enumeration
// from an error inspecting a grant that was reached. Unwrap keeps errors.Is
// usable for callers that treat context expiry as the cause.
type fileGrantDiscoveryInterrupted struct {
	err error
}

func (e fileGrantDiscoveryInterrupted) Error() string {
	if e.err == nil {
		return "file grant discovery interrupted"
	}
	return e.err.Error()
}

func (e fileGrantDiscoveryInterrupted) Unwrap() error { return e.err }

func (s *Server) fileGrants(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, exact string, pathFilter []string) iter.Seq2[scopedFileGrant, error] {
	return func(yield func(scopedFileGrant, error) bool) {
		if s.configManager == nil {
			return
		}
		if view := requestViewFromContext(ctx); view != nil && (viewReadsCommittedTree(view) || view.rider == nil || !view.selectedAutomatically || !view.rider.Exact) {
			return
		}
		entries := s.configManager.Global().GrantedFileRepos()
		if err := ctx.Err(); err != nil {
			yield(scopedFileGrant{}, fileGrantDiscoveryInterrupted{err: err})
			return
		}
		if len(entries) == 0 {
			return
		}
		yieldInterrupted := func() bool {
			if err := ctx.Err(); err != nil {
				yield(scopedFileGrant{}, fileGrantDiscoveryInterrupted{err: err})
				return false
			}
			return true
		}
		if exact != "" {
			var err error
			scope, err = s.resolveScopeForRequest(ctx, req, IntentLocate)
			if err != nil {
				return
			}
		}
		var scopePaths graphpath.Filters
		if name := strings.TrimSpace(req.GetString("scope", "")); name != "" {
			saved, ok := s.lookupScope(name)
			if !ok {
				return
			}
			scopePaths = graphpath.CompileFilters(saved.Paths)
		}
		filters := graphpath.CompileFilters(pathFilter)
		allowed, bound := s.sessionWorkspaceRepoSet(ctx)
		if s.multiIndexer != nil && !bound {
			return
		}
		session, sessionBound := s.sessionScopeOptions(ctx)
		seen := make(map[string]bool)
		for _, entry := range entries {
			if !yieldInterrupted() {
				return
			}
			if entry.Path == "" {
				continue
			}
			root, err := filepath.Abs(entry.Path)
			if err != nil {
				continue
			}
			prefix := config.ResolvePrefix(entry)
			idx := s.indexer
			if s.multiIndexer != nil {
				idx, prefix = s.multiIndexer.IndexerForFile(root)
			}
			if idx == nil || (bound && !allowed[prefix]) || !pathkey.SamePathIdentity(pathkey.CanonicalExistingRoot(root), pathkey.CanonicalExistingRoot(idx.RootPath())) {
				continue
			}
			node := graph.Node{Kind: graph.KindFile, RepoPrefix: prefix, WorkspaceID: idx.WorkspaceID(), ProjectID: idx.ProjectID()}
			if (sessionBound && !session.ScopeAllows(&node)) || !resolvedScopeAllowsNode(scope, &node) {
				continue
			}
			for _, grant := range entry.FileGrants {
				if !yieldInterrupted() {
					return
				}
				if exact != "" && exact != grant.Path {
					continue
				}
				if !scopePaths.Match(filepath.ToSlash(grant.Path)) {
					continue
				}
				if seen[grant.Path] {
					continue
				}
				node.FilePath = filepath.ToSlash(grant.Path)
				if !filters.Match(node.FilePath) {
					continue
				}
				valid, err := grant.Current()
				if err != nil {
					if !yield(scopedFileGrant{}, err) {
						return
					}
					continue
				}
				if !valid {
					continue
				}
				var overlay *daemon.OverlayFile
				if root, rel := s.grantTargetRepository(ctx, grant, scope, allowed, bound); root != "" {
					if pathguard.WithinRoot(grant.Path, root) || pathguard.WithinRoot(grant.Path, pathguard.ResolveRoot(root)) {
						continue
					}
					overlay = s.requestOverlayFile(ctx, filepath.Join(root, rel))
					if exact == "" && overlay != nil && overlay.Deleted {
						continue
					}
				}
				seen[grant.Path] = true
				node.Name = filepath.Base(grant.Path)
				node.ID = prefix + "::granted-file::" + node.FilePath
				if !yield(scopedFileGrant{grant, node, idx, overlay}, nil) {
					return
				}
			}
		}
	}
}

// Files already owned by this view must retain their repository path and editor overlay.
func (s *Server) grantTargetRepository(ctx context.Context, grant config.FileGrant, scope ResolvedScope, allowed map[string]bool, bound bool) (string, string) {
	root := requestViewPathRoot(ctx).root
	if root == "" {
		owner := s.pickIndexerForPathForCtx(ctx, grant.Target)
		if owner == nil || (bound && !allowed[owner.RepoPrefix()]) {
			return "", ""
		}
		node := graph.Node{RepoPrefix: owner.RepoPrefix(), ProjectID: owner.ProjectID(), WorkspaceID: owner.WorkspaceID()}
		if !resolvedScopeAllowsNode(scope, &node) {
			return "", ""
		}
		root = owner.RootPath()
	}
	rel, ok := relativeWithinRoot(root, grant.Target)
	if !ok {
		return "", ""
	}
	return root, rel
}

func (s *Server) fileGrant(ctx context.Context, req mcp.CallToolRequest, path string) (scopedFileGrant, bool) {
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return scopedFileGrant{}, false
	}
	for grant, err := range s.fileGrants(ctx, req, ResolvedScope{}, path, nil) {
		if err == nil {
			return grant, true
		}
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

func (g scopedFileGrant) currentContent(disk []byte) ([]byte, error) {
	if g.overlay == nil {
		return disk, nil
	}
	if g.overlay.Deleted {
		return nil, errors.New("file is deleted in the current editor buffer")
	}
	if expected := normalizeExpectedSHA(g.overlay.BaseSHA); expected != "" && gitBlobSHA(disk) != expected {
		return nil, errors.New("overlay drift: current disk bytes differ from the editor buffer base")
	}
	return []byte(g.overlay.Content), nil
}

func (g scopedFileGrant) revokedAfterReadError(err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if !errors.Is(err, errPhysicalFileMoved) {
		return false
	}
	valid, inspectErr := g.Current()
	return inspectErr == nil && !valid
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
func (s *Server) grantFileNodes(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, indexed iter.Seq[*graph.Node]) iter.Seq2[*graph.Node, bool] {
	return func(yield func(*graph.Node, bool) bool) {
		for node := range indexed {
			if !yield(node, false) {
				return
			}
		}
		for grant, err := range s.fileGrants(ctx, req, scope, "", nil) {
			if err != nil {
				continue
			}
			if !yield(&grant.node, true) {
				return
			}
		}
	}
}

type grantTextOutcome struct {
	matches       []enrichedTextMatch
	scanned       int
	sawGrant      bool
	interrupted   bool
	partialReason string
}

// grantTextMatches keeps the indexed and canonical pending-file paths'
// existing error and verification behavior.
func (s *Server) grantTextMatches(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, pathFilter []string, query string, useRegexp bool, limit int, usage *sourceTextUsage) ([]enrichedTextMatch, error) {
	outcome, err := s.grantTextMatchesPhase(ctx, ctx, false, req, scope, pathFilter, query, useRegexp, limit, usage)
	if err != nil {
		return nil, err
	}
	if outcome.interrupted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.DeadlineExceeded
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return outcome.matches, nil
}

// grantTextMatchesSource stops starting new grant work at the finalization
// cutoff while keeping completed, per-file verified rows and reporting the
// interrupted grant coverage separately.
func (s *Server) grantTextMatchesSource(parent, phase context.Context, req mcp.CallToolRequest, scope ResolvedScope, pathFilter []string, query string, useRegexp bool, limit int, usage *sourceTextUsage) (grantTextOutcome, error) {
	return s.grantTextMatchesPhase(parent, phase, true, req, scope, pathFilter, query, useRegexp, limit, usage)
}

func (s *Server) grantTextMatchesPhase(parent, phase context.Context, partialAllowed bool, req mcp.CallToolRequest, scope ResolvedScope, pathFilter []string, query string, useRegexp bool, limit int, usage *sourceTextUsage) (grantTextOutcome, error) {
	var outcome grantTextOutcome
	startScanned := usage.scanned
	if perr := parent.Err(); perr != nil {
		return outcome, perr
	}
	if phase.Err() != nil {
		if !partialAllowed {
			return outcome, phase.Err()
		}
		outcome.interrupted = true
		outcome.partialReason = "deadline_exceeded"
		return outcome, nil
	}
	var expression *regexp.Regexp
	for grant, err := range s.fileGrants(phase, req, scope, "", pathFilter) {
		if err != nil {
			if perr := parent.Err(); perr != nil {
				return outcome, perr
			}
			var interrupted fileGrantDiscoveryInterrupted
			if errors.As(err, &interrupted) {
				if partialAllowed {
					outcome.interrupted = true
					outcome.partialReason = "deadline_exceeded"
					break
				}
				if interrupted.err != nil {
					return outcome, interrupted.err
				}
				return outcome, phase.Err()
			}
			return outcome, err
		}
		outcome.sawGrant = true
		if perr := parent.Err(); perr != nil {
			return outcome, perr
		}
		if phase.Err() != nil {
			if partialAllowed {
				outcome.interrupted = true
				outcome.partialReason = "deadline_exceeded"
				break
			}
			return outcome, phase.Err()
		}
		if err := runSourceSearchHook(phase, sourceSearchStageBeforeGrantRead, grant.node.FilePath); err != nil {
			if perr := parent.Err(); perr != nil {
				return outcome, perr
			}
			if sourceSearchPhaseCutoff(parent, phase, err) || errors.Is(err, errSourceSearchCutoff) {
				if partialAllowed {
					outcome.interrupted = true
					outcome.partialReason = "deadline_exceeded"
					break
				}
				if phase.Err() != nil {
					return outcome, phase.Err()
				}
				return outcome, context.DeadlineExceeded
			}
			return outcome, err
		}
		if useRegexp && expression == nil {
			var compileErr error
			expression, compileErr = regexp.Compile(query)
			if compileErr != nil {
				return outcome, compileErr
			}
		}
		bound, err := usage.nextReadLimit()
		if err != nil {
			return outcome, err
		}
		raw, _, err := grant.read(bound)
		if err != nil {
			if perr := parent.Err(); perr != nil {
				return outcome, perr
			}
			if grant.revokedAfterReadError(err) {
				continue
			}
			if !errors.Is(err, indexer.ErrSourceSearchBudget) && sourceSearchPhaseCutoff(parent, phase, err) {
				if partialAllowed {
					outcome.interrupted = true
					outcome.partialReason = "deadline_exceeded"
					break
				}
				if phase.Err() != nil {
					return outcome, phase.Err()
				}
				return outcome, context.DeadlineExceeded
			}
			return outcome, err
		}
		if grant.overlay != nil && int64(len(grant.overlay.Content)) > bound {
			return outcome, fmt.Errorf("%w: grant overlay byte bound", indexer.ErrSourceSearchBudget)
		}
		diskSize := len(raw)
		raw, err = grant.currentContent(raw)
		if err != nil {
			return outcome, err
		}
		usage.files++
		usage.bytes += int64(max(diskSize, len(raw)))
		raw, _ = decodedSourceForRead(raw)
		source := grant.idx.DecodeSourceSearchText(grant.Path, raw)
		if len(source) > 64<<20 {
			return outcome, fmt.Errorf("%w: decoded grant byte bound", indexer.ErrSourceSearchBudget)
		}
		if len(outcome.matches) >= limit {
			continue
		}
		if phase.Err() != nil {
			if partialAllowed {
				outcome.interrupted = true
				outcome.partialReason = "deadline_exceeded"
				break
			}
			return outcome, phase.Err()
		}
		if trigram.IsBinary(source) {
			continue
		}
		if len(source) == 0 {
			usage.scanned++
			continue
		}
		red, _ := grant.redact(s, source, false)
		body := string(source)
		rows, scanErr := scanSourceLines(phase, grant.node.FilePath, body, compareFileRedaction(body, red), query, expression, limit-len(outcome.matches))
		if scanErr != nil {
			if perr := parent.Err(); perr != nil {
				return outcome, perr
			}
			if sourceSearchPhaseCutoff(parent, phase, scanErr) || (phase.Err() != nil && (errors.Is(scanErr, context.Canceled) || errors.Is(scanErr, context.DeadlineExceeded))) {
				if partialAllowed {
					outcome.interrupted = true
					outcome.partialReason = "deadline_exceeded"
					break
				}
				if phase.Err() != nil {
					return outcome, phase.Err()
				}
				return outcome, context.DeadlineExceeded
			}
			return outcome, scanErr
		}
		usage.scanned++
		outcome.matches = append(outcome.matches, rows...)
	}
	outcome.scanned = usage.scanned - startScanned
	if perr := parent.Err(); perr != nil {
		return outcome, perr
	}
	if phase.Err() != nil {
		if !partialAllowed {
			return outcome, phase.Err()
		}
		// Any expired phase means grant enumeration did not complete. Keep
		// sawGrant false when no eligible grant was established, so callers
		// report incomplete work without claiming grant existence.
		outcome.interrupted = true
		outcome.partialReason = "deadline_exceeded"
	}
	return outcome, nil
}
