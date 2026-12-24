#!/bin/bash
# A short trial of this script, no verdict about any version.
export SWITCH=none
# A worktree whose links are already stored, and a plain restart of the daemon (no upgrade): is a file noticed that an editor saves
# while the daemon is stopped, or right after it has started, when the agent asks only about names that existed before? And when it
# asks for the new names, and after a text search?
# A small project with four linked worktrees; in each of them the agent begins in another way. v0.64.14 runs first, then the commit
# below this branch's own one, so that the build cache of Go is warm for the tested commit. The check fails if the tested commit leaves a save unnoticed for more than 30 seconds.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/sleep
mkdir -p "$work"
go mod download
new=$(git rev-parse HEAD^) old=v0.64.14
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
# The changes that this check is about: without them, its result says nothing about the version.
need() { git grep -q -F -e "$1" "$new" -- "$2" || { echo "RESULT BAD the tested commit does not hold a change that this check is about: $3"; exit 1; }; }
need startCheckoutInBackground internal/indexer 'a worktree is looked at again when it is first asked about after a restart'
need promoteDemanded internal/indexer 'a queued build moves forward when it is asked for'
echo "$old, then tested: $new, $(nproc) processors, $(free -g | awk '/^Mem/ {print $2}') GiB"
cat > "$work/sleep.py" <<'PY'
import collections, json, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time, traceback

P = pathlib.Path
# Seconds: how long a question may take, how long a save may stay unnoticed, how long there are only questions about names that exist already.
PATIENCE, LIMIT, ONLY_KNOWN = 45, 30, 180
# What the agents ask about: only names that were there before the save, then the name of the new function too, then a text search too.
KNOWN, NAME, TEXT = 0, 1, 2
# The worktrees, by how the agent in them begins after the restart.
WAYS = {'symbols': 'a session that begins with questions about symbols', 'explore': 'a session that begins with explore', 'context': 'a session that begins with smart_context',
        'command': 'the command line, one program for each question'}
TASK = 'find where the daemon reads its configuration'
Record = collections.namedtuple('Record', 'at save question outcome says text')


def say(*a):
    print(*a, flush=True)


def broken(*a):
    """A mistake of this script must not look like a result."""
    say('RESULT not valid:', ''.join(traceback.format_exception(*a))[-1500:])
    os._exit(2)


sys.excepthook = broken
threading.excepthook = lambda a: broken(a.exc_type, a.exc_value, a.exc_traceback)


class Session:
    """One agent: its own `gortex mcp` process. Its parent is a shell in the worktree, as a real client would be."""

    def __init__(self, d, cwd):
        self.n, self.replies, self.gone = 0, queue.Queue(), False
        self.p = subprocess.Popen(['bash', '-c', '"$0" mcp; exit $?', d.binary], cwd=cwd, env=d.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=d.out,
                                  text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.first = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'sleep-check', 'version': '1'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        self.rpc('tools/list', {})

    def read(self):
        for text in self.p.stdout:
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if 'id' in m and 'method' not in m:
                self.replies.put(m)
        self.gone = True
        self.replies.put({'id': None})

    def send(self, m):
        try:
            self.p.stdin.write(json.dumps(m) + '\n')
            self.p.stdin.flush()
        except (OSError, ValueError):
            self.gone = True

    def rpc(self, method, params):
        self.n += 1
        start = time.time()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, PATIENCE - (time.time() - start)))
            except queue.Empty:
                return {'error': {'code': 0, 'message': f'no answer in {PATIENCE} s'}}
            if m['id'] is None:
                return {'error': {'code': 0, 'message': 'the session ended'}}
            if m['id'] == self.n:
                return m

    def tool(self, name, **arguments):
        """(outcome, body, envelope): outcome is ok or error."""
        m = self.rpc('tools/call', {'name': name, 'arguments': arguments})
        if 'error' in m:
            return 'error', m['error'], {}
        r = m['result']
        body = '\n'.join(c.get('text', '') for c in r.get('content', []))
        try:
            body = json.loads(body)
        except ValueError:
            pass
        return 'error' if r.get('isError') else 'ok', body, r.get('_meta') or {}

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(20)
        except (OSError, ValueError, subprocess.TimeoutExpired):
            self.p.kill()


