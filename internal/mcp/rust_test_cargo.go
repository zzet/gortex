package mcp

import (
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
	"github.com/zzet/gortex/internal/textsafe"
)

type cargoTestRoot struct {
	file, selector string
}

// A Cargo integration target is a crate root, not every .rs file below
// tests/. Explicit targets override automatic discovery by name or path.
func (s *rustTestSearch) cargoRoots(dir string, integration, unit bool) []cargoTestRoot {
	m := s.manifests[dir]
	var roots []cargoTestRoot
	add := func(t cargoTarget, flag, file string) {
		if t.Path != "" {
			file = t.Path
		}
		if path.IsAbs(file) || strings.ContainsAny(file, `\:`) || path.Ext(file) != ".rs" {
			return
		}
		file = path.Join(dir, file)
		if !fs.ValidPath(file) {
			return
		}
		if flag != "--lib" {
			if !cargoIdent.MatchString(t.Name) {
				return
			}
			flag += " " + t.Name
		}
		if len(t.RequiredFeatures) > 0 {
			for _, feature := range t.RequiredFeatures {
				if !cargoIdent.MatchString(feature) {
					return
				}
			}
			flag += " --features " + strings.Join(t.RequiredFeatures, ",")
		}
		if t.Harness != nil && !*t.Harness {
			flag = "" // A custom main need not implement libtest filters.
		}
		roots = append(roots, cargoTestRoot{file, flag})
	}
	group := func(targets []cargoTarget, auto *bool, folder, flag string) {
		declared := make(map[string]bool)
		for _, t := range targets {
			file := t.Path
			if file == "" {
				file = path.Join(folder, t.Name+".rs")
				if flag == "--bin" && t.Name == m.Package.Name && s.regular(path.Join(dir, "src/main.rs")) {
					file = "src/main.rs"
				} else if !s.regular(path.Join(dir, file)) {
					file = path.Join(folder, t.Name, "main.rs")
				}
			}
			declared[t.Name], declared[path.Clean(file)] = true, true
			add(t, flag, file)
		}
		if auto != nil && !*auto {
			return
		}
		if flag == "--bin" && !declared[m.Package.Name] && !declared["src/main.rs"] && s.regular(path.Join(dir, "src/main.rs")) {
			add(cargoTarget{Name: m.Package.Name}, flag, "src/main.rs")
		}
		entries := s.directoryEntries(path.Join(dir, folder))
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, e := range entries {
			name, rs := strings.CutSuffix(e.Name(), ".rs")
			file := path.Join(folder, e.Name())
			if e.IsDir() {
				file = path.Join(file, "main.rs")
				if !s.regular(path.Join(dir, file)) {
					continue
				}
			} else if !rs || !e.Type().IsRegular() {
				continue
			}
			if !declared[name] && !declared[file] {
				add(cargoTarget{Name: name}, flag, file)
			}
		}
	}
	if unit || m.Lib != nil || len(m.Bin) != 0 {
		if m.Lib != nil {
			add(*m.Lib, "--lib", "src/lib.rs")
		} else if m.Package.Autolib == nil || *m.Package.Autolib {
			add(cargoTarget{}, "--lib", "src/lib.rs")
		}
		group(m.Bin, m.Package.Autobins, "src/bin", "--bin")
	}
	if integration || len(m.Test) != 0 {
		group(m.Test, m.Package.Autotests, "tests", "--test")
	}
	return roots
}

func (s *rustTestSearch) regular(file string) bool {
	info, err := s.disk.root.Stat(filepath.FromSlash(file))
	return err == nil && info.Mode().IsRegular()
}

var rustTestPathAttr = regexp.MustCompile(`^#\s*\[\s*path\s*=\s*"([^"\\]+)"\s*\]$`)

type rustTestMount struct {
	file, module string
}

