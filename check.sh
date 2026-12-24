#!/bin/bash
# Two linked worktrees of a large repository are built one after the other. How long is the finished layer of one of them
# there until that worktree is served from it? And does anything get slower: the later one of the two worktrees, the saves of
# an agent in a third one, or the time until both agents can work?
# Three rounds in the same daemon, each with a commit of 5 files in one worktree and one of 40 files in the other:
#   1 two new worktrees, right after the first index. One question is asked in the first, and one in the second as soon as
#     that is answered. Nobody saves.
#   2 the same two get another commit. An agent in a third worktree saves at the moment when one of the two layers is finished,
#     because this is when the two newer versions treat a save differently. It does not save in between.
#   3 two more new worktrees with an agent in each: it asks every 20 seconds until its worktree is in use, then it saves, and
#     goes on with pauses of 10, 20 and 60 seconds until the other worktree is in use as well.
# A build that somebody asked for while it was in the queue is not stopped by a save elsewhere. The save itself does not wait:
# it is in the file and found by its name at once. But only after that build is its worktree served from a new layer, with
# all links and for all kinds of questions. After a commit in a worktree that is already in use, the old layers stay in use until
# the new one is ready. A plain question is answered from them and does not push that build, and every save elsewhere stops it, in
# all three versions. That is why the agent of round 2 saves only twice: in the first runs it went on saving after short pauses, and
# the later build never finished in the small project. This was changed before any number of the large project was known.
# Tested on every machine, one after the other, each with its own store: the commit below this branch's own one, the commit
# before it, and then v0.64.14, if there is time left. All of them index the same repository.
# Limits, written before the first run (tested commit against the commit before it, on the same machine):
#   1 round 1: a finished layer is in use at most 10 s later, for both worktrees, on every machine
#   2 rounds 1 and 2: the later worktree is in use at most 1.10 x as late (geometric mean), on no machine 1.30 x
#   3 round 2, all machines together: the time that the agent in the third worktree waits for its saves, added up, and its
#     longest wait are each at most 1.15 x + 2 s; the same for the time in which its worktree is not served with its newest
#     save yet. A layer that was already there when the save began does not count: it was built for the save before
#   4 round 3: the times until the first right answer of both agents, added up, and the times until the first save of both
#     is in the file, added up, are each at most 1.10 x (geometric mean)
# The commit before it has to show the fault, 30 s or more in round 1, on at least half of the machines; otherwise a pass
# proves nothing. Round 2 counts on a machine where the commit before it finished that round, and it needs two such machines.
# Reported, not judged: the later worktree in round 3, a finished layer that meets a save, and v0.64.14.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/load
mkdir -p "$work"
py=python3
go mod download
new=$(git rev-parse HEAD^) before=$(git rev-parse HEAD^^) old=v0.64.14
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
pair="$before $new"; [ $((${PART:-1} % 2)) = 0 ] && pair="$new $before"
for version in $pair $old; do
  git cat-file -e "$version^{commit}" || { echo "RESULT BAD $version is not there"; exit 1; }
done
echo "tested $new, before it $before; order: $pair $old; $(nproc) processors, $(df -h --output=avail "$work" | tail -1 | tr -d ' ') free"
cat > "$work/load.py" <<'PY'
import base64, gzip, itertools, json, math, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time

P = pathlib.Path
MINI = bool(os.environ.get('MINI'))
SIZES = (3, 8) if MINI else (5, 40)
# seconds: the daemon has to rest before a round, each round ends at the latest, an agent asks or saves again, pauses between
# the saves of an agent at work, a save counts as lost
QUIET = 6 if MINI else 45
LIMITS = (240, 120, 120) if MINI else (1200, 900, 900)
AGAIN, PAUSES, PATIENCE = (1, (1, 2, 3), 60) if MINI else (20, (10, 20, 60), 240)
ROUNDS = ('new worktrees', 'a commit in both, saves in a third one', 'new worktrees, agents at work')


