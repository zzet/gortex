package indexer

import (
	"context"
	"maps"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// TestLayerCountsTheMethodsItDidNotRead: a commit's build reads only the files
// the commit affects. A method name it finds once there can have more
// definitions in the files it leaves to the layer below, and its calls have to
// lead where they lead in an index of the whole tree. mig calls the Sync of
// another module; the project has methods of that name in packages mig does not
// import.
func TestLayerCountsTheMethodsItDidNotRead(t *testing.T) {
	const (
		method  = "\n\ntype Source struct{}\n\nfunc (s *Source) Sync(full bool) error { return nil }\n"
		touched = "\n\ntype Source struct{ n int }\n\nfunc (s *Source) Sync(full bool) error { return nil }\n"
		caller  = "package mig\n\nimport \"example.org/orm\"\n\ntype Row struct{}\n\nfunc Migrate() error {\n\tx := orm.Open()\n\treturn x.Sync(new(Row))\n}\n"
		more    = "\nfunc more() {}\n"

		inOwnSource = "package mig\n\nimport \"example.org/orm\"\n\ntype Source struct{}\n\nfunc (s *Source) Migrate() error {\n\tx := orm.Open()\n\treturn x.Sync(true)\n}\n"

		javaMethod  = ";\n\npublic class Source {\n    public void sync(boolean full) {}\n"
		javaTouched = ";\n\npublic class Source {\n    private int n;\n\n    public void sync(boolean full) {}\n"
		javaCaller  = "package mig;\n\nimport org.example.Orm;\n\npublic class Mig {\n    public void migrate() {\n        var x = Orm.open();\n        x.sync(true);\n    }\n"

		csMethod  = "\n{\n    public class Source\n    {\n        public void Sync(bool full) { }\n"
		csTouched = "\n{\n    public class Source\n    {\n        private int n;\n\n        public void Sync(bool full) { }\n"
		csCaller  = "using Example.Orm;\n\nnamespace Mig\n{\n    public class Mig\n    {\n        public void Migrate()\n        {\n            var x = Orm.Open();\n            x.Sync(true);\n        }\n"
	)
	type files map[string]string // "" leaves the file out
	base := files{
		"go.mod":        "module example.com/m\n\ngo 1.22\n\nrequire example.org/orm v1.0.0\n",
		"ldap/sync.go":  "package ldap" + method,
		"oauth/sync.go": "package oauth" + method,
		"mig/mig.go":    caller,
	}
	noGo := func(tree files) files {
		for name := range base {
			tree[name] = ""
		}
		return tree
	}
	for _, tc := range []struct {
		name    string
		before  files   // on top of base
		commits []files // one layer each
	}{
		{
			name:    "another method in a file the build did not read",
			commits: []files{{"oauth/sync.go": "package oauth" + touched, "mig/mig.go": caller + more}},
		},
		{
			name:   "the same with a receiver of the project's own type",
			before: files{"mig/mig.go": "package mig\n\nimport \"example.org/orm\"\n\ntype Engine struct{ orm.Engine }\n\nfunc Migrate(x *Engine) error { return x.Sync(true) }\n"},
			commits: []files{{
				"oauth/sync.go": "package oauth" + touched,
				"mig/mig.go":    "package mig\n\nimport \"example.org/orm\"\n\ntype Engine struct{ orm.Engine }\n\nfunc Migrate(x *Engine) error { return x.Sync(true) }\n" + more,
			}},
		},
		{
			name:    "the caller is a method of a type with the same name",
			before:  files{"mig/mig.go": inOwnSource},
			commits: []files{{"oauth/sync.go": "package oauth" + touched, "mig/mig.go": inOwnSource + more}},
		},
		{
			name: "Java, another method in a file the build did not read",
			before: noGo(files{
				"ldap/Source.java": "package ldap" + javaMethod + "}\n", "oauth/Source.java": "package oauth" + javaMethod + "}\n",
				"mig/Mig.java": javaCaller + "}\n",
			}),
			commits: []files{{"oauth/Source.java": "package oauth" + javaTouched + "}\n", "mig/Mig.java": javaCaller + "\n    void more() {}\n}\n"}},
		},
		{
			name:    "Java, the only method moved to another package",
			before:  noGo(files{"oauth/Source.java": "package oauth" + javaMethod + "}\n", "mig/Mig.java": javaCaller + "}\n"}),
			commits: []files{{"oauth/Source.java": "", "auth/Source.java": "package auth" + javaMethod + "}\n", "mig/Mig.java": javaCaller + "\n    void more() {}\n}\n"}},
		},
		{
			name: "C#, another method in a file the build did not read",
			before: noGo(files{
				"ldap/Source.cs": "namespace Ldap" + csMethod + "    }\n}\n", "oauth/Source.cs": "namespace Oauth" + csMethod + "    }\n}\n",
				"mig/Mig.cs": csCaller + "    }\n}\n",
			}),
			commits: []files{{"oauth/Source.cs": "namespace Oauth" + csTouched + "    }\n}\n", "mig/Mig.cs": csCaller + "\n        void More() { }\n    }\n}\n"}},
		},
		{
			name:    "the only method moved to another package",
			before:  files{"ldap/sync.go": ""},
			commits: []files{{"oauth/sync.go": "", "auth/sync.go": "package auth" + method, "mig/mig.go": caller + more}},
		},
		{
			name:    "the commit removes the other method",
			commits: []files{{"oauth/sync.go": "package oauth" + touched, "ldap/sync.go": "package ldap\n\ntype Source struct{}\n", "mig/mig.go": caller + more}},
		},
		{
			name:   "an earlier layer moved the only method",
			before: files{"ldap/sync.go": ""},
			commits: []files{
				{"oauth/sync.go": "", "auth/sync.go": "package auth" + method},
				{"auth/sync.go": "package auth" + touched, "mig/mig.go": caller + more},
			},
		},
		{
			name:   "an earlier layer brought the other method",
			before: files{"ldap/sync.go": ""},
			commits: []files{
				{"ldap/sync.go": "package ldap" + method},
				{"oauth/sync.go": "package oauth" + touched, "mig/mig.go": caller + more},
			},
		},
		{
			name:    "a function of the name",
			before:  files{"ldap/sync.go": "package ldap\n\nfunc Sync(full bool) error { return nil }\n"},
			commits: []files{{"oauth/sync.go": "package oauth" + touched, "mig/mig.go": caller + more}},
		},
		{
			name:    "a method of the name in another language",
			before:  files{"ldap/sync.go": "", "web/sync.py": "class Source:\n    def Sync(self, full):\n        return full\n"},
			commits: []files{{"oauth/sync.go": "package oauth" + touched, "mig/mig.go": caller + more}},
		},
		{
			name: "the caller imports the package of the method the build read",
			before: files{
				"oauth/open.go": "package oauth\n\nfunc Open() *Source { return nil }\n",
				"mig/mig.go":    "package mig\n\nimport \"example.com/m/oauth\"\n\nfunc Migrate() error {\n\tx := oauth.Open()\n\treturn x.Sync(true)\n}\n",
			},
			commits: []files{{
				"oauth/sync.go": "package oauth" + touched,
				"mig/mig.go":    "package mig\n\nimport \"example.com/m/oauth\"\n\nfunc Migrate() error {\n\tx := oauth.Open()\n\treturn x.Sync(true)\n}\n" + more,
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builderIsolateGit(t)
			dir := builderTempDir(t, "repo")
			builderGit(t, dir, "init", "--initial-branch=main")
			tree := map[string]string{}
			commit := func(change files) string {
				maps.Copy(tree, change)
				maps.DeleteFunc(tree, func(_, content string) bool { return content == "" })
				builderWriteTree(t, dir, tree)
				builderGit(t, dir, "add", "-A")
				builderGit(t, dir, "commit", "-m", "c")
				return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
			}
			maps.Copy(tree, base)
			at := commit(tc.before)
			store := builderOpenStore(t, "base")
			builderIndex(t, store, dir)
			view := graph.Reader(store)
			for _, change := range tc.commits {
				target := commit(change)
				generation, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
					Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph", LayerID: "layer-" + target, CheckoutID: "checkout"},
					Base:     commitLayerBase{Reader: view}, RepoDir: dir, BaseTreeOID: at, TargetTreeOID: target,
					RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("the build read %v", report.IndexedPaths)
				layer, err := graphview.NewGenerationLayer(store.AtGeneration(generation))
				if err != nil {
					t.Fatal(err)
				}
				view, at = graph.NewOverlaidViewWithLayer(view, layer), target
			}
			flat := builderOpenStore(t, "flat")
			builderIndex(t, flat, dir)
			builderSameStrings(t, "edges", builderRenderEdges(view.AllEdges()), builderRenderEdges(flat.AllEdges()))
		})
	}
}
