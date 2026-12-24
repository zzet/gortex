#!/bin/bash
# A small project is indexed before a larger one. Until the statistics are measured again, SQLite plans with the numbers of the small one, and a refresh that was
# cut short leaves only some indexes measured. Which statements of a save turn in that state? With the commit under test and with its parent.
# Every save is one of four kinds (moved lines, rename, new function, deleted function) in a small and a large file. The driver notes time and steps per statement.
# The rule, fixed before the start: with the commit, in both states, the update of the line numbers takes at most 1 s per save, and the tests and the linter are green.
# How late a save ends and every other statement that turns are listed and decide nothing.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
bad=0
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
project=137d7a34c55fbf0129f9d00a1cfa6cd587e1294d
after=$(git rev-parse HEAD^)
before=2bd65d998b64f9b0aa82c94b075f1c6b1eb84879
work=${RUNNER_TEMP:-/tmp}/order
PY=python3 race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
mkdir -p "$work"
for c in $release $project $before; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "no commit $c"; exit 1; }; done
go mod download
say() { echo "== $(date -u +%T) $*"; }
step() { local n=$1; shift; say "$n"; if "$@"; then echo "OK   $n"; else echo "FAIL $n"; bad=1; fi; }
names() { echo "^($(grep -hoE '^func (Test[A-Za-z0-9_]+)' "$@" | awk '{print $2}' | sort -u | grep -v '^TestMain$' | paste -sd'|' -))\$"; }
# tests <label> <package> <timeout> <run pattern> [flags...]
tests() {
  local n=$1 p=$2 t=$3 r=$4; shift 4
  say "$n"
  go test ${race[@]+"${race[@]}"} -count=1 "$@" -timeout "$t" -run "$r" -json "$p" > out.json 2> err.txt
  local rc=$?
  $PY - "$n" "$rc" <<'PY'
import json, sys
label, rc = sys.argv[1], sys.argv[2]
status, out, took, other = {}, {}, {}, []
for line in open('out.json', encoding='utf-8', errors='replace'):
    try:
        e = json.loads(line)
    except ValueError:
        other.append(line.rstrip()); continue
    t = e.get('Test')
    if e.get('Action') == 'output':
        out.setdefault(t, []).append(e.get('Output', ''))
    elif t and e.get('Action') in ('pass', 'fail', 'skip'):
        if status.get(t) != 'fail':
            status[t] = e['Action']
        took[t] = max(took.get(t, 0), e.get('Elapsed', 0))
top = {t: s for t, s in status.items() if '/' not in t}
count = lambda s: sum(1 for v in top.values() if v == s)
print(f"{label}: exit {rc}, passed {count('pass')}, failed {count('fail')}, skipped {count('skip')}")
print('  longest: ' + ', '.join(f'{t} {took[t]:.1f} s' for t in sorted(top, key=took.get, reverse=True)[:6]))
show = lambda t, n: print(''.join(out.get(t, []))[-n:].encode('ascii', 'replace').decode())
for t, s in sorted(status.items()):
    if s == 'fail':
        print(f"--- FAILED {t}"); show(t, 6000)
for t in sorted((set(out) - {None}) - set(status)):
    print(f"--- NO RESULT {t}"); show(t, 3000)
if rc != '0':
    show(None, 6000)
    print('\n'.join(other)[-3000:].encode('ascii', 'replace').decode())
    print(open('err.txt', encoding='utf-8', errors='replace').read()[-6000:].encode('ascii', 'replace').decode())
PY
  if [ $rc = 0 ]; then echo "OK   $n"; else echo "FAIL $n"; bad=1; fi
}
pkg=internal/graph/store_sqlite
fmt() { local d; d=$(git diff --name-only --diff-filter=AM "$before" HEAD -- '*.go' | xargs gofmt -s -d); echo "$d"; [ -z "$d" ]; }
# The linter, in the version the CI uses.
lint() (
  dir=$(mktemp -d)
  version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
  name="golangci-lint-$version-linux-amd64"
  cd "$dir" || exit 1
  for a in "$name.tar.gz" "golangci-lint-$version-checksums.txt"; do
    curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$a" || exit 1
  done
  grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz" || exit 1
  cd "$OLDPWD" || exit 1
  GOMEMLIMIT=9GiB "$dir/$name/golangci-lint" run --timeout=15m ./$pkg/...
)


