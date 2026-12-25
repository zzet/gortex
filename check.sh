#!/bin/bash
# A use of a Go field in another file, saved before the field exists, stays open. A later save adds the field. Which rows does the use have then,
# and which in a new index of the same files? Three versions: v0.64.14, the release candidate, and the candidate with the change.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
change=$(git rev-parse HEAD^); [ "$(git rev-parse HEAD^^)" = 4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1 ] || { echo "RESULT BAD the change is not one commit on the base"; exit 1; }
test=$(mktemp)
cat > $test <<'GOFILE'
package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type openUseRepo struct {
	mi    *MultiIndexer
	store *store_sqlite.Store
	root  string
}

func newOpenUseRepo(t *testing.T, files map[string]string) *openUseRepo {
	r := &openUseRepo{root: t.TempDir()}
	for name, content := range files {
		r.write(t, name, content)
	}
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "open.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: r.root, Name: "repo"}})
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	r.store = store
	r.mi = NewMultiIndexer(store, registry, search.NewNull(), cm, zap.NewNop())
	_, err = r.mi.IndexAll()
	require.NoError(t, err)
	r.mi.ResetBatch()
	return r
}

func (r *openUseRepo) write(t *testing.T, name, content string) {
	path := filepath.Join(r.root, name)
	if content == "" {
		require.NoError(t, os.Remove(path))
		return
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// uses are the rows of the functions that use the field.
func (r *openUseRepo) uses() string {
	var out []string
	for _, e := range r.store.AllEdges() {
		if (strings.HasSuffix(e.From, "::Run") || strings.HasSuffix(e.From, "::Set") || strings.HasSuffix(e.From, "::Use")) && strings.HasSuffix(e.To, "Size") {
			out = append(out, fmt.Sprintf("%s %s %s", e.From[strings.Index(e.From, "::")+2:], e.Kind, strings.TrimPrefix(e.To, "repo/pkg/shapes/")))
		}
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func TestOpenUses(t *testing.T) {
	const box, other = "package shapes\n\ntype Box struct{ Size int }\n", "package shapes\n\nfunc helper() int { return 1 }\n"
	files := map[string]string{
		"go.mod":            "module example.test/shapes\n\ngo 1.24\n",
		"pkg/shapes/box.go": box,
		"pkg/shapes/use.go": "package shapes\n\nfunc Use(b *Box) int { return b.Size }\n",
		"app/app.go":        "package app\n\nimport \"example.test/shapes/pkg/shapes\"\n\nfunc Run(b *shapes.Box) int { return b.Size }\n\nfunc Set(b *shapes.Box) { b.Size = 2 }\n",
	}
	with := func(name, content string) map[string]string {
		all := maps.Clone(files)
		all[name] = content
		return all
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		saves []map[string]string
	}{
		{"field added later, nothing else of that name", with("pkg/shapes/box.go", "package shapes\n\ntype Box struct{}\n"), []map[string]string{{"pkg/shapes/box.go": box}}},
		{"type moved, old file first, nothing else of that name", files, []map[string]string{{"pkg/shapes/box.go": other}, {"pkg/shapes/moved.go": box}}},
		{"type moved, old file first, another type of the package has such a field", with("pkg/shapes/crate.go", "package shapes\n\ntype Crate struct{ Size int }\n"),
			[]map[string]string{{"pkg/shapes/box.go": other}, {"pkg/shapes/moved.go": box}}},
		{"type moved, both files at once", files, []map[string]string{{"pkg/shapes/box.go": other, "pkg/shapes/moved.go": box}}},
	} {
		for _, way := range []string{"batch", "watched"} {
			t.Run(c.name+"/"+way, func(t *testing.T) {
				now := maps.Clone(c.files)
				r := newOpenUseRepo(t, now)
				fmt.Printf("ROWS %s | %s | %s | before: %s\n", os.Getenv("VERSION"), c.name, way, r.uses())
				for i, save := range c.saves {
					var paths []string
					for _, name := range slices.Sorted(maps.Keys(save)) {
						now[name] = save[name]
						r.write(t, name, save[name])
						paths = append(paths, filepath.Join(r.root, name))
					}
					if way == "batch" {
						_, err := r.mi.IncrementalReindexRepo("repo", paths)
						require.NoError(t, err)
					} else {
						for _, path := range paths {
							_, err := r.mi.GetIndexer("repo").incrementalPointWatcherPath(r.root, path)
							require.NoError(t, err)
						}
					}
					fmt.Printf("ROWS %s | %s | %s | save %d: %s\n", os.Getenv("VERSION"), c.name, way, i+1, r.uses())
				}
				saved, fresh := r.uses(), newOpenUseRepo(t, now).uses()
				word := "same as"
				if saved != fresh {
					word = "DIFFERENT FROM"
				}
				fmt.Printf("ROWS %s | %s | %s | %s a new index: %s\n", os.Getenv("VERSION"), c.name, way, word, fresh)
			})
		}
	}
}
GOFILE
unformatted=$(gofmt -l $test); [ -z "$unformatted" ] || echo "not formatted"
bad=0
for v in "v0.64.14 9c9e5c224a63a3d6104ede376fc38ddbf76a17e2" "candidate 4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1" "change $change"; do
  set -- $v
  git checkout -q $2 || { echo "RESULT BAD no $1"; exit 1; }
  cp $test internal/indexer/open_use_shared_test.go
  VERSION=$1 go test -count=1 -timeout 20m -run '^TestOpenUses$' -v ./internal/indexer > log.txt 2>&1 || { echo "RESULT BAD $1"; grep -vE '"level":|^=== ' log.txt | tail -30 | cut -c1-300; bad=1; }
  grep '^ROWS' log.txt
  rm -f internal/indexer/open_use_shared_test.go log.txt
done
[ $bad = 0 ] && echo "RESULT ok   three versions compared"
exit $bad
