package goanalysis

import (
	"context"
	"fmt"

	"golang.org/x/tools/go/packages"
)

// exportPreparationMode lists the same packages as the partial binding load
// (loadCompilerProgram) and asks for their export files, which makes the go
// command compile the root packages and their whole dependency closure into
// GOCACHE. It parses and type-checks nothing.
const exportPreparationMode = packages.NeedName |
	packages.NeedFiles |
	packages.NeedCompiledGoFiles |
	packages.NeedImports |
	packages.NeedExportFile |
	packages.NeedModule

// PrepareFileExportsContext compiles the export data the partial binding load
// of filePaths will read, without type-checking or touching the graph. It
// lists the same packages with the same build flags as that load, so the
// binding pass finds every dependency already in GOCACHE.
//
// It deliberately takes no heavy admission: the semantic manager runs one
// startup preparation at a time under its own slot, and the compile holds no
// type-checked program, so watcher and edit loads keep the admission and are
// never queued behind a cold compile. The binding pass takes the admission
// afterwards, as every file pass does.
//
// Under GORTEX_GOTYPES_NEEDDEPS the binding load type-checks dependencies from
// source and reads no export data, so there is nothing to prepare.
func (p *Provider) PrepareFileExportsContext(ctx context.Context, repoPrefix, repoRoot string, filePaths []string) error {
	if goTypesNeedDepsClosure() {
		return ctx.Err()
	}
	_, requested, absFiles, loadDir, err := partialLoadFiles(repoPrefix, repoRoot, filePaths)
	if err != nil || len(requested) == 0 {
		return err
	}
	patterns := partialLoadPatterns(ctx, loadDir, absFiles, p.includeTest)
	if len(patterns) == 0 {
		return ctx.Err()
	}
	if !committedPass(ctx) {
		defer p.beginCompilerLoad(loadDir)()
	}
	cfg := &packages.Config{
		Context:    ctx,
		Mode:       exportPreparationMode,
		Dir:        loadDir,
		Tests:      p.includeTest,
		Overlay:    committedOverlay(ctx),
		Env:        committedEnv(ctx),
		BuildFlags: compilerLoadBuildFlags(ctx),
	}
	boundStartupCompiler(ctx, p, cfg)
	load := p.packagesLoad
	if load == nil {
		load = packages.Load
	}
	if _, err := load(cfg, patterns...); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("prepare exports for %d files: %w", len(requested), err)
	}
	return ctx.Err()
}
