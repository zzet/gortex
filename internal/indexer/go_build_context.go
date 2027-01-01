package indexer

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/zzet/gortex/internal/indexer/source"
)

const goManifestMaxBytes = 64 << 10

// goReplacement is a replace directive as this repository sees it: the
// repo-relative directory that provides the module, or external when the
// module's source is somewhere else. own is a directive that only picks another
// version of the module: it replaces nothing here, but one in go.work still
// takes the place of a folder that a go.mod names for the module.
//
// A directive limited to one version (`a v1.2.3 => ./x`) counts for every
// version, since nothing here tells which one is selected. It can bind an import
// to the folder that the go command takes from elsewhere, never the reverse.
type goReplacement struct {
	module   string
	dir      string
	external bool
	own      bool
}

// goModuleManifest is a directory's go.mod. A file that is there but cannot be
// used still starts a module, so boundary is set without a modulePath.
type goModuleManifest struct {
	boundary     bool
	modulePath   string
	replacements []goReplacement
}

// goWorkspaceManifest is a directory's go.work. uses holds the repo-relative
// directories of its modules; the ones outside the repository are left out,
// because the target source cannot answer for them.
type goWorkspaceManifest struct {
	present      bool
	valid        bool
	uses         []string
	replacements []goReplacement
}

// goManifests reads the go.mod and go.work files of one target source, each
// at most once.
type goManifests struct {
	src        source.ContentSource
	modules    map[string]goModuleManifest
	workspaces map[string]goWorkspaceManifest
}

func newGoManifests(src source.ContentSource) *goManifests {
	return &goManifests{
		src:        src,
		modules:    make(map[string]goModuleManifest),
		workspaces: make(map[string]goWorkspaceManifest),
	}
}

// read separates a file the source refused to serve, which is evidence, from
// a cancellation, which ends the preparation.
func (m *goManifests) read(ctx context.Context, name string) (data []byte, refused, canceled error) {
	data, _, err := source.ReadRegularFile(ctx, m.src, name, goManifestMaxBytes)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, nil, err
	}
	return data, err, nil
}

func (m *goManifests) module(ctx context.Context, dir string) (goModuleManifest, error) {
	if cached, ok := m.modules[dir]; ok {
		return cached, nil
	}
	name := path.Join(dir, "go.mod")
	data, refused, err := m.read(ctx, name)
	if err != nil {
		return goModuleManifest{}, err
	}
	manifest := goModuleManifest{boundary: !errors.Is(refused, fs.ErrNotExist)}
	if refused == nil {
		manifest = parseGoModuleManifest(dir, data)
	}
	m.modules[dir] = manifest
	return manifest, nil
}

// parseGoModuleManifest reads the content of dir's go.mod. It parses the
// selected module as an owner, not as a dependency whose replace directives
// may be ignored. Unknown syntax leaves this boundary uncertified instead of
// inheriting an outer root.
func parseGoModuleManifest(dir string, data []byte) goModuleManifest {
	manifest := goModuleManifest{boundary: true}
	parsed, err := modfile.Parse(path.Join(dir, "go.mod"), data, nil)
	if err != nil || parsed.Module == nil {
		return manifest
	}
	identity := parsed.Module.Mod.Path
	if module.CheckImportPath(identity) == nil && path.Clean(identity) == identity && !strings.Contains(identity, "\\") {
		manifest.modulePath = identity
		manifest.replacements = goReplacementsFrom(dir, parsed.Replace)
	}
	return manifest
}

// owner finds the module a directory belongs to: the nearest go.mod at or
// above it.
func (m *goManifests) owner(ctx context.Context, dir string) (string, goModuleManifest, error) {
	for {
		manifest, err := m.module(ctx, dir)
		if err != nil || manifest.boundary || dir == "" {
			return dir, manifest, err
		}
		dir = goParentDir(dir)
	}
}

// workspace finds the go.work the go command would use in a module directory:
// the nearest one at or above it. Never inspect a working-tree parent outside
// the target source to fill a snapshot's missing authority.
func (m *goManifests) workspace(ctx context.Context, dir string) (goWorkspaceManifest, error) {
	for {
		manifest, ok := m.workspaces[dir]
		if !ok {
			name := path.Join(dir, "go.work")
			data, refused, err := m.read(ctx, name)
			if err != nil {
				return goWorkspaceManifest{}, err
			}
			manifest.present = !errors.Is(refused, fs.ErrNotExist)
			if refused == nil {
				manifest = parseGoWorkspaceManifest(dir, data)
			}
			m.workspaces[dir] = manifest
		}
		if manifest.present || dir == "" {
			return manifest, nil
		}
		dir = goParentDir(dir)
	}
}

// parseGoWorkspaceManifest reads the content of dir's go.work.
func parseGoWorkspaceManifest(dir string, data []byte) goWorkspaceManifest {
	manifest := goWorkspaceManifest{present: true}
	parsed, err := modfile.ParseWork(path.Join(dir, "go.work"), data, nil)
	if err != nil {
		return manifest
	}
	manifest.valid = true
	manifest.replacements = goReplacementsFrom(dir, parsed.Replace)
	for _, use := range parsed.Use {
		if used, local, inside := goLocalDir(dir, use.Path); local && inside {
			manifest.uses = append(manifest.uses, used)
		}
	}
	return manifest
}

