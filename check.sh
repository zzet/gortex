#!/bin/bash
# A commit while an agent goes on saving in its linked worktree. The agent saves one file three times, commits everything
# and goes on saving for 90 seconds, with a pause of 10, 3 or 1 seconds between two saves. Its branch differs from the
# main checkout in 5 or in 40 files. Every save adds a new function that calls the one before it.
# Measured: the time from the commit to the next publication, until the calls added before the commit are listed, and
# how long a save takes from its first attempt until the text is in the file. A refused save is tried again after half a
# second. In every turn, the first commit of each branch is followed by no save: the length of one undisturbed build.
# Tested: the commit below this branch's own one, and v0.64.14, one turn each on the same machine, each with its own store.
# The repository being indexed is the same commit for both. Odd parts start with the new version, even ones with v0.64.14.
# Each part measures some of the cases, with a whole turn of each version: 1 and 2 the branch with 5 files, 3 and 4 the one
# with 40 files and a save every 10 s, 5 and 6 the one with 40 files and a save every 3 s and every second. The commit at
# rest is in every part, and both worktrees are always there. The version stands in every changed file, so that neither
# finds what the other one has compiled.
# The rule, fixed before the run. "One build" is the new version's own first commit, the one that no save follows.
#   1. In the new version no save is given up, and no save and no commit takes longer than 250 s until it is done (POINT 1).
#   2. Large repository, six cases with saves: the sum of the times from the commit until it is published, over all parts,
#      is at most 1.10 times that of v0.64.14 (SUM 2).
#   3. The same for the longest save after the commit (SUM 3).
#   4. Calls added before the commit are listed no later than in v0.64.14 plus one build, case by case (POINT 4).
#   5. Small repository, a save every second: published no later than in v0.64.14 plus one build, for 3 and 8 files (POINT 5).
set -uo pipefail
begun=$(date +%s)
# The fixes that this check is about must be in the commit under test. ONLY_FIXES=<commit> looks for them and does nothing else.
new=${ONLY_FIXES:-$(git rev-parse HEAD^)}
need() { git grep -q -F -e "$2" "$new" -- "$3" || { echo "RESULT BAD ${new:0:12} does not hold a fix that this check is about: $1"; exit 1; }; }
need "a save stops only one commit build in a row" "func holdCommitBuild(" internal/indexer
need "clearing old layers ends when a write waits" "a write is waiting" internal/graph/store_sqlite/retirement_wal_wait.go
need "a background build waits for the log before its last writes" "startupWALWaitOf(ctx)" internal/graph/store_sqlite/payload_withdrawal.go
# The files that a branch changes, the one the agent goes on editing first. Fixed by name, so that the task doesn't change with the project: how long a
# commit build takes depends on how many files depend on these. The 40 are used in many places, so the build reads as many files as it ever does.
export BRANCH_3='internal/daemon/servers.go internal/config/gitignore.go internal/daemon/mcp_dispatch_class.go'
export BRANCH_8='internal/daemon/servers.go internal/config/gitignore.go internal/config/global.go internal/config/slug_migration.go internal/daemon/federation_breaker.go internal/daemon/mcp_dispatch_occupancy.go internal/daemon/mutating.go internal/daemon/runtime_files.go'
export BRANCH_5='internal/search/fts_rank.go internal/agents/agents.go internal/graph/store_sqlite/meta_json.go internal/lint/lint.go internal/parser/languages/inline_script.go'
export BRANCH_40='internal/search/fts_rank.go internal/agents/agents.go internal/agents/opencode/remove.go internal/astquery/bundle.go internal/config/lsp_build_trust.go internal/contracts/shape_proto.go internal/embedding/truncate.go internal/gitstate/read_set_content.go internal/graph/edge_identity_lookup.go internal/graph/store_sqlite/add_batch_json.go internal/graph/store_sqlite/cross_repo_flags.go internal/graph/store_sqlite/payload_build_flight.go internal/graph/store_sqlite/store_constvalues.go internal/graph/store_sqlite/wal_reclaim_observations.go internal/hooks/external_agent.go internal/indexer/canonical_lane_wait.go internal/indexer/checkout_untrack.go internal/indexer/contract_source_cache.go internal/indexer/extractor_version.go internal/indexer/path_alias_resolve.go internal/indexer/track_naming.go internal/llm/provider/httpx/httpx.go internal/mcp/change_session_observe.go internal/mcp/explore_exact_name_anchor.go internal/mcp/manifest.go internal/mcp/resources_analyzer.go internal/mcp/tool_presets.go internal/mcp/tools_find_files.go internal/mcp/view_files.go internal/parser/languages/csharp.go internal/parser/languages/golang_temporal.go internal/parser/languages/mojo.go internal/parser/languages/rust_macrocalls.go internal/persistence/feedback.go internal/resolver/attribution_census.go internal/resolver/goframe_route_calls.go internal/resolver/rust_asserted_arc.go internal/search/fts_normalize.go internal/semantic/lsp/csharp_solution.go internal/serverstack/shared_server.go'
for n in $BRANCH_3 $BRANCH_8 $BRANCH_5 $BRANCH_40; do git cat-file -e "$new:$n" 2> /dev/null || { echo "RESULT BAD ${new:0:12} has no $n, one of the files that this check changes"; exit 1; }; done
[ -z "${ONLY_FIXES:-}" ] || { echo "the fixes for commits in the middle of saves are in ${new:0:12}"; exit 0; }
work=${RUNNER_TEMP:-/tmp}/load
mkdir -p "$work"
py=python3
go mod download
git fetch -q --no-tags origin "refs/tags/v0.64.14:refs/tags/v0.64.14" 2> /dev/null
# Only some parts are run here, the others have their result: job 1, 2, ... does the 1st, 2nd, ... of these.
PART=$(echo '1' | cut -d' ' -f"$PART")
a=$new b=v0.64.14; [ $((PART % 2)) = 0 ] && { a=v0.64.14; b=$new; }
case $(((PART + 1) / 2)) in 1) FILES=5 PAUSES='10 3 1';; 2) FILES=40 PAUSES=10;; 3) FILES=40 PAUSES='3 1';; *) echo "RESULT BAD there is no part $PART"; exit 1;; esac
export FILES PAUSES; echo "part $PART: $FILES files, a save every $PAUSES s, first $a, then $b"
cat > "$work/load.py" <<'PY'
import collections, json, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time

