package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

func bindingImpactMessage(ids []string) string {
	return fmt.Sprintf("Impact targets cannot be locals or parameters: %s. Select their enclosing declarations or use trace.flow to inspect values.", strings.Join(ids, ", "))
}

func unsupportedBindingImpactResult(ids []string) *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeInvalidArgument,
		Message:   bindingImpactMessage(ids),
		Data:      map[string]any{"reason": "unsupported_target", "symbols": ids},
	})
}

func refuseBindingImpactTargets(ctx context.Context, r graph.Reader, ids []string) *mcp.CallToolResult {
	kinds, err := graph.GetNodeKindsByIDsContext(ctx, r, ids)
	if err != nil {
		if ctx.Err() != nil {
			// Let the bounded walk report an incomplete result.
			return nil
		}
		return mcp.NewToolResultError("cannot resolve impact targets: " + err.Error())
	}
	var bindings []string
	for _, id := range ids {
		if reach.IsImpactBinding(kinds[id].Kind) {
			bindings = append(bindings, id)
		}
	}
	if len(bindings) != 0 {
		return unsupportedBindingImpactResult(bindings)
	}
	return nil
}

// A supplied selector must never turn into the empty path (whole diff).
// Check traversal before cleaning and on either path spelling.
func changeFilePath(value any) (string, error) {
	file, ok := value.(string)
	file = strings.TrimSpace(file)
	if !ok || file == "" {
		return "", fmt.Errorf("target.file must be a non-empty string")
	}
	slash := strings.ReplaceAll(file, "\\", "/")
	if strings.ContainsRune(file, 0) || strings.Contains("/"+slash+"/", "/../") ||
		strings.HasSuffix(slash, "/") || filepath.Base(file) == "." ||
		(!filepath.IsAbs(file) && (!filepath.IsLocal(file) || strings.HasPrefix(slash, "/") || len(file) > 1 && file[1] == ':')) {
		return "", fmt.Errorf("target.file must name a file inside the selected repository: %q", file)
	}
	return filepath.ToSlash(filepath.Clean(file)), nil
}

// Resolve the target once, before starting an answer_deadline run. Only file
// selectors cross from graph-keyed to Git-relative paths here. Git's own
// paths (including both sides of renames) are already repo-relative.
type detectTarget struct {
	root, prefix, file string
}

