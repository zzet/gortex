#!/bin/bash
# A short trial of this script, no verdict about any version.
export ONLY_SMALL=1
# Two linked worktrees of a large repository get one commit each, right after the first index. How long does it take until
# the daemon answers from that commit in both of them: the new function is found by its name, and its caller is listed?
# The first commit changes 5 files, the second one 40. A worktree is only built once somebody asks in it, so an agent asks
# one question in the first worktree right after the commits, and another one in the second as soon as that is answered.
# Nothing else happens until a worktree is ready. Two cases: the main checkout is clean, or it has one changed file that
# isn't committed.
# After its first right answer a worktree is asked again every ten seconds, until the common base is published and both worktrees sit on it: a worktree
# counts as right for good from the end of the first round after which every round was right. What a wrong answer says about itself is recorded too.
# A part passes if both worktrees are right for good after at most 1.10 times the time of v0.64.14 on the same machine, no answer of the tested commit is
# wrong without a hint, and it loses no more layers than v0.64.14 in the same part.
# Tested: the commit below this branch's own one, and v0.64.14, one after the other on the same machine, each with its own
# store. Two machines start with an earlier commit that is known to be slow here. All versions index the same repository.
# On the last machine, each worktree is asked every two minutes while it waits: what does an agent get there meanwhile?
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/load
mkdir -p "$work"
py=python3
go mod download
new=$(git rev-parse HEAD^) old=v0.64.14 earlier=1cdaf0e90c716101b30f69b74c537c458a2f8d1e
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
# The changes that this check is about: without them, its result says nothing about the version. The last two are named only.
git grep -q awaitCommitLayers "$new" -- internal/indexer/builder_dedicated_claimed.go || { echo "RESULT BAD the copy of the base does not wait for commit layers in $new"; exit 1; }
git grep -q errCommitLayerNotStarted "$new" -- internal/indexer/checkout_coordinator.go || { echo "RESULT BAD a refused layer build does not look again soon in $new"; exit 1; }
echo "the base waits for pending contract inputs: $(git grep -q errCopyHeldByContractInputs "$new" -- internal/indexer && echo yes || echo no); its re-read waits for commit layers: $(git grep -q errBaseHeldByCommitLayer "$new" -- internal/indexer && echo yes || echo no)"
main=clean ask=0
case ${PART:-1} in
  1) a=$new b=$old ;;
  2) a=$old b=$new ;;
  3) a=$new b=$old main=changed ;;
  4) a=$old b=$new main=changed ;;
  5) a=$earlier b=$old ;;
  *) a=$earlier b=$new ask=120 ;;
esac
for version in "$a" "$b"; do
  git cat-file -e "$version^{commit}" || { echo "RESULT BAD $version is not there"; exit 1; }
done
echo "main checkout: $main, first $a, then $b, questions while waiting: $([ $ask = 0 ] && echo none || echo "every $ask s")"
cat > "$work/load.py" <<'PY'
import base64, gzip, json, os, pathlib, queue, re, socket, sqlite3, struct, subprocess, sys, threading, time

P = pathlib.Path
MINI = bool(os.environ.get('MINI'))
# seconds the daemon has to rest, seconds until a worktree counts as not ready
QUIET, LIMIT = (6, 300) if MINI else (45, 2700)
# seconds between two questions to a worktree that isn't served yet; 0: only the first one, which wakes it up
LOOK = int(os.environ.get('ASK', '0'))
SIZES = (3, 8) if MINI else (5, 40)


def say(*a, **kw):
    print(*a, flush=True, **kw)


# Seconds between two rounds after the first right answer, and until when a worktree may become right for good.
AGAIN, FINAL = (2, 420) if MINI else (10, 3000)
SAYS = ('fallback_reason', 'base_changed', 'stale', 'missing', 'index_frozen', 'worktree_mismatch', 'extractor_stale_langs', 'relations_pending', 'background_state',
        'warming', 'pending_file_count', 'data_state', 'incomplete', 'index_warning', 'stale_files', 'warmup_incomplete', 'graph_freshness')


