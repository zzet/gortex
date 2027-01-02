package resolver

import (
	"go/build"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoVersion(t *testing.T) {
	const many = "one && two && three && four" // more tags than are tried
	here, elsewhere := build.Default.GOOS, "plan9"
	version := func(file, constraint string) *graph.Node {
		n := &graph.Node{ID: "p/" + file + "::f", Name: "f", Kind: graph.KindFunction, Language: "go", FilePath: "p/" + file}
		if constraint != "" {
			n.Meta = map[string]any{graph.MetaGoBuild: constraint}
		}
		return n
	}
	for name, tc := range map[string]struct {
		file, constraint string // of the caller
		versions         []*graph.Node
		want             string
		reachable        int
	}{
		"one function":                  {file: "use.go", versions: []*graph.Node{version("f.go", "")}, want: "f.go", reachable: 1},
		"this system by name":           {file: "use.go", versions: []*graph.Node{version("f_"+elsewhere+".go", ""), version("f_"+here+".go", "")}, want: "f_" + here + ".go", reachable: 2},
		"this system by tag":            {file: "use.go", versions: []*graph.Node{version("a.go", "!"+here), version("b.go", here)}, want: "b.go", reachable: 2},
		"caller of another system":      {file: "use_" + elsewhere + ".go", versions: []*graph.Node{version("f_"+elsewhere+".go", ""), version("f_"+here+".go", "")}, want: "f_" + elsewhere + ".go", reachable: 1},
		"caller with a tag":             {file: "use.go", constraint: "special", versions: []*graph.Node{version("a.go", "special"), version("b.go", "!special")}, want: "a.go", reachable: 1},
		"tag that no build sets":        {file: "use.go", versions: []*graph.Node{version("a.go", "ignore"), version("b.go", "")}, want: "b.go", reachable: 2},
		"only with some tag":            {file: "use.go", versions: []*graph.Node{version("a.go", elsewhere), version("b.go", here+" && special")}, want: "b.go", reachable: 2},
		"two tags":                      {file: "use.go", versions: []*graph.Node{version("a.go", "one"), version("b.go", "two")}, reachable: 2},
		"many tags, caller of a system": {file: "use_" + here + ".go", constraint: many, versions: []*graph.Node{version("a_"+elsewhere+".go", many), version("b_"+here+".go", many)}, want: "b_" + here + ".go", reachable: 1},
		"many tags, system by tag":      {file: "use.go", constraint: here + " && " + many, versions: []*graph.Node{version("a.go", "!"+here+" && "+many), version("b.go", here+" && "+many)}, want: "b.go", reachable: 1},
		"many tags, any caller":         {file: "use.go", versions: []*graph.Node{version("a_"+elsewhere+".go", many), version("b_"+here+".go", many)}, want: "b_" + here + ".go", reachable: 2},
		"many tags, one system":         {file: "use.go", versions: []*graph.Node{version("a.go", many), version("b.go", "!one && "+here)}, want: "b.go", reachable: 2},
		"many tags, nothing else":       {file: "use.go", constraint: many, versions: []*graph.Node{version("a.go", many), version("b.go", many+" && five")}, reachable: 2},
		"no constraint":                 {file: "use.go", versions: []*graph.Node{version("a.go", ""), version("b.go", "")}, want: "a.go", reachable: 2},
		"never with the caller":         {file: "use_" + here + ".go", versions: []*graph.Node{version("f_"+elsewhere+".go", "")}},
		"unknown system":                {file: "use_hurd.go", versions: []*graph.Node{version("f_hurd.go", "")}, want: "f_hurd.go", reachable: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var builds goBuilds
			got, reachable := builds.goVersion(builds.of(tc.file, tc.constraint), tc.versions[0], tc.versions, nodeGoPackage)
			require.Equal(t, tc.reachable, reachable)
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, "p/"+tc.want, got.FilePath)
		})
	}
}

// Functions of another folder, package or receiver are no versions of a function.
func TestGoVersionLeavesOtherDeclarationsOut(t *testing.T) {
	target := &graph.Node{ID: "p/a.go::f", Name: "f", Kind: graph.KindFunction, FilePath: "p/a.go", Meta: map[string]any{graph.MetaGoPackage: "p"}}
	candidates := []*graph.Node{
		target,
		{ID: "q/a.go::f", Name: "f", Kind: graph.KindFunction, FilePath: "q/a.go"},
		{ID: "p/a_test.go::f", Name: "f", Kind: graph.KindFunction, FilePath: "p/a_test.go", Meta: map[string]any{graph.MetaGoPackage: "p_test"}},
		{ID: "p/b.go::T.f", Name: "f", Kind: graph.KindMethod, FilePath: "p/b.go"},
	}
	var builds goBuilds
	got, reachable := builds.goVersion(goBuild{}, target, candidates, nodeGoPackage)
	require.Same(t, target, got)
	require.Equal(t, 1, reachable)
}
