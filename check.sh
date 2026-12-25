#!/bin/bash
# gortex call index_repository puts a wrong use of a moved Go field right. What does it cost in a large project?
# The project is this repository at the commit under test, with a few files added below internal/movecheck: a type whose field is used in another
#   package, and that package has a struct of its own with a field of that name. The type is removed, the using files are saved, the type is added
#   in another file: then the use in the other package is listed at the wrong field.
# Two rounds, each on its own machine with its own new index:
#   round 1: wrong use -> index_repository; then index_repository once more with nothing wrong and nothing changed
#   round 2: index_repository with nothing wrong and nothing changed; then the move, the wrong use -> index_repository
# Measured for each call: seconds until the command returns, until the use is right, until the daemon reports that no work is left.
# Meanwhile three agent sessions ask without a break (search_symbols, find_usages, get_symbol_source): how many answers, how long the longest one takes,
#   how many are refused or have fewer rows than before the call, and between which seconds.
# No rule for passing: "RESULT" lines are the answer. "RESULT BAD" means that the check itself failed.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
fail() { echo "RESULT BAD $1"; exit 1; }
BASE=4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1
echo "repair: $(git rev-parse HEAD^), candidate: $BASE"
git merge-base --is-ancestor $BASE HEAD^ || fail "the repair isn't based on the candidate"
changed=$(git diff --name-only $BASE HEAD^ -- '*.go' ':!*_test.go'); [ -n "$changed" ] || fail "the repair changes nothing"
echo "changed: " $changed
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN UP_END=$(($(date +%s) + 140 * 60)); UP_GOBIN=$(dirname "$(command -v go)")
export ORDER=after
mkdir -p $U/t $U/bin/after $U/src
export UP_MOD UP_CACHE UP_ROUND=${PART:-1}; UP_MOD=$(go env GOMODCACHE); UP_CACHE=$(go env GOCACHE)
build() { go build -ldflags "-s -w -X main.version=0.64.15" -o $U/bin/$1/gortex ./cmd/gortex/ 2>&1 | grep -E '^[^ ]+\.go:|^#.*gortex/' ; [ -s $U/bin/$1/gortex ]; }
build after || fail "the commit does not compile"
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors, $(free -g | sed -n 's/^Mem: *\([0-9]*\).*/\1/p') GiB of memory"
git clone -q --no-checkout "$PWD" $U/src/gortex && git -C $U/src/gortex checkout -q -B main "$(git rev-parse HEAD^)" || fail "no copy of the repository"
git -C $U/src/gortex config maintenance.auto false; git -C $U/src/gortex config gc.auto 0   # otherwise a commit starts work in the background that changes files during the copy
for v in $ORDER; do echo "$v: $(HOME=$U/t $U/bin/$v/gortex version | head -1)"; done
cat > $U/t/lib.py <<'END_OF_LIB'
"""Shared parts of the upgrade test: a home folder per case, a daemon that is measured, comparison of two stores.

READY means all of this in every look for HOLD seconds:
  status     `gortex daemon status` says ready and enrichment_complete, nothing is loading, rebuilding or still owed
  repos      `gortex repos --json` lists no outstanding work
  worktrees  every linked worktree has a ready view (each one is asked a question, because a view is built when it is used)
  cpu        the daemon uses less than a quarter of one processor
Not getting ready in time makes the case red, as do missing files, 0 links, a refused question or no answer (see red())."""
import base64, collections, gzip, hashlib, json, os, pathlib, queue, re, shutil, sqlite3, subprocess, sys, threading, time

P = pathlib.Path
Counter = collections.Counter
W = P(os.environ['UPW'])
SRC, BIN = W / 'src', W / 'bin'
END = float(os.environ['UP_END'])
GOBIN = os.environ['UP_GOBIN']
SYSPATH = '/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin'
R = collections.namedtuple('R', 'rc out err s')
NAMES = {p.name for p in SRC.iterdir()} if SRC.exists() else set()
BAD = []   # why the present case is red
NO_SPACE = 'forecast exceeds free space'


class Fail(Exception):
    pass


def say(*a):
    print(time.strftime('%T'), *a, flush=True)


def red(why):
    """the case fails, whatever else it finds out"""
    if why not in BAD:
        BAD.append(why)
        print('RED', why, flush=True)


def left():
    return END - time.time()


def mib(n):
    return round(n / 2**20, 1)


def short(r, n=300):
    return f'rc={r.rc} ' + ' / '.join((r.out + '\n' + r.err).split('\n'))[:n].strip(' /')


def show(label, d):
    print(label, ' '.join(f'{k}={json.dumps(v) if isinstance(v, (dict, list)) else v}' for k, v in d.items()), flush=True)


def path_without_go():
    """The system folders, without a go command in them"""
    if not shutil.which('go', path=SYSPATH):
        return SYSPATH
    d = W / 'nogo'
    if not d.exists():
        d.mkdir()
        for s in SYSPATH.split(':'):
            for f in (P(s).iterdir() if P(s).is_dir() else ()):
                if f.name not in ('go', 'gofmt') and not (d / f.name).exists():
                    (d / f.name).symlink_to(f)
    return str(d)


def quit_all():
    """stop every program of this test that still runs"""
    for p in P('/proc').iterdir():
        if p.name.isdigit():
            try:
                if os.readlink(p / 'exe').startswith(str(W)):
                    os.kill(int(p.name), 9)
            except OSError:
                pass


