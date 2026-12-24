#!/bin/bash
# The first text search in a linked worktree after the daemon has started: does it find what was committed or saved while the daemon was stopped?
# Part 1: the version under test, restarted: nothing changed, a new file committed, a new file only saved.
# Part 2: the same worktree, indexed by v0.64.14 and restarted with it; then the first start of the version under test on the store that v0.64.14 left behind.
# Part 3: the tests of these changes, five times.
# Parts 1 and 2 run on a small project first and then on one with 9,000 files. The questions go through the tool `search`, as an agent sends them.
# Rule, written down before the run, for the version under test:
#   1. No answer may lack the new file, neither the first one nor one of the later ones. A refusal that gives its reason is allowed.
#   2. Nothing changed, a plain restart: once the repository is loaded, the first answer is right and comes within 5 seconds.
#   3. In every case the right answer comes within ten minutes.
# v0.64.14 and all times are only reported. A refusal that isn't about the worktree or the loading of the repository ends the check with RESULT BAD.
set -uo pipefail
export PART=${PART:-1}
old=v0.64.14 new=$(git rev-parse HEAD^)
git fetch -q --no-tags origin "refs/tags/$old:refs/tags/$old" 2> /dev/null
need() { git grep -q -F -e "$1" "$new" -- "$2" || { echo "RESULT BAD: the tested commit does not hold a change that this check is about: $3"; exit 1; }; }
need 'func (c *CheckoutCoordinator) noteTextLook(' internal/indexer 'the first text search waits until the worktree has been looked at'
need 'commit.TreeOID == sample.HeadTree' internal/indexer/checkout_coordinator.go 'it does not wait for a new build when no file has changed'
need searchAgainAfterFirstLook internal/mcp 'the answer is read through the view that the search has waited for'
need 'pauseBefore(ctx' internal/indexer 'a text search keeps trying while the worktree changes under it'
git grep -q -F 'slices.Equal(now.paths(), paths)' "$new" -- internal/indexer && kept=yes || kept=no
echo "$old, and tested: $new, $(nproc) processors, $(free -g | awk '/^Mem/ {print $2}') GiB; a finished text index is kept when only the graph has changed: $kept"
if [ "$PART" = 3 ]; then
  bad=0
  race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
  repeat() {
    local package=$1 names; shift
    names=$(grep -hoE '^func (Test[A-Za-z0-9_]+)' "$@" | awk '{print $2}' | sort -u | paste -sd'|' -)
    [ -n "$names" ] || { echo "RESULT BAD: no tests in $*"; exit 1; }
    go test "${race[@]}" -count=5 -timeout 40m -run "^($names)\$" -v "$package" > out.txt 2>&1 || bad=1
    echo "$package: $(grep -c '^--- PASS' out.txt) passed, $(grep -c '^--- FAIL' out.txt) failed, of $(echo "$names" | tr '|' '\n' | wc -l) tests five times"
    grep -E '^(--- FAIL|    --- FAIL|panic|FAIL|ok)' out.txt | head -40
    if [ $bad = 1 ]; then grep -vE '^=== |^--- PASS' out.txt | tail -150 | cut -c1-300; fi
  }
  repeat ./internal/indexer internal/indexer/checkout_text_first_look_test.go internal/indexer/checkout_text_changing_route_test.go $(ls internal/indexer/checkout_text_enriched_test.go 2> /dev/null)
  repeat ./internal/mcp internal/mcp/view_search_text_parked_commit_test.go internal/mcp/view_search_text_first_look_test.go
  [ $bad = 0 ] && echo 'RESULT GREEN' || echo 'RESULT RED: a test failed'
  exit $bad
fi
W=/mnt/first
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2> /dev/null | tail -1 || echo 0)" ] && W=/first
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
export GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE) GOCACHE=$(go env GOCACHE)
go mod download
for v in new old; do
  [ "$v$PART" = old1 ] && continue
  git worktree add -q --detach "$W/src-$v" "${!v}" && (cd "$W/src-$v" && go build -trimpath -o "$W/gortex-$v" ./cmd/gortex) || { echo "RESULT BAD: $v does not build"; exit 1; }
