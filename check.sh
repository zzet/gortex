#!/bin/bash
# A Python file calls a function through its module (import requests; requests.get(...)). Then a class with a method of the same name is added to this file and saved (#3015).
# Do the calls still lead to the function of the module, and does find_usages of this function still name them? With the daemon, in the main checkout and in a linked worktree.
# v0.64.14, the release branch (b4f7f96e3) and the release branch with the repair, all built here in the same way, on one machine, each with its own home folder and its own index.
# Parts 1 and 2: psf/requests at 76dfda3. Parts 3 and 4: a small project with a module in the root folder, a module in src, a package in src, the standard library, two bare names (from ... import ...) and TypeScript with a named import; two of the four calling functions also call a method of the same name on an object. Parts 2 and 4 take the versions in reverse order.
# Part 5: the small project again, main checkout only: ten times two saves of every calling file, 20 to 195 ms apart, first a comment, then the class. After every round the class is removed again. Before that: which rows a Python file with three imports has in the new index and after a comment is saved.
# Part 6: a call is there without its import, and a save adds the import: alone, or right after another save of the file, 20 to 195 ms apart. Python, TypeScript, C# and Java, both places. Compared with a new index of the same files.
# Steps: new index; saved with a comment; class added; 20 s later; saved again with a comment; class removed; class added once more, then a commit; class added, then a new start; class added, then index_repository.
# At the end every version makes a new index of the files as they were after the class was added; all calls of the calling files are compared with it.
# Rule, fixed on 25 December 2026 before any data: with the repair the calls are right at rest after the class was added, in both places, and no right link is fewer than on the release branch.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
fail() { echo "RESULT BAD $1"; exit 1; }
old=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 new=b4f7f96e3444a23d35b4d7255b944dfc4207737b
[ "$(git rev-parse HEAD~3)" = $new ] || fail "these are not two commits on the release branch"
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN UP_END=$(($(date +%s) + 80 * 60)); UP_GOBIN=$(dirname "$(command -v go)")
export VERSIONS="v0.64.14 release repaired"; case "${PART:-1}" in 2|4) VERSIONS="repaired release v0.64.14";; esac
mkdir -p $U/t $U/src $U/bin/v0.64.14 $U/bin/release $U/bin/repaired
git worktree add -q --detach $U/old $old || fail "no v0.64.14"
git worktree add -q --detach $U/new $new || fail "no release branch"
build() { (cd "$1" && go build -trimpath -ldflags "-s -w -X main.version=$3" -o $U/bin/$2/gortex ./cmd/gortex/ 2>&1 | grep -E '^[^ ]+\.go:|^#.*gortex/'); [ -s $U/bin/$2/gortex ] || fail "the build of $2 failed"; }
build . repaired 0.64.15; build $U/old v0.64.14 0.64.14; build $U/new release 0.64.15
for v in $VERSIONS; do echo "$v: $(HOME=$U/t $U/bin/$v/gortex version | head -1)"; done
if [ "${PART:-1}" -lt 3 ]; then
  git clone -q https://github.com/psf/requests $U/src/requests && git -C $U/src/requests checkout -q 76dfda3dbbe33933fa68700320ad889a3b97aa6a || fail "no requests"
fi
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
             'GOMODCACHE': str(W / 'gomod'), 'GOCACHE': str(self.d / 'gocache'), 'GOPATH': str(W / 'gopath'), 'GOTOOLCHAIN': 'local'}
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
    c = orders(sqlite3.connect(f'{P(path).resolve().as_uri()}?mode=ro', uri=True, timeout=20))
    if 'from_key' in {r[1] for r in c.execute('PRAGMA main.table_xinfo(edges)')}:   # the new layout keeps the names in tables of their own
        c.execute('CREATE TEMP VIEW edges AS SELECT e.*, (SELECT text FROM main.symbol_ids WHERE key = e.from_key) AS from_id, '
                  '(SELECT text FROM main.symbol_ids WHERE key = e.to_key) AS to_id, (SELECT text FROM main.edge_paths WHERE key = e.file_key) AS file_path FROM main.edges e')
    return c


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
cat > $U/t/many.py <<'END_OF_MANY'
"""See the top of the script."""
import traceback
from lib import *

