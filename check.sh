#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=a3932c91ef162af746d79add4e4d28024e7fd89f
pin=a86150104291283e9cc1b9cb3c4cb463933c213c
project=628c34e0cae200564d191c95d7edea78c88c4b5e
work="$RUNNER_TEMP/root-layer-replay"
export ROOT_LAYER_FIXTURE="$work/fastapi"
mkdir -p "$ROOT_LAYER_FIXTURE"
git fetch -q origin +refs/pull/2742/head:refs/remotes/pr/2742
test "$(git rev-parse refs/remotes/pr/2742)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$work/$arm" "$base"; done
git -C "$work/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$work/trial" rev-parse HEAD^{tree})" = c3e5075a29806fa716836f25646c4b573ff8a838
curl -fsSL --retry 2 "https://codeload.github.com/fastapi/fastapi/tar.gz/$project" -o "$work/source.tgz"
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

func TestRealFastAPIRootManifestLayer(t *testing.T) {
    root := os.Getenv("ROOT_LAYER_FIXTURE")
    arm := os.Getenv("ROOT_LAYER_ARM")
    if root == "" || (arm != "base" && arm != "trial") {
        t.Fatal("pass the pinned source root and comparison arm")
    }
    tree := make(map[string]string)
    files := []string{"pyproject.toml"}
    for _, file := range files {
        data, err := os.ReadFile(filepath.Join(root,file))
        if err != nil { t.Fatal(err) }
        tree[file] = string(data)
    }
    packageRoot := filepath.Join(root, "fastapi")
    if err := filepath.WalkDir(packageRoot, func(file string, entry fs.DirEntry, err error) error {
        if err != nil { return err }
        if entry.IsDir() || !entry.Type().IsRegular() { return nil }
        switch filepath.Ext(file) {
        case ".py":
        default: return nil
        }
        data, err := os.ReadFile(file)
        if err != nil { return err }
        key, err := filepath.Rel(root,file)
        if err != nil { return err }
        tree[filepath.ToSlash(key)] = string(data)
        return nil
    }); err != nil { t.Fatal(err) }
    const caller = "fastapi/applications.py"
    old := `    "starlette>=0.40.0,<0.47.0",`
    newText := `    "starlette>=0.46.0,<0.47.0",`
    if len(tree) < 35 || !strings.Contains(tree[caller], `from starlette.applications import Starlette`) || strings.Count(tree["pyproject.toml"],old)!=1 {
        t.Fatal("real FastAPI fixture is incomplete")
    }
    bumped := maps.Clone(tree)
    bumped["pyproject.toml"] = strings.Replace(bumped["pyproject.toml"],old,newText,1)
    without := maps.Clone(tree)
    without["pyproject.toml"] = strings.Replace(without["pyproject.toml"],old,"",1)

    builderIsolateGit(t)
    dir := builderTempDir(t,"real-fastapi")
    builderGit(t,dir,"init","--initial-branch=main")
    commit := func(values map[string]string) string {
        t.Helper()
        builderWriteTree(t, dir, values)
        builderGit(t,dir,"add","-A")
        builderGit(t,dir,"commit","-q","-m","test fixture")
        return builderGit(t,dir,"rev-parse","HEAD^{tree}")
    }
    headTree := commit(tree)
    store := builderOpenStore(t,"fastapi-base")
    builderIndex(t,store,dir)
    var committed graph.Reader = store.AtGeneration(0)
    starlette := func(rows []string, rangeText string) bool {
        return slices.ContainsFunc(rows,func(row string) bool { return strings.Contains(row,caller) && strings.Contains(row,"depends_on_module") && strings.Contains(row,"starlette@"+rangeText) })
    }
    if !starlette(goModLinks(committed),">=0.40.0,<0.47.0") {
        rows:=goModLinks(committed)
        for _, row:=range rows { if strings.Contains(row,caller) { t.Log(row) } }
        t.Fatal("baseline does not have the real starlette import link")
    }
    failures := 0
    check := func(label string, generation int64, report BuildReport, elapsed time.Duration, rangeText string) graph.Reader {
        t.Helper()
        layer,err:=graphview.NewGenerationLayer(store.AtGeneration(generation))
        if err != nil { t.Fatal(err) }
        view:=graph.NewOverlaidViewWithLayer(committed,layer)
        fresh:=builderOpenStore(t,"fastapi-fresh")
        builderIndex(t,fresh,dir)
        observed,expected:=goModLinks(view),goModLinks(fresh)
        // Match the source witness separately, so a failed clean-index setup is not treated as an old layer regression.
        expectedSource := !starlette(expected,">=0.40.0,<0.47.0") && !starlette(expected,">=0.46.0,<0.47.0")
        observedSource := !starlette(observed,">=0.40.0,<0.47.0") && !starlette(observed,">=0.46.0,<0.47.0")
        if rangeText != "" {
            expectedSource,observedSource=starlette(expected,rangeText),starlette(observed,rangeText)
        }
        if !expectedSource { t.Fatalf("%s clean reference cannot qualify the starlette source witness",label) }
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
    advance("commit-version",bumped,">=0.46.0,<0.47.0")
    advance("commit-remove",without,"")
    edit("dirty-restore",tree,">=0.40.0,<0.47.0")
    advance("commit-restore",tree,">=0.40.0,<0.47.0")
    edit("dirty-version",bumped,">=0.46.0,<0.47.0")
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
  ROOT_LAYER_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealFastAPIRootManifestLayer$' -count=1 -timeout 32m -v
  printf 'RESULT FastAPI physical layer comparison %s\n' "$arm"
done
