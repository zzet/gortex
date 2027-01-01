#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=2f693e93d9e1c029a005b849d58dea836cbf195c
pin=d78285e30ac830085dd1188ab01e0b12199bbbec
root="$RUNNER_TEMP/real-generated-configs-qualified-tools"
mkdir -p "$root/raw" "$root/tracked"
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$root/$arm" "$base"; done
git -C "$root/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$root/trial" rev-parse HEAD^{tree})" = 4f1efc84bed016d0e9dac5b82c655337814e2e3d
node --version
case "$PART" in 1) manager=10.20.0;; 2) manager=12.3.4;; *) exit 2;; esac
npm install --prefix "$root/tool" --ignore-scripts --no-audit --no-fund --save-exact "pnpm@$manager"
pnpm="$root/tool/node_modules/.bin/pnpm"
test "$("$pnpm" --version)" = "$manager"
fixture() {
  curl -fsSL --retry 2 "https://codeload.github.com/$1/tar.gz/$2" -o "$root/corpus.tar.gz"
  gzip -dc "$root/corpus.tar.gz" > "$root/corpus.tar"
  test "$(git get-tar-commit-id < "$root/corpus.tar")" = "$2"
  tar -xf "$root/corpus.tar" -C "$root/raw" --strip-components=1
}
case "$PART" in
  1)
    fixture sveltejs/realworld df796708040f5200ec572b28ab7f88ecee5794dd
    tar -xf "$root/corpus.tar" -C "$root/tracked" --strip-components=1
    python3 -I - "$root/raw/pnpm-lock.yaml" <<'PYNORMALIZE'
import re
import sys
from pathlib import Path

file = Path(sys.argv[1])
lines = file.read_text().splitlines(keepends=True)
output = []
record = None
section = None
seen = {}
removed = []


def emit():
    if not record:
        return
    name = (section, record[0].strip())
    body = ''.join(record)
    if name not in seen:
        seen[name] = body.rstrip()
        output.extend(record)
    else:
        if seen[name] != body.rstrip():
            raise SystemExit(f'Conflicting duplicate lock record: {name}')
        removed.append(name)


for line in lines:
    if re.match(r'^\S', line):
        emit()
        record = None
        section = line.strip() if line.strip() in ('packages:', 'snapshots:') else None
        output.append(line)
    elif section and re.match(r'^  \S.*:(?:[ \t]*\{\})?[ \t]*\n?$', line):
        emit()
        record = [line]
    elif record is not None:
        record.append(line)
    else:
        output.append(line)
emit()
if removed:
    print('Cleared only byte-identical duplicate lock records:', removed)
    file.write_text(''.join(output))
PYNORMALIZE
    (cd "$root/raw" && "$pnpm" install --frozen-lockfile --ignore-scripts && "$pnpm" exec svelte-kit sync)
    mkdir -p "$root/generated"; cp "$root/raw/.svelte-kit/tsconfig.json" "$root/generated/"
    export GENERATED_DIR=.svelte-kit REAL_CALLER='src/routes/+page.server.js' REAL_TARGET=src/lib/api.js ;;
  2)
    fixture nuxt/examples 08182d17f8205ad77992783c0eb9c78d7d7863a8
    mkdir "$root/checkout"; tar -xf "$root/corpus.tar" -C "$root/checkout" --strip-components=1
    cp -R "$root/checkout/examples/features/auto-imports/." "$root/tracked/"
    cp "$root/checkout/.gitignore" "$root/tracked/.gitignore"
    (cd "$root/raw" && "$pnpm" install --frozen-lockfile --ignore-scripts && "$pnpm" --filter auto-imports exec nuxi prepare)
    mkdir -p "$root/generated"
    for input in "$root/raw/examples/features/auto-imports/.nuxt"/tsconfig*.json "$root/raw/examples/features/auto-imports/.nuxt/imports.d.ts"; do cp "$input" "$root/generated/"; done
    export GENERATED_DIR=.nuxt REAL_CALLER=app.vue REAL_TARGET=composables/hello ;;
  *) exit 2 ;;
esac
export REAL_FIXTURES="$root"
cat > "$root/real_generated_config_test.go" <<'GO'
package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRealProjectCommittedGeneratedAlias(t *testing.T) {
	builderIsolateGit(t)
	root := os.Getenv("REAL_FIXTURES")
	caller, target := os.Getenv("REAL_CALLER"), os.Getenv("REAL_TARGET")
	dir := builderTempDir(t, "real-app")
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join(root, "tracked"))))
	builderGit(t, dir, "init", "--initial-branch=main")
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "original project")
	base := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	generated := os.Getenv("GENERATED_DIR")
	require.NoError(t, os.CopyFS(filepath.Join(dir, generated), os.DirFS(filepath.Join(root, "generated"))))
	builderGit(t, dir, "check-ignore", generated+"/tsconfig.json")
	builderGit(t, dir, "status", "--porcelain")
	reader := builderOpenStore(t, "live-real-app")
	builderIndex(t, reader, dir)
	show := func(stage string, view graph.Reader) bool {
		var found bool
		for _, edge := range view.AllEdges() {
			if edge != nil && (edge.Kind == graph.EdgeImports || edge.Kind == graph.EdgeCalls) &&
				strings.Split(edge.From, "::")[0] == builderRepoPrefix+"/"+caller && strings.Contains(edge.To, target) {
				found = true
				t.Logf("PHYSICAL LINK %s %s:%d %s %s", stage, edge.From, edge.Line, edge.Kind, edge.To)
			}
		}
		return found
	}
	live := show("live", reader.AtGeneration(0))
	path := filepath.Join(dir, filepath.FromSlash(caller))
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	suffix := "\n// committed-view comparison\n"
	if strings.HasSuffix(caller, ".vue") {
		suffix = "\n<!-- committed-view comparison -->\n"
	}
	require.NoError(t, os.WriteFile(path, append(body, suffix...), 0o644))
	builderGit(t, dir, "add", "--", caller)
	builderGit(t, dir, "commit", "-m", "re-extract real caller")
	tree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	linked := builderTempDir(t, "linked-app")
	builderGit(t, dir, "worktree", "add", "--detach", linked, "HEAD")
	require.NoDirExists(t, filepath.Join(linked, generated))
	for _, view := range []struct{ label, root string }{{"primary", dir}, {"linked", linked}} {
		id, report, err := builderNewBuilder(reader).BuildCommitLayer(context.Background(), CommitLayerRequest{
			Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "fixture", LayerID: view.label, CheckoutID: "fixture"},
			Base: reader, RepoDir: view.root, RootPath: view.root, BaseTreeOID: base, TargetTreeOID: tree,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		require.NoError(t, err)
		t.Logf("REAL ALIAS STATE %s live=%t committed=%t missing=%v", view.label, live, show(view.label, builderComposed(t, reader, id)), report.MissingExtendedConfigs)
	}
}
GO
gofmt -w "$root/real_generated_config_test.go"
for arm in base trial; do
  cd "$root/$arm"
  cp "$root/real_generated_config_test.go" internal/indexer/
  go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealProjectCommittedGeneratedAlias$' -count=1 -v | sed "s/^/$arm /"
done
