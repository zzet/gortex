#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
pin=989ba146aaac699ba3256b294de13753701c3118
export LINK_RUN="$RUNNER_TEMP/scoped-recovery-ordinary"
mkdir -p "$LINK_RUN/bin"
git fetch -q origin +refs/pull/3647/head:refs/remotes/pr/3647
test "$(git rev-parse refs/remotes/pr/3647)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
(
  cd "$LINK_RUN/trial"
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
  python3 -I - "$LINK_RUN/capability.patch" <<'PYPATCH'
from pathlib import Path
import base64, hashlib, sys
payload = base64.b64decode("""ZGlmZiAtLWdpdCBhL2ludGVybmFsL21jcC9jb250cmFjdF9jb3JlX2NhcGFiaWxpdHlfdGFibGVf
dGVzdC5nbyBiL2ludGVybmFsL21jcC9jb250cmFjdF9jb3JlX2NhcGFiaWxpdHlfdGFibGVfdGVz
dC5nbwppbmRleCA2NmE0OWIxOTAuLjY1NmJmZWQ5NiAxMDA2NDQKLS0tIGEvaW50ZXJuYWwvbWNw
L2NvbnRyYWN0X2NvcmVfY2FwYWJpbGl0eV90YWJsZV90ZXN0LmdvCisrKyBiL2ludGVybmFsL21j
cC9jb250cmFjdF9jb3JlX2NhcGFiaWxpdHlfdGFibGVfdGVzdC5nbwpAQCAtMjE2LDYgKzIxNiw3
IEBAIGZ1bmMgY29udHJhY3RDb3JlQ2FwYWJpbGl0eVRhYmxlKCkgW11jb250cmFjdENvcmVDYXBS
b3cgewogCQl7IlJlcG9JbmRleFN0YXRlUmVhZGVyIiwgY2FwT2ZbZ3JhcGguUmVwb0luZGV4U3Rh
dGVSZWFkZXJdLCBjYXBEcm9wcGVkLCBjYXBSZWFzb25CYWNrZW5kfSwKIAkJeyJTdHJ1Y3R1cmFs
SW50ZWdyaXR5QXVkaXRvciIsIGNhcE9mW2dyYXBoLlN0cnVjdHVyYWxJbnRlZ3JpdHlBdWRpdG9y
XSwgY2FwRHJvcHBlZCwgY2FwUmVhc29uQmFja2VuZH0sCiAJCXsiU3RydWN0dXJhbEludGVncml0
eVNuYXBzaG90dGVyIiwgY2FwT2ZbZ3JhcGguU3RydWN0dXJhbEludGVncml0eVNuYXBzaG90dGVy
XSwgY2FwRHJvcHBlZCwgY2FwUmVhc29uQmFja2VuZH0sCisJCXsiUmVwb1dvcmtTdG9yZSIsIGNh
cE9mW2dyYXBoLlJlcG9Xb3JrU3RvcmVdLCBjYXBEcm9wcGVkLCBjYXBSZWFzb25CYWNrZW5kfSwK
IAkJeyJsb2NhbDpSZXBvUHJlZml4ZXMiLCBjYXBPZltjYXBSZXBvUHJlZml4ZXNdLCBjYXBEcm9w
cGVkLCBjYXBSZWFzb25CYWNrZW5kfSwKIAkJeyJsb2NhbDpWaWV3R2VuZXJhdGlvbiIsIGNhcE9m
W3ZpZXdHZW5lcmF0aW9uU2NvcGVkXSwgY2FwRHJvcHBlZCwgImdlbmVyYXRpb24gaWRlbnRpdHkg
b2YgYSBiYWNrZW5kIGhhbmRsZTogcmVhZCBvbiBzLmdyYXBoLCBvciBvbiBhIHN0YWNrIHJvb3Qg
dGhhdCBtdXN0IGJlIHRoZSBzb3VyY2UgaGFuZGxlIGl0c2VsZiJ9LAogCQl7ImxvY2FsOlN5bWJv
bEV4YWN0SGl0c1ZpZXdHZW5lcmF0aW9ucyIsIGNhcE9mW3N0b3JlRXhhY3RUaWVyXSwgY2FwRHJv
cHBlZCwgImFzc2VydGVkIG9ubHkgYWZ0ZXIgYSBjb25jcmV0ZSAqc3RvcmVfc3FsaXRlLlN0b3Jl
IGNoZWNrIn0sCkBAIC0zNjMsNyArMzY0LDYgQEAgZnVuYyBjb250cmFjdENvcmVVbnByb2JlZENh
cGFiaWxpdGllcygpIFtdY29udHJhY3RDb3JlQ2FwTmFtZSB7CiAJCXsiUmVwb05vZGVJZGVudGl0
eVNlcXVlbmNlciIsIGNhcE9mW2dyYXBoLlJlcG9Ob2RlSWRlbnRpdHlTZXF1ZW5jZXJdfSwKIAkJ
eyJSZXBvU2x1Z01pc21hdGNoQ2hlY2tlciIsIGNhcE9mW2dyYXBoLlJlcG9TbHVnTWlzbWF0Y2hD
aGVja2VyXX0sCiAJCXsiUmVwb05vZGVLaW5kSURSZWFkZXIiLCBjYXBPZltncmFwaC5SZXBvTm9k
ZUtpbmRJRFJlYWRlcl19LAotCQl7IlJlcG9Xb3JrU3RvcmUiLCBjYXBPZltncmFwaC5SZXBvV29y
a1N0b3JlXX0sCiAJCXsiUmVzb2x2ZXJOYW1lU2NvcGVGaW5kZXIiLCBjYXBPZltncmFwaC5SZXNv
bHZlck5hbWVTY29wZUZpbmRlcl19LAogCQl7IlNjb3BlQmluZGluZ05vZGVTZXF1ZW5jZXIiLCBj
YXBPZltncmFwaC5TY29wZUJpbmRpbmdOb2RlU2VxdWVuY2VyXX0sCiAJCXsiU2NvcGVkQ3Jvc3NS
ZXBvQ2FuZGlkYXRlcyIsIGNhcE9mW2dyYXBoLlNjb3BlZENyb3NzUmVwb0NhbmRpZGF0ZXNdfSwK""")
assert hashlib.sha256(payload).hexdigest() == "91858fef90c80566bc228da545755fcc46553a6c5ff22fe580b2560a308c7ed1"
Path(sys.argv[1]).write_bytes(payload)
PYPATCH
  git apply --index "$LINK_RUN/capability.patch"
  git diff --cached --check
  test "$(git write-tree)" = 1afb13b4f613740a4b4ae32c0d7b714a8f6bb211

)
uname -sm
go version
for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
done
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
import json, math, os, statistics, sys, time
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root=Path(os.environ['"'"'LINK_RUN'"'"'])
src=root/'"'"'grpc-go'"'"'
go_path='"'"'credentials/credentials.go'"'"'
file=src/go_path
assert file.is_file()
sentinel='"'"'func GateOrdinarySDK() int { return 8001 }'"'"'
added='"'"'func GateNewSDKName() int { return 8002 }'"'"'
file.write_text(file.read_text()+'"'"'\n'"'"'+sentinel+'"'"'\n'"'"')
consumer=src/'"'"'community_review'"'"'/'"'"'use.go'"'"'
consumer.parent.mkdir()
consumer.write_text('"'"'package review\n\nimport "google.golang.org/grpc/credentials"\n\n'"'"'
                    '"'"'func UseAdded() int { return credentials.GateNewSDKName() }\n'"'"'
                    '"'"'func KeepControl() int { return credentials.GateOrdinarySDK() }\n'"'"')
