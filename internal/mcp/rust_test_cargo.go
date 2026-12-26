package mcp

import (
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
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
		if lib, ok := m.library(); ok {
			add(lib, "--lib", lib.Path)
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

type rustTestFile struct {
	root    bool
	mounts  []rustTestMount
	imports map[string]string   // inline scope + local name -> anchored use path
	globs   map[string][]string // inline scope -> wildcard sources
}

// Import edges are file-wide. Keep the lexical scope from the same parse
// that discovers mounts; a sibling module's use cannot justify a call.
func (f *rustTestFile) binding(n *sitter.Node, src []byte, scope string) {
	switch n.Type() {
	case "mod_item":
		name := rustField(n, "name", src)
		f.recordBinding(scope+name, "self::"+name) // a local module shadows a glob
	case "struct_item", "enum_item", "type_item", "trait_item", "union_item":
		f.recordBinding(scope+rustField(n, "name", src), "")
	case "use_declaration":
		conditional := false
		rustPrecedingAttrs(n, src, func(attr string) {
			if attr != "#[cfg(test)]" {
				conditional = true
			}
		})
		rustTestUse(n.ChildByFieldName("argument"), src, "", func(name, target string) {
			if conditional {
				target = ""
			}
			if name == "*" {
				if f.globs == nil {
					f.globs = make(map[string][]string)
				}
				f.globs[scope] = append(f.globs[scope], target)
				return
			}
			f.recordBinding(scope+name, target)
		})
	}
}

// Groups introduce bindings at their leaves. Only a wildcard leaf can
// compete with super::* for every name in the scope.
func rustTestUse(arg *sitter.Node, src []byte, prefix string, bind func(name, target string)) {
	if arg == nil {
		return
	}
	var name, item string
	switch arg.Type() {
	case "scoped_use_list":
		rustTestUse(arg.ChildByFieldName("list"), src, prefix+rustField(arg, "path", src)+"::", bind)
		return
	case "use_list":
		for child := range arg.NamedChildren() {
			rustTestUse(child, src, prefix, bind)
		}
		return
	case "use_wildcard":
		bind("*", strings.TrimSuffix(prefix+arg.Content(src), "::*"))
		return
	case "use_as_clause":
		name, item = rustField(arg, "alias", src), rustField(arg, "path", src)
	case "scoped_identifier":
		name, item = rustField(arg, "name", src), arg.Content(src)
	case "identifier", "self":
		name = arg.Content(src)
		item = name
	default:
		return
	}
	if item == "self" && prefix != "" {
		// foo::{self} binds foo; foo::{self as bar} binds bar to foo.
		target := strings.TrimSuffix(prefix, "::")
		if name == "self" {
			name = target
			if i := strings.LastIndex(target, "::"); i >= 0 {
				name = strings.TrimSpace(target[i+2:])
			}
		}
		bind(name, target)
		return
	}
	bind(name, prefix+item)
}

// Check after collecting the entire scope: a later alias or module can
// shadow even a standard-library name. Unknown sources still compete.
func (f rustTestFile) importsParent(scope string) bool {
	parent := false
	for _, source := range f.globs[scope] {
		if source == "super" {
			parent = true
			continue
		}
		head, _, _ := strings.Cut(source, "::")
		if head != "std" && head != "core" && head != "alloc" {
			return false
		}
		if _, local := f.imports[scope+head]; local {
			return false
		}
	}
	return parent
}

func (f *rustTestFile) recordBinding(key, target string) {
	if f.imports == nil {
		f.imports = make(map[string]string)
	}
	if old, exists := f.imports[key]; exists && old != target {
		target = "" // conditional or conflicting bindings are not proof
	}
	f.imports[key] = target
}

// Record only declarations that a libtest build can follow. An inline
// module contributes a directory; #[path] on an external mod is relative
// to the declaring file (or the inline module's directory).
func (s *rustTestSearch) testModules(body *sitter.Node, src []byte, dir, pathDir, scope string, file *rustTestFile) {
	for n := range body.NamedChildren() {
		file.binding(n, src, scope)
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
			s.testModules(inner, src, child, child, module, file)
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
		file.mounts = append(file.mounts, rustTestMount{child, module})
	}
}

func (s *rustTestSearch) readTestModules(file string, root bool) rustTestFile {
	parsed := rustTestFile{root: root}
	src, err := s.read(file)
	if err != nil {
		return parsed
	}
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return parsed
	}
	defer tree.Close()
	dir := path.Dir(file)
	if !root && path.Base(file) != "mod.rs" {
		dir = strings.TrimSuffix(file, ".rs")
	}
	s.testModules(tree.RootNode(), src, dir, path.Dir(file), "", &parsed)
	return parsed
}

func (s *rustTestSearch) moduleTree(root string, cache map[string]rustTestFile) map[string][]string {
	modules := make(map[string][]string)
	queue := []rustTestMount{{file: root}}
	for i := 0; i < len(queue) && i < maxRustTestReads; i++ {
		at := queue[i]
		modules[at.file] = append(modules[at.file], at.module)
		file, ok := cache[at.file]
		if !ok || file.root != (i == 0) {
			file = s.readTestModules(at.file, i == 0)
			cache[at.file] = file
		}
		for _, child := range file.mounts {
			if len(queue) == maxRustTestReads {
				break
			}
			queue = append(queue, rustTestMount{child.file, at.module + child.module})
		}
	}
	return modules
}

// A module name belongs to one target, not to the file on disk. Verify
// inferred calls against that target's actual mounts, including #[path].
type rustTestTarget struct {
	search            *rustTestSearch
	prefix, dir, root string
	modules           map[string][]string
	libraries         map[string]map[string][]string
	cache             map[string]rustTestFile
}

func rustTestModule(mount string, fn *graph.Node) string {
	if scope, _ := fn.Meta["scope_mod"].(string); scope != "" {
		return mount + scope + "::"
	}
	return mount
}

func (t *rustTestTarget) matches(from, to *graph.Node, p string, test *graph.Node, module string) bool {
	if from.RepoPrefix != t.prefix || to.Kind != graph.KindFunction {
		return false
	}
	caller := repoLocalVerificationPath(from.FilePath, t.prefix, true)
	if from.ID != test.ID {
		mounts := t.modules[caller]
		if len(mounts) != 1 {
			return false
		}
		module = mounts[0]
	}
	scope := rustTestModule("", from)
	module += scope
	file := repoLocalVerificationPath(to.FilePath, t.prefix, true)
	head, tail, _ := strings.Cut(p, "::")
	if head != "crate" && head != "self" && head != "super" {
		imports := t.cache[caller].imports
		if binding, ok := imports[scope+head]; ok {
			if binding == "" {
				return false
			}
			p = binding + "::" + tail
			head, tail, _ = strings.Cut(p, "::")
			if head != "crate" && head != "self" && head != "super" && len(t.modules[file]) != 0 {
				return false // unanchored imports need separate proof
			}
		} else if len(t.modules[file]) != 0 && t.cache[caller].importsParent(scope) {
			head, p = "super", "super::"+p
		}
	}
	switch head {
	case "crate":
		module, p = "", tail
	case "self":
		p = tail
	case "super":
		for strings.HasPrefix(p, "super::") {
			if module == "" {
				return false
			}
			if i := strings.LastIndex(strings.TrimSuffix(module, "::"), "::"); i >= 0 {
				module = module[:i+2]
			} else {
				module = ""
			}
			p = strings.TrimPrefix(p, "super::")
		}
	default:
		if len(t.modules[file]) == 0 && to.Meta["visibility"] == "public" {
			return t.libraryCall(file, head, tail, to)
		}
	}
	for _, mount := range t.modules[file] {
		if module+p == rustTestModule(mount, to)+to.Name {
			return true
		}
	}
	return false
}

// A same-repo library call needs the package's own library or a declared
// path dependency. A coincidentally named workspace member is not evidence.
func (t *rustTestTarget) libraryCall(file, name, item string, to *graph.Node) bool {
	dir, ok := t.search.packageDir(file)
	if !ok {
		return false
	}
	m := t.search.manifests[dir]
	lib, ok := m.library()
	if !ok {
		return false
	}
	if dir == t.dir {
		if lib.Name != name {
			return false
		}
	} else if !t.search.dependsOn(t.dir, dir, name, lib.Name) {
		return false
	}
	root := path.Join(dir, lib.Path)
	if root == t.root || path.IsAbs(lib.Path) || !fs.ValidPath(root) {
		return false
	}
	if _, ok := t.libraries[root]; !ok {
		if !t.search.regular(root) {
			return false
		}
		t.libraries[root] = t.search.moduleTree(root, t.cache)
	}
	for _, mount := range t.libraries[root][file] {
		if item == rustTestModule(mount, to)+to.Name {
			return true
		}
	}
	return false
}

// Keep each target's tree separate: the same fixture can be mounted under
// different names, and a helper in one test binary isn't in every sibling.
func (s *rustTestSearch) linkCargoTests(dir string, tests []*rustTestCase, links *rustTestLinks) {
	prefix := tests[0].fn.RepoPrefix
	manifest, safe := textsafe.ShellQuote(filepath.Join(s.disk.root.Name(), filepath.FromSlash(dir), "Cargo.toml"))
	// packageDir has already validated Package.Name with cargoIdent.
	base := "cargo test --manifest-path " + manifest + " -p " + s.manifests[dir].Package.Name + " "
	integrationDir := path.Join(dir, "tests") + "/"
	var unit, integration bool
	for _, test := range tests {
		file := repoLocalVerificationPath(test.fn.FilePath, prefix, true)
		unit = unit || !strings.HasPrefix(file, integrationDir)
		integration = integration || !strings.HasPrefix(file, path.Join(dir, "src")+"/")
	}
	target := rustTestTarget{
		search: s, prefix: prefix, dir: dir,
		libraries: make(map[string]map[string][]string), cache: make(map[string]rustTestFile),
	}
	for _, root := range s.cargoRoots(dir, integration, unit) {
		if s.ctx.Err() != nil || !s.regular(root.file) {
			continue
		}
		target.root = root.file
		target.modules = s.moduleTree(root.file, target.cache)
		for _, test := range tests {
			file := repoLocalVerificationPath(test.fn.FilePath, prefix, true)
			for _, module := range target.modules[file] {
				linked := false
				for _, walk := range test.walks {
					from := repoLocalVerificationPath(walk.seed.FilePath, prefix, true)
					if walk.seed.RepoPrefix == prefix && strings.HasPrefix(from, integrationDir) && len(target.modules[from]) == 0 {
						continue
					}
					if !walk.reaches(test.fn, module, &target) {
						continue
					}
					links.link(test, walk.seed)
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
	filter := rustTestModule(module, t.fn) + t.fn.Name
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
