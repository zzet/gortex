//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

// typedIndex indexes dir with the type analysis, which a save doesn't run.
func typedIndex(t *testing.T, dir string) *Indexer {
	t.Helper()
	idx, _ := newSQLiteIndexer(t)
	types := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	for _, p := range tstypes.DefaultProviders(zap.NewNop()) {
		types.RegisterProvider(p)
	}
	idx.SetSemanticManager(types)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx
}

// callsInRepository lists the calls of a file to declarations of the repository.
func callsInRepository(g graph.Reader, file string) []string {
	var out []string
	for _, e := range g.AllEdges() {
		if e.Kind != graph.EdgeCalls || e.FilePath != file {
			continue
		}
		if n := g.GetNode(e.To); n != nil && n.FilePath != "" && !strings.HasPrefix(e.To, "external-call::") {
			out = append(out, fmt.Sprintf("%d %s", e.Line, e.To))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// A file that is read again only because a file it imports was added keeps the links that have
// nothing to do with that file, also those that only the type analysis finds. What the added file
// can be meant by is looked up again.
func TestImporterOfAnAddedFileKeepsItsOtherLinks(t *testing.T) {
	type files = map[string]string
	const (
		pyModel  = "class Options:\n    def get_field(self, name):\n        return name\n\n\nclass Form:\n    def is_valid(self):\n        return True\n"
		pyDecoy  = "class Cache:\n    def get_field(self, name):\n        return name\n\n    def is_valid(self):\n        return False\n"
		pyChecks = "def check(value):\n    return value\n"
		pyUser   = "from shop.model import Options, Form\nfrom shop.checks import check\n\n\nclass Model:\n    def __init__(self):\n        self.meta = Options()\n\n    def field(self):\n        check(1)\n        return self.meta.get_field('a')\n\n\ndef run():\n    form = Form()\n    check(form)\n    return form.is_valid()\n"

		pyInit    = "from shop.engine import Engine\n"
		pyEngine  = "class Engine:\n    def run(self):\n        return 1\n"
		pyThrough = "from shop import Engine\nfrom lib.model import Form\n\n\ndef use():\n    engine = Engine()\n    engine.run()\n    form = Form()\n    return form.is_valid()\n"

		// Without shop/box.py the only method of the name gets the call.
		pyCrate = "class Crate:\n    def fill_up(self):\n        return 1\n"
		pyBox   = "class Box:\n    def fill_up(self):\n        return 2\n"
		pyFill  = "from shop.box import Box\n\n\ndef use(box: Box):\n    return box.fill_up()\n"

		// Only one of two calls of a name in one function has a known receiver.
		pyTwo = "from shop.model import Form\nfrom shop.checks import check\n\n\ndef run(other):\n    form = Form()\n    form.is_valid()\n    other.is_valid()\n    check(form)\n"

		tsModel  = "export class Options {\n  getField(name: string) { return name; }\n}\n"
		tsDecoy  = "export class Cache {\n  getField(name: string) { return name; }\n}\n"
		tsChecks = "export function check(value: number) { return value; }\n"
		tsUser   = "import { Options } from './model';\nimport { check } from './checks';\n\nexport class Model {\n  private meta: Options = new Options();\n\n  field() {\n    check(1);\n    return this.meta.getField('a');\n  }\n}\n"
	)
	python := files{"shop/model.py": pyModel, "shop/decoy.py": pyDecoy, "shop/user.py": pyUser}
	typescript := files{"src/model.ts": tsModel, "src/decoy.ts": tsDecoy, "src/user.ts": tsUser}
	for _, tc := range []struct {
		name, user, added, body string
		files                   files
		single                  bool   // the importer is read alone, as when it could not be read in the batch
		kept, open              string // a link that has to be there afterwards, or must not
		fewer                   bool   // a new index finds more
	}{
		{name: "python", user: "shop/user.py", added: "shop/checks.py", body: pyChecks, files: python, kept: "11 shop/model.py::Options.get_field"},
		{name: "python, one file at a time", user: "shop/user.py", added: "shop/checks.py", body: pyChecks, files: python, single: true, kept: "11 shop/model.py::Options.get_field"},
		{name: "python, a package that exports a class", user: "app/user.py", added: "shop/__init__.py", body: pyInit,
			files: files{"shop/engine.py": pyEngine, "lib/model.py": pyModel, "lib/decoy.py": pyDecoy, "app/user.py": pyThrough}, kept: "9 lib/model.py::Form.is_valid", fewer: true},
		{name: "python, a call that was linked by its name", user: "shop/user.py", added: "shop/box.py", body: pyBox,
			files: files{"shop/crate.py": pyCrate, "shop/user.py": pyFill}, kept: "5 shop/box.py::Box.fill_up", open: "5 shop/crate.py::Crate.fill_up"},
		{name: "python, an open call of the same name", user: "shop/user.py", added: "shop/checks.py", body: pyChecks,
			files: files{"shop/model.py": pyModel, "shop/decoy.py": pyDecoy, "shop/user.py": pyTwo}, kept: "7 shop/model.py::Form.is_valid", open: "8 shop/model.py::Form.is_valid"},
		{name: "typescript", user: "src/user.ts", added: "src/checks.ts", body: tsChecks, files: typescript, kept: "9 src/model.ts::Options.getField"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			builderWriteTree(t, dir, tc.files)
			idx := typedIndex(t, dir)
			user, added := filepath.Join(dir, filepath.FromSlash(tc.user)), filepath.Join(dir, filepath.FromSlash(tc.added))
			require.NoError(t, os.MkdirAll(filepath.Dir(added), 0o755))
			require.NoError(t, os.WriteFile(added, []byte(tc.body), 0o600))
			if tc.single {
				require.NoError(t, idx.IndexFile(added))
				importer := map[string]struct{}{user: {}}
				idx.forcedReparse, idx.addedImporters, idx.addedNodes = importer, importer, idx.graph.GetFileNodesByPaths([]string{tc.added})
				prior := idx.graph.GetFileNodes(tc.user)
				require.NoError(t, idx.reindexIncrementalFallback(incrementalFallback{
					filePath: user, graphPath: tc.user, priorNodes: prior, storedGraph: storedExtractionGraphFingerprints(prior),
				}, nil, &DerivedInvalidationPlan{}))
			} else {
				_, err := idx.IncrementalReindexPaths(dir, []string{added})
				require.NoError(t, err)
			}
			got, want := callsInRepository(idx.Graph(), tc.user), callsInRepository(typedIndex(t, dir).Graph(), tc.user)
			require.Contains(t, got, tc.kept)
			if tc.open != "" {
				require.NotContains(t, got, tc.open)
			}
			if tc.fewer {
				require.Subset(t, want, got)
				return
			}
			require.Equal(t, want, got)
		})
	}
}

// The links of a file whose last read failed, or whose settings or extractor changed, are not to
// be trusted, and Rust has rules of its own.
func TestImportersWithOutdatedLinksKeepNone(t *testing.T) {
	idx, _ := newSQLiteIndexer(t)
	idx.SetRootPath(t.TempDir())
	file := func(name string) string { return filepath.Join(idx.rootPath, name) }
	idx.addedImporters = map[string]struct{}{file("added.ts"): {}, file("added.rs"): {}}
	idx.deletionImporterKeys = map[string]map[reuseKey]struct{}{file("gone.ts"): {}, file("failed.ts"): {}, file("saved.ts"): {}}
	idx.savedImporters = map[string]struct{}{file("saved.ts"): {}}
	require.True(t, idx.importerKeepsLinks(file("added.ts")))
	require.True(t, idx.importerKeepsLinks(file("gone.ts")))
	require.False(t, idx.importerKeepsLinks(file("added.rs")))
	require.False(t, idx.importerKeepsLinks(file("other.ts")))
	require.False(t, idx.importerKeepsLinks(file("saved.ts")))
	idx.noteFileIndexFailure(file("failed.ts"), errors.New("failed"))
	require.False(t, idx.importerKeepsLinks(file("failed.ts")))
	idx.resolutionInputsChanged = true
	require.False(t, idx.importerKeepsLinks(file("added.ts")))
	require.False(t, idx.importerKeepsLinks(file("gone.ts")))
}
