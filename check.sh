#!/bin/bash
# A short trial of this script, no verdict about any version.
export TRIAL=1
export RUN=spring JUDGE=1
# A branch switch in the main checkout that changes thousands of files: does the index get complete by itself, and how long does it take?
# spring (parts 1 and 2): the source of the Spring Framework (Java), v5.3.39 to v6.2.0, on a busy machine. From one minute before the switch
#   on, as many processes run at full load as there are processors, and an agent saves a file of a small second repository every ten seconds.
#   The .gitignore stays that of v5.3.39, so that the file watcher itself takes in the changed files. If it changed, a scan of the whole
#   project would do that, and the watcher would only wait for it.
# vscode (parts 1 to 4): the source of VS Code (TypeScript), 1.96.0 to 1.93.0, without load. Parts 1 and 2 switch to the release as it is.
#   Its .gitignore differs, so a scan of the whole project starts while Git is still writing. Parts 3 and 4 switch to the same files with
#   the ignore rules of 1.96.0, so that no such scan starts.
# Tested: the commit below this branch's own one, and v0.64.14, one after the other on the same machine, each with its own store.
# Odd parts start with v0.64.14, even parts with the new version.
# Complete: 30 classes that only the new state has are found, 30 that only the old one had are not, the number of files does not change
# any more, the last pass over the changed files has ended without an error, and the new commit is noted. Time counts from the end of
# `git checkout`. At the end, as far as there is time, the store is compared with a new index of the new state by the same version.
# The same steps run with a tiny project first, so that a mistake of this script shows early.
# Settings: the default ones, except that the download of the model for similar names is switched off. It is only used if embeddings
# are switched on, which they are not.
set -uo pipefail
export END_AT=$(($(date +%s) + 60 * 168))
old=v0.64.14 new=$(git rev-parse HEAD^)
need() { git grep -q -F -e "$1" "$new" -- "$2" || { echo "RESULT BAD the tested commit does not hold a change that this check is about: $3"; exit 1; }; }
need repoCouplingEndsSQL internal/graph/store_sqlite/reach_coupling.go 'the fixed order of the joins in the coupling reads (without it, one read takes 23 times as long after an update)'
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
W=/mnt/switch
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/switch
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
df -h $W | tail -1; nproc; free -m | sed -n 2p; lscpu | grep 'Model name'
versions="$old $new"; [ $((PART % 2)) = 0 ] && versions="$new $old"
for v in $versions; do
  git worktree add -q --detach "$W/src-$v" "$v" && (cd "$W/src-$v" && go build -o "$W/gortex-$v" ./cmd/gortex) || { echo "RESULT BAD build of $v"; exit 1; }
done
rm -rf "${W:?}"/src-*; go clean -cache
echo "tested: $new against $old ($(git rev-parse "$old^{commit}")), order: $versions"
cat > $W/switch.py <<'PY'
import atexit, base64, collections, gzip, hashlib, json, os, pathlib, pickle, queue, re, shutil, socket, sqlite3, subprocess, sys, threading, time

P, MINI = pathlib.Path, os.environ.get('MINI') == '1'
QUIET, ROUND, PACE, STEP, PATIENCE = (6, 2, 2, 1, 120) if MINI else (30, 10, 10, 5, 900)
NAMES, SPARE, PREFIX, SECOND = 30, 45, 'project', 'small'
BUSY, TYPESCRIPT, TARGET = os.environ.get('BUSY') == '1', os.environ.get('TYPESCRIPT') == '1', os.environ.get('TARGET', 'new')
JUDGE = os.environ.get('JUDGE') == '1'  # does the compiler of the language say which links are right?
BURNERS = []
atexit.register(lambda: [b.kill() for b in BURNERS])


def say(*a):
    print(*a, flush=True)


def git(folder, *a):
    return subprocess.run(['git', *a], cwd=folder, check=True, capture_output=True, text=True).stdout


def connect(store, mode='rw', timeout=60):
    """Opens a store. A newer layout keeps the texts of the links in two other tables: then a view of this connection has the old columns."""
    db = sqlite3.connect(f'file:{store}?mode={mode}', uri=True, timeout=timeout)
    if 'from_key' in {x[1] for x in db.execute('PRAGMA main.table_info(edges)')}:
        db.execute('''CREATE TEMP VIEW edges AS SELECT f.text AS from_id, t.text AS to_id, e.kind, p.text AS file_path, e.line, e.confidence, e.origin, e.view_gen
            FROM main.edges e LEFT JOIN main.symbol_ids f ON f.key = e.from_key LEFT JOIN main.symbol_ids t ON t.key = e.to_key LEFT JOIN main.edge_paths p ON p.key = e.file_key''')
    return db


class Session:
    """One agent: its own `gortex mcp` process, started in its checkout."""

    def __init__(self, daemon, cwd, name):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / f'{name}.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        _, m = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'switch-check', 'version': '1'}}, 300)
        if 'result' not in m:
            daemon.fail(f'{name}: no session: {m}')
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
        self.n += 1
        start = time.perf_counter()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, limit - (time.perf_counter() - start)))
            except queue.Empty:
                return time.perf_counter() - start, {'error': {'code': 0, 'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return time.perf_counter() - start, m

    def tool(self, name, **arguments):
        """(outcome, body): outcome is ok, given up, busy or error."""
        _, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
        if 'error' in m:
            e = m['error']
            return 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e
        text = '\n'.join(c.get('text', '') for c in m['result'].get('content', []))
        if m['result'].get('isError'):
            return 'given up' if 'was abandoned' in text else 'error', text[:600]
        try:
            return 'ok', json.loads(text)
        except ValueError:
            return 'ok', text

    def finds(self, name):
        """True, False, or None if there was no answer."""
        outcome, body = self.tool('search', operation='symbols', query=name, output={'format': 'json'})
        if outcome != 'ok':
            return None
        return re.search(rf'::{name}\b', json.dumps(body.get('results', body) if isinstance(body, dict) else body)) is not None

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


def disk_written(folder):
    """Bytes that the disk of this folder has written so far, for all programs together. What Linux counts for one process can be several times too high."""
    dev = os.stat(folder).st_dev
    for line in open('/proc/diskstats'):
        f = line.split()
        if (int(f[0]), int(f[1])) == (os.major(dev), os.minor(dev)):
            return int(f[9]) * 512
    raise OSError(f'the disk of {folder} is not in /proc/diskstats')


def disk_now(folder):
    """The same after everything that still waits in memory has been written. Call it before and after a step."""
    os.sync()
    time.sleep(1)
    return disk_written(folder)


class Daemon:
    EXTRA = {}  # settings that differ from the default ones

    def __init__(self, root, binary, name):
        self.root, self.binary, self.name = root, binary, name
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for x in ('home', 'tmp'):
            (root / x).mkdir(parents=True, exist_ok=True)  # the same folder again: a restart with the same store
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0', **self.EXTRA)
        self.store, self.log, self.wal, self.rss = root / 'store.sqlite', root / 'out.txt', 0, 0
        self.out = open(self.log, 'a')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT, start_new_session=True)
        threading.Thread(target=self.watch, daemon=True).start()
        start = time.time()
        while self.control('status') is None:
            if time.time() - start > 600 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.5)

    def fail(self, why):
        say(f'RESULT BAD {self.name}: {why}\n' + '\n'.join(self.log.read_text(errors='replace').split('\n')[-15:])[-6000:])
        for b in [*BURNERS, self.p]:
            b.kill()
        os._exit(1)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(120)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'switch-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def watch(self):
        while self.p.poll() is None:
            try:
                self.wal = max(self.wal, os.stat(f'{self.store}-wal').st_size)
                self.rss = max(self.rss, int(next(x for x in open(f'/proc/{self.p.pid}/status') if x.startswith('VmRSS')).split()[1]) >> 10)
            except (OSError, StopIteration):
                pass
            time.sleep(1)

    def written(self):
        try:
            return int(next(x for x in open(f'/proc/{self.p.pid}/io') if x.startswith('write_bytes')).split()[1]) / 2**30
        except (OSError, StopIteration):
            return 0

    def busy(self):
        """(processor seconds used so far, whether a child process runs)"""
        pid, ticks, children = self.p.pid, 0, False
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid:
                ticks = int(f[11]) + int(f[12])
            children = children or (int(f[1]) == pid and f[0] != 'Z')
        return ticks / os.sysconf('SC_CLK_TCK'), children

    def ready(self, limit):
        """Waits until everything is indexed and the daemon has rested for a while."""
        start = rested = time.time()
        used, _ = self.busy()
        while time.time() - start < limit:
            if self.p.poll() is not None:
                self.fail('the daemon ended')
            time.sleep(1 if MINI else 3)
            before, (used, children) = used, self.busy()
            probe = self.control('probe') or {}
            if used - before > (.2 if MINI else .6) or children or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > QUIET:
                return True
        return False

    def index(self, folders):
        start = time.time()
        for f in folders:
            r = subprocess.run([self.binary, 'track', '--loading-wait', '90m', str(f)], cwd=f, env=self.env, stdout=subprocess.DEVNULL, stderr=self.out)
            if r.returncode:
                self.fail(f'{f.name} could not be tracked')
        if not self.ready(5400):
            self.fail('not ready in time')
        return time.time() - start - QUIET

    def copy(self, template, branch):
        folder = self.root / PREFIX
        subprocess.run(['cp', '-a', str(template), str(folder)], check=True)
        git(folder, 'checkout', '-q', branch)
        return folder

    def second(self):
        """The small repository: twelve files, one of which the agent goes on editing."""
        folder = self.root / SECOND
        (folder / 'app').mkdir(parents=True)
        for i in range(11):
            (folder / 'app' / f'part{i}.py').write_text(f'from app.part{(i + 1) % 11} import size_{(i + 1) % 11}\n\n\ndef size_{i}(n):\n    return n if n > {i} else size_{(i + 1) % 11}(n + 1)\n')
        (folder / 'app' / 'steps.py').write_text('def step_0(x):\n    return x\n\n\n# state 0\n')
        git(folder, 'init', '-q', '-b', 'main')
        git(folder, 'add', '-A')
        git(folder, 'commit', '-q', '-m', 'first')
        return folder

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            say(f'  {self.name}: the daemon did not stop within two minutes and was ended')
        try:
            os.killpg(self.p.pid, 9)
        except OSError:
            pass
        self.p.wait()


COUNT = "SELECT count(*) FROM nodes WHERE kind = 'file' AND view_gen = 0 AND repo_prefix = ?"


