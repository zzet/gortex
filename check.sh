#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-save-external-test-links"
mkdir -p "$LINK_RUN/bin"
base=3ed14f3ba20dfdfd0da3febc2d69c2b167f2da36
number=3489
pin=d05b0a5b72b7752be7ab55f4998b7e885b029cfb
tree=7ac0a934c8d869ceab86047920f1d848c50783e6
case "$PART" in
  1) export ISOLATION=save-group-three;;
  2) export ISOLATION=save-group-four;;
  3) export ISOLATION=transport-two-files;;
  *) exit 2;;
esac

printf 'Isolated Go save comparison #%s, contributor %s on stage %s\n' "$number" "$pin" "$base"
git fetch -q origin "+refs/pull/$number/head:refs/remotes/pr/$number"
test "$(git rev-parse "refs/remotes/pr/$number")" = "$pin"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = "$tree"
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
src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '.git').exists()
root = X / f'run-{name}'; assert not root.exists(); root.mkdir(); t0 = time.time()
say = lambda *x: print(time.strftime('%H:%M:%S'), name, *x, flush=True)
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
mine = lambda s: {r for r in s if r[0].split('::')[0].lower().endswith(ext)}
sort = lambda t: 'open' if 'unresolved::' in t else 'outside' if t.startswith(('external::', 'ext::', 'builtin::', 'module::')) else 'project'
count = lambda s: dict(sorted(collections.Counter(f'{r[2]}/{sort(r[1])}' for r in s).items()))
def differ(one, two, n=4):
    x, y = ({r[:4] for r in mine(out[k])} for k in (one, two)); say(f'{one} {len(x)} against {two} {len(y)}: missing', count(y - x), 'extra', count(x - y))
    for what, s in (('missing', y - x), ('extra', x - y)):
        for r in sorted(r for r in s if r[2] in ('imports', 'calls', 'references'))[:n]: print('      ', what, *r, flush=True)
out = {}
RANK = {'lsp_resolved': 6, 'lsp_dispatch': 5, 'ast_resolved': 4, 'ast_inferred': 3, 'text_matched': 2, 'speculative': 1}
def lines(s):  # (from, kind, line) -> {target: rank}
    m = collections.defaultdict(dict)
    for f, t, k, l, o in mine(s):
        if sort(t) != 'open' and k in ('calls', 'tests', 'arg_of'): m[f, k, l][t] = max(RANK.get(o, 0), m[f, k, l].get(t, 0))
    return m
def perline(what, base, pr, n=200):  # base, pr: names in out; fewer links or fewer confirmed links on a line = regression
    b, p = lines(out[base]), lines(out[pr]); lost, weaker, swapped, gained = [], [], [], []
    for key in b.keys() | p.keys():
        x, y = b.get(key, {}), p.get(key, {}); miss = [t for t in x if t not in y]
        if len(y) < len(x): lost.append((key, miss))
        elif sum(v >= 5 for v in y.values()) < sum(v >= 5 for v in x.values()): weaker.append((key, [(t, x[t], y.get(t)) for t in x if x[t] >= 5 and y.get(t, 0) < 5]))
        elif miss: swapped.append((key, miss, [t for t in y if t not in x]))
        if len(y) > len(x): gained.append((key, [t for t in y if t not in x]))
    say(f'PERLINE {what}: {base} -> {pr}: lines {len(b)} -> {len(p)}, fewer links {len(lost)}, fewer confirmed {len(weaker)}, swapped {len(swapped)}, more links {len(gained)}')
    for w, s in (('fewer', lost), ('weaker', weaker), ('swapped', swapped), ('gained', gained)):
        for r in sorted(s, key=str)[:n]: print('      ', w, *r, flush=True)
    return {'lost': lost, 'weaker': weaker, 'swapped': swapped, 'gained': gained}
