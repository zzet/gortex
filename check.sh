#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/gson-java-ordinary-content-timing-mirror"
mkdir -p "$LINK_RUN/bin"
base=2f693e93d9e1c029a005b849d58dea836cbf195c
pin=8c445604a264cf676493a25ca645a10928ed911d
git fetch -q origin +refs/pull/3608/head:refs/remotes/pr/3608
test "$(git rev-parse refs/remotes/pr/3608)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = fc4fada557c50334eb191563e2fe0e94b723c1a8
extractor="$LINK_RUN/trial/internal/indexer/extractor_version.go"
version="$LINK_RUN/trial/internal/resolver/version.go"
python3 -I - "$extractor" "$version" <<'PYGEN'
import re,sys
from pathlib import Path
p=Path(sys.argv[1]); s=p.read_text(); s,n=re.subn(r'("java":\s*)10,',r'\g<1>11,',s); assert n==1
k='var extractorRestateVersions = map[string]int{\n'; assert s.count(k)==1
p.write_text(s.replace(k,k+'  "java": 11, // restate class-qualified Java calls\n'))
p=Path(sys.argv[2]); s=p.read_text(); k='const ResolutionSemanticsVersion = 54'; assert s.count(k)==1
p.write_text(s.replace(k,'const ResolutionSemanticsVersion = 55'))
golden = p.with_name("version_test.go")
old = "resolver-54:be513aa95592f9f9aab580729058609f"
text = golden.read_text()
assert text.count(old) == 1
golden.write_text(text.replace(old,"resolver-55:0ee93489d71f605c362495aad893ecd9"))
PYGEN
gofmt -w "$extractor" "$version" "$LINK_RUN/trial/internal/resolver/version_test.go"
(cd "$LINK_RUN/trial" && git diff --check && go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
ln "$LINK_RUN/bin/base" "$LINK_RUN/bin/control"
cat > "$LINK_RUN/hash_file.go" <<'GO'
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/zeebo/blake3"
)

func main() {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%x\n", blake3.Sum256(data))
}
GO
gofmt -w "$LINK_RUN/hash_file.go"
(cd "$LINK_RUN/base" && go build -trimpath -o "$LINK_RUN/bin/repository-file-hash" "$LINK_RUN/hash_file.go")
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
printf '%s' '
from pathlib import Path
import hashlib
import json
import math
import os
import shutil
import sqlite3
import statistics
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon, cpu
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
src = root / "gson"
file = "extras/src/main/java/com/google/gson/graph/GraphAdapterBuilder.java"
caller_file = f"repo/{file}::"
callee = "repo/gson/src/main/java/com/google/gson/stream/JsonReader.java::JsonReader.nextString"
original_source = "// read the entire tree into memory"
edited_source = "// read the whole tree into memory for this comparison"


def peak(d):
    status = Path(f"/proc/{d.p.pid}/status").read_text().splitlines()
    return next(int(line.split()[1]) for line in status if line.startswith("VmHWM:")) / 1024


def call_visible(d):
    with sqlite3.connect(d.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=5) as graph:
        row = graph.execute("""SELECT f.text, t.text, e.origin
            FROM edges e JOIN symbol_ids f ON f.key=e.from_key
            JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.kind = ? AND e.view_gen = 0 AND e.line = ?
            AND f.text LIKE ? AND t.text = ? LIMIT 1""",
            ("calls", 181, caller_file + "%", callee)).fetchone()
    return row


def current_version(d):
    with sqlite3.connect(d.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=5) as graph:
        row = graph.execute("SELECT content_hash FROM files WHERE view_gen = ? AND repo_prefix = ? AND file_path IN (?, ?)",
                            (0, "repo", file, "repo/" + file)).fetchone()
    return row[0] if row else None


def version(body):
    data = subprocess.run([str(root / "bin" / "repository-file-hash")], input=body.encode(),
                          capture_output=True, check=True).stdout.decode().strip()
    assert len(data) == 64
    return data


