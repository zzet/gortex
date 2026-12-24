#!/usr/bin/env bash
# The same questions to the daemons of the next version (first parent or named below) and of its merge with pull request 2802, every
# answer compared in full. The next version is asked twice, on two copies, to see which answers differ by themselves.
# v0.64.14 indexes this repository and one of its dependencies; each side opens a copy of that store. Before the questions the same
# files are changed, committed, and changed in a worktree. The stored nodes and edges are compared as well, every column, by layer.
# Limit: no answer may differ that doesn't differ between the two runs of the next version.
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
QUIET = 6 if os.environ.get("MINI") else 30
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


import collections, hashlib, re, shutil, sqlite3

mode, work, repos = sys.argv[1], P(sys.argv[2]).resolve(), P(sys.argv[3]).resolve()
OLD, FOLLOWING, MERGED = (str(P(x).resolve()) for x in sys.argv[4:7])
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
    for g in S.values():
        for i in g:
            symbol(i)
    words = [nodes[i][1] for i in S['top_functions'][:10] + S['called'][:15] + S['types'][:10]] + ['store open', 'resolve cross file calls', 'worktree view generation', 'parse typescript interface',
             'write contention retry', 'contract boundary', 'http route handler', 'edge kinds', 'sqlite checkpoint', 'git blame', 'AnswersTop', 'scanPageRenamed']
    search = lambda view, w: add('search_symbols', view, query=w, limit=50, assist='off', max_bytes=0)
    for w in words:
        search('main', w)
    for w in ('func StubRest', 'INSERT INTO edges', 'TODO', 'unresolved::', 'context.WithTimeout'):
        add('search_text', query=w, limit=200)
    for f in rnd(sorted({nodes[i][2] for i in fn}), 25) + [seen + f for f in CHANGED]:
        add('get_file_summary', path=f, max_bytes=0)

    def contracts(view):
        for a in (dict(action='list'), dict(action='list', type='http'), dict(action='list', type='env'), dict(action='list', include_deps=True), dict(action='check')):
            add('contracts', view, limit=5000, max_bytes=0, **a)
    contracts('main')
    for k in ('hotspots', 'dead_code', 'cycles', 'health_score', 'bottlenecks', 'connectivity_health', 'resolution_outcomes', 'synthesizers'):
        add('analyze', kind=k, limit=500, max_bytes=0)
    stub = [i for i in nodes if i.endswith('stub.go::StubRest')]
    for view in ('worktree', 'ref'):
        for i in stub + S['top_functions'][:12] + S['called'][:20] + S['types'][:8]:
            symbol(i, view, False)
        for w in words[:20] + (['AnswersProbe'] if view == 'worktree' else []):
            search(view, w)
        contracts(view)
    say(f'  {len(Q)} questions:', ', '.join(f'{k} {v}' for k, v in collections.Counter(x['tool'] for x in Q).items()), '| groups', {k: len(v) for k, v in S.items()})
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
    for _ in range(300):
        time.sleep(2)
        _, outcome, body = s.tool('search_symbols', query='AnswersProbe', limit=5, format='json')
        if outcome == 'ok' and '::AnswersProbe' in json.dumps(body):
            break
    else:
        d.fail('RESULT BAD  the change in the worktree is not seen')
    s.close()
    d.ready()


def ask(d, Q, out):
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
    call(next(q for q in Q if q['view'] == 'ref'))  # the view of another commit is built when it is first asked for
    d.ready()
    call(next(q for q in Q if q['tool'] == 'analyze'))  # so is the analysis of the whole graph
    d.ready()
    begin, spent, again = time.time(), collections.Counter(), 0
    with open(out, 'w') as f:
        for q in Q:
            one = time.time()
            error, text, tries = call(q)
            spent[q['tool']] += time.time() - one
            again += tries
            f.write(json.dumps(dict(q, error=error, tries=tries, text=text)) + '\n')
    for s in S.values():
        s.close()
    say(f'  first answers after {begin - start:.0f} s, all {len(Q)} after {time.time() - begin:.0f} s;', ', '.join(f'{k} {v:.0f} s' for k, v in sorted(spent.items(), key=lambda x: -x[1])[:6]), '| asked again', again)


