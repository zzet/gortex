package indexer

import (
	"encoding/json"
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

// preMemberReceiver reproduces the extraction a version-27 index holds: a
// read whose receiver is a field of the enclosing type carries no
// receiver type.
type preMemberReceiver struct{ parser.Extractor }

func (e preMemberReceiver) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	res, err := e.Extractor.Extract(path, src)
	if err != nil {
		return res, err
	}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeReads && ed.To == "unresolved::*.Orders" {
			ed.Meta = nil
		}
	}
	return res, nil
}

// An index written by the version-27 C# extractor holds the read of a
// DbSet property through an injected context field without a receiver
// type. The version bump must restage the unchanged files once, so the
// stored read is typed without anyone touching the source. The Razor
// files the C# extractor runs over restage with it; their reads are
// extracted as before, without a receiver type.
func TestIncrementalReindex_MemberReceiverBumpRestagesCSharp(t *testing.T) {
	const members = `
    private readonly AppDbContext _db;
    public object All() { return _db.Orders; }
`
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Svc.cs"), `namespace App.Data {
public class Order { }
public class AppDbContext : DbContext { public DbSet<Order> Orders { get; set; } }
public class OrderService {`+members+`}
}
`)
	writeFile(t, filepath.Join(dir, "Orders.razor"), "@page \"/orders\"\n\n@code {"+members+"}\n")
	writeFile(t, filepath.Join(dir, "Page.cshtml"), "@functions {"+members+"}\n")
	files := []string{"Svc.cs", "Orders.razor", "Page.cshtml"}

	store := &indexStateStore{Store: graph.New()}
	csharp, razor := languages.NewCSharpExtractor(), languages.NewRazorExtractor()
	reg := parser.NewRegistry()
	reg.Register(preMemberReceiver{csharp})
	reg.Register(preMemberReceiver{razor})
	idx := New(store, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)

	ordersRead := func(file string) *graph.Edge {
		t.Helper()
		var reads []*graph.Edge
		for _, ed := range store.AllEdges() {
			if ed.Kind == graph.EdgeReads && ed.FilePath == file && strings.HasSuffix(ed.To, ".Orders") {
				reads = append(reads, ed)
			}
		}
		require.Len(t, reads, 1, "%s reads Orders once", file)
		return reads[0]
	}
	for _, file := range files {
		require.NotContains(t, ordersRead(file).Meta, "receiver_type",
			"the seeded index holds the version-27 read of %s, without a receiver type", file)
	}

	stale, err := json.Marshal(map[string]int{
		postExtractionPolicySnapshotKey: postExtractionPolicyVersion,
		"csharp":                        27,
	})
	require.NoError(t, err)
	store.st = graph.RepoIndexState{ExtractorVersions: string(stale)}
	store.found = true
	reg.Register(csharp)
	reg.Register(razor)

	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Equal(t, len(files), res.StaleFileCount,
		"a store stamped csharp 27 must restage its unchanged .cs, .razor and .cshtml files")

	var restamped map[string]int
	require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &restamped))
	assert.Equal(t, 28, restamped["csharp"])

	read := ordersRead("Svc.cs")
	assert.Equal(t, "AppDbContext", read.Meta["receiver_type"])
	for _, file := range []string{"Orders.razor", "Page.cshtml"} {
		assert.NotContains(t, ordersRead(file).Meta, "receiver_type", file)
	}
	assert.Equal(t, "Svc.cs::AppDbContext.Orders", read.To)
	assert.Equal(t, 0.95, read.Confidence)

	res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	assert.Zero(t, res.StaleFileCount, "the restage happens once")
}
