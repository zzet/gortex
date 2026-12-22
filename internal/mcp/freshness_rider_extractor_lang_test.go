//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// riderIndexStateStore wraps the in-memory graph with a durable-index-state
// capability, so the rider has a stored extractor-version row to compare
// against. The in-memory graph implements neither half on its own.
type riderIndexStateStore struct {
	graph.Store
	st graph.RepoIndexState
}

func (s *riderIndexStateStore) GetRepoIndexState(string) (graph.RepoIndexState, bool, error) {
	return s.st, true, nil
}

func (s *riderIndexStateStore) SetRepoIndexState(st graph.RepoIndexState) error {
	s.st = st
	return nil
}

// A bumped extractor version is compared against the baseline every
// language implicitly carries, so ANY repository indexed by an older
// binary reports the bumped language behind — a Go-only repository
// included. Riding that on every file-scoped response would put a banner
// on every read in every repository, naming a language the reader has no
// file of and cannot act on. The advisory is narrowed to the language of
// the file being described.
func TestFreshnessRider_ExtractorStalenessIsScopedToTheFilesLanguage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo-a")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc Hello() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "geom.jl"),
		[]byte("module Geom\nradius(c) = c.r\nend\n"), 0o644))

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo-a"}}}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewJuliaExtractor())
	g := graph.New()
	store := &riderIndexStateStore{Store: g}
	mi := indexer.NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}

	// Use the actual policy snapshot persisted by this index, so unrelated
	// extractor or global policy bumps cannot accidentally stale the Go file.
	require.NotEmpty(t, store.st.ExtractorVersions)
	require.Empty(t, indexer.ExtractorVersionStaleLangs(store.st.ExtractorVersions))
	var previous map[string]int
	require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &previous))
	require.Greater(t, previous["julia"], 1, "the fixture needs a prior Julia extractor version")
	previous["julia"]--
	encoded, err := json.Marshal(previous)
	require.NoError(t, err)
	store.st = graph.RepoIndexState{RepoPrefix: "repo-a", ExtractorVersions: string(encoded)}

	srv := NewServer(query.NewEngine(g), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	read := func(path string) mcp.CallToolRequest {
		return freshReq(map[string]any{"path": path})
	}

	// julia IS stale against that snapshot...
	require.Equal(t, []string{"julia"}, indexer.ExtractorVersionStaleLangs(string(encoded)))

	// ...but a fresh Go file must draw no rider at all. Before the
	// narrowing this returned {"extractor_stale_langs":["julia"], ...} on
	// every read, in every repository, permanently.
	require.Nil(t, srv.freshnessRiderFor("read_file", read("repo-a/main.go")),
		"a fresh Go file must not be told that Julia's extractor moved")

	// The Julia file, whose language really is behind, still gets the
	// advisory and the actionable hint.
	jlRider := srv.freshnessRiderFor("read_file", read("repo-a/geom.jl"))
	require.NotNil(t, jlRider, "a file of the stale language must still be flagged")
	require.Equal(t, []string{"julia"}, jlRider["extractor_stale_langs"])
	require.NotEmpty(t, jlRider["extractor_stale_hint"])
}

func TestFreshnessRider_IndexedHeaderLanguageAcrossReconcile(t *testing.T) {
	for _, merkle := range []string{"0", "1"} {
		t.Run("merkle="+merkle, func(t *testing.T) {
			t.Setenv("GORTEX_MERKLE", merkle)
			root := t.TempDir()
			for name, source := range map[string]string{
				"api.h":    "class Widget { public: int value(); };\n",
				"api.hpp":  "class Other { public: int value(); };\n",
				"plain.h":  "int value(void);\n",
				"object.h": "@interface Thing\n@end\n",
			} {
				require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(source), 0o644))
			}
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			reg := parser.NewRegistry()
			reg.Register(languages.NewCExtractor())
			reg.Register(languages.NewCppExtractor())
			reg.Register(languages.NewObjCExtractor())
			idx := indexer.New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
			idx.SetRepoPrefix("headers")
			_, err = idx.Index(root)
			require.NoError(t, err)

			state, found, err := store.GetRepoIndexState("headers")
			require.NoError(t, err)
			require.True(t, found)
			var current map[string]int
			require.NoError(t, json.Unmarshal([]byte(state.ExtractorVersions), &current))
			setStale := func(langs ...string) {
				t.Helper()
				previous := maps.Clone(current)
				for _, lang := range langs {
					require.Greater(t, previous[lang], 1)
					previous[lang]--
				}
				encoded, err := json.Marshal(previous)
				require.NoError(t, err)
				state.ExtractorVersions = string(encoded)
				require.NoError(t, store.SetRepoIndexState(state))
			}

			srv := NewServer(query.NewEngine(store), store, idx, nil, zap.NewNop(), nil)
			stale := func(path string) []string {
				rider := srv.freshnessRiderFor("read_file", freshReq(map[string]any{"path": path}))
				langs, _ := rider["extractor_stale_langs"].([]string)
				return langs
			}
			setStale("c", "cpp")
			require.Equal(t, []string{"c", "cpp"}, stale("headers/unknown.h"), "an absent file node cannot rule out either language")
			setStale("c")
			require.Equal(t, []string{"c"}, stale("headers/plain.h"))
			require.Empty(t, stale("headers/api.h"))
			setStale("cpp")
			for name, lang := range map[string]string{"api.h": "cpp", "api.hpp": "cpp", "plain.h": "c", "object.h": "objc"} {
				node := store.GetNode("headers/" + name)
				require.NotNil(t, node)
				require.Equal(t, lang, node.Language, name)
				if lang == "cpp" {
					require.Equal(t, []string{"cpp"}, stale("headers/"+name), name)
				} else {
					require.Empty(t, stale("headers/"+name), name)
				}
			}
			require.Equal(t, []string{"cpp"}, stale("api.h"), "single-repo reads can omit the prefix")
			require.Equal(t, []string{"cpp"}, stale("headers/unknown.h"), "a missing file node cannot rule out C++")

			require.Empty(t, stale(filepath.Join(root, "plain.h")), "absolute reads must use the same file node")
			_, err = idx.IncrementalReindexPaths(root, []string{"plain.h"})
			require.NoError(t, err)
			require.Equal(t, []string{"cpp"}, stale("headers/api.hpp"), "a scoped pass cannot certify the whole repository")

			_, err = idx.IncrementalReindexPaths(root, nil)
			require.NoError(t, err)
			for _, name := range []string{"api.h", "api.hpp", "plain.h", "object.h"} {
				require.Empty(t, stale("headers/"+name), name)
			}
		})
	}
}