def says(body, envelope):
    """What an answer says about itself: which view it comes from, whether it is exact and complete, and every warning."""
    places = [x for x in (body, body.get('freshness') if isinstance(body, dict) else None, envelope, envelope.get('freshness')) if isinstance(x, dict)]
    said = {}
    for x in places:
        for k, v in x.items():
            if k in ('exact', 'complete') or k in SAYS and v not in (None, False, '', 0, [], {}):
                said.setdefault(k, v if isinstance(v, (str, bool, int)) else 'yes')
            elif k == 'actual_view':
                said.setdefault('view', str(v).split(':')[0])
            elif k == 'caveat' and isinstance(v, dict):
                said.setdefault('caveat', v.get('class'))
    return ' '.join(f'{k}={v}' for k, v in sorted(said.items())) or 'nothing'


def hinted(note):
    """Does the answer say that it may be wrong? That the name may be mistyped is no such hint."""
    return 'exact=False' in note or 'complete=False' in note or re.search(r'(?:^| )(?!exact|complete|view|caveat)[a-z_]+=', note) is not None


class Session:
    """One agent: its own `gortex mcp` process, started in its worktree."""

    def __init__(self, daemon, cwd, name):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.errors = open(daemon.root / f'{name}.err', 'a')
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=self.errors, text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        _, m = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'load-check', 'version': '1'}}, 180)
        if 'result' not in m:
            say(f'RESULT not valid: {name} got no session: {m}')
            os._exit(1)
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
        self.note = ''
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        _, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 60)
        if 'error' in m:
            e = m['error']
            return 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e
        r = m['result']
        text = '\n'.join(c.get('text', '') for c in r.get('content', []))
        if r.get('isError'):
            return 'given up' if 'was abandoned' in text else 'error', text[:600]
        try:
            body = json.loads(text)
        except ValueError:
            body = text
        self.note = says(body, r.get('_meta') or {})
        return 'ok', body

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
    def __init__(self, root, binary):
        self.root, self.binary = root, binary
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        for folder in ('home', 'tmp'):
            (root / folder).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.log = root / 'stdout.txt'
        self.out = open(self.log, 'a')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite')], cwd=root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        start = time.time()
        while self.control('status') is None:
            if time.time() - start > 600 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(1)

    def fail(self, why):
        say('RESULT not valid:', why, '\n'.join(self.log.read_text(errors='replace').split('\n')[-25:]))
        os._exit(1)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 'd.sock'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'load-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def busy(self):
        """(processor seconds used so far, whether a child process runs)"""
        ticks, children = 0, False
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == self.p.pid:
                ticks = int(f[11]) + int(f[12])
            children = children or (int(f[1]) == self.p.pid and f[0] != 'Z')
        return ticks / os.sysconf('SC_CLK_TCK'), children

    def counters(self):
        """(bytes written so far, processor seconds so far, memory in use in KiB, largest memory in KiB)"""
        folder = f'/proc/{self.p.pid}'
        written = int(re.search(r'^write_bytes: (\d+)', open(f'{folder}/io').read(), re.M)[1])
        f = open(f'{folder}/stat').read().rsplit(')', 1)[1].split()
        memory = dict(re.findall(r'^(VmRSS|VmHWM):\s+(\d+)', open(f'{folder}/status').read(), re.M))
        return written, (int(f[11]) + int(f[12])) / os.sysconf('SC_CLK_TCK'), int(memory.get('VmRSS', 0)), int(memory.get('VmHWM', 0))

    def rest(self, limit):
        """Waits until everything is indexed and the daemon has rested for a while; False if that takes too long."""
        start = rested = time.time()
        used, _ = self.busy()
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(3)
            before, (used, children) = used, self.busy()
            probe = self.control('probe') or {}
            if used - before > .6 or children or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > QUIET:
                return True
        return False

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(300)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.out.close()


