#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=e30720b58e08f76efa44a5f37cd14f537b9eeab8
git fetch -q origin +refs/pull/3706/head:refs/remotes/pr/3706
test "$(git rev-parse refs/remotes/pr/3706)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
cat > internal/indexer/qualified_argument_comparison_test.go <<'GOFIXTURE'
package indexer

import (
  "os"
  "path/filepath"
  "strings"
  "testing"

  "github.com/stretchr/testify/require"

  "github.com/zzet/gortex/internal/graph"
)

func TestSameNamedReceiverTypesInTwoPackages(t *testing.T) {
  t.Setenv("GORTEX_ENRICH_MIN_NODES","0")
  builderIsolateGit(t)
  fixture := linkedCallsTree()
  fixture["radio/radio.go"] = "package radio\n type Sink struct{}\n func (*Sink) Put(volume int) {}\n"
  code := strings.Replace(fixture["use.go"],"import (","import (\n \"example.com/p/radio\"",1) + `
func Qualified(x *sink.Sink, y *radio.Sink, first, second int) {
    x.Put(first); y.Put(second)
}
`
  fixture["use.go"] = code
  for backend, open := range map[string]func(*testing.T)graph.Store{
    "memory":func(*testing.T)graph.Store{return graph.New()},
    "sqlite":func(t *testing.T)graph.Store{return builderOpenStore(t,"qualified-receivers")},
  } {
    t.Run(backend,func(t *testing.T){
      repo := builderTempDir(t,"qualified-receivers")
      builderGit(t,repo,"init","--initial-branch=main")
      builderWriteTree(t,repo,fixture)
      graphStore := open(t)
      idx := newGoDeletionTestIndexer(t,graphStore)
      _, err := idx.Index(repo)
      require.NoError(t,err)
      verify := func(state string) {
        t.Helper()
        got := argumentTargets(graphStore)
        first, second := got["Qualified#param:first"],got["Qualified#param:second"]
        t.Logf("PHYSICAL QUALIFIED %s first=%s second=%s",state,first,second)
        require.Contains(t,[]string{"sink/sink.go::Sink.Put#param:value","unresolved::*.Put"},first)
        require.Contains(t,[]string{"radio/radio.go::Sink.Put#param:volume","unresolved::*.Put"},second)
      }
      verify("fresh")
      require.NoError(t,os.WriteFile(filepath.Join(repo,"use.go"),[]byte(code+"\n// plain saved comment\n"),0o644))
      _,err=idx.IncrementalReindexPaths(repo,[]string{"use.go"})
      require.NoError(t,err)
      verify("saved")
    })
  }
}
GOFIXTURE
gofmt -w internal/indexer/qualified_argument_comparison_test.go
go test -trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -tags gortex_indexer_sharded,gortex_indexer_shard2 \
  ./internal/indexer -run '^TestSameNamedReceiverTypesInTwoPackages$' -v -count=1 -timeout 25m
