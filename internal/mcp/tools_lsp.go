package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// nodeHasSemanticType reports whether a node already carries a semantic_type
// stamp — from eager enrichment or a prior on-demand fault-in.
func nodeHasSemanticType(n *graph.Node) bool {
	if n == nil || n.Meta == nil {
		return false
	}
	s, _ := n.Meta["semantic_type"].(string)
	return s != ""
}

// enrichNodeOnDemand faults in an LSP-grade semantic_type for a single symbol
// when the synchronous LSP sweep is off (the default). It lazy-spawns the
// language server for the node's file via the router, hovers the symbol, and
// stamps the type into the graph so a second read is free — the per-symbol
// counterpart to the whole-repo enrichment that no longer runs at cold-index
// time. Best-effort and idempotent: a no-op when the node already has a type,
// no LSP server serves its language, or no semantic manager is configured. Mutates
// the passed node in place (and persists) so the caller's response reflects the
// fresh type.
func (s *Server) enrichNodeOnDemand(ctx context.Context, node *graph.Node) {
	if node == nil || s.semanticMgr == nil || s.graph == nil || nodeHasSemanticType(node) {
		return
	}
	// The stamp is a WRITE, so it names its output generation like every other
	// enrichment. A request reading a checkout of its own is not stamped at all
	// rather than having the shared corpus enriched behind its back from a
	// language server rooted in a different tree.
	_, out, provider, release := s.lspEnrichmentTarget(ctx, EnrichProducerSemanticType, node)
	if out == nil {
		return
	}
	defer release()
	if _, err := provider.EnrichNode(out.Store, out.Root, node); err != nil {
		out.Abandon()
		return
	}
	_ = out.Complete()
}

// lspEnrichmentTarget resolves the three things an on-demand LSP enrichment
// needs: the output generation it writes, the workspace root it hovers, and a
// language server rooted there.
//
// A request reading its own checkout is refused before selecting a provider.
// Otherwise selection is inert, and only a selected candidate admits an output
// before startup. No provider means no output-authority effects. A nonempty
// path with nil output means provider selection or startup failed, so callers
// can back off separately from an output refusal. A non-nil output comes with
// the provider's release, which the caller must call when done with it.
func (s *Server) lspEnrichmentTarget(
	ctx context.Context, producer string, node *graph.Node,
) (string, *EnrichmentOutput, *lsp.Provider, func()) {
	absPath, err := s.absolutePath(node.FilePath)
	if err != nil {
		return "", nil, nil, nil
	}
	// Opening the document hands its bytes to the language server; a file
	// that now resolves outside the indexed roots is not opened.
	if s.guardSymlinkWithinRepo(ctx, absPath) != nil {
		return "", nil, nil, nil
	}
	root, err := s.workspaceRootFor(absPath)
	if err != nil {
		return "", nil, nil, nil
	}
	noteRefusal := func() {
		requestViewFromContext(ctx).noteDegraded([]graphview.CapabilityStatus{
			{Capability: lspEnrichmentCapability(producer), State: graphview.StateUnavailable},
		})
	}
	if requestViewFromContext(ctx).readsOwnCheckout() {
		noteRefusal()
		return "", nil, nil, nil
	}
	start, _, err := s.lspProviderStartForPath(absPath)
	if err != nil {
		return absPath, nil, nil, nil
	}
	// Selection above is inert. From here, even a failed or abandoned output
	// admission can supersede a standing receipt, and startup can own a client.
	// Mark before either effect, using the same captured candidate exactly once.
	if state, _ := ctx.Value(freshSymbolAttemptKey{}).(*freshSymbolAttempt); state != nil {
		state.replayUnsafe = true
	}
	out, err := s.beginEnrichmentOutput(ctx, producer, node.RepoPrefix, root)
	if err != nil {
		noteRefusal()
		return "", nil, nil, nil
	}
	if out.Root == "" {
		out.Abandon()
		return "", nil, nil, nil
	}
	provider, release, err := start()
	if err != nil || provider == nil {
		out.Abandon()
		return absPath, nil, nil, nil
	}
	return absPath, out, provider, release
}