step "the package and its tests compile" go vet ./$pkg
[ $bad = 0 ] || { say "result: 1"; exit 1; }
tests "the tests of the commit, with race" ./$pkg 25m "$(names $pkg/file_replace_evict_test.go)"
cat > "$work/order.py" <<'PY'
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
        for d in ('home', 'tmp', 'samples'):
            (root / d).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GORTEX_ZZ_SAMPLES=str(root / 'samples'), GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'), **extra)
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[core]\n\tautocrlf = false\n\tlongpaths = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.log = root / 'stdout.txt'
        self.out = open(self.log, 'a')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite')], cwd=root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        start = time.time()
        while self.status() is None:
            if time.time() - start > 600 or self.p.poll() is not None:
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



import re, sqlite3

root, old, new, label, rounds = P(sys.argv[1]).resolve(), sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5])
project = os.environ['PROJECT']
FILES = ['internal/graph/store_sqlite/file_replace_evict.go', 'internal/graph/store_sqlite/store.go']
STORE, SQL = root / 'store.sqlite', root / 'sql.txt'
KEEPS = ('go.mod', 'internal/graph/store_sqlite')
FIRST = ('nodes', 'nodes_by_kind', 'nodes_by_file', 'nodes_by_generation', 'nodes_by_name')  # the fixed row and the first 4 of the 9 indexes, in the order of the refresh
LIMIT = 150
MARK = [0]  # where the notes of the current save begin


def tables(c):
    return [t for t in ('sqlite_stat1', 'sqlite_stat4') if c.execute('SELECT count(*) FROM sqlite_schema WHERE name = ?', (t,)).fetchone()[0]]


def measured():
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=60)
    try:
        return {t: sorted(c.execute(f'SELECT * FROM {t}').fetchall(), key=str) for t in tables(c)}
    finally:
        c.close()


def set_measured(rows):
    """Writes the rows and makes every connection of the daemon read them."""
    c = sqlite3.connect(STORE, timeout=120, isolation_level=None)
    c.execute('BEGIN IMMEDIATE')
    for t in tables(c):
        c.execute(f'DELETE FROM {t}')
        for r in rows.get(t, []):
            c.execute(f'INSERT INTO {t} VALUES ({",".join("?" * len(r))})', r)
    version = c.execute('PRAGMA schema_version').fetchone()[0]
    c.execute(f'PRAGMA schema_version = {version + 1}')
    c.execute('COMMIT')
    c.close()


def show(name, rows):
    say(f'  statistics {name}: ' + ', '.join(f'{i} {s}' for t, i, s in rows['sqlite_stat1'] if t in ('nodes', 'edges')))


def repo(path):
    git(d, path, 'add', '-A')
    git(d, path, 'commit', '-q', '-m', 'change')


def track(path):
    r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(path)], cwd=path, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
    if r.returncode:
        d.fail('the project could not be tracked')
    d.ready()


def statements():
    """What has run since the mark, by statement text."""
    found = {}
    with open(SQL, 'rb') as f:
        f.seek(MARK[0])
        for text in f:
            try:
                x = json.loads(text)
            except ValueError:
                continue
            key = re.sub(r'\?\d*(\s*,\s*\?\d*)+', '?..', re.sub(r'\s+', ' ', x['sql'])).strip()
            s = found.setdefault(key, {'seconds': 0, 'longest': 0, 'runs': 0, 'rows': 0, 'steps': 0, 'last': 0})
            for k in ('seconds', 'runs', 'rows', 'steps'):
                s[k] += x[k]
            s['longest'] = max(s['longest'], x['longest'])
            if x['seconds'] > .01:
                s['last'] = max(s['last'], x['at'] / 1000)
    return found


def rested(start):
    """Waits until the daemon has used no processor time for three seconds; says when the last statement ended."""
    quiet, (used, _) = time.time(), d.busy()
    while time.time() - start < LIMIT:
        time.sleep(.5)
        before, (used, _) = used, d.busy()
        if used - before > .1:
            quiet = time.time()
        if time.time() - quiet > 3:
            break
    return max([x['last'] for x in statements().values()] + [start]) - start


SAVES = []