P, WINDOWS = pathlib.Path, os.name == 'nt'
QUIET = 6 if os.environ.get('MINI') else 45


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


MINI = bool(os.environ.get('MINI'))
SIZES = (3, 8) if MINI else (5, 40)
REST = 'commit at rest'
# (name, pause between two saves, seconds of saving after the commit)
PHASES = [(REST, 1.0, 0), ('saves every 1 s', 1.0, 6)] if MINI else [(REST, 1.0, 0), ('saves every 10 s', 10.0, 90), ('saves every 3 s', 3.0, 90), ('saves every 1 s', 1.0, 90)]
# The cases of this part. The small project gets all of its own.
CASES = [(i, size, *p) for i, size in enumerate(SIZES, 1) for p in PHASES if MINI or size == int(os.environ['FILES']) and (p[0] == REST or f'{p[1]:.0f}' in os.environ['PAUSES'].split())]
PATIENCE = 60 if MINI else 400
OLD = 'v0.64.14'


def make_branch(daemon, tree, i, size, version):
    """Changes and commits `size` files on the branch of this worktree, always the same ones; returns the one the agent goes on editing. The version stands in every
    changed file: with the same texts the second version would find what the first one has compiled."""
    edited, *chosen = os.environ[f'BRANCH_{size}'].split()
    for k, n in enumerate(chosen):
        rows = (tree / n).read_text(encoding='utf-8').rstrip('\n').split('\n')
        for h in (4, 3, 2, 1):
            rows.insert(h * len(rows) // 5, f'// load check {version} {h}')
        rows += ['', f'func LoadCheckB{i}F{k}() int {{', f'\treturn {k}', '}', '']
        (tree / n).write_text('\n'.join(rows), encoding='utf-8', newline='\n')
    with open(tree / edited, 'a', encoding='utf-8', newline='\n') as f:
        f.write(f'\n// load check {version}\n\nfunc ProbeE{i}N0() int {{\n\treturn 0\n}}\n\n// editor {i} state 1\n')
    git(daemon, tree, 'add', '-A')
    git(daemon, tree, 'commit', '-q', '-m', 'the branch')
    changed = git(daemon, tree, 'diff', '--name-only', 'HEAD~1', 'HEAD').split()
    assert len(changed) == size, f'{len(changed)} changed files instead of {size}'
    say(f'branch {i}: {size} changed files, edited: {edited}, others:', *chosen[:6], '...' if len(chosen) > 6 else '')
    return edited


def has(body, name):
    return re.search(rf'::{name}\b', json.dumps(body)) is not None


class Store(threading.Thread):
    """Reads ten times a second from the daemon's store, read-only: the layers that are built and what each worktree is served from."""

    def __init__(self, daemon):
        super().__init__(daemon=True)
        self.path, self.stop, self.error = daemon.root / 'store.sqlite', threading.Event(), ''
        self.routes, self.layers, self.last = [], {}, {}
        self.start()

    def run(self):
        db = sqlite3.connect(f'file:{self.path}?mode=ro', uri=True, timeout=5)
        first = db.execute('SELECT coalesce(max(generation_id), 0) FROM view_generations').fetchone()[0]
        while not self.stop.wait(.1):
            try:
                layers = db.execute('SELECT g.generation_id, g.generation_kind, g.state, g.tree_oid, c.root_path FROM view_generations g'
                                    ' LEFT JOIN checkouts c ON c.checkout_id = g.checkout_id WHERE g.generation_id > ?', (first,)).fetchall()
                routes = db.execute('SELECT c.root_path, r.state, g.tree_oid, r.commit_generation_id, r.dirty_generation_id FROM checkout_routes r'
                                    ' JOIN checkouts c ON c.checkout_id = r.checkout_id LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id').fetchall()
            except sqlite3.Error as e:
                self.error = str(e)
                continue
            now = time.time()
            for number, kind, state, oid, path in layers:
                layer = self.layers.setdefault(number, {'kind': kind, 'path': path, 'tree': oid, 'seen': now})
                layer.setdefault(state, now)
            for path, *route in routes:
                if self.last.get(path) != route:
                    self.last[path] = route
                    self.routes.append([now, path, *route])
        db.close()

    def of(self, path, since):
        """The layers of one worktree whose build started after `since`, in order."""
        return [x | {'number': n} for n, x in sorted(self.layers.copy().items()) if x['path'] == path and x['seen'] >= since]

    def published(self, path, commit, oid):
        """When a working-tree layer over the layer of this commit was ready, or the worktree was served from it; None if not yet."""
        ready = [x['ready'] for x in self.of(path, commit - 60) if x['kind'] == 'commit' and x['tree'] == oid and 'ready' in x]
        times = [t for t, p, state, tree, *_ in self.routes.copy() if p == path and tree == oid and state == 'active' and t >= commit - 1]
        if ready:
            times += [x['ready'] for x in self.of(path, min(ready) - 1) if x['kind'] == 'dirty' and 'ready' in x and x['ready'] >= min(ready)]
        return min(times, default=None)


class Phase:
    """Three saves, a commit, and saves that go on; two readers look for every new function and for its call."""

    def __init__(self, daemon, store, tree, file, i, pause, span):
        self.daemon, self.store, self.tree, self.i, self.pause, self.span = daemon, store, tree, i, pause, span
        self.path = tree / file
        self.n = int(self.path.read_text(encoding='utf-8').rstrip().rsplit(' ', 1)[-1])
        self.saves, self.commit, self.oid, self.broken = [], None, '', ''
        self.bad, self.first, self.stop, self.lock = collections.Counter(), {}, threading.Event(), threading.Lock()
        writer = threading.Thread(target=self.work, args=(Session(daemon, tree, f'editor{i}'),))
        readers = [threading.Thread(target=self.look, args=(Session(daemon, tree, what), what)) for what in ('found', 'linked')]
        for t in [writer, *readers]:
            t.start()
        writer.join()
        self.end = time.time()
        while self.commit and time.time() - self.end < PATIENCE and (self.waiting('linked') or self.since_commit(self.published()) is None):
            time.sleep(.2)
        self.stop.set()
        for t in readers:
            t.join()

    def waiting(self, what):
        with self.lock:
            return [x for x in self.saves if x['ok'] and what not in x]

    def published(self):
        return self.store.published(str(self.tree), self.commit, self.oid)

    def since_commit(self, at):
        return None if at is None else max(0, at - self.commit)

    def note(self, what, body):
        self.bad[what] += 1
        self.first.setdefault(what, str(body)[:400])

    def work(self, s):
        for _ in range(3):
            time.sleep(self.pause)
            self.save(s)
        if self.span:
            time.sleep(self.pause)
        else:
            start = time.time()
            while self.waiting('linked') and time.time() - start < PATIENCE:
                time.sleep(.2)
            self.daemon.ready(quiet=6 if MINI else 15)
        for _ in range(20):
            try:
                git(self.daemon, self.tree, 'add', '-A')
                git(self.daemon, self.tree, 'commit', '-q', '-m', 'step')
                break
            except subprocess.CalledProcessError as e:
                self.note('git', e.stderr)
                time.sleep(.3)
        else:
            self.broken = 'the commit failed'
            return
        oid = git(self.daemon, self.tree, 'rev-parse', 'HEAD^{tree}').strip()
        self.oid, self.commit = oid, time.time()
        while time.time() < self.commit + self.span:
            time.sleep(self.pause)
            self.save(s)
        s.close()

    def save(self, s):
        """One save, tried again until it is in the file: an agent that is refused has to repeat it as well."""
        i, n, at, refused, given_up = self.i, self.n, time.time(), 0, False
        text = f'func ProbeE{i}N{n}() int {{\n\treturn ProbeE{i}N{n - 1}() + 1\n}}\n\n// editor {i} state {n + 1}'
        while True:
            _, outcome, body = s.tool('edit', operation='file', target={'file': str(self.path)}, match=f'// editor {i} state {n}', replacement=text)
            written = f'// editor {i} state {n + 1}\n' in self.path.read_text(encoding='utf-8') + '\n'
            took = time.time() - at
            if outcome != 'ok' or not written:
                self.note('edit ' + outcome, body)
            if written or took > PATIENCE:
                break
            refused += 1
            time.sleep(.5)
        with self.lock:
            self.saves.append({'at': at, 'n': n, 'took': took, 'refused': refused, 'ok': written, 'after': self.commit is not None})
        self.n += written

    def ask(self, s, what, n):
        if what == 'found':
            _, outcome, body = s.tool('search', operation='symbols', query=f'ProbeE{self.i}N{n}', output={'format': 'json'})
            text = body.get('results', body) if isinstance(body, dict) else body
        else:
            target = {'symbol': f'{IDS[self.i]}::ProbeE{self.i}N{n - 1}'}
            _, outcome, body = s.tool('relations', operation='callers', target=target, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
            text = body
        if outcome != 'ok':
            self.note(f'{what} {outcome}', body)
            return False
        return has(text, f'ProbeE{self.i}N{n}')

    def look(self, s, what):
        """The newest save first: when it is there, the ones before it are there as well."""
        while not self.stop.is_set():
            mine, hit = self.waiting(what), False
            for k in dict.fromkeys((len(mine) - 1, 0)) if mine else ():
                if self.ask(s, what, mine[k]['n']):
                    now, hit = time.time(), True
                    for x in mine[:k + 1]:
                        x[what] = now - x['at']
                    break
            if not hit:
                time.sleep(.2)
        s.close()

    def result(self):
        before, path = [x for x in self.saves if x['ok'] and not x['after']], str(self.tree)
        listed = None if not before or any('linked' not in x for x in before) else self.since_commit(max(x['at'] + x['linked'] for x in before))
        layers = self.store.of(path, self.commit - 1)
        return {'commit': self.commit, 'end': self.end, 'published': self.since_commit(self.published()), 'listed': listed, 'saves': self.saves,
                'started': sum(x['kind'] == 'commit' for x in layers), 'layers': layers, 'routes': [r for r in self.store.routes if r[1] == path and r[0] >= self.commit - 5]}


def files_read(d, begin, end):
    """How many files each build read that began between the commit and its publication, from the daemon's log: the changed files and those that depend on them."""
    read = []
    for line in open(d.log, errors='replace'):
        if '"indexer: shadow-swap decision"' in line:
            try:
                o = json.loads(line)
            except ValueError:
                continue
            if begin - 1 <= o['ts'] <= end:
                read.append(o['files'])
    return read


def seconds(x):
    return 'never' if x is None else f'{x:.1f} s'


def report(label, size, phase, r, bad=None):
    after = [x for x in r['saves'] if x['after']]
    done = [x for x in after if x['ok']]
    slow = sorted((x['took'] for x in after if x['took'] > 2), reverse=True)
    text = f'RESULT {label} | {size} files, {phase} | published after {seconds(r["published"])} | calls from before the commit listed after {seconds(r["listed"])} | commit layers started {r["started"]}'
    if after:
        text += (f' | saves after it {len(done)} of {len(after)}, median {percentile([x["took"] for x in after], 50):.2f} s, longest {max(x["took"] for x in after):.1f} s, over 2 s: {len(slow)}'
                 + (f' ({" ".join(f"{t:.1f}" for t in slow[:8])})' if slow else '') + f' | refused saves {sum(x["refused"] > 0 for x in after)}, refusals {sum(x["refused"] for x in after)}'
                 + f' | new function found after at most {seconds(max((x["found"] for x in done if "found" in x), default=None))}, never {sum("found" not in x for x in done)}'
                 + f' | its call listed after at most {seconds(max((x["linked"] for x in done if "linked" in x), default=None))}, never {sum("linked" not in x for x in done)}')
    say(text + (f' | not ok: {dict(bad)}' if bad else ''))


def compare(runs):
    """The rule: no later than v0.64.14 plus one undisturbed build, and no more saves over 2 s."""
    new = next((r['version'] for r in runs if r['version'] != OLD), None)
    worst = lambda rs, what: max(float('inf') if r[what] is None else r[what] for r in rs)
    for size in SIZES:
        for phase, *_ in PHASES:
            cell = {v: [r for r in runs if (r['version'], r['size'], r['phase']) == (v, size, phase)] for v in (OLD, new)}
            say('')
            for v, rs in cell.items():
                for r in rs:
                    report(v, size, phase, r)
            rest = [r for r in runs if (r['version'], r['size'], r['phase']) == (new, size, REST)]
            if phase == REST or not rest or not all(cell.values()):
                continue
            build = worst(rest, 'published')
            for what, text in (('published', 'next publication'), ('listed', 'calls from before the commit')):
                got, old = worst(cell[new], what), worst(cell[OLD], what)
                say(f'RESULT rule {"kept" if got <= old + build else "NOT KEPT"} | {size} files, {phase} | {text}: {got:.1f} s, {OLD} {old:.1f} s, one build {build:.1f} s')
            got, old = (sum(x['took'] > 2 for r in cell[v] for x in r['saves'] if x['after']) for v in (new, OLD))
            say(f'RESULT rule {"kept" if got <= old else "NOT KEPT"} | {size} files, {phase} | saves over 2 s: {got}, {OLD} {old}')


def warm(d, trees, quiet):
    d.ready()
    idle = [Session(d, t, f'agent{i}') for i, t in enumerate(trees)]
    for i, s in enumerate(idle):
        asked = time.time()
        for n in range(1, 241):
            _, outcome, body = s.tool('search', operation='symbols', query='detectChanges', output={'format': 'json'})
            if outcome == 'ok':
                break
            time.sleep(5)
        if outcome != 'ok':
            d.fail(f'RESULT not valid: worktree {i} is not answered: {body}')
        say(f'  before the measurement: checkout {i} answered after {time.time() - asked:.0f} s, try {n}')
    for s in idle[1:]:
        s.changes()
    d.ready(quiet=quiet)
    return idle


def main():
    mode, root, binary, label = sys.argv[1], P(sys.argv[2]).resolve() / 'run', sys.argv[3], sys.argv[4]
    if mode == 'sum':
        say('\n######## both turns of each version together')
        compare([json.loads(t) for t in open(sys.argv[2]) if t.strip()])
        return
    primary, trees = root / 'repo', [root / 'repo'] + [root / f'tree{i}' for i, _ in enumerate(SIZES, 1)]
    if mode == 'setup':
        root.mkdir()
    d = Daemon(root, binary)
    if mode == 'setup':
        git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(primary))
        if MINI:
            git(d, primary, 'rm', '-q', '-r', '--', '.', ':!go.mod', ':!internal/daemon', ':!internal/config')
            git(d, primary, 'commit', '-q', '-m', 'small')
        for i, t in enumerate(trees[1:], 1):
            git(d, primary, 'worktree', 'add', '-q', '-b', f'load-{i}', str(t), 'HEAD')
        start = time.time()
        r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(primary)], cwd=primary, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
        if r.returncode:
            d.fail('the repository could not be tracked')
        d.ready()
        say(f'{label}: indexed after {time.time() - start:.0f} s (the last {QUIET} s of it at rest)')
        (root / 'files.json').write_text(json.dumps([make_branch(d, trees[i], i, size, label) for i, size in enumerate(SIZES, 1)]))
        for s in warm(d, trees, QUIET):
            s.close()
        d.stop()
        return

    files = json.loads((root / 'files.json').read_text())
    idle = warm(d, trees, 6 if MINI else 15)
    for i, _ in enumerate(SIZES, 1):
        _, outcome, body = idle[i].tool('search', operation='symbols', query=f'ProbeE{i}N0', output={'format': 'json'})
        m = re.search(rf'"([^"]*)::ProbeE{i}N0"', json.dumps(body))
        if not m:
            d.fail(f'RESULT not valid: ProbeE{i}N0 is not found: {outcome} {str(body)[:600]}')
        IDS[i] = m[1]
    say('  ids:', IDS)
    store = Store(d)
    for i, size, name, pause, span in CASES:
        p = Phase(d, store, trees[i], files[i - 1], i, pause, span)
        if not p.commit or not store.last:
            d.fail(f'RESULT not valid: {p.broken or "no commit"}, store: {store.error or "read"}, {p.first}')
        r = p.result()
        r['read'] = files_read(d, p.commit, p.commit + (PATIENCE if r['published'] is None else r['published']))
        report(label, size, name, r, p.bad)
        say('    files read by each build between the commit and its publication |', *r['read'] or ['not in the log'])
        for k, v in p.first.items():
            say('   for example', k, v)
        say('    start:confirmed/found/listed, seconds from the commit |', ' '.join(
            f"{x['at'] - p.commit:.1f}:{x['took']:.2f}/{x.get('found', -1):.1f}/{x.get('linked', -1):.1f}" + (f"r{x['refused']}" if x['refused'] else '') for x in p.saves))
        say('    layers |', ' '.join(f"{x['kind']}@{x['seen'] - p.commit:.1f}" + (f"-{x['ready'] - p.commit:.1f}" if 'ready' in x else ' lost') for x in r['layers']))
        with open(sys.argv[5], 'a') as f:
            f.write(json.dumps({'version': label, 'size': size, 'phase': name, **r}) + '\n')
        if MINI and (r['published'] is None or r['listed'] is None or any('linked' not in x or 'found' not in x for x in p.saves)):
            d.fail(f'RESULT not valid: a publication, a new function or its call is missing in the small project: {r["published"]}, {r["listed"]}, {p.saves}, routes {store.last}, store {store.error or "read"}')
        if (i, name) != (CASES[-1][0], CASES[-1][2]):  # nothing comes after the last case, so nothing has to come to rest
            d.ready(quiet=6 if MINI else 15)
    store.stop.set()
    store.join()
    if store.error:
        say('  the store, last error:', store.error)
    say('  memory', ((d.status() or {}).get('memory_bytes') or 0) >> 20, 'MiB')
    for s in idle:
        s.close()
    d.stop()


