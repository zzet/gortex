#!/usr/bin/env bash
# How long does the list of contracts of an OLDER COMMIT take? Part 1 asks v0.64.14, part 2 the tested commit (HEAD^).
# This repository at one fixed commit, a fresh index, one linked worktree that was opened once, then the view of the commit three back.
# A symbol search in that view is asked first until it is answered (so the view exists), then `contracts action=list` every 5 s.
# Fixed before the data: complete = no error and "state":"complete"; the time counts from the first answered symbol search.
# A step back only if v0.64.14 is complete at least twice as fast and at least 60 s earlier. Not complete within the time: that time counts as the least.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
export BEGAN=$(date +%s)
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
project=137d7a34c55fbf0129f9d00a1cfa6cd587e1294d
tested=$(git rev-parse HEAD^)
for c in $release $project; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "RESULT BAD  no commit $c"; exit 1; }; done
side=release; [ "$PART" = 1 ] || side=tested
git log -1 --format="part $PART asks %H %s" "${!side}"
work=${RUNNER_TEMP:-/tmp}/older
if [ "$(df -B1 --output=avail /mnt | tail -1)" -gt "$(df -B1 --output=avail "${RUNNER_TEMP:-/tmp}" | tail -1)" ]; then sudo mkdir -p /mnt/older && sudo chown "$(id -u)" /mnt/older && work=/mnt/older/w; fi
mkdir -p "$work/repos"
git clone -q --no-hardlinks . "$work/repos/project" && git -C "$work/repos/project" checkout -q -B work $project && git -C "$work/repos/project" branch -f older HEAD~3 || { echo "RESULT BAD  no copy of the project"; exit 1; }
git worktree add -q --detach "$work/src" "${!side}" && (cd "$work/src" && go build -o "$work/gortex" ./cmd/gortex) 2>&1 | grep -E 'cannot|undefined|FAIL' | head
[ -x "$work/gortex" ] || { echo "RESULT BAD  $side does not build"; exit 1; }
cat > "$work/older.py" <<'PY'
import collections, json, os, pathlib, queue, socket, subprocess, sys, threading, time

P, WINDOWS = pathlib.Path, os.name == 'nt'
QUIET = 15
MINI = bool(os.environ.get("MINI"))


def say(*a, **kw):
    print(*a, flush=True, **kw)

def percentile(xs, p):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, len(xs) * p // 100)] if xs else float('nan')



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


import re, shutil

work, BINARY = P(sys.argv[1]).resolve(), str(P(sys.argv[2]).resolve())
root, PROJECT = work / 'root', work / 'root' / 'repos' / 'project'
STORE, TREE = root / 'store.sqlite', root / 'repos' / 'tree'
BEGAN = float(os.environ['BEGAN'])
OLDER = {'kind': 'git_ref', 'value': 'refs/heads/older'}
LAST = 53 * 60  # no question later than this after the start of the script
AGAIN = re.compile('retry after|building|incomplete|busy|please retry|retriable|not ready', re.I)


def left():
    return LAST - (time.time() - BEGAN)


def until(d, s, what, ask, good, pause):
    """Asks again and again; tells every change of the answer. Returns the seconds and the last answer, or None and the last answer."""
    start, tries, told, foreign, body = time.time(), 0, None, 0, None
    while left() > 0:
        tries += 1
        took, outcome, body = ask(s)
        text = body if isinstance(body, str) else json.dumps(body)
        state = re.search(r'"contract_analysis": *(\{[^{}]*\})', text)
        short = outcome + ' ' + (re.sub(r'\d+(\.\d+)?', 'N', text[:200]) if outcome != 'ok' else state[1] if state else 'answered')
        if short != told:
            say(f'  {what}: {time.time() - start:.0f} s, question {tries}, took {took:.1f} s: {short}')
            told = short
        if outcome == 'ok' and good(text):
            return time.time() - start, body
        foreign = foreign + 1 if outcome == 'error' and not AGAIN.search(text) else 0
        if foreign >= 5:
            d.fail(f'RESULT BAD  {what}: an answer that asking again does not change: {text[:300]}')
        time.sleep(pause)
    return None, body


