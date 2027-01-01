package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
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
	// What to compare, resolved by requestDiffScope.
	scope, baseRef string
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
	target.scope, target.baseRef, err = requestDiffScope(req)
	if err != nil {
		return target, err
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
func (s *Server) changeFileSymbols(ctx context.Context, raw any, args map[string]any) (fileSymbols, *mcp.CallToolResult) {
	selected, refusal := s.fileSymbolIDs(ctx, raw)
	if refusal != nil {
		return selected, refusal
	}
	args["ids"] = encodeSymbolIDField(selected.IDs)
	delete(args, "path")
	return selected, nil
}

// fileSymbols is what a file selector resolved to. State is set only when IDs
// is empty; it is one of the fileState values, or "" when the server could not
// tell or may not say.
type fileSymbols struct {
	File    string
	IDs     []string
	State   string
	Partial bool
}

func (s *Server) resolveChangeFile(ctx context.Context, raw any) (string, error) {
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
	return file, err
}

// fileSymbolIDs resolves a file selector to the localizable definitions indexed
// in that file, within the session scope. change.impact/guards/tests and
// read.symbols share this resolution so both list the same symbol inventory. A
// file_not_indexed refusal still returns the path and why it has no symbols.
func (s *Server) fileSymbolIDs(ctx context.Context, raw any) (fileSymbols, *mcp.CallToolResult) {
	file, err := s.resolveChangeFile(ctx, raw)
	if err != nil {
		return fileSymbols{}, NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeInvalidArgument, Message: err.Error(), Data: map[string]any{"field": "target.file"},
		})
	}
	reader := s.readerFor(ctx)
	var nodes []*graph.Node
	if reader != nil {
		nodes = reader.GetFileNodes(file)
	}
	selected := s.indexedFileSymbols(ctx, file, nodes)
	if len(selected.IDs) > 0 {
		return selected, nil
	}
	state := selected.State
	message := fmt.Sprintf("no indexed symbols found for file %q", file)
	data := map[string]any{"file": file}
	if state != "" {
		data["file_state"] = state
		message += unindexedFileReason[state]
	}
	if reader != nil && (state == fileStateUnindexed || state == fileStateNoSymbols) && filepath.Base(file) == "Cargo.lock" {
		manifest := strings.TrimSuffix(file, ".lock") + ".toml"
		for _, n := range reader.GetFileNodes(manifest) {
			if n != nil && exploreLocalizableKind(n.Kind) && s.nodeInSessionScope(ctx, n) {
				data["suggestion"] = fmt.Sprintf("The sibling manifest %q has indexed definitions. Check resolved versions separately in the lockfile.", manifest)
				break
			}
		}
	}
	return selected, NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeFileNotIndexed, Message: message, Data: data,
	})
}

func (s *Server) indexedFileSymbols(ctx context.Context, file string, nodes []*graph.Node) fileSymbols {
	var ids []string
	var partial bool
	for _, node := range nodes {
		if node != nil && node.Kind == graph.KindFile && node.Meta["rust_verus_incomplete"] == true && s.nodeInSessionScope(ctx, node) {
			partial = true
		}
		if node == nil || graph.IsRustAttribute(node) || !exploreLocalizableKind(node.Kind) || !s.nodeInSessionScope(ctx, node) {
			continue
		}
		ids = append(ids, node.ID)
	}

	selected := fileSymbols{File: file, IDs: ids, Partial: partial}
	if len(ids) == 0 {
		selected.State = s.unindexedFileState(ctx, file, nodes)
	}
	sort.Strings(ids)
	return selected
}

// Why a file selector found no definitions.
const (
	fileStateAbsent    = "absent"
	fileStateDeleted   = "deleted"
	fileStateUnindexed = "not_indexed"
	fileStateNoSymbols = "no_symbols"
)

var unindexedFileReason = map[string]string{
	fileStateAbsent:    "; it does not exist, so create it first or check the path",
	fileStateDeleted:   "; it is in the HEAD commit but not on disk, and its symbols have left the graph. Select a commit that has it with view to see what depended on it",
	fileStateUnindexed: "; it exists but is not indexed: it may be new, ignored, in a language without an extractor, or indexed under a spelling with different letter case",
	fileStateNoSymbols: "; it is indexed but defines no symbols",
}

// unindexedFileState says why a graph path has no definitions. absent is a
// claim about the working copy this request reads, so a committed tree, an
// unresolvable path, and a repository outside the session get no state. A
// missing file that HEAD still holds was deleted, not planned.
func (s *Server) unindexedFileState(ctx context.Context, file string, nodes []*graph.Node) string {
	if requestReadsCommittedTree(ctx) {
		return ""
	}
	if s.multiIndexer != nil {
		if prefix := matchedRepoPrefix(s.multiIndexer, file); prefix == "" || s.repoPrefixInSessionScope(ctx, prefix, prefix) != nil {
			return ""
		}
	}
	for _, node := range nodes {
		if node != nil && !s.nodeInSessionScope(ctx, node) {
			return ""
		}
	}
	if len(nodes) > 0 {
		return fileStateNoSymbols
	}
	abs, _, err := s.resolveFilePath(ctx, file)
	if err != nil {
		return ""
	}
	switch _, err := os.Lstat(abs); {
	case err == nil:
		return fileStateUnindexed
	case errors.Is(err, os.ErrNotExist):
		held, err := gitstate.PathInHEAD(gitcmd.WithClass(ctx, gitcmd.Interactive), abs)
		if err != nil {
			return ""
		}
		if held {
			return fileStateDeleted
		}
		return fileStateAbsent
	default:
		return ""
	}
}

// newFileImpactHandler answers change.impact for a file that does not exist
// yet, in the shape explain_change_impact answers in. A mistyped path arrives
// here too, and the server cannot tell the two apart, so the answer is never
// complete and its risk is unknown, not low.
func (s *Server) newFileImpactHandler(file string) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		byDepth := map[int][]analysis.ImpactEntry{}
		result := map[string]any{
			"target_file":             file,
			"file_state":              fileStateAbsent,
			"risk":                    analysis.RiskLevel(riskUnknown),
			"summary":                 fmt.Sprintf("No file at %s. If you are creating it, nothing depends on it yet. If you meant an existing file, the path is wrong and its impact was not checked.", file),
			"total_affected":          0,
			"inferred_count":          0,
			"affected_processes":      []string{},
			"affected_communities":    []string{},
			"test_files":              []string{},
			"cross_repo_impact":       false,
			"cross_community_warning": nil,
			"complete":                false,
			"truncated":               false,
			"barrier_wait_ms":         int64(0),
			"zero_impact_warning":     fmt.Sprintf("no file at %s; if you meant an existing file, the path is wrong. For a new file, its declarations can still collide with existing names: run change.detect after creating it", file),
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
