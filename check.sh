#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/erlang-emqx-linked-replay"
mkdir -p "$LINK_RUN/bin"
base=a3932c91ef162af746d79add4e4d28024e7fd89f
pin=e24affdbc5dceb22db58b1db98c694a0a51dca5b
git fetch -q origin +refs/pull/3595/head:refs/remotes/pr/3595
test "$(git rev-parse refs/remotes/pr/3595)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 0015cc4a7276785dfe9652d12af0fec5afacf559
(cd "$LINK_RUN/trial" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/trial" ./cmd/gortex/)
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
cat > "$LINK_RUN/portable_links.py" <<'PYLINK'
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
cat > "$LINK_RUN/compare.py" <<'PYCMP'
import collections, json, os, pathlib, pickle, re, selectors, shutil, sqlite3, subprocess, sys, time, urllib.request
sys.path.insert(0, str(pathlib.Path(__file__).parent)); a = sys.argv[1:]
import portable_links as L
from mcp_client import Mcp
X = pathlib.Path(os.environ['LINK_RUN']); name, ext, port = a[0], tuple(a[2].split(',')), int(a[3]); progs = [p.split('=',1) for p in a[4:]]
OLD = progs[0][1]; src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '.git').exists()
root = X / f'run-{name}'; assert not root.exists(); root.mkdir(); t0 = time.time()
say = lambda *x: print(time.strftime('%H:%M:%S'), name, *x, flush=True)
d = L.Daemon(root, OLD, port, [('one', src)])
def q(s):
    c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
    try: return c.execute(s).fetchall()
    finally: c.close()
def busy():  # processor seconds of the daemon so far
    t = subprocess.run(['ps', '-o', 'cputime=', '-p', str(d.p.pid)], capture_output=True, text=True).stdout.strip()
    return sum(float(x) * 60 ** i for i, x in enumerate(reversed(t.split(':')))) if t else 0
def rest():
    t, good, last = time.time(), 0, busy()
    while good < 8:  # 12 s without owed work, with an index and with less than 0.15 s processor time per step
        assert time.time() - t < 900 and d.p.poll() is None, 'work still owed or daemon gone'
        time.sleep(1.5); now = busy()
        try: owed = [r[0] for r in q('SELECT passes FROM repo_work_outstanding')]; n = q('SELECT count(*) FROM edges WHERE view_gen=0')[0][0]
        except sqlite3.Error: owed, n = ['?'], 0
        good = good + 1 if not owed and n and now - last < 0.15 else 0; last = now
    return None
def start(binary):
    d.binary = binary; d.log = open(d.root / 'stdout.txt', 'a')
    d.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(d.store), '--http-addr', f'127.0.0.1:{port}'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: d.store.exists() and urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'no answer')
    return rest()
def clear(): [p.unlink() for p in d.root.glob('store.sqlite*')]



checkout=root/'linked'
prefix='repo/apps/emqx/src/'
caller=prefix+'emqx_broker.erl::do_dispatch'
target=prefix+'emqx.erl::is_running'
control=prefix+'emqx_broker.erl::do_dispatch2'


def line_control(state, visible):
    client=Mcp(checkout,d.binary,d.env,d.root)
    params={'id':caller,'depth':1,'limit':200,'format':'json','max_bytes':0,
            'view':{'kind':'worktree','path':str(checkout)},'require_exact':True,'require_fresh':True}
    until=time.monotonic()+540
    last='no attempted answer'
    try:
        while time.monotonic()<until:
            failed,reply=client.tool('get_call_chain',params,timeout=45)
            last=reply
            if not failed:
                value=json.loads(reply)
                freshness=value.get('freshness') or value.get('_meta',{}).get('freshness',{})
                actual=freshness.get('actual_view','')
                outgoing={edge.get('to') for edge in value.get('edges', []) or [] if edge.get('from')==caller}
                if actual.startswith('worktree:') and freshness.get('exact') is True and control in outgoing and (target in outgoing)==visible:
                    say('EMQX LINKED',state,sorted(item for item in outgoing if item),freshness)
                    return
            time.sleep(.5)
        raise AssertionError((state,visible,last[:900]))
    finally:
        client.close()


try:
    d.git('worktree','add','-q','-b','validation/emqx-linked',str(checkout))
    edited=checkout/'apps/emqx/src/emqx_broker.erl'
    edited.write_bytes(edited.read_bytes()+b'\n% committed linked layer witness\n')
    d.git('-C',str(checkout),'add','apps/emqx/src/emqx_broker.erl')
    d.git('-C',str(checkout),'commit','-qm','linked EMQX source edit')
    line_control('committed-delta',True)
    edited.write_bytes(edited.read_bytes()+b'\n% ordinary linked save\n')
    line_control('dirty-save',True)
    callee=checkout/'apps/emqx/src/emqx.erl'
    parked=root/'parked-emqx.erl'
    callee.rename(parked)
    try:
        line_control('physical-delete',False)
    finally:
        parked.rename(callee)
    line_control('physical-restore',True)
    d.stop()
    start(progs[0][1])
    line_control('restarted',True)
finally:
    d.stop()
say('RESULT exact linked EMQX views preserve the qualified call through commit replay, save, physical delete and restore, and restart')
PYCMP
test "$PART" = 1
export FIELD_GO_TYPES=0
fixture emqx emqx/emqx b9b90797fb8c3067b918a29b52a7ea3c6d634595
python3 -I "$LINK_RUN/compare.py" emqx "$LINK_RUN/emqx" .erl 29726 trial="$LINK_RUN/bin/trial"