IDS = {}
if __name__ == '__main__':
    main()
PY
cat > "$work/pack.py" <<'PY'
import base64, gzip, sys
words = ('checkout coordinator', 'working-tree build', 'pass stopped', 'slow build', 'publication', 'reindex writer gate', 'warmup resolve failed', 'committed base', 'dedicated base')
for f in sys.argv[1:]:
    rows = [t for t in open(f, errors='replace') if any(w in t for w in words) and 'chain fold step' not in t]
    data = ''.join(rows).encode()
    packed = base64.b64encode(gzip.compress(data)).decode()
    print(f'PACKED {len(data)} {len(packed)}')
    for k in range(0, len(packed), 8000):
        print('GZ ' + packed[k:k + 8000])
    print('PACKED end')
PY
for version in "$a" "$b"; do
  dir=$work/$version; mkdir -p "$dir"
  git worktree add -q --detach "$dir/src" "$version" && (cd "$dir/src" && go mod download && go build -o "$dir/gortex.exe" ./cmd/gortex 2> "$dir/build.txt") || { tail -20 "$dir/build.txt"; echo "RESULT BAD build of $version"; exit 1; }
  git worktree remove --force "$dir/src"
done
# The same steps in a small project first, so that a mistake of this script shows after two minutes.
for version in "$a" "$b"; do
  echo "######## $version: small project ($(date -u +%T))"
  mkdir -p "$work/small-$version"
  for step in setup turn; do
    MINI=1 "$py" "$work/load.py" "$step" "$work/small-$version" "$work/$version/gortex.exe" "$version" "$work/small.jsonl" || { echo "RESULT BAD self-test of $version: $step"; exit 1; }
  done
  [ -z "${ONLY_SMALL:-}" ] || { mkdir -p "$work/$version/run"; cp "$work/small-$version/run/stdout.txt" "$work/$version/run/"; }
  rm -rf "$work/small-$version"
