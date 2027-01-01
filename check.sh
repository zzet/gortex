#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=a3932c91ef162af746d79add4e4d28024e7fd89f
pin=a86150104291283e9cc1b9cb3c4cb463933c213c
project=49574856aae9455beb6ba9d3b412262f858d50d6
work="$RUNNER_TEMP/root-layer-description-control"
export ROOT_LAYER_FIXTURE="$work/typeorm"
mkdir -p "$ROOT_LAYER_FIXTURE"
git fetch -q origin +refs/pull/2742/head:refs/remotes/pr/2742
test "$(git rev-parse refs/remotes/pr/2742)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$work/$arm" "$base"; done
git -C "$work/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$work/trial" rev-parse HEAD^{tree})" = c3e5075a29806fa716836f25646c4b573ff8a838
curl -fsSL --retry 2 "https://codeload.github.com/typeorm/typeorm/tar.gz/$project" -o "$work/source.tgz"
gzip -dc "$work/source.tgz" > "$work/source.tar"
test "$(git get-tar-commit-id < "$work/source.tar")" = "$project"
tar -xf "$work/source.tar" -C "$ROOT_LAYER_FIXTURE" --strip-components=1
cat > "$work/root_manifest_real_test.go" <<'GO'
//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
    "context"
    "fmt"
    "io/fs"
    "maps"
    "os"
    "path/filepath"
    "slices"
    "strings"
    "testing"
    "time"

    "github.com/zzet/gortex/internal/graph"
    "github.com/zzet/gortex/internal/graphview"
)

func TestRealTypeORMDescriptionControl(t *testing.T) {
    root := os.Getenv("ROOT_LAYER_FIXTURE")
    arm := os.Getenv("ROOT_LAYER_ARM")
    if root == "" || !slices.Contains([]string{"base", "trial", "base-control"},arm) {
        t.Fatal("pass the pinned source root and comparison arm")
    }
    tree := make(map[string]string)
    files := []string{"package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml"}
    for _, file := range files {
        data, err := os.ReadFile(filepath.Join(root,file))
        if err != nil { t.Fatal(err) }
        tree[file] = string(data)
    }
    packageRoot := filepath.Join(root, "packages", "typeorm")
    if err := filepath.WalkDir(packageRoot, func(file string, entry fs.DirEntry, err error) error {
        if err != nil { return err }
        if entry.IsDir() || !entry.Type().IsRegular() { return nil }
        switch filepath.Ext(file) {
        case ".ts", ".tsx", ".mts", ".cts", ".json", ".yaml", ".yml":
        default: return nil
        }
        data, err := os.ReadFile(file)
        if err != nil { return err }
        key, err := filepath.Rel(root,file)
        if err != nil { return err }
        tree[filepath.ToSlash(key)] = string(data)
        return nil
    }); err != nil { t.Fatal(err) }
    const caller = "packages/typeorm/test/utils/xfail.ts"
    old := `"mocha": "^12.0.3"`
    newText := `"mocha": "^12.0.97"`
    if len(tree) < 3000 || !strings.Contains(tree[caller], `from "mocha"`) || strings.Count(tree["package.json"],old)!=1 {
        t.Fatal("real TypeORM fixture is incomplete")
    }
    builderIsolateGit(t)
    dir := builderTempDir(t,"real-typeorm")
    builderGit(t,dir,"init","--initial-branch=main")
    commit := func(values map[string]string) string {
        t.Helper()
        builderWriteTree(t, dir, values)
        builderGit(t,dir,"add","-A")
        builderGit(t,dir,"commit","-q","-m","test fixture")
        return builderGit(t,dir,"rev-parse","HEAD^{tree}")
    }
    commit(tree)
    store := builderOpenStore(t,"typeorm-base")
    builderIndex(t,store,dir)
    committed:=store.AtGeneration(0)
    expected:=goModLinks(committed)
    wantDescription:=`"description": "Workspace root for the TypeORM repository"`
    if strings.Count(tree["package.json"],wantDescription)!=1 { t.Fatal("pinned description baseline absent") }
    dirty:=maps.Clone(tree)
    for i:=0;i<12;i++ {
        dirty["package.json"]=strings.Replace(tree["package.json"],wantDescription,fmt.Sprintf(`"description": "Workspace root for the TypeORM repository, comparison %d"`,i),1)
        builderWriteTree(t,dir,dirty)
        identity:=builderDirtyIdentity()
        identity.LayerID=fmt.Sprintf("description-control-%d",i)
        start:=time.Now()
        generation,report,err:=builderNewBuilder(store).BuildDirtyLayer(context.Background(),DirtyLayerRequest{
            Identity:identity,Base:commitLayerBase{Reader:committed},CheckoutRoot:dir,
            RepoPrefix:builderRepoPrefix,WorkspaceID:builderRepoPrefix,ProjectID:builderRepoPrefix,
        })
        elapsed:=time.Since(start)
        if err!=nil { t.Fatal(err) }
        if len(report.ClosureDependentPaths)!=0 { t.Fatalf("description edit rederived imports: %v",report.ClosureDependentPaths) }
        layer,err:=graphview.NewGenerationLayer(store.AtGeneration(generation))
        if err!=nil { t.Fatal(err) }
        after:=goModLinks(graph.NewOverlaidViewWithLayer(committed,layer))
        if !slices.Equal(after,expected) { t.Fatalf("description edit changed links: rows before %d after %d",len(expected),len(after)) }
        if i>=2 { t.Logf("LAYER DESCRIPTION %s sample=%d wall_ms=%.3f links=%d",arm,i-2,elapsed.Seconds()*1000,len(after)) }
    }
}

GO
case "$PART" in
  1) arms=(base trial);;
  2) arms=(trial base);;
  3) arms=(base base-control);;
  *) exit 2;;
esac
for side in base trial; do
  cd "$work/$side"
  test ! -e internal/indexer/root_manifest_real_test.go
  cp "$work/root_manifest_real_test.go" internal/indexer/root_manifest_real_test.go
  gofmt -w internal/indexer/root_manifest_real_test.go
done
for arm in "${arms[@]}"; do
  case $arm in base*) side=base;; trial) side=trial;; esac
  cd "$work/$side"
  ROOT_LAYER_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealTypeORMDescriptionControl$' -count=1 -timeout 32m -v
  printf 'RESULT TypeORM unrelated description layer comparison %s\n' "$arm"
done
