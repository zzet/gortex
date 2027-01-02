#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-manifest-binding-released"
mkdir -p "$LINK_RUN/bin"
base=9d91a7adf35118872ff21bcab53ddddbec48410f
pin=fba4eacb890e1789a73d146e12ac2a256925f5f0
git fetch -q origin +refs/pull/3724/head:refs/remotes/pr/3724
test "$(git rev-parse refs/remotes/pr/3724)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 0e328d2d6f0e1b94163d1d7a4f9b9b9ebe6d7efd
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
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
printf '%s' 'from pathlib import Path
import json
import math
import os
import shutil
import sqlite3
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
project = sys.argv[1]
relative = "admin.go" if project == "caddy" else "internal/grpctest/tlogger.go"
fixture = root / project
source = fixture / relative
text = source.read_text()
if project == "luarocks":
    start = "lfs.chdir = function(d) -- luacheck: ignore"
    renamed = "lfs.graphTimingDisabledChdir = function(d) -- luacheck: ignore"
    old = start + "\n   graphTimingMarker()"
    new = renamed + "\n   graphTimingMarkerDisabled()"
    marker = "local function graphTimingMarker() return 7 end\nlocal function graphTimingMarkerDisabled() return 8 end\n"
    assert text.count(start) == 1
    source.write_text(text.replace(start, marker + old, 1))
else:
    old = "func graphTimingCaller() int { return graphTimingMarker() }"
    new = "func graphTimingCaller() int { return graphTimingMarkerDisabled() }"
    source.write_text(text + "\nfunc graphTimingMarker() int { return 7 }\nfunc graphTimingMarkerDisabled() int { return 8 }\n" + old + "\n")


def marker_state(reader, expected):
    callee = "repo/" + relative + "::graphTimingMarker"
    error, text = reader.tool("get_callers", {"id": callee, "format": "json"}, timeout=20)
    data = json.loads(text)
    if error:
        if data.get("retriable") and data.get("error_code") == "projection_superseded":
            return False
        raise RuntimeError(text[:650])
    callers = ("lfs.chdir", "lfs.graphTimingDisabledChdir") if project == "luarocks" else ("graphTimingCaller",)
    found = any(e.get("to") == callee and (e.get("from") or "").endswith(callers) for e in data.get("edges", []))
    return found == expected


def registration_visible(daemon, expected):
    if project != "luarocks":
        return None
    callee = "repo/" + relative + "::lfs.chdir"
    with sqlite3.connect(daemon.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=30) as graph:
        rows = graph.execute("""SELECT f.text,e.line FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                 JOIN symbol_ids t ON t.key=e.to_key WHERE e.kind='"'"'calls'"'"' AND e.view_gen=0 AND t.text=?
                 AND (f.text LIKE '"'"'%/fs_spec.lua::%'"'"' OR f.text LIKE '"'"'%/tools_spec.lua::%'"'"')""", (callee,)).fetchall()
    count = len(set(rows) & {("repo/spec/unit/fs_spec.lua::chdir", 18), ("repo/spec/unit/tools_spec.lua::change_dir", 16)})
    return count == (2 if expected else 0)


def run(arm, pair):
    case = root / f"case-{arm}-{pair}"
    daemon = Daemon(case, str(root / "bin" / arm), 29675, [("main", fixture)])
    writer = reader = None
    try:
        writer = Mcp(daemon.repo, daemon.binary, daemon.env, daemon.root)
        reader = Mcp(daemon.repo, daemon.binary, daemon.env, daemon.root)
        assert marker_state(reader, True), (project, arm, "initial marker call is missing")
        samples, registration_misses = [], 0
        for i in range(26):
            remove = i % 2 == 0
            before, after = (old, new) if remove else (new, old)
            path = daemon.repo / relative
            started = time.monotonic()
            failed, report = writer.tool("edit_file", {"path":str(path), "old_string":before, "new_string":after}, timeout=35)
            ack = (time.monotonic() - started) * 1000
            assert not failed and path.read_text().count(after) == 1, (i, report[:350])
            end = started + 30
            while time.monotonic() < end and not marker_state(reader, not remove):
                time.sleep(.015)
            assert time.monotonic() < end, (project, arm, i, "common save witness was not visible")
            visible = (time.monotonic() - started) * 1000
            correct = registration_visible(daemon, not remove)
            if arm == "trial" and correct is False:
                while time.monotonic() < end and registration_visible(daemon, not remove) is False:
                    time.sleep(.025)
                correct = registration_visible(daemon, not remove)
            if i >= 2:
                samples.append((ack,visible))
                registration_misses += correct is False
                print("SAVE",project,pair,arm,i,round(ack,3),round(visible,3),correct,flush=True)
        rank = math.ceil(.95 * len(samples)) - 1
        return {"ack_p95_ms":sorted(s[0] for s in samples)[rank],
                "correct_readback_p95_ms":sorted(s[1] for s in samples)[rank],
                "registration_misses":registration_misses}
    finally:
        for client in (reader,writer):
            if client:
                client.close()
        daemon.stop()
        shutil.rmtree(case)

