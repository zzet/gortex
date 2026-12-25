#!/usr/bin/env bash
# The shared base of the linked worktrees is copied from the main folder's graph, or it is parsed anew from a commit, which can be the one before.
# A first check asked the first question 0.07 s after "git worktree add". The base was then parsed for the commit before in 19 of 20 repeats
# with v0.64.14 and in 20 of 20 with the version under test. So close to "always" the two can't be told apart.
# This one waits 0.1, 0.25, 0.5, 1 or 5 s between "git worktree add" and the start of the session that asks. The commit is 5 s older than the worktree.
# A small repository, the two versions taking turns, 20 repeats each in every part. Part 1 begins with v0.64.14, part 2 with the other one.
# Each repeat starts from the same indexed store without a base. The time is also taken until the daemon's record of the main folder's commit is renewed.
# Rule, written down before the run, for both parts together (40 repeats per version): the version under test is worse if it parses the base
# for the old commit at least twice as often as v0.64.14 and at least 10 times more.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
merged=$(git rev-parse HEAD^)
git cat-file -e $release 2>/dev/null || git fetch -q origin $release || { echo "no commit $release"; exit 1; }
work=${RUNNER_TEMP:-/tmp}/race
git log -1 --format="part ${PART:-1}: new is %h %s" "$merged"
mkdir -p "$work/repos"
go mod download
d=$(go list -m -f '{{.Dir}}' github.com/spf13/cobra) && cp -r "$d" "$work/repos/project" && chmod -R u+w "$work/repos/project" || exit 1
(cd "$work/repos/project" && git init -q -b main && git add -A && git -c user.name=t -c user.email=t@example.invalid commit -q -m first) || exit 1
echo "repository: $(cd "$work/repos/project" && git ls-files | wc -l) files, $(cd "$work/repos/project" && git ls-files '*.go' | wc -l) of them Go"
for x in release merged; do
  git worktree add -q --detach "$work/src-$x" "${!x}" && (cd "$work/src-$x" && go build -o "$work/$x" ./cmd/gortex) || { echo "RESULT BAD  $x does not build"; exit 1; }
done
echo "built after $SECONDS s"
cat > "$work/run.py" <<'PY'
import collections, json, os, pathlib, queue, socket, subprocess, sys, threading, time

P, WINDOWS = pathlib.Path, os.name == 'nt'
QUIET = 15
MINI = bool(os.environ.get("MINI"))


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


import collections, re, shutil, sqlite3

work = P(sys.argv[1]).resolve()
BINARY = {'v0.64.14': sys.argv[2], 'new': sys.argv[3]}
ORDER = ('v0.64.14', 'new') if sys.argv[4] == '1' else ('new', 'v0.64.14')
root = work / 'root'
PROJECT, TREE, STORE = root / 'repos' / 'project', root / 'repos' / 'tree', root / 'store.sqlite'
FULL = dict(GORTEX_TOOLS='full', GORTEX_TOOLS_MODE='defer')
began = time.time()
PAUSES = (.1, .25, .5, 1, 5)
count, renewed = collections.Counter(), collections.defaultdict(list)


def ask_store(sql, *a):
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=60)
    try:
        return c.execute(sql, a).fetchall()
    finally:
        c.close()


def bases():
    """The shared bases that are ready, oldest first: (generation, commit)."""
    return ask_store("SELECT generation_id, provenance_commit_oid FROM view_generations WHERE generation_kind = 'dedicated' AND state = 'ready' ORDER BY 1")


def under():
    """The commit of the shared base that the worktree is served over; '' while it is served over the main folder's graph, None without a route."""
    who = ask_store("SELECT checkout_id FROM checkouts WHERE root_path LIKE '%/repos/tree'")
    route = ask_store('SELECT commit_generation_id, dirty_generation_id FROM checkout_routes WHERE checkout_id = ?', who[0][0]) if who else []
    g = (route[0][1] or route[0][0]) if route else None
    if not g:
        return None
    for _ in range(12):
        row = ask_store('SELECT generation_kind, provenance_commit_oid, base_generation_id FROM view_generations WHERE generation_id = ?', g) if g else []
        if not row:
            return ''
        if row[0][0] == 'dedicated':
            return row[0][1] or '?'
        g = row[0][2]
    return ''


def routes():
    found = []
    for f in (root / 'stdout.txt', root / 'daemon.log'):
        for t in f.read_text(errors='replace').split('\n') if f.exists() else []:
            if '"claimed dedicated base source plan"' in t and t.find('{') >= 0:
                j = json.loads(t[t.find('{'):])
                found.append((j.get('generation'), j.get('route'), j.get('reason')))
    return list(dict.fromkeys(found))


