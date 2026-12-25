#!/bin/bash
# Which links does a linked worktree lack after a small commit and after a larger one, against a new index of the same files made by the same version?
# v0.64.14 and this branch's parent, one after the other on the same machine, with real states of the projects' own history:
#   small: a worktree with five files changed in one commit, then one more commit of one file
#   commit 1: a worktree 210 or more paths away from the main folder gets a commit of about 30 files
# Reported are the missing and the wrong links by kind and by where they start (builtin, library, project), and which of them only one version lacks.
# The two new indexes also show which links from tests only one version makes.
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
W, PART, NAME, DRY, TIP, BEGAN = P(os.environ['W']), int(os.environ['PART']), os.environ['NAME'], os.environ['DRY'] == '1', os.environ['TIP'], float(os.environ['BEGAN'])
QUIET, MIB, END = 40, 2**20, BEGAN + int(os.environ['LIMIT']) * 60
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


# ---- the states of the project ------------------------------------------------------------------------------------------

class History:
    """Picks the main folder's state M, the worktree's start A, three steps B, C and D, and a far state S on the other side."""

    def __init__(self, seed):
        self.seed, self.known = seed, {}
        self.line = run('git', 'rev-list', '--first-parent', '--reverse', '-n', '900', TIP, cwd=seed).split()

    def apart(self, a, b):
        if (a, b) not in self.known:
            self.known[a, b] = len(run('git', 'diff', '--name-only', '--no-renames', self.line[a], self.line[b], cwd=self.seed).splitlines())
        return self.known[a, b]

    def first(self, start, way, low, high):
        """The first state on this way that is at least `low` paths apart, if it is not more than `high`."""
        i = start + way
        while 0 <= i < len(self.line):
            n = self.apart(start, i)
            if n >= low:
                return i if n <= high else None
            i += way
        return None

    def pick(self):
        for m in range(len(self.line) - 5, 0, -1):
            chain = [self.first(m, 1, *FAR)]
            while chain[-1] is not None and len(chain) < 4:
                chain.append(self.first(chain[-1], 1, *STEP))
            far = self.first(m, -1, *FAR) if chain[-1] is not None else None
            if far is None:
                continue
            a, b, c, d = chain
            # The far state gets no closer parent: from D and from A it is further away than half of its way from M.
            if min(self.apart(d, far), self.apart(a, far)) < (self.apart(m, far) + 1) // 2:
                continue
            return m, a, b, c, d, far
        say(f'RESULT BAD no fitting states among {len(self.line)}')
        os._exit(1)


# ---- a daemon -----------------------------------------------------------------------------------------------------------

