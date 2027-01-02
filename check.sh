#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/caddy-operator-timing" FIELD_GO_TYPES=0 FOLDER=zap
base=6078d189758823ad2288b4295e0da2d58380628e
pin=4c2917e3693bea3eef5b96332089f547b5a52ec4
mkdir -p "$LINK_RUN/bin"
git fetch -q origin +refs/pull/3712/head:refs/remotes/pr/3712
test "$(git rev-parse refs/remotes/pr/3712)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/src-$arm" "$base"; done
git -C "$LINK_RUN/src-trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/src-trial" rev-parse 'HEAD^{tree}')" = d11736be7a2ca516e90c07950d1a82fe423fdc7d
for arm in base trial; do
  (cd "$LINK_RUN/src-$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
done
ln "$LINK_RUN/bin/base" "$LINK_RUN/bin/control"
fixture() {
  local name=$1 repo=$2 pin=$3
  local dest="$LINK_RUN/$name"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$repo/tar.gz/$pin" -o "$dest/source.tar.gz"
  gzip -dc "$dest/source.tar.gz" > "$dest/source.tar"
  test "$(git get-tar-commit-id < "$dest/source.tar")" = "$pin"
  tar -xf "$dest/source.tar" -C "$dest" --strip-components=1 --exclude='source.tar' --exclude='source.tar.gz'
  rm "$dest/source.tar" "$dest/source.tar.gz"
}
fixture caddy caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca
fixture zap uber-go/zap 5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f
grep -q '"go.uber.org/zap"' "$LINK_RUN/caddy/admin.go"
grep -q '^module go.uber.org/zap$' "$LINK_RUN/zap/go.mod"
test ! -e "$LINK_RUN/caddy/.gortex.yaml"
test ! -e "$LINK_RUN/zap/.gortex.yaml"
cat > "$LINK_RUN/portable_links.py" <<'PYLINK'
import json, os, shutil, subprocess, sys, time, urllib.request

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
    def __init__(self, root, binary, port, trees, application):
        self.root, self.binary, self.port, self.store, self.repo = root, binary, port, root / 'store.sqlite', root / os.environ.get('FOLDER', 'repo')
        for d in ('home', 'tmp', self.repo.name):
            (root / d).mkdir(parents=True)
        config_root, drop = str(root / 'home'), ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        self.env.update({k: config_root for k in ('XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env["GORTEX_GO_TYPES"] = os.environ["FIELD_GO_TYPES"]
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
        app = root / 'caddy'
        shutil.copytree(application, app)
        for args in (
                ['init', '-q', '-b', 'main'],
                ['add', '-A', '-f', '.'],
                ['commit', '--quiet', '-m', 'original fixture']):
            subprocess.run(['git', '-c', 'user.name=Validation', '-c', 'user.email=validation@example.invalid', *args],
                           cwd=app, env=self.env, stdout=subprocess.DEVNULL, check=True)
        config = root / 'home' / 'gortex' / 'config.yaml'
        config.parent.mkdir(parents=True, exist_ok=True)
        repos = [{'name': name, 'path': str(path), 'workspace': 'service'}
                 for name, path in (('zap', self.repo), ('caddy', app))]
        config.write_text(json.dumps({'repos': repos}) + '\n')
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


PYLINK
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
cat > "$LINK_RUN/observe.py" <<'PYOBS'
import itertools
import json
import math
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import time
import urllib.request

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ["LINK_RUN"])
primary = root / "caddy"
lib = root / "zap"
caller = "caddy/admin.go"
logger = "zap/logger.go"
new_func = b"""
func validationCrossRepositoryLogger() {
    validationLog := zap.NewNop()
    _ = validationLog.Sync()
}
"""


def graph(d, sql, *params):
    with sqlite3.connect(f"{d.store.resolve().as_uri()}?mode=ro", uri=True, timeout=30) as db:
        return db.execute(sql, params).fetchall()


def file_nodes(d, filename):
    return graph(d, "SELECT count(*) FROM nodes WHERE view_gen=0 AND file_path=? AND kind='file'", filename)[0][0]


def report(d, arm, phase):
    rows = graph(d, """SELECT e.kind, f.text, t.text FROM edges e
        JOIN edge_paths p ON p.key=e.file_key
        JOIN symbol_ids f ON f.key=e.from_key
        JOIN symbol_ids t ON t.key=e.to_key
        WHERE p.text=? AND e.view_gen=0
        AND (e.kind='imports' OR (e.kind='calls' AND f.text LIKE '%::validationCrossRepositoryLogger'))
        ORDER BY e.kind, f.text, t.text""", caller)
    imports = sorted({target for kind, _, target in rows if kind == "imports" and (
        target.startswith("zap/") or "go.uber.org/zap" in target)})
    calls = sorted({target for kind, _, target in rows if kind == "calls"})
    assert imports, (arm, phase, rows)
    print("CADDY FOREIGN", arm, phase, "imports", imports, "calls", calls, flush=True)
    return imports, calls


def reopen(d, binary):
    d.binary = str(binary)
    d.log = (d.root / "stdout.txt").open("a")
    d.p = subprocess.Popen(
        [d.binary, "daemon", "start", "--backend-path", str(d.store), "--http-addr", f"127.0.0.1:{d.port}"],
        cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT,
    )
    def healthy():
        request = urllib.request.Request(f"http://127.0.0.1:{d.port}/v1/health", headers={"Authorization": "Bearer trial-only"})
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.status == 200
    d.wait(healthy, "reopened graph did not answer")
    d.settle(12)


def track_app(d):
    app = d.root / "caddy"
    subprocess.run([d.binary, "track", "--loading-wait", "18m", "--wait", "--wait-timeout", "18m", str(app)],
                   cwd=app, env=d.env, check=True, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: file_nodes(d, caller) > 0, "Caddy admin file was not indexed")
    d.settle(12)
    selected = graph(d, "SELECT file_path, workspace_id FROM nodes WHERE view_gen=0 AND kind='file' AND file_path IN (?,?) ORDER BY file_path", caller, logger)
    print("OPERATOR WORKSPACE FILES", selected, flush=True)
    assert selected == [(caller, 'service'), (logger, 'service')], selected
    return app


def edit_and_wait(d, path, text):
    temp = d.root / "tmp" / "new-source"
    temp.write_bytes(text)
    os.replace(temp, path)
    d.settle(12)


def linked_to_zap(answer):
    return any(target.startswith("zap/") for target in answer[0])



source=primary/'admin.go'
marker_a='func validationCrossRepositoryLoggerA() *zap.Logger { return zap.NewNop() }'
marker_b='func validationCrossRepositoryLoggerB() *zap.Logger { return zap.NewNop() }'
source.write_text(source.read_text()+'\n'+marker_a+'\n')
callee='zap/logger.go::NewNop'


def marker_state(client, expected):
    failed, text=client.tool('get_callers',{'id':callee,'format':'json','max_bytes':0},timeout=30)
    payload=json.loads(text)
    if failed:
        if (payload.get('data') or payload).get('retriable') is True:
            return False
        raise RuntimeError(text[:650])
    names={edge.get('from','').rsplit('::',1)[-1] for edge in payload.get('edges', []) or [] if edge.get('to') == callee}
    seen=names & {'validationCrossRepositoryLoggerA','validationCrossRepositoryLoggerB'}
    return seen == {expected}


def summary(samples):
    ordered=[sorted(row[i] for row in samples) for i in range(2)]
    return {f"{name}_p{pct}_ms": values[math.ceil(len(values)*pct/100)-1]
            for name,values in zip(("ack","visible"),ordered) for pct in (50,95,99)}


def compare(base, other, label):
    before, after=summary(base),summary(other)
    gates={key:after[key]<=max(before[key]*1.10,before[key]+10)
           for key in ("ack_p95_ms","visible_p95_ms")}
    print("OPERATOR CADDY ROTATION",label,len(base),json.dumps(
        {"base":before,"compared":after,"gates":gates}),flush=True)
    return all(gates.values())


daemons={}
clients={}
roles=("base","control","trial")
orders=tuple(itertools.permutations(roles))
all_samples={role:[] for role in roles}
compared={(other, first): {role:[] for role in ("base",other)}
          for other in ("control","trial") for first in ("base",other)}
try:
    for i,role in enumerate(roles):
        daemon=Daemon(root/f"timing-{role}",str(root/"bin"/role),27620+i,[("main",lib)],primary)
        daemons[role]=daemon
        checkout=track_app(daemon)
        clients[role]=(Mcp(checkout,daemon.binary,daemon.env,daemon.root),
                       Mcp(checkout,daemon.binary,daemon.env,daemon.root),checkout/"admin.go")
        assert marker_state(clients[role][1],"validationCrossRepositoryLoggerA"),role
    for index in range(306):
        order=orders[index%len(orders)]
        rows={}
        previous,following=(marker_a,marker_b) if index%2==0 else (marker_b,marker_a)
        expected=f'validationCrossRepositoryLogger{"B" if index%2==0 else "A"}'
        for role in order:
            writer,reader,caller_path=clients[role]
            began=time.monotonic()
            failed,reply=writer.tool("edit_file",{"path":str(caller_path),"old_string":previous,
                                                 "new_string":following},timeout=35)
            ack=(time.monotonic()-began)*1000
            assert not failed and following in caller_path.read_text(),(role,index,reply[:500])
            deadline=began+35
            while not marker_state(reader,expected):
                assert time.monotonic()<deadline,(role,index,"first correct caller not visible")
                time.sleep(.015)
            visible=(time.monotonic()-began)*1000
            rows[role]=(ack,visible)
            if index>=6:
                all_samples[role].append(rows[role])
                print("SAVE CADDY ROTATION",index-6,"/".join(order),role,round(ack,3),round(visible,3),flush=True)
        if index>=6:
            for other in ("control","trial"):
                first="base" if order.index("base")<order.index(other) else other
                for role in ("base",other):
                    compared[other,first][role].append(rows[role])
    gates=[]
    for other in ("control","trial"):
        assert len(all_samples[other])==300
        gates.append(compare(all_samples["base"],all_samples[other],f"{other}-all"))
        for first in ("base",other):
            pair=compared[other,first]
            assert len(pair[other])==150
            gates.append(compare(pair["base"],pair[other],f"{other}-{first}-first"))
    print("RESULT independent 300-save Caddy diagnostic","PASS" if all(gates) else "FAIL",flush=True)
    assert all(gates)
finally:
    for writer,reader,_ in clients.values():
        reader.close()
        writer.close()
    for daemon in daemons.values():
        daemon.stop()
PYOBS
test "$PART" = 1
python3 -I "$LINK_RUN/observe.py"
