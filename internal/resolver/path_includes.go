package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Imports that name a file by its path: an include in C, C++ and Objective-C, and a require
// or include of a file in PHP. They are linked where a single import is resolved, so a save
// and a new index agree. An import that no file of the repository fits, or more than one with
// nothing to decide between them, stays external.

// indexPathInclude keeps the files that such an import can mean by their base name. The
// buckets are read-only while ResolveAll workers are running.
func (r *Resolver) indexPathInclude(file graph.FileNodeIdentity) {
	if !isCFamilyLanguage(file.Language) && file.Language != "php" {
		return
	}
	if r.includesByBase == nil {
		r.includesByBase = make(map[string][]graph.FileNodeIdentity)
	}
	base := path.Base(file.FilePath)
	r.includesByBase[base] = append(r.includesByBase[base], file)
}

func isCFamilyLanguage(language string) bool {
	return language == "c" || language == "cpp" || language == "objc"
}

// includeFiles are the files of one repository that an import of one language can mean.
type includeFiles struct {
	byBase map[string][]graph.FileNodeIdentity
	repo   string
	php    bool
	self   string // the file with the import, which never means itself
}

func (f includeFiles) fits(file graph.FileNodeIdentity) bool {
	return file.RepoPrefix == f.repo && (file.Language == "php") == f.php && file.FilePath != f.self
}

// phpPathVia is the resolved_via of a PHP import that names a file by its path. One of a
// namespace can end at a file too, but then it means the folder.
const phpPathVia = "path"

// at returns the ID of the file with this path, or "".
func (f includeFiles) at(filePath string) string {
	if filePath == "" {
		return ""
	}
	for _, file := range f.byBase[path.Base(filePath)] {
		if file.FilePath == filePath && f.fits(file) {
			return file.ID
		}
	}
	return ""
}

// endingWith returns the ID of the only file whose path ends with rel, or "".
func (f includeFiles) endingWith(rel string) string {
	if path.Clean(rel) != rel || strings.HasPrefix(rel, "../") {
		return ""
	}
	match := ""
	for _, file := range f.byBase[path.Base(rel)] {
		if !f.fits(file) || file.FilePath != rel && !strings.HasSuffix(file.FilePath, "/"+rel) {
			continue
		}
		if match != "" {
			return ""
		}
		match = file.ID
	}
	return match
}

// join puts rel onto a folder of the repository. It returns "" for a path that leaves it.
func (f includeFiles) join(dir, rel string) string {
	if f.repo == "" {
		return joinRelativePath(dir, rel)
	}
	if dir == f.repo {
		dir = ""
	} else {
		dir = strings.TrimPrefix(dir, f.repo+"/")
	}
	joined := joinRelativePath(dir, rel)
	if joined == "" {
		return ""
	}
	return f.repo + "/" + joined
}

// resolvePathInclude links e to the file that it names by its path. It reports whether it has,
// and whether e is an import that only a file can satisfy: a PHP path never means a folder.
func (r *Resolver) resolvePathInclude(e *graph.Edge, importPath, repo string) (linked, onlyFile bool) {
	kind, _ := e.Meta["include_kind"].(string)
	// The path comes before the node: the relative imports of other languages end here.
	if kind != "quoted" && kind != "system" && !isPathInclude(IncludeLanguage(e.FilePath), importPath) {
		return false, false
	}
	source := r.cachedGetNode(e.From)
	if source == nil {
		return false, false
	}
	php := source.Language == "php"
	if php != (kind == "") || !php && !isCFamilyLanguage(source.Language) {
		return false, false
	}
	// A standard header never means a file of the project with the same name.
	if kind == "system" && IsCppStdlibHeader(importPath) {
		return false, false
	}
	r.ensurePendingDirIndex()
	files := includeFiles{byBase: r.includesByBase, repo: repo, php: php}
	target, includeDir := r.includedFile(files, source.FilePath, importPath, kind == "quoted")
	if target == "" {
		return false, php
	}
	e.To, e.Origin = target, graph.OriginASTResolved
	if php {
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		e.Meta["resolved_via"] = phpPathVia
	}
	if includeDir != "" {
		// The folders of a compile_commands.json are what the compiler gets, the others are
		// a guess from the names of folders.
		e.Meta["include_dir"], e.Meta["resolved_via"] = includeDir, "compile_db"
		if len(r.cppIncludePathOf(repo).perFile) == 0 {
			e.Meta["resolved_via"] = "heuristic"
		}
	}
	return true, true
}

