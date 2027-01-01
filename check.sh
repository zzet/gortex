#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-bare-hierarchy-release-replay"
mkdir -p "$LINK_RUN/bin"
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=ef9f066ca404acbdaf804667a603b43ac75cf6fb
git fetch -q origin +refs/pull/3709/head:refs/remotes/pr/3709
test "$(git rev-parse refs/remotes/pr/3709)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = ca5de386b46b878a7853b7dfe5286d9b522e269f
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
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
test "$PART" = 1
export FIELD_GO_TYPES=1
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
pushd "$LINK_RUN/grpc" >/dev/null
folder=internal/xds/clients/grpctransport
grep -q '^package grpctransport$' "$folder/grpc_transport_test.go"
grep -q '^package grpctransport_test$' "$folder/grpc_transport_ext_test.go"
for f in "$folder/grpc_transport_test.go" "$folder/grpc_transport_ext_test.go"; do grep -q '^type testCredentials struct' "$f"; done
cat > "$folder/gortex_comparison_ext_test.go" <<'GOFIXTURE'
package grpctransport_test

import (
    "google.golang.org/grpc/credentials"
    "google.golang.org/grpc/internal/xds/clients/grpctransport"
)

type Config struct{}
type validationEmbedded struct{ *testCredentials }
func (*validationEmbedded) TransportCredentials() credentials.TransportCredentials { return nil }
type validationBareConfig Config
type validationQualifiedConfig grpctransport.Config
type validationQualifiedEmbed struct{ grpctransport.Config }
GOFIXTURE
gofmt -w "$folder/gortex_comparison_ext_test.go"
popd >/dev/null
cat > "$LINK_RUN/restore_hierarchy.py" <<'PY'
import os
from pathlib import Path
import sqlite3
import sys

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
folder = "repo/internal/xds/clients/grpctransport/"
probe = folder + "gortex_comparison_ext_test.go"
external = folder + "grpc_transport_ext_test.go"
parent = external + "::testCredentials"
comp = ("composes", probe + "::validationEmbedded")
over = ("overrides", probe + "::validationEmbedded.TransportCredentials")
controls = {
    ("extends", probe + "::validationBareConfig"): probe + "::Config",
    ("extends", probe + "::validationQualifiedConfig"): folder + "grpc_transport.go::Config",
    ("composes", probe + "::validationQualifiedEmbed"): folder + "grpc_transport.go::Config",
}


def query(daemon, statements, args=()):
    uri = f"{daemon.store.resolve().as_uri()}?mode=ro"
    with sqlite3.connect(uri, uri=True, timeout=30) as graph:
        return graph.execute(statements, args).fetchall()


def file_edges(daemon):
    return query(daemon, """
        SELECT count(*) FROM edges e JOIN edge_paths p ON p.key=e.file_key
        WHERE e.view_gen=0 AND p.text=?
    """, (external,))[0][0]


def rows(daemon, state, arm):
    raw = query(daemon, """
        SELECT e.kind, f.text, t.text FROM edges e
        JOIN edge_paths p ON p.key=e.file_key
        JOIN symbol_ids f ON f.key=e.from_key
        JOIN symbol_ids t ON t.key=e.to_key
        WHERE e.view_gen=0 AND p.text=? AND e.kind IN ('composes','extends','overrides')
        ORDER BY e.kind, f.text, t.text
    """, (probe,))
    observed = {}
    for kind, src, dest in raw:
        observed.setdefault((kind, src), set()).add(dest)
        print("PHYSICAL RESTORE", arm, state, kind, src, dest, flush=True)
    for key, target in controls.items():
        assert observed.get(key) == {target}, (arm, state, key, observed.get(key))
    return observed


observed = {}
for position, side in enumerate(("base", "trial"), 1):
    case = root / f"arm-{side}"
    d = Daemon(case, str(root / "bin" / side), 28230+position, [("main",root/"grpc")])
    try:
        assert file_edges(d) > 10
        observed[side,"fresh"] = rows(d,"fresh",side)
        path = d.repo / external.removeprefix("repo/")
        parked = case / "parked.go"
        path.rename(parked)
        d.wait(lambda: file_edges(d)==0,"removed Go test file still indexed",limit=120)
        d.settle(5)
        assert not path.exists()
        observed[side,"removed"] = rows(d,"removed",side)
        parked.rename(path)
        d.wait(lambda: file_edges(d)>10,"restored Go test file not indexed",limit=120)
        d.settle(5)
        assert path.is_file()
        observed[side,"restored"] = rows(d,"restored",side)
    finally:
        d.stop()

for state in ("fresh","restored"):
    got = observed["trial",state]
    assert got.get(comp)=={parent}, (state, got.get(comp), parent)
    assert got.get(over)=={parent+".TransportCredentials"}, (state, got.get(over))
removed = observed["trial","removed"]
for key in (comp,over):
    targets = removed.get(key,set())
    assert all(t.startswith("unresolved::") for t in targets), (key,targets)
print("RESULT real external Go hierarchy deletion and restoration verified", flush=True)
PY
python3 -I "$LINK_RUN/restore_hierarchy.py"
