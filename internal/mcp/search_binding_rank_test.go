//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// TestSearchSymbolsListsDeclarationsBeforeBindings pins the order search_symbols
// returns for a bare name that one file declares five times and twelve
// functions bind as a parameter: every declaration comes before the first
// parameter or local. Before, the per-file cap moved config.go's fourth and
// fifth declarations below every binding. The bindings stay reachable by kind.
func TestSearchSymbolsListsDeclarationsBeforeBindings(t *testing.T) {
	files := map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.22\n",
		"config/config.go": `package config

type Config struct{ Path string }

func LoadConfig() *Config { return &Config{} }

func ConfigPath() string { return "" }

func ConfigDir() string { return "" }

func DefaultConfig() *Config { return &Config{} }
`,
	}
	for i := range 12 {
		files[fmt.Sprintf("use/u%02d.go", i)] = fmt.Sprintf(`package use

import "example.com/app/config"

func Use%02d(config *config.Config) string {
	path := config.Path
	return path
}
`, i)
	}
	dir := t.TempDir()
	for rel, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "rank.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	idx := indexer.New(store, testRegistry(), config.Default().Index, zap.NewNop())
	_, err = idx.Index(dir)
	require.NoError(t, err)
	requireSymbolFTS(t, store)
	eng := query.NewEngine(store)
	eng.SetSearchProvider(idx.Search)
	srv := NewServer(eng, store, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()

	type row struct{ ID, Kind string }
	search := func(args map[string]any) []row {
		t.Helper()
		args["format"] = "json"
		args["fields"] = "id,kind"
		res := callTool(t, srv, "search_symbols", args)
		require.False(t, res.IsError, toolText(res))
		var out struct{ Results []row }
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out), toolText(res))
		return out.Results
	}
	isBinding := func(r row) bool { return r.Kind == "param" || r.Kind == "local" }

	for _, q := range []string{"Config", "config"} {
		rows := search(map[string]any{"query": q, "limit": 40})
		var order []string
		decls, bindings := map[string]bool{}, 0
		for _, r := range rows {
			order = append(order, r.Kind+":"+r.ID)
			if isBinding(r) {
				bindings++
				continue
			}
			decls[r.ID] = true
			require.Zerof(t, bindings, "query %q: declaration %s listed after a binding: %v", q, r.ID, order)
		}
		for _, name := range []string{"Config", "LoadConfig", "ConfigPath", "ConfigDir", "DefaultConfig"} {
			require.Truef(t, decls["config/config.go::"+name], "query %q: %s missing: %v", q, name, order)
		}
		require.NotZerof(t, bindings, "query %q: the config parameters must still be listed: %v", q, order)
	}

	params := search(map[string]any{"query": "config", "kind": "param", "limit": 40})
	require.Len(t, params, 12)
	for _, r := range params {
		require.Equal(t, "param", r.Kind)
	}
}