class Snapshot:
    """What a store has about the project: the files, the symbols of each file and the calls (`new` included) inside the project that have a link."""

    def __init__(self, store, only_files=False, live=False):
        db = connect(store, 'ro' if only_files or live else 'rw')
        self.files, self.symbols, self.kinds = set(), collections.defaultdict(list), collections.Counter()
        if only_files:
            self.files = {x for x, in db.execute("SELECT file_path FROM nodes WHERE kind = 'file' AND view_gen = 0 AND repo_prefix = ?", (PREFIX,))}
            db.close()
            return
        for path, kind, name, a, b in db.execute('SELECT file_path, kind, name, start_line, end_line FROM nodes WHERE view_gen = 0 AND repo_prefix = ?', (PREFIX,)):
            self.kinds[kind] += 1
            if kind == 'file':
                self.files.add(path)
            elif path:
                self.symbols[path].append((kind, name, a, b))
        inside = (f'{PREFIX}/', f'{PREFIX}0')
        self.sites = collections.defaultdict(dict)  # (caller, line, called name): {target: how the link was found}
        for a, b, line, origin in db.execute("SELECT from_id, to_id, line, origin FROM edges WHERE kind IN ('calls', 'instantiates') AND view_gen = 0 AND from_id >= ? AND from_id < ? AND to_id >= ? AND to_id < ?", inside * 2):
            self.sites[a, line, re.sub(r'_L[0-9]+$', '', re.split('[.:]', b)[-1])][b] = origin
        self.calls = {(k[0], b) for k, v in self.sites.items() for b in v}
        db.close()


def everything():
    """The class that reads a store: with the lines of the symbols if a compiler judges the links."""
    if not JUDGE:
        return Snapshot
    import judge
    return judge.Links


class Log:
    """The daemon's log from now on: its passes over the changed files of the project, and its warnings."""
    NOISE = ('contract receipt window', 'reconcile phase started', 'graph apply steps', 'contract input shortcut', 'contract settled header')

    def __init__(self, path):
        self.path, self.at, self.t0 = path, path.stat().st_size, time.time()
        self.passes, self.links, self.notes, self.first, self.raw = [], [], collections.Counter(), {}, []
        self.outside, self.noted, self.scans, self.single = 0, None, [], []

    def read(self):
        with open(self.path, 'rb') as f:
            f.seek(self.at)
            new = f.read()
        new = new[:new.rfind(b'\n') + 1]
        self.at += len(new)
        for line in new.decode(errors='replace').split('\n'):
            if not line.startswith('{'):
                continue
            try:
                j = json.loads(line)
            except ValueError:
                continue
            if j.get('repo', PREFIX) != PREFIX:
                continue
            m, t = j.get('msg', ''), j.get('ts', 0)
            running = self.passes[-1] if self.passes and self.passes[-1]['to'] is None else None
            if m == 'watcher: storm drain starting':
                self.passes.append({'from': t, 'to': None, 'paths': j.get('paths'), 'read': 0, 'linked': 0, 'error': ''})
            elif m == 'watcher: storm drain failed' and running:
                running['error'] = str(j.get('error'))[:200]
            elif m == 'watcher: storm drain complete' and running:
                running['to'] = t
            elif m == 'indexer: reconcile phase complete' and j.get('phase') == 'chunk_parse':
                if running:
                    running['read'] += j.get('consumed_files', 0)
                else:
                    self.outside += j.get('consumed_files', 0)
            elif m == 'DEFERRED-TIMING master.ResolveFilesAndIncoming':
                self.links.append((t, j.get('files', 0), j.get('elapsed', 0)))
                if running:
                    running['linked'] += j.get('files', 0)
            elif m.startswith('watcher: event signal lost'):
                self.scans.append(t)
            elif m == 'graph patch complete' and j.get('repo') == PREFIX:
                self.single.append((t - self.t0, (j.get('ms') or 0) / 1000, j.get('kind'), P(j.get('file') or '').name))
            elif m == 'git-watcher: reconciled ref change':
                self.noted = t, str(j.get('to'))
            if j.get('level') in ('warn', 'error'):
                self.notes[m] += 1
                self.first.setdefault(m, line[:420])
            if not any(w in m for w in self.NOISE):
                self.raw.append(line)

    def work(self):
        """What was done while the project was held: one entry for every pass that found something to do."""
        out, x = [], None
        for line in self.raw:
            j = json.loads(line)
            m, p, t = j.get('msg', ''), j.get('phase', ''), j.get('ts', 0) - self.t0
            took = j.get('elapsed') if isinstance(j.get('elapsed'), (int, float)) else 0
            if m == 'indexer: reconcile phase complete':
                if x and p in ('fts_normalization', 'scoped_discovery'):  # the next pass begins
                    if x['read'] or x['removed']:
                        out.append(x)
                    x = None
                x = x or collections.defaultdict(float, begin=t - took)
                x['end'] = t
                key = {'chunk_parse': 'parse', 'chunk_graph_apply': 'write', 'graph_delete': 'remove'}.get(p, 'find')
                x[key] += took
                x['read'] += j.get('consumed_files', 0) if p == 'chunk_parse' else 0
                x['removed'] += j.get('deleted_files', 0) if p == 'graph_delete' else 0
            elif x and m == 'DEFERRED-TIMING master.ResolveFilesAndIncoming':
                x['link'] += took
                x['linked'] += j.get('files', 0)
                x['end'] = t
            elif x and m == 'incremental derived passes complete' and (j.get('files') or 0) >= min(20, x['read'] + x['removed']):
                for k in ('framework', 'hierarchy', 'tests', 'capability', 'external_calls', 'cross_repo'):
                    x[k] += (j.get(k + '_ms') or 0) / 1000
                x['end'] = t
                if x['read'] >= 20 or x['removed'] >= 20 or t - x['begin'] > 20:
                    out.append(x)
                x = None
        return out

    def ended(self):
        """When the last pass ended, if none is running and the last one ended without an error."""
        if self.passes and (self.passes[-1]['to'] is None or self.passes[-1]['error']):
            return None
        return max((x['to'] for x in self.passes), default=self.t0)

    def finished(self, commit):
        """The same, and the new commit is noted."""
        if self.ended() is None or not self.noted or not commit.startswith(self.noted[1]):
            return None
        return max(self.ended(), self.noted[0])


class Agent(threading.Thread):
    """Saves one file of the small repository again and again, with new text every time. A refused save is tried again after half a second."""

    def __init__(self, d, folder):
        super().__init__(daemon=True)
        self.s, self.path = Session(d, folder, 'agent'), folder / 'app' / 'steps.py'
        self.saves, self.stop, self.bad, self.first = [], threading.Event(), collections.Counter(), {}
        self.start()

    def run(self):
        n, due = 0, time.time()
        while not self.stop.is_set():
            at, refused, ok = time.time(), 0, False
            text = f'def step_{n + 1}(x):\n    return step_{n}(x) + {n + 1}\n\n\n# state {n + 1}'
            while not ok and time.time() - at < PATIENCE and not self.stop.is_set():
                outcome, body = self.s.tool('edit', operation='file', target={'file': str(self.path)}, match=f'# state {n}', replacement=text)
                ok = self.path.read_text().rstrip('\n').endswith(f'# state {n + 1}')
                if outcome != 'ok' or not ok:
                    self.bad[outcome] += 1
                    self.first.setdefault(outcome, str(body)[:300])
                if not ok:
                    refused += 1
                    time.sleep(.5)
            self.saves.append((at, time.time() - at, refused, ok))
            n += ok
            due = max(due + PACE, time.time())
            self.stop.wait(max(0, due - time.time()))

    def text(self, saves):
        took = sorted(x[1] for x in saves if x[3])
        return (f'{len(took)} of {len(saves)} saves in the file, median {took[len(took) // 2] if took else 0:.2f} s, longest wait {max((x[1] for x in saves), default=0):.1f} s, '
                f'over 2 s: {sum(x[1] > 2 for x in saves)}, refused tries {sum(x[2] for x in saves)} in {sum(x[2] > 0 for x in saves)} saves')


def pick(template):
    """Classes that only one of the two states has: Java ones by the names of the files, TypeScript ones by their declaration."""
    order = lambda names: sorted(names, key=lambda x: hashlib.sha1(x.encode()).hexdigest())[:SPARE]
    if TYPESCRIPT:
        found = lambda b, what, *where: subprocess.run(['git', 'grep', '-hoE', what, b, '--', *where], cwd=template, capture_output=True, text=True).stdout.split('\n')
        classes = {b: {x.split()[2] for x in found(b, '^export class [A-Z][A-Za-z0-9]{11,}', 'src/vs/*.ts') if x} for b in ('old', TARGET)}
        words = {b: set(found(b, r'\b[A-Z][A-Za-z0-9]{11,}\b', '*.ts', '*.js', '*.tsx')) for b in classes}
        return order(classes[TARGET] - words['old']), order(classes['old'] - words[TARGET])
    stems = {}
    for b in ('old', 'new'):
        listed = [P(x) for x in git(template, 'ls-tree', '-r', '--name-only', b).split('\n') if x.endswith('.java')]
        stems[b] = {x.stem for x in listed}, {x.stem for x in listed if 'src/main/java' in str(x) and re.fullmatch(r'[A-Z][A-Za-z0-9]{5,}', x.stem)}
    return order(stems['new'][1] - stems['old'][0]), order(stems['old'][1] - stems['new'][0])


def follow(d, s, log, limit, names, commit):
    """Asks until everything is right and the last pass has ended, or until the time is over."""
    db = connect(d.store, 'ro', 5)
    r = {'files': None, 'count': None, 'found': None, 'done': None, 'almost': None, 'wrong': [], 'since': None, 'note': ''}
    shown, asked, used, first, full, order = 0, 0, collections.deque(), None, False, list(names)
    while True:
        now = time.time() - log.t0
        try:
            n = db.execute(COUNT, (PREFIX,)).fetchone()[0]
            if n != r['files']:
                r.update(files=n, count=now, found=None)
        except sqlite3.Error as e:
            r['note'] = str(e)
        log.read()
        end = log.finished(commit)
        first = (first or time.time()) if end else None
        if r['found'] is None and time.time() - asked > ROUND:
            wrong = []
            for x in order:
                if s.finds(x) is not names[x]:
                    wrong.append(x)
                    if not end:  # still at work: one wrong answer is enough to know
                        break
            order.sort(key=lambda x: x not in wrong)
            asked, full = time.time(), bool(end)
            if not wrong:
                r['found'] = asked - log.t0
            if sorted(wrong) != r['wrong']:
                r.update(wrong=sorted(wrong), since=asked - log.t0)
        if r['found'] is not None and end:
            r['done'] = max(r['found'], end - log.t0)
            break
        if first and full and r['wrong'] and time.time() - first > (20 if MINI else 240) and len(r['wrong']) <= len(names) // 10:
            r['almost'], r['note'] = max(r['since'], end - log.t0), f'right after {max(r["since"], end - log.t0):.0f} s apart from {len(r["wrong"])} names'
            break
        used.append((time.time(), d.busy()[0]))
        while used[-1][0] - used[0][0] > (20 if MINI else 180):
            used.popleft()
        idle = used[-1][0] - used[0][0] > (15 if MINI else 170) and used[-1][1] - used[0][1] < .2 * (used[-1][0] - used[0][0])
        if idle and log.ended() is not None:
            if r['found'] is not None:
                r['done'], r['note'] = max(r['found'], log.ended() - log.t0), 'the passes have ended, but the new commit was not noted'
            else:
                r['note'] = 'the passes have ended and the daemon rests, but the index is not right'
            break
        if now > limit or d.p.poll() is not None:
            r['note'] = r['note'] or 'the time was over'
            break
        if now // 60 > shown:
            shown = now // 60
            say(f'  {now:6.0f} s: {r["files"]} files, passes {len(log.passes)}, files read {sum(x["read"] for x in log.passes) + log.outside}, load {os.getloadavg()[0]:.1f}, names {"right" if r["found"] else "not right yet: " + str(r["wrong"][:1])}')
        time.sleep(STEP)
    db.close()
    return r


