#!/bin/bash
# How long a save takes in a store that was measured with a small first project, and in a normal one, with and without the index names in the statements of a save.
# Part 1: v0.64.14 indexes a project of two functions, then the version of the run opens the store and indexes a large project. Part 2: the large project only, in an empty store.
# Each part runs both versions twice on one machine: without, with, with, without. The rule, fixed before the start: no median is more than 10 % and 0.2 s above the one without the change.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
bad=0
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
base=edd433cb06f3dcbc8f687133d8fd4137b6c8ccaf
project=137d7a34c55fbf0129f9d00a1cfa6cd587e1294d
changed=$(git rev-parse HEAD)
work=${RUNNER_TEMP:-/tmp}/toy
mkdir -p "$work"
for c in $release $base $project; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "no commit $c"; exit 1; }; done
go mod download
say() { echo "== $(date -u +%T) $*"; }
cat > "$work/toy.py" <<'PY'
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


import re, shutil, sqlite3

root, old, new, label = P(sys.argv[1]).resolve(), sys.argv[2], sys.argv[3], sys.argv[4]
project = os.environ['PROJECT']
FILES = ['internal/graph/store_sqlite/file_replace_evict.go', 'internal/graph/store_sqlite/store.go']
STORE = root / 'store.sqlite'
LIMIT = 40 if MINI else 300
MINI_KEEPS = ('go.mod', 'internal/graph/store_sqlite')


def store(query, *args):
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=30)
    try:
        return c.execute(query, args).fetchall()
    finally:
        c.close()


RESULT = {'times': {}, 'plans': {}}


def record(when):
    rows = store("SELECT idx, stat FROM sqlite_stat1 WHERE tbl = 'edges' ORDER BY idx")
    say(f'  {when}: {store("SELECT count(*) FROM edges")[0][0]} edges; measured: ' + ', '.join(f'{i} {s}' for i, s in rows))


def repo(path):
    git(d, path, 'add', '-A')
    git(d, path, 'commit', '-q', '-m', 'change')


def track(path):
    start = time.time()
    r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(path)], cwd=path, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
    if r.returncode:
        d.fail('the project could not be tracked')
    usable = time.time() - start
    d.ready()
    return usable


def series(when, count):
    """Saves one after the other: each adds a function at the top of the file that calls the one before it, so every line below moves."""
    for f in FILES:
        s, path, kind = Session(d, large, 'editor'), large / f, 'T' + str(FILES.index(f))
        n = int(re.search(rf'// top {kind} (\d+)\n', path.read_text())[1])
        _, outcome, body = s.tool('search', operation='symbols', query=f'Top{kind}N{n - 1}', output={'format': 'json'})
        m = re.search(rf'"([^"]*)::Top{kind}N{n - 1}"', json.dumps(body))
        if not m:
            d.fail(f'RESULT BAD  Top{kind}N{n - 1} is not found: {outcome} {str(body)[:600]}')
        times = []
        for _ in range(count):
            start = time.time()
            text = f'func Top{kind}N{n}() int {{\n\treturn Top{kind}N{n - 1}() + 1\n}}\n\n// top {kind} {n + 1}'
            confirmed, outcome, body = s.tool('edit', operation='file', target={'file': str(path)}, match=f'// top {kind} {n}', replacement=text)
            if f'// top {kind} {n + 1}\n' not in path.read_text():
                d.fail(f'RESULT BAD  save {n} was not written: {outcome} {str(body)[:600]}')
            linked = None
            while time.time() - start < LIMIT:
                _, outcome, body = s.tool('relations', operation='callers', target={'symbol': f'{m[1]}::Top{kind}N{n - 1}'}, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
                if outcome == 'ok' and re.search(rf'::Top{kind}N{n}\b', json.dumps(body)):
                    linked = time.time() - start
                    break
                time.sleep(.1)
            times.append((confirmed, linked))
            n += 1
            if linked is None:
                break  # one save over the limit is enough
            time.sleep(2)
        s.close()
        edges = store('SELECT count(*) FROM edges WHERE file_path LIKE ?', '%' + f)[0][0] if 'file_path' in [c[1] for c in store('PRAGMA table_info(edges)')] else '?'
        RESULT['times'].setdefault(when, {})[P(f).name] = times
        seen = [x for _, x in times if x is not None]
        say(f'RESULT {label} | {"small" if MINI else "large"} project, {when} | {P(f).name}, {edges} edges | {len(times)} saves | confirmed p50 {percentile([c for c, _ in times], 50):.2f} s | links there after '
            + ' '.join('more than %d' % LIMIT if x is None else f'{x:.1f}' for _, x in times) + f' s, p50 {percentile(seen, 50):.1f}')
        d.ready(quiet=6)


root.mkdir(parents=True)
toy, large = root / 'toy', root / 'large'
NORMAL = bool(os.environ.get('NORMAL'))  # without the toy project: the version starts with an empty store
d = Daemon(root, new if NORMAL else old)
toy.mkdir()
(toy / 'go.mod').write_text('module example.com/toy\n\ngo 1.24\n')
(toy / 'main.go').write_text('package main\n\nfunc main() {\n\tprintln(add(1, 2))\n}\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n')
git(d, toy, 'init', '-q')
repo(toy)
git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(large))
git(d, large, 'checkout', '-q', '--detach', project)
if MINI:
    git(d, large, 'rm', '-q', '-r', '--', '.', *(f':!{x}' for x in MINI_KEEPS))
