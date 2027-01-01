//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// linksOutOf lists every link that the given files record, whatever its kind, and for those into
// the saved files also how sure it is and what is noted on it.
func linksOutOf(g graph.Reader, files, saved []string) []string {
	var out []string
	for _, e := range g.AllEdges() {
		if slices.Contains(files, strings.TrimPrefix(e.FilePath, builderRepoPrefix+"/")) {
			link := fmt.Sprintf("%s:%d %s %s -> %s", e.FilePath, e.Line, e.Kind, e.From, e.To)
			if file, _, _ := strings.Cut(e.To, "::"); slices.Contains(saved, strings.TrimPrefix(file, builderRepoPrefix+"/")) {
				// A link keeps the note of a full pass that gave it up while it was open.
				notes := slices.DeleteFunc(slices.Sorted(maps.Keys(e.Meta)), func(key string) bool {
					return key == graph.EdgeMetaResolveTerminal || key == graph.EdgeMetaResolveTerminalReason
				})
				link += fmt.Sprintf(" %s %v %s", e.Origin, e.Confidence, notes)
			}
			out = append(out, link)
		}
	}
	slices.Sort(out)
	return out
}

// A class that goes in one save and comes back in a later one leaves the files that use it with
// the links of a new index, after each of the saves (#3036).
func TestLinksFollowADefinitionThatGoesAndComesBack(t *testing.T) {
	type files = map[string]string
	const (
		rest    = "def rest(x):\n    return x\n"
		class   = rest + "\n\nclass Options:\n    def insert(self, a):\n        return a\n"
		bare    = rest + "\n\nclass Options:\n    def other(self, a):\n        return a\n"
		use     = "\n\ndef make():\n    o = Options()\n    o.insert('a')\n    return o\n"
		typed   = "\n\ndef take(o: Options):\n    return o.insert('a')\n"
		module  = "import app.options\n\n\ndef make():\n    o = app.options.Options()\n    o.insert('a')\n    return o\n"
		aliased = "import app.options as opts\n\n\ndef make():\n    o = opts.Options()\n    o.insert('a')\n    return o\n"
		other   = "class Options:\n    pass\n\n\nclass Other:\n    def insert(self, a):\n        return a\n"
		onlyIns = "class Other:\n    def insert(self, a):\n        return a\n"
	)
	with := func(more files) files {
		out := files{"app/__init__.py": "", "app/options.py": class, "web/__init__.py": "",
			"web/one.py": "from app.options import Options" + use}
		maps.Copy(out, more)
		return out
	}
	gone, back := files{"app/options.py": rest}, files{"app/options.py": class}
	for _, tc := range []struct {
		name  string
		files files
		steps []files
	}{
		{"one class", with(nil), []files{gone, back}},
		{"by its module", with(files{"web/one.py": module, "web/two.py": aliased}), []files{gone, back}},
		{"another name", with(files{"web/one.py": "from app.options import Options as O\n" + strings.ReplaceAll(use, "Options", "O")}), []files{gone, back}},
		{"an annotation and a base class", with(files{"web/one.py": "from app.options import Options" + typed, "web/two.py": "from app.options import Options\n\n\nclass More(Options):\n    def run(self):\n        return self.insert('b')\n"}), []files{gone, back}},
		{"another class has the method", with(files{"lib/other.py": other}), []files{gone, back}},
		{"another class has the method, by its module", with(files{"lib/other.py": other, "web/one.py": module}), []files{gone, back}},
		{"another class has the method only meanwhile", with(nil), []files{
			{"app/options.py": rest, "lib/other.py": onlyIns}, {"app/options.py": class, "lib/other.py": "x = 1\n"}}},
		{"back without the method", with(nil), []files{gone, {"app/options.py": bare}, back}},
		{"back without the method, which another class has", with(files{"lib/other.py": other}), []files{gone, {"app/options.py": bare}, back}},
		{"a relative import", with(files{"app/one.py": "from .options import Options" + use, "app/two.py": "from . import options\n\n\ndef make():\n    o = options.Options()\n    return o\n"}), []files{gone, back}},
		{"through the package", with(files{"app/__init__.py": "from app.options import Options\n", "web/one.py": "from app import Options" + use}), []files{gone, back}},
		{"through the package, relative", with(files{"app/__init__.py": "from .options import Options\n", "web/one.py": "from app import Options" + use}), []files{gone, back}},
		{"through the package, renamed", with(files{"app/__init__.py": "from .options import Options as Opts\n", "web/one.py": "from app import Opts\n" + strings.ReplaceAll(use, "Options", "Opts")}), []files{gone, back}},
		{"through the package, star", with(files{"app/__init__.py": "from .options import *\n", "web/one.py": "from app import Options" + use}), []files{gone, back}},
		{"through two packages", with(files{"app/sub/__init__.py": "from .options import Options\n", "app/sub/options.py": class, "app/__init__.py": "from .sub import Options\n", "web/one.py": "from app import Options" + use}),
			[]files{{"app/sub/options.py": rest}, {"app/sub/options.py": class}}},
		{"several files at once", with(files{"app/more.py": "class More:\n    def go(self):\n        return 1\n", "web/two.py": "from app.more import More\n\n\ndef run():\n    return More().go()\n"}), []files{
			{"app/options.py": rest, "app/more.py": "x = 1\n"}, {"app/options.py": class, "app/more.py": "class More:\n    def go(self):\n        return 1\n"}}},
		{"passed on by a module that is no package", with(files{"app/api.py": "from app.options import Options\n", "web/one.py": "from app.api import Options" + use}), []files{gone, back}},
		{"only the method goes", with(files{"web/two.py": "from app.options import Options\n\n\nclass More(Options):\n    def run(self):\n        return self.insert('b')\n"}), []files{
			{"app/options.py": bare}, back}},
		{"a module in src", files{"src/app/__init__.py": "", "src/app/options.py": class, "web/one.py": "from app.options import Options" + use}, []files{
			{"src/app/options.py": rest}, {"src/app/options.py": class}}},
		{"a class of the package itself", files{"app/__init__.py": class, "web/one.py": "from app import Options" + use}, []files{
			{"app/__init__.py": rest}, {"app/__init__.py": class}}},
		{"first written after its import", with(files{"app/options.py": rest}), []files{back}},
		{"a class that moves within its file", with(nil), []files{{"app/options.py": "\n\nX = 1\n" + class}, gone, {"app/options.py": "\n\n\n" + class}}},
		{"a file that uses it is saved too", with(files{"web/two.py": "from app.options import Options" + use}), []files{
			{"app/options.py": rest, "web/two.py": "from app.options import Options" + use + "\n\ndef a():\n    return 1\n"},
			{"app/options.py": class, "web/two.py": "from app.options import Options" + use + "\n\ndef b():\n    return 2\n"}}},
		{"a function", with(files{"web/two.py": "from app.options import rest\n\n\ndef run():\n    return rest(1)\n"}), []files{
			{"app/options.py": strings.TrimPrefix(class, rest)}, back}},
		{"a function, by its module", with(files{"web/one.py": "import app.options\n\n\ndef run():\n    return app.options.rest(1)\n"}), []files{
			{"app/options.py": strings.TrimPrefix(class, rest)}, back}},
		{"first written after its import, by its module", with(files{"app/options.py": rest, "web/one.py": module, "web/two.py": aliased}), []files{back, gone, back}},
		{"another name of the module waits too", with(files{"app/options.py": rest, "web/one.py": module + "\n\ndef more():\n    return app.options.missing()\n"}), []files{back, gone, back}},
		{"through the package by its module, renamed", with(files{"app/__init__.py": "from .options import Options as Opts\n", "web/one.py": "import app\n\n\ndef make():\n    o = app.Opts()\n    return o\n"}), []files{gone, back}},
		{"a use as a value", with(files{"web/one.py": "from app.options import Options\n\n\ndef make(o):\n    return isinstance(o, Options)\n"}), []files{gone, back, gone, back}},
		{"an edit in place, then gone", with(nil), []files{{"app/options.py": class + "        # more\n"}, gone, back}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkLinksAfterSaves(t, tc.files, tc.steps, saveInABatch)
		})
	}
	for name, files := range map[string]files{
		"one class": with(nil), "another class has the method": with(files{"lib/other.py": other}),
		"by its module":       with(files{"web/one.py": module, "web/two.py": aliased}),
		"through the package": with(files{"app/__init__.py": "from .options import Options\n", "web/one.py": "from app import Options" + use}),
	} {
		t.Run(name+", one file at a time", func(t *testing.T) {
			t.Parallel()
			checkLinksAfterSaves(t, files, []map[string]string{gone, back}, func(idx *Indexer, dir string, saved []string) error {
				file := filepath.Join(dir, filepath.FromSlash(saved[0]))
				if err := idx.IndexFile(file); err != nil {
					return err
				}
				return idx.IndexFile(file) // and once more without a change
			})
		})
		t.Run(name+", by the watcher", func(t *testing.T) {
			t.Parallel()
			checkLinksAfterSaves(t, files, []map[string]string{gone, back}, func(idx *Indexer, dir string, saved []string) error {
				_, err := idx.incrementalWatcherPaths(dir, []string{filepath.Join(dir, filepath.FromSlash(saved[0]))}, incrementalPathMode{forceExplicitFiles: true, exactPointSemantic: true})
				return err
			})
		})
	}
}

