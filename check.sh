#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/incomplete-scope"
mkdir -p "$LINK_RUN/bin"
base=9b34505bd31df60cee09075f279316e9e8cafcda
pin=b87e3fa4790d145c0078a8c2231f2b93c4ecb3ec
git fetch -q origin +refs/pull/3647/head:refs/remotes/pr/3647
test "$(git rev-parse refs/remotes/pr/3647)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 878fec9b68cfe5752437a07fc9e68d6d62a6838e
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
cat > "$LINK_RUN/portable_links.py" <<'FIXTUREPY'
import json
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
        config_file = root / 'home' / 'gortex' / 'config.yaml'
        config_file.parent.mkdir()
        repos = ['repos:']
        for name in ('alpha','beta'):
            repo_path = root / name
            assert (repo_path / '.git').is_dir(), repo_path.name
            repos.append(f'  - path: {json.dumps(str(repo_path))}')
            repos.append(f'    name: {name}')
            repos.append('    workspace: repair-check')
        config_file.write_text('\n'.join(repos)+'\n')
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
FIXTUREPY
cat > "$LINK_RUN/mcp_client.py" <<'FIXTUREPY'
from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors):
        self.err = open(errors / f'mcp-{time.monotonic_ns()}.err', 'wb')
        self.p = subprocess.Popen([str(exe), 'mcp', '--proxy'], cwd=cwd, env={**scope, 'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
                                  encoding='utf-8', errors='replace', bufsize=1)
        self.n, self.got = 0, queue.Queue()
        threading.Thread(target=self.read, daemon=True).start()
        self.ask('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'gate-test', 'version': '1.0'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if isinstance(m, dict) and 'method' not in m:
                self.got.put(m)

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '\n')
        self.p.stdin.flush()

    def ask(self, method, params, timeout=90):
        self.n += 1
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = self.got.get(timeout=1)
            except queue.Empty:
                if self.p.poll() is not None:
                    break
                continue
            if m.get('id') == self.n:
                return m
        return {'error': {'message': 'no answer in time', 'exit': self.p.poll()}}

    def tool(self, name, args, timeout=90, require_fresh_receipt=False):
        m = self.ask('tools/call', {'name': name, 'arguments': args}, timeout)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        t = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')
        if require_fresh_receipt and not r.get('isError'):
            parsed = r.get('structuredContent', {})
            if t:
                try:
                    parsed = json.loads(t)
                except ValueError:
                    pass
            fresh = r.get('_meta', {}).get('freshness', {}) or parsed.get('freshness', {})
            if fresh.get('fresh') is not True:
                return True, 'freshness receipt not current: ' + json.dumps(fresh)
        return bool(r.get('isError')), t or json.dumps(r.get('structuredContent', r))

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.close()
FIXTUREPY
cat > "$LINK_RUN/incomplete.py" <<'FIXTUREPY'
import urllib.request
from pathlib import Path
import json, os, shutil, sqlite3, subprocess, sys, time
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root=Path(os.environ['LINK_RUN'])
os.environ['FOLDER']='alpha'
alpha=root/'source'
alpha.mkdir()
conf='workspace: repair-check\n'
(alpha/'.gortex.yaml').write_text(conf)
(alpha/'go.mod').write_text('module example.test/alpha\n\ngo 1.24\n\nrequire example.test/beta v0.0.0\nreplace example.test/beta => ../beta\n')
(alpha/'alpha.go').write_text('package alpha\n\nimport "example.test/beta"\n\nfunc AlphaCaller() { beta.BetaTarget() }\n')


def measure(tool, args):
    t0=time.monotonic()
    err, raw=client.tool(tool,{**args,'format':'json'},timeout=150)
    return err,raw,round(1000*(time.monotonic()-t0),2)


def warning(raw):
    return {'incomplete':'index_incomplete' in raw,'raw_disk_failure':'simulated validation failure' in raw}


def search(scope, symbol):
    err,raw,ms=measure('search_symbols',{'query':symbol,'repo':scope,'limit':10})
    return {'ms':ms,'found':not err and f'::{symbol}' in raw,'error':err,**warning(raw),'sample':raw[:520]}


def callers(scope):
    err,raw,ms=measure('get_callers',{'id':'beta/beta.go::BetaTarget','repo':scope})
    return {'ms':ms,'error':err,**warning(raw),'sample':raw[:520]}


for side in ('trial',):
    binary=str(root/'bin'/side)
    scoped_root=root/("fixture-"+side)
    scoped_root.mkdir()
    beta=scoped_root/'beta'
    beta.mkdir()
    (beta/'.gortex.yaml').write_text(conf)
    (beta/'go.mod').write_text('module example.test/beta\n\ngo 1.24\n')
    (beta/'beta.go').write_text('package beta\n\nfunc BetaTarget() {}\nfunc BetaCaller() { BetaTarget() }\n')
    subprocess.run(['git','init','-q','-b','main'],cwd=beta,check=True)
    subprocess.run(['git','add','.'],cwd=beta,check=True)
    subprocess.run(['git','-c','user.name=Validation','-c','user.email=validation@example.invalid','commit','-qm','Fixture'],cwd=beta,check=True)
    d=Daemon(scoped_root,binary,29619,[('main',alpha)])
    client=None
    try:
        d.settle(7)
        with sqlite3.connect(d.store,timeout=30) as fixture_store:
            print('SCOPED REPOS',side,fixture_store.execute('SELECT DISTINCT repo_prefix FROM nodes ORDER BY repo_prefix').fetchall(),flush=True)
        client=Mcp(d.repo,binary,d.env,d.root)
        request={'path':str(d.repo)}
        err,text,init_ms=measure('index_repository',request)
        assert not err,text
        before=search('alpha','AlphaCaller')
        assert before['found'] and not before['incomplete'],before
        beta_before=search('beta','BetaTarget')
        assert beta_before['found'] and not beta_before['incomplete'],beta_before
        with sqlite3.connect(d.store, timeout=30) as fixture_store:
            assert fixture_store.execute("SELECT count(*) FROM nodes WHERE repo_prefix='alpha'").fetchone()[0] > 0
            fixture_store.execute("""CREATE TRIGGER validation_block_alpha BEFORE INSERT ON nodes
                 WHEN NEW.repo_prefix='alpha' BEGIN SELECT RAISE(ABORT, 'simulated validation failure'); END""")
        try:
            err,text,fail_ms=measure('index_repository',request)
            assert err,text
            failed=search('alpha','AlphaCaller')
            wide=callers('*')
            narrow=search('beta','BetaTarget')
            with sqlite3.connect(d.store, timeout=30) as fixture_store:
                pending=fixture_store.execute("SELECT kind,phase FROM repo_work_outstanding WHERE repo_prefix='alpha'").fetchall()
            print('RETRACK durable before stop', pending, flush=True)
            assert any(row[0]=='retrack_in_progress' for row in pending),pending
            client.close()
            client=None
            d.stop()
            seed=scoped_root/"restart-seed"
            seed.mkdir()
            for path in scoped_root.glob("store.sqlite*"):
                shutil.copy2(path,seed/path.name)
            restart_results={}
            for arm in ("base","trial"):
                for path in scoped_root.glob("store.sqlite*"):
                    path.unlink()
                for path in seed.iterdir():
                    shutil.copy2(path,scoped_root/path.name)
                current=str(root/"bin"/arm)
                d.binary=current
                d.log=(d.root/("reopen-"+arm+".log")).open("w")
                d.p=subprocess.Popen([current,'daemon','start','--backend-path',str(d.store),'--http-addr','127.0.0.1:29619'],
                                     cwd=d.root,env=d.env,stdin=subprocess.DEVNULL,stdout=d.log,stderr=subprocess.STDOUT)
                health_request=urllib.request.Request('http://127.0.0.1:29619/v1/health',headers={'Authorization':'Bearer trial-only'})
                d.wait(lambda: urllib.request.urlopen(health_request,timeout=3).status==200,'restarted daemon did not answer',limit=180)
                d.settle(12,limit=300)
                answers={}
                for cwd in (d.repo,beta):
                    client=Mcp(cwd,current,d.env,d.root)
                    try:
                        answers[cwd.name]=(search("alpha","AlphaCaller"),callers("*"),search("beta","BetaTarget"))
                    finally:
                        client.close()
                        client=None
                restart_results[arm]=answers
                print("RETRACK RESTART",arm,json.dumps(answers),flush=True)
                if arm=="base":
                    d.stop()
            trial=restart_results["trial"]
            base=restart_results["base"]
            for cwd in trial:
                for a,b in zip(trial[cwd],base[cwd]):
                    assert not (a["raw_disk_failure"] and not b["raw_disk_failure"]), (cwd,a,b)
            print("RETRACK RESTART BASELINE CONTROL",json.dumps(restart_results),flush=True)
            client=Mcp(beta,binary,d.env,d.root)

        finally:
            with sqlite3.connect(d.store,timeout=30) as fixture_store:
                fixture_store.execute('DROP TRIGGER validation_block_alpha')
        err,text,restore_ms=measure('index_repository',request)
        recovered=search('alpha','AlphaCaller')
        print("RETRACK AFTER CLEAR",err,recovered,flush=True)
        if err:
            print("RESULT exact restart differential captured; after-clear route held",flush=True)
            continue
        print('RESULT',side,json.dumps(dict(before=before,failed=failed,narrow=narrow,wide=wide,recovered=recovered,
                                 healthy_rebuild_ms=init_ms,failure_ack_ms=fail_ms,rebuild_ms=restore_ms)),flush=True)
        assert not failed['found'] and narrow['found'] and not narrow['incomplete'], (failed,narrow)
        assert recovered['found'] and not recovered['incomplete'],recovered
        if side=='trial':
            assert failed['incomplete'] and wide['incomplete'] and not failed['raw_disk_failure'],(failed,wide)
    finally:
        if client is not None: client.close()
        if not d.log.closed: d.stop()
FIXTUREPY
python3 -I "$LINK_RUN/incomplete.py"