class Watch(threading.Thread):
    """Once a second: the store's log file, the daemon's counters, the layers it builds and what each worktree is served from."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.store, self.stop, self.error = d, str(d.root / 'store.sqlite'), threading.Event(), ''
        self.rows, self.layers, self.first, self.base, self.now = [], {}, {}, [], {}
        self.start()

    def log(self):
        """(size of the log file, bytes in use, bytes of them already copied to the store), the last two from the log's index"""
        try:
            size = os.path.getsize(self.store + '-wal')
            with open(self.store + '-shm', 'rb') as f:
                head = f.read(100)
            page, used = struct.unpack_from('<HI', head, 14)
            copied, = struct.unpack_from('<I', head, 96)
        except (OSError, struct.error):
            return 0, 0, 0
        frame = (65536 if page == 1 else page) + 24
        return size, used * frame, copied * frame

    def run(self):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=5)
        while not self.stop.wait(1):
            now = time.time()
            try:
                self.rows.append((round(now, 1), *self.log(), os.path.getsize(self.store), *self.d.counters()))
            except (OSError, TypeError):
                pass
            try:
                layers = db.execute('SELECT g.generation_id, g.generation_kind, g.state, g.tree_oid, coalesce(g.base_generation_id, 0), g.error, c.root_path'
                                    ' FROM view_generations g LEFT JOIN checkouts c ON c.checkout_id = g.checkout_id').fetchall()
                routes = db.execute('SELECT c.root_path, r.state, g.tree_oid, coalesce(g.base_generation_id, 0) FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id'
                                    ' LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id').fetchall()
                base = db.execute('SELECT coalesce(max(active_generation_id), 0) FROM dedicated_graphs').fetchone()[0]
            except sqlite3.Error as e:
                self.error = str(e)
                continue
            for number, kind, state, tree, over, error, path in layers:
                layer = self.layers.setdefault(number, {'kind': kind, 'where': P(path).name if path else '-', 'tree': tree, 'over': over, 'error': '', 'states': {}})
                layer['states'].setdefault(state, now)
                layer['error'] = error or layer['error']
            for number in set(self.layers) - {x[0] for x in layers}:
                self.layers[number]['states'].setdefault('removed', now)
            for path, state, tree, over in routes:
                self.now[path] = (state, tree, over)
                if state == 'active':
                    self.first.setdefault((path, tree), now)
            if not self.base or self.base[-1][1] != base:
                self.base.append((now, base))
        db.close()

    def served(self, tree, oid):
        """When this worktree was first served from a layer of this commit; None: not yet."""
        return self.first.get((str(tree), oid))

    def settled(self, tree, oid):
        """Is this worktree served from a layer of this commit over the published base?"""
        base = self.base[-1][1] if self.base else 0
        return base > 0 and self.now.get(str(tree)) == ('active', oid, base)


