#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/link-replay"
mkdir -p "$LINK_RUN/base" "$LINK_RUN/trial" "$LINK_RUN/bin"
base=f61be71d052554861484ff128a841c49ec5aea80
pr=3418
head=2dd6a449d539b3f8c93c0a90600fd9cc7e79a937
printf 'Comparison of main %s with PR %s head %s\n' "$base" "$pr" "$head"
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
test "$(git rev-parse "refs/remotes/pr/$pr")" = "$head"
git worktree add -q --detach "$LINK_RUN/base" "$base"
git worktree add -q --detach "$LINK_RUN/trial" "$base"
(
  cd "$LINK_RUN/trial"
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$head" || status=$?
  test "$status" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/resolver/resolver.go
  python3 -I - <<'PYRESOLVE'
from pathlib import Path
import subprocess

path = Path('internal/resolver/resolver.go')
merged = path.read_text()
assert merged.count('<<<<<<< HEAD') == merged.count('=======\n') == 1
ours = subprocess.check_output(['git', 'show', f':2:{path}'], text=True)
theirs = subprocess.check_output(['git', 'show', f':3:{path}'], text=True)


def bounds(source):
    start = source.index('func (r *Resolver) resolveIncomingStubEdgesLocked(')
    return start, source.index('\n}\n', start) + len('\n}\n')


i, j = bounds(merged)
a, b = bounds(ours)
c, d = bounds(theirs)
function = ours[a:b]
previous = theirs[c:d]
guard_start = previous.index('\t\t\t// The outgoing leg of this pass')
guard_end = previous.index('\t\t\toldKind := edge.Kind', guard_start)
carry_over_guard = previous[guard_start:guard_end]
anchor = '\tvar arguments []argument\n\tfor _, key := range stubKeys {'
assert function.count(anchor) == 1
function = function.replace(anchor, '\tvar arguments []argument\n\tchangedKeys := r.carryOverChangedKeys()\n\tfor _, key := range stubKeys {')
old = '''			switch {
			case edge == nil || !graph.IsUnresolvedTarget(edge.To):
			case isMethodArgument(edge):
				arguments = append(arguments, argument{key, edge})
			default:
				attempt(key, edge, nil)
			}'''
new = '''			if edge == nil || !graph.IsUnresolvedTarget(edge.To) {
				continue
			}
''' + carry_over_guard + '''			if isMethodArgument(edge) {
				arguments = append(arguments, argument{key, edge})
				continue
			}
			attempt(key, edge, nil)'''
assert function.count(old) == 1
path.write_text(merged[:i] + function.replace(old, new) + merged[j:])
PYRESOLVE
  git add internal/resolver/resolver.go
  test "$(git write-tree)" = be4df5021deb42ae4b39a0ad8e80c7a22616dc20
  python3 -I - <<'PYVERSION'
from pathlib import Path

for name, old, new in (
    ('internal/resolver/version.go', 'const ResolutionSemanticsVersion = 58', '// Recover Python callers when a re-export changes.\nconst ResolutionSemanticsVersion = 59'),
    ('internal/resolver/version_test.go', 'resolver-58:adcf08fba8367f11cf2778bb2af3e1dc', 'resolver-59:1f341ebffca9931e0ce4eeb4c118f22b'),
):
    p = Path(name)
    text = p.read_text()
    assert text.count(old) == 1
    p.write_text(text.replace(old, new, 1))
PYVERSION
  gofmt -w internal/resolver/version.go internal/resolver/version_test.go
  git diff --check
  git add internal/resolver/version.go internal/resolver/version_test.go
  test "$(git write-tree)" = 48f3ba2226c4aa5343185702b22e993b63d379a2
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
release=$((14+PART))
for selected_release in "$release"; do
  release=$selected_release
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
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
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
printf '%s' 'import urllib.request
from collections import Counter
import json
import os
from pathlib import Path
import selectors
import shutil
import sqlite3
import subprocess as sp
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "twisted"
source = "src/twisted/logger/__init__.py"
full = "from ._logger import Logger, _loggerFor"
removed = "from ._logger import _loggerFor  # re-export comparison"
part = int(os.environ["PART"])
watch = {
    "parser_connection": ("src/twisted/web/test/test_newclient.py::HTTPClientParserTests.test_multiple1XXResponsesAreIgnored", (928,)),
    "mail_buffer": ("src/twisted/mail/scripts/mailmail.py::parseOptions", (90, 163, 166, 170, 172, 174)),
}


def report(tag, data):
    print("OBS " + json.dumps({"part":part, "stage":tag, "data":data}), flush=True)


def sql(daemon, statement, params=()):
    with sqlite3.connect(daemon.store.resolve().as_uri() + '"'"'?mode=ro'"'"', uri=True, timeout=1) as db:
        return db.execute(statement, params).fetchall()


def witnesses(daemon):
    select = """SELECT t.text, e.kind, e.line, coalesce(e.origin,'"'"''"'"')
                FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                 JOIN symbol_ids t ON t.key=e.to_key
                WHERE e.view_gen=0"""
    found = {}
    for name, (caller, lines) in watch.items():
        marks = '"'"','"'"'.join('"'"'?'"'"' for _ in lines)
        found[name] = sql(daemon, select + f" AND f.text=? AND e.line IN ({marks}) ORDER BY e.line,e.kind,t.text",
                          ('"'"'repo/'"'"' + caller, *lines))
    found["logger_targets"] = sql(
        daemon,
        """SELECT count(*), coalesce(sum(e.origin IN ('"'"'ast_resolved'"'"','"'"'lsp_resolved'"'"','"'"'lsp_dispatch'"'"')), 0)
           FROM edges e JOIN symbol_ids t ON t.key=e.to_key
           WHERE e.view_gen=0 AND e.kind='"'"'calls'"'"' AND t.text LIKE '"'"'%/logger/_logger.py::Logger'"'"'""",
    )[0]
    found["logger_by_origin"] = sql(daemon, """SELECT coalesce(e.origin,'"'"''"'"'),count(*)
            FROM edges e JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.view_gen=0 AND e.kind='"'"'calls'"'"' AND t.text LIKE '"'"'%/logger/_logger.py::Logger'"'"'
            GROUP BY e.origin ORDER BY e.origin""")
    found["owed"] = sql(daemon, "SELECT count(*) FROM repo_work_outstanding")[0][0]
    return found


def save(daemon, before, after, target=source):
    with (daemon.root / "mcp.log").open("a") as log, sp.Popen(
        [daemon.binary, "mcp", "--proxy", "--tools", "full"], cwd=daemon.repo, env=daemon.env,
        stdin=sp.PIPE, stdout=sp.PIPE, stderr=log, text=True, bufsize=1,
    ) as client:
        seq = 0

        def ask(method, params, notification=False):
            nonlocal seq
            seq += 1
            obj = {"jsonrpc":"2.0", "method":method, "params":params}
            if not notification:
                obj["id"] = seq
            client.stdin.write(json.dumps(obj) + "\n")
            client.stdin.flush()
            if notification:
                return None
            deadline = time.monotonic() + 120
            with selectors.DefaultSelector() as selector:
                selector.register(client.stdout, selectors.EVENT_READ)
                while time.monotonic() < deadline and selector.select(max(0, deadline - time.monotonic())):
                    row = client.stdout.readline()
                    if not row:
                        break
                    value = json.loads(row)
                    if value.get("id") == seq:
                        if "error" in value or value.get("result", {}).get("isError"):
                            raise RuntimeError(value)
                        return value
            raise TimeoutError(method)

        ask("initialize", {"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"save-link-check","version":"1.0"}})
        ask("notifications/initialized", {}, notification=True)
        changed = daemon.repo / target
        start = time.monotonic()
        ask("tools/call", {"name":"edit_file","arguments":{"path":str(changed),"old_string":before,"new_string":after}})
        ack = time.monotonic() - start
        assert after in changed.read_text(encoding="utf-8")
        client.stdin.close()
        client.wait(timeout=10)
        return start, ack


def after_save(daemon, tag, before, after, expect):
    start, ack = save(daemon, before, after)
    first_matching = None
    while time.monotonic() - start < 90:
        try:
            row = witnesses(daemon)
            if expect(row["logger_targets"][0]) and not row["owed"]:
                first_matching = round(1000 * (time.monotonic() - start), 3)
                break
        except sqlite3.OperationalError:
            pass
        time.sleep(0.1)
    daemon.settle(12)
    settled = witnesses(daemon)
    settled.update(ack_ms=round(1000*ack, 3), match_ms=first_matching)
    report(tag, settled)




def reopen(daemon,binary):
    daemon.binary=binary
    daemon.log=(daemon.root/"stdout.txt").open("a")
    daemon.p=sp.Popen([binary,"daemon","start","--backend-path",str(daemon.store),"--http-addr",f"127.0.0.1:{daemon.port}"],
        cwd=daemon.root,env=daemon.env,stdin=sp.DEVNULL,stdout=daemon.log,stderr=sp.STDOUT)
    url=urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health",headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda:urllib.request.urlopen(url,timeout=5).status==200,"reopened daemon did not answer",limit=120)
    daemon.settle(15)

states={}

def capture(daemon,side,stage,expected=None):
    state=witnesses(daemon)
    report(side+"/"+stage,state)
    states[side,stage]=state
    if side=="trial":
        assert state["owed"]==0 and state["logger_targets"][1]==16
        if expected is not None:
            assert state["logger_targets"][0]==expected, (stage,state["logger_targets"])
        assert not any("LoggingFile.write" in r[0] for r in state["mail_buffer"] if r[1]=="calls")
    return state

old=os.environ[f"LINK_RELEASE{14+part}"]
order=("base","trial") if part==1 else ("trial","base")
daemon=Daemon(root/"seeded-release",old,29541,[("snapshot",fixture)])
keep=root/"same-release-copy"
keep.mkdir()
try:
    report("real-release-seed",witnesses(daemon))
    daemon.stop()
    for artifact in daemon.root.glob("store.sqlite*"):
        shutil.copy2(artifact,keep/artifact.name)
    original=(daemon.repo/source).read_bytes()
    for side in order:
        for artifact in daemon.root.glob("store.sqlite*"):
            artifact.unlink()
        for artifact in keep.iterdir():
            shutil.copy2(artifact,daemon.root/artifact.name)
        (daemon.repo/source).write_bytes(original)
        binary=str(root/"bin"/side)
        try:
            reopen(daemon,binary)
            capture(daemon,side,"upgraded",79)
            after_save(daemon,side+"/removed-readback",full,removed,lambda n: n==16)
            capture(daemon,side,"removed")
            after_save(daemon,side+"/restored-readback",removed,full,lambda n: n==79)
            capture(daemon,side,"restored")
            path=daemon.repo/source
            path.unlink()
            time.sleep(4)
            daemon.settle(18)
            capture(daemon,side,"deleted")
            path.write_bytes(original)
            time.sleep(4)
            daemon.settle(18)
            capture(daemon,side,"undeleted",79)
            daemon.stop()
            reopen(daemon,binary)
            capture(daemon,side,"restarted",79)
        finally:
            daemon.stop()
finally:
    daemon.stop()
def has(state,witness,fragment,line):
    return any(fragment in r[0] and r[1]=="calls" and r[2]==line for r in state[witness])
for step in ("upgraded","removed","restored","deleted","undeleted","restarted"):
    main=states["base",step]
    trial=states["trial",step]
    for witness,fragment,line in (("mail_buffer","::index",90),("parser_connection","BaseProtocol.makeConnection",928)):
        left,right=has(main,witness,fragment,line),has(trial,witness,fragment,line)
        report("release_witness",{"stage":step,"witness":fragment,"main":left,"trial":right})
        assert not left or right, (step,fragment)
failed={step:states["trial",step]["logger_targets"] for step,n in (("removed",16),("restored",79),("undeleted",79),("restarted",79)) if states["trial",step]["logger_targets"][0]!=n}
report("release_readback_summary",failed)
assert not failed, failed
print("RESULT exact Twisted released-store lifecycle completed",flush=True)
' >"$LINK_RUN/twisted-3418-control.py"
fixture twisted twisted/twisted 2e59e1fb322bc4b20009443f2252ecc6d7c79f80
python3 -I "$LINK_RUN/twisted-3418-control.py"