importer_count=sum('"'"'"google.golang.org/grpc/credentials"'"'"' in line.read_text(errors='"'"'replace'"'"') for line in src.rglob('"'"'*.go'"'"'))
print('"'"'FIXTURE source importers'"'"',importer_count,flush=True)
assert importer_count >= 25,importer_count


def hit(client,symbol,witness):
    ident=f'"'"'repo/{go_path}::{symbol}'"'"'
    err,raw=client.tool('"'"'get_callers'"'"',{'"'"'id'"'"':ident,'"'"'format'"'"':'"'"'json'"'"',**active_view})
    if err:
        if any(reason in raw for reason in ('"'"'view_building'"'"','"'"'overlay_building'"'"','"'"'stale_checkout'"'"')):
            return False,None
        raise RuntimeError(raw[:700])
    data=json.loads(raw)
    return any(edge.get('"'"'from'"'"','"'"''"'"').endswith(f'"'"'/community_review/use.go::{witness}'"'"') and edge.get('"'"'to'"'"')==ident
               for edge in data.get('"'"'edges'"'"',[])), data.get('"'"'freshness'"'"',{}).get('"'"'actual_view'"'"')


def in_linked(outcome,expected):
    matched,view=outcome
    return matched==expected and bool(view) and view.startswith('"'"'worktree:'"'"')


def change(client,linked,before,after,probe):
    start=time.monotonic()
    err,raw=client.tool('"'"'edit_file'"'"',{'"'"'path'"'"':str(linked/go_path),'"'"'old_string'"'"':before,'"'"'new_string'"'"':after},timeout=120)
    ack=1000*(time.monotonic()-start)
    assert not err,raw[:800]
    deadline=time.monotonic()+80
    while time.monotonic()<deadline:
        if probe():
            return [ack,1000*(time.monotonic()-start)]
        time.sleep(0.01)
    raise RuntimeError('"'"'current linked-worktree answer did not arrive'"'"')


def read_value(client,value):
    args={'"'"'id'"'"':f'"'"'repo/{go_path}::GateOrdinarySDK'"'"',**active_view}
    err,raw=client.tool('"'"'get_symbol_source'"'"',args)
    return not err and f'"'"'return {value}'"'"' in raw


