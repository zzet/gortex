#!/bin/bash
# #3314 (Go): only the first name of `x, err := NewFoo()` takes the constructed type, and a parameter or receiver hides an import of its name.
# Does it lose right links, and which wrong ones go away? Real projects, real daemon, default settings, the same for both versions.
#   A: 7dfc76ee2 (without the change; the parent of this commit)    B: the same with the pull request merged    C: A once more, to see what differs from run to run
# State: the new index.
# What is right is decided by the Go type checker (go/types) for the name on that line. What it cannot answer is counted apart.
# This second run judges nothing new: it lists every place where the new indexes of A and B differ, with the type checker's answer, to read the ones by hand that the first run only counted.
# Not valid: "RESULT BAD", or no line "RESULT part <n> is done".
set -uo pipefail
old=$(git rev-parse HEAD^) W=/mnt/go3314
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/go3314
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
export GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE) GOCACHE=$(go env GOCACHE) END_AT=$(($(date +%s) + 80 * 60))
git config --global user.name t; git config --global user.email t@example.invalid; git config --global gc.auto 0; git config --global maintenance.auto false; git config --global init.defaultBranch main
git config --global advice.detachedHead false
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
cat > $W/links.py <<'PY'
import collections, json, os, pathlib, pickle, re, shutil, subprocess, sys, time
from concurrent.futures import ThreadPoolExecutor
import switch as S

P, say, git, PREFIX, Counter = pathlib.Path, S.say, S.git, S.PREFIX, collections.Counter
S.QUIET, LIMIT = 10, 1500
OLD, NEW = 'v0.64.14', 'new version'
INDEX, SWITCHED, AGAIN = STATES = 'new index', 'after the switch', 'after a restart'
# Counted on December 24 with the commits whose links were accepted: (right links missing, wrong links), and the right links of v0.64.14 that are gone although
# the project has only one function or method of that name.
KNOWN = {'jsoup': {SWITCHED: (6055, 3169), AGAIN: (4537, 2709), 'only one': 24}, 'gson': {SWITCHED: (2792, 2663), AGAIN: (2325, 2503), 'only one': 13},
         'caddy': {SWITCHED: (334, 967), AGAIN: (138, 972), 'only one': 33}, 'apollo-client': {SWITCHED: (1279, 1447), AGAIN: (1270, 1446), 'only one': 18},
         'prometheus': {SWITCHED: (2939, 4343), AGAIN: (2491, 4355), 'only one': 0}}


def last(symbol):
    return re.sub(r'_L[0-9]+$', '', re.split('[.:]', symbol)[-1])


class Links:
    """The stored calls of the project by their place in the source, and the lines of every symbol."""

    def __init__(self, store):
        db = S.connect(store, 'ro')
        self.at, self.kind, self.named, self.declared, self.files = {}, {}, collections.defaultdict(list), Counter(), 0
        for i, f, a, b, kind in db.execute("SELECT id, file_path, start_line, end_line, kind FROM nodes WHERE view_gen = 0 AND repo_prefix = ? AND kind NOT IN ('param', 'closure', 'local', 'import')", (PREFIX,)):
            if kind == 'file':
                self.files += 1
                continue
            self.at[i], self.kind[i] = (f, a or 0, b or 0), kind
            self.named[f, last(i)].append((a or 0, b or 0, i))
            self.declared[last(i)] += kind in ('function', 'method')
        self.by, self.how, self.open = collections.defaultdict(set), {}, collections.defaultdict(set)
        for a, b, line, origin, confidence in db.execute("SELECT from_id, to_id, line, origin, confidence FROM edges WHERE kind IN ('calls', 'instantiates') AND view_gen = 0 AND from_id >= ? AND from_id < ?", (f'{PREFIX}/', f'{PREFIX}0')):
            if b.startswith(f'{PREFIX}/'):
                self.by[a.split('::')[0], line, last(b)].add((a, b))
                self.how[a, b, line] = f'{origin or "no mark"} {confidence or 0:g}'
            else:
                self.open[a.split('::')[0], line].add(b)
        self.linked = {b for a, b, _ in self.how if a != b}
        db.close()


class Verdict:
    """Every call that the compiler knows, next to the links of a store. `symbols` is the new index: a call only counts as missing if its target is a symbol there."""

    def __init__(self, truth, links, symbols):
        self.links, self.right, self.wrong, self.inside = links, {}, {}, {}
        for row, to in truth.items():
            f, l, n, m = row
            f = f'{PREFIX}/{f}'
            have = links.by.get((f, l, m), set()) | links.by.get((f, n, m), set())
            places = [(f'{PREFIX}/{x.rsplit(":", 1)[0]}', int(x.rsplit(':', 1)[1])) for x in to if x not in ('ext', '?')]
            fits = {(a, b) for a, b in have if any(links.at.get(b, ('', 0, 0))[0] == g and links.at[b][1] <= k <= links.at[b][2] for g, k in places)}
            meant = [(y - x, i) for g, k in places for x, y, i in symbols.named.get((g, m), ()) if x <= k <= y]
            if meant:
                self.inside[row] = min(meant)[1]
                if fits:
                    self.right[row] = min(fits)
            if '?' not in to:
                for a, b in have - fits:
                    self.wrong[row, b] = a
        self.missing = len(self.inside) - len(self.right)

    def mark(self, row, a, b):
        return self.links.how.get((a, b, row[1])) or self.links.how.get((a, b, row[2]))


