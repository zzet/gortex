#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/grpc-stdlib-parameter"
export FIELD_GO_TYPES=0
mkdir -p "$LINK_RUN/bin"
base=9d91a7adf35118872ff21bcab53ddddbec48410f
pin=6bec672ed0871cd1860fbbe9d2431b40610a1d59
git fetch -q origin +refs/pull/3751/head:refs/remotes/pr/3751
test "$(git rev-parse refs/remotes/pr/3751)" = "$pin"
git worktree add -q --detach "$LINK_RUN/trial" "$base"
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 3ef019c4a410642396f6b30df979f7d61b5370ac
(cd "$LINK_RUN/trial" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/trial" ./cmd/gortex/)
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


def reopen(d):
    d.stop()
    d.binary = binary
    d.log = (d.root / "reopened.log").open("a")
    d.p = subprocess.Popen([binary, "daemon", "start", "--backend-path", str(d.store),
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


d = Daemon(root / "upgraded", os.environ["LINK_RELEASE"], 29655, [("start", fixture)])
try:
    before = relations(d, std)
    print("GRPC TIMER RELEASE SEED", release, sorted(before), flush=True)
    assert before
    reopen(d)
    upgraded = check_standard(d, "release upgrade"), check_own(d, "release upgrade")
    p = d.repo / std
    p.write_bytes(p.read_bytes() + b"\n// Unrelated ordinary save.\n")
    d.settle(10, limit=900)
    assert (check_standard(d, "ordinary save"), check_own(d, "ordinary save")) == upgraded
    target = d.repo / defs
    target.unlink()
    d.settle(10, limit=900)
    check_standard(d, "project timer removed")
    assert not any(t.startswith("repo/" + defs + "::Timer") for _, _, t in relations(d, own))
    d.put(fixture, defs)
    d.settle(10, limit=900)
    assert (check_standard(d, "project timer restored"), check_own(d, "project timer restored")) == upgraded
    reopen(d)
    assert (check_standard(d, "restart"), check_own(d, "restart")) == upgraded
finally:
    d.stop()

fresh = Daemon(root / "fresh", binary, 29655, [("start", fixture)])
try:
    assert (check_standard(fresh, "fresh"), check_own(fresh, "fresh")) == upgraded
finally:
    fresh.stop()

if release == "16":
    goroot = subprocess.check_output(["go", "env", "GOROOT"], text=True).strip()
    standard_tree = root / "time"
    shutil.copytree(Path(goroot) / "src" / "time", standard_tree)
    (standard_tree / "validation_time_param.go").write_text('''package time

func validationLibraryTimer(t *Timer, d Duration) <-chan Time {
    t.Reset(d)
    return t.C
}
''')
    standard = Daemon(root / "standard", binary, 29655, [("start", standard_tree)])
    try:
        actual = relations(standard, "validation_time_param.go")
        print("INDEXED TIME PACKAGE", sorted(actual), flush=True)
        assert any(k == "typed_as" and "repo/sleep.go::Timer" in t for k, _, t in actual), actual
        assert any(k == "calls" and t == "repo/sleep.go::Timer.Reset" for k, _, t in actual), actual
    finally:
        standard.stop()
print("RESULT real gRPC-Go and Go time parameter link comparison", release, flush=True)
PY
python3 -I "$LINK_RUN/review.py"
