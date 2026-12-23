//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// A callable used as a value is extracted as `reads`. When the cross-package
// guard takes its bind back, the stored row says so (`guard_reverted`), and a
// save must not lose that: the file's other references may be carried over a
// save, this one has to be resolved again.

// revertSavePaths are the ways a save reaches the index. Each indexes root into
// g and returns the function that saves one changed file.
var revertSavePaths = map[string]func(t *testing.T, g graph.Store, root string) func(path string) error{
	"IndexFile": func(t *testing.T, g graph.Store, root string) func(string) error {
		return indexRevertRepo(t, g, root).IndexFile
	},
	"IncrementalReindexPaths": func(t *testing.T, g graph.Store, root string) func(string) error {
		idx := indexRevertRepo(t, g, root)
		return func(path string) error {
			_, err := idx.IncrementalReindexPaths(root, []string{path})
			return err
		}
	},
	"IncrementalReindexRepo": func(t *testing.T, g graph.Store, root string) func(string) error {
		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: builderRepoPrefix, Path: root}}}
		gc.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(gc.ConfigPath())
		require.NoError(t, err)
		mi := NewMultiIndexer(g, builderGoRegistry(), search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { _ = mi.Close(context.Background()) })
		_, err = mi.IndexAll()
		require.NoError(t, err)
		return func(path string) error {
			_, err := mi.IncrementalReindexRepo(builderRepoPrefix, []string{path})
			return err
		}
	},
}

func indexRevertRepo(t *testing.T, g graph.Store, root string) *Indexer {
	t.Helper()
	cfg := config.Default().Index
	cfg.Workers = 1
	idx := New(g, builderGoRegistry(), cfg, zap.NewNop())
	idx.SetRepoPrefix(builderRepoPrefix)
	_, err := idx.Index(root)
	require.NoError(t, err)
	return idx
}

type revertSave struct{ file, source string }

// revertTree is package p, whose a.go uses Handle or Free as a value without
// importing package r, which declares them.
func revertTree(caller string) map[string]string {
	return map[string]string{
		"go.mod":     "module example.test/m\n\ngo 1.23\n",
		"p/a.go":     caller,
		"p/decl.go":  "package p\n\nimport \"example.test/m/r\"\n\ntype Conn = r.T\n\nfunc use(any) {}\n",
		"p/local.go": "package p\n",
		"r/r.go":     "package r\n\ntype T struct{}\n\nfunc (T) Handle() {}\n\nfunc Free() {}\n",
		"s/s.go":     "package s\n\ntype U struct{}\n",
	}
}

// savedAndWholeRows indexes tree, applies the saves, and returns the caller's
// rows next to those of a whole index of the resulting text. It leaves out the
// combinations named in except, as "store/path".
func savedAndWholeRows(t *testing.T, tree map[string]string, saves []revertSave, check func(t *testing.T, saved, whole []string), except ...string) {
	for backend, open := range map[string]func(*testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": func(t *testing.T) graph.Store { return builderOpenStore(t, "graph") },
	} {
		for path, index := range revertSavePaths {
			if slices.Contains(except, backend+"/"+path) {
				continue
			}
			t.Run(backend+"/"+path, func(t *testing.T) {
				root := builderTempDir(t, "repo")
				builderWriteTree(t, root, tree)
				saved, whole := open(t), open(t)
				save := index(t, saved, root)
				for _, s := range saves {
					file := filepath.Join(root, filepath.FromSlash(s.file))
					bumpMtime(t, file, s.source)
					require.NoError(t, save(file))
				}
				index(t, whole, root)
				check(t, revertRows(saved), revertRows(whole))
			})
		}
	}
}

// noProvenance is what the guard leaves of a bind it took back.
const noProvenance = " origin= confidence=0 label="

// revertRows renders the rows of p/a.go::Caller that use Handle or Free.
func revertRows(g graph.Store) []string {
	var rows []string
	for _, e := range g.GetOutEdges(builderRepoPrefix + "/p/a.go::Caller") {
		if e.Kind != graph.EdgeReads && e.Kind != graph.EdgeReferences ||
			strings.HasPrefix(e.To, graph.FnValuePlaceholderMarker) ||
			!strings.Contains(e.To, "Handle") && !strings.Contains(e.To, "Free") {
			continue
		}
		rows = append(rows, fmt.Sprintf("%d %s %s reverted=%t promoted=%t origin=%s confidence=%g label=%s", e.Line, e.Kind,
			strings.TrimPrefix(e.To, builderRepoPrefix+"/"), e.Meta["guard_reverted"] == true, e.Meta["promoted_read"] == true,
			e.Origin, e.Confidence, e.ConfidenceLabel))
	}
	sort.Strings(rows)
	return rows
}

// withoutConfidence cuts the confidence and its label off rendered rows.
func withoutConfidence(rows []string) []string {
	cut := make([]string, len(rows))
	for i, row := range rows {
		cut[i], _, _ = strings.Cut(row, " confidence=")
	}
	return cut
}

