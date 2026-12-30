//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// An include and a require lead to the file that they name in a new index and after a save, with
// and without a repository prefix. A save, a deleted file and an added one equal a new index.
func TestPathIncludeReachesItsFile(t *testing.T) {
	files := map[string]string{
		"src/main.c":         "#include \"util.h\"\n#include \"api/open.h\"\n#include <stdio.h>\n#include \"missing.h\"\n#include \"shared.h\"\nint main(void) { return util_value(); }\n",
		"src/util.h":         "int util_value(void);\n",
		"src/late.h":         "int late(void);\n",
		"src/stdio.h":        "int own_stdio(void);\n",
		"include/api/open.h": "int api_open(void);\n",
		"include/shared.h":   "int shared(void);\n",
		"src/view.mm":        "#import \"util.h\"\n",
		"src/view.cpp":       "#include \"../include/shared.h\"\n",
		"web/run.php":        "<?php\nrequire 'helper.php';\nrequire_once __DIR__ . '/lib/deep.php';\nrequire 'web/lib/deep.php';\nrequire 'missing.php';\n",
		"web/helper.php":     "<?php\nfunction helper() { return 1; }\n",
		"web/lib/deep.php":   "<?php\nfunction deep() { return 1; }\n",
		"lib/app.c":          "#include \"both.h\"\n#include \"near.h\"\nint app(void) { return both_value() + near_value(); }\n",
		"include/both.h":     "int both_value(void);\n",
		"include/near.h":     "int near_value(void);\n",
		"web/page.php":       "<?php\nrequire 'parts/head.php';\nrequire 'foot.php';\nhead();\nfoot();\n",
		"one/parts/head.php": "<?php\nfunction head() { return 1; }\n",
		"foot.php":           "<?php\nfunction foot() { return 1; }\n",
	}
	for _, prefix := range []string{"", "repo", "src"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			at := func(rel string) string { return builderGraphPath(prefix, rel) }
			sources := []string{"src/main.c", "src/view.mm", "src/view.cpp", "web/run.php", "lib/app.c", "web/page.php"}
			imports := func(store graph.Store) map[string]string {
				out := map[string]string{}
				for _, file := range sources {
					for _, e := range store.GetOutEdges(at(file)) {
						if e.Kind == graph.EdgeImports {
							out[file+":"+strconv.Itoa(e.Line)] = e.To + " " + e.Origin
						}
					}
				}
				return out
			}
			calls := func(store graph.Store) map[string]string {
				out := map[string]string{}
				for _, file := range sources {
					for _, n := range store.GetFileNodes(at(file)) {
						for _, e := range store.GetOutEdges(n.ID) {
							if e.Kind == graph.EdgeCalls {
								out[n.ID+":"+strconv.Itoa(e.Line)+" "+graph.UnresolvedName(e.To)] = e.To + " " + e.Origin
							}
						}
					}
				}
				return out
			}
			current := map[string]string{}
			for path, body := range files {
				current[path] = body
			}
			root := includeTree(t, current)
			store, read := indexIncludes(t, root, prefix)
			linked := func(rel string) string { return at(rel) + " " + graph.OriginASTResolved }

			got := imports(store)
			for site, want := range map[string]string{
				"src/main.c:1":   linked("src/util.h"),
				"src/main.c:2":   linked("include/api/open.h"),
				"src/main.c:5":   linked("include/shared.h"),
				"src/view.mm:1":  linked("src/util.h"),
				"src/view.cpp:1": linked("include/shared.h"),
				"web/run.php:2":  linked("web/helper.php"),
				"web/run.php:3":  linked("web/lib/deep.php"),
				"web/run.php:4":  linked("web/lib/deep.php"),
			} {
				require.Equal(t, want, got[site], site)
			}
			for site, file := range map[string]string{"src/main.c:3": "src/stdio.h", "src/main.c:4": "missing.h", "web/run.php:5": "missing.php"} {
				require.NotEqual(t, linked(file), got[site], site)
			}

			// change writes files, or deletes those without a text, reads them again and compares
			// with a new index.
			change := func(name string, changed map[string]string) {
				var paths []string
				for path, body := range changed {
					abs := filepath.Join(root, filepath.FromSlash(path))
					paths = append(paths, abs)
					if body == "" {
						delete(current, path)
						require.NoError(t, os.Remove(abs))
						continue
					}
					current[path] = body
					writeFileMk(t, abs, body)
				}
				read(paths...)
				fresh, _ := indexIncludes(t, includeTree(t, current), prefix)
				require.Equal(t, imports(fresh), imports(store), name)
				require.Equal(t, calls(fresh), calls(store), name)
			}
			change("a comment", map[string]string{"src/main.c": "// saved\n" + files["src/main.c"], "web/run.php": files["web/run.php"] + "// saved\n"})
			change("a new import", map[string]string{"src/main.c": "#include \"late.h\"\n" + files["src/main.c"]})
			require.Equal(t, linked("src/late.h"), imports(store)["src/main.c:1"])
			change("deleted files", map[string]string{"src/util.h": "", "include/shared.h": "", "web/helper.php": ""})
			require.NotEqual(t, linked("src/util.h"), imports(store)["src/main.c:2"])
			change("added files", map[string]string{"src/util.h": files["src/util.h"], "include/shared.h": files["include/shared.h"], "web/helper.php": files["web/helper.php"], "web/missing.php": "<?php\n"})
			require.Equal(t, linked("src/util.h"), imports(store)["src/main.c:2"])
			require.Equal(t, linked("include/shared.h"), imports(store)["src/main.c:6"])
			require.Equal(t, linked("web/missing.php"), imports(store)["web/run.php:5"])

			// lib/app.c and web/page.php are never saved here, only the files that they can name.
			lead := func(both, near, head, foot string) {
				t.Helper()
				got := imports(store)
				require.Equal(t, []string{both, near, head, foot},
					[]string{got["lib/app.c:1"], got["lib/app.c:2"], got["web/page.php:2"], got["web/page.php:3"]})
			}
			both, near := linked("include/both.h"), linked("include/near.h")
			head, foot := linked("one/parts/head.php"), linked("foot.php")
			lead(both, near, head, foot)
			change("nearer files", map[string]string{"lib/near.h": files["include/near.h"], "web/foot.php": files["foot.php"]})
			lead(both, linked("lib/near.h"), head, linked("web/foot.php"))
			change("second files", map[string]string{"src/both.h": files["include/both.h"], "two/parts/head.php": files["one/parts/head.php"]})
			lead("external::both.h ", linked("lib/near.h"), "external::parts/head.php ", linked("web/foot.php"))
			change("one of two files deleted", map[string]string{"src/both.h": "", "one/parts/head.php": ""})
			lead(both, linked("lib/near.h"), linked("two/parts/head.php"), linked("web/foot.php"))
			change("nearer files deleted", map[string]string{"lib/near.h": "", "web/foot.php": ""})
			lead(both, near, linked("two/parts/head.php"), foot)
		})
	}
}

