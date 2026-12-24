#!/bin/bash
# An agent saves a new function in one linked worktree of a large repository every 15 to 20 seconds, while another linked worktree, with
# a commit of 40 files, is being built. How long does it take until a search finds the new function by its name, and what do the
# searches answer until then? v0.64.14 and the commit below this branch's own one, one after the other on the same machine, each
# with its own store; on every second machine in the other order.
# Why: in an earlier run on two machines (51622724214) such names were found after 54 to 125 s in the middle and 355 s at most, with
# two versions of the same day. v0.64.14 was not measured there. That run and 51647492956 ask for JSON. While a save is not indexed yet,
# such a search reads all files of the worktree. The usual coding agents get compact answers without asking, and for these the daemon does
# not read all files. So all sessions here give the client name of such an agent and ask for no format. Everything else is as in 51647492956.
#
# Rule, written on 24 December 2026 before the first run. It is applied to both machines together:
#   1 middle: the median time from the start of a save until its name is found. The geometric mean of both machines is at most
#     1.10 x that of v0.64.14, or at most 2 s above it.
#   2 longest: the longest of these times, with the same limit.
#   3 not found without a hint: the share of saves for which at least one search said that the name is not there, and did not say
#     that something may be missing, is at most as high as with v0.64.14, over both machines.
#   Judged are the saves that began before the other worktree was in use. A name that was never found counts with the time that was
#   waited for it. A hint is a field in the answer or beside it that says not exact, not complete, or names what may be missing.
#   Valid only if each version has at least 10 such saves on each machine, and if both found the same in Go's build cache.
# Reported, not judged: refusals, searches that ran into a limit, the time until the save is in the file and until the worktree is
# served from a new layer, how long the other build takes, and how many searches there were.
#
# Steps for each version: first index, everything at rest; a commit of 5 files in worktree 1, a question there, rest, once more a
# question, so that it is in use on a published base; then the commit in worktree 2 and a question there every 20 s, and at the same moment the
# first save in worktree 1. It ends when worktree 2 is in use, after at least 15 and at most 30 saves. One difference from the earlier run: there both
# commits were made at once, and v0.64.14 can then put worktree 1 into use only after the build of worktree 2, so no save would fall into it.
# Both versions change the same files with texts of the same length. The names differ, so that neither one finds Go packages or
# results of the other. What is there before the commits is compiled for all checkouts before the first version starts.
# The one search session asks for the newest missing name, then for the oldest one, without a pause while names are found and with 0.2 s
# after a miss. If the newest is found, the older ones count as found too, because they are in the same state of the file; at the end every name is asked for once more.
# Stacks of the daemon: 100 and 200 s after the commit in worktree 2, and up to six times while a search takes more than 3 s.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/load
mkdir -p "$work"
py=python3
go mod download
new=$(git rev-parse HEAD^) old=v0.64.14
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
order="$old $new"; [ $((${PART:-1} % 2)) = 0 ] && order="$new $old"
for version in $order; do
  git cat-file -e "$version^{commit}" || { echo "RESULT BAD $version is not there"; exit 1; }
done
echo "tested $new; order: $order; $(nproc) processors, $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(df -h --output=avail "$work" | tail -1 | tr -d ' ') free"
cat > "$work/load.py" <<'PY'
import base64, gzip, json, math, os, pathlib, queue, re, shutil, socket, sqlite3, statistics, subprocess, sys, threading, time, urllib.request

P = pathlib.Path
MINI = bool(os.environ.get('MINI'))
SIZES = (3, 8) if MINI else (5, 40)
# seconds: the daemon has to rest before a step, a worktree is waited for, the other worktree is asked again, pauses between the starts of
# the saves, a save counts as lost, names are waited for after the last save, stacks after the commit, a search counts as slow
QUIET, LIMIT = (6, 240) if MINI else (45, 1500)
AGAIN, PAUSES, PATIENCE = (1, (1.5, 2), 60) if MINI else (20, (15, 20), 240)
LAST = 60 if MINI else 300
STACKS, SLOW = ((1, 3), 1) if MINI else ((100, 200), 3)
FEWEST, MOST, ENOUGH = (6, 10, 1) if MINI else (15, 30, 10)
PORT = 16061


