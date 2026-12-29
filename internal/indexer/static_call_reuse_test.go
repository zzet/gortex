//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

// An older save could store the wrong target with the correct receiver.
// On upgrade, an unchanged file would then reuse that same wrong target.
func TestUpgradeRepairsReusedStaticCalls(t *testing.T) {
	for _, tc := range []struct {
		ext, checks, caller, wrongTarget string
	}{
		{"rb", "class MyAssert\n  def self.same; end\nend\nclass TextAssert\n  def self.same; end\nend\n",
			"class Order\n  def check\n    Assert.same()\n  end\nend\n", "repo/checks.rb::MyAssert.same"},
		{"php", "<?php\nclass Base {}\n",
			"<?php\nclass Order extends Base {\n    public static function same() {}\n    public function check() { parent::same(); }\n}\n", "repo/order.php::Order.same"},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			w := newStartWorkspace(t, map[string]string{
				"repo/checks." + tc.ext: tc.checks,
				"repo/order." + tc.ext:  tc.caller,
			}, languages.NewRubyExtractor(), languages.NewPHPExtractor())
			store := w.store.(*store_sqlite.Store)
			call := func() *graph.Edge {
				t.Helper()
				for _, e := range store.GetOutEdges("repo/order." + tc.ext + "::Order.check") {
					if e.Kind == graph.EdgeCalls {
						return e
					}
				}
				t.Fatal("missing call to same")
				return nil
			}
			want := w.links()
			require.True(t, graph.IsUnresolvedTarget(call().To), "%v", want)
			require.NotNil(t, store.GetNode(tc.wrongTarget))
			w.startAgain(func() {
				e := call()
				require.True(t, store.RemoveEdge(e.From, e.To, e.Kind))
				e.To, e.Origin = tc.wrongTarget, graph.OriginASTResolved
				store.AddBatch(nil, []*graph.Edge{e})
				require.Equal(t, tc.wrongTarget, call().To)

				state, found, err := store.GetRepoIndexState("repo")
				require.NoError(t, err)
				require.True(t, found)
				state.ExtractorVersions = snapshotJSON(t, map[string]int{"ruby": 3, "php": 7})
				require.NoError(t, store.SetRepoIndexState(state))
			}, nil)
			require.Equal(t, want, w.links())
		})
	}
}

// A confirmed call must not lend its target to an unresolved one, nor
// clash with another class's method of the same name. Exercise both reuse
// paths against the targets of a fresh index, in source order.
func TestSaveKeepsStaticReceiversApart(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	for _, tc := range []struct {
		ext, decl, caller string
	}{
		{"java", `package demo;
class MyAssert { public static void same() {} }
class TextAssert { public static void same() {} }
`, `package demo;
import lib.Assert;
class OrderTest {
    void first() {
        MyAssert.same();
        Assert.same();
    }
    void second() {
        MyAssert.same();
        TextAssert.same();
        MyAssert.same();
    }
}
`},
		{"kt", `package demo
open class MyAssert {
    fun same() {}
    companion object : MyAssert()
}
open class TextAssert {
    fun same() {}
    companion object : TextAssert()
}
`, `package demo
import lib.Assert
class OrderTest {
    fun first() {
        MyAssert.same()
        Assert.same()
    }
    fun second() {
        MyAssert.same()
        TextAssert.same()
        MyAssert.same()
    }
}
`},
		{"py", `class MyAssert:
    @staticmethod
    def same(): pass
class TextAssert:
    @staticmethod
    def same(): pass
`, `from checks import *
from lib import *
def first():
    MyAssert.same()
    Assert.same()
def second():
    MyAssert.same()
    TextAssert.same()
    MyAssert.same()
`},
		{"rb", `class MyAssert
  def self.same; end
end
class TextAssert
  def self.same; end
end
`, `class OrderTest
  def first
    MyAssert.same()
    Assert.same()
  end
  def second
    MyAssert.same()
    TextAssert.same()
    MyAssert.same()
  end
end
`},
		{"php", `<?php
class Base { public static function other() {} }
`, `<?php
class OrderTest extends Base {
    public static function same() {}
    public function first() {
        self::same();
        parent::same();
    }
}
`},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			decl, caller := "checks."+tc.ext, "caller."+tc.ext
			mine := decl + "::MyAssert.same"
			open := graph.UnresolvedMarker + "*.same"
			want := []string{mine, open, mine, decl + "::TextAssert.same", mine}
			if tc.ext == "php" {
				want = []string{caller + "::OrderTest.same", open}
			}
			for _, batch := range [][][]string{
				{{caller}},
				{{decl}, {caller}},
				{{decl, caller}},
			} {
				dir := t.TempDir()
				writeFile(t, filepath.Join(dir, decl), tc.decl)
				writeFile(t, filepath.Join(dir, caller), tc.caller)
				indexed := func() *Indexer {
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
				targets := func(idx *Indexer) []string {
					var calls []*graph.Edge
					for _, e := range idx.Graph().AllEdges() {
						if e.Kind == graph.EdgeCalls && e.FilePath == caller && strings.HasSuffix(e.To, ".same") {
							calls = append(calls, e)
						}
					}
					slices.SortFunc(calls, func(a, b *graph.Edge) int { return a.Line - b.Line })
					var result []string
					for _, e := range calls {
						result = append(result, e.To)
					}
					return result
				}
				idx := indexed()
				require.Equal(t, want, targets(idx), "initial index")
				for _, paths := range batch {
					var files []string
					for _, rel := range paths {
						path := filepath.Join(dir, rel)
						b, err := os.ReadFile(path)
						require.NoError(t, err)
						writeFile(t, path, "\n"+string(b))
						files = append(files, path)
					}
					_, err := idx.IncrementalReindexPaths(dir, files)
					require.NoError(t, err)
					require.Equal(t, want, targets(idx), "after saving %v", paths)
				}
				require.Equal(t, want, targets(indexed()), "fresh index after %v", batch)
			}
		})
	}
}