done
git clone -q --no-tags . $W/app && git -C $W/app checkout -q -B main "$(git rev-parse "$old^{commit}")" || exit 1
mkdir $W/small && git archive "$old" go.mod go.sum internal/graphview internal/config internal/search | tar -x -C $W/small && git -C $W/small init -q -b main &&
  git -C $W/small add -A && git -C $W/small -c user.name=t -c user.email=t@example.invalid commit -q -m start || exit 1
cat > $W/first.py <<'PY'
import json, os, pathlib, queue, re, shutil, socket, subprocess, sys, threading, time, traceback

P = pathlib.Path
QUIET, LIMIT, PATIENCE = 12, 5, 600
OLD, NEW = 'v0.64.14', 'tested version'
FOLDER, MARK = 'internal/firstlook', 'zephyr-both-files'
ROWS, RED = [], []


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
        hello = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'first-search', 'version': '1'}}, 300)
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

    def search(self, want, query):
        """One text search: seconds, right / WRONG / refused / loading, and the text of the reply."""
        begin = time.time()
        m = self.rpc('tools/call', {'name': 'search', 'arguments': {'operation': 'text', 'query': query, 'output': {'format': 'json'}}}, 120)
        took, error, r = time.time() - begin, m.get('error'), m.get('result') or {}
        text = json.dumps(error) if error else '\n'.join(c.get('text', '') for c in r.get('content') or [])
        if error or r.get('isError'):
            if (error or {}).get('code') in (-32700, -32600, -32601, -32602) or re.search('tool.{0,40}not found', text):
                bad('the daemon does not know this call:', text[:600])
            if re.search('repo_loading|repo_rebuilding|still loading|opening or migrating', text):
                return took, 'loading', text
            if version == NEW and not re.search('capability_unavailable|view_building|not ready|not fully routed|being indexed|[Rr]etry', text):
                bad('a refusal that is not about the worktree:', text[:600])
            return took, 'refused', text
        return took, 'right' if all(w in text for w in want) else 'WRONG', text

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


def first_question(what, want, query, plain=True):
    """Starts the daemon and asks at once, then every half second until the answer is right."""
    begin = time.time()
    d.start()
    up = time.time() - begin
    s = Session(d, wt)
    asked, loading = time.time() - begin, 0
    first, kind, text = s.search(want, query)
    while kind == 'loading' and time.time() - begin < PATIENCE:
        if not loading:
            say(f'  {what}: {asked:.1f} s after the start the repository is still loading: ' + text[:300].replace('\n', ' '))
        loading += 1
        time.sleep(.5)
        asked = time.time() - begin
        first, kind, text = s.search(want, query)
    say(f'  {what}: the daemon answers after {up:.1f} s, the first text search that is not told to wait for the repository is sent after {asked:.1f} s: {kind} in {first:.2f} s')
    if kind != 'right':
        say('      ' + text[:500].replace('\n', ' '))
    now, before, slowest = kind, {}, 0
    while now != 'right' and time.time() - begin < PATIENCE:
        before[now] = before.get(now, 0) + 1
        time.sleep(.5)
        took, now, last = s.search(want, query)
        slowest = max(slowest, took)
        if now == 'WRONG' and before.get(now) is None:
            say('      ' + last[:500].replace('\n', ' '))
    right = time.time() - begin if now == 'right' else None
    if before:
        say(f'      then every half second: {now} {time.time() - begin:.1f} s after the start; before that ' + ', '.join(f'{n} times {k}' for k, n in before.items())
            + f'; the slowest later reply took {slowest:.2f} s')
    s.close()
    ROWS.append((project, version, what, f'{kind} in {first:.2f} s, sent {asked:.1f} s after the start', f'right {right:.1f} s after the start' if right else 'never right', before))
    if version == NEW:
        case = f'{project}, {what}'
        if kind == 'WRONG' or before.get('WRONG'):
            RED.append(f'{case}: an answer without the new file')
        if right is None:
            RED.append(f'{case}: not right after {PATIENCE} s')
        if plain and what == 'nothing changed' and (kind != 'right' or first > LIMIT):
            RED.append(f'{case}: {kind} in {first:.2f} s, not right within {LIMIT} s')


def restart(what, change, want, query):
    d.stop()
    change()
    first_question(what, want, query)
    d.rest()


