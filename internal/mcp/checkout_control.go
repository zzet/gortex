package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

type checkoutControlKey struct{}

// checkoutControlScope is catalog authority, not a graph reader or edit lease.
// Recovery and receipts must remain reachable while publication is pending,
// but may observe only the checkout the session is authorized to address.
type checkoutControlScope struct {
	Checkout              store_sqlite.Checkout
	RepoPrefix            string
	GraphID               string
	Route                 *store_sqlite.CheckoutRoute
	Selector              graphview.Selector
	CheckoutScoped        bool
	SelectedAutomatically bool
}

func checkoutControlFromContext(ctx context.Context) *checkoutControlScope {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(checkoutControlKey{}).(*checkoutControlScope)
	return scope
}

func withCheckoutControl(ctx context.Context, scope *checkoutControlScope) context.Context {
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, checkoutControlKey{}, scope)
}

// legacyToolName lowers a facade call to the legacy tool it dispatches, so a
// gate keyed on tool identity sees the same name through either door. The
// second result is false only for a facade request that names no operation
// this server can resolve.
func (s *Server) legacyToolName(req *mcp.CallToolRequest) (string, bool) {
	name := req.Params.Name
	if !isFacadeToolName(name) {
		return name, true
	}
	spec, ok := s.viewFacadeOperation(req)
	if !ok {
		return "", false
	}
	return spec.Legacy, true
}

func (s *Server) checkoutControlOperation(req *mcp.CallToolRequest) string {
	name, _ := s.legacyToolName(req)
	return checkoutControlOperationName(name)
}

// checkoutControlOperationName is the same decision over an already lowered
// name, so a caller that lowers once can reach both this and the removal gate
// without resolving the facade operation twice.
func checkoutControlOperationName(name string) string {
	switch name {
	case "mutation_status", "reindex_repository", "detect_changes", "change_session":
		return name
	default:
		return ""
	}
}

func catalogOnlyCheckoutControl(operation string) bool {
	return operation == "mutation_status" || operation == "reindex_repository"
}

// viewlessCatalogTool reports a tool that answers from catalog rows alone. To
// qualify a tool must name its target explicitly rather than inferring it from
// the session, and read no graph — so it runs without binding the session's
// working directory to a checkout view.
//
// These are the tools a user reaches for when a binding is already broken, and
// binding the cwd first makes each one unavailable in exactly the state it
// exists for. Automatic discovery gets a 250ms slice per request; a working
// copy git is slow to answer for — a Windows checkout behind a virus scanner,
// a network share, a tree that no longer answers at all — spends it without
// finishing, and the call is refused with a retryable view_building error:
//
//   - removal (untrack_repository, forget_checkout) would depend on
//     discovering the very checkout it removes, and no amount of retrying a
//     removal makes that checkout easier to discover;
//   - explain_view exists to say why a path cannot be served, so refusing it
//     for the reason it was called to report leaves nothing to diagnose with.
//
// A read that answers off the graph does NOT belong here, however convenient:
// serving it through an unbound cwd would answer from the wrong corpus.
func viewlessCatalogTool(name string) bool {
	switch name {
	case "untrack_repository", "forget_checkout", "explain_view":
		return true
	default:
		return false
	}
}

// Catalog lookup must not depend on a ready corpus listing its repository:
// that is precisely the missing state a recovery request is meant to repair.
//
// The folder of the returned checkout is what the request may read, so a
// linked worktree is returned only after verifyCheckoutFolder.
func (s *Server) registeredCheckoutForPath(ctx context.Context, path string) (store_sqlite.Checkout, bool, error) {
	// SetMaterializer is optional: a backend without a catalog leaves the
	// server none, and every request stays on the base corpus.
	if s.materializer == nil {
		return store_sqlite.Checkout{}, false, nil
	}
	checkout, found, err := graphview.RegisteredCheckoutForPath(ctx, s.materializer.Catalog, path)
	if err != nil || !found {
		return checkout, found, err
	}
	if err := s.verifyCheckoutFolder(checkout); err != nil {
		return store_sqlite.Checkout{}, false, err
	}
	return checkout, true, nil
}

