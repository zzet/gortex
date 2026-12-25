#!/bin/bash
# Do two new indexes of the same version have the same links of tests, and does the new version have as many as v0.64.14?
# Each version indexes sqlalchemy four times, in turns. Printed are the numbers of every index, what differs between two indexes of one
# version and of both, and the links that every index of one version has and none of the other.
set -uo pipefail
export PART=1 DRY=0 BEGAN; BEGAN=$(date +%s)
OLD=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2   # v0.64.14
W=/mnt/w
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/w
sudo mkdir -p $W/tmp && sudo chown -R "$(id -u)" $W || exit 1
export W TMPDIR=$W/tmp
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(nproc) of them; memory: $(free -m | awk 'NR==2{print $2}') MiB"
df -h $W | tail -1
echo "writing 2 GiB with a sync at the end: $(dd if=/dev/zero of=$W/dd bs=1M count=2048 conv=fsync 2>&1 | tail -1)"; rm -f $W/dd
command -v zstd > /dev/null || { echo "RESULT BAD no zstd"; exit 1; }
here=$PWD; base=$(git rev-parse HEAD^)
git cat-file -e "$OLD^{commit}" 2> /dev/null || git fetch -q --depth 1 origin $OLD || { echo "RESULT BAD v0.64.14 can't be fetched"; exit 1; }
for v in main pull; do
  if [ $v = main ]; then c=$OLD; else c=$base; fi
  git worktree add -q --detach $W/src-$v "$c" && cd $W/src-$v || exit 1
  cat > internal/indexer/zz_dump_test.go <<'GO'
