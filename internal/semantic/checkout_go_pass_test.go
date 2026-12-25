package semantic

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// goPassProvider is an eager Go provider whose pass ends as end says.
type goPassProvider struct {
	*mockProvider
	end func(context.Context) (*EnrichResult, error)
}

func (p *goPassProvider) EnrichRepoContext(ctx context.Context, _ graph.Store, _, _ string, _ EnrichDeadlinePolicy) (*EnrichResult, error) {
	return p.end(ctx)
}

func newGoPassProvider(end func(context.Context) (*EnrichResult, error)) *goPassProvider {
	return &goPassProvider{mockProvider: &mockProvider{name: "eager-go", languages: []string{"go"}, available: true}, end: end}
}

// goPassSupplemental covers Go beside the eager provider, as the tree-sitter
// Go provider does, and always finishes.
func goPassSupplemental() Provider {
	return &preparationSupplemental{&mockProvider{name: "go-extra", languages: []string{"go"}, available: true}}
}

func enrichGoPassCheckout(t *testing.T, mgr *Manager, g graph.Store) CheckoutEnrichReport {
	t.Helper()
	report, err := mgr.EnrichCheckout(g, CheckoutEnrichRequest{
		RepoPrefix: checkoutRepo, CheckoutID: "checkout-a", Root: "/family/a", Fingerprint: "fp",
	})
	require.NoError(t, err)
	return report
}

// GoPass tells how the eager Go provider's pass ended, whatever the
// supplemental Go provider beside it did.
func TestCheckoutGoPassTellsHowTheEagerPassEnded(t *testing.T) {
	result := func(change func(*EnrichResult)) func(context.Context) (*EnrichResult, error) {
		return func(context.Context) (*EnrichResult, error) {
			r := &EnrichResult{Provider: "eager-go", Language: "go"}
			if change != nil {
				change(r)
			}
			return r, nil
		}
	}
	fails := func(err error) func(context.Context) (*EnrichResult, error) {
		return func(context.Context) (*EnrichResult, error) { return nil, err }
	}
	for _, tc := range []struct {
		name    string
		end     func(context.Context) (*EnrichResult, error)
		ceiling string
		want    GoPassState
	}{
		{name: "finished", end: result(nil), want: GoPassFinished},
		{name: "finished without a result", end: fails(nil), want: GoPassFinished},
		{name: "degraded", end: result(func(r *EnrichResult) { r.Degraded = true }), want: GoPassFinished},
		{name: "deadline error", end: fails(context.DeadlineExceeded), want: GoPassTimedOut},
		{name: "cut short by its own deadline", end: result(func(r *EnrichResult) { r.Partial = true }), want: GoPassTimedOut},
		{name: "killed at the ceiling", ceiling: "20ms", want: GoPassTimedOut,
			end: func(ctx context.Context) (*EnrichResult, error) {
				<-ctx.Done()
				return nil, errors.New("go list: signal: killed")
			}},
		{name: "ignored the ceiling past the grace window", ceiling: "20ms", want: GoPassTimedOut,
			end: func(ctx context.Context) (*EnrichResult, error) {
				<-ctx.Done()
				time.Sleep(5 * enrichCancelGrace)
				return &EnrichResult{Provider: "eager-go", Language: "go"}, nil
			}},
		{name: "canceled", end: fails(context.Canceled), want: GoPassCanceled},
		{name: "load error", end: fails(errors.New("go.mod:3: unknown directive")), want: GoPassFailed},
		{name: "panic", end: func(context.Context) (*EnrichResult, error) { panic("decoder") }, want: GoPassFailed},
		{name: "silent server", end: result(func(r *EnrichResult) { r.Unresponsive = true }), want: GoPassFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldGrace := enrichCancelGrace
			enrichCancelGrace = 20 * time.Millisecond
			t.Cleanup(func() { enrichCancelGrace = oldGrace })
			t.Setenv("GORTEX_LSP_ENRICH_TIMEOUT", tc.ceiling)
			mgr := NewManager(Config{Enabled: true}, zap.NewNop())
			t.Cleanup(func() { _ = mgr.Close() })
			mgr.RegisterProvider(newGoPassProvider(tc.end))
			mgr.RegisterProvider(goPassSupplemental())
			report := enrichGoPassCheckout(t, mgr, checkoutStore(t))
			require.Equal(t, []string{"go"}, report.Ran, "the supplemental provider covers the language")
			require.Equal(t, tc.want, report.GoPass)
		})
	}
}

