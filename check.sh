#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
before=4b3a074da3a059f0be4c7a6a6d5ced182ac5f378
after=976e0ac2d4fb54ec3d5ca989eb71438149bd52ad
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$after"
mkdir -p "$RUNNER_TEMP/generated-ignore"
cat > "$RUNNER_TEMP/generated-ignore/same_tree_ignore_transitions_test.go" <<'GOFIXTURE'
package indexer

import (
  "os"
  "path/filepath"
  "testing"

  "github.com/stretchr/testify/require"
)

func TestCommittedGeneratedConfigFollowsCurrentGitIgnoreAdmission(t *testing.T) {
  builderIsolateGit(t)
  const input = ".svelte-kit/tsconfig.json"
  cases := []struct {
    label string
    initialIgnore string
    change func(t *testing.T, dir string)
    afterPresent bool
  }{
    {"staged generated file", ".svelte-kit/\n", func(t *testing.T, dir string) {
      builderGit(t, dir, "add", "-f", input)
    }, false},
    {"loses ignored status", ".svelte-kit/\n", func(t *testing.T, dir string) {
      require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), nil, 0o644))
    }, false},
    {"gains ignored status", "", func(t *testing.T, dir string) {
      require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".svelte-kit/\n"), 0o644))
    }, true},
  }
  for _, tt := range cases {
    t.Run(tt.label,func(t *testing.T) {
      dir := builderTempDir(t,"generated-ignore-transition")
      builderGit(t, dir, "init", "--initial-branch=main")
      require.NoError(t, os.WriteFile(filepath.Join(dir,"tsconfig.json"),
        []byte(`{"extends":"./.svelte-kit/tsconfig.json"}`),0o644))
      require.NoError(t, os.WriteFile(filepath.Join(dir,".gitignore"), []byte(tt.initialIgnore),0o644))
      builderGit(t,dir,"add","-A")
      builderGit(t,dir,"commit","-m","original committed config")
      tree := builderGit(t,dir,"rev-parse","HEAD^{tree}")
      require.NoError(t,os.Mkdir(filepath.Join(dir,".svelte-kit"),0o755))
      require.NoError(t,os.WriteFile(filepath.Join(dir,input),[]byte(`{"compilerOptions":{"paths":{"$lib/*":["../src/lib/*"]}}}`),0o644))
      before := generatedConfigIdentity(t.Context(),dir,tree)
      require.Equal(t,tt.initialIgnore!="",before!="")
      tt.change(t,dir)
      require.Equal(t,tree,builderGit(t,dir,"rev-parse","HEAD^{tree}"))
      after := generatedConfigIdentity(t.Context(),dir,tree)
      t.Logf("SAME-TREE CONFIG IDENTITY %q before=%t after=%t want=%t",tt.label,before!="",after!="",tt.afterPresent)
      require.Equal(t,tt.afterPresent,after!="","generated identity must follow current checkout admission")
    })
  }
}
GOFIXTURE
gofmt -w "$RUNNER_TEMP/generated-ignore/same_tree_ignore_transitions_test.go"
for arm in before after; do
  checkout="$RUNNER_TEMP/generated-ignore/$arm"
  if [ "$arm" = before ]; then rev=$before; else rev=$after; fi
  git worktree add -q --detach "$checkout" "$rev"
  cp "$RUNNER_TEMP/generated-ignore/same_tree_ignore_transitions_test.go" "$checkout/internal/indexer/"
  (
    cd "$checkout"
    go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestCommittedGeneratedConfigFollowsCurrentGitIgnoreAdmission$' -v -count=1
  ) | sed "s/^/$arm /"
done