def read(facts):
    truth = collections.defaultdict(set)
    for line in open(facts):
        r = json.loads(line)
        truth[r['f'], r['l'], r['n'], r['m']].update(r['d'])
    return truth


def used(truth, symbols):
    """The functions and methods of the project that something else in it calls, by the compiler: {symbol: number of calls}."""
    out = Counter()
    for (f, l, n, m), to in truth.items():
        for x in to:
            if x in ('ext', '?'):
                continue
            g, k = f'{PREFIX}/{x.rsplit(":", 1)[0]}', int(x.rsplit(':', 1)[1])
            hits = [(b - a, i, a, b) for a, b, i in symbols.named.get((g, m), ()) if a <= k <= b and symbols.kind[i] in ('function', 'method')]
            if hits:
                _, i, a, b = min(hits)
                if not (g == f'{PREFIX}/{f}' and a <= l <= b):  # a call of itself is no use
                    out[i] += 1
    return out


def deletable(d, repo, title, wanted, links):
    """Which of the used functions and methods would safe_delete_symbol delete without a warning? Only asked for those without a linked call."""
    bare = [i for i in wanted if i in links.at and i not in links.linked]

    def ask(i):
        p = subprocess.run([d.binary, 'call', 'safe_delete_symbol', '--quiet', '--repo', str(repo), '--json', json.dumps({'id': i, 'dry_run': True})], cwd=repo, env=d.env, capture_output=True, text=True, timeout=300)
        try:
            return json.loads(p.stdout)
        except ValueError:
            return {'status': 'no answer', 'text': (p.stdout + ' ' + p.stderr).strip()[:200]}

    with ThreadPoolExecutor(3) as pool:
        answers = dict(zip(bare, pool.map(ask, bare)))
    gone = [i for i, x in answers.items() if x.get('status') == 'preview' and not x.get('reference_count') and not x.get('references')]
    other = [(i, x) for i, x in answers.items() if x.get('status') not in ('preview', 'rejected_has_references')]
    say(f'RESULT {title}: {len(wanted)} functions and methods are called by something else, {len(bare)} of them have no linked call; answers of a dry run {dict(Counter(str(x.get("status")) for x in answers.values()))}; '
        f'would be deleted without a warning: {len(gone)} {dict(Counter(links.kind[i] for i in gone))}')
    if other:
        say(f'RESULT BAD {title}: {len(other)} answers that are neither a refusal nor a preview, such as {other[0][0]}: {str(other[0][1])[:250]}')
        sys.exit(1)
    return sorted(gone, key=lambda i: (-wanted[i], i))


def settle(d, log, commit):
    """Waits until the daemon rests and the last pass has ended (and has noted the commit)."""
    start = time.time()
    while time.time() - start < LIMIT:
        rested = d.ready(LIMIT - (time.time() - start))
        log.read()
        if rested and (commit is None or log.finished(commit)):
            return time.time() - start - S.QUIET
    d.fail(f'not finished in time; passes {log.passes[-3:]}, commit {log.noted}')


def analyses(log):
    ran = [j for j in map(json.loads, log.raw) if j.get('msg') == 'semantic enrichment result']
    return dict(Counter(str(j.get('provider')) for j in ran)) or 'none'


def parts(log):
    """How many files each large resolver pass after the switch took. With two or more, the switch was worked off in parts, and more calls lose
    their link, in v0.64.14 as well. Which way it goes depends on the moment, so only runs of the same kind can be compared."""
    return [j['input_files'] for j in map(json.loads, log.raw) if j.get('phase') == 'resolve_outgoing' and 'incremental phase starting' in j.get('msg', '') and (j.get('input_files') or 0) >= 50]


def kinds(project, notes):
    """Were the switches of both versions worked off in the same way, in one go or in parts?"""
    x = {r['version']: r['parts'] for r in map(json.loads, open(notes)) if r['project'] == project and r['state'] == SWITCHED}
    same = len(x) == 2 and len({len(v) > 1 for v in x.values()}) == 1
    say(f'RESULT {project}, large passes after the switch: {x}: ' + ('both ' + ('in parts' if len(x[NEW]) > 1 else 'in one go') if same else 'NOT THE SAME KIND'))
    sys.exit(0 if same else 3)