qualified = True
for pair,order in [(0,("base","control")),(1,("base","trial")),(2,("trial","base"))]:
    values = {arm:run(arm,pair) for arm in order}
    before, after = values["base"], values["control" if pair==0 else "trial"]
    gates = {key:after[key]<=max(1.10*before[key],before[key]+10) for key in ("ack_p95_ms","correct_readback_p95_ms")}
    correct = pair==0 or after["registration_misses"]==0
    qualified &= all(gates.values()) and correct
    print("PAIR",project,pair,json.dumps({"base":before,"compared":after,"gates":gates,"registration_correct":correct}),flush=True)
print("RESULT",project,"PASS" if qualified else "FAIL",flush=True)
assert qualified
' >"$LINK_RUN/store_workload.py"
case "$PART" in
  1) project=caddy; fixture "$project" caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca;;
  2) project=grpc; fixture "$project" grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a;;
  *) exit 2;;
esac
python3 -I "$LINK_RUN/store_workload.py" "$project"
case "$PART" in
  1) export RELEASE=15 MANIFEST_MODE=module;;
  2) export RELEASE=15 MANIFEST_MODE=workspace;;
  3) export RELEASE=16 MANIFEST_MODE=module;;
  4) export RELEASE=16 MANIFEST_MODE=workspace;;
  *) exit 2;;
esac
asset=gortex_linux_amd64.tar.gz
folder="$LINK_RUN/release"
mkdir -p "$folder"
url="https://github.com/zzet/gortex/releases/download/v0.64.$RELEASE"
curl -fsSL --retry 2 "$url/$asset" -o "$folder/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$folder/checksums.txt"
(cd "$folder" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
LINK_RELEASE=$(find "$folder" -type f -name gortex -print -quit)
test -x "$LINK_RELEASE"
export LINK_RELEASE FIELD_GO_TYPES=1
fixture caddy-fixture/caddy caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca
fixture caddy-fixture/provider-a/zap uber-go/zap fcf8ee58669e358bbd6460bef5c2ee7a53c0803a
fixture caddy-fixture/provider-b/zap uber-go/zap 7b755a3910491932656b01f2013b8bf41e74d4e8
cat > "$LINK_RUN/lifecycle.py" <<'PYLIFE'
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
import urllib.request

sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root=Path(os.environ["LINK_RUN"])
fixture=root/"caddy-fixture"
mode=os.environ["MANIFEST_MODE"]
release=os.environ["RELEASE"]
module=(fixture/"caddy/go.mod").read_text()
assert "replace go.uber.org/zap" not in module
workspace=next(line for line in module.splitlines() if line.startswith("go "))+"\n\nuse ./caddy\n"
manifest="go.work" if mode=="workspace" else "caddy/go.mod"
(fixture/"go.work").write_text(workspace)
prefix=(workspace+"\nreplace go.uber.org/zap => ./" if mode=="workspace"
        else module+"\nreplace go.uber.org/zap => ../")
for provider in ("a","b"):
    assert (fixture/f"provider-{provider}/zap/field.go").is_file()
versions={provider:prefix+f"provider-{provider}/zap\n" for provider in ("a","b")}
(fixture/manifest).write_text(versions["a"])


def compiler_provider(checkout, expected):
    p=subprocess.run(["go","list","-m","-json","go.uber.org/zap"],cwd=checkout/"caddy",
                     env={**os.environ,"GOWORK":str(checkout/"go.work"),"GOTOOLCHAIN":"local"},
                     capture_output=True,text=True,timeout=90,check=True)
    selected=Path(json.loads(p.stdout)["Replace"]["Dir"]).resolve()
    assert selected==(checkout/f"provider-{expected}/zap").resolve(),(expected,str(selected))


def restart(daemon,binary):
    daemon.stop()
    daemon.binary=str(binary)
    daemon.log=(daemon.root/"reopen.log").open("a")
    daemon.p=subprocess.Popen([daemon.binary,"daemon","start","--backend-path",str(daemon.store),
                               "--http-addr",f"127.0.0.1:{daemon.port}"],
                              cwd=daemon.root,env=daemon.env,stdin=subprocess.DEVNULL,
                              stdout=daemon.log,stderr=subprocess.STDOUT)
    health=urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health",
                                  headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda:urllib.request.urlopen(health,timeout=4).status==200,"upgraded daemon unavailable",limit=120)
    daemon.settle(10,limit=900)


