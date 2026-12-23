package resolver

import (
	"context"
	"iter"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// ReadPassInputs reads what a pass over one repository lists in full before it
// binds anything: the dependency contracts, the files of the directory index
// and the Go package inventory with its manifests. A pass lists them again
// each time, in tens of milliseconds while the store's pages are in memory and
// in over a second when they are not. Read once ahead of the first save, the
// disk reads happen without the repository lane. Nothing is kept here.
//
// It takes no resolver lock and may run beside a pass.
func (r *Resolver) ReadPassInputs(ctx context.Context, repoPrefix string) error {
	repo := []string{repoPrefix}
	if err := drainInput(ctx, graph.RepoNodeIdentitiesSeq(r.graph, repo, graph.KindContract)); err != nil {
		return err
	}
	if err := drainInput(ctx, graph.FileNodeIdentitiesSeq(r.graph, repo)); err != nil {
		return err
	}
	if r.goPackageOwnershipFactory == nil {
		return nil
	}
	_, err := r.goPackageOwnershipFactory(ctx, repo, r.goPackageFiles(repo))
	return err
}

func drainInput[T any](ctx context.Context, rows iter.Seq[T]) error {
	for range rows {
		if ctx.Err() != nil {
			break
		}
	}
	return ctx.Err()
}

// fileInputChunk is how many nodes or files ReadFileInputs asks for at once,
// so that it notices a cancelled context soon.
const fileInputChunk = 32

// ReadFileInputs reads the stored rows that a save of one file reads while it
// holds the repository lane: the file's own rows and the rows that enter it.
// They take milliseconds while the store's pages are in memory, and seconds
// when they are not and the file has hundreds of callers. The save reads all of
// it again under the lane; nothing is kept here.
//
// It takes no resolver lock and may run beside a pass. It stops asking for
// callers after graph.MaxIncomingSourceCandidateRows incoming rows, where the
// save's own incoming leg gives up too.
func (r *Resolver) ReadFileInputs(ctx context.Context, path string) error {
	var ids []string
	for _, node := range r.graph.GetFileNodesByPaths([]string{path})[path] {
		ids = append(ids, node.ID)
	}
	if reader, ok := graph.RecordedEdgesOf(r.graph); ok && ctx.Err() == nil {
		reader.RecordedEdgesAt([]string{path})
	}
	targets := make(map[string]bool)
	incoming := 0
	for chunk := range slices.Chunk(ids, fileInputChunk) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for _, edges := range r.graph.GetOutEdgesByNodeIDs(chunk) {
			for _, edge := range edges {
				targets[edge.To] = true
			}
		}
		if incoming >= graph.MaxIncomingSourceCandidateRows {
			continue
		}
		for _, edges := range graph.InEdgeIdentitiesByNodeIDs(r.graph, chunk) {
			room := max(graph.MaxIncomingSourceCandidateRows-incoming, 0)
			incoming += len(edges)
			for _, edge := range edges[:min(len(edges), room)] {
				targets[edge.From] = true
			}
		}
		if incoming < graph.MaxIncomingSourceCandidateRows {
			r.graph.GetInEdgesByNodeIDs(chunk)
		}
	}
	// One read after another, on the caller's goroutine: that is where a storage
	// panic is recovered.
	for ids := range slices.Chunk(slices.Collect(maps.Keys(targets)), fileInputChunk) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.graph.GetNodesByIDs(ids)
	}
	return nil
}

// ReadCallerImports reads the imports of the files that call one file, or that
// hold a reference parked on a name it declares. A pass over the file reads
// them to decide what each caller can see. Which files these are is known only
// once the file's new body is stored. It returns how many it has read.
//
// As with ReadFileInputs, nothing is kept and no resolver lock is taken.
func (r *Resolver) ReadCallerImports(ctx context.Context, path string) (int, error) {
	projector, ok := r.graph.(graph.ImportAdjacencyProjector)
	if !ok {
		return 0, nil
	}
	nodes := r.graph.GetFileNodesByPaths([]string{path})[path]
	keys := incomingStubKeys(slices.Values(nodes), nil)
	for _, node := range nodes {
		keys = append(keys, node.ID)
	}
	callers, incoming := make(map[string]bool), 0
	for chunk := range slices.Chunk(keys, fileInputChunk) {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		for _, edges := range graph.InEdgeIdentitiesByNodeIDs(r.graph, chunk) {
			room := max(graph.MaxIncomingSourceCandidateRows-incoming, 0)
			incoming += len(edges)
			for _, edge := range edges[:min(len(edges), room)] {
				callers[edge.FilePath] = true
			}
		}
		if incoming >= graph.MaxIncomingSourceCandidateRows {
			break
		}
	}
	delete(callers, "")
	read := 0
	for files := range slices.Chunk(slices.Sorted(maps.Keys(callers)), fileInputChunk) {
		if ctx.Err() != nil {
			return read, ctx.Err()
		}
		projector.ProjectImportAdjacency(files)
		read += len(files)
	}
	return read, ctx.Err()
}
