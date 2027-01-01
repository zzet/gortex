#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/fastapi-watcher"
mkdir -p "$LINK_RUN/bin"
base=9b34505bd31df60cee09075f279316e9e8cafcda
pin=f48a617761a1177f83c0811eb2c45556024154b4
git fetch -q origin +refs/pull/2742/head:refs/remotes/pr/2742
test "$(git rev-parse refs/remotes/pr/2742)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 5c0890adc529dac9252a4fc1748f4638a488ce50
for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
done
export FIELD_GO_TYPES=1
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
fixture fastapi fastapi/fastapi 628c34e0cae200564d191c95d7edea78c88c4b5e
export ROOT_LAYER_FIXTURE="$LINK_RUN/fastapi-tracked"
mkdir -p "$ROOT_LAYER_FIXTURE"
cp -R "$LINK_RUN/fastapi/fastapi" "$ROOT_LAYER_FIXTURE/fastapi"
cp "$LINK_RUN/fastapi/pyproject.toml" "$ROOT_LAYER_FIXTURE/pyproject.toml"
case "$PART" in 1) export ARM=base;; 2) export ARM=trial;; *) exit 2;; esac
cat > "$LINK_RUN/caller_watch.py" <<'PY'
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = Path(os.environ["ROOT_LAYER_FIXTURE"])
version = root / "version"
without = root / "without"
edited = root / "edited"
for copy in (version, without, edited):
    shutil.copytree(fixture, copy)
manifest = "pyproject.toml"
init = "fastapi/__init__.py"
old = "starlette>=0.40.0,<0.47.0"
new = "starlette>=0.46.0,<0.47.0"
text = (version / manifest).read_text()
assert text.count(old) == 1
(version / manifest).write_text(text.replace(old, new))
(without / manifest).unlink()
with (edited / init).open("a") as out:
    out.write("\nreview_context_probe = 1\n")

arm = os.environ["ARM"]
binary = str(root / "bin" / arm)
d = Daemon(root / arm, binary, 29648, [("original", fixture), ("version", version), ("without", without)])

def read(sql, args=()):
    with sqlite3.connect(d.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=30) as data:
        return data.execute(sql, args).fetchall()

def file_stamp(path):
    stamp = read("SELECT content_hash FROM files WHERE view_gen=0 AND file_path=?", ("repo/" + path,))
    return stamp[0][0] if stamp else None

def witnesses():
    return read("""SELECT DISTINCT src.text,dst.text,e.kind,e.origin,e.confidence_label
        FROM edges e JOIN symbol_ids src ON src.key=e.from_key
        JOIN symbol_ids dst ON dst.key=e.to_key
        JOIN edge_paths p ON p.key=e.file_key
        WHERE e.view_gen=0 AND e.kind IN ('imports','calls')
        AND p.text IN ('repo/fastapi/applications.py','repo/fastapi/security/oauth2.py')
        AND dst.text LIKE 'repo/fastapi/%'
        ORDER BY src.text,dst.text,e.kind,e.origin,e.confidence_label""")

def module_rows():
    return read("""SELECT DISTINCT src.text,dst.text FROM edges e
        JOIN symbol_ids src ON src.key=e.from_key JOIN symbol_ids dst ON dst.key=e.to_key
        WHERE e.kind='depends_on_module' AND e.view_gen=0 AND dst.text LIKE '%starlette@%'
        ORDER BY src.text,dst.text""")

def manifest_state(label, constraint):
    d.settle(5, limit=120)
    actual = module_rows()
    matching = (not actual) if constraint is None else bool(actual) and all(constraint in row[1] for row in actual)
    print("FASTAPI WATCHER", arm, label, "starlette_rows", len(actual), "correct_range", matching, flush=True)
    return matching

try:
    expected = witnesses()
    assert any("repo/fastapi/openapi/docs.py" in dst and kind == "imports" for _,dst,kind,_,_ in expected)
    assert sum(1 for src,_,kind,_,_ in expected if "oauth2.py" in src and kind == "imports") >= 4
    old_stamp = file_stamp(init)
    assert old_stamp
    checks = []

    def check(label):
        actual = witnesses()
        missing, extra = sorted(set(expected)-set(actual)), sorted(set(actual)-set(expected))
        print("FASTAPI WATCHER", arm, label, "links", len(actual), "missing", missing[:20], "extra", extra[:20], flush=True)
        checks.append(not (missing or extra))

    checks.append(manifest_state("initial", ">=0.40.0,<0.47.0"))
    d.put(edited, init)
    d.wait(lambda: file_stamp(init) not in (None, old_stamp), "ordinary source save was not indexed", limit=90)
    d.settle(5, limit=120)
    check("ordinary source save")
    d.put(fixture, init)
    d.wait(lambda: file_stamp(init) == old_stamp, "restored source save was not indexed", limit=90)
    d.settle(5, limit=120)
    check("ordinary source restore")

    d.put(version, manifest)
    checks.append(manifest_state("manifest save", ">=0.46.0,<0.47.0"))
    check("manifest save")
    d.put(without, manifest)
    d.wait(lambda: file_stamp(manifest) is None, "manifest deletion was not observed", limit=90)
    checks.append(manifest_state("manifest deleted", None))
    check("manifest deleted")
    d.put(fixture, manifest)
    checks.append(manifest_state("manifest restored", ">=0.40.0,<0.47.0"))
    check("manifest restored")

    for branch, constraint in (("version", ">=0.46.0,<0.47.0"), ("without", None), ("original", ">=0.40.0,<0.47.0")):
        d.git("checkout", "-q", branch)
        checks.append(manifest_state("branch "+branch, constraint))
        check("branch "+branch)
    d.stop()
    d.log = (d.root / "restart.log").open("a")
    d.p = subprocess.Popen([binary, "daemon", "start", "--backend-path", str(d.store),
                            "--http-addr", f"127.0.0.1:{d.port}"],
                           cwd=d.root, env=d.env, stdin=subprocess.DEVNULL,
                           stdout=d.log, stderr=subprocess.STDOUT)
    checks.append(manifest_state("reopened", ">=0.40.0,<0.47.0"))
    check("reopened")
    print("RESULT live FastAPI", arm, sum(checks), "of", len(checks), flush=True)
    if arm == "trial":
        assert all(checks), checks
finally:
    d.stop()
PY
python3 -I "$LINK_RUN/caller_watch.py"