// A call goes to a file that its own file includes, not to another one in the same folder, and to
// the definition rather than its prototype. A save equals a new index.
func TestCallsFollowTheIncludedFile(t *testing.T) {
	files := map[string]string{
		// noop.php is next to an included file, but nothing includes it.
		"admin/index.php":         "<?php\nrequire 'admin/includes/menu.php';\nfilters();\ntranslate();\n",
		"admin/includes/menu.php": "<?php\nrequire __DIR__ . '/../../core/l10n.php';\nfunction menu() { return 1; }\n",
		"admin/includes/noop.php": "<?php\nfunction filters() {}\nfunction translate() {}\n",
		"core/l10n.php":           "<?php\nfunction translate() { return 1; }\n",
		"core/plugin.php":         "<?php\nfunction filters() { return 1; }\n",

		"db/run.cc":          "#include \"table/builder.h\"\nvoid Run(Builder* builder) { builder->Add(1); }\n",
		"table/builder.h":    "class Builder {\n public:\n  void Add(int key);\n};\n",
		"table/builder.cc":   "#include \"table/builder.h\"\nvoid Builder::Add(int key) {}\n",
		"table/find_test.cc": "class FindTest {\n public:\n  void Add(int key) {}\n};\n",

		"test/unit/store.c":         "#include \"store/store.h\"\nint test(void) { return store_remove(1) + store_other(1); }\n",
		"lib/include/store/store.h": "int store_remove(int key);\nint store_other(int key);\n",
		"lib/src/store.c":           "#include \"store/store.h\"\nint store_remove(int key) { return key; }\n",
		"lib/src/other.c":           "#include \"store/store.h\"\nint store_other(int key) { return key; }\n",

		"include/fmt/chrono.h": "#include <fmt/chrono.h>\nint chrono(void);\n",

		// The C code in table.inc calls what it includes, not the scale of its folder.
		"gen/table.inc": "#include \"scale.h\"\n#define ROWS 2\nint table(void) { return scale(ROWS); }\n",
		"inc/scale.h":   "int scale(int rows);\n",
		"inc/scale.c":   "#include \"scale.h\"\nint scale(int rows) { return rows; }\n",
		"gen/other.c":   "int scale(int rows) { return 0; }\n",
	}
	for _, prefix := range []string{"", "repo"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			at := func(rel string) string { return builderGraphPath(prefix, rel) }
			links := func(store graph.Store) map[string]string {
				out := map[string]string{}
				for file := range files {
					for _, n := range store.GetFileNodes(at(file)) {
						for _, e := range store.GetOutEdges(n.ID) {
							if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeImports {
								out[file+":"+strconv.Itoa(e.Line)+" "+e.To[strings.LastIndexAny(e.To, ":./")+1:]] = e.To + " " + e.Origin
							}
						}
					}
				}
				return out
			}
			check := func(store graph.Store, when string, line int) {
				t.Helper()
				got := links(store)
				for site, want := range map[string]string{
					"admin/index.php:" + strconv.Itoa(line+3) + " translate":      "core/l10n.php::translate",
					"db/run.cc:" + strconv.Itoa(line+1) + " Add":                  "table/builder.cc::Builder.Add",
					"test/unit/store.c:" + strconv.Itoa(line+1) + " store_remove": "lib/src/store.c::store_remove",
					"test/unit/store.c:" + strconv.Itoa(line+1) + " store_other":  "lib/src/other.c::store_other",
					"gen/table.inc:" + strconv.Itoa(line+2) + " scale":            "inc/scale.c::scale",
				} {
					target, _, _ := strings.Cut(got[site], " ")
					require.Equal(t, at(want), target, "%s: %s in %v", when, site, got)
				}
				for site, to := range got {
					require.NotContains(t, to, "noop.php", "%s: %s", when, site)
				}
				require.NotContains(t, got["include/fmt/chrono.h:"+strconv.Itoa(line)+" h"], at("include/fmt/chrono.h")+" ", when)
				require.NotEmpty(t, got["include/fmt/chrono.h:"+strconv.Itoa(line)+" h"], when)
			}
			current := maps.Clone(files)
			root := includeTree(t, current)
			store, read := indexIncludes(t, root, prefix)
			check(store, "a new index", 1)

			var saved []string
			for path, first := range map[string]string{
				"admin/index.php": "<?php\n", "db/run.cc": "", "test/unit/store.c": "", "include/fmt/chrono.h": "", "gen/table.inc": "",
			} {
				current[path] = first + "// saved\n" + strings.TrimPrefix(files[path], first)
				abs := filepath.Join(root, filepath.FromSlash(path))
				writeFileMk(t, abs, current[path])
				saved = append(saved, abs)
			}
			read(saved...)
			check(store, "a save", 2)
			fresh, _ := indexIncludes(t, includeTree(t, current), prefix)
			require.Equal(t, links(fresh), links(store))
		})
	}
}

func includeTree(t *testing.T, files map[string]string) string {
	root := t.TempDir()
	for path, body := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(path)), body)
	}
	return root
}

// indexIncludes indexes root. It returns the store and a function that reads the changed files again.
func indexIncludes(t *testing.T, root, prefix string) (graph.Store, func(...string)) {
	_, store := newSQLiteIndexer(t)
	registry := newTestRegistry()
	registry.Register(languages.NewCExtractor())
	registry.Register(languages.NewCppExtractor())
	registry.Register(languages.NewObjCExtractor())
	registry.Register(languages.NewPHPExtractor())
	if prefix == "" {
		idx := New(store, registry, config.Default().Index, zap.NewNop())
		_, err := idx.Index(root)
		require.NoError(t, err)
		return store, func(paths ...string) {
			_, err := idx.IncrementalReindexPaths(root, paths)
			require.NoError(t, err)
		}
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
	return store, func(paths ...string) {
		_, err := mi.IncrementalReindexRepo(prefix, paths)
		require.NoError(t, err)
	}
}