class Box:
    """One home folder with its own copies of the repositories"""

    def __init__(self, name, repos):
        self.d = W / name
        shutil.rmtree(self.d, ignore_errors=True)
        self.home, self.repos, self.snaps = self.d / 'home', self.d / 'repos', self.d / 'snaps'
        for p in (self.home, self.repos, self.snaps, self.d / 'tmp', self.d / 'logs'):
            p.mkdir(parents=True)
        for r in repos:
            subprocess.run(['cp', '-a', str(SRC / r), str(self.repos / r)], check=True)
        self.go, self.v, self.runs = True, None, 0
        self.must = []   # the repositories that must be there with files and links whenever a daemon is ready
        self.path = lambda r: self.repos / r

    @property
    def store(self):
        return self.home / '.gortex/store/store.sqlite'

    @property
    def cache(self):
        return self.home / '.gortex/cache'

    def env(self, **more):
        e = {'HOME': str(self.home), 'USER': 'user', 'LOGNAME': 'user', 'LANG': 'C.UTF-8', 'SHELL': '/bin/bash', 'TERM': 'dumb', 'TMPDIR': str(self.d / 'tmp'),
             'PATH': ':'.join([str(self.home / 'bin'), GOBIN, SYSPATH] if self.go else [str(self.home / 'bin'), path_without_go()]),
             'GOMODCACHE': os.environ['UP_MOD'], 'GOCACHE': os.environ['UP_CACHE'], **{k: os.environ[k] for k in ('CGO_CFLAGS', 'CGO_CXXFLAGS') if k in os.environ}, 'GOPATH': str(W / 'gopath'), 'GOTOOLCHAIN': 'local'}
        e.update({k: str(v) for k, v in more.items()})
        return e

    def install(self, version):
        b = self.home / 'bin'
        b.mkdir(exist_ok=True)
        shutil.copy2(BIN / version / 'gortex', b / '.next')
        os.replace(b / '.next', b / 'gortex')
        self.v = version

    def run(self, argv, timeout=120, cwd=None, **more):
        t = time.time()
        n = f'{threading.get_ident()}-{time.monotonic_ns()}'
        fo, fe = self.d / f'tmp/o{n}', self.d / f'tmp/e{n}'
        try:   # files, not pipes: a daemon that a command leaves behind must not keep this waiting
            with open(fo, 'wb') as o, open(fe, 'wb') as e:
                p = subprocess.Popen(argv, cwd=cwd or self.repos, env=self.env(**more), stdin=subprocess.DEVNULL, stdout=o, stderr=e)
                try:
                    rc = p.wait(timeout)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()
                    rc = -9
            txt = lambda f: f.read_text(errors='replace')
            return R(rc, txt(fo), txt(fe) + ('' if rc != -9 else f'[stopped after {timeout} s]'), round(time.time() - t, 3))
        finally:
            fo.unlink(missing_ok=True)
            fe.unlink(missing_ok=True)

    def sh(self, cmd, **k):
        r = self.run(['bash', '-c', cmd], **k)
        if cmd.startswith('gortex track ') and r.rc and NO_SPACE not in r.err:
            t, n, said = time.time(), 0, Counter()   # right after a daemon start the command can be refused, it does not wait (#2840)
            while r.rc and NO_SPACE not in r.err and time.time() - t < 180:
                n += 1
                said[f'exit code {r.rc}: ' + re.sub(r'\s+', ' ', re.sub(r'\{.*\}', '', r.err)).strip()[:150]] += 1
                time.sleep(1)
                r = self.run(['bash', '-c', cmd], **k)
            say(f'gortex track was refused {n} times, then exit code {r.rc} after {time.time() - t:.0f} s;', dict(said))
            if r.rc:
                red(f'gortex track is still refused after 180 s: {short(r, 200)}')
        return r

    def call(self, tool, args, repo, timeout=120):
        return self.run(['gortex', 'call', tool, '--json', json.dumps(args), '--format', 'json', '--index', str(repo), '--quiet'], timeout=timeout, cwd=repo)

    def git(self, repo, *a):
        r = subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'gc.auto=0', *a], cwd=repo, env=self.env(), capture_output=True, text=True)
        if r.returncode:
            raise Fail(f'git {" ".join(a)}: {r.stderr.strip()[:200]}')
        return r.stdout.strip()

    def keep(self, name):
        subprocess.run(['rm', '-rf', str(self.snaps / name)], check=True)
        subprocess.run(['cp', '-a', str(self.home), str(self.snaps / name)], check=True)

    def use(self, name):
        subprocess.run(['rm', '-rf', str(self.home)], check=True)
        subprocess.run(['cp', '-a', str(self.snaps / name), str(self.home)], check=True)

    def snap(self, name):
        return self.snaps / name / '.gortex/store/store.sqlite'

    def files(self):
        d = self.store.parent
        return {f.name: mib(f.stat().st_size) for f in sorted(d.iterdir()) if f.is_file()} if d.exists() else {}


