#!/bin/bash
# The first text search in a brand-new linked worktree of a project with 9,035 files: v0.64.14 and the version under test on one machine.
# Five new worktrees per version and form of the reply (JSON, and the form that a coding agent gets when it asks for none), the versions in alternating order.
# Rule, fixed before the start, for the version under test. It is a known change and no blocker if every incomplete reply carries its note in both forms,
# and the question asked right after it is complete or says again that it is partial. A reply with fewer matches than there are and no note is a blocker.
# v0.64.14 and all times are only reported.
set -uo pipefail
old=v0.64.14 new=$(git rev-parse HEAD^)
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
W=/mnt/first
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2> /dev/null | tail -1 || echo 0)" ] && W=/first
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
export GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE) GOCACHE=$(go env GOCACHE)
go mod download
for v in new old; do
  git worktree add -q --detach "$W/src-$v" "${!v}" && (cd "$W/src-$v" && go build -trimpath -o "$W/gortex-$v" ./cmd/gortex) || { echo "RESULT BAD: $v does not build"; exit 1; }
  git clone -q --no-tags . $W/app-$v && git -C $W/app-$v checkout -q -B main "$(git rev-parse "$old^{commit}")" || exit 1
done
echo "$old, and tested: $new, $(nproc) processors, $(free -g | awk '/^Mem/ {print $2}') GiB"
cat > $W/newtree.py <<'PY'
import datetime, json, os, pathlib, queue, re, shutil, socket, subprocess, sys, threading, time, traceback

P = pathlib.Path
QUIET, PATIENCE = 12, 180
OLD, NEW = 'v0.64.14', 'tested version'
FOLDER, BOTH = 'internal/firstlook', ['committed.go', 'saved.go']
ROWS, RED, LOOK = [], [], []


def say(*a):
    print(*a, flush=True)


def bad(*a):
    say('RESULT BAD:', *a)
    os._exit(1)


def broken(*a):
    bad('the script itself failed:', ''.join(traceback.format_exception(*a))[-2500:])


sys.excepthook = broken
threading.excepthook = lambda a: broken(a.exc_type, a.exc_value, a.exc_traceback)


def git(folder, *a):
    return subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=folder, check=True, capture_output=True, text=True).stdout


class Session:
    """One agent: its own `gortex mcp` process. Its parent is a shell in the worktree, as with a real client."""

    def __init__(self, daemon, cwd):
        self.n, self.replies = 0, queue.Queue()
        self.p = subprocess.Popen(['bash', '-c', '"$0" mcp; exit $?', daemon.binary], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        hello = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'claude-code', 'version': '2.1.0'}}, 300)
        if 'result' not in hello:
            bad('a session could not start:', json.dumps(hello)[:600])
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        listed = self.rpc('tools/list', {}, 300)
        names = [t['name'] for t in (listed.get('result') or {}).get('tools', [])]
        if 'search' not in names:
            bad('the session does not have the tool search:', names or json.dumps(listed)[:600])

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

    def search(self, version, query, form, within=None):
        """One text search, as an agent sends it: seconds, complete / partial / WRONG / refused, and the whole reply."""
        arguments = {'operation': 'text', 'query': query}
        if form == 'json':
            arguments['output'] = {'format': 'json'}
        if within:
            arguments['wait_deadline'] = (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(seconds=within)).isoformat()
        begin = time.time()
        m = self.rpc('tools/call', {'name': 'search', 'arguments': arguments}, 120)
        took, error, r = time.time() - begin, m.get('error'), m.get('result') or {}
        text = json.dumps(error) if error else '\n'.join(c.get('text', '') for c in r.get('content') or [])
        if error or r.get('isError'):
            if (error or {}).get('code') in (-32700, -32600, -32601, -32602) or re.search('tool.{0,40}not found', text):
                bad('the daemon does not know this call:', text[:600])
            return took, 'refused', text
        if all(name in text for name in BOTH):
            return took, 'complete', text
        return took, 'partial' if noted(text) else 'WRONG', text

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
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_AUTOSTART='0', GORTEX_POTION_DOWNLOAD='0')
        self.out = open(root / 'out.txt', 'a')

    def start(self):
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT, start_new_session=True)
        begin = time.time()
        while self.control('status') is None:
            if time.time() - begin > 300 or self.p.poll() is not None:
                bad('the daemon did not answer\n' + (self.root / 'out.txt').read_text(errors='replace')[-3000:])
            time.sleep(.05)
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
            bad('the project could not be tracked\n' + (self.root / 'out.txt').read_text(errors='replace')[-3000:])

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            os.killpg(self.p.pid, 9)
            self.p.wait()


def put(folder, name, mark, function):
    (folder / FOLDER).mkdir(parents=True, exist_ok=True)
    (folder / FOLDER / name).write_text(f'package firstlook\n\n// {mark}\nfunc {function}() {{}}\n')


def commit(folder, name, mark, function):
    put(folder, name, mark, function)
    git(folder, 'add', f'{FOLDER}/{name}')
    git(folder, 'commit', '-q', '-m', name)


def noted(text):
    """Does an incomplete reply say that it is incomplete? The JSON form in its fields, the compact one in its line with the count."""
    try:
        reply = json.loads(text)
    except ValueError:
        return bool(re.search(r'^matches: .*(partial|incomplete).*(zero matches does not establish absence|count is a floor|verified prefix)', text, re.M))
    found, note = reply.get('count'), reply.get('partial_note') or ''
    says = 'zero matches does not establish absence' if not found else 'not a complete result'
    return says in note and reply.get('count_is_exact') is False and (reply.get('source_evidence') or {}).get('coverage') == 'partial'


