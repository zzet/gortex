//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// The indexer blanks conditional-compilation directive lines before the C#
// extractor parses a .cs file, so the extractor never reads a directive
// there. A file that had one must still type no receiver from its own
// members: the field under the dead branch below is not the `db` the read
// names, the primary-constructor parameter is. A file without a directive
// keeps its typed read. Both hold on a full index, on a single-file
// reindex and on an incremental pass over changed files.
func TestIndex_CSharpMemberReceiverSkipsDirectiveFiles(t *testing.T) {
	const (
		deadBranch = `namespace App.Data;
public class DeadBranch(AppDbContext db)
{
#if NEVER_DEFINED
    private readonly ArchiveContext db = new();
#endif
    public object All() => db.Orders;
}
`
		conditional = `namespace App.Data;
public class Diagnostics
{
    private readonly AppDbContext _db;
#if DEBUG
    public int Debug() => 0;
#else
    public int Release() => 1;
#endif
    public object Always() => _db.Orders;
}
`
		plain = `namespace App.Data;
public class Plain
{
    private readonly AppDbContext _db;
    public object All() => _db.Orders;
}
`
	)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Contexts.cs"), `namespace App.Data;
public class Order { }
public class AppDbContext : DbContext { public DbSet<Order> Orders { get; set; } }
public class ArchiveContext : DbContext { public DbSet<Order> Orders { get; set; } }
`)
	sources := map[string]string{
		"DeadBranch.cs": deadBranch, "Conditional.cs": conditional, "Plain.cs": plain,
		"Comment.cs": strings.Replace(plain, "class Plain", "/*\n#if DEBUG\n*/\nclass Comment", 1),
	}
	for name, src := range sources {
		writeFile(t, filepath.Join(dir, name), src)
	}

	store := &indexStateStore{Store: graph.New()}
	reg := parser.NewRegistry()
	reg.Register(languages.NewCSharpExtractor())
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)

	check := func(pass string) {
		t.Helper()
		ordersRead := func(file string) *graph.Edge {
			t.Helper()
			var reads []*graph.Edge
			for _, ed := range store.AllEdges() {
				if ed.Kind == graph.EdgeReads && ed.FilePath == file && strings.HasSuffix(ed.To, ".Orders") {
					reads = append(reads, ed)
				}
			}
			require.Len(t, reads, 1, "%s: %s reads Orders once", pass, file)
			return reads[0]
		}
		for _, file := range []string{"DeadBranch.cs", "Conditional.cs", "Comment.cs"} {
			assert.NotContains(t, ordersRead(file).Meta, "receiver_type",
				"%s: %s contains a directive-shaped line", pass, file)
		}
		read := ordersRead("Plain.cs")
		assert.Equal(t, "AppDbContext", read.Meta["receiver_type"], pass)
		assert.Equal(t, "Contexts.cs::AppDbContext.Orders", read.To, pass)
	}

	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)
	check("full index")

	for name := range sources {
		require.NoError(t, idx.IndexFile(filepath.Join(dir, name)))
	}
	check("single-file reindex")

	for name, src := range sources {
		writeFile(t, filepath.Join(dir, name), src+"// changed\n")
	}
	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Equal(t, len(sources), res.StaleFileCount, "the changed files are re-extracted")
	check("incremental reindex")
}

// csharpSpaceBlanker preserves tabs and blanks every other directive byte.
type csharpSpaceBlanker struct{ csharpPreprocBlankTransform }

func (csharpSpaceBlanker) rewrite(_ string, src []byte) []byte {
	return csharpPreprocRe.ReplaceAllFunc(src, func(line []byte) []byte {
		out := bytes.Repeat([]byte{' '}, len(line))
		for i, b := range line {
			if b == '\t' {
				out[i] = b
			}
		}
		return out
	})
}

// TestIndex_CSharpMemberReceiverBlankedDirectiveSpans compares marked and space-blanked graphs.
func TestIndex_CSharpMemberReceiverBlankedDirectiveSpans(t *testing.T) {
	// Each | puts a pair of directive lines inside a source span.
	const fixture = `using Lib.|Services;
using Alias = Lib.|Types;
namespace App.|Data;

public class S(Ctx db) {
    public object Read() => db.Records;
    public object Call() => factory|.Debug.Orders.Find(1);
    public Dictionary<string,|long> Map(List<|int> xs) => null;
}

public record Row(List<|Cell> Cells);
public static class Extensions {
    public static string Show(this (int,|long) pair) {
        (int,|long) local = pair;
        return local.ToString();
    }
}

[Tags.|Tag("one",|"two", "three")]
public class U : App.|Base<Arg> {
    List<|Item> items;
    List<|Order> Orders { get; set; }
    Dictionary<string, List<|Value>> nested;
    public List<|Product> Products { get; } = Make(|1, 2);
    public event Action<|Message> Received;
    public List<|Entry> this[List<|Key> keys] => null;
    public delegate List<|Result> Convert(List<|Input> input);
    public (int,|long) Pair() => default;
    public void Run<T>() where T : IBox<|Bound> {
        List<|Local> Get() => null;
        Func<List<Part>, int> size = (List<|Part> parts) => 0;
        var client = new X.|Y(); client.Execute();
        services.AddScoped<IService<|Item>, Service>();
    }
}
enum Flags { Both = 1 +|2 }

public class Store : Microsoft.EntityFrameworkCore.|DbContext {
    protected override void OnModelCreating(ModelBuilder builder) {
        builder.Entity<Order>().ToTable(@"order|details");
    }
}
`
	source := strings.ReplaceAll(fixture, "|", "\n\t#if DEBUG // #\n#endif\n")
	// Compare the graph at extraction, before the store adds fingerprints
	// of the prepared bytes and the receiver evidence.
	index := func(t *testing.T, src []byte, spaces bool) *parser.ExtractionResult {
		t.Helper()
		reg := parser.NewRegistry()
		extractor := languages.NewCSharpExtractor()
		reg.Register(extractor)
		idx := New(graph.New(), reg, config.IndexConfig{Workers: 1}, zap.NewNop())
		if spaces {
			idx.transforms.prePass = []preParseTransform{csharpSpaceBlanker{}}
		}
		var result *parser.ExtractionResult
		var err error
		if bytes.Contains(src, []byte("\r\n")) {
			// ExtractSource requires stable line endings. The normal index
			// accepts a directive transform that blanks the CR too.
			result, err = extractor.Extract("App.cs", idx.transforms.run("App.cs", src))
		} else {
			result, err = idx.ExtractSource(testCtx(), "App.cs", src)
		}
		require.NoError(t, err)
		t.Cleanup(result.ReleaseTree)
		return result
	}

	for name, eol := range map[string]string{"LF": "\n", "CRLF": "\r\n"} {
		t.Run(name, func(t *testing.T) {
			src := strings.ReplaceAll(source, "\n", eol)
			want := index(t, []byte(src), true)
			got := index(t, []byte(src), false)
			require.NotEmpty(t, want.Nodes)
			require.NotEmpty(t, want.Edges)
			// Only the read through S's primary parameter gains receiver_type.
			var stamped []*graph.Edge
			for _, ed := range want.Edges {
				if ed.From == "App.cs::S.Read" && ed.Kind == graph.EdgeReads && ed.To == "unresolved::*.Records" {
					stamped = append(stamped, ed)
				}
			}
			require.Len(t, stamped, 1)
			require.Equal(t, map[string]any{"receiver_type": "Ctx"}, stamped[0].Meta)
			stamped[0].Meta = nil
			assert.ElementsMatch(t, want.Nodes, got.Nodes)
			assert.ElementsMatch(t, want.Edges, got.Edges)
		})
	}
}