def say(*a, **kw):
    print(*a, flush=True, **kw)


def flat(body):
    return body if isinstance(body, str) else json.dumps(body)


def header(body):
    """The fields in the first line of a compact answer, and a line that says that something is pending."""
    if not isinstance(body, str):
        return body
    first, found = body.split('\n', 1)[0], {}
    if first.startswith('GCX'):
        found = {k: {'true': True, 'false': False}.get(v, v) for k, _, v in (x.partition('=') for x in first.split(' ')[1:])}
    line = re.search(r'(?m)^(?:# )?(\w+): (?!projected)(\w+) \(\d+ files\)', body)
    if line:
        found.setdefault('graph_freshness', line[2])
    if 'pending_file_count' in found and found['pending_file_count'] == '0':
        del found['pending_file_count']
    return found


class Session:
    """One agent: its own `gortex mcp` process, started in its worktree."""

    def __init__(self, daemon, cwd, name):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.errors = open(daemon.root / f'{name}.err', 'a')
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=self.errors, text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        _, m = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'vscode', 'version': '1'}}, 180)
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
        return self.call(name, **arguments)[:2]

    def call(self, name, **arguments):
        """(outcome, body, envelope): outcome is ok, given up, busy or error."""
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        _, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 75)
        if 'error' in m:
            e = m['error']
            return 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e, {}
        r = m['result']
        text = '\n'.join(c.get('text', '') for c in r.get('content', []))
        if r.get('isError'):
            return 'given up' if 'was abandoned' in text else 'error', text[:600], r.get('_meta') or {}
        try:
            return 'ok', json.loads(text), r.get('_meta') or {}
        except ValueError:
            return 'ok', text, r.get('_meta') or {}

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
        (root / 'home').parent.mkdir(parents=True, exist_ok=True)
        for folder in ('home', 'tmp'):
            (root / folder).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GORTEX_DAEMON_PPROF_ADDR=f'127.0.0.1:{PORT}', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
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

    def stacks(self):
        with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(f'http://127.0.0.1:{PORT}/debug/pprof/goroutine?debug=2', timeout=30) as r:
            return r.read().decode(errors='replace')

    def go_runs(self):
        """How many programs of Go's tool chain run below the daemon."""
        parent, name = {}, {}
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                front, rest = open(f'/proc/{x}/stat').read().rsplit(')', 1)
            except OSError:
                continue
            parent[int(x)], name[int(x)] = int(rest.split()[1]), front.split('(', 1)[1]
        count = 0
        for x in name:
            up = x
            while up in parent and up != self.p.pid:
                up = parent[up]
            count += up == self.p.pid and name[x] in ('go', 'compile', 'cgo', 'asm', 'link', 'gcc', 'cc1', 'as')
        return count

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
        outcome, body = session.tool('search', operation='symbols', query=self.function)
        hit = re.search(rf'([^\s"]+)::{self.function}\b', flat(body)) if outcome == 'ok' else None
        if not hit:
            self.answer = f'search {outcome}: {json.dumps(body)[:260]}'
            return
        self.note('found')
        outcome, body = session.tool('search', operation='text', query=self.function)
        if outcome == 'ok' and f'func {self.function}(' in flat(body):
            self.note('text')
        else:
            self.answer = f'text search {outcome}: {json.dumps(body)[:260]}'
        outcome, body = session.tool('relations', operation='callers', target={'symbol': f'{hit[1]}::{self.function}'}, options={'depth': 1, 'limit': 20})
        if outcome == 'ok' and re.search(rf'::{self.caller}\b', flat(body)):
            self.note('right')
        else:
            self.answer = f'callers {outcome}: {json.dumps(body)[:260]}'

    def result(self):
        """Seconds since the commits."""
        ready, used = self.watch.moments(self.tree, self.oid)
        layers = [x for x in self.watch.layers.copy().values() if x['kind'] == 'commit' and x['tree'] == self.oid]
        return {'size': self.size, 'ready': ready and ready - self.since, 'used': used and used - self.since, 'layers': len(layers),
                'lost': sum('ready' not in x['states'] for x in layers), **self.seen}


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


