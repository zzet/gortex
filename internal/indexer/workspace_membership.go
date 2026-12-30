package indexer

import (
	"path"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/modules"
)

func isRootWorkspaceManifestRelPath(relPath string) bool {
	rel := filepath.ToSlash(relPath)
	return rel == "package.json" || rel == "Cargo.toml" || rel == "pnpm-workspace.yaml"
}

func isWorkspaceManifestRelPath(relPath string) bool {
	rel := filepath.ToSlash(relPath)
	return isRootWorkspaceManifestRelPath(rel) || path.Base(rel) == "package.json" || path.Base(rel) == "Cargo.toml"
}

// Workspace roots have a real manifest FilePath. Retire their exact IDs
// alongside the member being replaced, never the root file's other rows.
func (idx *Indexer) workspaceReplacementIDs(rel string) []string {
	if !isWorkspaceManifestRelPath(rel) || !idx.config.Coverage.IsEnabled("modules") {
		return nil
	}
	if _, ok := idx.graph.(graph.FileIdentityBatchEvicter); !ok {
		return nil
	}
	var ids []string
	for _, eco := range []modules.WorkspaceEcosystem{modules.WorkspaceNPM, modules.WorkspacePnpm, modules.WorkspaceCargo} {
		id := idx.prefixPath(modules.WorkspaceRootNodeID(eco, "."))
		if n := idx.graph.GetNode(id); n != nil && n.RepoPrefix == idx.repoPrefix && n.FilePath != idx.prefixPath(rel) {
			ids = append(ids, id)
		}
	}
	return ids
}

// extractPackageWorkspace detects whether this repo's root is a
// package-manager workspace (npm/yarn, pnpm, or Cargo), resolves its
// member packages, and materialises a synthetic workspace-root node
// plus one EdgePackageWorkspaceMember edge per member.
//
// A package-manager workspace is the root-manifest-owns-member-packages
// relationship — distinct from Node.WorkspaceID (Gortex's repository
// grouping) and from cross-repo edges. A repo that is not a workspace
// root produces no nodes or edges, so this pass is a no-op for the
// common single-package repo.
//
// Run from extractExternalModules, after the per-manifest module
// extraction, so member manifest file nodes the module pass may have
// created already exist and may carry target metadata.
func (idx *Indexer) extractPackageWorkspace(excluded ...string) {
	if !idx.config.Coverage.IsEnabled("modules") {
		return
	}
	manifest := modules.DetectWorkspace(idx.rootPath)
	if manifest == nil {
		return
	}
	var skip map[string]struct{}
	if len(excluded) > 0 {
		skip = make(map[string]struct{}, len(excluded))
		for _, p := range excluded {
			skip[filepath.ToSlash(p)] = struct{}{}
		}
		if _, gone := skip[filepath.ToSlash(manifest.ManifestPath)]; gone {
			return
		}
	}
	members := modules.ResolveWorkspaceMembers(idx.rootPath, manifest)
	if len(skip) > 0 {
		kept := members[:0]
		for _, mem := range members {
			if _, gone := skip[filepath.ToSlash(mem.ManifestPath)]; !gone {
				kept = append(kept, mem)
			}
		}
		members = kept
	}
	root, edges := modules.BuildWorkspaceArtifacts(manifest, members)
	if root == nil || len(edges) == 0 {
		return
	}
	// Each member's manifest file is the edge's To endpoint. The
	// language pipeline indexes package.json / Cargo.toml, but a
	// member directory excluded from the indexed file set (or skipped
	// by an extractor) would leave the edge dangling after
	// applyRepoPrefix runs. Mint an idempotent synthetic file node per
	// missing member so the membership edge always has a real endpoint.
	nodes := make([]*graph.Node, 0, len(edges)+1)
	nodes = append(nodes, root)
	for _, mem := range members {
		n := &graph.Node{
			ID:       mem.ManifestPath,
			Kind:     graph.KindFile,
			Name:     filepath.Base(mem.ManifestPath),
			FilePath: mem.ManifestPath,
			Language: manifestLanguage(mem.ManifestPath),
		}
		nodes = append(nodes, n)
	}
	idx.applyRepoPrefix(nodes, edges)
	// AddBatch upserts by ID. Do not replace an indexed manifest (and its
	// Cargo target evidence) with a path-only synthetic member.
	ids := make([]string, 0, len(members))
	for _, member := range nodes[1:] {
		ids = append(ids, member.ID)
	}
	existing := idx.graph.GetNodesByIDs(ids)
	missing := nodes[:1]
	for i, member := range nodes[1:] {
		if existing[member.ID] != nil {
			continue
		}
		if member.Name == "Cargo.toml" {
			if src, err := idx.readFileContent(filepath.Join(idx.rootPath, members[i].ManifestPath)); err == nil {
				modules.ApplyCargoTargets(member, src)
			}
		}
		missing = append(missing, member)
	}
	idx.graph.AddBatch(missing, edges)
}
