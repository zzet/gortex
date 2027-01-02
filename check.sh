#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export FIELD_GO_TYPES=0 LINK_RUN="$RUNNER_TEMP/rust-mounts-nushell"
case "$PART" in 1) export RELEASE=15;; 2) export RELEASE=16;; *) exit 2;; esac
base=ce5d1c3d6845edad755cd2742424eaa04a9dbce5
head=a660e3444392aa25d5a3707c5f2fef1156f6a9cf
prior=19c899441e4a10e9c67f12e3de42100e652c6449
git fetch -q origin +refs/pull/3543/head:refs/remotes/pinned/3543
test "$(git rev-parse refs/remotes/pinned/3543)" = "$head"
git merge-base --is-ancestor "$prior" "$head"
mkdir -p "$LINK_RUN"/{bin,nushell}
for side in base trial; do git worktree add -q --detach "$LINK_RUN/src-$side" "$base"; done
git -C "$LINK_RUN/src-trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$head"
test "$(git -C "$LINK_RUN/src-trial" rev-parse HEAD^{tree})" = e4a8c733951da762d1eb5bb71773f226a8d9df22
for side in base trial; do
  (cd "$LINK_RUN/src-$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
fixture=9d9b5bd62f818f160df11c0e6cea6482fb7459d0
curl -fsSL --retry 2 "https://codeload.github.com/nushell/nushell/tar.gz/$fixture" -o "$LINK_RUN/nushell.tgz"
gzip -dc "$LINK_RUN/nushell.tgz" > "$LINK_RUN/nushell.tar"
test "$(git get-tar-commit-id < "$LINK_RUN/nushell.tar")" = "$fixture"
tar -xf "$LINK_RUN/nushell.tar" -C "$LINK_RUN/nushell" --strip-components=1
folder="$LINK_RUN/release$RELEASE"
mkdir "$folder"
asset=gortex_linux_amd64.tar.gz
url="https://github.com/zzet/gortex/releases/download/v0.64.$RELEASE"
curl -fsSL --retry 2 "$url/$asset" -o "$folder/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$folder/checksums.txt"
(cd "$folder" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
test -x "$folder/gortex"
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
cat > "$LINK_RUN/replay.py" <<'PYWORKLOAD'
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import urllib.request

root = Path(os.environ['LINK_RUN'])
sys.path.insert(0, str(root))
from portable_links import Daemon

source = root / 'nushell'
header = 'crates/nu-protocol/src/errors/shell_error/mod.rs'
prefix = 'repo/crates/nu-protocol/src/errors/shell_error/'
content = (source / header).read_bytes()


def rows(daemon):
    url = daemon.store.resolve().as_uri() + '?mode=ro'
    with sqlite3.connect(url, uri=True, timeout=30) as database:
        return set(database.execute('''
            SELECT file_path, line, kind, from_id, to_id FROM edges_text
            WHERE view_gen=0 AND file_path LIKE '%.rs'
            AND kind IN ('calls','tests','imports','references','reads','instantiates','typed_as')
        '''))


def related(row):
    return row[0].startswith(prefix) or row[3].startswith(prefix) or row[4].startswith(prefix)


def site(row):
    return row[:4]


def restart(daemon, binary, label):
    daemon.stop()
    daemon.binary = binary
    daemon.log = (daemon.root / f'{label}.log').open('w')
    daemon.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(daemon.store),
                                 '--http-addr', f'127.0.0.1:{daemon.port}'], cwd=daemon.root,
                                env=daemon.env, stdin=subprocess.DEVNULL, stdout=daemon.log, stderr=subprocess.STDOUT)
    request = urllib.request.Request(f'http://127.0.0.1:{daemon.port}/v1/health', headers={'Authorization': 'Bearer trial-only'})
    daemon.wait(lambda: urllib.request.urlopen(request, timeout=3).status == 200, 'restart did not answer', limit=120)
    daemon.settle(12, limit=1200)


def state_report(label, arm, current, expected):
    for what, sample in (("fresh", expected), ("observed", current)):
        witnesses = sorted(row for row in sample if row[0].endswith("/shell_error/generic.rs")
                           and row[1] in (52,159) and "ErrorSource" in row[4])
        print("NUSHELL ALIAS WITNESS", arm, label, what, witnesses, flush=True)
    before = {item for item in expected if related(item)}
    sites = {site(item) for item in before}
    actual = {item for item in current if related(item) or site(item) in sites}
    comparable = {item for item in expected if related(item) or site(item) in sites}
    lost, new = comparable - actual, actual - comparable
    print('NUSHELL RECOVERY', arm, label, len(comparable), len(actual), 'missing', len(lost), 'extra', len(new), flush=True)
    for tag, differences in (('LOSS', lost), ('EXTRA', new)):
        for row in sorted(differences)[:12]:
            print('NUSHELL', arm, label, tag, row, flush=True)
    return bool(lost or new)


results = {}
for arm in ('base', 'trial'):
    binary = str(root / "bin" / arm)
    fresh = Daemon(root / f'fresh-{arm}', binary, 29657, [('main', source)])
    try:
        expected = rows(fresh)
        assert len({item for item in expected if related(item)}) > 200
    finally:
        fresh.stop()
    for release in (int(os.environ["RELEASE"]),):
        official = next(path for path in (root / f'release{release}').rglob('gortex') if path.is_file() and os.access(path, os.X_OK))
        daemon = Daemon(root / f'upgrade-{arm}-{release}', str(official), 29657, [('main', source)])
        try:
            restart(daemon, binary, 'upgrade')
            outcomes = [state_report(f'{release}-upgraded', arm, rows(daemon), expected)]
            (daemon.repo / header).unlink()
            daemon.settle(12, limit=1200)
            removed = rows(daemon)
            still_points = [item for item in removed if item[4].split('::', 1)[0] == 'repo/' + header]
            print('NUSHELL REMOVAL', arm, release, 'stale-targets', len(still_points), flush=True)
            outcomes.append(bool(still_points))
            (daemon.repo / header).write_bytes(content)
            daemon.settle(12, limit=1200)
            outcomes.append(state_report(f'{release}-restored', arm, rows(daemon), expected))
            restart(daemon, binary, 'restarted')
            outcomes.append(state_report(f'{release}-reopened', arm, rows(daemon), expected))
            results[arm, release] = outcomes
        finally:
            if not daemon.log.closed:
                daemon.stop()
print('RESULT Nushell Rust path recovery evidence', results, flush=True)
PYWORKLOAD
python3 -I "$LINK_RUN/replay.py"