func (s *Server) resolveDetectTarget(ctx context.Context, req mcp.CallToolRequest) (detectTarget, error) {
	var target detectTarget
	var prefix string
	var err error
	repo := strings.TrimSpace(req.GetString("repo", ""))
	control := checkoutControlFromContext(ctx)
	checkout := control != nil && control.CheckoutScoped
	if raw, supplied := req.GetArguments()["path"]; supplied {
		target.file, err = changeFilePath(raw)
		if err != nil {
			return target, err
		}
		switch req.GetString("scope", "unstaged") {
		case "", "unstaged", "all", "staged", "compare":
		default:
			return target, fmt.Errorf("change.detect scope must be unstaged, staged, all, or compare")
		}
		if !checkout && s.multiIndexer != nil && !filepath.IsAbs(target.file) {
			prefix = matchedRepoPrefix(s.multiIndexer, target.file)
			if repo == "" {
				repo = prefix
			}
		}
	}
	embeddedRoot := s.embeddedIndexRoot
	if embeddedRoot != "" {
		// The selector is a path here, so trailing spaces are part of the name.
		if raw := req.GetString("repo", ""); raw != "" && !sameEmbeddedDiffRoot(embeddedRoot, raw) {
			err = fmt.Errorf("repo %q does not match the embedded index", raw)
		}
		target.root = embeddedRoot
	} else if checkout {
		err = s.validateCheckoutRepoSelector(ctx, control, repo)
		target.root, target.prefix = control.Checkout.RootPath, control.RepoPrefix
	} else {
		target.root, target.prefix, err = s.resolveDiffRoot(ctx, repo)
	}
	if err != nil {
		return target, err
	}
	if embeddedRoot == "" {
		if err := s.repoPrefixInSessionScope(ctx, target.prefix, target.prefix); err != nil {
			return target, err
		}
	}
	if target.file == "" {
		return target, nil
	}
	root, err := filepath.Abs(target.root)
	if err != nil {
		return target, err
	}
	if filepath.IsAbs(target.file) {
		if err := refuseUnrootedNetworkPath([]string{root}, true, target.file); err != nil {
			return target, err
		}
		rel, ok := relativeWithinRoot(root, target.file)
		if !ok {
			return target, fmt.Errorf("target.file is outside the selected working tree")
		}
		target.file = filepath.ToSlash(rel)
	} else if checkout {
		view := viewPathRoot{root: target.root, repoPrefix: target.prefix}
		c := s.classifyViewPath(ctx, view, target.file, false)
		if c.kind == viewPathTrackedForeign || c.kind == viewPathEscaped {
			return target, fmt.Errorf("target.file conflicts with the selected repository")
		}
		target.file = c.rel
	} else {
		if prefix != "" && prefix != target.prefix {
			return target, fmt.Errorf("target.file conflicts with the selected repository")
		}
		target.file = analysis.RepoRelPath(target.prefix, target.file, analysis.GraphKeyedPath)
	}
	if !pathContainedIn(guardRealPath(filepath.Join(root, target.file)), guardRealPath(root)) {
		return target, fmt.Errorf("target.file resolves outside the selected working tree")
	}
	return target, nil
}

// File targets for impact, guards and tests mean all localizable definitions
// in the selected file, not just changed lines or the file node itself.
func (s *Server) changeFileSymbols(ctx context.Context, raw any, args map[string]any) (string, *mcp.CallToolResult) {
	file, ids, refusal := s.fileSymbolIDs(ctx, raw)
	if refusal != nil {
		return file, refusal
	}
	needsJSON := false
	for _, id := range ids {
		needsJSON = needsJSON || strings.Contains(id, ",")
	}
	// Commas can be part of a path or a signature, not just separators.
	if needsJSON {
		encoded, _ := json.Marshal(ids)
		args["ids"] = string(encoded)
	} else {
		args["ids"] = strings.Join(ids, ",")
	}
	delete(args, "path")
	return file, nil
}

// fileSymbolIDs resolves a file selector to the localizable definitions indexed
// in that file, within the session scope. change.impact/guards/tests and
// read.symbols share this resolution so both list the same symbol inventory. A
// file_not_indexed refusal still returns the graph path it resolved.
func (s *Server) fileSymbolIDs(ctx context.Context, raw any) (string, []string, *mcp.CallToolResult) {
	file, err := changeFilePath(raw)
	if err == nil {
		view := requestViewPathRoot(ctx)
		switch {
		case filepath.IsAbs(file) && view.root != "":
			if err = refuseUnrootedNetworkPath([]string{view.root}, true, file); err == nil {
				if rel, ok := relativeWithinRoot(view.root, file); ok && view.contains(file) {
					file = analysis.GraphKey(view.repoPrefix, rel, analysis.RepoRelativePath)
				} else {
					err = fmt.Errorf("target.file is outside the selected working tree")
				}
			}
		case s.multiIndexer != nil || s.indexer != nil:
			_, file, err = s.resolveFilePath(ctx, file)
			file = graphPathKey(file)
		case view.repoPrefix != "" && !strings.HasPrefix(file, view.repoPrefix+"/"):
			file = analysis.GraphKey(view.repoPrefix, file, analysis.RepoRelativePath)
		}
	}
	if err != nil {
		return "", nil, NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeInvalidArgument, Message: err.Error(), Data: map[string]any{"field": "target.file"},
		})
	}
	var ids []string
	if reader := s.readerFor(ctx); reader != nil {
		for _, node := range reader.GetFileNodes(file) {
			if node == nil || !exploreLocalizableKind(node.Kind) || !s.nodeInSessionScope(ctx, node) {
				continue
			}
			ids = append(ids, node.ID)
		}
	}
	if len(ids) == 0 {
		message := fmt.Sprintf("no indexed symbols found for file %q", file)
		data := map[string]any{"file": file}
		if state := s.unindexedFileState(ctx, file); state != "" {
			data["file_state"] = state
			message += unindexedFileReason[state]
		}
		return file, nil, NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeFileNotIndexed, Message: message, Data: data,
		})
	}
	sort.Strings(ids)
	return file, ids, nil
}

