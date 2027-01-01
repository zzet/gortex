//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// TestIncrementalReindex_SynthesizesCapabilityEdges guards the wiring that
// re-derives capability edges (reads_env / executes_process /
// accesses_field) on the daemon's incremental reindex path — not just at
// full index. A file added after the initial index produces fresh base
// edges (here a call to exec.Command); without the incremental synthesis
// pass its capability edge would never materialize until a full reindex,
// leaving a supply-chain / least-privilege audit looking at a stale
// capability surface in a long-lived daemon.
func TestIncrementalReindex_SynthesizesCapabilityEdges(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "base.go"), `package main

func main() {}
`)

	g := graph.New()
	idx := newTestIndexer(g)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	countExec := func() int {
		n := 0
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeExecutesProcess {
				n++
			}
		}
		return n
	}
	require.Zero(t, countExec(), "no process execution exists before the new file is added")

	// A file added *after* the initial index — its capability edge can
	// only be synthesized by the incremental reindex path.
	writeFile(t, filepath.Join(dir, "shell.go"), `package main

import "os/exec"

func Run() error {
	return exec.Command("ls", "-la").Run()
}
`)

	_, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)

	assert.Positive(t, countExec(),
		"incremental reindex must synthesize executes_process edges for newly indexed code")

	// The synthesized edge targets the canonical process node.
	var foundTarget bool
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeExecutesProcess && e.To == "string::process::exec.Command" {
			foundTarget = true
		}
	}
	assert.True(t, foundTarget, "executes_process edge should target string::process::exec.Command")
}

// A save can resolve field uses in a file that wasn't re-parsed. Keep the
// old and new uses in different sources so restoring one can't mask the other.
func TestIncrementalReindex_FieldDeclaredAfterUse(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "field-after-use")
	builderWriteTree(t, dir, map[string]string{
		"go.mod":   "module example.com/p\n\ngo 1.22\n",
		"pkg/a.go": "package p\n",
		"pkg/b.go": "package p\n\ntype Box struct{ oldField int }\n",
	})
	store := builderOpenStore(t, "field-after-use")
	idx := New(store, builderGoRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	save := func(name, body string) {
		t.Helper()
		path := filepath.Join(dir, "pkg", name)
		writeFile(t, path, body)
		require.NoError(t, idx.IndexFile(path))
	}
	save("a.go", `package p

func (x *Box) Bump() {
	n := x.oldField
	x.oldField = n + 1
}

func read(x *Box) int { return x.newField }
func (x *Box) Set() { x.newField = 1 }
func (x *Box) Apply() { x.Set() }
`)

	require.Len(t, capabilityRows(t, store), 1, "only the old field is known")
	require.Empty(t, store.GetInEdges("repo/pkg/b.go::Box.newField"))

	// Only b.go changes. The existing access must survive, and the new
	// read, write and indirect mutation must match a fresh index exactly.
	save("b.go", `package p

type Box struct {
	oldField int64
	newField int
}
`)
	fresh := builderOpenStore(t, "field-after-use-fresh")
	goIndex(t, fresh, dir)
	want := capabilityRows(t, fresh)
	require.Len(t, want, 4)
	require.Equal(t, want, capabilityRows(t, store))
}