VERSIONS = os.environ['VERSIONS'].split()
PART = int(os.environ.get('PART', '1'))
REPO = 'requests' if PART < 3 else 'small'
Case = collections.namedtuple('Case', 'title file call name target')
CASES = {
    'requests': [Case('requests.get in tests/test_requests.py', 'tests/test_requests.py', r'\brequests\.get\(', 'get', 'src/requests/api.py::get')],
    'small': [Case('helpers.load, module in the root folder', 'use_helpers.py', r'\bhelpers\.load\(', 'load', 'helpers.py::load'),
              Case('nested.fetch, module in src', 'tests/use_nested.py', r'\bnested\.fetch\(', 'fetch', 'src/nested.py::fetch'),
              Case('pack.take, package in src that passes on the function of its module', 'tests/use_pack.py', r'\bpack\.take\(', 'take', 'src/pack/api.py::take'),
              Case('os.environ.get, standard library', 'use_os.py', r'\bos\.environ\.get\(', 'get', None),
              Case('choose, from picked import choose', 'use_picked.py', r'return choose\(', 'choose', 'picked.py::choose'),
              Case('gather, from bundle import gather, passed on by its package', 'tests/use_bundle.py', r'return gather\(', 'gather', 'src/bundle/api.py::gather'),
              Case('attach, TypeScript with a named import', 'web/use_api.ts', r'return attach\(', 'attach', 'web/api.ts::attach')]}[REPO]
if PART == 6:
    CASES = []
NAMED = [543, 546, 698, 702, 753, 756, 799, 802] if REPO == 'requests' else []
KNOWN = 'HTTPAdapter' if REPO == 'requests' else 'load'
PLACES = ('main checkout', 'worktree')


def caller(module, call):
    """two functions with only the call through the module, and two that also call a method of the same name on an object, as requests.get next to session.get"""
    name = call.split('.')[-1]
    other = lambda n: f'    value.{name}("{n}")\n' if n in ('third', 'fourth') else ''
    return f'import {module}\n\n\n' + '\n\n'.join(f'def {n}_{module}(value):\n{other(n)}    return {call}("{n}")\n' for n in ('first', 'second', 'third', 'fourth'))


def bare(module, name):
    text = caller(module, name).split('\n\n\n', 1)[1]
    return f'from {module} import {name}\n\n\n' + text


TS = "import { attach } from './api';\n\n" + '\n'.join(
    f'export function {n}Attach(value: any) {{\n' + (f'  value.attach("{n}");\n' if n in ('third', 'fourth') else '') + f'  return attach("{n}");\n}}\n' for n in ('first', 'second', 'third', 'fourth'))


Added = collections.namedtuple('Added', 'title path text head call name')   # a call without its import; head is the import that a later save adds
IMPORTS = [
    Added('Python, from picked import pick', 'use_from_{n}.py', 'def use_from(url):\n    return pick(url)\n', 'from picked import pick\n\n\n', 'pick(url)', 'pick'),
    Added('Python, import tools for tools.grab', 'use_module_{n}.py', 'def use_module(url):\n    return tools.grab(url)\n', 'import tools\n\n\n', 'tools.grab(url)', 'grab'),
    Added('TypeScript, a named import', 'web/use_{n}.ts', 'export function useIt(url: string) {\n  return fetchIt(url);\n}\n', "import { fetchIt } from './fetching';\n\n", 'fetchIt(url)', 'fetchIt'),
    Added('C#, a using for an extension method', 'cs/Use{n}.cs', 'using W;\n@@\nnamespace App {\n    public class Use{n} {\n        public void Run() {\n            Crate s = new Crate();\n            s.Shout();\n        }\n    }\n}\n', 'using Ext;\n', 's.Shout()', 'Shout'),
    Added('Java, a static import', 'java/app/Use{n}.java', 'package app;\n@@\npublic class Use{n} {\n    static String run(String s) {\n        return loud(s);\n    }\n}\n', 'import static ext.Words.loud;\n', 'loud(s)', 'loud')]