def show(x):
    return 'never' if x is None else f'{x:.0f} s'


def run(root, binary, label, template, out, watch):
    began = time.time()
    commit = git(template, 'rev-parse', TARGET).strip()
    d = Daemon(root / 'run', binary, label)
    repo = d.copy(template, 'old')
    small = d.second() if BUSY else None
    took = d.index([repo, small] if BUSY else [repo])
    s = Session(d, repo, 'ask')
    new, gone = pick(template)
    names = {x: True for x in [x for x in new if s.finds(x) is False][:NAMES]} | {x: False for x in [x for x in gone if s.finds(x) is True][:NAMES]}
    old = Snapshot(d.store, live=True)
    before, linked = old.files, old.calls  # linked: the pairs of caller and target before the switch
    declared = collections.Counter(re.split('[.:]', x[1] or '')[-1] for some in old.symbols.values() for x in some if x[0] in ('method', 'function'))
    del old
    changed = git(template, 'diff', '--no-renames', '--name-status', '-z', 'old', TARGET).split('\0')
    changed = dict(zip(changed[1::2], changed[0::2]))
    # Which of the added files get indexed is only known from a new index; until then: those of the kinds that are indexed now.
    kinds = {P(x).suffix for x in before}
    todo = sum(k != 'D' and (f'{PREFIX}/{p}' in before or k == 'A' and P(p).suffix in kinds) for p, k in changed.items())
    away = sum(k == 'D' and f'{PREFIX}/{p}' in before for p, k in changed.items())
    say(f'RESULT {label}, new index of the old state: ready after {took:.0f} s, {len(before)} files; the switch changes {len(changed)} files, about {todo + away} of them indexed ({todo} to read, {away} to remove)')
    say(f'  asked for: {sum(names.values())} names of the new state and {len(names) - sum(names.values())} deleted ones, such as', *[x for x in names if names[x]][:4], *[x for x in names if not names[x]][:4])
    if min(sum(names.values()), len(names) - sum(names.values())) < 10:
        d.fail('too few names')

    # How long both versions are watched. The first one decides, so that the second one fits into the time that is left, too.
    left = float(os.environ['END_AT']) - time.time()
    if watch.exists():
        limit = min(float(watch.read_text()), left - 480)
    else:
        limit = 400 if MINI else min(6000, (left - 1.2 * (time.time() - began) - 1000) / 2)
        watch.write_text(str(limit))
    say(f'  watched for at most {limit:.0f} s')
    reached = disk_now(d.root)
    log, written = Log(d.log), d.written()
    d.wal = d.rss = 0
    agent = None
    if BUSY:
        BURNERS.extend(subprocess.Popen([sys.executable, '-c', 'while True: pass'], stdin=subprocess.DEVNULL) for _ in range(os.cpu_count()))
        agent = Agent(d, small)
        time.sleep(8 if MINI else 60)
    start = time.time()
    git(repo, 'checkout', '-q', TARGET)
    log.t0 = time.time()
    say(f'  switched; git took {log.t0 - start:.1f} s')
    r = follow(d, s, log, limit, names, commit)
    end = time.time()
    if agent:
        agent.stop.set()
        agent.join(100)
        agent.s.close()
    for b in BURNERS:
        b.kill()
    if d.p.poll() is not None:
        d.fail('the daemon ended')
    written, wal, rss, passes = d.written() - written, d.wal, d.rss, len(log.passes)
    rested = d.ready(60 if MINI else 300)
    rest = time.time() - log.t0 - QUIET
    reached = (disk_now(d.root) - reached) / 2**30
    log.read()
    wrong = [x for x, there in names.items() if s.finds(x) is not there]
    s.close()
    d.stop()
    now = everything()(d.store)

    work = log.work()
    say(f'RESULT {label}, switch: COMPLETE after {show(r["done"])} (number of files unchanged since {show(r["count"])}, all {len(names)} names right after {show(r["found"])}'
        + (f'; {r["note"]}' if r['note'] else '') + f'); passes that found work: {len(work)}; watched for {end - log.t0:.0f} s; daemon at rest ' + (f'after {rest:.0f} s' if rested else f'not until {rest:.0f} s')
        + f'; until at rest written by the disk {reached:.1f} GiB; until complete counted for the process, can be too high, {written:.1f} GiB; write-ahead log up to {wal >> 20} MiB, memory up to {rss} MiB')
    for i, x in enumerate(work, 1):
        steps = sum(x[k] for k in ('find', 'remove', 'parse', 'write', 'link', 'framework', 'hierarchy', 'tests', 'capability', 'external_calls', 'cross_repo'))
        say(f'RESULT {label}, work {i}: from {x["begin"]:.0f} s to {x["end"]:.0f} s = {x["end"] - x["begin"]:.0f} s | {x["removed"]:.0f} files removed, {x["read"]:.0f} read, {x["linked"]:.0f} linked | find {x["find"]:.0f} s, remove {x["remove"]:.0f} s, '
            f'parse {x["parse"]:.0f} s, write {x["write"]:.0f} s, link {x["link"]:.0f} s, framework links {x["framework"]:.0f} s, interfaces {x["hierarchy"]:.0f} s, tests {x["tests"]:.0f} s, '
            f'other {x["capability"] + x["external_calls"] + x["cross_repo"]:.0f} s, between the steps {x["end"] - x["begin"] - steps:.0f} s')
    for i, x in enumerate(log.passes, 1):
        a, b = x['from'] - log.t0, None if x['to'] is None else x['to'] - log.t0
        busy = sum(max(0, min(w['end'], rest + QUIET if b is None else b) - max(w['begin'], a)) for w in work)
        say(f'RESULT {label}, pass {i} of the watcher: from {a:.0f} s to {show(b) if b is not None else "the end"}, {x["paths"]} paths, in this time {busy:.0f} s of work, {x["read"]} files read, {x["linked"]} linked, '
            + (f'ENDED WITH: {x["error"]}' if x['error'] else 'ended without an error' if x['to'] else 'still running') + (' (after everything was complete)' if i > passes else ''))
    if log.single:
        longest = max(log.single, key=lambda x: x[1])
        say(f'RESULT {label}, files taken in one by one, outside these passes: {len(log.single)}, {dict(collections.Counter(x[2] for x in log.single))}, until {max(x[0] for x in log.single):.0f} s, {sum(x[1] for x in log.single):.0f} s in total, longest {longest[1]:.1f} s for {longest[3]}')
    checked = [(j.get('ts', 0) - log.t0, j) for j in map(json.loads, log.raw) if 'semantic enrichment' in j.get('msg', '') and j.get('elapsed')]
    say(f'RESULT {label}, scans of the whole project began after:', ', '.join(f'{x - log.t0:.1f} s' for x in log.scans) or 'none', '| type checkers and the like after the switch:',
        '; '.join(f'{j.get("provider") or j["msg"]} {j.get("language") or ""} until {x:.0f} s, {j["elapsed"] if isinstance(j["elapsed"], str) else round(j["elapsed"], 1)} s' for x, j in checked[:12]) or 'none')
    read = sum(x['read'] for x in log.passes) + log.outside
    lost = [i for i, x in enumerate(log.passes, 1) if x['error'] and not x['read'] and not x['linked']]
    say(f'RESULT {label}, all passes: {read} files read for about {todo} to read = {read / max(1, todo):.2f} times; linked in steps of '
        + ', '.join(f'{f} files in {e:.0f} s' for _, f, e in log.links if f >= 50) + f'; passes that ended with an error and in whose time nothing was read or linked: {lost or "none"}; the new commit was '
        + (f'noted after {log.noted[0] - log.t0:.0f} s' if log.noted else 'not noted'))
    say(f'RESULT {label}, at the end{"" if rested else " (the daemon did not rest)"}: {len(now.files)} files, {sum(now.kinds.values())} nodes, {len(now.calls)} calls linked inside the project, names not right: {wrong or "none"}')
    if agent:
        say(f'RESULT {label}, saves in the second repository before the switch: {agent.text([x for x in agent.saves if x[0] < start])}')
        say(f'RESULT {label}, saves in the second repository after the switch: {agent.text([x for x in agent.saves if x[0] >= start])}' + (f'; not ok: {dict(agent.bad)}' if agent.bad else ''))
        for k, v in agent.first.items():
            say('   for example', k, v)
    for k, v in log.notes.most_common(12):
        say(f'  warnings: {v} x {log.first[k]}')
    with open(out, 'a') as f:
        f.write(json.dumps({'version': label, 'done': r['done'], 'almost': r['almost'], 'watched': end - log.t0, 'found': r['found'], 'rest': rest if rested else None, 'work': len(work), 'worked': sum(x['end'] - x['begin'] for x in work),
                            'passes': len(log.passes), 'errors': sum(bool(x['error']) for x in log.passes), 'ratio': read / max(1, todo), 'lost': lost, 'index': took,
                            'waits': max((x[1] for x in agent.saves if x[0] >= start), default=0) if agent else None, 'refused': sum(x[2] for x in agent.saves) if agent else None}) + '\n')
    pickle.dump((now, names, wrong, changed, linked, declared), open(f'{watch}.{label.replace(" ", "-")}', 'wb'))
    pack = '\n'.join(log.raw).encode()
    packed = base64.b64encode(gzip.compress(pack)).decode()
    say(f'PACKED {label} {len(pack)} {len(packed)}')
    for k in range(0, min(len(packed), 1_500_000), 8000):
        say('GZ ' + packed[k:k + 8000])
    say('PACKED end')
    if MINI:
        if not log.passes or not work or not log.noted:
            say(f'RESULT NOTE self-test of {label}: not seen in the log: ' + ', '.join(k for k, v in {'passes': log.passes, 'work': work, 'commit': log.noted}.items() if not v))
        if r['done'] is None or wrong or BUSY and not agent.saves:
            say(f'RESULT BAD self-test of {label}: {r}, passes {log.passes}, names not right {wrong}')
            os._exit(1)
    shutil.rmtree(d.root)


