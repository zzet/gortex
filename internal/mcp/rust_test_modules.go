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
	Package struct{ Name string }
	Test    []struct {
		Name, Path       string
		Harness          *bool
		RequiredFeatures []string `toml:"required-features"`
	}
	Workspace struct{ Members, Exclude []string }
}

type rustTestSearch struct {
	ctx       context.Context
	disk      *reviewDiskConfine
	reads     int
	manifests map[string]*cargoTestManifest
}

func (s *rustTestSearch) read(file string) ([]byte, error) {
	if s.ctx.Err() != nil || s.reads >= 96 {
		return nil, fs.ErrInvalid
	}
	s.reads++
	data, err := s.disk.readRegularBoundedWithinRoot(file)
	if len(data) > 256<<10 {
		return nil, errOversized
	}
	return data, err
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

func (s *rustTestSearch) workspaceMember(dir string) bool {
	if dir == "." {
		return true
	}
	workspace, _ := s.manifest(".")
	if workspace == nil {
		return false
	}
	matches := func(patterns []string) bool {
		for _, pattern := range patterns {
			if ok, _ := path.Match(pattern, dir); ok {
				return true
			}
		}
		return false
	}
	return matches(workspace.Workspace.Members) && !matches(workspace.Workspace.Exclude)
}

type nuCommandCaller struct{ command, caller string }

type rustTestBinary struct {
	pkg, target string
	runnable    bool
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
		bin := rustTestBinary{pkg: manifest.Package.Name, target: t.Name, runnable: s.workspaceMember(dir) && len(t.RequiredFeatures) == 0}
		custom := t.Harness != nil && !*t.Harness
		s.walkModules(file, path.Dir(file), "", names, bin, custom, emit)
	}
}

// Descend only declared, unconditional external modules. Directory entries
// let us skip every unrelated leaf without reading or parsing its source.
func (s *rustTestSearch) walkModules(file, dir, module string, names map[string][]nuCommandCaller, bin rustTestBinary, custom bool, emit func(string, string, rustTestBinary, nuCommandCaller)) {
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
	if leaf := module[strings.LastIndex(module, ":")+1:]; module != "" {
		for _, evidence := range names[leaf] {
			if rustHarnessInvokes(root, src, evidence.command) {
				emit(file, module, bin, evidence)
			}
		}
	}
	if s.ctx.Err() != nil || s.reads >= 96 {
		return
	}
	d, err := s.disk.root.Open(filepath.FromSlash(dir))
	if err != nil {
		return
	}
	entries, err := d.ReadDir(513)
	d.Close()
	if (err != nil && err != io.EOF) || len(entries) > 512 {
		return
	}
	files := make(map[string]fs.DirEntry, len(entries))
	for _, e := range entries {
		files[e.Name()] = e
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
