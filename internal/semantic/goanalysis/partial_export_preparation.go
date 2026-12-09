package goanalysis

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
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

// startupFileAdmission is the context key carrying a compiler admission that
// AcquireFileExportAdmission holds across both startup file stages.
type startupFileAdmission struct{}

// heldStartupFileAdmission reports whether ctx already carries p's admission.
func heldStartupFileAdmission(ctx context.Context, p *Provider) bool {
	held, _ := ctx.Value(startupFileAdmission{}).(*Provider)
	return held == p
}

// AcquireFileExportAdmission takes one compiler admission for a startup file
// pass and holds it across export preparation and binding, so the binding load
// does not queue again behind another program once its exports are compiled.
// Each stage keeps its own deadline; decorate only marks the admission as held.
func (p *Provider) AcquireFileExportAdmission(ctx context.Context) (func(context.Context) context.Context, func(), error) {
	started := time.Now()
	release, err := p.acquireHeavy(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	if p.logger != nil {
		p.logger.Info("go-types: startup file pass admitted", zap.Duration("admission_wait", time.Since(started)))
	}
	decorate := func(stage context.Context) context.Context {
		return context.WithValue(stage, startupFileAdmission{}, p)
	}
	return decorate, release, nil
}

// PrepareFileExportsContext compiles the export data the partial binding load
// of filePaths will read, without type-checking or touching the graph. It
// lists the same packages with the same build flags as that load, so the
// binding pass finds every dependency already in GOCACHE. Under
// GORTEX_GOTYPES_NEEDDEPS the binding load type-checks dependencies from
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
	release, err := p.acquireHeavy(ctx, false)
	if err != nil {
		return err
	}
	defer release()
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
