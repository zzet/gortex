package resolver

import (
	"context"
	"iter"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// repoReadRecordingStore records the reads that list a whole repository.
type repoReadRecordingStore struct {
	graph.Store
	reads []string
}

func (s *repoReadRecordingStore) FileNodeIdentitiesSeq(repos []string) iter.Seq[graph.FileNodeIdentity] {
	s.reads = append(s.reads, "file identities")
	return graph.FileNodeIdentitiesSeq(s.Store, repos)
}

func (s *repoReadRecordingStore) RepoNodeIdentitiesSeq(repos []string, kinds ...graph.NodeKind) iter.Seq[graph.RepoNodeIdentity] {
	for _, kind := range kinds {
		s.reads = append(s.reads, "identities of "+string(kind))
	}
	return graph.RepoNodeIdentitiesSeq(s.Store, repos, kinds...)
}

func (s *repoReadRecordingStore) NodesLightByKindsInScopeSeq(repos, files []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	if len(files) == 0 {
		for _, kind := range kinds {
			s.reads = append(s.reads, "summaries of "+string(kind))
		}
	}
	return graph.NodesLightByKindsInScopeSeq(s.Store, repos, files, kinds...)
}

func (s *repoReadRecordingStore) taken() []string {
	reads := slices.Clone(s.reads)
	slices.Sort(reads)
	s.reads = nil
	return slices.Compact(reads)
}

// ReadPassInputs has to read what a save's pass lists, or the first save after
// a start still pays for the rest under the repository lane.
func TestReadPassInputsCoversAnIncrementalPass(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "r/a/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "r/a/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/b/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "r/b/b.go", RepoPrefix: "r", Language: "go"},
		{ID: "r/a/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "r/a/a.go", RepoPrefix: "r", Language: "go"},
		{ID: "dep::example.com/x", Kind: graph.KindContract, Name: "x", FilePath: "r/go.mod", RepoPrefix: "r"},
	}, []*graph.Edge{
		{From: "r/a/a.go", To: "unresolved::import::example.com/x/y", Kind: graph.EdgeImports, FilePath: "r/a/a.go", Line: 3},
	})
	store := &repoReadRecordingStore{Store: g}
	r := New(store)
	prepared := 0
	r.SetGoPackageOwnershipInventoryFactory(func(_ context.Context, _ []string, files iter.Seq[*graph.Node]) (map[string]GoPackageOwnershipLookup, error) {
		prepared++
		for range files {
		}
		return nil, nil
	})
	r.ResolveFilesAndIncoming([]string{"r/a/a.go"})
	pass := store.taken()
	if len(pass) < 3 {
		t.Fatalf("the pass listed only %v; the fixture no longer reaches its repository reads", pass)
	}

	inPass := prepared
	if err := r.ReadPassInputs(context.Background(), "r"); err != nil {
		t.Fatal(err)
	}
	ahead := store.taken()
	for _, read := range pass {
		if !slices.Contains(ahead, read) {
			t.Errorf("a pass reads the repository's %s, which was not read ahead (%v)", read, ahead)
		}
	}
	if inPass == 0 || prepared == inPass {
		t.Errorf("package ownership was prepared %d times in the pass and %d times ahead", inPass, prepared-inPass)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.ReadPassInputs(stopped, "r"); err == nil {
		t.Fatal("a cancelled read reported that it finished")
	}
}
