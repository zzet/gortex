#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/shared-receivers-published-removal"
mkdir -p "$LINK_RUN/bin"
base=e1f63ca0a838efb87492e85659c3ad9c10ac4234
git worktree add -q --detach "$LINK_RUN/base" "$base"
test "$(git -C "$LINK_RUN/base" rev-parse HEAD)" = "$base"
(cd "$LINK_RUN/base" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/base" ./cmd/gortex/)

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
cat > "$LINK_RUN/store_workload.py" <<'PYWORKLOAD'

from pathlib import Path
import hashlib
import json
import math
import os
import shutil
import sqlite3
import statistics
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from concurrent.futures import ThreadPoolExecutor
from portable_links import Daemon, cpu
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
src = root / "commons-lang"
file = "src/test/java/org/apache/commons/lang3/exception/ExceptionUtilsTest.java"
caller = f"repo/{file}::ExceptionUtilsTest.testGetCause_Throwable"
callee = "repo/src/main/java/org/apache/commons/lang3/exception/ExceptionUtils.java::ExceptionUtils.getRootCause"
original_source = "assertSame(cyclicCause.getCause(), ExceptionUtils.getCause(cyclicCause.getCause().getCause()));"
edited_source = "assertSame(cyclicCause.getCause(), ExceptionUtils.getRootCause(cyclicCause.getCause().getCause()));"


def peak(d):
    status = Path(f"/proc/{d.p.pid}/status").read_text().splitlines()
    return next(int(line.split()[1]) for line in status if line.startswith("VmHWM:")) / 1024


def call_visible(reader):
    error, text = reader.tool("get_callers", {"id": callee, "format": "json", "depth": 1, "limit": 500, "max_bytes": 0}, timeout=20)
    if error:
        problem = json.loads(text)
        if problem.get("retriable") and problem.get("error_code") == "projection_superseded":
            return None
        raise RuntimeError(text[:650])
    data = json.loads(text)
    return any(edge.get("from") == caller and edge.get("to") == callee and edge.get("line") == 355 for edge in data.get("edges", []))


def physical_visible(conn):
    row = conn.execute("""
       SELECT EXISTS(SELECT 1 FROM edges e
          WHERE e.view_gen=0 AND e.line=355 AND e.kind="calls"
            AND e.from_key=(SELECT key FROM symbol_ids WHERE text=?)
            AND e.to_key=(SELECT key FROM symbol_ids WHERE text=?))
       """, (caller, callee)).fetchone()
    return bool(row[0])


def physical_poll(store, start, deadline, expected):
    with sqlite3.connect(store.resolve().as_uri() + "?mode=ro", uri=True, timeout=5) as conn:
        calls = []
        while time.monotonic() < deadline:
            request = time.monotonic()
            actual = physical_visible(conn)
            calls.append(round((time.monotonic() - request) * 1000, 3))
            if actual == expected:
                return (time.monotonic() - start) * 1000, calls
            time.sleep(.015)
    raise RuntimeError(f"physical caller failed to reach {expected}")


def public_poll(reader, start, deadline, expected):
    calls = []
    while time.monotonic() < deadline:
        request = time.monotonic()
        actual = call_visible(reader)
        calls.append(round((time.monotonic() - request) * 1000, 3))
        if actual == expected:
            return (time.monotonic() - start) * 1000, calls
        time.sleep(.015)
    raise RuntimeError(f"public caller failed to reach {expected}")


def graph_snapshot(store):
    with sqlite3.connect(store.resolve().as_uri() + "?mode=ro", uri=True, timeout=30) as conn:
        conn.execute("BEGIN")
        nodes = {row[0]: row[1:] for row in conn.execute("""
            SELECT id,kind,name,qual_name,file_path,start_line,end_line,start_column,end_column,
                   language,repo_prefix,workspace_id,project_id,signature,visibility,doc,external,
                   return_type,is_async,is_static,is_abstract,is_exported,data_class,clone_sig,meta
            FROM nodes WHERE view_gen=0
        """)}
        rows = conn.execute("""
            SELECT f.text,t.text,e.kind,coalesce(p.text,''),e.line,e.id,e.confidence,
                   e.confidence_label,e.origin,e.tier,e.cross_repo,e.is_unresolved,
                   e.resolve_terminal,e.resolve_terminal_reason,e.semantic_source,e.meta
            FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                 JOIN symbol_ids t ON t.key=e.to_key
                 LEFT JOIN edge_paths p ON p.key=e.file_key
            WHERE e.view_gen=0
        """).fetchall()
        identity = {row[:5]: (row[5], row[6:]) for row in rows}
        assert len(identity) == len(rows), "snapshot has duplicate logical edge keys"
        conn.rollback()
        return nodes, identity


def summarize(before, after):
    old, new = set(before), set(after)
    return {
        "added": len(new - old),
        "removed": len(old - new),
        "payload_changed": sum(before[key] != after[key] for key in old & new),
    }


def logical_delta(before, after):
    nodes_before, edges_before = before
    nodes_after, edges_after = after
    old = {key: payload for key, (_, payload) in edges_before.items()}
    new = {key: payload for key, (_, payload) in edges_after.items()}
    reinserted = sum(edges_before[key][0] != edges_after[key][0] and old[key] == new[key]
                     for key in old.keys() & new.keys())
    from collections import Counter
    return {
        "nodes": summarize(nodes_before, nodes_after),
        "edges": summarize(old, new),
        "unchanged_edges_with_new_row_id": reinserted,
        "edge_changes_by_kind": dict(Counter(key[2] for key in old.keys() ^ new.keys())),
    }


def run(side, pair):
    case = root / f"case-{side}-{pair}"
    d = Daemon(case, str(root / "bin" / side), 29671, [("main", src)])
    reader = writer = None
    try:
        reader = Mcp(d.repo, d.binary, d.env, d.root)
        writer = Mcp(d.repo, d.binary, d.env, d.root)
        path = d.repo / file
        original = path.read_text()
        assert original.count(original_source) == 1 and original_source in original.splitlines()[354]
        start = time.monotonic()
        public_poll(reader, start, start + 35, False)
        physical_poll(d.store, start, start + 35, False)
        previous = graph_snapshot(d.store)
        with ThreadPoolExecutor(max_workers=2) as pool:
            for i in range(8):
                expected = i % 2 == 0
                old, new = (original_source, edited_source) if expected else (edited_source, original_source)
                paths = [d.root / "stdout.txt", d.root / "daemon.log"]
                starts = {p: p.stat().st_size if p.exists() else 0 for p in paths}
                start = time.monotonic()
                refused, report = writer.tool("edit_file", {"path": str(path), "old_string": old, "new_string": new}, timeout=30)
                ack_ms = (time.monotonic() - start) * 1000
                assert not refused and path.read_text().count(new) == 1, (i, report[:550])
                deadline = start + 35
                sql = pool.submit(physical_poll, d.store, start, deadline, expected)
                public = pool.submit(public_poll, reader, start, deadline, expected)
                physical_ms, sql_ms = sql.result()
                public_ms, calls_ms = public.result()
                request = time.monotonic()
                assert call_visible(reader) == expected, (pair, side, i, expected)
                ready_ms = (time.monotonic() - request) * 1000
                d.settle(3, limit=120)
                current = graph_snapshot(d.store)
                if i >= 2:
                    print("LOGICAL GRAPH CHANGE", i, "add" if expected else "remove",
                          json.dumps(logical_delta(previous, current)), flush=True)
                previous = current
                if i >= 2:
                    messages = ("indexer: graph apply steps", "graph patch complete", "chunk_graph_apply", "chunk_prior_graph", "chunk_parse", "pending_collect", "resolve_outgoing", "resolve_incoming", "incremental derived passes complete")
                    seen = set()
                    for p in paths:
                        if not p.exists():
                            continue
                        chunk = p.read_bytes()[starts[p]:].decode(errors="replace")
                        for line in chunk.splitlines():
                            if line not in seen and any(what in line for what in messages):
                                seen.add(line)
                                print("STRUCTURAL SAMPLE", i, "add" if expected else "remove", line, flush=True)
                    assert any("indexer: graph apply steps" in line for line in seen), (i, sorted(seen)[-3:])
                    print("JAVA ATTRIBUTION", json.dumps(dict(pair=pair, side=side, sample=i,
                          direction="add" if expected else "remove", ack_ms=ack_ms, physical_ms=physical_ms,
                          public_ms=public_ms, ready_ms=ready_ms, sql_calls_ms=sql_ms, public_calls_ms=calls_ms)), flush=True)
    finally:
        for client in (reader, writer):
            if client:
                client.close()
        d.stop()
        shutil.rmtree(case)


run("base", 1)
print("RESULT exact main physical activity and logical graph changes across six saved caller transitions", flush=True)

PYWORKLOAD

project=commons-lang
fixture "$project" apache/commons-lang 562de6e40e0742f471adefcf05bd4b273d995028
python3 -I "$LINK_RUN/store_workload.py"