class Daemon:
    def __init__(self, box, tag, args='', limit=900, trees=(), before='', **extra):
        self.b, self.tag, self.trees = box, tag, list(trees)
        box.runs += 1
        if box.cache.exists():
            for f in box.cache.glob('daemon*.log*'):   # every start gets its own log
                shutil.move(str(f), str(box.d / 'logs' / f'{box.runs - 1:02d}-{f.name}'))
        self.pid, self.quit, self.peak, self.series, self.status, self.why, self.ready, self.m = None, False, Counter(), [], {}, {}, {}, {}
        self.t0 = time.time()
        self.th = threading.Thread(target=self.sample, daemon=True)
        self.th.start()
        self.r = box.sh(f'{before}gortex daemon start --detach {args}'.strip(), timeout=limit, **extra)
        self.up = self.at()
        while not self.r.rc and not self.pid and self.at() < self.up + 5:
            self.pid = self.pid or self.find()
            time.sleep(.05)

    def at(self):
        return round(time.time() - self.t0, 2)

    def find(self):
        home = f'HOME={self.b.home}'.encode()
        for p in P('/proc').iterdir():
            if p.name.isdigit():
                try:
                    c = (p / 'cmdline').read_bytes().split(b'\0')
                    if len(c) > 2 and c[0].endswith(b'gortex') and c[1:3] == [b'daemon', b'start']:
                        e = (p / 'environ').read_bytes().split(b'\0')
                        if home in e and b'GORTEX_DAEMON_CHILD=1' in e:
                            return int(p.name)
                except OSError:
                    pass

    def children(self):
        kids = collections.defaultdict(list)
        for p in P('/proc').iterdir():
            if p.name.isdigit():
                try:
                    kids[int((p / 'stat').read_text().rsplit(')', 1)[1].split()[1])].append(int(p.name))
                except (OSError, ValueError, IndexError):
                    pass
        out, todo = [], [self.pid]
        while todo:
            for k in kids.get(todo.pop(), ()):
                out.append(k)
                todo.append(k)
        return out

    def sample(self):
        n = 0
        while not self.quit:
            try:
                now = Counter()
                try:
                    for f in os.scandir(self.b.store.parent):
                        k = 'wal' if f.name == 'store.sqlite-wal' else 'store' if f.name == 'store.sqlite' else 'backup' if '.backup' in f.name else 'other'
                        now[k] += f.stat().st_size
                except OSError:
                    pass
                now['disk'] = sum(now.values())
                if self.pid is None and n % 2 == 0:
                    self.pid = self.find()
                if self.pid:
                    s = dict(re.findall(r'^(VmHWM|VmRSS|RssAnon):\s+(\d+)', P(f'/proc/{self.pid}/status').read_text(), re.M))
                    now['rss_top'], now['anon'] = int(s.get('VmHWM', 0)) * 1024, int(s.get('RssAnon', 0)) * 1024
                    if n % 10 == 0:
                        for k in self.children():
                            try:
                                now['helpers'] += int(re.search(r'^VmRSS:\s+(\d+)', P(f'/proc/{k}/status').read_text(), re.M)[1]) * 1024
                            except (OSError, TypeError):
                                pass
                for k, v in now.items():
                    self.peak[k] = max(self.peak[k], v)
                self.series.append((self.at(), now['wal'], now['store'], now['disk']))
            except Exception:
                pass
            n += 1
            time.sleep(.1)

    def alive(self):
        return self.pid is not None and P(f'/proc/{self.pid}').exists()

    def cpu(self):
        try:
            f = P(f'/proc/{self.pid}/stat').read_text().rsplit(')', 1)[1].split()
            return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')
        except (OSError, IndexError):
            return 0

    def first_answers(self, wanted, limit=600):
        """{repository: seconds until the first right answer}, and what was said before"""
        got, said = {}, {}
        while len(got) < len(wanted) and self.at() < limit and self.alive():
            for repo, sym in wanted.items():
                if repo not in got:
                    r = self.b.call('search_symbols', {'query': sym}, self.b.path(repo), timeout=60)
                    if r.rc == 0 and f'::{sym}' in r.out:
                        got[repo] = self.at()
                    else:
                        said.setdefault(re.sub(r'[0-9.]+', 'N', (r.err or r.out).strip().replace('\n', ' '))[:230], self.at())
            time.sleep(.2 if self.at() < 60 else 2)
        return got, said

    def why_not(self):
        why = {'status': [], 'repos': [], 'worktrees': []}
        r = self.b.sh('gortex daemon status --format json', timeout=60)
        try:
            s = self.status = json.loads(r.out)
        except ValueError:
            why['status'].append('no answer: ' + short(r, 160))
            s = {}
        if s:
            why['status'] += [f'{k}=false' for k in ('ready', 'enrichment_complete') if not s.get(k)]
            if s.get('warmup_incomplete'):
                why['status'].append('incomplete: ' + str(s.get('warmup_incomplete_reason'))[:100])
            if (s.get('enrichment') or {}).get('running'):
                why['status'].append('checking: ' + json.dumps(s['enrichment'])[:140])

        def only_the_check(v):   # "deferred passes pending: [enrich]" after the end of all work: the check of this start stopped at its time limit
            return bool(s.get('enrichment_complete')) and isinstance(v, list) and all(isinstance(w, dict) and w.get('kind') == 'deferred_passes_pending' and w.get('passes') == ['enrich'] for w in v)

        def walk(o, path, into):
            if isinstance(o, dict):
                for k, v in o.items():
                    if v and k == 'work_outstanding' and only_the_check(v):
                        self.owed = sorted({str(w.get('prefix')) for w in v})
                        continue
                    if v and k in ('relations_pending', 'loading', 'rebuild_phase', 'restamp_state', 'work_outstanding'):
                        into.append(f'{path}.{k}={json.dumps(v)[:140]}')
                    walk(v, f'{path}.{k}', into)
            elif isinstance(o, list):
                for i, v in enumerate(o):
                    walk(v, f'{path}[{i}]', into)
        walk(s, 'status', why['status'])
        r = self.b.sh('gortex repos --json', timeout=60)
        try:
            walk(json.loads(r.out), 'repos', why['repos'])
        except ValueError:
            why['repos'].append('no answer: ' + short(r, 160))
        for tree, main, sym in self.trees:
            r = self.b.run(['gortex', 'repos', 'explain-view', str(tree), '--index', str(main)], timeout=60)
            if 'ready=true' not in r.out:
                q = self.b.call('search_symbols', {'query': sym}, tree, 60)
                why['worktrees'].append(f'{tree.name}: {short(r, 200)} | asked: {short(q, 120)}')
        return why

    def settle(self, name, limit=900, hold=15):
        s = self.wait_ready(name, limit, hold)
        if 'ready_at' not in s:
            red(f'{name}: not ready: {json.dumps(s)[:260]}')
        if getattr(self, 'owed', None):
            print(f'OWED {name}: the compiler or type check of {self.owed} stopped before its end; status and repos list it as pending until the next start', flush=True)
        if self.b.must and 'gone_at' not in s:
            self.listed(self.b.must)
        return s

    def wait_ready(self, name, limit, hold):
        start, okay, used, wall, parts = time.time(), None, self.cpu(), time.time(), {}
        limit = min(limit, max(45, left() - 90))
        while time.time() - start < limit:
            if not self.alive():
                self.pid = self.pid if self.pid and P(f'/proc/{self.pid}').exists() else self.find()
                if not self.pid:
                    say(name, 'THE DAEMON IS GONE', self.at())
                    return {'gone_at': self.at()}
            time.sleep(2.5)
            why, now, t = self.why_not(), self.cpu(), time.time()
            busy = (now - used) / (t - wall)
            used, wall = now, t
            why['cpu'] = [f'{busy:.0%}'] if busy > .25 else []
            for k, v in why.items():
                if v:
                    parts.pop(k, None)
                    self.why = why
                else:
                    parts.setdefault(k, round(t - self.t0, 1))
            if any(why.values()):
                okay = None
            else:
                okay = okay or t
                if t - okay >= hold:
                    return {'ready_at': round(okay - self.t0, 1), 'waited': round(okay - start, 1), 'parts': parts}
        say(name, 'NOT READY IN TIME', json.dumps({k: v[:4] for k, v in why.items() if v})[:900])
        return {'not_ready_within': round(limit), 'parts': parts, 'still': {k: v[:2] for k, v in why.items() if v}}

    def listed(self, repos):
        """every repository must be there with its files, otherwise all other numbers mean nothing"""
        try:
            rows = json.loads(self.b.sh('gortex daemon status --format json', timeout=60).out).get('tracked_repos') or []
        except ValueError:
            rows = []
        have = {P(r.get('path') or '-').name: r.get('files') or 0 for r in rows}
        want = {r: len(subprocess.run(['git', 'ls-files'], cwd=self.b.path(r), capture_output=True, text=True).stdout.splitlines()) for r in repos}
        n = links(self.b.store)
        print(f'LISTED {self.tag}:', ', '.join(f'{r} {have.get(r, "MISSING")} files indexed of {k} in Git, {n[r]} links' for r, k in want.items()), flush=True)
        bad = [r for r, k in want.items() if have.get(r, 0) < .4 * k or not n[r]]
        if bad:
            raise Fail(f'{self.tag}: not indexed, only a part of it, or no links: {bad}')

    def events(self):
        """[(seconds, message, fields)] of this start"""
        out = []
        for f in sorted(self.b.cache.glob('daemon*.log*')) if self.b.cache.exists() else ():
            for l in f.read_text(errors='replace').splitlines():
                if l.startswith('{'):
                    try:
                        j = json.loads(l)
                        out.append((round(float(j.get('ts', 0)) - self.t0, 2), j.get('msg', ''), j))
                    except ValueError:
                        pass
        return sorted(out, key=lambda x: x[0])

    def timeline(self):
        t = {'start_returned': self.up}
        for s, m, j in self.events():
            if m == 'daemon: backed up the store before its schema upgrade':
                t['backup_took'] = j.get('elapsed')
            elif m == 'daemon: upgrading the store schema without a backup':
                t['no_backup'] = j.get('reason')
            elif m == 'daemon: schema migration complete':
                t.setdefault('schema_steps', {})[str(j.get('version'))] = j.get('elapsed')
                t['schema_done_at'] = s
            elif m == 'daemon: graph queryable':
                t['queryable_at'] = s
            elif m.startswith('dataflow: ') or m in ('DEFERRED-TIMING master.ResolveAll', 'DEFERRED-TIMING master.ResolveFilesAndIncoming'):
                t.setdefault('arguments', []).append([s, m.replace('DEFERRED-TIMING ', ''), {k: j[k] for k in ('files', 'edges', 'rewritten') if k in j}])
            elif m == 'daemon: enrichment complete':
                t['start_work_done_at'] = s
            elif m == 'daemon: reconciled repo from snapshot':
                t.setdefault('reread', {})[j.get('prefix', '?')] = [j.get('route'), j.get('stale_files_reindexed'), round(float(j.get('elapsed') or 0), 1)]
            elif m == 'semantic enrichment starting' and j.get('provider') == 'go-types':
                t.setdefault('go_check', []).append([j.get('repo'), s])
            elif m == 'semantic enrichment complete' and j.get('provider') == 'go-types' and t.get('go_check'):
                t['go_check'][-1] += [s, {k: j.get(k) for k in ('confirmed', 'added', 'partial', 'degraded') if j.get(k)}]
        return t

    def wal_until(self, t):
        return mib(max([w for a, w, *_ in self.series if a <= t] or [0]))

    def log(self, pattern, n=12, width=330):
        hit = [(s, m, j) for s, m, j in self.events() if re.search(pattern, m + ' ' + json.dumps(j), re.I)]
        for s, m, j in hit[:n]:
            say(f'   log {s:8.2f}', m, json.dumps({k: v for k, v in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'stacktrace')})[:width])
        return hit

    def stop(self, kill=False):
        if kill and self.pid:
            os.kill(self.pid, 9)
        t = time.time()
        r = self.b.sh('gortex daemon stop', timeout=300) if not kill else R(0, '', '', 0)
        while self.alive() and time.time() - t < 320:
            time.sleep(.1)
        if self.alive():
            say(self.tag, 'did not stop in time, stopped by force:', short(r))
            os.kill(self.pid, 9)
            time.sleep(1)
        self.quit = True
        self.th.join(5)
        self.took_stop = round(time.time() - t, 1)
        return r

    def sizes(self):
        return {'peak_log_MiB': mib(self.peak['wal']), 'peak_disk_MiB': mib(self.peak['disk']), 'peak_memory_MiB': mib(self.peak['rss_top']),
                'peak_own_memory_MiB': mib(self.peak['anon']), 'peak_helpers_MiB': mib(self.peak['helpers']), 'files_after_MiB': self.b.files()}


