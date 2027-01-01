#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing' GORTEX_GO_TYPES=1
root="$RUNNER_TEMP/large-shared-go-rebuild"
mkdir -p "$root"
base=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
head=bb10d0e59a65b0c0d08627fabb933f09892a6be5
git fetch -q origin +refs/pull/3732/head:refs/remotes/pr/3732
test "$(git rev-parse refs/remotes/pr/3732)" = "$head"
git worktree add -q --detach "$root/base" "$base"
git worktree add -q --detach "$root/trial" "$base"
git -C "$root/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$head"
test "$(git -C "$root/trial" rev-parse HEAD^{tree})" = 86ce69ea57b16e60e6ec6d838ff610e8b692418c
cat > "$root/rebuild_flow_scale_review_test.go" <<'GO'
package main

import (
    "context"
    "fmt"
    "os"
    "path/filepath"
    "runtime"
    "strings"
    "testing"
    "time"

    "github.com/stretchr/testify/require"
    "github.com/zzet/gortex/internal/config"
    "github.com/zzet/gortex/internal/graph"
    "github.com/zzet/gortex/internal/graph/store_sqlite"
    "github.com/zzet/gortex/internal/indexer"
    "github.com/zzet/gortex/internal/parser"
    "github.com/zzet/gortex/internal/parser/languages"
    "go.uber.org/zap"
)

func TestReviewRebuildFiftyThousandGoCalls(t *testing.T) {
    workload, arm := os.Getenv("FLOW_CASE"), os.Getenv("FLOW_ARM")
    require.Contains(t, []string{"plain","argument"},workload)
    require.Contains(t, []string{"base","trial"},arm)
    dir := t.TempDir()
    write := func(path, contents string) {
        t.Helper()
        target:=filepath.Join(dir,path)
        require.NoError(t,os.MkdirAll(filepath.Dir(target),0o755))
        require.NoError(t,os.WriteFile(target,[]byte(contents),0o600))
    }
    write("lib/go.mod","module example.com/flowlib\n\ngo 1.22\n")
    write("lib/library.go","package flowlib\n\nfunc New() int { return 7 }\n")
    write("app/go.mod","module example.com/flowapp\n\ngo 1.22\n\nrequire example.com/flowlib v0.0.0\n")
    write("app/consumer.go","package flowapp\n\nfunc Consume(x int) int { return x }\n")
    call:="\tflowlib.New()\n"
    if workload=="argument" { call="\tConsume(flowlib.New())\n" }
    for i:=range 500 {
        body:=fmt.Sprintf("package flowapp\n\nimport \"example.com/flowlib\"\n\nfunc Use%d() {\n",i)
        write(fmt.Sprintf("app/use_%03d.go",i),body+strings.Repeat(call,100)+"}\n")
    }
    write("config.yaml",fmt.Sprintf("repos:\n  - {path: %q, name: lib, workspace: cli}\n  - {path: %q, name: app, workspace: cli}\n",filepath.Join(dir,"lib"),filepath.Join(dir,"app")))
    storePath:=filepath.Join(dir,"store.sqlite")
    flowCount := func(store graph.Store) (calls, args, values int) {
        for _, edge:=range store.AllEdges() {
            if !strings.HasPrefix(edge.FilePath,"app/use_") { continue }
            if edge.Kind==graph.EdgeCalls && strings.HasPrefix(edge.To,"lib/library.go::New") { calls++ }
            if !strings.HasPrefix(edge.From,"lib/library.go::New") { continue }
            if edge.Kind==graph.EdgeArgOf { args++ }
            if edge.Kind==graph.EdgeValueFlow { values++ }
        }
        return
    }
    withStore:=func(callback func(*indexer.MultiIndexer,graph.Store)) {
        t.Helper()
        g,err:=store_sqlite.Open(storePath)
        require.NoError(t,err)
        defer g.Close()
        cm,err:=config.NewConfigManager(filepath.Join(dir,"config.yaml"))
        require.NoError(t,err)
        reg:=parser.NewRegistry()
        languages.RegisterAll(reg)
        logger:=zap.NewNop()
        idx:=indexer.New(g,reg,config.Default().Index,logger)
        mi:=indexer.NewMultiIndexer(g,reg,idx.Search(),cm,logger)
        state:=&daemonState{graph:g,indexer:idx,multiIndexer:mi,configManager:cm}
        var before,after runtime.MemStats
        runtime.ReadMemStats(&before)
        tick:=time.Now()
        watcher,_:=warmupDaemonState(state,logger,func(){})
        duration:=time.Since(tick)
        if watcher!=nil { defer watcher.Stop() }
        runtime.ReadMemStats(&after)
        c,a,v:=flowCount(g)
        t.Logf("FLOW SCALE %s %s ready_ms=%.3f alloc_bytes=%d calls=%d args=%d value_flows=%d",
            arm,workload,duration.Seconds()*1e3,after.TotalAlloc-before.TotalAlloc,c,a,v)
        require.Equal(t,50000,c)
        if callback!=nil { callback(mi,g) }
    }
    expectedArgs,expectedFlows:=0,0
    withStore(func(_ *indexer.MultiIndexer,g graph.Store){
        _,expectedArgs,expectedFlows=flowCount(g)
        if workload=="argument" { require.Equal(t,50000,expectedArgs) } else { require.Zero(t,expectedArgs+expectedFlows) }
    })
    withStore(func(mi *indexer.MultiIndexer,g graph.Store){
        var before,after runtime.MemStats
        runtime.ReadMemStats(&before)
        tick:=time.Now()
        _,err:=mi.IndexRepoCtx(context.Background(),"lib")
        runtime.ReadMemStats(&after)
        duration:=time.Since(tick)
        require.NoError(t,err)
        c,a,v:=flowCount(g)
        t.Logf("FLOW SCALE %s %s requested_ms=%.3f alloc_bytes=%d calls=%d args=%d value_flows=%d",
            arm,workload,duration.Seconds()*1e3,after.TotalAlloc-before.TotalAlloc,c,a,v)
        require.Equal(t,50000,c)
        if arm=="trial" { require.Equal(t,expectedArgs,a); require.Equal(t,expectedFlows,v) }
    })
}
GO
case "$PART" in
  1) arms=(base trial);;
  2) arms=(trial base);;
  *) exit 2;;
esac
for arm in "${arms[@]}"; do
  cd "$root/$arm"
  test ! -e cmd/gortex/rebuild_flow_scale_review_test.go
  cp "$root/rebuild_flow_scale_review_test.go" cmd/gortex/
  gofmt -w cmd/gortex/rebuild_flow_scale_review_test.go
  go test -trimpath -c -o "$root/$arm.test" ./cmd/gortex
done
for workload in plain argument; do
  for arm in "${arms[@]}"; do
    (cd "$root/$arm/cmd/gortex" && FLOW_ARM="$arm" FLOW_CASE="$workload" /usr/bin/time -v "$root/$arm.test" -test.run '^TestReviewRebuildFiftyThousandGoCalls$' -test.count=1 -test.timeout=22m -test.v)
  done
done
