package resolver

import (
	"context"
	"iter"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// preflightFileChunk bounds each file-node read the preflight issues.
const preflightFileChunk = 256

// referenceableSymbolKinds is the kind set graph.IsReferenceableSymbol accepts:
// the only nodes whose names park incoming references on stub keys.
var referenceableSymbolKinds = []graph.NodeKind{
	graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface,
	graph.KindVariable, graph.KindConstant, graph.KindField, graph.KindEnumMember,
}

// PreflightIncomingFiles answers, before any resolution work, whether the
// incoming leg of an exact file-frontier resolve over filePaths would be
// refused by the bounded incoming admission. It reads the frontier's
// referenceable declarations and the identities of the references parked on
// their stub keys; it never reads the frontier's outgoing adjacency or
// resolves anything. A caller that gets Refused back can choose the
// whole-graph pass up front instead of paying for an exact pass whose
// incoming half would be dropped.
//
// The key set is the one the exact pass builds for the same files (minus any
// mutation evidence the caller does not have at startup), so an admission this
// preflight grants can still be refused by the exact pass itself; callers keep
// checking the pass stats.
func PreflightIncomingFiles(ctx context.Context, g graph.Store, filePaths []string, logger *zap.Logger) (graph.IncomingSourceAdmission, error) {
	paths := incrementalFilePaths(filePaths)
	if g == nil || len(paths) == 0 {
		return graph.IncomingSourceAdmission{}, nil
	}
	g.ResolveMutex().Lock()
	defer g.ResolveMutex().Unlock()
	keys := incomingStubKeys(referenceableFileNodes(ctx, g, paths), nil)
	if err := ctx.Err(); err != nil {
		return graph.IncomingSourceAdmission{}, err
	}
	_, fact, err := admitIncomingIdentities(ctx, g, keys, nil)
	if fact.Refused {
		logIncomingAdmissionRefusal(logger, "preparation", len(keys), fact, err)
	}
	return fact, err
}

// referenceableFileNodes yields the referenceable declarations of paths, one
// bounded chunk of files at a time, through the kind-filtered file index when
// the store has one.
func referenceableFileNodes(ctx context.Context, g graph.Store, paths []string) iter.Seq[*graph.Node] {
	streamer, _ := g.(graph.NodesInFilesByKindStreamer)
	return func(yield func(*graph.Node) bool) {
		for start := 0; start < len(paths); start += preflightFileChunk {
			if ctx.Err() != nil {
				return
			}
			chunk := paths[start:min(start+preflightFileChunk, len(paths))]
			if streamer != nil {
				for _, nodes := range streamer.NodesInFilesByKindSeq(chunk, referenceableSymbolKinds) {
					for _, node := range nodes {
						if !yield(node) {
							return
						}
					}
				}
				continue
			}
			byFile := g.GetFileNodesByPaths(chunk)
			for _, path := range chunk {
				for _, node := range byFile[path] {
					if !yield(node) {
						return
					}
				}
			}
		}
	}
}

// incrementalFilePaths is the deduplicated, non-empty frontier in input order.
func incrementalFilePaths(filePaths []string) []string {
	var paths []string
	seen := make(map[string]struct{}, len(filePaths))
	for _, path := range filePaths {
		if path == "" {
			continue
		}
		if _, duplicate := seen[path]; duplicate {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	return paths
}

// Two Rust paths with the same leaf, owner and line must keep distinct
// targets while pending. Probe the declaration's module path as well as
// the ordinary name buckets. These are lookup keys, not binding proof:
// resolution still checks the caller's imports and module declarations.
func declarationStubKeys(n *graph.Node) []string {
	keys := graph.UnresolvedNameCandidateIDs(n)
	if n.Language != "rust" || (n.Kind != graph.KindType && n.Kind != graph.KindInterface) {
		return keys
	}
	_, module := rustFactoryModule(n)
	name := joinRustUsePath(module, n.Name)
	add := func(path string) {
		stub := graph.UnresolvedMarker + path
		keys = append(keys, stub)
		if n.RepoPrefix != "" {
			keys = append(keys, n.RepoPrefix+"::"+stub)
		}
	}
	add("crate::" + name)
	if module != "" {
		add(name)
	}
	return keys
}

// incomingStubKeys is the deduplicated stub-key set an incoming leg reads for
// nodes, followed by extra.
func incomingStubKeys(nodes iter.Seq[*graph.Node], extra []string) []string {
	var keys []string
	seen := make(map[string]struct{})
	appendKey := func(key string) {
		if key == "" {
			return
		}
		if _, duplicate := seen[key]; duplicate {
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	for node := range nodes {
		if node == nil || node.Name == "" || !graph.IsReferenceableSymbol(node.Kind) {
			continue
		}
		// The four name-owned forms are one contract: a member reference
		// parked under a wildcard form must be found by the same walk as a
		// bare one, or it stays pending until the next whole-graph resolve.
		for _, key := range declarationStubKeys(node) {
			appendKey(key)
		}
	}
	for _, key := range extra {
		appendKey(key)
	}
	return keys
}

// admitIncomingIdentities is the bounded identity-only incoming read. It notes
// in parked, unless that is nil, how many references each key has.
func admitIncomingIdentities(ctx context.Context, g graph.Store, keys []string, parked *[]parkedKey) (map[string][]graph.EdgeIdentity, graph.IncomingSourceAdmission, error) {
	read := func(keys []string) map[string][]graph.EdgeIdentity {
		return graph.InEdgeIdentitiesByNodeIDs(g, keys)
	}
	if parked != nil {
		read = notingParked(read, parked)
	}
	return graph.AdmitIncomingRowsBounded(ctx, read, keys, nil)
}
