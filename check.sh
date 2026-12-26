#!/bin/bash
# A commit in a linked worktree adds an interface that a type in an unchanged file already satisfies. Does the commit's layer link the two,
# as a new index of the same files does? Small trees, one commit layer each, on main and on v0.64.14.
set -uo pipefail
MAIN=8f412713ff42e1b3e206ffbe2726068fc49665d7
OLD=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2   # v0.64.14
write_test() {
cat > internal/indexer/zz_new_interface_test.go <<'GO'
package indexer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

func TestZZNewInterface(t *testing.T) {
	const (
		disk   = "package store\n\ntype Disk struct{}\n\nfunc (d *Disk) Read(key string) string { return key }\n"
		reader = "\n\ntype Reader interface {\n\tRead(key string) string\n}\n"
		two    = "\n\ntype Reader interface {\n\tRead(key string) string\n\tFlush() error\n}\n"
	)
	type files map[string]string
	for _, tc := range []struct {
		name         string
		base, commit files
	}{
		{"a new interface in another package", files{"store/disk.go": disk}, files{"api/reader.go": "package api" + reader}},
		{"a new interface in the type's own folder", files{"store/disk.go": disk}, files{"store/reader.go": "package store" + reader}},
		{"an existing interface loses the method the type lacks", files{"store/disk.go": disk, "api/reader.go": "package api" + two}, files{"api/reader.go": "package api" + reader}},
		{"a new type for an existing interface", files{"api/reader.go": "package api" + reader}, files{"store/disk.go": disk}},
		{"a new interface in a file that uses the type", files{"store/disk.go": disk}, files{"api/reader.go": "package api\n\nimport \"example.com/m/store\"" + reader + "\nfunc Open() Reader { return &store.Disk{} }\n"}},
		{"a new type whose file names the existing interface", files{"api/reader.go": "package api" + reader}, files{"store/disk.go": "package store\n\nimport \"example.com/m/api\"\n\nvar _ api.Reader = (*Disk)(nil)\n\ntype Disk struct{}\n\nfunc (d *Disk) Read(key string) string { return key }\n"}},
		{"control: the commit also changes the type's file", files{"store/disk.go": disk}, files{"api/reader.go": "package api" + reader, "store/disk.go": disk + "\nfunc more() {}\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builderIsolateGit(t)
			dir := builderTempDir(t, "repo")
			builderGit(t, dir, "init", "--initial-branch=main")
			tree := map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n"}
			commit := func(change files) string {
				maps.Copy(tree, change)
				builderWriteTree(t, dir, tree)
				builderGit(t, dir, "add", "-A")
				builderGit(t, dir, "commit", "-m", "c")
				return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
			}
			before := commit(tc.base)
			store := builderOpenStore(t, "base")
			builderIndex(t, store, dir)
			target := commit(tc.commit)
			generation, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
				Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph", LayerID: "layer-" + target, CheckoutID: "checkout"},
				Base:     commitLayerBase{Reader: store}, RepoDir: dir, BaseTreeOID: before, TargetTreeOID: target,
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			})
			if err != nil {
				t.Fatal(err)
			}
			layer, err := graphview.NewGenerationLayer(store.AtGeneration(generation))
			if err != nil {
				t.Fatal(err)
			}
			fresh := builderOpenStore(t, "fresh")
			builderIndex(t, fresh, dir)
			got, want := builderRenderEdges(graph.NewOverlaidViewWithLayer(store, layer).AllEdges()), builderRenderEdges(fresh.AllEdges())
			implements := func(rows []string) (n int) {
				for _, row := range rows {
					if strings.Contains(row, "Kind:"+string(graph.EdgeImplements)+" ") {
						n++
					}
				}
				return n
			}
			missing := slices.DeleteFunc(slices.Clone(want), func(row string) bool { return slices.Contains(got, row) })
			extra := slices.DeleteFunc(slices.Clone(got), func(row string) bool { return slices.Contains(want, row) })
			fmt.Printf("\nRESULT %s | implements links: worktree %d, new index %d | all links: %d missing, %d extra | files read %v\n", tc.name, implements(got), implements(want), len(missing), len(extra), report.IndexedPaths)
			for _, row := range missing {
				fmt.Printf("  missing %s\n", row)
			}
			for _, row := range extra {
				fmt.Printf("  extra   %s\n", row)
			}
		})
	}
}
GO
}
run() {
  echo; echo "RESULT ==== $1 $(git rev-parse HEAD)"
  write_test
  go vet ./internal/indexer || { echo "RESULT BAD does not compile on $1"; return 1; }
  go test -count=1 -timeout 20m -run 'TestZZNewInterface' -v ./internal/indexer 2>&1 | grep -E '^RESULT|^  (missing|extra) |^ *--- |^(ok|FAIL|panic)|zz_new_interface' | cut -c1-600
  echo "RESULT exit ${PIPESTATUS[0]} on $1"
}
git diff --quiet "$MAIN" HEAD -- '*.go' go.mod go.sum && echo "RESULT the Go files are those of $MAIN" || echo "RESULT BAD this is not $MAIN"
run main
git worktree add -q --detach "$RUNNER_TEMP/old" "$OLD" && cd "$RUNNER_TEMP/old" && run v0.64.14