def visible(client, checkout, provider, linked):
    target=f"repo/provider-{provider}/zap/field.go::String"
    args={"id":target,"format":"json","max_bytes":0}
    if linked:
        args.update(view={"kind":"worktree","path":str(checkout)},require_exact=True)
    error,text=client.tool("get_callers",args,timeout=35)
    if error:
        payload=json.loads(text)
        detail=payload.get("data") or payload
        if detail.get("retriable") or detail.get("retryable"):
            return None
        if detail.get("error_code") in ("symbol_not_found","not_found"):
            return False
        raise RuntimeError(text[:600])
    return any(edge.get("to")==target and edge.get("from","").split("::",1)[0].endswith("/caddy/admin.go")
               for edge in json.loads(text).get("edges",[]))


def check(d, c, checkout, expected, state, *, linked=True, required=True):
    compiler_provider(checkout,expected)
    other="a" if expected=="b" else "b"
    began=time.monotonic()
    last=None
    while time.monotonic()-began<75:
        selected=visible(c,checkout,expected,linked)
        previous=visible(c,checkout,other,linked)
        last=(selected,previous)
        if last==(True,False):
            break
        if not required and None not in last and time.monotonic()-began>20:
            break
        time.sleep(.1)
    matched=last==(True,False)
    print("RELEASE CADDY GO ROUTE",release,mode,state,expected,last,matched,
          round(time.monotonic()-began,3),flush=True)
    if required:
        assert matched,(state,expected,last)
    return matched


for arm in ("base","trial"):
    binary=root/"bin"/arm
    daemon=Daemon(root/("release-"+arm),os.environ["LINK_RELEASE"],29657,[("start",fixture)])
    worktree=daemon.root/"linked"
    client=None
    try:
        restart(daemon,binary)
        daemon.git("worktree","add","-q","-b","manifest-view",str(worktree))
        client=Mcp(worktree,str(binary),daemon.env,daemon.root)
        check(daemon,client,worktree,"a",arm+"-release-upgrade")
        (worktree/manifest).write_text(versions["b"])
        check(daemon,client,worktree,"b",arm+"-dirty-binding",required=(arm=="trial"))
        (worktree/manifest).write_text(versions["a"])
        check(daemon,client,worktree,"a",arm+"-dirty-restore")
        (worktree/manifest).write_text(versions["b"])
        subprocess.run(["git","-C",str(worktree),"-c","user.name=Validation","-c","user.email=validation@example.invalid",
                        "-c","commit.gpgsign=false","commit","-qam","Change local Zap replacement"],
                       check=True,stdout=subprocess.DEVNULL)
        check(daemon,client,worktree,"b",arm+"-committed-binding",required=(arm=="trial"))
        client.close()
        client=None
        restart(daemon,binary)
        client=Mcp(worktree,str(binary),daemon.env,daemon.root)
        check(daemon,client,worktree,"b",arm+"-restart",required=(arm=="trial"))
        client.close()
        client=Mcp(daemon.repo,str(binary),daemon.env,daemon.root)
        check(daemon,client,daemon.repo,"a",arm+"-primary-control",linked=False)
    finally:
        if client:
            client.close()
        daemon.stop()

fresh_fixture=root/"fresh-caddy-fixture"
shutil.copytree(fixture,fresh_fixture)
(fresh_fixture/manifest).write_text(versions["b"])
fresh = Daemon(root/"fresh",str(root/"bin"/"trial"),29657,[("start",fresh_fixture)])
client=Mcp(fresh.repo,fresh.binary,fresh.env,fresh.root)
try:
    check(fresh,client,fresh.repo,"b","fresh-trial",linked=False)
finally:
    client.close()
    fresh.stop()
print("RESULT released Caddy tracked and linked manifest lifecycle",release,mode,flush=True)
PYLIFE
python3 -I "$LINK_RUN/lifecycle.py"