class Session:
    """One agent: its own `gortex mcp` process, started in the worktree."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd, self.lock = 0, queue.Queue(), str(cwd), threading.RLock()
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env | {'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'check', 'version': '1'}}, 300)
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        for text in self.p.stdout:
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if 'id' in m and 'method' not in m:
                self.replies.put(m)

    def send(self, m):
        self.p.stdin.write(json.dumps(m) + '\n')
        self.p.stdin.flush()

    def rpc(self, method, params, limit):
        with self.lock:
            self.n += 1
            end = time.time() + limit
            self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
            while True:
                try:
                    m = self.replies.get(timeout=max(.01, end - time.time()))
                except queue.Empty:
                    return {'error': {'message': f'no answer in {limit} s'}}
                if m['id'] == self.n:
                    return m

    def tool(self, name, arguments, wait=90):
        """(refused, text)"""
        m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, wait)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        return bool(r.get('isError')), '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')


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

    def proc(self, file):
        try:
            return open(f'/proc/{self.p.pid}/{file}').read()
        except OSError:
            return ''

    def written(self):
        m = re.search(r'^write_bytes: (\d+)', self.proc('io'), re.M)
        return int(m[1]) if m else 0

    def processor(self):
        f = self.proc('stat').rsplit(')', 1)[-1].split()
        return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK') if f else 0

    def ask(self, sql, *a):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=120)
        try:
            return db.execute(sql, a).fetchall()
        finally:
            db.close()

    def watch(self):
        """Four times a second: which layers and bases the store lists, and when each state began."""
        db = None
        while not self.over:
            time.sleep(.25)
            try:
                db = db or sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=1, check_same_thread=False)
                listed = db.execute('SELECT generation_id, generation_kind, base_generation_id, state, covered_files, tree_oid FROM view_generations').fetchall()
                there = {r[0] for r in listed}
                for i, row in self.rows.items():
                    if i not in there and row['states'][-1][1] != 'gone':
                        row['states'].append((time.time(), 'gone', self.written()))
                for i, kind, base, state, files, tree in listed:
                    row = self.rows.setdefault(i, {'kind': kind, 'base': base or 0, 'tree': tree, 'states': []})
                    row['files'] = files
                    if not row['states'] or row['states'][-1][1] != state:
                        row['states'].append((time.time(), state, self.written()))
            except sqlite3.Error:
                pass

    def building(self):
        return any(r['states'][-1][1] == 'building' for r in list(self.rows.values()) if r['kind'] != 'contract_analysis')

    def rest(self, limit, quiet=QUIET):
        """Waits until the daemon is ready and has done almost nothing for a while. Returns when the rest began, or None."""
        start, marks = time.time(), []
        while time.time() - start < limit and self.p.poll() is None:
            probe = self.control('probe') or {}
            calm = probe.get('ready') and probe.get('enriched') and not self.building()
            marks = marks + [(time.time(), self.processor(), self.written())] if calm else []
            while marks and marks[-1][0] - marks[0][0] >= quiet:
                if marks[-1][1] - marks[0][1] < 3 and marks[-1][2] - marks[0][2] < 4 * MIB:
                    return marks[0][0]
                marks.pop(0)
            time.sleep(1)
        if self.p.poll() is not None:
            self.fail('the daemon ended')
        return None

    def git(self, cwd, *a):
        return run('git', *a, cwd=cwd, env=self.env)

    def lines(self, words, since=0.):
        """The daemon's own lines with one of these words, from this time on."""
        found = {}
        for f in (self.root / 'daemon.txt', self.root / 'daemon.log'):
            for line in open(f, errors='replace') if f.exists() else ():
                if re.search(words, line):
                    m = re.search(r'"ts":([\d.]+)', line)
                    if m and float(m[1]) >= since:
                        found[line[line.find('{'):]] = None
        return list(found)

    def signal(self, s):
        for p in (self.p, *(a.p for a in self.agents)):
            os.kill(p.pid, s)
        self.running = s == signal.SIGCONT

    def session(self, folder):
        a = Session(self, folder)
        self.agents.append(a)
        self.agent = a
        return a

    def size(self):
        pages, free, page = (self.ask(f'PRAGMA {n}')[0][0] for n in ('page_count', 'freelist_count', 'page_size'))
        return (pages - free) * page

    def files(self):
        return sum(f.stat().st_size for f in self.root.glob('store.sqlite*'))

    def route(self, folder):
        """The layers this worktree is served from, the upper one first: (number, kind, state, tree, files)."""
        who = self.ask('SELECT checkout_id FROM checkouts WHERE root_path = ?', str(folder))
        route = self.ask('SELECT commit_generation_id, dirty_generation_id, state FROM checkout_routes WHERE checkout_id = ?', who[0][0]) if who else []
        if not route:
            return '', '', []
        chain, g = [], route[0][1] or route[0][0]
        while g and len(chain) < 12:
            row = self.ask('SELECT generation_kind, state, tree_oid, covered_files, base_generation_id FROM view_generations WHERE generation_id = ?', g)[0]
            chain.append((g, *row[:4]))
            g = row[4]
        return who[0][0], route[0][2], chain


def ask_now_and_then(d):
    """The agent of the worktree in use asks something every ten seconds."""
    while not d.over:
        time.sleep(10)
        a = d.agent
        if a:
            with a.lock:
                if d.running:
                    a.tool('search_symbols', {'query': 'nothingHasThisName', 'limit': 5})


def pause(d):
    for a in d.agents:
        a.lock.acquire()
    d.signal(signal.SIGSTOP)
    for a in d.agents:
        a.lock.release()


def use(d):
    """Only one of the two works at a time."""
    for o in daemons:
        if o is not d and o.running:
            pause(o)
    if not d.running:
        d.signal(signal.SIGCONT)
        if d.rest(900, 15) is None:
            say(f'  NOTE {d.label} did not come to rest before the step')


# ---- the steps ----------------------------------------------------------------------------------------------------------

results = collections.defaultdict(lambda: collections.defaultdict(list))   # step, version: one row a turn
copies, kept = {}, collections.defaultdict(dict)