// verifyCheckoutFolder refuses a stored checkout whose folder does not name
// its worktree entry, or is too broad (indexer.VerifyCheckoutFolder). It runs
// where a request selects a checkout, because the selected folder joins the
// roots the request may read, and a row can be older than the check.
func (s *Server) verifyCheckoutFolder(checkout store_sqlite.Checkout) error {
	if err := indexer.VerifyCheckoutFolder(s.configManager, checkout); err != nil {
		return graphview.WrapViewError(graphview.CodeCheckoutInaccessible,
			fmt.Sprintf("checkout %q is not served from %s", checkout.CheckoutID, checkout.RootPath), err)
	}
	return nil
}

// checkoutForAbsoluteFilter finds the registered checkout an absolute path
// filter names. The indexed seeks run first. The alias-aware pass lists every
// family's checkouts, so it runs only for a path inside the searched view
// (inView) or a tracked repository, where a checkout registered under a
// symlinked root can own it: a repository-relative "/pkg/sub" never reaches it.
func (s *Server) checkoutForAbsoluteFilter(ctx context.Context, path string, inView bool) (store_sqlite.Checkout, bool, error) {
	if s.materializer == nil {
		return store_sqlite.Checkout{}, false, nil
	}
	checkout, found, err := graphview.LexicalCheckoutForPath(ctx, s.materializer.Catalog, path)
	if err != nil || found || (!inView && (s.multiIndexer == nil || s.multiIndexer.RepoForFile(path) == "")) {
		return checkout, found, err
	}
	return graphview.AliasedCheckoutForPath(ctx, s.materializer.Catalog, path)
}

// routedCheckoutForPath reports whether path resolves inside a *routed* linked
// checkout — a registered worktree whose composed-view route is ready to serve —
// rather than merely one that happens to be registered. A routed checkout is a
// working copy of a tracked repository the request can genuinely serve, so an
// absolute path into it stays inside the indexed corpus even without a view
// selector. It reuses registeredCheckoutForPath for the canonical-path
// resolution (including the macOS /var -> /private alias normalization) and
// additionally requires a ready route, so an unrouted or mid-build checkout is
// still refused rather than silently served out of an incomplete state. A nil
// materializer or a catalog read failure fail closed: they report "not routed",
// so the guard refuses rather than admits.
func (s *Server) routedCheckoutForPath(ctx context.Context, path string) (store_sqlite.Checkout, bool, error) {
	if s.materializer == nil || s.materializer.Catalog == nil {
		return store_sqlite.Checkout{}, false, nil
	}
	checkout, found, err := s.registeredCheckoutForPath(ctx, path)
	if err != nil || !found {
		return checkout, false, err
	}
	route, ready, err := s.materializer.Catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	if err != nil {
		return checkout, false, err
	}
	return checkout, ready && graphview.RouteReady(route), nil
}

// registeredWorktreeSelector shares exact-root matching between control and
// graph requests. In particular, a new nested worktree cannot resolve to its
// already registered parent while discovery is still pending.
func (s *Server) registeredWorktreeSelector(ctx context.Context, selector graphview.Selector) (store_sqlite.Checkout, error) {
	var checkout store_sqlite.Checkout
	var found bool
	var err error
	subject := selector.CheckoutID
	if selector.Path != "" {
		subject = selector.Path
		root := canonicalWorktreeSelectorRoot(selector.Path)
		checkout, found, err = s.checkoutForRequestPath(ctx, root)
		if err == nil && found {
			found = pathkey.EqualPaths(root, canonicalWorktreeSelectorRoot(checkout.RootPath))
		}
	} else {
		checkout, found, err = s.materializer.Catalog.GetCheckout(ctx, selector.CheckoutID)
	}
	if err != nil {
		return checkout, graphview.WrapViewError(graphview.CodeCheckoutInaccessible, fmt.Sprintf("read checkout %q", subject), err)
	}
	if found {
		// A path selector was checked by its lookup.
		if selector.Path == "" {
			err = s.verifyCheckoutFolder(checkout)
		}
		return checkout, err
	}
	if selector.Path == "" && filepath.IsAbs(selector.CheckoutID) {
		return checkout, graphview.NewViewError(graphview.CodeInvalidViewSelector,
			fmt.Sprintf("view.checkout_id expects a registered identifier, not a filesystem path; use view:{kind:\"worktree\",path:%q} or workspace(operation:\"checkouts\") to find its checkout_id", selector.CheckoutID))
	}
	if selector.Path != "" {
		return checkout, graphview.NewViewError(graphview.CodeCheckoutInaccessible,
			fmt.Sprintf("no registered worktree root matches path %q; supply the worktree root, and if automatic discovery is pending inspect workspace(operation:\"checkouts\") and retry", selector.Path))
	}
	return checkout, graphview.NewViewError(graphview.CodeCheckoutInaccessible,
		fmt.Sprintf("checkout %q is not registered; use view.path for a filesystem path or workspace(operation:\"checkouts\") to find its checkout_id", selector.CheckoutID))
}

