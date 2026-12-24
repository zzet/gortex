#!/bin/bash
# A short trial of this script, no verdict about any version.
export ONLY_SMALL=1
# What an ordinary commit and a save cost a linked worktree of a large project: the version below this branch's own commit and v0.64.14, in
# turns on the same machine. The project is the source of VS Code: the main checkout is at 1.96.0 and clean, the worktree at 1.96.2, 18 files
# apart. Each version has its own daemon, clone and worktree; while one is measured, the other one is stopped.
# Part 1 starts with the new version, part 2 with v0.64.14, and every round changes the order.
# Measured:
#   small commit: takes one changed file back (three rounds)
#   big commit: adds a function to five much-used files (two rounds; during the second one a processor profile is taken from both versions)
#   ten saves (twice five) of a much-used file with the edit tool, each with new text; the callers of two other functions of that file must stay as they were
# Limits, written down before the run. Each is the new version divided by v0.64.14, the geometric mean of both machines, from the medians:
#   small commit, from the commit until the worktree's new layer is ready: at most 1.10
#   big commit, the same: at most 1.10
#   ten saves, from the save until the callers are right and stay right for five seconds: at most 1.10
set -uo pipefail
# The fixes that this check is about must be in the commit under test. ONLY_FIXES=<commit> looks for them and does nothing else.
tested=${ONLY_FIXES:-$(git rev-parse HEAD^)}
need() { git grep -q -F -e "$2" "$tested" -- "$3" || { echo "RESULT BAD ${tested:0:12} does not hold a fix that this check is about: $1"; exit 1; }; }
need "a background build waits for the log before its last writes" "startupWALWaitOf(ctx)" internal/graph/store_sqlite/payload_withdrawal.go
need "a commit layer that somebody asked for waits for the log" "c.withLogWait(ctx)" internal/indexer/checkout_coordinator.go
[ -z "${ONLY_FIXES:-}" ] || { echo "the fixes for commits and saves in a large worktree are in ${tested:0:12}"; exit 0; }
PART=${PART:-1}
W=/mnt/pair
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/pair
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(nproc) of them; memory: $(free -m | awk 'NR==2{print $2}') MiB; disk: $(findmnt -no SOURCE,FSTYPE -T $W | xargs), $(lsblk -dno NAME,ROTA,MODEL,SIZE | tr -s ' ' | paste -sd ';')"
df -h $W | tail -1
echo "writing 4 GiB with a sync at the end: $(dd if=/dev/zero of=$W/dd bs=1M count=4096 conv=fsync 2>&1 | tail -1)"; rm -f $W/dd
export NEW_COMMIT OLD_COMMIT=v0.64.14; NEW_COMMIT=$(git rev-parse HEAD^)
for v in new old; do
  c=$NEW_COMMIT; [ $v = old ] && c=$OLD_COMMIT
  git worktree add -q --detach $W/src-$v "$c" && (cd $W/src-$v && git log -1 --format="$v: %h %s" && go build -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD build of $v"; exit 1; }
  rm -rf $W/src-$v
done
go clean -cache
cat > $W/pair.py <<'PY'
import json, os, pathlib, queue, re, signal, socket, sqlite3, statistics, struct, subprocess, sys, threading, time, urllib.request
P = pathlib.Path
part, W = sys.argv[1], P(sys.argv[2])
QUIET, MIB, OWN, STARTED = 15, 2**20, 'vscode/', time.time()
NEWER, OLDER = '1.96.2', '1.96.0'
MUCH_USED = [f'src/vs/base/common/{n}.ts' for n in ('lifecycle', 'event', 'uri', 'strings', 'cancellation')]
SAVED = MUCH_USED[3]
OTHERS = ('escapeRegExpCharacters', 'equalsIgnoreCase', 'isFalsyOrWhitespace', 'startsWithIgnoreCase', 'compareIgnoreCase', 'splitLines', 'createRegExp', 'rtrim')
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
    def __init__(self, key, label, port):
        self.key, self.label, self.port, self.binary = key, label, port, str(W / f'gortex-{key}')
        self.root = root = W / key
        self.repo, self.tree = root / 'vscode', root / 'tree'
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
        self.values, self.built, self.acks = {'small': [], 'big': [], 'save': []}, {'small': [], 'big': []}, []

    def start(self):
        self.disk_before = disk_now(self.root)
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
            for k in range(1, min(len(path), 16) + 1):
                calls[path[:k]] = calls.get(path[:k], 0) + seconds
        for kind, who in {(k, w) for k, w in waits}:
            for e in episodes:
                if e['kind'] == kind and e['who'] == who and t - e['end'] < .8:
                    e['end'], e['last'], e['most'] = t + seconds, size, max(e['most'], size)
                    break
            else:
                episodes.append({'kind': kind, 'who': who, 'start': t, 'end': t + seconds, 'first': size, 'last': size, 'most': size})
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
        self.reached = disk_now(d.root)
        self.d, self.used, self.put, self.logged, self.restarts, self.pages, self.t = d, d.processor(), d.written(), d.logged, d.log_restarts, d.page_counts(), time.time()

    def text(self):
        d = self.d
        put, logged = d.written() - self.put, d.logged - self.logged
        reached = disk_now(d.root) - self.reached
        return (f'{d.processor() - self.used:.0f} s of processor time; {reached / MIB:.0f} MiB written by the disk: {logged / MIB:.0f} into the log ({d.log_restarts - self.restarts} restarts), {(reached - logged) / MIB:.0f} into the store and '
                f'the other files; {put / MIB:.0f} MiB counted for the process, can be too high; the store holds {(d.page_counts() - self.pages) / MIB:+.0f} MiB more')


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
    say(f'  {(done[2] - start[2]) / MIB:.0f} MiB counted for the process while it was built, can be too high; until rest {m.text()}')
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
        d.git(d.repo, 'worktree', 'add', '-q', '-b', 'work', str(d.tree), NEWER)
        d.agent, d.editor = Session(d, d.tree), Session(d, d.tree)
        threading.Thread(target=ask, args=(d,), daemon=True).start()
    commit(d, None, 'the new worktree', change, over_base=True)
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


def small(d, n):
    use(d)
    back = sorted(d.git(d.tree, 'diff', '--name-only', '--diff-filter=M', 'main', 'HEAD', '--', '*.ts', ':!src/vs/base/common').split())[-1]

    def change():
        (d.tree / back).write_text(d.git(d.tree, 'show', f'main:{back}'))
        d.git(d.tree, 'commit', '-q', '-a', '-m', f'take {back} back')
    commit(d, 'small', f'small commit {n}, takes {back.rsplit("/", 1)[-1]} back', change)


def big(d, n, profile):
    use(d)

    def change():
        for k, f in enumerate(MUCH_USED):
            with open(d.tree / f, 'a') as out:
                out.write(f'\nexport function addedForThisCheck{n}x{k}(value: number): number {{\n\treturn value + {n + k};\n}}\n')
        if profile:
            threading.Thread(target=take_profile, args=(d,), daemon=True).start()
        d.git(d.tree, 'commit', '-q', '-a', '-m', f'add a function to five files, {n}')
    commit(d, 'big', f'big commit {n}, a function for five much-used files' + (', with a processor profile' if profile else ''), change, tree=True)


def take_profile(d):
    try:
        (d.root / 'cpu.pb').write_bytes(urllib.request.urlopen(f'http://127.0.0.1:{d.port}/debug/pprof/profile?seconds=100', timeout=200).read())
    except OSError as e:
        say('  no profile:', e)


def callers(d, name):
    refused, text = d.editor.tool('get_callers', {'id': f'{OWN}{SAVED}::{name}', 'depth': 1, 'limit': 500, 'format': 'json'})
    return refused, text, set(re.findall(r'"(?:id|from)":\s*"([^"]+)"', text)) - {f'{OWN}{SAVED}::{name}'}


def saves(d, numbers):
    use(d)
    path, called = d.tree / SAVED, 'addedForThisCheck1x3'
    base = {}
    for name in OTHERS:
        refused, text, found = callers(d, name)
        if not refused and len(found) >= 5 and len(base) < 2:
            base[name] = found
    if len(base) < 2:
        d.fail(f'no two functions with callers in {SAVED}: {text[:300]}')
    say(f'\n{d.label}, saves: the callers that must stay: ' + ', '.join(f'{n} {len(f)}' for n, f in base.items()))
    first = re.search(r'export function ' + called + r'\(.*?\n}\n', path.read_text(), re.S)[0]
    before, m, begun, rows = first, Meter(d), time.time(), []
    d.sampling = True
    for n in numbers:
        text = first + f'\nexport function savedForThisCheck{n}(value: number): number {{\n\treturn {called}(value) * {n};\n}}\n'
        t = time.time()
        refused, reply = d.editor.tool('edit_file', {'path': str(path), 'old_string': before, 'new_string': text}, 180)
        ack = time.time() - t
        if refused:
            say(f'  save {n} was refused after {ack:.1f} s: {reply[:300]}')
            rows.append((n, ack, 120., 'refused'))
            continue
        before, right, wrong, looks = text, None, '', 0
        while time.time() - t < 120:
            looks += 1
            _, answer, _ = callers(d, called)
            named = set(re.findall(r'savedForThisCheck\d+', answer))
            why = '' if named == {f'savedForThisCheck{n}'} else f'callers of the function: {sorted(named) or answer[:80]}'
            for name, known in base.items():
                if not why:
                    refused, answer, found = callers(d, name)
                    why = '' if found == known else f'{name}: {len(known - found)} callers missing, {len(found - known)} new{", refused" if refused else ""}'
            now = time.time() - t
            if why:
                right, wrong = None, why
            elif right is None:
                right = now
            if right is not None and now - right >= 5:
                break
            time.sleep(.05)
        rows.append((n, ack, right if right is not None else 120., wrong))
        say(f'  save {n}: confirmed after {ack:.2f} s, callers right after {f"{right:.2f} s" if right is not None else "MORE THAN 120 s"}, {looks} looks' + (f'; the last wrong answer: {wrong[:200]}' if wrong else ''))
    end = time.time()
    rested = d.rest(900)
    d.sampling = False
    layers = [r for i, r in sorted(d.rows.items()) if i > d.last]
    d.values['save'] += [r[2] for r in rows]
    d.acks += [r[1] for r in rows]
    say(f'RESULT {d.label} | {len(rows)} saves of {SAVED.rsplit("/", 1)[-1]} | callers right after {statistics.median(r[2] for r in rows):.2f} s (median), {max(r[2] for r in rows):.2f} s (longest) | '
        f'confirmed after {statistics.median(r[1] for r in rows):.2f} s, {max(r[1] for r in rows):.2f} s | {len(layers)} layers with ' + ' '.join(f"{r.get('files')}" for r in layers) + ' files')
    say(f'  until rest, {rested - end if rested else -1:.0f} s after the last one: {m.text()}')
    phases(d, begun, end, False)
    for line in d.lines(r'wal bound missed|still waits for the wal|closure truncated', begun)[:6]:
        say('  LOG', line.strip()[:330])
    d.git(d.tree, 'checkout', '-q', '--', SAVED)
    time.sleep(3)
    d.rest(900)
    d.last = max(d.rows)


seed = W / 'seed'
seed.mkdir()
for a in (['init', '-q'], ['remote', 'add', 'origin', 'https://github.com/microsoft/vscode'], *(['fetch', '-q', '--depth', '1', 'origin', f'refs/tags/{t}:refs/tags/{t}'] for t in (OLDER, NEWER)), ['checkout', '-q', '-b', 'main', OLDER]):
    subprocess.run(['git', *a], cwd=seed, check=True)
if os.environ.get('ONLY_SMALL'):   # a trial of this script: the same two releases, but only a part of their folders. No verdict.
    def cut(*a):
        return subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=seed, check=True, env={**os.environ, 'GIT_INDEX_FILE': str(W / 'cut-index')}, stdout=subprocess.PIPE, text=True).stdout.strip()
    for t in (OLDER, NEWER):
        cut('read-tree', '--empty')
        for folder in ('src/vs/base', 'src/vs/platform', 'src/vs/workbench/services', 'src/vs/workbench/contrib/chat'):
            cut('read-tree', f'--prefix={folder}/', f'{t}:{folder}')
        for name in ('README.md', 'package.json', 'src/tsconfig.json'):
            cut('update-index', '--add', '--cacheinfo', f'100644,{cut("rev-parse", f"{t}:{name}")},{name}')
        cut('tag', '-f', t, cut('commit-tree', cut('write-tree'), '-m', f'a part of {t}'))
    subprocess.run(['git', 'checkout', '-q', '-f', '-B', 'main', OLDER], cwd=seed, check=True)
