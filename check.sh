#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
main=5229fe292a31c25e694decf83f4da476fd2c3b33
share=f231f8d2ce13eb8cff52d073f3c302fd51a49714
release=618929fb7f33b1ddd976281ada2fe757ac535b0e
git fetch -q origin +refs/pull/2645/head:refs/remotes/pr/2645 +refs/pull/2656/head:refs/remotes/pr/2656
test "$(git rev-parse refs/remotes/pr/2645)" = "$share"
test "$(git rev-parse refs/remotes/pr/2656)" = "$release"
export LINK_RUN="$RUNNER_TEMP/ref-payload-mixed-r2"
mkdir -p "$LINK_RUN/bin"
root="$LINK_RUN/pair"
git worktree add -q --detach "$root" "$main"
cd "$root"
base=$main
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$share"
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit -X ours "$release"
git merge-base --is-ancestor "$share" HEAD
git merge-base --is-ancestor "$release" HEAD
test "$(git rev-parse HEAD^{tree})" = 5668bd6edd4a14478e069921ee5a975f4f2c17ca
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