done
# A trial of this script, ONLY_SMALL=1: nothing is done in the large repository, what follows is tried with the measurements of the small one. No verdict.
if [ -z "${ONLY_SMALL:-}" ]; then
begin=$(date +%s)
for version in "$a" "$b"; do
  echo "######## $version: first index ($(date -u +%T))"
  "$py" "$work/load.py" setup "$work/$version" "$work/$version/gortex.exe" "$version" || { echo "RESULT BAD setup of $version"; exit 1; }
done
bad=0 turn=0 longest=1800
for version in "$a" "$b"; do
  turn=$((turn + 1)) from=$(date +%s)
  if [ $((from - begun + longest)) -gt $((60 * 174)) ]; then echo "RESULT BAD turn $turn ($version) left out: no time"; bad=1; continue; fi
  echo "######## turn $turn: $version ($(date -u +%T))"
  "$py" "$work/load.py" turn "$work/$version" "$work/$version/gortex.exe" "$version" "$work/saves.jsonl" || bad=1
  from=$(($(date +%s) - from)); [ $from -gt $longest ] && longest=$from
done
else
  bad=0; export FILES=8 PAUSES=1
  grep '"size": 8' "$work/small.jsonl" > "$work/saves.jsonl"
fi
"$py" "$work/load.py" sum "$work/saves.jsonl" - -
cat > "$work/points.py" <<'PY'
# usage: points.py <measurements of the large repository> <measurements of the small one>: this machine by the rule of the header
import json, os, sys
OLD, LIMIT, PATIENCE = 'v0.64.14', 250, 400
CASES, EVERY_SECOND = tuple(f'saves every {x} s' for x in os.environ['PAUSES'].split()), 'saves every 1 s'
large, small = ([json.loads(t) for t in open(f) if t.strip()] for f in sys.argv[1:3])


