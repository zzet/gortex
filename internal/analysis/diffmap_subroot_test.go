package analysis

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestMapGitDiffTrackedSubdirectory(t *testing.T) {
	for _, scope := range []string{"unstaged", "staged", "all", "compare"} {
		t.Run(scope, func(t *testing.T) {
			dir := newTestRepo(t)
			root := filepath.Join(dir, "scripts")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			run := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			write("scripts/foo.go", "package foo\nfunc Foo() int {\n return 1\n}\n")
			write("notes.md", "before\n")
			run("add", ".")
			run("commit", "-m", "base subdirectory")
			write("scripts/foo.go", "package foo\nfunc Foo() int {\n return 2\n}\n")
			write("notes.md", "after\n")
			if scope == "staged" || scope == "compare" {
				run("add", ".")
			}
			if scope == "compare" {
				run("commit", "-m", "changes")
			}

			g := graph.New()
			g.AddNode(&graph.Node{ID: "workspace-scripts/foo.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: "workspace-scripts/foo.go", StartLine: 2, EndLine: 4})
			base := "HEAD~1"
			for _, withLines := range []bool{false, true} {
				var result *DiffResult
				var lines map[string][]HunkLine
				var err error
				if withLines {
					result, lines, err = MapGitDiffWithLines(g, root, "workspace-scripts", scope, base)
				} else {
					result, err = MapGitDiff(g, root, "workspace-scripts", scope, base)
				}
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(result.ChangedFiles, []string{"foo.go"}) {
					t.Errorf("withLines=%v: changed files = %v, want [foo.go]", withLines, result.ChangedFiles)
				}
				if len(result.ChangedSymbols) != 1 || result.ChangedSymbols[0].ID != "workspace-scripts/foo.go::Foo" {
					t.Errorf("withLines=%v: changed symbols = %v", withLines, result.ChangedSymbols)
				}
				if withLines && len(lines["foo.go"]) == 0 {
					t.Errorf("new-side lines = %v, want foo.go", lines)
				}
			}
		})
	}
}
