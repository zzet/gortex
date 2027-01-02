package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// An include in C, C++, Objective-C and PHP brings in one file, not its folder. So a call there
// goes to a file that its own file includes, directly or through others, before anything else.

// includedFiles is what a file includes, directly or through others.
type includedFiles struct {
	php   bool // the file itself is PHP, not one of the C family
	files map[string]bool
	// sources belong to a header in files, by their name: util.c to util.h.
	sources map[string]bool
	// folders are those of direct includes, and otherFolders those of imports of another kind.
	folders, otherFolders map[string]bool
}

func (f *includedFiles) sees(file string) bool {
	return f != nil && (f.files[file] || f.sources[file])
}

// onlyIncludesFrom reports whether nothing ties the folder dir to the caller besides includes of
// files in it.
func (f *includedFiles) onlyIncludesFrom(caller, dir string) bool {
	return f != nil && f.folders[dir] && !f.otherFolders[dir] && dir != filePathDir(caller)
}

// maxIncludedFiles is how many files the memo of includedBy may hold before it starts again: in a
// large C project each file can include a thousand others.
const maxIncludedFiles = 1 << 20

// includedBy returns what file includes, or nil for a file of another language.
func (r *Resolver) includedBy(file string) *includedFiles {
	if known, ok := r.includedMemo.Load(file); ok {
		return known.(*includedFiles)
	}
	language := r.IncludeLanguageOf(file)
	if language == "" {
		r.includedMemo.Store(file, (*includedFiles)(nil))
		return nil
	}
	found := &includedFiles{php: language == "php", files: map[string]bool{}, sources: map[string]bool{}, folders: map[string]bool{}, otherFolders: map[string]bool{}}
	direct := r.directIncludes(file)
	for _, folder := range direct.otherFolders {
		found.otherFolders[folder] = true
	}
	for _, target := range direct.files {
		found.folders[filePathDir(target)] = true
	}
	for next := direct.files; len(next) > 0; {
		target := next[0]
		next = next[1:]
		if target == file || found.files[target] {
			continue
		}
		found.files[target] = true
		for _, source := range r.sourcesOfHeader(target) {
			found.sources[source] = source != file
		}
		next = append(slices.Clip(next), r.directIncludes(target).files...)
	}
	if r.includedCount.Add(int64(len(found.files)+len(found.sources))) > maxIncludedFiles {
		r.forgetIncludedFiles()
	}
	r.includedMemo.Store(file, found)
	return found
}

func (r *Resolver) forgetIncludedFiles() {
	r.includedMemo.Clear()
	r.directIncludeMemo.Clear()
	r.cppAliasMemo.Clear()
	r.includedCount.Store(0)
}

type directIncludes struct {
	files, otherFolders []string
}

// directIncludes returns the files that the includes of file mean. One that isn't linked yet leads
// to the same file here as it will in the graph.
func (r *Resolver) directIncludes(file string) directIncludes {
	if known, ok := r.directIncludeMemo.Load(file); ok {
		return known.(directIncludes)
	}
	var found directIncludes
	language := r.IncludeLanguageOf(file)
	for _, e := range r.callerOutEdges(file) {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		target := ""
		if spec, open := strings.CutPrefix(graph.UnresolvedName(e.To), "import::"); open && graph.IsUnresolvedTarget(e.To) {
			if !isPathInclude(language, spec) {
				if dir := r.importedDirForSpec(file, spec); dir != "" {
					found.otherFolders = append(found.otherFolders, dir)
				}
				continue
			}
			target = r.pathIncludeTarget(e, spec, r.callerRepoPrefix(e))
		} else if !importClosureSkipsTarget(e.To) {
			target = r.nodeFilePath(e.To)
			if language == "php" && e.Meta["resolved_via"] != phpPathVia {
				if target != "" {
					found.otherFolders = append(found.otherFolders, filePathDir(target))
				}
				continue
			}
		}
		if target != "" {
			found.files = append(found.files, target)
		}
	}
	r.directIncludeMemo.Store(file, found)
	return found
}

