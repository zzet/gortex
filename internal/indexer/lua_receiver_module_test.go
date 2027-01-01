//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// A call through a required module goes to that module's function or, if the
// module isn't in the repository, to none of it. A save leaves what a new index
// has (#3636).
func TestLuaCallFollowsRequiredModule(t *testing.T) {
	files := map[string]string{
		"app/queue.lua": "local Queue = {}\nfunction Queue.join(self, items) end\nfunction Queue.only() end\nreturn Queue\n",
		"app/text.lua":  "local Text = {}\nfunction Text.join(a, b) end\nreturn Text\n",
		// Not pl.path, although the last part is the same.
		"app/path.lua": "return {}\n",
		// Passes on what app.queue declares.
		"app/all.lua": "return setmetatable({}, { __index = require(\"app.queue\") })\n",
		// Passes on one function, whose file the caller doesn't require. A library has the name too.
		"app/core/dir.lua": "local dir = {}\nfunction dir.normalize(p) end\nreturn dir\n",
		"app/dir.lua":      "local core = require(\"app.core.dir\")\nlocal dir = {}\ndir.normalize = core.normalize\nreturn dir\n",
		"fs/linux.lua":     "local M = {}\nlocal dir = require(\"app.dir\")\nlocal lib = require(\"pl.dir\")\nfunction M.list() return dir.normalize(1) end\nfunction M.other() return lib.normalize(1) end\nreturn M\n",
		// Puts a function into a library, which another file gets by requiring it. The
		// unrelated one of the same name has no part in that.
		"spec/env.lua":     "local lfs = require(\"lfs\")\nlfs.chdir = function(d) end\nfunction lfs.rmdir(d) end\nreturn {}\n",
		"app/fs.lua":       "local fs = {}\nfunction fs.chdir(d) end\nfunction fs.mkdir(d) end\nreturn fs\n",
		"spec/fs_spec.lua": "local M = {}\nlocal lfs = require(\"lfs\")\nlocal posix = require(\"posix\")\nfunction M.enter() return lfs.chdir(1) end\nfunction M.remove() return lfs.rmdir(1) end\nfunction M.make() return lfs.mkdir(1) end\nfunction M.posix() return posix.chdir(1) end\nreturn M\n",
		// Methods that compete for a name are not decided by a free function.
		"app/one.lua":       "local One = {}\nfunction One.trim() end\nreturn One\n",
		"app/two.lua":       "local Two = {}\nfunction Two.trim() end\nreturn Two\n",
		"app/free.lua":      "function trim() end\nfunction lone() end\n",
		"app/trim.lua":      "local M = {}\nlocal all = require(\"app.all\")\nfunction M.two() return all.trim() end\nfunction M.free() return all.lone() end\nreturn M\n",
		"one/dup.lua":       "return require(\"app.queue\")\n",
		"two/dup.lua":       "return require(\"app.queue\")\n",
		"ui/Tool/init.luau": "local Tool = {}\nfunction Tool.draw() end\nreturn Tool\n",
		"app/paths.lua":     "local M = {}\nlocal path = require(\"pl.path\")\nlocal queue = require(\"app.queue\")\nlocal all = require(\"app.all\")\nlocal dup = require(\"dup\")\nfunction M.log() return path.join(1) end\nfunction M.all() return queue.join(1) end\nfunction M.passed() return all.only() end\nfunction M.dup() return dup.only() end\nfunction M.inline() return require(\"app.text\").join(1) end\nfunction M.library() return path.only() end\nreturn M\n",
		"ui/main.luau":      "local Tool = require(script.Parent.Tool)\nlocal Gone = require(script.Parent.Gone)\nlocal function show() Tool.draw() end\nlocal function hide() Gone.draw() end\n",
	}
	type link struct{ to, origin string }
	calls := func(store graph.Store, at func(string) string) map[string]link {
		out := map[string]link{}
		for _, from := range []string{"app/paths.lua::M.log", "app/paths.lua::M.all", "app/paths.lua::M.passed", "app/paths.lua::M.dup", "app/paths.lua::M.inline", "app/paths.lua::M.library", "ui/main.luau::show", "ui/main.luau::hide", "fs/linux.lua::M.list", "fs/linux.lua::M.other",
			"spec/fs_spec.lua::M.enter", "spec/fs_spec.lua::M.remove", "spec/fs_spec.lua::M.make", "spec/fs_spec.lua::M.posix", "app/trim.lua::M.two", "app/trim.lua::M.free"} {
			for _, e := range store.GetOutEdges(at(from)) {
				if e.Kind == graph.EdgeCalls {
					to := e.To
					if graph.IsUnresolvedTarget(to) {
						to = ""
					}
					out[from] = link{to, e.Origin}
				}
			}
		}
		return out
	}
	index := func(t *testing.T, prefix string, files map[string]string) (graph.Store, func(name, body string)) {
		root := t.TempDir()
		for name, body := range files {
			writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
		}
		_, store := newSQLiteIndexer(t)
		registry := newTestRegistry()
		registry.Register(languages.NewLuaExtractor())
		registry.Register(languages.NewLuauExtractor())
		cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: prefix, Path: root}}}
		cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, cfg.Save())
		manager, err := config.NewConfigManager(cfg.ConfigPath())
		require.NoError(t, err)
		mi := NewMultiIndexer(store, registry, search.NewNull(), manager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		_, err = mi.IndexAll()
		require.NoError(t, err)
		return store, func(name, body string) {
			path := filepath.Join(root, filepath.FromSlash(name))
			if body == "" {
				require.NoError(t, os.Remove(path))
			} else {
				writeFileMk(t, path, body)
			}
			_, err := mi.IncrementalReindexRepo(prefix, []string{path})
			require.NoError(t, err)
		}
	}
	for _, prefix := range []string{"repo", "app"} {
		t.Run(prefix, func(t *testing.T) {
			at := func(rel string) string { return builderGraphPath(prefix, rel) }
			store, _ := index(t, prefix, files)
			got := calls(store, at)
			require.Equal(t, link{at("app/queue.lua::Queue.join"), graph.OriginASTResolved}, got["app/paths.lua::M.all"])
			require.Equal(t, link{at("app/text.lua::Text.join"), graph.OriginASTResolved}, got["app/paths.lua::M.inline"])
			require.Empty(t, got["app/paths.lua::M.log"].to)
			require.Empty(t, got["app/paths.lua::M.library"].to)
			require.Empty(t, got["ui/main.luau::hide"].to)
			require.Equal(t, link{at("spec/env.lua::lfs.chdir"), graph.OriginASTInferred}, got["spec/fs_spec.lua::M.enter"])
			require.Equal(t, link{at("spec/env.lua::lfs.rmdir"), graph.OriginASTInferred}, got["spec/fs_spec.lua::M.remove"])
			require.Empty(t, got["spec/fs_spec.lua::M.make"].to)
			require.Empty(t, got["spec/fs_spec.lua::M.posix"].to)
			require.Empty(t, got["app/trim.lua::M.two"].to)
			require.Equal(t, at("app/free.lua::lone"), got["app/trim.lua::M.free"].to)
			require.Equal(t, at("app/core/dir.lua::dir.normalize"), got["fs/linux.lua::M.list"].to)
			require.Empty(t, got["fs/linux.lua::M.other"].to)
			// The module's own file doesn't show the function: the name decides.
			require.Equal(t, link{at("app/queue.lua::Queue.only"), graph.OriginTextMatched}, got["app/paths.lua::M.passed"])
			require.Equal(t, link{at("app/queue.lua::Queue.only"), graph.OriginTextMatched}, got["app/paths.lua::M.dup"])
		})
	}
	moved := "\n" + files["app/paths.lua"]
	for name, save := range map[string][2]string{
		"caller moves":             {"app/paths.lua", moved},
		"library becomes a file":   {"pl/path.lua", "local P = {}\nfunction P.join() end\nreturn P\n"},
		"other module required":    {"app/paths.lua", "local M = {}\nlocal queue = require(\"app.text\")\nfunction M.all() return queue.join(1) end\nreturn M\n"},
		"library required instead": {"app/paths.lua", "local M = {}\nlocal queue = require(\"pl.path\")\nfunction M.all() return queue.join(1) end\nreturn M\n"},
		"module gains the name":    {"app/all.lua", "local A = {}\nfunction A.only() end\nreturn A\n"},
		"passing module moves":     {"app/dir.lua", "\n" + files["app/dir.lua"]},
		"passing caller moves":     {"fs/linux.lua", "\n" + files["fs/linux.lua"]},
		"passing module goes":      {"app/dir.lua", ""},
		"module loses the name":    {"app/text.lua", "return {}\n"},
		"library member moves":     {"spec/env.lua", "\n" + files["spec/env.lua"]},
		"library member goes":      {"spec/env.lua", "return {}\n"},
		"library member file goes": {"spec/env.lua", ""},
		"library member doubles":   {"spec/other.lua", files["spec/env.lua"]},
		"member of other library":  {"spec/env.lua", strings.Replace(files["spec/env.lua"], "(\"lfs\")", "(\"posix\")", 1)},
		"competing method appears": {"app/three.lua", "local Three = {}\nfunction Three.only() end\nreturn Three\n"},
		"library member caller":    {"spec/fs_spec.lua", "\n" + files["spec/fs_spec.lua"]},
		"competing method goes":    {"app/two.lua", "return {}\n"},
		"declaring file goes":      {"app/text.lua", ""},
	} {
		t.Run(name, func(t *testing.T) {
			at := func(rel string) string { return builderGraphPath("repo", rel) }
			store, write := index(t, "repo", files)
			before := files[save[0]]
			// Then the save is taken back.
			for _, body := range []string{save[1], before} {
				write(save[0], body)
				after := maps.Clone(files)
				if after[save[0]] = body; body == "" {
					delete(after, save[0])
				}
				fresh, _ := index(t, "repo", after)
				require.Equal(t, calls(fresh, at), calls(store, at))
			}
		})
	}
}