// lspEnrichmentCapability names what an on-demand enrichment would have served
// had it been admitted, so a refusal annotates the request against the right
// capability rather than against the whole surface.
func lspEnrichmentCapability(producer string) graphview.CapabilityID {
	if producer == EnrichProducerSymbolRefs {
		return graphview.CapLSPReferences
	}
	return graphview.CapLSPHover
}

// referenceConfirmation is immutable once published. An entry with neither a
// deadline nor confirmed set is an active claim; its pointer is the finish token.
// Replacing that exact token prevents an old attempt from restoring a reset entry.
type referenceConfirmation struct {
	retryAfter time.Time
	confirmed  bool
}

const referenceRetryCooldown = time.Minute

func (s *Server) claimReferenceConfirmation(id string, now time.Time) *referenceConfirmation {
	for {
		previous, loaded := s.refsConfirmed.Load(id)
		if loaded {
			entry := previous.(*referenceConfirmation)
			if entry.confirmed || entry.retryAfter.IsZero() || now.Before(entry.retryAfter) {
				return nil
			}
			claim := &referenceConfirmation{}
			if s.refsConfirmed.CompareAndSwap(id, entry, claim) {
				return claim
			}
		} else {
			claim := &referenceConfirmation{}
			if _, loaded := s.refsConfirmed.LoadOrStore(id, claim); !loaded {
				return claim
			}
		}
	}
}

// confirmSymbolRefsOnDemand faults in compiler-confirmed incoming calls for a
// callable symbol. Positive, accepted results last for the analysis epoch. Empty
// results (including a still-indexing server), errors, and refused completions
// retry after a short cooldown, reusing the provider's existing client.
func (s *Server) confirmSymbolRefsOnDemand(ctx context.Context, node *graph.Node) {
	s.confirmSymbolRefsAt(ctx, node, time.Now())
}

func (s *Server) confirmSymbolRefsAt(ctx context.Context, node *graph.Node, now time.Time) {
	if node == nil || s.semanticMgr == nil || s.graph == nil {
		return
	}
	if node.Kind != graph.KindFunction && node.Kind != graph.KindMethod {
		return
	}
	claim := s.claimReferenceConfirmation(node.ID, now)
	if claim == nil {
		return
	}
	path, out, provider, release := s.lspEnrichmentTarget(ctx, EnrichProducerSymbolRefs, node)
	if out == nil {
		// Admission refusal, particularly a routed view, must leave the primary
		// symbol eligible. Only remove our own claim, never a later epoch's entry.
		if path == "" {
			s.refsConfirmed.CompareAndDelete(node.ID, claim)
		} else {
			// Output was admitted, but its provider failed to start or resolve.
			s.refsConfirmed.CompareAndSwap(node.ID, claim, &referenceConfirmation{retryAfter: now.Add(referenceRetryCooldown)})
		}
		return
	}
	defer release()
	count, err := provider.ConfirmSymbolRefs(out.Store, out.Root, node)
	accepted := false
	if err != nil {
		out.Abandon()
	} else {
		accepted = out.Complete() == nil
	}
	s.refsConfirmed.CompareAndSwap(node.ID, claim, &referenceConfirmation{
		confirmed:  count > 0 && err == nil && accepted,
		retryAfter: now.Add(referenceRetryCooldown),
	})
}