# ---- reading a store -------------------------------------------------------------------------------------------------

def orders(c):
    """the two orders for paths that the program adds to SQLite, close enough for this machine"""
    for name, key in (('gortex_path_exact', str), ('gortex_path_folded', str.lower)):
        c.create_collation(name, lambda a, b, key=key: (key(a) > key(b)) - (key(a) < key(b)))
    return c


def ro(path):
    return orders(sqlite3.connect(f'{P(path).resolve().as_uri()}?mode=ro', uri=True, timeout=20))


def one(path, sql, *a):
    c = ro(path)
    try:
        return c.execute(sql, a).fetchall()
    finally:
        c.close()


def version(path):
    return one(path, 'PRAGMA user_version')[0][0]


def columns(c, table):
    return [r[1] for r in c.execute(f'PRAGMA table_xinfo({table})')]


def shape(c):
    k = columns(c, 'edges')
    made = [f"nullif({x},'')" for x in ('semantic_source', 'origin') if x in k]
    return f"coalesce({','.join(made + [repr('(none)')])})", 'view_gen = 0' if 'view_gen' in k else '1 = 1'


def links(path):
    """number of links of every repository, in the main copy"""
    c = ro(path)
    try:
        _, main = shape(c)
        out = Counter()
        for p, n in c.execute(f"SELECT substr(from_id, 1, max(0, instr(from_id, '/') - 1)), count(*) FROM edges WHERE {main} GROUP BY 1"):
            if p in NAMES:
                out[p] += n
        return out
    finally:
        c.close()


def of_kind(path, kind):
    c = ro(path)
    try:
        return c.execute(f"SELECT count(*) FROM edges WHERE {shape(c)[1]} AND kind = ?", (kind,)).fetchone()[0]
    finally:
        c.close()


def some(numbers, *names):
    """these numbers of links must not be 0, otherwise the comparison with them says nothing"""
    for k in names:
        if not numbers.get(k):
            red(f'0 links from the compiler check: {k}')


def go_links(path):
    """links that only the Go compiler check made, in the main copy"""
    c = ro(path)
    try:
        made, main = shape(c)
        return c.execute(f"SELECT count(*) FROM edges WHERE {main} AND {made} = 'go-types'").fetchone()[0]
    finally:
        c.close()


def edges(path):
    c = ro(path)
    try:
        made, main = shape(c)
        i = sys.intern
        return {(i(f), i(t), i(k), i(p), l): i(m) for f, t, k, p, l, m in c.execute(f'SELECT from_id, to_id, kind, file_path, line, {made} FROM edges WHERE {main}')}
    finally:
        c.close()


def nodes(path):
    c = ro(path)
    try:
        main = 'view_gen = 0' if 'view_gen' in columns(c, 'nodes') else '1 = 1'
        return dict(c.execute(f'SELECT id, kind FROM nodes WHERE {main}'))
    finally:
        c.close()


def repo_of(e):
    for p in (e[0], e[3]):   # some links name the file without the repository
        if p.split('/', 1)[0] in NAMES:
            return p.split('/', 1)[0]
    return '(outside)'


def kinds(b, title, *snaps):
    """how many links of these kinds every store has; for arguments: how many name the parameter; for return values: how many start at the function that also receives the value"""
    for name in snaps:
        x = edges(b.snap(name))
        for r in sorted({repo_of(e) for e in x} & set(NAMES)):
            mine = [e for e in x if repo_of(e) == r]
            k = Counter(e[2] for e in mine)
            arg, ret = [e for e in mine if e[2] == 'arg_of'], [e for e in mine if e[2] == 'returns_to']
            print(f'KINDS {title} {name} {r}:', ', '.join(f'{q} {k[q]}' for q in ('similar_to', 'semantically_related', 'co_change', 'value_flow', 'calls', 'references')),
                  f'| arg_of {len(arg)}, to a parameter {sum("#param:" in e[1] for e in arg)} | returns_to {len(ret)}, from the receiving function itself {sum(e[0] == e[1].split("#")[0] for e in ret)}', flush=True)


