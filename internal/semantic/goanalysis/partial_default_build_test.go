package goanalysis

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
)

// Given a module with an ordinary package, two directories whose only file
// the default build excludes, and a nested module, when a partial pass
// enriches all four files, then it type-checks only the ordinary package, as
// the full "./..." pass does: the excluded files and the nested module's file
// are skipped, and nothing is merged into an ad-hoc command-line-arguments
// package that type-checks unrelated files together.
func TestEnrichFilesFollowsTheDefaultBuild(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/partial")
	writeFile(t, root, "alpha/a.go", "package alpha\n\ntype W struct{}\n\nfunc A() { x := W{}; _ = x }\n")
	writeFile(t, root, "alpha/off.go", "//go:build never\n\npackage alpha\n\nfunc Off() { y := 2; _ = y }\n")
	writeFile(t, root, "tagged/t.go", "//go:build never\n\npackage main\n\ntype T struct{}\n\nfunc main() { t := T{}; _ = t }\n")
	writeFile(t, root, "tagged2/u.go", "//go:build never\n\npackage main\n\ntype T struct{}\n\nfunc main() { u := T{}; _ = u }\n")
	writeFile(t, root, "nested/go.mod", "module example.com/nested\n\ngo 1.21\n")
	writeFile(t, root, "nested/n.go", "package nested\n\nfunc N() { n := 3; _ = n }\n")

	provider := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	var loaded []*packages.Package
	provider.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		pkgs, err := packages.Load(cfg, patterns...)
		loaded = append(loaded, pkgs...)
		return pkgs, err
	}

	_, err := provider.EnrichFiles(graph.New(), "", root,
		[]string{"alpha/a.go", "alpha/off.go", "tagged/t.go", "tagged2/u.go", "nested/n.go"})
	require.NoError(t, err)

	var files []string
	for _, pkg := range loaded {
		assert.NotEqual(t, "command-line-arguments", pkg.ID, "no ad-hoc package: %v", pkg.GoFiles)
		for _, file := range pkg.GoFiles {
			rel, err := filepath.Rel(root, file)
			require.NoError(t, err)
			files = append(files, filepath.ToSlash(rel))
		}
	}
	assert.ElementsMatch(t, []string{"alpha/a.go"}, files)
	_, ok := provider.LookupTypeAtLine("alpha/a.go", 5)
	assert.True(t, ok, "the ordinary package keeps its bindings")
	_, ok = provider.LookupTypeAtLine("tagged/t.go", 7)
	assert.False(t, ok, "a file the default build excludes gets no bindings")
}