def say(*a, **kw):
    print(*a, flush=True, **kw)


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
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        _, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 75)
        if 'error' in m:
            e = m['error']
            return 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e
        r = m['result']
        text = '\n'.join(c.get('text', '') for c in r.get('content', []))
        if r.get('isError'):
            return 'given up' if 'was abandoned' in text else 'error', text[:600]
        try:
            return 'ok', json.loads(text)
        except ValueError:
            return 'ok', text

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

    def rest(self, limit, quiet):
        """Waits until everything is indexed and the daemon has rested for a while; False if that takes too long."""
        start = rested = time.time()
        used, children = self.busy()
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(3)
            before, (used, now) = (used, children), self.busy()
            probe = self.control('probe') or {}
            # A child process counts when it is there twice in a row: a short git call every now and then is rest as well.
            if used - before[0] > .6 or (now and before[1]) or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            children = now
            if time.time() - rested > quiet:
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
    """Ten times a second, read-only from the daemon's store: the layers it builds and what each worktree is served from."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.store, self.stop, self.error, self.looks = str(d.root / 'store.sqlite'), threading.Event(), '', 0
        self.layers, self.routes, self.last, self.base = {}, [], {}, 0
        self.start()

    def run(self):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=5)
        while not self.stop.wait(.1):
            try:
                layers = db.execute('SELECT g.generation_id, g.generation_kind, g.state, g.tree_oid, g.error, c.root_path FROM view_generations g'
                                    ' LEFT JOIN checkouts c ON c.checkout_id = g.checkout_id').fetchall()
                routes = db.execute('SELECT c.root_path, r.state, g.tree_oid, coalesce(r.dirty_generation_id, 0) FROM checkout_routes r'
                                    ' JOIN checkouts c ON c.checkout_id = r.checkout_id LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id').fetchall()
                self.base = db.execute('SELECT coalesce(max(active_generation_id), 0) FROM dedicated_graphs').fetchone()[0]
            except sqlite3.Error as e:
                self.error = str(e)
                continue
            now = time.time()
            for number, kind, state, tree, error, path in layers:
                layer = self.layers.setdefault(number, {'kind': kind, 'where': P(path).name if path else '-', 'tree': tree, 'error': '', 'seen': now, 'states': {}})
                layer['states'].setdefault(state, now)
                layer['error'] = error or layer['error']
            for path, *route in routes:
                if self.last.get(path) != route:
                    self.last[path] = route
                    self.routes.append((now, path, *route))
            self.looks += 1
        db.close()

    def moments(self, tree, oid):
        """When a layer of this commit was finished, and when its worktree was served from it together with a working-tree layer; None: not yet."""
        done = [x['states']['ready'] for x in self.layers.copy().values() if x['kind'] == 'commit' and x['tree'] == oid and 'ready' in x['states']]
        used = [t for t, path, state, commit, changes in self.routes.copy() if path == str(tree) and commit == oid and state == 'active' and changes]
        return min(done, default=None), min(used, default=None)

    def served(self, tree, began, confirmed):
        """When this worktree was first served, after a save was confirmed, from a working-tree layer that was not there yet when the save began; None: not yet."""
        return next((t for t, path, state, commit, changes in self.routes.copy() if t > confirmed and path == str(tree) and state == 'active' and changes
                     and self.layers.get(changes, {}).get('seen', t) > began), None)


class Worktree(threading.Thread):
    """Wakes one worktree with a question and waits until the daemon answers in it from its commit."""

    def __init__(self, d, watch, tree, size, branch, since, limit, again=math.inf):
        super().__init__(daemon=True)
        self.d, self.watch, self.tree, self.size, self.since, self.limit, self.again = d, watch, tree, size, since, limit, again
        self.oid, self.function, self.caller = branch[:3]
        self.seen, self.answer, self.awake = {}, '', threading.Event()
        self.start()

    def run(self):
        session = Session(self.d, self.tree, self.tree.name)
        self.ask(session)
        self.awake.set()
        asked = time.time()
        # An answer can be right before the new layer is in use; the text search gets 30 s more than the other questions.
        while time.time() - self.since < self.limit:
            used = self.watch.moments(self.tree, self.oid)[1]
            if used:
                self.ask(session)
                if 'right' in self.seen and ('text' in self.seen or time.time() - used > 30):
                    break
            elif time.time() - asked > self.again:
                self.ask(session)
                asked = time.time()
            time.sleep(.5)
        session.close()

    def note(self, what):
        self.seen.setdefault(what, time.time() - self.since)

    def ask(self, session):
        outcome, body = session.tool('search', operation='symbols', query=self.function, output={'format': 'json'})
        hit = re.search(rf'"([^"]*)::{self.function}"', json.dumps(body)) if outcome == 'ok' else None
        if not hit:
            self.answer = f'search {outcome}: {json.dumps(body)[:260]}'
            return
        self.note('found')
        outcome, body = session.tool('search', operation='text', query=self.function, output={'format': 'json'})
        if outcome == 'ok' and f'func {self.function}(' in json.dumps(body):
            self.note('text')
        else:
            self.answer = f'text search {outcome}: {json.dumps(body)[:260]}'
        outcome, body = session.tool('relations', operation='callers', target={'symbol': f'{hit[1]}::{self.function}'}, options={'depth': 1, 'limit': 20},
                                     output={'format': 'json'})
        if outcome == 'ok' and re.search(rf'::{self.caller}\b', json.dumps(body)):
            self.note('right')
        else:
            self.answer = f'callers {outcome}: {json.dumps(body)[:260]}'

    def result(self):
        """Seconds since the commits."""
        ready, used = self.watch.moments(self.tree, self.oid)
        layers = [x for x in self.watch.layers.copy().values() if x['kind'] == 'commit' and x['tree'] == self.oid]
        return {'size': self.size, 'ready': ready and ready - self.since, 'used': used and used - self.since, 'layers': len(layers),
                'lost': sum('ready' not in x['states'] for x in layers), **self.seen}


class Agent(threading.Thread):
    """An agent at work: in each of its turns it saves a new function, and a second session looks for it by its name."""

    def __init__(self, d, tree, branch, turns, early=False):
        super().__init__(daemon=True)
        _, function, self.last, file = branch
        self.d, self.tree, self.path, self.turns = d, tree, tree / file, turns
        self.stem, self.n = function[:-1], 2
        self.saves, self.refusals, self.over, self.writer = [], {}, threading.Event(), None
        if early:
            self.open_sessions()

    def open_sessions(self):
        self.writer, self.reader = (Session(self.d, self.tree, f'{self.tree.name}-{x}') for x in ('writer', 'reader'))
        self.looking = threading.Thread(target=self.look, daemon=True)
        self.looking.start()

    def run(self):
        for _ in self.turns:
            if not self.writer:
                self.open_sessions()
            self.save()

    def save(self):
        """One save, tried again until it is in the file: an agent that is refused has to repeat it as well."""
        n, at, refused, name = self.n, time.time(), 0, f'{self.stem}{self.n}'
        text = f'func {name}() int {{\n\treturn {self.last}() + 1\n}}\n\n// editor state {n + 1}'
        while True:
            waited = time.time() - at
            outcome, body = self.writer.tool('edit', operation='file', target={'file': str(self.path)}, match=f'// editor state {n}', replacement=text)
            written = f'// editor state {n + 1}\n' in self.path.read_text(encoding='utf-8') + '\n'
            took = time.time() - at
            if outcome != 'ok' or not written:
                self.refusals.setdefault(outcome, str(body)[:300])
            if written or took > PATIENCE:
                break
            refused += 1
            time.sleep(.5)
        self.saves.append({'at': at, 'name': name, 'waited': waited, 'took': took, 'refused': refused, 'written': written})
        if written:
            self.n, self.last = n + 1, name

    def missing(self):
        return [x for x in self.saves.copy() if x['written'] and 'found' not in x]

    def look(self):
        """The newest save first: when it is there, the ones before it are there as well."""
        while not self.over.is_set():
            mine, hit = self.missing(), False
            for k in dict.fromkeys((len(mine) - 1, 0)) if mine else ():
                outcome, body = self.reader.tool('search', operation='symbols', query=mine[k]['name'], output={'format': 'json'})
                body = body.get('results', body) if isinstance(body, dict) else body
                if outcome == 'ok' and re.search(rf"::{mine[k]['name']}\b", json.dumps(body)):
                    now, hit = time.time(), True
                    for x in mine[:k + 1]:
                        x['found'] = now - x['at']
                    break
            if not hit:
                time.sleep(.2)

    def unserved(self, watch):
        """A save takes the worktree's layer out of use. It is served again as soon as the layer with this save is there."""
        for x in self.saves:
            again = watch.served(self.tree, x['at'] + x['waited'], x['at'] + x['took']) if x['written'] else None
            if again:
                x['served'] = again - x['at']
        return [x for x in self.saves if x['written'] and 'served' not in x]

    def finish(self, since, watch):
        """Waits for the last turn and until every save is found and served; returns the saves with their start in seconds since the commits."""
        self.join()
        start = time.time()
        while self.missing() + self.unserved(watch) and time.time() - start < PATIENCE:
            time.sleep(.2)
        self.over.set()
        if self.writer:
            self.looking.join()
            self.writer.close()
            self.reader.close()
        return [x | {'at': x['at'] - since} for x in self.saves]


