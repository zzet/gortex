#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/link-replay"
mkdir -p "$LINK_RUN/base" "$LINK_RUN/trial" "$LINK_RUN/bin"
base=e1f63ca0a838efb87492e85659c3ad9c10ac4234
pin=8ef20f34a14e2e9f1d742d68b9c9bf66720dddf9
git fetch -q origin +refs/pull/3726/head:refs/remotes/pr/3726
test "$(git rev-parse refs/remotes/pr/3726)" = "$pin"
for side in base trial; do
  revision="$base"
  if [ "$side" = trial ]; then revision="$pin"; fi
  git worktree add -q --detach "$LINK_RUN/$side" "$revision"
done
test "$(git -C "$LINK_RUN/trial" merge-base "$base" HEAD)" = "$base"
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
[[ "$PART" == 1 || "$PART" == 2 ]]
release=16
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
cat > "$LINK_RUN/observe.py" <<'PYOBS'
import ast
import json
import os
from pathlib import Path
import shutil
import sqlite3
import time
import selectors
import subprocess as sp
import urllib.request
import sys

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon, cpu

root = Path(os.environ["LINK_RUN"])
fixture = root / "twisted"
source = "src/twisted/internet/defer.py"
prefix = "repo/" + source + "::Deferred"
old = os.environ["LINK_RELEASE16"]
original = (fixture / source).read_text()
definition, = [node for node in ast.parse(original).body if isinstance(node, ast.ClassDef) and node.name == "Deferred"]
lines = original.splitlines(keepends=True)
begin = min([definition.lineno, *(node.lineno for node in definition.decorator_list)]) - 1
end = definition.end_lineno
chunk = "".join(lines[begin:end])
removed = "# Deferred declaration temporarily absent in this fixture.\n" + "\n" * (end - begin - 1)
assert original.count(chunk) == 1
absent = original.replace(chunk, removed, 1)
assert not any(isinstance(n, ast.ClassDef) and n.name == "Deferred" for n in ast.parse(absent).body)


def sql(daemon, statement, params=()):
    with sqlite3.connect(daemon.store.resolve().as_uri() + '?mode=ro', uri=True, timeout=1) as db:
        return db.execute(statement, params).fetchall()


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


def reopen(daemon,binary):
    daemon.binary=binary
    daemon.log=(daemon.root/"stdout.txt").open("a")
    daemon.p=sp.Popen([binary,"daemon","start","--backend-path",str(daemon.store),"--http-addr",f"127.0.0.1:{daemon.port}"],
        cwd=daemon.root,env=daemon.env,stdin=sp.DEVNULL,stdout=daemon.log,stderr=sp.STDOUT)
    url=urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health",headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda:urllib.request.urlopen(url,timeout=5).status==200,"reopened daemon did not answer",limit=120)
    daemon.settle(15)

def graph(d):
    rows = sql(d, """
        SELECT f.text,t.text,e.kind,e.line
        FROM edges e JOIN symbol_ids f ON f.key=e.from_key
        JOIN symbol_ids t ON t.key=e.to_key
        LEFT JOIN edge_paths p ON p.key=e.file_key
        WHERE e.view_gen=0 AND p.text<>? AND e.kind IN ('calls','instantiates','imports','references','uses')
    """, ('repo/' + source,))
    return set(rows)


def directly_related(rows):
    return {row for row in rows if row[1] == prefix or row[1].startswith(prefix + ".")}


def locations(rows):
    return {(caller, kind, line) for caller,target,kind,line in rows}


def at(rows, points):
    return {row for row in rows if (row[0], row[2], row[3]) in points}


def see_class_change(d, present, started, previous_cpu):
    last_activity = started
    last_progress = None
    busy = False
    while time.monotonic() - started < 180:
        now = time.monotonic()
        current_cpu, children = cpu(d.p.pid)
        if current_cpu - previous_cpu >= .05 or children:
            last_activity = now
            busy = True
        previous_cpu = current_cpu
        try:
            count = sql(d, "SELECT count(*) FROM nodes WHERE view_gen=0 AND id=?", (prefix,))[0][0]
            pending = sql(d, "SELECT count(*) FROM repo_work_outstanding")[0][0]
        except sqlite3.OperationalError:
            last_activity = now
            time.sleep(.5)
            continue
        progress = (count, pending)
        if pending or progress != last_progress or bool(count) != present:
            last_activity = now
        last_progress = progress
        if busy and bool(count) == present and not pending and now - last_activity >= 20:
            return (last_activity - started) * 1000
        time.sleep(.5)
    raise RuntimeError(f"saved class and daemon work did not settle: {present}, last={last_progress}")


