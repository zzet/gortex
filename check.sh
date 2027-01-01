#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/route-provider-replay"
mkdir -p "$LINK_RUN"
test "$(git rev-parse HEAD^)" = 5229fe292a31c25e694decf83f4da476fd2c3b33
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=a57c9f777e68059f5d1985b7ccb519c57bc726fe
git fetch -q origin +refs/pull/3676/head:refs/remotes/pr/3676
test "$(git rev-parse refs/remotes/pr/3676)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 71f48d23b79a30637fda97aba4f29ec1fd6988fb
python3 -I - "$LINK_RUN/trial/internal/indexer/contract_dependency_inputs.go" <<'PYVERSION'
from pathlib import Path
import sys
file = Path(sys.argv[1])
old = 'const contractExtractionPolicyVersion = "contract-extraction-v1"'
new = 'const contractExtractionPolicyVersion = "contract-extraction-v2"'
source = file.read_text()
assert source.count(old) == 1
file.write_text(source.replace(old, new))
PYVERSION
test "$(git -C "$LINK_RUN/trial" diff --name-only)" = internal/indexer/contract_dependency_inputs.go
git -C "$LINK_RUN/trial" diff --check
test -z "$(gofmt -l "$LINK_RUN/trial/internal/indexer/contract_dependency_inputs.go")"
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/gortex-$side" ./cmd/gortex/)
done
test "$PART" = 1
fixture() {
  local name=$1 source=$2 rev=$3
  local dest="$LINK_RUN/$name"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$source/tar.gz/$rev" -o "$dest/source.tgz"
  gzip -dc "$dest/source.tgz" > "$dest/source.tar"
  test "$(git get-tar-commit-id < "$dest/source.tar")" = "$rev"
  tar -xf "$dest/source.tar" -C "$dest" --strip-components=1 --exclude=source.tar --exclude=source.tgz
  rm "$dest/source.tar" "$dest/source.tgz"
}
if [ "$PART" = 2 ]; then
  fixture flask miguelgrinberg/Flask-SocketIO 5b2b529ee7e4e17e715df82b9dea44673f5dadbe
  fixture gin gin-gonic/gin 83c3daf63456e7c05774e27678c345cad2f11a8d
fi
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
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
repo = root / "fixture"

def put(name, text):
    item = repo / name
    item.parent.mkdir(parents=True, exist_ok=True)
    item.write_text(text)

put("go.mod", "module example.com/route-diagnostics\n\ngo 1.27.3\n")
put("runlog.py", """class RunLog:
    def emit(self, event_type, **payload):
        print(event_type, payload)

    def start(self):
        self.emit("TRACE_STARTED", kind="local_log")
""")
put("sockets.py", """from socketio import Server

server = Server()

def announce_status():
    server.emit("socket_ready", {"ok": True})
""")
put("data/delete_test.go", """package data

import (
    "sync"
    "testing"
)

func TestRemoval(t *testing.T) {
    records := &sync.Map{}
    remove := func(path string) {
        records.Delete(path)
    }
    remove("transient cache record")
}
""")
put("lookup/find_test.go", """package lookup

import "testing"

func TestLookup(t *testing.T) {
    const path = "/records/test-only-path"
    t.Log(path)
}
""")
put("web/routes.go", """package web

import "net/http"

func respond(w http.ResponseWriter, _ *http.Request) {
    w.WriteHeader(http.StatusNoContent)
}

func Router() *http.ServeMux {
    mux := http.NewServeMux()
    mux.HandleFunc("DELETE /controls/purge", respond)
""" + "".join(f'"'"'    mux.HandleFunc("GET /catalog/{i:03d}", respond)\n'"'"' for i in range(157)) +
"""    return mux
}
""")

subprocess.run(["gofmt", "-w", str(repo)], check=True)
subprocess.run(["go", "test", "./..."], cwd=repo, check=True)

if os.environ["PART"] == "2":
    import shutil
    shutil.rmtree(repo)
    repo.mkdir()
    for name in ("flask","gin"):
        shutil.copytree(root/name,repo/name)
    tracked=[("fixtures",repo)]
    sense="flask/test_socketio.py"
    token="error testing"
else:
    tracked=[("fixtures",repo)]
    sense="sockets.py"
    token="socket_ready"

import time
import urllib.request

def reopen(d, binary):
    d.binary=binary
    d.log=(d.root/"restart.out").open("a")
    d.p=subprocess.Popen([binary,"daemon","start","--backend-path",str(d.store),
                          "--http-addr",f"127.0.0.1:{d.port}"],cwd=d.root,env=d.env,
                         stdin=subprocess.DEVNULL,stdout=d.log,stderr=subprocess.STDOUT)
    url=f"http://127.0.0.1:{d.port}/v1/health"
    d.wait(lambda: urllib.request.urlopen(urllib.request.Request(url,headers={"Authorization":"Bearer trial-only"}),timeout=5).status==200,
           "upgraded daemon did not answer",limit=180)
    d.settle(5)

