//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// A member call in C++ goes to the class that its object is declared with, whatever class with such
// a method the file includes. Without a declared class it stays open if several have the method. A
// class behind a macro, which the parser loses, is known by its constructor or by the methods that are
// defined outside of it. A base can be named by an alias, in this file or in another class. An untyped
// PHP call keeps all the overrides that it can mean. That is so in a new index, after a save, and when an
// included file has been away.
func TestMemberCallsGoByTheDeclaredClass(t *testing.T) {
	files := map[string]string{
		"include/batch.h":   "namespace db {\nclass Batch {\n public:\n  void Put(int key);\n};\n}\n",
		"db/batch.cc":       "#include \"batch.h\"\nnamespace db {\nvoid Batch::Put(int key) {}\nclass Inserter {\n public:\n  void Put(int key) {}\n};\n}\n",
		"db/inserter.h":     "namespace db {\nclass Table {\n public:\n  void Put(int key) {}\n};\n}\n",
		"db/writer.h":       "#include \"batch.h\"\nnamespace db {\nclass Base {\n protected:\n  Batch* shared_;\n};\nclass Writer : public Base {\n public:\n  void Run();\n private:\n  Batch own_;\n};\n}\n",
		"db/writer.cc":      "#include \"writer.h\"\n#include \"inserter.h\"\nnamespace db {\nvoid Writer::Run() {\n  own_.Put(1);\n  shared_->Put(1);\n}\n}\n",
		"db/batch_test.cc":  "#include \"inserter.h\"\nnamespace db {\nclass Batch;\nvoid Build(Batch& batch, std::string& text) {\n  batch.Put(1);\n  Find()->Put(1);\n  text.Put(1);\n}\n}\n",
		"include/queue.h":   "namespace db {\nDB_NAMESPACE_BEGIN\n\ntemplate <typename T, int Low = 0>\nclass Queue {\n public:\n  static constexpr int kLow = 1;\n  Queue() : Queue(Low) {}\n  void Put(int key) { ++size_; }\n  int Text() const;\n};\n\ntemplate <typename T, int Low>\nint Queue<T, Low>::Text() const { return size_; }\n}\n",
		"db/queue_test.cc":  "#include \"queue.h\"\n#include \"inserter.h\"\nvoid Fill(db::Queue<int>& queue) {\n  queue.Put(1);\n  queue.Text();\n}\n",
		"include/slice.h":   "namespace db {\nclass Slice {\n public:\n  int Text() const { return 1; }\n};\nclass Status {\n public:\n  int Text() const { return 2; }\n};\n}\n",
		"include/cursor.h":  "#include \"slice.h\"\nnamespace db {\nclass Cursor {\n public:\n  virtual Slice key() const = 0;\n  virtual const Status& state() const = 0;\n};\nclass Walker : public Cursor {\n};\n}\n",
		"db/compact.cc":     "#include \"cursor.h\"\nnamespace db {\nCursor* Open();\nvoid Compact() {\n  Cursor* it = Open();\n  it->key().Text();\n  it->state().Text();\n}\n}\nvoid Dump(db::Walker& walker) {\n  walker.key().Text();\n}\n",
		"db/lookup.h":       "#include \"slice.h\"\nnamespace db {\nclass Lookup {\n public:\n  int Get();\n private:\n  struct Rep;\n  Rep* const rep_;\n  Slice last_ GUARDED_BY(mu_);\n};\nStatus Check(int key);\n}\n",
		"db/lookup.cc":      "#include \"lookup.h\"\nnamespace db {\nStatus Check(int key) { return Status(); }\nstruct Lookup::Rep {\n  Slice first;\n};\nint Lookup::Get() {\n  rep_->first.Text();\n  return last_.Text();\n}\n}\n",
		"db/version.h":      "#include \"slice.h\"\nnamespace db {\nstruct Meta {\n  Slice smallest;\n};\nclass Version {\n public:\n  void Text() const;\n private:\n  typedef std::map<std::string, Meta*> Names;\n  std::vector<Meta*> files_[7];\n  std::deque<Meta*> waiting_;\n  std::vector<std::pair<int, Slice>> starts_;\n  Names names_ GUARDED_BY(mu_);\n};\n}\n",
		"db/version.cc":     "#include \"version.h\"\nnamespace db {\nvoid Version::Text() const {\n  const std::vector<Meta*>& files = files_[0];\n  files[0]->smallest.Text();\n  files_[1][0]->smallest.Text();\n  waiting_.front()->smallest.Text();\n  starts_[0].second.Text();\n  names_[\"a\"]->smallest.Text();\n  for (const auto& name : names_) {\n    name.second->smallest.Text();\n  }\n  for (const auto* file : waiting_) {\n    file->smallest.Text();\n  }\n  names_.Text();\n}\n}\n",
		"include/tally.h":   "#include \"slice.h\"\nnamespace db {\ntemplate <typename Out, typename Char>\nclass Tally {\n public:\n  explicit Tally(Out out) {}\n  Out Text() const { return Out(); }\n};\ntemplate <typename Char>\nstruct Report {\n  using iterator = Appender<Char>;\n  iterator out;\n  using TallyType = Tally<iterator, Char>;\n  void Run() {\n    auto w = TallyType(out);\n    out = w.Text();\n  }\n};\n}\n",
		"include/chunk.h":   "namespace db {\ntemplate <typename T> class Chunk {\n  T* ptr_;\n  using grow_fun = void (*)(Chunk& chunk, int size);\n  grow_fun grow_;\n\n protected:\n  DB_CONSTEXPR Chunk(grow_fun grow, int size) noexcept\n      : size_(size), grow_(grow) {\n    if (size != 0) ptr_ = nullptr;\n  }\n  constexpr Chunk(grow_fun grow, T* p = nullptr, int size = 0) noexcept\n      : ptr_(p), size_(size), grow_(grow) {}\n  DB_CONSTEXPR20 ~Chunk() = default;\n  Chunk(Chunk&&) = default;\n\n public:\n  void Set(T* p) { ptr_ = p; }\n  void Put(const T& value) { ptr_[size_++] = value; }\n};\nclass Bytes : public Chunk<char> {\n};\nclass Line : public Bytes {\n};\n}\n",
		"db/chunk.cc":       "#include \"chunk.h\"\nnamespace db {\nvoid Fill(Chunk<char>& chunk, Line& line) {\n  chunk.Put('a');\n  line.Put('b');\n}\n}\n",
		"db/lookup_test.cc": "#include \"lookup.h\"\nnamespace db {\nclass LookupTest {\n public:\n  Slice text_;\n};\nTEST_F(LookupTest, Reads) {\n  text_.Text();\n  Check(1).Text();\n}\n}\n",
		"include/hash.h":    "namespace db {\ntemplate <typename P, typename... Rest>\nclass Hash;\ntemplate <typename P>\nstruct Find {\n  using type = typename Apply<Hash, List<void, int>, List<P>>::type;\n};\nclass HashBase {\n public:\n  int Text() const { return 1; }\n};\ntemplate <typename P, typename... Rest>\nclass Hash : public HashBase {\n public:\n  template <class K = P>\n  void Put(const K& key) {}\n};\n}\n",
		"db/hash_test.cc":   "#include \"hash.h\"\n#include \"inserter.h\"\nnamespace db {\ntemplate <typename T>\nstruct Values : Find<Policy<T>>::type {\n  using Base = typename Values::Hash;\n};\nusing Ints = Values<int>;\nTEST(Hash, Fills) {\n  Ints t;\n  t.Put(1);\n  t.Text();\n}\n}\n",
		"include/layout.h":  "namespace db {\nnamespace inner {\ntemplate <class Elements, class Sizes>\nclass Impl;\ntemplate <class... Elements, int... Sizes>\nclass Impl<std::tuple<Elements...>, std::index_sequence<Sizes...>> {\n public:\n  constexpr explicit Impl(int size) : size_(size) {}\n  template <class Char, int N = 1>\n  void Put(const Char* p) const {}\n  int size_;\n};\ntemplate <class Sizes, class... Ts>\nusing Type = Impl<std::tuple<Ts...>, Sizes>;\ntemplate <class Sizes, class... Ts>\nclass Static : public Type<Sizes, Ts...> {\n public:\n  using Type<Sizes, Ts...>::Type;\n};\n}\ntemplate <class... Ts>\nclass Layout : public inner::Static<std::make_index_sequence<0>, Ts...> {\n public:\n  using Super = inner::Static<std::make_index_sequence<0>, Ts...>;\n};\n}\n",
		"db/layout_test.cc": "#include \"layout.h\"\n#include \"inserter.h\"\nclass Compact {\n public:\n  Compact() {\n    const L layout(1);\n    layout.Put(text_);\n  }\n private:\n  using L = db::Layout<int, char>;\n  char* text_;\n};\n",
		"include/args.h":    "namespace db {\nstruct Style {\n  int Text() const { return 1; }\n};\ntemplate <typename T> struct Styled {\n  const T& value;\n  Style style;\n};\ntemplate <typename Context> class BasicArgs {\n public:\n  int Text() const { return 1; }\n};\nusing Args = BasicArgs<int>;\ntypedef Args Params;\n}\nusing Given = db::BasicArgs<int>;\n",
		"db/args.cc":        "#include \"args.h\"\nnamespace db {\nint Show(const Styled<int>& arg, Args args, db::Params& params) {\n  const auto& ts = arg.style;\n  auto& all = params;\n  ts.Text();\n  args.Text();\n  params.Text();\n  return all.Text();\n}\ntemplate <typename Args>\nint Each(Args args) {\n  const auto& value = Unknown(args);\n  return value.Text();\n}\n}\nint Take(Given given) {\n  using Params = db::Style;\n  Params style;\n  style.Text();\n  return given.Text();\n}\n",
		"include/pipe.h":    "namespace db {\nclass pipe_end {\n public:\n  int Text();\n  void Put(int key);\n};\ntemplate <typename T>\nclass shown {\n public:\n  int Text() const;\n};\n}\n",
		"db/pipe.cc":        "#include \"pipe.h\"\nnamespace db {\nint pipe_end::Text() { return 1; }\nvoid pipe_end::Put(int key) {}\nint Text() { return 2; }\ntemplate <> class shown<Point> {\n public:\n  int Text() const;\n};\nint shown<Point>::Text() const { return 3; }\n}\n",
		"db/pipe_test.cc":   "#include \"pipe.h\"\n#include \"inserter.h\"\nnamespace db {\nvoid Drain(pipe_end& end, void* out, shown<int>& row) {\n  end.Text();\n  static_cast<pipe_end*>(out)->Put(1);\n  row.Text();\n}\n}\n",
		"include/paint.h":   "namespace db {\nclass Paint {\n public:\n  DB_CONSTEXPR auto Text() const noexcept -> int { return 1; }\n  friend DB_CONSTEXPR auto operator|(Paint a, Paint b) -> Paint { return a; }\n  friend auto fore(int color) noexcept -> Paint;\n};\nDB_CONSTEXPR inline auto fore(int color) noexcept -> Paint { return Paint(); }\nstruct Layouts {\n  DB_CONSTEXPR auto Text() const -> int { return 2; }\n};\nstruct Tables {\n  Layouts layouts = Layouts();\n};\nalignas(64) DB_INLINE constexpr Tables static_tables = {};\ntemplate <typename T>\nint Find(T value) {\n  const auto* tables = &static_tables;\n  const auto* layouts = &tables->layouts;\n  return layouts->Text();\n}\n}\n",
		"db/paint_test.cc":  "#include \"paint.h\"\nTEST(paint, text) {\n  EXPECT_FALSE(fore(1).Text());\n  EXPECT_FALSE((fore(1) | fore(2)).Text());\n  EXPECT_FALSE((fore(1) ^ fore(2)).Text());\n}\n",
		"include/brush.h":   "#ifndef DB_BRUSH_H_\n#define DB_BRUSH_H_\n#include \"slice.h\"\nDB_BEGIN_NAMESPACE\nDB_BEGIN_EXPORT\n\nenum class color : int { a, b };\n\nclass Brush {\n public:\n  DB_CONSTEXPR Brush(int v = 0) noexcept : v_(v) {}\n  DB_CONSTEXPR auto Text() const noexcept -> int { return 1; }\n  friend DB_CONSTEXPR auto operator|(Brush a, Brush b) -> Brush { return a; }\n private:\n  int v_;\n};\nDB_CONSTEXPR inline auto front(int color) noexcept -> Brush { return Brush(); }\nnamespace detail {\ntemplate <typename T> struct Box {\n  Brush brush;\n  DB_CONSTEXPR operator const T*() const noexcept { return p; }\n};\n}\ntemplate <typename T> void show(Brush brush, const T& v) { brush.Text(); }\nDB_END_EXPORT\nDB_END_NAMESPACE\n#endif\n",
		"db/brush_test.cc":  "#include \"brush.h\"\nTEST(brush, text) {\n  EXPECT_FALSE(front(1).Text());\n  EXPECT_FALSE((front(1) | front(2)).Text());\n}\n",
		"include/grid.h":    "#ifndef DB_GRID_H_\n#define DB_GRID_H_\nDB_BEGIN_NAMESPACE\nnamespace inner {\nstruct Rows {\n  DB_CONSTEXPR auto Text() const -> int { return 2; }\n};\nstruct Grid {\n  Rows rows = Rows();\n};\nalignas(64) DB_INLINE constexpr Grid static_grid = {};\n}\nnamespace inner {\ntemplate <typename T>\nint Scan(T value) {\n  const auto* grid = &static_grid;\n  const auto* rows = &grid->rows;\n  return rows->Text();\n}\n}\nDB_END_NAMESPACE\n#endif\n",
		"include/wide.h":    "#include \"brush.h\"\nnamespace db {\ntemplate <typename T, typename S>\nint Put(T begin, T end, S&& sep) { return 1; }\n}\n",
		"include/narrow.h":  "namespace db {\ntemplate <typename T>\nint Put(T begin, T end, string_view sep) { return 1; }\n}\n",
		"db/wide_test.cc":   "#include \"wide.h\"\n#include \"narrow.h\"\nnamespace db {\nvoid Join(int* v) {\n  db::Put(v, v, L\", \");\n  db::Put(v, v, u\", \");\n  db::Put(v, v, \", \");\n}\n}\n",
		"admin/screen.php":  "<?php\nrequire 'admin/boot.php';\n$table = make_table();\n$table->action();\n",
		"admin/boot.php":    "<?php\nfunction boot() {}\n",
		"admin/tables.php":  "<?php\nclass Table { function action() {} }\nclass Terms extends Table { function action() {} }\n",
		"admin/screens.php": "<?php\nclass Posts extends Table { function action() {} }\n",
	}
	want := map[string][]string{
		"db/writer.cc:5":      {"db/batch.cc::Batch.Put"},
		"db/writer.cc:6":      {"db/batch.cc::Batch.Put"},
		"db/batch_test.cc:5":  {"db/batch.cc::Batch.Put"},
		"db/batch_test.cc:6":  {"unresolved::*.Put"},
		"db/batch_test.cc:7":  {"unresolved::*.Put"},
		"db/compact.cc:6":     {"include/slice.h::Slice.Text"},
		"db/compact.cc:7":     {"include/slice.h::Status.Text"},
		"db/compact.cc:11":    {"include/slice.h::Slice.Text"},
		"db/lookup.cc:8":      {"include/slice.h::Slice.Text"},
		"db/lookup.cc:9":      {"include/slice.h::Slice.Text"},
		"db/version.cc:5":     {"include/slice.h::Slice.Text"},
		"db/version.cc:6":     {"include/slice.h::Slice.Text"},
		"db/version.cc:7":     {"include/slice.h::Slice.Text"},
		"db/version.cc:8":     {"include/slice.h::Slice.Text"},
		"db/version.cc:9":     {"include/slice.h::Slice.Text"},
		"db/version.cc:11":    {"include/slice.h::Slice.Text"},
		"db/version.cc:14":    {"include/slice.h::Slice.Text"},
		"db/version.cc:16":    {"unresolved::*.Text"},
		"db/chunk.cc:4":       {"include/chunk.h::Put"},
		"db/chunk.cc:5":       {"include/chunk.h::Put"},
		"include/tally.h:16":  {"include/tally.h::Tally.Text"},
		"db/lookup_test.cc:8": {"include/slice.h::Slice.Text"},
		"db/lookup_test.cc:9": {"include/slice.h::Status.Text"},
		"db/queue_test.cc:4":  {"include/queue.h::Put"},
		"db/queue_test.cc:5":  {"include/queue.h::Queue.Text"},
		"db/hash_test.cc:11":  {"include/hash.h::Hash.Put"},
		"db/hash_test.cc:12":  {"include/hash.h::HashBase.Text"},
		"db/layout_test.cc:7": {"include/layout.h::Put"},
		"db/args.cc:6":        {"include/args.h::Style.Text"},
		"db/args.cc:7":        {"include/args.h::BasicArgs.Text"},
		"db/args.cc:8":        {"include/args.h::BasicArgs.Text"},
		"db/args.cc:9":        {"include/args.h::BasicArgs.Text"},
		"db/args.cc:14":       {"unresolved::*.Text"},
		"db/args.cc:20":       {"include/args.h::Style.Text"},
		"db/args.cc:21":       {"include/args.h::BasicArgs.Text"},
		"db/pipe_test.cc:5":   {"db/pipe.cc::Text"},
		"db/pipe_test.cc:6":   {"db/pipe.cc::Put"},
		"db/pipe_test.cc:7":   {"unresolved::*.Text"},
		"include/paint.h:20":  {"include/paint.h::Layouts.Text"},
		"db/paint_test.cc:3":  {"include/paint.h::Paint.Text"},
		"db/paint_test.cc:4":  {"include/paint.h::Paint.Text"},
		"db/paint_test.cc:5":  {"unresolved::*.Text"},
		"db/brush_test.cc:3":  {"include/brush.h::Brush.Text"},
		"db/brush_test.cc:4":  {"include/brush.h::Brush.Text"},
		"include/grid.h:18":   {"include/grid.h::Rows.Text"},
		"db/wide_test.cc:5":   {"include/wide.h::Put"},
		"db/wide_test.cc:6":   {"include/wide.h::Put"},
		"db/wide_test.cc:7":   {"include/narrow.h::Put"},
		"admin/screen.php:4":  {"admin/screens.php::Posts.action", "admin/tables.php::Table.action", "admin/tables.php::Terms.action"},
	}
	method := regexp.MustCompile(`\b(Put|Text|action)$`)
	for _, prefix := range []string{"", "repo"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			root := includeTree(t, files)
			store, read := indexIncludes(t, root, prefix)
			check := func(when string) {
				t.Helper()
				got := map[string][]string{}
				for file := range files {
					for _, n := range store.GetFileNodes(builderGraphPath(prefix, file)) {
						for _, e := range store.GetOutEdges(n.ID) {
							site := file + ":" + strconv.Itoa(e.Line)
							if e.Kind == graph.EdgeCalls && want[site] != nil && method.MatchString(e.To) {
								to := strings.TrimPrefix(e.To, builderGraphPath(prefix, ""))
								got[site] = append(got[site], to[max(0, strings.Index(to, "unresolved::")):])
							}
						}
					}
				}
				for _, targets := range got {
					slices.Sort(targets)
				}
				require.Equal(t, want, got, when)
			}
			check("a new index")
			for file := range files {
				if !strings.HasPrefix(file, "db/") {
					continue
				}
				abs := filepath.Join(root, filepath.FromSlash(file))
				writeFileMk(t, abs, files[file]+"// saved\n")
				read(abs)
				check("a save of " + file)
			}
			for _, file := range []string{"db/inserter.h", "include/slice.h", "admin/boot.php"} {
				abs := filepath.Join(root, filepath.FromSlash(file))
				require.NoError(t, os.Remove(abs))
				read(abs)
				if file != "include/slice.h" { // its own methods are gone
					check(file + " deleted")
				}
				writeFileMk(t, abs, files[file])
				read(abs)
				check(file + " restored")
			}
		})
	}
}
