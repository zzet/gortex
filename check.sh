#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-local-callee-ordinary-save"
mkdir -p "$LINK_RUN/bin"
base=f61be71d052554861484ff128a841c49ec5aea80
pin=c67b6bcb66ea4831820070fc2bed950b70fdcd25
git fetch -q origin +refs/pull/3133/head:refs/remotes/pr/3133
test "$(git rev-parse refs/remotes/pr/3133)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
(
  cd "$LINK_RUN/trial"
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$pin" || status=$?
  test "$status" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/extractor_version.go
  git checkout --ours -- internal/indexer/extractor_version.go
  git add internal/indexer/extractor_version.go
  python3 -I - <<'PYVERSION'
import re
from pathlib import Path

p=Path('internal/indexer/extractor_version.go')
s=p.read_text()
before, after=s.split('var extractorRestateVersions = map[string]int{',1)
pattern=r'(?m)^(\s*"go":\s+)25, // (.+)$'
before,n=re.subn(pattern,lambda m:m.group(1)+'26, // preserve local Go callee shadowing in calls and arguments (was: '+m.group(2)+')',before)
after,k=re.subn(pattern,lambda m:m.group(1)+'26, // re-derive previously bound Go calls through local names (was: '+m.group(2)+')',after)
assert n==k==1
p.write_text(before+'var extractorRestateVersions = map[string]int{'+after)
for name, old, new in (
 ('internal/resolver/version.go','const ResolutionSemanticsVersion = 58','// Keep calls through local shadowing from falling back to package functions.\nconst ResolutionSemanticsVersion = 59'),
 ('internal/resolver/version_test.go','resolver-58:adcf08fba8367f11cf2778bb2af3e1dc','resolver-59:1f341ebffca9931e0ce4eeb4c118f22b'),
):
 p=Path(name); text=p.read_text(); assert text.count(old)==1;p.write_text(text.replace(old,new,1))
PYVERSION
  gofmt -w internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
  git add internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
  git diff --cached --check
  test "$(git write-tree)" = 5f37050dd83120cc95abaa904e3b996ef086df55
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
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
relative = "spec/util/test_env.lua" if project == "luarocks" else "internal/grpctest/tlogger.go"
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
test "$PART" = 1
project=grpc
fixture "$project" grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
python3 -I "$LINK_RUN/store_workload.py" "$project"
