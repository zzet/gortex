#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-bare-hierarchy-versioned-replay"
mkdir -p "$LINK_RUN/bin"
base=172cd77b0f9774f865be9240112f12e0b7e42cea
pin=f6ac151a821c61f9d6da5f8b9441151d9df3a567
git fetch -q origin +refs/pull/3709/head:refs/remotes/pr/3709
test "$(git rev-parse refs/remotes/pr/3709)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
cat > "$LINK_RUN/compose.sh" <<'SHCOMPOSE'
#!/bin/bash
set -euo pipefail
pin=f6ac151a821c61f9d6da5f8b9441151d9df3a567
test "$(git rev-parse HEAD)" = 172cd77b0f9774f865be9240112f12e0b7e42cea
status=0
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$pin" || status=$?
test "$status" = 1
test "$(git diff --name-only --diff-filter=U)" = internal/indexer/extractor_version.go
test "$(git rev-parse :2:internal/indexer/extractor_version.go)" = fa2896ee172ba61dacd222a0cbba1099f6d6ff41
git checkout --ours -- internal/indexer/extractor_version.go
python3 -I - <<'PYVERSION'
import re
from pathlib import Path

p = Path('internal/indexer/extractor_version.go')
s = p.read_text()
before, after = s.split('var extractorRestateVersions = map[string]int{', 1)
pat = r'(?m)^(\s*"go":\s+)25, // (.+)$'
def bump(block, reason):
    out, n = re.subn(pat, lambda m: m.group(1) + '26, // ' + reason + ' (was: ' + m.group(2) + ')', block)
    assert n == 1
    return out
p.write_text(bump(before, "preserve the Go package of a bare hierarchy parent") +
             'var extractorRestateVersions = map[string]int{' +
             bump(after, "re-derive bare Go test-package hierarchy links after upgrade"))
for name, old, new in (
    ('internal/resolver/version.go', 'const ResolutionSemanticsVersion = 58',
     '// Restore bare Go hierarchy parents with package-clause evidence.\nconst ResolutionSemanticsVersion = 59'),
    ('internal/resolver/version_test.go', 'resolver-58:adcf08fba8367f11cf2778bb2af3e1dc',
     'resolver-59:1f341ebffca9931e0ce4eeb4c118f22b'),
):
    path = Path(name)
    current = path.read_text()
    assert current.count(old) == 1
    path.write_text(current.replace(old, new, 1))
PYVERSION
gofmt -w internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
git add internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
git diff --cached --check
git write-tree
SHCOMPOSE
(
  cd "$LINK_RUN/trial"
  compose_tree=$(bash "$LINK_RUN/compose.sh")
  test "$compose_tree" = bb7f5c415d6c8f53d5be23e9fb9f32f445b79d37
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
for release in 15 16; do
  download="$LINK_RUN/release$release"
  asset=gortex_linux_amd64.tar.gz
  mkdir -p "$download"
  prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
  curl -fsSL --retry 2 "$prefix/$asset" -o "$download/$asset"
  curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$download/checksums.txt"
  (cd "$download" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
  binary=$(find "$download" -type f -name gortex -print)
  test -x "$binary"
  printf -v "LINK_RELEASE$release" '%s' "$binary"
  export "LINK_RELEASE$release"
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
cat > "$LINK_RUN/compare.py" <<'PYCMP'
import collections, json, os, pathlib, pickle, re, selectors, shutil, sqlite3, subprocess, sys, time, urllib.request
sys.path.insert(0, str(pathlib.Path(__file__).parent)); a = sys.argv[1:]
import portable_links as L
X = pathlib.Path(os.environ['LINK_RUN']); name, ext, port = a[0], tuple(a[2].split(',')), int(a[3]); progs = [p.split('=',1) for p in a[4:]]
OLD = os.environ['LINK_RELEASE15']; src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '.git').exists()
root = X / f'run-{name}'; assert not root.exists(); root.mkdir(); t0 = time.time()
say = lambda *x: print(time.strftime('%H:%M:%S'), name, *x, flush=True)
d = L.Daemon(root, OLD, port, [('one', src)])
def q(s):
    c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
    try: return c.execute(s).fetchall()
    finally: c.close()
def busy():  # processor seconds of the daemon so far
    t = subprocess.run(['ps', '-o', 'cputime=', '-p', str(d.p.pid)], capture_output=True, text=True).stdout.strip()
    return sum(float(x) * 60 ** i for i, x in enumerate(reversed(t.split(':')))) if t else 0
def rest():
    t, good, last = time.time(), 0, busy()
    while good < 8:  # 12 s without owed work, with an index and with less than 0.15 s processor time per step
        assert time.time() - t < 900 and d.p.poll() is None, 'work still owed or daemon gone'
        time.sleep(1.5); now = busy()
        try: owed = [r[0] for r in q('SELECT passes FROM repo_work_outstanding')]; n = q('SELECT count(*) FROM edges WHERE view_gen=0')[0][0]
        except sqlite3.Error: owed, n = ['?'], 0
        good = good + 1 if not owed and n and now - last < 0.15 else 0; last = now
    return set(q("SELECT f.text, t.text, e.kind, e.line, coalesce(e.origin,'') FROM edges e JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0"))
def start(binary):
    d.binary = binary; d.log = open(d.root / 'stdout.txt', 'a')
    d.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(d.store), '--http-addr', f'127.0.0.1:{port}'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: d.store.exists() and urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'no answer')
    return rest()