ALONE, JOINED, NEW = [f'q{i}' for i in range(101, 104)], [f'q{i}' for i in range(201, 209)], [f'q{i}' for i in range(301, 305)]
GAPS = dict(zip(JOINED + NEW, (20, 45, 70, 95, 120, 145, 170, 195, 40, 90, 140, 190)))


def text_of(a, n, imported, called=True, note=''):
    t = a.text.replace('{n}', n)
    if not called:
        t = t.replace(a.call, a.call[a.call.index('(') + 1:-1] or 's')
    t = t.replace('@@\n', a.head if imported else '') if '@@' in t else (a.head if imported else '') + t
    return t + (f'\n{"#" if a.path.endswith(".py") else "//"} {note}\n' if note else '')


def with_imports(root):
    files = {'picked.py': 'def pick(url):\n    return url\n', 'other.py': 'def pick(url):\n    return url\n\n\ndef grab(url):\n    return url\n',
             'tools/__init__.py': 'from .api import grab\n', 'tools/api.py': 'def grab(url):\n    return url\n',
             'web/fetching.ts': 'export function fetchIt(url: string) { return url; }\n', 'web/other.ts': 'export function fetchIt(url: string) { return url + "b"; }\n',
             'cs/W.cs': 'namespace W {\n    public class Crate {}\n}\n', 'cs/Ext.cs': 'using W;\nnamespace Ext {\n    public static class E1 {\n        public static void Shout(this Crate c) {}\n    }\n}\n',
             'cs/Other.cs': 'using W;\nnamespace Other {\n    public static class E2 {\n        public static void Shout(this Crate c) {}\n    }\n}\n',
             'java/ext/Words.java': 'package ext;\n\npublic class Words {\n    public static String loud(String s) { return s; }\n}\n',
             'java/other/Words.java': 'package other;\n\npublic class Words {\n    public static String loud(String s) { return s; }\n}\n'}
    for a in IMPORTS:
        for n in ALONE + JOINED + NEW:
            files[a.path.replace('{n}', n)] = text_of(a, n, False, n not in NEW)
    for path, text in files.items():
        (root / path).parent.mkdir(parents=True, exist_ok=True)
        (root / path).write_text(text)


def small(root):
    for path, text in {'picked.py': 'def choose(name):\n    return name\n', 'use_picked.py': bare('picked', 'choose'),
                       'src/bundle/__init__.py': 'from .api import gather\n', 'src/bundle/api.py': 'def gather(name):\n    return name\n', 'tests/use_bundle.py': bare('bundle', 'gather'),
                       'web/api.ts': 'export function attach(name: string) { return name; }\n', 'web/use_api.ts': TS, 'web/package.json': '{"name": "web", "version": "1.0.0"}\n',
                       'helpers.py': 'def load(name):\n    return name\n', 'src/nested.py': 'def fetch(name):\n    return name\n',
                       'src/pack/__init__.py': 'from .api import take\n', 'src/pack/api.py': 'def take(name):\n    return name\n',
                       'use_helpers.py': caller('helpers', 'helpers.load'), 'tests/use_nested.py': caller('nested', 'nested.fetch'),
                       'tests/use_pack.py': caller('pack', 'pack.take'), 'use_os.py': caller('os', 'os.environ.get')}.items():
        (root / path).parent.mkdir(parents=True, exist_ok=True)
        (root / path).write_text(text)


def mark(c):
    return '//' if c.file.endswith('.ts') else '#'


def first_json(text):
    try:
        return json.JSONDecoder().raw_decode(text.lstrip())[0]
    except ValueError:
        return {}


def last_name(to):
    return re.split(r'::|\.|/', to)[-1]