class Command:
    """The command line in the worktree."""

    def __init__(self, d, cwd):
        self.d, self.cwd = d, cwd

    def tool(self, name, **arguments):
        try:
            r = subprocess.run([self.d.binary, 'call', name, '--json', json.dumps(arguments), '--format', 'json'], cwd=self.cwd, env=self.d.env, stdin=subprocess.DEVNULL,
                               capture_output=True, text=True, timeout=PATIENCE)
        except subprocess.TimeoutExpired:
            return 'error', f'no answer in {PATIENCE} s', {}
        body = r.stdout if r.returncode == 0 else r.stdout + r.stderr
        try:
            body = json.loads(body)
        except ValueError:
            pass
        return 'error' if r.returncode else 'ok', body, {}

    def close(self):
        pass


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
                        GORTEX_AUTOSTART='0', GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.starts = 0

    def start(self):
        self.starts += 1
        self.log = self.root / f'log-{self.starts}.txt'
        self.out = open(self.log, 'a')
        self.since = time.time()
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('probe') is None:
            if time.time() - self.since > 300 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)

    def fail(self, why):
        say('RESULT not valid:', why, '\n' + '\n'.join(t[:400] for t in self.log.read_text(errors='replace').split('\n')[-20:]))
        os._exit(2)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 'd.sock'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'sleep-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def ready(self, limit=300):
        while not all((self.control('probe') or {}).get(k) for k in ('ready', 'enriched')):
            if time.time() - self.since > limit or self.p.poll() is not None:
                self.fail('the daemon did not get ready')
            time.sleep(.2)

    def rest(self, seconds=10, limit=240):
        """Waits until the daemon has used little processor time for some seconds."""
        begin = calm = time.time()
        used = self.busy()
        while time.time() - calm < seconds and time.time() - begin < limit:
            time.sleep(1)
            before, used = used, self.busy()
            if used - before > .3:
                calm = time.time()

    def busy(self):
        f = open(f'/proc/{self.p.pid}/stat').read().rsplit(')', 1)[1].split()
        return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=300)
        self.p.wait(300)
        self.out.close()


SAYS = ('fallback_reason', 'base_changed', 'stale', 'missing', 'index_frozen', 'worktree_mismatch', 'extractor_stale_langs', 'relations_pending', 'background_state',
        'warming', 'pending_file_count', 'data_state', 'incomplete', 'index_warning', 'stale_files', 'warmup_incomplete', 'graph_freshness')


def says(body, envelope):
    """What an answer says about itself: which view it comes from, whether it is exact and complete, and every warning."""
    places = [x for x in (body, body.get('freshness') if isinstance(body, dict) else None, envelope, envelope.get('freshness')) if isinstance(x, dict)]
    said = {}
    for x in places:
        for k, v in x.items():
            if k in ('exact', 'complete') or k in SAYS and v not in (None, False, '', 0, [], {}):
                said.setdefault(k, v if isinstance(v, (str, bool, int)) else 'yes')
            elif k == 'actual_view':
                said.setdefault('view', str(v).split(':')[0])
            elif k == 'caveat' and isinstance(v, dict):
                said.setdefault('caveat', v.get('class'))
    return ' '.join([f'exact={said.pop("exact", "-")}', f'complete={said.pop("complete", "-")}', f'view={said.pop("view", "-")}'] + [f'{k}={v}' for k, v in sorted(said.items())])


def strings(x):
    if isinstance(x, str):
        yield x
    for y in x.values() if isinstance(x, dict) else x if isinstance(x, list) else ():
        yield from strings(y)