def fresh(side, text, label, port):
    fresh_input = root / ("fresh-input-" + label)
    shutil.copytree(fixture, fresh_input)
    (fresh_input / source).write_text(text)
    d = Daemon(root / ("fresh-" + label), str(root / "bin" / side), port, [("snapshot", fresh_input)])
    try:
        return graph(d)
    finally:
        d.stop()
        shutil.rmtree(fresh_input)
        shutil.rmtree(d.root)


full_fresh = fresh("trial", original, "present", 29548)
without_fresh = fresh("trial", absent, "absent", 29549)
witnesses = directly_related(full_fresh)
assert len(witnesses) >= 20 and {r[2] for r in witnesses} >= {"calls", "imports"}, sorted(witnesses)[:20]
points = locations(witnesses)
expected = {"away": at(without_fresh, points), "back": at(full_fresh, points)}
assert not directly_related(expected["away"]), sorted(directly_related(expected["away"]))[:10]
print("TWISTED WITNESS",len(witnesses),len({r[0] for r in witnesses}),flush=True)
d = Daemon(root / "release-seed", old, 29541, [("snapshot", fixture)])
keep = root / "identical-seed"
keep.mkdir()
d.stop()
for file in d.root.glob("store.sqlite*"):
    shutil.copy2(file, keep / file.name)
snapshots={}
ordine = ("base", "trial") if os.environ["PART"] == "1" else ("trial", "base")
for side in ordine:
    for file in d.root.glob("store.sqlite*"):
        file.unlink()
    for file in keep.iterdir():
        shutil.copy2(file, d.root / file.name)
    (d.repo / source).write_text(original)
    binary = str(root / "bin" / side)
    try:
        reopen(d, binary)
        snapshots[side,"initial"] = at(graph(d), points)
        for label, before, after in (("away", chunk, removed), ("back", removed, chunk)):
            initial_cpu, _ = cpu(d.p.pid)
            start, ack = save(d, before, after, source)
            settled = see_class_change(d, label == "back", start, initial_cpu)
            current = at(graph(d), points)
            diff = (len(expected[label] - current), len(current - expected[label]))
            print("TWISTED DEFINITION",json.dumps({"side":side,"which":label,"ack_ms":round(ack*1000,3),
                  "last_observed_work_ms":settled,"delta":diff,"missing":sorted(expected[label]-current)[:8],
                  "extra":sorted(current-expected[label])[:8]}),flush=True)
            snapshots[side,label]=current
        d.stop()
        reopen(d, binary)
        latest = at(graph(d), points)
        snapshots[side,"restart"]=latest
        print("TWISTED RESTART",side,len(expected["back"]-latest),len(latest-expected["back"]),flush=True)
    finally:
        d.stop()
for label in ("away","back","restart"):
    base=snapshots["base",label]
    trial=snapshots["trial",label]
    clean=expected["back" if label=="restart" else label]
    lost=(base & clean)-trial
    extra=trial-(base | clean)
    print("DEFERRED SHARED",label,len(lost),len(extra),flush=True)
    if label != "away":
        initial = snapshots["trial","initial"]
        new_missing = (clean - trial) - (clean - initial)
        new_extra = (trial - clean) - (initial - clean)
        print("DEFERRED INITIAL DELTA",label,len(new_missing),len(new_extra),flush=True)
        for row in sorted(new_missing | new_extra)[:15]:
            print("DEFERRED NEW ROW",label,row,flush=True)
    for problem,rows in (("loss",lost),("gain",extra)):
        for row in sorted(rows)[:50]:
            print("DEFERRED DELTA",label,problem,row,flush=True)
print("RESULT real Twisted wide Deferred same-state control collected",flush=True)

PYOBS

fixture twisted twisted/twisted 2e59e1fb322bc4b20009443f2252ecc6d7c79f80
python3 -I "$LINK_RUN/observe.py"
