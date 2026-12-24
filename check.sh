#!/bin/bash
# Links after five saves to a file that hundreds of files import, in a linked worktree: does the new version lose links that an older one keeps?
# Part 1 compares with v0.64.14 and begins with the new version, part 2 compares with main before the change and begins with that.
# The project: the folders base and editor of VS Code 1.96.0 with every other file that imports src/vs/base/common/strings.ts.
# At the end each version indexes the same text from nothing, and all links of its worktree are compared with its own new index.
# Rule, written down before the run. The number that decides, over all files: calls and names that are open in the worktree, still note that they
# had a link with the origin ast_resolved, and are bound in the new index of the same version. The new version may
# have at most as many as v0.64.14 and 10 percent or 5 more, whichever is more. The number of main is only for information, like all others here.
# Before the large project, the whole path runs once with a small part of it and one save, so that a mistake in this script shows early.
set -uo pipefail
PART=${PART:-1}
W=/mnt/pair
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/pair
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(nproc) of them; memory: $(free -m | awk 'NR==2{print $2}') MiB; disk: $(findmnt -no SOURCE,FSTYPE -T $W | xargs), $(lsblk -dno NAME,ROTA,MODEL,SIZE | tr -s ' ' | paste -sd ';')"
df -h $W | tail -1
echo "writing 4 GiB with a sync at the end: $(dd if=/dev/zero of=$W/dd bs=1M count=4096 conv=fsync 2>&1 | tail -1)"; rm -f $W/dd
export NEW_COMMIT OLD_COMMIT=v0.64.14 OLD_NAME=v0.64.14; NEW_COMMIT=$(git rev-parse HEAD^)
[ "$PART" = 2 ] && OLD_COMMIT=96f40d0dfdebcbf55f1d92342a4e06420215e1b2 OLD_NAME='main before'
cat > $W/zz_dump_test.go <<'GO'
package indexer

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestZZDump writes all links of a store to a file, one per line: those a checkout is served, or without one those of the main index.
func TestZZDump(t *testing.T) {
	store, err := store_sqlite.Open(os.Getenv("ZZ_STORE"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	edges := store.AtGeneration(0).AllEdges()
	if checkout := os.Getenv("ZZ_CHECKOUT"); checkout != "" {
		m := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}
		view, err := m.MaterializeCheckout(context.Background(), checkout)
		require.NoError(t, err)
		defer view.Close()
		edges = view.Reader.AllEdges()
	}
	out, err := os.Create(os.Getenv("ZZ_OUT"))
	require.NoError(t, err)
	w := bufio.NewWriter(out)
	for _, e := range edges {
		if e == nil {
			continue
		}
		before, _ := e.Meta["restub_prev_origin"].(string)
		was, _ := e.Meta["restub_prev_to"].(string)
		notes := ""
		if before != "" {
			notes = kindParityMeta(e.Meta)
		}
		row := []string{string(e.Kind), e.From, e.To, e.FilePath, fmt.Sprint(e.Line), string(e.Origin), before, was, notes}
		for i := range row {
			row[i] = strings.NewReplacer("\t", " ", "\n", " ").Replace(row[i])
		}
		_, err = w.WriteString(strings.Join(row, "\t") + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
	require.NoError(t, out.Close())
}
GO
cat > $W/linkdiff.py <<'PY'
import base64, collections, gzip, sys

C = collections.Counter


def certain(origin):
    """Links that rest on the text of the code, not on a name alone."""
    return origin == 'ast_resolved' or origin.startswith('lsp')


def read(path):
    return [tuple(line.rstrip('\n').split('\t')) for line in open(path, encoding='utf-8', errors='replace')]


def last(name):
    return name.split('::')[-1].split('.')[-1].lstrip('*').split('@')[0].split('_L')[0]


def is_open(r):
    return r[2].startswith('unresolved::') or '/unresolved::' in r[2]


def place(r):
    """Kind, source, file, line and name: the same for a link and for the open call it was before."""
    return r[0], r[1], r[3], r[4], last(r[2])


def compare(view, clean):
    """What a worktree has otherwise than a new index of the same text by the same version."""
    a, b = C(r[:5] for r in view), C(r[:5] for r in clean)
    here, there = collections.defaultdict(list), collections.defaultdict(list)
    for r in view:
        here[place(r)].append(r)
    for r in clean:
        there[place(r)].append(r)
    out = {t: C() for t in ('opened', 'opened, language server', 'opened, a new index too', 'lost', 'new', 'too many', 'missing')}
    seen = C()
    for r in clean:
        k = r[:5]
        seen[k] += 1
        if seen[k] <= a[k]:
            continue
        out['missing'][k + (r[5],)] += 1
        if certain(r[5]):
            other = [o for o in here[place(r)] if o[2] != r[2]]
            now = 'now nothing' if not other else 'now open' if any(map(is_open, other)) else 'now ' + other[0][2] + ' ' + other[0][5]
            out['lost'][k + (r[5], now)] += 1
    seen = C()
    for r in view:
        k = r[:5]
        seen[k] += 1
        if seen[k] > b[k]:
            out['too many'][k + (r[5],)] += 1
            if certain(r[5]):
                out['new'][k + (r[5],)] += 1
        if is_open(r) and certain(r[6]):
            bound = [o for o in there[place(r)] if not is_open(o)]
            if bound:
                out['opened' if r[6] == 'ast_resolved' else 'opened, language server'][k + (f'before {r[7]} {r[6]}', f'new index {bound[0][2]} {bound[0][5]}', r[8])] += 1
            else:
                out['opened, a new index too'][k + (f'before {r[7]} {r[6]}', r[8])] += 1
    return out


def text(k):
    return f'{k[3]} line {k[4]} | {k[0]} | {k[1].split("::")[-1]} -> {k[2]} | ' + ' | '.join(k[5:])


def by(c, i):
    n = C()
    for k, v in c.items():
        n[k[i] or 'none'] += v
    return ', '.join(f'{k} {v}' for k, v in n.most_common()) or '-'


def report(new, old, old_name, importing):
    """new and old are each the links of the worktree and of the version's own new index."""
    got = {'new version': compare(*new), old_name: compare(*old)}
    titles = {'opened': 'open calls that had an ast_resolved link and are bound in the own new index',
              'opened, language server': 'open calls that had a link of a language server and are bound in the own new index',
              'opened, a new index too': 'open calls that had a certain link and are open in the own new index too',
              'lost': 'certain links of the own new index that are missing', 'new': 'certain links that the own new index does not have',
              'too many': 'links that the own new index does not have', 'missing': 'links that only the own new index has'}
    print(f'  links of the worktree and of the new index: new version {len(new[0])} and {len(new[1])}, {old_name} {len(old[0])} and {len(old[1])}')
    for t, title in titles.items():
        a, b = got['new version'][t], got[old_name][t]
        x, y = sum(a.values()), sum(b.values())
        inside = [sum(n for k, n in c.items() if k[3] in importing) for c in (a, b)]
        verdict = ''
        if t == 'opened':
            limit = y + max(5, y // 10)
            verdict = ('kept ' if x <= limit else 'MISSED ') if old_name == 'v0.64.14' else 'for information '
            title += f' (limit {limit})'
        print(f'RESULT {verdict}{title}: new version {x}, {old_name} {y} | in the importing files {inside[0]} and {inside[1]}')
        for name, c in (('new version', a), (old_name, b)):
            print(f'    {name}: {by(c, 0)}' + (f' | origin {by(c, 5)}' if t in ('lost', 'new', 'too many', 'missing') else ''))
        if t not in ('too many', 'missing'):
            for side, c in (('in both', a & b), ('only in the new version', a - b), (f'only in {old_name}', b - a)):
                print(f'    {side}: {sum(c.values())}')
                for i, k in enumerate(sorted(c, key=lambda k: (k[3], int(k[4])))):
                    if i == (400 if t == 'opened' else 80):
                        print(f'      ... and {len(c) - i} more, in the packed list')
                        break
                    print(f'      {c[k]} x {text(k)[:600]}')
    for tag, name in (('NEW', 'new version'), ('OLD', old_name)):
        rows = [f'{t}\t{n}\t' + '\t'.join(k) for t in titles for k, n in sorted(got[name][t].items())]
        packed = base64.b64encode(gzip.compress('\n'.join(rows).encode(), 9)).decode()
        for i in range(0, len(packed), 3000):
            print(f'LK {tag} {packed[i:i + 3000]}')


if __name__ == '__main__':
    nv, nc, ov, oc, files, name = sys.argv[1:]
    report((read(nv), read(nc)), (read(ov), read(oc)), name, set(open(files, encoding='utf-8').read().split('\n')))
PY
VERSIONS="new old"
for v in $VERSIONS; do
  c=$NEW_COMMIT; [ $v = old ] && c=$OLD_COMMIT
  git worktree add -q --detach $W/src-$v "$c" && (cd $W/src-$v && git log -1 --format="$v: %h %s" && go build -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD build of $v"; exit 1; }
  cp $W/zz_dump_test.go $W/src-$v/internal/indexer/ && (cd $W/src-$v && go test -c -o $W/links-$v.test ./internal/indexer) || { echo "RESULT BAD build of the comparison for $v"; exit 1; }
  rm -rf $W/src-$v
done
go clean -cache
cat > $W/pair.py <<'PY'
import json, os, pathlib, queue, re, signal, socket, sqlite3, statistics, struct, subprocess, sys, threading, time, urllib.request
P = pathlib.Path
part, W = sys.argv[1], P(sys.argv[2])
QUIET, MIB, STARTED = 15, 2**20, time.time()
OLD_NAME = os.environ['OLD_NAME']
LARGE = False
SMALL = len(sys.argv) > 3
ROOM = W / 'small' if SMALL else W
PROJECT, FROM = 'vscode', 'microsoft/vscode'
OWN = PROJECT + '/'
NEWER = OLDER = '1.96.0'
MUCH_USED = [f'src/vs/base/common/{n}.ts' for n in ('lifecycle', 'event', 'uri', 'strings', 'cancellation')]
SAVED = MUCH_USED[3]
OTHERS = ('setupSingleTestingConnection', 'getTypeOrmConfig', 'setupTestingConnections', 'generateRandomText', 'sleep', 'createDataSource', 'reloadTestingDatabases', 'escapeRegExpCharacters', 'equalsIgnoreCase', 'isFalsyOrWhitespace', 'startsWithIgnoreCase', 'compareIgnoreCase', 'splitLines', 'createRegExp', 'rtrim')
GORTEX = 'github.com/zzet/gortex/'
FRAME = re.compile(r'^#\t0x[0-9a-f]+\t(\S+?)\+0x[0-9a-f]+', re.M)
LOG_WAIT = (('mark of 256 MiB', 'waitForStartupWAL|waitForWALReclaim'), ('bound of 1 GiB', 'waitForWALBound'), ('slowed down after a miss', 'paceWALOverBound'), ('brake', 'admitWALReclaimBrake'))
PHASES = (('waiting for the log', 'waitForWALBound|paceWALOverBound|waitForStartupWAL|waitForWALReclaim|admitWALReclaimBrake'),
          ('waiting for another writer', r'sqliteWriteGate\)\.[lL]ock'),
          ('finding the files to read again', 'affectedClosureContext|planFileSetContext|collectDependen'),
          ('taking unneeded files out again', '[wW]ithdraw'),
          ('publishing', '[pP]ublish'),
          ('masks and producers', 'writeMasks|declareProducers'),
          ('comparing with the base', 'separateAndPrune|separateContextPayload|withholdContextPayload|planContextSeparation|OnDiskSeparation'),
          ('text search', 'SymbolFTS|SymbolIndex|ContentFTS'),
          ('resolving', r'internal/resolver\.'),
          ('writing rows', r'store_sqlite\.\S*(AddBatch|Bulk|bulk|Exec|Commit|[iI]nsert|[dD]rain|[fF]lush|Evict|Seal|seal)'),
          ('contracts', '[cC]ontract'),
          ('reading files', 'parse|extract|walkSource|readFile'))


def say(*a, **kw):
    print(*a, flush=True, **kw)


class Session:
    """One agent: its own `gortex mcp` process, started in the worktree, with the single tools."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd, self.lock = 0, queue.Queue(), str(cwd), threading.RLock()
        env = {k: v for k, v in daemon.env.items() if k != 'GORTEX_DAEMON_PPROF_ADDR'} | {'GORTEX_TOOLS': 'core'}
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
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
        return bool(r.get('isError')), '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text') or json.dumps(r.get('structuredContent', r))


class Daemon:
    def __init__(self, key, label, port):
        self.key, self.label, self.port, self.binary = key, label, port, str(W / f'gortex-{key.removeprefix("clean-")}')
        self.root = root = ROOM / key
        self.repo, self.tree = root / PROJECT, root / 'tree'
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_DAEMON_PPROF_ADDR=f'127.0.0.1:{port}', GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[advice]\n\tdetachedHead = false\n')
        self.store, self.out = root / 'store.sqlite', open(root / 'daemon.txt', 'a')
        self.rows, self.samples, self.sampling, self.running, self.agent, self.editor, self.last = {}, [], False, True, None, None, 0
        self.logged, self.log_size, self.log_restarts = 0, 0, 0
        self.values, self.built = {'big': [], 'save': [], 'work': [], 'stream': []}, {'big': []}
        self.before, self.known, self.numbers = '', {}, []
        self.sent, self.taken, self.refusals, self.resolving = {}, {}, 0, 0.

    def start(self):
        start = time.time()
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('status') is None:
            if time.time() - start > 300 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)
        for f in (self.watch, self.watch_log, self.sample):
            threading.Thread(target=f, daemon=True).start()

    def fail(self, why):
        say(f'RESULT BAD {self.label}: {why}', '\n'.join((self.root / 'daemon.txt').read_text(errors='replace').split('\n')[-40:]))
        os._exit(1)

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

    def memory(self):
        m = re.search(r'^VmRSS:\s+(\d+)', self.proc('status'), re.M)
        return int(m[1]) // 1024 if m else 0

    def watch(self):
        """Four times a second: which layers and bases the store lists, when each state began, and what was written by then."""
        db = None
        while True:
            time.sleep(.25)
            try:
                db = db or sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=1, check_same_thread=False)
                for i, kind, base, state, files in db.execute('SELECT generation_id, generation_kind, base_generation_id, state, covered_files FROM view_generations').fetchall():
                    row = self.rows.setdefault(i, {'kind': kind, 'base': base or 0, 'states': []})
                    row['files'] = files
                    if not row['states'] or row['states'][-1][1] != state:
                        row['states'].append((time.time(), state, self.written()))
            except sqlite3.Error:
                pass

    def watch_log(self):
        """Fifty times a second: the header of the log's index. It counts what is appended to the log, over all its restarts."""
        file, last = None, None
        while True:
            time.sleep(.02)
            try:
                file = file or os.open(f'{self.store}-shm', os.O_RDONLY)
                head = os.pread(file, 48, 0)
            except OSError:
                continue
            if len(head) < 48:
                continue
            page, frames, salt = struct.unpack_from('=H', head, 14)[0], struct.unpack_from('=I', head, 16)[0], head[32:40]
            size = frames * ((65536 if page == 1 else page) + 24)
            if last and last[0] != salt:
                self.log_restarts += 1
                self.logged += size
            elif last:
                self.logged += max(0, size - last[1])
            last, self.log_size = (salt, size), size

    def sample(self):
        """Four times a second while a step runs: where the build of a layer stands, and which goroutines wait for the log."""
        while True:
            if not self.sampling:
                time.sleep(.05)
                continue
            t = time.time()
            try:
                text = urllib.request.urlopen(f'http://127.0.0.1:{self.port}/debug/pprof/goroutine?debug=1', timeout=20).read().decode(errors='replace')
            except OSError:
                time.sleep(.25)
                continue
            builds, waits = [], []
            for block in text.split('\n\n'):
                names = [n.removeprefix(GORTEX) for n in reversed(FRAME.findall(block)) if n.startswith(GORTEX)]
                whole = ' '.join(names)
                for kind, words in LOG_WAIT:
                    if re.search(words, whole):
                        waits.append((kind, next((n for n in reversed(names) if 'store_sqlite.' not in n), names[0])))
                        break
                at = next((k for k, n in enumerate(names) if '(*SparseGenerationBuilder).' in n), None)
                if at is not None:
                    builds.append(tuple(names[max(0, at - 1):]))
            self.samples.append((t, builds, waits, self.log_size, 'extractFile' in text))
            time.sleep(max(0, .25 - (time.time() - t)))

    def building(self):
        return any(r['states'][-1][1] == 'building' for r in list(self.rows.values()) if r['kind'] != 'contract_analysis')

    def rest(self, limit):
        """Waits until the daemon is ready and has done almost nothing for a while. Returns when the rest began, or None."""
        start, marks = time.time(), []
        while time.time() - start < limit and self.p.poll() is None:
            probe = self.control('probe') or {}
            calm = probe.get('ready') and probe.get('enriched') and not self.building()
            marks = marks + [(time.time(), self.processor(), self.written())] if calm else []
            while marks and marks[-1][0] - marks[0][0] >= QUIET:
                if marks[-1][1] - marks[0][1] < 2 and marks[-1][2] - marks[0][2] < 4 * MIB:
                    return marks[0][0]
                marks.pop(0)
            time.sleep(1)
        if self.p.poll() is not None:
            self.fail('the daemon ended')
        return None

    def git(self, cwd, *a):
        r = subprocess.run(['git', *a], cwd=cwd, env=self.env, capture_output=True, text=True)
        if r.returncode:
            self.fail('git ' + ' '.join(a)[:80] + ': ' + r.stderr[-300:])
        return r.stdout

    def lines(self, words, since=0.):
        """The daemon's own lines with one of these words, from this time on."""
        found = []
        for f in (self.root / 'daemon.txt', self.root / 'daemon.log'):
            for line in open(f, errors='replace') if f.exists() else ():
                if not re.search(words, line) or line in found:
                    continue
                stamp, at = re.match(r'(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d)', line), 0
                if stamp:
                    at = time.mktime(time.strptime(stamp[1], '%Y/%m/%d %H:%M:%S'))
                elif m := re.match(r'\{"level":"\w+","ts":([\d.]+)', line):
                    at = float(m[1])
                if at >= since - 1:
                    found.append(line)
        return found

    def signal(self, s):
        for p in (self.p, self.agent.p, self.editor.p):
            os.kill(p.pid, s)
        self.running = s == signal.SIGCONT

    def page_counts(self):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=120)
        r = [db.execute(f'PRAGMA {n}').fetchone()[0] for n in ('page_count', 'freelist_count', 'page_size')]
        db.close()
        return (r[0] - r[1]) * r[2]

    def stored(self, layer):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=120)
        files = {r[0].removeprefix(OWN) for r in db.execute("SELECT DISTINCT file_path FROM nodes WHERE view_gen = ? AND kind = 'file'", (layer,))}
        nodes, edges = (db.execute(f'SELECT count(*) FROM {t} WHERE view_gen = ?', (layer,)).fetchone()[0] for t in ('nodes', 'edges'))
        db.close()
        return files, nodes, edges


def spans(d, begun, end):
    """(seconds, sample) for the samples of a step: each one stands for the time until the next one."""
    rows = [s for s in list(d.samples) if begun <= s[0] <= end]
    return [(min(1., (rows[k + 1][0] if k + 1 < len(rows) else s[0] + .25) - s[0]), s) for k, s in enumerate(rows)]


def phase_of(path, parsing):
    outer = max((k for k, n in enumerate(path) if 'buildReservedGeneration' in n), default=0)
    whole = ' '.join(path[outer + 1:])
    name = next((n for n, words in PHASES if re.search(words, whole)), None)
    return name or ('reading files' if parsing else 'other')


def phases(d, begun, end, tree):
    """Where the time of a step went: the build's phases, its waits for the log and, on request, the calls it was in."""
    total, calls, episodes = {}, {}, []
    for seconds, (t, builds, waits, size, parsing) in spans(d, begun, end):
        for name in [phase_of(p, parsing) for p in builds] or ['no build of a layer']:
            total[name] = total.get(name, 0) + seconds
        for path in builds:
            for k in range(1, min(len(path), 30) + 1):
                calls[path[:k]] = calls.get(path[:k], 0) + seconds
        for kind, who in {(k, w) for k, w in waits}:
            for e in episodes:
                if e['kind'] == kind and e['who'] == who and t - e['end'] < .8:
                    e['end'], e['last'], e['most'] = t + seconds, size, max(e['most'], size)
                    break
            else:
                episodes.append({'kind': kind, 'who': who, 'start': t, 'end': t + seconds, 'first': size, 'last': size, 'most': size})
    d.resolving += total.get('resolving', 0)
    say(f'  PHASES {d.label}: ' + ', '.join(f'{n} {s:.1f} s' for n, s in sorted(total.items(), key=lambda x: -x[1])))
    for kind, _ in LOG_WAIT:
        mine = [e for e in episodes if e['kind'] == kind]
        if mine:
            lengths = [e['end'] - e['start'] for e in mine]
            say(f'  WAITS {d.label}, log over the {kind}: {len(mine)} times, {sum(lengths):.1f} s together, the longest {max(lengths):.1f} s, log up to {max(e["most"] for e in mine) / MIB:.0f} MiB; '
                + '; '.join(f'at {e["start"] - begun:.1f} s for {e["end"] - e["start"]:.1f} s, log {e["first"] / MIB:.0f} to {e["last"] / MIB:.0f} MiB, {e["who"].rsplit("/", 1)[-1]}' for e in mine[:14]))
    if not episodes:
        say(f'  WAITS {d.label}: none for the log')
    if tree and calls:
        whole = sum(s for p, s in calls.items() if len(p) == 1)

        def show(path, depth):
            below = sorted((p for p in calls if len(p) == len(path) + 1 and p[:len(path)] == path), key=lambda p: -calls[p])
            names = [path[-1]]
            while len(below) == 1 and calls[below[0]] > .97 * calls[path]:
                path = below[0]
                names.append(path[-1])
                below = sorted((p for p in calls if len(p) == len(path) + 1 and p[:len(path)] == path), key=lambda p: -calls[p])
            short = [n.rsplit('/', 1)[-1].replace('(*SparseGenerationBuilder)', 'B').replace('(*Indexer)', 'I').replace('(*Store)', 'S') for n in names]
            say(f'    {calls[path]:7.1f} s {"  " * depth}' + ' > '.join(short if len(short) < 5 else [*short[:2], '...', *short[-2:]]))
            for p in below:
                if calls[p] >= max(.5, .015 * whole):
                    show(p, depth + 1)
        for p in sorted((p for p in calls if len(p) == 1), key=lambda p: -calls[p])[:4]:
            show(p, 0)


def other_of(d):
    return next((o for o in daemons.values() if o is not d), None)


def use(d):
    """Only one of the two works at a time."""
    o = other_of(d)
    if o and o.running and o.agent:
        o.rest(600)
        with o.agent.lock:
            o.signal(signal.SIGSTOP)
    if not d.running:
        d.signal(signal.SIGCONT)
    if d.rest(1200) is None:
        d.fail('it does not come to rest before the step')


class Meter:
    def __init__(self, d):
        self.d, self.used, self.put, self.logged, self.restarts, self.pages, self.t = d, d.processor(), d.written(), d.logged, d.log_restarts, d.page_counts(), time.time()

    def text(self):
        d = self.d
        put, logged = d.written() - self.put, d.logged - self.logged
        return (f'{d.processor() - self.used:.0f} s of processor time; {put / MIB:.0f} MiB written: {logged / MIB:.0f} into the log ({d.log_restarts - self.restarts} restarts), {(put - logged) / MIB:.0f} into the store and '
                f'the search files; the store holds {(d.page_counts() - self.pages) / MIB:+.0f} MiB more')


def wait_for_layer(d, begun, over_base):
    end, newest = time.time() + 3600, None
    while True:
        rested = d.rest(300)
        newest = max((i for i, r in d.rows.items() if i > d.last and r['kind'] == 'commit' and (r['base'] or not over_base) and r['states'][-1][1] == 'ready'), default=None)
        if newest and rested:
            return newest, rested
        if time.time() > end:
            d.fail('no layer of the commit; ' + str({i: (r['kind'], r['base'], r['states'][-1][1]) for i, r in d.rows.items()}))


def commit(d, kind, title, change, over_base=False, tree=False):
    """Runs a step, waits for the layer of the new commit and until everything rests, then says what it cost."""
    m, begun = Meter(d), time.time()
    d.sampling = True
    change()
    newest, rested = wait_for_layer(d, begun, over_base)
    d.sampling = False
    changed = set(d.git(d.tree, 'diff', '--name-only', 'main', 'HEAD').split())
    files, nodes, edges = d.stored(newest)
    states = d.rows[newest]['states']
    start, done = states[0], next(s for s in states if s[1] != 'building')
    ready = done[0] - begun
    say(f'\nRESULT {d.label} | {title} | ready after {ready:.1f} s, built in {done[0] - start[0]:.1f} s, everything rests after {rested - begun:.0f} s | {len(changed)} files changed | '
        f'{len(files)} files stored, {len(files - changed)} of them not changed | {nodes} symbols, {edges} links')
    say(f'  {(done[2] - start[2]) / MIB:.0f} MiB written while it was built; until rest {m.text()}')
    for i, r in sorted(d.rows.items()):
        if i > d.last:
            say(f"  {i}: {r['kind']} over {r['base']}, {r.get('files')} files, " + ' '.join(f'{s} at {t - begun:.1f} s' for t, s, _ in r['states']))
    phases(d, begun, done[0], tree)
    for line in d.lines(r'wal bound missed|still waits for the wal|closure truncated|interrupted private', begun)[:8]:
        say('  LOG', line.strip()[:330])
    d.last = max(d.rows)
    if kind:
        d.values[kind].append(ready)
        d.built[kind].append(done[0] - start[0])


def prepare(d):
    d.start()
    m, begun = Meter(d) if d.store.exists() else None, time.time()
    if subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(d.repo)], cwd=d.repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('the repository could not be tracked')
    rested = d.rest(3600)
    say(f'\n{d.label}, first index: {rested - begun if rested else -1:.0f} s' + (f'; {m.text()}' if m else ''))
    d.last = max(d.rows, default=0)

    def change():
        d.git(d.repo, 'worktree', 'add', '-q', '-b', 'work', str(d.tree), 'main')
        with open(d.tree / SAVED, 'a') as out:
            out.write(FIRST)
        d.git(d.tree, 'commit', '-q', '-a', '-m', 'add a function')
        d.before = FIRST
        d.agent, d.editor = Session(d, d.tree), Session(d, d.tree)
        threading.Thread(target=ask, args=(d,), daemon=True).start()
    commit(d, None, 'the new worktree with one commit', change, over_base=not SMALL, tree=not SMALL)
    for line in d.lines('claimed dedicated base source plan'):
        j = json.loads(line)
        say('  base:', j.get('route'), j.get('reason', ''))
    try:
        urllib.request.urlopen(f'http://127.0.0.1:{d.port}/debug/pprof/heap?gc=1', timeout=60).read()
    except OSError:
        pass


def ask(d):
    """The agent of the worktree asks something every ten seconds."""
    while True:
        time.sleep(10)
        with d.agent.lock:
            if d.running:
                d.agent.tool('search_symbols', {'query': 'nothingHasThisName', 'limit': 5})


def take_profile(d):
    try:
        (d.root / 'cpu.pb').write_bytes(urllib.request.urlopen(f'http://127.0.0.1:{d.port}/debug/pprof/profile?seconds=90', timeout=200).read())
    except OSError as e:
        say('  no profile:', e)


def callers(d, name):
    refused, text = d.editor.tool('get_callers', {'id': f'{OWN}{SAVED}::{name}', 'depth': 1, 'limit': 500, 'format': 'json'})
    return refused, text, set(re.findall(r'"(?:id|from)":\s*"([^"]+)"', text)) - {f'{OWN}{SAVED}::{name}'}


CALLED = 'calledForThisCheck'
FIRST = f'\nexport function {CALLED}(value: number): number {{\n\treturn value + 1;\n}}\n'
LINES = 'working-tree edit|dirty slot plan|slow|torn|reschedul|follow-up|followup|refused|abandon|failed|yield|moved|compaction|fold|wal bound missed|still waits for the wal'


def edit(d, n):
    """(refused, answer, seconds) of one try to add the function with this number."""
    text = d.before + f'\nexport function savedForThisCheck{n}(value: number): number {{\n\treturn {CALLED}(value) * {n};\n}}\n'
    t = time.time()
    d.sent.setdefault(n, t)
    refused, reply = d.editor.tool('edit_file', {'path': str(d.tree / SAVED), 'old_string': d.before, 'new_string': text}, 180)
    took = time.time() - t
    d.refusals += bool(refused)
    if not refused:
        d.taken[n] = time.time()
    if refused:
        say(f'  save {n} refused after {took:.1f} s, on the disk: {"YES" if there(d, n) else "no"}: {reply[:420]}')
    if not refused:
        d.before = text
        d.numbers.append(n)
    return refused, reply, took


def there(d, n):
    return f'savedForThisCheck{n}(' in (d.tree / SAVED).read_text()


def wrong(d):
    """What is still wrong in the answers, or nothing."""
    refused, answer, _ = callers(d, CALLED)
    named = set(re.findall(r'savedForThisCheck\d+', answer))
    if named != {f'savedForThisCheck{n}' for n in d.numbers}:
        return f'callers of {CALLED}: {sorted(named) or answer[:80]}'
    for name, known in d.known.items():
        refused, answer, found = callers(d, name)
        if found != known:
            return f'{name}: {len(known - found)} callers missing, {len(found - known)} new{", refused" if refused else ""}'
    return ''


def until_right(d, t, limit):
    right, last, looks = None, '', 0
    while time.time() - t < limit:
        looks += 1
        why, now = wrong(d), time.time() - t
        if why:
            right, last = None, why
        elif right is None:
            right = now
        if right is not None and now - right >= 5:
            break
        time.sleep(.5)
    return right, last, looks


def report(d, title, m, begun, end, rested, tree):
    say(f'  {title}: until rest, {rested - begun if rested else -1:.0f} s after the first save: {m.text()}')
    for i, r in sorted(d.rows.items()):
        if i > d.last:
            say(f"  {i}: {r['kind']} over {r['base']}, {r.get('files')} files, " + ' '.join(f'{s} at {t - begun:.1f} s ({(w - m.put) / MIB:.0f} MiB)' for t, s, w in r['states']))
    phases(d, begun, end, tree)
    for line in d.lines(LINES, begun)[:40]:
        say('  LOG', line.strip()[:5000])
    d.last = max(d.rows)


def single(d, n, profile):
    use(d)
    if not d.known:
        for name in OTHERS:
            refused, text, found = callers(d, name)
            if not refused and 5 <= len(found) < 400 and len(d.known) < 2:
                d.known[name] = found
        say(f'\n{d.label}: the callers that must stay: ' + (', '.join(f'{k} {len(f)}' for k, f in d.known.items()) or 'NONE'))
    m, begun = Meter(d), time.time()
    d.sampling = True
    taking = threading.Thread(target=take_profile, args=(d,), daemon=True)
    if profile:
        taking.start()
    refused, reply, took = edit(d, n)
    right, last, looks = until_right(d, begun, 900)
    end = time.time()
    rested = d.rest(1200)
    d.sampling = False
    work = d.processor() - m.used
    if profile:
        taking.join(210)
    say(f'\nRESULT {d.label} | save {n} alone' + (' with a processor profile' if profile else '') + f' | {"REFUSED" if refused else "confirmed"} after {took:.2f} s | callers right after {f"{right:.1f} s" if right is not None else "MORE THAN 900 s"} | '
        f'everything rests after {rested - begun if rested else -1:.0f} s | {work:.0f} s of processor time until rest' + (f' | {reply[:200]}' if refused else ''))
    report(d, f'save {n}', m, begun, rested or end, rested, True)
    d.values['save'].append(right if right is not None else 900.)
    d.values['work'].append(work)


def stream(d, numbers):
    """An agent that goes on working: the next save 20 seconds after the answer to the one before, a refused one again after two seconds."""
    use(d)
    m, begun, rows = Meter(d), time.time(), []
    d.sampling = True
    for n in numbers:
        t, tries, answers = time.time(), 0, []
        while time.time() - t < 420:
            tries += 1
            if tries > 1 and there(d, n):
                say(f'  save {n}: the text came to the disk AFTER the refusal')
                d.taken[n] = time.time()
                refused = False
                d.numbers.append(n)
                d.before += f'\nexport function savedForThisCheck{n}(value: number): number {{\n\treturn {CALLED}(value) * {n};\n}}\n'
                break
            refused, reply, took = edit(d, n)
            answers.append(f'{took:.1f}{" refused" if refused else ""}')
            if not refused:
                break
            time.sleep(2)
        rows.append(time.time() - t if not refused else 420.)
        say(f'  save {n} at {t - begun:.0f} s: ' + ('NOT ACCEPTED' if refused else 'accepted') + f' after {rows[-1]:.1f} s, {tries} tries: {", ".join(answers)}')
        time.sleep(20)
    right, last, looks = until_right(d, time.time(), 900)
    end = time.time()
    rested = d.rest(1200)
    d.sampling = False
    say(f'\nRESULT {d.label} | {len(rows)} saves, 20 s apart | accepted after ' + ' '.join(f'{v:.1f}' for v in rows) + f' s | callers right {f"{right:.1f} s" if right is not None else "MORE THAN 900 s"} after the last pause | everything rests after {rested - begun if rested else -1:.0f} s | {d.processor() - m.used:.0f} s of processor time')
    report(d, 'the saves', m, begun, rested or end, rested, False)
    d.values['stream'] += rows


whole, seed = W / 'whole', ROOM / 'seed'
if not whole.exists():
    whole.mkdir()
    subprocess.run(['git', 'init', '-q', '-b', 'main'], cwd=whole, check=True)
    subprocess.run(['git', 'fetch', '-q', '--depth', '1', f'https://github.com/{FROM}', f'refs/tags/{OLDER}'], cwd=whole, check=True)
    subprocess.run(['git', 'checkout', '-q', 'FETCH_HEAD'], cwd=whole, check=True)
seed.mkdir(parents=True)
subprocess.run(['git', 'init', '-q', '-b', 'main'], cwd=seed, check=True)
importing = subprocess.run(['git', 'grep', '-l', '-E', "from '[^']*/strings\\.js'", '--', *(['src/vs/base/common'] if SMALL else ['src'])], cwd=whole, capture_output=True, text=True).stdout.split('\n')
wanted = subprocess.run(['git', 'ls-files', '-z', *(['src/vs/base/common'] if SMALL else ['src/vs/base', 'src/vs/editor']), 'package.json', 'src/tsconfig*.json', 'src/typings', 'src/vs/*.d.ts'], cwd=whole, capture_output=True, text=True).stdout.split('\0')
for f in sorted({*importing, *wanted} - {''}):
    if (whole / f).is_file():
        (seed / f).parent.mkdir(parents=True, exist_ok=True)
        (seed / f).write_bytes((whole / f).read_bytes())
subprocess.run('git add -A -f && git -c user.name=t -c user.email=t@example.invalid commit -q -m "part of a large project"', shell=True, cwd=seed, check=True)
say(f'{len(importing) - 1} files import strings.ts')
NEW, OLD = Daemon('new', 'new version', 6161), Daemon('old', OLD_NAME, 6162)
order, daemons = [NEW, OLD] if part == '1' else [OLD, NEW], {}
for d in order:
    subprocess.run(['cp', '-a', str(seed), str(d.repo)], check=True)
say(f"{PROJECT}: {len(order[0].git(order[0].repo, 'ls-files').split())} files, {len(order[0].git(order[0].repo, 'ls-files', '*.ts').split())} of them TypeScript")
def preparing(d):
    try:
        prepare(d)
    except BaseException as e:
        d.fail(f'the preparation ended with {type(e).__name__}: {e}')


both = [threading.Thread(target=preparing, args=(d,)) for d in order]
for t in both:
    t.start()
for t in both:
    t.join()
daemons = {d.key: d for d in order}
measuring = time.time()
say(f'\nboth are ready for the measurement after {(measuring - STARTED) / 60:.0f} minutes; memory in use: ' + ', '.join(f'{d.label} {d.memory()} MiB' for d in order))
plan = [(single, (1, False), 0)] if SMALL else [(single, (1, False), 0), (stream, (range(2, 5),), 1), (single, (5, False), 0)]
FIRST_LAYER = {d.key: max(d.rows, default=0) for d in order}


def layer_of(d, n):
    """The layer that a save got: the first one whose build began after its text was on the disk and that takes the save's own parent.
    A build that puts the chain of layers together begins at almost the same time; it stands over a commit's layer while a chain exists."""
    if n not in d.taken:
        return None
    mine = [(r['states'][0][0], i) for i, r in d.rows.items() if i > FIRST_LAYER[d.key] and r['kind'] == 'dirty' and (r.get('files') or 0) > 0 and r['states'][0][0] >= d.taken[n] - 1]
    later = [t for k, t in d.taken.items() if t > d.taken[n]]
    mine = sorted((t, i) for t, i in mine if not later or t < min(later) + .5) or sorted(mine)
    if not mine:
        return None
    together = [i for t, i in mine if t - mine[0][0] < 5]
    chained = [i for i in together if d.rows.get(d.rows[i]['base'], {}).get('kind') == 'dirty']
    i = (chained or together)[0]
    done = next((t for t, s, _ in d.rows[i]['states'] if s == 'ready'), None)
    return (i, done) if done else None


def judge():
    """What the rule at the top asks."""
    values = {}
    for d in order:
        rows = {}
        for n in sorted(d.sent):
            found = layer_of(d, n)
            rows[n] = (found[1] - d.sent[n], found[1] - d.taken[n]) if found else None
            say(f'  {d.label}, save {n}: ' + (f'layer {found[0]} ready {rows[n][0]:.1f} s after the first try, {rows[n][1]:.1f} s after it was accepted' if found else 'NO LAYER FOUND'))
        layers = sum(1 for i, r in d.rows.items() if i > FIRST_LAYER[d.key] and r['kind'] == 'dirty' and (r.get('files') or 0) > 0)
        middle = [rows[n] for n in range(2, 6) if rows.get(n)]
        values[d.key] = (statistics.median(r[0] for r in middle) if middle else None, statistics.median(r[1] for r in middle) if middle else None, d.resolving / max(1, layers), d.refusals)
        say(f'  {d.label}: {layers} layers with files, {d.resolving:.1f} s in the resolver together, {d.refusals} refused tries')
        steps = []
        for line in d.lines('incremental derived passes complete', measuring):
            try:
                j = json.loads(line[line.index('{'):line.rindex('}') + 1])
            except ValueError:
                continue
            steps.append(j)
            say(f"  DERIVED {d.label}: files {j.get('files')} flags {j.get('flags')} | {j.get('duration_ms')} ms | hierarchy {j.get('hierarchy_ms')} ms, put back {j.get('hierarchy_republished')}, inferred {j.get('implements')} and {j.get('overrides')} | framework {j.get('framework_ms')} ms | capability {j.get('capability_ms')} ms | tests {j.get('tests_ms')} ms | external calls {j.get('external_calls_ms')} ms")
        big = [j for j in steps if (j.get('files') or 0) > 100]
        if big:
            say(f"RESULT {d.label} | {len(big)} steps over more than 100 files | files in the step: {sorted({j.get('files') for j in big})} | flags: {sorted({j.get('flags') for j in big})} | each step {statistics.median(j.get('duration_ms') or 0 for j in big) / 1000:.1f} s, "
                f"putting rows back {statistics.median(j.get('hierarchy_ms') or 0 for j in big) / 1000:.1f} s for {statistics.median(j.get('hierarchy_republished') or 0 for j in big):.0f} rows")
    new, old = values['new'], values['old']
    for k, title, unit, limit in ((0, 'first try of a save until its layer is ready, saves 2 to 5', 's', 1.10), (1, 'accepted until its layer is ready, saves 2 to 5', 's', None), (2, 'resolver time for each layer', 's', 1.15)):
        if new[k] and old[k]:
            q = new[k] / old[k]
            say(f'RATIO {title}: {q:.3f} | new version {new[k]:.2f} {unit} | {OLD_NAME} {old[k]:.2f} {unit}' + ('' if limit is None or True else f' | limit {limit:.2f}: ' + ('kept' if q <= limit else 'MISSED')))
        else:
            say(f'no value for: {title}')
    say(f'RESULT refused tries: new version {new[3]}, {OLD_NAME} {old[3]}' + ('' if True else ': kept' if new[3] <= old[3] else ': MISSED'))
for step, a, turn in plan:
    if time.time() - STARTED > 62 * 60:
        say(f'no time for {step.__name__} {a}')
        continue
    say(f'\n== {time.strftime("%T")} {step.__name__} {a}')
    for d in (order if turn == 0 else order[::-1]):
        step(d, *a)
say('\n== the rule')
judge()
say('\nprocessor profiles of the second save')
for d in order:
    if (d.root / 'cpu.pb').exists():
        for how in ('-cum', '-flat'):
            top = subprocess.run(['go', 'tool', 'pprof', '-top', how, '-nodecount=70', d.binary, str(d.root / 'cpu.pb')], capture_output=True, text=True).stdout.split('\n')
            say(f'PROFILE {how} {d.label}', *[line[:170] for line in top], sep='\n  ')
say()
if len(order) == 2:
    for name, title in (('big', 'the commit until ready'), ('save', 'a save until the callers are right'), ('work', 'processor time of a save until rest'), ('stream', 'saves 20 s apart until accepted')):
        new, old = NEW.values[name], OLD.values[name]
        if new and old:
            a, b = statistics.median(new), statistics.median(old)
            say(f'RATIO {title}: {a / b:.3f} | new version {a:.2f} s of ' + ' '.join(f'{v:.2f}' for v in new) + f' | {OLD_NAME} {b:.2f} s of ' + ' '.join(f'{v:.2f}' for v in old))
for d in order:
    if not d.running:
        d.signal(signal.SIGCONT)
    since = measuring
    packed = subprocess.run(['bash', '-c', 'gzip -9 | base64 -w 3000'], input=''.join(d.lines('.', since)), capture_output=True, text=True).stdout
    say(f'the log of {d.label} since the measurement began, packed', *[f'GZ {d.key} {line}' for line in packed.split('\n') if line], sep='\n')
for d in order:
    d.rest(600)
    d.running = False
    for p in (d.agent.p, d.editor.p):
        p.kill()
        p.wait(60)
    d.p.terminate()
for d in order:
    d.p.wait(300)


def checkout_of(d):
    db = sqlite3.connect(f'file:{d.store}?mode=ro', uri=True, timeout=120)
    row = db.execute('SELECT checkout_id FROM checkout_routes WHERE dirty_generation_id > 0 ORDER BY dirty_generation_id DESC LIMIT 1').fetchone()
    db.close()
    return row[0] if row else d.fail('the worktree has no layer of a save')


text = (NEW.tree / SAVED).read_text()
if text != (OLD.tree / SAVED).read_text():
    say('RESULT BAD the two worktrees do not hold the same text')
    os._exit(1)
(ROOM / 'files').write_text(''.join(f'{OWN}{f}\n' for f in importing if f))
for d in (NEW, OLD):
    clean = Daemon(f'clean-{d.key}', f'a new index by {d.label}', d.port + 10)
    subprocess.run(['cp', '-a', str(seed), str(clean.repo)], check=True)
    (clean.repo / SAVED).write_text(text)
    clean.git(clean.repo, 'commit', '-q', '-a', '-m', 'the text of the worktrees')
    clean.start()
    begun = time.time()
    if subprocess.run([clean.binary, 'track', '--loading-wait', '90m', str(clean.repo)], cwd=clean.repo, env=clean.env, stdout=subprocess.DEVNULL, stderr=clean.out).returncode:
        clean.fail('the repository could not be tracked')
    if clean.rest(3600) is None:
        clean.fail('it does not come to rest')
    say(f'\nthe same text indexed from nothing by {d.label} after {time.time() - begun:.0f} s')
    clean.p.terminate()
    clean.p.wait(300)
    for store, checkout, out in ((d.store, checkout_of(d), f'{d.key}.worktree'), (clean.store, '', f'{d.key}.clean')):
        r = subprocess.run([str(W / f'links-{d.key}.test'), '-test.run', '^TestZZDump$', '-test.timeout', '30m'], cwd=ROOM, capture_output=True, text=True,
                           env=os.environ | {'ZZ_STORE': str(store), 'ZZ_CHECKOUT': checkout, 'ZZ_OUT': str(ROOM / out)})
        if r.returncode or not (ROOM / out).exists() or (ROOM / out).stat().st_size < 1000:
            say(f'RESULT BAD the links of {out} could not be read', r.stdout[-3000:], r.stderr[-3000:])
            os._exit(1)
say(f'\n== the links, {"small run before the large one" if SMALL else "all of it"}')
r = subprocess.run([sys.executable, str(W / 'linkdiff.py'), *(str(ROOM / f) for f in ('new.worktree', 'new.clean', 'old.worktree', 'old.clean', 'files')), OLD_NAME], capture_output=True, text=True)
say(r.stdout, r.stderr[-3000:])
if r.returncode or 'LK NEW' not in r.stdout:
    say('RESULT BAD the comparison failed')
    os._exit(1)
os._exit(0)
PY
timeout 1500 python3 $W/pair.py "$PART" "$W" small > $W/small.txt 2>&1 || { tail -c 15000 $W/small.txt; echo "RESULT BAD the small run failed, the large one was not started"; exit 1; }
grep -E "RESULT|links of the worktree|files import" $W/small.txt | sed 's/^RESULT/small run:/'
echo "the small run went through after $SECONDS s"; rm -rf $W/small
python3 $W/pair.py "$PART" "$W"
