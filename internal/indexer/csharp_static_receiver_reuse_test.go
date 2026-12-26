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
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

// A method that calls StringAssert.AreEqual of the project and Assert.AreEqual of a
// library has two calls of one name, and the extractor knows the type of neither receiver.
// The type analysis links the first one in a new index and doesn't run again after a save,
// which has to keep that link and leave the other call open.
// Renamed has a local variable whose type only the analysis finds, and a save that gives
// the variable another name keeps its links as well.
func TestSaveKeepsCSharpStaticCallsOfOneNameApart(t *testing.T) {
	const asserts, caller = "Asserts.cs", "OrderTest.cs"
	files := map[string]string{
		asserts: `namespace Demo.Tests
{
    public static class StringAssert
    {
        public static void AreEqual(string expected, string actual) { }
    }

    public static class CollectionAssert
    {
        public static void AreEqual(object[] expected, object[] actual) { }
    }

    public class Job
    {
        public void Run() { }
    }

    public class Task
    {
        public void Run() { }
    }
}
`,
		caller: `using NUnit.Framework;

namespace Demo.Tests
{
    public class OrderTest
    {
        public void ProjectFirst(string json)
        {
            StringAssert.AreEqual("a", json);
            Assert.AreEqual(1, json.Length);
        }

        public void LibraryFirst(string json)
        {
            Assert.AreEqual(1, json.Length);
            StringAssert.AreEqual("b", json);
        }

        public void TwoOfTheProject(string json, object[] items)
        {
            StringAssert.AreEqual("c", json);
            CollectionAssert.AreEqual(items, items);
        }

        public void Twice(string json)
        {
            StringAssert.AreEqual("e", json);
            StringAssert.AreEqual("f", json);
        }

        public void AllThree(string json, object[] items)
        {
            StringAssert.AreEqual("d", json);
            CollectionAssert.AreEqual(items, items);
            Assert.AreEqual(1, json.Length);
        }

        public void Locals()
        {
            var a = Outside.First();
            var b = Outside.Second();
            a.Run();
            b.Run();
        }

        public void Renamed()
        {
            var job = Make();
            job.Run();
            job.Run();
        }

        private Job Make() { return new Job(); }
    }
}
`,
	}
	const (
		stringAssert     = asserts + "::StringAssert.AreEqual"
		collectionAssert = asserts + "::CollectionAssert.AreEqual"
		open             = graph.UnresolvedMarker + "*.AreEqual"
		openRun          = graph.UnresolvedMarker + "*.Run"
		run              = asserts + "::Job.Run"
	)
	want := map[string][]string{
		"ProjectFirst":    {stringAssert, open},
		"LibraryFirst":    {open, stringAssert},
		"TwoOfTheProject": {stringAssert, collectionAssert},
		"Twice":           {stringAssert, stringAssert},
		"AllThree":        {stringAssert, collectionAssert, open},
		"Locals":          {openRun, openRun},
		"Renamed":         {run, run},
	}
	for _, tc := range []struct {
		name  string
		saves [][]string
	}{
		{"the calling file", [][]string{{caller}}},
		{"the declaring file, then the calling file", [][]string{{asserts}, {caller}}},
		{"both files at once", [][]string{{asserts, caller}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, text := range files {
				writeFile(t, filepath.Join(dir, name), text)
			}
			indexed := func() *Indexer {
				idx, _ := newSQLiteIndexer(t)
				types := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
				types.RegisterProvider(tstypes.NewProvider(tstypes.CSharpSpec(), zap.NewNop()))
				idx.SetSemanticManager(types)
				idx.SetRootPath(dir)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				return idx
			}
			// The targets of the calls in each method, in the order of the lines.
			targets := func(idx *Indexer) map[string][]string {
				out := make(map[string][]string, len(want))
				for method := range want {
					var calls []*graph.Edge
					for _, e := range idx.Graph().GetOutEdges(caller + "::OrderTest." + method) {
						if e.Kind == graph.EdgeCalls && (strings.HasSuffix(e.To, ".AreEqual") || strings.HasSuffix(e.To, ".Run")) {
							calls = append(calls, e)
						}
					}
					slices.SortFunc(calls, func(a, b *graph.Edge) int { return a.Line - b.Line })
					for _, e := range calls {
						out[method] = append(out[method], e.To)
					}
				}
				return out
			}
			idx := indexed()
			require.Equal(t, want, targets(idx), "a new index")

			for _, save := range tc.saves {
				var paths []string
				for _, name := range save {
					path := filepath.Join(dir, name)
					text, err := os.ReadFile(path)
					require.NoError(t, err)
					// One more line at the top, and a local variable gets another name.
					writeFile(t, path, "// saved\n"+strings.ReplaceAll(string(text), "job", "work"))
					paths = append(paths, path)
				}
				_, err := idx.IncrementalReindexPaths(dir, paths)
				require.NoError(t, err)
				require.Equal(t, want, targets(idx), "after saving %v", save)
			}
			require.Equal(t, want, targets(indexed()), "a new index of the saved files")
		})
	}
}