// checkoutControlPath reads the reindex selector before facade lowering. The
// legacy handler still validates the complete lowered path and paths arguments.
func checkoutControlPath(req *mcp.CallToolRequest) string {
	if path := req.GetString("path", ""); path != "" {
		return path
	}
	for _, container := range []string{"arguments", "options"} {
		fields, _ := req.GetArguments()[container].(map[string]any)
		if path, _ := fields["path"].(string); path != "" {
			return path
		}
	}
	return ""
}

func (s *Server) resolveCheckoutControlScope(ctx context.Context, selector graphview.Selector, req *mcp.CallToolRequest) (*checkoutControlScope, error) {
	var reindexPath string
	if selector.Kind == graphview.SelectorAuto && s.checkoutControlOperation(req) == "reindex_repository" {
		reindexPath = checkoutControlPath(req)
	}
	return s.lookupCheckoutControlScope(ctx, selector, reindexPath)
}

// A continuation already has a checkout ID. Only a reindex request can
// override automatic CWD selection with a path from tool arguments.
func (s *Server) lookupCheckoutControlScope(ctx context.Context, selector graphview.Selector, reindexPath string) (*checkoutControlScope, error) {
	if s.materializer == nil || s.materializer.Catalog == nil {
		if selector.Kind == graphview.SelectorAuto {
			return nil, nil
		}
		return nil, graphview.NewViewError(graphview.CodeCapabilityUnavailable, "checkout control requires a checkout catalog")
	}
	var checkout store_sqlite.Checkout
	var found bool
	var err error
	switch selector.Kind {
	case graphview.SelectorWorktree:
		checkout, err = s.registeredWorktreeSelector(ctx, selector)
		found = err == nil
	case graphview.SelectorAuto:
		path := SessionCWDFromContext(ctx)
		if reindexPath != "" {
			path, err = s.checkoutControlReindexPath(ctx, path, reindexPath)
			if err != nil {
				return nil, err
			}
		}
		if path == "" {
			return nil, nil
		}
		checkout, found, err = s.checkoutForRequestPath(ctx, canonicalWorktreeSelectorRoot(path))
	case graphview.SelectorBase:
		return nil, graphview.NewViewError(graphview.CodeViewReadOnly, "base graph selectors do not select a working tree; use an explicit worktree view for checkout recovery, receipts, or working-tree change detection")
	default:
		return nil, graphview.NewViewError(graphview.CodeViewReadOnly, "checkout controls require a live checkout; immutable ref and commit views cannot be recovered or inspected as a working tree")
	}
	if err != nil {
		return nil, err
	}
	if !found {
		if selector.Kind == graphview.SelectorAuto {
			return nil, nil
		}
		return nil, graphview.NewViewError(graphview.CodeCheckoutInaccessible, "the selected checkout is not registered")
	}
	if err := s.checkoutInSessionScope(ctx, checkout); err != nil {
		return nil, err
	}
	scope := &checkoutControlScope{
		Checkout: checkout, RepoPrefix: s.repoPrefixForCheckout(ctx, checkout), Selector: selector,
		CheckoutScoped:        checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic || selector.Kind == graphview.SelectorWorktree,
		SelectedAutomatically: selector.Kind == graphview.SelectorAuto,
	}
	if selector.Kind == graphview.SelectorAuto {
		scope.Selector = graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: checkout.CheckoutID}
	}
	route, present, err := s.materializer.Catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	if err != nil {
		return nil, graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "read checkout control route", err)
	}
	if present {
		scope.Route = &route
		scope.GraphID = route.GraphID
	}
	if scope.GraphID == "" {
		graphs, graphErr := s.materializer.Catalog.ListDedicatedGraphs(ctx, checkout.FamilyID)
		if graphErr != nil {
			return nil, graphErr
		}
		for _, graph := range graphs {
			if graph.RepoPrefix == scope.RepoPrefix {
				scope.GraphID = graph.GraphID
				break
			}
		}
	}
	return scope, nil
}