def run(project, version, binary, template, root, facts, notes):
    truth = read(facts)

    def note(state, d, repo, seconds, passes=()):
        links = Links(d.store)
        wanted = used(truth, fresh or links)
        name = f'{notes}.links.{project}.{version.replace(" ", "-")}.{STATES.index(state)}'
        with open(name, 'wb') as f:
            pickle.dump(links, f)
        gone = deletable(d, repo, f'{project}, {version}, {state}', wanted, links)
        with open(notes, 'a') as f:
            f.write(json.dumps({'project': project, 'version': version, 'state': state, 'links': name, 'deletable': gone, 'seconds': seconds, 'parts': list(passes)}) + '\n')
        return links

    fresh = None
    d = S.Daemon(root / 'fresh', binary, version)
    repo = d.copy(template, 'new')
    log = S.Log(d.log)
    took = d.index([repo])
    log.read()
    fresh = note(INDEX, d, repo, took)
    say(f'RESULT {project}, {version}: new index of the new release ready after {took:.0f} s, {fresh.files} files; type analysis {analyses(log)}')
    d.stop()
    shutil.rmtree(d.root)

    d = S.Daemon(root / 'run', binary, version)
    repo = d.copy(template, 'old')
    took = d.index([repo])
    log = S.Log(d.log)
    git(repo, 'checkout', '-q', 'same')
    log.t0 = time.time()
    done = settle(d, log, git(template, 'rev-parse', 'same').strip())
    say(f'RESULT {project}, {version}: old release ready after {took:.0f} s; at rest {done:.0f} s after the switch; passes {[(x["paths"], x["error"]) for x in log.passes]}; type analysis after the switch {analyses(log)}; '
        f'memory at most {d.rss} MB; warnings {dict(log.notes.most_common(5))}')
    note(SWITCHED, d, repo, done, parts(log))
    d.stop()
    log = S.Log(d.log)
    d = S.Daemon(root / 'run', binary, version)
    done = settle(d, log, None)
    say(f'RESULT {project}, {version}: at rest {done:.0f} s after the restart; type analysis {analyses(log)}; warnings {dict(log.notes.most_common(5))}')
    note(AGAIN, d, repo, done)
    d.stop()
    shutil.rmtree(d.root)


