package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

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

// resolveDetectRoot returns the working tree, and its prefix, that a repository
// selector names for a diff. An empty selector takes the request's own.
func (s *Server) resolveDetectRoot(ctx context.Context, repo string) (root, prefix string, err error) {
	if s.embeddedIndexRoot != "" {
		// The selector is a path here, so trailing spaces are part of the name.
		if repo != "" && !sameEmbeddedDiffRoot(s.embeddedIndexRoot, repo) {
			err = fmt.Errorf("repo %q does not match the embedded index", repo)
		}
		return s.embeddedIndexRoot, "", err
	}
	repo = strings.TrimSpace(repo)
	if control := checkoutControlFromContext(ctx); control != nil && control.CheckoutScoped {
		root, prefix = control.Checkout.RootPath, control.RepoPrefix
		err = s.validateCheckoutRepoSelector(ctx, control, repo)
	} else {
		root, prefix, err = s.resolveDiffRoot(ctx, repo)
	}
	if err != nil {
		return root, prefix, err
	}
	return root, prefix, s.repoPrefixInSessionScope(ctx, prefix, prefix)
}

func (s *Server) resolveDetectTarget(ctx context.Context, req mcp.CallToolRequest) (detectTarget, error) {
	var target detectTarget
	var prefix string
	var err error
	repo := req.GetString("repo", "")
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
			if strings.TrimSpace(repo) == "" && s.embeddedIndexRoot == "" {
				repo = prefix
			}
		}
	}
	target.root, target.prefix, err = s.resolveDetectRoot(ctx, repo)
	if err != nil {
		return target, err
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
		return "", refusal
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
// read.symbols share this resolution so both list the same symbol inventory.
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
		return "", nil, NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeFileNotIndexed,
			Message:   fmt.Sprintf("no indexed symbols found for file %q", file),
			Data:      map[string]any{"file": file},
		})
	}
	sort.Strings(ids)
	return file, ids, nil
}
