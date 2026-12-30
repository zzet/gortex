//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// A require leads to the file it names in a new index and after a save, with and
// without a repository prefix, and a save equals a new index.
func TestLuaRequireReachesItsFile(t *testing.T) {
	const lua = "local b = require(\"lib.b\")\nlocal c = require(\"pkg\")\nlocal d = require(\"missing.module\")\nlocal e = require(\"deep\")\n"
	const luau = "local b = require(\"./peer\")\nlocal c = require(script.Parent.Widget)\nlocal d = require(\"./missing\")\n"
	index := func(t *testing.T, prefix, luaBody, luauBody string) (graph.Store, func(name, body string)) {
		root := t.TempDir()
		for name, body := range map[string]string{
			"a.lua": luaBody, "lib/b.lua": "return {}\n", "pkg/init.lua": "return {}\n", "src/deep.lua": "return {}\n",
			"new.lua":   "return {}\n",
			"ui/a.luau": luauBody, "ui/peer.luau": "return {}\n", "parts/Widget.luau": "return {}\n",
		} {
			writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
		}
		_, store := newSQLiteIndexer(t)
		registry := newTestRegistry()
		registry.Register(languages.NewLuaExtractor())
		registry.Register(languages.NewLuauExtractor())
		saved := func(reindex func(string)) func(string, string) {
			return func(name, body string) {
				path := filepath.Join(root, filepath.FromSlash(name))
				writeFile(t, path, body)
				reindex(path)
			}
		}
		if prefix == "" {
			idx := New(store, registry, config.Default().Index, zap.NewNop())
			_, err := idx.Index(root)
			require.NoError(t, err)
			return store, saved(func(path string) { require.NoError(t, idx.IndexFile(path)) })
		}
		cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: prefix, Path: root}}}
		cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, cfg.Save())
		manager, err := config.NewConfigManager(cfg.ConfigPath())
		require.NoError(t, err)
		mi := NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		_, err = mi.IndexAll()
		require.NoError(t, err)
		return store, saved(func(path string) {
			_, err := mi.IncrementalReindexRepo(prefix, []string{path})
			require.NoError(t, err)
		})
	}
	type link struct{ to, origin string }
	imports := func(store graph.Store, file string) map[int]link {
		out := map[int]link{}
		for _, edge := range store.GetOutEdges(file) {
			if edge.Kind == graph.EdgeImports {
				out[edge.Line] = link{edge.To, edge.Origin}
			}
		}
		return out
	}
	for _, prefix := range []string{"", "repo", "lib"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			at := func(rel string) string { return builderGraphPath(prefix, rel) }
			store, save := index(t, prefix, lua, luau)
			got := imports(store, at("a.lua"))
			require.Equal(t, at("lib/b.lua"), got[1].to)
			require.Equal(t, at("pkg/init.lua"), got[2].to)
			require.Equal(t, at("src/deep.lua"), got[4].to)
			got = imports(store, at("ui/a.luau"))
			require.Equal(t, at("ui/peer.luau"), got[1].to)
			require.Equal(t, at("parts/Widget.luau"), got[2].to)

			// The lines of the old requires move, and one is new.
			newLua, newLuau := "local n = require(\"new\")\n"+lua, "\n"+luau
			save("a.lua", newLua)
			save("ui/a.luau", newLuau)
			fresh, _ := index(t, prefix, newLua, newLuau)
			for _, file := range []string{"a.lua", "ui/a.luau"} {
				require.Equal(t, imports(fresh, at(file)), imports(store, at(file)))
			}
			require.Equal(t, at("new.lua"), imports(store, at("a.lua"))[1].to)
			require.Equal(t, at("lib/b.lua"), imports(store, at("a.lua"))[2].to)
		})
	}
}
