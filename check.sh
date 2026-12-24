#!/usr/bin/env bash
# The questions that the comparison of the answers left open, for one version per machine: parts 1 and 3 ask the next version, parts 2
# and 4 its merge with pull request 2802, so each version is asked on two machines. v0.64.14 indexes this repository and one of its
# dependencies, the tested version opens that store, the same files are changed, committed, and changed in a worktree. Then the
# questions, those in the worktree a second time once its type check is done. With every question in the worktree the state of its
# layers and of their type check is written down. The answers are printed packed (DATA lines) as soon as 20 of them are there, and
# are compared afterwards. Nothing is judged here.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
project=137d7a34c55fbf0129f9d00a1cfa6cd587e1294d
following=23c7e0ade304c4ccd070d52d0b3dc96ca43d3e26
merged=$(git rev-parse HEAD^)
for c in $release $project $following; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "no commit $c"; exit 1; }; done
git merge-base --is-ancestor "$following" "$merged" || { echo "RESULT BAD  $following is not in the tested commit"; exit 1; }
git log -1 --format='tested commit %H %s' "$merged"
work=${RUNNER_TEMP:-/tmp}/answers
df -BG --output=target,avail / /mnt "${RUNNER_TEMP:-/tmp}" 2>/dev/null
if [ "$(df -B1 --output=avail /mnt | tail -1)" -gt "$(df -B1 --output=avail "${RUNNER_TEMP:-/tmp}" | tail -1)" ]; then sudo mkdir -p /mnt/answers && sudo chown "$(id -u)" /mnt/answers && work=/mnt/answers/w; fi
side=following; [ $((PART % 2)) = 1 ] || side=merged; echo "part $PART asks $side"
mkdir -p "$work/repos"
go mod download
git clone -q --no-hardlinks . "$work/repos/project" && git -C "$work/repos/project" checkout -q -B work $project || exit 1
for m in github.com/spf13/cobra; do # a dependency as a repository of its own
	d=$(go list -m -f '{{.Dir}}' "$m") && [ -d "$d" ] || { echo "no folder for $m"; exit 1; }
	cp -r "$d" "$work/repos/${m##*/}" && chmod -R u+w "$work/repos/${m##*/}"
	(cd "$work/repos/${m##*/}" && git init -q && git add -A && git -c user.name=t -c user.email=t@example.invalid commit -q -m "$m") || exit 1
done
build() { # <side>
	git worktree add -q --detach "$work/src-$1" "${!1}" && (cd "$work/src-$1" && go build -o "$work/$1" ./cmd/gortex) || { echo "RESULT BAD  $1 does not build"; exit 1; }
}
cat > "$work/answers.py" <<'PY'
import collections, json, os, pathlib, queue, socket, subprocess, sys, threading, time

P, WINDOWS = pathlib.Path, os.name == 'nt'
QUIET = 15
MINI = bool(os.environ.get("MINI"))


def say(*a, **kw):
    print(*a, flush=True, **kw)


def percentile(xs, p):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, len(xs) * p // 100)] if xs else float('nan')