// goBuildContext is what the go command reads imports against when it builds
// one module: the modules built from their own source and the replace
// directives in force, the longest module path first.
type goBuildContext struct {
	mains        []string
	replacements []goReplacement
}

// buildContext returns nil when the module's workspace cannot be read, since
// nothing then says which module provides an import.
func (m *goManifests) buildContext(ctx context.Context, moduleDir string) (*goBuildContext, error) {
	own, err := m.module(ctx, moduleDir)
	if err != nil {
		return nil, err
	}
	work, err := m.workspace(ctx, moduleDir)
	if err != nil {
		return nil, err
	}
	build := &goBuildContext{mains: []string{own.modulePath}, replacements: slices.Clone(own.replacements)}
	switch {
	case work.present && !work.valid:
		return nil, nil
	case slices.Contains(work.uses, moduleDir):
		// The workspace's own directives come first: they override the ones
		// in its modules.
		build.mains, build.replacements = nil, slices.Clone(work.replacements)
		for _, dir := range work.uses {
			used, err := m.module(ctx, dir)
			if err != nil {
				return nil, err
			}
			if used.modulePath == "" {
				return nil, nil
			}
			build.mains = append(build.mains, used.modulePath)
			build.replacements = append(build.replacements, used.replacements...)
		}
	}
	slices.SortStableFunc(build.replacements, func(a, b goReplacement) int {
		return cmp.Compare(len(b.module), len(a.module))
	})
	return build, nil
}

// replacementFor returns the replacement that decides importPath. A main
// module is always built from its own source, so none applies inside one.
func (b *goBuildContext) replacementFor(importPath string) (goReplacement, bool) {
	for _, replacement := range b.replacements {
		if !goModuleCovers(replacement.module, importPath) {
			continue
		}
		if replacement.own {
			return goReplacement{}, false
		}
		for _, main := range b.mains {
			if len(main) >= len(replacement.module) && goModuleCovers(main, importPath) {
				return goReplacement{}, false
			}
		}
		return replacement, true
	}
	return goReplacement{}, false
}

// goPackage is the identity a directory's Go files have through their go.mod.
type goPackage struct {
	importPath string
	modulePath string
	moduleDir  string
}

// provides reports whether importPath names the package in dir.
func (b *goBuildContext) provides(importPath, dir string, pkg goPackage) bool {
	replacement, replaced := b.replacementFor(importPath)
	if pkg.importPath == importPath && (!replaced || len(pkg.modulePath) > len(replacement.module)) {
		return true
	}
	if !replaced || replacement.external {
		return false
	}
	// The replacement directory provides the module under the replaced path,
	// whatever its own go.mod says. A go.mod below it starts another module.
	rel := strings.TrimPrefix(strings.TrimPrefix(importPath, replacement.module), "/")
	return dir == path.Join(replacement.dir, rel) && len(pkg.moduleDir) <= len(replacement.dir)
}

// local reports whether importPath belongs to a module whose source is in the
// repository. modulePaths are the repository's own.
func (b *goBuildContext) local(importPath string, modulePaths map[string]struct{}) bool {
	replacement, replaced := b.replacementFor(importPath)
	if replaced && !replacement.external {
		return true
	}
	for prefix := importPath; ; {
		if _, ok := modulePaths[prefix]; ok {
			return !replaced || len(prefix) > len(replacement.module)
		}
		cut := strings.LastIndexByte(prefix, '/')
		if cut < 0 {
			return false
		}
		prefix = prefix[:cut]
	}
}

func goModuleCovers(modulePath, importPath string) bool {
	rest, ok := strings.CutPrefix(importPath, modulePath)
	return ok && (rest == "" || rest[0] == '/')
}

func goReplacementsFrom(dir string, directives []*modfile.Replace) []goReplacement {
	var replacements []goReplacement
	for _, directive := range directives {
		replacement := goReplacement{module: directive.Old.Path}
		if directive.New.Version != "" {
			// Another version of a module whose source may be here leaves it
			// where it is.
			replacement.own = directive.New.Path == directive.Old.Path
			replacement.external = !replacement.own
		} else {
			target, local, inside := goLocalDir(dir, directive.New.Path)
			if !local {
				continue // an absolute path cannot be placed in the target source
			}
			replacement.dir, replacement.external = target, !inside
		}
		replacements = append(replacements, replacement)
	}
	return replacements
}

// goLocalDir reads a directory written in the go.mod or go.work of dir. local
// is false for an absolute path, inside is false when it leaves the repository.
func goLocalDir(dir, target string) (resolved string, local, inside bool) {
	target = path.Clean(strings.ReplaceAll(target, "\\", "/"))
	if path.IsAbs(target) || len(target) > 1 && target[1] == ':' {
		return "", false, false
	}
	resolved = path.Join(dir, target)
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return "", true, false
	}
	if resolved == "." {
		resolved = ""
	}
	return resolved, true, true
}

func goParentDir(dir string) string {
	if parent := path.Dir(dir); parent != "." {
		return parent
	}
	return ""
}
