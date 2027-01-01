#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/rust-real-grouped-imports"
mkdir -p "$LINK_RUN/bin"
base=f61be71d052554861484ff128a841c49ec5aea80
pin=f8d44b30cf44b4d3e9efd6a84b037ce3b73f9b77
git fetch -q origin +refs/pull/3722/head:refs/remotes/pr/3722
test "$(git rev-parse refs/remotes/pr/3722)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
(
  cd "$LINK_RUN/trial"
  test "$(git rev-parse HEAD^{tree})" = f0eeb79a8d114bf33463931ae7dc9de807d11e82
  python3 -I - <<'PYVERSION'
import re
from pathlib import Path

p=Path('internal/indexer/extractor_version.go')
s=p.read_text()
before, after=s.split('var extractorRestateVersions = map[string]int{',1)
pattern=r'(?m)^(\s*"rust":\s+)19, // (.+)$'
after,n=re.subn(pattern,lambda m:m.group(1)+'20, // re-derive grouped import and platform-alternative call links (was: '+m.group(2)+')',after)
assert n==1 and re.search(r'(?m)^\s*"rust":\s+20,',before)
p.write_text(before+'var extractorRestateVersions = map[string]int{'+after)
for name, old, new in (
 ('internal/resolver/version.go','const ResolutionSemanticsVersion = 58','// Rebind Rust calls through grouped imports and conditional declarations.\nconst ResolutionSemanticsVersion = 59'),
 ('internal/resolver/version_test.go','resolver-58:adcf08fba8367f11cf2778bb2af3e1dc','resolver-59:1f341ebffca9931e0ce4eeb4c118f22b'),
):
 p=Path(name); text=p.read_text(); assert text.count(old)==1;p.write_text(text.replace(old,new,1))
PYVERSION
  gofmt -w internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
  git add internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
  git diff --cached --check
  test "$(git write-tree)" = 05681df3e090ab69162680a4017e852ecb8d51df
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)

for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
release=current
export RELEASE_VERSION="$release" FIELD_GO_TYPES=1 LINK_RELEASE="$LINK_RUN/bin/base"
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
cat > "$LINK_RUN/rust.py" <<'PYRUST'
import json, os, re, sqlite3, subprocess, sys, time, urllib.request
from pathlib import Path
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ['LINK_RUN'])
project = os.environ['PROJECT']
release = os.environ['RELEASE_NUMBER']
source = root / project
old = os.environ['LINK_RELEASE']
port = 29915
waiting = urllib.request.Request(f'http://127.0.0.1:{port}/v1/health',headers={'Authorization':'Bearer trial-only'})

if project == 'axum':
    owner = 'examples/compression/src/tests.rs'
    provider = 'examples/compression/src/main.rs'
    edited = owner
    name = 'app'
    real_text = (source / edited).read_text()
    assert real_text.count('use tower::ServiceExt;') == 1 and 'use super::*;' in real_text
    change = real_text.replace('use tower::ServiceExt;', 'use tower::{app, ServiceExt};',1)
    wanted_lines = {i for i,line in enumerate(real_text.splitlines(),1) if 'app().oneshot(' in line}
    assert len(wanted_lines)==8
elif project == 'ripgrep':
    owner = 'crates/globset/src/lib.rs'
    provider = 'crates/globset/src/pathutil.rs'
    edited = provider
    name = 'normalize_path'
    real_text = (source / edited).read_text()
    pattern = r'(?ms)^#\[cfg\(not\(unix\)\)\]\npub\(crate\) fn normalize_path\(.*?^}\n'
    change, n = re.subn(pattern,'// alternate provider removed in fixture\n',real_text,count=1)
    assert n==1 and real_text.count('fn normalize_path(')==2 and change.count('fn normalize_path(')==1
    wanted_lines = {665}
else:
    owner = ''
    provider = 'tokio/src/util/blocking_check.rs'
    edited = provider
    name = 'check_socket_for_blocking'
    real_text = (source / edited).read_text()
    pattern = r'(?ms)^#\[cfg\(not\(unix\)\)\]\n#\[allow\(unused_variables\)\]\npub\(crate\) fn check_socket_for_blocking<.*?^}\n'
    change, n = re.subn(pattern,'// alternate provider removed in fixture\n',real_text,count=1)
    assert n==1 and real_text.count('fn check_socket_for_blocking<')==2 and change.count('fn check_socket_for_blocking<')==1
    wanted_lines = set()


def reopen(d,binary):
    d.binary=binary
    d.log=(d.root/'stdout.txt').open('a')
    d.p=subprocess.Popen([binary,'daemon','start','--backend-path',str(d.store),'--http-addr',f'127.0.0.1:{port}'],cwd=d.root,env=d.env,stdin=subprocess.DEVNULL,stdout=d.log,stderr=subprocess.STDOUT)
    d.wait(lambda:urllib.request.urlopen(waiting,timeout=10).status==200,'upgraded daemon did not answer',limit=130)
    d.settle(10)


