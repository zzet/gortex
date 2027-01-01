#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=aaa842e5917cfc3e7f8a523bbedadd29334acc40
git fetch -q origin +refs/pull/3706/head:refs/remotes/pr/3706
test "$(git rev-parse refs/remotes/pr/3706)" = "$pin"
root="$RUNNER_TEMP/qualified-argument"
mkdir -p "$root"
cat > "$root/qualified_argument_comparison_test.go" <<'GOFIXTURE'
package indexer

import (
  "os"
  "path/filepath"
  "strings"
  "testing"

  "github.com/stretchr/testify/require"
  "github.com/stretchr/testify/assert"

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
        assert.Contains(t,[]string{"sink/sink.go::Sink.Put#param:value","unresolved::*.Put"},first)
        assert.Contains(t,[]string{"radio/radio.go::Sink.Put#param:volume","unresolved::*.Put"},second)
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
baseline=5229fe292a31c25e694decf83f4da476fd2c3b33
gofmt -w "$root/qualified_argument_comparison_test.go"
case "$PART" in
  1) arm=base; revision=$baseline ;;
  2) arm=trial; revision=$baseline ;;
  *) exit 2 ;;
esac
git worktree add -q --detach "$root/$arm" "$revision"
cd "$root/$arm"
if [ "$arm" = trial ]; then
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
  test "$(git rev-parse HEAD^{tree})" = bdbc4b1f74db4960ebb570e926c13dc8cc1175bc
fi
cp "$root/qualified_argument_comparison_test.go" internal/indexer/
if [ "$arm" = base ]; then
  git show "$pin:internal/indexer/dataflow_linked_calls_test.go" | sed '/^func TestArgumentFollowsLinkedCall(/,$d' > internal/indexer/dataflow_linked_calls_test.go
  python3 - internal/indexer/dataflow_linked_calls_test.go <<'PYFIX'
from pathlib import Path
import sys
p=Path(sys.argv[1])
text=p.read_text()
begin=text.index("import (")
end=text.index("\n)",begin)+2
p.write_text(text[:begin]+"import (\n  \"strings\"\n  \"github.com/zzet/gortex/internal/graph\"\n)"+text[end:])
PYFIX
  gofmt -w internal/indexer/dataflow_linked_calls_test.go
fi

go test -trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -tags gortex_indexer_sharded,gortex_indexer_shard2 \
  ./internal/indexer -run '^TestSameNamedReceiverTypesInTwoPackages$' -v -count=1 -timeout 25m
