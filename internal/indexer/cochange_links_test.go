//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/cochange"
)

// Reading a file again leaves the links the git history gives it, whichever way
// it is read: they are about its path and not about its content. They go with
// the file.
func TestSaveKeepsTheLinksOfTheGitHistory(t *testing.T) {
	single := func(r *linkRepo, name string) {
		r.files[name] = noted(r.files[name])
		r.write(name)
		require.NoError(r.t, r.mi.GetIndexer("repo").IndexFile(filepath.Join(r.root, name)))
	}
	for name, tc := range map[string]struct {
		read func(r *linkRepo)
		left int
	}{
		"one file": {func(r *linkRepo) { r.save(map[string]string{"box.go": noted(r.files["box.go"])}) }, 4},
		"two linked files": {func(r *linkRepo) {
			r.save(map[string]string{"box.go": noted(r.files["box.go"]), "methods.go": noted(r.files["methods.go"])})
		}, 4},
		"by itself": {func(r *linkRepo) { single(r, "box.go") }, 4},
		"over the size limit": {func(r *linkRepo) {
			r.mi.GetIndexer("repo").config.MaxFileSize = 8
			single(r, "box.go")
			require.Equal(r.t, true, r.store.GetNode("repo/box.go").Meta["skipped_due_to_size"])
		}, 4},
		"go.mod": {func(r *linkRepo) {
			r.save(map[string]string{"go.mod": r.files["go.mod"] + "\nrequire example.test/dep v1.0.0\n"})
		}, 4},
		"file gone": {func(r *linkRepo) { r.save(map[string]string{"methods.go": ""}) }, 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLinkRepo(t, linkFiles(""))
			added, err := cochange.AddEdgesContext(t.Context(), r.store, []cochange.Pair{
				{FileA: "box.go", FileB: "go.mod", Count: 2, Score: 0.5},
				{FileA: "box.go", FileB: "methods.go", Count: 3, Score: 0.7},
			}, "repo")
			require.NoError(t, err)
			require.Equal(t, 4, added)
			links := func() []string {
				return slices.DeleteFunc(r.edges(), func(e string) bool { return !strings.Contains(e, " -co_change-> ") })
			}
			before := links()
			tc.read(r)
			require.Len(t, links(), tc.left)
			require.Subset(t, before, links())
		})
	}
}
