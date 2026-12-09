package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/semantic"
)

type startupWindowProvider struct {
	semantic.Provider
	open int
}

func (p *startupWindowProvider) BeginStartupWarmup() func() {
	p.open++
	return func() { p.open-- }
}

func TestStartupCompilerWindowOpensEveryProviderWindowOnce(t *testing.T) {
	first, second := &startupWindowProvider{}, &startupWindowProvider{}
	var plain semantic.Provider = struct{ semantic.Provider }{}
	end := beginStartupCompilerWindow([]semantic.Provider{first, plain, second})
	require.Equal(t, 1, first.open)
	require.Equal(t, 1, second.open)
	end()
	end() // the early release after the base join and the deferred one
	require.Zero(t, first.open)
	require.Zero(t, second.open)
	beginStartupCompilerWindow(nil)() // no providers: nothing to end
}
