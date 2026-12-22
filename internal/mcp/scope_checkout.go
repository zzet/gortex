package mcp

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

type cwdScope struct {
	workspaceID string
	projectID   string
	repoPrefix  string
	resolved    bool
}

type automaticCheckoutScope struct {
	cwdScope
	registered bool
	checkoutID string
}

type UnsafeCWDAdmissionError struct {
	Path   string
	Reason string
}

func (e *UnsafeCWDAdmissionError) Error() string {
	return fmt.Sprintf("session cwd %s is too broad: %s", e.Path, e.Reason)
}

// blocksEnclosingScope keeps a registered checkout separate from its enclosing
// repository. A catalog error cannot prove a descendant belongs to the tracked
// root, since the descendant could be a checkout whose marker is gone. An exact
// root or a folder containing a tracked root has independent scope evidence.
func (s *Server) blocksEnclosingScope(cwd string, tracked cwdScope, checkout automaticCheckoutScope, err error) bool {
	if tracked.repoPrefix == "" {
		return false
	}
	if checkout.registered {
		return true
	}
	var unowned unownedNestedPathError
	if err == nil || errors.As(err, &unowned) {
		return false
	}
	root, found := s.multiIndexer.RepoRoot(tracked.repoPrefix)
	return !found || !pathkey.CanonicalHasPathPrefix(root, cwd)
}

func (s *Server) isTrackedRepoRoot(cwd, prefix string) bool {
	if cwd == "" || prefix == "" || s.multiIndexer == nil {
		return false
	}
	root, found := s.multiIndexer.RepoRoot(prefix)
	return found && (pathkey.EqualPaths(cwd, root) ||
		pathkey.EqualPaths(pathkey.CanonicalExistingRoot(cwd), pathkey.CanonicalExistingRoot(root)))
}

// scopeForAutomaticCheckoutChecked resolves an automatic checkout to the
// workspace, project, and repo of its family primary. A registration that
// cannot yet serve a scope still owns the directory, even when it is nested
// under another tracked repository.
func (s *Server) scopeForAutomaticCheckoutChecked(ctx context.Context, cwd string) (automaticCheckoutScope, error) {
	return s.scopeForAutomaticCheckoutWithPrefix(ctx, cwd, s.repoPrefixForCheckoutChecked)
}

func (s *Server) scopeForAutomaticCheckoutWithPrefix(ctx context.Context, cwd string, lookup func(context.Context, store_sqlite.Checkout) (string, error)) (automaticCheckoutScope, error) {
	if s == nil || s.multiIndexer == nil {
		return automaticCheckoutScope{}, nil
	}
	if s.materializer == nil || s.materializer.Catalog == nil {
		// A backend without a checkout catalog gets its scope from the tracked
		// repository registry. Read failures on configured catalogs surface below.
		return automaticCheckoutScope{}, nil
	}
	checkout, found, err := s.checkoutForRequestPath(ctx, cwd)
	if err != nil {
		if s.logger != nil {
			s.logger.Debug("session scope: could not bind the cwd to a checkout", zap.Error(err))
		}
		return automaticCheckoutScope{}, err
	}
	if !found {
		return automaticCheckoutScope{}, nil
	}
	return s.scopeForRegisteredCheckout(ctx, checkout, lookup)
}

// scopeForRegisteredCheckout uses the same checkout record for readiness and
// ownership. Resolving the family prefix may still need a separate lookup.
func (s *Server) scopeForRegisteredCheckout(ctx context.Context, checkout store_sqlite.Checkout, lookup func(context.Context, store_sqlite.Checkout) (string, error)) (automaticCheckoutScope, error) {
	scope := automaticCheckoutScope{
		registered: checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic,
		checkoutID: checkout.CheckoutID,
	}
	if !graphview.ServesAutomaticView(checkout) {
		return scope, nil
	}
	prefix, err := lookup(ctx, checkout)
	if err != nil || prefix == "" {
		return scope, err
	}
	if root, known := s.multiIndexer.RepoRoot(prefix); known {
		scope.cwdScope = s.trackedScopeForCWD(root)
	}
	return scope, nil
}

// checkoutRouteReady reports whether checkoutID currently has a ready route in
// the catalog. Called only on the initialize-instructions path so per-frame
// admission probes pay no extra catalog read.
func (s *Server) checkoutRouteReady(ctx context.Context, checkoutID string) bool {
	if checkoutID == "" || s == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return false
	}
	route, routed, err := s.materializer.Catalog.GetCheckoutRoute(ctx, checkoutID)
	return err == nil && routed && graphview.RouteReady(route)
}