func TestSaveOfAGuardRevertedReadMatchesAWholeIndex(t *testing.T) {
	const (
		bare     = "package p\n\nfunc Caller() {\n\tuse(Free)\n}\n"
		member   = "package p\n\nfunc Caller(c Conn) {\n\tuse(c.Handle)\n}\n"
		appended = "\nfunc Later() {}\n"
		param    = "package p\n\nfunc Caller(Free string) {\n\tif true {\n\t\t_ = 1\n\t\tuse(Free)\n\t}\n}\n"
	)
	memberTree := revertTree(member)
	memberTree["p/local.go"] = "package p\n\ntype L struct{}\n\nfunc (L) Handle() {}\n"

	for _, tc := range []struct {
		name  string
		tree  map[string]string
		saves []revertSave
		want  string
		// anyConfidence leaves the confidence and its label out of the comparison.
		anyConfidence bool
	}{
		{"function appended", revertTree(bare), []revertSave{{"p/a.go", bare + appended}},
			"4 reads unresolved::Free reverted=true promoted=false" + noProvenance, false},
		{"comment appended by a second save", revertTree(bare),
			[]revertSave{{"p/a.go", bare + appended}, {"p/a.go", bare + appended + "\n// Done.\n"}},
			"4 reads unresolved::Free reverted=true promoted=false" + noProvenance, false},
		{"import added", revertTree(bare),
			[]revertSave{{"p/a.go", strings.Replace(bare, "\nfunc", "\nimport . \"example.test/m/r\"\n\nfunc", 1)}},
			"6 references r/r.go::Free reverted=false promoted=true origin=text_matched confidence=0 label=", false},
		// Removing L.Handle parks the caller's reference and the guard reverts
		// the next guess; saving the caller then finds the one Handle left. A whole
		// index also registers c.Handle as a callback, which lowers the confidence
		// from 0.7 to 0.45. A save does not, nor does indexing a repository into
		// SQLite, so only the rest of the row can be compared.
		{"member read", memberTree, []revertSave{{"p/local.go", "package p\n"}, {"p/a.go", member + appended}},
			"4 references r/r.go::T.Handle reverted=false promoted=true origin=ast_inferred", true},
		// The read is bound to the parameter after the revert.
		{"parameter shadowed", revertTree(param),
			[]revertSave{{"p/a.go", strings.Replace(param, "_ = 1", "Free := 2", 1)}},
			"6 reads p/a.go::Caller#local:Free@+3 reverted=true promoted=false" + noProvenance, false},
		{"parameter added", revertTree(bare),
			[]revertSave{{"p/a.go", strings.Replace(bare, "Caller()", "Caller(Free string)", 1)}},
			"4 reads p/a.go::Caller#param:Free reverted=true promoted=false" + noProvenance, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			savedAndWholeRows(t, tc.tree, tc.saves, func(t *testing.T, saved, whole []string) {
				if tc.anyConfidence {
					saved, whole = withoutConfidence(saved), withoutConfidence(whole)
				}
				require.Equal(t, []string{tc.want}, whole, "whole index")
				assert.Equal(t, whole, saved, "a save stores what a whole index of the same text stores")
			})
		})
	}
}

// The callback pass registers the same value at the same site, so its row
// replaces the promoted one. Moving Handle to a package the caller cannot reach
// then parks the reference and reverts it: it must be a read again.
func TestCallbackRegistrationKeepsAPromotedReadRevertible(t *testing.T) {
	tree := revertTree("package p\n\nfunc Caller(c Conn) {\n\tuse(c.Handle)\n}\n")
	savedAndWholeRows(t, tree, []revertSave{
		{"r/r.go", strings.Replace(tree["r/r.go"], "Handle", "Gone", 1)},
		{"s/s.go", tree["s/s.go"] + "\nfunc (U) Handle() {}\n"},
	}, func(t *testing.T, saved, _ []string) {
		assert.Equal(t, []string{"4 reads unresolved::Handle reverted=true promoted=false" + noProvenance}, saved)
	})
}

// A save can republish a callback registration instead of resolving it again.
// `use(Handle)` is a promoted read and a registration in one row; `fn := Handle`
// is only a registration, so the republished row must not keep the record.
//
// SQLite with IncrementalReindexRepo is left out: that save loses the
// registration, so the store holds no row for the site to compare.
func TestRepublishedRegistrationDropsAStalePromotionRecord(t *testing.T) {
	const source = "package p\n\nfunc Handle() {}\n\nfunc Caller() {\n\tuse(Handle)\n}\n"
	savedAndWholeRows(t, revertTree(source), []revertSave{
		{"p/a.go", strings.Replace(source, "use(Handle)", "fn := Handle\n\tuse(fn)", 1)},
	}, func(t *testing.T, saved, whole []string) {
		require.Equal(t, []string{"6 references p/a.go::Handle reverted=false promoted=false origin=ast_inferred confidence=0.6 label=INFERRED"},
			whole, "whole index")
		assert.Equal(t, whole, saved, "a save stores what a whole index of the same text stores")
	}, "sqlite/IncrementalReindexRepo")
}