def lost(project, state, A, B, symbols, files, package):
    """The right links that v0.64.14 has and the new version has not, by kind. Returns how many go to a name that the project has only once."""
    rows, groups = sorted((A.right.keys() & B.inside.keys()) - B.right.keys()), collections.defaultdict(list)
    for row in rows:
        f, l, n, m = row
        target = B.inside[row]
        if package and symbols.kind[target] == 'function' and symbols.at[target][0].count('/') == 1 and re.search(rf'\b{package}\s*\.\s*{m}\b', (files / f).read_text(errors='replace').split('\n')[n - 1]):
            groups['(a) a function of the root package, whose import ends in a major version'].append(row)
        elif symbols.kind[target] not in ('function', 'method'):
            groups['(d) a class, called by new'].append(row)
        else:
            groups['(b) the only function or method of that name' if symbols.declared[m] == 1 else '(c) one of several functions or methods of that name'].append(row)
    for g, some in sorted(groups.items()):
        say(f'RESULT {project}, {state}, right links that only v0.64.14 has, {g}: {len(some)}; v0.64.14 found them by {dict(Counter(A.mark(r, *A.right[r]) for r in some).most_common(4))}; most frequent names {dict(Counter(r[3] for r in some).most_common(8))}')
        for f, l, n, m in some[:: max(1, len(some) // 4)][:4]:
            say(f'   for example {f}:{l} {m} -> {B.inside[f, l, n, m]}; now {sorted(x for k in {l, n} for x in B.links.open.get((f"{PREFIX}/{f}", k), ()) if last(x) == m)[:2]} | {(files / f).read_text(errors="replace").split(chr(10))[n - 1].strip()[:110]}')
    return sum(len(some) for g, some in groups.items() if g[:3] in ('(a)', '(b)'))


def compare(project, facts, files, notes):
    truth, rows = read(facts), {}
    for x in map(json.loads, open(notes)):
        if x['project'] == project:
            rows[x['state'], x['version']] = {**x, 'links': pickle.load(open(x['links'], 'rb'))}
    if len(rows) != 2 * len(STATES):
        say(f'RESULT BAD {project}: only {sorted(rows)} were measured')
        sys.exit(1)
    package = None
    if (files / 'go.mod').exists():
        module = re.search(r'^module\s+(\S+)', (files / 'go.mod').read_text(), re.M).group(1)
        hit = re.search(r'(?:^|/)(?:go-)?([A-Za-z0-9_]+)[^/]*/v[0-9]+$', module)
        package = hit and hit.group(1)
    known, bad = KNOWN[project], []
    divided = {v: len(rows[SWITCHED, v]['parts']) > 1 for v in (OLD, NEW)}
    if divided[OLD] != divided[NEW]:
        say(f'RESULT NOTE {project}: only one of the two switches was worked off in parts, also in the last try; the two are compared all the same')
    if divided[NEW]:  # the values of December 24 come from switches in one go
        say(f'RESULT NOTE {project}: the switch was worked off in parts, so the values of December 24 are no limit here')
        known = {}

    def limit(state, what, a, b, share, few, against):
        ok = not (b > (1 + share) * a and b - a >= few)
        if not ok:
            bad.append(f'{state}: {what} {a} -> {b}')
        return f'{what} {a} -> {b} ({against}, at most {share:.0%} or {few - 1} more): {"ok" if ok else "TOO MANY"}'

    for state in STATES:
        a, b = rows[state, OLD], rows[state, NEW]
        A, B = Verdict(truth, a['links'], rows[INDEX, OLD]['links']), Verdict(truth, b['links'], rows[INDEX, NEW]['links'])
        if min(len(A.right), len(B.right)) < 1000:
            say(f'RESULT BAD {project}, {state}: almost no right links, {len(A.right)} and {len(B.right)}; was the store read as it should be?')
            sys.exit(1)
        say(f'RESULT {project}, {state}, v0.64.14 -> new version: right links {len(A.right)} -> {len(B.right)}, right ones missing {A.missing} -> {B.missing}, wrong links {len(A.wrong)} -> {len(B.wrong)}; '
            f'used but deleted without a warning {len(a["deletable"])} -> {len(b["deletable"])}; seconds {a["seconds"]:.0f} -> {b["seconds"]:.0f}')
        share, more = lambda V: f'{V.missing} of {len(V.inside)} ({V.missing / len(V.inside):.1%})', B.missing - A.missing
        say(f'RESULT pair, {project}, {state} (the analysis of types {"has not run since the switch" if state == SWITCHED else "has run"}): right links missing: v0.64.14 {share(A)}, new version {share(B)}'
            + (', KNOWN, MORE THAN v0.64.14' if more > 0 and state != INDEX else f', {more} more than v0.64.14' if more > 0 else '') + f'; wrong links: v0.64.14 {len(A.wrong)}, new version {len(B.wrong)}')
        once = lost(project, state, A, B, rows[INDEX, NEW]['links'], files, package)
        only = [i for i in b['deletable'] if i not in a['deletable']]
        if only:
            say(f'   only the new version would delete {len(only)} without a warning, for example {only[:5]}')
        lines = [limit(state, 'wrong links', len(A.wrong), len(B.wrong), .1, 10, 'against v0.64.14'), limit(state, 'used but deleted without a warning', len(a['deletable']), len(b['deletable']), .1, 5, 'against v0.64.14')]
        if state == INDEX:
            lines.append(limit(state, 'right links missing', A.missing, B.missing, .1, 10, 'against v0.64.14'))
        elif state in known:
            lines += [limit(state, 'right links missing', known[state][0], B.missing, .03, 10, 'against December 24'), limit(state, 'wrong links', known[state][1], len(B.wrong), .03, 10, 'against December 24')]
        if state == SWITCHED and 'only one' in known:
            lines.append(limit(state, 'right links gone although the name exists only once', known['only one'], once, .03, 10, 'against December 24'))
        say(f'RESULT rule, {project}, {state}: ' + '; '.join(lines))
    say(f'RESULT NOT PASSED {project}: ' + '; '.join(bad) if bad else f'RESULT PASSED {project}')


if __name__ == '__main__':
    if sys.argv[1] == 'kinds':
        kinds(sys.argv[2], sys.argv[3])
    elif sys.argv[1] == 'compare':
        compare(sys.argv[2], sys.argv[3], P(sys.argv[4]), sys.argv[5])
    else:
        run(sys.argv[2], sys.argv[3], sys.argv[4], P(sys.argv[5]), P(sys.argv[6]), sys.argv[7], sys.argv[8])
PY
cat > $W/truth.go <<'END'
// Command truth writes what every name in the Go packages of a folder means, as the Go type checker sees it.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

// row: file, line of the call, line of the name, name, declaration, whether that is a method of an interface,
// why the receiver could be guessed (second: a later name of a, b := f(); hidden: named like an import) and where the receiver is declared.
type row struct {
	F string `json:"f"`
	L int    `json:"l"`
	N int    `json:"n"`
	M string `json:"m"`
	D string `json:"d"`
	I bool   `json:"i,omitempty"`
	C string `json:"c,omitempty"`
	V string `json:"v,omitempty"`
}

var major = regexp.MustCompile(`^v[0-9]+$`)

func root(x ast.Expr) *ast.Ident {
	for {
		switch e := x.(type) {
		case *ast.Ident:
			return e
		case *ast.SelectorExpr:
			x = e.X
		case *ast.CallExpr:
			x = e.Fun
		case *ast.IndexExpr:
			x = e.X
		case *ast.StarExpr:
			x = e.X
		case *ast.ParenExpr:
			x = e.X
		case *ast.TypeAssertExpr:
			x = e.X
		default:
			return nil
		}
	}
}

func main() {
	dir, err := filepath.EvalSymlinks(os.Args[1])
	if err != nil {
		panic(err)
	}
	pkgs, err := packages.Load(&packages.Config{Dir: dir, Tests: true, Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
		packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports}, "./...")
	if err != nil {
		panic(err)
	}
	f, err := os.Create(os.Args[2])
	if err != nil {
		panic(err)
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	known := map[string]string{}
	inside := func(file string) (string, bool) {
		rel, ok := known[file]
		if !ok {
			rel = ".."
			real := file
			if r, err := filepath.EvalSymlinks(file); err == nil {
				real = r
			}
			if r, err := filepath.Rel(dir, real); file != "" && err == nil {
				rel = filepath.ToSlash(r)
			}
			known[file] = rel
		}
		return rel, rel != ".." && !strings.HasPrefix(rel, "../") && !strings.HasPrefix(rel, "vendor/")
	}
	names, problems, files := 0, 0, map[string]bool{}
	for _, pkg := range pkgs {
		problems += len(pkg.Errors)
		info := pkg.TypesInfo
		if info == nil {
			continue
		}
		place := func(o types.Object) string {
			p := pkg.Fset.Position(o.Pos())
			if rel, ok := inside(p.Filename); ok {
				return fmt.Sprintf("%s:%d", rel, p.Line)
			}
			if o.Pkg() == nil {
				return "ext:"
			}
			return "ext:" + o.Pkg().Path()
		}
		line := func(p token.Pos) int { return pkg.Fset.Position(p).Line }
		for _, file := range pkg.Syntax {
			name, ok := inside(pkg.Fset.Position(file.Package).Filename)
			if !ok || !strings.HasSuffix(name, ".go") {
				continue
			}
			files[name] = true
			imports := map[string]bool{}
			for _, spec := range file.Imports {
				if p, err := strconv.Unquote(spec.Path.Value); err == nil {
					imports[path.Base(p)] = true
					if major.MatchString(path.Base(p)) {
						imports[path.Base(path.Dir(p))] = true
					}
				}
				var o types.Object
				if spec.Name != nil {
					o = info.Defs[spec.Name]
				} else {
					o = info.Implicits[spec]
				}
				if o != nil {
					imports[o.Name()] = true
				}
			}
			for _, decl := range file.Decls {
				second, calls, base := map[string]bool{}, map[*ast.Ident]int{}, map[*ast.Ident]*ast.Ident{}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.AssignStmt:
						if x.Tok == token.DEFINE && len(x.Rhs) == 1 {
							for i, l := range x.Lhs {
								if id, ok := l.(*ast.Ident); ok && i > 0 && id.Name != "_" {
									second[id.Name] = true
								}
							}
						}
					case *ast.CallExpr:
						fun := ast.Unparen(x.Fun)
						switch e := fun.(type) {
						case *ast.IndexExpr:
							fun = e.X
						case *ast.IndexListExpr:
							fun = e.X
						}
						switch e := fun.(type) {
						case *ast.Ident:
							calls[e] = line(x.Pos())
						case *ast.SelectorExpr:
							calls[e.Sel] = line(x.Pos())
						}
					case *ast.SelectorExpr:
						if r := root(x.X); r != nil {
							base[x.Sel] = r
						}
					}
					return true
				})
				ast.Inspect(decl, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					r := row{F: name, N: line(id.Pos()), M: id.Name}
					switch o := info.Uses[id].(type) {
					case nil, *types.PkgName, *types.Builtin, *types.Nil, *types.Label:
						return true
					case *types.Func:
						r.D = place(o.Origin())
						if s, ok := o.Type().(*types.Signature); ok && s.Recv() != nil {
							r.I = types.IsInterface(s.Recv().Type())
						}
					case *types.Var:
						r.D = place(o.Origin())
					default:
						if o.Pkg() == nil {
							return true
						}
						r.D = place(o)
					}
					if r.L = calls[id]; r.L == 0 {
						r.L = r.N
					}
					if b := base[id]; b != nil {
						if v, ok := info.Uses[b].(*types.Var); ok {
							r.V = fmt.Sprintf("%s:%d", b.Name, line(v.Pos()))
							if second[b.Name] {
								r.C = "second"
							}
							if imports[b.Name] {
								r.C += "hidden"
							}
						}
					}
					names++
					_ = enc.Encode(r)
					return true
				})
			}
		}
	}
	if err := w.Flush(); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
	fmt.Printf("%d Go files, %d names (test variants of a package count twice), %d problems of the type checker\n", len(files), names, problems)
}
END
cat > $W/pair.py <<'PY'
import collections, json, os, pathlib, pickle, random, sys, time
import switch as S, links as K