func (s *Server) checkoutControlReindexPath(ctx context.Context, cwd, path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	if cwd != "" {
		if checkout, found, err := s.checkoutForRequestPath(ctx, canonicalWorktreeSelectorRoot(cwd)); err != nil {
			return "", err
		} else if found && graphview.ServesAutomaticView(checkout) {
			view := viewPathRoot{root: checkout.RootPath, repoPrefix: s.repoPrefixForCheckout(ctx, checkout)}
			switch c := classifyViewPath(s.repoPrefixesSnapshot(), view, cwd, s.primaryRootForView(view), path, true, true); c.kind {
			case viewPathEscaped:
				return "", graphview.NewViewError(graphview.CodeSelectorOutOfScope, "reindex path is outside the selected checkout")
			case viewPathWorktreeRelative, viewPathTrackedOwn:
				return filepath.Join(checkout.RootPath, filepath.FromSlash(c.rel)), nil
			case viewPathTrackedForeign:
				if root, ok := s.multiIndexer.RepoRoot(c.repoPrefix); ok {
					return filepath.Join(root, filepath.FromSlash(c.rel)), nil
				}
			}
		}
	}
	if s.multiIndexer != nil {
		if root, ok := s.multiIndexer.RepoRoot(path); ok {
			return root, nil
		}
	}
	if cwd != "" {
		return filepath.Join(cwd, path), nil
	}
	return path, nil
}

func (s *Server) validateCheckoutRepoSelector(ctx context.Context, scope *checkoutControlScope, selector string) error {
	if scope.validateRepoSelector(selector) == nil || s.selectorMatchesViewRoot(ctx, viewPathRoot{root: scope.Checkout.RootPath, repoPrefix: scope.RepoPrefix}, selector, false) {
		return nil
	}
	return graphview.NewViewError(graphview.CodeSelectorConflict, "repository selector conflicts with the selected checkout")
}

func (s *Server) normalizeAndValidateReindexPaths(ctx context.Context, scope *checkoutControlScope, pathArg string, paths []string) ([]string, error) {
	if !scope.CheckoutScoped {
		return paths, scope.validateReindexPaths(pathArg, paths)
	}
	view := viewPathRoot{root: scope.Checkout.RootPath, repoPrefix: scope.RepoPrefix}
	canonRel := func(raw, msg string) (string, error) {
		c := s.classifyViewPath(ctx, view, raw, true)
		if c.kind == viewPathEscaped || c.kind == viewPathTrackedForeign {
			return "", graphview.NewViewError(graphview.CodeSelectorOutOfScope, msg)
		}
		return c.rel, nil
	}
	if pathArg != "" {
		var err error
		if pathArg, err = canonRel(pathArg, "reindex path is outside the selected checkout"); err != nil {
			return nil, err
		}
	}
	if len(paths) > 0 {
		out := make([]string, len(paths))
		for i, p := range paths {
			rel, err := canonRel(p, "reindex paths must remain inside the selected checkout")
			if err != nil {
				return nil, err
			}
			if out[i] = joinRepoPrefix(scope.RepoPrefix, rel); out[i] == "" {
				out[i] = "."
			}
		}
		paths = out
	}
	return paths, scope.validateReindexPaths(pathArg, paths)
}