// registerLSPTools wires the LSP-action MCP surface:
//
//	get_diagnostics   — most recent publishDiagnostics for a file
//	get_code_actions  — textDocument/codeAction for a file (and optional range)
//	apply_code_action — apply one CodeAction → WorkspaceEdit on disk
//	fix_all_in_file   — quickfix + organizeImports loop (cap configurable)
//
// All four take a `path` (repo-relative or absolute). The right LSP
// provider is resolved by file extension via the daemon's spec
// registry. Each tool no-ops cleanly when no LSP server is registered
// for that language — callers get a structured "no_lsp_for" error
// payload instead of a hard failure.
func (s *Server) registerLSPTools() {
	s.addTool(
		mcp.NewTool("get_diagnostics",
			mcp.WithDescription("Returns the most recent LSP diagnostics for a file. The file is auto-opened on the server if it isn't already, and the call optionally waits for the next publishDiagnostics burst."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Repo-relative or absolute file path")),
			mcp.WithBoolean("wait", mcp.Description("Block for the next publishDiagnostics (default: false)")),
			mcp.WithNumber("timeout_ms", mcp.Description("Wait timeout in milliseconds when wait=true (default: 5000)")),
			mcp.WithString("repo", mcp.Description("Filter to a specific repository prefix")),
			mcp.WithString("project", mcp.Description("Filter to repositories in a specific project")),
		),
		s.handleGetDiagnostics,
	)

	s.addTool(
		mcp.NewTool("get_code_actions",
			mcp.WithDescription("Returns LSP code actions (quickfix / organizeImports / refactor.* / source.*) available at a file location. Pass `only` to restrict the kinds returned."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Repo-relative or absolute file path")),
			mcp.WithNumber("start_line", mcp.Description("0-based start line of the range (default: 0)")),
			mcp.WithNumber("start_char", mcp.Description("0-based start character (default: 0)")),
			mcp.WithNumber("end_line", mcp.Description("0-based end line (default: same as start_line + 1)")),
			mcp.WithNumber("end_char", mcp.Description("0-based end character (default: 0)")),
			mcp.WithString("only", mcp.Description("Comma-separated kinds to return (e.g. quickfix,source.organizeImports)")),
			mcp.WithString("repo", mcp.Description("Filter to a specific repository prefix")),
			mcp.WithString("project", mcp.Description("Filter to repositories in a specific project")),
		),
		s.handleGetCodeActions,
	)

	s.addTool(
		mcp.NewTool("apply_code_action",
			mcp.WithDescription("Applies a single LSP code action to disk. Pass the action's `index` from a previous get_code_actions call, plus the same `path`/`start_line`/`only` tuple to re-resolve the action list."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Repo-relative or absolute file path")),
			mcp.WithNumber("index", mcp.Required(), mcp.Description("Index into the action list returned by get_code_actions")),
			mcp.WithNumber("start_line", mcp.Description("Same start_line passed to get_code_actions")),
			mcp.WithNumber("start_char", mcp.Description("Same start_char passed to get_code_actions")),
			mcp.WithNumber("end_line", mcp.Description("Same end_line")),
			mcp.WithNumber("end_char", mcp.Description("Same end_char")),
			mcp.WithString("only", mcp.Description("Same comma-separated kinds")),
			mcp.WithString("repo", mcp.Description("Filter to a specific repository prefix")),
		),
		s.handleApplyCodeAction,
	)

	s.addTool(
		mcp.NewTool("fix_all_in_file",
			mcp.WithDescription("Loops codeAction → apply → re-collect-diagnostics until convergence. Defaults to {quickfix, source.organizeImports}; pass `kinds` to override. Returns iteration count, total actions applied, files touched, and final diagnostics. If it stops early after changing files, `warning` says why."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Repo-relative or absolute file path")),
			mcp.WithString("kinds", mcp.Description("Comma-separated CodeAction kinds. Default: quickfix,source.organizeImports")),
			mcp.WithNumber("max_iterations", mcp.Description("Cap on apply/re-diagnose cycles (default: 5)")),
			mcp.WithNumber("max_actions_per_iter", mcp.Description("Cap on actions applied per iteration (default: 50)")),
			mcp.WithNumber("diagnostic_timeout_ms", mcp.Description("How long to wait for refreshed diagnostics each iteration (default: 5000)")),
			mcp.WithString("repo", mcp.Description("Filter to a specific repository prefix")),
		),
		s.handleFixAllInFile,
	)
}

// handleGetDiagnostics implements the `get_diagnostics` tool.
func (s *Server) handleGetDiagnostics(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	wait := req.GetBool("wait", false)
	timeoutMs := req.GetInt("timeout_ms", 5000)

	// Opening the document sends its full text to the language server, so
	// an agent's path is confined like the write tools' (guardCallerPath).
	if err := s.guardCallerPath(ctx, path); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	provider, absPath, release, err := s.lspProviderForPath(path)
	if err != nil {
		return s.lspNoProviderResult(path, err), nil
	}
	defer release()

	if err := provider.EnsureFileOpen(filepath.Dir(absPath), filepath.Base(absPath)); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("open document: %v", err)), nil
	}

	var diags []lsp.Diagnostic
	if wait {
		diags = provider.WaitForDiagnostics(ctx, absPath, time.Duration(timeoutMs)*time.Millisecond)
	} else {
		d, _ := provider.LastDiagnostics(absPath)
		diags = d
	}

	return s.respondJSONOrTOON(ctx, req, map[string]any{
		"path":        path,
		"diagnostics": diagsToWire(diags),
		"total":       len(diags),
		"provider":    provider.Name(),
	})
}

// handleGetCodeActions implements the `get_code_actions` tool.
func (s *Server) handleGetCodeActions(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	rng := rangeFromRequest(req)
	only := splitCSV(req.GetString("only", ""))

	// Opening the document sends its full text to the language server, so
	// an agent's path is confined like the write tools' (guardCallerPath).
	if err := s.guardCallerPath(ctx, path); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	provider, absPath, release, err := s.lspProviderForPath(path)
	if err != nil {
		return s.lspNoProviderResult(path, err), nil
	}
	defer release()
	if err := provider.EnsureFileOpen(filepath.Dir(absPath), filepath.Base(absPath)); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("open document: %v", err)), nil
	}
	diags, _ := provider.LastDiagnostics(absPath)

	actions, err := provider.GetCodeActions(lsp.CodeActionsRequest{
		AbsPath:     absPath,
		Range:       rng,
		Diagnostics: diags,
		Only:        only,
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("code action request failed: %v", err)), nil
	}

	wire := make([]map[string]any, 0, len(actions))
	for i, a := range actions {
		entry := map[string]any{
			"index":        i,
			"title":        a.Title,
			"kind":         a.Kind,
			"is_preferred": a.IsPreferred,
			"has_edit":     a.Edit != nil,
			"has_command":  a.Command != "",
		}
		if a.Disabled != nil {
			entry["disabled_reason"] = a.Disabled.Reason
		}
		wire = append(wire, entry)
	}
	return s.respondJSONOrTOON(ctx, req, map[string]any{
		"path":     path,
		"provider": provider.Name(),
		"actions":  wire,
		"total":    len(wire),
	})
}