func TestLuaWatcherRestoresRegisteredMember(t *testing.T) {
	root := t.TempDir()
	registration := "spec/util/test_env.lua"
	body := "local lfs = require(\"lfs\")\nlfs.chdir = function(d) end\nreturn {}\n"
	writeFileMk(t, filepath.Join(root, registration), body)
	callers := []string{"spec/unit/fs_spec.lua", "spec/unit/tools_spec.lua"}
	for _, file := range callers {
		writeFileMk(t, filepath.Join(root, file), "local env = require(\"spec.util.test_env\")\nlocal lfs = require(\"lfs\")\nlocal function enter(d)\n lfs.chdir(d)\nend\n")
	}
	store := openTestSqlite(t)
	registry := newTestRegistry()
	registry.Register(languages.NewLuaExtractor())
	idx := New(store, registry, config.Default().Index, zap.NewNop())
	idx.SetRootPath(root)
	_, err := idx.IndexCtx(context.Background(), root)
	require.NoError(t, err)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	check := func(restored bool) {
		t.Helper()
		for _, file := range callers {
			var targets []string
			for _, n := range store.GetFileNodes(file) {
				for _, e := range store.GetOutEdges(n.ID) {
					if e.Kind == graph.EdgeCalls && e.Line == 4 {
						targets = append(targets, e.To)
					}
				}
			}
			require.Len(t, targets, 1, "%s", file)
			if restored {
				require.Equal(t, registration+"::lfs.chdir", targets[0], "%s", file)
			} else {
				require.True(t, graph.IsUnresolvedTarget(targets[0]), "%s", targets[0])
			}
		}
	}
	check(true)
	path := filepath.Join(root, registration)
	require.NoError(t, os.Remove(path))
	require.NoError(t, w.patchGraph(path, ChangeDeleted))
	check(false)
	writeFileMk(t, path, body)
	require.NoError(t, w.patchGraph(path, ChangeCreated))
	check(true)
}