SAYS = ('fallback_reason', 'base_changed', 'stale', 'missing', 'index_frozen', 'worktree_mismatch', 'extractor_stale_langs', 'relations_pending', 'background_state',
        'warming', 'pending_file_count', 'data_state', 'incomplete', 'index_warning', 'stale_files', 'warmup_incomplete', 'graph_freshness')


def says(*places):
    """What an answer says about itself: whether it is exact and complete, and every warning."""
    said = {}
    for x in places:
        for y in (x, x.get('freshness')) if isinstance(x, dict) else ():
            for k, v in y.items() if isinstance(y, dict) else ():
                if k in ('exact', 'complete') or k in SAYS and v not in (None, False, '', 0, [], {}) and (k, v) != ('graph_freshness', 'fresh'):
                    said.setdefault(k, v if isinstance(v, (str, bool, int)) else 'yes')
    return {k: v for k, v in said.items() if not (k in ('exact', 'complete') and v is not False)}


def meaning(outcome, body, envelope, name):
    """(found, missing, hint, refused, limit or error; what it says about itself): "missing" is a name that is not there, without a word that something may be missing."""
    if outcome == 'ok':
        rows = body.get('results', body) if isinstance(body, dict) else body
        if re.search(rf'(?:::|func ){name}\b', flat(rows)):
            return 'found', ''
        own, all_ = says(header(body)), says(header(body), envelope)
        return 'hint' if all_ else 'missing', ' '.join(f'{k}={v}' for k, v in sorted(all_.items())) + (' (only beside the answer)' if all_ and not own else '')
    text = body if isinstance(body, str) else json.dumps(body)
    if outcome == 'given up' or 'deadline exceeded' in text:
        return 'limit', text[:200]
    waits = re.search(r'retry|try again|loading|rebuil|building|being built|restored|busy|not ready|pending|warm', text, re.I)
    return 'refused' if waits or outcome == 'busy' else 'error', text[:200]


