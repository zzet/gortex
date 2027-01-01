#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/nushell-cargo-lock-parity"
export FIELD_GO_TYPES=0
mkdir -p "$LINK_RUN/bin"
base=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
pin=4775272209e463f592fe72ad2b17ed8686d49c41
git fetch -q origin +refs/pull/3523/head:refs/remotes/pr/3523
test "$(git rev-parse refs/remotes/pr/3523)" = "$pin"
git worktree add -q --detach "$LINK_RUN/trial" "$base"
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 1833e6d85203db7995aa88cc7dea8be9511340af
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
fixture nushell nushell/nushell 6567b9080a7f7e33ed588ac737e743e721791ae9
cat > "$LINK_RUN/review.py" <<'PY'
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
release = os.environ["RELEASE"]
binary = str(root / "bin" / "trial")
fixture = root / "nushell"
lock = "Cargo.lock"
manifest = "Cargo.toml"
member = "crates/nu-command/Cargo.toml"
source = "crates/nu-protocol/src/lib.rs"
lock_text = (fixture / lock).read_text()
old, new = 'itertools\nversion =', '0.15.9'
anchor = 'name = "itertools"\nversion = "0.15.0"'
assert lock_text.count(anchor) == 1
assert lock_text.count('"itertools 0.15.0"') > 5
manifest_text = (fixture / manifest).read_text()
member_text = (fixture / member).read_text()
assert manifest_text.count('itertools = "0.15"') == 1
assert member_text.count('itertools = { workspace = true }\n') == 1

adjustments = {
    "lock-version": (lock, lock_text.replace(anchor, 'name = "itertools"\nversion = "' + new + '"')
                     .replace('"itertools 0.15.0"', '"itertools ' + new + '"')),
    "lock-absent": (lock, None),
    "root-save": (manifest, manifest_text.replace('itertools = "0.15"', 'itertools = "0.14"')),
    "member-save": (member, member_text.replace('itertools = { workspace = true }\n', '')),
    "unrelated-save": (source, (fixture / source).read_text() + "\n// Cargo link parity control.\n"),
}

def data(daemon, sql, args=()):
    with sqlite3.connect(daemon.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=60) as database:
        return database.execute(sql, args).fetchall()

def snapshot(daemon):
    rows = data(daemon, """SELECT source.text,target.text,e.kind,e.line,e.origin,e.confidence_label
        FROM edges e JOIN symbol_ids source ON source.key=e.from_key
        JOIN symbol_ids target ON target.key=e.to_key
        JOIN edge_paths p ON p.key=e.file_key
        WHERE e.view_gen=0 AND
          (e.kind='package_workspace_member'
           OR (e.kind='references' AND target.text LIKE 'repo/Cargo.lock::package:%')
           OR (e.kind='depends_on_module' AND p.text LIKE '%Cargo.toml'))""")
    return set(rows)

def witness(rows, version):
    target = "repo/Cargo.lock::package:itertools@" + version
    return {row for row in rows if row[0].startswith("repo/" + member + "::") and row[1].startswith(target)}

def state(daemon, file):
    rows = data(daemon, "SELECT content_hash,size FROM files WHERE view_gen=0 AND file_path=?", ("repo/" + file,))
    return rows[0] if rows else None

def restart(daemon):
    daemon.stop()
    daemon.binary = binary
    daemon.log = (daemon.root / "restart.log").open("a")
    daemon.p = subprocess.Popen([binary,"daemon","start","--backend-path",str(daemon.store),
                                "--http-addr",f"127.0.0.1:{daemon.port}"], cwd=daemon.root, env=daemon.env,
                               stdin=subprocess.DEVNULL, stdout=daemon.log, stderr=subprocess.STDOUT)
    url = urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health", headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda: urllib.request.urlopen(url,timeout=5).status==200, "reopened daemon did not answer", limit=90)
    daemon.settle(10, limit=900)

def compare(actual, expected, label):
    diff = expected - actual, actual - expected
    print("CARGO PARITY", release, label, len(expected), len(actual), "missing",len(diff[0]),"extra",len(diff[1]), flush=True)
    for name, rows in zip(("missing","extra"), diff):
        for row in sorted(rows)[:18]:
            print("CARGO DELTA", release, label, name, row, flush=True)
    return not any(diff)

trees = {"original": fixture}
for label, (path, text) in adjustments.items():
    dest = root / label
    shutil.copytree(fixture, dest)
    target = dest / path
    if text is None:
        target.unlink()
    else:
        target.write_text(text)
    trees[label] = dest
expect = {}
for offset, (label, tree) in enumerate(trees.items()):
    d = Daemon(root / ("fresh-" + label), binary, 29620+offset, [("main",tree)])
    try:
        expect[label] = snapshot(d)
        print("CARGO FRESH", release,label,len(expect[label]),len(witness(expect[label],"0.15.0")),len(witness(expect[label],new)), flush=True)
    finally:
        d.stop()
assert witness(expect["original"],"0.15.0")
assert witness(expect["lock-version"],new)
assert not witness(expect["lock-version"],"0.15.0")
assert not witness(expect["member-save"],"0.15.0")
assert not any("Cargo.lock::package:" in r[1] for r in expect["lock-absent"])
assert expect["unrelated-save"] == expect["original"]

d = Daemon(root / "release-then-current", os.environ["LINK_RELEASE"], 29630, [("main",fixture)])
try:
    before = snapshot(d)
    assert not any("Cargo.lock::package:" in r[1] for r in before)
    restart(d)
    flags = [compare(snapshot(d), expect["original"], "upgrade")]
    for label, (path, text) in adjustments.items():
        previous = state(d,path)
        d.put(trees[label],path)
        if text is None:
            d.wait(lambda: state(d,path) is None, "file deletion was not observed", limit=120)
        else:
            d.wait(lambda: state(d,path) is not None and state(d,path) != previous, "file save was not observed", limit=120)
        d.settle(8,limit=900)
        flags.append(compare(snapshot(d),expect[label],label))
        edited = state(d,path)
        d.put(fixture,path)
        d.wait(lambda: state(d,path) is not None and state(d,path) != edited, "file restore was not observed", limit=120)
        d.settle(8,limit=900)
        flags.append(compare(snapshot(d),expect["original"],label+"-restore"))
    restart(d)
    flags.append(compare(snapshot(d),expect["original"],"restart"))
    print("RESULT exact Nushell candidate Cargo parity",release,sum(flags),len(flags),flush=True)
    assert all(flags),flags
finally:
    d.stop()
PY
python3 -I "$LINK_RUN/review.py"