def when_finished(watch, branches, end):
    """Turns of an agent in a third worktree: when the layer of one of these commits is finished."""
    left = {b[0] for b in branches}
    while left and not end.is_set():
        done = {x for x in left if watch.moments('', x)[0]}
        if done:
            left -= done
            yield
        time.sleep(.05)


def when_in_use(watch, tree, oid, end):
    """Turns of an agent: as soon as its worktree is served from this commit, and then with pauses until `end`."""
    while not watch.moments(tree, oid)[1]:
        if end.is_set():
            return
        time.sleep(.1)
    for k in itertools.count():
        yield
        if end.wait(PAUSES[k % len(PAUSES)]):
            return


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


def commit(d, tree, i, size, tag):
    """One commit with `size` changed files in this worktree; returns its tree, a new function, the function that calls it, and their file."""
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
    with open(tree / edited, 'a', encoding='utf-8', newline='\n') as f:
        f.write(f'\nfunc {function}() int {{\n\treturn 0\n}}\n\nfunc {caller}() int {{\n\treturn {function}() + 1\n}}\n\n// editor state 2\n')
    git(d, tree, 'add', '-A')
    git(d, tree, 'commit', '-q', '-m', 'the branch')
    changed = git(d, tree, 'diff', '--name-only', 'HEAD~1', 'HEAD').split()
    assert len(changed) == size, f'{len(changed)} changed files instead of {size}'
    return git(d, tree, 'rev-parse', 'HEAD^{tree}').strip(), function, caller, edited


