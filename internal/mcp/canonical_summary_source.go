package mcp

import (
	"bytes"
	"context"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
)

type canonicalSummarySourceKey struct{}

// canonicalSummarySource holds the confined bytes whose indexed content was
// checked before this summary's store read. It carries no relation authority.
type canonicalSummarySource struct {
	indexer                             *indexer.Indexer
	root, abs, readPath, key, graphPath string
	stamp                               diskStamp
	bytes                               []byte
	registry                            *projectionSnapshot
	metadataTimeoutRegistry             *projectionSnapshot // observation awaiting an indexed content check
	// nodes are the definitions already parsed from bytes when a routed view
	// supplied the proof. Nil means they are parsed only if they are needed.
	nodes []*graph.Node
}

// canonicalSummaryDefinitions supplies only file definitions when a checked
// store read of the file timed out or saw the store revision move. It uses
// the original request deadline and leaves the store failure pending. The
// registry's change log for this file excludes even an owner that came and
// went while SQLite was unavailable; other files' owners do not move it.
func (s *Server) canonicalSummaryDefinitions(ctx context.Context, graphPath string, proof *canonicalSummarySource) *query.SubGraph {
	deadline, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time)
	if !ok || proof.registry == nil || proof.graphPath != graphPath || requestDeferredProjectionFiles(ctx)[graphPath] != "" {
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	idx, ok := s.canonicalSummarySelectionHolds(ctx, graphPath, proof)
	if !ok {
		return nil
	}
	nodes := proof.nodes
	if nodes == nil {
		projection := checkedSummaryProjection(ctx, idx, proof)
		if projection == nil {
			return nil
		}
		nodes = projection.Nodes
	}
	if !s.canonicalSummaryBytesHold(ctx, proof) {
		return nil
	}
	return &query.SubGraph{Nodes: nodes}
}

func checkedSummaryProjection(ctx context.Context, idx *indexer.Indexer, source *canonicalSummarySource) *indexer.Projection {
	projection, err := idx.ProjectSource(ctx, source.abs, source.bytes)
	if err != nil || projection.GraphPath != source.graphPath || !projection.ParseChecked || projection.ParseErrors != 0 || ctx.Err() != nil {
		return nil
	}
	return projection
}

// summaryStoreDefinitionsBudget caps the second checked store scope that
// reads a summary's own definition rows after the 30ms bundle expired.
const summaryStoreDefinitionsBudget = 100 * time.Millisecond

// summaryDefinitionsAfterMetadataTimeout completes the failed content check
// within the existing store-busy rescue budget. The definition rows come from
// the same observed bytes as the content check, without borrowing store rows
// from a different snapshot.
func (s *Server) summaryDefinitionsAfterMetadataTimeout(ctx context.Context, graphPath string, observation *canonicalSummarySource) *query.SubGraph {
	if observation.metadataTimeoutRegistry == nil || observation.graphPath != graphPath ||
		requestDeferredProjectionFiles(ctx)[graphPath] != "external_write" || ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, summaryStoreDefinitionsBudget)
	defer cancel()
	proof := *observation
	proof.registry = observation.metadataTimeoutRegistry
	idx, ok := s.canonicalSummarySelectionHolds(ctx, graphPath, &proof)
	if !ok {
		return nil
	}
	// The checked projection admits only coordinate-stable source preparation.
	projection := checkedSummaryProjection(ctx, idx, &proof)
	if projection == nil {
		return nil
	}
	current, rel := s.indexerForRelCtx(ctx, graphPath)
	if current != idx {
		return nil
	}
	matches, err := idx.IndexedContentMatchesContext(ctx, rel, proof.bytes)
	if err != nil || !matches {
		return nil
	}
	if _, ok := s.canonicalSummarySelectionHolds(ctx, graphPath, &proof); !ok || !s.canonicalSummaryBytesHold(ctx, &proof) {
		return nil
	}
	return &query.SubGraph{Nodes: projection.Nodes}
}