def compare(label, now, fresh, changed, wrong, linked=None):
    """The store after the switch against a new index of the same state."""
    other = [f for f in fresh.files & now.files if sorted(fresh.symbols.get(f, [])) != sorted(now.symbols.get(f, []))]
    say(f'RESULT {label}, after the switch against the new index: {len(now.files)} files, missing {len(fresh.files - now.files)}, too many {len(now.files - fresh.files)}; names wrong only after the switch: {wrong or "none"}')
    for title, some in (('missing files', fresh.files - now.files), ('files too many', now.files - fresh.files)):
        if some:
            say(f'   {title}:', *sorted(some)[:5])
    less, more = collections.Counter(), collections.Counter()
    for f in other:
        a, b = collections.Counter(fresh.symbols.get(f, [])), collections.Counter(now.symbols.get(f, []))
        less.update(x[0] for x in (a - b).elements())
        more.update(x[0] for x in (b - a).elements())
    say(f'RESULT {label}, files with other symbols than in the new index: {len(other)}; only in the new index {dict(less.most_common(6))}, only after the switch {dict(more.most_common(6))}')
    for f in sorted(other)[:3]:
        a, b = set(fresh.symbols.get(f, [])), set(now.symbols.get(f, []))
        say('   for example', f, '| only in the new index:', sorted(a - b, key=str)[:3], '| only after the switch:', sorted(b - a, key=str)[:3])

    # The links of the calls inside the project, call by call. Which side is right, this comparison does not know.
    say(f'RESULT {label}, calls with a link inside the project: {len(now.sites)} after the switch, {len(fresh.sites)} in the new index; pairs of caller and target {len(now.calls)} and {len(fresh.calls)}, missing {len(fresh.calls - now.calls)}, additional {len(now.calls - fresh.calls)}')
    touched = {f'{PREFIX}/{p}' for p in changed}
    for title, some, side in (('linked only after the switch', [k for k in now.sites if k not in fresh.sites], now), ('linked only in the new index', [k for k in fresh.sites if k not in now.sites], fresh),
                              ('linked to another place', [k for k in now.sites if k in fresh.sites and set(now.sites[k]) != set(fresh.sites[k])], now)):
        say(f'RESULT {label}, {title}: {len(some)}, {sum(k[0].split("::")[0] in touched for k in some)} of them in files that the switch changed; found by {dict(collections.Counter(next(iter(side.sites[k].values())) for k in some).most_common(5))}; '
            + (f'same caller and target already before the switch {sum(any((k[0], b) in linked for b in side.sites[k]) for k in some)}; ' if linked is not None else '') +
            f'most frequent names {dict(collections.Counter(k[2] for k in some).most_common(8))}')
        for k in sorted(some, key=lambda x: hashlib.sha1(str(x).encode()).hexdigest())[:4]:
            say(f'   for example {k[0]} line {k[1]}: after the switch {[*now.sites.get(k, {})]}, new index {[*fresh.sites.get(k, {})]}')


def check(root, binary, label, template, out, watch):
    """After all runs: a new index of the new state, and what the store of the run had against it."""
    row = [x for x in map(json.loads, open(out)) if x['version'] == label]
    left = float(os.environ['END_AT']) - time.time()
    if not row or not MINI and left < 1.3 * row[-1]['index'] + 240:
        say(f'RESULT {label}: no new index of the new state,', f'only {left:.0f} s are left' if row else 'there is no run to compare it with')
        return
    now, names, wrong, changed, linked, declared = pickle.load(open(f'{watch}.{label.replace(" ", "-")}', 'rb'))
    d = Daemon(root / 'fresh', binary, label)
    repo = d.copy(template, TARGET)
    took = d.index([repo, d.second()] if BUSY else [repo])  # the same repositories as in the run
    s = Session(d, repo, 'ask')
    unable = [x for x, there in names.items() if s.finds(x) is not there]
    s.close()
    d.stop()
    fresh = everything()(d.store)
    shutil.rmtree(d.root)
    say(f'RESULT {label}, new index of the new state: ready after {took:.0f} s, {len(fresh.files)} files, {sum(fresh.kinds.values())} nodes; the switch had {sum(k != "D" and f"{PREFIX}/{p}" in fresh.files for p, k in changed.items())} files to read; '
        f'names it does not answer right either: {unable or "none"}')
    wrong = [x for x in wrong if x not in unable]
    compare(label, now, fresh, changed, wrong, linked)
    with open(f'{out}.fresh', 'a') as f:
        f.write(json.dumps({'version': label, 'missing': len(fresh.files - now.files), 'extra': len(now.files - fresh.files), 'names': wrong}) + '\n')
    facts = P(f'{watch}.facts')
    if JUDGE and facts.exists():
        import judge
        new_index, *_ = judge.judge(label, judge.read(facts), now, fresh, changed, linked, declared, f'{watch}.judged', {'project': os.environ['RUN'], 'way': 'tiny project' if MINI else TARGET, 'version': label})
        if MINI and len(new_index.right) < 50:
            say(f'RESULT BAD self-test of {label}: almost no link is right by the compiler')
            os._exit(1)
    elif JUDGE:
        say(f'RESULT NOTE {label}: there is no answer of the compiler, so nothing says which links are right')
        if MINI:
            os._exit(1)
    if MINI and (fresh.files != now.files or unable):
        say(f'RESULT BAD self-test of {label}: other files than in a new index, or names that it does not know')
        os._exit(1)


def total(out):
    rows = {x['version']: x for x in map(json.loads, open(out))}
    a, b = rows.get('v0.64.14'), rows.get('new version')
    say('RESULT both:', json.dumps(rows))
    if a and b:
        p, q = a['done'] or a['almost'], b['done'] or b['almost']
        if p and q:
            say(f'RATIO time until complete, new version / v0.64.14: {q:.0f} / {p:.0f} s = {q / p:.3f}; passes that found work: {b["work"]} / {a["work"]}; time of work in them: {b["worked"]:.0f} / {a["worked"]:.0f} s = {b["worked"] / max(1, a["worked"]):.3f}')
        else:
            say(f'RATIO time until complete: v0.64.14 {show(p)} (watched for {a["watched"]:.0f} s), new version {show(q)} (watched for {b["watched"]:.0f} s)')
        say(f'RATIO first index, new version / v0.64.14: {b["index"]:.0f} / {a["index"]:.0f} s = {b["index"] / a["index"]:.3f}')


def rule(out):
    """The points of the rule for the new version, as far as this one machine shows them. The time counts as the mean of two machines."""
    rows = {x['version']: x for x in map(json.loads, open(out))}
    fresh = {x['version']: x for x in map(json.loads, open(f'{out}.fresh'))} if P(f'{out}.fresh').exists() else {}
    a, b, f = rows.get('v0.64.14'), rows.get('new version'), fresh.get('new version')
    if not a or not b:
        say(f'RESULT BAD part {os.environ.get("PART")}: only {sorted(rows)} ran to the end')
        return
    title = 'RESULT self-test with the tiny project, rule' if MINI else 'RESULT rule'
    p, q = a['done'] or a['almost'], b['done'] or b['almost']
    same = f and not (f['missing'] or f['extra'] or f['names'])
    say(f'{title}, point 1, complete by itself: {"passed" if q and same is not False else "NOT PASSED"}: complete after {show(q)}, watched for {b["watched"]:.0f} s; '
        + (f'against a new index {f["missing"]} files missing, {f["extra"]} too many, names not right {f["names"] or "none"}' if f else 'no new index to compare the files with'))
    say(f'{title}, point 2, no lost work: {"passed" if not b["lost"] and b["ratio"] <= 1.5 else "NOT PASSED"}: passes that ended with an error and without any work {b["lost"] or "none"}; files read {b["ratio"]:.2f} times (at most 1.5); passes that ended with an error {b["errors"]} (v0.64.14 {a["errors"]})')
    if p and q:
        say(f'{title}, point 3, time until complete: this machine {q / p:.3f} times v0.64.14 ({q:.0f} / {p:.0f} s); the geometric mean of the two machines may be at most 1.10; passes that found work {b["work"]} (v0.64.14 {a["work"]})')
    else:
        say(f'{title}, point 3, time until complete: {"passed" if q else "NOT PASSED"}: new version {show(q)}, v0.64.14 {show(p)} (watched for {a["watched"]:.0f} s)')


if __name__ == '__main__':
    step, root, binary, label, template, results, watch = sys.argv[1], P(sys.argv[2]), sys.argv[3], sys.argv[4], P(sys.argv[5]), sys.argv[6], P(sys.argv[7])
    if step == 'run':
        run(root, binary, label, template, results, watch)
    elif step == 'check':
        check(root, binary, label, template, results, watch)
    elif step == 'total':
        total(results)
    elif step == 'rule':
        rule(results)
    else:
        new, gone = pick(template)
        say(f'RESULT names to choose from: {len(new)} of the new state, {len(gone)} deleted ones, such as', *new[:4], *gone[:4])
PY
cat > $W/Truth.java <<'END'
import com.sun.source.tree.*;
import com.sun.source.util.*;
import java.io.*;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.util.*;
import java.util.stream.*;
import javax.lang.model.element.*;
import javax.lang.model.type.TypeKind;
import javax.tools.*;

/** Writes where every call in the Java sources of a folder goes, as the Java compiler sees it. */
public class Truth {
  static Path root;
  static Trees trees;
  static SourcePositions positions;
  static final Map<Element, String> places = new HashMap<>();
  static int errors, calls;

  static String place(Element e) {
    String known = places.get(e);
    if (known != null) return known;
    String at = "ext";
    TreePath p = trees.getPath(e);
    if (p != null) {
      CompilationUnitTree unit = p.getCompilationUnit();
      long start = positions.getStartPosition(unit, p.getLeaf());
      at = start < 0 ? "?" : file(unit) + ":" + unit.getLineMap().getLineNumber(start);
    } else {
      // Something that the compiler adds to a class of the project, such as values() of an enum, has no place of its own.
      for (Element c = e.getEnclosingElement(); c != null; c = c.getEnclosingElement()) {
        if (trees.getPath(c) != null) { at = "?"; break; }
      }
    }
    places.put(e, at);
    return at;
  }

  static String file(CompilationUnitTree unit) {
    return root.relativize(Paths.get(unit.getSourceFile().toUri())).toString();
  }

  static boolean unclear(Element e) {
    return e == null || e.asType() == null || e.asType().getKind() == TypeKind.ERROR;
  }

