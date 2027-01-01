#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/link-replay"
mkdir -p "$LINK_RUN/base" "$LINK_RUN/trial" "$LINK_RUN/bin"
base=c2ebfc6d4662286a1f40025b2338bd94e9eeb9ea
pr=3418
head=2dd6a449d539b3f8c93c0a90600fd9cc7e79a937
printf 'Comparison of main %s with PR %s head %s\n' "$base" "$pr" "$head"
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
test "$(git rev-parse "refs/remotes/pr/$pr")" = "$head"
git worktree add -q --detach "$LINK_RUN/base" "$base"
git worktree add -q --detach "$LINK_RUN/trial" "$base"
cat > "$LINK_RUN/schema.sh" <<'SHSCHEMA'
#!/bin/bash
set -euo pipefail
base=c2ebfc6d4662286a1f40025b2338bd94e9eeb9ea
share=f231f8d2ce13eb8cff52d073f3c302fd51a49714
release=618929fb7f33b1ddd976281ada2fe757ac535b0e
schema_tree=17be027d9028b80e6f24519abb8421d190929b5d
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
  test "$(git rev-parse HEAD^{tree})" = 17be027d9028b80e6f24519abb8421d190929b5d || return 1
  git merge-base --is-ancestor "$share" HEAD || return 1
  git merge-base --is-ancestor "$release" HEAD || return 1
}

test "$(git rev-parse HEAD)" = "$base"
compose_schema

SHSCHEMA
for side in base trial; do
  (cd "$LINK_RUN/$side" && bash "$LINK_RUN/schema.sh")