def step(d, name, title, folder, change, keep=True, quiet=QUIET):
    """Runs a step, waits until the worktree is served for its new commit and until everything rests, then says what it cost."""
    before, used, put, begun = max(d.rows, default=0), d.processor(), d.written(), time.time()
    change()
    moved = time.time() - begun
    target, served = d.git(folder, 'rev-parse', 'HEAD^{tree}').strip(), None
    while served is None:
        _, state, chain = d.route(folder)
        if state == 'active' and any(x[1] == 'commit' and x[2] == 'ready' and x[3] == target for x in chain):
            served = time.time() - begun
        elif time.time() - begun > 2400 or d.p.poll() is not None:
            d.fail(f'{title}: not served: {state} {chain}')
        else:
            time.sleep(.2)
    rested = d.rest(1800, quiet)
    end = rested or time.time()
    wrote, cpu = d.written() - put, d.processor() - used
    _, state, chain = d.route(folder)
    new = [i for i, r in sorted(d.rows.items()) if i > before and r['kind'] == 'commit']
    built = [json.loads(t[t.find('{'):]) for t in d.lines('check: commit layer built', begun)]
    read = [b['changed'] + b['added'] + b['closure'] for b in built]
    edges = [d.ask('SELECT count(*) FROM edges WHERE view_gen = ?', i)[0][0] for i in new]
    row = {'served': round(served, 2), 'rest': round(end - begun, 1), 'written': wrote, 'processor': round(cpu, 1), 'read': read, 'links': edges, 'size': d.size(), 'files': d.files(),
           'cut': [b['truncated'] for b in built], 'chain': [x[:3] + x[4:] for x in chain]}
    results[name][d.key].append(row)
    say(f'\nRESULT [{minutes():.0f} min] {d.label} | {title} | served after {served:.1f} s | {"rests" if rested else "NO REST"} after {end - begun:.0f} s | {cpu:.0f} s of processor time | {wrote / MIB:.0f} MiB written | '
        f'files read {read}{" CUT SHORT" if any(row["cut"]) else ""} | links stored {edges} | store {row["size"] / MIB:.0f} MiB, its files {row["files"] / MIB:.0f} MiB')
    say(f'  git took {moved:.1f} s; served from ' + ' over '.join(f'{g} ({kind}, {state}, {files} files)' for g, kind, state, _, files in chain) + f'; route {state}')
    for i, r in sorted(d.rows.items()):
        if i > before:
            say(f"  {i}: {r['kind']} over {r['base']}, {r.get('files')} files, " + ' '.join(f'{s} at {t - begun:.1f} s' for t, s, _ in r['states']))
    for t in d.lines('closer committed layer|not used as a build base|closure truncated|declined committed parent|build paused|build yielded', begun)[:10]:
        say('  LOG', t[t.find('{'):].strip()[:420])
    data(f'step {d.key} {name}', row)
    layers = [x[0] for x in chain]
    same = next((n for n in kept[d.key] if kept[d.key][n] == layers), None)
    if same:
        say(f'  the same layers as after {same}, so its links are the same')
    elif keep:
        kept[d.key][name] = layers
        begun = time.time()
        pause(d)
        for end in ('', '-wal'):
            f = P(str(d.store) + end)
            if f.exists():
                run('zstd', '-q', '-1', '-T4', '-f', f, '-o', W / 'kept' / f'{d.key}-{name}{end}.zst')
        copies[d.key, name] = d.route(folder)[0]
        run('sync')
        d.signal(signal.SIGCONT)
        say(f'  the store was kept in {time.time() - begun:.0f} s; {shutil.disk_usage(W).free / 2**30:.0f} GiB free')