  static void write(PrintWriter out, CompilationUnitTree unit, Tree call, Tree named, String name, Set<String> to) {
    LineMap lines = unit.getLineMap();
    long first = positions.getStartPosition(unit, call), last = positions.getEndPosition(unit, named);
    if (first < 0 || last < 0) return;
    calls++;
    out.println("{\"f\":\"" + file(unit) + "\",\"l\":" + lines.getLineNumber(first) + ",\"n\":" + lines.getLineNumber(last) + ",\"m\":\"" + name
        + "\",\"d\":[" + to.stream().map(x -> "\"" + x + "\"").collect(Collectors.joining(",")) + "]}");
  }

  public static void main(String[] a) throws Exception {
    root = Paths.get(a[0]).toRealPath();
    JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
    StandardJavaFileManager files = compiler.getStandardFileManager(null, null, StandardCharsets.UTF_8);
    List<File> sources;
    try (Stream<Path> s = Files.walk(root)) {
      sources = s.filter(p -> p.toString().endsWith(".java") && !p.endsWith("module-info.java") && !p.toString().matches(".*/java[0-9]+/.*")).map(Path::toFile).sorted().collect(Collectors.toList());
    }
    DiagnosticListener<JavaFileObject> note = d -> { if (d.getKind() == Diagnostic.Kind.ERROR) errors++; };
    JavacTask task = (JavacTask) compiler.getTask(new PrintWriter(Writer.nullWriter()), files, note,
        List.of("-proc:none", "-nowarn", "-XDshould-stop.ifError=ATTR", "-XDshould-stop.ifNoError=ATTR", "-Xmaxerrs", "100000", "-classpath", a[2].isEmpty() ? root.toString() : a[2]), null, files.getJavaFileObjectsFromFiles(sources));
    Iterable<? extends CompilationUnitTree> units = task.parse();
    task.analyze();
    trees = Trees.instance(task);
    positions = trees.getSourcePositions();
    try (PrintWriter out = new PrintWriter(Files.newBufferedWriter(Paths.get(a[1])))) {
      for (CompilationUnitTree unit : units) {
        new TreePathScanner<Void, Void>() {
          @Override public Void visitMethodInvocation(MethodInvocationTree n, Void v) {
            ExpressionTree s = n.getMethodSelect();
            Element e = trees.getElement(new TreePath(getCurrentPath(), s));
            String name = s instanceof MemberSelectTree ? ((MemberSelectTree) s).getIdentifier().toString() : s.toString();
            Set<String> to = new TreeSet<>();
            if (unclear(e)) {
              to.add("?");
            } else {
              to.add(place(e));
              if (e.getKind() == ElementKind.CONSTRUCTOR) {  // this(...) or super(...)
                name = e.getEnclosingElement().getSimpleName().toString();
                to.add(place(e.getEnclosingElement()));
              }
            }
            write(out, unit, n, s, name, to);
            return super.visitMethodInvocation(n, v);
          }

          @Override public Void visitNewClass(NewClassTree n, Void v) {
            Tree id = n.getIdentifier();
            while (id instanceof ParameterizedTypeTree || id instanceof AnnotatedTypeTree) {
              id = id instanceof ParameterizedTypeTree ? ((ParameterizedTypeTree) id).getType() : ((AnnotatedTypeTree) id).getUnderlyingType();
            }
            Element type = trees.getElement(new TreePath(getCurrentPath(), id)), made = trees.getElement(getCurrentPath());
            String name = id instanceof MemberSelectTree ? ((MemberSelectTree) id).getIdentifier().toString() : id.toString();
            Set<String> to = new TreeSet<>();
            to.add(unclear(type) ? "?" : place(type));
            if (!unclear(type) && !unclear(made) && type.equals(made.getEnclosingElement())) to.add(place(made));
            write(out, unit, n, id, name, to);
            return super.visitNewClass(n, v);
          }
        }.scan(unit, null);
      }
    }
    System.out.println(sources.size() + " Java files, " + calls + " calls, " + errors + " errors of the compiler");
  }
}
END
cat > $W/truth.js <<'END'
// Writes where every call in the TypeScript sources of a folder goes, as the TypeScript compiler sees it.
const ts = require('typescript'), fs = require('fs'), path = require('path');
const root = fs.realpathSync(process.argv[2]), files = [], declared = [];
(function walk(dir) {
  for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
    if (e.isDirectory()) { if (!['node_modules', '.git', 'dist', 'out'].includes(e.name)) walk(path.join(dir, e.name)); }
    else if (/\.[cm]?tsx?$/.test(e.name)) (/\.d\.[cm]?ts$/.test(e.name) ? declared : files).push(path.join(dir, e.name));
  }
})(root);
const program = ts.createProgram(files.concat(declared), {
  typeRoots: [path.join(root, 'node_modules/@types')],
  noEmit: true, jsx: ts.JsxEmit.Preserve, target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext, moduleResolution: ts.ModuleResolutionKind.Bundler,
  esModuleInterop: true, skipLibCheck: true, resolveJsonModule: true, lib: ['lib.es2023.d.ts', 'lib.dom.d.ts', 'lib.dom.iterable.d.ts'],
  ...(fs.existsSync(path.join(root, 'src/vs')) ? { baseUrl: path.join(root, 'src'), paths: { 'vs/*': ['./vs/*'] }, experimentalDecorators: true, allowImportingTsExtensions: true } : {}),
});
const checker = program.getTypeChecker(), out = fs.createWriteStream(process.argv[3]);
const line = (sf, pos) => sf.getLineAndCharacterOfPosition(pos).line + 1;
function place(d) {
  if (d.pos < 0) return '?';
  const sf = d.getSourceFile(), rel = path.relative(root, sf.fileName);
  if (rel.startsWith('..') || rel.includes('node_modules')) return 'ext';
  return `${rel}:${line(sf, (d.name && d.name.getStart ? d.name : d).getStart(sf))}`;
}
let calls = 0, inside = 0, open = 0;
for (const file of files) {
  const sf = program.getSourceFile(file);
  if (!sf) continue;
  (function visit(n) {
    if (ts.isCallExpression(n) || ts.isNewExpression(n)) {
      const e = ts.skipParentheses ? ts.skipParentheses(n.expression) : n.expression;
      const name = ts.isPropertyAccessExpression(e) ? e.name : ts.isIdentifier(e) ? e : undefined;
      if (name) {
        const to = new Set();
        const signature = checker.getResolvedSignature(n);
        if (signature && signature.declaration) to.add(place(signature.declaration));
        let symbol = checker.getSymbolAtLocation(name);
        if (symbol && symbol.flags & ts.SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol);
        for (const d of (symbol && symbol.declarations) || []) to.add(place(d));
        // An import whose module is unknown has no declaration outside the import itself.
        const list = [...to].filter((x) => x !== undefined);
        out.write(JSON.stringify({ f: path.relative(root, sf.fileName), l: line(sf, n.getStart(sf)), n: line(sf, name.getStart(sf)), m: name.text, d: list.length ? list : ['?'] }) + '\n');
        calls++;
        if (!list.length || list.includes('?')) open++;
        else if (list.some((x) => x !== 'ext')) inside++;
      }
    }
    ts.forEachChild(n, visit);
  })(sf);
}
out.end(() => console.log(`${files.length} TypeScript files and ${declared.length} with declarations only, ${calls} calls, ${inside} of them to a place in the project, ${open} not resolved`));
END
cat > $W/jars.txt <<'END'
org/assertj/assertj-core/3.26.3/assertj-core-3.26.3.jar
org/junit/jupiter/junit-jupiter-api/5.11.3/junit-jupiter-api-5.11.3.jar
org/junit/jupiter/junit-jupiter-params/5.11.3/junit-jupiter-params-5.11.3.jar
org/junit/jupiter/junit-jupiter-engine/5.11.3/junit-jupiter-engine-5.11.3.jar
org/junit/platform/junit-platform-commons/1.11.3/junit-platform-commons-1.11.3.jar
org/junit/platform/junit-platform-engine/1.11.3/junit-platform-engine-1.11.3.jar
org/junit/platform/junit-platform-launcher/1.11.3/junit-platform-launcher-1.11.3.jar
org/junit/platform/junit-platform-testkit/1.11.3/junit-platform-testkit-1.11.3.jar
org/junit/platform/junit-platform-suite-api/1.11.3/junit-platform-suite-api-1.11.3.jar
org/opentest4j/opentest4j/1.3.0/opentest4j-1.3.0.jar
org/apiguardian/apiguardian-api/1.1.2/apiguardian-api-1.1.2.jar
junit/junit/4.13.2/junit-4.13.2.jar
org/testng/testng/7.10.2/testng-7.10.2.jar
org/hamcrest/hamcrest/2.2/hamcrest-2.2.jar
org/awaitility/awaitility/4.2.2/awaitility-4.2.2.jar
org/mockito/mockito-core/5.14.2/mockito-core-5.14.2.jar
org/mockito/mockito-junit-jupiter/5.14.2/mockito-junit-jupiter-5.14.2.jar
io/mockk/mockk-jvm/1.13.4/mockk-jvm-1.13.4.jar
jakarta/servlet/jakarta.servlet-api/6.0.0/jakarta.servlet-api-6.0.0.jar
jakarta/servlet/jsp/jakarta.servlet.jsp-api/3.1.0/jakarta.servlet.jsp-api-3.1.0.jar
jakarta/servlet/jsp/jstl/jakarta.servlet.jsp.jstl-api/3.0.0/jakarta.servlet.jsp.jstl-api-3.0.0.jar
jakarta/el/jakarta.el-api/5.0.0/jakarta.el-api-5.0.0.jar
jakarta/annotation/jakarta.annotation-api/2.1.1/jakarta.annotation-api-2.1.1.jar
jakarta/inject/jakarta.inject-api/2.0.1/jakarta.inject-api-2.0.1.jar
jakarta/enterprise/concurrent/jakarta.enterprise.concurrent-api/2.0.0/jakarta.enterprise.concurrent-api-2.0.0.jar
jakarta/ejb/jakarta.ejb-api/4.0.1/jakarta.ejb-api-4.0.1.jar
jakarta/jms/jakarta.jms-api/3.1.0/jakarta.jms-api-3.1.0.jar
jakarta/mail/jakarta.mail-api/2.1.0/jakarta.mail-api-2.1.0.jar
jakarta/persistence/jakarta.persistence-api/3.1.0/jakarta.persistence-api-3.1.0.jar
jakarta/transaction/jakarta.transaction-api/2.0.1/jakarta.transaction-api-2.0.1.jar
jakarta/resource/jakarta.resource-api/2.0.0/jakarta.resource-api-2.0.0.jar
jakarta/validation/jakarta.validation-api/3.0.2/jakarta.validation-api-3.0.2.jar
jakarta/websocket/jakarta.websocket-api/2.1.0/jakarta.websocket-api-2.1.0.jar
jakarta/websocket/jakarta.websocket-client-api/2.1.0/jakarta.websocket-client-api-2.1.0.jar
jakarta/xml/bind/jakarta.xml.bind-api/3.0.1/jakarta.xml.bind-api-3.0.1.jar
jakarta/xml/ws/jakarta.xml.ws-api/3.0.1/jakarta.xml.ws-api-3.0.1.jar
jakarta/faces/jakarta.faces-api/3.0.0/jakarta.faces-api-3.0.0.jar
jakarta/interceptor/jakarta.interceptor-api/2.0.1/jakarta.interceptor-api-2.0.1.jar
jakarta/ws/rs/jakarta.ws.rs-api/3.1.0/jakarta.ws.rs-api-3.1.0.jar
org/aspectj/aspectjweaver/1.9.22.1/aspectjweaver-1.9.22.1.jar
org/aspectj/aspectjrt/1.9.22.1/aspectjrt-1.9.22.1.jar
aopalliance/aopalliance/1.0/aopalliance-1.0.jar
org/reactivestreams/reactive-streams/1.0.4/reactive-streams-1.0.4.jar
io/projectreactor/reactor-core/3.7.0/reactor-core-3.7.0.jar
io/projectreactor/reactor-test/3.7.0/reactor-test-3.7.0.jar
io/projectreactor/netty/reactor-netty-core/1.2.0/reactor-netty-core-1.2.0.jar
io/projectreactor/netty/reactor-netty-http/1.2.0/reactor-netty-http-1.2.0.jar
io/projectreactor/tools/blockhound/1.0.8.RELEASE/blockhound-1.0.8.RELEASE.jar
io/reactivex/rxjava3/rxjava/3.1.9/rxjava-3.1.9.jar
io/smallrye/reactive/mutiny/1.10.0/mutiny-1.10.0.jar
io/netty/netty-common/4.1.115.Final/netty-common-4.1.115.Final.jar
io/netty/netty-buffer/4.1.115.Final/netty-buffer-4.1.115.Final.jar
io/netty/netty-transport/4.1.115.Final/netty-transport-4.1.115.Final.jar
io/netty/netty-handler/4.1.115.Final/netty-handler-4.1.115.Final.jar
io/netty/netty-codec/4.1.115.Final/netty-codec-4.1.115.Final.jar
io/netty/netty-codec-http/4.1.115.Final/netty-codec-http-4.1.115.Final.jar
io/netty/netty5-buffer/5.0.0.Alpha5/netty5-buffer-5.0.0.Alpha5.jar
io/micrometer/micrometer-observation/1.14.1/micrometer-observation-1.14.1.jar
io/micrometer/micrometer-observation-test/1.14.1/micrometer-observation-test-1.14.1.jar
io/micrometer/micrometer-commons/1.14.1/micrometer-commons-1.14.1.jar
io/micrometer/context-propagation/1.1.1/context-propagation-1.1.1.jar
com/fasterxml/jackson/core/jackson-databind/2.18.1/jackson-databind-2.18.1.jar
com/fasterxml/jackson/core/jackson-core/2.18.1/jackson-core-2.18.1.jar
com/fasterxml/jackson/core/jackson-annotations/2.18.1/jackson-annotations-2.18.1.jar
com/fasterxml/jackson/dataformat/jackson-dataformat-xml/2.18.1/jackson-dataformat-xml-2.18.1.jar
com/fasterxml/jackson/dataformat/jackson-dataformat-cbor/2.18.1/jackson-dataformat-cbor-2.18.1.jar
com/fasterxml/jackson/dataformat/jackson-dataformat-smile/2.18.1/jackson-dataformat-smile-2.18.1.jar
com/fasterxml/jackson/dataformat/jackson-dataformat-yaml/2.18.1/jackson-dataformat-yaml-2.18.1.jar
com/google/code/gson/gson/2.11.0/gson-2.11.0.jar
com/google/protobuf/protobuf-java/4.28.3/protobuf-java-4.28.3.jar
com/google/protobuf/protobuf-java-util/4.28.3/protobuf-java-util-4.28.3.jar
com/google/code/findbugs/jsr305/3.0.2/jsr305-3.0.2.jar
com/jayway/jsonpath/json-path/2.9.0/json-path-2.9.0.jar
com/rometools/rome/1.19.0/rome-1.19.0.jar
com/squareup/okhttp3/okhttp/3.14.9/okhttp-3.14.9.jar
com/squareup/okhttp3/mockwebserver/3.14.9/mockwebserver-3.14.9.jar
com/sun/mail/jakarta.mail/2.0.1/jakarta.mail-2.0.1.jar
com/thoughtworks/xstream/xstream/1.4.20/xstream-1.4.20.jar
com/thoughtworks/qdox/qdox/2.1.0/qdox-2.1.0.jar
com/github/ben-manes/caffeine/caffeine/3.1.8/caffeine-3.1.8.jar
com/h2database/h2/2.3.232/h2-2.3.232.jar
com/zaxxer/HikariCP/5.1.0/HikariCP-5.1.0.jar
commons-io/commons-io/2.15.0/commons-io-2.15.0.jar
commons-logging/commons-logging/1.3.4/commons-logging-1.3.4.jar
org/apache/commons/commons-pool2/2.9.0/commons-pool2-2.9.0.jar
org/apache/groovy/groovy/4.0.24/groovy-4.0.24.jar
org/apache/groovy/groovy-jsr223/4.0.24/groovy-jsr223-4.0.24.jar
org/apache/groovy/groovy-xml/4.0.24/groovy-xml-4.0.24.jar
org/apache/groovy/groovy-templates/4.0.24/groovy-templates-4.0.24.jar
org/apache/httpcomponents/client5/httpclient5/5.4.1/httpclient5-5.4.1.jar
org/apache/httpcomponents/core5/httpcore5/5.3.1/httpcore5-5.3.1.jar
org/apache/httpcomponents/core5/httpcore5-reactive/5.3.1/httpcore5-reactive-5.3.1.jar
org/apache/httpcomponents/httpclient/4.5.14/httpclient-4.5.14.jar
org/apache/httpcomponents/httpcore/4.4.16/httpcore-4.4.16.jar
org/apache/logging/log4j/log4j-api/2.21.1/log4j-api-2.21.1.jar
org/apache/derby/derby/10.16.1.1/derby-10.16.1.1.jar
org/apache/activemq/activemq-client/5.17.6/activemq-client-5.17.6.jar
org/apache/tomcat/embed/tomcat-embed-core/10.1.28/tomcat-embed-core-10.1.28.jar
org/apache/tomcat/embed/tomcat-embed-websocket/10.1.28/tomcat-embed-websocket-10.1.28.jar
org/apache/tomcat/tomcat-util/10.1.28/tomcat-util-10.1.28.jar
org/dom4j/dom4j/2.1.4/dom4j-2.1.4.jar
org/ehcache/ehcache/3.10.8/ehcache-3.10.8.jar
org/eclipse/jetty/jetty-server/12.0.15/jetty-server-12.0.15.jar
org/eclipse/jetty/jetty-client/12.0.15/jetty-client-12.0.15.jar
org/eclipse/jetty/jetty-http/12.0.15/jetty-http-12.0.15.jar
org/eclipse/jetty/jetty-io/12.0.15/jetty-io-12.0.15.jar
org/eclipse/jetty/jetty-util/12.0.15/jetty-util-12.0.15.jar
org/eclipse/persistence/org.eclipse.persistence.jpa/3.0.4/org.eclipse.persistence.jpa-3.0.4.jar
org/freemarker/freemarker/2.3.33/freemarker-2.3.33.jar
org/hibernate/hibernate-core-jakarta/5.6.15.Final/hibernate-core-jakarta-5.6.15.Final.jar
org/hibernate/hibernate-validator/7.0.5.Final/hibernate-validator-7.0.5.Final.jar
org/htmlunit/htmlunit/4.6.0/htmlunit-4.6.0.jar
org/htmlunit/htmlunit-core-js/4.6.0/htmlunit-core-js-4.6.0.jar
org/seleniumhq/selenium/htmlunit3-driver/4.26.0/htmlunit3-driver-4.26.0.jar
org/seleniumhq/selenium/selenium-api/4.26.0/selenium-api-4.26.0.jar
org/hsqldb/hsqldb/2.7.4/hsqldb-2.7.4.jar
org/jetbrains/kotlin/kotlin-stdlib/1.9.25/kotlin-stdlib-1.9.25.jar
org/jetbrains/kotlin/kotlin-reflect/1.9.25/kotlin-reflect-1.9.25.jar
org/jetbrains/kotlinx/kotlinx-coroutines-core-jvm/1.8.1/kotlinx-coroutines-core-jvm-1.8.1.jar
org/jetbrains/kotlinx/kotlinx-coroutines-reactor/1.8.1/kotlinx-coroutines-reactor-1.8.1.jar
org/jetbrains/kotlinx/kotlinx-serialization-core-jvm/1.6.3/kotlinx-serialization-core-jvm-1.6.3.jar
org/jetbrains/kotlinx/kotlinx-serialization-json-jvm/1.6.3/kotlinx-serialization-json-jvm-1.6.3.jar
org/mozilla/rhino/1.7.15/rhino-1.7.15.jar
org/ogce/xpp3/1.1.6/xpp3-1.1.6.jar
org/quartz-scheduler/quartz/2.3.2/quartz-2.3.2.jar
org/skyscreamer/jsonassert/1.5.3/jsonassert-1.5.3.jar
org/webjars/webjars-locator-lite/1.0.0/webjars-locator-lite-1.0.0.jar
org/xmlunit/xmlunit-assertj/2.10.0/xmlunit-assertj-2.10.0.jar
org/xmlunit/xmlunit-core/2.10.0/xmlunit-core-2.10.0.jar
org/xmlunit/xmlunit-matchers/2.10.0/xmlunit-matchers-2.10.0.jar
org/yaml/snakeyaml/2.3/snakeyaml-2.3.jar
org/codehaus/woodstox/stax2-api/4.2.2/stax2-api-4.2.2.jar
org/slf4j/slf4j-api/2.0.16/slf4j-api-2.0.16.jar
org/objenesis/objenesis/3.4/objenesis-3.4.jar
org/ow2/asm/asm/9.7.1/asm-9.7.1.jar
org/glassfish/tyrus/tyrus-container-servlet/2.1.3/tyrus-container-servlet-2.1.3.jar
javax/cache/cache-api/1.1.1/cache-api-1.1.1.jar
javax/money/money-api/1.1/money-api-1.1.jar
io/r2dbc/r2dbc-spi/1.0.0.RELEASE/r2dbc-spi-1.0.0.RELEASE.jar
io/r2dbc/r2dbc-spi-test/1.0.0.RELEASE/r2dbc-spi-test-1.0.0.RELEASE.jar
io/r2dbc/r2dbc-h2/1.0.0.RELEASE/r2dbc-h2-1.0.0.RELEASE.jar
io/rsocket/rsocket-core/1.1.3/rsocket-core-1.1.3.jar
io/rsocket/rsocket-transport-netty/1.1.3/rsocket-transport-netty-1.1.3.jar
io/undertow/undertow-core/2.3.18.Final/undertow-core-2.3.18.Final.jar
io/undertow/undertow-servlet/2.3.18.Final/undertow-servlet-2.3.18.Final.jar
org/openjdk/jmh/jmh-core/1.37/jmh-core-1.37.jar
org/jspecify/jspecify/1.0.0/jspecify-1.0.0.jar
joda-time/joda-time/2.12.7/joda-time-2.12.7.jar
org/jibx/jibx-run/1.3.3/jibx-run-1.3.3.jar
org/apache/poi/poi-ooxml/5.2.5/poi-ooxml-5.2.5.jar
org/apache/poi/poi/5.2.5/poi-5.2.5.jar
com/github/librepdf/openpdf/1.3.43/openpdf-1.3.43.jar
com/oracle/database/jdbc/ojdbc8/19.8.0.0/ojdbc8-19.8.0.0.jar
org/crac/crac/1.4.0/crac-1.4.0.jar
END
cat > $W/judge.py <<'PY'
"""Are the links of the calls right? The language's own compiler says where every call goes."""
import base64, collections, gzip, hashlib, json, pathlib, re
import switch as S