def rows(d):
    with sqlite3.connect(d.store.resolve().as_uri()+'?mode=ro',uri=True,timeout=30) as db:
        return set(db.execute("""SELECT f.text,t.text,e.line,coalesce(e.origin,'')
            FROM edges e JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.kind='calls' AND e.view_gen=0"""))


def matches(rows):
    def contains(row):
        caller,target,line,_=row
        if project=='tokio':
            return f'::{name}' in target and caller.startswith('repo/tokio/src/') and not caller.startswith('repo/'+provider)
        return caller.startswith('repo/'+owner+'::') and line in wanted_lines and f'::{name}' in target
    return {row for row in rows if contains(row)}


def validate(kind,stage,snapshot):
    picked=matches(snapshot)
    good={row for row in picked if row[1].startswith('repo/'+provider+'::'+name)}
    unrelated={row for row in picked if row[1].startswith('repo/') and row not in good}
    if kind=='trial':
        assert not unrelated,(project,stage,sorted(unrelated)[:15])
        if stage=='delete' or (project=='axum' and stage=='edited'):
            assert not good,(project,stage,sorted(good)[:15])
        elif project=='axum':
            assert {row[2] for row in good}==wanted_lines,(project,stage,sorted(picked)[:15])
        elif project=='ripgrep':
            assert len(good)==1,(project,stage,sorted(picked)[:15])
            assert all(row[3]==('ast_resolved' if stage=='edited' else '') for row in good), (project,stage,sorted(good))
        else:
            assert len(good)==6,(project,stage,sorted(picked)[:15])
            assert all(row[3]==('ast_resolved' if stage=='edited' else '') for row in good), (project,stage,sorted(good))
    print('RUST WITNESS',json.dumps({'project':project,'release':release,'build':kind,'stage':stage,'known_correct':len(good),'wrong_named_source':len(unrelated),'rows':sorted(picked)[:22]}),flush=True)
    return good


def life(d,arm,binary,label):
    signals={}
    def sample(stage):
        signal=rows(d)
        validate(arm,stage,signal)
        signals[stage]=signal
    path=d.repo/edited
    declared=d.repo/provider
    contents=declared.read_bytes()
    assert path.read_text()==real_text
    sample('startup')
    path.write_text(real_text+'\n// Unrelated project save.\n')
    d.settle(8)
    sample('ordinary')
    path.write_text(change)
    d.settle(10)
    sample('edited')
    path.write_text(real_text)
    d.settle(10)
    sample('restored')
    declared.unlink()
    d.settle(10)
    sample('delete')
    declared.write_bytes(contents)
    d.settle(10)
    sample('returned')
    d.stop()
    reopen(d,binary)
    sample('restart')
    return signals


def compare(base,trial,label):
    for state in base:
        drop=base[state]-trial[state]
        added=trial[state]-base[state]
        selected=matches(drop)|matches(added)
        unrelated_drop=drop-selected
        unrelated_add=added-selected
        qualified={'ast_resolved','lsp_resolved','lsp_dispatch','registry'}
        lost=sorted(row for row in unrelated_drop if row[3] in qualified)
        gained=sorted(row for row in unrelated_add if row[3] in qualified)
        print('RUST WHOLE CALLS',json.dumps({'project':project,'release':release,'case':label,'state':state,'dropped':len(drop),'added':len(added),'outside_witness_confirmed_lost':len(lost),'outside_witness_confirmed_gained':len(gained),'lost_examples':lost[:30],'gained_examples':gained[:30]}),flush=True)


def committed_rust_version(d):
    with sqlite3.connect(d.store.resolve().as_uri()+'?mode=ro', uri=True, timeout=30) as db:
        saved=db.execute("SELECT extractor_versions FROM repo_index_state WHERE view_gen=0 AND repo_prefix='repo'").fetchone()
    return json.loads(saved[0])["rust"]


for label in ['official','fresh'] if release=='15' else ['official']:
    series={}
    for side in ('base','trial') if release=='15' else ('trial','base'):
        binary=str(root/'bin'/side)
        d=Daemon(root/(label+'-'+side),old if label=='official' else binary,port,[('snapshot',source)])
        try:
            if label=='official':
                assert committed_rust_version(d)==19
                d.stop()
                reopen(d,binary)
                assert committed_rust_version(d)==(20 if side=='trial' else 19)
                print('RUST CURRENT STORE EXTRACTOR',project,side,committed_rust_version(d),flush=True)
            series[side]=life(d,side,binary,label)
        finally:
            d.stop()
    compare(series['base'],series['trial'],label)
print('RESULT real Rust ordinary-save, guarded-import, restoration and restart observations for',project,release,flush=True)

PYRUST
case "$PART" in
  1|4) export PROJECT=axum; fixture axum tokio-rs/axum 6627d33b94464b7393b243dc6ed6d928e4a2e4e7;;
  2|5) export PROJECT=ripgrep; fixture ripgrep BurntSushi/ripgrep 496a9db8afade4e21334133af92fabff15f7cf4e;;
  3|6) export PROJECT=tokio; fixture tokio tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9;;
esac
export RELEASE_NUMBER="$release"
python3 -I "$LINK_RUN/rust.py"
