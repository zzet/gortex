#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/startup-library-replay" FIELD_GO_TYPES=0 FOLDER=zap
base=6078d189758823ad2288b4295e0da2d58380628e
pin=d344105484efab8d521f345600006f319ca03348
mkdir -p "$LINK_RUN/bin"
git fetch -q origin +refs/pull/3747/head:refs/remotes/pr/3747
test "$(git rev-parse refs/remotes/pr/3747)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/src-$arm" "$base"; done
git -C "$LINK_RUN/src-trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/src-trial" rev-parse HEAD^{tree})" = fa7d3b5510dd2d32f5f25a5ebd44be9ee88ed95a

for arm in base trial; do
  (cd "$LINK_RUN/src-$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
done
case "$PART" in
  1|2) release=$((14+PART))
       asset=gortex_linux_amd64.tar.gz
       url="https://github.com/zzet/gortex/releases/download/v0.64.$release"
       mkdir -p "$LINK_RUN/assets"
       curl -fsSL --retry 2 "$url/$asset" -o "$LINK_RUN/assets/$asset"
       curl -fsSL --retry 2 "$url/checksums.txt" -o "$LINK_RUN/assets/checksums.txt"
       (cd "$LINK_RUN/assets" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
       binary=$(find "$LINK_RUN/assets" -type f -name gortex -print -quit)
       test -x "$binary"
       cp "$binary" "$LINK_RUN/bin/release"
       ;;
  3) ;;
  *) exit 2 ;;
esac
fixture() {
  local name=$1 repo=$2 pin=$3
  local dest="$LINK_RUN/$name"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$repo/tar.gz/$pin" -o "$dest/source.tar.gz"
  gzip -dc "$dest/source.tar.gz" > "$dest/source.tar"
  test "$(git get-tar-commit-id < "$dest/source.tar")" = "$pin"
  tar -xf "$dest/source.tar" -C "$dest" --strip-components=1 --exclude='source.tar' --exclude='source.tar.gz'
  rm "$dest/source.tar" "$dest/source.tar.gz"
}
fixture caddy caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca
fixture zap uber-go/zap 5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f
grep -q '"go.uber.org/zap"' "$LINK_RUN/caddy/admin.go"
grep -q '^module go.uber.org/zap$' "$LINK_RUN/zap/go.mod"
test ! -e "$LINK_RUN/caddy/.gortex.yaml"
test ! -e "$LINK_RUN/zap/.gortex.yaml"
cat > "$LINK_RUN/portable_links.py" <<'PYLINK'
import json, os, shutil, subprocess, sys, time, urllib.request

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
    def __init__(self, root, binary, port, trees, application):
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
        app = root / 'caddy'
        shutil.copytree(application, app)
        for args in (
                ['init', '-q', '-b', 'main'],
                ['add', '-A', '-f', '.'],
                ['commit', '--quiet', '-m', 'original fixture']):
            subprocess.run(['git', '-c', 'user.name=Validation', '-c', 'user.email=validation@example.invalid', *args],
                           cwd=app, env=self.env, stdout=subprocess.DEVNULL, check=True)
        config = root / 'home' / 'gortex' / 'config.yaml'
        config.parent.mkdir(parents=True, exist_ok=True)
        repos = [{'name': name, 'path': str(path), 'workspace': 'service'}
                 for name, path in (('zap', self.repo), ('caddy', app))]
        config.write_text(json.dumps({'repos': repos}) + '\n')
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
cat > "$LINK_RUN/observe.py" <<'PYOBS'
import os
import json
import time
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import urllib.request

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
primary = root / "caddy"
lib = root / "zap"
caller = "caddy/admin.go"
logger = "zap/logger.go"
new_func = b"""
func validationCrossRepositoryLogger() {
    validationLog := zap.NewNop()
    _ = validationLog.Sync()
}
"""


def graph(d, sql, *params):
    with sqlite3.connect(f"{d.store.resolve().as_uri()}?mode=ro", uri=True, timeout=30) as db:
        return db.execute(sql, params).fetchall()


def file_nodes(d, filename):
    return graph(d, "SELECT count(*) FROM nodes WHERE view_gen=0 AND file_path=? AND kind='file'", filename)[0][0]


def report(d, arm, phase):
    rows = graph(d, """SELECT e.kind, f.text, t.text FROM edges e
        JOIN edge_paths p ON p.key=e.file_key
        JOIN symbol_ids f ON f.key=e.from_key
        JOIN symbol_ids t ON t.key=e.to_key
        WHERE p.text=? AND e.view_gen=0
        AND (e.kind='imports' OR (e.kind='calls' AND f.text LIKE '%::validationCrossRepositoryLogger'))
        ORDER BY e.kind, f.text, t.text""", caller)
    imports = sorted({target for kind, _, target in rows if kind == "imports" and (
        target.startswith("zap/") or "go.uber.org/zap" in target)})
    calls = sorted({target for kind, _, target in rows if kind == "calls"})
    assert imports, (arm, phase, rows)
    print("CADDY FOREIGN", arm, phase, "imports", imports, "calls", calls, flush=True)
    return imports, calls