class Side:
    """one version with its own home folder, its own copy of the project and a linked worktree"""

    def __init__(self, version):
        self.v = version
        self.b = b = Box(version, [REPO])
        b.install(version)
        self.main, self.tree = b.path(REPO), b.repos / f'{REPO}-tree'
        b.git(self.main, 'worktree', 'add', '-q', '-b', 'tree', str(self.tree))
        self.places = dict(zip(PLACES, (self.main, self.tree)))
        self.d = d = Daemon(b, version)
        if d.r.rc:
            raise Fail(short(d.r))
        say(f'{version}: track:', short(b.sh(f'gortex track {self.main}', timeout=900), 160))
        self.ready('the first index')
        n = one(b.store, 'SELECT (SELECT count(*) FROM nodes WHERE view_gen = 0), (SELECT count(*) FROM edges WHERE view_gen = 0)')[0]
        print(f'PROJECT {version}: {n[0]} symbols, {n[1]} links in the main copy', flush=True)
        self.base = {}   # case: {line: (caller, target)} of the new index
        for c in CASES:
            text = (self.main / c.file).read_text().split('\n')
            lines = [i for i, l in enumerate(text, 1) if re.search(c.call, l)]
            rows = {l: (f, t) for g, l, f, t in self.raw(c, lines) if g == 0}
            goal = f'{REPO}/{c.target}' if c.target else Counter(t for f, t in rows.values()).most_common(1)[0][0] if rows else '(none)'
            self.base[c] = {l: r for l, r in rows.items() if r[1] == goal}
            print(f'NEW INDEX {version}, {c.title}: {len(lines)} lines with the call, {len(self.base[c])} lead to {goal}: {sorted(self.base[c])}; the others: {dict(Counter(t for f, t in rows.values() if t != goal))}, without a link of that name {len(lines) - len(rows)}', flush=True)
            if not self.base[c]:
                print(f'NOTE {version}, {c.title}: no call is right in the new index', flush=True)
            if NAMED and not set(NAMED) <= set(self.base[c]):
                print(f'NOTE {version}: of the 8 lines in the report these are not right in the new index: {sorted(set(NAMED) - set(self.base[c]))}', flush=True)

    def ready(self, what):
        """the daemon has finished, the worktree has a view, and both places have a session"""
        d = self.d
        say(f'{self.v}: {what}:', json.dumps(d.settle(f'{self.v}, {what}', limit=600, hold=6)))
        d.trees = [(self.tree, self.main, KNOWN)]
        say(f'{self.v}: worktree:', json.dumps(d.settle(f'{self.v}, worktree', limit=400, hold=6)))
        self.sessions = {p: Mcp(self.b, 'claude-code', w, GORTEX_TOOLS='full').prove(KNOWN, 'search_symbols', {'query': KNOWN, 'limit': 5}) for p, w in self.places.items()}

    def raw(self, c, lines):
        """[(generation, line, caller, target)] of these calls, straight from the store"""
        marks = ','.join('?' * len(lines))
        rows = one(self.b.store, f"SELECT view_gen, line, from_id, to_id FROM edges WHERE file_path = ? AND kind = 'calls' AND line IN ({marks})", f'{REPO}/{c.file}', *lines)
        return [r for r in rows if last_name(r[3]) == c.name or r[3].startswith('external-call::')]

    def rest(self, limit=90):
        time.sleep(3)
        t0, okay, used, wall, why = time.time(), None, self.d.cpu(), time.time(), {}
        while time.time() - t0 < limit:
            time.sleep(.7)
            why, now, t = self.d.why_not(), self.d.cpu(), time.time()
            busy = (now - used) / (t - wall)
            used, wall = now, t
            if any(why.values()) or busy > .35:
                okay = None
            else:
                okay = okay or t
                if t - okay >= 5:
                    return
        print(f'NOT AT REST {self.v} after {limit} s:', json.dumps(why)[:500], flush=True)

    def look(self, place, c, step):
        """how many of the calls that were right in the new index are right now: by find_usages of the target, and by the calls of each caller"""
        base, own = self.base[c], f'{REPO}/{c.file}'
        s, said = self.sessions[place], ''
        listed = None
        if c.target:
            bad, text = s.tool('find_usages', {'id': f'{REPO}/{c.target}', 'limit': 1000, 'format': 'json'})
            j = first_json(text)
            listed = sorted({e.get('line') for e in j.get('edges') or [] if str(e.get('from', '')).startswith(own + '::') and e.get('line') in base})
            if bad or not listed:
                said = '; find_usages said: ' + text[:330]
        to = {}
        for f in sorted({f for f, _ in base.values()}):
            j = first_json(s.tool('get_call_chain', {'id': f, 'depth': 1, 'limit': 200, 'format': 'json'})[1])
            for e in j.get('edges') or []:
                t = str(e.get('to', ''))
                if e.get('from') == f and e.get('line') in base and (last_name(t) == c.name or t.startswith('external-call::')):
                    to[e['line']] = t
        rows, last = collections.defaultdict(Counter), {}
        for g, l, f, t in sorted(self.raw(c, sorted(base))):
            rows[g][t] += 1
            if g == 0 or place != PLACES[0]:
                last[l] = t
        if not c.target:   # the callers' answer leaves out the standard library, so this case is read from the store
            to = last
        right = sorted(l for l in base if to.get(l) == base[l][1])
        got = (len(listed) if listed is not None else None, len(right))
        print(f'LOOK {self.v}, {place}, {c.title}, {step}: of {len(base)} calls find_usages names {got[0]}, the callers lead there {got[1]}; '
              f'the others lead to {dict(Counter(to.get(l, "(not listed)") for l in base if l not in right))}, lines {[l for l in sorted(base) if l not in right]}; '
              f'in the store by generation: { {g: dict(n) for g, n in sorted(rows.items())[-4:]} }{said}', flush=True)
        return got

    def write(self, place, change):
        """the same change in every calling file, then rest"""
        for c in CASES:
            p = self.places[place] / c.file
            p.write_text(change(p.read_text(), c))

    def found(self, place, name):
        return f'::{name}"' in self.sessions[place].tool('search_symbols', {'query': name, 'limit': 20, 'format': 'json'})[1]

    def until(self, place, n, there):
        """the class with this number is known, or no longer"""
        t = time.time()
        while any(self.found(place, f'Extra{n}{c.name.title()}{i}') != there for i, c in enumerate(CASES)):
            if time.time() - t > 90:
                print(f'RESULT note {self.v}, {place}: class {n} is {"not known" if there else "still known"} 90 s after the save, in {[c.title for i, c in enumerate(CASES) if self.found(place, f"Extra{n}{c.name.title()}{i}") != there]}', flush=True)
                return
            time.sleep(.5)

    def add(self, place, n):
        n = 'AB'[PLACES.index(place)] + str(n)   # every class has a name of its own, also between the two places
        self.write(place, lambda text, c: text + (f'\n\nclass Extra{n}{c.name.title()}{CASES.index(c)} {{\n  {c.name}(key: string) {{ return key; }}\n}}\n' if c.file.endswith('.ts') else
                                               f'\n\nclass Extra{n}{c.name.title()}{CASES.index(c)}:\n    def {c.name}(self, key):\n        return key\n'))
        self.until(place, n, True)
        self.rest()

    def remove(self, place, n):
        n = 'AB'[PLACES.index(place)] + str(n)
        self.write(place, lambda text, c: text[:text.index(f'\n\nclass Extra{n}')])
        self.until(place, n, False)
        self.rest()

    def note(self, place, n):
        self.write(place, lambda text, c: text.rstrip('\n') + f'\n{mark(c)} note {n}\n')
        self.rest()

    def all(self, place, step, out):
        for c in CASES:
            out[place, c].append((step, self.look(place, c, step)))

    def linked(self, store):
        """the calls of the calling files that lead somewhere, in the main copy"""
        out = set()
        for file in [c.file for c in CASES] or [a.path.replace('{n}', n) for a in IMPORTS for n in ALONE + JOINED + NEW]:
            for f, t, l in one(store, "SELECT from_id, to_id, line FROM edges WHERE view_gen = 0 AND kind = 'calls' AND file_path = ?", f'{REPO}/{file}'):
                if 'unresolved::' not in t:
                    out.add((f, t, l))
        return out

    def keep(self):
        """the links after the class was added, and the files as they are now"""
        self.after = self.linked(self.b.store)
        subprocess.run(['cp', '-a', str(self.main), str(W / f'files-{self.v}')], check=True)
        shutil.rmtree(W / f'files-{self.v}/.git/worktrees', ignore_errors=True)

    def fresh(self):
        """a new index of these files"""
        b = Box(self.v + '-new', [])
        b.install(self.v)
        subprocess.run(['mv', str(W / f'files-{self.v}'), str(b.path(REPO))], check=True)
        d = Daemon(b, self.v + ' new index')
        if d.r.rc:
            raise Fail(short(d.r))
        b.sh(f'gortex track {b.path(REPO)}', timeout=900)
        d.settle(f'{self.v}, a new index of the changed files', limit=600, hold=6)
        self.right = self.linked(b.store)
        d.stop()

    def measure(self):
        out = collections.defaultdict(list)
        for place in PLACES:
            self.all(place, 'new index', out)
            self.note(place, 1)
            self.all(place, 'saved with a comment', out)
            self.add(place, 1)
            self.all(place, 'class with the method added', out)
            time.sleep(20)
            self.all(place, '20 s later', out)
            self.write(place, lambda text, c: text + mark(c) + ' note 2\n')
            self.rest()
            self.all(place, 'saved again with a comment', out)
            if place == PLACES[0]:
                self.keep()
            self.remove(place, 1)
            self.all(place, 'class removed', out)
            self.add(place, 2)
            self.all(place, 'class added once more', out)
            self.b.git(self.places[place], 'add', '-A')
            self.b.git(self.places[place], 'commit', '-q', '-m', 'all')
            self.rest()
            self.all(place, 'after a commit', out)
        for place in PLACES:
            self.add(place, 3)
            self.all(place, 'third class added', out)
        for s in self.sessions.values():
            s.close()
        self.d.stop()
        self.d = Daemon(self.b, self.v + ' again')
        self.ready('a new start')
        for place in PLACES:
            self.all(place, 'after a new start', out)
        for place in PLACES:
            self.add(place, 4)
            self.all(place, 'fourth class added', out)
        for place in PLACES:
            r = self.b.call('index_repository', {'path': str(self.places[place])}, self.places[place], 900)
            say(f'{self.v}: index_repository in {place}:', short(r, 200))
            self.rest(240)
            self.all(place, 'after index_repository', out)
        for s in self.sessions.values():
            s.close()
        self.d.stop()
        self.fresh()
        return out


    def right(self):
        """how many calls of each case are right in the main copy, straight from the store"""
        return {c: sum(t == self.base[c][l][1] for g, l, f, t in self.raw(c, sorted(self.base[c])) if g == 0) for c in CASES}

    def double(self, times=10):
        """two quick saves of every calling file in the main checkout: first a line of its own, then the class; right after rest?"""
        place, gaps, out = PLACES[0], (20, 40, 60, 80, 100, 120, 140, 160, 180, 195), []
        self.note(place, 0)
        for n in range(times):
            first = {c: (self.places[place] / c.file).read_text() + f'\n{mark(c)} quick {n}\n' for c in CASES}
            for c, text in first.items():
                (self.places[place] / c.file).write_text(text)
            time.sleep(gaps[n % len(gaps)] / 1000)
            self.add(place, 100 + n)
            got = self.right()
            wrong = {c.title: f'{got[c]} of {len(self.base[c])}' for c in CASES if got[c] < len(self.base[c])}
            print(f'DOUBLE {self.v}, {gaps[n % len(gaps)]} ms apart, round {n + 1}: right {sum(got.values())} of {sum(map(len, self.base.values()))} {wrong or ""}', flush=True)
            out.append((sum(got.values()), wrong))
            self.remove(place, 100 + n)
            self.write(place, lambda text, c: text + f'\n{mark(c)} away {n}\n')
            self.rest()
            left = self.right()
            if sum(left.values()) < sum(map(len, self.base.values())):   # without a right start the next round says nothing
                print(f'DOUBLE {self.v}, round {n + 1}: still wrong after the class was removed, indexing again: { {c.title: k for c, k in left.items() if k < len(self.base[c])} }', flush=True)
                self.again(place)
        self.finish()
        return out

    def again(self, place):
        """the calling files are removed and written again, so that every call is looked up as in a new file"""
        texts = {c: (self.places[place] / c.file).read_text() for c in CASES}
        for c in CASES:
            (self.places[place] / c.file).unlink()
        self.rest()
        for c, text in texts.items():
            (self.places[place] / c.file).write_text(text)
        self.rest()

    def import_rows(self):
        """every row of only_imports.py that names a module or something outside the project"""
        f = f'{REPO}/only_imports.py'
        rows = one(self.b.store, "SELECT from_id, kind, to_id, line, origin FROM edges WHERE view_gen = 0 AND (file_path = ? OR from_id = ? OR substr(from_id, 1, ?) = ?)", f, f, len(f) + 2, f + '::')
        return sorted({tuple(map(str, r)) for r in rows if r[1] in ('imports', 'depends_on_module') or re.match(r'external|module::|unresolved::|stdlib::', r[2])})

    def imported(self):
        """do the import rows of a Python file stay the same if only a comment is saved?"""
        states = {'new index': self.import_rows()}
        for n in (1, 2):
            path = self.places[PLACES[0]] / 'only_imports.py'
            path.write_text(path.read_text() + f'\n# comment {n}\n')
            self.rest()
            states[f'after comment {n}'] = self.import_rows()
        for state, rows in states.items():
            for r in rows:
                print(f'IMPORT {self.v}, {state}: {" | ".join(r)}', flush=True)
        for kind in ('imports', 'depends_on_module'):
            was, now = ({r[:3] for r in states[k] if r[1] == kind} for k in ('new index', 'after comment 2'))
            print(f'RESULT imports of a saved Python file, {kind}: {self.v}: {len(was)} rows in the new index, {len(now)} after two comments; gone {sorted(was - now)}; new {sorted(now - was)}', flush=True)

    def finish(self):
        for s in self.sessions.values():
            s.close()
        self.d.stop()

    def leads(self, place, a, n):
        """where the one call of this file leads, as an agent sees it"""
        f = self.ids[a].replace(ALONE[0], n)
        bad, text = self.sessions[place].tool('get_call_chain', {'id': f, 'depth': 1, 'limit': 50, 'format': 'json'})
        to = sorted({str(e.get('to', '')) for e in first_json(text).get('edges') or [] if e.get('from') == f and (last_name(str(e.get('to', ''))) == a.name or str(e.get('to', '')).startswith('external-call::'))})
        return ' + '.join(to) or ('(refused) ' + text[:120] if bad else '(not listed)')

    def imports(self):
        """{(place, kind, case): [(copy, where the call leads after rest, 20 s after the last round, after one more save)]}"""
        rows = lambda a, n: one(self.b.store, "SELECT from_id, to_id FROM edges WHERE view_gen = 0 AND kind = 'calls' AND file_path = ?", f'{REPO}/' + a.path.replace('{n}', n))
        self.ids = {a: one(self.b.store, "SELECT id FROM nodes WHERE view_gen = 0 AND kind IN ('function', 'method') AND file_path = ?", f'{REPO}/' + a.path.replace('{n}', ALONE[0]))[0][0] for a in IMPORTS}
        for a in IMPORTS:
            print(f'BEFORE {self.v}, {a.title}: without the import the call leads to {dict(Counter(t.replace(n, "") for n in ALONE + JOINED for f, t in rows(a, n) if last_name(t) == a.name)) or 'nothing'}', flush=True)
        seen = collections.defaultdict(list)
        for place in PLACES:
            root = self.places[place]
            save = lambda n, *how, **more: [(root / a.path.replace('{n}', n)).write_text(text_of(a, n, *how, **more)) for a in IMPORTS]
            for kind, copies in (('one save adds the import', ALONE), ('two quick saves, a note and the import', JOINED), ('two quick saves, the call and the import', NEW)):
                for n in copies:
                    if copies is not ALONE:
                        save(n, False, note='first' if copies is JOINED else '')
                        time.sleep(GAPS[n] / 1000)
                    save(n, True, note='first' if copies is JOINED else '')
                    self.rest()
                    for a in IMPORTS:
                        seen[place, kind, a].append([n, self.leads(place, a, n)])
            time.sleep(20)
            for (p, kind, a), got in seen.items():
                if p == place:
                    for row in got:
                        row.append(self.leads(place, a, row[0]))
            for n in ALONE + JOINED + NEW:
                save(n, True, note='once more')
            self.rest()
            for (p, kind, a), got in seen.items():
                if p == place:
                    for row in got:
                        row.append(self.leads(place, a, row[0]))
        self.keep()
        self.finish()
        self.fresh()
        return seen


