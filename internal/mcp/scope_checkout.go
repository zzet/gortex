package mcp

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// scopeForAutomaticCheckout resolves a working directory inside a registered
// automatic checkout — a worktree added after the family was indexed, whose
// files no repository entry of its own covers. The folder may also sit inside
// another tracked repository (for example repo/.worktrees/feature); the
// checkout still belongs to its own family, so sessionScope asks this lookup
// before the folder-containment lookup.
//
// Such a checkout is not a repository of its own: it is served from its
// family's primary base graph, which is exactly what its routed view composes
// over. In scope terms it therefore occupies the primary's repository, and the
// binding it gets here is the binding that repository's own root produces —
// same workspace slug, same project, same home repo. The ceiling gains no
// revision dimension: a checkout narrows what a request READS, never what it
// is permitted to reach.
//
// The catalog lookup is the one view selection itself uses
// (graphview.CheckoutForPath over the same families), so a session cannot bind
// its scope to one checkout and read through another.
//
// ok is false when no view catalog is wired, when the path lies in no
// registered checkout, when the checkout is not one the shared lane answers
// for, or when its family's primary is not a tracked repository. Every one of
// those leaves the caller on the fail-closed path it took before.
func (s *Server) scopeForAutomaticCheckout(ctx context.Context, cwd string) (workspaceID, projectID, repoPrefix string, ok bool) {
	workspaceID, projectID, repoPrefix, ok, _ = s.scopeForAutomaticCheckoutChecked(ctx, cwd)
	return workspaceID, projectID, repoPrefix, ok
}

func (s *Server) scopeForAutomaticCheckoutChecked(ctx context.Context, cwd string) (workspaceID, projectID, repoPrefix string, ok bool, err error) {
	return s.scopeForAutomaticCheckoutWithPrefix(ctx, cwd, s.repoPrefixForCheckoutChecked)
}

func (s *Server) scopeForAutomaticCheckoutWithPrefix(ctx context.Context, cwd string, lookup func(context.Context, store_sqlite.Checkout) (string, error)) (workspaceID, projectID, repoPrefix string, ok bool, err error) {
	if s == nil || s.multiIndexer == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return "", "", "", false, nil
	}
	checkout, found, err := s.checkoutForRequestPath(ctx, cwd)
	if err != nil {
		// A catalog that cannot be read leaves the cwd unresolved, which is
		// the fail-closed answer — never a wider one.
		if s.logger != nil {
			s.logger.Debug("session scope: could not bind the cwd to a checkout", zap.Error(err))
		}
		return "", "", "", false, err
	}
	if !found || !graphview.ServesAutomaticView(checkout) {
		return "", "", "", false, nil
	}
	prefix, err := lookup(ctx, checkout)
	if err != nil {
		return "", "", "", false, err
	}
	if prefix == "" {
		return "", "", "", false, nil
	}
	root, known := s.multiIndexer.RepoRoot(prefix)
	if !known {
		return "", "", "", false, nil
	}
	workspaceID, projectID, repoPrefix, ok = s.multiIndexer.ScopeForCWD(root)
	return workspaceID, projectID, repoPrefix, ok, nil
}

// CheckoutServesCWD reports whether a working directory binds to a registered
// checkout this server can scope a session to.
//
// It is the admission question the daemon's dispatcher asks before handing a
// frame over, and it answers from scopeForAutomaticCheckout so the gate and
// the scope behind it cannot disagree: a cwd admitted here is one sessionScope
// binds to the family's primary, and a cwd refused here is one it would have
// left unresolved.
func (s *Server) CheckoutServesCWD(ctx context.Context, cwd string) bool {
	ok, _ := s.CheckoutServesCWDChecked(ctx, cwd)
	return ok
}

// CheckoutServesCWDChecked distinguishes an unknown checkout from transient
// catalog/discovery contention. Both remain unadmitted, but a daemon must tell
// the caller to retry the latter rather than incorrectly suggest tracking it.
// No pending observation is treated as a scoped or ready checkout.
func (s *Server) CheckoutServesCWDChecked(ctx context.Context, cwd string) (bool, error) {
	_, _, _, ok, err := s.scopeForAutomaticCheckoutChecked(ctx, cwd)
	return ok, err
}

// automaticCheckoutRegistered reports whether the catalog registers cwd as an
// automatic checkout. Callers ask only after the checkout failed to resolve:
// it is not ready, or its family's primary is not registered yet. The folder
// belongs to that family, so the enclosing repository must not answer for it
// in the meantime.
func (s *Server) automaticCheckoutRegistered(ctx context.Context, cwd string) bool {
	if s == nil || s.multiIndexer == nil || s.materializer == nil || s.materializer.Catalog == nil {
		return false
	}
	checkout, found, err := s.checkoutForRequestPath(ctx, cwd)
	return err == nil && found && checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic
}

// CheckoutAdmissionFailure preserves the dispatcher's existing error
// classification for both initialize guidance and graph-call refusals.
func CheckoutAdmissionFailure(err error) (code string, retryable bool) {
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

// CheckoutAdmissionInstructionsFor is CheckoutAdmissionInstructions on the
// base the session's own initialize chose, for the daemon's rewrite.
func (s *Server) CheckoutAdmissionInstructionsFor(ctx context.Context, cwd string, err error) string {
	return CheckoutAdmissionInstructions(cwd, err, instructionsBase(s.effectiveSessionPolicy(ctx)))
}