def upgrade(what, change, undo, want, query, go_on=False):
    """The state that v0.64.14 has left behind, and the first start of the version under test."""
    shutil.rmtree(d.root)
    shutil.copytree(kept, d.root, symlinks=True)
    d.out = open(d.root / 'out.txt', 'a')
    change()
    first_question(what, want, query, plain=False)
    if go_on:
        d.rest(1500)
        return
    os.killpg(d.p.pid, 9)
    d.p.wait()
    undo()


def prepare():
    say(f'######## {project}, indexed by the {version}: {len(git(app, "ls-files").splitlines())} files, {len(git(app, "ls-files", "*.go").splitlines())} of them Go')
    begin = time.time()
    d.track(app)
    d.rest(1500)
    say(f'  indexed and at rest after {time.time() - begin:.0f} s')
    git(app, 'worktree', 'add', '-q', '-b', 'work', str(wt))
    commit(wt, 'committed.go', MARK, 'Committed')
    put(wt, 'saved.go', MARK, 'Saved')
    s, begin, last = Session(d, wt), time.time(), None
    while True:
        took, kind, text = s.search(BOTH, MARK)
        if kind != last:
            say(f'  new worktree, {time.time() - begin:.1f} s: {kind} in {took:.2f} s' + ('' if kind == 'right' else ': ' + text[:400].replace('\n', ' ')))
            last = kind
        if kind == 'right':
            break
        if time.time() - begin > PATIENCE:
            bad(f'the new worktree of {project} did not become ready')
        time.sleep(1)
    s.close()
    d.rest(900)


BOTH, nothing, where, part = ['committed.go', 'saved.go'], lambda: None, P(sys.argv[1]), sys.argv[2]
for project in ('small', 'app'):
    app, wt, kept = where / project, where / f'{project}-wt', where / f'{project}-kept'
    version = NEW if part == '1' else OLD
    binary = {NEW: str(where / 'gortex-new'), OLD: str(where / 'gortex-old')}
    d = Daemon(where / f'd-{project}', binary[version]).start()
    prepare()
    if part == '1':
        for i in (1, 2):
            restart('nothing changed', nothing, BOTH, MARK)
        for i in (1, 2):
            restart('a commit while it was stopped', lambda: commit(wt, f'c{i}.go', f'zephyr-commit-{i}', f'Commit{i}'), [f'c{i}.go'], f'zephyr-commit-{i}')
        restart('a save while it was stopped', lambda: put(wt, 's1.go', 'zephyr-save-1', 'Save1'), ['s1.go'], 'zephyr-save-1')
        d.stop()
        continue
    restart('nothing changed', nothing, BOTH, MARK)
    restart('a commit while it was stopped', lambda: commit(wt, 'c0.go', 'zephyr-commit-0', 'Commit0'), ['c0.go'], 'zephyr-commit-0')
    d.stop()
    shutil.copytree(d.root, kept, symlinks=True, ignore=lambda folder, names: [n for n in names if (P(folder) / n).is_socket()])
    say(f'  {project}: the first start of the {NEW} after {OLD}')
    version, d.binary = NEW, binary[NEW]
    upgrade('upgrade, a commit before it', lambda: commit(wt, 'u1.go', 'zephyr-upgrade-1', 'Upgrade1'), lambda: git(wt, 'reset', '-q', '--hard', 'HEAD~1'), ['u1.go'], 'zephyr-upgrade-1')
    upgrade('upgrade, a save before it', lambda: put(wt, 'u2.go', 'zephyr-upgrade-2', 'Upgrade2'), lambda: (wt / FOLDER / 'u2.go').unlink(), ['u2.go'], 'zephyr-upgrade-2')
    upgrade('upgrade, nothing changed', nothing, nothing, BOTH, MARK, go_on=True)
    restart('nothing changed', nothing, BOTH, MARK)
    d.stop()
say('----')
for project, version, what, first, right, before in ROWS:
    say(f'ROW {project} | {version} | {what} | first reply: {first} | {right}' + (' | before that ' + ', '.join(f'{n} times {k}' for k, n in before.items()) if before else ''))
say('RESULT RED: ' + '; '.join(RED) if RED else 'RESULT GREEN')
sys.exit(1 if RED else 0)
PY
python3 $W/first.py $W "$PART"
