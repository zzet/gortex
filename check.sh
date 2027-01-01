#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export FIELD_GO_TYPES=0
export LINK_RUN="$RUNNER_TEMP/rust-constant-receivers"
export RUST_RELEASE=16
[[ "$RUST_RELEASE" == 15 || "$RUST_RELEASE" == 16 ]]
mkdir -p "$LINK_RUN"/{bin,nushell,release}
base=6078d189758823ad2288b4295e0da2d58380628e
head=2cf6fd48d83b068aab9db4ad8a241f289a623a87
git fetch -q origin +refs/pull/3739/head:refs/remotes/pinned/3739
test "$(git rev-parse refs/remotes/pinned/3739)" = "$head"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$head"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = d4adbbfb5a04ff8e8bace51820e1067d76d8fc7d
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
pin=9d9b5bd62f818f160df11c0e6cea6482fb7459d0
curl -fsSL --retry 2 "https://codeload.github.com/nushell/nushell/tar.gz/$pin" -o "$LINK_RUN/nushell.tgz"
gzip -dc "$LINK_RUN/nushell.tgz" > "$LINK_RUN/nushell.tar"
test "$(git get-tar-commit-id < "$LINK_RUN/nushell.tar")" = "$pin"
tar -xf "$LINK_RUN/nushell.tar" -C "$LINK_RUN/nushell" --strip-components=1
grep -Fn 'NU_VARIABLE_ID.get()' "$LINK_RUN/nushell/crates/nu-protocol/src/engine/engine_state.rs"
grep -Fn 'INITIAL_ENGINE_STATES.get(' "$LINK_RUN/nushell/crates/nu-test-support/src/tester/nu_tester.rs"
asset=gortex_linux_amd64.tar.gz
prefix="https://github.com/zzet/gortex/releases/download/v0.64.$RUST_RELEASE"
curl -fsSL --retry 2 "$prefix/$asset" -o "$LINK_RUN/release/$asset"
curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$LINK_RUN/release/checksums.txt"
(cd "$LINK_RUN/release" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
test -x "$LINK_RUN/release/gortex"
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
cat > "$LINK_RUN/replay.py" <<'PYCOMPARE'
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import urllib.request

root = Path(os.environ["LINK_RUN"])
sys.path.insert(0, str(root))
from portable_links import Daemon

fixture = root / "nushell"
witnesses = [
    ("crates/nu-protocol/src/engine/engine_state.rs", 1235, "crates/nu-protocol/src/id.rs::Id"),
    ("crates/nu-test-support/src/tester/nu_tester.rs", 188, "crates/nu-utils/src/sync/keyed_lazy_lock.rs::KeyedLazyLock"),
]
release = os.environ["RUST_RELEASE"]
stock = str(root / "release" / "gortex")


def record(label, d):
    result = []
    with sqlite3.connect(d.store.as_uri() + "?mode=ro", uri=True, timeout=30) as db:
        for file, line, expected in witnesses:
            rows = db.execute("""
                SELECT to_id, origin, instr(CAST(meta AS TEXT),'receiver_type')
                FROM edges_text WHERE view_gen=0 AND kind='calls'
                AND file_path=? AND line=? AND (to_id LIKE '%::%.get' OR to_id='unresolved::*.get')
            """, ("repo/" + file, line)).fetchall()
            print("RUST CONST", release, label, file, rows, flush=True)
            result.append(len(rows) == 1 and rows[0][0].startswith("repo/" + expected))
    return result


def restart(d, binary, label):
    d.stop()
    d.binary = binary
    d.log = (d.root / (label + ".log")).open("w")
    d.p = subprocess.Popen(
        [binary, "daemon", "start", "--backend-path", str(d.store),
         "--http-addr", f"127.0.0.1:{d.port}"],
        cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log,
        stderr=subprocess.STDOUT,
    )
    request = urllib.request.Request(
        f"http://127.0.0.1:{d.port}/v1/health", headers={"Authorization": "Bearer trial-only"}
    )
    d.wait(lambda: urllib.request.urlopen(request, timeout=3).status == 200,
           f"daemon did not answer after {label}", limit=120)
    d.settle(12)


results={}
for side in ("base", "trial"):
    program = str(root / "bin" / side)
    fresh = Daemon(root / ("fresh-" + side), program, 29757, [("main", fixture)])
    try:
        results[side,"fresh"] = record(side + " fresh", fresh)
    finally:
        fresh.stop()
    d = Daemon(root / ("saved-" + side), stock, 29757, [("main", fixture)])
    try:
        restart(d, program, "upgraded")
        results[side,"upgrade"] = record(side + " upgrade", d)
        for file, _, _ in witnesses:
            original = (fixture / file).read_bytes()
            target = d.root / "tmp" / "next"
            target.write_bytes(original + b"\n// First ordinary save\n")
            os.replace(target, d.repo / file)
        d.settle(15)
        results[side,"saved"] = record(side + " saved", d)
        providers = ("crates/nu-protocol/src/id.rs", "crates/nu-utils/src/sync/keyed_lazy_lock.rs")
        for provider in providers:
            (d.repo / provider).unlink()
        d.settle(15)
        results[side,"providers_deleted"] = record(side + " providers_deleted", d)
        for provider in providers:
            staged = d.root / "tmp" / "provider"
            staged.write_bytes((fixture / provider).read_bytes())
            os.replace(staged, d.repo / provider)
        d.settle(15)
        results[side,"providers_restored"] = record(side + " providers_restored", d)
        restart(d, program, "reopened")
        results[side,"reopened"] = record(side + " reopened", d)
    finally:
        if not d.log.closed:
            d.stop()
print("RESULT real const and static receiver snapshot", release, results, flush=True)
assert all(all(results["trial", state]) for state in ("fresh", "upgrade", "saved", "providers_restored", "reopened")), results
assert not any(results["trial", "providers_deleted"]), results
PYCOMPARE
python3 -I "$LINK_RUN/replay.py"
