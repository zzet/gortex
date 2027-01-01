#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-logger-split"
mkdir -p "$LINK_RUN/bin"
base=5229fe292a31c25e694decf83f4da476fd2c3b33
test "$PART" = 1
git worktree add -q --detach "$LINK_RUN/base" "$base"
(
  cd "$LINK_RUN/base"
  test "$(git rev-parse HEAD)" = "$base"
  go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/base" ./cmd/gortex/
)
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
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
cat > "$LINK_RUN/logger.py" <<'PY'
from pathlib import Path
import json
import os
import re
import sqlite3
import sys
import time
sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "grpc"
logger = "internal/grpctest/tlogger.go"
cases = {
    "balancer/endpointsharding/endpointsharding_ext_test.go": (88, 199),
    "binarylog/binarylog_end2end_test.go": (512, 536),
}
order = ["base"]

def outgoing(d, path):
    with sqlite3.connect(d.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=30) as graph:
        return graph.execute(
            """SELECT e.line, t.text, COALESCE(e.origin, '')
               FROM edges e JOIN symbol_ids f ON f.key=e.from_key
               JOIN symbol_ids t ON t.key=e.to_key
               WHERE e.view_gen=0 AND e.kind='calls' AND f.text LIKE ?
               ORDER BY e.line,t.text""",
            ("repo/" + path + "::%",),
        ).fetchall()

def snapshot(d, side, state):
    result = {}
    for rel, locations in cases.items():
        result[rel] = {line: [] for line in locations}
        for line, target, origin in outgoing(d, rel):
            if line in locations and target.endswith((".Fatal", ".Fatalf", ".Infof")):
                result[rel][line].append([target, origin])
    print("LOGGER", side, state, json.dumps(result, sort_keys=True), flush=True)

for index, side in enumerate(order):
    run = root / ("logger-" + side)
    run.mkdir()
    with (fixture / list(cases)[0]).open() as source:
        lines = source.read().splitlines()
    assert "t.Fatalf(" in lines[87] and "logger.Fatal(" in lines[198]
    assert 'grpclog.Component("endpoint-sharding-test")' in "\n".join(lines)
    assert 'grpclog.Component("binarylog")' in (fixture / list(cases)[1]).read_text()
    d = Daemon(run, str(root / "bin" / side), 29628 + index, [("one", fixture)])
    try:
        assert outgoing(d, logger), "original graph must contain the competing logger"
        snapshot(d, side, "fresh")
        repeated = re.compile(rb"[.>](\w+)\([^\n]*[.>]\1\(")
        files = [p for p in d.repo.rglob("*.go") if p.is_file()]
        file = d.repo / logger
        stress = [file, *[p for p in sorted(files, key=lambda p: (-len(repeated.findall(p.read_bytes())), str(p))) if p != file][:29]]
        original = {p: p.read_bytes() for p in stress}
        for p, data in original.items():
            p.write_bytes(data + b"\n// comparison save\n")
        d.settle(15)
        snapshot(d, side, "saved")
        for p, data in original.items():
            p.write_bytes(data)
        d.settle(15)
        parked = d.root / "tlogger.go"
        os.replace(file, parked)
        d.wait(lambda: not outgoing(d, logger), "removed file still has calls")
        d.settle(15)
        assert not file.exists() and not outgoing(d, logger)
        print("VERIFIED", side, "physical removal and graph readback", flush=True)
        snapshot(d, side, "removed")
        os.replace(parked, file)
        d.wait(lambda: bool(outgoing(d, logger)), "restored file has no calls")
        d.settle(15)
        assert file.is_file() and outgoing(d, logger)
        print("VERIFIED", side, "physical restoration and graph readback", flush=True)
        snapshot(d, side, "restored")
    finally:
        d.stop()
print("RESULT current main gRPC logger lifecycle observations", flush=True)
PY
python3 -I "$LINK_RUN/logger.py"
