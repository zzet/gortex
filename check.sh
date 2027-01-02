#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing' GORTEX_GO_TYPES=1
root="$RUNNER_TEMP/real-shared-go-rebuild"
mkdir -p "$root/src"
export FLOW_FIXTURE="$root/src"
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
head=aa93fe4e7bb84bb9240d12136900caa776449b58
git fetch -q origin +refs/pull/3758/head:refs/remotes/pr/3758
test "$(git rev-parse refs/remotes/pr/3758)" = "$head"
git worktree add -q --detach "$root/base" "$base"
git worktree add -q --detach "$root/trial" "$base"
git -C "$root/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$head"
test "$(git -C "$root/trial" rev-parse HEAD^{tree})" = 4fc9446093f780e2e68891184f51a205b390e863
for entry in pflag:0491e5702ad2bb108bc519a5221bcc0f52aa9564 cobra:88b30ab89da2d0d0abb153818746c5a2d30eccec viper:394040caccbdf5821fa6839386a35f0fb1b1ee9e; do
  name=${entry%:*}
  pin=${entry#*:}
  dir="$FLOW_FIXTURE/$name"
  mkdir -p "$dir"
  curl -fsSL --retry 2 "https://codeload.github.com/spf13/$name/tar.gz/$pin" -o "$root/$name.tgz"
  gzip -dc "$root/$name.tgz" > "$root/$name.tar"
  test "$(git get-tar-commit-id < "$root/$name.tar")" = "$pin"
  tar -xf "$root/$name.tar" -C "$dir" --strip-components=1
done
cat > "$root/rebuild_external_flow_review_test.go" <<'GO'
package main

import (
    "context"
    "encoding/json"
    "fmt"
    "io/fs"
    "os"
    "path/filepath"
    "slices"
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

func TestReviewRebuildRealPFlagProducerLinks(t *testing.T) {
    source := os.Getenv("FLOW_FIXTURE")
    arm := os.Getenv("FLOW_ARM")
    require.NotEmpty(t, source)
    require.Contains(t, []string{"base","trial"}, arm)
    dir := t.TempDir()
    require.NoError(t, os.CopyFS(dir, os.DirFS(source)))
    configBody := "repos:\n"
    for _, name := range []string{"pflag", "cobra", "viper"} {
        root := filepath.Join(dir, name)
        moduleFile, err := os.ReadFile(filepath.Join(root,"go.mod"))
        require.NoError(t, err)
        require.Contains(t, string(moduleFile), "github.com/spf13/"+name)
        if name != "pflag" {
            require.Contains(t, string(moduleFile), "github.com/spf13/pflag")
        }
        configBody += fmt.Sprintf("  - {path: %q, name: %s, workspace: cli}\n", root, name)
    }
    configPath := filepath.Join(dir,"config.yaml")
    storePath := filepath.Join(dir,"store.sqlite")
    require.NoError(t, os.WriteFile(configPath, []byte(configBody), 0o600))
    snapshot := func(g graph.Store) []string {
        var rows []string
        for _, edge := range g.AllEdges() {
            consumer := strings.HasPrefix(edge.FilePath,"cobra/") || strings.HasPrefix(edge.FilePath,"viper/")
            flow := (edge.Kind == graph.EdgeArgOf || edge.Kind == graph.EdgeValueFlow) && strings.HasPrefix(edge.From,"pflag/") && consumer
            field := edge.Kind == graph.EdgeValueFlow && edge.FilePath == "cobra/flag_groups.go" && edge.Line == 139 && strings.HasSuffix(edge.To,"#param:groupStatus")
            if !flow && !field { continue }
            meta, err := json.Marshal(edge.Meta)
            require.NoError(t,err)
            rows=append(rows,fmt.Sprintf("%s:%d %s %s => %s %s %s %s", edge.FilePath,edge.Line,edge.Kind,edge.From,edge.To,edge.Origin,edge.ConfidenceLabel,meta))
        }
        for _, edge := range g.GetInEdges("pflag/flag.go::FlagSet.Changed") {
            if edge.Kind == graph.EdgeCalls {
                rows = append(rows,fmt.Sprintf("%s:%d %s %s => %s", edge.FilePath,edge.Line,edge.Kind,edge.From,edge.To))
            }
        }
        t.Logf("FLAGSET METHOD incoming=%d",len(g.GetInEdges("pflag/flag.go::FlagSet.Changed")))
        slices.Sort(rows)
        return rows
    }
    start := func(label string, then func(*indexer.MultiIndexer)) []string {
        t.Helper()
        tick := time.Now()
        store, err := store_sqlite.Open(storePath)
        require.NoError(t,err)
        defer store.Close()
        cm, err := config.NewConfigManager(configPath)
        require.NoError(t,err)
        reg:=parser.NewRegistry()
        languages.RegisterAll(reg)
        logger:=zap.NewNop()
        idx:=indexer.New(store,reg,config.Default().Index,logger)
        mi:=indexer.NewMultiIndexer(store,reg,idx.Search(),cm,logger)
        st:=&daemonState{graph:store,indexer:idx,multiIndexer:mi,configManager:cm}
        watcher,_:=warmupDaemonState(st,logger,func(){})
        if watcher!=nil { defer watcher.Stop() }
        t.Logf("FLOW REBUILD %s %s ready=%v", arm,label,time.Since(tick))
        if then!=nil { then(mi) }
        return snapshot(store)
    }
    base := start("cold",nil)
    require.GreaterOrEqual(t,len(base),10,"real fixture needs proven pflag data flow")
    require.True(t,slices.ContainsFunc(base,func(row string) bool { return strings.Contains(row," arg_of ") }))
    require.True(t,slices.ContainsFunc(base,func(row string) bool { return strings.Contains(row," value_flow ") }))
    check := func(label string, actual []string) {
        t.Helper()
        var missing, extra []string
        for _, row := range base { if _, ok := slices.BinarySearch(actual,row); !ok { missing=append(missing,row) } }
        for _, row := range actual { if _, ok := slices.BinarySearch(base,row); !ok { extra=append(extra,row) } }
        t.Logf("FLOW PARITY %s %s cold=%d actual=%d missing=%d %v extra=%d %v",arm,label,len(base),len(actual),
            len(missing),missing[:min(8,len(missing))],len(extra),extra[:min(8,len(extra))])
        if arm=="trial" { require.Equal(t, base, actual) }
    }
    check("warm control",start("warm control",nil))
    at:=time.Now().Add(time.Minute)
    err:=filepath.WalkDir(filepath.Join(dir,"pflag"),func(path string, entry fs.DirEntry, err error) error {
        if err!=nil || !entry.Type().IsRegular() { return err }
        return os.Chtimes(path,at,at)
    })
    require.NoError(t,err)
    check("changed-mtime startup",start("changed-mtime startup",nil))
    requested:=start("requested rebuild",func(mi *indexer.MultiIndexer){
        tick:=time.Now()
        _,err:=mi.IndexRepoCtx(context.Background(),"pflag")
        require.NoError(t,err)
        t.Logf("FLOW REBUILD %s requested=%v",arm,time.Since(tick))
    })
    check("requested rebuild",requested)
    check("reopened",start("reopened",nil))
    tracked:=start("untrack-track",func(mi *indexer.MultiIndexer){
        mi.UntrackRepo("pflag")
        _,err:=mi.TrackRepoCtx(context.Background(),config.RepoEntry{
            Path:filepath.Join(dir,"pflag"),Name:"pflag",Workspace:"cli",
        })
        require.NoError(t,err)
    })
    check("untrack-track",tracked)
    require.NoError(t, os.WriteFile(configPath, []byte(configBody), 0o600))
    check("reopened after untrack-track",start("reopened after untrack-track",nil))
    isFalseMethod := func(row string) bool { return strings.HasPrefix(row,"cobra/flag_groups.go:139 value_flow pflag/flag.go::FlagSet.Changed =>") }
    isField := func(row string) bool { return strings.HasPrefix(row,"cobra/flag_groups.go:139 value_flow ") && !isFalseMethod(row) }
    isCall := func(row string) bool { return strings.Contains(row," calls ") && strings.HasSuffix(row," => pflag/flag.go::FlagSet.Changed") }
    require.True(t,slices.ContainsFunc(base,isField),"cold index must contain the field value source")
    require.True(t,slices.ContainsFunc(base,isCall),"cold index must contain at least one genuine method call")
    require.False(t,slices.ContainsFunc(base,isFalseMethod),"cold control must not have the erroneous method source")
    require.Equal(t,arm=="base",slices.ContainsFunc(tracked,isFalseMethod),"the base must reproduce the real bug and the trial must eliminate it")
    require.True(t,slices.ContainsFunc(tracked,isCall),"re-tracking must preserve genuine method calls")
    if arm=="trial" { require.True(t,slices.ContainsFunc(tracked,isField),"re-tracking must preserve the field value's cold source") }
    t.Logf("RESULT real Cobra field source and genuine pflag calls arm=%s",arm)
}
GO
case "$PART" in
  1) arms=(base trial);;
  2) arms=(trial base);;
  *) exit 2;;
esac
for arm in "${arms[@]}"; do
  cd "$root/$arm"
  test ! -e cmd/gortex/rebuild_external_flow_review_test.go
  gofmt -w "$root/rebuild_external_flow_review_test.go"
  printf '{"Replace":{"%s/cmd/gortex/rebuild_external_flow_review_test.go":"%s/rebuild_external_flow_review_test.go"}}\n' "$PWD" "$root" > "$root/probe.json"
  FLOW_ARM="$arm" go test -trimpath -overlay "$root/probe.json" ./cmd/gortex -run '^TestReviewRebuildRealPFlagProducerLinks$' -count=1 -timeout 35m -v
done
