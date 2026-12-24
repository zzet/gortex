#!/bin/bash
# Does the layer of a brand-new linked worktree carry the results of the Go type checker? v0.64.14 and the version under test, 7 worktrees each, on one machine, 9,035 files.
# Every worktree adds one commit with one new Go file that makes four calls, and one saved file. No question before the layer is there.
# Expected before the start: v0.64.14 checks the commits of the first four worktrees and refuses the check for every later one; the version under test checks all.
set -uo pipefail
old=v0.64.14 new=$(git rev-parse HEAD^)
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
W=/mnt/first
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2> /dev/null | tail -1 || echo 0)" ] && W=/first
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
export GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE) GOCACHE=$(go env GOCACHE)
go mod download
cat > $W/notes.go <<'GO'
package indexer

import (
	"fmt"
	"os"
	"sync"
	"time"
)

var (
	lapMu   sync.Mutex
	lapFile *os.File
)

func lapWrite(begin time.Time, what string) {
	lapMu.Lock()
	defer lapMu.Unlock()
	if lapFile == nil {
		f, err := os.OpenFile(os.Getenv("LAPS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		lapFile = f
	}
	fmt.Fprintf(lapFile, "%.3f %.3f %s\n", float64(begin.UnixMilli())/1000, time.Since(begin).Seconds(), what)
}

func lapOf(c *CheckoutCoordinator) string {
	if c == nil {
		return "-"
	}
	return c.checkoutID
}

func lapNote(id, what string) { lapWrite(time.Now(), id+" "+what) }

func lapStep(id, what string) func() {
	begin := time.Now()
	return func() { lapWrite(begin, id+" "+what) }
}

func lapCycle(c *CheckoutCoordinator, out CheckoutCycle) {
	begin := out.cycleStarted
	if begin.IsZero() {
		begin = time.Now()
	}
	held := "nobody"
	if out.Admission.LaneHeldBy != nil {
		held = fmt.Sprintf("%+v", *out.Admission.LaneHeldBy)
	}
	lapWrite(begin, fmt.Sprintf("%s CYCLE commit %d built=%t reused=%t, files %d built=%t reused=%t, held=%t deferred=%t again=%t yielded to %q, waited: before %.3f own lock %.3f place %.3f held by %s, error %v",
		lapOf(c), out.CommitGenerationID, out.CommitBuilt, out.CommitReused, out.DirtyGenerationID, out.DirtyBuilt, out.DirtyReused, out.Held, out.Deferred, out.Rescheduled, out.YieldedTo,
		out.Admission.Preflight.Seconds(), out.Admission.CycleLock.Seconds(), out.Admission.Lane.Seconds(), held, out.Err))
}
GO
cat > $W/notes.py <<'PY'
import pathlib, sys

folder = pathlib.Path(sys.argv[1]) / 'internal/indexer'
C, L, I = '(c *CheckoutCoordinator)', '(l *CheckoutLifecycle)', '(idx *Indexer)'
places = [(C, x, f'defer lapStep(lapOf(c), "{x}")()') for x in (
    'settledWithoutBuild', 'holdBackgroundCycle', 'describeDependencyCohort', 'cycleSample', 'primaryBase', 'ensureRoute', 'prepareImportPreamble',
    'reconcileCommitSlot', 'reconcileCommitSlotWithBudget', 'reconcileDirtySlot', 'buildDirtyLayerForSlot', 'reconcile', 'buildCheckoutText')]
places += [(C, 'signalWindow', 'lapNote(lapOf(c), "ASKED "+reason)'), (C, 'SignalDemand', 'lapNote(lapOf(c), "ASKED at once "+reason)'),
           (C, 'cycle', 'lapNote(lapOf(c), "cycle begins")'), (C, 'reportCheckoutCycle', 'lapCycle(c, out)'),
           (L, 'ActivateCheckout', 'lapNote(checkoutID, "WANTED "+reason)')]
texts = {p: p.read_text().split('\n') for p in folder.glob('*.go') if not p.name.endswith('_test.go')}
walk = 'CurrentSourceSearchFileEntries' if any('CurrentSourceSearchFileEntries(' in x for t in texts.values() for x in t) else 'CurrentSourceSearchFiles'
places.append((I, walk, 'defer lapStep("walk", "files of "+root)()'))
missing = []
for receiver, name, line in places:
    hit = [(p, i) for p, t in texts.items() for i, x in enumerate(t) if x.startswith(f'func {receiver} {name}(')]
    if len(hit) != 1:
        missing.append(name)
        continue
    p, i = hit[0]
    while not texts[p][i].endswith('{'):
        i += 1
    texts[p].insert(i + 1, '\t' + line)
    p.write_text('\n'.join(texts[p]))
(folder / 'zz_notes.go').write_text(open(sys.argv[2]).read())
print(f'notes put into {len(places) - len(missing)} places, not there: {", ".join(missing) or "none"}')
PY
for v in new old; do
  git worktree add -q --detach "$W/src-$v" "${!v}" && python3 $W/notes.py "$W/src-$v" $W/notes.go && (cd "$W/src-$v" && go build -trimpath -o "$W/gortex-$v" ./cmd/gortex) || { echo "RESULT BAD: $v does not build"; exit 1; }
  git clone -q --no-tags . $W/app-$v && git -C $W/app-$v checkout -q -B main "$(git rev-parse "$old^{commit}")" || exit 1
done
echo "$old, and tested: $new, $(nproc) processors, $(free -g | awk '/^Mem/ {print $2}') GiB"
cat > $W/newtree.py <<'PY'
import datetime, json, os, pathlib, queue, re, socket, sqlite3, statistics, subprocess, sys, threading, time, traceback

P = pathlib.Path
QUIET, PATIENCE = 8, 90
OLD, NEW = 'v0.64.14', 'tested version'
FOLDER, BOTH = 'internal/firstlook', ['committed.go', 'saved.go']
ROWS, LINKS = [], []
# A file with four calls: two of them through an interface.
CALLS = """package firstlook

import (
\t"github.com/zzet/gortex/internal/graph"
\t"github.com/zzet/gortex/internal/tokens"
)

// %s
func %s() int {
\tvar store graph.Store = graph.New()
\treturn store.NodeCount() + store.EdgeCount() + tokens.Count("x")
}
"""
CHECKS = re.compile(r'workspace cap|workspace slot|type.?check|go-types|enrichment stage failed|enrichment starved', re.I)


def say(*a):
    print(*a, flush=True)


def bad(*a):
    say('RESULT BAD:', *a)
    os._exit(1)


def broken(*a):
    bad('the script itself failed:', ''.join(traceback.format_exception(*a))[-2500:])


sys.excepthook = broken
threading.excepthook = lambda a: broken(a.exc_type, a.exc_value, a.exc_traceback)


def git(folder, *a):
    return subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=folder, check=True, capture_output=True, text=True).stdout


class Session:
    """One agent: its own `gortex mcp` process. Its parent is a shell in the worktree, as with a real client."""

    def __init__(self, daemon, cwd):
        self.n, self.replies = 0, queue.Queue()
        self.p = subprocess.Popen(['bash', '-c', '"$0" mcp; exit $?', daemon.binary], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        hello = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'claude-code', 'version': '2.1.0'}}, 300)
        if 'result' not in hello:
            bad('a session could not start:', json.dumps(hello)[:600])
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        listed = self.rpc('tools/list', {}, 300)
        names = [t['name'] for t in (listed.get('result') or {}).get('tools', [])]
        if 'search' not in names:
            bad('the session does not have the tool search:', names or json.dumps(listed)[:600])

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
        self.n += 1
        start = time.time()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, limit - (time.time() - start)))
            except queue.Empty:
                return {'error': {'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return m

    def search(self, version, query, form, within=None):
        """One text search, as an agent sends it: seconds, complete / partial / WRONG / refused, and the whole reply."""
        arguments = {'operation': 'text', 'query': query}
        if form == 'json':
            arguments['output'] = {'format': 'json'}
        if within:
            arguments['wait_deadline'] = (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(seconds=within)).isoformat()
        begin = time.time()
        m = self.rpc('tools/call', {'name': 'search', 'arguments': arguments}, 120)
        took, error, r = time.time() - begin, m.get('error'), m.get('result') or {}
        text = json.dumps(error) if error else '\n'.join(c.get('text', '') for c in r.get('content') or [])
        if error or r.get('isError'):
            if (error or {}).get('code') in (-32700, -32600, -32601, -32602) or re.search('tool.{0,40}not found', text):
                bad('the daemon does not know this call:', text[:600])
            return took, 'refused', text
        if all(name in text for name in BOTH):
            return took, 'complete', text
        return took, 'partial' if noted(text) else 'WRONG', text

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary):
        self.root, self.binary = root, binary
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for x in ('home', 'tmp'):
            (root / x).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_AUTOSTART='0', GORTEX_POTION_DOWNLOAD='0', LAPS=str(root / 'laps'))
        self.out = open(root / 'out.txt', 'a')

    def start(self):
        self.p = subprocess.Popen([self.binary, '--log-level', 'debug', 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT, start_new_session=True)
        begin = time.time()
        while self.control('status') is None:
            if time.time() - begin > 300 or self.p.poll() is not None:
                bad('the daemon did not answer\n' + (self.root / 'out.txt').read_text(errors='replace')[-3000:])
            time.sleep(.05)
        return self

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'types'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def busy(self):
        pid, ticks = self.p.pid, 0
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid or int(f[3]) == pid:  # the daemon and what it has started
                ticks += int(f[11]) + int(f[12])
        return ticks / os.sysconf('SC_CLK_TCK')

    def rest(self, limit=420):
        """Waits until nothing has been done for a while."""
        begin = rested = time.time()
        used = self.busy()
        while time.time() - begin < limit:
            time.sleep(1)
            before, used = used, self.busy()
            probe = self.control('probe') or {}
            if used - before > .15 or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > QUIET:
                return True
        return False

    def track(self, folder):
        r = subprocess.run([self.binary, 'track', '--loading-wait', '10m', str(folder)], cwd=folder, env=self.env, stdout=subprocess.DEVNULL, stderr=self.out)
        if r.returncode:
            bad('the project could not be tracked\n' + (self.root / 'out.txt').read_text(errors='replace')[-3000:])

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            os.killpg(self.p.pid, 9)
            self.p.wait()


def put(folder, name, mark, function):
    (folder / FOLDER).mkdir(parents=True, exist_ok=True)
    (folder / FOLDER / name).write_text(f'package firstlook\n\n// {mark}\nfunc {function}() {{}}\n')


def commit(folder, name, mark, function):
    (folder / FOLDER).mkdir(parents=True, exist_ok=True)
    (folder / FOLDER / name).write_text(CALLS % (mark, function))
    git(folder, 'add', f'{FOLDER}/{name}')
    git(folder, 'commit', '-q', '-m', name)


def noted(text):
    """Does an incomplete reply say that it is incomplete? The JSON form in its fields, the compact one in its line with the count."""
    try:
        reply = json.loads(text)
    except ValueError:
        return bool(re.search(r'^matches: .*(partial|incomplete).*(zero matches does not establish absence|count is a floor|verified prefix)', text, re.M))
    found, note = reply.get('count'), reply.get('partial_note') or ''
    says = 'zero matches does not establish absence' if not found else 'not a complete result'
    return says in note and reply.get('count_is_exact') is False and (reply.get('source_evidence') or {}).get('coverage') == 'partial'



class Route(threading.Thread):
    """Looks at the worktree's route in the store, five times a second: when its layers are there."""

    def __init__(self, daemon, name):
        super().__init__(daemon=True)
        self.path, self.name, self.seen, self.ready, self.id, self.over = daemon.root / 'store.sqlite', name, [], None, None, False
        self.start()

    def run(self):
        db = sqlite3.connect(f'file:{self.path}?mode=ro', uri=True, timeout=30)
        sql = """SELECT c.checkout_id, r.commit_generation_id, r.dirty_generation_id, r.state FROM checkouts c LEFT JOIN checkout_routes r ON r.checkout_id = c.checkout_id
                 WHERE c.admin_name = ?"""
        while not self.over:
            try:
                row = db.execute(sql, (self.name,)).fetchone()
            except sqlite3.OperationalError as e:
                if 'locked' not in str(e) and 'busy' not in str(e):
                    raise
                row = None
            if row and (not self.seen or row != self.seen[-1][1]):
                self.id = row[0]
                self.seen.append((time.time(), row))
                if self.ready is None and (row[1] or 0) > 0 and (row[2] or 0) > 0 and row[3] == 'active':
                    self.ready = time.time()
            time.sleep(.2)
        db.close()

    def wait(self, limit):
        end = time.time() + limit
        while self.ready is None and time.time() < end:
            time.sleep(.05)
        return self.ready is not None


def laps(d, route, since, until, zero):
    """The notes of this worktree's build and the lines of the daemon's log in this time, seconds from the first question on."""
    out = []
    clean = lambda text: text.replace(str(where), '').replace(route.id or '-----', 'ID')
    lines = lambda name: (d.root / name).read_text(errors='replace').splitlines() if (d.root / name).exists() else say(f'    (no file {name})') or []
    for line in lines('laps'):
        at, took, what = line.split(' ', 2)
        at, took = float(at), float(took)
        if since <= at + took and at <= until and (what.startswith('walk ') or (route.id and what.startswith(route.id))):
            if took >= .02 or re.search('ASKED|WANTED|CYCLE|cycle begins|reconcile|build', what):
                out.append((at, f'{took:7.3f} s  {clean(what)[:420]}'))
    for line in lines('daemon.log'):
        try:
            m = json.loads(line)
            at = m.pop('ts')
            at = datetime.datetime.fromisoformat(at).timestamp() if isinstance(at, str) else float(at)
        except (ValueError, KeyError, TypeError, AttributeError):
            continue
        text = str(m.pop('msg', ''))
        if since <= at <= until and re.search('checkout|worktree|layer|base|contract|lane|repair|copy|enrich', text):
            m.pop('caller', None)
            m.pop('level', None)
            out.append((at, 'log: ' + clean(text + ' ' + json.dumps(m))[:330]))
    out.sort()
    for at, what in out[:90]:
        say(f'    {at - zero:8.2f}  {what}')
    if len(out) > 90:
        say(f'    ... {len(out) - 90} more')


def links(version, generation, label):
    """The links that leave the committed file, and which of them the type checker has confirmed."""
    db = sqlite3.connect(f'file:{DAEMONS[version].root / "store.sqlite"}?mode=ro', uri=True, timeout=30)
    columns = {r[1] for r in db.execute('PRAGMA table_info(edges)')}
    if 'file_path' in columns:
        sql = "SELECT kind, to_id, origin, tier, semantic_source FROM edges WHERE view_gen = ? AND file_path LIKE ?"
    else:
        sql = """SELECT e.kind, t.text, e.origin, e.tier, e.semantic_source FROM edge_paths p JOIN edges e ON e.file_key = p.key JOIN symbol_ids t ON t.key = e.to_key
                 WHERE e.view_gen = ? AND p.text LIKE ?"""
    rows = sorted(set(db.execute(sql, (generation, f'%{FOLDER}/committed.go')).fetchall()), key=str)
    db.close()
    calls = [r for r in rows if r[0] == 'calls']
    checked = [r for r in rows if r[4]]
    say(f'  links {label}, generation {generation}: {len(rows)}, confirmed by the type checker {len(checked)}; calls {len(calls)}, confirmed {sum(bool(r[4]) for r in calls)}')
    for kind, target, origin, tier, source in calls:
        say(f'      calls {target} | origin {origin} | tier {tier} | {source or "-"}')
    return len(rows), len(checked), len(calls), sum(bool(r[4]) for r in calls)


def about_checks(d, sizes):
    """What the daemon's log says about type checks since the sizes were taken."""
    for name, size in sizes.items():
        with open(d.root / name, 'rb') as f:
            f.seek(size)
            for line in f.read().decode(errors='replace').splitlines():
                if CHECKS.search(line):
                    say('  log: ' + line.replace(str(where), '')[:420])


def cell(version, kind, n):
    rested = [x.rest(180) for x in DAEMONS.values()]
    d, app = DAEMONS[version], APPS[version]
    name = f'{kind}-{n}'
    wt, mark = where / f'tree-{"old" if version == OLD else "new"}-{name}', f'zephyr-{name}'
    sizes = {x: (d.root / x).stat().st_size for x in ('out.txt', 'daemon.log') if (d.root / x).exists()}
    start, used = time.time(), d.busy()
    git(app, 'worktree', 'add', '-q', '-b', name, str(wt))
    commit(wt, 'committed.go', mark, 'Committed')
    put(wt, 'saved.go', mark, 'Saved')
    made = time.time()
    route = Route(d, wt.name)
    s, begin = Session(d, wt), time.time()
    replies = []

    def ask(form='default', within=None):
        sent = time.time()
        took, what, text = s.search(version, mark, form, within)
        scanned = re.search(r'files_scanned"?[=:] ?(\d+)', text)
        replies.append((sent - begin, took, what))
        say(f'  question {len(replies)} at {sent - begin:.2f} s: {what} in {took:.2f} s, ' + (f'from the files, {scanned[1]} read' if scanned else 'not from the files directly') +
            ('' if what == 'complete' else ' | ' + ' '.join(text.split())[:260]))
        return what == 'complete'

    say(f'==== {version}, {name}, both daemons at rest before: {all(rested)}, worktree finished {made - start:.1f} s after its start and {begin - made:.1f} s before the first moment')
    if kind == 'long':
        ask('json', 60)
    else:
        if kind == 'silent':
            ask()
        if kind != 'again':
            route.wait(60)
        while not ask() and time.time() - begin < PATIENCE:
            time.sleep(.5)
    route.wait(max(1, PATIENCE - (time.time() - begin)))
    cpu = d.busy() - used
    route.over = True
    s.close()
    for at, row in route.seen:
        say(f'  route at {at - begin:.2f} s: commit layer {row[1]}, layer of the saved files {row[2]}, {row[3]}')
    about_checks(d, sizes)
    generation = route.seen[-1][1][1] if route.seen else None
    found = links(version, generation, 'of the layer') if generation else (0, 0, 0, 0)
    LINKS.append((version, n, wt.name, generation, route.ready and route.ready - begin, found))
    done = next((r for r in replies if r[2] == 'complete'), None)
    ROWS.append((version, kind, n, all(rested), route.ready and route.ready - begin, route.ready and route.ready - made, cpu, replies[0][2], replies[0][1], done and done[0] + done[1]))


where = P(sys.argv[1])
APPS = {OLD: where / 'app-old', NEW: where / 'app-new'}
DAEMONS = {OLD: Daemon(where / 'd-old', str(where / 'gortex-old')), NEW: Daemon(where / 'd-new', str(where / 'gortex-new'))}
for version in (NEW, OLD):
    begin, app = time.time(), APPS[version]
    DAEMONS[version].start()
    DAEMONS[version].track(app)
    rested = DAEMONS[version].rest(1800)
    say(f'{version}: {len(git(app, "ls-files").splitlines())} files, indexed after {time.time() - begin:.0f} s, at rest: {rested}')
# The first worktree of a project also starts the copy of its base: one per version that is shown and not counted.
for version in (OLD, NEW):
    cell(version, 'none', 0)
plan = {'none': 6}
for n in range(1, 7):
    for version in ((OLD, NEW), (NEW, OLD))[n % 2]:
        cell(version, 'none', n)
say('---- the same file as a commit in the main checkout, and the last two worktrees once more after a rest')
for version in (OLD, NEW):
    commit(APPS[version], 'committed.go', 'zephyr-main', 'Committed')
time.sleep(60)
for version, d in DAEMONS.items():
    say(f'{version}: at rest {d.rest(600)}')
    links(version, 0, 'in the main checkout')
    db = sqlite3.connect(f'file:{d.root / "store.sqlite"}?mode=ro', uri=True, timeout=30)
    for _, n, name, before, _, _ in [x for x in LINKS if x[0] == version][-2:]:
        now = db.execute('SELECT r.commit_generation_id FROM checkouts c JOIN checkout_routes r ON r.checkout_id = c.checkout_id WHERE c.admin_name = ?', (name,)).fetchone()
        links(version, now[0], f'of worktree {n + 1} after the rest (generation {before} before)')
    db.close()
for d in DAEMONS.values():
    d.stop()
say('----')
seconds = lambda x: '-' if x is None else f'{x:.2f} s'
for version, kind, n, rested, layer, late, cpu, first, took, done in ROWS:
    say(f'ROW {version} | {kind} {n} | at rest {rested} | layer {seconds(layer)}, from the finished worktree {seconds(late)} | processor time {cpu:.1f} s | first reply {first} in {seconds(took)} | complete {seconds(done)}')
for version, n, name, generation, ready, (every, checked, calls, confirmed) in LINKS:
    say(f'LAYER {version} | worktree {n + 1} of this version | ready after {seconds(ready)} | links of the new file {every}, confirmed by the type checker {checked} | calls {calls}, confirmed {confirmed}')
say('RESULT DONE')
PY
python3 $W/newtree.py $W