// More files use the class than the pass over the files that a change affects takes.
func TestLinksOfManyFilesFollowAClassThatGoesAndComesBack(t *testing.T) {
	t.Parallel()
	const rest = "def rest(x):\n    return x\n"
	const class = rest + "\n\nclass Options:\n    def insert(self, a):\n        return a\n"
	files := map[string]string{"app/__init__.py": "", "app/options.py": class}
	for i := range defaultAffectedByMax + 5 {
		files[fmt.Sprintf("web/m%d.py", i)] = "from app.options import Options\n\n\ndef make():\n    o = Options()\n    o.insert('a')\n    return o\n"
	}
	checkLinksAfterSaves(t, files, []map[string]string{{"app/options.py": rest}, {"app/options.py": class}}, saveInABatch)
}

// The calls of a logger in files that never name its class near the call: the logger is an
// attribute, or a helper returns it. Another class has the only other method of the name, and
// another module a class of the same name. That is how Twisted uses its Logger.
func TestCallsThroughHelpersFollowAClassThatGoesAndComesBack(t *testing.T) {
	type files = map[string]string
	const (
		helper = "\n\n_loggerFor = lambda obj: obj\n"
		class  = "class Logger:\n    def info(self, text):\n        return self.emit(text)\n\n    def emit(self, text):\n        return text\n" + helper
		source = "tw/logger/_logger.py"
	)
	tree := files{
		"tw/__init__.py": "", "tw/web/__init__.py": "", "tw/python/__init__.py": "", "tw/net/__init__.py": "", source: class,
		"tw/logger/__init__.py": "from ._logger import Logger, _loggerFor\n",
		"tw/web/client.py":      "class FakeResponse:\n    def info(self):\n        return 1\n",
		"tw/python/log.py":      "class Logger:\n    def prefix(self):\n        return '-'\n",
		"docs/ad_hoc.py":        "from tw.logger import Logger\n\n\nclass AdHoc:\n    log = Logger(namespace='ad_hoc')\n\n    def logMessage(self):\n        self.log.info('message')\n",
		"tw/net/protocol.py":    "from tw.logger import _loggerFor\n\n\nclass Factory:\n    def doStart(self):\n        _loggerFor(self).info('start')\n\n    def doStop(self):\n        _loggerFor(self).info('stop')\n",
		"tw/net/signals.py":     "from tw.python import log\n\n\nclass Waker(log.Logger):\n    def wake(self):\n        return 1\n",
		"tw/logger/_util.py":    "from typing import List\n\nfrom ._logger import Logger\n\n\ndef trace(items):\n    lineage: List[Logger] = []\n    return lineage\n",
		"tw/logger/_io.py":      "from ._logger import Logger\n\n\nclass LoggingFile:\n    def __init__(self, logger: Logger):\n        self.log = logger\n\n    def write(self, text):\n        self.log.emit(text)\n",
	}
	gone, back := files{source: strings.TrimLeft(helper, "\n")}, files{source: class}
	for name, tc := range map[string]struct {
		first files // what differs at the start
		steps []files
	}{
		"goes and comes back": {nil, []files{gone, back, gone, back}},
		"first written later": {gone, []files{back, gone, back}},
		"only the method":     {nil, []files{{source: strings.ReplaceAll(class, "def info", "def note")}, back}},
		"saved while away":    {nil, []files{gone, {source: gone[source] + "\nX = 1\n"}, back}},
	} {
		files := maps.Clone(tree)
		maps.Copy(files, tc.first)
		if tc.first != nil {
			// Its base class log.Logger is linked rightly until the other Logger comes. A new index
			// takes that one then, by the name alone, and a save leaves the link as it is.
			delete(files, "tw/net/signals.py")
		}
		for how, save := range map[string]func(idx *Indexer, dir string, saved []string) error{
			"batch": saveInABatch,
			"one file": func(idx *Indexer, dir string, saved []string) error {
				return idx.IndexFile(filepath.Join(dir, filepath.FromSlash(saved[0])))
			},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				t.Parallel()
				checkLinksAfterSaves(t, files, tc.steps, save)
			})
		}
		// The daemon looks at open calls once more after a save, across repositories.
		t.Run(name+"/workspace", func(t *testing.T) {
			root := builderTempDir(t, "repo")
			builderWriteTree(t, root, files)
			entry := config.RepoEntry{Name: builderRepoPrefix, Path: root}
			mi, store := ambiguousCallIndexer(t, entry)
			unchanged := slices.DeleteFunc(slices.Collect(maps.Keys(files)), func(name string) bool { return name == source })
			for _, step := range tc.steps {
				path := filepath.Join(root, filepath.FromSlash(source))
				bumpMtime(t, path, step[source])
				_, err := mi.IncrementalReindexRepo(builderRepoPrefix, []string{path})
				require.NoError(t, err)
				fresh := graph.New()
				indexOfTree(t, fresh, root)
				require.Equal(t, linksOutOf(fresh, unchanged, []string{source}), linksOutOf(store, unchanged, []string{source}))
			}
		})
	}
}