def after(x):
    return 'never' if x is None else f'{x:.1f} s'


def percentile(xs, p):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, len(xs) * p // 100)] if xs else None


def race(d, watch, label, k, trees, tag, third=None):
    """One round: a commit in both worktrees, a question in each, and then wait until both of them are right."""
    base, seen, end, branches = watch.base, d.log.stat().st_size, threading.Event(), []
    agents = [Agent(d, *third, when_finished(watch, branches, end), early=True)] if third else []
    branches += [commit(d, t, i, size, tag) for i, (t, size) in enumerate(zip(trees, SIZES), 1)]
    since = time.time()
    if k == 2:
        agents = [Agent(d, t, b, when_in_use(watch, t, b[0], end)) for t, b in zip(trees, branches)]
    for a in agents:
        a.start()
    both = []
    for t, size, b in zip(trees, SIZES, branches):
        both.append(Worktree(d, watch, t, size, b, since, LIMITS[k], AGAIN if k == 2 else math.inf))
        both[-1].awake.wait(150)
    for w in both:
        w.join()
    end.set()
    saves = [a.finish(since, watch) for a in agents]
    with open(d.log, 'rb') as f:
        f.seek(seen)
        log = f.read().decode(errors='replace')
    r = {'version': label, 'round': ROUNDS[k], 'base': bool(base), 'worktrees': [w.result() for w in both], 'next': next_build(watch, branches), 'agents': saves,
         'took': time.time() - since, 'aside': log.count('yielded to interactive demand'), 'log': log.count('paused for WAL headroom'),
         'long': log.count('still waits for the wal reclaim')}
    report(r)
    for w in both:
        if w.answer and not {'right', 'text'} <= w.seen.keys():
            say(f'  {w.tree.name}, last answer that was not right: {w.answer}')
    for a in agents:
        for outcome, body in a.refusals.items():
            say(f'  a save in {a.tree.name} that was not confirmed at once, {outcome}: {body}')
    say('DATA', json.dumps(r, separators=(',', ':')))
    return r


