package semantic

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type preparationSupplemental struct{ *mockProvider }

func (*preparationSupplemental) Supplemental() bool { return true }

func TestCheckoutPreparationProvidersMatchesDispatchWithoutSpawning(t *testing.T) {
	m := NewManager(Config{Enabled: true, EagerLSP: true}, zap.NewNop())
	goProvider := &mockProvider{name: "go", languages: []string{"go"}, available: true}
	jsSupplemental := &preparationSupplemental{&mockProvider{name: "js-extra", languages: []string{"javascript"}, available: true}}
	m.RegisterProvider(goProvider)
	m.RegisterProvider(jsSupplemental)
	router := &fakeRouter{specs: []string{"gopls", "python"}, languages: map[string][]string{"gopls": {"go"}, "python": {"python"}}}
	m.SetLSPRouter(router)
	providers, known := m.CheckoutPreparationProviders("go")
	require.True(t, known)
	require.Equal(t, []Provider{goProvider}, providers, "unrelated supplemental and shadowed router do not execute")
	providers, known = m.CheckoutPreparationProviders("javascript")
	require.True(t, known)
	require.Equal(t, []Provider{jsSupplemental}, providers, "supplemental dispatch is real work even without arbitration winner")
	_, known = m.CheckoutPreparationProviders("python")
	require.False(t, known, "router-only runtime provider has unknown admission")
	providers, known = m.CheckoutPreparationProviders("ruby")
	require.True(t, known)
	require.Empty(t, providers)
	for _, call := range router.calls {
		require.NotContains(t, call, "ProviderForSpec", "eligibility never instantiates a server")
	}
	m.config.EagerLSP = false
	providers, known = m.CheckoutPreparationProviders("python")
	require.True(t, known)
	require.Empty(t, providers, "lazy router is not checkout enrichment work")
	m.config.CheckoutLSP = "off"
	providers, known = m.CheckoutPreparationProviders("go")
	require.True(t, known)
	require.Empty(t, providers)
}

type closureListingProvider struct {
	*mockProvider
	supplemental bool
	list         func(context.Context) string
}

func (p *closureListingProvider) Supplemental() bool { return p.supplemental }

func (p *closureListingProvider) PrepareCheckoutClosure(ctx context.Context, _ string, _ []string, _ CheckoutCompilerScope) string {
	return p.list(ctx)
}

func TestPrepareCheckoutClosureUsesCheckoutSelection(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		disabled, unavailable bool
		competing, extra      bool
		want                  bool
	}{
		{name: "disabled", disabled: true},
		{name: "unavailable", unavailable: true},
		{name: "lost arbitration", competing: true},
		{name: "winner", want: true},
		{name: "supplemental", competing: true, extra: true, want: true},
		{name: "disabled supplemental", disabled: true, extra: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(Config{Enabled: true, Providers: []ProviderConfig{
				{Name: "go-types", Languages: []string{"go"}, Priority: 2, Enabled: !tc.disabled},
				{Name: "preferred", Languages: []string{"go"}, Priority: 1, Enabled: true},
			}}, zap.NewNop())
			calls := 0
			m.RegisterProvider(&closureListingProvider{
				mockProvider: &mockProvider{name: "go-types", languages: []string{"go"}, available: !tc.unavailable},
				supplemental: tc.extra,
				list: func(context.Context) string {
					calls++
					return "listed"
				},
			})
			if tc.competing {
				m.RegisterProvider(&mockProvider{name: "preferred", languages: []string{"go"}, available: true})
			}
			prepare := func() map[string]string {
				return m.PrepareCheckoutClosure(t.Context(), "/repo", []string{"/repo/main.go"}, CheckoutCompilerScope{HandleRoots: true, TypecheckCache: true})
			}
			got := prepare()
			require.NoError(t, m.Close())
			require.Nil(t, prepare(), "a closed manager cannot admit a listing")
			if tc.want {
				require.Equal(t, 1, calls)
				require.Equal(t, "listed", got["go-types"])
			} else {
				require.Zero(t, calls)
				require.Nil(t, got)
			}
		})
	}
}

func TestPrepareCheckoutClosureCanceledAndJoinedByClose(t *testing.T) {
	m := NewManager(Config{Enabled: true}, zap.NewNop())
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m.RegisterProvider(&closureListingProvider{
		mockProvider: &mockProvider{name: "go-types", languages: []string{"go"}, available: true},
		list: func(ctx context.Context) string {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-release
			return "canceled"
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan map[string]string, 1)
	go func() {
		done <- m.PrepareCheckoutClosure(ctx, "/repo", []string{"/repo/main.go"}, CheckoutCompilerScope{})
	}()
	defer func() {
		cancel()
		close(release)
		require.NoError(t, m.Close())
		require.Equal(t, "canceled", (<-done)["go-types"])
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("listing did not start")
	}
	closed := m.BeginClose()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("manager shutdown did not cancel its listing")
	}
	select {
	case <-closed:
		t.Fatal("shutdown completed while the listing was still running")
	default:
	}
}
