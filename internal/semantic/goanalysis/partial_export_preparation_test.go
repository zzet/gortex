package goanalysis

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
)

// Given a module whose package imports a sibling, when the startup export
// stage prepares a file and the partial binding pass then loads it, then both
// run the go command over the same packages with the same build flags (so the
// binding pass reuses the compiled exports from GOCACHE), and only the export
// stage skips type-checking while still producing the dependency's export data.
func TestPrepareFileExportsMatchesThePartialBindingLoad(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/exports")
	writeFile(t, root, "dep/dep.go", "package dep\n\ntype W struct{}\n")
	writeFile(t, root, "app/app.go", "package app\n\nimport \"example.com/exports/dep\"\n\nfunc A() { w := dep.W{}; _ = w }\n")

	provider := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	type call struct {
		cfg      packages.Config
		patterns []string
		pkgs     []*packages.Package
	}
	var calls []call
	provider.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		pkgs, err := packages.Load(cfg, patterns...)
		calls = append(calls, call{cfg: *cfg, patterns: patterns, pkgs: pkgs})
		return pkgs, err
	}

	require.NoError(t, provider.PrepareFileExportsContext(t.Context(), "", root, []string{"app/app.go"}))
	_, err := provider.EnrichFilesContext(t.Context(), graph.New(), "", root, []string{"app/app.go"})
	require.NoError(t, err)
	require.Len(t, calls, 2)
	prepare, bind := calls[0], calls[1]

	assert.Equal(t, bind.patterns, prepare.patterns)
	assert.Equal(t, bind.cfg.Dir, prepare.cfg.Dir)
	assert.Equal(t, bind.cfg.Tests, prepare.cfg.Tests)
	assert.Equal(t, bind.cfg.BuildFlags, prepare.cfg.BuildFlags)
	assert.NotZero(t, prepare.cfg.Mode&packages.NeedExportFile)
	assert.Zero(t, prepare.cfg.Mode&(packages.NeedTypes|packages.NeedTypesInfo|packages.NeedSyntax),
		"the export stage must not type-check")

	require.Len(t, prepare.pkgs, 1)
	assert.Empty(t, prepare.pkgs[0].Errors)
	assert.NotEmpty(t, prepare.pkgs[0].ExportFile, "the root package's export data is compiled")
	require.Contains(t, prepare.pkgs[0].Imports, "example.com/exports/dep")
}

// Given a startup export preparation still compiling and a single compiler
// admission, when a watcher file pass loads another batch, then it is admitted
// and finishes at once: the export stage holds no admission, so watcher and
// edit loads never queue behind a cold compile.
func TestWatcherFileLoadIsNotBlockedByStartupExportPreparation(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/exports")
	writeFile(t, root, "dep/dep.go", "package dep\n\ntype W struct{}\n")
	writeFile(t, root, "app/app.go", "package app\n\nimport \"example.com/exports/dep\"\n\nfunc A() { w := dep.W{}; _ = w }\n")

	provider := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	provider.heavyGate = make(chan struct{}, 1) // one admission, whatever the host memory
	compiling := make(chan struct{})
	finishCompile := make(chan struct{})
	provider.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedExportFile != 0 {
			close(compiling)
			select {
			case <-finishCompile:
			case <-cfg.Context.Done():
				return nil, cfg.Context.Err()
			}
		}
		return packages.Load(cfg, patterns...)
	}

	prepared := make(chan error, 1)
	go func() {
		prepared <- provider.PrepareFileExportsContext(t.Context(), "", root, []string{"app/app.go"})
	}()
	<-compiling

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := provider.EnrichFilesContext(ctx, graph.New(), "", root, []string{"dep/dep.go"})
	require.NoError(t, err, "the watcher load must not wait for the export stage")

	close(finishCompile)
	require.NoError(t, <-prepared)
}