def next_build(watch, branches):
    """Seconds from the first finished layer to the start of the other worktree's build: what the first one's last steps cost it."""
    mine = [[x['states'] for x in watch.layers.copy().values() if x['kind'] == 'commit' and x['tree'] == b[0]] for b in branches]
    done = [min((s['ready'] for s in states if 'ready' in s), default=math.inf) for states in mine]
    first = min(done)
    other = mine[1 - done.index(first)]
    return min((s['building'] - first for s in other if s.get('building', 0) > first - .3), default=None)


def gap(w):
    return None if w['ready'] is None or w['used'] is None else w['used'] - w['ready']


def later(r):
    """When the later one of the two worktrees was in use; the limit of the round if that did not happen."""
    used = [w['used'] for w in r['worktrees']]
    return LIMITS[ROUNDS.index(r['round'])] if None in used else max(used)


def first_saves(r):
    """Per agent, the time from the commits until its first save was in the file; the limit of the round if there is none."""
    return [next((x['at'] + x['took'] for x in saves if x['written']), LIMITS[ROUNDS.index(r['round'])]) for saves in r['agents']]


def first_answers(r):
    """Per worktree, the time from the commits until the new function and its caller were found; the limit if that did not happen."""
    return [w.get('right') or LIMITS[ROUNDS.index(r['round'])] for w in r['worktrees']]


def behind(saves):
    """The stretches of time in which the worktree was not served with its newest save yet, in seconds."""
    stretches = []
    for x in saves:
        if x['written']:
            start, end = x['at'], x['at'] + x.get('served', PATIENCE)
            if stretches and start <= stretches[-1][1]:
                start, end = stretches[-1][0], max(end, stretches.pop()[1])
            stretches.append((start, end))
    return [end - start for start, end in stretches]


def spread(saves, what):
    xs = [x[what] for x in saves if x['written'] and what in x]
    return f'{after(percentile(xs, 50))} in the middle, longest {after(max(xs, default=None))}'


def report(r):
    saves = [x for s in r['agents'] for x in s]
    say(f"RESULT {r['version']} | {r['round']} | " + ' | '.join(
        f"{w['size']} files: layer finished after {after(w['ready'])}, in use after {after(w['used'])}" + ('' if gap(w) is None else f' = {gap(w):.1f} s later')
        + f", found {after(w.get('found'))}, text {after(w.get('text'))}, caller {after(w.get('right'))}" for w in r['worktrees'])
        + f" | next build started {'never' if r['next'] is None else format(r['next'], '.1f') + ' s'} after the first finished layer"
        + f" | layers started {sum(w['layers'] for w in r['worktrees'])}, lost {sum(w['lost'] for w in r['worktrees'])}, builds that stepped aside {r['aside']}"
        + f" | builds ended for the log {r['log']}, waits for it over 30 s {r['long']} | base published before: {'yes' if r['base'] else 'no'}"
        + (f" | {len(saves)} saves, {sum(not x['written'] for x in saves)} lost, {sum(x['refused'] > 0 for x in saves)} refused at first, in the file after {spread(saves, 'took')}"
           f", found by name after {spread(saves, 'found')}, served from a new layer after {spread(saves, 'served')}" if saves else '')
        + (f" | first save of each agent in the file after {' and '.join(after(x) for x in first_saves(r))}" if r['round'] == ROUNDS[2] else ''))