def rows(store):
    """Every node and edge row as text, all columns, by layer: a counter of digests for each."""
    c = sqlite3.connect(f'file:{store}?mode=ro', uri=True)
    columns = lambda t: [r[1] for r in c.execute(f'PRAGMA table_xinfo({t})')]
    edge = 'from_id,to_id,kind,file_path,line,confidence,confidence_label,origin,tier,cross_repo,is_unresolved,resolve_terminal,resolve_terminal_reason,semantic_source,meta'
    if 'from_key' in columns('edges'):
        edge = '(SELECT text FROM symbol_ids WHERE key = from_key),(SELECT text FROM symbol_ids WHERE key = to_key),kind,(SELECT text FROM edge_paths WHERE key = file_key),' + edge.split('file_path,')[1]
    node = ','.join(f'"{n}"' for n in sorted(r[1] for r in c.execute('PRAGMA table_info(nodes)')) if n != 'view_gen')
    out, text = {}, {}
    for table, what in (('nodes', node), ('edges', edge)):
        for i, (layer,) in enumerate(c.execute(f'SELECT DISTINCT view_gen FROM {table} ORDER BY 1').fetchall()):
            seen = collections.Counter()
            for r in c.execute(f'SELECT {what} FROM {table} WHERE view_gen = ?', (layer,)):
                seen[hashlib.blake2b(repr(r).encode('utf-8', 'surrogatepass'), digest_size=9).digest()] += 1
            out[table, i] = seen
    c.close()
    return out


def show_rows(store, table, wanted, side):
    c = sqlite3.connect(f'file:{store}?mode=ro', uri=True)
    keyed = any(r[1] == 'from_key' for r in c.execute('PRAGMA table_xinfo(edges)'))
    edge = 'from_id,to_id,kind,file_path,line,confidence,confidence_label,origin,tier,cross_repo,is_unresolved,resolve_terminal,resolve_terminal_reason,semantic_source,meta'
    if keyed:
        edge = '(SELECT text FROM symbol_ids WHERE key = from_key),(SELECT text FROM symbol_ids WHERE key = to_key),kind,(SELECT text FROM edge_paths WHERE key = file_key),' + edge.split('file_path,')[1]
    node = ','.join(f'"{n}"' for n in sorted(r[1] for r in c.execute('PRAGMA table_info(nodes)')) if n != 'view_gen')
    shown = 0
    for r in c.execute(f'SELECT {edge if table == "edges" else node} FROM {table}'):
        if hashlib.blake2b(repr(r).encode('utf-8', 'surrogatepass'), digest_size=9).digest() in wanted:
            say(f'     only in {side}:', repr(r)[:420])
            shown += 1
            if shown == 4:
                break
    c.close()


# --- the comparison of the answers
def parse(t):
    try:
        return json.loads(t)
    except ValueError:
        return t


def walk(x, p=()):
    if isinstance(x, dict):
        for k, v in x.items():
            yield from walk(v, p + (k,))
    elif isinstance(x, list):
        for v in x:
            yield from walk(v, p + ('[]',))
    else:
        yield '.'.join(p), x


def strip(x, V, p=()):
    if isinstance(x, dict):
        return {k: strip(v, V, p + (k,)) for k, v in x.items() if '.'.join(p + (k,)) not in V}
    return [strip(v, V, p + ('[]',)) for v in x] if isinstance(x, list) else x


def unordered(x):
    if isinstance(x, dict):
        return {k: unordered(v) for k, v in x.items()}
    return sorted((unordered(v) for v in x), key=C) if isinstance(x, list) else x