class Agent:
    """Saves a new function every 15 to 20 seconds; a second session looks for it by its name. Every search is kept."""

    def __init__(self, d, watch, tree, branch):
        _, function, self.last, file = branch
        self.d, self.watch, self.tree, self.path, self.other, self.since = d, watch, tree, tree / file, '', 0
        self.stem, self.n, self.saves, self.calls, self.refusals = function[:-1], 2, [], [], {}
        self.examples, self.now, self.over = {}, None, threading.Event()
        self.writer, self.reader = (Session(d, tree, f'{tree.name}-{x}') for x in ('writer', 'reader'))
        self.looking = threading.Thread(target=self.look, daemon=True)
        self.looking.start()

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

    def layers(self):
        """Where both worktrees stand: route of this one, and the newest commit layer of the other one."""
        route = self.watch.last.get(str(self.tree))
        states = [s for x in self.watch.layers.copy().values() if x['kind'] == 'commit' and x['tree'] == self.other for s in list(x['states'])[-1:]]
        mine = 'no route' if route is None else route[0] + ('' if route[2] else ' without edits')
        return mine, states[-1] if states else 'not begun'

    def ask(self, name):
        start, stand, go = time.time(), self.layers(), self.d.go_runs()
        begun = time.time()
        self.now = begun
        outcome, body, envelope = self.reader.call('search', operation='symbols', query=name)
        self.now, end = None, time.time()
        what, note = meaning(outcome, body, envelope, name)
        self.calls.append({'name': name, 't': begun - self.since, 'd': end - begun, 'r': what, 'note': note, 'mine': stand[0], 'other': stand[1], 'go': go})
        if len(self.examples.setdefault((what, note), [])) < 1 and len(self.examples) < 12:
            self.examples[what, note].append(json.dumps([body, envelope])[:1500])
        return what == 'found', end

    def look(self):
        """The newest save first: when it is there, the ones before it are in the same state of the file."""
        while not self.over.is_set():
            mine, hit = self.missing(), False
            for k in dict.fromkeys((len(mine) - 1, 0)) if mine else ():
                hit, end = self.ask(mine[k]['name'])
                if hit:
                    for x in mine[:k + 1]:
                        x['found'] = end - x['at']
                    break
            if not hit:
                time.sleep(.2)

    def finish(self):
        """Waits until every name is found and every save is served from a layer, then asks for all names once more."""
        start = time.time()
        while time.time() - start < LAST:
            for x in self.saves:
                again = self.watch.served(self.tree, x['at'] + x['waited'], x['at'] + x['took']) if x['written'] else None
                if again:
                    x['served'] = again - x['at']
            if not self.missing() and all('served' in x for x in self.saves if x['written']):
                break
            time.sleep(.2)
        self.over.set()
        self.looking.join()
        end = time.time()
        for x in self.saves:
            x['until'] = x.get('found', end - x['at'])
        kept = len(self.calls)
        gone = [x['name'] for x in self.saves if x['written'] and not self.ask(x['name'])[0]]
        self.after = self.calls[kept:]
        del self.calls[kept:]
        self.writer.close()
        self.reader.close()
        return gone


class Stacks(threading.Thread):
    """Stacks of the daemon at two fixed moments, and while a search is slow."""

    def __init__(self, d, agent, since):
        super().__init__(daemon=True)
        self.d, self.agent, self.since, self.got, self.over = d, agent, since, [], threading.Event()
        self.start()

    def run(self):
        due, last, slow = list(STACKS), None, 0
        while not self.over.wait(.2):
            now, asked, why = time.time(), self.agent.now, ''
            if due and now - self.since > due[0]:
                why = f'{due.pop(0)} s after the commit'
            elif asked and asked != last and now - asked > SLOW and slow < 6:
                last, slow, why = asked, slow + 1, f'a search takes more than {SLOW} s'
            if why:
                try:
                    text = self.d.stacks()
                except Exception as e:
                    text = f'no stacks: {type(e).__name__}: {e}'
                self.got.append((now - self.since, why, text))


def fill_go_cache(env, folders):
    """Compiles the Go packages of every checkout before the first version starts, with the command that both versions send to Go for their type check (the same
    flags, folder and environment). Otherwise the version that runs first compiles them all, and the second one finds the results on this machine."""
    begin = time.time()
    for folder in folders:
        nested = [str(folder / m) + '/...' for m in re.findall(r'(?m)^(?:replace\s+)?\s*\S+(?: v\S+)? => \./(\S+)$', (folder / 'go.mod').read_text(encoding='utf-8'))
                  if (folder / m / 'go.mod').is_file()]
        start = time.time()
        r = subprocess.run(['go', 'list', '-e', '-compiled=true', '-test=false', '-export=true', '-deps=true', '-find=false', '-buildvcs=false', '-pgo=off', '-trimpath',
                            '-f', '{{.ImportPath}}', '--', './...', *nested], cwd=folder, env={**env, 'PWD': str(folder)}, capture_output=True, text=True)
        say(f"filling Go's cache: {folder.name}: {time.time() - start:.1f} s, {len(r.stdout.splitlines())} packages, end code {r.returncode}")
        if r.returncode and not MINI:
            say("RESULT not valid: filling Go's cache failed:", r.stderr[-1500:])
            os._exit(1)
    os.sync()
    say(f"filling Go's cache took {time.time() - begin:.0f} s for {len(folders)} checkouts")