def compare(runs, new, before, old):
    """What this machine shows of the four limits."""
    cell = {(r['version'], ROUNDS.index(r['round'])): r for r in runs}
    there = [v for v in (new, before, old) if (v, 2) in cell]
    row = lambda value: ' | '.join(f"{ {new: 'tested', before: 'before'}.get(v, v)} {value(v)}" for v in there)
    gaps = lambda v, k: [gap(w) for w in cell[v, k]['worktrees']]
    listed = lambda xs: ' '.join('never' if x is None else f'{x:.1f}' for x in xs) + ' s'
    good = lambda ok: 'ok' if ok else 'BAD'
    say(f'RESULT {good(all(x is not None and x <= 10 for x in gaps(new, 0)))} 1: finished layers in use later, at most 10 s | {row(lambda v: listed(gaps(v, 0)))}')
    say(f'RESULT the commit before {"shows" if any(x is None or x >= 30 for x in gaps(before, 0)) else "does not show"} the fault here')
    counted = (0, 1)
    if any(w['used'] is None for w in cell[before, 1]['worktrees']):
        say('RESULT note: the commit before did not finish round 2, so that round does not count here')
        counted = (0,)
    ratios = [later(cell[new, k]) / later(cell[before, k]) for k in counted]
    say(f'RESULT {good(max(ratios) < 1.3)} 2: the later worktree, {" and ".join(f"{x:.2f} x" for x in ratios)} (all machines together at most 1.10 x) | '
        + row(lambda v: listed(later(cell[v, k]) for k in (0, 1))))
    waits = {v: [x['took'] for x in cell[v, 1]['agents'][0]] for v in there}
    say(f'RESULT 3: waits for the saves in the third worktree (judged for all machines together) | {row(lambda v: f"{listed(waits[v])} = {sum(waits[v]):.1f} s")}')
    late = {v: behind(cell[v, 1]['agents'][0]) for v in there}
    say(f'RESULT 3: that worktree not served with its newest save (judged for all machines together) | {row(lambda v: f"{listed(late[v])} = {sum(late[v]):.1f} s")}')
    say(f'RESULT   those layers in use later | {row(lambda v: listed(gaps(v, 1)))}')
    for name, times in (('first right answers', first_answers), ('first saves', first_saves)):
        total = {v: sum(times(cell[v, 2])) for v in there}
        say(f'RESULT 4: {name} of both agents added up, {total[new] / total[before]:.2f} x (all machines together at most 1.10 x) | '
            + row(lambda v: f'{listed(times(cell[v, 2]))} = {total[v]:.1f} s'))
    say(f'RESULT   the later worktree there, {later(cell[new, 2]) / later(cell[before, 2]):.2f} x | {row(lambda v: listed([later(cell[v, 2])]))}')


def pack(name, data):
    packed = base64.b64encode(gzip.compress(data)).decode()
    say(f'PACKED {name} {len(data)} {len(packed)}')
    for k in range(0, len(packed), 8000):
        say('GZ ' + packed[k:k + 8000])
    say('PACKED end')


def valid(runs, watch):
    """What the small project has to show before the large one starts, and what is only worth a note: rounds 1 and 3 do not need round 2."""
    wrong = {r['round']: [str(w) for w in r['worktrees'] if gap(w) is None or 'right' not in w] for r in runs}
    for r in runs[1:]:
        saves = [x for s in r['agents'] for x in s]
        if not saves or any('found' not in x for x in saves):
            wrong[r['round']].append(f'{len(saves)} saves, not all of them found')
        if not any('served' in x for x in saves):
            wrong[r['round']].append('no save was served from a new layer')
    note = [f'{ROUNDS[1]}: {x}' for x in wrong.pop(ROUNDS[1])]
    looks = [] if watch.looks > 50 else [f'only {watch.looks} looks into the store: {watch.error}']
    return [f'{name}: {x}' for name, xs in wrong.items() for x in xs] + looks, note