NEW, OLD = Daemon('new', 'new version', 6161), Daemon('old', 'v0.64.14', 6162)
order, daemons = [NEW, OLD] if part == '1' else [OLD, NEW], {}
for d in order:
    subprocess.run(['cp', '-a', str(seed), str(d.repo)], check=True)
say(f"{len(NEW.git(NEW.repo, 'ls-files').split())} files, {len(NEW.git(NEW.repo, 'ls-files', '*.ts').split())} of them TypeScript")
for d in order:
    prepare(d)
    daemons[d.key] = d
measuring = time.time()
say(f'\nboth are ready for the measurement after {(measuring - STARTED) / 60:.0f} minutes; memory in use: ' + ', '.join(f'{d.label} {d.memory()} MiB' for d in order))
A, B = order
plan = [(small, (1,), A, B), (big, (1, False), B, A), (saves, (range(1, 6),), A, B), (small, (2,), B, A), (big, (2, True), A, B), (saves, (range(6, 11),), B, A), (small, (3,), A, B)]
for k, (step, a, x, y) in enumerate(plan):
    if k >= 3 and time.time() - STARTED > 125 * 60:
        say(f'no time for {step.__name__} {a}')
        continue
    say(f'\n== {time.strftime("%T")} {step.__name__}, first {x.label}, then {y.label}')
    for d in (x, y):
        step(d, *a)
