package semantic

import "context"

// CheckoutClosurePreparer is implemented by a compiler-backed provider that
// can run a coming checkout pass's dependency-closure listing ahead of the
// pass, while the files it will read are still being written. Preparation
// never writes facts; the pass still validates whatever it finds against the
// files it reads.
type CheckoutClosurePreparer interface {
	// PrepareCheckoutClosure lists, for a pass with the given scope over files
	// (absolute paths under root), the closure the checkout's retained state
	// has not listed yet. It blocks for the listing and returns an outcome
	// code (listed, warm, busy, disabled, ... or ineligible_<reason>).
	PrepareCheckoutClosure(ctx context.Context, root string, files []string, scope CheckoutCompilerScope) string
}

type settledCheckoutSourcesKey struct{}

// WithSettledCheckoutSources marks a preparation whose files are already on
// disk, for a build that only waits for its turn. ctx must end with that build:
// a provider may queue the preparation behind others instead of dropping it,
// and keeps its result until the build's pass takes it or ctx ends.
func WithSettledCheckoutSources(ctx context.Context) context.Context {
	return context.WithValue(ctx, settledCheckoutSourcesKey{}, ctx)
}

// SettledCheckoutSources returns the context WithSettledCheckoutSources marked,
// or nil when ctx carries no mark.
func SettledCheckoutSources(ctx context.Context) context.Context {
	build, _ := ctx.Value(settledCheckoutSourcesKey{}).(context.Context)
	return build
}

// PrepareCheckoutClosure asks the coming Go checkout pass's eligible providers
// to prepare its closure. It returns each asked provider's outcome by name,
// or nil when no provider prepares.
func (m *Manager) PrepareCheckoutClosure(ctx context.Context, root string, files []string, scope CheckoutCompilerScope) map[string]string {
	if m == nil || root == "" || len(files) == 0 || !m.beginPass() {
		return nil
	}
	defer m.endPass()
	ctx, cancel := m.passContext(ctx)
	defer cancel()

	// The coordinator supplies the waiting batches' Go files. Use the same
	// arbitration as the pass without constructing a router-backed provider.
	providers, _ := m.CheckoutPreparationProviders("go")
	var out map[string]string
	for _, provider := range providers {
		preparer, ok := provider.(CheckoutClosurePreparer)
		if !ok || !provider.Available() {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if out == nil {
			out = map[string]string{}
		}
		out[provider.Name()] = preparer.PrepareCheckoutClosure(ctx, root, files, scope)
	}
	return out
}