def judge(v, s, seen):
    goal = {(a, n): next((t for f, t, l in s.right if f == s.ids[a].replace(ALONE[0], n) and last_name(t) == a.name), None) for a in IMPORTS for n in ALONE + JOINED + NEW}
    for (place, kind, a), got in seen.items():
        there = [r for r in got if goal[a, r[0]]]
        right = [sum(r[i] == goal[a, r[0]] for r in there) for i in (1, 2, 3)]
        lost = Counter(r[1].replace(r[0], '') for r in there if r[1] != goal[a, r[0]])
        print(f'RESULT {place}, {kind}, {a.title}: {v}: a new index links {len(there)} of {len(got)}; of these right after the save {right[0]}, 20 s later {right[1]}, after one more save {right[2]}; '
              f'the others lead to {dict(lost)}, gaps {[GAPS.get(r[0]) for r in there if r[1] != goal[a, r[0]]]}', flush=True)


def main():
    if REPO == 'small':
        small(SRC / REPO)
        if PART == 5:
            (SRC / REPO / 'only_imports.py').write_text('import os\nimport requests\nfrom requests import get\n\n\ndef use_all(url):\n    os.getcwd()\n    requests.post(url)\n    return get(url)\n')
        if PART == 6:
            with_imports(SRC / REPO)
        for c in (['init', '-q', '-b', 'main'], ['add', '-A'], ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', 'commit', '-q', '-m', 'first']):
            subprocess.run(['git', *c], cwd=SRC / REPO, check=True)
    NAMES.add(REPO)
    got, bases, sides = {}, {}, {}
    for v in VERSIONS:
        try:
            s = Side(v)
            bases[v] = {c: len(s.base[c]) for c in CASES}
            if PART == 5:
                s.imported()
                total, rounds = sum(map(len, s.base.values())), s.double()
                print(f'RESULT two quick saves, main checkout: {v}: every call right in {sum(n == total for n, _ in rounds)} of {len(rounds)} rounds; lost calls by case: {dict(Counter(t for _, w in rounds for t in w))}', flush=True)
                continue
            if PART == 6:
                judge(v, s, s.imports())
                continue
            got[v] = s.measure()
            sides[v] = s
        except Exception as e:
            traceback.print_exc()
            red(f'{v}: {str(e)[:300]}')
        quit_all()
    for place in PLACES:
        for c in CASES:
            for v in VERSIONS:
                if v in got:
                    print(f'RESULT {place}, {c.title}: {v}, right of {bases[v][c]} (find_usages / callers): ' + '; '.join(f'{k} {"-" if a is None else a}/{n}' for k, (a, n) in got[v][place, c]), flush=True)
    ex = lambda x: ' | '.join(f'{f} -> {t} :{l}' for f, t, l in sorted(x)[:3])
    for v, s in sides.items():
        print(f'RESULT all calls of the calling files, main checkout, class added and saved again: {v}: a new index has {len(s.right)}, missing {len(s.right - s.after)}, others {len(s.after - s.right)}; missing: {ex(s.right - s.after)}; others: {ex(s.after - s.right)}', flush=True)
    if {'release', 'repaired'} <= sides.keys():
        a, b = sides['release'], sides['repaired']
        lost, more = (a.after & a.right) - b.after, (b.after - b.right) - a.after
        print(f'RESULT {"BAD" if lost or more else "ok  "} repaired against release: right links lost {len(lost)}, wrong links added {len(more)}; {ex(lost)}; {ex(more)}', flush=True)
        if lost or more:
            red('the repair is worse than the release in one of these links')
    if BAD:
        print('RESULT BAD', '; '.join(BAD)[:900])
        sys.exit(1)
    print('RESULT ok   measured')


if __name__ == '__main__':
    try:
        main()
    finally:
        quit_all()
END_OF_MANY
cd $U/t && python3 many.py 2>&1
