#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=91bc213f63a8f1f9539f5f113900d541d854aef6
root="$RUNNER_TEMP/ready-ref-timing-3707-r9"
mkdir -p "$root/raw" "$root/tracked"
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$root/$arm" "$base"; done
git -C "$root/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$root/trial" rev-parse HEAD^{tree})" = 613d2fc69590802709bbfaa67f54116b82643ed5
fixture() {
  curl -fsSL --retry 2 "https://codeload.github.com/$1/tar.gz/$2" -o "$root/corpus.tar.gz"
  gzip -dc "$root/corpus.tar.gz" > "$root/corpus.tar"
  test "$(git get-tar-commit-id < "$root/corpus.tar")" = "$2"
  tar -xf "$root/corpus.tar" -C "$root/raw" --strip-components=1
}
case "$PART" in
  1)
    manager=10.20.0
    npm install --prefix "$root/tool" --ignore-scripts --no-audit --no-fund --save-exact "pnpm@$manager"
    pnpm="$root/tool/node_modules/.bin/pnpm"
    test "$("$pnpm" --version)" = "$manager"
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
    fixture grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
    tar -xf "$root/corpus.tar" -C "$root/tracked" --strip-components=1
    export GENERATED_DIR='' REAL_CALLER='internal/transport/transport_test.go' ;;
  *) exit 2 ;;
esac

export REF_TIMING_ROOT="$root"
mkdir -p "$root/bin"
for arm in base trial; do
  (cd "$root/$arm" && go build -trimpath -buildvcs=false -o "$root/bin/$arm" ./cmd/gortex/)
done
cat >"$root/portable_links.py" <<'PYDAEMON'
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
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0', GORTEX_GO_TYPES='1', GORTEX_DAEMON_HTTP_TOKEN='trial-only')
        self.git('init', '-q', '-b', 'start', '.')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '.git':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('checkout', '-q', '-B', branch)
            self.git('add', '-A', '-f', '.')
            self.git('commit', '-qm', branch)
        generated = os.environ.get('GENERATED_DIR')
        if generated:
            shutil.copytree(root.parent / 'generated', self.repo / generated)
            self.git('check-ignore', generated + '/tsconfig.json')
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'],
                                  cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'the daemon did not answer')
        self.track_start = time.monotonic()
        self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '30m', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, 'the repository could not be tracked')
        self.track_seconds = time.monotonic() - self.track_start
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


PYDAEMON
cat >"$root/mcp_client.py" <<'PYCLIENT'
from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors):
        self.err = open(errors / f'mcp-{time.monotonic_ns()}.err', 'wb')
        self.p = subprocess.Popen([str(exe), 'mcp', '--proxy', '--tools', 'full'], cwd=cwd, env={**scope, 'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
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




PYCLIENT
cat > "$root/run_timing.py" <<'PYTIMING'
import json
import math
import os
from pathlib import Path
import shutil
import statistics
import time

from mcp_client import Mcp
from portable_links import Daemon

root = Path(os.environ["REF_TIMING_ROOT"])
caller = os.environ["REAL_CALLER"]
marker = "qualified-ref-selection-validation-3707"
gears = [("base", "trial"), ("trial", "base"), ("base", "base")]
retained = 36
warmups = 6
main = root / "tracked"
feature = root / "feature-source"
shutil.copytree(main, feature)
source = feature / caller
source.write_bytes(f"// {marker}\n".encode() + source.read_bytes())


def quantile(values, q):
    return round(sorted(values)[math.ceil(len(values) * q) - 1], 3)


def measure(arm, pair, ordinal):
    name = f"run-{pair}-{ordinal}-{arm}"
    binary = root / "bin" / arm
    daemon = Daemon(root / name, str(binary), 21580 + pair * 2 + ordinal, [("main", main), ("feature", feature)])
    client = None
    try:
        client = Mcp(daemon.repo, binary, daemon.env, daemon.root)
        models = client.ask("tools/list", {}).get("result", {}).get("tools", [])
        if "read_file" not in {tool["name"] for tool in models}:
            raise RuntimeError("The committed file tool is missing from the full MCP surface.")
        args = {"path": caller, "offset": 1, "limit": 2, "require_exact": True}
        current = client.tool("read_file", args, 120)
        if current[0] or marker in current[1]:
            raise RuntimeError(f"wrong live fixture view: {current}")
        committed = {**args, "view": {"kind": "git_ref", "value": "refs/heads/feature"}}
        start = time.monotonic()
        while True:
            result = client.tool("read_file", committed, 120)
            if not result[0] and marker in result[1]:
                break
            if time.monotonic() - start > 240:
                raise RuntimeError(f"wrong committed fixture view: {result}")
            time.sleep(0.5)
        cold_ms = round((time.monotonic() - start) * 1000, 3)
        daemon.settle(5)
        samples = []
        live_samples = []
        for n in range(warmups + retained):
            for target, expected, raw in [(committed, True, samples), (args, False, live_samples)]:
                t0 = time.perf_counter_ns()
                failed, answer = client.tool("read_file", target, 120)
                elapsed_ms = (time.perf_counter_ns() - t0) / 1e6
                if failed or (marker in answer) != expected:
                    raise RuntimeError(f"wrong measured response on {name}: {failed}, {answer}")
                if n >= warmups:
                    raw.append(round(elapsed_ms, 3))
        print("REF_SAMPLE", json.dumps({
            "project_file": caller, "pair": pair, "order": ordinal, "binary": arm,
            "track_seconds": round(daemon.track_seconds, 3), "cold_ref_ms": cold_ms,
            "ref_p50_ms": statistics.median(samples), "ref_p95_ms": quantile(samples, .95),
            "live_p50_ms": statistics.median(live_samples), "live_p95_ms": quantile(live_samples, .95),
            "ref_samples_ms": samples, "live_samples_ms": live_samples,
        }), flush=True)
    finally:
        if client is not None:
            client.close()
        daemon.stop()


for pair, sides in enumerate(gears, 1):
    for ordinal, arm in enumerate(sides, 1):
        measure(arm, pair, ordinal)
PYTIMING
python3 "$root/run_timing.py"
