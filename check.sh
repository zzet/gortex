#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=f61be71d052554861484ff128a841c49ec5aea80
share=f231f8d2ce13eb8cff52d073f3c302fd51a49714
release=618929fb7f33b1ddd976281ada2fe757ac535b0e
schema_tree=08de6d573711256f51c3df4870536cd36ed8c0ba
git fetch -q origin +refs/pull/2645/head:refs/remotes/pr/2645 +refs/pull/2656/head:refs/remotes/pr/2656
test "$(git rev-parse refs/remotes/pr/2645)" = "$share"
test "$(git rev-parse refs/remotes/pr/2656)" = "$release"

compose_schema() {
  local share_result=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$share" || share_result=$?
  test "$share_result" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_views.go
  python3 - <<'PYREFVIEW'
from pathlib import Path
import re

path = Path('internal/indexer/ref_views.go')
source = path.read_text()
conflict = r'^<<<<<<< HEAD\n(.*?)^=======\n(.*?)^>>>>>>> f231f8d2ce13eb8cff52d073f3c302fd51a49714\n'


def resolve_hunk(match):
    current, incoming = match.groups()
    if incoming.startswith('\treturn m.building('):
        return incoming
    if current == '\tgeneratedConfigs *tsalias.GeneratedInputs,\n' and incoming == '\tflight *store_sqlite.RefPayloadFlight,\n':
        return current + incoming
    if incoming.startswith('\t\tfinished.result, finished.err = m.runBuild('):
        return incoming.replace('identity, flight)', 'identity, generatedConfigs, flight)')
    if incoming == '\tidentity := GenerationIdentity{\n':
        return current.replace('\treturn GenerationIdentity{\n', incoming)
    if current == '\t}, generated\n' and 'RefPayloadPrefix' in incoming:
        return incoming.replace('return identity\n', 'return identity, generated\n')
    raise SystemExit(f'Unexpected ref-view conflict: {current[:100]!r} / {incoming[:100]!r}')


source, hits = re.subn(conflict, resolve_hunk, source, flags=re.MULTILINE | re.DOTALL)
assert hits == 6 and '<<<<<<<' not in source, hits
for old, new in (
    ('m.runDetached(ctx, req, view, claimed, base, resolved, identity, flight)',
     'm.runDetached(ctx, req, view, claimed, base, resolved, identity, generatedConfigs, flight)'),
    ('m.runDetached(ctx, req, view, build, base, resolved, identity, flight)',
     'm.runDetached(ctx, req, view, build, base, resolved, identity, nil, flight)'),
):
    assert source.count(old) == 1, old
    source = source.replace(old, new)
path.write_text(source)
PYREFVIEW
  git add internal/indexer/ref_views.go
  git diff --cached --check
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge shared ref payloads with generated config identity'
  local result=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge --no-ff --no-commit "$release" || result=$?
  test "$result" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_view_retention.go
  python3 - <<'PY'
from pathlib import Path
p = Path('internal/indexer/ref_view_retention.go')
s = p.read_text()
chosen = '''\t// RetainInactive protects each selector after its last selection.
\t// Any protected selector keeps the shared generation.
'''
other = '''\t// RetainInactive is how long to keep an inactive selector and its
\t// generation, including selectors that never resolved.
'''
conflict = '<<<<<<< HEAD\n' + chosen + '=======\n' + other + '>>>>>>> 618929fb7f33b1ddd976281ada2fe757ac535b0e\n'
assert s.count(conflict) == 1
p.write_text(s.replace(conflict, chosen))
PY
  git add internal/indexer/ref_view_retention.go
  git diff --cached --check
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge dedicated storage retirement with shared ref retention'
  test "$(git rev-parse HEAD^{tree})" = "$schema_tree"
  git merge-base --is-ancestor "$share" HEAD
  git merge-base --is-ancestor "$release" HEAD
}
root="$RUNNER_TEMP/real-generated-configs-release-replay"
mkdir -p "$root/raw" "$root/tracked"
case "$PART" in
  1|2) release=15; profile=$PART ;;
  3|4) release=16; profile=$((PART-2)) ;;
  *) exit 2 ;;
