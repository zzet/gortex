#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/primary-manifest-source-stamp"
mkdir -p "$LINK_RUN/bin"
base=6078d189758823ad2288b4295e0da2d58380628e
pin=dd916bbb0c44280cbf243e7561781bdb97b37c65
git fetch -q origin +refs/pull/3746/head:refs/remotes/pr/3746
test "$(git rev-parse refs/remotes/pr/3746)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 8e5251a0138790f67e3ce1c1c5e788028dce365b
for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
done
ln "$LINK_RUN/bin/base" "$LINK_RUN/bin/control"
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
export FIELD_GO_TYPES=1
fixture typeorm typeorm/typeorm 49574856aae9455beb6ba9d3b412262f858d50d6
export RELEASE=$((14+PART))
case "$RELEASE" in 15|16) ;; *) exit 2 ;; esac
mkdir -p "$LINK_RUN/released"
asset=gortex_linux_amd64.tar.gz
r="https://github.com/zzet/gortex/releases/download/v0.64.$RELEASE"
curl -fsSL --retry 2 "$r/$asset" -o "$LINK_RUN/released/$asset"
curl -fsSL --retry 2 "$r/checksums.txt" -o "$LINK_RUN/released/checksums.txt"
(cd "$LINK_RUN/released" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
test -x "$LINK_RUN/released/gortex"
cat > "$LINK_RUN/manifest.py" <<'PYWORKLOAD'
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import time
import urllib.request

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "typeorm"
name = "package.json"
file_id = "repo/" + name
initial = (fixture / name).read_bytes()
assert initial.count(b'"scripts": {') == 1
script = initial.replace(b'"scripts": {', b'"scripts": {\n    "gortex-contract-check": "tsc -b",', 1)
before = b'"mocha": "^12.0.3"'
after = b'"mocha": "^12.0.4"'
assert script.count(before) == 1
dependency = script.replace(before, after, 1)
assert json.loads(script)["scripts"]["gortex-contract-check"] == "tsc -b"
assert json.loads(initial).get("dependencies") == json.loads(script).get("dependencies")

def contract_stamp(encoded):
    field = b"contract_dependency_inputs"
    if encoded.startswith(b"\x00\x01"):
        assert encoded.count(field) == 1, encoded[:32]
        start = encoded.index(field) + len(field)
        assert encoded[start] == 2, encoded[start:start + 8]
        end, shift, length = start + 1, 0, 0
        while True:
            part = encoded[end]
            end += 1
            length |= (part & 127) << shift
            if part < 128:
                break
            shift += 7
        return json.loads(encoded[end:end + length])
    return json.loads(json.loads(encoded)[field.decode()])

def read(d):
    with sqlite3.connect(d.store.as_uri() + "?mode=ro", uri=True, timeout=30) as graph:
        raw = graph.execute("SELECT meta FROM nodes WHERE id=? AND view_gen=0", (file_id,)).fetchone()
        receipt = graph.execute("""SELECT source_fingerprint,accepted FROM generation_contract_boundary_receipt
                             WHERE view_gen=0 AND repo_prefix='repo' AND file_path=?""", (file_id,)).fetchone()
        file_hash = graph.execute("SELECT content_hash FROM files WHERE view_gen=0 AND repo_prefix='repo' AND file_path=?",
                                  (file_id,)).fetchone()
        links = tuple(graph.execute("""SELECT f.text,t.text,e.line FROM edges e
            JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.kind='depends_on_module' AND e.view_gen=0 ORDER BY 1,2,3"""))
    if not raw or not receipt or not file_hash:
        return None
    stamp = contract_stamp(raw[0])
    return stamp["Source"], receipt[0], receipt[1], file_hash[0], links

def observe(d, data, arm, check_stamp=True):
    stamp = hashlib.sha256(data).hexdigest()
    d.wait(lambda: (result := read(d)) is not None and result[1] == stamp and result[2] == 1,
           f"accepted receipt did not advance on {arm}", limit=180)
    state = read(d)
    if check_stamp:
        assert state[0] == stamp, (arm, stamp, state[:4])
    print("SOURCE_RECEIPT", arm, {"stamp_matches": state[0] == stamp, "link_count": len(state[4])}, flush=True)
    return state

def restart(d, binary, label):
    d.stop()
    d.binary = str(binary)
    d.log = (d.root / (label + ".log")).open("w")
    d.p = subprocess.Popen([d.binary, "daemon", "start", "--backend-path", str(d.store),
                          "--http-addr", f"127.0.0.1:{d.port}"],
                         cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL,
                         stdout=d.log, stderr=subprocess.STDOUT)
    probe = urllib.request.Request(f"http://127.0.0.1:{d.port}/v1/health",
                                  headers={"Authorization": "Bearer trial-only"})
    d.wait(lambda: urllib.request.urlopen(probe, timeout=5).status == 200,
           "reopened process did not answer", limit=180)
    d.settle(12)

def write(d, content):
    stage = d.root / "tmp" / "new-manifest"
    stage.write_bytes(content)
    os.replace(stage, d.repo / name)

for arm in ("base", "trial"):
    binary = root / "bin" / arm
    d = Daemon(root / ("state-" + arm), str(root / "released" / "gortex"), 29758,
               [("start", fixture)])
    try:
        restart(d, binary, "after-upgrade")
        before = observe(d, initial, arm + "-upgraded")
        assert len(before[4]) > 100, arm
        write(d, script)
        after = observe(d, script, arm + "-script", check_stamp=arm == "trial")
        assert before[3] != after[3] and before[4] == after[4], (arm, len(before[4]), len(after[4]))
        restart(d, binary, "after-script-restart")
        reopened = observe(d, script, arm + "-script-restart", check_stamp=arm == "trial")
        assert after[4] == reopened[4], arm
        write(d, dependency)
        changed = observe(d, dependency, arm + "-dependency")
        assert changed[4] != reopened[4], arm
    finally:
        if not d.log.closed:
            d.stop()
print("RESULT real TypeORM primary source receipts, links and restart", os.environ["RELEASE"], flush=True)
PYWORKLOAD
python3 -I "$LINK_RUN/manifest.py"
