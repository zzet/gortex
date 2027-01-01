#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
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
main=$base
export LINK_RUN="$RUNNER_TEMP/ref-payload-mixed-r2"
mkdir -p "$LINK_RUN/bin"
root="$LINK_RUN/pair"
git worktree add -q --detach "$root" "$main"
cd "$root"
base=$main
compose_schema
printf 'BASE %s HEAD %s TREE %s\n' "$base" "$(git rev-parse HEAD)" "$(git rev-parse 'HEAD^{tree}')"
git diff --check "$base" HEAD
(cd "$root" && go build -trimpath -o "$LINK_RUN/bin/trial" ./cmd/gortex/)
git worktree add -q --detach "$LINK_RUN/main" "$main"
(cd "$LINK_RUN/main" && go build -trimpath -o "$LINK_RUN/bin/base" ./cmd/gortex/)
cat >"$LINK_RUN/portable_links.py" <<'PYLIB'
import os, shutil, subprocess, sys, time, urllib.request

def say(*args):
    print(*args, flush=True)

def cpu(pid):
    """CPU seconds of a process and whether it has running children."""
    if os.path.isdir('/proc/self'):
        ticks, kids = 0, False
        for d in os.listdir('/proc'):
            if d.isdigit():
                try:
                    s = open(f'/proc/{d}/stat').read().rsplit(')', 1)[1].split()
                except OSError:
                    continue
                if int(d) == pid:
                    ticks = int(s[11]) + int(s[12])
                elif int(s[1]) == pid and s[0] != 'Z':
                    kids = True
        return ticks / os.sysconf('SC_CLK_TCK'), kids
    t = subprocess.run(['ps', '-o', 'time=', '-p', str(pid)], capture_output=True, text=True).stdout.strip().split(':')
    kids = subprocess.run(['pgrep', '-P', str(pid)], capture_output=True).returncode == 0
    return (sum(float(x) * 60 ** n for n, x in enumerate(reversed(t))) if t != [''] else 0), kids


class Daemon:
    def __init__(self, root, binary, port, trees):
        self.root, self.binary, self.port, self.store, self.repo = root, binary, port, root / 'store.sqlite', root / os.environ.get('FOLDER', 'repo')
        for d in ('home', 'tmp', self.repo.name):
            (root / d).mkdir(parents=True)
        config_root, drop = str(root / 'home'), ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        self.env.update({k: config_root for k in ('XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0', GORTEX_DAEMON_HTTP_TOKEN='trial-only')
        self.git('init', '-q', '-b', 'start', '.')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '.git':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('checkout', '-q', '-B', branch)
            self.git('add', '-A', '-f', '.')
            self.git('commit', '-qm', branch)
        self.git('worktree', 'add', '-q', '-b', 'fixture-reader', str(root / 'automatic'), 'probe-tree')
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'],
                                  cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'the daemon did not answer')
        self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '30m', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, 'the repository could not be tracked')
        self.settle(15)

    def fail(self, why):
        self.log.flush()
        say(why, '\n'.join((self.root / 'stdout.txt').read_text(errors='replace').split('\n')[-25:]))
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
        own = ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'core.autocrlf=false', '-c', 'gc.auto=0', '-c', 'maintenance.auto=false']
        subprocess.run(['git', *own, *a], cwd=self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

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
                self.fail('the daemon stopped or never went idle')

    def put(self, tree, name):
        """Writes one file of a tree in one step, or removes it."""
        source, target = tree / name, self.repo / name
        if source.exists():
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, self.root / 'tmp' / 'next')
            os.replace(self.root / 'tmp' / 'next', target)
        elif target.exists():
            target.unlink()

    def stop(self):
        if self.p.poll() is None:
            subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                self.p.wait(300)
            except subprocess.TimeoutExpired:
                self.p.kill()
        self.log.close()


PYLIB