def reopen(d, binary):
    d.binary = str(binary)
    d.log = (d.root / "stdout.txt").open("a")
    d.p = subprocess.Popen(
        [d.binary, "daemon", "start", "--backend-path", str(d.store), "--http-addr", f"127.0.0.1:{d.port}"],
        cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT,
    )
    def healthy():
        request = urllib.request.Request(f"http://127.0.0.1:{d.port}/v1/health", headers={"Authorization": "Bearer trial-only"})
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.status == 200
    d.wait(healthy, "reopened graph did not answer")
    d.settle(12)


def track_app(d):
    app = d.root / "caddy"
    subprocess.run([d.binary, "track", "--loading-wait", "18m", "--wait", "--wait-timeout", "18m", str(app)],
                   cwd=app, env=d.env, check=True, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: file_nodes(d, caller) > 0, "Caddy admin file was not indexed")
    d.settle(12)
    selected = graph(d, "SELECT file_path, workspace_id FROM nodes WHERE view_gen=0 AND kind='file' AND file_path IN (?,?) ORDER BY file_path", caller, logger)
    print("OPERATOR WORKSPACE FILES", selected, flush=True)
    assert selected == [(caller, 'service'), (logger, 'service')], selected
    return app


def exact_targets(d, phase):
    rows = graph(d, """
        SELECT f.text,t.text FROM edges e
        JOIN symbol_ids f ON f.key=e.from_key
        JOIN symbol_ids t ON t.key=e.to_key
        WHERE e.view_gen=0 AND e.kind='calls' AND f.text IN (?,?)
        ORDER BY 1,2
    """, f"{caller}::validationCrossRepositoryLogger", f"{caller}::validationCrossRepositoryControl")
    print("CADDY WARM STARTUP", phase, rows, flush=True)
    return {(f.rsplit("::", 1)[1], t) for f, t in rows}


def append_probe(app, function):
    file = app / "admin.go"
    file.write_bytes(file.read_bytes() + f"""
func validationCrossRepositoryLogger() *zap.Logger {{ return zap.{function}() }}
func validationCrossRepositoryControl() (*zap.Logger, error) {{ return zap.NewProduction() }}
""".encode())


def check_marker(d):
    rows = graph(d, """
        SELECT count(*) FROM nodes
        WHERE view_gen=0 AND file_path=? AND name='ValidationWarmStartupLibraryMarker'
    """, logger)
    assert rows[0][0] > 0, "library change never reached the graph"


def saved_replay(arm, part):
    upgraded = root / "bin" / arm
    initial = root / "bin" / "release"
    d = Daemon(root / ("saved-" + arm), str(initial), 27640, [("main", lib)], primary)
    try:
        app = track_app(d)
        append_probe(app, "NewNop")
        d.settle(12)
        assert exact_targets(d, f"{arm} released") == old_targets
        d.stop()
        reopen(d, upgraded)
        assert exact_targets(d, f"{arm} upgraded") == old_targets
        d.stop()
        config = d.root / "home" / "gortex" / "config.yaml"
        repos = [("caddy", app), ("zap", d.repo)]
        if part == 2:
            repos.reverse()
        config.write_text(json.dumps({"repos": [
            {"name": name, "path": str(path), "workspace": "service"} for name, path in repos
        ]}) + "\n")
        future = time.time() + 2
        for path in d.repo.rglob("*.go"):
            os.utime(path, (future, future))
        target = d.repo / "logger.go"
        target.write_bytes(target.read_bytes() + marker)
        path = app / "admin.go"
        previous = path.read_bytes()
        assert previous.count(b"return zap.NewNop() }") == 1
        updated = previous.replace(b"return zap.NewNop() }", b"return zap.NewExample() }")
        path.write_bytes(updated)
        reopen(d, upgraded)
        check_marker(d)
        after = exact_targets(d, f"{arm} offline app edit and library sweep")
        path.write_bytes(updated + b"\n// Unrelated ordinary edit.\n")
        d.settle(12)
        saved = exact_targets(d, f"{arm} ordinary save")
        d.stop()
        reopen(d, upgraded)
        reopened = exact_targets(d, f"{arm} second reopen")
        return after, saved, reopened
    finally:
        d.stop()


marker = b"\nfunc ValidationWarmStartupLibraryMarker() {}\n"
real_choice = "validationCrossRepositoryLogger"
old_targets = {
    (real_choice, "zap/logger.go::NewNop"),
    ("validationCrossRepositoryControl", "zap/logger.go::NewProduction"),
}
part = int(os.environ["PART"])
observed = {arm: saved_replay(arm, part) for arm in ("base", "trial")}

append_probe(primary, "NewExample")
target = lib / "logger.go"
target.write_bytes(target.read_bytes() + marker)
fresh = Daemon(root / "fresh", str(root / "bin" / "trial"), 27640, [("main", lib)], primary)
try:
    track_app(fresh)
    check_marker(fresh)
    expected = exact_targets(fresh, "trial fresh")
finally:
    fresh.stop()
assert expected == {((name, "zap/logger.go::NewExample") if name == real_choice else (name, target))
                    for name, target in old_targets}, expected
assert all(state == expected for state in observed["trial"]), (part, expected, observed)
print("RESULT real Caddy and Zap library startup", part, "base parity",
      [state == expected for state in observed["base"]], flush=True)

PYOBS
python3 -I "$LINK_RUN/observe.py"
