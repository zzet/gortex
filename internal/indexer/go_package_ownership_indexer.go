package indexer

import (
	"context"
	"errors"
	"iter"
	"path"
	"slices"
	"strings"

	"golang.org/x/mod/module"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/resolver"
)

// buildGoPackageOwnership stages immutable facts from the full target source.
// files must describe the same graph epoch; sparse parser admission is not an
// authority for missing manifests. No source, graph or filesystem is retained
// by the returned candidate callback.
func buildGoPackageOwnership(ctx context.Context, fullTarget source.ContentSource, repoPrefix string, files iter.Seq[*graph.Node]) (resolver.GoPackageOwnershipLookup, error) {
	if ctx == nil {
		return nil, errors.New("go package ownership needs a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fullTarget == nil || files == nil {
		return nil, nil
	}
	goFiles := make(map[string]string)
	for file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if file == nil || file.Kind != graph.KindFile || file.Language != "go" || file.RepoPrefix != repoPrefix {
			continue
		}
		rel, owned := builderRelPath(repoPrefix, file.FilePath)
		if !owned {
			continue
		}
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		goFiles[file.FilePath] = dir
	}
	return goPackageOwnershipFromFiles(ctx, fullTarget, repoPrefix, goFiles)
}

// goPackageOwnershipFromFiles consumes only compact Go path metadata. The
// source is borrowed for this call; only immutable values escape the return.
func goPackageOwnershipFromFiles(ctx context.Context, fullTarget source.ContentSource, repoPrefix string, goFiles map[string]string) (resolver.GoPackageOwnershipLookup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fullTarget == nil || len(goFiles) == 0 {
		return nil, nil
	}
	dirs := make(map[string]struct{})
	for _, dir := range goFiles {
		dirs[dir] = struct{}{}
	}
	manifests := newGoManifests(fullTarget)
	packages := make(map[string]goPackage, len(dirs))
	builds := make(map[string]*goBuildContext)
	modulePaths := make(map[string]struct{})
	for dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if slices.Contains(strings.Split(dir, "/"), "vendor") {
			continue
		}
		moduleDir, owner, err := manifests.owner(ctx, dir)
		if err != nil {
			return nil, err
		}
		if owner.modulePath == "" {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(dir, moduleDir), "/")
		packages[dir] = goPackage{importPath: path.Join(owner.modulePath, rel), modulePath: owner.modulePath, moduleDir: moduleDir}
		modulePaths[owner.modulePath] = struct{}{}
		if _, ok := builds[moduleDir]; !ok {
			if builds[moduleDir], err = manifests.buildContext(ctx, moduleDir); err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return func(candidate resolver.GoImportCandidate) resolver.GoPackageOwnershipResult {
		if candidate.ImporterRepoPrefix != repoPrefix || candidate.CandidateRepoPrefix != repoPrefix {
			return resolver.GoPackageOwnershipUnknown
		}
		if module.CheckImportPath(candidate.ImportPath) != nil {
			return resolver.GoPackageOwnershipUnknown
		}
		// The importing module can remap an import to another local module.
		// Candidate-only certification is therefore insufficient: require the
		// actual importer file's own clean module/workspace authority too.
		importerDir, importerKnown := goFiles[candidate.ImporterFilePath]
		if !importerKnown {
			return resolver.GoPackageOwnershipUnknown
		}
		importer, importerCertified := packages[importerDir]
		if !importerCertified {
			return resolver.GoPackageOwnershipUnknown
		}
		build := builds[importer.moduleDir]
		if build == nil {
			return resolver.GoPackageOwnershipUnknown
		}
		// Contract/virtual nodes and mixed-language rich candidates are not
		// certified merely because their directory contains Go source.
		if node := candidate.CandidateNode; node != nil && (node.Language != "go" || node.Kind == graph.KindContract) {
			return resolver.GoPackageOwnershipUnknown
		}
		dir, isGoFile := goFiles[candidate.CandidateFilePath]
		if !isGoFile {
			// A file of another language can stand in for a package whose Go
			// files are not indexed, but not for one of an external module.
			if candidate.CandidateNode == nil && !build.local(candidate.ImportPath, modulePaths) {
				return resolver.GoPackageOwnershipDifferent
			}
			return resolver.GoPackageOwnershipUnknown
		}
		pkg, known := packages[dir]
		if !known {
			return resolver.GoPackageOwnershipUnknown
		}
		if build.provides(candidate.ImportPath, dir, pkg) {
			return resolver.GoPackageOwnershipExact
		}
		return resolver.GoPackageOwnershipDifferent
	}, nil
}
