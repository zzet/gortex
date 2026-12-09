package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// Renaming a Python function must rewrite the `from common import ...` line
// that imports it, not only the calls. The import line used to have no edge
// to the definition, so the rename left it naming a function that no longer
// exists and the importer failed with an ImportError.
func TestRenameSymbol_PythonFromImportLine(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"scripts/common.py": `def region_at(x: float) -> str:
    return "Zone_%02d" % int(x)


def ea_zones() -> set[str]:
    return {region_at(0.0)}
`,
		"scripts/bestiary.py": `from common import ea_zones, region_at

EA_ZONES = ea_zones()  # module-level use


def nearest(x: float) -> str:
    return region_at(x)


print(nearest(1.0), EA_ZONES)
`,
		"scripts/housing.py": `from common import ea_zones

EA_ZONES = ea_zones()  # module-level use only
`,
	}
	for name, src := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
	}

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()

	sites := func(id string) map[string]bool {
		t.Helper()
		resp := decodeRenameResp(t, callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
			"id":       id,
			"new_name": "renamed",
			"dry_run":  true,
			"format":   "json",
		}))
		rows, ok := resp["edits"].([]any)
		require.True(t, ok, "edits: %v", resp)
		out := make(map[string]bool, len(rows))
		for _, raw := range rows {
			row := raw.(map[string]any)
			line, _ := row["line"].(float64)
			out[fmt.Sprintf("%v:%d", row["file"], int(line))] = true
		}
		return out
	}

	got := sites("scripts/common.py::region_at")
	assert.True(t, got["scripts/bestiary.py:1"], "the import line: %v", got)
	assert.True(t, got["scripts/bestiary.py:7"], "the call: %v", got)

	got = sites("scripts/common.py::ea_zones")
	assert.True(t, got["scripts/bestiary.py:1"], "the import line: %v", got)
	assert.True(t, got["scripts/housing.py:1"], "the import line: %v", got)
}