def first(runs):
    """The first turn of each version: (is it v0.64.14, files, phase) -> its measurements."""
    cells = {}
    for r in runs:
        cells.setdefault((r['version'] == OLD, r['size'], r['phase']), r)
    return cells


def show(x):
    return 'never' if x is None else f'{x:.1f}'


def later(new, old, rest):
    """Whether something came later than in v0.64.14 plus one undisturbed build of the new version."""
    return new is None or (old is not None and rest is not None and new > old + rest)


cells = first(large)
sizes = [int(os.environ['FILES'])]
whole = {old for old, *_ in cells} == {True, False} and len(cells) == 2 * len(sizes) * (1 + len(CASES))
if not whole:
    print('RESULT BAD a turn is missing: only', len(cells), 'cases were measured in the large repository, so points 2, 3 and 4 have no value')
mine = [r for (old, *_), r in cells.items() if not old]
saves = [x for r in mine for x in r['saves']]
lost, longest = sum(not x['ok'] for x in saves), max((x['took'] for x in saves), default=0)
steps = [r['published'] for r in mine]
good = mine and not lost and longest <= LIMIT and None not in steps and max(steps) <= LIMIT
print(f'POINT 1 {"kept" if good else "NOT KEPT"} | saves given up {lost} of {len(saves)}, longest wait of a save {longest:.1f} s, '
      f'longest time from a commit until it was published {show(None if None in steps else max(steps, default=None))} s (limit {LIMIT} s)')
