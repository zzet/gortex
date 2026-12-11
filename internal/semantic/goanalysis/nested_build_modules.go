package goanalysis

import (
	"context"
	"go/version"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
)

// Nested modules the main module's build includes.
//
// "./..." from the load directory stops at every directory below it that
// holds its own go.mod, in workspace mode too. A nested module can still be
// part of the main module's build: a local replace target of a module the
// build requires, or a use member of the go.work at the load directory. Its
// packages then load as extra roots of the same program, so the full and the
// partial pass type-check them as the go command builds them, and a use of
// one of their objects binds to the repository's own node. A nested module
// outside the build is loaded by neither pass.
//
// The build list is read from the manifests, not computed: a versioned
// replace matches only a version a go.mod require line names, only a go.work
// at the load directory is read, and GOFLAGS=-modfile is not honored.

// nestedBuildModules maps the absolute directory of each nested module the
// load directory's build includes to the prefix that names its packages
// from the load directory: "./dir" for a go.work member, the module path for
// a replace target (go list resolves no directory pattern inside a module
// other than a main one).
type nestedBuildModules map[string]string

// patterns returns the patterns of every package of the modules, sorted.
func (m nestedBuildModules) patterns() []string {
	patterns := make([]string, 0, len(m))
	for _, prefix := range m {
		patterns = append(patterns, prefix+"/...")
	}
	sort.Strings(patterns)
	return patterns
}

