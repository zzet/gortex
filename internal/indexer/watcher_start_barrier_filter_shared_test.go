package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// canonicalTempRoot returns a temporary directory in the form the OS reports
// filesystem events for.
//
// On macOS t.TempDir() hands back a path under /var, which is a symlink to
// /private/var. FSEvents reports the resolved form, so the backend cannot
// prefix-match an event against a root registered under /var and silently
// skips every path-scoped option — including the exclude filter. A watcher
// test on the raw path therefore exercises a backend with no filter attached,
// which is how a filter that swallowed the watcher's own startup handshake
// reached a release. Resolving up front keeps these tests on the same code
// path a real repository under /Users or /home takes.
func canonicalTempRoot(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return resolved
}

func newBarrierTestWatcher(t *testing.T, dir string, cfg config.WatchConfig) *Watcher {
	t.Helper()
	g := graph.New()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(g, registry, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	w, err := NewWatcher(idx, cfg, zap.NewNop())
	require.NoError(t, err)
	return w
}