// JavaScript and TypeScript files that import the class by its path or by the name of its package,
// while another class has a method of the name.
func TestScriptLinksFollowAClassThatGoesAndComesBack(t *testing.T) {
	const (
		rest  = "export function rest(x) { return x; }\n"
		class = rest + "export class Options {\n  insert(a) { return a; }\n}\n"
		use   = "export function make() {\n  const o = new Options();\n  o.insert('a');\n  return o;\n}\n"
		other = "export class Other {\n  insert(a) { return a; }\n}\n"
	)
	for _, ext := range []string{".js", ".ts"} {
		t.Run("by its path, "+ext, func(t *testing.T) {
			t.Parallel()
			checkLinksAfterSaves(t, map[string]string{"src/options" + ext: class, "lib/other" + ext: other, "web/one" + ext: "import { Options } from '../src/options';\n" + use},
				[]map[string]string{{"src/options" + ext: rest}, {"src/options" + ext: class}}, saveInABatch)
		})
		t.Run("by its package, "+ext, func(t *testing.T) {
			t.Parallel()
			checkLinksAfterSaves(t, map[string]string{
				"package.json":                    "{\"name\": \"root\", \"private\": true, \"workspaces\": [\"packages/*\"]}\n",
				"packages/core/package.json":      "{\"name\": \"@x/core\", \"version\": \"1.0.0\", \"main\": \"src/index" + ext + "\"}\n",
				"packages/web/package.json":       "{\"name\": \"@x/web\", \"version\": \"1.0.0\", \"dependencies\": {\"@x/core\": \"workspace:*\"}}\n",
				"packages/core/src/options" + ext: class, "packages/core/src/index" + ext: "export * from './options';\n",
				"packages/lib/other" + ext: other, "packages/web/src/one" + ext: "import { Options } from '@x/core';\n" + use,
			}, []map[string]string{{"packages/core/src/options" + ext: rest}, {"packages/core/src/options" + ext: class}}, saveInABatch)
		})
	}
}