def line(name, xs):
    return f'{name}: {len(xs)} calls, p50 {percentile(xs, 50):.3f} s, p95 {percentile(xs, 95):.3f} s, p99 {percentile(xs, 99):.3f} s, longest {max(xs, default=float("nan")):.3f} s'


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
            sys.exit(f'{name}: no session: {m}')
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
        """(seconds, outcome, body): outcome is ok, given up, busy or error."""
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        seconds, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
        if 'error' in m:
            e = m['error']
            return seconds, 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e
        r = m['result']
        text = '\n'.join(c.get('text', '') for c in r.get('content', []))
        if r.get('isError'):
            return seconds, 'given up' if 'was abandoned' in text else 'error', text[:600]
        try:
            return seconds, 'ok', json.loads(text)
        except ValueError:
            return seconds, 'ok', text

    def changes(self):
        return self.tool('change', operation='detect', source={'scope': 'all'}, output={'format': 'json', 'max_bytes': 0})

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary, **extra):
        self.root, self.binary = root, binary
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'), **extra)
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[core]\n\tautocrlf = false\n\tlongpaths = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.log = root / 'stdout.txt'
        self.out = open(self.log, 'a')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite')], cwd=root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        start = time.time()
        while self.status() is None:
            if time.time() - start > 2400 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(1)

    def fail(self, why):
        say(why, '\n'.join(self.log.read_text(errors='replace').split('\n')[-25:]))
        sys.exit(1)

    def control(self, kind):
        if WINDOWS:
            return None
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

    def status(self):
        if not WINDOWS:
            return self.control('status')
        r = subprocess.run([self.binary, 'daemon', 'status', '--format', 'json'], cwd=self.root, env=self.env, capture_output=True, text=True, encoding='utf-8')
        try:
            return json.loads(r.stdout)
        except ValueError:
            return None

    def busy(self):
        """(processor seconds used so far, whether a child process runs)"""
        pid = self.p.pid
        if WINDOWS:
            ask = f"(Get-Process -Id {pid}).CPU; @(Get-CimInstance Win32_Process -Filter 'ParentProcessId={pid}').Count"
            r = subprocess.run(['powershell', '-NoProfile', '-Command', ask], capture_output=True, text=True).stdout.split()
            return (float(r[0].replace(',', '.')), int(r[1]) > 0) if len(r) == 2 else (0, True)
        ticks, children = 0, False
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid:
                ticks = int(f[11]) + int(f[12])
            children = children or (int(f[1]) == pid and f[0] != 'Z')
        return ticks / os.sysconf('SC_CLK_TCK'), children

    def ready(self, limit=5400, quiet=QUIET):
        """Waits until everything is indexed and the daemon has rested for a while."""
        start = rested = time.time()
        used, _ = self.busy()
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(3)
            before, (used, children) = used, self.busy()
            probe = {'ready': True, 'enriched': True} if WINDOWS else self.control('probe') or {}
            if used - before > .6 or children or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > quiet:
                return
        self.fail('not ready in time')

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(300)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.out.close()


def git(daemon, cwd, *a):
    return subprocess.run(['git', *a], cwd=cwd, env=daemon.env, check=True, capture_output=True, text=True, encoding='utf-8').stdout


import base64, collections, hashlib, lzma, re, shutil, sqlite3

work, repos, OLD, SIDE = (P(x).resolve() for x in sys.argv[1:5])
OLD, SIDE = str(OLD), str(SIDE)
root, PROJECT = work / 'root', work / 'root' / 'repos' / 'project'
STORE, TREE = root / 'store.sqlite', root / 'repos' / 'tree'
FULL = dict(GORTEX_TOOLS='full', GORTEX_TOOLS_MODE='defer')
C = lambda x: json.dumps(x, sort_keys=True, ensure_ascii=False)


def fresh():
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir(parents=True)
    shutil.copytree(repos, root / 'repos', symlinks=True)