// sourcesOfHeader returns the source files with the name of a header: those in its folder, or else
// the one that shares most of its path.
func (r *Resolver) sourcesOfHeader(header string) []string {
	ext := path.Ext(header)
	if !slices.Contains([]string{".h", ".hh", ".hpp", ".hxx"}, strings.ToLower(ext)) || !r.ensurePendingDirIndex() {
		return nil
	}
	stem := strings.TrimSuffix(path.Base(header), ext)
	repo := graph.RepoPrefixOfID(header)
	if n := r.cachedGetNode(header); n != nil {
		repo = n.RepoPrefix
	}
	var best []string
	nearest := -1
	for _, ext := range []string{".c", ".cc", ".cpp", ".cxx", ".m", ".mm"} {
		for _, file := range r.includesByBase[stem+ext] {
			if file.RepoPrefix != repo || file.Language == "php" {
				continue
			}
			near := sharedFolders(header, file.FilePath)
			if path.Dir(header) == path.Dir(file.FilePath) {
				near = len(header)
			}
			if near > nearest {
				best, nearest = nil, near
			}
			if near == nearest {
				best = append(best, file.FilePath)
			}
		}
	}
	if len(best) > 1 && nearest < len(header) {
		return nil // nothing decides between them
	}
	return best
}

// sharedFolders returns how many folders two paths begin with in common.
func sharedFolders(a, b string) int {
	x, y := strings.Split(path.Dir(a), "/"), strings.Split(path.Dir(b), "/")
	n := 0
	for n < len(x) && n < len(y) && x[n] == y[n] {
		n++
	}
	return n
}

// preferIncluded narrows the candidates of a call to those in its own file, or else in the files
// that it includes, or else in its folder. A prototype there stands for its definition. It returns
// all of them if there are none in these places, or for a call in another language.
//
// A call on an object says nothing about where the class is, so there its own file has no advantage
// over what it includes. In PHP the class may be loaded without an include at all, and a plain call
// looks the same here. So there this is only for functions, and only without a method of that name
// nearby.
func (r *Resolver) preferIncluded(e *graph.Edge, candidates []*graph.Node, onObject bool) []*graph.Node {
	if len(candidates) < 2 {
		return candidates
	}
	included := r.includedBy(e.FilePath)
	if included == nil {
		return candidates
	}
	sameFolder := func(c *graph.Node) bool { return r.dirFor(c.FilePath) == r.dirFor(e.FilePath) }
	if onObject && included.php {
		functions := selectNodes(candidates, func(c *graph.Node) bool {
			return included.sees(c.FilePath) || sameFolder(c) || included.otherFolders[r.dirFor(c.FilePath)]
		})
		if len(functions) == 0 || slices.ContainsFunc(functions, func(c *graph.Node) bool { return c.Kind != graph.KindFunction }) {
			return candidates
		}
		candidates, onObject = functions, false
	}
	for _, near := range []func(c *graph.Node) bool{
		func(c *graph.Node) bool { return !onObject && c.FilePath == e.FilePath },
		func(c *graph.Node) bool {
			return c.FilePath == e.FilePath || included.files[c.FilePath] || included.sources[c.FilePath] && !isFileLocalLinkage(c)
		},
		func(c *graph.Node) bool { return sameFolder(c) && !isFileLocalLinkage(c) },
	} {
		if found := selectNodes(candidates, near); len(found) > 0 {
			return definitionsOf(found, candidates)
		}
	}
	return candidates
}

// reachableCandidates narrows the candidates of a method call to what the caller's file can reach.
func (r *Resolver) reachableCandidates(e *graph.Edge, candidates []*graph.Node) []*graph.Node {
	if near := r.preferIncluded(e, candidates, true); len(near) < len(candidates) {
		return near
	}
	return r.filterByReachability(e.FilePath, candidates)
}

// definitionsOf returns the definitions among found. If found has only prototypes, that is the one
// definition among all, or found itself if there are several or none.
func definitionsOf(found, all []*graph.Node) []*graph.Node {
	defined := func(n *graph.Node) bool { return !isPrototypeDecl(n) }
	if definitions := selectNodes(found, defined); len(definitions) > 0 {
		return definitions
	}
	definitions := selectNodes(all, func(n *graph.Node) bool {
		return defined(n) && n.Kind == graph.KindFunction && !isFileLocalLinkage(n)
	})
	if len(definitions) == 1 {
		return definitions
	}
	return found
}

// prototypeSeen reports whether callerFile or a file that it includes declares target.
func (r *Resolver) prototypeSeen(e *graph.Edge, callerFile string, target *graph.Node) bool {
	included := r.includedBy(callerFile)
	if included == nil || !isCFamilyLanguage(target.Language) || target.Kind != graph.KindFunction || isFileLocalLinkage(target) {
		return false
	}
	return slices.ContainsFunc(r.cachedFindNodesByNameInRepoForEdge(target.Name, r.callerRepoPrefix(e), e), func(n *graph.Node) bool {
		return isPrototypeDecl(n) && (n.FilePath == callerFile || included.files[n.FilePath])
	})
}