// guardCallerPath confines an agent-supplied file path to an indexed
// repository root. It is a no-op for the operator channel
// (confineCallerPaths == false: the `gortex` CLI verbs). It returns a
// non-nil error when an MCP agent names a path resolving outside every
// indexed root, so a prompt-injected agent cannot drive an LSP write
// (apply_code_action / fix_all_in_file) onto a file outside the repo that
// the daemon user happens to be able to reach.
func (s *Server) guardCallerPath(ctx context.Context, path string) error {
	if !s.confineCallerPaths(ctx) {
		return nil
	}
	abs, err := s.absolutePath(path)
	if err != nil {
		return err
	}
	if err := guardGitMetadataMutation(ctx, abs); err != nil {
		return err
	}
	return s.guardSymlinkWithinRepo(ctx, abs)
}

// lspEditTargetGuard returns the check applied to every file a language
// server's workspace edit would write. The edit is chosen by the server, not
// the caller, and may name files other than the one the caller passed, so
// each target gets the same Git metadata refusal and repository confinement
// as a caller-named path. Nil for the operator channel.
func (s *Server) lspEditTargetGuard(ctx context.Context) func(string) error {
	if !s.confineCallerPaths(ctx) {
		return nil
	}
	return func(absPath string) error { return s.guardAgentOutputFile(ctx, absPath) }
}