package indexer

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestZZDump writes the project's links to a file, one per line: as the worktree is served them, or without a worktree those of the main folder.
func TestZZDump(t *testing.T) {
	store, err := store_sqlite.Open(os.Getenv("ZZ_STORE"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	var edges []*graph.Edge
	if checkout := os.Getenv("ZZ_CHECKOUT"); checkout != "" {
		m := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}
		view, err := m.MaterializeCheckout(context.Background(), checkout)
		require.NoError(t, err)
		defer view.Close()
		edges = view.Reader.AllEdges()
	} else {
		edges = store.AtGeneration(0).AllEdges()
	}
	out, err := os.Create(os.Getenv("ZZ_OUT"))
	require.NoError(t, err)
	w := bufio.NewWriterSize(out, 1<<20)
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ")
	for _, e := range edges {
		if e == nil || !strings.HasPrefix(e.FilePath, "project/") {
			continue
		}
		label := e.ConfidenceLabel
		if label == "" {
			label = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		}
		row := []string{string(e.Kind), e.From, e.To, e.FilePath, fmt.Sprint(e.Line), string(e.Origin), label}
		for i := range row {
			row[i] = clean.Replace(row[i])
		}
		_, err = w.WriteString(strings.Join(row, "\t") + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
	require.NoError(t, out.Close())
}
GO
  echo "$v: $(git log -1 --format='%h %s')"
  go build -o $W/gortex-$v ./cmd/gortex && go test -c -o $W/links-$v ./internal/indexer || { echo "RESULT BAD build of $v"; exit 1; }
  cd "$here" && git worktree remove --force $W/src-$v
done
cp -al "$(go env GOCACHE)" $W/gocache 2> /dev/null || { rm -rf $W/gocache; cp -a "$(go env GOCACHE)" $W/gocache; }; go clean -cache; echo "ready to start after $((($(date +%s) - BEGAN) / 60)) minutes"
cat > $W/check.py <<'PY'
import base64, collections, concurrent.futures, hashlib, json, lzma, os, pathlib, queue, re, shutil, signal, socket, sqlite3, statistics, subprocess, sys, threading, time

P = pathlib.Path
W, PART, NAME, DRY, TIP, BEGAN = P(os.environ['W']), 1, '', False, '', float(os.environ['BEGAN'])
QUIET, MIB, END = 40, 2**20, BEGAN + 100 * 60
FAR, STEP = (210, 700), (22, 40)
GOMODCACHE = subprocess.run(['go', 'env', 'GOMODCACHE'], capture_output=True, text=True, check=True).stdout.strip()
SORT = os.environ | {'LC_ALL': 'C'}


def say(*a, **kw):
    print(*a, flush=True, **kw)


def minutes():
    return (time.time() - BEGAN) / 60


def run(*a, cwd=None, env=None, check=True):
    r = subprocess.run([str(x) for x in a], cwd=cwd, env=env, capture_output=True, text=True, errors='replace')
    if check and r.returncode:
        say('RESULT BAD', ' '.join(str(x) for x in a)[:160], (r.stdout + r.stderr)[-2500:])
        os._exit(1)
    return r.stdout


def data(what, value):
    """A list or table for the evaluation, packed."""
    text = base64.b64encode(lzma.compress(json.dumps(value, ensure_ascii=False).encode('utf-8', 'surrogatepass'), preset=6)).decode()
    parts = [text[i:i + 3000] for i in range(0, len(text), 3000)]
    for i, t in enumerate(parts):
        say(f'DATA {what} {i + 1}/{len(parts)} {t}')


class Daemon:
    def __init__(self, key, label, root=None, binary=None):
        self.key, self.label, self.binary = key, label, str(binary or W / f'gortex-{key}')
        self.root = root = root or W / key
        self.repo, self.tree, self.near = root / 'project', root / 'tree', root / 'near'
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GOCACHE=str(root / 'gocache'), GOMODCACHE=GOMODCACHE, GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[advice]\n\tdetachedHead = false\n[protocol "file"]\n\tallow = always\n')
        self.store, self.out = root / 'store.sqlite', open(root / 'daemon.txt', 'a')
        self.rows, self.running, self.agents, self.agent, self.p, self.over = {}, True, [], None, None, False

    def start(self):
        begun = time.time()
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('status') is None:
            if time.time() - begun > 300 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)
        threading.Thread(target=self.watch, daemon=True).start()

    def fail(self, why):
        say(f'RESULT BAD {self.label}: {why}', '\n'.join(t[:600] for t in (self.root / 'daemon.txt').read_text(errors='replace').split('\n')[-40:]))
        os._exit(1)

    def stop(self):
        self.over = True
        self.p.terminate()
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            self.p.kill()

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(120)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def watch(self):
        pass

    def git(self, cwd, *a):
        return run('git', *a, cwd=cwd, env=self.env)


def dump(binary, store, checkout, out):
    env = os.environ | {'ZZ_STORE': str(store), 'ZZ_CHECKOUT': checkout, 'ZZ_OUT': str(out) + '.raw'}
    run(W / f'links-{binary}', '-test.run', '^TestZZDump$', '-test.timeout', '20m', cwd=W, env=env)
    run('bash', '-c', 'set -e; sort -u -S 1500M --parallel=4 "$0.raw" > "$0.full"; cut -f1-5 "$0.raw" | sort -u -S 1500M --parallel=4 > "$0"; rm "$0.raw"', out, env=SORT)
    return int(run('bash', '-c', 'wc -l < "$0"', out))


def lines_of(command, *files):
    p = subprocess.Popen(['bash', '-c', command, *map(str, files)], env=SORT, stdout=subprocess.PIPE, text=True, errors='replace')
    out = [t.rstrip('\n').split('\t') for t in p.stdout]
    p.wait()
    return out



def index(v, name, fill):
    d = Daemon(v, v, W / f'{v}-{name}', W / f'gortex-{v}')
    (d.root / 'gocache').symlink_to(W / 'gocache')
    d.repo.mkdir()
    fill(d)
    d.start()
    if subprocess.run([d.binary, 'track', '--loading-wait', '30m', str(d.repo)], cwd=d.repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('the repository could not be tracked')
    last, since = None, time.time()
    while time.time() - since < 25:   # the type check goes on after the command
        now = sum(f.stat().st_size for f in d.root.glob('store.sqlite*')), (d.root / 'daemon.log').stat().st_size if (d.root / 'daemon.log').exists() else 0
        if now != last:
            last, since = now, time.time()
        time.sleep(1)
    d.stop()
    out = W / f'links-{v}-{name}.txt'
    n = dump(v, d.store, '', out)
    rows = [t.split('\t') for t in P(str(out) + '.full').read_text(errors='replace').splitlines()]
    say(f'[{minutes():.0f} min] {name}, {v}: {n} links')
    return d, rows


def project(d):
    for a in (['init', '-q', '-b', 'main'], ['fetch', '-q', '--depth', '1', 'https://github.com/sqlalchemy/sqlalchemy', 'ee6b3f96209770b7f491e0d87604255829d666c9'], ['checkout', '-q', '-B', 'main', 'FETCH_HEAD']):
        d.git(d.repo, *a)


TIMES = 4
LABEL = {'main': 'v0.64.14', 'pull': 'the new version'}
short = lambda i: i.removeprefix('project/')
name = lambda t: re.split(r'::|[.]', re.sub(r'(_L\d+|#.*)$', '', t))[-1]
of_project = lambda r: '::' in r[2] and not r[2].startswith(('unresolved', 'project::builtin', 'builtin', 'external', 'dep::', 'stdlib')) and '::builtin::' not in r[2]
in_tests = lambda r: r[3].startswith('project/test/')
seen = {v: {'tests': [], 'calls': []} for v in LABEL}   # per index: {pair or place of a call: its row}


def text_of(r, folder):
    text = (folder / short(r[3])).read_text(errors='replace').split('\n')
    return text[int(r[4]) - 1].strip()[:110] if r[4].isdigit() and 0 < int(r[4]) <= len(text) else ''


keep = None
for n in range(TIMES):
    for v in (('main', 'pull') if n % 2 == 0 else ('pull', 'main')):
        if (time.time() - BEGAN) / 60 > 75:
            say('NOTE no time for more')
            break
        d, rows = index(v, f'again{n}', project)
        tests = {(r[1], r[2]): r for r in rows if r[0] == 'tests' and of_project(r)}
        calls = {(r[1], r[2], r[3], r[4]): r for r in rows if r[0] == 'calls' and of_project(r)}
        seen[v]['tests'].append(tests)
        seen[v]['calls'].append({k: r[5] for k, r in calls.items()})
        upsert = [r for r in rows if r[0] == 'calls' and name(r[2]) in ('on_conflict_do_nothing', 'on_conflict_do_update') and r[3].startswith('project/test/dialect/postgresql/')]
        say(f'INDEX {n + 1} of {LABEL[v]}: links of tests to functions of the project {len(tests)}; calls of functions of the project {len(calls)}, of them by the name only {sum(r[5] == "text_matched" for r in calls.values())}, in tests {sum(in_tests(r) for r in calls.values())} and {sum(in_tests(r) and r[5] == "text_matched" for r in calls.values())};'
            f' upserts in the PostgreSQL tests: {len(upsert)} calls, linked to the PostgreSQL function {sum("dialects/postgresql/dml.py" in r[2] for r in upsert)}, to another one {sum(of_project(r) and "dialects/postgresql/dml.py" not in r[2] for r in upsert)}')
        if keep is None:
            keep = d.repo
        else:
            shutil.rmtree(d.root, ignore_errors=True)
for what in ('tests', 'calls'):
    a, b = seen['main'][what], seen['pull'][what]
    gap = lambda x, y: len(x.keys() - y.keys())
    inside = lambda z: [gap(p, q) for i, p in enumerate(z) for k, q in enumerate(z) if i != k]
    say(f'\nCOMPARE {what}: only in one of two indexes of the same version: v0.64.14 {sorted(inside(a))}, the new version {sorted(inside(b))}')
    say(f'COMPARE {what}: in an index of v0.64.14 and not in one of the new version {sorted(gap(p, q) for p in a for q in b)}; the other way {sorted(gap(q, p) for p in a for q in b)}')
    always = lambda z: set.intersection(*(set(p) for p in z)) if z else set()
    ever = lambda z: set().union(*(set(p) for p in z))
    say(f'COMPARE {what}: rows in every index: v0.64.14 {len(always(a))}, the new version {len(always(b))}; in any index: {len(ever(a))} and {len(ever(b))}')
    for title, x, y, z in (('ALWAYS in v0.64.14 and NEVER in the new version', always(a), ever(b), a), ('ALWAYS in the new version and NEVER in v0.64.14', always(b), ever(a), b)):
        only = sorted(x - y)
        say(f'COMPARE {what}: {title}: {len(only)}; by name {collections.Counter(name(k[1]) for k in only).most_common(15)}')
        for k in only[:60]:
            r = z[0][k] if what == 'tests' else ['calls', *k, z[0][k]]
            say(f'    {short(k[0])[-80:]} -> {short(k[1])[-80:]} | {r[5] or "-"} | {short(r[3])}:{r[4]}: {text_of(r, keep)}')
    data(what, [[len(p) for p in a], [len(q) for q in b]])
say('RESULT all good')
os._exit(0)
PY
python3 $W/check.py < /dev/null
