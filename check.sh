#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/grpc-stdlib-parameter-broad"
export FIELD_GO_TYPES=0
mkdir -p "$LINK_RUN/bin"
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
pin=b6d91c307c35890e744d7703abee10da31a26057
git fetch -q origin +refs/pull/3751/head:refs/remotes/pr/3751
test "$(git rev-parse refs/remotes/pr/3751)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 1057d9bb6208661850ce747cb83443bc976b6dd6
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
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
cat > "$LINK_RUN/cold.py" <<'PY'
from collections import Counter, defaultdict
from contextlib import closing
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "grpc"


def links(arm, project=fixture, state=None):
    binary = str(root / "bin" / arm)
    d = Daemon(root / (state or ("state-" + arm)), binary, 29656, [("start", project)])
    try:
        with closing(sqlite3.connect(d.store.as_uri() + "?mode=ro", uri=True, timeout=30)) as db:
            return set(db.execute("""
                 SELECT f.text,t.text,e.kind,e.line,coalesce(e.origin,'')
                   FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                   JOIN symbol_ids t ON t.key=e.to_key
                  WHERE e.view_gen=0 AND e.kind IN ('calls','typed_as','references','reads','writes','arg_of','tests')
            """))
    finally:
        d.stop()


def source_path(symbol):
    return symbol.removeprefix("repo/").split("::", 1)[0]


def source_line(src, line):
    path = (fixture / source_path(src)).resolve()
    if not path.is_relative_to(fixture) or not path.is_file() or line <= 0:
        return ""
    lines = path.read_text(errors="replace").splitlines()
    return lines[line - 1].strip() if line <= len(lines) else ""


base, trial = links("base"), links("trial")
basekeys, trialkeys = {x[:4] for x in base}, {x[:4] for x in trial}
for label, selected, other, otherkeys in (("loss", base, trial, trialkeys), ("gain", trial, base, basekeys)):
    changed = {x for x in selected if x[1].startswith("repo/") and x[:4] not in otherkeys}
    print("GOLINK COUNTS", label, len(changed), dict(Counter(x[2] for x in changed)), flush=True)
    by_target = Counter((x[2], x[1]) for x in changed)
    print("GOLINK FREQUENT TARGETS", label, by_target.most_common(24), flush=True)
    alternatives = defaultdict(list)
    for src, dst, kind, line, origin in sorted(other):
        alternatives[src, kind, line].append((dst, origin))
    seen = set()
    sampled = Counter()
    for src, dst, kind, line, origin in sorted(changed, key=lambda x: (x[2], x[0], x[1], x[3])):
        key = (kind, source_path(src), dst)
        text = source_line(src, line)
        if key in seen or sampled[kind] >= 16 or not text:
            continue
        seen.add(key)
        sampled[kind] += 1
        print("GOLINK SOURCE", label, json.dumps([src,dst,kind,line,origin,text,alternatives[src,kind,line]]), flush=True)
logger = "repo/internal/grpctest/tlogger.go::tLogger.Fatalf"
for filename, number in (("balancer/autosharding/config_test.go",182), ("credentials/xds/xds_client_test.go",346)):
    def at(rows):
        return sorted((kind,dst,origin) for src,dst,kind,line,origin in rows
                      if line == number and source_path(src) == filename and "Fatalf" in dst)
    witness = source_line("repo/" + filename,number)
    print("GO TEST CALLBACK",filename,number,witness,json.dumps({"base":at(base),"trial":at(trial)}),flush=True)
    assert "t.Fatalf(" in witness and not any(dst == logger or dst.startswith(logger + "#") for _,dst,_ in at(trial))
cycles = [x for x in trial if x[:4] not in basekeys and x[1] == logger and x[2] == "tests"]
print("NEW LOGGER TEST LINKS",len(cycles),sorted(cycles)[:8],flush=True)

goroot=Path(subprocess.check_output(["go","env","GOROOT"],text=True).strip())
standard=root/"time"
shutil.copytree(goroot/"src"/"time",standard)
(standard/"validation_time_param.go").write_text("""package time

func validationLibraryTimer(t *Timer, d Duration) <-chan Time {
    t.Reset(d)
    return t.C
}
""")
rows=links("trial",standard,"standard")
expected={(kind,"repo/sleep.go::Timer"+tail) for kind,tail in
          (("typed_as",""),("calls",".Reset"),("arg_of",".Reset#param:d"),("reads",".C"))}
reported={(kind,dst) for src,dst,kind,_,_ in rows if src.startswith("repo/validation_time_param.go::")}
print("INDEXED TIME PACKAGE",sorted(reported),flush=True)
assert expected <= reported,(expected-reported,reported)
print("RESULT real gRPC-Go cold links and indexed Go time control", flush=True)
PY
python3 -I "$LINK_RUN/cold.py"
