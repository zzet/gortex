#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/java-override-release"
export FIELD_GO_TYPES=0
mkdir -p "$LINK_RUN/bin"
stage=220b2c599f933ef76d0d1395377b4180dac54fe0
startup=302f71221dc6e7f1ecf5adcac0782a2ca4ea8bea
java=c5ec402bf8e3c51fc40ac8cd2598ba2a1a62fc8c
flow=dc410336d07149c3736b8431e70f66b2a91fccf1
rust=f8d44b30cf44b4d3e9efd6a84b037ce3b73f9b77
pins=("3737:$stage" "3736:$startup" "3729:$java" "3732:$flow" "3722:$rust")
for pair in "${pins[@]}"; do
  pr=${pair%:*}
  sha=${pair#*:}
  git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
  test "$(git rev-parse "refs/remotes/pr/$pr")" = "$sha"
done
test "$(git rev-parse "$stage^{tree}")" = d803c27dfaba5c12a4a08a9fb8883daabdd03bd3
merge_into() {
  git -C "$1" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$2"
}
setup() {
  local dest=$1
  git worktree add -q --detach "$dest" "$stage"
  merge_into "$dest" "$startup"
  test "$(git -C "$dest" rev-parse HEAD^{tree})" = f42434581bd805a18dc94b4cb867b4788c745137
}
setup "$LINK_RUN/trial"
for revision in "$java" "$flow" "$rust"; do merge_into "$LINK_RUN/trial" "$revision"; done
verified=$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})
test "$verified" = 06f07726cb7820de54564243d2a93f68c6b11185
printf 'Exact combined Go, startup, Java, flow and Rust tree %s\n' "$verified"
(cd "$LINK_RUN/trial" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/trial" ./cmd/gortex/)
case "$PART" in 1) release=15;; 2) release=16;; *) exit 2;; esac
asset=gortex_linux_amd64.tar.gz
url="https://github.com/zzet/gortex/releases/download/v0.64.$release"
mkdir -p "$LINK_RUN/assets"
curl -fsSL --retry 2 "$url/$asset" -o "$LINK_RUN/assets/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$LINK_RUN/assets/checksums.txt"
(cd "$LINK_RUN/assets" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
retrieved=$(find "$LINK_RUN/assets" -type f -name gortex -print -quit)
test -x "$retrieved"
cp "$retrieved" "$LINK_RUN/bin/release"
mkdir "$LINK_RUN/gson"
pin_gson=b41030d3dc965eca1b0a0f1c35ce185dd8e80e99
curl -fsSL --retry 2 "https://codeload.github.com/google/gson/tar.gz/$pin_gson" -o "$LINK_RUN/source.tgz"
gzip -dc "$LINK_RUN/source.tgz" > "$LINK_RUN/source.tar"
test "$(git get-tar-commit-id < "$LINK_RUN/source.tar")" = "$pin_gson"
tar -xf "$LINK_RUN/source.tar" -C "$LINK_RUN/gson" --strip-components=1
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
cat > "$LINK_RUN/review.py" <<'PYREVIEW'
import json, os, shutil, sqlite3, subprocess, sys, time
from pathlib import Path
sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "gson"
changed = root / "changed"
file = "extras/src/main/java/com/google/gson/graph/GraphAdapterBuilder.java"
old = "currentName = in.nextString();"
new = "currentName = null;"
original = (fixture / file).read_text()
assert original.count(old) == 1 and old in original.splitlines()[180]
shutil.copytree(fixture, changed)
(changed / file).write_text(original.replace(old, new, 1))
trial = str(root / "bin" / "trial")
release = str(root / "bin" / "release")


def edges(d):
    sql = """SELECT source.text,target.text,e.origin,e.confidence_label,e.tier,hex(e.meta),e.is_unresolved
             FROM edges e JOIN symbol_ids source ON source.key=e.from_key
             JOIN symbol_ids target ON target.key=e.to_key
             JOIN edge_paths p ON p.key=e.file_key
             WHERE e.kind='calls' AND e.view_gen=0 AND e.line=181 AND p.text=?
             ORDER BY source.text,target.text,e.origin"""
    with sqlite3.connect(d.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=30) as graph:
        return graph.execute(sql, ("repo/" + file,)).fetchall()


def show(d, state):
    result = edges(d)
    print("GSON", sys.argv[1], state, json.dumps(result), flush=True)
    return result


def reopen(d, binary):
    d.stop()
    d.binary = binary
    d.log = (d.root / "restart.log").open("a")
    d.p = subprocess.Popen([binary, "daemon", "start", "--backend-path", str(d.store),
                            "--http-addr", f"127.0.0.1:{d.port}"],
                           cwd=d.root, env=d.env, stdin=subprocess.DEVNULL,
                           stdout=d.log, stderr=subprocess.STDOUT)
    d.settle(10)


trees = [("original", fixture), ("removed", changed)]
expected = Daemon(root / "fresh", trial, 29778, trees)
try:
    want = show(expected, "fresh")
    assert len(want) == 2, want
    assert {row[1].split("::")[-1] for row in want} == {"JsonReader.nextString", "JsonTreeReader.nextString"}, want
    assert {row[1].split("::")[-1]:row[2] for row in want} == {
        "JsonReader.nextString": "ast_resolved", "JsonTreeReader.nextString": "speculative"
    }, want
    assert all(b"override" in bytes.fromhex(row[5]) and b"speculative" in bytes.fromhex(row[5]) and not row[6]
               for row in want), want
finally:
    expected.stop()
d = Daemon(root / "upgrade", release, 29779, trees)
try:
    show(d, "release")
    current = d.repo / file
    temporary = d.root / "incoming.java"
    temporary.write_text(original.replace(old, new, 1))
    os.replace(temporary, current)
    d.settle(8)
    show(d, "release-removed")
    temporary.write_text(original)
    os.replace(temporary, current)
    d.settle(8)
    show(d, "release-restored")
    reopen(d, trial)
    show(d, "upgraded")
    temporary.write_text(original.replace(old, new, 1))
    os.replace(temporary, current)
    d.wait(lambda: edges(d) == [], "removed caller is still in the graph", limit=90)
    assert show(d, "removed") == []
    temporary.write_text(original)
    os.replace(temporary, current)
    deadline = time.monotonic() + 90
    expected_targets = {row[1] for row in want}
    while time.monotonic() < deadline:
        if {row[1] for row in edges(d)} == expected_targets:
            break
        time.sleep(.5)
    d.settle(6)
    restored = show(d, "restored")
    if restored != want:
        want_by_target = {row[1]: row for row in want}
        print("GSON RESTORE DELTA", sys.argv[1], json.dumps({
            "missing_targets": sorted(expected_targets - {row[1] for row in restored}),
            "rows_differing_from_fresh": [row for row in restored if want_by_target.get(row[1]) != row],
        }), flush=True)
        reopen(d, trial)
        show(d, "after-restore-restart")
        raise AssertionError("restored caller differs from the fresh targets or payload")
    d.git("checkout", "-q", "removed")
    d.wait(lambda: edges(d) == [], "branch without caller retained the edge", limit=90)
    assert show(d, "branch-removed") == []
    d.git("checkout", "-q", "original")
    d.wait(lambda: edges(d) == want, "branch with caller did not restore fresh edges", limit=90)
    assert show(d, "branch-restored") == want
    reopen(d, trial)
    assert show(d, "restarted") == want
finally:
    d.stop()
print("RESULT real Gson logical, origin, and dispatch metadata parity after save, branch switch, and reopen", flush=True)
PYREVIEW
python3 -I "$LINK_RUN/review.py" "$release"