def prepare(d):
    begun = time.time()
    shutil.copytree(W / 'seed', d.repo, symlinks=True)
    shutil.copytree(W / 'gocache', d.root / 'gocache', symlinks=True, copy_function=os.link)
    d.git(d.repo, 'checkout', '-q', '-B', 'main', at['M'])
    d.start()
    if subprocess.run([d.binary, 'track', '--loading-wait', '60m', str(d.repo)], cwd=d.repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('the repository could not be tracked')
    rested = d.rest(3000, 15)
    say(f'\n[{minutes():.0f} min] {d.label}, first index: {(rested or time.time()) - begun:.0f} s, store {d.size() / MIB:.0f} MiB')
    d.git(d.repo, 'worktree', 'add', '-q', '-b', 'work', str(d.tree), at['start'])
    d.session(d.tree)
    threading.Thread(target=ask_now_and_then, args=(d,), daemon=True).start()
    # The shared base is made some time after the worktree was opened. A file that is written now and then keeps the worktree in use.
    start, last, n, paper = time.time(), time.time(), 0, d.tree / 'zz_note.md'
    while not any(r['kind'] == 'dedicated' and r['states'][-1][1] == 'ready' for r in list(d.rows.values())):
        if time.time() - start > 1800 or d.p.poll() is not None:
            d.fail(f'no shared base: {d.rows}')
        if time.time() - last > 60 and not d.building():
            last, n = time.time(), n + 1
            paper.write_text('# A note\n\n' + 'One more line.\n' * n)
        time.sleep(2)
    paper.unlink(missing_ok=True)
    time.sleep(3)
    d.rest(900, 15)
    say(f'[{minutes():.0f} min] {d.label}: the shared base was there after {time.time() - start:.0f} s, with {n} writes in the worktree; store {d.size() / MIB:.0f} MiB')
    # The first layer stands on the main folder's own index. Only after a move the worktree's layers stand on the shared base.
    step(d, 'first', f'the worktree moves to its start, {apart["M A"]} paths from the main folder', d.tree, lambda: d.git(d.tree, 'merge', '-q', '--ff-only', at['A']), keep=False, quiet=15)
    if len(results['first'][d.key][-1]['chain']) < 2:
        d.fail('the layer does not stand on the shared base')


def commit(d, n):
    a, b = 'ABCD'[n - 1:n + 1]
    step(d, f'commit{n}', f'commit {n} of {apart[f"{a} {b}"]} files, {apart[f"M {b}"]} paths from the main folder', d.tree, lambda: d.git(d.tree, 'merge', '-q', '--ff-only', at[b]))


def small(d, n):
    if not n:
        d.git(d.repo, 'worktree', 'add', '-q', '-b', 'near', str(d.near), at['M'])
        d.session(d.near)
        d.rest(900, 15)
    d.agent = d.agents[1]

    def change():
        for k, f in enumerate(near_files if not n else near_files[n - 1:n]):
            with open(d.near / f, 'a') as out:
                out.write(f'\nfunc addedForThisCheck{n}x{k}(value int) int {{\n\treturn value + {n + k}\n}}\n')
        d.git(d.near, 'commit', '-q', '-a', '-m', f'add functions, {n}')
    step(d, f'small{n}', f'small commit {n}, one file' if n else 'the near worktree gets its five files', d.near, change, keep=n == 1, quiet=QUIET if n else 15)


def switch(d):
    d.agent = d.agents[0]
    step(d, 'switch', f'switch to a commit {apart["M S"]} paths from the main folder, {apart["D S"]} from here', d.tree, lambda: d.git(d.tree, 'checkout', '-q', '--detach', at['S']))
    step(d, 'back', 'switch back', d.tree, lambda: d.git(d.tree, 'checkout', '-q', 'work'))


# ---- the questions ------------------------------------------------------------------------------------------------------

TOOLS = ('get_callers', 'find_usages', 'search_symbols', 'get_file_summary')
asked = collections.defaultdict(list)   # version, tool: (milliseconds, bytes, refused)
answers = {}   # version, tool, number: the text


def questions(d):
    """600 questions for each tool, always the same ones: half of them about files that the worktree's branch has changed."""
    now = set(d.git(d.tree, 'ls-tree', '-r', '--name-only', 'HEAD').splitlines())
    touched = set(d.git(d.tree, 'diff', '--name-only', at['M'], 'HEAD').splitlines()) & now
    order = lambda x: hashlib.sha256(x.encode()).hexdigest()
    called = {r[0] for r in d.ask("SELECT (SELECT text FROM symbol_ids WHERE key = to_key) FROM (SELECT DISTINCT to_key FROM edges WHERE view_gen = 0 AND kind = 'calls')") if r[0]}
    rows = d.ask("SELECT id, name, file_path, kind FROM nodes WHERE view_gen = 0 AND kind IN ('function', 'method', 'type', 'interface')")
    rows = [(i, name, f.removeprefix('project/'), kind) for i, name, f, kind in rows if f.removeprefix('project/') in now]

    def mix(values, inside):
        values = sorted(set(values), key=order)
        a, b = [v for v in values if inside(v)], [v for v in values if not inside(v)]
        a = a[:310]
        both = [x for pair in zip(a, b) for x in pair] + b[len(a):]
        return both[:620]
    file_of = {i: f for i, _, f, _ in rows}
    names = {}
    for i, name, f, _ in rows:
        names.setdefault(name, f)
    symbols = mix([i for i, _, _, kind in rows if i in called and kind in ('function', 'method')], lambda i: file_of[i] in touched)
    used = mix([i for i, _, _, kind in rows if i in called or kind in ('type', 'interface')], lambda i: file_of[i] in touched)
    words = mix(names, lambda n: names[n] in touched)
    files = mix(file_of.values(), lambda f: f in touched)
    return {'get_callers': [{'id': i, 'depth': 1, 'limit': 100, 'format': 'json'} for i in symbols], 'find_usages': [{'id': i, 'limit': 100, 'format': 'json'} for i in used],
            'search_symbols': [{'query': w, 'limit': 20, 'format': 'json'} for w in words], 'get_file_summary': [{'path': f, 'format': 'json'} for f in files]}


def ask_all(d, turn):
    use(d)
    d.agent = d.agents[0]
    a = d.agents[0]
    with a.lock:
        for tool in TOOLS:   # not counted: they only load what every first question loads
            for q in wanted[tool][600:620]:
                a.tool(tool, q)
        half = {t: list(enumerate(wanted[t][:600]))[turn::2] for t in TOOLS}
        for k in range(max(map(len, half.values()))):
            for tool in TOOLS:
                if k < len(half[tool]):
                    number, question = half[tool][k]
                    start = time.perf_counter()
                    refused, text = a.tool(tool, question)
                    asked[d.key, tool].append((round((time.perf_counter() - start) * 1000, 2), len(text), refused))
                    answers[d.key, tool, number] = text
                    if refused and sum(r[2] for r in asked[d.key, tool]) <= 2:
                        say(f'  {d.label}, {tool} {question}: {text[:300]}')


def named(text):
    return set(re.findall(r'"(?:id|from|to)":\s*"([^"]+)"', text))


def compare_answers():
    """Do both versions name the same symbols? Questions with another answer are asked a second time."""
    other = {}
    for tool in TOOLS:
        numbers = [n for n in range(len(wanted[tool][:600])) if named(answers['main', tool, n]) != named(answers['pull', tool, n])]
        other[tool] = numbers
        say(f'RESULT [{minutes():.0f} min] answers | {tool} | {len(numbers)} of {len(wanted[tool][:600])} name other symbols')
        for n in numbers[:4]:
            a, b = answers['main', tool, n], answers['pull', tool, n]
            x, y = named(a), named(b)
            say(f'    {json.dumps(wanted[tool][n])[:150]}: {len(x)} symbols on main, {len(y)} with the pull request; only on main {sorted(x - y)[:4]}, only with the pull request {sorted(y - x)[:4]}')
            say(f'      main {len(a)} bytes: {a[:160]!r} ... {a[-260:]!r}'[:700])
            say(f'      pull request {len(b)} bytes: {b[:160]!r} ... {b[-260:]!r}'[:700])
    first = collections.Counter()
    for (key, tool, n), text in answers.items():
        if tool == 'search_symbols':
            try:
                found = [r.get('name') for r in next((v for v in json.loads(text).values() if isinstance(v, list) and v and isinstance(v[0], dict) and 'name' in v[0]), [])]
            except (ValueError, AttributeError):
                found = []
            name = wanted[tool][n]['query']
            first[key, 'first' if found[:1] == [name] else 'later' if name in found else 'not there'] += 1
            first[key, 'hits'] += len(found)
    say('RESULT search_symbols, where the symbol with exactly this name is: ' + '; '.join(f'{d.label}: ' + ', '.join(f'{w} {first[d.key, w]}' for w in ('first', 'later', 'not there', 'hits')) for d in (MAIN, PULL)))
    again = {}
    for d in (MAIN, PULL):
        use(d)
        with d.agents[0].lock:
            for tool in TOOLS:
                for n in other[tool][:30]:
                    again[d.key, tool, n] = d.agents[0].tool(tool, wanted[tool][n])[1]
    for tool in TOOLS:
        numbers = other[tool][:30]
        if numbers:
            say(f'  asked again, {tool}: {sum(named(again["main", tool, n]) != named(again["pull", tool, n]) for n in numbers)} of {len(numbers)} still name other symbols; '
                + '; '.join(f'{d.label} says something else than before in {sum(named(again[d.key, tool, n]) != named(answers[d.key, tool, n]) for n in numbers)}' for d in (MAIN, PULL)))
    data('other answers', {tool: [[wanted[tool][n], sorted(named(answers['main', tool, n]) - named(answers['pull', tool, n]))[:40], sorted(named(answers['pull', tool, n]) - named(answers['main', tool, n]))[:40]] for n in other[tool][:60]] for tool in TOOLS})


def at_share(values, share):
    values = sorted(values)
    return values[min(len(values) - 1, int(share * len(values)))]


def show_questions():
    for tool in TOOLS:
        out = []
        for d in (MAIN, PULL):
            r = asked[d.key, tool]
            out.append((at_share([x[0] for x in r], .5), at_share([x[0] for x in r], .95), len(r), sum(x[2] for x in r), statistics.median(x[1] for x in r)))
        (a50, a95, an, ar, ab), (b50, b95, bn, br, bb) = out
        say(f'RESULT [{minutes():.0f} min] questions | {tool} | p50 {a50:.1f} ms on main, {b50:.1f} ms with the pull request: {b50 / a50:.3f} | p95 {a95:.1f} ms, {b95:.1f} ms: {b95 / a95:.3f} | '
            f'{an} and {bn} questions, {ar} and {br} refused, {ab:.0f} and {bb:.0f} bytes in the middle')
    data('questions', {f'{k[0]} {k[1]}': v for k, v in asked.items()})


# ---- the links ----------------------------------------------------------------------------------------------------------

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


def source(r):
    """Where a link starts: at a builtin of the language, at a library, or in the project."""
    return 'builtin' if '::builtin::' in r[1] else 'library' if '::stdlib::' in r[1] or not r[1].startswith('project/') else 'project'


def table(rows):
    n = collections.defaultdict(collections.Counter)
    for r in rows:
        n[source(r)][r[0]] += 1
    return '; '.join(f'{k} {sum(v.values())} (' + ', '.join(f'{x} {y}' for x, y in v.most_common(6)) + ')' for k, v in sorted(n.items())) or 'none'


def show_links(state, what, rows, number=8):
    say(f'    {what}: {len(rows)} | starting at: {table(rows)}')
    for k in ('project', 'library', 'builtin'):
        some = [r for r in rows if source(r) == k]
        for r in some[::max(1, len(some) // number)][:number]:
            text = files_text(r[3])
            say('      ' + ' | '.join(x.removeprefix('project/') for x in r)[:260] + (f' | {text[int(r[4]) - 1].strip()[:110]}' if r[4].isdigit() and 0 < int(r[4]) <= len(text) else ''))
    if rows:
        data(f'links {state} {what.replace(" ", "-")}', rows[:60000])


def files_text(f, known={}):
    if f not in known:
        p = MAIN.near / f.removeprefix('project/')
        known[f] = p.read_text(errors='replace').split('\n') if p.is_file() else []
    return known[f]


def new_index(d, state, folder):
    """A new index of this state, made by the same version."""
    root = W / f'new-{d.key}-{state}'
    fresh = Daemon('new', f'{d.label}, new index of {state}', root, d.binary)
    if (W / 'gocache').exists():
        (root / 'gocache').symlink_to(W / 'gocache')
    commit_id = d.git(d.repo, 'rev-parse', wanted_states[state]).strip()
    fresh.repo.mkdir()
    for a in (['init', '-q', '-b', 'main'], ['fetch', '-q', '--depth', '1', f'file://{d.repo}', commit_id], ['checkout', '-q', '-B', 'main', 'FETCH_HEAD']):
        fresh.git(fresh.repo, *a)
    fresh.start()
    begun = time.time()
    if subprocess.run([fresh.binary, 'track', '--loading-wait', '60m', str(fresh.repo)], cwd=fresh.repo, env=fresh.env, stdout=subprocess.DEVNULL, stderr=fresh.out).returncode:
        fresh.fail('the repository could not be tracked')
    fresh.rest(1500, 15)
    fresh.stop()
    t = W / 'links' / f'new-{d.key}-{state}'
    n = dump(d.key, fresh.store, '', t)
    say(f'  [{minutes():.0f} min] {d.label}, {state}, new index: {n} links, made in {time.time() - begun:.0f} s')
    shutil.rmtree(root)
    return t


def compare(state):
    """The worktree of each version against the version's own new index."""
    tree, own = {}, {}
    for d in (MAIN, PULL):
        store = W / f'look-{d.key}.sqlite'
        for end in ('', '-wal'):
            packed = W / 'kept' / f'{d.key}-{state}{end}.zst'
            if packed.exists():
                run('zstd', '-q', '-d', '-f', '--rm', packed, '-o', str(store) + end)
        tree[d.key] = W / 'links' / f'{d.key}-{state}'
        say(f'  [{minutes():.0f} min] {d.label}, {state}: {dump(d.key, store, copies[d.key, state], tree[d.key])} links in the worktree')
        for f in W.glob('look-*.sqlite*'):
            f.unlink()
        own[d.key] = new_index(d, state, d.repo)
    a, b, x, y = tree['main'], tree['pull'], own['main'], own['pull']
    for d in (MAIN, PULL):
        missing, wrong = lines_of('comm -13 "$0" "$1"', tree[d.key], own[d.key]), lines_of('comm -23 "$0" "$1"', tree[d.key], own[d.key])
        say(f'\nRESULT [{minutes():.0f} min] {NAME} | {state} | {d.label} against its own new index: {len(missing)} missing, {len(wrong)} wrong or left over')
        show_links(state, f'{d.key} missing', missing)
        show_links(state, f'{d.key} wrong', wrong, 5)
    back = lines_of('comm -13 "$0" "$1" | comm -12 - "$2" | comm -12 - "$3"', b, y, x, a)
    better = lines_of('comm -13 "$0" "$1" | comm -12 - "$2" | comm -12 - "$3"', a, x, y, b)
    say(f'\nRESULT [{minutes():.0f} min] {NAME} | {state} | in the new index of both versions: {len(back)} links that only the new version lacks in the worktree, {len(better)} that only v0.64.14 lacks')
    show_links(state, 'only the new version lacks', back)
    show_links(state, 'only v0.64.14 lacks', better)
    return x, y


def tests_of(x, y):
    """The links from tests in a new index: what does only v0.64.14 have?"""
    rows = {k: [r for r in lines_of('grep "^tests" "$0"', f) if r[0] == 'tests'] for k, f in (('main', x), ('pull', y))}
    pairs = {k: {(r[1], r[2]): r for r in v} for k, v in rows.items()}
    kind = lambda t: 'a whole library' if t.startswith('external-call::') else 'a library function' if t.startswith(('dep::', 'ext::', 'stdlib::')) or '::stdlib::' in t else 'a builtin' if '::builtin::' in t else 'left open' if 'unresolved::' in t else 'the project'
    say(f'\nRESULT [{minutes():.0f} min] {NAME} | links from tests in a new index: {len(pairs["main"])} with v0.64.14, {len(pairs["pull"])} with the new version')
    for k, o, label in (('main', 'pull', 'only v0.64.14 has'), ('pull', 'main', 'only the new version has')):
        only = [r for p, r in sorted(pairs[k].items()) if p not in pairs[o]]
        say(f'  {label}: {len(only)} | leading to: {dict(collections.Counter(kind(r[2]) for r in only))}')
        for name in ('the project', 'left open', 'a whole library', 'a library function'):
            some = [r for r in only if kind(r[2]) == name]
            for r in some[::max(1, len(some) // 40)][:40 if name == 'the project' and k == 'main' else 5]:
                text, line = files_text(r[3]), int(r[4] or 0)
                now = sorted({q[2].removeprefix('project/') for q in at_line[o].get((r[3], r[4], r[1]), ())})
                say(f'      {name}: {r[1].removeprefix("project/")} -> {r[2].removeprefix("project/")} | {r[3]}:{line} | {text[line - 1].strip()[:110] if 0 < line <= len(text) else ""} | calls from there in the other version: {now[:4]}')
        data(f'tests {label.replace(" ", "-")}', only[:60000])
    for k, label in (('main', 'v0.64.14'), ('pull', 'the new version')):
        to = collections.defaultdict(set)
        for f, t in pairs[k]:
            to[f].add(kind(t))
        say(f'  {label}: {len(to)} functions of tests have such a link, {sum("the project" in v for v in to.values())} of them to the project')
    mine, now = ({f for f, t in pairs[k] if kind(t) == 'the project'} for k in ('main', 'pull'))
    gone = sorted(mine - now)
    say(f'  functions of tests with a link to the project only in v0.64.14: {len(gone)} {[g.removeprefix("project/") for g in gone[:20]]}; only in the new version: {len(now - mine)}')


# ---- the run ------------------------------------------------------------------------------------------------------------

for name in ('kept', 'links'):
    (W / name).mkdir()
history = History(W / 'seed')
index = dict(zip('MABCDS', history.pick()))
at = {k: history.line[i] for k, i in index.items()} | {'start': history.line[index['A'] - 1]}
apart = {f'{x} {y}': history.apart(index[x], index[y]) for x in 'MABCD' for y in 'ABCDS' if x != y}
say(f'[{minutes():.0f} min] states of {NAME}: ' + ', '.join(f'{k} {v[:9]}' for k, v in at.items()))
say('paths apart: ' + ', '.join(f'{k}: {n}' for k, n in apart.items()))
say(f"{len(run('git', 'ls-tree', '-r', '--name-only', at['M'], cwd=W / 'seed').splitlines())} files in the main folder")
for k in ('M', 'D', 'S'):
    folder = W / 'mod'
    folder.mkdir()
    for f in ('go.mod', 'go.sum'):
        (folder / f).write_text(run('git', 'show', f'{at[k]}:{f}', cwd=W / 'seed'))
    run('go', 'mod', 'download', cwd=folder, check=False)
    shutil.rmtree(folder)
go_files = [f for f in run('git', 'ls-tree', '-r', '--name-only', at['M'], cwd=W / 'seed').splitlines()
            if f.endswith('.go') and not f.endswith('_test.go') and '/testdata/' not in f and re.search(r'^func ', run('git', 'show', f'{at["M"]}:{f}', cwd=W / 'seed') if len(f) % 7 == 3 else '', re.M)]
near_files = go_files[len(go_files) // 10::max(1, len(go_files) // 5)][:5]
say(f'[{minutes():.0f} min] the small commits change {near_files}')

MAIN, PULL = Daemon('main', 'v0.64.14'), Daemon('pull', 'new version')
A, B = MAIN, PULL
daemons, wanted = [], {}
for d in (A, B):
    for o in daemons:
        pause(o)
    prepare(d)
    daemons.append(d)
for do, n, x, y in ((small, 0, A, B), (small, 1, B, A), (commit, 1, A, B)):
    say(f'\n== [{minutes():.0f} min] {do.__name__} {n or ""}, first {x.label}, then {y.label}')
    for d in (x, y):
        use(d)
        do(d, n)
for d in daemons:
    if not d.running:
        d.signal(signal.SIGCONT)
    d.stop()
wanted_states, took = {'small1': 'near', 'commit1': at['B']}, 0.
for state in wanted_states:
    if any((k, state) not in copies for k in ('main', 'pull')) or time.time() + took * 1.2 > END:
        say(f'NOTE no copy or no time for {state}')
        continue
    begun = time.time()
    x, y = compare(state)
    took = time.time() - begun
    if state == 'small1':
        at_line = {k: collections.defaultdict(list) for k in ('main', 'pull')}
        for k, f in (('main', x), ('pull', y)):
            for q in (q for q in lines_of('grep "^calls" "$0"', f) if q[0] == 'calls'):
                at_line[k][q[3], q[4], q[1]].append(q)
        tests_of(x, y)
say(f'finished {NAME} after {minutes():.0f} minutes')
os._exit(0)
PY
while read -r NAME TAG URL LIMIT; do
  export NAME LIMIT TIP=HEAD
  echo; echo "######## $NAME"
  git clone -q --no-tags --single-branch --branch "$TAG" "$URL" $W/seed && git -C $W/seed log -1 --format='%h %ad' --date=short || { echo "RESULT BAD no project"; continue; }
  python3 $W/check.py < /dev/null
  pkill -f "$W/gortex-" ; sleep 3
  rm -rf $W/seed $W/main $W/pull $W/kept $W/links $W/new-* $W/look-*
done <<'LIST'
caddy v2.9.1 https://github.com/caddyserver/caddy 55
gitea v1.25.0 https://github.com/go-gitea/gitea 113
LIST