def save(session, state, i, kind, n):
    f = FILES[i]
    path, text, name = large / f, (large / f).read_text(), f'NameT{i}V'
    v = int(re.search(rf'func {name}(\d+)\(\)', text)[1])
    named = lambda v: f'func {name}{v}() int {{\n\treturn 1\n}}\n\nfunc CallT{i}() int {{\n\treturn {name}{v}()\n}}\n'
    end_, added = f'// end T{i}\n', f'func NewT{i}() int {{\n\treturn CallT{i}()\n}}\n\n'
    match, replacement = {
        'moved lines': (f'// top T{i}\n', f'// moved: {state}, {n}\n// one more line\n// top T{i}\n'),
        'rename': (named(v), named(v + 1)),
        'new function': (end_, added + end_),
        'deleted function': (added + end_, end_),
    }[kind]
    if text.count(match) != 1:
        d.fail(f'RESULT BAD  {kind}: the text to replace is there {text.count(match)} times')
    MARK[0], start = SQL.stat().st_size, time.time()
    confirmed, outcome, body = session.tool('edit', operation='file', target={'file': str(path)}, match=match, replacement=replacement)
    if path.read_text() != text.replace(match, replacement):
        d.fail(f'RESULT BAD  {kind} was not written: {outcome} {str(body)[:600]}')
    ended = rested(start)
    ran = statements()
    say(f'SAVE {label} | {state} | {P(f).name} | {kind}, round {n} | confirmed {confirmed:.2f} s | last statement ended after {ended:.1f} s | {sum(x["seconds"] for x in ran.values()):.1f} s in statements')
    for sql, x in sorted(ran.items(), key=lambda x: -x[1]['seconds'])[:12]:
        if x['seconds'] >= .1:
            say(f'  {x["seconds"]:7.2f} s  {x["runs"]:6} runs, longest {x["longest"]:.2f} s, {x["rows"]} rows, {x["steps"] / 1e6:.2f} M steps | {sql[:330]}')
    SAVES.append({'state': state, 'file': P(f).name, 'kind': kind, 'round': n, 'confirmed': confirmed, 'end': ended, 'ran': ran})


root.mkdir(parents=True)
toy, large = root / 'toy', root / 'large'
d = Daemon(root, old)
toy.mkdir()
(toy / 'go.mod').write_text('module example.com/toy\n\ngo 1.24\n')
(toy / 'main.go').write_text('package main\n\nfunc main() {\n\tprintln(add(1, 2))\n}\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n')
git(d, toy, 'init', '-q')
repo(toy)
git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(large))
git(d, large, 'checkout', '-q', '--detach', project)
git(d, large, 'rm', '-q', '-r', '--', '.', *(f':!{x}' for x in KEEPS))
for i, f in enumerate(FILES):
    head, tail = (large / f).read_text().split('\n)\n', 1)  # after the imports
    (large / f).write_text(f'{head}\n)\n\n// top T{i}\n{tail}\nfunc NameT{i}V0() int {{\n\treturn 1\n}}\n\nfunc CallT{i}() int {{\n\treturn NameT{i}V0()\n}}\n\n// end T{i}\n')
repo(large)
track(toy)
d.stop()
d = Daemon(root, new, GORTEX_ZZ_SQL=str(SQL))
d.ready()
small = measured()
show('after the toy project', small)
start = time.time()
track(large)
say(f'  the second project was at rest after {time.time() - start - QUIET:.0f} s')
show('after the second project', measured())
for k in range(6):
    (large / 'README').write_text(f'{k}\n')
    repo(large)
    time.sleep(5)
    d.ready()
    full = measured()
    show(f'after commit {k + 1}', full)
    rows = {i: int(s.split()[0]) for t, i, s in full['sqlite_stat1'] if t in ('nodes', 'edges')}
    if min(rows['nodes_by_kind'], rows['nodes_stats_histogram'], rows['nodes_by_repo_kind'], rows['edges_by_kind'], rows['edges_by_from_line_kind']) > 10000:
        break
else:
    d.fail('RESULT BAD  the statistics were never measured completely')
c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True)
say('  the store holds', c.execute('SELECT count(*) FROM nodes').fetchone()[0], 'nodes and', c.execute('SELECT count(*) FROM edges').fetchone()[0], 'edges')
c.close()


def is_first(row):
    return row[0] == 'nodes' and row[1] in FIRST


half = {t: [r for r in full.get(t, []) if is_first(r)] + [r for r in small.get(t, []) if not is_first(r)] for t in set(full) | set(small)}
STATES = {'all measured': full, '4 of 9 node indexes measured': half, 'as after the toy project': small}
if label == 'before':
    del STATES['as after the toy project']
SQL.touch()
session = Session(d, large, 'editor')
for state, rows in STATES.items():
    set_measured(rows)
    show(f'set: {state}', measured())
    for n in range(1, rounds + 1):
        for kind in ('moved lines', 'rename', 'new function', 'deleted function'):
            for i in range(len(FILES)):
                if measured()['sqlite_stat1'] != sorted(rows['sqlite_stat1'], key=str):
                    say('  the daemon has measured again; the state is set once more')
                    set_measured(rows)
                save(session, state, i, kind, n)
