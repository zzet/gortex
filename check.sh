#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/importer-name-reach"
mkdir -p "$LINK_RUN/bin"
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=9ae5f86e7e1dc87e879caff245b5ad5005220bb5
git fetch -q origin +refs/pull/3645/head:refs/remotes/pr/3645
test "$(git rev-parse refs/remotes/pr/3645)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 76ac9f50944fb37a399758c4c56403ee1747cf86
python3 -I - "$LINK_RUN/resolver-version.patch" <<'VERSIONPATCH'
import base64, hashlib, sys
from pathlib import Path

patch = base64.b64decode("ZGlmZiAtLWdpdCBhL2ludGVybmFsL3Jlc29sdmVyL3ZlcnNpb24uZ28gYi9pbnRlcm5hbC9yZXNvbHZlci92ZXJzaW9uLmdvCmluZGV4IGM0YjQxZTczYy4uNzk1YzFiMmRhIDEwMDY0NAotLS0gYS9pbnRlcm5hbC9yZXNvbHZlci92ZXJzaW9uLmdvCisrKyBiL2ludGVybmFsL3Jlc29sdmVyL3ZlcnNpb24uZ28KQEAgLTE5Niw3ICsxOTYsOCBAQCBpbXBvcnQgKAogLy8gUnVzdCBTZWxmIHJlY2VpdmVycyByZXRhaW4gdGhlaXIgbmFtZWQgaW1wbGVtZW50YXRpb24gdHlwZXMuCiAvLyBMdWEgbW9kdWxlIGNhbGxzIGZvbGxvdyByZXF1aXJlIGFsaWFzZXMgYW5kIHJlc29sdmUgYWdhaW4gd2hlbiBhIHNhdmVkCiAvLyBmaWxlIHJlc3RvcmVzIHRoZSBtZW1iZXIgcmVnaXN0cmF0aW9uLgotY29uc3QgUmVzb2x1dGlvblNlbWFudGljc1ZlcnNpb24gPSA1NQorLy8gU2F2ZWQgd29ya3RyZWUgZGVjbGFyYXRpb25zIHJlZGVyaXZlIHRoZSBpbXBvcnRlcnMgdGhhdCB1c2UgdGhlbS4KK2NvbnN0IFJlc29sdXRpb25TZW1hbnRpY3NWZXJzaW9uID0gNTYKIAogLy8gcmVzb2x2ZXJWZXJzaW9uRG9tYWluIHZlcnNpb25zIHRoZSBFTkNPRElORyBiZWxvdywgbm90IHRoZSBjb250cmFjdC4gVHdvCiAvLyBmaW5nZXJwcmludHMgdGhhdCBkaXNhZ3JlZSBhYm91dCBob3cgdGhlIHByZWltYWdlIGlzIHJlbmRlcmVkIG11c3Qgbm90IGJlCmRpZmYgLS1naXQgYS9pbnRlcm5hbC9yZXNvbHZlci92ZXJzaW9uX3Rlc3QuZ28gYi9pbnRlcm5hbC9yZXNvbHZlci92ZXJzaW9uX3Rlc3QuZ28KaW5kZXggNDdiNGQ4ZDIwLi45OTNjN2NkNDIgMTAwNjQ0Ci0tLSBhL2ludGVybmFsL3Jlc29sdmVyL3ZlcnNpb25fdGVzdC5nbworKysgYi9pbnRlcm5hbC9yZXNvbHZlci92ZXJzaW9uX3Rlc3QuZ28KQEAgLTIzLDcgKzIzLDcgQEAgaW1wb3J0ICgKIC8vIGFuZCBzYXkgd2hpY2ggaW4gdGhlIGNvbW1pdCBtZXNzYWdlLiBBIGRpZmYgdGhhdCBjaGFuZ2VzIHRoaXMgbGluZSBhbmQKIC8vIG5vdGhpbmcgZWxzZSBpbiBpbnRlcm5hbC9yZXNvbHZlciBpcyB0aGUgc2lnbmFsIHRoYXQgc29tZXRoaW5nIHJlLWtleWVkCiAvLyBldmVyeSBjYWNoZWQgZ2VuZXJhdGlvbiBieSBhY2NpZGVudC4KLWNvbnN0IHJlc29sdmVyVmVyc2lvbkdvbGRlbiA9ICJyZXNvbHZlci01NTowZWU5MzQ4OWQ3MWY2MDVjMzYyNDk1YWFkODkzZWNkOSIKK2NvbnN0IHJlc29sdmVyVmVyc2lvbkdvbGRlbiA9ICJyZXNvbHZlci01NjpkYzZjNzM4YmI4MjZkY2YwOTk5NzM4N2U2NDBhMWQ4ZiIKIAogZnVuYyBUZXN0UmVzb2x2ZXJWZXJzaW9uSXNQaW5uZWQodCAqdGVzdGluZy5UKSB7CiAJaWYgZ290IDo9IFZlcnNpb24oKTsgZ290ICE9IHJlc29sdmVyVmVyc2lvbkdvbGRlbiB7Cg==")
assert hashlib.sha256(patch).hexdigest() == "e616a2026f325918320ff51c000defff895b012238814a69bedc42e9a43ef69a"
Path(sys.argv[1]).write_bytes(patch)
VERSIONPATCH
git -C "$LINK_RUN/trial" apply --index --check "$LINK_RUN/resolver-version.patch"
git -C "$LINK_RUN/trial" apply --index "$LINK_RUN/resolver-version.patch"
git -C "$LINK_RUN/trial" diff --cached --check
test "$(git -C "$LINK_RUN/trial" write-tree)" = 56f1bbdc7d39b9a23d4e17f401ccab1450368030
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
for release in 15 16; do
  download="$LINK_RUN/release$release"
  asset=gortex_linux_amd64.tar.gz
  mkdir -p "$download"
  prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
  curl -fsSL --retry 2 "$prefix/$asset" -o "$download/$asset"
  curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$download/checksums.txt"
  (cd "$download" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
  binary=$(find "$download" -type f -name gortex -print)
  test -x "$binary"
  printf -v "LINK_RELEASE$release" '%s' "$binary"
  export "LINK_RELEASE$release"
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
import json, os, subprocess, sys, time, urllib.request
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
from mcp_client import Mcp

root=Path(os.environ['"'"'LINK_RUN'"'"'])
src=root/'"'"'grpc-go'"'"'
producer='"'"'community_review/producer'"'"'
consumer='"'"'community_review/consumer'"'"'
old="type Active = Original"
replacement="""type Active = Added

type Added struct{}

func (Added) Size() int { return 9 }
"""
files={
    producer+'"'"'/original.go'"'"': '"'"'package producer\n\ntype Original struct{}\n\nfunc (Original) Size() int { return 7 }\n'"'"',
    producer+'"'"'/alias.go'"'"': '"'"'package producer\n\n'"'"'+old+'"'"'\n'"'"',
    producer+'"'"'/bridge.go'"'"': '"'"'package producer\n\nfunc Current() Active { return Active{} }\n'"'"',
    consumer+'"'"'/use.go'"'"': '"'"'package consumer\n\nimport . "google.golang.org/grpc/community_review/producer"\n\nfunc ReviewUse() int { return Current().Size() }\n'"'"',
}
for path,text in files.items():
    f=src/path
    f.parent.mkdir(parents=True,exist_ok=True)
    f.write_text(text)


def reporter(client, ident):
    req={'"'"'id'"'"':ident,'"'"'format'"'"':'"'"'json'"'"'}
    failed,text=client.tool('"'"'get_callers'"'"',req,timeout=90)
    if failed:
        return {'"'"'caller'"'"':False,'"'"'error'"'"':text[:440]}
    return {'"'"'caller'"'"':consumer+'"'"'/use.go::ReviewUse'"'"' in text, '"'"'sample'"'"':text[:440]}


def sample(client):
    return {name:reporter(client,ident) for name,ident in (
        ('"'"'original'"'"',f'"'"'repo/{producer}/original.go::Original.Size'"'"'),
        ('"'"'added'"'"',f'"'"'repo/{producer}/alias.go::Added.Size'"'"'),
    )}


for side in ('"'"'base'"'"','"'"'trial'"'"'):
    binary=str(root/'"'"'bin'"'"'/side)
    release='"'"'15'"'"' if os.environ['"'"'PART'"'"']=='"'"'1'"'"' else '"'"'16'"'"'
    released=os.environ['"'"'LINK_RELEASE'"'"'+release]
    d=Daemon(root/(side+'"'"'-linked'"'"'),released,29633,[('"'"'main'"'"',src)])
    d.stop()
    d.binary=binary
    d.log=open(d.root/'"'"'stdout.txt'"'"','"'"'a'"'"')
    d.p=subprocess.Popen([binary,'"'"'daemon'"'"','"'"'start'"'"','"'"'--backend-path'"'"',str(d.store),'"'"'--http-addr'"'"','"'"'127.0.0.1:29633'"'"'],
                         cwd=d.root,env=d.env,stdin=subprocess.DEVNULL,stdout=d.log,stderr=subprocess.STDOUT)
    url='"'"'http://127.0.0.1:29633/v1/health'"'"'
    request=urllib.request.Request(url,headers={'"'"'Authorization'"'"':'"'"'Bearer trial-only'"'"'})
    d.wait(lambda:urllib.request.urlopen(request,timeout=10).status==200,'"'"'upgraded daemon did not answer'"'"')
    d.settle(20)
    client=None
    try:
        linked=d.root/'"'"'linked'"'"'
        d.git('"'"'worktree'"'"','"'"'add'"'"','"'"'-q'"'"','"'"'-b'"'"','"'"'comparison'"'"',str(linked))
        client=Mcp(linked,binary,d.env,d.root)
        initial=sample(client)
        print('"'"'INITIAL'"'"',side,json.dumps(initial),flush=True)
        assert initial['"'"'original'"'"']['"'"'caller'"'"'],initial
        path=linked/(producer+'"'"'/alias.go'"'"')
        failed,text=client.tool('"'"'edit_file'"'"',{'"'"'path'"'"':str(path),'"'"'old_string'"'"':old,'"'"'new_string'"'"':replacement})
        assert not failed,(text[:800],path.name)
        assert replacement in path.read_text()
        assert old in (d.repo/(producer+'"'"'/alias.go'"'"')).read_text()
        deadline=time.monotonic()+75
        kept={}
        while time.monotonic()<deadline:
            kept=sample(client)
            if kept['"'"'added'"'"']['"'"'caller'"'"'] and not kept['"'"'original'"'"']['"'"'caller'"'"']: break
            time.sleep(2)
        print('"'"'LINKED AFTER ADD'"'"',side,json.dumps(kept),flush=True)
        client.close(); client=None
    finally:
        if client is not None: client.close()
        d.stop()
    (src/(producer+'"'"'/alias.go'"'"')).write_text('"'"'package producer\n\n'"'"'+replacement)
    fresh=Daemon(root/(side+'"'"'-fresh'"'"'),binary,29633,[('"'"'main'"'"',src)])
    client=None
    try:
        client=Mcp(fresh.repo,binary,fresh.env,fresh.root)
        actual=sample(client)
        print('"'"'FRESH AFTER ADD'"'"',side,json.dumps(actual),flush=True)
        expected = {"original":False, "added":True}
        for state, result in (("saved", kept), ("fresh", actual)):
            assert all("error" not in entry for entry in result.values()), (side,release,state,result)
            assert {key: entry["caller"] for key, entry in result.items()} == expected, (side,release,state,result)
    finally:
        if client is not None: client.close()
        fresh.stop()
        (src/(producer+'"'"'/alias.go'"'"')).write_text(files[producer+'"'"'/alias.go'"'"'])
    print('"'"'RESULT'"'"',release,side,'"'"'linked'"'"',[(k,v['"'"'caller'"'"']) for k,v in kept.items()],
          '"'"'fresh'"'"',[(k,v['"'"'caller'"'"']) for k,v in actual.items()],flush=True)
' >"$LINK_RUN/importers.py"
fixture grpc-go grpc/grpc-go bd239854f0ab7f1ee63457d47f7c1d2675e1f736
python3 -I "$LINK_RUN/importers.py"
