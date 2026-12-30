package resolver

import (
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/goarity"
	"github.com/zzet/gortex/internal/graph"
)

// A Go package can declare a function several times, in files that no build
// includes together: one version per operating system, or one for a build tag.
// The name alone does not tell which one a call reaches.

// goBuild is what decides whether a build includes a Go file: its name, if that
// has a suffix such as _windows, and its //go:build expression.
type goBuild struct{ name, constraint string }

func (b goBuild) source() goarity.Source {
	src := goarity.Source{Name: b.name, Text: []byte("package p\n")}
	if src.Name == "" {
		src.Name = "p.go"
	}
	if b.constraint != "" {
		src.Text = []byte("//go:build " + b.constraint + "\n\npackage p\n")
	}
	return src
}

// goBuilds remembers which files are built together. Few constraints occur in a
// repository, and many calls ask for the same two.
type goBuilds struct {
	names sync.Map // base name -> whether it is a constraint
	pairs sync.Map // [2]goBuild -> goBuildPair
}

type goBuildPair struct {
	together         bool // in some build
	here, hereTagged bool // in the one for this system, without and with extra tags
}

func (b *goBuilds) of(filePath, constraint string) goBuild {
	name := path.Base(filePath)
	if !strings.Contains(name, "_") {
		return goBuild{constraint: constraint}
	}
	limits, known := b.names.Load(name)
	if !known {
		limits = goarity.NameLimitsBuild(name)
		b.names.Store(name, limits)
	}
	if !limits.(bool) {
		name = ""
	}
	return goBuild{name: name, constraint: constraint}
}

func (b *goBuilds) pair(caller, target goBuild) goBuildPair {
	if caller == (goBuild{}) && target == (goBuild{}) {
		return goBuildPair{true, true, true}
	}
	key := [2]goBuild{caller, target}
	if known, ok := b.pairs.Load(key); ok {
		return known.(goBuildPair)
	}
	from, to := caller.source(), target.source()
	var pair goBuildPair
	pair.here, pair.hereTagged = goarity.BuiltHere(from, to)
	// A file that no known build includes says nothing about its calls.
	pair.together = caller == target || pair.hereTagged || goarity.BuildTogether(from, to) ||
		!goarity.BuildTogether(from, from) || !goarity.BuildTogether(to, to)
	b.pairs.Store(key, pair)
	return pair
}

// goVersion returns which of the versions of the function target among the
// candidates a reference reaches from a file with the build caller, and how many
// of them it can reach in any build. That is
//   - the only version that some build includes together with the caller, else
//   - the only one that the build for this system includes together with it.
//
// Otherwise it returns nil: nothing tells which one is meant. The target is
// returned as it is if it is no Go function, or if none of these files has a
// build constraint: then the package declares the function twice by mistake.
func (b *goBuilds) goVersion(caller goBuild, target *graph.Node, candidates []*graph.Node, packageOf func(*graph.Node) string) (*graph.Node, int) {
	if !isGoFunctionVersion(target) {
		return target, 1
	}
	pkg, dir := packageOf(target), filePathDir(target.FilePath)
	var together, here, tagged []*graph.Node
	constrained := caller != (goBuild{})
	for _, c := range candidates {
		if c != target && (!isGoFunctionVersion(c) || c.Name != target.Name || c.RepoPrefix != target.RepoPrefix ||
			filePathDir(c.FilePath) != dir || goPackagesConflict(pkg, packageOf(c))) {
			continue
		}
		own := b.of(c.FilePath, nodeGoBuild(c))
		constrained = constrained || own != (goBuild{})
		pair := b.pair(caller, own)
		if pair.together && !slices.Contains(together, c) {
			together = append(together, c)
			if pair.here {
				here = append(here, c)
			}
			if pair.hereTagged {
				tagged = append(tagged, c)
			}
		}
	}
	if !constrained {
		return target, len(together)
	}
	for _, versions := range [][]*graph.Node{together, here, tagged} {
		if len(versions) == 1 {
			return versions[0], len(together)
		}
		if len(versions) > 1 && len(here) > 1 {
			break
		}
	}
	return nil, len(together)
}

func isGoFunctionVersion(n *graph.Node) bool {
	return n.Kind == graph.KindFunction && n.FilePath != "" && strings.HasSuffix(n.FilePath, ".go")
}

func nodeGoBuild(n *graph.Node) string {
	if n == nil {
		return ""
	}
	constraint, _ := n.Meta[graph.MetaGoBuild].(string)
	return constraint
}

// goVersionFor is goBuilds.goVersion for the reference e. Outside Go it returns
// the target.
func (r *Resolver) goVersionFor(e *graph.Edge, target *graph.Node, candidates []*graph.Node) (*graph.Node, int) {
	if !strings.HasSuffix(e.FilePath, ".go") {
		return target, 1
	}
	return r.goBuilds.goVersion(goBuildOfEdge(&r.goBuilds, e, r.cachedGetNode), target, candidates, r.goPackageForNode)
}

func (cr *CrossRepoResolver) goVersionFor(e *graph.Edge, target *graph.Node, candidates []*graph.Node) (*graph.Node, int) {
	if !strings.HasSuffix(e.FilePath, ".go") {
		return target, 1
	}
	return cr.goBuilds.goVersion(goBuildOfEdge(&cr.goBuilds, e, cr.cachedGetNode), target, candidates, cr.goPackageForNode)
}

// goBuildOfEdge returns the build of the file that records e. A function there
// has the constraint of its file, so its file need not be read.
func goBuildOfEdge(builds *goBuilds, e *graph.Edge, node func(string) *graph.Node) goBuild {
	from := node(e.From)
	if from == nil || from.FilePath != e.FilePath || from.Kind != graph.KindFunction && from.Kind != graph.KindMethod {
		from = node(e.FilePath)
	}
	return builds.of(e.FilePath, nodeGoBuild(from))
}