def places(body):
    out = set()
    def walk(x):
        if isinstance(x, dict):
            f, n = x.get('file_path') or x.get('file'), x.get('line') or x.get('start_line')
            if f and n:
                out.add((re.sub('^project/', '', str(f)), int(n), str(x.get('id') or x.get('name')).split('::')[-1]))
            for v in x.values():
                walk(v)
        elif isinstance(x, list):
            for v in x:
                walk(v)
    walk(body)
    return out


def origin(d, body):
    """Do the listed lines hold the listed names in the older commit, or in the checkout? Only files that differ between the two are looked at."""
    changed = set(git(d, PROJECT, 'diff', '--name-only', 'older', 'HEAD').split())
    def lines(commit, f):
        r = subprocess.run(['git', 'show', f'{commit}:{f}'], cwd=PROJECT, env=d.env, capture_output=True, text=True, encoding='utf-8', errors='replace')
        return r.stdout.split('\n') if r.returncode == 0 else []
    n = dict(both=0, older=0, checkout=0, neither=0)
    for f, line, name in places(body):
        if f in changed:
            a, b = (line <= len(t) and name in t[line - 1] for t in (lines('older', f), lines('HEAD', f)))
            n['both' if a and b else 'older' if a else 'checkout' if b else 'neither'] += 1
    return n


def main():
    (root / 'repos').mkdir(parents=True)
    shutil.move(str(work / 'repos' / 'project'), str(PROJECT))
    start = time.time()
    d = Daemon(root, BINARY, GORTEX_TOOLS='full', GORTEX_TOOLS_MODE='defer')
    if subprocess.run([BINARY, 'track', '--loading-wait', '40m', str(PROJECT)], cwd=PROJECT, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('RESULT BAD  the project could not be tracked')
    d.ready()
    say(f'  first index at rest after {time.time() - start:.0f} s, {time.strftime("%T")}')
    git(d, PROJECT, 'worktree', 'add', '-q', '--detach', str(TREE), 'HEAD')
    s = Session(d, TREE, 'tree')
    took, _ = until(d, s, 'worktree', lambda s: s.tool('search_symbols', query='StubRest', limit=5, format='json'), lambda t: '::StubRest' in t, 2)
    s.close()
    d.ready()
    say(f'  linked worktree at rest, answered after {took} s, {time.strftime("%T")}')
    s = Session(d, PROJECT, 'older')
    took, _ = until(d, s, 'view of the older commit', lambda s: s.tool('search_symbols', query='StubRest', limit=5, format='json', view=OLDER), lambda t: '::StubRest' in t, 2)
    if took is None:
        d.fail('RESULT BAD  the view of the older commit is not there in time')
    asked = time.time()
    took, body = until(d, s, 'contracts of the older commit', lambda s: s.tool('contracts', action='list', limit=5000, max_bytes=0, format='json', view=OLDER),
                       lambda t: re.search(r'"contract_analysis": *\{[^{}]*"state": *"complete"', t), 5)
    listed = len(places(body)) if isinstance(body, (dict, list)) else 0
    if listed:
        say(f'  places listed {listed}; in files that differ between the two commits the line fits: {json.dumps(origin(d, body))}')
    s.close()
    d.stop()
    for f in (d.log, root / 'daemon.log'):
        for text in f.read_text(errors='replace').split('\n') if f.exists() else ():
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if re.search('full index started|contract analysis job|contract cohort analysis failed|contract analysis capture failed|actor stalled|closure truncated|waits for new boundary', m.get('msg', '')):
                keep = ('repo', 'origin', 'files', 'first_index', 'mode', 'outcome', 'elapsed', 'checkout', 'trigger', 'published', 'error', 'reason', 'generation', 'source_reads')
                say(' ', time.strftime('%T', time.gmtime(m.get('ts', 0))), m['msg'], json.dumps({k: m[k] for k in keep if k in m})[:400])
    say(f'RESULT complete  after {took:.0f} s, {listed} places' if took is not None else f'RESULT not complete  within {time.time() - asked:.0f} s, places in the last answer: {listed}')


main()
PY
python3 "$work/older.py" "$work" "$work/gortex" 2>&1
r=$?; date; exit "$r"