// pathIncludeTarget returns the file that the path include e means, whose path is still open, or "".
func (r *Resolver) pathIncludeTarget(e *graph.Edge, spec, repo string) string {
	kind, _ := e.Meta["include_kind"].(string)
	php := r.IncludeLanguageOf(e.FilePath) == "php"
	if php != (kind == "") || kind == "system" && IsCppStdlibHeader(spec) || !r.ensurePendingDirIndex() {
		return ""
	}
	target, _ := r.includedFile(includeFiles{byBase: r.includesByBase, repo: repo, php: php}, e.FilePath, spec, kind == "quoted")
	return target
}

// IsPathInclude reports whether an import in the file importer names a file by its path: any
// include of the C family, and a require or include of a file in PHP.
func (r *Resolver) IsPathInclude(importer, spec string) bool {
	return isPathInclude(r.IncludeLanguageOf(importer), spec)
}

func isPathInclude(includeLanguage, spec string) bool {
	return includeLanguage == "c" || includeLanguage == "php" && isPhpPathInclude(spec)
}

// IncludedNow returns the file that a path include in the file importer means if these are the
// files of the repository with its name, or "". All of them are graph paths.
func (r *Resolver) IncludedNow(files []string, repo, importer, spec string, quoted bool) string {
	language := r.IncludeLanguageOf(importer)
	if !isPathInclude(language, spec) || !quoted && IsCppStdlibHeader(spec) {
		return ""
	}
	among := includeFiles{byBase: map[string][]graph.FileNodeIdentity{}, repo: repo, php: language == "php"}
	for _, file := range files {
		if r.IncludeLanguageOf(file) == language {
			base := path.Base(file)
			among.byBase[base] = append(among.byBase[base], graph.FileNodeIdentity{ID: file, FilePath: file, RepoPrefix: repo, Language: language})
		}
	}
	target, _ := r.includedFile(among, importer, spec, quoted)
	return target
}

// IncludeNames returns the base names under which an include can name file, and those of the
// files that such an include can mean as well.
func IncludeNames(file string) (names, rivals []string) {
	base := path.Base(file)
	stem := strings.TrimSuffix(base, path.Ext(base))
	switch IncludeLanguage(file) {
	case "c":
		names, rivals = []string{base}, []string{base}
		if all := headerNames(stem); slices.Contains(all, base) {
			names, rivals = append(names, stem), all
		}
	case "php":
		names, rivals = []string{base}, []string{base}
		if strings.HasSuffix(strings.ToLower(base), ".php") {
			names = append(names, stem)
		}
	}
	return names, rivals
}

// IncludeLanguageOf is IncludeLanguage by the language that the graph has for the file: one named
// .inc can be PHP, C, Pascal or assembly. A file that isn't there goes by its name.
func (r *Resolver) IncludeLanguageOf(file string) string {
	if n := r.cachedGetNode(file); n != nil && n.Language != "" {
		return IncludeLanguageNamed(n.Language)
	}
	return IncludeLanguage(file)
}

// IncludeLanguageNamed is IncludeLanguage for a file in this language of the graph.
func IncludeLanguageNamed(language string) string {
	if isCFamilyLanguage(language) {
		return "c"
	}
	if language == "php" {
		return "php"
	}
	return ""
}

// IncludeLanguage returns "php" for a PHP file, "c" for one of C, C++ or Objective-C, and "" for
// any other, by the name of the file.
func IncludeLanguage(file string) string {
	switch strings.ToLower(path.Ext(file)) {
	case ".php", ".phtml", ".inc", ".module", ".install", ".theme", ".profile", ".engine":
		return "php"
	case ".c", ".h", ".def", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx", ".metal", ".m", ".mm":
		return "c"
	}
	return ""
}

// includedFile returns the file that rel means in the file importer.
func (r *Resolver) includedFile(files includeFiles, importer, rel string, quoted bool) (file, includeDir string) {
	files.self = importer
	dir := path.Dir(importer)
	if dir == "." {
		dir = ""
	}
	if files.php {
		return files.phpInclude(dir, rel), ""
	}
	return r.cInclude(files, importer, dir, rel, quoted)
}