// Without an available eager provider holding the Go slot no Go pass is due,
// and nothing another provider does stands for one.
func TestCheckoutGoPassNotRequired(t *testing.T) {
	timesOut := func(context.Context) (*EnrichResult, error) { return nil, context.DeadlineExceeded }
	for _, tc := range []struct {
		name   string
		config Config
		setup  func(*Manager, *checkoutCensusStore)
	}{
		{name: "only the supplemental Go provider", setup: func(*Manager, *checkoutCensusStore) {}},
		{name: "no toolchain", setup: func(m *Manager, _ *checkoutCensusStore) {
			p := newGoPassProvider(timesOut)
			p.available = false
			m.RegisterProvider(p)
		}},
		{name: "turned off by configuration",
			config: Config{Providers: []ProviderConfig{{Name: "eager-go", Languages: []string{"go"}, Enabled: false}}},
			setup:  func(m *Manager, _ *checkoutCensusStore) { m.RegisterProvider(newGoPassProvider(timesOut)) }},
		{name: "Go served by the LSP router", config: Config{EagerLSP: true}, setup: func(m *Manager, _ *checkoutCensusStore) {
			m.SetLSPRouter(&fakeRouter{specs: []string{"gopls"}, languages: map[string][]string{"gopls": {"go"}},
				providers: map[string]Provider{"gopls": newGoPassProvider(timesOut)}})
		}},
		{name: "no Go in the generation", setup: func(m *Manager, g *checkoutCensusStore) {
			m.RegisterProvider(newGoPassProvider(timesOut))
			g.rows[0].Language, g.rows[0].FilePath = "python", "src/main.py"
		}},
		{name: "enrichment switched off for checkouts", config: Config{CheckoutLSP: "off"}, setup: func(m *Manager, _ *checkoutCensusStore) {
			m.RegisterProvider(newGoPassProvider(timesOut))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.config.Enabled = true
			mgr := NewManager(tc.config, zap.NewNop())
			t.Cleanup(func() { _ = mgr.Close() })
			g := checkoutStore(t)
			tc.setup(mgr, g)
			mgr.RegisterProvider(goPassSupplemental())
			require.Equal(t, GoPassNotRequired, enrichGoPassCheckout(t, mgr, g).GoPass)
		})
	}
}

// Another language's failed pass marks the report partial and says nothing
// about Go.
func TestCheckoutGoPassIgnoresOtherLanguages(t *testing.T) {
	mgr := NewManager(Config{Enabled: true}, zap.NewNop())
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.RegisterProvider(newGoPassProvider(func(context.Context) (*EnrichResult, error) {
		return &EnrichResult{Provider: "eager-go", Language: "go"}, nil
	}))
	mgr.RegisterProvider(&mockProvider{name: "eager-py", languages: []string{"python"}, available: true,
		enrichFunc: func(graph.Store, string) (*EnrichResult, error) { return nil, context.DeadlineExceeded }})
	g := checkoutStore(t)
	g.rows = append(g.rows, graph.RepoLanguageFileCount{RepoPrefix: checkoutRepo, FilePath: "src/main.py", Language: "python", Count: 40})
	report := enrichGoPassCheckout(t, mgr, g)
	require.True(t, report.Partial)
	require.Equal(t, GoPassFinished, report.GoPass)
}

// A pass that never reached its provider did not finish either: refused by the
// workspace cap, or dispatched while the manager closes.
func TestCheckoutGoPassThatNeverStarted(t *testing.T) {
	finishes := newGoPassProvider(func(context.Context) (*EnrichResult, error) {
		return &EnrichResult{Provider: "eager-go", Language: "go"}, nil
	})
	t.Run("refused", func(t *testing.T) {
		mgr := NewManager(Config{Enabled: true, CheckoutLSPMaxWorkspaces: 1}, zap.NewNop())
		t.Cleanup(func() { _ = mgr.Close() })
		mgr.RegisterProvider(finishes)
		release, ok := mgr.CheckoutWorkspaces().Acquire("go", "/elsewhere")
		require.True(t, ok)
		g := checkoutStore(t)
		report := enrichGoPassCheckout(t, mgr, g)
		require.Equal(t, []string{"go"}, report.Starved)
		require.Equal(t, GoPassRefused, report.GoPass)
		release()
		require.Equal(t, GoPassFinished, enrichGoPassCheckout(t, mgr, g).GoPass)
	})
	t.Run("manager closed", func(t *testing.T) {
		mgr := NewManager(Config{Enabled: true}, zap.NewNop())
		mgr.RegisterProvider(finishes)
		require.NoError(t, mgr.Close())
		require.Equal(t, GoPassCanceled, enrichGoPassCheckout(t, mgr, checkoutStore(t)).GoPass)
	})
}