def track(d):
    for r in sorted((root / 'repos').iterdir(), key=lambda r: (r.name == 'project', r.name)):
        p = subprocess.run([d.binary, 'track', '--loading-wait', '60m', str(r)], cwd=r, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
        if p.returncode:
            d.fail(f'RESULT BAD  {r.name} could not be tracked')
    d.ready()


def questions(store, seen):
    """The fixed list of questions, chosen from the graph of the next version before any side is asked."""
    c = sqlite3.connect(f'file:{store}?mode=ro', uri=True)
    q = lambda s, *a: c.execute(s, a).fetchall()
    key = lambda x: hashlib.sha256(('questions|' + x).encode()).hexdigest()
    nodes = {i: (k, n, f) for i, k, n, f in q('SELECT id, kind, name, file_path FROM nodes WHERE view_gen = 0')}
    count = lambda kinds: {t: n for t, n in q(f"SELECT to_id, count(*) FROM edges WHERE view_gen = 0 AND kind IN ({','.join('?' * len(kinds))}) GROUP BY to_id", *kinds) if t in nodes}
    calls, refs = count(['calls']), count(['references', 'typed_as', 'implements', 'instantiates', 'extends', 'uses_type'])
    c.close()
    outside = ('external', 'stdlib', 'dep::', 'ext::')
    own = lambda i: nodes[i][2] and not i.startswith(outside)
    fn = [i for i in nodes if nodes[i][0] in ('function', 'method') and own(i)]
    ty = [i for i in nodes if nodes[i][0] in ('type', 'interface', 'class', 'struct') and own(i)]
    top = lambda L, by, n: sorted(L, key=lambda i: (-by.get(i, 0), i))[:n]
    rnd = lambda L, n: sorted(L, key=key)[:n]
    S = dict(top_functions=top(fn, calls, 30), called=rnd([i for i in fn if 1 <= calls.get(i, 0) <= 50], 60), uncalled=rnd([i for i in fn if not calls.get(i)], 15),
             top_types=top(ty, refs, 15), types=rnd([i for i in ty if refs.get(i)], 20), outside=top([i for i in nodes if not own(i)], calls, 8),
             fields=rnd([i for i in nodes if nodes[i][0] == 'field' and refs.get(i)], 10))
    Q = []
    add = lambda tool, view='main', **a: Q.append(dict(n=len(Q), view=view, tool=tool, args=dict(a, format='json')))

    def symbol(i, view='main', deep=True):
        add('find_usages', view, id=i, limit=100000, max_bytes=0)
        add('get_callers', view, id=i, depth=2 if int(key(i)[:8], 16) % 3 == 0 else 1, limit=20000, max_bytes=0)
        add('explain_change_impact', view, ids=i, limit=20000, max_bytes=0)
        if not deep:
            return
        add('get_dependents', view, id=i, depth=1, limit=20000, max_bytes=0)
        add('get_dependencies', view, id=i, depth=1, limit=20000, max_bytes=0)
        if nodes[i][0] in ('function', 'method'):
            add('get_call_chain', view, id=i, depth=2, limit=20000, max_bytes=0)
        else:
            add('find_implementations', view, id=i, max_bytes=0)
            add('get_class_hierarchy', view, id=i, depth=3, max_bytes=0)
    stub = [i for i in nodes if i.endswith('stub.go::StubRest')]
    words = [nodes[i][1] for i in S['top_functions'][:10] + S['called'][:5]] + ['store open', 'resolve cross file calls', 'worktree view generation', 'parse typescript interface',
             'write contention retry', 'contract boundary', 'http route handler', 'edge kinds', 'sqlite checkpoint', 'git blame', 'AnswersTop', 'scanPageRenamed']
    for i in stub + S['top_functions'][:12] + S['called'][:6] + S['types'][:3]:
        symbol(i, 'worktree', False)
    for view in ('worktree', 'main'):
        for w in words:
            add('search_symbols', view, query=w, limit=50, assist='off', max_bytes=0)
        for a in (dict(action='list'), dict(action='list', type='env'), dict(action='list', include_deps=True)):
            add('contracts', view, limit=5000, max_bytes=0, **a)
    for i in S['top_functions'][:4]:
        symbol(i, 'main', False)
    for i in S['top_types'][:5]:
        add('get_dependents', id=i, depth=1, limit=20000, max_bytes=0)
        add('find_implementations', id=i, max_bytes=0)
        add('get_class_hierarchy', id=i, depth=3, max_bytes=0)
    for f in ('internal/parser/languages/elixir.go', 'internal/graph/store_sqlite/schema_version.go', 'internal/mcp/edit_acknowledgement.go'):
        add('get_file_summary', path=seen + f, max_bytes=0)
    for k in ('hotspots', 'cycles', 'health_score', 'bottlenecks'):
        add('analyze', kind=k, limit=500, max_bytes=0)
    say(f'  {len(Q)} questions:', ', '.join(f'{k} {v}' for k, v in collections.Counter(x['view'] + ' ' + x['tool'] for x in Q).items()))
    return Q


CHANGED = ['internal/graph/stub.go', 'internal/graph/store_sqlite/answers_new.go', 'internal/graph/store_sqlite/call_ancestors.go']


def edits(d):
    """The same changes for every side, one after the other: lines that move, a function that gets another name and gets it back, a file that goes, a new file, then a commit."""
    def after(path, change):
        f = PROJECT / path
        f.write_text(change(f.read_text()))
        time.sleep(2)
        d.ready(quiet=6)
    def new_first_function(t):
        head, tail = re.split(r'(?<=\n\))\n\n|(?<=\nimport "strings")\n\n', t, maxsplit=1)  # after the imports
        return f'{head}\n\nfunc AnswersTop(id string) string {{ return StubRest(id) }}\n\n{tail}'
    after(CHANGED[0], new_first_function)
    user = next(f for f in sorted((PROJECT / 'internal/graph/store_sqlite').glob('*.go')) if re.search(r'^func projectionJSON\(', f.read_text(), re.M)).relative_to(PROJECT)
    after(user, lambda t: t.replace('func projectionJSON(', 'func scanPageRenamed(', 1))
    (PROJECT / CHANGED[1]).write_text('package store_sqlite\n\n// AnswersReader reads.\ntype AnswersReader struct{ s *Store }\n\nfunc (r *AnswersReader) Read(files []string) (string, bool) { return projectionJSON(files) }\n\nfunc NewAnswersReader(s *Store) *AnswersReader { return &AnswersReader{s: s} }\n')
    time.sleep(2)
    d.ready(quiet=6)
    after(user, lambda t: t.replace('func scanPageRenamed(', 'func projectionJSON(', 1))
    (PROJECT / CHANGED[2]).unlink(missing_ok=True)
    time.sleep(2)
    d.ready(quiet=6)
    git(d, PROJECT, 'add', '-A')
    git(d, PROJECT, 'commit', '-q', '-m', 'change')
    time.sleep(5)
    d.ready()


def tree(d):
    git(d, PROJECT, 'worktree', 'add', '-q', '--detach', str(TREE), 'HEAD')
    s = Session(d, TREE, 'tree')
    s.tool('search_symbols', query='StubRest', limit=5)
    d.ready()
    f = TREE / 'internal/graph/stub.go'
    f.write_text(f.read_text() + '\nfunc AnswersProbe(id string) string { return StubRest(id) }\n')
    (TREE / 'internal/graph/answers_probe.go').write_text('package graph\n\ntype AnswersStore struct{ ids []string }\n\nfunc (s *AnswersStore) Add(id string) { s.ids = append(s.ids, AnswersProbe(id)) }\n\nfunc NewAnswersStore() *AnswersStore { s := &AnswersStore{}; s.Add("stub::x"); return s }\n')
    for gone in (TREE / 'internal/graph').glob('stub_test.go'):
        gone.unlink()
    changed = time.time()
    for _ in range(600):
        time.sleep(1)
        _, outcome, body = s.tool('search_symbols', query='AnswersProbe', limit=5, format='json')
        if outcome == 'ok' and '::AnswersProbe' in json.dumps(body):
            break
    else:
        d.fail('RESULT BAD  the change in the worktree is not seen')
    s.close()
    say(f'  the change in the worktree is seen {time.time() - changed:.1f} s after it was written, {time.strftime("%T")}')
    checked()
    d.ready()


def ask(d, Q, name):
    S = {view: Session(d, TREE if view == 'worktree' else PROJECT, view) for view in ('main', 'worktree', 'ref')}

    def call(q):
        a = dict(q['args'])
        if q['view'] == 'ref':
            a['view'] = {'kind': 'git_ref', 'value': 'refs/heads/older'}
        s = S[q['view']]
        for tries in range(200):
            _, m = s.rpc('tools/call', {'name': q['tool'], 'arguments': a, '_meta': {'cwd': s.cwd}}, 300)
            r = m.get('result') or {}
            error = 'error' in m or bool(r.get('isError'))
            text = '\n'.join(c.get('text', '') for c in r.get('content', [])) or json.dumps(m.get('error') or r)
            # an answer that says itself that it isn't final yet is asked for again
            later = re.search('retry after|building|incomplete|busy|please retry|retriable', text) if error else re.search('"graph_freshness": *"pending"|"analysis_pending"', text)
            if not later or tries >= (180 if '"analysis_pending"' in text or q['view'] == 'ref' else 20):
                return error, text, tries
            time.sleep(5 if tries > 3 else 1)
    start = time.time()
    if name == 'A':
        call(dict(next(q for q in Q if q['tool'] == 'find_usages'), view='ref'))  # the view of another commit is built when it is first asked for
        d.ready()
        call(next(q for q in Q if q['tool'] == 'analyze'))  # so is the analysis of the whole graph
        d.ready()
    data('state-' + name, state(STORE))
    begin, spent, out, last = time.time(), collections.Counter(), [], None
    again = errors = 0
    for k, q in enumerate(Q):
        now = typecheck() if q['view'] == 'worktree' else None
        if now and now != last:
            say(f'  pass {name}, question {k}, {time.strftime("%T")}: type check of the worktree {now["check"]}; {json.dumps(now)}')
            last = now
        one = time.time()
        error, text, tries = call(q)
        spent[q['tool']] += time.time() - one
        again, errors = again + tries, errors + error
        after = typecheck() if q['view'] == 'worktree' else None
        out.append(dict(q, error=error, tries=tries, text=text, at=round(one - begin, 1), took=round(time.time() - one, 2), before=now, after=after))
        if len(out) == 20 or k == len(Q) - 1:
            data(f'answers-{name}-{k:03d}', out)
            out = []
    for s in S.values():
        s.close()
    say(f'  pass {name}: first answers after {begin - start:.0f} s, all {len(Q)} after {time.time() - begin:.0f} s;', ', '.join(f'{k} {v:.0f} s' for k, v in sorted(spent.items(), key=lambda x: -x[1])[:6]),
        f'| asked again {again} | errors {errors}')


def data(name, value):
    """Packed into the log, to be compared with the other machines' answers."""
    b = base64.b64encode(lzma.compress(json.dumps(value, ensure_ascii=False).encode('utf-8', 'surrogatepass'), preset=4)).decode()
    parts = [b[i:i + 3000] for i in range(0, len(b), 3000)]
    for i, part in enumerate(parts):
        say(f'DATA {name} {i + 1}/{len(parts)} {part}')


def typecheck():
    """Which layers the worktree is served from, for which commit, and the state of the type check in each (graph.semantic)."""
    try:
        c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=20)
        try:
            who = c.execute("SELECT checkout_id, head_commit FROM checkouts WHERE root_path LIKE '%/repos/tree'").fetchone()
            if not who:
                return {'check': 'no worktree'}
            route = c.execute('SELECT commit_generation_id, dirty_generation_id, state FROM checkout_routes WHERE checkout_id = ?', who[:1]).fetchone() or (None, None, None)
            chain, g = [], route[1] or route[0]
            while g and len(chain) < 12:
                r = c.execute('SELECT generation_kind, state, provenance_commit_oid, base_generation_id FROM view_generations WHERE generation_id = ?', (g,)).fetchone()
                p = c.execute("SELECT state, reason FROM generation_producer_completeness WHERE view_gen = ? AND producer = 'graph.semantic'", (g,)).fetchone()
                if not r:
                    break
                chain.append([g, r[0], r[1], (r[2] or '')[:12], *(p or ('not declared', ''))])
                g = r[3]
            building = [list(r) for r in c.execute("SELECT generation_id, generation_kind, base_generation_id FROM view_generations WHERE checkout_id = ? AND state = 'building'", who[:1])]
            open_ = [i for i, x in enumerate(chain) if x[4] not in ('complete', 'not declared')]
            later = open_ and all(any(y[4] == 'complete' for y in chain[:i]) for i in open_)  # a later layer can bring it for the files of an earlier one
            return {'check': 'done' if not open_ else 'done by a later layer' if later else 'running' if building else 'waiting', 'head': who[1][:12], 'route': list(route), 'layers': chain, 'building': building}
        finally:
            c.close()
    except sqlite3.Error as e:
        return {'check': f'not readable: {e}'}