def first_difference(a, b, p=''):
    if type(a) is type(b) and isinstance(a, dict):
        for k in sorted(set(a) | set(b)):
            if k not in a or k not in b:
                return f'{p}.{k}: only on the {"right" if k not in a else "left"}: {C((b if k not in a else a)[k])[:200]}'
            if a[k] != b[k]:
                return first_difference(a[k], b[k], f'{p}.{k}')
    if type(a) is type(b) and isinstance(a, list):
        x, y = collections.Counter(map(C, a)), collections.Counter(map(C, b))
        left, right = list((x - y).elements()), list((y - x).elements())
        if left or right:
            return f'{p}[] ({len(a)}|{len(b)}): only left {len(left)} {left[:1]} | only right {len(right)} {right[:1]}'[:700]
        for i, (u, v) in enumerate(zip(a, b)):
            if u != v:
                return f'{p}[{i}] order: {C(u)[:120]} | {C(v)[:120]}'
    return f'{p}: {C(a)[:160]} | {C(b)[:160]}'


# a field is only left out if it names nothing: ids, names, files, lines and counts always stay
KEEP = re.compile(r'(^|\.)(id|name|file|file_path|path|line|start_line|end_line|kind|count|total\w*|from|to|symbol\w*|origin|tier|confidence\w*|signature)$')


def volatile(a, b):
    """Fields whose values differ between two runs of the same version, by tool."""
    V = collections.defaultdict(set)
    for n in a:
        x, y = parse(a[n]['text']), parse(b[n]['text'])
        if x == y or isinstance(x, str) or isinstance(y, str):
            continue
        gx, gy = collections.defaultdict(list), collections.defaultdict(list)
        for p, v in walk(x):
            gx[p].append(C(v))
        for p, v in walk(y):
            gy[p].append(C(v))
        for p in set(gx) | set(gy):
            if sorted(gx[p]) != sorted(gy[p]) and not KEEP.search(p):
                V[a[n]['tool']].add(p)
    return V


def compare(a, b, c, V):
    """a and c: two runs of the next version, b: the merge."""
    def clean(q):
        x = strip(parse(q['text']), V.get(q['tool'], ()))
        tag = x.pop('etag', None) if isinstance(x, dict) else None
        return x, tag  # a checksum of the whole answer: it only counts by itself if everything else is the same
    R, out = collections.Counter(), []
    for n in sorted(a):
        (x, ex), (y, ey), (z, ez) = clean(a[n]), clean(b[n]), clean(c[n])
        if a[n]['error'] != b[n]['error']:
            w = 'error on one side only' if a[n]['error'] == c[n]['error'] else 'differs, and so do two runs of the next version'
        elif x == y and (ex == ey or ex != ez):
            w = 'same'
        elif x == y:
            w = 'DIFFERENT'
        elif unordered(x) == unordered(y):
            w = 'other order, as between two runs of the next version' if x != z and unordered(x) == unordered(z) else 'ORDER DIFFERS'
        elif unordered(y) == unordered(z):
            w = 'same as the second run of the next version'
        elif unordered(x) != unordered(z):
            w = 'differs, and so do two runs of the next version'
        else:
            w = 'DIFFERENT'
        R[w] += 1
        if w not in ('same',):
            out.append((w, n, a[n]['view'], a[n]['tool'], json.dumps(a[n]['args'])[:150], first_difference(unordered(x), unordered(y)) if unordered(x) != unordered(y) else first_difference(x, y)))
    shown = collections.Counter()
    for o in sorted(out, key=lambda o: (o[0] not in ('DIFFERENT', 'error on one side only'), o[0] != 'ORDER DIFFERS', o[1])):
        shown[o[0], o[3]] += 1
        if shown[o[0], o[3]] <= (4 if o[0] in ('DIFFERENT', 'error on one side only', 'ORDER DIFFERS') else 1):
            say('  ', *o)
    return R