// Why a file selector found no definitions. An empty state means the server
// could not tell, or may not say.
const (
	fileStateAbsent    = "absent"
	fileStateUnindexed = "not_indexed"
	fileStateNoSymbols = "no_symbols"
)

var unindexedFileReason = map[string]string{
	fileStateAbsent:    "; it does not exist, so create it first or check the path",
	fileStateUnindexed: "; it exists but is not indexed: it may be new, ignored, or in a language without an extractor",
	fileStateNoSymbols: "; it is indexed but defines no symbols",
}

// unindexedFileState says why a graph path has no definitions. absent is a
// claim about the working copy this request reads, so a committed tree, an
// unresolvable path, and a repository outside the session get no state.
func (s *Server) unindexedFileState(ctx context.Context, file string) string {
	if requestReadsCommittedTree(ctx) {
		return ""
	}
	if s.multiIndexer != nil {
		if prefix := matchedRepoPrefix(s.multiIndexer, file); prefix == "" || s.repoPrefixInSessionScope(ctx, prefix, prefix) != nil {
			return ""
		}
	}
	if reader := s.readerFor(ctx); reader != nil {
		nodes := reader.GetFileNodes(file)
		for _, node := range nodes {
			if node != nil && !s.nodeInSessionScope(ctx, node) {
				return ""
			}
		}
		if len(nodes) > 0 {
			return fileStateNoSymbols
		}
	}
	abs, _, err := s.resolveFilePath(ctx, file)
	if err != nil {
		return ""
	}
	switch _, err := os.Lstat(abs); {
	case err == nil:
		return fileStateUnindexed
	case errors.Is(err, os.ErrNotExist):
		return fileStateAbsent
	default:
		return ""
	}
}

// newFileImpactHandler answers change.impact for a file that does not exist
// yet, in the shape explain_change_impact answers in. The summary names the
// missing file, because a mistyped path arrives here too.
func (s *Server) newFileImpactHandler(file string) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		byDepth := map[int][]analysis.ImpactEntry{}
		result := map[string]any{
			"target_file":             file,
			"file_state":              fileStateAbsent,
			"risk":                    analysis.RiskLow,
			"summary":                 fmt.Sprintf("%s does not exist yet, so no indexed code depends on it. If you meant an existing file, check the path.", file),
			"total_affected":          0,
			"inferred_count":          0,
			"affected_processes":      []string{},
			"affected_communities":    []string{},
			"test_files":              []string{},
			"cross_repo_impact":       false,
			"cross_community_warning": nil,
			"complete":                true,
			"truncated":               false,
			"barrier_wait_ms":         int64(0),
			"zero_impact_warning":     "new declarations can still collide with existing names; run change.detect after creating the file",
		}
		applyImpactDepthPaging(result, byDepth,
			req.GetBool("summary_only", false), req.GetInt("offset", 0), req.GetInt("limit", 100))
		switch {
		case s.isGCX(ctx, req):
			return s.gcxResponseWithBudget(req)(encodeChangeImpact(result))
		case s.isTOON(ctx, req):
			return returnTOON(result)
		default:
			return s.respondJSONOrTOON(ctx, req, result)
		}
	}
}
