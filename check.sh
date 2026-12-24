#!/bin/bash
# In the base that linked worktrees share, v0.64.14 (old) has other links of calls for Flask than the versions after it (parent, new). Which links
# are they, what do they lead to, which are right, and what do the tools show of them?
# part 1: Flask, main index and base, link by link   part 2: another Python project and a TypeScript project, main index only
set -uo pipefail
old=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 parent=fd48f8ebb69d24e6a87224dc62e393e9aa7466b7 new=$(git rev-parse HEAD^)
for c in $old $parent; do git cat-file -e "$c" 2> /dev/null || git fetch -q origin "$c" || { echo "RESULT BAD: no commit $c"; exit 1; }; done
W=/mnt/types
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2> /dev/null | tail -1 || echo 0)" ] && W=/types
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
export GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE) GOCACHE=$(go env GOCACHE)
case $PART in 1) order="old parent new" ;; *) order="old new" ;; esac
for v in $order; do
  git worktree add -q --detach $W/src-$v "${!v}" && (cd $W/src-$v && go build -trimpath -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD: $v does not build"; exit 1; }
done
export PART W
cat > $W/types.py <<'PY'
import json, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time

P, QUIET = pathlib.Path, 12
WAYS = ('Field', 'Result', 'Items', 'Global')


def say(*a):
    print(*a, flush=True)


def git(folder, *a):
    return subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=folder, check=True, capture_output=True, text=True).stdout