def checked(limit=420):
    """Waits until the type check of the worktree is done and says how long that took."""
    start, last = time.time(), None
    while time.time() - start < limit:
        now = typecheck()
        if now != last:
            say(f'  {time.strftime("%T")} {time.time() - start:.0f} s: type check of the worktree {now["check"]}; {json.dumps(now)}')
            last = now
        if now['check'].startswith('done'):
            return
        time.sleep(1)
    say(f'  the type check of the worktree was not done after {limit} s')


def state(store):
    """What the layers hold: rows by origin, the files of the small ones, every link to three much used methods, and the injected contract with two providers."""
    c = sqlite3.connect(f'file:{store}?mode=ro', uri=True, timeout=60)
    q = lambda s, *a: [list(r) for r in c.execute(s, a)]
    keyed = any(r[1] == 'from_key' for r in c.execute('PRAGMA table_xinfo(edges)'))
    path = '(SELECT text FROM edge_paths WHERE key = file_key)' if keyed else 'file_path'
    source = '(SELECT text FROM symbol_ids WHERE key = from_key)' if keyed else 'from_id'
    out = {'nodes': q('SELECT view_gen, count(*) FROM nodes GROUP BY 1'), 'edges': q('SELECT view_gen, origin, confidence_label, semantic_source, count(*) FROM edges GROUP BY 1, 2, 3, 4')}
    small = collections.Counter()
    for g, *_, n in out['edges']:
        small[g] += n
    out['files'] = {g: q(f'SELECT {path}, count(*) FROM edges WHERE view_gen = ? GROUP BY 1', g) for g in small if small[g] < 200000}
    ids = [i for i, in q("SELECT DISTINCT id FROM nodes WHERE id LIKE '%tsitter.go::Node.Type' OR id LIKE '%tsitter.go::Node.Content' OR id LIKE '%tsitter.go::Node.ChildByFieldName'")]
    target = 'to_key = (SELECT key FROM symbol_ids WHERE text = ?)' if keyed else 'to_id = ?'
    out['links'] = [[g, i, q(f'SELECT {source}, kind, {path}, line, confidence_label, origin, tier, semantic_source FROM edges WHERE view_gen = ? AND {target}', g, i)] for g in small for i in ids]
    out['contract'] = q("SELECT view_gen, id, kind, file_path, start_line FROM nodes WHERE id LIKE '%DATABASE_URL%' OR file_path LIKE '%nestjs/src/audit/audit.service.ts'")
    out['generations'] = q('SELECT * FROM view_generations')
    out['producers'] = q('SELECT * FROM generation_producer_completeness')
    c.close()
    return out


