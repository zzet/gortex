#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/grpc-stdlib-parameter"
export FIELD_GO_TYPES=0
mkdir -p "$LINK_RUN/bin"
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
pin=b6d91c307c35890e744d7703abee10da31a26057
git fetch -q origin +refs/pull/3751/head:refs/remotes/pr/3751
test "$(git rev-parse refs/remotes/pr/3751)" = "$pin"
git worktree add -q --detach "$LINK_RUN/trial" "$base"
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 1057d9bb6208661850ce747cb83443bc976b6dd6
(cd "$LINK_RUN/trial" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/trial" ./cmd/gortex/)
git worktree add -q --detach "$LINK_RUN/base" "$base"
(cd "$LINK_RUN/base" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/base" ./cmd/gortex/)
case "$PART" in
  1) export RELEASE=15;;
  2) export RELEASE=16;;
  *) exit 2;;
esac
asset=gortex_linux_amd64.tar.gz
folder="$LINK_RUN/release"
mkdir -p "$folder"
url="https://github.com/zzet/gortex/releases/download/v0.64.$RELEASE"
curl -fsSL --retry 2 "$url/$asset" -o "$folder/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$folder/checksums.txt"
(cd "$folder" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
old=$(find "$folder" -type f -name gortex -print -quit)
test -x "$old"
export LINK_RELEASE="$old"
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
cat > "$LINK_RUN/grpc/gortex_package_fixture.go" <<'GO'
package grpc

// The target is declared in a separate file.

var gortexReviewFirst = gortexReviewTarget(); func gortexReviewAfter() {}
func gortexReviewBefore() {}; var gortexReviewSecond = gortexReviewTarget()

var gortexReviewHeld = gortexReviewTarget; func gortexReviewLater() {}
func gortexReviewEarlier() {}; var gortexReviewAlso = gortexReviewTarget
GO
cat > "$LINK_RUN/grpc/gortex_package_target.go" <<'TARGET'
package grpc

func gortexReviewTarget() int { return 7 }
TARGET
cat > "$LINK_RUN/review.py" <<'PY'
from contextlib import closing
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import urllib.request

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "grpc"
binary = str(root / "bin" / "trial")
release = os.environ["RELEASE"]
std = "validation_stdlib_timer.go"
own = "validation_project_timer.go"
defs = "validation_timer_defs.go"

(fixture / std).write_text('''package grpc

import "time"

func validationStdlibTimer(t *time.Timer, d time.Duration) <-chan time.Time {
    t.Reset(d)
    return t.C
}
''')
(fixture / own).write_text('''package grpc

func validationProjectTimer(t *Timer, d int) chan int {
    t.Reset(d)
    return t.C
}
''')
(fixture / defs).write_text('''package grpc

type Timer struct { C chan int }
func (t *Timer) Reset(d int) {}
''')


def reopen(d, program):
    d.stop()
    d.binary = program
    d.log = (d.root / "reopened.log").open("a")
    d.p = subprocess.Popen([program, "daemon", "start", "--backend-path", str(d.store),
                             "--http-addr", f"127.0.0.1:{d.port}"],
                            cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    url = urllib.request.Request(f"http://127.0.0.1:{d.port}/v1/health", headers={"Authorization": "Bearer trial-only"})
    d.wait(lambda: urllib.request.urlopen(url, timeout=4).status == 200, "warm graph did not answer", limit=120)
    d.settle(10, limit=900)


def relations(d, filename):
    with closing(sqlite3.connect(d.store.as_uri() + "?mode=ro", uri=True, timeout=30)) as db:
        return set(db.execute("""
            SELECT e.kind,f.text,t.text FROM edges e
            JOIN symbol_ids f ON f.key=e.from_key
            JOIN symbol_ids t ON t.key=e.to_key
            JOIN edge_paths p ON p.key=e.file_key
            WHERE e.view_gen=0 AND p.text=? AND e.kind IN ('typed_as','calls','arg_of','reads')
        """, ("repo/" + filename,)))


def check_standard(d, label):
    rows = relations(d, std)
    print("GRPC TIMER STANDARD", release, label, sorted(rows), flush=True)
    by_kind = {kind: {(src, target) for actual, src, target in rows if actual == kind}
               for kind in ("typed_as", "calls", "arg_of", "reads")}
    assert all(by_kind.values()), (label, rows)
    assert not any("::Timer" in t and t.startswith("repo/") for _, _, t in rows), (label, rows)
    assert any("Reset" in t for _, t in by_kind["calls"]), (label, rows)
    assert any("Reset" in t for _, t in by_kind["arg_of"]), (label, rows)
    assert any(t.endswith(".C") for _, t in by_kind["reads"]), (label, rows)
    return rows


def check_own(d, label):
    rows = relations(d, own)
    print("GRPC TIMER PROJECT", release, label, sorted(rows), flush=True)
    got = {(kind, target.split("@", 1)[0]) for kind, _, target in rows}
    expected = {(kind, "repo/" + defs + "::Timer" + suffix)
                for kind, suffix in (("typed_as", ""), ("calls", ".Reset"),
                                     ("arg_of", ".Reset#param:d"), ("reads", ".C"))}
    assert expected <= got, (label, expected - got, rows)
    return rows



callback_file = "balancer/autosharding/config_test.go"
callback = "repo/" + callback_file + "::s.TestParseConfig_Failure"
wrong = "repo/internal/grpctest/tlogger.go::tLogger.Fatalf"


def scoped_callback(d):
    with closing(sqlite3.connect(d.store.as_uri() + "?mode=ro", uri=True, timeout=30)) as db:
        return set(db.execute("""
            SELECT e.kind,t.text,e.line FROM edges e
            JOIN symbol_ids f ON f.key=e.from_key
            JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.view_gen=0 AND f.text=? AND e.kind IN ('calls','tests')
            AND (e.line=182 OR t.text=?)
        """, (callback, wrong)))


def callback_state(d, arm, phase):
    rows = scoped_callback(d)
    print("RELEASE GO CALLBACK", release, arm, phase, sorted(rows), flush=True)
    assert any(line == 182 and kind == "calls" and "Fatalf" in to for kind,to,line in rows), (arm,phase,rows)
    if arm == "trial":
        assert not any(to == wrong for _,to,_ in rows), (phase,rows)
    return rows


def lifecycle(arm):
    program = str(root / "bin" / arm)
    d = Daemon(root / ("upgraded-" + arm), os.environ["LINK_RELEASE"], 29655, [("start", fixture)])
    try:
        reopen(d, program)
        state = {}
        for phase in ("upgrade", "ordinary save", "definition removed", "definition restored", "restart"):
            if phase == "ordinary save":
                file = d.repo / callback_file
                file.write_bytes(file.read_bytes() + b"\n// Unrelated ordinary save.\n")
                d.settle(10, limit=900)
            elif phase == "definition removed":
                (d.repo / defs).unlink()
                d.settle(10, limit=900)
            elif phase == "definition restored":
                d.put(fixture, defs)
                d.settle(10, limit=900)
            elif phase == "restart":
                reopen(d, program)
            standard = check_standard(d, phase) if arm == "trial" else relations(d, std)
            project = relations(d, own)
            if phase in ("upgrade", "ordinary save"):
                check_own(d, phase)
            if phase == "definition removed":
                assert not any(t.startswith("repo/" + defs + "::Timer") for _,_,t in project)
            state[phase] = (standard,project,callback_state(d,arm,phase))
        return state
    finally:
        d.stop()


baseline=lifecycle("base")
candidate=lifecycle("trial")
for phase in candidate:
    assert candidate[phase][1] == baseline[phase][1], (phase,"local Timer difference",candidate[phase][1],baseline[phase][1])
    assert candidate[phase][0] == candidate["upgrade"][0], (phase,"standard Timer drift")
fresh = Daemon(root / "fresh", binary, 29655, [("start", fixture)])
try:
    assert check_standard(fresh, "fresh") == candidate["upgrade"][0]
    assert check_own(fresh, "fresh") == candidate["upgrade"][1]
    callback_state(fresh,"trial","fresh")
finally:
    fresh.stop()
print("RESULT released gRPC-Go callback, standard-library and matched local Timer lifecycle", release, flush=True)
PY
python3 -I "$LINK_RUN/review.py"