P, say, PREFIX, Counter = pathlib.Path, S.say, S.PREFIX, collections.Counter
FRESH, SAVED, BARE = STATES = 'new index', 'after the saves', 'new index without the analysis of types'
SKIP = ('similar_to', 'semantically_related', 'co_change')  # a new index chooses them anew


class Bare(S.Daemon):
    """A daemon without the analysis of types."""

    def __init__(self, root, binary, name):
        for folder, file in ((root, '.gortex.yaml'), (root / 'home' / 'gortex', 'config.yaml')):
            folder.mkdir(parents=True, exist_ok=True)
            (folder / file).write_text('semantic:\n  enabled: false\n')
        super().__init__(root, binary, name)

    def control(self, kind):
        r = super().control(kind)
        if kind == 'probe' and r:
            r['enriched'] = True
        return r


def rows(facts):
    for line in open(facts):
        yield json.loads(line)


def pick(facts, out):
    """The files to save: up to 20 with the most calls on a receiver that could be guessed, and others spread over the project."""
    rich, all_files = Counter(), set()
    for r in rows(facts):
        if 'testdata/' in r['f']:
            continue
        all_files.add(r['f'])
        rich[r['f']] += bool(r.get('c')) and not r['d'].startswith('ext')
    chosen = [f for f, n in sorted(rich.items(), key=lambda x: (-x[1], x[0])) if n][:20]
    rest = sorted(all_files - set(chosen))
    chosen += random.Random(3314).sample(rest, min(len(rest), 30 - len(chosen)))
    P(out).write_text(json.dumps(chosen))
    say(f'files to save: {len(chosen)}, with guessable receivers {sum(rich[f] > 0 for f in chosen)}, such as {chosen[:4]}')


