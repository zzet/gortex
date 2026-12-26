package mcp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
)

// Restrict both manifest-derived shell words and command-to-module mappings
// to unambiguous single names. Never execute Cargo or build.rs during lookup.
var cargoIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9-]*$`)

type cargoTestManifest struct {
	Package struct {
		Name, Workspace              string
		Autotests, Autobins, Autolib *bool
	}
	Workspace *struct {
		Dependencies map[string]any
	}
	Test []cargoTarget
	Bin  []cargoTarget
	Lib  *cargoTarget

	Dependencies    map[string]any
	DevDependencies map[string]any `toml:"dev-dependencies"`
}

func (m *cargoTestManifest) library() (cargoTarget, bool) {
	var lib cargoTarget
	if m.Lib != nil {
		lib = *m.Lib
	} else if m.Package.Autolib != nil && !*m.Package.Autolib {
		return lib, false
	}
	if lib.Name == "" {
		lib.Name = strings.ReplaceAll(m.Package.Name, "-", "_")
	}
	if lib.Path == "" {
		lib.Path = "src/lib.rs"
	}
	return lib, true
}

// Only an explicit workspace = true inherits a dependency. Its path is
// relative to the workspace manifest, not to the consuming package.
func (s *rustTestSearch) workspaceDependency(dir, key string) (string, map[string]any) {
	workspace := s.manifests[dir].Package.Workspace
	if workspace != "" {
		dir = path.Join(dir, workspace)
		if path.IsAbs(workspace) || strings.ContainsAny(workspace, `\:`) || !fs.ValidPath(dir) {
			return "", nil
		}
	}
	for ; ; dir = path.Dir(dir) {
		m, exists := s.manifest(dir)
		if m != nil && m.Workspace != nil {
			dep, _ := m.Workspace.Dependencies[key].(map[string]any)
			return dir, dep
		}
		if dir == "." || workspace != "" || exists && m == nil {
			return "", nil
		}
	}
}

func (s *rustTestSearch) dependsOn(dir, target, selector, libName string) bool {
	m, pkg := s.manifests[dir], s.manifests[target].Package.Name
	for _, deps := range []map[string]any{m.Dependencies, m.DevDependencies} {
		for key, value := range deps {
			dep, ok := value.(map[string]any)
			if !ok {
				continue // a registry version, not a local dependency
			}
			// With package = "...", the dependency key, not the library
			// target's name, is the crate name visible to the caller.
			direct := key == pkg && selector == libName
			alias := strings.ReplaceAll(key, "-", "_") == selector
			if !direct && !alias {
				continue
			}
			base := dir
			if dep["workspace"] == true {
				base, dep = s.workspaceDependency(dir, key)
			}
			if name, renamed := dep["package"]; renamed {
				if !alias || name != pkg {
					continue
				}
			} else if !direct {
				continue
			}
			if rel, _ := dep["path"].(string); rel != "" && !path.IsAbs(rel) && path.Join(base, rel) == target {
				return true
			}
		}
	}
	return false
}

type cargoTarget struct {
	Name, Path       string
	Harness          *bool
	RequiredFeatures []string `toml:"required-features"`
}

const (
	maxRustTestReads    = 96
	maxRustTestFileSize = 256 << 10
)

type rustTestSearch struct {
	ctx         context.Context
	disk        *reviewDiskConfine
	reads       int
	directories int
	manifests   map[string]*cargoTestManifest
}

func (s *rustTestSearch) read(file string) ([]byte, error) {
	if s.ctx.Err() != nil || s.reads >= maxRustTestReads {
		return nil, fs.ErrInvalid
	}
	s.reads++
	return s.disk.readRegularWithinLimit(file, maxRustTestFileSize)
}

// Cache successful manifests and missing files; a malformed or inaccessible
// nearest manifest is a boundary too, not permission to try a parent crate.
func (s *rustTestSearch) manifest(dir string) (*cargoTestManifest, bool) {
	if m, ok := s.manifests[dir]; ok {
		return m, m != nil
	}
	data, err := s.read(path.Join(dir, "Cargo.toml"))
	if errors.Is(err, fs.ErrNotExist) {
		s.manifests[dir] = nil
		return nil, false
	}
	m := new(cargoTestManifest)
	if err != nil || toml.Unmarshal(data, m) != nil {
		return nil, true
	}
	s.manifests[dir] = m
	return m, true
}

func (s *rustTestSearch) packageDir(file string) (string, bool) {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if m, exists := s.manifest(dir); exists {
			return dir, m != nil && cargoIdent.MatchString(m.Package.Name)
		}
		if dir == "." {
			return "", false
		}
	}
}

type nuCommandCaller struct{ command, caller string }

type rustTestBinary struct {
	manifest, pkg, target string
	runnable              bool
}

func (s *rustTestSearch) modules(dir string, names map[string][]nuCommandCaller, emit func(string, string, rustTestBinary, nuCommandCaller)) {
	manifest := s.manifests[dir]
	for _, t := range manifest.Test {
		if !cargoIdent.MatchString(t.Name) {
			continue
		}
		file := t.Path
		if file == "" {
			file = "tests/" + t.Name + ".rs"
		}
		if !fs.ValidPath(file) || !filepath.IsLocal(filepath.FromSlash(file)) || strings.ContainsAny(file, `\:`) || path.Ext(file) != ".rs" {
			continue
		}
		file = path.Join(dir, file)
		bin := rustTestBinary{
			manifest: filepath.Join(s.disk.root.Name(), filepath.FromSlash(dir), "Cargo.toml"),
			pkg:      manifest.Package.Name, target: t.Name, runnable: len(t.RequiredFeatures) == 0,
		}
		custom := t.Harness != nil && !*t.Harness
		s.walkModules(file, path.Dir(file), "", names, bin, custom, emit)
	}
}

// A directory with neither a matching leaf nor a subdirectory cannot lead to
// a command module. Check names before opening and parsing its module file.
func (s *rustTestSearch) moduleEntries(dir string, names map[string][]nuCommandCaller) map[string]fs.DirEntry {
	entries := s.directoryEntries(dir)
	for _, e := range entries {
		name, rs := strings.CutSuffix(e.Name(), ".rs")
		if e.IsDir() || (rs && len(names[name]) != 0) {
			files := make(map[string]fs.DirEntry, len(entries))
			for _, entry := range entries {
				files[entry.Name()] = entry
			}
			return files
		}
	}
	return nil
}

func (s *rustTestSearch) directoryEntries(dir string) []fs.DirEntry {
	if s.directories >= maxRustTestReads {
		return nil
	}
	s.directories++
	d, err := s.disk.root.Open(filepath.FromSlash(dir))
	if err != nil {
		return nil
	}
	entries, err := d.ReadDir(513)
	d.Close()
	if (err != nil && err != io.EOF) || len(entries) > 512 {
		return nil
	}
	return entries
}

// Descend only declared, unconditional external modules.
func (s *rustTestSearch) walkModules(file, dir, module string, names map[string][]nuCommandCaller, bin rustTestBinary, custom bool, emit func(string, string, rustTestBinary, nuCommandCaller)) {
	if s.ctx.Err() != nil || s.reads >= maxRustTestReads {
		return
	}
	leaf := module[strings.LastIndex(module, ":")+1:]
	files := s.moduleEntries(dir, names)
	if len(names[leaf]) == 0 && len(files) == 0 {
		return
	}
	src, err := s.read(file)
	if err != nil {
		return
	}
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return
	}
	if module == "" && custom {
		bin.runnable = bin.runnable && rustUses(root, src, "nu_test_support::harness::main")
	}
	for _, evidence := range names[leaf] {
		if rustHarnessInvokes(root, src, evidence.command) {
			emit(file, module, bin, evidence)
		}
	}
	if len(files) == 0 {
		return
	}
	for n := range root.NamedChildren() {
		if n.Type() != "mod_item" || n.ChildByFieldName("body") != nil {
			continue
		}
		attr := false
		rustPrecedingAttrs(n, src, func(string) { attr = true })
		if attr {
			continue
		} // e.g. #[path] or #[cfg] changes what is reachable
		name := rustField(n, "name", src)
		if !cargoIdent.MatchString(name) {
			continue
		}
		childDir := path.Join(dir, name)
		subdir := files[name] != nil && files[name].IsDir()
		if !subdir && len(names[name]) == 0 {
			continue
		}
		var childFile string
		if f := files[name+".rs"]; f != nil && f.Type().IsRegular() {
			childFile = path.Join(dir, f.Name())
			if subdir {
				if _, err := s.disk.root.Stat(filepath.FromSlash(path.Join(childDir, "mod.rs"))); !errors.Is(err, fs.ErrNotExist) {
					continue
				}
			}
		} else if subdir {
			childFile = path.Join(childDir, "mod.rs")
		} else {
			continue
		}
		childModule := name
		if module != "" {
			childModule = module + "::" + name
		}
		s.walkModules(childFile, childDir, childModule, names, bin, custom, emit)
	}
}