def clear(): [p.unlink() for p in d.root.glob('store.sqlite*')]
folder = "repo/internal/xds/clients/grpctransport/"
probe = folder + "gortex_comparison_ext_test.go"
watch = {
    ("composes", probe + "::validationEmbedded"): folder + "grpc_transport_ext_test.go::testCredentials",
    ("overrides", probe + "::validationEmbedded.TransportCredentials"): folder + "grpc_transport_ext_test.go::testCredentials.TransportCredentials",
    ("extends", probe + "::validationBareConfig"): probe + "::Config",
    ("extends", probe + "::validationQualifiedConfig"): folder + "grpc_transport.go::Config",
    ("composes", probe + "::validationQualifiedEmbed"): folder + "grpc_transport.go::Config",
}
history = {}
removed_file = folder + "grpc_transport_ext_test.go"
removed_keys = {key for key, target in watch.items() if target.startswith(removed_file + "::")}


def physical(state):
    rows = q("""SELECT path.text, e.line, f.text, t.text, e.kind
                  FROM edges e
                  JOIN edge_paths path ON path.key=e.file_key
                  JOIN symbol_ids f ON f.key=e.from_key
                  JOIN symbol_ids t ON t.key=e.to_key
                 WHERE e.view_gen=0 AND e.kind IN ('composes','extends','overrides','implements')
                   AND path.text LIKE 'repo/%.go'""")
    seen = collections.defaultdict(set)
    for file, line, source, target, kind in rows:
        if (kind, source) in watch:
            seen[kind, source].add(target)
    found = 0
    for (kind, source), target in sorted(watch.items()):
        group = seen[kind, source]
        valid = (not group or all(value.startswith("unresolved::") for value in group)) if state.endswith("-away") and (kind, source) in removed_keys else group == {target}
        say("HIERARCHY LOCATION", state, kind, source, "correct" if valid else "wrong", sorted(group), "wanted", target)
        found += valid
    history[state] = {row for row in rows if row[0] != probe}
    say("HIERARCHY TOTAL", state, found, len(watch), "project", len(history[state]))
    return found

def parent_edges():
    return q(f"SELECT count(*) FROM edges e JOIN edge_paths p ON p.key=e.file_key WHERE e.view_gen=0 AND p.text='{removed_file}'")[0][0]

def preserve(label):
    folder = root / label
    folder.mkdir()
    for path in d.root.glob("store.sqlite*"):
        shutil.copy2(path, folder / path.name)
    return folder

def restore(folder):
    clear()
    for path in folder.iterdir():
        shutil.copy2(path, d.root / path.name)

def stage(binary, label):
    start(binary)
    return physical(label)

try:
    rest()
    physical("released15")
    d.stop()
    keep15 = preserve("keep15")
    clear()
    stage(os.environ["LINK_RELEASE16"], "released16")
    d.stop()
    keep16 = preserve("keep16")
    tally = {}
    files = [d.repo / probe.removeprefix("repo/")]
    texts = {file: file.read_bytes() for file in files}
    for label, binary in progs:
        for released, saved in ((15, keep15), (16, keep16)):
            restore(saved)
            tally[(label, f"up{released}")] = stage(binary, f"{label}-up{released}")
            d.stop()
        clear()
        tally[(label, "fresh")] = stage(binary, f"{label}-fresh")
        for path, content in texts.items():
            path.write_bytes(content + b"\n// comparison save\n")
        time.sleep(4)
        rest()
        tally[(label, "saved")] = physical(f"{label}-saved")
        path = d.repo / removed_file.removeprefix("repo/")
        parked = root / "parked.go"
        assert path.is_file() and parent_edges() > 10
        path.rename(parked)
        try:
            d.wait(lambda: parent_edges() == 0, "removed parent file remains indexed", limit=120)
            rest()
            assert not path.exists()
            tally[(label, "away")] = physical(f"{label}-away")
        finally:
            parked.rename(path)
        d.wait(lambda: parent_edges() > 10, "restored parent file is missing from index", limit=120)
        rest()
        assert path.is_file()
        tally[(label, "back")] = physical(f"{label}-back")
        d.stop()
        tally[(label, "restarted")] = stage(binary, f"{label}-restarted")
        d.stop()
        for path, content in texts.items():
            path.write_bytes(content)
finally:
    d.stop()
required = {key: count for key, count in tally.items() if key[0] == "trial"}
for stage in ("up15","up16","fresh","saved","away","back","restarted"):
    baseline, candidate = [history[f"{arm}-{stage}"] for arm in ("base","trial")]
    lost, gained = baseline-candidate, candidate-baseline
    say("REAL HIERARCHY DIFF", stage, len(lost), len(gained))
    for group, records in (("lost",lost),("gained",gained)):
        for edge in sorted(records)[:32]:
            say("REAL HIERARCHY", stage, group, edge)
assert required and all(count == len(watch) for count in required.values()), required
say("RESULT every physical Go hierarchy target matches on both releases, fresh, saved, physical deletion/restoration, and restart")

PYCMP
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
python3 -I "$LINK_RUN/compare.py" grpc "$LINK_RUN/grpc" .go 29726 base="$LINK_RUN/bin/base" trial="$LINK_RUN/bin/trial"
