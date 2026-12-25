//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

type layerFieldTestContextKey struct{}

type layerFieldDeclarationReader struct {
	graph.Reader
	calls int
	names []string
	repo  string
	ctx   context.Context
	rows  []*graph.Node
	err   error
}

func (r *layerFieldDeclarationReader) GetFileNodesByPaths([]string) map[string][]*graph.Node {
	return nil
}

func (r *layerFieldDeclarationReader) VisitNodeDeclarationsByNamesInRepoContext(
	ctx context.Context,
	names []string,
	repo string,
	yield func(*graph.Node) bool,
) error {
	r.calls++
	r.names = append([]string(nil), names...)
	r.repo = repo
	r.ctx = ctx
	if r.err != nil {
		return r.err
	}
	for _, row := range r.rows {
		if !yield(row) {
			break
		}
	}
	return ctx.Err()
}

func TestLowerLayerFieldNodesBatchesRepoScopedDeclarations(t *testing.T) {
	ctx := context.WithValue(context.Background(), layerFieldTestContextKey{}, "build-ctx")
	reader := &layerFieldDeclarationReader{rows: []*graph.Node{
		{ID: "repo/p/feed.go::FeedEntryProperties.ID", Name: "ID", Kind: graph.KindField, FilePath: "repo/p/feed.go", RepoPrefix: "repo"},
		{ID: "repo/p/other.go::Other.ID", Name: "ID", Kind: graph.KindField, FilePath: "repo/p/other.go", RepoPrefix: "repo"},
		{ID: "repo/p/notfield.go::ID", Name: "ID", Kind: graph.KindFunction, FilePath: "repo/p/notfield.go", RepoPrefix: "repo"},
		{ID: "external::go:flag::Flag.ID", Name: "ID", Kind: graph.KindField, FilePath: "external::go:flag", RepoPrefix: "repo"},
		{ID: "external::go:flag.go::Flag.ID", Name: "ID", Kind: graph.KindField, FilePath: "external::go:flag.go", RepoPrefix: "repo"},
		{ID: "repo/p/other.ts::Other.ID", Name: "ID", Kind: graph.KindField, FilePath: "repo/p/other.ts", RepoPrefix: "repo"},
	}}
	out, err := lowerLayerFieldNodes(ctx, commitLayerBase{Reader: reader}, "repo", []string{"ID", "Name"})
	if err != nil {
		t.Fatalf("lowerLayerFieldNodes: %v", err)
	}
	if reader.calls != 1 || !reflect.DeepEqual(reader.names, []string{"ID", "Name"}) || reader.repo != "repo" {
		t.Fatalf("batched visitor calls=%d names=%v repo=%q, want one call for [ID Name] on repo", reader.calls, reader.names, reader.repo)
	}
	if got := reader.ctx.Value(layerFieldTestContextKey{}); got != "build-ctx" {
		t.Fatalf("visitor ctx value = %v, want build-ctx", got)
	}
	var ids []string
	for _, node := range out["ID"] {
		ids = append(ids, node.ID)
	}
	want := []string{"repo/p/feed.go::FeedEntryProperties.ID", "repo/p/other.go::Other.ID"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("kept field rows = %v, want %v", ids, want)
	}
	if len(out["Name"]) != 0 {
		t.Fatalf("missing name rows = %v, want none", out["Name"])
	}
}

func TestLowerLayerFieldNodesPropagatesVisitError(t *testing.T) {
	cause := errors.New("layer below read failed")
	reader := &layerFieldDeclarationReader{err: cause}
	out, err := lowerLayerFieldNodes(context.Background(), commitLayerBase{Reader: reader}, "repo", []string{"ID"})
	if !errors.Is(err, cause) || out != nil {
		t.Fatalf("out=%v err=%v, want nil and %v", out, err, cause)
	}
	if reader.calls != 1 {
		t.Fatalf("visitor calls = %d, want 1", reader.calls)
	}
}