def side_by_side(b, title, a_name, b_name, n=10):
    """the same place in both stores, with the text of the line"""
    x, y = edges(b.snap(a_name)), edges(b.snap(b_name))
    only_x, only_y = x.keys() - y.keys(), y.keys() - x.keys()
    for kind, same, other in (('arg_of', 0, 1), ('returns_to', 1, 0)):
        there = collections.defaultdict(list)
        for e in only_y:
            if e[2] == kind:
                there[(e[same], e[3], e[4])].append(e)
        rows = [(e, there[(e[same], e[3], e[4])]) for e in sorted(only_x) if e[2] == kind]
        paired = [r for r in rows if r[1]]
        shape = Counter((repo_of(e), ('names the parameter' if '#param:' in e[other] else 'names the function') if other else ('starts at the receiving function' if e[0] == e[1].split('#')[0] else 'starts at another function'),
                         ('names the parameter' if '#param:' in o[0][other] else 'names the function') if other else ('starts at the receiving function' if o[0][0] == o[0][1].split('#')[0] else 'starts at another function')) for e, o in paired)
        print(f'PAIRS {title} {kind}: {len(rows)} only in {a_name}, {len(paired)} of them have a partner in {b_name};', '; '.join(f'{r}: {a_name} {p}, {b_name} {q}: {c}' for (r, p, q), c in shape.most_common(8)), flush=True)
        step = max(1, len(paired) // n)
        for e, o in paired[::step][:n]:
            r, _, f = e[3].partition('/')
            try:
                line = (b.path(r) / f).read_text(errors='replace').split('\n')[int(e[4]) - 1].strip()[:150]
            except (OSError, ValueError, IndexError):
                line = '?'
            print(f'      {kind} {e[3]}:{e[4]} source: {line}')
            print(f'         {a_name}: {e[0]} -> {e[1]} ({x[e]})')
            for q in o[:2]:
                print(f'         {b_name}: {q[0]} -> {q[1]} ({y[q]})')
    sys.stdout.flush()


def compare(title, a_path, b_path, a='upgraded', b='fresh', examples=1, limit=40):
    """Links and symbols of the main copy in two stores. Prints kind, number and an example of every difference."""
    x, y = edges(a_path), edges(b_path)
    more, less = x.keys() - y.keys(), y.keys() - x.keys()
    total = {}
    for r in sorted({repo_of(e) for e in x} | {repo_of(e) for e in y}):
        kx, ky = Counter(e[2] for e in x if repo_of(e) == r), Counter(e[2] for e in y if repo_of(e) == r)
        dm, dl = Counter(e[2] for e in more if repo_of(e) == r), Counter(e[2] for e in less if repo_of(e) == r)
        total[r] = {a: sum(kx.values()), b: sum(ky.values()), f'only_{a}': sum(dm.values()), f'only_{b}': sum(dl.values())}
        show(f'LINKS {title} {r}:', total[r])
        if r in NAMES and not (kx and ky):
            red(f'{title}: {r} has 0 links in the store "{b if kx else a}"')
        for k in sorted(set(dm) | set(dl), key=lambda k: -(dm[k] + dl[k])):
            print(f'      {k:24} {a} {kx[k]:7,} {b} {ky[k]:7,}   only {a} {dm[k]:5,}   only {b} {dl[k]:5,}')
    for name, some, src in ((f'only {a}', more, x), (f'only {b}', less, y)):
        by = collections.defaultdict(list)
        for e in some:
            by[(repo_of(e), e[2], src[e])].append(e)
        for (r, k, m), es in sorted(by.items(), key=lambda z: -len(z[1]))[:limit]:
            for e in sorted(es)[:examples]:
                print(f'      {name}: {r} {k} made by {m}: {len(es)}, e.g. {e[0]} -> {e[1]} @{e[3]}:{e[4]}')
    other = Counter((repo_of(e), e[2], y[e], x[e]) for e in x.keys() & y.keys() if x[e] != y[e])
    for (r, k, m1, m2), n in other.most_common(12):
        print(f'      same link, other origin: {r} {k} {b}: {m1}, {a}: {m2}: {n}')
    nx, ny = nodes(a_path), nodes(b_path)
    for name, some, src in ((f'only {a}', nx.keys() - ny.keys(), nx), (f'only {b}', ny.keys() - nx.keys(), ny)):
        by = collections.defaultdict(list)
        for n in some:
            by[src[n]].append(n)
        for k, ns in sorted(by.items(), key=lambda z: -len(z[1]))[:12]:
            print(f'      symbols {name}: {k}: {len(ns)}, e.g. {sorted(ns)[0]}')
    sys.stdout.flush()
    return {'links': total, 'more': len(more), 'less': len(less), 'other_origin': sum(other.values()),
            'symbols_more': len(nx.keys() - ny.keys()), 'symbols_less': len(ny.keys() - nx.keys())}


def pick(path, repo, ranks=(0, 2, 5, 10, 25, 60, 120)):
    """a few functions of a repository, from the most used to rarely used ones"""
    rows = one(path, "SELECT e.to_id, n.name, count(*) c FROM edges e JOIN nodes n ON n.id = e.to_id AND n.view_gen = 0 WHERE e.view_gen = 0 AND e.kind IN ('calls', 'references') "
                     "AND n.kind IN ('function', 'method') AND n.repo_prefix = ? GROUP BY 1 ORDER BY c DESC, 1", repo)
    return [(rows[i][0], rows[i][1]) for i in ranks if i < len(rows)]


def rows_of(text):
    """the rows of an answer, without times and positions in the list"""
    rows = set()

    def walk(o, key):
        if isinstance(o, dict):
            f = o.get('from') or o.get('from_id') or o.get('id') or o.get('caller')
            if isinstance(f, str) and ('/' in f or '::' in f):
                rows.add((key, f, str(o.get('to') or o.get('to_id') or ''), str(o.get('file_path') or o.get('file') or ''), str(o.get('line') or o.get('start_line') or ''), str(o.get('kind') or ''), str(o.get('origin') or '')))
            for k, v in o.items():
                walk(v, k)
        elif isinstance(o, list):
            for v in o:
                walk(v, key)
    walk(json.loads(text), '')
    return rows


BESIDES = {}   # what an answer says besides its rows, for example that it is incomplete


def besides(text):
    o = json.loads(text)
    cut = lambda v: v if not isinstance(v, (dict, list)) else {k: cut(x) for k, x in v.items() if not isinstance(x, list)} if isinstance(v, dict) else f'{len(v)} rows'
    return json.dumps(cut(o))[:500]


def ask(d, symbols, places):
    """{(place, tool, symbol): rows or the refusal}"""
    got = {}
    for place, where in places.items():
        for sid, name in symbols:
            for tool, args in (('get_callers', {'id': sid, 'depth': 1, 'limit': 500}), ('find_usages', {'id': sid, 'limit': 500}), ('search_symbols', {'query': name, 'limit': 20})):
                r = d.b.call(tool, args, where)
                try:
                    if r.rc or '"error_code"' in r.out[:600]:
                        raise ValueError
                    got[place, tool, sid] = rows_of(r.out)
                    BESIDES[d.tag, place, tool, sid] = besides(r.out)
                except ValueError:
                    got[place, tool, sid] = short(r, 200)
            if len(got) == 3 and all(isinstance(v, str) for v in got.values()):   # nothing below could be believed
                raise Fail(f'the first questions got no real answer: {got}')
    return got


def compare_answers(title, x, y, a='upgraded', b='fresh', limit=30):
    same = diff = origin = refused = empty = 0
    for k in sorted(x.keys() | y.keys()):
        p, q = x.get(k), y.get(k)
        if isinstance(p, str) or isinstance(q, str):
            refused += 1
            if p != q or refused <= 3:
                print(f'      refused {k}: {a}: {p if isinstance(p, str) else len(p or ())} | {b}: {q if isinstance(q, str) else len(q or ())}')
            continue
        empty += not p and not q
        if p == q:
            same += 1
            continue
        cut = lambda s: {r[:6] for r in s}
        if cut(p) == cut(q):
            origin += 1
            continue
        diff += 1
        if diff <= limit:
            m, l = sorted(cut(p) - cut(q)), sorted(cut(q) - cut(p))
            f = lambda r: f'{r[0]} {r[1]} {r[5]} @{r[3]}:{r[4]}'
            print(f'      answer differs {k}: {a} {len(p)} rows, {b} {len(q)} rows; only {a} {len(m)} {f(m[0]) if m else ""}; only {b} {len(l)} {f(l[0]) if l else ""}')
            if k[1] != 'search_symbols':
                for t, v in BESIDES.items():
                    if t[1:] == k:
                        print(f'         {t[0]}, besides its rows: {v}')
                for name, z in ((a, m), (b, l)):
                    for r in z[1:12]:
                        print(f'         only {name}: {f(r)}')
    s = {'asked': len(x.keys() | y.keys()), 'same': same, 'other_origin_only': origin, 'different': diff, 'refused': refused, 'empty_in_both': empty}
    show(f'ANSWERS {title}:', s)
    if refused:
        red(f'{title}: {refused} of {s["asked"]} questions were refused')
    if not s['asked'] or empty * 2 > s['asked']:
        red(f'{title}: {empty} of {s["asked"]} answers are empty in both stores')
    return s


def records(path):
    """contract records of the main copy: {repository: {version: number}}"""
    out = collections.defaultdict(dict)
    for r, v, n in one(path, 'SELECT repo_prefix, version, count(*) FROM generation_contract_boundary_receipt WHERE view_gen = 0 GROUP BY 1, 2'):
        out[r][v.rsplit('-', 1)[-1]] = n
    return dict(out)


def sha(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for b in iter(lambda: f.read(1 << 20), b''):
            h.update(b)
    return h.hexdigest()[:16]


SHORT_NAMES = set('explore search read relations trace analyze ask change review pr recall workspace response capabilities edit refactor remember workspace_admin overlay session publish_review'.split())


class Mcp:
    """A small MCP client over `gortex mcp`. Like a coding agent it runs in the folder of the project;
    away=True is a program that starts it for the project from another folder."""

    def __init__(self, box, client, cwd, away=False, **extra):
        self.again, self.old_names = (box, client, cwd, away, extra), None
        self.err = open(box.d / 'tmp' / f'mcp-{time.monotonic_ns()}.err', 'w+')
        self.p = subprocess.Popen(['gortex', 'mcp'] if away else ['bash', '-c', 'gortex mcp; exit $?'], cwd=cwd, env=box.env(**extra), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err, text=True, bufsize=1)
        self.q, self.n = queue.Queue(), 0
        threading.Thread(target=lambda: [self.q.put(l) for l in self.p.stdout], daemon=True).start()
        self.hello = self.ask('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': client, 'version': '1.0'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '\n')
        self.p.stdin.flush()

    def wait(self, want, timeout=90):
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = json.loads(self.q.get(timeout=1))
            except (queue.Empty, ValueError):
                if self.p.poll() is not None:
                    break
                continue
            if want(m):
                return m
        return {'error': {'message': 'no answer in time', 'exit': self.p.poll()}}

    def ask(self, method, params, timeout=90):
        self.n += 1
        n = self.n
        self.send({'jsonrpc': '2.0', 'id': n, 'method': method, 'params': params})
        return self.wait(lambda m: m.get('id') == n, timeout)

    def tool(self, name, args, timeout=90):
        """(is it an error, text). A session has the 21 short names; the others exist only in a session with GORTEX_TOOLS=full."""
        if name not in SHORT_NAMES and 'GORTEX_TOOLS' not in self.again[4]:
            if not self.old_names:
                box, client, cwd, away, extra = self.again
                self.old_names = Mcp(box, client, cwd, away, **extra, GORTEX_TOOLS='full')
            return self.old_names.tool(name, args, timeout)
        m = self.ask('tools/call', {'name': name, 'arguments': args}, timeout)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        t = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')
        return bool(r.get('isError')), t or json.dumps(r.get('structuredContent', r))

    def prove(self, text, name, args, limit=120):
        """a real answer in this session before anything is measured or compared with it"""
        end, t = time.time() + limit, ''
        while time.time() < end:
            bad, t = self.tool(name, args)
            if not bad and text in t:
                return self
            time.sleep(2)
        raise Fail(f'no real answer in a session of {self.again[1]}: {t[:300]}')

    def close(self):
        if self.old_names:
            self.old_names.close()
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.seek(0)
        return self.err.read()
END_OF_LIB
cat > $U/t/toy.py <<'END_OF_TOY'
"""A Go type moves to another file: which functions does find_usages list for its field? See the rule at the top of the script."""
import itertools, traceback
from lib import *

VERSIONS = os.environ['ORDER'].split()   # v0.64.14 = its release, before = the release candidate, after = the candidate with the repair
CASES = ('own field',)
SUB = 'internal/movecheck'   # the folder of the made-up files
PREFIX = ['?']   # the repository's name in the IDs, read from the store
MOVES = [dict(n=f'{i:02d}', place='main', way='plain', order='users saved between', other=x) for i, x in enumerate((x for x in CASES for _ in range(2)), 1)]
TIMES = ('complete', '60 s later', 'after a restart')
NO_WRITES = set()


def type_of(n):
    return f'type Box{n} struct{{ Size{n} int }}\n\nfunc NewBox{n}() *Box{n} {{ return &Box{n}{{Size{n}: 1}} }}\n'


def methods_of(n):
    return f'package c{n}\n\nfunc (b *Box{n}) Area{n}() int {{ return b.Size{n} }}\n\nfunc (b *Box{n}) Grow{n}() {{ b.Size{n} = 2 }}\n'


def make(root):
    files = {}
    for m in MOVES:
        n = m['n']
        d = f'pkg/c{n}'
        files[f'{d}/box.go'] = f'package c{n}\n\n{type_of(n)}'
        files[f'{d}/methods.go'] = methods_of(n)
        files[f'{d}/use.go'] = f'package c{n}\n\nfunc Use{n}(b *Box{n}) int {{ return b.Size{n} }}\n'
        if True:
            files[f'app/c{n}.go'] = f'package app\n\nimport "github.com/zzet/gortex/internal/movecheck/pkg/c{n}"\n\nfunc Run{n}(b *c{n}.Box{n}) int {{ return b.Size{n} }}\n'
        if m['other'] == 'own field':
            files[f'app/own{n}.go'] = f'package app\n\ntype Own{n} struct{{ Size{n} int }}\n\nfunc Load{n}(o *Own{n}) int {{ return o.Size{n} }}\n'
        if m['other'] == 'same package':
            files[f'{d}/crate.go'] = f'package c{n}\n\ntype Crate{n} struct{{ Size{n} int }}\n\nfunc (c Crate{n}) Holds{n}(b *Box{n}) int {{ return b.Size{n} }}\n'
            files[f'{d}/load.go'] = f'package c{n}\n\nfunc Load{n}(c *Crate{n}) int {{ return c.Size{n} }}\n'
        if m['other'] == 'other package':
            files[f'zoo/c{n}/box.go'] = f'package c{n}\n\ntype Box{n} struct{{ Size{n} int }}\n'
            files[f'zoo/c{n}/load.go'] = f'package c{n}\n\nfunc Load{n}(b *Box{n}) int {{ return b.Size{n} }}\n'
    for name, text in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_text(text)


def expected(m, at):
    """[(name of the field, its id, {function: id})]"""
    n = m['n']
    d = f'pkg/c{n}'
    box = {f'Area{n}': f'{d}/methods.go::Box{n}.Area{n}', f'Grow{n}': f'{d}/methods.go::Box{n}.Grow{n}', f'Use{n}': f'{d}/use.go::Use{n}'}
    if True:
        box[f'Run{n}'] = f'app/c{n}.go::Run{n}'
    if m['other'] == 'no other field':
        return [('Box', f'{d}/{at}::Box{n}.Size{n}', box)]
    if m['other'] == 'own field':
        return [('Box', f'{d}/{at}::Box{n}.Size{n}', box), ('Own', f'app/own{n}.go::Own{n}.Size{n}', {f'Load{n}': f'app/own{n}.go::Load{n}'})]
    if m['other'] == 'same package':
        box[f'Holds{n}'] = f'{d}/crate.go::Crate{n}.Holds{n}'
        return [('Box', f'{d}/{at}::Box{n}.Size{n}', box), ('Crate', f'{d}/crate.go::Crate{n}.Size{n}', {f'Load{n}': f'{d}/load.go::Load{n}'})]
    return [('Box', f'{d}/{at}::Box{n}.Size{n}', box), ('Box of the other package', f'zoo/c{n}/box.go::Box{n}.Size{n}', {f'Load{n}': f'zoo/c{n}/load.go::Load{n}'})]


def ask_for(b, where, m, at):
    """[(name of the field, missing, wrong, text of the answer)]"""
    fields, out = expected(m, at), []
    everyone = {k: v for _, _, users in fields for k, v in users.items()}
    for name, target, users in fields:
        want = {k for k in users if b.v not in NO_WRITES or not k.startswith('Grow')}
        for _ in range(30):
            r = b.call('find_usages', {'id': f'{PREFIX[0]}/{SUB}/{target}', 'limit': 500}, where, 60)
            if not r.rc and '"error_code"' not in r.out[:600]:
                got = {k for k, v in everyone.items() if f'{v}"' in r.out}
                out.append((name, sorted(want - got), sorted(got - set(users)), r.out))
                break
            time.sleep(1)
        else:
            print(f'NO ANSWER {b.v} {target}: {short(r, 300)}')
            out.append((name, sorted(want), [], short(r, 300)))
    return out


def right(a):
    return not any(miss or wrong for _, miss, wrong, _ in a)


def text_of(a):
    return ' | '.join(f'{name}: ' + ('right' if not miss and not wrong else ', '.join([f'{len(miss)} missing {" ".join(miss)}'] * bool(miss) + [f'{len(wrong)} WRONG {" ".join(wrong)}'] * bool(wrong)))
                      for name, miss, wrong, _ in a)


def quiet(b, d, what, where, need):
    """waits until the store has the change (need: an id that must be found by name) and the daemon reports nothing open"""
    end, good, why = time.time() + 1500, 0, {}
    while True:
        r = b.call('search_symbols', {'query': need.rsplit('::', 1)[1].split('.')[-1], 'limit': 20}, where, 60)
        if not r.rc and f'{need}"' in r.out:
            break
        if time.time() > end:
            raise Fail(f'{what}: {need} is not found after 1500 s: {short(r, 300)}')
        time.sleep(.5)
    while time.time() < end:
        why = d.why_not()
        good = 0 if any(why.values()) else good + 1
        if good == 2:
            return
        time.sleep(.5)
    raise Fail(f'{what}: not complete after 1500 s: {json.dumps(why)[:400]}')


def step(b, d, m, where, which, session):
    """one save: old (the type leaves its file), new (it is in the other file), users (two files that use it get one more function)"""
    n, folder = m['n'], where / SUB / f'pkg/c{m["n"]}'
    old, new, more = f'func Rest{n}() int {{ return 1 }}\n', f'package c{n}\n\n{type_of(n)}', lambda x: f'func {x}{n}() int {{ return 3 }}\n\n'
    grow, use = f'func (b *Box{n}) Grow{n}()', f'func Use{n}('
    edits = {'old': [('box.go', type_of(n), old)], 'new': [('moved.go', None, new)], 'users': [('methods.go', grow, more('Among') + grow), ('use.go', use, more('Beside') + use)]}
    need = {'old': (f'box.go::Rest{n}',), 'new': (f'moved.go::NewBox{n}',), 'users': (f'methods.go::Among{n}', f'use.go::Beside{n}')}
    if True:
        run = f'func Run{n}('
        edits['users'].append((f'../../app/c{n}.go', run, more('Close') + run))
        need['users'] += (f'../../app/c{n}.go::Close{n}',)
    calls = {}
    for file, was, text in (e for w in which for e in edits[w]):
        if m['way'] == 'plain':
            (folder / file).write_text(text if was is None else (folder / file).read_text().replace(was, text))
            continue
        session.n += 1   # like an agent that calls tools in parallel: the second one doesn't wait for the answer to the first
        calls[session.n] = file
        args = {'path': str(folder / file), 'content': text} if was is None else {'path': str(folder / file), 'old_string': was, 'new_string': text}
        session.send({'jsonrpc': '2.0', 'id': session.n, 'method': 'tools/call', 'params': {'name': 'write_file' if was is None else 'edit_file', 'arguments': args}})
    while calls:
        a = session.wait(lambda x: x.get('id') in calls, 120)
        if 'result' not in a or a['result'].get('isError'):
            raise Fail(f'{m}: the tool failed for {calls.get(a.get("id"))}: {json.dumps(a)[:400]}')
        del calls[a['id']]
    for file, was, text in (e for w in which for e in edits[w]):
        if text not in (folder / file).read_text():
            raise Fail(f'{m}: {file} is not as expected')
    for w in which:
        for x in need[w]:
            quiet(b, d, f'{m}: {w}', where, os.path.normpath(f'pkg/c{n}/{x}'))


def state(b, where, m):
    a = ask_for(b, where, m, 'moved.go')
    return a, 'right' if right(a) else text_of(a)


class Asker:
    """one agent session that asks the same question again and again"""

    def __init__(self, b, where, tool, args):
        self.s, self.tool, self.args = Mcp(b, 'claude-code', where, GORTEX_TOOLS='full'), tool, args
        self.seen, self.quit = [], False   # (when it was asked, seconds, refused, rows, text)
        self.t = threading.Thread(target=self.loop, daemon=True)
        self.t.start()

    def loop(self):
        while not self.quit:
            t = time.time()
            try:
                bad, text = self.s.tool(self.tool, self.args, 1500)
            except Exception as e:
                bad, text = True, f'the session broke: {e}'
            bad = bad or '"error_code"' in text[:600]
            self.seen.append((t, time.time() - t, bad, sum('::' in l for l in text.split('\n')), re.sub(r'\s+', ' ', text)[:260], self.kind(text)))
            time.sleep(.2)

    @staticmethod
    def kind(text):
        """(does it say that the symbol isn't there?, what the answer says outside its rows: a mark like "not final" would be there)"""
        rest = ' '.join(' '.join(l for l in text.split('\n') if '::' not in l).split())
        gone = 'symbol_not_found' in text[:400] or 'symbol not found' in text[:400]
        return 'says that the symbol is not found' if gone else 'an answer', '' if gone else re.sub(r'\d+', 'N', rest)[:700]

    def stop(self):
        self.quit = True
        self.t.join(60)
        self.s.close()


def about(b):
    path = b.home / '.gortex/store/store.sqlite'
    kinds = Counter(nodes(path).values())
    c = ro(path)
    try:
        links = c.execute(f"SELECT count(*) FROM edges WHERE {shape(c)[1]}").fetchone()[0]
    finally:
        c.close()
    print(f'RESULT SIZE {sum(kinds.values())} symbols in the index ({kinds["function"]} functions, {kinds["method"]} methods, {kinds["type"] + kinds["interface"]} types, '
          f'{kinds["field"]} fields, {kinds["file"]} files), {links} links', flush=True)
    return dict(kinds)


def busy_function(b):
    """a function with about 50 callers, for the questions meanwhile"""
    path = b.home / '.gortex/store/store.sqlite'
    c = ro(path)
    try:
        text = 'from_key' in columns(c, 'edges')
        sql = ("SELECT t.text, count(*) n FROM edges e JOIN symbol_ids t ON t.key = e.to_key" if text else "SELECT to_id, count(*) n FROM edges e") + " WHERE e.view_gen = 0 AND e.kind = 'calls' GROUP BY 1 HAVING n BETWEEN 40 AND 60 ORDER BY 1"
        return next(i for i, _ in c.execute(sql) if i.startswith(f'{PREFIX[0]}/internal/') and '_test.go' not in i and 'movecheck' not in i and i.count('::') == 1 and '#' not in i)
    finally:
        c.close()


def call(b, d, where, title, wrong):
    """gortex call index_repository, with questions before, during and after it"""
    f = busy_function(b)
    ask = {'search_symbols': {'query': 'store writer transaction', 'limit': 10}, 'find_usages': {'id': f, 'limit': 200}, 'get_symbol_source': {'id': f}}
    askers = {t: Asker(b, where, t, a) for t, a in ask.items()}
    time.sleep(30)
    began, got = time.time(), {}

    def command():
        got['r'] = b.call('index_repository', {'path': str(where)}, where, 3000)
        got['returned'] = time.time() - began
    t = threading.Thread(target=command, daemon=True)
    t.start()
    open_, right_at, calm, done = list(wrong), {}, 0, None
    while time.time() - began < min(3600, left() - 300) and (open_ or t.is_alive() or done is None):
        for m in list(open_):
            try:
                if state(b, where, m)[1] == 'right':
                    right_at[m['n']] = time.time() - began
                    open_.remove(m)
            except Exception as e:
                print('  not answered:', str(e)[:200], flush=True)
        if not t.is_alive() and done is None:
            why = d.why_not()
            if any(why.values()):
                calm = 0
            else:
                first = time.time() if not calm else first
                calm += 1
                done = first - began if calm == 4 else None
        time.sleep(.5)
    t.join(5)
    time.sleep(45)
    for a in askers.values():
        a.stop()
    r = got.get('r')
    print(f'COMMAND {title}: {short(r, 700) if r else "still running"}', flush=True)
    num = lambda x: 'not seen' if x is None else f'{x:.1f} s'
    print(f'RESULT {title}: the command returned after {num(got.get("returned"))}' + (f', rc={r.rc}' if r else '') + (f'; the {len(wrong)} wrong uses are right after ' + (', '.join(num(right_at.get(m["n"])) for m in wrong)) if wrong else '')
          + f'; no work left after {num(done)}', flush=True)
    for m in MOVES:
        print(f'AFTER {title} {m["n"]}: {state(b, where, m)[1]}', flush=True)
    end = began + max(done or 0, got.get('returned') or 0, *right_at.values(), 0)
    for tool, a in askers.items():
        before = [x for x in a.seen if x[0] + x[1] < began]
        during = [x for x in a.seen if x[0] + x[1] >= began and x[0] <= end]
        usual = Counter(x[3] for x in before).most_common(1)[0][0] if before else None
        refused, fewer = [x for x in during if x[2]], [x for x in during if not x[2] and usual and x[3] < usual]
        span = lambda xs: f'{xs[0][0] - began:.1f} to {xs[-1][0] + xs[-1][1] - began:.1f} s' if xs else '-'
        slow = max(during, key=lambda x: x[1], default=None)
        print(f'RESULT {title}, {tool} meanwhile: {len(during)} questions, {len(refused)} refused ({span(refused)}), {len(fewer)} with fewer rows than the usual {usual} ({span(fewer)}, at least {min((x[3] for x in fewer), default="-")}); '
              + (f'longest {slow[1]:.2f} s (asked at {slow[0] - began:.1f} s), {sum(x[1] > 1 for x in during)} over 1 s' if slow else '') + f'; before the call {len(before)} questions, {sum(x[2] for x in before)} refused, longest {max((x[1] for x in before), default=0):.2f} s', flush=True)
        groups = {}
        for x in [*refused, *fewer]:
            groups.setdefault(x[5], []).append(x)
        for (what, rest), xs in sorted(groups.items(), key=lambda g: g[1][0][0])[:8]:
            print(f'  SHORT {tool}: {what}, {len(xs)} times, {span(xs)}, {min(x[3] for x in xs)} to {max(x[3] for x in xs)} rows; outside the rows it says: {rest or "-"}', flush=True)
        print(f'  USUAL {tool}: outside the rows it says: {next((x[5][1] for x in before if x[3] == usual), "-")}', flush=True)
        for x in [*refused[:2], *fewer[:1]]:
            print(f'  {"REFUSED" if x[2] else "FEWER ROWS"} {tool} at {x[0] - began:.1f} s: {x[4]}', flush=True)


def move(b, d, where):
    for m in MOVES:
        for which in (('old',), ('users',), ('new',)):
            t = time.time()
            step(b, d, m, where, which, None)
            print(f'SAVED {m["n"]} {which[0]}: complete after {time.time() - t:.1f} s', flush=True)
    time.sleep(62)
    texts = {m['n']: state(b, where, m)[1] for m in MOVES}
    print('START', texts, flush=True)
    return [m for m in MOVES if texts[m['n']] != 'right']


def go(number):
    b = Box(f'round-{number}', ['gortex'])
    b.install('after')
    where = b.path('gortex')
    try:
        d = Daemon(b, f'round {number}')
        if d.r.rc:
            raise Fail(short(d.r))
        t = time.time()
        say('track:', short(b.sh(f'gortex track {where}', timeout=3000), 300))
        s = d.settle('first index', limit=4000, hold=10)
        print(f'RESULT FIRST INDEX of the project, for comparison: no work left after {time.time() - t - 10:.0f} s; type check: {d.timeline().get("go_check")}', json.dumps(s)[:300], flush=True)
        about(b)
        PREFIX[0] = next(i for i in nodes(b.home / '.gortex/store/store.sqlite') if i.endswith(f'/{SUB}/pkg/c01/box.go::Box01')).split('/', 1)[0]
        bad = [f'{m["n"]}: {text_of(a)}' for m in MOVES for a in [ask_for(b, where, m, 'box.go')] if not right(a)]
        if bad:
            raise Fail(f'before the moves: {bad[:3]}')
        if number == 2:
            call(b, d, where, 'nothing changed (round 2)', [])
        wrong = move(b, d, where)
        if not wrong:
            raise Fail('no use is wrong after the move')
        call(b, d, where, f'wrong use (round {number})', wrong)
        if number == 1:
            call(b, d, where, 'nothing changed (round 1)', [])
        print('PEAKS', d.sizes(), flush=True)
        d.stop()
    finally:
        quit_all()


def main():
    root = SRC / 'gortex'
    make(root / SUB)
    for c in (['add', '-A'], ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', 'commit', '-q', '-m', 'made-up files']):
        subprocess.run(['git', *c], cwd=root, check=True)
    NAMES.add('gortex')
    v = subprocess.run(['go', 'vet', f'./{SUB}/...'], cwd=root, capture_output=True, text=True)
    if v.returncode:
        print('RESULT BAD the made-up files do not compile:', v.stderr[:600])
        sys.exit(1)
    failed = False
    try:
        go(int(os.environ['UP_ROUND']))
    except Exception as e:
        failed = True
        traceback.print_exc()
        print(f'RESULT BAD {str(e)[:500]}', flush=True)
    if failed or BAD:
        print('RESULT BAD', '; '.join(BAD)[:600])
        sys.exit(1)


main()
END_OF_TOY
cd $U/t && python3 toy.py 2>&1
