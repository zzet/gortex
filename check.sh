#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/sparse-layer-timing"
mkdir -p "$LINK_RUN/bin"
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=a0bb254d7c9d0e39df8b9d315f0c51beeec0f83c
git fetch -q origin +refs/pull/3481/head:refs/remotes/pr/3481
test "$(git rev-parse refs/remotes/pr/3481)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 219c1a5ef023857420976eef5db38e91a441a58b


for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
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
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_GO_TYPES='"'"'0'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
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
printf '%s' 'from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors):
        self.err = open(errors / f'"'"'mcp-{time.monotonic_ns()}.err'"'"', '"'"'wb'"'"')
        self.p = subprocess.Popen([str(exe), '"'"'mcp'"'"', '"'"'--proxy'"'"'], cwd=cwd, env={**scope, '"'"'GORTEX_TOOLS'"'"': '"'"'full'"'"'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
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
printf '%s' '
from pathlib import Path
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
src = root / "gortex-src"
source_path = Path("internal/indexer/validation_receiver_mutation.go")
source_id = f"repo/{source_path.as_posix()}"
field_id = "repo/internal/indexer/watcher.go::Watcher.failedPaths"


def add_marker(path, marker):
    text = path.read_text() if path.exists() else "package indexer\n"
    assert marker not in text
    appendix = (f"\nfunc (w *Watcher) {marker}() {{ w.failMutationWaiters(nil) }}\n"
                f"func Call{marker}(w *Watcher) {{ w.{marker}() }}\n")
    path.write_text(text + appendix)


def wait_marker(client, checkout, marker):
    until = time.monotonic() + 720
    ident = f"{source_id}::Watcher.{marker}"
    params = {"id": ident, "format": "json", "require_exact": True,
              "view": {"kind": "worktree", "path": str(checkout)}}
    while time.monotonic() < until:
        err, raw = client.tool("get_callers", params, timeout=30)
        if not err:
            row = json.loads(raw)
            actual = row.get("freshness", {}).get("actual_view", "")
            if actual.startswith("worktree:") and any(e.get("to") == ident for e in row.get("edges", [])):
                return actual
        time.sleep(.2)
    raise RuntimeError(f"linked marker never appeared: {marker} {raw[:700]}")


def read_fields(daemon, marker, linked):
    ident = f"{source_id}::Watcher.{marker}"
    predicate = "e.view_gen > 0" if linked else "e.view_gen = 0"
    with sqlite3.connect(daemon.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=60) as db:
        return db.execute(f"""SELECT e.view_gen,t.text,e.line,hex(e.meta) FROM edges e
            JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key
            WHERE {predicate} AND e.kind='"'"'accesses_field'"'"' AND f.text=? AND t.text=?
              AND instr(CAST(e.meta AS TEXT),'"'"'indirect'"'"') > 0""", (ident, field_id)).fetchall()



import math
import statistics
import threading

callee = "repo/internal/indexer/watcher.go::Watcher.failMutationWaiters"
old = "func (w *Watcher) ValidationTimedMutation() {}"
new = "func (w *Watcher) ValidationTimedMutation() { w.failMutationWaiters(nil) }"


def watch_rss(d, stop, seen):
    while not stop.is_set():
        lines = Path(f"/proc/{d.p.pid}/status").read_text().splitlines()
        seen.append(next(int(line.split()[1]) for line in lines if line.startswith("VmRSS:")) / 1024)
        stop.wait(.1)


def record_rss(d, func):
    stop = threading.Event()
    seen = []
    worker = threading.Thread(target=watch_rss, args=(d, stop, seen))
    worker.start()
    try:
        result = func()
    finally:
        stop.set()
        worker.join()
    assert seen
    return result, max(seen)


def await_call(client, checkout, expected, deadline):
    key = f"{source_id}::Watcher.ValidationTimedMutation"
    args = {"id": callee, "format": "json", "require_exact": True,
            "view": {"kind": "worktree", "path": str(checkout)}}
    while time.monotonic() < deadline:
        err, raw = client.tool("get_callers", args, timeout=30)
        if not err:
            graph = json.loads(raw)
            actual = graph.get("freshness", {}).get("actual_view", "")
            found = any(e.get("from") == key and e.get("to") == callee for e in graph.get("edges", []))
            if actual.startswith("worktree:") and found == expected:
                return
        time.sleep(.02)
    raise RuntimeError(f"linked call failed to reach {expected}: {raw[:400]}")


def assess(side, pair):
    binary = str(root / "bin" / side)
    d = Daemon(root / f"timing-{pair}-{side}", binary, 29661, [("main", src)])
    checkout = d.root / "linked"
    client = None
    try:
        d.git("worktree", "add", "-q", "--detach", str(checkout))
        client = Mcp(checkout, binary, d.env, d.root)
        filename = checkout / source_path
        commits, memory = [], []
        for i in range(4):
            marker = f"ValidationCommittedMutation{i}"
            for attempt in range(20):
                args = ["git", "-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
                        "-C", str(checkout), "checkout", "-q", "--detach", "main"]
                result = subprocess.run(args, cwd=d.repo, env=d.env, capture_output=True, text=True)
                if result.returncode == 0:
                    break
                if attempt == 19 or "index.lock" not in result.stderr or "File exists" not in result.stderr:
                    raise RuntimeError(result.stderr)
                print("SETUP transient index lock", pair, side, i, attempt + 1, flush=True)
                time.sleep(.25)
            add_marker(filename, marker)
            if i == 3:
                with filename.open("a") as out:
                    print(old, file=out)
            d.git("-C", str(checkout), "add", str(source_path))

            def commit():
                t0 = time.monotonic()
                d.git("-C", str(checkout), "commit", "-qm", "add method using unchanged receiver chain")
                wait_marker(client, checkout, marker)
                seconds = time.monotonic() - t0
                d.settle(12)
                assert read_fields(d, marker, True), (side, marker)
                return seconds

            seconds, peak = record_rss(d, commit)
            print("LAYER", pair, side, i, seconds, peak, flush=True)
            if i:
                commits.append(seconds)
                memory.append(peak)
        await_call(client, checkout, False, time.monotonic()+35)
        saves = []
        for i in range(26):
            expected = i % 2 == 0
            before, after = (old,new) if expected else (new,old)
            t0 = time.monotonic()
            error, reply = client.tool("edit_file", {"path":str(filename), "old_string":before, "new_string":after}, timeout=45)
            ack = (time.monotonic()-t0)*1000
            assert not error, (side, i, reply[:500])
            assert after in filename.read_text()
            await_call(client, checkout, expected, t0+45)
            visible = (time.monotonic()-t0)*1000
            print("SAVE", pair, side, i, ack, visible, flush=True)
            if i >= 2:
                saves.append((ack, visible))
        k = math.ceil(.95*len(saves))-1
        stats = {"commit_wall_seconds":statistics.median(commits), "commit_peak_rss_mib":max(memory),
                 "ordinary_ack_p95_ms":sorted(a for a,v in saves)[k], "ordinary_visible_p95_ms":sorted(v for a,v in saves)[k]}
        print("SAMPLE", pair, side, json.dumps(stats,sort_keys=True), flush=True)
        return stats
    finally:
        if client:
            client.close()
        d.stop()


for pair, order in enumerate((("base","trial"), ("trial","base")), 1):
    paired = {side:assess(side,pair) for side in order}
    before, after = paired["base"], paired["trial"]
    scores = {}
    for key in before:
        cap = before[key]*1.05 if key.startswith("commit_") else max(before[key]*1.10, before[key]+10)
        scores[key] = {"base":before[key],"trial":after[key],"cap":cap,
                       "ratio":round(after[key]/before[key],4),"pass":after[key]<=cap}
    print("PAIR", pair, json.dumps(scores,sort_keys=True), flush=True)
print("RESULT real sparse committed and dirty layers timed", flush=True)
' >"$LINK_RUN/sparse_field_route.py"
fixture gortex-src zzet/gortex 59dac01f89f492b1c5be22ef3a1e0504fe8f1221
python3 -I "$LINK_RUN/sparse_field_route.py"