// handleApplyCodeAction implements the `apply_code_action` tool.
func (s *Server) handleApplyCodeAction(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	if cerr := s.guardCallerPath(ctx, path); cerr != nil {
		return mcp.NewToolResultError(cerr.Error()), nil
	}
	idx := req.GetInt("index", -1)
	if idx < 0 {
		return mcp.NewToolResultError("index is required"), nil
	}
	rng := rangeFromRequest(req)
	only := splitCSV(req.GetString("only", ""))

	provider, absPath, release, err := s.lspProviderForPath(path)
	if err != nil {
		return s.lspNoProviderResult(path, err), nil
	}
	defer release()
	if err := provider.EnsureFileOpen(filepath.Dir(absPath), filepath.Base(absPath)); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("open document: %v", err)), nil
	}
	diags, _ := provider.LastDiagnostics(absPath)
	actions, err := provider.GetCodeActions(lsp.CodeActionsRequest{
		AbsPath:     absPath,
		Range:       rng,
		Diagnostics: diags,
		Only:        only,
	})
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("code action request failed: %v", err)), nil
	}
	if idx >= len(actions) {
		return mcp.NewToolResultError(fmt.Sprintf("index %d out of range (have %d actions)", idx, len(actions))), nil
	}
	chosen := actions[idx]
	files, err := provider.ApplyCodeActionGuarded(chosen, s.lspEditTargetGuard(ctx))
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("apply failed: %v", err)), nil
	}
	return s.respondJSONOrTOON(ctx, req, map[string]any{
		"path":          path,
		"provider":      provider.Name(),
		"applied":       chosen.Title,
		"kind":          chosen.Kind,
		"files_touched": files,
	})
}

// handleFixAllInFile implements the `fix_all_in_file` tool.
func (s *Server) handleFixAllInFile(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}
	if cerr := s.guardCallerPath(ctx, path); cerr != nil {
		return mcp.NewToolResultError(cerr.Error()), nil
	}
	provider, absPath, release, err := s.lspProviderForPath(path)
	if err != nil {
		return s.lspNoProviderResult(path, err), nil
	}
	defer release()
	if err := provider.EnsureFileOpen(filepath.Dir(absPath), filepath.Base(absPath)); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("open document: %v", err)), nil
	}
	opts := lsp.FixAllOptions{
		AbsPath:           absPath,
		Kinds:             splitCSV(req.GetString("kinds", "")),
		MaxIterations:     req.GetInt("max_iterations", 5),
		MaxActionsPerIter: req.GetInt("max_actions_per_iter", 50),
		DiagnosticTimeout: time.Duration(req.GetInt("diagnostic_timeout_ms", 5000)) * time.Millisecond,
		PathGuard:         s.lspEditTargetGuard(ctx),
		Context:           ctx,
	}
	res, err := provider.FixAllInFile(opts)
	if err != nil && (res == nil || len(res.FilesTouched) == 0) {
		return mcp.NewToolResultError(fmt.Sprintf("fix-all failed: %v", err)), nil
	}
	out := map[string]any{
		"path":              path,
		"provider":          provider.Name(),
		"iterations":        res.Iterations,
		"applied_actions":   res.AppliedActions,
		"files_touched":     res.FilesTouched,
		"final_diagnostics": diagsToWire(res.FinalDiagnostics),
	}
	if err != nil {
		// The caller has to know which files are no longer what it last read.
		out["warning"] = fmt.Sprintf("stopped early, the files in files_touched are already changed: %v", err)
	}
	return s.respondJSONOrTOON(ctx, req, out)
}

// lspProviderForPath resolves the right *lsp.Provider for the given
// file path. The path may be repo-relative or absolute. Returns the
// *lsp.Provider, the absolute path it routed to, the release the caller
// must call once done with the provider, and an error when no provider
// applies.
//
// Resolution order: when SemanticManager().LSPRouter() returns a
// concrete *lsp.Router, it wins (lazy spawn + idle reaper + LRU
// eviction). Otherwise we fall back to scanning eagerly-registered
// Providers via Manager.AllProviders() — the legacy path that still
// covers user-defined daemons (`pc.Daemon` without a registry spec).
func (s *Server) lspProviderForPath(path string) (*lsp.Provider, string, func(), error) {
	start, abs, err := s.lspProviderStartForPath(path)
	if err != nil {
		return nil, abs, nil, err
	}
	provider, release, err := start()
	return provider, abs, release, err
}

