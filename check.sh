#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/kotlin-lambda-delete"
export FIELD_GO_TYPES=0
mkdir -p "$LINK_RUN/bin"
base=9b34505bd31df60cee09075f279316e9e8cafcda
pin=6cafd4cd7929e379e64b30c2b99182c4cdaaca5c
git fetch -q origin +refs/pull/3714/head:refs/remotes/pr/3714
test "$(git rev-parse refs/remotes/pr/3714)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 99b0cb1412ca3e1263e910060d92f35b42706e58
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
ln "$LINK_RUN/bin/base" "$LINK_RUN/bin/control"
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
cat > "$LINK_RUN/delete.py" <<'PYDELETE'
import json, math, os, shutil, sqlite3, subprocess, sys, time
from pathlib import Path
sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
project = sys.argv[1]
fixture = root / project
koin = "projects/core/koin-core/src/"
provider = koin + "commonMain/kotlin/org/koin/dsl/ModuleDSL.kt"
caller = koin + "commonTest/kotlin/org/koin/dsl/ModuleCreationTest.kt"
module = koin + "commonMain/kotlin/org/koin/core/module/Module.kt"
scope = koin + "commonMain/kotlin/org/koin/core/scope/Scope.kt"


def query(daemon, sql, *args):
    with sqlite3.connect(daemon.store.resolve().as_uri() + "?mode=ro", uri=True, timeout=30) as graph:
        return graph.execute(sql, args).fetchall()


def targets(daemon, path, lines):
    fetched = query(daemon, """
       SELECT e.line, f.text, t.text FROM edges e JOIN edge_paths p ON p.key=e.file_key
       JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key
       WHERE e.view_gen=0 AND e.kind='calls' AND p.text=?
       ORDER BY e.line, f.text, t.text
       """, "repo/" + path)
    return {line: [t for number, from_id, t in fetched if number == line] for line in lines}


lines = (53, 67, 122)


def provider_visible(daemon):
    return bool(query(daemon, "SELECT EXISTS(SELECT 1 FROM nodes WHERE view_gen=0 AND file_path=?)", "repo/" + provider)[0][0])


def receiver_state(daemon, present):
    for found in targets(daemon, caller, lines).values():
        single = any(t.startswith("repo/" + module + "::Module.single") for t in found)
        get = any(t.startswith("repo/" + scope + "::Scope.get") for t in found)
        if single != present or get != present:
            return False
    return True


def observe(square, started, expected, message):
    deadline = started + 30
    while time.monotonic() < deadline:
        if square() == expected:
            return (time.monotonic() - started) * 1000
        time.sleep(.025)
    raise RuntimeError(message)


def summary(samples):
    ordered = sorted(samples)
    return {f'p{percentile}': round(ordered[math.ceil(len(ordered) * percentile / 100) - 1], 3)
            for percentile in (50, 95)}


def run(arm, pair):
    case = root / f'delete-{pair}-{arm}'
    daemon = Daemon(case, str(root / "bin" / arm), 29675, [("main", fixture)])
    path = daemon.repo / provider
    parked = case / "saved.kt"
    try:
        assert provider_visible(daemon)
        assert all("single { Simple.ComponentB(get()) }" in (daemon.repo / caller).read_text().splitlines()[line - 1]
                   for line in lines)
        if arm == "trial":
            assert receiver_state(daemon, True)
        deletion, restoration, relink, detach = [], [], [], []
        for i in range(9):
            started = time.monotonic()
            path.rename(parked)
            removed = observe(lambda: provider_visible(daemon), started, False, "provider still indexed")
            unlinked = observe(lambda: receiver_state(daemon, False), started, True, "old receiver edge survived deletion") if arm == "trial" else None
            if i:
                deletion.append(removed)
                if unlinked is not None:
                    detach.append(unlinked)
            time.sleep(.5)
            started = time.monotonic()
            parked.rename(path)
            returned = observe(lambda: provider_visible(daemon), started, True, "provider missing after restoration")
            linked = observe(lambda: receiver_state(daemon, True), started, True, "receiver edges did not return") if arm == "trial" else None
            if i:
                restoration.append(returned)
                if linked is not None:
                    relink.append(linked)
            print("DELETE", pair, arm, i, *(round(x,3) if x is not None else None for x in (removed,unlinked,returned,linked)), flush=True)
            time.sleep(.5)
        return dict(provider_delete=summary(deletion), provider_restore=summary(restoration),
                    all_receiver_links_detached=summary(detach) if detach else None,
                    all_receiver_links_restored=summary(relink) if relink else None)
    finally:
        if parked.exists():
            parked.rename(path)
        daemon.stop()
        shutil.rmtree(case)


for pair, order in enumerate((("base","control"),("base","trial"),("trial","base"))):
    print("PAIR DELETE", pair, json.dumps({arm: run(arm,pair) for arm in order}), flush=True)
print("RESULT real Koin provider deletion and restore witnessed", flush=True)
PYDELETE
test "$PART" = 1
fixture koin InsertKoinIO/koin 8525e1a6d912c973ba7514e11a713e486f77c0d0
python3 -I "$LINK_RUN/delete.py" koin