// CheckoutServesCWD reports whether a working directory binds to a registered
// automatic checkout and can be admitted to its family's scope.
func (s *Server) CheckoutServesCWD(ctx context.Context, cwd string) bool {
	ok, _ := s.CheckoutServesCWDChecked(ctx, cwd)
	return ok
}

// CheckoutServesCWDChecked distinguishes an unknown checkout from transient
// catalog/discovery contention. Both remain unadmitted, but a daemon must tell
// the caller to retry the latter rather than incorrectly suggest tracking it.
func (s *Server) CheckoutServesCWDChecked(ctx context.Context, cwd string) (bool, error) {
	scope, err := s.scopeForAutomaticCheckoutChecked(ctx, cwd)
	return scope.resolved, err
}

// CheckoutAdmissionFailure preserves the dispatcher's existing error
// classification for both initialize guidance and graph-call refusals.
func CheckoutAdmissionFailure(err error) (code string, retryable bool) {
	var unsafeCWD *UnsafeCWDAdmissionError
	if errors.As(err, &unsafeCWD) {
		return "cwd_too_broad", false
	}
	var committed interface{ Committed() bool }
	if errors.As(err, &committed) && committed.Committed() {
		return "checkout_inaccessible", false
	}
	if errors.Is(err, indexer.ErrCheckoutMutationBusy) || errors.Is(err, context.DeadlineExceeded) {
		return "view_building", true
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 0xff {
		case 5, 6:
			return "view_building", true
		}
	}
	return "checkout_inaccessible", false
}

// CheckoutAdmissionInstructions is shared with the daemon's initialize rewrite
// so embedded and routed sessions receive the same checked-admission text.
// A retryable failure keeps base behind a loading preamble, as a repository
// loading after a restart does: MCP clients read instructions once and the
// session keeps them after the checkout is admitted.
func CheckoutAdmissionInstructions(cwd string, err error, base string) string {
	code, retryable := CheckoutAdmissionFailure(err)
	if retryable {
		return ServerInstructionsCheckoutLoading(cwd, code) + "\n\n" + base
	}
	var unsafeCWD *UnsafeCWDAdmissionError
	if errors.As(err, &unsafeCWD) {
		return fmt.Sprintf("Gortex cannot serve %s (%s, retryable=false): %s. No graph access has been granted and a retry "+
			"will not change this. Start the session in a repository or a workspace folder instead.", cwd, code, unsafeCWD.Reason)
	}
	return fmt.Sprintf("Gortex checkout discovery is unavailable for %s (%s, retryable=%t): %v. "+
		"No graph access has been granted. Retry after discovery can complete; do not change tracking configuration to resolve this admission error.", cwd, code, retryable, err)
}

// ServerInstructionsCheckoutLoading is the preamble for a checkout whose
// admission is still pending. It claims no family membership: a retryable
// catalog error can come from a directory no tracked family owns.
func ServerInstructionsCheckoutLoading(cwd, code string) string {
	return fmt.Sprintf("Gortex is LOADING checkout %s (%s). "+
		"Graph tools return %s (retryable) until checkout discovery completes; a checkout of a tracked repository "+
		"then works in place, no reconnect is needed. Until then, retry shortly or continue with work that does not need the graph. "+
		"Do not change tracking configuration to resolve this.", cwd, code, code)
}

// ServerInstructionsCheckoutBuilding is the guidance for a registered
// checkout whose own graph is not routed yet: reads still answer, edits wait
// for the route.
func ServerInstructionsCheckoutBuilding(cwd string) string {
	return fmt.Sprintf("Gortex is BUILDING the graph for checkout %s. "+
		"Until it is ready, read tools still answer and their freshness metadata names any capability that is not current yet; "+
		"edit tools return view_building (retryable). The checkout becomes fully served in place, no reconnect is needed. "+
		"Do not change tracking configuration to resolve this.", cwd)
}

// CheckoutAdmissionInstructionsFor is CheckoutAdmissionInstructions on the
// base the session's own initialize chose, for the daemon's rewrite.
func (s *Server) CheckoutAdmissionInstructionsFor(ctx context.Context, cwd string, err error) string {
	return CheckoutAdmissionInstructions(cwd, err, instructionsBase(s.effectiveSessionPolicy(ctx)))
}