P, say, PREFIX, Counter = pathlib.Path, S.say, S.PREFIX, collections.Counter
mixed = lambda some: sorted(some, key=lambda x: hashlib.sha1(str(x).encode()).hexdigest())


def last(symbol):
    return re.sub(r'_L[0-9]+$', '', re.split('[.:]', symbol)[-1])


class Links(S.Snapshot):
    """The stored calls inside the project by their place in the source, and the lines of every symbol."""

    def __init__(self, store, live=False):
        super().__init__(store, live=live)
        db = S.connect(store, 'ro' if live else 'rw')
        self.at, self.named, self.declared = {}, collections.defaultdict(list), Counter()
        for i, f, a, b, kind in db.execute("SELECT id, file_path, start_line, end_line, kind FROM nodes WHERE view_gen = 0 AND repo_prefix = ? AND kind != 'file'", (PREFIX,)):
            if kind in ('param', 'closure', 'local', 'import'):
                continue
            self.at[i] = f, a or 0, b or 0
            self.named[f, last(i)].append((a or 0, b or 0))
            self.declared[last(i)] += kind in ('method', 'function')
        self.by, self.how = collections.defaultdict(set), {}
        inside = (f'{PREFIX}/', f'{PREFIX}0')
        for a, b, line, origin, confidence in db.execute("SELECT from_id, to_id, line, origin, confidence FROM edges WHERE kind IN ('calls', 'instantiates') AND view_gen = 0 AND from_id >= ? AND from_id < ? AND to_id >= ? AND to_id < ?", inside * 2):
            self.by[a.split('::')[0], line, last(b)].add((a, b))
            self.how[a, b, line] = f'{origin or "no mark"} {confidence or 0:g}'
        db.close()