// storeSummaryDefinitions reads only the file's own definition rows in a
// second checked, revision-validated store scope with its own budget, capped
// by the caller's deadline. It runs only for a summary whose request proved,
// before its store read, that the current bytes equal the indexed content
// with no projection owner, and it checks that proof again on both sides of
// the scope. A refused scope serves no rows. Edges and dependents stay
// omitted and the store failure stays pending.
func (s *Server) storeSummaryDefinitions(ctx context.Context, reader graph.Reader, graphPath string, proof *canonicalSummarySource) *query.SubGraph {
	if proof == nil || proof.registry == nil || proof.graphPath != graphPath || requestDeferredProjectionFiles(ctx)[graphPath] != "" || ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, summaryStoreDefinitionsBudget)
	defer cancel()
	if _, ok := s.canonicalSummarySelectionHolds(ctx, graphPath, proof); !ok {
		return nil
	}
	var nodes []*graph.Node
	err := withCheckedStoreRows(ctx, reader, summaryStoreDefinitionsBudget, func(rows graph.FileEditingContextRows) error {
		nodes = rows.GetFileNodes(graphPath)
		return nil
	})
	if err != nil || len(nodes) == 0 || !s.canonicalSummaryBytesHold(ctx, proof) {
		return nil
	}
	return &query.SubGraph{Nodes: nodes, TotalNodes: len(nodes)}
}

// deferredSummaryDefinitions reads the file's last published definition rows
// in a second checked store scope when the request deferred its projection of
// the file (another write moved it, the projection budget ran out, or a storm
// is queued) and its 30ms store read expired. These are the rows an unbusy
// read serves for a deferred file, and the reply keeps the same pending label
// naming the deferral, so they never pass for the current bytes. A request
// holding its own layer for the file, or a refused scope, serves no rows.
// Edges and dependents stay omitted.
func (s *Server) deferredSummaryDefinitions(ctx context.Context, reader graph.Reader, graphPath string) *query.SubGraph {
	if reason := requestDeferredProjectionFiles(ctx)[graphPath]; reason != "external_write" && reason != "storm" {
		return nil
	}
	if ctx.Err() != nil || requestLocalFileLayer(ctx, graphPath) != nil {
		return nil
	}
	var nodes []*graph.Node
	err := withCheckedStoreRows(ctx, reader, summaryStoreDefinitionsBudget, func(rows graph.FileEditingContextRows) error {
		nodes = rows.GetFileNodes(graphPath)
		return nil
	})
	if err != nil || len(nodes) == 0 {
		return nil
	}
	return &query.SubGraph{Nodes: nodes, TotalNodes: len(nodes)}
}

// canonicalSummarySelectionHolds checks that the proof still names the
// request's selected tracked file, checkout path and disk stamp, with no
// projection owner of the file since the proof was captured.
func (s *Server) canonicalSummarySelectionHolds(ctx context.Context, graphPath string, proof *canonicalSummarySource) (*indexer.Indexer, bool) {
	if ctx.Err() != nil || !pendingFileProjections.ownerAbsentSince(proof.registry, proof.key) {
		return nil, false
	}
	idx, rel := s.indexerForRelCtx(ctx, graphPath)
	if idx != proof.indexer || !idx.IsTracked(rel) {
		return nil, false
	}
	abs, err := s.resolveGraphPath(ctx, graphPath)
	if err != nil || abs != proof.abs || s.projectionStormActive(abs) {
		return nil, false
	}
	root, readPath, key, err := selectedProjectionReadPath(ctx, idx.RootPath(), idx.RepoPrefix(), abs)
	if err != nil || root != proof.root || readPath != proof.readPath || key != proof.key {
		return nil, false
	}
	before, err := statDiskStamp(abs)
	if err != nil || !proof.stamp.matches(before) || ctx.Err() != nil {
		return nil, false
	}
	return idx, true
}

// canonicalSummaryBytesHold re-reads the confined file and checks that it
// still holds the proof's bytes under the same stamp and mutation key, with
// no storm and no projection owner of the file since the proof was captured.
func (s *Server) canonicalSummaryBytesHold(ctx context.Context, proof *canonicalSummarySource) bool {
	files, err := source.NewFilesystemSource(proof.root)
	if err != nil {
		return false
	}
	defer files.Close()
	current, _, err := files.ReadRegularFile(ctx, filepath.ToSlash(proof.readPath), 1<<20)
	if err != nil || !bytes.Equal(current, proof.bytes) {
		return false
	}
	after, err := statDiskStamp(proof.abs)
	return err == nil && proof.stamp.matches(after) && pathkey.MutationKey(proof.abs) == proof.key &&
		!s.projectionStormActive(proof.abs) && pendingFileProjections.ownerAbsentSince(proof.registry, proof.key) && ctx.Err() == nil
}