done
ref_pin=c72a0a40c324224660e09672f9520df9c764514d
git fetch -q origin +refs/pull/3715/head:refs/remotes/pr/3715
test "$(git rev-parse refs/remotes/pr/3715)" = "$ref_pin"
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$ref_pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 979d16e8d85305a6c01c32c8942f3d0ffdd1ebcc
(
  cd "$LINK_RUN/trial"
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$head" || status=$?
  test "$status" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/resolver/resolver.go
  python3 -I - <<'PYRESOLVE'
from pathlib import Path
import subprocess

path = Path('internal/resolver/resolver.go')
merged = path.read_text()
assert merged.count('<<<<<<< HEAD') == merged.count('=======\n') == 1
ours = subprocess.check_output(['git', 'show', f':2:{path}'], text=True)
theirs = subprocess.check_output(['git', 'show', f':3:{path}'], text=True)


def bounds(source):
    start = source.index('func (r *Resolver) resolveIncomingStubEdgesLocked(')
    return start, source.index('\n}\n', start) + len('\n}\n')


i, j = bounds(merged)
a, b = bounds(ours)
c, d = bounds(theirs)
function = ours[a:b]
previous = theirs[c:d]
guard_start = previous.index('\t\t\t// The outgoing leg of this pass')
guard_end = previous.index('\t\t\toldKind := edge.Kind', guard_start)
carry_over_guard = previous[guard_start:guard_end]
anchor = '\tvar arguments []argument\n\tfor _, key := range stubKeys {'
assert function.count(anchor) == 1
function = function.replace(anchor, '\tvar arguments []argument\n\tchangedKeys := r.carryOverChangedKeys()\n\tfor _, key := range stubKeys {')
old = '''			switch {
			case edge == nil || !graph.IsUnresolvedTarget(edge.To):
			case isMethodArgument(edge):
				arguments = append(arguments, argument{key, edge})
			default:
				attempt(key, edge, nil)
			}'''
new = '''			if edge == nil || !graph.IsUnresolvedTarget(edge.To) {
				continue
			}
''' + carry_over_guard + '''			if isMethodArgument(edge) {
				arguments = append(arguments, argument{key, edge})
				continue
			}
			attempt(key, edge, nil)'''
assert function.count(old) == 1
path.write_text(merged[:i] + function.replace(old, new) + merged[j:])
PYRESOLVE
  git add internal/resolver/resolver.go
  test "$(git write-tree)" = 262b14a293b21829a0bb9952976f188b6a6633fc
  python3 -I - <<'PYVERSION'
from pathlib import Path

for name, old, new in (
    ('internal/resolver/version.go', 'const ResolutionSemanticsVersion = 58', '// Recover Python callers when a re-export changes.\nconst ResolutionSemanticsVersion = 59'),
    ('internal/resolver/version_test.go', 'resolver-58:adcf08fba8367f11cf2778bb2af3e1dc', 'resolver-59:1f341ebffca9931e0ce4eeb4c118f22b'),
):
    p = Path(name)
    text = p.read_text()
    assert text.count(old) == 1
    p.write_text(text.replace(old, new, 1))
PYVERSION
  gofmt -w internal/resolver/version.go internal/resolver/version_test.go
  git diff --check
  git add internal/resolver/version.go internal/resolver/version_test.go
  test "$(git write-tree)" = 25fc44288cb538a40f9a3544756c6f05dcf912f8
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
release=$((14+PART))
for selected_release in "$release"; do
  release=$selected_release
  download="$LINK_RUN/release$release"
  asset=gortex_linux_amd64.tar.gz
  mkdir -p "$download"
  prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
  curl -fsSL --retry 2 "$prefix/$asset" -o "$download/$asset"
  curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$download/checksums.txt"
  (cd "$download" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
  binary=$(find "$download" -type f -name gortex -print)
  test -x "$binary"
  printf -v "LINK_RELEASE$release" '%s' "$binary"
  export "LINK_RELEASE$release"
done
fixture() {
  local project=$1 repo=$2 pin=$3
  local dest="$LINK_RUN/$project"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$repo/tar.gz/$pin" -o "$dest/source.tgz"
  gzip -dc "$dest/source.tgz" > "$dest/source.tar"
  test "$(git get-tar-commit-id < "$dest/source.tar")" = "$pin"
  tar -xf "$dest/source.tar" -C "$dest" --strip-components=1 --exclude='source.tar' --exclude='source.tgz'
  rm "$dest/source.tgz" "$dest/source.tar"
}
printf '%s' 'import os, shutil, subprocess, sys, time, urllib.request

def say(*args):
    print(*args, flush=True)

def cpu(pid):
    """CPU seconds of a process and whether it has running children."""
    if os.path.isdir('"'"'/proc/self'"'"'):
        ticks, kids = 0, False
        for d in os.listdir('"'"'/proc'"'"'):
            if d.isdigit():
                try:
                    s = open(f'"'"'/proc/{d}/stat'"'"').read().rsplit('"'"')'"'"', 1)[1].split()
                except OSError:
                    continue
                if int(d) == pid:
                    ticks = int(s[11]) + int(s[12])
                elif int(s[1]) == pid and s[0] != '"'"'Z'"'"':
                    kids = True
        return ticks / os.sysconf('"'"'SC_CLK_TCK'"'"'), kids
    t = subprocess.run(['"'"'ps'"'"', '"'"'-o'"'"', '"'"'time='"'"', '"'"'-p'"'"', str(pid)], capture_output=True, text=True).stdout.strip().split('"'"':'"'"')
    kids = subprocess.run(['"'"'pgrep'"'"', '"'"'-P'"'"', str(pid)], capture_output=True).returncode == 0
    return (sum(float(x) * 60 ** n for n, x in enumerate(reversed(t))) if t != ['"'"''"'"'] else 0), kids


class Daemon:
    def __init__(self, root, binary, port, trees):
        self.root, self.binary, self.port, self.store, self.repo = root, binary, port, root / '"'"'store.sqlite'"'"', root / os.environ.get('"'"'FOLDER'"'"', '"'"'repo'"'"')
        for d in ('"'"'home'"'"', '"'"'tmp'"'"', self.repo.name):
            (root / d).mkdir(parents=True)
        config_root, drop = str(root / '"'"'home'"'"'), ('"'"'GORTEX_'"'"', '"'"'GIT_'"'"', '"'"'XDG_'"'"', '"'"'GITHUB_'"'"', '"'"'RUNNER_'"'"', '"'"'ACTIONS_'"'"')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('"'"'GOCACHE'"'"', '"'"'GOMODCACHE'"'"', '"'"'GOPATH'"'"'):
            self.env[name] = subprocess.run(['"'"'go'"'"', '"'"'env'"'"', name], capture_output=True, text=True, check=True).stdout.strip()
        self.env.update({k: config_root for k in ('"'"'XDG_CONFIG_HOME'"'"', '"'"'XDG_CACHE_HOME'"'"', '"'"'XDG_DATA_HOME'"'"', '"'"'XDG_RUNTIME_DIR'"'"')})
        self.env.update(TMPDIR=str(root / '"'"'tmp'"'"'), GORTEX_DAEMON_SOCKET=str(root / '"'"'d.sock'"'"'), GORTEX_DAEMON_PIDFILE=str(root / '"'"'d.pid'"'"'),
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
        self.git('"'"'init'"'"', '"'"'-q'"'"', '"'"'-b'"'"', '"'"'start'"'"', '"'"'.'"'"')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '"'"'.git'"'"':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('"'"'checkout'"'"', '"'"'-q'"'"', '"'"'-B'"'"', branch)
            self.git('"'"'add'"'"', '"'"'-A'"'"', '"'"'-f'"'"', '"'"'.'"'"')
            self.git('"'"'commit'"'"', '"'"'-qm'"'"', branch)
        self.log = open(root / '"'"'stdout.txt'"'"', '"'"'w'"'"')
        self.p = subprocess.Popen([binary, '"'"'daemon'"'"', '"'"'start'"'"', '"'"'--backend-path'"'"', str(self.store), '"'"'--http-addr'"'"', f'"'"'127.0.0.1:{port}'"'"'],
                                  cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'"'"'http://127.0.0.1:{port}/v1/health'"'"', headers={'"'"'Authorization'"'"': '"'"'Bearer trial-only'"'"'}), timeout=5).status == 200, '"'"'the daemon did not answer'"'"')
        self.wait(lambda: subprocess.run([binary, '"'"'track'"'"', '"'"'--loading-wait'"'"', '"'"'30m'"'"', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, '"'"'the repository could not be tracked'"'"')
        self.settle(15)

    def fail(self, why):
        self.log.flush()
        say(why, '"'"'\n'"'"'.join((self.root / '"'"'stdout.txt'"'"').read_text(errors='"'"'replace'"'"').split('"'"'\n'"'"')[-25:]))
        self.p.poll() is None and self.p.kill()
        sys.exit(1)

    def wait(self, ready, failed, limit=600):
        start = time.time()
        while time.time() - start < limit and self.p.poll() is None:
            try:
                if ready():
                    return
            except OSError:
                pass
            time.sleep(1)
        self.fail(failed)

    def git(self, *a):
        own = ['"'"'-c'"'"', '"'"'user.name=t'"'"', '"'"'-c'"'"', '"'"'user.email=t@example.invalid'"'"', '"'"'-c'"'"', '"'"'core.autocrlf=false'"'"', '"'"'-c'"'"', '"'"'gc.auto=0'"'"', '"'"'-c'"'"', '"'"'maintenance.auto=false'"'"']
        subprocess.run(['"'"'git'"'"', *own, *a], cwd=self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

    def settle(self, seconds, limit=1800):
        """Waits until the daemon has no child process and uses less than a fifth of one CPU for that long."""
        time.sleep(4)
        start = began = time.time()
        used, _ = cpu(self.p.pid)
        while time.time() - began < seconds:
            time.sleep(1)
            now, kids = cpu(self.p.pid)
            if now - used > .2 or kids:
                began = time.time()
            used = now
            if self.p.poll() is not None or time.time() - start > limit:
                self.fail('"'"'the daemon stopped or never went idle'"'"')

    def put(self, tree, name):
        """Writes one file of a tree in one step, or removes it."""
        source, target = tree / name, self.repo / name
        if source.exists():
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, self.root / '"'"'tmp'"'"' / '"'"'next'"'"')
            os.replace(self.root / '"'"'tmp'"'"' / '"'"'next'"'"', target)
        elif target.exists():
            target.unlink()

    def stop(self):
        if self.p.poll() is None:
            subprocess.run([self.binary, '"'"'daemon'"'"', '"'"'stop'"'"'], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                self.p.wait(300)
            except subprocess.TimeoutExpired:
                self.p.kill()
        self.log.close()

' >"$LINK_RUN/portable_links.py"
printf '%s' 'import urllib.request
from collections import Counter
import json
import os
from pathlib import Path
import selectors
import shutil
import sqlite3
import subprocess as sp
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "twisted"
source = "src/twisted/logger/__init__.py"
full = "from ._logger import Logger, _loggerFor"
removed = "from ._logger import _loggerFor  # re-export comparison"
part = int(os.environ["PART"])
watch = {
    "parser_connection": ("src/twisted/web/test/test_newclient.py::HTTPClientParserTests.test_multiple1XXResponsesAreIgnored", (928,)),
    "mail_buffer": ("src/twisted/mail/scripts/mailmail.py::parseOptions", (90, 163, 166, 170, 172, 174)),
}


def report(tag, data):
    print("OBS " + json.dumps({"part":part, "stage":tag, "data":data}), flush=True)


def sql(daemon, statement, params=()):
    with sqlite3.connect(daemon.store.resolve().as_uri() + '"'"'?mode=ro'"'"', uri=True, timeout=1) as db:
        return db.execute(statement, params).fetchall()


def witnesses(daemon):
    select = """SELECT t.text, e.kind, e.line, coalesce(e.origin,'"'"''"'"')
                FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                 JOIN symbol_ids t ON t.key=e.to_key
                WHERE e.view_gen=0"""
    found = {}
    for name, (caller, lines) in watch.items():
        marks = '"'"','"'"'.join('"'"'?'"'"' for _ in lines)
        found[name] = sql(daemon, select + f" AND f.text=? AND e.line IN ({marks}) ORDER BY e.line,e.kind,t.text",
                          ('"'"'repo/'"'"' + caller, *lines))
    found["logger_targets"] = sql(
        daemon,
        """SELECT count(*), coalesce(sum(e.origin IN ('"'"'ast_resolved'"'"','"'"'lsp_resolved'"'"','"'"'lsp_dispatch'"'"')), 0)
           FROM edges e JOIN symbol_ids t ON t.key=e.to_key
           WHERE e.view_gen=0 AND e.kind='"'"'calls'"'"' AND t.text LIKE '"'"'%/logger/_logger.py::Logger'"'"'""",
    )[0]
    found["logger_by_origin"] = sql(daemon, """SELECT coalesce(e.origin,'"'"''"'"'),count(*)
            FROM edges e JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.view_gen=0 AND e.kind='"'"'calls'"'"' AND t.text LIKE '"'"'%/logger/_logger.py::Logger'"'"'
            GROUP BY e.origin ORDER BY e.origin""")
    found["owed"] = sql(daemon, "SELECT count(*) FROM repo_work_outstanding")[0][0]
    return found


def save(daemon, before, after, target=source):
    with (daemon.root / "mcp.log").open("a") as log, sp.Popen(
        [daemon.binary, "mcp", "--proxy", "--tools", "full"], cwd=daemon.repo, env=daemon.env,
        stdin=sp.PIPE, stdout=sp.PIPE, stderr=log, text=True, bufsize=1,
    ) as client:
        seq = 0

        def ask(method, params, notification=False):
            nonlocal seq
            seq += 1
            obj = {"jsonrpc":"2.0", "method":method, "params":params}
            if not notification:
                obj["id"] = seq
            client.stdin.write(json.dumps(obj) + "\n")
            client.stdin.flush()
            if notification:
                return None
            deadline = time.monotonic() + 120
            with selectors.DefaultSelector() as selector:
                selector.register(client.stdout, selectors.EVENT_READ)
                while time.monotonic() < deadline and selector.select(max(0, deadline - time.monotonic())):
                    row = client.stdout.readline()
                    if not row:
                        break
                    value = json.loads(row)
                    if value.get("id") == seq:
                        if "error" in value or value.get("result", {}).get("isError"):
                            raise RuntimeError(value)
                        return value
            raise TimeoutError(method)

        ask("initialize", {"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"save-link-check","version":"1.0"}})
        ask("notifications/initialized", {}, notification=True)
        changed = daemon.repo / target
        start = time.monotonic()
        ask("tools/call", {"name":"edit_file","arguments":{"path":str(changed),"old_string":before,"new_string":after}})
        ack = time.monotonic() - start
        assert after in changed.read_text(encoding="utf-8")
        client.stdin.close()
        client.wait(timeout=10)
        return start, ack


def after_save(daemon, tag, before, after, expect):
    start, ack = save(daemon, before, after)
    first_matching = None
    while time.monotonic() - start < 90:
        try:
            row = witnesses(daemon)
            if expect(row["logger_targets"][0]) and not row["owed"]:
                first_matching = round(1000 * (time.monotonic() - start), 3)
                break
        except sqlite3.OperationalError:
            pass
        time.sleep(0.1)
    daemon.settle(12)
    settled = witnesses(daemon)
    settled.update(ack_ms=round(1000*ack, 3), match_ms=first_matching)
    report(tag, settled)




def reopen(daemon,binary):
    daemon.binary=binary
    daemon.log=(daemon.root/"stdout.txt").open("a")
    daemon.p=sp.Popen([binary,"daemon","start","--backend-path",str(daemon.store),"--http-addr",f"127.0.0.1:{daemon.port}"],
        cwd=daemon.root,env=daemon.env,stdin=sp.DEVNULL,stdout=daemon.log,stderr=sp.STDOUT)
    url=urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health",headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda:urllib.request.urlopen(url,timeout=5).status==200,"reopened daemon did not answer",limit=120)
    daemon.settle(15)

states={}

def capture(daemon,side,stage,expected=None):
    state=witnesses(daemon)
    report(side+"/"+stage,state)
    states[side,stage]=state
    if side=="trial":
        assert state["owed"]==0 and state["logger_targets"][1]==16
        if expected is not None:
            assert state["logger_targets"][0]==expected, (stage,state["logger_targets"])
        assert not any("LoggingFile.write" in r[0] for r in state["mail_buffer"] if r[1]=="calls")
    return state

old=os.environ[f"LINK_RELEASE{14+part}"]
order=("base","trial") if part==1 else ("trial","base")
daemon=Daemon(root/"seeded-release",old,29541,[("snapshot",fixture)])
keep=root/"same-release-copy"
keep.mkdir()
try:
    report("real-release-seed",witnesses(daemon))
    daemon.stop()
    for artifact in daemon.root.glob("store.sqlite*"):
        shutil.copy2(artifact,keep/artifact.name)
    original=(daemon.repo/source).read_bytes()
    for side in order:
        for artifact in daemon.root.glob("store.sqlite*"):
            artifact.unlink()
        for artifact in keep.iterdir():
            shutil.copy2(artifact,daemon.root/artifact.name)
        (daemon.repo/source).write_bytes(original)
        binary=str(root/"bin"/side)
        try:
            reopen(daemon,binary)
            capture(daemon,side,"upgraded",79)
            after_save(daemon,side+"/removed-readback",full,removed,lambda n: n==16)
            capture(daemon,side,"removed")
            after_save(daemon,side+"/restored-readback",removed,full,lambda n: n==79)
            capture(daemon,side,"restored")
            path=daemon.repo/source
            path.unlink()
            time.sleep(4)
            daemon.settle(18)
            capture(daemon,side,"deleted")
            path.write_bytes(original)
            time.sleep(4)
            daemon.settle(18)
            capture(daemon,side,"undeleted",79)
            daemon.stop()
            reopen(daemon,binary)
            capture(daemon,side,"restarted",79)
        finally:
            daemon.stop()
finally:
    daemon.stop()
def has(state,witness,fragment,line):
    return any(fragment in r[0] and r[1]=="calls" and r[2]==line for r in state[witness])
for step in ("upgraded","removed","restored","deleted","undeleted","restarted"):
    main=states["base",step]
    trial=states["trial",step]
    for witness,fragment,line in (("mail_buffer","::index",90),("parser_connection","BaseProtocol.makeConnection",928)):
        left,right=has(main,witness,fragment,line),has(trial,witness,fragment,line)
        report("release_witness",{"stage":step,"witness":fragment,"main":left,"trial":right})
        assert not left or right, (step,fragment)
failed={step:states["trial",step]["logger_targets"] for step,n in (("removed",16),("restored",79),("undeleted",79),("restarted",79)) if states["trial",step]["logger_targets"][0]!=n}
report("release_readback_summary",failed)
assert not failed, failed
print("RESULT exact Twisted released-store lifecycle completed",flush=True)
' >"$LINK_RUN/twisted-3418-control.py"
fixture twisted twisted/twisted 2e59e1fb322bc4b20009443f2252ecc6d7c79f80
python3 -I "$LINK_RUN/twisted-3418-control.py"
