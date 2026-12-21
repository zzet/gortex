package indexer

import (
	"os"
	"path"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// sideInputFiles is a committed checkout whose working-tree edit is read
// beside files it does not parse: the per-directory ignore files the walk
// gate reads at every directory above the edit, the module manifest and the
// lockfiles the per-save module relink reads at the root (the edited Go file
// imports a module, so the relink runs), and files nothing should read. The
// edited script imports an npm package: its resolution reads the npm
// manifests through the build's proof and leaves the proof complete.
var sideInputFiles = map[string]string{
	"go.mod":            "module example.com/fixture\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n",
	"go.sum":            "example.com/dep v1.0.0 h1:AAAA\n",
	".gortexignore":     "# nothing is ignored\n",
	"package.json":      "{\"name\":\"fixture\",\"dependencies\":{\"left-pad\":\"^1.0.0\"}}\n",
	"package-lock.json": "{\"name\":\"fixture\",\"lockfileVersion\":3,\"packages\":{\"node_modules/left-pad\":{\"version\":\"1.3.0\"}}}\n",
	"pkg/a.go":          "package pkg\n\nimport \"example.com/dep/lib\"\n\nfunc A() int { return lib.B() }\n",
	"pkg/b.go":          "package pkg\n\nfunc B() int { return 1 }\n",
	"other/c.go":        "package other\n\nfunc C() {}\n",
	"docs/notes.md":     "notes\n",
	"web/app.js":        "import pad from \"left-pad\";\n\nexport const padded = pad(\"a\", 2);\n",
}

// sideInputEdit and sideInputScriptEdit are the working-tree edits of pkg/a.go
// and web/app.js.
const (
	sideInputEdit       = "package pkg\n\nimport \"example.com/dep/lib\"\n\nfunc A() int { return lib.B() + 1 }\n"
	sideInputScriptEdit = "import pad from \"left-pad\";\n\nexport const padded = pad(\"b\", 3);\n"
)

func sideInputCheckout(t *testing.T, store *store_sqlite.Store) string {
	t.Helper()
	return sideInputCheckoutWith(t, store, nil)
}

// sideInputCheckoutWith is sideInputCheckout with extra files committed
// beside sideInputFiles.
func sideInputCheckoutWith(t *testing.T, store *store_sqlite.Store, extra map[string]string) string {
	t.Helper()
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "checkout")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	for name, body := range sideInputFiles {
		if err := os.MkdirAll(filepath.Join(repoDir, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		builderWriteFile(t, repoDir, name, body)
	}
	for name, body := range extra {
		if err := os.MkdirAll(filepath.Join(repoDir, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		builderWriteFile(t, repoDir, name, body)
	}
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	builderIndex(t, store, repoDir)
	builderWriteFile(t, repoDir, "pkg/a.go", sideInputEdit)
	builderWriteFile(t, repoDir, "web/app.js", sideInputScriptEdit)
	time.Sleep(2 * time.Second / 20) // past gitstate's change-stamp margin
	return repoDir
}

// readSetHolds reports whether the fence's read set holds rel, as a file or
// under a directory it reads whole.
func readSetHolds(set buildReadSet, rel string) bool {
	for _, f := range set.files {
		if f == rel {
			return true
		}
	}
	for _, d := range set.dirs {
		if path.Dir(rel) == d {
			return true
		}
	}
	return false
}

// generationPayload is a generation's own rows: its node ids and its edges as
// from -kind-> to.
func generationPayload(store *store_sqlite.Store, generation int64) map[string]bool {
	view := store.AtGeneration(generation)
	out := map[string]bool{}
	for _, node := range view.AllNodes() {
		out["node "+node.ID] = true
	}
	for _, edge := range view.AllEdges() {
		out["edge "+edge.From+" -"+string(edge.Kind)+"-> "+edge.To] = true
	}
	return out
}

func payloadDiff(want, got map[string]bool) (missing, extra []string) {
	for row := range want {
		if !got[row] {
			missing = append(missing, row)
		}
	}
	for row := range got {
		if !want[row] {
			extra = append(extra, row)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}