def log_lines(d, start):
    """(seconds since `start`, message) of the daemon's log"""
    for text in open(d.log, errors='replace'):
        try:
            o = json.loads(text)
        except ValueError:
            continue
        if isinstance(o, dict) and isinstance(o.get('ts'), (int, float)):
            yield o['ts'] - start, o


def first_loads(d):
    """How long this version waited for Go in its first check of each checkout, from its log."""
    where, found = '', {}
    for _, o in log_lines(d, 0):
        if o.get('scope') != 'full':
            continue
        if o['msg'] == 'go-types: package load starting':
            where = P(o.get('root', '')).name
        elif o['msg'] == 'go-types: package load done' and where:
            found.setdefault(where, float(o['elapsed']))
            where = ''
    return found


TOLD = re.compile(r'go-types: (?:checkout warm-up|package load)|shadow-swap decision|memory envelope released|yielded|slow build admission|abandon|dedicated base|slow', re.I)


def base_commit(d, tree, branch):
    """The same start for each version: the committed state of the clone, on a new branch."""
    git(d, tree, 'checkout', '-q', '-f', '-B', branch, 'base')
    git(d, tree, 'clean', '-q', '-f', '-d')


def measure(root, version, binary, tag, primary, trees):
    d = Daemon(root / f'd{tag}', binary)
    for t in trees:
        base_commit(d, t, f'{t.name}-{tag}')
    start = time.time()
    r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(primary)], cwd=primary, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
    if r.returncode:
        d.fail('the repository could not be tracked')
    if not d.rest(2400, QUIET):
        d.fail('the first index did not come to rest')
    say(f'{version}: indexed after {time.time() - start:.0f} s (the last {QUIET} s of it at rest)')
    watch = Watch(d)
    branch = commit(d, trees[0], 1, SIZES[0], tag)
    # Twice: the second question lets this worktree move to a base that was published after the first one. Otherwise its first save would do that.
    for turn in ('built', 'used again'):
        w = Worktree(d, watch, trees[0], SIZES[0], branch, time.time(), LIMIT)
        w.join()
        if 'right' not in w.seen or watch.moments(trees[0], branch[0])[1] is None:
            d.fail(f'worktree 1 is not served: {w.answer}')
        say(f'  worktree 1, {turn}: right after {w.seen["right"]:.1f} s, everything at rest: {d.rest(60 if MINI else 900, QUIET)}, base published: {"yes" if watch.base else "no"}, {time.time() - start:.0f} s after the start')

    # The sessions are opened before the commit, so that the first save falls into the start of the build.
    agent = Agent(d, watch, trees[0], branch)
    second = commit(d, trees[1], 2, SIZES[1], tag)
    agent.other, agent.since = second[0], time.time()
    since = agent.since
    stacks = Stacks(d, agent, since)
    other = Worktree(d, watch, trees[1], SIZES[1], second, since, LIMIT, AGAIN)
    k = 0
    while True:
        turn = time.time()
        agent.save()
        k += 1
        if k >= MOST or k >= FEWEST and watch.moments(trees[1], second[0])[1]:
            break
        time.sleep(max(0, PAUSES[k % len(PAUSES)] - (time.time() - turn)))
    gone = agent.finish()
    stacks.over.set()
    stacks.join()
    if not MINI:
        other.limit = time.time() - since
    other.join()
    used = watch.moments(trees[1], second[0])[1]
    for x in agent.saves:
        x['during'] = used is None or x['at'] < used
    watch.stop.set()
    watch.join()
    told = [(round(t, 1), re.sub(r'^(?:go-types|indexer): ', '', o['msg'])[:70] + (f" {o['elapsed']:.0f} s" if isinstance(o.get('elapsed'), (int, float)) else '')) for t, o in log_lines(d, since) if t > -5 and TOLD.search(o['msg'])]
    loads = first_loads(d)
    d.stop()
    cell = {'version': version, 'saves': [x | {'at': x['at'] - since} for x in agent.saves], 'calls': agent.calls, 'gone': gone, 'other': other.result(), 'log': told[:400], 'loads': loads,
            'stacks': [(round(t, 1), why, text.count('\ngoroutine ') + text.startswith('goroutine ')) for t, why, text in stacks.got], 'looks': watch.looks}
    show(cell, agent)
    say(f'{version}: done {time.time() - start:.0f} s after the start, last error of the reader: {watch.error or "none"}')
    if not MINI:
        for t, why, text in stacks.got:
            pack(f'stacks-{tag}-{t:.0f}s ({why})', text.encode())
        pack(f'log-{version}', d.log.read_bytes()[-80_000_000:])
    shutil.rmtree(d.root)
    return cell