func (scope *checkoutControlScope) validateRepoSelector(selector string) error {
	if selector == "" || selector == scope.RepoPrefix || pathkey.EqualPaths(canonicalWorktreeSelectorRoot(selector), canonicalWorktreeSelectorRoot(scope.Checkout.RootPath)) {
		return nil
	}
	return graphview.NewViewError(graphview.CodeSelectorConflict, "repository selector conflicts with the selected checkout")
}

func (scope *checkoutControlScope) validateReindexPaths(path string, paths []string) error {
	root, err := checkoutControlCanonicalPath(scope.Checkout.RootPath)
	if err != nil {
		return graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "resolve selected checkout root", err)
	}
	if path != "" && path != scope.RepoPrefix {
		if !filepath.IsAbs(path) {
			path = filepath.Join(scope.Checkout.RootPath, path)
		}
		resolved, err := checkoutControlCanonicalPath(path)
		if err != nil || !pathContainedIn(resolved, root) {
			return graphview.NewViewError(graphview.CodeSelectorOutOfScope, "reindex path is outside the selected checkout")
		}
	}
	for _, path := range paths {
		if scope.RepoPrefix != "" && path == scope.RepoPrefix {
			path = ""
		} else if scope.RepoPrefix != "" {
			path = strings.TrimPrefix(path, scope.RepoPrefix+"/")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(scope.Checkout.RootPath, path)
		}
		resolved, err := checkoutControlCanonicalPath(path)
		if err != nil || !pathContainedIn(resolved, root) {
			return graphview.NewViewError(graphview.CodeSelectorOutOfScope, "reindex paths must remain inside the selected checkout")
		}
	}
	return nil
}

// Resolve the longest existing ancestor, so aliases remain valid for new files
// while a nonexistent child of an escaping symlink is still refused.
func checkoutControlCanonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	ancestor := abs
	for {
		if _, err := os.Lstat(ancestor); err == nil {
			resolved, err := filepath.EvalSymlinks(ancestor)
			if err != nil {
				return "", err
			}
			rel, err := filepath.Rel(ancestor, abs)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, rel), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", fmt.Errorf("no accessible ancestor for %q", path)
		}
		ancestor = parent
	}
}

// A catalog's containing parent is not authority for a newly created nested
// checkout that discovery has not registered yet. Fail closed until that
// checkout has its own identity rather than recovering the parent's graph.
func checkoutControlRootOwnsPath(root, path string) error {
	root, rootErr := checkoutControlCanonicalPath(root)
	path, pathErr := checkoutControlCanonicalPath(path)
	if rootErr != nil || pathErr != nil || !pathContainedIn(path, root) {
		return graphview.NewViewError(graphview.CodeCheckoutInaccessible, "checkout control path cannot be resolved inside its registered root")
	}
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		path = filepath.Dir(path)
	}
	for path != root {
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			return graphview.NewViewError(graphview.CodeCheckoutInaccessible, "the selected nested checkout is not registered yet; automatic discovery must establish its identity before checkout controls can run")
		} else if !os.IsNotExist(err) {
			return graphview.WrapViewError(graphview.CodeCheckoutInaccessible, "inspect checkout control path", err)
		}
		path = filepath.Dir(path)
	}
	return nil
}

func (s *Server) attachCheckoutControlScope(ctx context.Context, res *mcp.CallToolResult) *mcp.CallToolResult {
	scope := checkoutControlFromContext(ctx)
	if scope == nil || res == nil {
		return res
	}
	// Identity metadata deliberately carries no `exact:true` graph claim.
	return mergeResultMeta(res, map[string]any{"checkout_scope": map[string]any{
		"checkout_id": scope.Checkout.CheckoutID, "incarnation": scope.Checkout.Incarnation,
		"repo": scope.RepoPrefix, "root": scope.Checkout.RootPath, "graph_id": scope.GraphID,
		"state": string(scope.Checkout.State),
	}})
}