say('\nprocessor profiles of the second big commit, by the time of a function with everything it calls')
for d in order:
    if (d.root / 'cpu.pb').exists():
        top = subprocess.run(['go', 'tool', 'pprof', '-top', '-cum', '-nodecount=75', d.binary, str(d.root / 'cpu.pb')], capture_output=True, text=True).stdout.split('\n')
        say(f'PROFILE {d.label}', *[line[:170] for line in top], sep='\n  ')
say()
for name, title in (('small', 'small commit until ready'), ('big', 'big commit until ready'), ('save', 'save until the callers are right')):
    new, old = NEW.values[name], OLD.values[name]
    if new and old:
        a, b = statistics.median(new), statistics.median(old)
        say(f'RATIO {title}: {a / b:.3f} | new version {a:.2f} s of ' + ' '.join(f'{v:.2f}' for v in new) + f' | v0.64.14 {b:.2f} s of ' + ' '.join(f'{v:.2f}' for v in old))
for name in ('small', 'big'):
    if NEW.built[name] and OLD.built[name]:
        say(f'RATIO {name} commit, build only: {statistics.median(NEW.built[name]) / statistics.median(OLD.built[name]):.3f} | ' + ' | '.join(f'{d.label} ' + ' '.join(f'{v:.1f}' for v in d.built[name]) for d in (NEW, OLD)))
if NEW.acks and OLD.acks:
    say(f'RATIO save until confirmed: {statistics.median(NEW.acks) / statistics.median(OLD.acks):.3f} | new version ' + ' '.join(f'{v:.2f}' for v in NEW.acks) + ' | v0.64.14 ' + ' '.join(f'{v:.2f}' for v in OLD.acks))
for d in order:
    if not d.running:
        d.signal(signal.SIGCONT)
    since = measuring
    packed = subprocess.run(['bash', '-c', 'gzip -9 | base64 -w 3000'], input=''.join(d.lines('.', since)), capture_output=True, text=True).stdout
    say(f'the log of {d.label} since the measurement began, packed', *[f'GZ {d.key} {line}' for line in packed.split('\n') if line], sep='\n')
for d in order:
    d.p.terminate()
if os.environ.get('ONLY_SMALL'):
    say('RESULT trial only: the script reached its end with the small project; no verdict about the version')
os._exit(0)
PY
python3 $W/pair.py "$PART" "$W"
