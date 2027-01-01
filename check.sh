#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=91bc213f63a8f1f9539f5f113900d541d854aef6
root="$RUNNER_TEMP/real-generated-configs-qualified-tools"
mkdir -p "$root/raw" "$root/tracked"
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$root/$arm" "$base"; done
git -C "$root/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$root/trial" rev-parse HEAD^{tree})" = 613d2fc69590802709bbfaa67f54116b82643ed5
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
    export GENERATED_DIR=.nuxt REAL_CALLER=composables/useValidationGreeting.ts REAL_TARGET=composables/hello
    printf '%s\n' 'export function useValidationGreeting() { return sayHello("Aliased greeting") }' > "$root/tracked/$REAL_CALLER" ;;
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
	"github.com/zzet/gortex/internal/indexer/source"
)

func TestRealProjectCommittedGeneratedAliasLifecycle(t *testing.T) {
	builderIsolateGit(t)
	fixtures := os.Getenv("REAL_FIXTURES")
	caller := os.Getenv("REAL_CALLER")
	wantTarget := os.Getenv("REAL_TARGET")
	generated := os.Getenv("GENERATED_DIR")
	trial := os.Getenv("REAL_ARM") == "trial"

	dir := builderTempDir(t, "real-generated-app")
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join(fixtures, "tracked"))))
	builderGit(t, dir, "init", "--initial-branch=main")
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "original project")
	base := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	generatedPath := filepath.Join(dir, generated)
	require.NoError(t, os.CopyFS(generatedPath, os.DirFS(filepath.Join(fixtures, "generated"))))
	builderGit(t, dir, "check-ignore", generated+"/tsconfig.json")
	physicalLink := func(stage string, view graph.Reader) bool {
		found := false
		for _, edge := range view.AllEdges() {
			if edge != nil && (edge.Kind == graph.EdgeImports || edge.Kind == graph.EdgeCalls) &&
				strings.Split(edge.From, "::")[0] == builderRepoPrefix+"/"+caller && strings.Contains(edge.To, wantTarget) {
				found = true
				t.Logf("PHYSICAL ALIAS %s %s:%d %s %s", stage, edge.From, edge.Line, edge.Kind, edge.To)
			}
		}
		return found
	}
	storePath := filepath.Join(t.TempDir(), "persisted.sqlite")
	reader := builderOpenStoreAt(t, storePath)
	defer func() { _ = reader.Close() }()
	builderIndex(t, reader, dir)
	fresh := physicalLink("fresh-live", reader.AtGeneration(0))
	t.Logf("FRESH ALIAS %t", fresh)
	if trial && generated == ".svelte-kit" {
		require.True(t, fresh)
	}
	path := filepath.Join(dir, filepath.FromSlash(caller))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(content, []byte("\n// receipt after ordinary source edit\n")...), 0o644))
	builderGit(t, dir, "add", "--", caller)
	builderGit(t, dir, "commit", "-m", "save actual importer")
	tree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	linked := builderTempDir(t, "linked-generated-app")
	builderGit(t, dir, "worktree", "add", "--detach", linked, "HEAD")
	require.NoDirExists(t, filepath.Join(linked, generated))
	snapshot := func(stage string, present bool) {
		t.Helper()
		for _, view := range []struct{ label, root string }{{"primary", dir}, {"linked", linked}} {
			label := stage + "-" + view.label
			id, report, err := builderNewBuilder(reader).BuildCommitLayer(context.Background(), CommitLayerRequest{
				Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "fixture", LayerID: label, CheckoutID: "fixture"},
				Base: reader, RepoDir: view.root, RootPath: view.root, BaseTreeOID: base, TargetTreeOID: tree,
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			})
			require.NoError(t, err)
			linked := physicalLink(label, builderComposed(t, reader, id))
			t.Logf("LIFECYCLE ALIAS stage=%s configPresent=%t link=%t missing=%v", label, present, linked, report.MissingExtendedConfigs)
			if generated == ".svelte-kit" {
				if trial {
					require.Equal(t, present, linked, label)
				}
			} else {
				fileSource, err := source.NewGitTreeSource(t.Context(), view.root, tree)
				require.NoError(t, err)
				inputs := resolutionInputsForTree(sourceManifestTree{rootPath: view.root, src: fileSource})
				binding := inputs.nuxt.Resolve(caller, "sayHello")
				require.NoError(t, fileSource.Close())
				t.Logf("LIFECYCLE NUXT stage=%s configPresent=%t file=%s", label, present, binding.File)
				if trial {
					require.Equal(t, present, binding.File == wantTarget, label)
				}
			}
			if trial && present {
				require.Empty(t, report.MissingExtendedConfigs, label)
			}
		}
	}
	snapshot("saved", true)
	backup := filepath.Join(filepath.Dir(dir), "parked-generated")
	require.NoError(t, os.Rename(generatedPath, backup))
	require.NoDirExists(t, generatedPath)
	snapshot("deleted", false)
	require.NoError(t, os.Rename(backup, generatedPath))
	require.DirExists(t, generatedPath)
	snapshot("restored", true)
	require.NoError(t, reader.Close())
	reader = builderOpenStoreAt(t, storePath)
	snapshot("restarted", true)
}
GO
gofmt -w "$root/real_generated_config_test.go"
for arm in base trial; do
  cd "$root/$arm"
  cp "$root/real_generated_config_test.go" internal/indexer/
  REAL_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealProjectCommittedGeneratedAliasLifecycle$' -count=1 -v | sed "s/^/$arm /"
done