# Beside point 1, it decides nothing: the same case in v0.64.14 on this machine, for a limit that a slow machine exceeds.
for size in sizes:
    for phase in ('commit at rest', *CASES):
        new, old = (cells.get((o, size, phase)) for o in (False, True))
        if new and old:
            texts = []
            for what, value in (('longest wait of a save', lambda r: max((x['took'] for x in r['saves']), default=None)), ('published', lambda r: r['published'])):
                x, y = value(new), value(old)
                texts.append(f'{what}: new {show(x)} s, v0.64.14 {show(y)} s, ratio ' + (f'{x / y:.3f}' if x and y else '-'))
            given = [sum(not x['ok'] for x in r['saves']) for r in (new, old)]
            print(f'POINT 1 beside it | {size} files, {phase} |', ' | '.join(texts), f'| saves given up: new {given[0]}, v0.64.14 {given[1]} | most files read by a build: new {max(new["read"], default="-")}, v0.64.14 {max(old["read"], default="-")}')
for name, value in (('2 published after the commit', lambda r: r['published']),
                    ('3 longest save after the commit', lambda r: max((x['took'] for x in r['saves'] if x['after']), default=None))) if whole else ():
    rows = {old: [value(cells[old, size, phase]) if (old, size, phase) in cells else None for size in sizes for phase in CASES] for old in (False, True)}
    sums = [sum(PATIENCE if x is None else x for x in rows[old]) for old in (False, True)]
    print(f'SUM {name} | new', *map(show, rows[False]), '| v0.64.14', *map(show, rows[True]), f'| {sums[0]:.1f} s against {sums[1]:.1f} s, factor {sums[0] / max(sums[1], .001):.3f}')