class Session:
    """One agent: its own `gortex mcp` process, started in its checkout."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        # Without GORTEX_TOOLS a session only has the short tool names (search, relations, ...).
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env={**daemon.env, 'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'types', 'version': '1'}}, 300)
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        listed = self.rpc('tools/list', {}, 300)
        names = {t['name'] for t in (listed.get('result') or {}).get('tools', [])}
        if not {'search_symbols', 'get_callers', 'get_test_targets'} <= names:
            say('RESULT BAD: the session does not have the tools that this check asks:', sorted(names)[:60] or json.dumps(listed)[:600])
            os._exit(1)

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

    def tool(self, name, **arguments):
        for _ in range(20):
            m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
            if 'result' in m and not m['result'].get('isError'):
                return '\n'.join(c.get('text', '') for c in m['result'].get('content') or [])
            if (m.get('error') or {}).get('code') in (-32700, -32600, -32601, -32602):
                say(f'RESULT BAD: the daemon does not know the call {name}:', json.dumps(m['error'])[:600])
                os._exit(1)
            time.sleep(1)
        return 'ERROR ' + json.dumps(m.get('error') or m['result'].get('content'))[:300]

    def finds(self, name):
        return re.search(rf'::{name}\b', self.tool('search_symbols', query=name, limit=5, format='json')) is not None

    def callers(self, target):
        """The functions with a link to the target, and the whole answer."""
        text, found = self.tool('get_callers', id=target, depth=1, limit=50, format='json'), {}
        try:
            todo = [json.loads(text)]
        except ValueError:
            return found, text
        while todo:
            x = todo.pop()
            if isinstance(x, dict):
                if x.get('to') == target and x.get('from'):
                    found[re.split('[.:]', x['from'])[-1]] = x.get('origin') or x.get('confidence_label') or '?'
                todo += x.values()
            elif isinstance(x, list):
                todo += x
        return found, text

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
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0')
        self.out = open(root / 'out.txt', 'a')

    def start(self, **more):
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env={**self.env, **more},
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT, start_new_session=True)
        begin = time.time()
        while self.control('status') is None:
            if time.time() - begin > 300 or self.p.poll() is not None:
                say('RESULT BAD: the daemon did not answer\n' + (self.root / 'out.txt').read_text(errors='replace')[-3000:])
                os._exit(1)
            time.sleep(.5)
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
                return
        say(f'  (not at rest after {limit} s)')

    def track(self, folder):
        r = subprocess.run([self.binary, 'track', '--loading-wait', '10m', str(folder)], cwd=folder, env=self.env, stdout=subprocess.DEVNULL, stderr=self.out)
        if r.returncode:
            say('RESULT BAD: could not be tracked')
            os._exit(1)
        self.rest()

    def starts(self):
        """The ids of the methods called start, by class."""
        db = sqlite3.connect(f'file:{self.root}/store.sqlite?mode=ro', uri=True, timeout=60)
        ids = {re.split('::', i)[-1].split('.')[0]: i for i, in db.execute("SELECT id FROM nodes WHERE view_gen = 0 AND name IN ('start', 'Start') AND kind IN ('method', 'function')")}
        db.close()
        return ids

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            os.killpg(self.p.pid, 9)
            self.p.wait()



def ask(session, name, **arguments):
    """One call, no repeats: 'no such symbol' is an answer here."""
    m = session.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': session.cwd}}, 120)
    if (m.get('error') or {}).get('code') in (-32700, -32600, -32601, -32602):
        say(f'RESULT BAD: the daemon does not know the call {name}:', json.dumps(m['error'])[:600])
        os._exit(1)
    r = m.get('result') or {}
    text = '\n'.join(c.get('text', '') for c in r.get('content') or [])
    return ('ERROR ' if r.get('isError') or 'result' not in m else '') + (text or json.dumps(m)[:300])


def kind_of(to, nodes):
    if to.startswith(('unresolved', 'app::unresolved')) or '::unresolved::' in to:
        return 'open'
    if to.startswith(('external-call::', 'ext::')):
        return 'package' if to in nodes else 'package without a node'
    if to.startswith(('dep::', 'stdlib::', 'external::', 'builtin::', 'module::')):
        return to.split('::')[0] + ' name'
    return 'project' if to in nodes and nodes[to][0] else 'node without a file' if to in nodes else 'missing'


class Links:
    """The links of one generation: (from, line, kind) -> {to: (origin, confidence)}."""

    def __init__(self, d, gen):
        db = sqlite3.connect(f'file:{d.root}/store.sqlite?mode=ro', uri=True, timeout=60)
        text = 'from_id' not in {c[1] for c in db.execute('PRAGMA table_info(edges)')}
        known = dict(db.execute('SELECT key, text FROM symbol_ids')) if text else {}
        self.gen = gen
        if gen is None:
            sizes = dict(db.execute('SELECT view_gen, count(*) FROM nodes GROUP BY 1'))
            self.gen = min((g for g in sizes if g and sizes[g] > sizes[0] / 2), default=None)
        self.nodes = {i: (f or '', a or 0, k) for i, f, a, k in db.execute('SELECT id, file_path, start_line, kind FROM nodes WHERE view_gen = ?', (self.gen,))}
        self.at, self.count, self.marks = {}, {}, {}
        for a, b, line, kind, origin, sure in db.execute(f"SELECT {'from_key, to_key' if text else 'from_id, to_id'}, line, kind, ifnull(origin, ''), ifnull(confidence, 0) FROM edges WHERE view_gen = ? AND kind IN ('calls', 'instantiates')", (self.gen,)):
            a, b = (known.get(a, ''), known.get(b, '')) if text else (a, b)
            self.at.setdefault((a, line, kind), {})[b] = (origin or 'no mark', round(sure, 2))
            c = kind_of(b, self.nodes)
            self.count[c] = self.count.get(c, 0) + 1
            if c != 'open':
                key = f'{c} {origin or "no mark"}'
                self.marks[key] = self.marks.get(key, 0) + 1
        db.close()

    def rows(self):
        return {(*k, to) for k, v in self.at.items() for to in v}

    def show(self, title):
        say(f'COUNT {title} (layer {self.gen}) | ' + ' '.join(f'{k}={v}' for k, v in sorted(self.count.items())))
        say(f'MARKS {title} | ' + ' '.join(f'{k}={v};' for k, v in sorted(self.marks.items())))


def compare(title, a, b):
    """What is in one and not in the other, by the kind of target; the changed places."""
    ra, rb = a.rows(), b.rows()
    gone, come = ra - rb, rb - ra
    by = {}
    for k in {x[:3] for x in gone | come}:
        was = ' + '.join(sorted({kind_of(t, a.nodes) for t in a.at.get(k, {}) if (*k, t) in gone})) or 'nothing'
        now = ' + '.join(sorted({kind_of(t, b.nodes) for t in b.at.get(k, {}) if (*k, t) in come})) or 'nothing'
        by.setdefault((was, now), []).append(k)
    # The same target, but a node of it or its mark is only on one side.
    same = {}
    for x in ra & rb:
        k, t = x[:3], x[3]
        was, now = f'{kind_of(t, a.nodes)} {a.at[k][t][0]}', f'{kind_of(t, b.nodes)} {b.at[k][t][0]}'
        if was != now:
            same.setdefault((was, now), []).append((*k, t))
    say(f'COMPARE {title} | links {len(ra)} and {len(rb)}, equal {len(ra & rb)}, only in the first {len(gone)}, only in the second {len(come)}')
    for (was, now), k in sorted(by.items(), key=lambda x: -len(x[1])):
        say(f'  OTHER TARGET {title} | {was} -> {now}: {len(k)} places')
    for (was, now), k in sorted(same.items(), key=lambda x: -len(x[1])):
        say(f'  SAME TARGET {title} | {was} -> {now}: {len(k)} links')
    return sorted(k for v in by.values() for k in v), sorted(x for v in same.values() for x in v)


def source(app, frm, line, nodes):
    f = (nodes.get(frm) or ('',))[0] or frm.split('::')[0]
    f = f.split('/', 1)[1] if f.startswith('app/') else f
    try:
        return f'{f}:{line}', (app / f).read_text(errors='replace').splitlines()[line - 1].strip()[:150]
    except (OSError, IndexError):
        return f'{f}:{line}', '?'


def shown(session, frm, to):
    """Whether the default answers of the tools have this link."""
    out = []
    for name, wanted, args in (('get_callers', frm, {'id': to, 'depth': 1}), ('find_usages', frm, {'id': to, 'limit': 0}), ('get_call_chain', to, {'id': frm, 'depth': 1})):
        text = ask(session, name, format='json', **args)
        if text.startswith('ERROR'):
            out.append(f'{name}=error')
            continue
        hidden = ''
        try:
            x = json.loads(text)
            hidden = ' '.join(f'{k}={v}' for k, v in x.items() if isinstance(v, (int, bool)) and re.search('possible|hidden|weak|text|specul|suppress|filtered|excluded', k) and v)
        except (ValueError, AttributeError):
            pass
        rows = [r for r in found(text) if (r.get('from'), r.get('to')) == (frm, to)]
        out.append(f"{name}={'yes' if rows else 'named' if json.dumps(wanted)[1:-1] in text else 'no'}" + (f" [{rows[0].get('origin') or rows[0].get('tier') or rows[0].get('confidence_label') or ''}]" if rows else '') + (f' ({hidden})' if hidden else ''))
    return ' '.join(out)


def found(text):
    try:
        todo = [json.loads(text)]
    except ValueError:
        return
    while todo:
        x = todo.pop()
        if isinstance(x, dict):
            if x.get('from') and x.get('to'):
                yield x
            todo += x.values()
        elif isinstance(x, list):
            todo += x


def every(rows, n):
    step = max(1, len(rows) // n)
    return rows[::step][:n]


def log(d):
    for name in ('daemon.log', 'out.txt'):
        text = (d.root / name).read_text(errors='replace') if (d.root / name).exists() else ''
        for line in [x for x in text.splitlines() if 'base source plan' in x or 'base copy' in x][:6]:
            say(f'      LOG {name}: ' + line[:420])


def open_project(version, root, url, tag, worktree):
    d = Daemon(root / 'a', str(where / f'gortex-{version}')).start()
    app = root / 'a' / 'app'
    subprocess.run(['git', 'clone', '-q', '--depth', '1', '--branch', tag, url, str(app)], check=True, stderr=subprocess.DEVNULL)
    git(app, 'checkout', '-q', '-b', 'work')
    d.track(app)
    d.app, d.wt, d.main, d.linked = app, root / 'a' / 'wt', None, None
    if worktree:
        git(app, 'worktree', 'add', '-q', '-b', 'saved', str(d.wt))
        d.linked = Session(d, d.wt)
        d.linked.finds('anything')
        d.rest()
        path = d.wt / 'src/flask/app.py'
        path.write_text(path.read_text() + '# saved\n')
        time.sleep(10)
        d.rest()
        d.main = Session(d, app)
        d.main.finds('anything')
        d.rest(120)
    return d


where = P(sys.argv[1])
versions = sys.argv[2:]
if os.environ['PART'] == '1':
    d = {v: open_project(v, where / f'flask-{v}', 'https://github.com/pallets/flask', '3.0.3', True) for v in versions}
    index, base = {v: Links(d[v], 0) for v in versions}, {v: Links(d[v], None) for v in versions}
    for v in versions:
        say(f'\n######## Flask, {v}')
        log(d[v])
        index[v].show(f'{v} main index')
        base[v].show(f'{v} base of the worktrees')
    say('\n######## compared')
    compare('old main index / new main index', index['old'], index['new'])
    compare('new main index / new base', index['new'], base['new'])
    compare('old main index / old base', index['old'], base['old'])
    compare('parent base / new base', base['parent'], base['new'])
    other, same = compare('old base / new base', base['old'], base['new'])
    say('\n######## examples: every n-th changed link of the base, v0.64.14 against now; the tools asked in the worktree')
    changed = sorted({(k, None) for k in other} | {(x[:3], x[3]) for x in same}, key=str)
    say(f'CHANGED {len(changed)} places')
    for n, (k, t) in enumerate(every(changed, 30), 1):
        at, text = source(d['new'].app, k[0], k[1], base['new'].nodes)
        say(f'EXAMPLE {n} | {at} | {text} | from {k[0].split("::", 1)[-1]} ({k[2]})')
        for v in ('old', 'new'):
            for to, mark in sorted(base[v].at.get(k, {}).items()):
                if t in (None, to):
                    say(f'    {v}: {to} | {kind_of(to, base[v].nodes)} | {mark[0]} {mark[1]} | worktree: {shown(d[v].linked, k[0], to)} | main checkout: {shown(d[v].main, k[0], to)}')
    say('\n######## guesses by name whose target is in the project, in the base now: every n-th')
    guesses = sorted((*k, to) for k, v in base['new'].at.items() for to, mark in v.items() if mark[0] == 'text_matched' and kind_of(to, base['new'].nodes) == 'project')
    say(f'GUESSES new {len(guesses)}; the same link also in the base of v0.64.14: {len(set(guesses) & base["old"].rows())}, in its main index: {len(set(guesses) & index["old"].rows())}')
    for n, (frm, line, kind, to) in enumerate(every(guesses, 30), 1):
        at, text = source(d['new'].app, frm, line, base['new'].nodes)
        say(f'GUESS {n} | {at} | {text} | from {frm.split("::", 1)[-1]} | to {to} | {base["new"].at[(frm, line, kind)][to][1]} | also in v0.64.14: {(frm, line, kind, to) in base["old"].rows()} | worktree: {shown(d["new"].linked, frm, to)}')
    for v in versions:
        d[v].linked.close(), d[v].main.close(), d[v].stop()
else:
    for name, url, tag in (('requests', 'https://github.com/psf/requests', 'v2.32.3'), ('zod', 'https://github.com/colinhacks/zod', 'v3.23.8')):
        got = {}
        for v in versions:
            d = open_project(v, where / f'{name}-{v}', url, tag, False)
            d.stop()
            got[v] = Links(d, 0)
            say(f'\n######## {name}, {v}')
            got[v].show(f'{name} {v} main index')
        other, same = compare(f'{name} old main index / new main index', got['old'], got['new'])
        for n, k in enumerate(every(other, 15), 1):
            at, text = source(d.app, k[0], k[1], got['new'].nodes)
            say(f'EXAMPLE {name} {n} | {at} | {text} | ' + ' | '.join(f'{v}: ' + ', '.join(f'{to} [{mark[0]}]' for to, mark in sorted(got[v].at.get(k, {}).items())) for v in versions))
say('RESULT done')
PY
python3 $W/types.py $W $order
