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
  local status
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$share" || status=$?
  test "$status" = 1 || return 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_views.go || return 1
  test "$(git rev-parse :3:internal/indexer/ref_views.go)" = 25e4487e1470796ef089b08e0e6477b1e6584e82 || return 1
  git checkout --theirs -- internal/indexer/ref_views.go || return 1
  git add internal/indexer/ref_views.go || return 1
  git apply --index --unidiff-zero <<'PATCH_share' || return 1
diff --git a/internal/indexer/ref_views.go b/internal/indexer/ref_views.go
index 25e4487e1..9f317616d 100644
--- a/internal/indexer/ref_views.go
+++ b/internal/indexer/ref_views.go
@@ -22,0 +23 @@ import (
+	"github.com/zzet/gortex/internal/parser/tsalias"
@@ -490 +491 @@ func (m *RefViewManager) EnsureRefView(ctx context.Context, req RefViewRequest)
-	identity := m.identity(ctx, req, viewID, base, resolved.TreeOID)
+	identity, generatedConfigs := m.identityWithGenerated(ctx, req, viewID, base, resolved.TreeOID)
@@ -518 +519 @@ func (m *RefViewManager) EnsureRefView(ctx context.Context, req RefViewRequest)
-	return m.startBuild(ctx, req, view, base, resolved, identity, fingerprint)
+	return m.startBuild(ctx, req, view, base, resolved, identity, generatedConfigs, fingerprint)
@@ -805,0 +807 @@ func (m *RefViewManager) startBuild(
+	generatedConfigs *tsalias.GeneratedInputs,
@@ -843 +845 @@ func (m *RefViewManager) startBuild(
-	return m.runDetached(ctx, req, view, claimed, base, resolved, identity, flight)
+	return m.runDetached(ctx, req, view, claimed, base, resolved, identity, generatedConfigs, flight)
@@ -853 +855 @@ func (m *RefViewManager) followBuild(
-			return m.runDetached(ctx, req, view, build, base, resolved, identity, flight)
+			return m.runDetached(ctx, req, view, build, base, resolved, identity, nil, flight)
@@ -881,0 +884 @@ func (m *RefViewManager) runDetached(
+	generatedConfigs *tsalias.GeneratedInputs,
@@ -977 +980 @@ func (m *RefViewManager) runDetached(
-		finished.result, finished.err = m.runBuild(buildCtx, req, view, build, base, resolved, identity, flight)
+		finished.result, finished.err = m.runBuild(buildCtx, req, view, build, base, resolved, identity, generatedConfigs, flight)
@@ -1121,0 +1125 @@ func (m *RefViewManager) runBuild(
+	generatedConfigs *tsalias.GeneratedInputs,
@@ -1147,9 +1151,10 @@ func (m *RefViewManager) runBuild(
-			Identity:      identity,
-			Base:          baseReader,
-			RepoDir:       req.RepoDir,
-			BaseTreeOID:   base.treeOID,
-			TargetTreeOID: resolved.TreeOID,
-			RootPath:      req.RepoDir,
-			RepoPrefix:    req.RepoPrefix,
-			WorkspaceID:   req.WorkspaceID,
-			ProjectID:     req.ProjectID,
+			Identity:         identity,
+			generatedConfigs: generatedConfigs,
+			Base:             baseReader,
+			RepoDir:          req.RepoDir,
+			BaseTreeOID:      base.treeOID,
+			TargetTreeOID:    resolved.TreeOID,
+			RootPath:         req.RepoDir,
+			RepoPrefix:       req.RepoPrefix,
+			WorkspaceID:      req.WorkspaceID,
+			ProjectID:        req.ProjectID,
@@ -1426,0 +1432,7 @@ func (m *RefViewManager) identity(
+	identity, _ := m.identityWithGenerated(ctx, req, viewID, base, targetTree)
+	return identity
+}
+
+func (m *RefViewManager) identityWithGenerated(
+	ctx context.Context, req RefViewRequest, viewID string, base primaryBase, targetTree string,
+) (GenerationIdentity, *tsalias.GeneratedInputs) {
@@ -1427,0 +1440,13 @@ func (m *RefViewManager) identity(
+	// The memoized digest covers the configuration. The generated configs a
+	// committed tree names are a property of THAT tree, so they widen the
+	// digest here, per tree, the way a checkout's commit layer does. A tree
+	// that names none keeps the memoized digest and is not rebuilt.
+	generated := readGeneratedConfigInputs(ctx, req.RepoDir, targetTree)
+	if generated != nil {
+		if digest := generated.Identity(); digest != "" {
+			_, fingerprint, err := snapshotDedicatedBaseConfig(m.config, req.RepoPrefix, req.WorkspaceID, req.ProjectID)
+			if err == nil {
+				keys.configHash = checkoutConfigHashWithGenerated(fingerprint, m.sectionsFor(req.RepoPrefix), digest)
+			}
+		}
+	}
@@ -1445 +1470 @@ func (m *RefViewManager) identity(
-		return identity
+		return identity, generated
@@ -1452 +1477 @@ func (m *RefViewManager) identity(
-	return identity
+	return identity, generated
PATCH_share
  test "$(git rev-parse :internal/indexer/ref_views.go)" = 9f317616d29a3154460e7f0a3e9de9cc8ff5a87c || return 1
  git diff --cached --check || return 1
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge shared ref payloads with generated config identity' || return 1
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$release" || status=$?
  test "$status" = 1 || return 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_view_retention.go || return 1
  test "$(git rev-parse :3:internal/indexer/ref_view_retention.go)" = c4db8ca9e8dc31f0a812bd06299112c00e868866 || return 1
  git checkout --theirs -- internal/indexer/ref_view_retention.go || return 1
  git add internal/indexer/ref_view_retention.go || return 1
  git apply --index --unidiff-zero <<'PATCH_release' || return 1
diff --git a/internal/indexer/ref_view_retention.go b/internal/indexer/ref_view_retention.go
index c4db8ca9e..714e41088 100644
--- a/internal/indexer/ref_view_retention.go
+++ b/internal/indexer/ref_view_retention.go
@@ -3,0 +4 @@ import (
+	"cmp"
@@ -35,2 +36,2 @@ type RefViewRetention struct {
-	// RetainInactive is how long to keep an inactive selector and its
-	// generation, including selectors that never resolved.
+	// RetainInactive protects each selector after its last selection.
+	// Any protected selector keeps the shared generation.
@@ -86,3 +87 @@ type refViewInventoryEntry struct {
-	refViewID        string
-	routeEpoch       int64
-	lastSelected     int64
+	selectors        []store_sqlite.RefViewPointer // oldest first; the newest protects the payload
@@ -99 +98 @@ type refViewGraphInventory struct {
-// refViewCandidate is one ref-view generation the sweep is deciding about.
+// refViewCandidate offers a guarded selector release or an unpointed payload.
@@ -103,6 +102 @@ type refViewCandidate struct {
-	detachOnly   bool // forget a stale selector, not its child-pinned payload
-	// refViewID is the view still pointing at this generation, empty when
-	// nothing does. The pointer is a reference the guarded retire refuses on,
-	// so evicting the payload means forgetting the view first — which is
-	// exactly what eviction means: the next selection of that selector
-	// resolves it again and rebuilds.
+	detachOnly   bool // a child or another fresh selector protects this payload
@@ -134 +128 @@ func (e refViewInventoryEntry) needsRecovery() bool {
-	return e.refViewID == "" && (e.state == store_sqlite.ViewGenerationReady || e.state == store_sqlite.ViewGenerationSuperseded)
+	return len(e.selectors) == 0 && (e.state == store_sqlite.ViewGenerationReady || e.state == store_sqlite.ViewGenerationSuperseded)
@@ -186 +180 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-	listPointers func(context.Context, []int64) (map[int64]store_sqlite.RefViewPointer, error),
+	listPointers func(context.Context, []int64) ([]store_sqlite.RefViewPointer, error),
@@ -241 +235,13 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-				p := pointers[r.GenerationID]
+				// Both streams descend by generation ID. Keep each selector
+				// snapshot on exactly one physical inventory entry.
+				n := 0
+				for n < len(pointers) && pointers[n].GenerationID == r.GenerationID {
+					n++
+				}
+				selectors := pointers[:n:n]
+				pointers = pointers[n:]
+				if n > 1 {
+					slices.SortFunc(selectors, func(a, b store_sqlite.RefViewPointer) int {
+						return cmp.Or(cmp.Compare(a.LastSelected, b.LastSelected), cmp.Compare(a.RefViewID, b.RefViewID))
+					})
+				}
@@ -245 +251 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-					createdAt: r.CreatedAt, publishedAt: r.PublishedAt, refViewID: p.RefViewID, routeEpoch: p.RouteEpoch, lastSelected: p.LastSelected,
+					createdAt: r.CreatedAt, publishedAt: r.PublishedAt, selectors: selectors,
@@ -280,8 +286,3 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-// dedupRefViewPointers ensures each ref_view_id appears on at most one
-// generation across multi-page pointer lookups. Because ref_view_id is the
-// primary key of ref_views (unique within one page query) and pages run
-// sequentially on SQLite WAL, a duplicate can only occur when a view moved to
-// an older generation between pages (including delete-and-recreate where
-// route_epoch resets to 0). The later page entry is unconditionally the newer
-// observation, so the displaced earlier entry becomes unpointed and the view
-// is not counted as kept twice.
+// A selector may move to an older generation between page reads. Keep the
+// last observation even if a delete/recreate reset its epoch. Only the moved
+// selector leaves its earlier generation; its siblings keep their own recency.
@@ -289,5 +290,14 @@ func dedupRefViewPointers(entries []refViewInventoryEntry) {
-	var seen map[string]int
-	for i := range entries {
-		id := entries[i].refViewID
-		if id == "" {
-			continue
+	seen := map[string]bool{}
+	for i := len(entries) - 1; i >= 0; i-- {
+		selectors := entries[i].selectors
+		n := 0
+		for j := range selectors {
+			id := selectors[j].RefViewID
+			if seen[id] {
+				continue
+			}
+			seen[id] = true
+			if n != j {
+				selectors[n] = selectors[j]
+			}
+			n++
@@ -295,9 +305 @@ func dedupRefViewPointers(entries []refViewInventoryEntry) {
-		if seen == nil {
-			seen = make(map[string]int)
-		}
-		if prevIdx, dup := seen[id]; dup {
-			entries[prevIdx].refViewID = ""
-			entries[prevIdx].routeEpoch = 0
-			entries[prevIdx].lastSelected = 0
-		}
-		seen[id] = i
+		entries[i].selectors = selectors[:n]
@@ -540,4 +542 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-		prev := byID[e.generationID]
-		if prev == nil || e.refViewID != "" && (prev.refViewID == "" || e.lastSelected > prev.lastSelected || e.lastSelected == prev.lastSelected && e.refViewID < prev.refViewID) {
-			byID[e.generationID] = e
-		}
+		byID[e.generationID] = e
@@ -561,2 +560 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-	// Only ancestors need a pin set: each selector's own recency is on
-	// the entry. This avoids separate protected, eligible and survivor maps.
+	// A fresh selector protects its generation and all in-scope ancestors.
@@ -565 +563 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-		if e := byID[id]; e.refViewID != "" && e.lastSelected >= cutoff {
+		if byID[id].hasFreshSelector(cutoff) {
@@ -572 +570 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-		return e.refViewID != "" && e.lastSelected >= cutoff || pinned[e.generationID]
+		return e.hasFreshSelector(cutoff) || pinned[e.generationID]
@@ -615 +613 @@ evict:
-		if !evict(e.candidate(reason)) {
+		if !e.offer(ctx, cutoff, reason, false, evict) {
@@ -636 +634 @@ evict:
-	// Only a surviving child can still pin a stale selector's payload.
+	// A surviving child or a fresh sibling may still pin a stale selector's payload.
@@ -641 +639 @@ evict:
-		if children[id] > 0 && !blocked[id] && e.refViewID != "" && e.lastSelected < cutoff {
+		if !blocked[id] && len(e.selectors) > 0 && e.selectors[0].LastSelected < cutoff {
@@ -652,3 +650 @@ evict:
-		candidate := e.candidate(viewmetrics.EvictedStale)
-		candidate.detachOnly = true
-		evict(candidate)
+		e.offer(ctx, cutoff, viewmetrics.EvictedStale, true, evict)
@@ -659,4 +655,7 @@ evict:
-func (e *refViewInventoryEntry) candidate(reason string) refViewCandidate {
-	return refViewCandidate{
-		generationID: e.generationID, state: e.state, refViewID: e.refViewID,
-		routeEpoch: e.routeEpoch, lastSelected: e.lastSelected, reason: reason,
+// Release stale selectors independently. A refused release (including a
+// concurrent touch) must not prevent another stale alias from detaching.
+// Only the catalog's last-consumer guard can authorize a payload handoff.
+func (e *refViewInventoryEntry) offer(ctx context.Context, cutoff int64, reason string, detachOnly bool, evict func(refViewCandidate) bool) bool {
+	c := refViewCandidate{generationID: e.generationID, state: e.state, reason: reason, detachOnly: detachOnly}
+	if len(e.selectors) == 0 {
+		return evict(c)
@@ -663,0 +663,14 @@ func (e *refViewInventoryEntry) candidate(reason string) refViewCandidate {
+	for _, p := range e.selectors {
+		if p.LastSelected >= cutoff || ctx.Err() != nil {
+			break
+		}
+		c.refViewID, c.routeEpoch, c.lastSelected = p.RefViewID, p.RouteEpoch, p.LastSelected
+		if evict(c) && !detachOnly {
+			return true
+		}
+	}
+	return false
+}
+
+func (e *refViewInventoryEntry) hasFreshSelector(cutoff int64) bool {
+	return len(e.selectors) > 0 && e.selected() >= cutoff
@@ -667,2 +680,2 @@ func (e *refViewInventoryEntry) selected() int64 {
-	if e.refViewID != "" {
-		return e.lastSelected
+	if n := len(e.selectors); n > 0 {
+		return e.selectors[n-1].LastSelected
PATCH_release
  test "$(git rev-parse :internal/indexer/ref_view_retention.go)" = 714e410887654dfd937267b9595408116b37c72b || return 1
  git diff --cached --check || return 1
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge dedicated storage retirement with shared ref retention' || return 1
  test "$(git rev-parse HEAD^{tree})" = 08de6d573711256f51c3df4870536cd36ed8c0ba || return 1
  git merge-base --is-ancestor "$share" HEAD || return 1
  git merge-base --is-ancestor "$release" HEAD || return 1
}
root="$RUNNER_TEMP/real-generated-configs-release-replay"
mkdir -p "$root/raw" "$root/tracked"
case "$PART" in
  1|2) release_number=15; profile=$PART ;;
  3|4) release_number=16; profile=$((PART-2)) ;;
  *) exit 2 ;;
esac
asset=gortex_linux_amd64.tar.gz
prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release_number"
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