twice = re.compile(rb'[.>](\w+)\([^\n]*[.>]\1\(')
relative_target = os.environ['DELETE']
for label, binary in progs:
    d = L.Daemon(root / label, binary, port, [('one', src)])
    try:
        out['new-' + label] = rest()
        files = sorted(p for p in d.repo.rglob('*') if p.is_file() and p.name.lower().endswith(ext))
        chosen = d.repo / relative_target
        assert chosen in files
        double = [chosen, *[p for p in sorted(files, key=lambda p: (-len(twice.findall(p.read_bytes())), str(p))) if p != chosen][:29]]
        transport_file = d.repo / "internal/transport/transport_test.go"
        subset = os.environ["ISOLATION"]
        expected = ['internal/grpctest/tlogger.go', 'authz/grpc_authz_end2end_test.go', 'test/channelz_test.go', 'internal/transport/transport_test.go', 'channelz/service/service_test.go', 'experimental/stats/metricregistry_test.go', 'stats/stats_test.go', 'balancer/rls/metrics_test.go', 'cmd/protoc-gen-go-grpc/grpc.go', 'internal/channelz/channel.go', 'internal/xds/httpfilter/extproc/ext_proc_ext_test.go', 'internal/xds/xdsdepmgr/xds_dependency_manager_test.go', 'stats/opentelemetry/e2e_test.go', 'credentials/alts/alts.go', 'credentials/credentials_test.go', 'security/advancedtls/internal/testutils/testutils.go', 'stats/opencensus/e2e_test.go', 'stream.go', 'credentials/tls_mldsa_test.go', 'experimental/credentials/credentials_test.go', 'internal/xds/httpfilter/extproc/ext_proc.go', 'internal/xds/httpfilter/gcpauthn/gcp_authn_filter_e2e_test.go', 'interop/alts/server/server.go', 'test/end2end_test.go', 'balancer/pickfirst/pickfirst_ext_test.go', 'internal/testutils/tls_creds.go', 'internal/transport/http2_client.go', 'internal/xds/httpfilter/ext_authz/ext_authz_e2e_test.go', 'status/status_ext_test.go', 'encoding/encoding_test.go']
        assert [p.relative_to(d.repo).as_posix() for p in double] == expected
        if subset == "save-group-three":
            double = [transport_file, *double[15:22]]
        elif subset == "save-group-four":
            double = [transport_file, *double[22:]]
        elif subset == "transport-two-files":
            client = d.repo / "internal/transport/http2_client.go"
            assert client in double
            double = [transport_file, client]
        assert transport_file in double and len(set(double)) == len(double)
        say('SAVED FILES', label, [str(p.relative_to(d.repo)) for p in double])
        for p in double:
            p.write_bytes(p.read_bytes() + b"\n// comparison save\n")
        time.sleep(4)
        out['saved-' + label] = rest()
    finally:
        d.stop()
transport = 'internal/transport/transport_test.go'
for label, _ in progs:
    for state in ('new', 'saved'):
        records = [row for row in out[state + '-' + label] if row[0].startswith('repo/' + transport + '::') and row[3] in (2791, 2833) and row[2] in ('calls', 'tests', 'arg_of')]
        say('CMP CALL AND TEST EDGES', label, state, sorted(records))
source_lines = (src / transport).read_text().splitlines()
for line in (2791, 2833):
    say('CMP SOURCE', line, source_lines[line-1].strip())
for phase in ('new','saved'):
    for arm, _ in progs:
        rows = out[f'{phase}-{arm}']
        witness = sorted((line, kind, target) for fr, target, kind, line, _ in rows
            if fr.startswith('repo/' + transport + '::') and line in (2791, 2833)
            and 'cmp::Equal' in target and kind in ('calls', 'tests', 'arg_of'))
        say('CMP WITNESS', os.environ['ISOLATION'], phase, arm, witness)
say('RESULT narrower physical save comparison complete')
shutil.rmtree(root)

PYCMP
export DELETE=internal/grpctest/tlogger.go
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
python3 -I "$LINK_RUN/compare.py" grpc "$LINK_RUN/grpc" .go 29733 base="$LINK_RUN/bin/base" trial="$LINK_RUN/bin/trial" control="$LINK_RUN/bin/base"