session.close()
for f in (d.log, root / 'daemon.log'):
    for t in open(f, errors='replace') if f.exists() else ():
        if 'planner stats' in t:
            say('  log:', t.strip()[:300])
d.stop()
json.dump(SAVES, open(sys.argv[6], 'w', encoding='utf-8'))
PY
cat > "$work/judge.py" <<'PY'
import json, sys

before, after = (json.load(open(p, encoding='utf-8')) for p in sys.argv[1:3])
GOOD, HALF, TOY = 'all measured', '4 of 9 node indexes measured', 'as after the toy project'
bad = 0


def ends(saves, *place):
    return min(s['end'] for s in saves if (s['state'], s['file'], s['kind']) == place)


for name, saves in (('before', before), ('after', after)):
    places = sorted({(s['file'], s['kind']) for s in saves})
    for state in (HALF, TOY):
        if not any(s['state'] == state for s in saves):
            continue
        for file, kind in places:
            a, b = ends(saves, GOOD, file, kind), ends(saves, state, file, kind)
            slow = b > a * 1.5 + 2
            print(f"RESULT {'SLOW' if slow else 'fine'} | {name} | {state} | {file}, {kind}: the last statement ended after {b:.1f} s, with everything measured after {a:.1f} s")
        turned = {}
        for s in saves:
            if s['state'] != state:
                continue
            healthy = [g['ran'] for g in saves if (g['state'], g['file'], g['kind']) == (GOOD, s['file'], s['kind'])]
            for sql, x in s['ran'].items():
                good = max(ran.get(sql, {}).get('steps', 0) for ran in healthy)
                if x['seconds'] >= .1 and x['steps'] > 3 * good + 10000:
                    t = turned.setdefault(sql, {'seconds': 0, 'places': set()})
                    if x['seconds'] > t['seconds']:
                        t.update(seconds=x['seconds'], steps=x['steps'], good=good)
                    t['places'].add(f"{s['file']} {s['kind']}")
        print(f'TURNED {name} | {state} | {len(turned)} statements of 0.1 s or more with over three times the steps')
        for sql, t in sorted(turned.items(), key=lambda x: -x[1]['seconds']):
            print(f"TURNED   up to {t['seconds']:.2f} s, {t['steps'] / 1e6:.2f} M steps, {t['good'] / 1e6:.2f} M with everything measured | {'; '.join(sorted(t['places']))}\n           {sql[:900]}")
for s in after:
    if s['state'] != GOOD and s['kind'] == 'moved lines':
        moved = [x for sql, x in s['ran'].items() if sql.startswith('UPDATE nodes SET start_line')]
        seconds, runs = sum(x['seconds'] for x in moved), sum(x['runs'] for x in moved)
        red = seconds > 1 or not runs
        bad += red
        print(f"RESULT {'RED  ' if red else 'GREEN'} | after | {s['state']} | {s['file']}, round {s['round']}: the update of the line numbers took {seconds:.2f} s in {runs} runs")
sys.exit(bad > 0)
PY
# The driver, with a note of what every statement costs.
cp -r "$(go list -m -f '{{.Dir}}' modernc.org/sqlite)" "$work/sqlite"
chmod -R u+w "$work/sqlite"
cat > "$work/sqlite/zz_times.go" <<'GO'
package sqlite