def saves(reader, writer, d):
    file_path = d.repo / file
    original = file_path.read_text()
    assert original.count(original_source) == 1 and original_source in original.splitlines()[168]
    hashes = (version(original), version(original.replace(original_source, edited_source, 1)))
    assert hashes[0] != hashes[1] and current_version(d) == hashes[0]
    state = call_visible(d)
    print("INITIAL PHYSICAL EDGE", state, flush=True)
    assert state is not None, state
    samples = []
    for i in range(26):
        old, new = (original_source, edited_source) if i % 2 == 0 else (edited_source, original_source)
        expected = hashes[1 if i % 2 == 0 else 0]
        start = time.monotonic()
        params = {"path": str(file_path), "old_string": old, "new_string": new}
        assert old and new and old != new
        refused, report = writer.tool("edit_file", params, timeout=30)
        ack_ms = 1000 * (time.monotonic() - start)
        if refused:
            payload = {field: len(value) for field, value in params.items()}
            digest = hashlib.sha256(file_path.read_bytes()).hexdigest()
            print("REFUSED", i, round(ack_ms, 3), payload, digest,
                  "old_still_present", old in file_path.read_text(), flush=True)
            raise RuntimeError(report[:700])
        assert new in file_path.read_text().splitlines()[168]
        limit = start + 35
        calls = 0
        while time.monotonic() < limit:
            actual = current_version(d)
            calls += 1
            if actual == expected and call_visible(d) is not None:
                break
            time.sleep(.015)
        assert time.monotonic() < limit, (i, expected, report[:250])
        visible_ms = 1000 * (time.monotonic() - start)
        if i >= 2:
            samples.append((ack_ms, visible_ms))
            print("SAVE", i, round(ack_ms, 3), round(visible_ms, 3), "polls", calls, flush=True)
    return samples


def run(side, pair):
    case = root / f"case-{side}-{pair}"
    d = Daemon(case, str(root / "bin" / side), 29671, [("main", src)])
    try:
        index_wall, peak_index = d.track_seconds, peak(d)
        cpu_index, _ = cpu(d.p.pid)
        with sqlite3.connect(d.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=60) as graph:
            counts = {table: graph.execute(f"SELECT count(*) FROM {table} WHERE view_gen = 0").fetchone()[0]
                      for table in ("nodes", "edges")}
            page_count = graph.execute("PRAGMA page_count").fetchone()[0]
            page_size = graph.execute("PRAGMA page_size").fetchone()[0]
        assert counts["nodes"] and counts["edges"] and page_count and page_size
        print("INDEX", pair, side, index_wall, cpu_index, peak_index, counts, flush=True)
        reader = Mcp(d.repo, d.binary, d.env, d.root)
        try:
            writer = Mcp(d.repo, d.binary, d.env, d.root)
            try:
                values = saves(reader, writer, d)
            finally:
                writer.close()
        finally:
            reader.close()
        rank = math.ceil(.95 * len(values)) - 1
        tails = [sorted(row[i] for row in values)[rank] for i in (0,1)]
        record = {"index_wall_seconds": index_wall, "index_cpu_seconds": cpu_index,
                  "index_peak_mib": peak_index, "post_save_peak_mib": peak(d),
                  "index_store_mib": page_count * page_size / (1024 * 1024),
                  "save_ack_p95_ms": tails[0], "save_visible_p95_ms": tails[1],
                  "graph_nodes": counts["nodes"], "graph_edges": counts["edges"]}
        print("SAMPLE", pair, side, json.dumps(record, sort_keys=True), flush=True)
    finally:
        d.stop()
    shutil.rmtree(case)
    return record


for pair, order in [(0, ("control","base")), (2, ("trial","base")), (1, ("base","trial")), (3, ("base","control"))]:
    rows = {side:run(side,pair) for side in order}
    baseline, candidate = rows["base"], rows["control" if pair in (0, 3) else "trial"]
    report = {name:{"base": round(baseline[name], 3), "candidate": round(candidate[name], 3), "ratio": round(candidate[name] / baseline[name], 4)}
              for name in baseline}
    for name in ("save_ack_p95_ms", "save_visible_p95_ms"):
        report[name]["pass"] = candidate[name] <= max(1.10 * baseline[name], baseline[name] + 10)
    for name in ("graph_nodes", "graph_edges"):
        report[name]["equal"] = candidate[name] == baseline[name]
    print("PAIR", pair, json.dumps(report, sort_keys=True), flush=True)
print("RESULT verified ordinary source version and untouched physical JsonReader link after every edit", flush=True)
' >"$LINK_RUN/store_workload.py"
project=gson
fixture "$project" google/gson b41030d3dc965eca1b0a0f1c35ce185dd8e80e99
python3 -I "$LINK_RUN/store_workload.py"