class Save:
    """What an editor saves in one file: a function has one more line, and there is a new function, which calls one that was there before, and one that calls the new one."""

    def __init__(self, tree, number, name):
        self.path, self.name, self.number = tree.path / name, name, number
        self.function, self.caller = f'Saved{tree.number}S{number}N0', f'Saved{tree.number}S{number}N1'
        text = self.path.read_text(encoding='utf-8')
        self.changed, old = inner(text)
        first, rest = old.split('\n', 1)
        self.body = f'{first}\n\t_ = "saved {tree.number} {number}"\n{rest}'.rstrip('\n')
        above, below = text.split(old)
        comment = len(above)
        while above[:comment].endswith('\n') and above[:comment].rstrip('\n').rsplit('\n', 1)[-1].startswith('//') and not above[:comment].endswith('\n\n'):
            comment = above[:comment].rstrip('\n').rfind('\n') + 1
        pair = f'func {self.function}() int {{\n\treturn {tree.helper}()\n}}\n\nfunc {self.caller}() int {{\n\treturn {self.function}() + 1\n}}\n\n'
        self.text = above[:comment] + pair + above[comment:] + self.body + '\n' + below

    def write(self):
        self.path.write_text(self.text, encoding='utf-8', newline='\n')
        self.at = time.time()


def inner(text):
    """The first function without a receiver that has 5 to 40 lines and nothing that could be hidden as a secret: (its name, its text)."""
    for m in re.finditer(r'(?m)^func ([A-Za-z]\w*)\([^\n]*\{\n(?:.*\n)*?\}\n', text):
        if 5 <= m[0].count('\n') <= 40 and not re.search('token|secret|passw|key|auth|cred', m[0], re.I) and text.count(m[0]) == 1:
            return m[1], m[0]
    return None, ''