def judged(cell):
    return [x for x in cell['saves'] if x['during'] and x['written']]


def silent(cell):
    """Names for which a search said that they are not there, without a hint."""
    return {c['name'] for c in cell['calls'] if c['r'] == 'missing'}


KINDS = ('found', 'missing', 'hint', 'refused', 'limit', 'error')
WORDS = {'missing': 'not found without a hint', 'hint': 'not found with a hint', 'limit': 'time limit'}


def tally(calls):
    parts = []
    for r in KINDS:
        ds = [c['d'] for c in calls if c['r'] == r]
        if ds:
            beside = sum(c['r'] == r and c.get('note', '').endswith('beside the answer)') for c in calls)
            parts.append(f'{WORDS.get(r, r)} {len(ds)} (middle {statistics.median(ds):.2f} s, longest {max(ds):.1f} s' + (f', {beside} of them only beside the answer)' if beside else ')'))
    return ', '.join(parts) or 'no search'


def show(cell, agent):
    other = cell['other']
    say(f"RESULT {cell['version']} | the other worktree: layer finished after {after(other['ready'])}, in use after {after(other['used'])}, layers started {other['layers']}, lost {other['lost']}")
    for x in cell['saves']:
        mine = [c for c in cell['calls'] if c['name'] == x['name']]
        say(f"  save at {x['at']:6.1f} s{'' if x['during'] else ' (after the build)'} | in the file after {x['took']:.1f} s, refused {x['refused']} x | found after {after(x.get('found'))}, served after {after(x.get('served'))} | {tally(mine)}")
        # Every stretch of the same answers in the same situation, one after the other.
        rows = []
        for c in mine:
            key = (c['r'], c['mine'], c['other'], c['go'] > 0)
            if rows and rows[-1][0] == key:
                rows[-1][2:] = [c['t'] + c['d'], rows[-1][3] + 1]
            else:
                rows.append([key, c['t'], c['t'] + c['d'], 1])
        for (r, mine_, other_, go), a, b, n in rows[:12]:
            say(f'      {a:.1f} to {b:.1f} s: {n} x {WORDS.get(r, r)} | worktree 1 {mine_}, worktree 2 {other_}, Go {"runs" if go else "does not run"}')
    say(f'  all searches: {tally(cell["calls"])}')
    say(f'  asked once more at the end: {tally(agent.after)}, not there: {cell["gone"] or "none"}')
    for t, text in cell['log'][:80]:
        say(f'  log {t:7.1f} s {text}')
    for t, why, n in cell['stacks']:
        say(f'  stacks at {t:.1f} s, {why}: {n} goroutines')
    for (what, note), texts in agent.examples.items():
        if what != 'found':
            say(f'  example of "{WORDS.get(what, what)}" ({note[:200]}): {texts[0]}')
    for outcome, body in agent.refusals.items():
        say(f'  a save that was not confirmed at once, {outcome}: {body}')
    small = [[KINDS.index(c['r']), c['name'], round(c['t'], 2), round(c['d'], 3), c['mine'], c['other'], c['go'], c['note'][:300]] for c in cell['calls']]
    pack(f"searches-{cell['version']}", json.dumps(small).encode())