// Record only declarations that a libtest build can follow. An inline
// module contributes a directory; #[path] on an external mod is relative
// to the declaring file (or the inline module's directory).
func (s *rustTestSearch) testModules(body *sitter.Node, src []byte, dir, pathDir, scope string, mounts *[]rustTestMount) {
	for n := range body.NamedChildren() {
		if n.Type() != "mod_item" {
			continue
		}
		name := rustField(n, "name", src)
		if !cargoIdent.MatchString(name) {
			continue
		}
		var override string
		skip := false
		rustPrecedingAttrs(n, src, func(attr string) {
			if m := rustTestPathAttr.FindStringSubmatch(attr); m != nil {
				override = m[1]
			} else if strings.HasPrefix(attr, "#[path") || (strings.HasPrefix(attr, "#[cfg") && attr != "#[cfg(test)]") {
				skip = true
			}
		})
		if skip || path.IsAbs(override) || strings.ContainsAny(override, `\:`) {
			continue
		}
		child := path.Join(dir, name)
		if override != "" {
			child = path.Join(pathDir, override)
		}
		if !fs.ValidPath(child) {
			continue
		}
		module := scope + name + "::"
		if inner := n.ChildByFieldName("body"); inner != nil {
			s.testModules(inner, src, child, child, module, mounts)
			continue
		}
		if override != "" && !s.regular(child) {
			continue
		}
		if override == "" {
			flat, nested := child+".rs", path.Join(child, "mod.rs")
			a, b := s.regular(flat), s.regular(nested)
			if a == b {
				continue // Missing or ambiguous.
			}
			child = flat
			if b {
				child = nested
			}
		}
		*mounts = append(*mounts, rustTestMount{child, module})
	}
}

func (s *rustTestSearch) readTestModules(file string, root bool) []rustTestMount {
	src, err := s.read(file)
	if err != nil {
		return nil
	}
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return nil
	}
	defer tree.Close()
	dir := path.Dir(file)
	if !root && path.Base(file) != "mod.rs" {
		dir = strings.TrimSuffix(file, ".rs")
	}
	var mounts []rustTestMount
	s.testModules(tree.RootNode(), src, dir, path.Dir(file), "", &mounts)
	return mounts
}

// Keep each target's tree separate: the same fixture can be mounted under
// different names, and a helper in one test binary isn't in every sibling.
func (s *rustTestSearch) linkCargoTests(dir string, tests []*rustTestCase, links *rustTestLinks) {
	prefix := tests[0].fn.RepoPrefix
	manifest, safe := textsafe.ShellQuote(filepath.Join(s.disk.root.Name(), filepath.FromSlash(dir), "Cargo.toml"))
	base := "cargo test --manifest-path " + manifest + " -p " + s.manifests[dir].Package.Name + " "
	integrationDir := path.Join(dir, "tests") + "/"
	var unit, integration bool
	for _, test := range tests {
		file := repoLocalVerificationPath(test.fn.FilePath, prefix, true)
		unit = unit || !strings.HasPrefix(file, integrationDir)
		integration = integration || !strings.HasPrefix(file, path.Join(dir, "src")+"/")
	}
	cache := make(map[string][]rustTestMount)
	for _, root := range s.cargoRoots(dir, integration, unit) {
		if s.ctx.Err() != nil || !s.regular(root.file) {
			continue
		}
		modules := make(map[string][]string)
		queue := []rustTestMount{{file: root.file}}
		for i := 0; i < len(queue) && i < maxRustTestReads; i++ {
			at := queue[i]
			modules[at.file] = append(modules[at.file], at.module)
			children, ok := cache[at.file]
			if i == 0 {
				children = s.readTestModules(at.file, true)
			} else if !ok {
				children = s.readTestModules(at.file, false)
				cache[at.file] = children
			}
			for _, child := range children {
				if len(queue) == maxRustTestReads {
					break
				}
				queue = append(queue, rustTestMount{child.file, at.module + child.module})
			}
		}
		for _, test := range tests {
			file := repoLocalVerificationPath(test.fn.FilePath, prefix, true)
			for _, module := range modules[file] {
				linked := false
				for _, seed := range test.seeds {
					from := repoLocalVerificationPath(seed.FilePath, prefix, true)
					if strings.HasPrefix(from, integrationDir) && len(modules[from]) == 0 {
						continue
					}
					links.link(test, seed)
					linked = true
				}
				if linked && safe && root.selector != "" {
					if filter, ok := test.filter(module); ok {
						links.commands = append(links.commands, base+root.selector+" -- "+filter)
					}
				}
			}
		}
	}
}

func (t *rustTestCase) filter(module string) (string, bool) {
	if scope, _ := t.fn.Meta["scope_mod"].(string); scope != "" {
		module += scope + "::"
	}
	filter := module + t.fn.Name
	name, ok := textsafe.ShellQuote(filter)
	if !ok || strings.HasPrefix(filter, "-") {
		return "", false
	}
	// Parameterized test macros generate children below the function name.
	if !t.generated {
		name = "--exact " + name
	}
	if t.ignored {
		name = "--ignored " + name
	}
	return name, true
}
