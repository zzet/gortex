#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/change-test-target-batch"
mkdir -p "$LINK_RUN/bin"
base=6078d189758823ad2288b4295e0da2d58380628e
pin=c011852a71c023a64b7ecac4284f5c77ac51b51b
git fetch -q origin +refs/pull/3750/head:refs/remotes/pr/3750
test "$(git rev-parse refs/remotes/pr/3750)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 176bfa071e23b5eecdeaa79e3f3bc64d50b93a39

for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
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
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_GO_TYPES='"'"'1'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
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
        self.track_start = time.monotonic()
        self.wait(lambda: subprocess.run([binary, '"'"'track'"'"', '"'"'--loading-wait'"'"', '"'"'30m'"'"', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, '"'"'the repository could not be tracked'"'"')
        self.track_seconds = time.monotonic() - self.track_start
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
printf '%s' 'from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors, surface="facade-v1"):
        self.err = open(errors / f'"'"'mcp-{time.monotonic_ns()}.err'"'"', '"'"'wb'"'"')
        self.p = subprocess.Popen([str(exe), '"'"'mcp'"'"', '"'"'--proxy'"'"'], cwd=cwd, env={**scope, '"'"'GORTEX_TOOLS'"'"': surface}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
                                  encoding='"'"'utf-8'"'"', errors='"'"'replace'"'"', bufsize=1)
        self.n, self.got = 0, queue.Queue()
        threading.Thread(target=self.read, daemon=True).start()
        self.ask('"'"'initialize'"'"', {'"'"'protocolVersion'"'"': '"'"'2025-06-18'"'"', '"'"'capabilities'"'"': {}, '"'"'clientInfo'"'"': {'"'"'name'"'"': '"'"'gate-test'"'"', '"'"'version'"'"': '"'"'1.0'"'"'}})
        self.send({'"'"'jsonrpc'"'"': '"'"'2.0'"'"', '"'"'method'"'"': '"'"'notifications/initialized'"'"'})

    def read(self):
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if isinstance(m, dict) and '"'"'method'"'"' not in m:
                self.got.put(m)

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '"'"'\n'"'"')
        self.p.stdin.flush()

    def ask(self, method, params, timeout=90):
        self.n += 1
        self.send({'"'"'jsonrpc'"'"': '"'"'2.0'"'"', '"'"'id'"'"': self.n, '"'"'method'"'"': method, '"'"'params'"'"': params})
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = self.got.get(timeout=1)
            except queue.Empty:
                if self.p.poll() is not None:
                    break
                continue
            if m.get('"'"'id'"'"') == self.n:
                return m
        return {'"'"'error'"'"': {'"'"'message'"'"': '"'"'no answer in time'"'"', '"'"'exit'"'"': self.p.poll()}}

    def tool(self, name, args, timeout=90, require_fresh_receipt=False):
        m = self.ask('"'"'tools/call'"'"', {'"'"'name'"'"': name, '"'"'arguments'"'"': args}, timeout)
        if '"'"'error'"'"' in m:
            return True, json.dumps(m['"'"'error'"'"'])
        r = m.get('"'"'result'"'"', {})
        t = '"'"'\n'"'"'.join(c.get('"'"'text'"'"', '"'"''"'"') for c in r.get('"'"'content'"'"', []) if c.get('"'"'type'"'"') == '"'"'text'"'"')
        if require_fresh_receipt and not r.get('"'"'isError'"'"'):
            parsed = r.get('"'"'structuredContent'"'"', {})
            if t:
                try:
                    parsed = json.loads(t)
                except ValueError:
                    pass
            fresh = r.get('"'"'_meta'"'"', {}).get('"'"'freshness'"'"', {}) or parsed.get('"'"'freshness'"'"', {})
            if fresh.get('"'"'fresh'"'"') is not True:
                return True, '"'"'freshness receipt not current: '"'"' + json.dumps(fresh)
        return bool(r.get('"'"'isError'"'"')), t or json.dumps(r.get('"'"'structuredContent'"'"', r))

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.close()



' >"$LINK_RUN/mcp_client.py"
export FIELD_GO_TYPES=1
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
cat > "$LINK_RUN/target_probe.py" <<'PYWORKLOAD'
from collections import defaultdict
from contextlib import closing
import json
import math
import os
from pathlib import Path
import sqlite3
import statistics
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
fixture = root / "grpc"
walk_kinds = {"calls", "references", "matches"}


def select_cases(daemon):
    with closing(sqlite3.connect(daemon.store.as_uri() + "?mode=ro", uri=True, timeout=30)) as db:
        ids = [row[0] for row in db.execute("""
            SELECT id FROM nodes WHERE view_gen=0 AND language='go' AND kind IN ('function','method')
            AND id LIKE 'repo/%' AND file_path NOT LIKE '%_test.go' ORDER BY id
        """)]
        adjacent = defaultdict(list)
        for target, caller, kind in db.execute("""
            SELECT t.text,f.text,e.kind FROM edges e
            JOIN symbol_ids t ON t.key=e.to_key
            JOIN symbol_ids f ON f.key=e.from_key
            WHERE e.view_gen=0 AND t.text LIKE 'repo/%'
        """):
            adjacent[target].append((caller, kind))

    def cost(ids):
        seen = frontier = set(ids)
        rows = 0
        for _ in range(3):
            rows += sum(len(adjacent[name]) for name in frontier)
            frontier = {caller for name in frontier for caller, kind in adjacent[name]
                        if kind in walk_kinds and caller not in seen}
            seen = seen | frontier
        return rows

    one = {node: cost([node]) for node in ids}
    cheap = sorted((node for node in ids if 0 < one[node] <= 6),
                   key=lambda node: (one[node], node))[:92]
    anchors = sorted((node for node in ids if any(kind == "tests" for _, kind in adjacent[node])),
                     key=lambda node: (one[node], node))
    assert len(cheap) >= 16 and anchors, (len(cheap),len(anchors))
    seeds = None
    for anchor in anchors:
        candidate = [anchor, *[node for node in cheap if node != anchor][:91]]
        budget = min(8*len(candidate),512)
        if cost(candidate) <= budget - max(4,budget//12):
            seeds = candidate
            break
    assert seeds is not None, ("no real covered target fits the physical window", len(cheap), one[anchors[0]])
    hubs = sorted((i for i in ids if i not in seeds), key=lambda i: (-len(adjacent.get(i, [])), i))
    dense = [*hubs[:6], *seeds[6:]]
    dense.extend(hubs[6:6 + 92 - len(dense)])
    counts = {"sparse": cost(seeds), "fallback": cost(dense), "small": cost(seeds[:3]), "sparse_budget": min(8*len(seeds),512)}
    assert 0 < counts["sparse"] < counts["sparse_budget"] and len(dense) == 92 and counts["fallback"] > 512, counts
    print("TARGET SEED SCAN WITNESS", counts, "sparse", len(seeds), flush=True)
    return {"sparse": seeds, "fallback": dense, "small": seeds[:3]}


def normalize(data, checkout):
    fresh = data.pop("freshness", None)
    assert not fresh or fresh.get("fresh") is not False, fresh
    if "timings" in data:
        data.pop("timings")
    for key in ("run_commands", "inferred_run_commands"):
        if isinstance(data.get(key), list):
            data[key] = [command.replace(str(checkout.resolve()), "$CHECKOUT")
                         for command in data[key]]
    return data


def same(expected, actual, label):
    delta = {key: (repr(expected.get(key))[:500], repr(actual.get(key))[:500])
             for key in sorted(expected.keys() | actual.keys()) if expected.get(key) != actual.get(key)}
    if delta:
        print("TARGET PUBLIC DIFFERENCE", label, json.dumps(delta), flush=True)
    assert not delta, (label, sorted(delta))


def get(client, checkout, seeds, legacy=False):
    if legacy:
        tool = "get_test_targets"
        params = {"ids": ",".join(seeds), "depth": 3, "format": "json", "max_bytes": 0}
    else:
        tool = "change"
        params = {"operation": "tests", "target": {"symbols": seeds},
                  "output": {"format": "json", "max_bytes": 0, "limit": 500}}
    start = time.monotonic_ns()
    error, response = client.tool(tool, params, timeout=90)
    elapsed = (time.monotonic_ns() - start) / 1e6
    assert not error, (tool, response[:1200])
    data = normalize(json.loads(response), checkout)
    assert not data.get("truncated"), (tool, data.keys(), len(seeds))
    return elapsed, data


def distribution(values):
    rank = math.ceil(.95 * len(values)) - 1
    return {"median": statistics.median(values), "p95": sorted(values)[rank]}


def tracked_tree(daemon):
    cmd = ["git", "-C", str(daemon.repo)]
    subprocess.run([*cmd, "diff", "--quiet", "HEAD", "--"], check=True)
    return subprocess.check_output([*cmd, "rev-parse", "HEAD^{tree}"], text=True).strip()


daemons = {}
clients = {}
legacy_clients = {}
try:
    for label, port in (("base", 29650), ("trial", 29651)):
        binary = str(root / "bin" / label)
        daemon = Daemon(root / ("state-" + label), binary, port, [("start", fixture)])
        daemons[label] = daemon
        clients[label] = Mcp(daemon.repo, binary, daemon.env, daemon.root)
        legacy_clients[label] = Mcp(daemon.repo, binary, daemon.env, daemon.root, surface="full")
    baseline = daemons["base"]
    clients["control"] = Mcp(baseline.repo, baseline.binary, baseline.env, baseline.root)
    trees = {label: tracked_tree(daemon) for label, daemon in daemons.items()}
    assert len(set(trees.values())) == 1, trees
    cases = select_cases(baseline)
    comparisons = {}
    for case, ids in cases.items():
        expected = get(clients["base"], daemons["base"].repo, ids)[1]
        assert expected.get("total_files", 0) > 0, (case, expected)
        legacy_expected = get(legacy_clients["base"], daemons["base"].repo, ids, legacy=True)[1]
        legacy_actual = get(legacy_clients["trial"], daemons["trial"].repo, ids, legacy=True)[1]
        same(legacy_expected, legacy_actual, (case, "legacy membership"))
        for _ in range(4):
            for label, client in clients.items():
                checkout = daemons["base" if label == "control" else label].repo
                actual = get(client, checkout, ids)[1]
                same(expected, actual, (case, label, "warm membership"))
        samples = defaultdict(list)
        for round in range(60):
            order = ("base", "trial") if round % 2 == 0 else ("trial", "base")
            for label in order:
                ms, actual = get(clients[label], daemons[label].repo, ids)
                same(expected, actual, (case, label, "measured membership"))
                samples[label, order[0]].append(ms)
        controls = defaultdict(list)
        for round in range(24):
            for label in (("base", "control") if round % 2 == 0 else ("control", "base")):
                ms, actual = get(clients[label], daemons["base"].repo, ids)
                same(expected, actual, (case, label, "control membership"))
                controls[label].append(ms)
        values = {"/".join(key): distribution(value) for key, value in samples.items()}
        control = {key: distribution(value) for key, value in controls.items()}
        print("TARGET TIMING", case, len(ids), expected["total_files"], json.dumps(values), "control", json.dumps(control), flush=True)
        comparisons[case] = values
    assert {label: tracked_tree(daemon) for label, daemon in daemons.items()} == trees
    print("RESULT real gRPC-Go target membership identical for both tool entry points and all three shapes", flush=True)
finally:
    for client in (*clients.values(), *legacy_clients.values()):
        client.close()
    for daemon in daemons.values():
        daemon.stop()
PYWORKLOAD
python3 -I "$LINK_RUN/target_probe.py"