// cInclude returns the header that an include means, and the folder of the include path that
// it was found in, if it was found there.
func (r *Resolver) cInclude(files includeFiles, importer, dir, rel string, quoted bool) (header, includeDir string) {
	// Only a quoted include looks next to its own file.
	if quoted {
		if id := files.at(files.join(dir, rel)); id != "" {
			return id, ""
		}
	}
	includePath := r.cppIncludePathOf(files.repo)
	// The compiler takes the first folder of its include path that has the header.
	if dirs := includePath.perFile[importer]; len(dirs) > 0 {
		for _, dir := range dirs {
			for _, name := range headerNames(rel) {
				if id := files.at(files.join(dir, name)); id != "" {
					return id, dir
				}
			}
		}
	} else if rel != "config.h" || len(includePath.perFile) > 0 {
		// This file has none of its own, as a header or without a compile_commands.json. The
		// folders of the others are in no order for it, so only one of them may have the header.
		// Each part of a project can have its own config.h, often one that only a build makes, so
		// that one is not guessed.
		for _, name := range headerNames(rel) {
			for _, file := range files.byBase[path.Base(name)] {
				dir, below := strings.CutSuffix(file.FilePath, "/"+name)
				if _, shared := includePath.shared[dir]; !below || !shared || !files.fits(file) {
					continue
				}
				if header != "" {
					return "", ""
				}
				header, includeDir = file.ID, dir
			}
			if header != "" {
				return header, includeDir
			}
		}
	}
	// A header in a folder that nothing names. A bare name says too little for that.
	if !strings.Contains(rel, "/") {
		return "", ""
	}
	return files.endingWith(rel), ""
}

// headerNames returns rel, and also with the extensions of a header if it has none.
func headerNames(rel string) []string {
	if strings.Contains(path.Base(rel), ".") {
		return []string{rel}
	}
	return []string{rel, rel + ".h", rel + ".hpp", rel + ".hh", rel + ".hxx"}
}

// cppIncludePath is where the files of one repository look for headers.
type cppIncludePath struct {
	perFile map[string][]string // the folders that a compile_commands.json gives each file
	shared  map[string]struct{} // those of all files, or without that the likely ones
}

func newCppIncludePath(perFile map[string][]string, likely []string) cppIncludePath {
	shared := make(map[string]struct{}, len(likely))
	for _, dir := range likely {
		shared[dir] = struct{}{}
	}
	for _, dirs := range perFile {
		for _, dir := range dirs {
			shared[dir] = struct{}{}
		}
	}
	return cppIncludePath{perFile: perFile, shared: shared}
}

// SetCppIncludePathLookup sets where the include folders of a repository come from if
// SetCppIncludeDirs and SetCppFallbackIncludeDirs haven't given any: the resolver of several
// repositories has no single set of them, and one that only reads saved files has none yet. It is
// asked at most once a pass for a repository, and only for an include that isn't next to its file.
func (r *Resolver) SetCppIncludePathLookup(lookup func(repo string) (perFile map[string][]string, likely []string)) {
	r.cppIncludePathLookup = lookup
}

// cppIncludePathOf returns the include folders of the files of repo.
func (r *Resolver) cppIncludePathOf(repo string) cppIncludePath {
	r.cppIncludePathMu.Lock()
	defer r.cppIncludePathMu.Unlock()
	if known, ok := r.cppIncludePaths[repo]; ok {
		return known
	}
	perFile, likely := r.cppIncludeDirs, r.cppFallbackDirs
	if len(perFile) == 0 && len(likely) == 0 && r.cppIncludePathLookup != nil {
		perFile, likely = r.cppIncludePathLookup(repo)
	}
	if r.cppIncludePaths == nil {
		r.cppIncludePaths = map[string]cppIncludePath{}
	}
	r.cppIncludePaths[repo] = newCppIncludePath(perFile, likely)
	return r.cppIncludePaths[repo]
}

// forgetCppIncludePaths makes the next include ask for the folders again.
func (r *Resolver) forgetCppIncludePaths() {
	r.cppIncludePathMu.Lock()
	defer r.cppIncludePathMu.Unlock()
	r.cppIncludePaths = nil
}

// phpInclude returns the file that a require or include means: seen from the folder of its
// own file (`__DIR__ . '/x.php'` comes without the constant), then from the root of the
// repository, then the only one whose path ends with it. A bare name says too little for that:
// PHP looks for it in the include path and next to the script, not in every folder.
func (f includeFiles) phpInclude(dir, rel string) string {
	names := []string{rel}
	if !strings.HasSuffix(strings.ToLower(rel), ".php") {
		names = append(names, rel+".php")
	}
	for _, name := range names {
		for _, from := range []string{dir, f.repo} {
			if id := f.at(f.join(from, name)); id != "" {
				return id
			}
		}
	}
	if !strings.Contains(rel, "/") {
		return ""
	}
	return f.endingWith(names[len(names)-1])
}

// isPhpPathInclude reports whether the target of a PHP import is the path of a file rather
// than the name of a namespace. Names come with `\\` turned into `/`, but have no `.php` at
// the end and no leading `./`, `../` or `/`.
func isPhpPathInclude(target string) bool {
	return strings.HasSuffix(strings.ToLower(target), ".php") ||
		strings.HasPrefix(target, "/") || strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../")
}