import (
	"encoding/json"
	"os"
	"slices"
	"sync"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// Four times a second, while the file is there, the daemon writes down which statements ran since the last time:
// seconds, runs, the longest run, rows returned and steps of the virtual machine.
type zzCount struct {
	At      int64   `json:"at"`
	Seconds float64 `json:"seconds"`
	Longest float64 `json:"longest"`
	Runs    int     `json:"runs"`
	Rows    int     `json:"rows"`
	Steps   int64   `json:"steps"`
	SQL     string  `json:"sql"`
}

var (
	zzOn   = os.Getenv("GORTEX_ZZ_SQL") != "" && slices.Contains(os.Args, "daemon")
	zzMu   sync.Mutex
	zzOpen = map[uintptr]*zzCount{}
	zzSum  = map[string]*zzCount{}
)

func init() {
	if !zzOn {
		return
	}
	go func() {
		for {
			time.Sleep(250 * time.Millisecond)
			zzMu.Lock()
			sum := zzSum
			zzSum = map[string]*zzCount{}
			zzMu.Unlock()
			if len(sum) == 0 {
				continue
			}
			f, err := os.OpenFile(os.Getenv("GORTEX_ZZ_SQL"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				continue
			}
			var out []byte
			for sql, c := range sum {
				c.At, c.SQL = time.Now().UnixMilli(), sql[:min(len(sql), 4000)]
				line, _ := json.Marshal(c)
				out = append(append(out, line...), '\n')
			}
			_, _ = f.Write(out)
			_ = f.Close()
		}
	}()
}

func zzStep(tls *libc.TLS, pstmt uintptr) int32 {
	if !zzOn {
		return sqlite3.Xsqlite3_step(tls, pstmt)
	}
	begin := time.Now()
	rc := sqlite3.Xsqlite3_step(tls, pstmt)
	took := time.Since(begin).Seconds()
	zzMu.Lock()
	c := zzOpen[pstmt]
	if c == nil {
		c = &zzCount{}
		zzOpen[pstmt] = c
	}
	c.Seconds += took
	if rc == sqlite3.SQLITE_ROW {
		c.Rows++
	}
	zzMu.Unlock()
	if rc != sqlite3.SQLITE_ROW {
		zzEnd(tls, pstmt)
	}
	return rc
}

// zzEnd closes the run of a statement; a statement that isn't running is left alone.
func zzEnd(tls *libc.TLS, pstmt uintptr) {
	if !zzOn || pstmt == 0 {
		return
	}
	zzMu.Lock()
	c := zzOpen[pstmt]
	delete(zzOpen, pstmt)
	zzMu.Unlock()
	if c == nil {
		return
	}
	steps := int64(uint32(sqlite3.Xsqlite3_stmt_status(tls, pstmt, 4, 1))) // 4: SQLITE_STMTSTATUS_VM_STEP
	sql := libc.GoString(sqlite3.Xsqlite3_sql(tls, pstmt))
	zzMu.Lock()
	defer zzMu.Unlock()
	s := zzSum[sql]
	if s == nil {
		s = &zzCount{}
		zzSum[sql] = s
	}
	s.Seconds += c.Seconds
	s.Longest = max(s.Longest, c.Seconds)
	s.Runs++
	s.Rows += c.Rows
	s.Steps += steps
}
GO
$PY - "$work/sqlite" <<'PY' || { echo "RESULT BAD  the driver has changed"; exit 1; }
import pathlib, sys
d = pathlib.Path(sys.argv[1])
step, reset, end = ('sqlite3.Xsqlite3_%s(c.tls, pstmt)' % x for x in ('step', 'reset', 'finalize'))


def change(name, pairs):
    t = (d / name).read_text()
    for old, new in pairs:
        assert t.count(old) == 1, (name, old, t.count(old))
        t = t.replace(old, new)
    (d / name).write_text(t)


change('conn.go', [
    ('switch rc := ' + step + '; rc {', 'switch rc := zzStep(c.tls, pstmt); rc {'),
    ('\t\t' + reset + '\n', '\t\tzzEnd(c.tls, pstmt)\n\t\t' + reset + '\n'),
    ('\t\t\t' + end + '\n', '\t\t\tzzEnd(c.tls, pstmt)\n\t\t\t' + end + '\n'),
    ('\tif rc := ' + end + '; rc', '\tzzEnd(c.tls, pstmt)\n\tif rc := ' + end + '; rc'),
])
change('rows.go', [('\tif rc := ' + reset + '; rc', '\tzzEnd(c.tls, pstmt)\n\tif rc := ' + reset + '; rc')])
PY
build() { # <commit> <program>
	git worktree add -q --detach "$work/src-$2" "$1" || { echo "RESULT BAD  no worktree of $1"; exit 1; }
	[ "$2" = old ] || (cd "$work/src-$2" && go mod edit -replace "modernc.org/sqlite=$work/sqlite") || { echo "RESULT BAD  no other driver"; exit 1; }
	(cd "$work/src-$2" && go build -o "$work/$2" ./cmd/gortex) || { echo "RESULT BAD  $1 does not build"; exit 1; }
}
build $release old
build "$before" before
build "$after" after
export PROJECT=$project MINI=1
run() { # <version> <rounds>; every version has its own folder
	say "$1 the commit"
	$PY "$work/order.py" "$work/run-$1" "$work/old" "$work/$1" "$1" "$2" "$work/$1.json" || { echo "RESULT BAD  $1"; exit 1; }
}
run after 2
run before 1
say "comparison"
$PY "$work/judge.py" "$work/before.json" "$work/after.json" || bad=1
step "gofmt" fmt
step "the linter" lint
say "the whole package, without race"
if go test -count=1 -timeout 40m ./$pkg > whole.txt 2>&1; then tail -1 whole.txt; else grep -E '^(--- FAIL|FAIL|panic|ok)' whole.txt | head -40; bad=1; fi
say "result: $bad"
exit $bad
