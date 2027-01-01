#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/checkout-plan-proof"
mkdir -p "$LINK_RUN/bin"
base=5b376c70d453dcd8b198a668fe7b78f033732e32
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
pins=(01574f59bbb2d13386777b57b93eee0a6e0a3f78 aaa842e5917cfc3e7f8a523bbedadd29334acc40 a74b2d7a213a00ba56950e700084b9dd1129cc91)
prs=(3612 3706 3707)
for ix in 0 1 2; do
  n=${prs[$ix]}; pin=${pins[$ix]}
  git fetch -q origin "+refs/pull/$n/head:refs/remotes/pr/$n"
  test "$(git rev-parse refs/remotes/pr/$n)" = "$pin"
  git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
done
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 9966a616f838d69cbd774d99631512cfbbff5499
(
  cd "$LINK_RUN/trial"
  python3 -I - <<'PYGEN'
from pathlib import Path
p=Path("internal/resolver/version.go")
text=p.read_text()
old="const ResolutionSemanticsVersion = 57"
assert text.count(old)==1
p.write_text(text.replace(old,"// Rebind Go arguments to resolved methods and admit supported generated TypeScript configs.\nconst ResolutionSemanticsVersion = 58"))
p=Path("internal/resolver/version_test.go")
text=p.read_text()
old="resolver-57:9ba65e336a3e75e0e39b5644f3faef8e"
assert text.count(old)==1
p.write_text(text.replace(old,"resolver-58:adcf08fba8367f11cf2778bb2af3e1dc"))
p=Path("internal/indexer/extractor_version.go")
s=p.read_text()
before,after=s.split("var extractorRestateVersions = map[string]int{",1)
import re
pattern=r"(?m)^(\s*\"go\":\s+)18, // (.+)$"
after,n=re.subn(pattern,lambda m:m.group(1)+"25, // re-derive argument links from current Go type checking (was: "+m.group(2)+")",after)
assert n==1 and re.search(r"(?m)^\s*\"go\":\s+25,",before)
p.write_text(before+"var extractorRestateVersions = map[string]int{"+after)
PYGEN
  gofmt -w internal/resolver/version.go internal/resolver/version_test.go internal/indexer/extractor_version.go
  git diff --check
  git add internal/resolver/version.go internal/resolver/version_test.go internal/indexer/extractor_version.go
  test "$(git write-tree)" = 3f0dd6ccc25f90e4efa25a12d28bf750b6f41169
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
case "$PART" in 1) release=15;; 2) release=16;; *) exit 2;; esac
export RELEASE_VERSION="$release"
export FIELD_GO_TYPES=1
asset=gortex_linux_amd64.tar.gz
folder="$LINK_RUN/release-$release"
mkdir -p "$folder"
url="https://github.com/zzet/gortex/releases/download/v0.64.$release"
curl -fsSL --retry 2 "$url/$asset" -o "$folder/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$folder/checksums.txt"
(cd "$folder" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
LINK_RELEASE=$(find "$folder" -type f -name gortex -print)
test -x "$LINK_RELEASE"
export LINK_RELEASE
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
cat > "$LINK_RUN/live.py" <<'PYLIVE'
import json, os, subprocess, sys, time, urllib.request
from datetime import datetime, timedelta, timezone
from pathlib import Path
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root = Path(os.environ['LINK_RUN'])
source = root / 'mux'
provider = 'fixture_provider.go'
consumer = 'fixture_consumer.go'
real = 'repo/mux.go::Router.Handle'
probe = f'repo/{provider}::ReviewTarget'
stable = f'repo/{consumer}::ReviewStable'
provider_bytes = b'''package mux

import "net/http"

func ReviewTarget(r *Router) *Route {
    return r.Handle("/review", http.NotFoundHandler())
}
'''
(source / provider).write_bytes(provider_bytes)
(source / consumer).write_text('''package mux

func ReviewStable() {}

func ReviewCallerV0(r *Router) {
    ReviewStable()
    _ = ReviewTarget(r)
}
''')
port = 29904
health = urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization':'Bearer trial-only'})


def start(d, binary):
    d.binary = binary
    d.log = (d.root / 'restarted.log').open('a')
    d.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(d.store), '--http-addr', f'127.0.0.1:{port}'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: urllib.request.urlopen(health,timeout=10).status==200,'upgraded daemon did not answer',limit=120)
    d.settle(8)