def main():
    sides = [('following', FOLLOWING), ('merged', MERGED), ('following again', FOLLOWING)]
    kept, Q = work / 'kept', None
    if mode == 'converted':
        fresh()
        d = Daemon(root, OLD)
        start = time.time()
        track(d)
        d.stop()
        say(f'  store of v0.64.14 after {time.time() - start - QUIET:.0f} s, {STORE.stat().st_size >> 20} MiB')
        for x in root.glob('d.*'):
            x.unlink()
        shutil.rmtree(kept, ignore_errors=True)
        root.rename(kept)
    answers, kinds = {}, {}
    for name, binary in sides:
        say(f"=== {name} {time.strftime('%T')}")
        if mode == 'converted':
            shutil.rmtree(root, ignore_errors=True)
            shutil.copytree(kept, root, symlinks=True)
        else:
            fresh()
        start = time.time()
        d = Daemon(root, binary, **FULL)
        say(f'  answers after {time.time() - start:.1f} s')
        d.ready() if mode == 'converted' else track(d)
        say(f'  at rest after {time.time() - start - QUIET:.0f} s; files: ' + ', '.join(f'{f.name} {f.stat().st_size >> 20} MiB' for f in sorted(root.glob('store.sqlite*'))))
        if Q is None:
            c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True)
            seen = next(i for i, in c.execute("SELECT file_path FROM nodes WHERE view_gen = 0 AND file_path LIKE '%internal/graph/stub.go'"))[:-len(CHANGED[0])]
            c.close()
            Q = questions(STORE, seen)
        edits(d)
        tree(d)
        ask(d, Q, work / f'{name}.jsonl')
        d.ready()
        d.stop()
        lost = sum(len(re.findall('reindex writer gate contended|warmup resolve failed', f.read_text(errors='replace'))) for f in (d.log, root / 'daemon.log') if f.exists())
        if lost:
            say(f'RESULT BAD  {name}: the daemon gave up writing links ({lost} lines in its log)')
        answers[name] = {q['n']: q for q in map(json.loads, open(work / f'{name}.jsonl'))}
        kinds[name] = rows(STORE)
        for f in root.glob('*.backup'):
            f.unlink()  # the copy that an upgrade keeps
        say(f'  free space: {shutil.disk_usage(work).free >> 30} GiB')
        for f in root.glob('store.sqlite*'):
            (work / name).mkdir(exist_ok=True)
            shutil.move(f, work / name / f.name)
        if name == 'merged':
            a, b = answers['following'], answers['merged']
            V = volatile(a, b)
            say('=== first comparison, without the second run of the next version; left out here:', {k: sorted(v) for k, v in V.items()})
            say('first result:', dict(compare(a, b, a, V)))
    a, b, c = (answers[n] for n, _ in sides)
    say('=== errors: ' + ', '.join(f'{n} {sum(q["error"] for q in answers[n].values())}' for n, _ in sides) + ' of', len(a))
    V = volatile(a, c)
    say('left out, because they differ between two runs of the next version:', {k: sorted(v) for k, v in V.items()})
    R = compare(a, b, c, V)
    say('answers:', dict(R))
    wrong = R['DIFFERENT'] + R['error on one side only']
    say(f"RESULT {'BAD' if wrong else 'ok '}  {mode} store: {R['same']} of {len(a)} answers identical, {wrong} different, {R['ORDER DIFFERS']} with another order, the rest differs between two runs of the next version too")
    for key in sorted(set().union(*(set(k) for k in kinds.values())), key=str):
        x, y, z = (kinds[n].get(key, collections.Counter()) for n, _ in sides)
        n = lambda u, v: sum((u - v).values())
        say(f'  {key[0]}, layer {key[1]}: rows {sum(x.values())} | {sum(y.values())} | {sum(z.values())}; next against merge: only {n(x, y)} and {n(y, x)}; next against next: only {n(x, z)} and {n(z, x)}')
        if n(x, y) + n(y, x):
            show_rows(work / 'following' / 'store.sqlite', key[0], set(x - y) - set(x - z), 'the next version')
            show_rows(work / 'merged' / 'store.sqlite', key[0], set(y - x) - set(z - x), 'the merge')
    sys.exit(bool(wrong))


main()
PY
build merged # first: it is the one that may not compile
build following; build release
git -C "$work/repos/project" branch -f older HEAD~3
mode=converted; [ "$PART" = 1 ] || mode=fresh
df -BG --output=avail "$work" | tail -1; date
python3 "$work/answers.py" $mode "$work/a" "$work/repos" "$work/release" "$work/following" "$work/merged" 2>&1 | cut -c1-900
r=${PIPESTATUS[0]}; date; exit "$r"