func saveInABatch(idx *Indexer, dir string, saved []string) error {
	_, err := idx.IncrementalReindexPaths(dir, saved)
	return err
}

func indexOfTree(t *testing.T, store graph.Store, dir string) *Indexer {
	t.Helper()
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx
}

// checkLinksAfterSaves indexes files, saves the files of each step, and compares the links of the
// files that no step saves with those of a new index after every step.
func checkLinksAfterSaves(t *testing.T, files map[string]string, steps []map[string]string, save func(idx *Indexer, dir string, saved []string) error) {
	t.Helper()
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, files)
	store := builderOpenStore(t, "saves")
	idx := indexOfTree(t, store, dir)
	var unchanged, definitions []string
	for _, step := range steps {
		definitions = append(definitions, slices.Collect(maps.Keys(step))...)
	}
	for name := range files {
		if !slices.ContainsFunc(steps, func(step map[string]string) bool { _, saved := step[name]; return saved }) {
			unchanged = append(unchanged, name)
		}
	}
	for i, step := range steps {
		for name, body := range step {
			file := filepath.Join(dir, filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
			require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
		}
		require.NoError(t, save(idx, dir, slices.Sorted(maps.Keys(step))))
		clean := graph.New()
		indexOfTree(t, clean, dir)
		got, want := linksOutOf(store, unchanged, definitions), linksOutOf(clean, unchanged, definitions)
		for _, link := range got {
			if !slices.Contains(want, link) {
				t.Errorf("step %d has    %s", i+1, link)
			}
		}
		for _, link := range want {
			if !slices.Contains(got, link) {
				t.Errorf("step %d misses %s", i+1, link)
			}
		}
	}
}
