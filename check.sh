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
  local share_result=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$share" || share_result=$?
  test "$share_result" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_views.go
  python3 - <<'PYREFVIEW'
from pathlib import Path
import re

path = Path('internal/indexer/ref_views.go')
source = path.read_text()
conflict = r'^<<<<<<< HEAD\n(.*?)^=======\n(.*?)^>>>>>>> f231f8d2ce13eb8cff52d073f3c302fd51a49714\n'


def resolve_hunk(match):
    current, incoming = match.groups()
    if incoming.startswith('\treturn m.building('):
        return incoming
    if current == '\tgeneratedConfigs *tsalias.GeneratedInputs,\n' and incoming == '\tflight *store_sqlite.RefPayloadFlight,\n':
        return current + incoming
    if incoming.startswith('\t\tfinished.result, finished.err = m.runBuild('):
        return incoming.replace('identity, flight)', 'identity, generatedConfigs, flight)')
    if incoming == '\tidentity := GenerationIdentity{\n':
        return current.replace('\treturn GenerationIdentity{\n', incoming)
    if current == '\t}, generated\n' and 'RefPayloadPrefix' in incoming:
        return incoming.replace('return identity\n', 'return identity, generated\n')
    raise SystemExit(f'Unexpected ref-view conflict: {current[:100]!r} / {incoming[:100]!r}')


source, hits = re.subn(conflict, resolve_hunk, source, flags=re.MULTILINE | re.DOTALL)
assert hits == 6 and '<<<<<<<' not in source, hits
for old, new in (
    ('m.runDetached(ctx, req, view, claimed, base, resolved, identity, flight)',
     'm.runDetached(ctx, req, view, claimed, base, resolved, identity, generatedConfigs, flight)'),
    ('m.runDetached(ctx, req, view, build, base, resolved, identity, flight)',
     'm.runDetached(ctx, req, view, build, base, resolved, identity, nil, flight)'),
):
    assert source.count(old) == 1, old
    source = source.replace(old, new)
path.write_text(source)
PYREFVIEW
  git add internal/indexer/ref_views.go
  git diff --cached --check
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge shared ref payloads with generated config identity'
  local result=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge --no-ff --no-commit "$release" || result=$?
  test "$result" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_view_retention.go
  python3 - <<'PY'
from pathlib import Path
p = Path('internal/indexer/ref_view_retention.go')
s = p.read_text()
chosen = '''\t// RetainInactive protects each selector after its last selection.
\t// Any protected selector keeps the shared generation.
'''
other = '''\t// RetainInactive is how long to keep an inactive selector and its
\t// generation, including selectors that never resolved.
'''
conflict = '<<<<<<< HEAD\n' + chosen + '=======\n' + other + '>>>>>>> 618929fb7f33b1ddd976281ada2fe757ac535b0e\n'
assert s.count(conflict) == 1
p.write_text(s.replace(conflict, chosen))
PY
  git add internal/indexer/ref_view_retention.go
  git diff --cached --check
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge dedicated storage retirement with shared ref retention'
  test "$(git rev-parse HEAD^{tree})" = "$schema_tree"
  git merge-base --is-ancestor "$share" HEAD
  git merge-base --is-ancestor "$release" HEAD
}
main=$base
export LINK_RUN="$RUNNER_TEMP/ref-last-consumer"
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
pin=1f920df1e8fcf601d1aaf0f2ea500e1d2ccce105
curl -fsSL --retry 2 "https://codeload.github.com/golang/sync/tar.gz/$pin" -o "$LINK_RUN/source.tgz"
gzip -dc "$LINK_RUN/source.tgz" > "$LINK_RUN/source.tar"
test "$(git get-tar-commit-id < "$LINK_RUN/source.tar")" = "$pin"
mkdir -p "$LINK_RUN/source" "$LINK_RUN/topic"
tar -xf "$LINK_RUN/source.tar" -C "$LINK_RUN/source" --strip-components=1
cp -R "$LINK_RUN/source/." "$LINK_RUN/topic/"
printf '\nfunc graphProbeEquivalentRef(g *Group) (any, error, bool) { return g.Do("validation", func() (any, error) { return 123, nil }) }\n' >> "$LINK_RUN/topic/singleflight/singleflight.go"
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
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_IDLE_CHECKOUT_MINUTES='"'"'1'"'"', GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
        self.git('"'"'init'"'"', '"'"'-q'"'"', '"'"'-b'"'"', '"'"'start'"'"', '"'"'.'"'"')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '"'"'.git'"'"':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('"'"'checkout'"'"', '"'"'-q'"'"', '"'"'-B'"'"', branch)
            self.git('"'"'add'"'"', '"'"'-A'"'"', '"'"'-f'"'"', '"'"'.'"'"')
            self.git('"'"'commit'"'"', '"'"'-qm'"'"', branch)
        self.git('"'"'worktree'"'"', '"'"'add'"'"', '"'"'-q'"'"', '"'"'-b'"'"', '"'"'fixture-reader'"'"', str(root / '"'"'automatic'"'"'), '"'"'probe-tree'"'"')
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
printf '%s' 'from pathlib import Path
import json
import os
import shutil
import sqlite3
import subprocess as sp
import sys
import time

sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
probe = "graphProbeEquivalentRef"


def say(key,*values):
    print(key,json.dumps(values),flush=True)


def sql(d,query):
    with sqlite3.connect(d.store.resolve().as_uri()+"?mode=ro",uri=True,timeout=5) as conn:
        return conn.execute(query).fetchall()


def active_base(d):
    values=sql(d,"SELECT active_generation_id FROM dedicated_graphs")
    assert len(values)==1,values
    return values[0][0]


def read_automatic(d):
    client=Mcp(d.root/"automatic",d.binary,d.env,d.root)
    try:
        error,wire=client.tool("search_symbols",{"query":probe,"limit":8},timeout=35)
        assert not error and probe in wire,wire[:500]
    finally:
        client.close()


for side in ("base","trial"):
    binary = str(root/"bin"/side)
    d=Daemon(root/(side+"-retirement"),binary,29719,[("main",root/"source"),("probe-tree",root/"topic")])
    try:
        read_automatic(d)
        d.wait(lambda: active_base(d),"no committed base for the live automatic checkout",limit=180)
        first=active_base(d)
        say("BASE SERVING",side,first,sql(d,"PRAGMA user_version"))
        d.git("worktree","remove",str(d.root/"automatic"))
        started=time.monotonic()
        released=None
        # Observe both arms through the same retirement horizon.
        for _ in range(90):
            value=active_base(d)
            if not value and released is None:
                released=round(time.monotonic()-started,3)
                say("BASE RELEASED",side,first,released)
            time.sleep(2)
        assert (released is None) == (side=="base"), (side,released,active_base(d))
        before=time.monotonic()
        d.git("worktree","add","-q","--detach",str(d.root/"automatic"),"probe-tree")
        read_automatic(d)
        d.wait(lambda: active_base(d),"no committed base when the automatic checkout returned",limit=180)
        say("BASE RETURNING",side,first,active_base(d),round(time.monotonic()-before,3))
    finally:
        d.stop()
    if side=="trial":
        backup=d.root/"old-binary-check.sqlite"
        with sqlite3.connect(d.store.resolve().as_uri()+"?mode=ro",uri=True) as original, sqlite3.connect(backup) as copy:
            original.backup(copy)
        old=str(root/"bin"/"base")
        result=sp.run([old,"daemon","start","--backend-path",str(backup),"--http-addr","127.0.0.1:29720"],cwd=d.root,env=d.env,
                      stdin=sp.DEVNULL,stderr=sp.STDOUT,stdout=sp.PIPE,text=True,timeout=30)
        assert result.returncode!=0 and ("schema" in result.stdout.lower() or "version" in result.stdout.lower()),result.stdout[-850:]
        say("OLD BINARY REFUSED",result.returncode)
print("RESULT committed base last-consumer release, return, and old binary check passed",flush=True)
' >"$LINK_RUN/last_consumer.py"
python3 -I "$LINK_RUN/last_consumer.py"