for i, f in enumerate(FILES):
    t = (large / f).read_text()
    head, tail = t.split('\n)\n', 1)  # after the imports
    (large / f).write_text(f'{head}\n)\n\nfunc TopT{i}N0() int {{\n\treturn 0\n}}\n\n// top T{i} 1\n{tail}')
repo(large)
if not NORMAL:
    track(toy)
    record('the toy project')
    d.stop()
    d = Daemon(root, new)
    d.ready()
    record('opened by this version')
start = time.time()
usable = track(large)
say(f'  the large project was usable after {usable:.0f} s, at rest after {time.time() - start - QUIET:.0f} s')
record('with the large project')
series('before the commit', 3 if MINI else 6)
repo(large)
time.sleep(5)
d.ready()
record('after the commit')
series('after the commit', 3 if MINI else 6)
for f in (d.log, root / 'daemon.log'):
    for t in open(f, errors='replace') if f.exists() else ():
        if 'planner stats' in t:
            say('  log:', t.strip()[:300])
d.stop()
json.dump(RESULT, open(sys.argv[5], 'w', encoding='utf-8'))
PY
cat > "$work/judge.py" <<'PY'
import json, sys

without, with_ = ([json.load(open(p, encoding='utf-8'))['times'] for p in names.split(',')] for names in sys.argv[1:3])
bad = 0
median = lambda xs: sorted(999 if x is None else x for x in xs)[len(xs) // 2]
for when in with_[0]:
    for name in with_[0][when]:
        for k, what in ((0, 'confirmed'), (1, 'links there')):
            new, old = ([t[k] for run in runs for t in run[when][name]] for runs in (with_, without))
            slower = median(new) > median(old) * 1.1 + .2
            bad += slower
            print(f"RESULT {'RED  ' if slower else 'GREEN'} | {sys.argv[3]}, {when} | {name}, {what}: median {median(new):.2f} s with the change, {median(old):.2f} s without;"
                  f" {len(new)} and {len(old)} saves, longest {max(999 if x is None else x for x in new):.2f} s and {max(999 if x is None else x for x in old):.2f} s")
sys.exit(bad > 0)
PY
export PROJECT=$project
build() { # <commit> <program>
	git worktree add -q --detach "$work/src-$2" "$1" && (cd "$work/src-$2" && go build -o "$work/$2" ./cmd/gortex) || { echo "RESULT BAD  $1 does not build"; exit 1; }
}
build $release old; build $base without; build "$changed" with
kind='toy project first'
[ "$PART" = 2 ] && { kind='normal project'; export NORMAL=1; }
run() { # <version> <number>
	say "$kind, $1 the change, run $2"
	python3 "$work/toy.py" "$work/run" "$work/old" "$work/$1" "$1 the change, run $2" "$work/$1-$2.json" || { echo "RESULT BAD  $1 the change, run $2"; exit 1; }
	rm -rf "$work/run"
}
# A small part of the project first: it shows within minutes whether the script works.
MINI=1 run with 0
run without 1; run with 1; run with 2; run without 2
python3 "$work/judge.py" "$work/without-1.json,$work/without-2.json" "$work/with-1.json,$work/with-2.json" "$kind" || bad=1
say "result: $bad"
exit $bad