esac
asset=gortex_linux_amd64.tar.gz
prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
mkdir -p "$root/release"
curl -fsSL --retry 2 "$prefix/$asset" -o "$root/release/$asset"
curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$root/release/checksums.txt"
(cd "$root/release" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
REAL_RELEASE=$(find "$root/release" -type f -name gortex -print -quit)
test -x "$REAL_RELEASE"
export REAL_RELEASE
for arm in base trial; do git worktree add -q --detach "$root/$arm" "$base"; done
(cd "$root/trial" && compose_schema)
node --version
case "$profile" in 1) manager=10.20.0;; 2) manager=12.3.4;; *) exit 2;; esac
npm install --prefix "$root/tool" --ignore-scripts --no-audit --no-fund --save-exact "pnpm@$manager"
pnpm="$root/tool/node_modules/.bin/pnpm"
test "$("$pnpm" --version)" = "$manager"
fixture() {
  curl -fsSL --retry 2 "https://codeload.github.com/$1/tar.gz/$2" -o "$root/corpus.tar.gz"
  gzip -dc "$root/corpus.tar.gz" > "$root/corpus.tar"
  test "$(git get-tar-commit-id < "$root/corpus.tar")" = "$2"
  tar -xf "$root/corpus.tar" -C "$root/raw" --strip-components=1
}
case "$profile" in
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
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	seedGeneratedRelease(t, os.Getenv("REAL_RELEASE"), dir, storePath)
	reader := builderOpenStoreAt(t, storePath)
	defer func() { _ = reader.Close() }()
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

func seedGeneratedRelease(t *testing.T, binary, repo, store string) {
	t.Helper()
	root, err := os.MkdirTemp("", "gcfg-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	socket := filepath.Join(root, "d.sock")
	env := append(os.Environ(), "XDG_DATA_HOME="+root, "XDG_CONFIG_HOME="+root,
		"XDG_CACHE_HOME="+root, "XDG_RUNTIME_DIR="+root, "GORTEX_DAEMON_SOCKET="+socket,
		"GORTEX_DAEMON_PIDFILE="+filepath.Join(root, "d.pid"),
		"GORTEX_DAEMON_LOGFILE="+filepath.Join(root, "daemon.log"), "GORTEX_POTION_DOWNLOAD=0")
	log, err := os.Create(filepath.Join(root, "seed.log"))
	require.NoError(t, err)
	defer log.Close()
	server := exec.Command(binary, "daemon", "start", "--backend-path", store)
	server.Dir = root
	server.Env = env
	server.Stdout, server.Stderr = log, log
	require.NoError(t, server.Start())
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	defer func() {
		if server.ProcessState == nil {
			_ = server.Process.Kill()
		}
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(socket)
		return err == nil
	}, time.Minute, 100*time.Millisecond)
	register := exec.Command(binary, "track", "--loading-wait", "15m", "--wait", "--wait-timeout", "15m", "--name", builderRepoPrefix, repo)
	register.Dir = repo
	register.Env = env
	out, err := register.CombinedOutput()
	require.NoError(t, err, "%s", out)
	stop := exec.Command(binary, "daemon", "stop")
	stop.Dir = root
	stop.Env = env
	out, err = stop.CombinedOutput()
	require.NoError(t, err, "%s", out)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("released daemon did not stop after the store was seeded")
	}
	require.FileExists(t, store)
}

GO
gofmt -w "$root/real_generated_config_test.go"
for arm in base trial; do
  cd "$root/$arm"
  cp "$root/real_generated_config_test.go" internal/indexer/
  REAL_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealProjectCommittedGeneratedAliasLifecycle$' -count=1 -v | sed "s/^/$arm /"
done
