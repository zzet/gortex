#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-argument-versioned-upgrade"
mkdir -p "$LINK_RUN/bin"
base=f61be71d052554861484ff128a841c49ec5aea80
pin=c67b6bcb66ea4831820070fc2bed950b70fdcd25
git fetch -q origin +refs/pull/3133/head:refs/remotes/pr/3133
test "$(git rev-parse refs/remotes/pr/3133)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
(
  cd "$LINK_RUN/trial"
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$pin" || status=$?
  test "$status" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/extractor_version.go
  git checkout --ours -- internal/indexer/extractor_version.go
  git add internal/indexer/extractor_version.go
  python3 -I - <<'PYVERSION'
import re
from pathlib import Path

p=Path('internal/indexer/extractor_version.go')
s=p.read_text()
before, after=s.split('var extractorRestateVersions = map[string]int{',1)
pattern=r'(?m)^(\s*"go":\s+)25, // (.+)$'
before,n=re.subn(pattern,lambda m:m.group(1)+'26, // preserve local Go callee shadowing in calls and arguments (was: '+m.group(2)+')',before)
after,k=re.subn(pattern,lambda m:m.group(1)+'26, // re-derive previously bound Go calls through local names (was: '+m.group(2)+')',after)
assert n==k==1
p.write_text(before+'var extractorRestateVersions = map[string]int{'+after)
for name, old, new in (
 ('internal/resolver/version.go','const ResolutionSemanticsVersion = 58','// Keep calls through local shadowing from falling back to package functions.\nconst ResolutionSemanticsVersion = 59'),
 ('internal/resolver/version_test.go','resolver-58:adcf08fba8367f11cf2778bb2af3e1dc','resolver-59:1f341ebffca9931e0ce4eeb4c118f22b'),
):
 p=Path(name); text=p.read_text(); assert text.count(old)==1;p.write_text(text.replace(old,new,1))
PYVERSION
  gofmt -w internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
  git add internal/indexer/extractor_version.go internal/resolver/version.go internal/resolver/version_test.go
  git diff --cached --check
  test "$(git write-tree)" = 5f37050dd83120cc95abaa904e3b996ef086df55
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
done
case "$PART" in 1) release=15;; 2) release=16;; 3) release=current;; *) exit 2;; esac
if [ "$release" = current ]; then
  export LINK_RELEASE="$LINK_RUN/bin/base"
else
for verified_release in "$release"; do
  release=$verified_release
  download="$LINK_RUN/release$release"
  asset=gortex_linux_amd64.tar.gz
  mkdir -p "$download"
  prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
  curl -fsSL --retry 2 "$prefix/$asset" -o "$download/$asset"
  curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$download/checksums.txt"
  (cd "$download" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
  binary=$(find "$download" -type f -name gortex -print)
  test -x "$binary"
  export LINK_RELEASE="$binary"
done
fi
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
OLD = os.environ['LINK_RELEASE']; src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '.git').exists()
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
watch = {
    ("repo/balancer/pickfirst/pickfirst_ext_test.go", line):
        ("Sprintf", "repo/attributes/attributes.go::Attributes.WithValue#param:value")
    for line in (768, 791, 815, 846, 869, 895)
}
watch.update({
    ("repo/balancer/rls/balancer.go", line):
        ("target", "repo/internal/balancergroup/balancergroup.go::BalancerGroup.Remove#param:id")
    for line in (397, 425, 709)
})

def physical(state):
    rows = q("""SELECT path.text, e.line, f.text, t.text, coalesce(e.origin,'')
                  FROM edges e
                  JOIN edge_paths path ON path.key=e.file_key
                  JOIN symbol_ids f ON f.key=e.from_key
                  JOIN symbol_ids t ON t.key=e.to_key
                 WHERE e.view_gen=0 AND e.kind='arg_of'
                   AND path.text IN ('repo/balancer/pickfirst/pickfirst_ext_test.go',
                                     'repo/balancer/rls/balancer.go')""")
    seen = collections.defaultdict(set)
    for file, line, source, target, origin in rows:
        key = file, line
        if key in watch and source.endswith(watch[key][0]):
            seen[key].add((source, target, origin))
    matched = 0
    for (file, line), (_, target) in sorted(watch.items()):
        group = seen[file, line]
        actual = {row[1] for row in group}
        if state.endswith("-away") and "/balancergroup/" in target:
            valid = not any("/balancergroup/balancergroup.go::" in value for value in actual)
        else:
            valid = target in actual
        matched += valid
        say("ARGUMENT LOCATION", state, file, line, "correct" if valid else "missing",
            sorted(group), "wanted", target)
    say("ARGUMENT TOTAL", state, matched, len(watch))
    return matched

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

