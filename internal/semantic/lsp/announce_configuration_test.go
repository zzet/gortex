package lsp

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// handshakeMethods starts a real helper server for spec, closes it, and
// returns every method the server received, in order.
func handshakeMethods(t *testing.T, spec *ServerSpec, trace string) []string {
	t.Helper()
	p := NewProviderFromSpec(spec, zap.NewNop())
	require.NoError(t, p.EnsureClient(t.TempDir()))
	require.NoError(t, p.Close())
	raw, err := os.ReadFile(trace)
	require.NoError(t, err)
	return strings.Fields(string(raw))
}

// pyright 1.1.403 answers initialize and then serves nothing until it gets a
// workspace/didChangeConfiguration. A spec that asks for it must send one,
// right after initialized and before any other traffic.
func TestProviderAnnouncesConfigurationAfterInitialized(t *testing.T) {
	spec, h := lifetimeSpec(t, "announces", helperLSPGraceful)
	spec.AnnounceConfiguration = true
	methods := handshakeMethods(t, spec, h.trace)
	require.GreaterOrEqual(t, len(methods), 3, "methods: %v", methods)
	assert.Equal(t, []string{"initialize", "initialized", "workspace/didChangeConfiguration"}, methods[:3])
}

func TestProviderSendsNoConfigurationUnlessAsked(t *testing.T) {
	spec, h := lifetimeSpec(t, "quiet", helperLSPGraceful)
	methods := handshakeMethods(t, spec, h.trace)
	assert.NotContains(t, methods, "workspace/didChangeConfiguration")
	assert.Contains(t, methods, "initialized")
}

func TestAnnouncesConfigurationScope(t *testing.T) {
	pyright := SpecByName("pyright")
	require.NotNil(t, pyright)
	assert.True(t, pyright.AnnounceConfiguration, "pyright needs the notification to start work")

	spec := &ServerSpec{Name: "s", Command: "server-bin", AnnounceConfiguration: true}
	p := &Provider{spec: spec, command: "server-bin"}
	assert.True(t, p.announcesConfiguration())

	alt := &Provider{spec: spec, command: "alternative-bin"}
	assert.False(t, alt.announcesConfiguration(), "an alternative command is a different server")

	dialed := &Provider{spec: spec, command: "server-bin", connect: &ConnectSpec{}}
	assert.False(t, dialed.announcesConfiguration(), "a shared IDE connection keeps its own settings")

	off := &Provider{spec: &ServerSpec{Name: "s", Command: "server-bin"}, command: "server-bin"}
	assert.False(t, off.announcesConfiguration())
}