def main():
    fresh()
    d = Daemon(root, OLD)
    start = time.time()
    track(d)
    d.stop()
    say(f'  store of v0.64.14 after {time.time() - start:.0f} s, {STORE.stat().st_size >> 20} MiB, {time.strftime("%T")}')
    for x in root.glob('d.*'):
        x.unlink()
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True)
    seen = next(i for i, in c.execute("SELECT file_path FROM nodes WHERE view_gen = 0 AND file_path LIKE '%internal/graph/stub.go'"))[:-len(CHANGED[0])]
    c.close()
    Q = questions(STORE, seen)
    while not P(SIDE).exists():  # it is built in the meantime
        time.sleep(2)
    start = time.time()
    d = Daemon(root, SIDE, **FULL)
    say(f'  answers after {time.time() - start:.1f} s')
    d.ready()
    say(f'  at rest after {time.time() - start:.0f} s, {time.strftime("%T")}')
    edits(d)
    say(f'  changes done, {time.strftime("%T")}')
    tree(d)
    say(f'  worktree done, {time.strftime("%T")}, type check {json.dumps(typecheck())}')
    ask(d, Q, 'A')
    checked()
    d.ready()
    ask(d, [q for q in Q if q['view'] == 'worktree' or q['tool'] in ('search_symbols', 'contracts')], 'B')
    d.ready()
    say(f'  at the end: type check {json.dumps(typecheck())}')
    d.stop()
    logs = {f.name: f.read_text(errors='replace')[-6000000:] for f in (d.log, root / 'daemon.log') if f.exists()}
    lost = sum(len(re.findall('reindex writer gate contended|warmup resolve failed', t)) for t in logs.values())
    data('logs', logs)
    for t in logs.values():
        for one in re.findall('.*(?:edit delta enrichment|enrichment follow-up|type checker stage|enrichment pass preempted|enrichment starved).*', t)[-60:]:
            say('  log:', one[:420])
    say(f'RESULT done  {lost} given-up writes in the log, {time.strftime("%T")}')

main()
PY
build release
(nice -n 19 git worktree add -q --detach "$work/src-$side" "${!side}" && cd "$work/src-$side" && nice -n 19 go build -o "$work/$side.part" ./cmd/gortex && mv "$work/$side.part" "$work/$side" || { echo "RESULT BAD  $side does not build"; kill $$; }) &
git -C "$work/repos/project" branch -f older HEAD~3
df -BG --output=avail "$work" | tail -1; date
python3 "$work/answers.py" "$work/a" "$work/repos" "$work/release" "$work/$side" 2>&1
r=$?; date; exit "$r"
