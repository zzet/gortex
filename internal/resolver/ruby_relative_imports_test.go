package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

func TestRubyRequireRelativeFileResolution(t *testing.T) {
	for _, mode := range []string{"full", "save"} {
		t.Run(mode, func(t *testing.T) {
			g := graph.New()
			for _, file := range []string{"lib/app.rb", "lib/helper.rb", "shared.rb", "other/helper.rb"} {
				seedFile(g, file, "ruby")
			}
			cases := []struct{ path, want string }{
				{"helper", "lib/helper.rb"},
				{"./helper.rb", "lib/helper.rb"},
				{"../shared", "shared.rb"},
				{"missing", "external::missing.rb"},
				{"../../other/helper", "external::../../other/helper.rb"},
			}
			for i, tc := range cases {
				target := tc.path
				if !strings.HasSuffix(target, ".rb") {
					target += ".rb"
				}
				g.AddEdge(&graph.Edge{
					From: "lib/app.rb", To: "unresolved::import::" + tc.path,
					Kind: graph.EdgeImports, FilePath: "lib/app.rb", Line: i + 1,
					Meta: map[string]any{graph.RelativeFileLinkMeta: target},
				})
			}
			r := New(g)
			if mode == "full" {
				r.ResolveAll()
			} else {
				r.ResolveFileAndIncoming("lib/app.rb")
			}
			got := map[int]string{}
			for e := range g.EdgesByKind(graph.EdgeImports) {
				if e.From == "lib/app.rb" {
					got[e.Line] = e.To
				}
			}
			for i, tc := range cases {
				assert.Equal(t, tc.want, got[i+1], tc.path)
			}
		})
	}
}

func TestRelativeRubyImportDoesNotCrossRepositories(t *testing.T) {
	for _, mode := range []string{"local", "cross-repo"} {
		t.Run(mode, func(t *testing.T) {
			g := graph.New()
			for _, file := range []string{"repoA/lib/app.rb", "repoA/lib/helper.rb", "repoB/lib/helper.rb", "repoB/lib/missing.rb"} {
				repo, _, _ := strings.Cut(file, "/")
				g.AddNode(&graph.Node{
					ID: file, Kind: graph.KindFile, Name: file,
					FilePath: file, Language: "ruby", RepoPrefix: repo,
				})
			}
			for i, target := range []string{"helper.rb", "missing.rb", "../../repoB/lib/helper.rb"} {
				g.AddEdge(&graph.Edge{
					From: "repoA/lib/app.rb", To: "unresolved::import::" + target,
					Kind: graph.EdgeImports, FilePath: "repoA/lib/app.rb", Line: i + 1,
					Meta: map[string]any{graph.RelativeFileLinkMeta: target},
				})
			}
			if mode == "local" {
				New(g).ResolveAll()
			} else {
				NewCrossRepo(g).ResolveAll()
			}
			got := map[int]string{}
			for edge := range g.EdgesByKind(graph.EdgeImports) {
				if edge.From == "repoA/lib/app.rb" {
					got[edge.Line] = edge.To
					assert.False(t, edge.CrossRepo)
				}
			}
			assert.Equal(t, map[int]string{
				1: "repoA/lib/helper.rb", 2: "external::missing.rb",
				3: "external::../../repoB/lib/helper.rb",
			}, got)
		})
	}
}

func TestRubyRelativeLinkOriginParity(t *testing.T) {
	g := graph.New()
	seedFile(g, "lib/app.rb", "ruby")
	seedFile(g, "lib/helper.rb", "ruby")
	for _, target := range []string{"helper.rb", "missing.rb"} {
		local := graph.Edge{From: "lib/app.rb", FilePath: "lib/app.rb", Kind: graph.EdgeImports,
			To: "unresolved::import::" + target, Origin: graph.OriginASTInferred,
			Meta: map[string]any{graph.RelativeFileLinkMeta: target}}
		cross := local
		localStats, crossStats := ResolveStats{}, CrossRepoStats{}
		New(g).resolveImport(&local, target, &localStats)
		NewCrossRepo(g).resolveImport(&cross, target, &crossStats)
		assert.Equal(t, local.To, cross.To)
		assert.Equal(t, local.Origin, cross.Origin)
		assert.Equal(t, localStats.Resolved, crossStats.Resolved)
		assert.Equal(t, localStats.Unresolved+localStats.External, crossStats.Unresolved)
	}
}

// A bare package-directory import and an exact relative file link must not
// become interchangeable merely because the directory shares the file stem.
func TestRubyRelativeFileShadowsSameNamedDirectory(t *testing.T) {
	g := graph.New()
	for _, file := range []string{"lib/app.rb", "lib/foo.rb", "lib/foo/decoy.rb"} {
		seedFile(g, file, "ruby")
	}
	r := New(g)
	r.buildDirIndexes()
	ordinary := graph.Edge{From: "lib/app.rb", FilePath: "lib/app.rb", Kind: graph.EdgeImports, To: "unresolved::import::foo"}
	exact := ordinary
	exact.Meta = map[string]any{graph.RelativeFileLinkMeta: "foo.rb"}
	r.resolveImport(&ordinary, "foo", &ResolveStats{})
	r.resolveImport(&exact, "foo", &ResolveStats{})
	assert.Equal(t, "lib/foo/decoy.rb", ordinary.To)
	assert.Equal(t, "lib/foo.rb", exact.To)
}