// lspProviderStartForPath selects a candidate without spawning or opening a
// client. The returned closure captures that selection: availability changes
// after this point can fail startup, but never select a new effectful path.
// Callers that write must admit their output before invoking it. A successful
// start returns a release the caller must call when done: a router provider
// stays pinned until then, so eviction cannot close it mid-request.
func (s *Server) lspProviderStartForPath(path string) (func() (*lsp.Provider, func(), error), string, error) {
	if s.semanticMgr == nil {
		return nil, "", errors.New("semantic manager not configured")
	}
	abs, err := s.absolutePath(path)
	if err != nil {
		return nil, "", err
	}
	spec := lsp.SpecForPath(abs)
	if spec == nil {
		return nil, abs, fmt.Errorf("no LSP server registered for %s", filepath.Ext(abs))
	}
	if r := s.lspRouter(); r != nil {
		// Keep the per-file workspace in the captured router cache key. A
		// default-workspace provider would hover a different repository's tree.
		root, rootErr := s.workspaceRootFor(abs)
		if rootErr == nil {
			// The router knows which servers are disabled and whose build the
			// user trusts in this workspace, so a server it would not start
			// hands the file to the next one for its extension.
			spec = r.SpecForExtensionWorkspace(filepath.Ext(abs), root)
		}
		if r.SpecAvailable(spec.Name) {
			if rootErr != nil {
				return nil, abs, rootErr
			}
			return func() (*lsp.Provider, func(), error) {
				provider, release, err := r.AcquireSpecWorkspace(spec, root)
				if err != nil {
					return nil, nil, fmt.Errorf("router spawn %s: %w", spec.Name, err)
				}
				return provider, release, nil
			}, abs, nil
		}
	}
	// A router-unavailable spec can still have a legacy custom daemon.
	for _, p := range s.semanticMgr.AllProviders() {
		provider, ok := p.(*lsp.Provider)
		if !ok || !providerCovers(provider, spec) || !provider.Available() {
			continue
		}
		root, err := s.workspaceRootFor(abs)
		if err != nil {
			return nil, abs, err
		}
		return func() (*lsp.Provider, func(), error) {
			if err := provider.EnsureClient(root); err != nil {
				return nil, nil, fmt.Errorf("ensure client %s: %w", spec.Name, err)
			}
			return provider, func() {}, nil
		}, abs, nil
	}
	return nil, abs, fmt.Errorf("no LSP provider registered for languages %v", spec.Languages)
}

// lspRouter returns the semantic manager's LSP router as a concrete
// *lsp.Router for use with the LSP-action MCP surface, or nil when no
// router is wired (legacy boot paths, tests). Centralised here so the
// type assertion lives in one place.
func (s *Server) lspRouter() *lsp.Router {
	if s.semanticMgr == nil {
		return nil
	}
	r, _ := s.semanticMgr.LSPRouter().(*lsp.Router)
	return r
}

// providerCovers reports whether the provider serves at least one
// language listed by the given spec.
func providerCovers(p *lsp.Provider, spec *lsp.ServerSpec) bool {
	pls := p.Languages()
	for _, l := range pls {
		for _, sl := range spec.Languages {
			if l == sl {
				return true
			}
		}
	}
	return false
}

// absolutePath resolves a (possibly repo-relative) path to an
// absolute filesystem path, using the indexer / multi-indexer roots
// when available.
func (s *Server) absolutePath(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	if s.multiIndexer != nil {
		if abs := s.multiIndexer.ResolveFilePath(path); abs != "" {
			return abs, nil
		}
	}
	if s.indexer != nil {
		root := s.indexer.RootPath()
		if root != "" {
			return filepath.Join(root, path), nil
		}
	}
	// A repo-relative fragment the prefix join could not claim (an
	// unprefixed graph path in a multi-repo daemon) still belongs to one of
	// the tracked repos. Anchor it there before considering filepath.Abs,
	// which would join it onto the daemon's own launch directory and mint a
	// path that exists nowhere.
	if abs := s.anchorOnTrackedRepo(path); abs != "" {
		return abs, nil
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs, nil
	}
	return path, nil
}