def read(facts):
    truth = collections.defaultdict(set)
    for line in open(facts):
        r = json.loads(line)
        truth[r['f'], r['l'], r['n'], r['m']].update(r['d'])
    return truth


class Verdict:
    """Every call that the compiler knows, next to the links of a store. `symbols` is the new index: a call only counts as missing if its target is a symbol there.

    A link of a call that the compiler cannot resolve, because a library is missing here, is neither right nor wrong. Those are only counted (`unclear`)."""

    def __init__(self, truth, links, symbols):
        self.links, self.right, self.wrong, self.unclear, self.inside, self.said, seen = links, set(), {}, set(), set(), {}, set()
        for row, to in truth.items():
            f, l, n, m = row
            f = f'{PREFIX}/{f}'
            seen |= {(f, l, m), (f, n, m)}
            have = links.by.get((f, l, m), set()) | links.by.get((f, n, m), set())
            places = [(f'{PREFIX}/{x.rsplit(":", 1)[0]}', int(x.rsplit(':', 1)[1])) for x in to if x not in ('ext', '?')]
            fits = {(a, b) for a, b in have if any(links.at.get(b, ('', 0, 0))[0] == g and links.at[b][1] <= k <= links.at[b][2] for g, k in places)}
            if any(x <= k <= y for g, k in places for x, y in symbols.named.get((g, m), ())):
                self.inside.add(row)
                if fits:
                    self.right.add(row)
            for a, b in have:
                word = 'right' if (a, b) in fits else 'not known' if '?' in to else 'wrong'
                for k in ((f, l, m, b), (f, n, m, b)):
                    if self.said.get(k) != 'right':
                        self.said[k] = word
            for a, b in have - fits:
                if '?' in to:
                    self.unclear.add((row, b))
                else:
                    self.wrong[row, b] = a, 'other' if places else 'outside'
        self.blind = sum(len(v) for k, v in links.by.items() if k not in seen)

    def numbers(self):
        kinds = Counter(x[1] for x in self.wrong.values())
        return {'right': len(self.right), 'missing': len(self.inside) - len(self.right), 'wrong': len(self.wrong), 'outside': kinds['outside'], 'other': kinds['other'], 'unclear': len(self.unclear)}

    def text(self):
        x = self.numbers()
        return (f'{x["right"]} of {len(self.inside)} calls inside the project linked right, {x["missing"]} without the right link; wrong links {x["wrong"]} '
                f'({x["outside"]} for calls that leave the project, {x["other"]} to another place in it); not judged: links of calls that the compiler cannot resolve {x["unclear"]}, links at places where it sees no call {self.blind}')

    def word(self, site):
        """What the compiler says about the link of a call; the best one counts if there are several."""
        a, line, name = site
        words = {self.said.get((a.split('::')[0], line, name, b), 'no call there') for b in self.links.sites[site]}
        return next(x for x in ('right', 'not known', 'wrong', 'no call there') if x in words)

    def mark(self, row, a, b):
        return self.links.how.get((a, b, row[1])) or self.links.how.get((a, b, row[2]))


def pack(title, rows):
    """All rows, compressed, so that a later question needs no second run."""
    raw = '\n'.join(json.dumps(r, separators=(',', ':')) for r in rows).encode()
    text = base64.b64encode(gzip.compress(raw)).decode()
    say(f'PACKED {title}: {len(rows)} rows {len(raw)} {len(text)}')
    for k in range(0, min(len(text), 4_000_000), 8000):
        say('GZ ' + text[k:k + 8000])
    say('PACKED end')


def groups(title, F, A):
    """The three groups of calls that differ from the new index (see switch.compare), and what the compiler says about their links."""
    index, now = F.links, A.links
    gone, extra = [k for k in index.sites if k not in now.sites], [k for k in now.sites if k not in index.sites]
    moved = [k for k in now.sites if k in index.sites and set(now.sites[k]) != set(index.sites[k])]
    for group, some, v in (('linked only in the new index', gone, F), ('linked only after the switch', extra, A)):
        marks = collections.defaultdict(Counter)
        for k in some:
            marks[next(iter(v.links.sites[k].values())) or 'no mark'][v.word(k)] += 1
        say(f'RESULT {title}, {group}, {len(some)} calls, by the compiler that link is: {dict(sum(marks.values(), Counter()).most_common())}; by its mark: '
            + (' | '.join(f'{m} {dict(c.most_common())}' for m, c in sorted(marks.items(), key=lambda x: -sum(x[1].values()))) or 'none'))
    say(f'RESULT {title}, linked to another place, {len(moved)} calls, by the compiler the link of the new index -> the one after the switch is: {dict(Counter(F.word(k) + " -> " + A.word(k) for k in moved).most_common())}')


def judge(title, truth, after, fresh, changed, linked, declared, out, about):
    """The store after the switch and the new index against the compiler. linked: the pairs of caller and target before the switch, declared: how often a name was declared then."""
    F, A = Verdict(truth, fresh, fresh), Verdict(truth, after, fresh)
    say(f'RESULT {title}, new index: {F.text()}')
    say(f'RESULT {title}, after the switch: {A.text()}')
    groups(title, F, A)
    came, went = mixed(set(A.wrong) - set(F.wrong)), set(F.wrong) - set(A.wrong)
    lost, won = mixed(F.right - A.right), A.right - F.right
    kind = lambda some: dict(Counter(A.wrong[x][1] for x in some))
    say(f'RESULT {title}, through the switch: right links lost {len(lost)}, won {len(won)}; wrong links that came {len(came)} {kind(came)}, that went {len(went)}; links of calls that the compiler cannot resolve: came {len(A.unclear - F.unclear)}, went {len(F.unclear - A.unclear)}')
    of = lambda b: (after.at.get(b, ('',))[0] + '/').split('/', 1)[1].rstrip('/')
    if came:
        say(f'RESULT {title}, the wrong links that came: found by {dict(Counter(A.mark(row, A.wrong[row, b][0], b) for row, b in came).most_common(6))}; same caller and target already before the switch {sum((A.wrong[x][0], x[1]) in linked for x in came)}; '
            f'the name has one declaration now {sum(after.declared[x[0][3]] == 1 for x in came)}, had one before {sum(declared[x[0][3]] == 1 for x in came)}, none before {sum(declared[x[0][3]] == 0 for x in came)}; '
            f'caller in a changed file {sum(x[0][0] in changed for x in came)}, target in a changed file {sum(of(x[1]) in changed for x in came)}, target in the folder of the caller {sum(P(of(x[1])).parent == P(x[0][0]).parent for x in came)}; '
            f'most frequent names {dict(Counter(x[0][3] for x in came).most_common(12))}')
        for row, b in came[:10]:
            say(f'   for example {row[0]}:{row[1]} {row[3]} -> {b} [{A.mark(row, A.wrong[row, b][0], b)}], the compiler: {sorted(truth[row])}')
    if lost:
        elsewhere = {x[0] for x in A.wrong}
        found = lambda row: next((fresh.how.get((a, b, l)) for l in row[1:3] for a, b in fresh.by.get((f'{PREFIX}/{row[0]}', l, row[3]), ())), None)
        say(f'RESULT {title}, the right links that are lost: now {dict(Counter("another link" if row in elsewhere else "no link" for row in lost))}; found in the new index by {dict(Counter(map(found, lost)).most_common(6))}; '
            f'caller in a changed file {sum(row[0] in changed for row in lost)}; most frequent names {dict(Counter(row[3] for row in lost).most_common(12))}')
        for row in lost[:8]:
            say(f'   for example {row[0]}:{row[1]} {row[3]}, the compiler: {sorted(truth[row])}')
    line = lambda v, what, row, b: [what, *row, v.wrong[row, b][0], b, v.mark(row, v.wrong[row, b][0], b), v.wrong[row, b][1], sorted(truth[row])]
    pack(f'{title}, links that differ from the new index', [line(A, 'came', *x) for x in came] + [line(F, 'went', *x) for x in went] + [['lost', *row, sorted(truth[row])] for row in lost] + [['won', *row, sorted(truth[row])] for row in won])
    with open(out, 'a') as f:
        f.write(json.dumps({**about, **A.numbers(), 'lost': len(lost), 'came': len(came), 'index': F.numbers()}) + '\n')
    return F, A, came, lost