def index(name):
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir(parents=True)
    shutil.copytree(work / 'repos', root / 'repos', symlinks=True)
    d = Daemon(root, BINARY[name])
    if subprocess.run([BINARY[name], 'track', '--loading-wait', '60m', str(PROJECT)], cwd=PROJECT, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('RESULT BAD  the repository could not be tracked')
    d.ready()
    d.stop()
    for x in root.glob('d.*'):
        x.unlink()
    say(f'  {name}: indexed, {STORE.stat().st_size >> 20} MiB')
    root.rename(work / f'kept-{name}')


class Record(threading.Thread):
    """Notes when the daemon's record of the main folder's commit changes, looking 50 times a second."""

    def __init__(self, old):
        super().__init__(daemon=True)
        self.old, self.at, self.on = old, None, True
        self.start()

    def run(self):
        c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=60)
        while self.on and self.at is None:
            row = c.execute("SELECT head_commit FROM checkouts WHERE root_path LIKE '%/repos/project'").fetchall()
            if row and row[0][0] != self.old:
                self.at = time.time()
            time.sleep(.02)
        c.close()


def repeat(n, name, pause):
    shutil.rmtree(root, ignore_errors=True)
    subprocess.run(['cp', '-a', '--reflink=auto', str(work / f'kept-{name}'), str(root)], check=True)
    for f in (root / 'stdout.txt', root / 'daemon.log'):
        if f.exists():
            f.write_text('')
    d = Daemon(root, BINARY[name], **FULL)
    try:
        d.ready(quiet=6)
        old = git(d, PROJECT, 'rev-parse', 'HEAD').strip()
        f = PROJECT / 'command.go'
        f.write_text(f.read_text() + f'\n// RaceProbe is new in the second commit.\nfunc RaceProbe() int {{ return {n} }}\n')
        git(d, PROJECT, 'commit', '-q', '-a', '-m', 'change')
        time.sleep(5)
        record = Record(old)
        time.sleep(.2)
        before = record.at is not None
        git(d, PROJECT, 'worktree', 'add', '-q', '--detach', str(TREE), 'HEAD')
        added = time.time()
        time.sleep(pause)
        s = Session(d, TREE, 'tree')
        asked = time.time()
        _, outcome, body = s.tool('search_symbols', query='RaceProbe', limit=5)
        answered = time.time()
        new = git(d, TREE, 'rev-parse', 'HEAD').strip()
        while not bases() and time.time() - asked < 90:
            time.sleep(.3)
        have, ready = bases(), time.time()
        time.sleep(2)
        record.on = False
        way = {r[0]: r for r in routes()}
        _, route, reason = way.get(have[0][0], ('', 'no route in the log', '')) if have else ('', '', '')
        kind = {'copy_generation_zero': 'copied', 'reparse_git_tree': 'parsed'}.get(route, route)
        what = 'no base' if not have else f"{kind} for the {'new' if have[0][1] == new else 'old' if have[0][1] == old else 'unknown ' + str(have[0][1])[:9]} commit"
        count[name, pause, what] += 1
        renewed[name].append(None if record.at is None else 0 if before else record.at - added)
        say(f"REPEAT {n:2d} | {name:8} | question {asked - added:.2f} s, answer {answered - added:.2f} s after the worktree was added"
            f" ({outcome}, new function {'known' if 'RaceProbe' in json.dumps(body) and 'command.go' in json.dumps(body) else 'not known'})"
            f" | record of the main folder's commit renewed {'not at all' if record.at is None else 'before that' if before else f'{record.at - added:.2f} s after it'}"
            f' | base {what}, {ready - asked:.1f} s after the question ({reason})')
        s.close()
    finally:
        d.stop()


def main():
    for name in ORDER:
        index(name)
    n = bad = 0
    for _ in range(4):
        for pause in PAUSES:
            for name in ORDER:
                n += 1
                try:
                    repeat(n, name, pause)
                except (Exception, SystemExit) as e:
                    bad += 1
                    say(f'REPEAT {n:2d} | {name:8} | {pause} s | no result: {type(e).__name__} {str(e)[:600]}')
                    if bad > 4:
                        sys.exit('RESULT BAD  too many repeats without a result')
    for name in ORDER:
        for pause in PAUSES:
            say(f'RESULT {name} | question {pause} s after the worktree | ' + ', '.join(f'{w} {k}' for (a, b, w), k in sorted(count.items()) if (a, b) == (name, pause)))
        say(f'RESULT {name} | parsed for the old commit: {sum(k for (a, _, w), k in count.items() if a == name and w == "parsed for the old commit")} of {sum(k for (a, _, _), k in count.items() if a == name)}; '
            f"record of the main folder's commit renewed after: {sorted('never' if x is None else f'{x:.2f}' for x in renewed[name])}")
    say(f'RESULT done after {(time.time() - began) / 60:.0f} min, {bad} repeats without a result')


main()
PY
timeout 5100 python3 "$work/run.py" "$work" "$work/release" "$work/merged" "${PART:-1}" 2>&1
r=$?; echo "end after $SECONDS s, $r"; exit "$r"