def keep(store, name):
    db = S.connect(store, 'ro')
    at = {i: (f, a or 0, b or 0) for i, f, a, b in db.execute("SELECT id, file_path, start_line, end_line FROM nodes WHERE view_gen = 0 AND repo_prefix = ? AND kind <> 'file'", (PREFIX,))}
    sites, count = collections.defaultdict(dict), Counter()
    for a, b, kind, line, origin, confidence in db.execute('SELECT from_id, to_id, kind, line, origin, confidence FROM edges WHERE view_gen = 0 AND from_id >= ? AND from_id < ?', (f'{PREFIX}/', f'{PREFIX}0')):
        f = a.split('::')[0]
        if not f.endswith('.go') or kind in SKIP or not b:
            continue
        count[kind] += 1
        if 'unresolved' not in b:
            sites[kind, f[len(PREFIX) + 1:], line, K.last(b)][b] = f'{origin or "no mark"} {confidence or 0:g}'
    db.close()
    with open(name, 'wb') as out:
        pickle.dump((at, dict(sites), count), out)
    say(f'   {len(at)} symbols, {sum(count.values())} links, {count["calls"]} calls')
    if len(at) < 5 or not count['calls']:
        say('RESULT BAD the store was not read as it should be')
        sys.exit(1)


def run(label, binary, template, root, chosen, out, bare):
    root.mkdir(parents=True, exist_ok=True)
    d = (Bare if bare else S.Daemon)(root, binary, label)
    repo = d.copy(template, 'new')
    log = S.Log(d.log)
    took = d.index([repo])
    log.read()
    say(f'{label}: new index after {took:.0f} s; type analysis {K.analyses(log)}; warnings {dict(log.notes.most_common(4))}')
    keep(d.store, f'{out}.{STATES.index(BARE if bare else FRESH)}')
    if False:
        log = S.Log(d.log)
        for f in json.load(open(chosen)):
            with open(repo / f, 'a') as x:
                x.write('\n')
            time.sleep(2)
        if not d.ready(1200):
            d.fail('not at rest after the saves')
        log.read()
        single = Counter(x[3] for x in log.single)
        say(f'{label}: at rest {time.time() - log.t0:.0f} s after the first save; {sum(single.values())} files read one by one, larger passes {[(x["paths"], x["error"]) for x in log.passes]}; type analysis {K.analyses(log)}')
        if not single and not log.passes:
            say(f'RESULT BAD {label}: the log shows no save')
            sys.exit(1)
        keep(d.store, f'{out}.{STATES.index(SAVED)}')
    d.stop()


