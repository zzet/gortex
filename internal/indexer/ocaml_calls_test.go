//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// TestOCamlCallsBindAcrossFiles closes the loop on zzet/gortex#2764. The
// extractor's calls edges were missing entirely; once they are emitted, the
// issue left it unverified whether they bind to the callee's definition in
// another file. Each spelling it called out — bare, after `open`, inside a
// nested `let … in`, and module-qualified — must land run's call on the load
// defined in a.ml.
func TestOCamlCallsBindAcrossFiles(t *testing.T) {
	const aSrc = "let load a b = a + b\n"
	cases := []struct {
		name string
		bSrc string
	}{
		{"bare call", "let run x = load x 2\n"},
		{"call after open", "open A\n\nlet run x =\n  load x 2\n"},
		{"call inside nested let", "open A\n\nlet run x =\n  let y = load x 2 in\n  y\n"},
		{"module-qualified call", "let run x = A.load x 2\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "a.ml"), aSrc)
			writeFile(t, filepath.Join(dir, "b.ml"), tc.bSrc)

			g := graph.New()
			reg := parser.NewRegistry()
			reg.Register(languages.NewOCamlExtractor())
			idx := New(g, reg, config.Default().Index, zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)

			loadID := fnNodeID(t, g, "a.ml", "load")
			runID := fnNodeID(t, g, "b.ml", "run")
			assert.Equal(t, loadID, callTargetFrom(t, g, runID),
				"run's call must bind to the load defined in a.ml")
		})
	}
}