class Tree:
    """A worktree and the agent in it."""

    def __init__(self, d, number, way, path):
        self.d, self.number, self.way, self.path, self.agent, self.records, self.saves, self.prefix, self.rounds = d, number, way, path, None, [], [], '', []
        self.start, self.found, self.stage, self.helper, self.home = 'nothing', None, NAME, f'Helper{number}', ''

    def begin(self, first=False):
        self.agent = Command(self.d, self.path) if self.way == 'command' else Session(self.d, self.path)
        if first and self.way in ('explore', 'context'):
            start = time.time()
            outcome, body, envelope = self.agent.tool('explore', operation='task' if self.way == 'explore' else 'context', task=TASK, output={'format': 'json'})
            self.start = f'{outcome} after {time.time() - start:.1f} s, {says(body, envelope)}'

    def end(self):
        self.agent.close()

    def refused(self, body):
        text = body if isinstance(body, str) else json.dumps(body)
        code = re.search(r'"(?:error_)?code": "([a-z_]+)"', text)
        return 'no answer' if 'no answer in' in text else f'refused or failed: {code[1] if code else text[:120]}'

    def judge(self, answer, good, bad):
        """(outcome, what the answer says about itself, its text)"""
        outcome, body, envelope = answer
        text = json.dumps(body)
        return (('right' if good(body, text) else bad(text)) if outcome == 'ok' else self.refused(body)), says(body, envelope), text

    def callers(self, symbol, name, missing):
        answer = self.agent.tool('relations', operation='callers', target={'symbol': symbol}, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
        return self.judge(answer, lambda body, text: re.search(rf'::{name}\b', text), lambda text: missing)

    def find(self, file, name):
        """Is this function found by its name? The answer also shows how the daemon calls the file."""
        def found(body, text):
            hit = re.search(rf'"([^"]*){re.escape(file)}::{name}"', text)
            if hit:
                self.prefix = hit[1]
            return hit
        return self.judge(self.agent.tool('search', operation='symbols', query=name, output={'format': 'json'}), found, lambda text: 'wrong: not found')

    def ask(self, save):
        """The questions about one save."""
        answer = self.agent.tool('read', operation='source', target={'symbol': f'{self.prefix}{save.name}::{save.changed}'}, output={'format': 'json'})
        part = f'saved {self.number} {save.number}'
        yield 'callers of the function that was there before', self.callers(f'{self.prefix}{self.home}::{self.helper}', save.function, 'wrong: the new caller is missing')
        yield 'source of the changed function', self.judge(answer, lambda body, text: any(save.body in s for s in strings(body)),
                                                           lambda text: 'wrong: only a part of the new text' if part in text else 'wrong: the old text')
        if self.stage != KNOWN:
            yield 'new function', self.find(save.name, save.function)
            yield 'callers of the new function', self.callers(f'{self.prefix}{save.name}::{save.function}', save.caller, 'wrong: no caller')

    def round(self, saves):
        begin, good = time.time(), True
        for number, question, (outcome, own, text) in [(-1, 'search for the function that was there before', self.find(self.home, self.helper))] + [(x.number, *q) for x in saves for q in self.ask(x)]:
            self.records.append(Record(time.time(), number, question, outcome, own, text))
            good = good and outcome == 'right'
        self.rounds.append((begin, time.time(), good))

    def text_search(self, save):
        outcome, body, envelope = self.agent.tool('search', operation='text', query=save.function, output={'format': 'json'})
        text = json.dumps(body)
        outcome = ('right' if f'{save.function}() int' in text else 'wrong: not found') if outcome == 'ok' else self.refused(body)
        self.records.append(Record(time.time(), save.number, 'text search', outcome, says(body, envelope), text))
        return outcome == 'right'

    def right_since(self, begin):
        """The end of the first round since then after which every round was right, or None."""
        good = None
        for start, end, right in reversed([r for r in self.rounds if r[0] >= begin]):
            if not right:
                break
            good = end
        return good


def together(trees, what):
    threads = [threading.Thread(target=what, args=(t,)) for t in trees]
    for t in threads:
        t.start()
    for t in threads:
        t.join()


def follow(trees, saves, begin, limit, pause, enough, stage=NAME):
    """Every agent asks about the last saves until its answers were right in some rounds one after the other, or until the limit. Returns the seconds per tree."""
    def one(tree):
        last, good, tree.stage, tree.found = 0, 0, stage, None if stage == TEXT else begin
        while time.time() - begin < limit and good < enough:
            if not tree.found and time.time() - last > 10:
                last = time.time()
                if tree.text_search(tree.saves[-1]):
                    tree.found = time.time()
            tree.round(tree.saves[-saves:])
            good = good + 1 if tree.rounds[-1][2] and tree.found else 0
            time.sleep(pause)
    together(trees, one)
    return {t.way: round(max(t.right_since(begin), t.found) - begin, 1) if t.right_since(begin) and t.found else None for t in trees}


def tell(tree, title, begin, end):
    """The answers of one step; equal ones that follow each other are one line."""
    groups, shown = {}, set()
    for r in tree.records:
        if begin <= r.at < end:
            rows = groups.setdefault((r.save, r.question), [])
            if rows and rows[-1][:2] == [r.outcome, r.says]:
                rows[-1][3:] = r.at, rows[-1][4] + 1, rows[-1][5]
            else:
                rows.append([r.outcome, r.says, r.at, r.at, 1, r.text])
    say(f'  {title}, worktree {tree.number} ({WAYS[tree.way]})')
    for (save, question), rows in sorted(groups.items()):
        for outcome, own, first, last, n, text in rows[:12]:
            say(f'    {f"save {save}" if save >= 0 else "no save"}, {question}: {outcome} | {own} | {n} x, {first - begin:.0f} to {last - begin:.0f} s')
            if outcome != 'right' and (question, outcome, own) not in shown:
                shown.add((question, outcome, own))
                say('       ', text[:420])


def journal(d, begin, title, pattern, most=60):
    """What the daemon wrote about its worktrees and builds."""
    say(f'  {title}')
    n = 0
    for text in open(d.log, errors='replace'):
        try:
            o = json.loads(text)
        except ValueError:
            continue
        if isinstance(o, dict) and 'ts' in o and re.search(pattern, o.get('msg', '')) and n < most:
            n += 1
            say(f"  {o['ts'] - begin:7.1f} s | {o['msg'][:120]} |", ' '.join(f'{k}={v}' for k, v in o.items() if k not in ('ts', 'level', 'msg', 'caller', 'logger', 'stacktrace', 'repo'))[:260])


class Watch(threading.Thread):
    """Once a second: which layers each worktree is served from."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.stop, self.routes = d, threading.Event(), {}
        self.start()

    def run(self):
        while not self.stop.wait(1):
            try:
                db = sqlite3.connect(f'file:{self.d.root}/store.sqlite?mode=ro', uri=True, timeout=5)
                rows = db.execute('SELECT c.root_path, r.state, coalesce(r.commit_generation_id, 0), coalesce(r.dirty_generation_id, 0)'
                                  ' FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id').fetchall()
                db.close()
            except sqlite3.Error:
                continue
            for path, *route in rows:
                history = self.routes.setdefault(P(path).name, [])
                if not history or history[-1][1] != route:
                    history.append((time.time(), route))


def go_files(d, tree):
    found = []
    for n in subprocess.run(['git', 'ls-files', 'internal'], cwd=tree, env=d.env, check=True, capture_output=True, text=True).stdout.split('\n'):
        if n.endswith('.go') and not n.endswith('_test.go') and 'testdata/' not in n:
            text = (tree / n).read_text(encoding='utf-8')
            if text.count('\n') >= 60 and 'Code generated' not in text and 'import "C"' not in text and inner(text)[0]:
                found.append(n)
    return sorted(found)


def version(root, binary, name):
    """The whole course with one version. Returns the worktrees in which a save stayed unnoticed for too long."""
    say(f'######## {name} ({time.strftime("%T", time.gmtime())})')
    d = Daemon(root, binary)

    def git(cwd, *a):
        subprocess.run(['git', *a], cwd=cwd, env=d.env, check=True, capture_output=True)

    primary, trees = root / 'repo', []
    git(root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
    git(primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
    git(primary, 'commit', '-q', '-m', 'small')
    names = [n for n in go_files(d, primary) if n.startswith('internal/daemon/') and not re.search(r'_(windows|darwin|linux|unix|other|stub)\.go$', n)]
    for i, way in enumerate(WAYS, 1):
        path = root / f'tree{i}'
        git(primary, 'worktree', 'add', '-q', '-b', f'sleep-{i}', str(path), 'HEAD')
        tree = Tree(d, i, way, path)
        own = [names[(k * len(names) // 8 + i) % len(names)] for k in range(8)]
        assert len(set(own)) == 8, own
        tree.home = own[0]
        for k, n in enumerate(own[:3]):
            with open(path / n, 'a', encoding='utf-8', newline='\n') as f:
                f.write(f'\nfunc {tree.helper if k == 0 else f"Committed{i}F{k}"}() int {{\n\treturn {k if k != 1 else tree.helper + "()"}\n}}\n')
        git(path, 'commit', '-q', '-a', '-m', 'the branch')
        tree.saves = []
        tree.coming = [Save(tree, k, n) for k, n in enumerate(own[3:])]
        trees.append(tree)

    def save(number):
        for t in trees:
            t.coming[number].write()
            t.saves.append(t.coming[number])
        return time.time()

    # The first start: layers for each worktree, with a change that isn't committed. Then a save, while the daemon follows the worktrees.
    save(0)
    d.start()
    track = subprocess.run([binary, 'track', '--loading-wait', '10m', str(primary)], cwd=primary, env=d.env, stdin=subprocess.DEVNULL, stdout=d.out, stderr=d.out, timeout=700)
    if track.returncode:
        d.fail('the repository could not be tracked')
    d.ready()
    begin = time.time()
    together(trees, lambda t: t.begin())
    built = follow(trees, 1, begin, 240, 2, 3)
    say(f'RESULT {name} | first start, ready {begin - d.since:.0f} s after the start of the daemon, then seconds until each worktree has its layers and all answers are right:', built)
    journal(d, d.since, 'the first start, seconds after the start of the daemon', r'(?i)checkout|worktree|generation|base|enrich|layer|build', 90)
    for t in [t for t in trees if built[t.way] is None]:
        tell(t, 'first start', begin, time.time())
        say(f'RESULT {name} | worktree {t.number} ({t.way}) did not become right in the first start, so it is left out')
        t.end()
        trees.remove(t)
    if not trees:
        d.fail('no worktree became right in the first start')
    d.rest()
    say(f'RESULT {name} | a save while the daemon follows the worktree: right after', follow(trees, 1, save(1), 60, 1, 3))
    d.rest()
    together(trees, lambda t: t.end())
    d.stop()

    # A plain restart. One file is saved while no daemon runs, another one as soon as the new one is ready.
    save(2)
    d.start()
    watch = Watch(d)
    d.ready()
    loaded = time.time() - d.since
    begin = save(3)
    together(trees, lambda t: t.begin(first=True))
    first = follow(trees, 2, begin, ONLY_KNOWN, 5, 6, KNOWN)
    middle = time.time()
    say(f'RESULT {name} | plain restart, ready after {loaded:.0f} s | two saves (2: while it was stopped, 3: right after it was ready), only questions about names that existed before: right after', first)
    named = follow(trees, 2, middle, 60, 2, 3, NAME)
    middle2 = time.time()
    say(f'RESULT {name} | then questions about the new functions too: right after', named)
    then = follow(trees, 2, middle2, 60, 2, 3, TEXT)
    end = time.time()
    say(f'RESULT {name} | then a text search in each worktree too: right after', then)
    if None not in then.values():
        d.rest(5, 60)
        say(f'RESULT {name} | one more save after that: right after', follow(trees, 1, save(4), 60, 1, 3))
    for t in trees:
        say(f'  worktree {t.number}: first call of the session after the restart: {t.start}')
        tell(t, 'only names that existed before', begin, middle)
        tell(t, 'the new names too', middle, middle2)
        tell(t, 'a text search too', middle2, end)
    watch.stop.set()
    for where, history in sorted(watch.routes.items()):
        say(f'  {where} is served from (state, commit layer, layer of open changes), seconds after the second save:', '; '.join(f'{at - begin:.0f} {state} {a} {b}' for at, (state, a, b) in history))
    journal(d, begin, 'the start with the stored layers, seconds after the second save', 'checkout|worktree')
    wrong = [r for t in trees for r in t.records if begin <= r.at < middle and r.outcome.startswith('wrong')]
    silent = collections.Counter('caveat=' in r.says for r in wrong if 'exact=True' in r.says and 'complete=False' not in r.says and not re.search(' (?!caveat|complete|view)[a-z_]+=', r.says))
    red = [t for t in trees if first[t.way] is None or first[t.way] > LIMIT]
    say(f'RESULT {name} | {"RED" if red else "GREEN"} | a save has to be noticed within {LIMIT} s, with questions about names that existed before; not so in {len(red)} of {len(trees)} worktrees:',
        ', '.join(f'{t.number} ({t.way})' for t in red) or 'none', f'| wrong answers in that time {len(wrong)}, of these called exact and without a warning {silent[False] + silent[True]} ({silent[True]} of them say that the name may be mistyped)')
    together(trees, lambda t: t.end())
    d.stop()
    return red


if __name__ == '__main__':
    red = {name: version(P(sys.argv[1]).resolve() / name, binary, name) for name, binary in (x.split('=', 1) for x in sys.argv[2:])}
    sys.exit(1 if red['tested'] else 0)
PY
for version in "$new" "$old"; do
  dir=$work/$version; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$version" && (cd "$dir/src" && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $version"; exit 2; }
  git worktree remove --force "$dir/src"
  echo "built $version ($(date -u +%T))"
done
python3 "$work/sleep.py" "$work/run" "v0.64.14=$work/$old/gortex.exe" "tested=$work/$new/gortex.exe"
code=$?
case $code in 0) echo "RESULT GREEN: every save was noticed in time";; 1) echo "RESULT RED: a save stayed unnoticed for more than 30 seconds";; *) echo "RESULT not valid, code $code";; esac
exit $code