def shape(text):
    try:
        reply = json.loads(text)
    except ValueError:
        return 'compact text' if text.startswith('query: ') else 'another form: ' + text[:40].replace('\n', ' ')
    return 'JSON'


def new_tree(version, form, n, within=None):
    """A new linked worktree with one file committed and one only saved, and the first question about them."""
    d, app, name = DAEMONS[version], APPS[version], f'{form}-{n}'
    wt, mark = where / f'tree-{"old" if version == OLD else "new"}-{name}', f'zephyr-{name}'
    made = time.time()
    git(app, 'worktree', 'add', '-q', '-b', name, str(wt))
    commit(wt, 'committed.go', mark, 'Committed')
    put(wt, 'saved.go', mark, 'Saved')
    s, begin = Session(d, wt), time.time()
    replies = []
    while True:
        took, kind, text = s.search(version, mark, form, None if replies else within)
        replies.append((kind, took, time.time() - begin, text))
        if len(replies) > 1 and (any(r[0] == 'complete' for r in replies) or time.time() - begin > PATIENCE):
            break
        if len(replies) > 1:
            time.sleep(.5)
    s.close()
    limit = f', limit {within} s' if within else ''
    say(f'==== {version}, {name}{limit}, worktree made {begin - made:.1f} s before the first question')
    for i, (kind, took, since, text) in enumerate(replies[:2]):
        say(f'  question {i + 1}: {kind} in {took:.2f} s, form: {shape(text)}, {len(text)} characters')
        if i == 0 or kind != 'complete':
            say('    | ' + text[:6000].replace('\n', '\n    | '))
    at = next((i for i, r in enumerate(replies) if r[0] == 'complete'), None)
    complete = at is not None
    say(f'  complete {replies[at][2]:.1f} s after the first question was sent, question {at + 1}' if complete else f'  NOT complete after {PATIENCE} s')
    first, second = replies[:2]
    ROWS.append((version, form, within, first[0], first[1], second[0], second[1], replies[at][2] if complete else None))
    if version == NEW:
        for i, (kind, took, since, text) in enumerate(replies):
            if kind == 'WRONG':
                RED.append(f'{name}: reply {i + 1} has fewer matches than there are and no note')
        if first[0] == 'partial' and second[0] not in ('complete', 'partial'):
            RED.append(f'{name}: the question right after an incomplete reply was {second[0]}')
        if first[0] == 'refused':
            LOOK.append(f'{name}: the first question was refused')
        if not complete:
            RED.append(f'{name}: not complete after {PATIENCE} s')
    for x in DAEMONS.values():
        x.rest()


where = P(sys.argv[1])
APPS = {OLD: where / 'app-old', NEW: where / 'app-new'}
DAEMONS = {OLD: Daemon(where / 'd-old', str(where / 'gortex-old')), NEW: Daemon(where / 'd-new', str(where / 'gortex-new'))}
for version in (NEW, OLD):
    begin, app = time.time(), APPS[version]
    DAEMONS[version].start()
    DAEMONS[version].track(app)
    DAEMONS[version].rest(1800)
    say(f'{version}: {len(git(app, "ls-files").splitlines())} files, indexed and at rest after {time.time() - begin:.0f} s')
for n in range(1, 6):
    for k, form in enumerate(('json', 'default')):
        order = (OLD, NEW) if (n + k) % 2 else (NEW, OLD)
        for version in order:
            new_tree(version, form, n)
# With a limit set by the caller the first reply is cut in any case: the note in both forms doesn't depend on chance.
for n in (6, 7):
    for form in ('json', 'default'):
        new_tree(NEW, form, n, within=.6)
for d in DAEMONS.values():
    d.stop()
say('----')
seconds = lambda x: '-' if x is None else f'{x:.2f} s'
for version, form, within, kind, took, then, later, right in ROWS:
    say(f'ROW {version} | {form}{f", limit {within} s" if within else ""} | first question: {kind} in {seconds(took)} | the next one: {then} in {seconds(later)} | complete after {seconds(right)}')
for version in (OLD, NEW):
    for form in ('json', 'default'):
        rows = [r for r in ROWS if r[0] == version and r[1] == form and not r[2]]
        kinds = {}
        for r in rows:
            kinds[r[3]] = kinds.get(r[3], 0) + 1
        times, right = sorted(r[4] for r in rows), sorted(9999 if r[7] is None else r[7] for r in rows)
        say(f'SUM {version} | {form} | first replies: ' + ', '.join(f'{n} {k}' for k, n in kinds.items()) + f' | first reply median {times[len(times) // 2]:.2f} s, longest {times[-1]:.2f} s | complete, median {right[len(right) // 2]:.2f} s, longest {right[-1]:.2f} s')
for form in ('json', 'default'):
    seen = sum(r[0] == NEW and r[1] == form and 'partial' in (r[3], r[5]) for r in ROWS)
    say(f'NOTE {form}: {seen} worktrees with an incomplete reply that carried the note')
    if not seen:
        LOOK.append(f'no incomplete reply was seen in the form {form}, so the note is not shown there')
for x in LOOK:
    say('LOOK', x)
say('RESULT RED: ' + '; '.join(RED) if RED else 'RESULT GREEN' + (', but see LOOK' if LOOK else ''))
sys.exit(1 if RED else 0)
PY
python3 $W/newtree.py $W