def judge(machines, old, new):
    """The rule. One machine alone only shows its numbers; two decide."""
    where = 'both machines' if len(machines) > 1 else 'this machine'
    decides = len(machines) > 1
    wrong = [f'{len(judged(m[v]))} saves of {v} during the build' for m in machines for v in (old, new) if len(judged(m[v])) < ENOUGH]
    for m in machines:
        a, b = (m[v]['loads'].get('repo') for v in (old, new))
        say(f"RESULT Go's cache | first check of the main checkout: {old} {after(a)}, tested {after(b)} | of the worktrees: "
            + ' / '.join(' '.join(f'{k} {s:.1f}' for k, s in m[v]['loads'].items() if k != 'repo') or 'none' for v in (old, new)) + ' s')
        if not MINI and (a is None or b is None or max(a, b) > 60 or max(a, b) > 30 and max(a, b) > 3 * min(a, b)):
            wrong.append("Go's cache was not the same or not filled")
    if wrong:
        say('RESULT not valid:', '; '.join(wrong))
        return
    good = lambda ok: ('PASSED' if ok else 'NOT PASSED') if decides else 'only this machine, ' + ('inside the limit' if ok else 'above the limit')
    for name, of in (('middle', statistics.median), ('longest', max)):
        a, b = ([max(of([x['until'] for x in judged(m[v])]), .01) for m in machines] for v in (old, new))
        x, y = (math.exp(statistics.fmean(map(math.log, z))) for z in (a, b))
        say(f"RESULT {good(y <= max(1.1 * x, x + 2))} | {where} | {name} time until the name is found: {old} {x:.1f} s, tested {y:.1f} s, {y / x:.2f} x, limit {max(1.1 * x, x + 2):.1f} s"
            f" | single: {' '.join(f'{z:.1f}' for z in a)} / {' '.join(f'{z:.1f}' for z in b)} s")
    share = {}
    for v in (old, new):
        saves = [(m[v], x) for m in machines for x in judged(m[v])]
        share[v] = sum(x['name'] in silent(c) for c, x in saves), len(saves)
    (p, q), (r, s) = share[old], share[new]
    say(f'RESULT {good(r * q <= p * s)} | {where} | saves whose name was once not found without a hint: {old} {p} of {q}, tested {r} of {s}')
    for v in (old, new):
        saves = [x for m in machines for x in judged(m[v])]
        say(f"RESULT reported | {where} | {v} | {len(saves)} saves during the build, never found {sum('found' not in x for x in saves)}, over 10 s {sum(x['until'] > 10 for x in saves)}, over 60 s {sum(x['until'] > 60 for x in saves)}"
            f" | in the file after at most {max(x['took'] for x in saves):.1f} s | served from a layer: middle {after(statistics.median([x.get('served', LAST) for x in saves]))}"
            f" | other worktree in use after {' and '.join(after(m[v]['other']['used']) for m in machines)}")
        say(f"RESULT reported | {where} | {v} | searches: {tally([c for m in machines for c in m[v]['calls']])}")


def pack(name, data):
    packed = base64.b64encode(gzip.compress(data)).decode()
    say(f'PACKED {name} {len(data)} {len(packed)}')
    for k in range(0, len(packed), 8000):
        say('GZ ' + packed[k:k + 8000])
    say('PACKED end')


def small_run_saw(cell):
    """What the small project has to show before the large one starts."""
    wrong = []
    if not cell['saves'] or any('found' not in x for x in cell['saves']):
        wrong.append(f"{len(cell['saves'])} saves, not all of them found")
    if not any('served' in x for x in cell['saves']):
        wrong.append('no save was served from a layer')
    if cell['other']['used'] is None:
        wrong.append('worktree 2 was not in use')
    if not cell['stacks'] or not all(n for _, _, n in cell['stacks']):
        wrong.append(f"stacks: {cell['stacks']}")
    if cell['looks'] < 50:
        wrong.append(f"only {cell['looks']} looks into the store")
    return wrong


