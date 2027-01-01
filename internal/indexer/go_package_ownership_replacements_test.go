//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"runtime"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/resolver"
)

func TestGoPackageOwnershipFollowsReplacementsAndWorkspace(t *testing.T) {
	const (
		unknown   = resolver.GoPackageOwnershipUnknown
		exact     = resolver.GoPackageOwnershipExact
		different = resolver.GoPackageOwnershipDifferent
		workspace = "go 1.23\nuse (\n ./app\n ./lib\n)\n"
	)
	// Go reads a directory with backslashes on Windows only. Elsewhere the
	// go.mod doesn't parse, so nothing certifies its module.
	backslashes := unknown
	if runtime.GOOS == "windows" {
		backslashes = exact
	}
	for _, tc := range []struct {
		name, importerExtra, candidateExtra, workspace string
		// The verdict on lib/pkg for an import of example.test/imported/pkg and
		// of example.test/local/pkg, the path lib's own go.mod gives it.
		imported, canonical resolver.GoPackageOwnershipResult
	}{
		{"ordinary_nested_modules", "", "", "", different, exact},
		{"importer_local_replace", "replace example.test/imported => ../lib\n", "", "", exact, exact},
		{"importer_replace_by_another_module", "replace example.test/local => example.test/fork v1.0.0\n", "", "", different, different},
		{"importer_replace_outside_repository", "replace example.test/local => ../../lib\n", "", "", different, different},
		{"importer_replace_by_a_version", "replace example.test/local => example.test/local v1.2.0\n", "", "", different, exact},
		{"importer_absolute_replace", "replace example.test/local => /srv/lib\n", "", "", different, exact},
		{"longer_module_path_wins_over_replace", "replace example.test => example.test/fork v1.0.0\n", "", "", different, exact},
		{"candidate_replace", "", "replace example.test/dep => ../other\n", "", different, exact},
		{"parent_workspace_replace", "", "", workspace + "replace example.test/imported => ./lib\n", exact, exact},
		{"parent_workspace_without_replace", "", "", workspace, different, exact},
		{"workspace_module_replace", "", "replace example.test/imported => ../lib\n", workspace, exact, exact},
		{"workspace_module_is_never_replaced", "replace example.test/local => example.test/fork v1.0.0\n", "", workspace, different, exact},
		{"workspace_version_overrides_module_replace", "replace example.test/imported => ../lib\n", "", workspace + "replace example.test/imported => example.test/imported v1.2.0\n", different, exact},
		{"version_keeps_a_module_out_of_a_shorter_replace", "replace (\n example.test => ../other\n example.test/local => example.test/local v1.2.0\n)\n", "", "", different, exact},
		{"replace_of_one_version_counts_for_all", "require example.test/imported v1.3.0\nreplace example.test/imported v1.2.3 => ../lib\n", "", "", exact, exact},
		{"replace_with_backslashes", "replace example.test/imported => ..\\lib\n", "", "", backslashes, backslashes},
		{"workspace_of_other_modules", "", "", "go 1.23\nuse ./lib\nreplace example.test/imported => ./lib\n", different, exact},
		{"workspace_with_a_module_outside_repository", "", "", "go 1.23\nuse (\n ./app\n ../outside\n)\n", different, exact},
		{"workspace_with_a_missing_module", "", "", "go 1.23\nuse (\n ./app\n ./missing\n)\n", unknown, unknown},
		{"invalid_parent_workspace", "", "", "invalid workspace authority\n", unknown, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builderIsolateGit(t)
			root := builderTempDir(t, "go-ownership-replace")
			builderGit(t, root, "init", "--initial-branch=main")
			files := map[string]string{
				"app/go.mod":   "module example.test/app\n\ngo 1.23\n" + tc.importerExtra,
				"app/main.go":  "package app\nfunc Call() {}\n",
				"lib/go.mod":   "module example.test/local\n\ngo 1.23\n" + tc.candidateExtra,
				"lib/pkg/a.go": "package pkg\nfunc Use() {}\n",
			}
			if tc.workspace != "" {
				files["go.work"] = tc.workspace
			}
			builderWriteTree(t, root, files)
			builderGit(t, root, "add", "-A")
			builderGit(t, root, "commit", "-m", "module authority boundary")
			tree := builderGit(t, root, "rev-parse", "HEAD^{tree}")
			target, err := source.NewGitTreeSource(t.Context(), root, tree)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = target.Close() })
			var nodes []*graph.Node
			for _, file := range []string{"app/main.go", "lib/pkg/a.go"} {
				nodes = append(nodes, &graph.Node{ID: builderRepoPrefix + "/" + file, Kind: graph.KindFile, FilePath: builderRepoPrefix + "/" + file, RepoPrefix: builderRepoPrefix, Language: "go"})
			}
			seq := func(yield func(*graph.Node) bool) {
				for _, node := range nodes {
					if !yield(node) {
						return
					}
				}
			}
			lookup, err := buildGoPackageOwnership(t.Context(), target, builderRepoPrefix, seq)
			if err != nil || lookup == nil {
				t.Fatalf("prepare: lookup=%v err=%v", lookup != nil, err)
			}
			query := resolver.GoImportCandidate{
				ImportPath: "example.test/imported/pkg", ImporterRepoPrefix: builderRepoPrefix, ImporterFilePath: nodes[0].FilePath,
				CandidateRepoPrefix: builderRepoPrefix, CandidateID: nodes[1].ID, CandidateFilePath: nodes[1].FilePath,
			}
			if got := lookup(query); got != tc.imported {
				t.Fatalf("imported path under authority=%v want=%v", got, tc.imported)
			}
			query.ImportPath = "example.test/local/pkg"
			if got := lookup(query); got != tc.canonical {
				t.Fatalf("canonical spelling under authority=%v want=%v", got, tc.canonical)
			}
		})
	}
}
