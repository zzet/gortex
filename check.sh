#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-fields-nomad-cold"
mkdir -p "$LINK_RUN/bin"
base=6078d189758823ad2288b4295e0da2d58380628e
pin=33d67f7bccfe83c65471ed96d6d1dd7e7c531715
git fetch -q origin +refs/pull/3701/head:refs/remotes/pr/3701
test "$(git rev-parse refs/remotes/pr/3701)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 5d069b33a55d09a5d45c94ae57c64a1841f597f2
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
export FIELD_GO_TYPES=0
nomad=d7d6b9c2844222284be750cc647d8c363498c5b4
mkdir -p "$LINK_RUN/nomad"
curl -fsSL --retry 2 "https://codeload.github.com/hashicorp/nomad/tar.gz/$nomad" -o "$LINK_RUN/nomad.tgz"
gzip -dc "$LINK_RUN/nomad.tgz" > "$LINK_RUN/nomad.tar"
test "$(git get-tar-commit-id < "$LINK_RUN/nomad.tar")" = "$nomad"
tar -xf "$LINK_RUN/nomad.tar" -C "$LINK_RUN/nomad" --strip-components=1 --wildcards --wildcards-match-slash '*.go' '*/go.mod' '*/go.sum'
rm "$LINK_RUN/nomad.tar" "$LINK_RUN/nomad.tgz"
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
        self.index_started = time.monotonic()
        self.index_cpu, _ = cpu(self.p.pid)
        self.index_writes = next(int(line.split()[1]) for line in open(f"/proc/{self.p.pid}/io")
                                if line.startswith("write_bytes:"))
        self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '30m', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, 'the repository could not be tracked')
        self.settle(15)

    def fail(self, why):
        self.log.flush()
        output = (self.root / 'stdout.txt').read_text(errors='replace').splitlines()
        say(why, '\n'.join(output[:12] + output[-25:]))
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
cat > "$LINK_RUN/cold.py" <<'PYCOLD'
from contextlib import closing
import json
import os
from pathlib import Path
import shutil
import sqlite3
import statistics
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon, cpu

root = Path(os.environ["LINK_RUN"])
corpus = root / "nomad"
assert len(list(corpus.rglob("*.go"))) > 1000

def from_proc(pid, file, field):
    for line in Path(f"/proc/{pid}/{file}").read_text().splitlines():
        key, _, value = line.partition(":")
        if key == field:
            return int(value.split()[0])
    raise ValueError(f"{field} is not available")

class ColdDaemon(Daemon):
    def settle(self, seconds, limit=900):
        deadline = time.monotonic() + limit
        previous, _ = cpu(self.p.pid)
        quiet = None
        while time.monotonic() < deadline and self.p.poll() is None:
            time.sleep(1)
            current, children = cpu(self.p.pid)
            try:
                with closing(sqlite3.connect(f"{self.store.resolve().as_uri()}?mode=ro", uri=True, timeout=5)) as store:
                    indexed = store.execute("SELECT EXISTS(SELECT 1 FROM edges WHERE view_gen=0)").fetchone()[0]
                    busy = store.execute("SELECT EXISTS(SELECT 1 FROM repo_work_outstanding)").fetchone()[0]
            except sqlite3.Error:
                indexed, busy = False, True
            if indexed and not busy and not children and current - previous < 0.18:
                quiet = quiet or (time.monotonic(), current)
                if time.monotonic() - quiet[0] >= seconds:
                    self.wall_time = quiet[0] - self.index_started
                    self.cpu_time = quiet[1] - self.index_cpu
                    return
            else:
                quiet = None
            previous = current
        self.fail("cold graph did not settle with no outstanding work")

def run(side, pair):
    build = "base" if side == "control" else side
    attempt = root / f"cold-{pair}-{side}"
    d = ColdDaemon(attempt, str(root / "bin" / build), 29755, [("nomad", corpus)])
    try:
        sample = {
            "wall_s": d.wall_time,
            "cpu_s": d.cpu_time,
            "peak_rss_kib": from_proc(d.p.pid, "status", "VmHWM"),
            "written_bytes": from_proc(d.p.pid, "io", "write_bytes") - d.index_writes,
            "store_bytes": sum(file.stat().st_size for file in attempt.glob("store.sqlite*")),
        }
        with closing(sqlite3.connect(f"{d.store.resolve().as_uri()}?mode=ro", uri=True, timeout=10)) as store:
            sample["nodes"] = store.execute("SELECT count(*) FROM nodes").fetchone()[0]
            sample["edges"] = store.execute("SELECT count(*) FROM edges WHERE view_gen=0").fetchone()[0]
        assert sample["nodes"] > 10000 and sample["edges"] > 10000
        assert sample["wall_s"] > 0 and sample["written_bytes"] > 0
        print("COLD", pair, side, json.dumps(sample), flush=True)
        return sample
    finally:
        d.stop()
        shutil.rmtree(attempt)

pairs = []
for number in range(1, 6):
    order = ("base", "trial") if number % 2 else ("trial", "base")
    pairs.append({side: run(side, number) for side in order})
control = {side: run(side, 0) for side in ("base", "control")}
for metric in ("wall_s", "cpu_s", "peak_rss_kib", "written_bytes", "store_bytes"):
    ratios = [row["trial"][metric] / row["base"][metric] for row in pairs]
    print("COLD SUMMARY", metric, "paired ratios", ratios, "median", statistics.median(ratios),
          "same-main", control["control"][metric] / control["base"][metric], flush=True)
print("RESULT Go-only Nomad cold cost measured in five opposing pairs and one control", flush=True)

PYCOLD
nproc
go version
python3 -I "$LINK_RUN/cold.py"
