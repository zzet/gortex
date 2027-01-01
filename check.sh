#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
pin=9d78e6b814e0e5124a35f1aa375c0c1277c70991
project=49574856aae9455beb6ba9d3b412262f858d50d6
work="$RUNNER_TEMP/root-layer-replay"
export ROOT_LAYER_FIXTURE="$work/typeorm"
mkdir -p "$ROOT_LAYER_FIXTURE"
git fetch -q origin +refs/pull/2742/head:refs/remotes/pr/2742
test "$(git rev-parse refs/remotes/pr/2742)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$work/$arm" "$base"; done
git -C "$work/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$work/trial" rev-parse HEAD^{tree})" = 7d2e5664430abc9b80f9d839b245b84df6adc8f2
curl -fsSL --retry 2 "https://codeload.github.com/typeorm/typeorm/tar.gz/$project" -o "$work/source.tgz"
gzip -dc "$work/source.tgz" > "$work/source.tar"
test "$(git get-tar-commit-id < "$work/source.tar")" = "$project"
tar -xf "$work/source.tar" -C "$ROOT_LAYER_FIXTURE" --strip-components=1
cat > "$work/root_manifest_real_test.go" <<'GO'
//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
    "context"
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

func TestRealTypeORMRootManifestLayer(t *testing.T) {
    root := os.Getenv("ROOT_LAYER_FIXTURE")
    arm := os.Getenv("ROOT_LAYER_ARM")
    if root == "" || (arm != "base" && arm != "trial") {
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
    bumped := maps.Clone(tree)
    bumped["package.json"] = strings.Replace(bumped["package.json"],old,newText,1)
    without := maps.Clone(tree)
    delete(without, "package.json")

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
    headTree := commit(tree)
    store := builderOpenStore(t,"typeorm-base")
    builderIndex(t,store,dir)
    var committed graph.Reader = store.AtGeneration(0)
    mocha := func(rows []string, rangeText string) bool {
        return slices.ContainsFunc(rows,func(row string) bool { return strings.Contains(row,caller) && strings.Contains(row,"depends_on_module") && strings.Contains(row,"mocha@"+rangeText) })
    }
    if !mocha(goModLinks(committed),"^12.0.3") {
        rows:=goModLinks(committed)
        for _, row:=range rows { if strings.Contains(row,caller) { t.Log(row) } }
        t.Fatal("baseline does not have the real mocha import link")
    }
    failures := 0
    check := func(label string, generation int64, report BuildReport, elapsed time.Duration, rangeText string) graph.Reader {
        t.Helper()
        layer,err:=graphview.NewGenerationLayer(store.AtGeneration(generation))
        if err != nil { t.Fatal(err) }
        view:=graph.NewOverlaidViewWithLayer(committed,layer)
        fresh:=builderOpenStore(t,"typeorm-fresh")
        builderIndex(t,fresh,dir)
        observed,expected:=goModLinks(view),goModLinks(fresh)
        // Match the source witness separately, so a failed clean-index setup is not treated as an old layer regression.
        expectedSource := !mocha(expected,"^12.0.3") && !mocha(expected,"^12.0.97")
        observedSource := !mocha(observed,"^12.0.3") && !mocha(observed,"^12.0.97")
        if rangeText != "" {
            expectedSource,observedSource=mocha(expected,rangeText),mocha(observed,rangeText)
        }
        if !expectedSource { t.Fatalf("%s clean reference cannot qualify the mocha source witness",label) }
        equal:=slices.Equal(observed,expected)
        t.Logf("LAYER TYPEORM %s %s wall_ms=%.3f dependents=%d qualified_source=%t all_module_links_equal=%t composed_rows=%d fresh_rows=%d",arm,label,elapsed.Seconds()*1000,len(report.ClosureDependentPaths),observedSource,equal,len(observed),len(expected))
        if !observedSource || !equal { failures++ }
        return view
    }
    advance := func(label string, values map[string]string, rangeText string) {
        t.Helper()
        target:=commit(values)
        identity:=builderDirtyIdentity()
        identity.LayerID="manifest-"+target
        start:=time.Now()
        generation,report,err:=builderNewBuilder(store).BuildCommitLayer(context.Background(),CommitLayerRequest{
            Identity:identity,Base:commitLayerBase{Reader:committed},RepoDir:dir,BaseTreeOID:headTree,TargetTreeOID:target,
            RepoPrefix:builderRepoPrefix,WorkspaceID:builderRepoPrefix,ProjectID:builderRepoPrefix,
        })
        elapsed:=time.Since(start)
        if err!=nil { t.Fatal(err) }
        committed,headTree=check(label,generation,report,elapsed,rangeText),target
    }
    edit:=func(label string, values map[string]string, rangeText string){
        t.Helper()
        builderWriteTree(t,dir,values)
        start:=time.Now()
        generation,report,err:=builderNewBuilder(store).BuildDirtyLayer(context.Background(),DirtyLayerRequest{
            Identity:builderDirtyIdentity(),Base:commitLayerBase{Reader:committed},CheckoutRoot:dir,
            RepoPrefix:builderRepoPrefix,WorkspaceID:builderRepoPrefix,ProjectID:builderRepoPrefix,
        })
        elapsed:=time.Since(start)
        if err!=nil { t.Fatal(err) }
        check(label,generation,report,elapsed,rangeText)
    }
    advance("commit-version",bumped,"^12.0.97")
    advance("commit-remove",without,"")
    edit("dirty-restore",tree,"^12.0.3")
    advance("commit-restore",tree,"^12.0.3")
    edit("dirty-version",bumped,"^12.0.97")
    if arm=="trial" && failures!=0 { t.Fatalf("%d trial layer comparisons differed",failures) }
    if arm=="base" && failures==0 { t.Fatal("baseline reproduced no module relink differences") }
}
GO
case "$PART" in 1) arms=(base trial);; 2) arms=(trial base);; *) exit 2;; esac
for arm in "${arms[@]}"; do
  cd "$work/$arm"
  test ! -e internal/indexer/root_manifest_real_test.go
  cp "$work/root_manifest_real_test.go" internal/indexer/root_manifest_real_test.go
  gofmt -w internal/indexer/root_manifest_real_test.go
  ROOT_LAYER_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealTypeORMRootManifestLayer$' -count=1 -timeout 32m -v
  printf 'RESULT TypeORM physical layer comparison %s\n' "$arm"
done