cat >"$LINK_RUN/mcp_client.py" <<'PYLIB'
from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors):
        self.err = open(errors / f'mcp-{time.monotonic_ns()}.err', 'wb')
        self.p = subprocess.Popen([str(exe), 'mcp', '--proxy'], cwd=cwd, env={**scope, 'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
                                  encoding='utf-8', errors='replace', bufsize=1)
        self.n, self.got = 0, queue.Queue()
        threading.Thread(target=self.read, daemon=True).start()
        self.ask('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'gate-test', 'version': '1.0'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if isinstance(m, dict) and 'method' not in m:
                self.got.put(m)

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '\n')
        self.p.stdin.flush()

    def ask(self, method, params, timeout=90):
        self.n += 1
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = self.got.get(timeout=1)
            except queue.Empty:
                if self.p.poll() is not None:
                    break
                continue
            if m.get('id') == self.n:
                return m
        return {'error': {'message': 'no answer in time', 'exit': self.p.poll()}}

    def tool(self, name, args, timeout=90, require_fresh_receipt=False):
        m = self.ask('tools/call', {'name': name, 'arguments': args}, timeout)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        t = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')
        if require_fresh_receipt and not r.get('isError'):
            parsed = r.get('structuredContent', {})
            if t:
                try:
                    parsed = json.loads(t)
                except ValueError:
                    pass
            fresh = r.get('_meta', {}).get('freshness', {}) or parsed.get('freshness', {})
            if fresh.get('fresh') is not True:
                return True, 'freshness receipt not current: ' + json.dumps(fresh)
        return bool(r.get('isError')), t or json.dumps(r.get('structuredContent', r))

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.close()




PYLIB
pin=a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
curl -fsSL --retry 2 "https://codeload.github.com/grpc/grpc-go/tar.gz/$pin" -o "$LINK_RUN/source.tgz"
gzip -dc "$LINK_RUN/source.tgz" > "$LINK_RUN/source.tar"
test "$(git get-tar-commit-id < "$LINK_RUN/source.tar")" = "$pin"
mkdir -p "$LINK_RUN/source" "$LINK_RUN/topic" "$LINK_RUN/unrelated"
tar -xf "$LINK_RUN/source.tar" -C "$LINK_RUN/source" --strip-components=1
cp -R "$LINK_RUN/source/." "$LINK_RUN/topic/"
cp -R "$LINK_RUN/source/." "$LINK_RUN/unrelated/"
file=internal/grpctest/tlogger.go
grep -F 'func (tl *tLogger) Errorf(' "$LINK_RUN/source/$file"
printf '\nfunc graphProbeEquivalentRef(tl *tLogger) { tl.Errorf("equivalent") }\n' >> "$LINK_RUN/topic/$file"
printf '\nfunc graphProbeUnrelatedRef(tl *tLogger) { tl.Errorf("unrelated") }\n' >> "$LINK_RUN/unrelated/$file"
cat > "$LINK_RUN/measure.py" <<'PYMEASURE'
import json
import math
import os
from pathlib import Path
import shutil
import sqlite3
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
equivalent = "graphProbeEquivalentRef"
unrelated = "graphProbeUnrelatedRef"
real_target = "repo/internal/grpctest/tlogger.go::tLogger.Errorf"
refs = [
    ("refs/heads/probe-a", equivalent),
    ("refs/heads/other", unrelated),
    ("refs/heads/probe-b", equivalent),
]


def query(d, statement, params=()):
    uri = f"{d.store.resolve().as_uri()}?mode=ro"
    with sqlite3.connect(uri, uri=True, timeout=30) as db:
        return db.execute(statement, params).fetchall()


def ready_base(d):
    return query(d, "SELECT active_generation_id FROM dedicated_graphs WHERE active_generation_id>0")


def record(d, selector):
    rows = query(d, "SELECT active_generation_id,state FROM ref_views WHERE selector_value=?", (selector,))
    return rows[0][0] if rows and rows[0][1] == "ready" else 0


def lookup(mcp, selector, marker):
    err, response = mcp.tool("search_symbols", {
        "query": marker, "limit": 4, "require_exact": True,
        "view": {"kind": "git_ref", "value": selector},
    }, timeout=90)
    return not err and marker in response


def verify_caller(mcp, selector, marker):
    status, payload = mcp.tool("get_callers", {
        "id": real_target, "limit": 30, "require_exact": True,
        "view": {"kind": "git_ref", "value": selector},
    }, timeout=90)
    unexpected = unrelated if marker == equivalent else equivalent
    assert not status and marker in payload and unexpected not in payload, payload[:1000]


def cold_lookup(d, mcp, selector, marker):
    start = time.perf_counter_ns()
    while (time.perf_counter_ns() - start) < 180e9:
        if lookup(mcp, selector, marker):
            generation = record(d, selector)
            if generation:
                elapsed = (time.perf_counter_ns() - start) / 1e6
                rows = query(d, "SELECT base_generation_id FROM view_generations WHERE generation_id=?", (generation,))
                assert len(rows) == 1 and rows[0][0] > 0, (selector, generation, rows)
                verify_caller(mcp, selector, marker)
                return generation, elapsed
        time.sleep(0.1)
    raise RuntimeError(f"ref {selector} could not certify {marker}")


def field(pid, where, key):
    lines = (Path(f"/proc/{pid}") / where).read_text().splitlines()
    return int(next(line.split()[1] for line in lines if line.startswith(f"{key}:")))


def p95(values):
    return sorted(values)[math.ceil(.95 * len(values)) - 1]


def measure(pair, ordinal, side):
    binary = str(root / "bin" / side)
    run = root / f"arm-{pair}-{ordinal}-{side}"
    d = Daemon(run, binary, 28100 + 2 * pair + ordinal, [
        ("main", root / "source"), ("probe-tree", root / "topic"), ("other", root / "unrelated"),
    ])
    client = None
    try:
        linked = Mcp(d.root / "automatic", binary, d.env, d.root)
        try:
            err, reply = linked.tool("search_symbols", {"query": equivalent, "limit": 4}, 90)
            print("LINKED SEED", pair, ordinal, side, not err, equivalent in reply, flush=True)
        finally:
            linked.close()
        d.wait(lambda: ready_base(d), "dedicated graph did not publish an immutable base", limit=300)
        d.settle(5)
        for ref in ("refs/heads/probe-a", "refs/heads/probe-b"):
            d.git("update-ref", ref, "refs/heads/probe-tree")
        pid = d.p.pid
        bytes_before = field(pid, "io", "write_bytes")
        seed_peak = field(pid, "status", "VmHWM")
        Path(f"/proc/{pid}/clear_refs").write_text("5\n")
        client = Mcp(d.repo, binary, d.env, d.root)
        start = time.perf_counter_ns()
        cold = [cold_lookup(d, client, selector, marker) for selector, marker in refs]
        elapsed = (time.perf_counter_ns() - start) / 1e6
        generations = [g for g, _ in cold]
        want = 2 if side == "trial" else 3
        assert len(set(generations)) == want, (side, generations)
        assert generations[1] not in generations[::2]
        warm = {name: [] for name, _ in refs}
        for step in range(28):
            for selector, marker in refs:
                start = time.perf_counter_ns()
                assert lookup(client, selector, marker), selector
                if step >= 4:
                    warm[selector].append(round((time.perf_counter_ns() - start) / 1e6, 3))
        for selector, marker in refs:
            verify_caller(client, selector, marker)
        assert [record(d, selector) for selector, _ in refs] == generations
        print("MIXED_REF", json.dumps({
            "pair": pair, "order": ordinal, "binary": side, "generation_ids": generations,
            "seed_peak_kib": seed_peak, "ref_peak_kib": field(pid,"status","VmHWM"),
            "bytes_written": field(pid,"io","write_bytes")-bytes_before,
            "cold_per_ref_ms": [round(ms, 3) for _, ms in cold], "all_cold_ms": round(elapsed, 3),
            "warm_p95_ms": {name: p95(raw) for name, raw in warm.items()},
            "warm_samples_ms": warm,
            "schema": query(d, "PRAGMA user_version")[0][0],
        }), flush=True)
    finally:
        if client:
            client.close()
        d.stop()
    shutil.rmtree(run)


for pair, sides in enumerate([
    ("base", "trial"), ("base", "trial"), ("trial", "base"),
    ("base", "trial"), ("trial", "base"), ("base", "base"),
]):
    for ordinal, side in enumerate(sides, 1):
        measure(pair, ordinal, side)
PYMEASURE
python3 -I "$LINK_RUN/measure.py"