missed = []
for size in sizes:
    for phase in CASES:
        new, old, rest = (cells.get(k) for k in ((False, size, phase), (True, size, phase), (False, size, 'commit at rest')))
        if new and old and rest and later(new['listed'], old['listed'], rest['published']):
            missed.append(f'{size} files, {phase}: {show(new["listed"])} s, v0.64.14 {show(old["listed"])} s, one build {show(rest["published"])} s')
if whole:
    print(f'POINT 4 {"NOT KEPT" if missed else "kept"} | calls from before the commit listed too late in {len(missed)} of {len(sizes) * len(CASES)} cases', *missed, sep=' | ')
tiny, text, bad = first(small), [], False
for size in sorted({size for _, size, _ in tiny}):
    new, old, rest = (tiny.get(k, {}).get('published') for k in ((False, size, EVERY_SECOND), (True, size, EVERY_SECOND), (False, size, 'commit at rest')))
    bad = bad or later(new, old, rest)
    text.append(f'{size} files: published after {show(new)} s, v0.64.14 {show(old)} s, one build {show(rest)} s')
print(f'POINT 5 {"NOT KEPT" if bad or not text else "kept"} | small repository, saves every 1 s', *text, sep=' | ')
PY
echo; echo "######## this machine by the rule at the top"
"$py" "$work/points.py" "$work/saves.jsonl" "$work/small.jsonl" || bad=1
echo "daemon logs, first $a, then $b, then the saves"
"$py" "$work/pack.py" "$work/$a/run/stdout.txt" "$work/$b/run/stdout.txt"
gzip -c "$work/saves.jsonl" | base64 -w 8000 | { echo "PACKED 0 0"; sed 's/^/GZ /'; echo "PACKED end"; }
[ -z "${ONLY_SMALL:-}" ] || echo "RESULT trial only: the script reached its end with the small project, code $bad; no verdict about the version"
exit $bad