def incoming(client, linked, name, strict=True):
    args = {'id':name, 'format':'json', 'depth':1, 'limit':700, 'max_bytes':0, 'view':{'kind':'worktree','path':str(linked)}}
    if strict:
        args.update(require_exact=True, require_fresh=True, freshness_scope='relations', wait_deadline=(datetime.now(timezone.utc)+timedelta(seconds=10)).isoformat())
    response = client.ask('tools/call', {'name':'get_callers','arguments':args}, timeout=18)
    result = response.get('result',{})
    text = ''.join(c.get('text','') for c in result.get('content', []))
    if result.get('isError') or response.get('error') or not text:
        return None,(text or str(response))[:650]
    try:
        body = json.loads(text)
    except ValueError:
        return None,text[:650]
    receipt = {**body.get('freshness',{}), **result.get('_meta',{}).get('freshness',{})}
    if strict and not (receipt.get('exact') is True and receipt.get('fresh') is True and receipt.get('checkout_id')):
        return None,str(receipt)[:600]+' '+text[:150]
    return sorted((e.get('from',''), e.get('to',''), e.get('kind',''), e.get('line',0)) for e in body.get('edges', []) if e.get('to')==name and e.get('kind')=='calls'), receipt


def snapshot(client, linked, stage, edited, missing):
    expected = f'repo/{consumer}::ReviewCallerV{int(edited)}'
    until = time.monotonic() + 100
    detail = None
    while time.monotonic() < until:
        rows, proof = incoming(client, linked, stable)
        detail = rows, proof
        if rows is None or not any(row[0]==expected for row in rows):
            time.sleep(.5)
            continue
        actual, real_proof = incoming(client, linked, real)
        called, test_proof = incoming(client, linked, probe)
        detail = actual, real_proof, called, test_proof
        if actual is None:
            time.sleep(.5)
            continue
        if missing:
            if any(row[0]==probe for row in actual):
                time.sleep(.5)
                continue
            if called is not None and called:
                time.sleep(.5)
                continue
            if called is None and not any(tag in test_proof for tag in ('symbol_not_found','not found','no symbol','unknown symbol')):
                time.sleep(.5)
                continue
            called = []
        elif called is None or not any(row[0]==expected for row in called) or not any(row[0]==probe for row in actual):
            time.sleep(.5)
            continue
        else:
            assert all(p.get('checkout_id')==proof.get('checkout_id') for p in (real_proof,test_proof)), (stage,proof,real_proof,test_proof)
        assert real_proof.get('checkout_id')==proof.get('checkout_id'), (stage,proof,real_proof)
        print('LINKED CHECKOUT',stage,'stable',len(rows),'real provider',len(actual),'probe',len(called),flush=True)
        return rows,actual,called
    raise AssertionError((stage,detail))


def perform(side, seed, label):
    binary = str(root / 'bin' / side)
    run = root / f'{side}-{label}'
    d = Daemon(run, seed, port, [('main', source)])
    client = None
    try:
        linked = run / 'linked'
        d.git('worktree','add','-q','-b','comparison',str(linked))
        if label!='fresh':
            d.stop()
            start(d,binary)
        client=Mcp(linked,binary,d.env,run)
        snapshots = [snapshot(client,linked,label+'-initial',False,False)]
        path = linked / consumer
        args={'path':str(path),'old_string':'func ReviewCallerV0(', 'new_string':'func ReviewCallerV1('}
        err,text=client.tool('edit_file',args,timeout=45)
        assert not err and 'ReviewCallerV1' in path.read_text(),text
        assert 'ReviewCallerV0' in (d.repo / consumer).read_text()
        snapshots.append(snapshot(client,linked,label+'-save',True,False))
        (linked / provider).unlink()
        assert (d.repo / provider).is_file()
        snapshots.append(snapshot(client,linked,label+'-remove',True,True))
        (linked / provider).write_bytes(provider_bytes)
        snapshots.append(snapshot(client,linked,label+'-restore',True,False))
        client.close(); client=None
        d.stop()
        start(d,binary)
        client=Mcp(linked,binary,d.env,run)
        snapshots.append(snapshot(client,linked,label+'-restart',True,False))
        assert snapshots[1] == snapshots[3] == snapshots[4], (label,side,snapshots)
        return snapshots
    finally:
        if client:
            client.close()
        d.stop()


release = os.environ['RELEASE_VERSION']
old = os.environ['LINK_RELEASE']
base = perform('base',old,'release'+release)
trial = perform('trial',old,'release'+release)
assert base==trial,(release,base,trial)
if release=='15':
    assert base == perform('base',str(root/'bin'/'base'),'fresh')
    assert base == perform('trial',str(root/'bin'/'trial'),'fresh')
print('RESULT strict linked mux caller rows, both build arms, from seed',release,flush=True)

PYLIVE
fixture mux gorilla/mux b4617d0b9670ad14039b2739167fd35a60f557c5
python3 -I "$LINK_RUN/live.py"
