package indexer

import (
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
	sources := map[string]string{"DeadBranch.cs": deadBranch, "Conditional.cs": conditional, "Plain.cs": plain}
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
		for _, file := range []string{"DeadBranch.cs", "Conditional.cs"} {
			assert.NotContains(t, ordersRead(file).Meta, "receiver_type",
				"%s: %s had a conditional-compilation directive", pass, file)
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