def timer_arguments(label):
    anchors = {
        "repo/internal/backoff/backoff.go": "timer.Reset(backoff(attempt))",
        "repo/internal/xds/clients/internal/backoff/backoff.go": "timer.Reset(backoff(attempt))",
        "repo/internal/transport/http2_client.go": "timer.Reset(sleepDuration)",
    }
    sites = set()
    for file, expression in anchors.items():
        lines = (src/file.removeprefix("repo/")).read_text().splitlines()
        locations = [i for i,line in enumerate(lines,1) if line.strip() == expression]
        assert len(locations) == 1, (file,expression,locations)
        sites.add((file,locations[0]))
    rows = q("""SELECT path.text,e.line,f.text,t.text,e.kind,coalesce(e.origin,'')
                  FROM edges e JOIN edge_paths path ON path.key=e.file_key
                  JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key
                 WHERE e.view_gen=0 AND e.kind IN ('arg_of','calls') AND t.text LIKE '%Timer.Reset%'""")
    physical = collections.defaultdict(list)
    for file, line, source, target, kind, origin in rows:
        if (file,line) in sites:
            physical[file,line].append((source,target,kind,origin))
    ok = 0
    for file,line in sorted(sites):
        source = (src / file.removeprefix("repo/")).read_text().splitlines()[line-1]
        assert ".Reset(" in source, (file,line,source)
        linked = physical[file,line]
        standard = any(kind == "arg_of" and target.startswith("ext::go:time::Timer.Reset") for _,target,kind,_ in linked)
        false = any(kind == "arg_of" and "profiling/proto/service.pb.go::Timer.Reset" in target for _,target,kind,_ in linked)
        ok += standard and not false
        say("TIMER ARGUMENT",label,file,line,source.strip(),standard,not false,sorted(linked))
    return ok

try:
    rest()
    snapshots=q("SELECT extractor_versions FROM repo_index_state WHERE view_gen=0 AND repo_prefix='repo'")
    assert snapshots and json.loads(snapshots[0][0])["go"]<26,snapshots
    say("STORED GO EXTRACTOR before",json.loads(snapshots[0][0])["go"])
    physical("released")
    timer_arguments("released")
    d.stop()
    seed = preserve("unchanged-released-seed")
    current_ok = False
    for arm, binary in progs:
        clear()
        restore(seed)
        for phase in ("upgrade", "restart"):
            start(binary)
            count = physical(arm+"-"+phase)
            timer = timer_arguments(arm+"-"+phase)
            snapshots=q("SELECT extractor_versions FROM repo_index_state WHERE view_gen=0 AND repo_prefix='repo'")
            target_version=26 if arm == "trial" else 25
            assert snapshots and json.loads(snapshots[0][0])["go"]==target_version,snapshots
            say("ARGUMENT COMPOSED",arm,phase,count,len(watch),"timer",timer,"of",3)
            ok = count == len(watch) and timer == 3
            if arm == "base":
                current_ok = ok if phase == "upgrade" else current_ok and ok
            else:
                assert ok,(arm,phase,count,timer,current_ok)
            d.stop()
finally:
    d.stop()
say("RESULT source-proven Go arguments and timer bindings through both exact upgrades and restarts")
PYCMP
export FIELD_GO_TYPES=1
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
python3 -I "$LINK_RUN/compare.py" grpc "$LINK_RUN/grpc" .go 29726 base="$LINK_RUN/bin/base" trial="$LINK_RUN/bin/trial"
