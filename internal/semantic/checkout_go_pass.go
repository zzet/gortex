package semantic

import (
	"context"
	"errors"
	"slices"
)

// GoPassState is how the selected Go provider's pass over a checkout's working
// copy ended. The rest of the report cannot tell: Ran also lists Go when only
// a supplemental provider covered it, and Partial is set by any provider.
type GoPassState string

const (
	// GoPassNotRequired: no Go pass was due. The generation carries no Go
	// worth enriching, or no available eager provider holds the Go slot (no
	// toolchain, go-types turned off, Go left to the LSP router).
	GoPassNotRequired GoPassState = ""
	// GoPassFinished includes a degraded pass: packages that do not load
	// would not load in a second pass either.
	GoPassFinished GoPassState = "finished"
	// GoPassCanceled: the pass was stopped from outside, or never started.
	GoPassCanceled GoPassState = "canceled"
	// GoPassTimedOut: the pass used up its own time.
	GoPassTimedOut GoPassState = "timed_out"
	// GoPassRefused: the workspace cap did not admit the pass.
	GoPassRefused GoPassState = "refused"
	// GoPassFailed: the provider ended with an error of its own.
	GoPassFailed GoPassState = "failed"
)

// checkoutPassEvidence is what one working-copy pass keeps about its providers
// beside the public results.
type checkoutPassEvidence struct {
	terminalErrors []error
	// goProvider is the provider whose pass goPass describes, nil when none
	// is due.
	goProvider Provider
	goPass     GoPassState
}

// checkoutGoProvider returns the provider a pass over languages owes its Go
// facts to, nil when it owes none.
func (m *Manager) checkoutGoProvider(languages []string) Provider {
	if !slices.Contains(languages, "go") {
		return nil
	}
	if provider := m.ProviderForLanguage("go"); provider != nil && provider.Available() {
		return provider
	}
	return nil
}

// noteTerminalError keeps the error a drained provider returned.
func (e *checkoutPassEvidence) noteTerminalError(err error) {
	if e != nil && err != nil {
		e.terminalErrors = append(e.terminalErrors, err)
	}
}

// noteEnd records how provider's pass ended when it is the Go pass.
func (e *checkoutPassEvidence) noteEnd(ctx context.Context, provider Provider, result *EnrichResult, err error) {
	if e != nil && e.goProvider != nil && provider == e.goProvider {
		e.goPass = goPassEnd(ctx, result, err)
	}
}

// goPassEnd classifies a pass by its context as well as its error: a killed
// `go list` reports its own exit, not the deadline that killed it.
func goPassEnd(ctx context.Context, result *EnrichResult, err error) GoPassState {
	partial := result != nil && result.Partial
	unresponsive := result != nil && result.Unresponsive
	switch cause := context.Cause(ctx); {
	case err == nil && !partial && !unresponsive:
		return GoPassFinished
	case errors.Is(err, context.DeadlineExceeded), errors.Is(cause, context.DeadlineExceeded):
		return GoPassTimedOut
	case errors.Is(err, context.Canceled), cause != nil:
		return GoPassCanceled
	case err == nil && partial:
		// Cut by the provider's own, narrower deadline.
		return GoPassTimedOut
	}
	return GoPassFailed
}