def main():
    root, binary, label, tag, results = P(sys.argv[2]).resolve() / 'run', *sys.argv[3:7]
    primary, trees = root / 'repo', [root / f'tree{i}' for i in range(1, 6)]
    root.mkdir(parents=True)
    d = Daemon(root, binary)
    git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    if MINI:
        git(d, primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
        git(d, primary, 'commit', '-q', '-m', 'small')
    for t in trees:
        git(d, primary, 'worktree', 'add', '-q', '-b', f'load-{t.name}', str(t), 'HEAD')
    start = time.time()
    r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(primary)], cwd=primary, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
    if r.returncode:
        d.fail('the repository could not be tracked')
    if not d.rest(5400, QUIET):
        d.fail('the first index did not come to rest')
    say(f'{label}: indexed after {time.time() - start:.0f} s (the last {QUIET} s of it at rest)')

    watch = Watch(d)
    runs = [race(d, watch, label, 0, trees[:2], tag + 'A')]
    branch = commit(d, trees[2], 3, 3, tag + 'W')
    # Twice: the second question lets this worktree move to a base that was published after the first one. Otherwise its first
    # save would do that, and round 2 would measure it.
    for turn in ('built', 'used again'):
        third = Worktree(d, watch, trees[2], 3, branch, time.time(), LIMITS[1])
        third.join()
        if 'right' not in third.seen:
            d.fail(f'the third worktree is not served: {third.answer}')
        say(f'  the third worktree, {turn}: right after {third.seen["right"]:.1f} s, everything at rest: {d.rest(60 if MINI else 900, QUIET)}, {time.time() - start:.0f} s after the start')
    runs.append(race(d, watch, label, 1, trees[:2], tag + 'B', (trees[2], branch)))
    say(f'  at rest: {d.rest(30 if MINI else 180, QUIET // 2)}')
    runs.append(race(d, watch, label, 2, trees[3:], tag + 'C'))
    watch.stop.set()
    watch.join()
    d.stop()
    say(f'{label}: all rounds done {time.time() - start:.0f} s after the start, last error of the reader: {watch.error or "none"}')

    for number, x in sorted(watch.layers.items()):
        say(f"  {number} {x['kind']} {x['where']} |", ', '.join(f'{state} {t - start:.1f}' for state, t in x['states'].items()), x['error'][:160])
    with open(results, 'a') as f:
        for r in runs:
            f.write(json.dumps(r) + '\n')
    wrong, note = valid(runs, watch) if MINI else ([], [])
    if note:
        say('RESULT note: the self-test did not see everything of round 2:', '; '.join(note)[:1500])
    if wrong:
        say('RESULT not valid: the self-test did not see everything:', '; '.join(wrong)[:1500])
        os._exit(1)
    if not MINI:
        pack(f'log-{label}', d.log.read_bytes()[-80_000_000:])


if __name__ == '__main__':
    if sys.argv[1] == 'compare':
        compare([json.loads(t) for t in open(sys.argv[2])], *sys.argv[3:6])
    else:
        main()
PY
for version in $pair $old; do
  dir=$work/$version; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$version" && (cd "$dir/src" && go mod download && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $version"; exit 1; }
  git worktree remove --force "$dir/src"
done
letter() { case $1 in "$new") echo N ;; "$before") echo P ;; *) echo O ;; esac; }
run() { # <small or large> <version>
  echo "######## $2: $1 project ($(date -u +%T), $((SECONDS / 60)) minutes after the start)"
  MINI=$([ "$1" = small ] && echo 1) "$py" "$work/load.py" run "$work/$1-$2" "$work/$2/gortex.exe" "$2" "${1^}$(letter "$2")" "$work/$1.jsonl"
  local result=$?
  rm -rf "${work:?}/$1-$2"
  return $result
}
compare() {
  echo "######## $1 project, compared"
  MINI=$([ "$1" = small ] && echo 1) "$py" "$work/load.py" compare "$work/$1.jsonl" "$new" "$before" "$old"
}
# The same steps in a small project first, so that a mistake of this script shows after a few minutes.
for version in $pair; do run small "$version" || { echo "RESULT BAD $version did not finish the small project"; exit 1; }; done
run small "$old" || { echo "RESULT note: $old did not finish the small project and is left out"; pair_only=yes; }
compare small
for version in $pair; do run large "$version" || { echo "RESULT BAD $version did not finish the large project"; exit 1; }; done
compare large
if [ -n "${pair_only:-}" ] || [ $SECONDS -gt $((108 * 60)) ]; then
  echo "RESULT note: no $old, $((SECONDS / 60)) minutes are over"
elif run large "$old"; then
  compare large
fi
echo "RESULT finished"