def main():
    root = P(sys.argv[2]).resolve()
    versions = [(sys.argv[k], sys.argv[k + 1], sys.argv[k + 2]) for k in range(5, len(sys.argv), 3)]
    old, new = sys.argv[3:5]
    root.mkdir(parents=True)
    primary, trees = root / 'repo', [root / 'tree1', root / 'tree2']

    class Shell:
        env = dict(os.environ, GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
    (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
    d = Shell()
    git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    if MINI:
        git(d, primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
        git(d, primary, 'commit', '-q', '-m', 'small')
    git(d, primary, 'tag', 'base')
    for t in trees:
        git(d, primary, 'worktree', 'add', '-q', '-b', f'{t.name}-start', str(t), 'base')
    env = {k: v for k, v in os.environ.items() if not k.startswith(('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_'))}
    fill_go_cache(env, [primary, *trees])
    machine = {}
    for version, binary, tag in versions:
        say(f'---- {version}{" in the small project" if MINI else ""}')
        machine[version] = cell = measure(root, version, binary, tag, primary, trees)
        if MINI and small_run_saw(cell):
            say('RESULT not valid: the self-test did not see everything:', '; '.join(small_run_saw(cell))[:1500])
            os._exit(1)
    judge([machine], old, new)
    if not MINI:
        # For the rule over both machines: `load.py judge <log of part 1> <log of part 2>`
        keep = {v: {k: c[k] for k in ('version', 'saves', 'other', 'loads')} | {'calls': [{k: c_[k] for k in ('name', 'r', 'd', 'note')} for c_ in c['calls']]} for v, c in machine.items()}
        pack('machine', json.dumps({'old': old, 'new': new, 'cells': keep}).encode())


def unpack(path, wanted):
    """What `pack` printed under this name, from the log of a job."""
    rows, on = [], False
    for text in open(path, errors='replace'):
        text = re.sub(r'^\d{4}-\S+Z ', '', text.rstrip('\n'))
        if text.startswith('PACKED '):
            on = text.startswith(f'PACKED {wanted} ')
        elif on and text.startswith('GZ '):
            rows.append(text[3:])
    return gzip.decompress(base64.b64decode(''.join(rows)))


if __name__ == '__main__':
    if sys.argv[1] == 'judge':
        found = [json.loads(unpack(p, 'machine')) for p in sys.argv[2:]]
        judge([x['cells'] for x in found], found[0]['old'], found[0]['new'])
    else:
        main()
PY
for version in $order; do
  dir=$work/$version; mkdir -p "$dir"; start=$SECONDS
  git worktree add -q --detach "$dir/src" "$version" && (cd "$dir/src" && go mod download && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $version"; exit 1; }
  git worktree remove --force "$dir/src"
  echo "$version is built after $((SECONDS - start)) s"
done
args=()
for version in $order; do
  tag=N; [ "$version" = "$old" ] && tag=O
  args+=("$version" "$work/$version/gortex.exe" "$tag")
done
# The same steps in a small project first, so that a mistake of this script shows after a few minutes.
echo "######## small project ($(date -u +%T))"
MINI=1 "$py" "$work/load.py" run "$work/small" "$old" "$new" "${args[@]}" || { echo "RESULT BAD self-test"; exit 1; }
rm -rf "$work/small"
echo "######## large project ($(date -u +%T), $((SECONDS / 60)) minutes after the start)"
"$py" "$work/load.py" run "$work/large" "$old" "$new" "${args[@]}" || { echo "RESULT BAD the large project did not finish"; exit 1; }
echo "RESULT part ${PART:-1} is done after $((SECONDS / 60)) minutes"