def verdict(out):
    """The rule: after the switch more wrong links or more right links missing than in v0.64.14, by more than 10 % and at least 10 calls."""
    rows = {(x['project'], x['way'], x['version']): x for x in map(json.loads, open(out))}
    for project, way in dict.fromkeys(k[:2] for k in rows):
        a, b = rows.get((project, way, 'v0.64.14')), rows.get((project, way, 'new version'))
        if not a or not b:
            say(f'RESULT rule, {project}, {way}: one version is missing')
            continue
        more = lambda k: b[k] > 1.1 * a[k] and b[k] - a[k] >= 10
        back = [name for name, k in (('more wrong links', 'wrong'), ('more right links missing', 'missing')) if more(k)]
        say(f'RESULT rule, {project}, {way}: after the switch, v0.64.14 -> new version: wrong links {a["wrong"]} -> {b["wrong"]} (calls that leave the project {a["outside"]} -> {b["outside"]}, to another place in it {a["other"]} -> {b["other"]}), '
            f'right links missing {a["missing"]} -> {b["missing"]}, right {a["right"]} -> {b["right"]}, links not judged {a["unclear"]} -> {b["unclear"]}: {"STEP BACK: " + " and ".join(back) if back else "no step back"} | '
            f'new index: wrong {a["index"]["wrong"]} -> {b["index"]["wrong"]}, missing {a["index"]["missing"]} -> {b["index"]["missing"]} | through the switch: wrong ones that came {a["came"]} -> {b["came"]}, right ones lost {a["lost"]} -> {b["lost"]}' + (' (LARGER)' if more('came') or more('lost') else ''))


if __name__ == '__main__':
    import sys
    verdict(sys.argv[1])
PY
git config --global user.name t; git config --global user.email t@example.invalid; git config --global gc.auto 0; git config --global maintenance.auto false; git config --global init.defaultBranch main
label() { [ "$1" = $old ] && echo $old || echo 'new version'; }
setup() {
  PROJECT=$1
  if [ "$1" = spring ]; then
    export BUSY=1 TYPESCRIPT=0 TARGET=same
    from=v5.3.39 to=v6.2.0 url=https://github.com/spring-projects/spring-framework
  else
    export BUSY=0 TYPESCRIPT=1 TARGET=new
    [ "$PART" -ge 3 ] && export TARGET=same
    from=1.96.0 to=1.93.0 url=https://github.com/microsoft/vscode
  fi
}
# The branch "same": the files of "new" with the ignore rules of "old".
same_rules() (
  export GIT_INDEX_FILE=$W/index.$PROJECT
  git read-tree new &&
    git ls-files | { grep -E '(^|/)\.gitignore$' || true; } | git update-index --force-remove --stdin &&
    git ls-tree -r old | { grep -E '(	|/)\.gitignore$' || true; } | git update-index --index-info &&
    tree=$(git write-tree) && commit=$(git commit-tree "$tree" -p new -m 'the new files, the old ignore rules') && git branch same "$commit"
)
# Where the calls of the new state go by the language's own compiler (1: the project, 2: the file for the answer). Its copy of the project
# is not the one that gets indexed. Java gets the libraries that the tests use most; calls into other libraries stay unresolved.
compiler() {
  local name; name=$(basename "$1"); local f=$W/files-$name
  mkdir -p "$f" && (cd "$1" && export GIT_INDEX_FILE=$W/index-files.$name && git read-tree $TARGET && git checkout-index -a -f --prefix="$f/") || return 1
  if [ "$TYPESCRIPT" = 1 ]; then
    [ -d $W/ts ] || npm install --silent --no-audit --no-fund --ignore-scripts --prefix $W/ts typescript@5.8 @types/node@20 @types/mocha@10 @types/sinon@10 || return 1
    [ -e "$f/node_modules" ] || ln -s $W/ts/node_modules "$f/node_modules"
    NODE_PATH=$W/ts/node_modules timeout 1200 node --max-old-space-size=12000 --stack-size=4000 $W/truth.js "$f" "$2"
  else
    [ -d $W/jars ] || (mkdir -p $W/jars && cd $W/jars && xargs -P 8 -I '{}' curl -sfLO --retry 2 --max-time 120 'https://repo1.maven.org/maven2/{}' < $W/jars.txt; echo "$(find . -name '*.jar' | wc -l) of $(wc -l < $W/jars.txt) libraries for the compiler")
    timeout 1200 java -Xmx10g -Xss256m $W/Truth.java "$f" "$2" "$(find $W/jars -name '*.jar' | paste -sd: -)"
  fi | sed "s/^/RESULT $name, the compiler: /"
  [ -s "$2" ]
}
# The tiny project: 60 classes in both states, all with other text in the new one, 40 only in the old state, 45 only in the new one.
tiny() {
  local mini=$W/mini-$PROJECT step v
  mkdir -p "$mini" && git init -q "$mini"
  python3 - "$mini" "$TYPESCRIPT" <<'PY'
import pathlib, subprocess, sys
root, typescript = pathlib.Path(sys.argv[1]), sys.argv[2] == '1'
folder = root / ('src/vs/demo' if typescript else 'app/src/main/java/demo')
def put(state, own, number):
    subprocess.run(['rm', '-rf', str(folder)], check=True)
    folder.mkdir(parents=True)
    names = [f'KeptClassNumber{i}' for i in range(60)] + [f'{own}{chr(65 + i // 26)}{chr(65 + i % 26)}' for i in range(number)]
    for i, n in enumerate(names):
        other, more = names[(i + 1) % len(names)], state == 'new'
        if typescript:
            text = f"import {{ {other} }} from './{other}';\n\nexport class {n} {{\n" + ('\tprivate more = 1;\n\n' if more else '') + f'\tsize(n: number): number {{\n\t\treturn n > {i} ? n : new {other}().size(n + 1);\n\t}}\n\n\ttext(): string {{\n\t\treturn "{state} {i}";\n\t}}\n}}\n'
        else:
            text = f'package demo;\n\npublic class {n} {{\n' + ('    private int more = 1;\n\n' if more else '') + f'    public int size(int n) {{\n        return n > {i} ? n : new {other}().size(n + 1);\n    }}\n\n    public String text() {{\n        return "{state} {i}";\n    }}\n}}\n'
        (folder / (n + ('.ts' if typescript else '.java'))).write_text(text)
    (root / '.gitignore').write_text('*.log\n' + ('*.tmp\n' if state == 'new' else ''))
    for command in (['add', '-A'], ['commit', '-q', '-m', state], ['branch', state]):
        subprocess.run(['git', *command], cwd=root, check=True)
put('old', 'OldWidgetClass', 40)
put('new', 'NewWidgetClass', 45)
PY
  (cd "$mini" && same_rules) || { echo "RESULT BAD the tiny project"; exit 1; }
  for step in run check; do
    if [ $step = check ] && [ "${JUDGE:-}" = 1 ]; then compiler "$mini" "$W/tiny-$PROJECT-watch.facts" || { echo "RESULT BAD self-test of the compiler"; exit 1; }; fi
    for v in $versions; do
      echo "######## $(label "$v"): tiny project, $step ($(date -u +%T))"
      mkdir -p "$W/tiny-$PROJECT-$v"
      MINI=1 python3 $W/switch.py $step "$W/tiny-$PROJECT-$v" "$W/gortex-$v" "$(label "$v")" "$mini" "$W/tiny-$PROJECT.jsonl" "$W/tiny-$PROJECT-watch" || { echo "RESULT BAD self-test of $v: $step"; exit 1; }
    done
  done
  python3 $W/switch.py total . . . . "$W/tiny-$PROJECT.jsonl" .
  MINI=1 python3 $W/switch.py rule . . . . "$W/tiny-$PROJECT.jsonl" . || { echo "RESULT BAD self-test of the rule"; exit 1; }
  if [ "${JUDGE:-}" = 1 ]; then python3 $W/judge.py "$W/tiny-$PROJECT-watch.judged" || { echo "RESULT BAD self-test of the judgement"; exit 1; }; fi
}
prepare() {
  big=$W/big-$PROJECT
  mkdir -p "$big" && git init -q "$big" && cd "$big" || exit 1
  git fetch -q --no-tags --depth 1 $url refs/tags/$from:refs/tags/$from refs/tags/$to:refs/tags/$to || { echo "RESULT BAD the project could not be fetched"; exit 1; }
  git branch old "$from^{commit}" && git branch new "$to^{commit}" && git checkout -q old && same_rules || { echo "RESULT BAD the branches"; exit 1; }
  echo "$PROJECT, $from to $to, branch $TARGET: $(git diff --no-renames --name-only old $TARGET | wc -l) files differ, ignore rules that differ: $(git diff --no-renames --name-only old $TARGET | grep -c '\.gitignore$')"
  python3 $W/switch.py names . . . "$big" . .
}
if [ -n "${TRIAL:-}" ]; then
  for p in vscode spring; do setup $p; tiny; prepare; done
  echo "RESULT the trial has reached its end"
  exit 0
fi
setup "$RUN"
tiny
prepare
bad=0
for v in $versions; do
  echo "######## $(label "$v"): $PROJECT ($(date -u +%T))"
  mkdir -p "$W/run-$v"
  python3 $W/switch.py run "$W/run-$v" "$W/gortex-$v" "$(label "$v")" "$big" $W/results.jsonl $W/watch || { echo "RESULT BAD run of $v"; bad=1; }
  df -h $W | tail -1
done
python3 $W/switch.py total . . . . $W/results.jsonl .
# The comparison with a new index: the new version first, because the time may not be enough for both.
[ "$PROJECT" = vscode ] && [ "$PART" -ge 3 ] && { python3 $W/switch.py rule . . . . $W/results.jsonl .; echo "RESULT part $PART is done"; exit $bad; }
if [ "${JUDGE:-}" = 1 ]; then compiler "$big" $W/watch.facts || echo "RESULT NOTE no answer of the compiler"; echo "$(date -u +%T)"; fi
for v in $new $old; do
  echo "######## $(label "$v"): a new index of the new state ($(date -u +%T))"
  mkdir -p "$W/run-$v"
  python3 $W/switch.py check "$W/run-$v" "$W/gortex-$v" "$(label "$v")" "$big" $W/results.jsonl $W/watch || { echo "RESULT BAD new index of $v"; bad=1; }
done
echo "########"
python3 $W/switch.py rule . . . . $W/results.jsonl .
[ -f $W/watch.judged ] && python3 $W/judge.py $W/watch.judged
echo "RESULT part $PART is done"
exit $bad