def compare(project, facts, folder, notes):
    data = {(v, s): pickle.load(open(f'{notes}.{v}.{STATES.index(s)}', 'rb')) for v in 'ABC' for s in STATES[:1]}
    want = set()
    for at, sites, _ in data.values():
        want.update(k[1:] for k in sites)
    truth = {}
    for r in rows(facts):
        for line in {r['l'], r['n']}:
            key = r['f'], line, r['m']
            if key in want:
                t = truth.setdefault(key, {'d': set(), 'i': False, 'c': set(), 'v': set()})
                t['d'].add(r['d'])
                t['i'] = t['i'] or r.get('i', False)
                t['c'].add(r.get('c', ''))
                t['v'].add(r.get('v', ''))
    source = {}

    def text(f, line):
        if f not in source:
            source[f] = (folder / f).read_text(errors='replace').split('\n')
        return source[f][line - 1].strip()[:150] if 0 < line <= len(source[f]) else ''

    def judged(at, targets, t):
        """The declarations that have a link: {place: [targets]}, and the targets that fit none."""
        places = [(x, f'{PREFIX}/{x.rsplit(":", 1)[0]}', int(x.rsplit(':', 1)[1])) for x in t['d'] if not x.startswith('ext:')]
        good, bad = collections.defaultdict(list), set()
        for b in targets:
            g, x, y = at.get(b, ('', 0, 0))
            hits = [p for p, h, k in places if g == h and x <= k <= y]
            for p in hits:
                good[p].append(b)
            if not hits:
                bad.add(b)
        return good, bad

    good_project = True
    for state in STATES[:1]:
        shown = []
        (at_a, a, count_a), (at_b, b, count_b), (_, c, _) = (data[v, state] for v in 'ABC')
        noisy = {k for k in a.keys() | c.keys() if set(a.get(k, ())) != set(c.get(k, ()))}
        n, totals = collections.defaultdict(Counter), Counter()
        lost, gained, gone, new, weaker, outside = [], [], [], [], Counter(), Counter()
        for k in a.keys() | b.keys():
            kind, f, line, name = k
            t, x, y = truth.get(k[1:]), a.get(k, {}), b.get(k, {})
            px, py = {i for i in x if i.startswith(f'{PREFIX}/')}, {i for i in y if i.startswith(f'{PREFIX}/')}
            if kind == 'calls' and t:
                for who, at, targets in (('A', at_a, px), ('B', at_b, py)):
                    good, bad = judged(at, targets, t)
                    totals[who, 'right'] += len(good)
                    totals[who, 'wrong'] += len(bad) if not t['i'] else 0
            if set(x) == set(y) and x == y:
                continue
            if k in noisy:
                n[kind]['differs between A and C'] += 1
                continue
            shown.append((kind, f, line, name, sorted(set(x) - set(y)), sorted(set(y) - set(x)), sorted(set(x) & set(y)), {i: m for i, m in (x | y).items()}, t))
            for i in (set(x) - px) - (set(y) - py):
                outside['only A', kind, i.split('::')[0]] += 1
            for i in (set(y) - py) - (set(x) - px):
                outside['only B', kind, i.split('::')[0]] += 1
            if not t:
                n[kind]['unclear, only A'] += len(px - py)
                n[kind]['unclear, only B'] += len(py - px)
                continue
            (ga, ba), (gb, bb) = judged(at_a, px, t), judged(at_b, py, t)
            cause = '/'.join(sorted(filter(None, t['c'])))
            for p in ga.keys() | gb.keys():
                if p not in gb:
                    mark = x[ga[p][0]]
                    proven = not cause and mark.startswith(('ast_resolved', 'lsp_'))
                    lost.append((not proven, kind, f, line, name, ga[p][0], mark, cause, sorted(t['v'])[-1], sorted(y)))
                    n[kind]['right, only A, proven' if proven else 'right, only A, guess'] += 1
                elif p not in ga:
                    gained.append((kind, f, line, name, gb[p][0], y[gb[p][0]], cause, sorted(t['v'])[-1], sorted(x)))
                    n[kind]['right, only B'] += 1
                elif x[ga[p][0]] != y[gb[p][0]]:
                    weaker[kind, x[ga[p][0]], y[gb[p][0]]] += 1
            for i in ba - bb:
                n[kind]['interface, only A' if t['i'] else 'wrong, only A'] += 1
                t['i'] or gone.append((kind, f, line, name, i, x[i], cause, sorted(t['v'])[-1], sorted(y)))
            for i in bb - ba:
                n[kind]['interface, only B' if t['i'] else 'wrong, only B'] += 1
                t['i'] or new.append((kind, f, line, name, i, y[i], cause, sorted(t['v'])[-1], sorted(x)))
        proven, guesses = sum(not r[0] for r in lost), sum(r[0] for r in lost)
        okay = not proven and (guesses <= 5 or guesses < len(gone))
        good_project = good_project and okay
        say(f'RESULT {project}, {state}: right links only A has: {proven} proven, {guesses} guesses; only B has {len(gained)}; wrong links only A has {len(gone)}, only B has {len(new)}: {"ok" if okay else "NOT OK"}')
        say(f'RESULT {project}, {state}, all calls that the type checker knows: right {totals["A", "right"]} -> {totals["B", "right"]}, wrong {totals["A", "wrong"]} -> {totals["B", "wrong"]}; links in all {sum(count_a.values())} -> {sum(count_b.values())}; places where A and C differ {len(noisy)}')
        for kind in sorted(n):
            say(f'RESULT {project}, {state}, {kind}: {dict(sorted(n[kind].items()))}')
        if weaker:
            say(f'RESULT {project}, {state}, the same right link with another mark: {weaker.most_common(6)}')
        if outside:
            say(f'RESULT {project}, {state}, links to places outside, not judged: {outside.most_common(8)}')
        say(f'RESULT {project}: {len(shown)} places with a difference, all of them:')
        for kind, f, line, name, old, new_, both, marks, t in sorted(shown, key=lambda r: r[:4]):
            v = sorted(t['v'])[-1] if t else ''
            what = f"checker {sorted(t['d'])}{' interface' if t['i'] else ''} cause {'/'.join(sorted(filter(None, t['c']))) or '-'}" if t else 'checker: no answer'
            say(f'DIFF {project} | {kind} | {f}:{line} {name} | gone {[(i, marks[i]) for i in old]} | new {[(i, marks[i]) for i in new_]} | both {both} | {what}')
            say(f'      {line}: {text(f, line)}' + (f'   <- {v}: {text(f, int(v.split(":")[1]))}' if ':' in v else ''))
        continue
        for title, some, limit in (('RIGHT, ONLY A', sorted(lost), 15), ('WRONG, ONLY B', sorted(new), 10), ('right, only B', sorted(gained), 5), ('wrong, only A', sorted(gone), 5)):
            step = max(1, len(some) // limit) if title != 'RIGHT, ONLY A' else 1
            for r in some[::step][:limit]:
                r = r[1:] if title == 'RIGHT, ONLY A' else r
                kind, f, line, name, target, mark, cause, v, other = r
                say(f'  {title} | {kind} | {f}:{line} {name} -> {target} [{mark}] cause "{cause}" receiver {v}; the other version: {other[:3]}')
                say(f'      {line}: {text(f, line)}' + (f'   <- {v.split(":")[1]}: {text(f, int(v.split(":")[1]))}' if ':' in v else ''))
    say(f'RESULT {"PASS" if good_project else "FAIL"} {project}')


if __name__ == '__main__':
    S.QUIET = 8
    if sys.argv[1] == 'pick':
        pick(sys.argv[2], sys.argv[3])
    elif sys.argv[1] == 'run':
        run(sys.argv[2], sys.argv[3], P(sys.argv[4]), P(sys.argv[5]), sys.argv[6], sys.argv[7], sys.argv[8] == 'bare')
    else:
        compare(sys.argv[2], sys.argv[3], P(sys.argv[4]), sys.argv[5])
PY
echo "PROCESSOR $(nproc) $(grep -m1 'model name' /proc/cpuinfo)"; go version; df -h $W | tail -1
git fetch -q --no-tags origin refs/pull/3314/head || { echo "RESULT BAD fetch of the pull request"; exit 1; }
git worktree add -q --detach $W/src-A "$old" && git worktree add -q --detach $W/src-B "$old" || { echo "RESULT BAD work folders"; exit 1; }
[ "$(git rev-parse FETCH_HEAD)" = bfa68b6dccd1e7c8d916a1447ef462bf6a2a9324 ] || { echo "RESULT BAD the pull request has another head: $(git rev-parse FETCH_HEAD)"; exit 1; }
git -C $W/src-B merge -q --no-edit bfa68b6dccd1e7c8d916a1447ef462bf6a2a9324 || { echo "RESULT BAD merge"; exit 1; }
[ "$(git -C $W/src-B rev-parse 'HEAD^{tree}')" = 7b027cc9f34587a01462191e0d55a0aa45d48063 ] || { echo "RESULT BAD the merged files are not the ones that were asked for"; exit 1; }
echo "A $old, B the same with the pull request: $(git -C $W/src-B diff --stat "$old" | tail -1)"
mkdir $W/src-A/calltruth && cp $W/truth.go $W/src-A/calltruth/main.go && (cd $W/src-A && go build -o $W/gotruth ./calltruth) || { echo "RESULT BAD build of the check"; exit 1; }
for v in A B; do (cd $W/src-$v && go build -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD build of $v"; exit 1; }; done
cp $W/gortex-A $W/gortex-C
rm -rf $W/src-A $W/src-B
bad=0
# A small project whose answers are known, to see that the comparison finds both kinds of change.
mkdir -p $W/mini/conf && cd $W/mini && git init -q
printf 'module example.com/mini\n\ngo 1.22\n' > go.mod
printf 'package conf\n\nfunc Load() {}\n\nfunc Other() {}\n' > conf/conf.go
cat > mini.go <<'END'
package mini

import "example.com/mini/conf"

type Store struct{}

func (s *Store) Do() {}

type Client struct{}

func (c *Client) Do() {}

func (c *Client) Error() string { return "" }

func NewClient() (*Client, error) { return nil, nil }

func NewStore() (int, *Store) { return 0, nil }

type Config struct{}

func (c *Config) Load() {}

func Guess() {
	_, x := NewStore()
	x.Do()
}

func Wrong() {
	c, err := NewClient()
	c.Do()
	_ = err.Error()
}

func Hidden(conf *Config) {
	conf.Load()
}

func Import() {
	conf.Other()
}
END
git add -A && git commit -q -m mini && git tag v0
project() { # name, address, tag
  local t=$W/$1 v
  echo "######## $1 ($(date -u +%T))"
  [ $(($(date +%s) + 420)) -lt "$END_AT" ] || { echo "RESULT BAD $1: no time left"; return 1; }
  if [ -n "${2:-}" ]; then
    git init -q "$t" && cd "$t" && git fetch -q --no-tags --depth 1 "$2" "refs/tags/$3:refs/tags/$3" || { echo "RESULT BAD fetch of $1"; return 1; }
  fi
  cd "$t" && git checkout -q -B new "$3^{commit}" || { echo "RESULT BAD checkout of $1"; return 1; }
  cp -a "$t" "$W/files-$1" && (cd "$W/files-$1" && go mod download) 2>&1 | tail -3
  $W/gotruth "$W/files-$1" "$W/facts-$1" 2>&1 | tail -5 | sed "s/^/RESULT $1 ${3}, the type checker: /"
  [ -s "$W/facts-$1" ] || { echo "RESULT BAD the type checker's view of $1"; return 1; }
  cd $W && MINI=1 python3 $W/pair.py pick "$W/facts-$1" "$W/save-$1" || return 1
  for v in A:full B:full; do
    echo "---- $1, $v ($(date -u +%T))"
    MINI=1 python3 $W/pair.py run "$1 ${v%:*}" "$W/gortex-${v%:*}" "$t" "$W/r" "$W/save-$1" "$W/data-$1.${v%:*}" "${v#*:}" || { echo "RESULT BAD run of $1, $v"; return 1; }
    rm -rf "${W:?}/r"
  done
  cp "$W/data-$1.A.0" "$W/data-$1.C.0"
  MINI=1 python3 $W/pair.py compare "$1" "$W/facts-$1" "$W/files-$1" "$W/data-$1" || { echo "RESULT BAD comparison of $1"; return 1; }
  rm -f "$W/data-$1".*
  df -h $W | tail -1
}
project mini '' v0 || bad=1
case $PART in
  1)
    project rclone https://github.com/rclone/rclone v1.68.2 || bad=1
    project hugo https://github.com/gohugoio/hugo v0.140.0 || bad=1 ;;
  2)
    project prometheus https://github.com/prometheus/prometheus v2.55.1 || bad=1
    project cli https://github.com/cli/cli v2.63.0 || bad=1 ;;
esac
[ $bad = 0 ] && echo "RESULT part $PART is done" || echo "RESULT BAD part $PART is not complete"
exit $bad