// moduleOf returns the directory of the module that holds the absolute
// directory dir, or "".
func (m nestedBuildModules) moduleOf(dir string) string {
	for d := filepath.Clean(dir); ; {
		if _, ok := m[d]; ok {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// patternFor returns the pattern of the package in the absolute directory
// pkgDir of the module at moduleDir.
func (m nestedBuildModules) patternFor(moduleDir, pkgDir string) string {
	prefix := m[moduleDir]
	rel := relativePath(pkgDir, moduleDir)
	if rel == "." || rel == "" {
		return prefix
	}
	return prefix + "/" + rel
}

// ownsPackage reports whether importPath is a package of one of the replace
// targets. (A go.work member's packages belong to a main module.)
func (m nestedBuildModules) ownsPackage(importPath string) bool {
	for _, prefix := range m {
		if !strings.HasPrefix(prefix, "./") && mainModulePackage(importPath, prefix) {
			return true
		}
	}
	return false
}

// wholeModulePatterns returns the patterns of a whole-module load from
// loadDir: "./..." plus every package of the nested modules its build
// includes.
func wholeModulePatterns(ctx context.Context, loadDir string) []string {
	modules := findNestedBuildModules(loadDir, committedOverlay(ctx), committedEnv(ctx))
	return append([]string{"./..."}, modules.patterns()...)
}

// findNestedBuildModules reads the load directory's go.work (unless GOWORK
// disables it) or else its go.mod, and returns the nested modules the build
// includes. overlay is a committed pass's tree (nil for the working copy);
// env is the go command's environment (nil means the process's). A manifest
// that cannot be read or parsed contributes nothing: the load itself then
// reports the error.
func findNestedBuildModules(loadDir string, overlay map[string][]byte, env []string) nestedBuildModules {
	modules := nestedBuildModules{}
	below := func(dir string) string {
		if rel := relativePath(dir, loadDir); rel == "" || rel == "." {
			return ""
		}
		return filepath.Clean(dir)
	}
	required := map[string]map[string]bool{} // module path -> required versions
	type replaceIn struct {
		dir     string
		replace *modfile.Replace
	}
	var replaces []replaceIn
	addModule := func(dir string) *modfile.File {
		file := parseGoMod(filepath.Join(dir, "go.mod"), overlay)
		if file == nil {
			return nil
		}
		for _, req := range file.Require {
			if required[req.Mod.Path] == nil {
				required[req.Mod.Path] = map[string]bool{}
			}
			required[req.Mod.Path][req.Mod.Version] = true
		}
		for _, rep := range file.Replace {
			replaces = append(replaces, replaceIn{dir, rep})
		}
		return file
	}
	// The go version that turns on vendor mode by default: 1.14 for a
	// module, 1.22 for a workspace.
	goVersion, vendorSince := "", "go1.14"
	if work := goWorkInEffect(loadDir, overlay, env); work != "" {
		data, err := readGoManifest(work, overlay)
		if err != nil {
			return modules
		}
		wf, err := modfile.ParseWork(work, data, nil)
		if err != nil {
			return modules
		}
		if wf.Go != nil {
			goVersion = wf.Go.Version
		}
		vendorSince = "go1.22"
		for _, use := range wf.Use {
			dir := manifestDir(loadDir, use.Path)
			addModule(dir)
			if key := below(dir); key != "" {
				modules[key] = "./" + filepath.ToSlash(relativePath(key, loadDir))
			}
		}
		// A go.work replace wins over the members' replaces of the module.
		handled := map[string]bool{}
		workReplaces := make([]replaceIn, 0, len(wf.Replace)+len(replaces))
		for _, rep := range wf.Replace {
			handled[rep.Old.Path] = true
			workReplaces = append(workReplaces, replaceIn{loadDir, rep})
		}
		for _, rep := range replaces {
			if !handled[rep.replace.Old.Path] {
				workReplaces = append(workReplaces, rep)
			}
		}
		replaces = workReplaces
	} else if file := addModule(loadDir); file != nil && file.Go != nil {
		goVersion = file.Go.Version
	}
	// In vendor mode the build reads replaced modules from vendor/, so no
	// replace target directory is part of it.
	if vendorMode(loadDir, goVersion, vendorSince, overlay, env) {
		return modules
	}
	// A versioned replace of a required version wins over the module's
	// versionless replace.
	versioned := map[string]bool{}
	for _, in := range replaces {
		if rep := in.replace; rep.Old.Version != "" && required[rep.Old.Path][rep.Old.Version] {
			versioned[rep.Old.Path] = true
		}
	}
	for _, in := range replaces {
		rep := in.replace
		if rep.New.Version != "" || !modfile.IsDirectoryPath(rep.New.Path) {
			continue
		}
		versions := required[rep.Old.Path]
		if len(versions) == 0 || (rep.Old.Version != "" && !versions[rep.Old.Version]) {
			continue // not in the build list
		}
		if rep.Old.Version == "" && versioned[rep.Old.Path] {
			continue
		}
		dir := manifestDir(in.dir, rep.New.Path)
		key := below(dir)
		if key == "" || ignoredBelow(key, loadDir) || !manifestExists(filepath.Join(dir, "go.mod"), overlay) {
			continue
		}
		if _, member := modules[key]; !member {
			modules[key] = rep.Old.Path
		}
	}
	return modules
}

// ignoredBelow reports whether the directory dir below loadDir lies under a
// directory "./..." ignores (testdata, vendor, "_" or "." prefixed). A
// replace target there is left out: no handle-rooted pass loads its files.
func ignoredBelow(dir, loadDir string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(relativePath(dir, loadDir)), "/") {
		if goToolIgnoredSegment(segment) {
			return true
		}
	}
	return false
}

// manifestDir resolves a directory a go.mod or go.work names, relative to
// the manifest's directory base.
func manifestDir(base, dir string) string {
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Join(base, filepath.FromSlash(dir))
}

// goWorkInEffect returns the go.work file at loadDir when the go command
// reads it, or "". GOWORK "auto" is the same as unset.
func goWorkInEffect(loadDir string, overlay map[string][]byte, env []string) string {
	work := filepath.Join(loadDir, "go.work")
	gowork, set := envLookup(env, "GOWORK")
	switch {
	case gowork == "off":
		return ""
	case set && gowork != "" && gowork != "auto" && filepath.Clean(gowork) != work:
		return "" // another workspace file decides the build
	case !manifestExists(work, overlay):
		return ""
	}
	return work
}

// vendorMode reports whether the go command loads the build from vendor/:
// GOFLAGS names -mod=vendor, or names no -mod while the manifest's go version
// is at least since and vendor/modules.txt exists.
func vendorMode(loadDir, goVersion, since string, overlay map[string][]byte, env []string) bool {
	mode := ""
	flags, _ := envLookup(env, "GOFLAGS")
	for _, flag := range strings.Fields(flags) {
		if value, ok := strings.CutPrefix(strings.TrimLeft(flag, "-"), "mod="); ok {
			mode = value
		}
	}
	if mode != "" {
		return mode == "vendor"
	}
	return goVersion != "" && version.Compare("go"+goVersion, since) >= 0 &&
		manifestExists(filepath.Join(loadDir, "vendor", "modules.txt"), overlay)
}

// envLookup returns the last value of key in env, or the process's value when
// env is nil, as the go command sees it.
func envLookup(env []string, key string) (string, bool) {
	if env == nil {
		return os.LookupEnv(key)
	}
	value, found := "", false
	for _, entry := range env {
		if name, v, ok := strings.Cut(entry, "="); ok && name == key {
			value, found = v, true
		}
	}
	return value, found
}

// manifestExists reports whether file exists for the load: in the overlay of
// a committed pass, else on disk.
func manifestExists(file string, overlay map[string][]byte) bool {
	if _, ok := overlay[file]; ok {
		return true
	}
	return fileExists(file)
}

func readGoManifest(file string, overlay map[string][]byte) ([]byte, error) {
	if data, ok := overlay[file]; ok {
		return data, nil
	}
	return os.ReadFile(file)
}

func parseGoMod(file string, overlay map[string][]byte) *modfile.File {
	data, err := readGoManifest(file, overlay)
	if err != nil {
		return nil
	}
	parsed, err := modfile.Parse(file, data, nil)
	if err != nil {
		return nil
	}
	return parsed
}