// anchorOnTrackedRepo joins a repo-relative path onto each tracked repo
// root and returns the first candidate that exists on disk. Roots are
// walked in sorted-prefix order so the answer stays deterministic when the
// same relative path resolves under more than one tracked repo.
func (s *Server) anchorOnTrackedRepo(rel string) string {
	roots := s.collectRepoRoots("")
	if len(roots) == 0 {
		return ""
	}
	prefixes := make([]string, 0, len(roots))
	for prefix := range roots {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	for _, prefix := range prefixes {
		candidate := filepath.Join(roots[prefix], rel)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// workspaceRootFor returns the workspace root the LSP server should be
// initialised with — and chdir'd into — for the given file: the tracked
// repo that contains it.
//
// It never derives a root from the daemon process's own working
// directory. A daemon tracking several repos is normally launched from
// none of them, and handing a language server a directory synthesised
// from that cwd fails the spawn with an opaque chdir error, silently
// dropping that language's enrichment for the rest of the session.
func (s *Server) workspaceRootFor(absPath string) (string, error) {
	if s.indexer != nil {
		// Component-boundary containment: a plain string prefix would let
		// the root /src/repo claim a file under /src/repo-old.
		if root := s.indexer.RootPath(); root != "" && pathkey.CanonicalHasPathPrefix(absPath, root) {
			return root, nil
		}
	}
	if s.multiIndexer != nil {
		if prefix := s.multiIndexer.RepoForFile(absPath); prefix != "" {
			if meta := s.multiIndexer.GetMetadata(prefix); meta != nil && meta.RootPath != "" {
				return meta.RootPath, nil
			}
		}
	}
	// Last resort — the file's own directory, and only when it really
	// exists. An unindexed-but-real file (a scratch file an editor opened)
	// is a legitimate workspace; a directory that exists nowhere is the
	// mis-anchored-path bug, and must not reach a spawn.
	dir := filepath.Dir(absPath)
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir, nil
	}
	return "", fmt.Errorf("no tracked repo contains %s: refusing to derive an LSP workspace from the daemon's working directory", absPath)
}

// lspNoProviderResult returns a structured error for the "no LSP
// available" common case so callers can branch on a stable
// `no_lsp_for` field instead of grepping the error string.
func (s *Server) lspNoProviderResult(path string, err error) *mcp.CallToolResult {
	res, _ := mcp.NewToolResultJSON(map[string]any{
		"path":       path,
		"no_lsp_for": filepath.Ext(path),
		"reason":     err.Error(),
		"error":      true,
	})
	return res
}

func rangeFromRequest(req mcp.CallToolRequest) lsp.Range {
	startLine := req.GetInt("start_line", 0)
	startChar := req.GetInt("start_char", 0)
	endLine := req.GetInt("end_line", startLine+1)
	endChar := req.GetInt("end_char", 0)
	return lsp.Range{
		Start: lsp.Position{Line: startLine, Character: startChar},
		End:   lsp.Position{Line: endLine, Character: endChar},
	}
}

func diagsToWire(diags []lsp.Diagnostic) []map[string]any {
	out := make([]map[string]any, 0, len(diags))
	for _, d := range diags {
		out = append(out, map[string]any{
			"severity":   d.Severity,
			"source":     d.Source,
			"message":    d.Message,
			"start_line": d.Range.Start.Line,
			"start_char": d.Range.Start.Character,
			"end_line":   d.Range.End.Line,
			"end_char":   d.Range.End.Character,
		})
	}
	return out
}

// AllProviders is exposed for the LSP-action service.
var _ = semantic.Manager{}