class Worktree(threading.Thread):
    """Wakes one worktree with a question, waits until the daemon answers in it from its commit, and then keeps asking until it is told to stop."""

    def __init__(self, d, watch, tree, size, branch, since):
        super().__init__(daemon=True)
        self.d, self.watch, self.tree, self.size, self.since = d, watch, tree, size, since
        self.oid, self.function, self.caller = branch
        self.symbol, self.answers, self.awake, self.over, self.rounds = '', [], threading.Event(), threading.Event(), []
        self.served = self.found = self.listed = self.right = None
        self.start()

    def run(self):
        session = Session(self.d, self.tree, self.tree.name)
        look = 0
        while self.right is None and time.time() - self.since < LIMIT:
            if self.watch.served(self.tree, self.oid) or time.time() >= look:
                look = time.time() + (LOOK or LIMIT)
                self.ask(session)
                self.awake.set()
            if self.right is None:
                time.sleep(1)
        while self.right is not None and not self.over.wait(AGAIN):
            self.ask(session)
        session.close()

    def good(self):
        """Seconds until the end of the first round after which every round was right, or None."""
        since = None
        for end, right, _ in reversed(self.rounds):
            if not right:
                break
            since = end
        return since

    def ask(self, session):
        at, silent = time.time() - self.since, 0
        outcome, body = session.tool('search', operation='symbols', query=self.function, output={'format': 'json'})
        text = json.dumps(body)
        hit = re.search(rf'"([^"]*)::{self.function}"', text) if outcome == 'ok' else None
        took = time.time() - self.since - at
        search = 'found' if hit else f'{outcome}: {text[:260]}'
        notes = [session.note]
        silent += outcome == 'ok' and not hit and not hinted(session.note)
        if hit:
            self.symbol = self.symbol or f'{hit[1]}::{self.function}'
            self.found = self.found or time.time() - self.since
        callers, listed = 'not asked', False
        if self.symbol:
            outcome, body = session.tool('relations', operation='callers', target={'symbol': self.symbol}, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
            text = json.dumps(body)
            listed = outcome == 'ok' and re.search(rf'::{self.caller}\b', text) is not None
            callers = 'caller listed' if listed else f'{outcome}: {text[:260]}'
            notes.append(session.note)
            silent += outcome == 'ok' and not listed and not hinted(session.note)
        if listed:
            self.listed = self.listed or time.time() - self.since
        if hit and listed:
            self.right = self.right or time.time() - self.since
        self.rounds.append((time.time() - self.since, bool(hit and listed), silent))
        new = (search, callers, ' / '.join(notes))
        if not self.answers or self.answers[-1][2:] != new:
            self.answers.append((at, took, *new))


def git(d, cwd, *a):
    return subprocess.run(['git', *a], cwd=cwd, env=d.env, check=True, capture_output=True, text=True, encoding='utf-8').stdout


def go_files(d, tree):
    """Go files that are long enough to change them in several places; no generated ones, no tests, no C."""
    found = []
    for n in git(d, tree, 'ls-files', 'internal').split('\n'):
        if n.endswith('.go') and not n.endswith('_test.go') and 'testdata/' not in n:
            data = (tree / n).read_bytes()
            if data.count(b'\n') >= 80 and b'Code generated' not in data and b'import "C"' not in data:
                found.append(n)
    return sorted(found)


def append(path, text):
    with open(path, 'a', encoding='utf-8', newline='\n') as f:
        f.write(text)


def commit(d, tree, i, size, tag):
    """One commit with `size` changed files in this worktree; returns its tree, a new function and the function that calls it."""
    names = go_files(d, tree)
    edited = names[len(names) * 12 // 13]
    others = [n for n in names if n != edited]
    chosen = list(dict.fromkeys(others[k * len(others) // (size - 1)] for k in range(size - 1)))
    for k, n in enumerate(chosen):
        rows = (tree / n).read_text(encoding='utf-8').rstrip('\n').split('\n')
        for h in (4, 3, 2, 1):
            rows.insert(h * len(rows) // 5, f'// load check {tag} {h}')
        rows += ['', f'func LoadCheck{tag}B{i}F{k}() int {{', f'\treturn {k}', '}', '']
        (tree / n).write_text('\n'.join(rows), encoding='utf-8', newline='\n')
    function, caller = f'Probe{tag}E{i}N0', f'Probe{tag}E{i}N1'
    append(tree / edited, f'\nfunc {function}() int {{\n\treturn 0\n}}\n\nfunc {caller}() int {{\n\treturn {function}() + 1\n}}\n')
    git(d, tree, 'add', '-A')
    git(d, tree, 'commit', '-q', '-m', 'the branch')
    changed = git(d, tree, 'diff', '--name-only', 'HEAD~1', 'HEAD').split()
    assert len(changed) == size, f'{len(changed)} changed files instead of {size}'
    return git(d, tree, 'rev-parse', 'HEAD^{tree}').strip(), function, caller


def after(x):
    return 'never' if x is None else f'{x:.1f} s'


WORDS = ('claimed dedicated base source plan', 'committed base', 'no shadow slot', 'WAL headroom', 'still-referenced', 'commit layer', 'withdraw generation',
         'dirty slot plan', 'slow build admission', 'shadow-swap decision', 'dedicated base', 'checkout registered')
SHORT = {'indexer: shadow-swap decision': ('files', 'shadow_taken', 'skip_cause', 'shadow_waited', 'shadow_active', 'derived_generation'),
         'checkout coordinator: dirty slot plan': ('checkout', 'commit_slot')}


def log_lines(d):
    for text in open(d.log, errors='replace'):
        try:
            o = json.loads(text)
        except ValueError:
            continue
        if isinstance(o, dict) and 'ts' in o and 'msg' in o:
            yield text, o


def timeline(d, since):
    """The log lines that say what was built when, and what stopped it."""
    route, n, stops, disk = [], 0, 0, 0
    for text, o in log_lines(d):
        stops += 'paused for WAL headroom' in o['msg']
        disk += 'no shadow slot' in o['msg']
        if 'claimed dedicated base source plan' in o['msg']:
            route.append(f"{o.get('route')} at {(o['ts'] - since) / 60:.1f} min ({o.get('reason') or 'no reason given'})")
        if not any(w in text for w in WORDS) or n >= 150:
            continue
        n += 1
        fields = SHORT.get(o['msg']) or [k for k in o if k not in ('ts', 'level', 'msg', 'caller', 'logger', 'stacktrace', 'repo')]
        say(f"  {(o['ts'] - since) / 60:7.2f} min | {o['msg'][:110]} |", ' '.join(f'{k}={o[k]}' for k in fields if o.get(k) not in (None, '', 0, False))[:300])
    return '; '.join(route) or 'none', stops, disk


def pack(name, data):
    packed = base64.b64encode(gzip.compress(data)).decode()
    say(f'PACKED {name} {len(data)} {len(packed)}')
    for k in range(0, len(packed), 8000):
        say('GZ ' + packed[k:k + 8000])
    say('PACKED end')


def main():
    root, binary, label, tag, changed, results = P(sys.argv[1]).resolve() / 'run', sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5] == 'changed', sys.argv[6]
    primary, trees = root / 'repo', [root / f'tree{i}' for i, _ in enumerate(SIZES, 1)]
    root.mkdir(parents=True)
    d = Daemon(root, binary)
    git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    if MINI:
        git(d, primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
        git(d, primary, 'commit', '-q', '-m', 'small')
    for i, t in enumerate(trees, 1):
        git(d, primary, 'worktree', 'add', '-q', '-b', f'load-{i}', str(t), 'HEAD')
    if changed:
        name = go_files(d, primary)[1]
        append(primary / name, f'\nfunc NotCommitted{tag}() int {{\n\treturn 1\n}}\n')
    say('main checkout:', git(d, primary, 'status', '--porcelain').strip() or 'clean')
    start = time.time()
    r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(primary)], cwd=primary, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
    if r.returncode:
        d.fail('the repository could not be tracked')
    if not d.rest(5400):
        d.fail('the first index did not come to rest')
    say(f'{label}: indexed after {time.time() - start:.0f} s (the last {QUIET} s of it at rest)')

    reached = disk_now(root)
    watch = Watch(d)
    branches = [commit(d, t, i, size, tag) for i, (t, size) in enumerate(zip(trees, SIZES), 1)]
    since, before = time.time(), d.counters()
    both = []
    for t, size, b in zip(trees, SIZES, branches):
        both.append(Worktree(d, watch, t, size, b, since))
        both[-1].awake.wait(150)
    while any(w.right is None for w in both) and time.time() - since < LIMIT + 60:
        time.sleep(1)
    done = [w.right for w in both]
    ready = None if None in done else max(done)
    # Both are asked again and again now. The base may come later than the first right answers, and new layers over it later still.
    calm, settled = 0, None
    while ready is not None and calm < 4 * AGAIN and time.time() - since < FINAL:
        time.sleep(1)
        on = all(watch.settled(w.tree, w.oid) for w in both)
        calm, settled = (calm + 1, settled or time.time() - since) if on else (0, None)
    if calm < 4 * AGAIN:
        settled = None
    for w in both:
        w.over.set()
    for w in both:
        w.join()
    # Without a layer over the base in time nobody knows whether the answers stay right.
    good = max(w.good() for w in both) if settled and all(w.good() for w in both) else None
    silent = sum(r[2] for w in both for r in w.rounds)
    rested = d.rest(300)
    for w in both:
        at = watch.served(w.tree, w.oid)
        w.served = at and at - since
    at_rest = f'{time.time() - since:.0f} s' if rested else f'not after {time.time() - since:.0f} s'
    end, reached = d.counters(), disk_now(root) - reached
    watch.stop.set()
    watch.join()
    d.stop()

    say(f'what happened, minutes after the second commit ({label})')
    route, stops, disk = timeline(d, since)
    say('layers')
    for number, x in sorted(watch.layers.items()):
        say(f"  {number} {x['kind']} {x['where']} over {x['over']} |", ', '.join(f'{state} {(t - since) / 60:.2f}' for state, t in x['states'].items()), x['error'][:200])
    say('published base:', ', '.join(f'{base} from {(t - since) / 60:.2f}' for t, base in watch.base), '| last error of the reader:', watch.error or 'none')
    for w in both:
        for at, took, search, callers, notes in w.answers[:20]:
            say(f'  {w.tree.name} asked at {at:.0f} s | search, {took:.1f} s: {search} | callers: {callers} | the answers say: {notes}')
    minutes = {}
    for t, size, used, *_ in watch.rows:
        minutes.setdefault(int((t - since) // 60), []).append((size, used))
    say('largest log per minute, MiB in use/size of the file:', ' '.join(f'{m}:{max(x[1] for x in v) >> 20}/{max(x[0] for x in v) >> 20}' for m, v in sorted(minutes.items())))
    mine = [x for x in watch.layers.values() if x['kind'] == 'commit' and any(x['tree'] == w.oid for w in both)]
    lost = sum('ready' not in x['states'] for x in mine)
    say(f'RESULT {label} | main checkout {"changed" if changed else "clean"} | both worktrees right for good after {after(good)}, both sit on the published base after {after(settled)}, '
        f'{sum(len(w.rounds) for w in both)} rounds of questions, {sum(not r[1] for w in both for r in w.rounds)} not right, {silent} answers wrong without a hint | both worktrees right for the first time after {after(ready)} | '
        + ' | '.join(f'{w.tree.name}, {w.size} files: served {after(w.served)}, found {after(w.found)}, caller listed {after(w.listed)}, right {after(w.right)}' for w in both)
        + f' | at rest after {at_rest} | commit layers started {len(mine)}, lost {lost}, builds sent away or ended for the log {stops}, without a memory slot {disk} | written by the disk {reached >> 20} MiB (counted for the process, can be too high: {(end[0] - before[0]) >> 20} MiB) | processor {end[1] - before[1]:.0f} s'
        + f' | log at most {max((x[2] for x in watch.rows), default=0) >> 20} MiB | memory at most {end[3] >> 10} MiB | base: {route}')
    with open(results, 'a') as f:
        f.write(json.dumps({'version': label, 'ready': ready, 'good': good, 'silent': silent, 'lost': lost, 'limit': FINAL}) + '\n')
    if MINI and (ready is None or good is None or not mine or not watch.rows or not any(x[2] for x in watch.rows) or not rested):
        say(f'RESULT not valid: the self-test did not see everything: right {ready}, for good {good}, {len(mine)} commit layers, {len(watch.rows)} samples, at rest {rested}')
        os._exit(1)
    if not MINI:
        rows = 'time,log_file,log_used,log_copied,store,written,processor,memory,memory_max\n' + ''.join(','.join(map(str, x)) + '\n' for x in watch.rows)
        pack(f'samples-{label}', rows.encode())
        text = d.log.read_bytes()
        if len(text) > 80_000_000:
            text = ''.join(t for t, o in log_lines(d) if o['ts'] > since - 120).encode()
        pack(f'log-{label}', text)


main()
PY
for version in "$a" "$b"; do
  dir=$work/$version; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$version" && (cd "$dir/src" && go mod download && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $version"; exit 1; }
  git worktree remove --force "$dir/src"
done
# The same steps in a small project first, so that a mistake of this script shows after two minutes.
for version in "$a" "$b"; do
  echo "######## $version: small project ($(date -u +%T))"
  ASK=$ask MINI=1 "$py" "$work/load.py" "$work/small-$version" "$work/$version/gortex.exe" "$version" "Small$([ "$version" = "$a" ] && echo A || echo B)" "$main" "$work/small.jsonl" || { echo "RESULT BAD self-test of $version"; exit 1; }
  rm -rf "$work/small-$version"
done
# A trial of this script, ONLY_SMALL=1: nothing is done in the large project, the evaluation gets the measurements of the small one. No verdict.
if [ -n "${ONLY_SMALL:-}" ]; then cp "$work/small.jsonl" "$work/large.jsonl"; echo "RESULT trial only: the script reached its end with the small project, what follows is no verdict about the version"; set --; else set -- "$a" "$b"; fi
for version in "$@"; do
  echo "######## $version: large project ($(date -u +%T))"
  ASK=$ask "$py" "$work/load.py" "$work/large-$version" "$work/$version/gortex.exe" "$version" "Large$([ "$version" = "$a" ] && echo A || echo B)" "$main" "$work/large.jsonl" || { echo "RESULT BAD $version did not finish"; exit 1; }
done
"$py" - "$work/large.jsonl" "$old" "${PART:-1}" <<'PY'
import json, sys
runs = [json.loads(t) for t in open(sys.argv[1])]
value = lambda r: r['good'] or r['limit']
text = lambda r: f"{r['version']} {value(r):.1f} s" + ('' if r['good'] else ' (not right for good by then)')
first, second = runs
top, bottom = (second, first) if first['version'] == sys.argv[2] else (first, second)
print(f'RESULT machine | first {text(first)} | second {text(second)} | {top["version"][:9]} takes {value(top) / value(bottom):.2f} x the time of {bottom["version"][:9]}')
new, old = top, bottom
if new["good"] is None and old["good"] is None:
    print(f"RESULT part {sys.argv[3]}: NOT JUDGED | neither version was right for good after {new['limit']} s, this machine is too slow for a comparison | answers wrong without a hint: {new['silent']}, v0.64.14 {old['silent']} | lost layers: {new['lost']}, v0.64.14 {old['lost']}")
    sys.exit(2)
rules = [(new['good'] is not None and value(new) <= 1.1 * value(old), f"right for good after {value(new):.1f} s, v0.64.14 {value(old):.1f} s, at most 1.10 times"),
         (new['silent'] == 0, f"answers wrong without a hint: {new['silent']}, v0.64.14 {old['silent']}, none allowed"),
         (new['lost'] <= old['lost'], f"lost layers: {new['lost']}, v0.64.14 {old['lost']}, not more")]
print(f"RESULT part {sys.argv[3]}: {'PASS' if all(ok for ok, _ in rules) else 'FAIL'} | " + ' | '.join(('' if ok else 'FAIL ') + words for ok, words in rules))
sys.exit(0 if all(ok for ok, _ in rules) else 1)
PY