arms=[]
for index,side in enumerate(('"'"'base'"'"','"'"'base'"'"','"'"'base'"'"','"'"'trial'"'"','"'"'trial'"'"','"'"'base'"'"')):
    binary=str(root/'"'"'bin'"'"'/side)
    d=Daemon(root/f'"'"'arm-{index}-{side}'"'"',binary,29633,[('"'"'main'"'"',src)])
    client=None
    try:
        linked=d.root/'"'"'linked'"'"'
        d.git('"'"'worktree'"'"','"'"'add'"'"','"'"'-q'"'"','"'"'-b'"'"','"'"'comparison'"'"',str(linked))
        client=Mcp(linked,binary,d.env,d.root)
        active_view={}
        assert hit(client,'"'"'GateOrdinarySDK'"'"','"'"'KeepControl'"'"')[0]
        assert not hit(client,'"'"'GateNewSDKName'"'"','"'"'UseAdded'"'"')[0]
        active_view={'"'"'view'"'"':{'"'"'kind'"'"':'"'"'worktree'"'"','"'"'path'"'"':str(linked)},'"'"'require_exact'"'"':True}
        regular=[]
        for n in range(8002,8128):
            sample=change(client,linked,f'"'"'return {n-1} }}'"'"',f'"'"'return {n} }}'"'"',lambda: read_value(client,n))
            if n>8007: regular.append(sample)
        additive=[]
        unchanged='"'"'func GateOrdinarySDK() int { return 8127 }'"'"'
        for step in range(65):
            val=change(client,linked,unchanged,unchanged+'"'"'\n\n'"'"'+added,
                       lambda: in_linked(hit(client,'"'"'GateNewSDKName'"'"','"'"'UseAdded'"'"'),True))
            assert hit(client,'"'"'GateOrdinarySDK'"'"','"'"'KeepControl'"'"')[0]
            change(client,linked,unchanged+'"'"'\n\n'"'"'+added,unchanged,
                   lambda: in_linked(hit(client,'"'"'GateNewSDKName'"'"','"'"'UseAdded'"'"'),False))
            if step>=5: additive.append(val)
        arm={'"'"'side'"'"':side,'"'"'regular'"'"':regular,'"'"'additive'"'"':additive}
        arms.append(arm)
        print('"'"'ARM'"'"',index,json.dumps(arm),flush=True)
    finally:
        if client is not None: client.close()
        d.stop()


def p95(items,metric):
    return sorted(item[metric] for item in items)[math.ceil(len(items)*0.95)-1]


for seq in (2,4):
    b,p=sorted(arms[seq:seq+2],key=lambda a:a['"'"'side'"'"'])
    report={}
    for phase in ('"'"'regular'"'"','"'"'additive'"'"'):
        x,y=[[p95(arm[phase],k) for k in (0,1)] for arm in (b,p)]
        report[phase]={'"'"'main_p95_ms'"'"':x,'"'"'candidate_p95_ms'"'"':y,
                       '"'"'readback_median_ms'"'"':[statistics.median(sample[1] for sample in arm[phase]) for arm in (b,p)],
                       '"'"'pass'"'"':all(trial<=1.10*base or trial-base<=10 for base,trial in zip(x,y))}
    print('"'"'PAIR'"'"',seq//2,json.dumps(report),flush=True)
controls=[]
for arm in (arms[0], arms[1]):
    controls.append({'"'"'regular_p95_ms'"'"':[p95(arm['"'"'regular'"'"'],k) for k in (0,1)],
                     '"'"'additive_p95_ms'"'"':[p95(arm['"'"'additive'"'"'],k) for k in (0,1)]})
print('"'"'CONTROL MAIN MAIN'"'"',json.dumps(controls),flush=True)
print('"'"'RESULT all linked readbacks current'"'"',flush=True)
' >"$LINK_RUN/importers.py"
fixture grpc-go grpc/grpc-go bd239854f0ab7f1ee63457d47f7c1d2675e1f736
python3 -I "$LINK_RUN/importers.py" | tee "$LINK_RUN/benchmark.log"
python3 -I - "$LINK_RUN/benchmark.log" <<'PYGATE'
import json
from pathlib import Path
import sys

lines = Path(sys.argv[1]).read_text().splitlines()
arms = [json.loads(line.split(" ", 2)[2]) for line in lines if line.startswith("ARM ")]
pairs = [json.loads(line.split(" ", 2)[2]) for line in lines if line.startswith("PAIR ")]
assert len(arms) == 6 and len(pairs) == 2
assert all(len(arm["regular"]) == 120 and len(arm["additive"]) == 60 for arm in arms)
control, = [json.loads(line.removeprefix("CONTROL MAIN MAIN ")) for line in lines if line.startswith("CONTROL MAIN MAIN ")]
gates = {}
for metric in ("regular_p95_ms", "additive_p95_ms"):
    gates[metric] = [
        max(a,b) <= max(min(a,b)*1.10, min(a,b)+10)
        for a,b in zip(control[0][metric], control[1][metric])
    ]
compared = [all(cell["pass"] for cell in pair.values()) for pair in pairs]
print("PRESET controls", json.dumps(gates), "candidate orders", compared, flush=True)
if not (all(all(values) for values in gates.values()) and all(compared)):
    sys.exit(1)
print("RESULT all ordinary and additive save timing gates passed", flush=True)
PYGATE