def keys(rows):
    return {(r.get("method"),r.get("path") or r.get("route"),r.get("file") or r.get("file_path"),r.get("line")) for r in rows}

def load(d, stage, predicate=lambda rows: bool(rows)):
    deadline=time.monotonic()+120
    last=""
    with_client=Mcp(d.repo,d.binary,d.env,d.root)
    try:
        while time.monotonic()<deadline:
            error, data=with_client.tool("analyze",{"kind":"routes","format":"json","output":{"max_bytes":500000}},timeout=10)
            if not error:
                decoded=json.loads(data)
                rows=decoded.get("routes",[])
                if rows and predicate(rows):
                    result=keys(rows)
                    sample=[row for row in rows if any(v in str(row.get("path") or row.get("route"))
                                                     for v in (token,"TRACE_STARTED","/records/test-only-path","/controls/purge"))]
                    print("ROUTES",stage,len(rows),decoded.get("_truncated_by_budget"),json.dumps(sample[:8]),flush=True)
                    assert not decoded.get("_truncated_by_budget"),stage
                    return result
            last=data[:450]
            time.sleep(2)
        raise RuntimeError((stage,last))
    finally:
        with_client.close()

def contains(rows, value):
    return any(value in str(r.get("path") or r.get("route")) for r in rows)

def exercise(side, release=None):
    phase="fresh" if release is None else "up"+str(release)
    actual=str(root/f"gortex-{side}")
    d=Daemon(root/f"{side}-{phase}",actual if release is None else os.environ[f"LINK_RELEASE{release}"],
             29690,tracked)
    try:
        if release is not None:
            d.stop()
            reopen(d,actual)
        first=load(d,f"{side}/{phase}")
        if release is not None:
            return {phase:first}
        changed=d.repo/sense
        original=changed.read_text()
        assert token in original
        replacement=token+" edited"
        at=original.index("emit("+chr(34)+token+chr(34))
        old_line=original[original.rfind("\n",0,at)+1:original.find("\n",at)]
        assert old_line and original.count(old_line)==1
        m=Mcp(d.repo,d.binary,d.env,d.root)
        try:
            error,report=m.tool("edit_file",{"path":str(changed),"old_string":old_line,
                                "new_string":old_line.replace(token,replacement)},timeout=150)
            assert not error,report[:1000]
        finally:
            m.close()
        saved=load(d,f"{side}/save",lambda rows: contains(rows,replacement))
        changed.unlink()
        absent=load(d,f"{side}/delete",lambda rows:not contains(rows,token))
        changed.write_text(original)
        restored=load(d,f"{side}/restore",lambda rows: contains(rows,token) and not contains(rows,replacement))
        d.stop()
        reopen(d,actual)
        reset=load(d,f"{side}/restart",lambda rows: contains(rows,token))
        return {phase:first,"save":saved,"delete":absent,"restore":restored,"restart":reset}
    finally:
        d.stop()

def warmed_upgrade():
    base = str(root / "gortex-base")
    trial = str(root / "gortex-trial")
    d = Daemon(root / "warmed-main-store", base, 29690, tracked)
    try:
        original = load(d, "main/cold")
        d.stop()
        reopen(d, trial)
        reused = load(d, "trial/warmed-main-store")
        return original, reused
    finally:
        d.stop()

def check_fresh_candidate():
    trial = str(root / "gortex-trial")
    d = Daemon(root / "new-trial-store", trial, 29690, tracked)
    try:
        return load(d, "trial/new-store")
    finally:
        d.stop()

original, reused = warmed_upgrade()
fresh = check_fresh_candidate()
wrong = {"/records/test-only-path", "ws::TRACE_STARTED"}
def false_routes(rows):
    return {item[1] for item in rows} & wrong
print("WARM ROUTE CHECK main", sorted(false_routes(original)), flush=True)
print("WARM ROUTE CHECK upgrade", sorted(false_routes(reused)), flush=True)
print("WARM ROUTE CHECK fresh", sorted(false_routes(fresh)), flush=True)
assert false_routes(original) == wrong, original
assert not false_routes(fresh), fresh
assert reused == fresh, (sorted(reused-fresh,key=str), sorted(fresh-reused,key=str))
print("RESULT current main store refreshes the same routes as the fresh candidate", flush=True)
' >"$LINK_RUN/qualify_routes.py"
python3 -I -u "$LINK_RUN/qualify_routes.py"
