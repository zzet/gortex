#!/bin/bash
# find_usages and get_callers for every symbol of fifteen projects, asked of
# v0.64.14 and of the new version: each place that only v0.64.14 lists, with the
# reason, and random samples with the source around the call.
# Rule, fixed on 24 December 2026, 13:11 CET, before the data. A project passes if
#   1. no place that v0.64.14 lists is left out by the new version although its
#      index has the link, neither because the link is marked as a name match nor
#      for another reason (0 of both; it was 0 in all fifteen projects on the 24th).
# A project doesn't count, and its part has to be repeated, if not every symbol was
# asked, or more than 0.1 % of the questions got no answer, or more than 1 % of the
# answers were still cut after asking again with a higher limit (until 26 December: one
# cut answer was enough). A question with a cut answer isn't compared.
# Only a hint, no part of the rule: LOOK if more places are missing for a reason
# that lies in the index itself than on the 24th plus 3 %, at least plus 10.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
BASE=$(git rev-parse HEAD^)
# The changes that this check is about. Without them its result says nothing about the version.
git grep -q -F 'if count == 1 && e.Kind == graph.EdgeCalls' "$BASE" -- internal/resolver/resolver.go || { echo "RESULT BAD callers of repeated names are not kept visible in $BASE"; exit 1; }
git grep -q -F 'rustBare && sameFileCount == 0' "$BASE" -- internal/resolver/resolver.go || { echo "RESULT BAD callers of a Rust function that its file has twice are not kept in $BASE"; exit 1; }
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || exit 1
export UPW=$U UP_GOBIN UP_END=$(($(date +%s) + 80 * 60)); UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin/new $U/bin/v0.64.14 $U/src $U/dl
echo "new: $BASE"
export LANGS=
project() {  # <language> <repository> <commit>
  local d=$U/src/$1
  git init -q "$d" && git -C "$d" fetch -q --depth 1 "https://github.com/$2" "$3" && git -C "$d" checkout -q -B main FETCH_HEAD && [ "$(git -C "$d" rev-parse HEAD)" = "$3" ] || exit 1
  LANGS="$LANGS $1"; echo "$1: $2 at $3, $(git -C "$d" ls-files | wc -l) files"
}
PART=3
case $PART in
  1) project c redis/redis 048c952b2e2625af56ed152431a18556804a322d; project cpp fmtlib/fmt 208219daff58f2a7438f6931cc2ddc358acf33ef; project dart felangel/bloc 57a02264a155b6146deffbce7c0f19a4d8b2bbb5 ;;
  2) project bitcoin bitcoin/bitcoin f53ba7ee780a5d49b8bdaf0339c8a8c40fd2f55b ;;
  3) project python sqlalchemy/sqlalchemy ee6b3f96209770b7f491e0d87604255829d666c9; project kotlin Kotlin/kotlinx.coroutines c4b492a719ab8e944c183cb7f00d8ba494fc2715; project php composer/composer d188823570c1b64623d06a411133076d1ddf38d1 ;;
  4) project typescript vuejs/core cb2be66e95121a26a3ed27eda0810cd397b95ac5; project java apache/commons-lang 9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2; project ruby rubocop/rubocop cf640b13c8f29faf22ae0ee6f01abac38805f0f5 ;;
  5) project javascript eslint/eslint a317552d1ecd184c5ec85c3feccf66235ac58cc9; project csharp JamesNK/Newtonsoft.Json 52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa ;;
  6) project rust tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9; project scala typelevel/cats f5b36d257b2e863b144a755ac11332ba394bc1d2; project swift apple/swift-nio cb3283c667031003bd44254e15b725467ae444ac ;;
esac
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || exit 1; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || exit 1
tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl && cp "$(find $U/dl -type f -name gortex | head -1)" $U/bin/v0.64.14/gortex || exit 1
go build -ldflags "-s -w -X main.version=0.64.15" -o $U/bin/new/gortex ./cmd/gortex/ || exit 1
go clean -cache
for v in v0.64.14 new; do echo "$v: $(HOME=$U/t $U/bin/$v/gortex version | head -1)"; done
echo "ready to start after $((SECONDS / 60)) minutes"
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
             'GOMODCACHE': str(W / 'gomod'), 'GOCACHE': str(W / 'gocache'), 'GOPATH': str(W / 'gopath'), 'GOTOOLCHAIN': 'local'}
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
    """Opens a store. A newer layout keeps the texts of the links in two other tables: then a view of this connection has the old columns."""
    c = sqlite3.connect(f'{P(path).resolve().as_uri()}?mode=ro', uri=True, timeout=20)
    if 'from_key' in {r[1] for r in c.execute('PRAGMA main.table_info(edges)')}:
        c.execute("""CREATE TEMP VIEW edges AS SELECT e.id, e.view_gen, f.text AS from_id, t.text AS to_id, e.kind, coalesce(p.text, '') AS file_path, e.line, e.confidence, e.origin, e.semantic_source
            FROM main.edges e LEFT JOIN main.symbol_ids f ON f.key = e.from_key LEFT JOIN main.symbol_ids t ON t.key = e.to_key LEFT JOIN main.edge_paths p ON p.key = e.file_key""")
    return orders(c)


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
cat > $U/t/same.py <<'END_OF_SAME'
import random, traceback
from lib import *

SEED = 20261224
LANGS = os.environ['LANGS'].split()
VERSIONS = ('v0.64.14', 'new')
TOOLS = ('find_usages', 'get_callers')
USES = set('calls references instantiates returns typed_as implements extends composes imports re_exports reads writes provides consumes reads_config writes_config uses_env configures mounts exposes depends_on'.split())
NOT_ASKED = {'file', 'package', 'import', 'module', 'repo', 'external', 'external_module'}
STRENGTH = {'speculative': 1, 'text_matched': 2, 'unmarked': 3, 'ast_inferred': 4, 'ast_resolved': 5, 'lsp_dispatch': 6, 'lsp_resolved': 7}
Node = collections.namedtuple('Node', 'id name kind file line')
Way = collections.namedtuple('Way', 'kind origin sure')
cut = lambda i: i.split('/', 1)[-1]
strong = lambda ways: max(ways, key=lambda w: STRENGTH.get(w.origin, 0))
LINES = {}
# how many places only v0.64.14 listed on 24 December (b8be1b020); for Rust plus the 448 wrong links that 86ddff949 took away on purpose
BEFORE = dict(c=0, cpp=0, dart=0, bitcoin=3, python=18, kotlin=0, php=0, typescript=0, java=0, ruby=0, javascript=257, csharp=61, rust=591 + 448, scala=0, swift=0)
VERDICT = {}


def source(f, line, before=0, after=0):
    if f not in LINES:
        try:
            LINES[f] = (SRC / f).read_text(errors='replace').splitlines()
        except OSError:
            LINES[f] = []
    t = LINES[f]
    return [(i, t[i - 1].rstrip()[:140]) for i in range(max(1, line - before), min(len(t), line + after) + 1)]


one = lambda f, line: (source(f, line) or [(0, '')])[0][1].strip()


class Store:
    def __init__(self, path):
        c = ro(path)
        try:
            self.nodes = {r[0]: Node(*r) for r in c.execute('SELECT id, name, kind, file_path, start_line FROM nodes WHERE view_gen = 0')}
            self.into, self.at = collections.defaultdict(lambda: collections.defaultdict(list)), collections.defaultdict(list)
            for t, kind, file, line, origin, sure in c.execute('SELECT to_id, kind, file_path, line, origin, confidence FROM edges WHERE view_gen = 0'):
                if kind in USES:
                    w = Way(kind, origin or 'unmarked', round(sure or 0, 2))
                    self.at[file, line].append((t, w))
                    if t in self.nodes:
                        self.into[t][file, line].append(w)
        finally:
            c.close()
        if not self.into or None in self.into or any(f is None for f, _ in self.at):
            raise Fail(f'the links of {path} could not be read')
        self.named = collections.defaultdict(list)
        for n in self.nodes.values():
            self.named[n.file, n.name].append(n)

    def match(self, n):
        """the same symbol in this store, also if its ID or its first line is a different one"""
        m = self.nodes.get(n.id)
        if m and m.file == n.file:
            return m
        return min(self.named.get((n.file, n.name), ()), key=lambda x: (abs(x.line - n.line), x.kind != n.kind), default=None)


def places(text):
    """the places that an answer lists, how many it leaves out, and whether it was cut"""
    o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
    if 'error_code' in o:
        raise ValueError
    rows = o.get('edges') or []
    return ({(e.get('file_path') or (e.get('from') or e.get('from_id') or '').split('::')[0], int(e.get('line') or 0)) for e in rows},
            int(o.get('heuristic_suppressed') or o.get('text_matched_suppressed') or 0), bool(o.get('truncated')))


def ask_all(box, lang, jobs, until):
    """asks over four connections at once; {(tool, id): what places() gives, or the text that was no answer}"""
    out, todo, lock = {}, iter(jobs), threading.Lock()

    def work():
        m = Mcp(box, 'check', box.path(lang), GORTEX_TOOLS='full')
        try:
            while time.time() < until:
                with lock:
                    j = next(todo, None)
                if j is None:
                    return
                tool, i = j
                for limit in (5000, 200000) if tool == 'get_callers' else (0,):   # a cut answer is asked once more with a higher limit
                    bad, text = m.tool(tool, {'id': i, 'max_bytes': 0, 'format': 'json', **({'depth': 1} if tool == 'get_callers' else {}), 'limit': limit})
                    try:
                        if bad:
                            raise ValueError
                        out[j] = places(text)
                    except ValueError:
                        out[j] = text[:200]
                    if not isinstance(out[j], tuple) or not out[j][2]:
                        break
        finally:
            m.close()
    threads = [threading.Thread(target=work) for _ in range(4)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return out


def on_the_command_line(box, lang, tool, i):
    r = box.call(tool, {'id': i, 'max_bytes': 0, **({'depth': 1, 'limit': 5000} if tool == 'get_callers' else {'limit': 0})}, box.path(lang))
    try:
        return places(r.out)
    except ValueError:
        return short(r, 200)


def reason(old, new, a, b, p):
    """why the new version doesn't list place p for the symbol a of the old store, b in the new one"""
    was = strong(old.into[a.id][p]).origin if p in old.into[a.id] else 'not in its store'
    if b is None:
        return 'the symbol is not in the new store', was, ''
    if p in new.into[b.id]:
        w = strong(new.into[b.id][p])
        if w.origin in ('text_matched', 'speculative') or w.origin == 'unmarked' and w.sure:
            if was == w.origin != 'unmarked':   # v0.64.14 never left out a link without a mark
                return 'left out beside a stronger link, weak in both versions', was, w.origin
            return 'LEFT OUT BECAUSE OF ITS MARK', was, f'{w.origin} {w.sure}'
        return 'LEFT OUT FOR ANOTHER REASON', was, f'{w.origin} {w.sure}'
    here = new.at.get(p, ())
    same = [(t, w) for t, w in here if t in new.nodes and new.nodes[t].name == a.name]
    if same:
        return 'other target now', was, max((w.origin for _, w in same), key=lambda o: STRENGTH.get(o, 0))
    if any(re.split(r'::|\.|/', t)[-1] == a.name for t, _ in here if t not in new.nodes):
        return 'left open now', was, ''
    return 'no link there now', was, ''


def compare(box, stores, lang, until):
    old, new = (stores[v] for v in VERSIONS)
    rnd, t0 = random.Random(SEED), time.time()
    symbols = sorted(i for i in old.into if i.startswith(lang + '/') and old.nodes[i].kind not in NOT_ASKED)
    pair = {i: new.match(old.nodes[i]) for i in symbols}
    code = lambda i: old.nodes[i].kind in ('function', 'method')

    def differs(i):
        b = pair[i]
        return b is None or any(p not in new.into[b.id] for p in old.into[i]) or any(w.origin in ('text_matched', 'speculative') or w.origin == 'unmarked' and w.sure for ways in new.into[b.id].values() for w in ways)
    first, rest = [i for i in symbols if differs(i)], [i for i in symbols if not differs(i)]
    rnd.shuffle(rest)
    order = sorted(first, key=lambda i: not code(i)) + sorted(rest, key=lambda i: not code(i))
    wrong = []
    for i in rnd.sample(order, min(6, len(order))):
        for v, id_ in ((VERSIONS[0], i), (VERSIONS[1], pair[i] and pair[i].id)):
            if id_:
                x, y = ask_all(box[v], lang, [(TOOLS[0], id_)], time.time() + 120).get((TOOLS[0], id_)), on_the_command_line(box[v], lang, TOOLS[0], id_)
                if x != y:
                    wrong.append((v, id_, str(x)[:200], str(y)[:200]))
    if wrong:
        print(f'RESULT {lang}: the connection and the command line answer differently in {len(wrong)} cases, for example {wrong[0]}', flush=True)
    said, step = {v: {} for v in VERSIONS}, 400
    done = 0
    while done < len(order) and time.time() < until:   # in portions, so that both versions have answered the same questions when the time is over
        part = order[done:done + step]
        for v, name in ((VERSIONS[0], lambda i: i), (VERSIONS[1], lambda i: pair[i] and pair[i].id)):
            jobs = [(tool, name(i)) for i in part if name(i) for tool in (TOOLS if code(i) else TOOLS[:1])]
            said[v].update(ask_all(box[v], lang, jobs, until + 120))
        done += len(part)
    total, groups, mute, cut_off, listed, hidden = Counter(), collections.defaultdict(list), Counter(), Counter(), Counter(), Counter()
    for i in order[:done]:
        a, b, seen = old.nodes[i], pair[i], set()
        for tool in TOOLS if code(i) else TOOLS[:1]:
            x, y = said[VERSIONS[0]].get((tool, i)), said[VERSIONS[1]].get((tool, b.id)) if b else (set(), 0, False)
            if not isinstance(x, tuple) or not isinstance(y, tuple):
                mute[tool, str(y if isinstance(x, tuple) else x)[:120]] += 1
                continue
            if x[2] or y[2]:   # what a cut answer doesn't list says nothing
                cut_off[tool] += 1
                print(f'RESULT {lang}: the answer of {tool} for {a.id} is cut even with the highest limit: v0.64.14 {len(x[0])} places{", cut" if x[2] else ""}, new {len(y[0])}{", cut" if y[2] else ""}', flush=True)
                continue
            for v, z in zip(VERSIONS, (x, y)):
                listed[tool, v] += len(z[0])
                hidden[tool, v] += z[1]
            total[tool, 'missing'] += len(x[0] - y[0])
            total[tool, 'more'] += len(y[0] - x[0])
            for p in x[0] - y[0] - seen:
                groups[reason(old, new, a, b, p)].append((tool, a, b, p))
            seen |= x[0] - y[0]
    print(f'RESULT {lang}: {done} of {len(order)} symbols with links asked in {time.time() - t0:.0f} s, {len(first)} of them can differ by their links in the stores; without an answer {sum(mute.values())} {dict(mute.most_common(2))}, cut answers {dict(cut_off)}', flush=True)
    for tool in TOOLS:
        print(f'RESULT {lang}, {tool}: v0.64.14 lists {listed[tool, VERSIONS[0]]} places and leaves out {hidden[tool, VERSIONS[0]]} links, new lists {listed[tool, VERSIONS[1]]} and leaves out {hidden[tool, VERSIONS[1]]}; only in v0.64.14 {total[tool, "missing"]}, only in new {total[tool, "more"]}', flush=True)
    marked, other = (sum(len(g) for k, g in groups.items() if k[0] == s) for s in ('LEFT OUT BECAUSE OF ITS MARK', 'LEFT OUT FOR ANOTHER REASON'))
    asked = sum(len(TOOLS if code(i) else TOOLS[:1]) for i in order[:done])
    void = [w for w, yes in ((f'only {done} of {len(order)} symbols were asked', done < len(order)), (f'{sum(mute.values())} questions without an answer', sum(mute.values()) > asked / 1000),
                             (f'{sum(cut_off.values())} answers were cut', sum(cut_off.values()) > asked / 100), ('no symbols', not order)) if yes]
    missing, limit = total[TOOLS[0], 'missing'], BEFORE[lang] + max(10, BEFORE[lang] * .03)
    VERDICT[lang] = 'BAD' if void else 'FAIL' if marked or other else 'PASS'
    print(f'RESULT {VERDICT[lang]} {lang}: {marked} places left out because of the mark, {other} for another reason; {done} of {len(order)} symbols asked' + (f'; DOES NOT COUNT: {"; ".join(void)}' if void else ''), flush=True)
    if missing > limit:
        print(f'RESULT LOOK {lang}: find_usages of v0.64.14 lists {missing} places that the new version does not list, {BEFORE[lang]} on 24 December: see the reasons below', flush=True)
    print(f'RESULT {lang}, LEFT OUT BECAUSE OF THE MARK: {sum(len(g) for k, g in groups.items() if k[0] == "LEFT OUT BECAUSE OF ITS MARK")}; for another reason: {sum(len(g) for k, g in groups.items() if k[0] == "LEFT OUT FOR ANOTHER REASON")}', flush=True)
    for k in sorted(groups, key=lambda k: -len(groups[k])):
        g = groups[k]
        print(f'RESULT {lang}, only in v0.64.14: {" | ".join(x for x in k if x)}: {len(g)} places of {len({a.id for _, a, _, _ in g})} symbols; {dict(Counter(tool for tool, *_ in g))}; {dict(Counter(a.kind for _, a, _, _ in g).most_common(5))}; most often {Counter(a.name for _, a, _, _ in g).most_common(6)}', flush=True)
        if k[0].startswith('left out beside'):
            up = Counter()
            for b in {b.id: b for _, _, b, _ in g}.values():
                a = old.match(b)
                for p, ways in new.into[b.id].items():
                    w = strong(ways)
                    if STRENGTH.get(w.origin, 0) > 3:
                        up[(strong(old.into[a.id][p]).origin if a and p in old.into[a.id] else 'no link') + ' -> ' + w.origin] += 1
            print(f'RESULT {lang}, the stronger links of these symbols, v0.64.14 -> new: {dict(up.most_common(8))}', flush=True)
    for k in sorted(groups, key=lambda k: (not k[0].startswith('LEFT'), -len(groups[k]))):
        g = sorted(groups[k], key=lambda x: (x[1].id, x[3]))
        n = 12 if k[0].startswith('LEFT') else 6 if len(g) >= 20 else 2
        chosen = sorted(rnd.sample(range(len(g)), min(n, len(g))))
        print(f'=== {lang}, {" | ".join(x for x in k if x)}: {len(g)} places, sample {chosen}')
        for c in chosen:
            tool, a, b, p = g[c]
            print(f'[{c}] {tool} for {a.kind} {cut(a.id)}, line {a.line}: {one(a.file, a.line)[:110]}')
            for no, s in source(*p, 1, 1):
                print(f'   {">" if no == p[1] else " "} {cut(p[0])}:{no}: {s}')
            print(f'     v0.64.14 {[tuple(w) for w in old.into[a.id].get(p, ())]}; new {[(cut(t), *w) for t, w in new.at.get(p, ()) if re.split(r"::|[./]", t)[-1] == a.name or b and t == b.id][:4]}')


def main():
    box, stores = {}, {}
    for v in VERSIONS:
        b = box[v] = Box(v, LANGS)
        b.install(v)
        d = Daemon(b, v)
        if d.r.rc:
            raise Fail(short(d.r))
        for r in LANGS:
            say(f'{v}: track {r}:', short(b.sh(f'gortex track {b.path(r)}', timeout=1200), 160))
        say(v, 'filled:', json.dumps(d.settle(v, limit=1800)))
        d.listed(LANGS)
        stores[v] = Store(b.store)
        print(f'{v}: {len(stores[v].nodes)} nodes, {sum(map(len, stores[v].at.values()))} links that count as usages', flush=True)
    for n, lang in enumerate(LANGS):
        compare(box, stores, lang, time.time() + max(120, (left() - 240) / (len(LANGS) - n)))
    all_ = [VERDICT.get(x, 'BAD') for x in LANGS]
    print(f'RESULT part {os.environ["PART"]} is done: {"BAD, repeat it" if "BAD" in all_ else "FAIL" if "FAIL" in all_ else "PASS"} {json.dumps(VERDICT)}', flush=True)


try:
    main()
except Exception as e:
    traceback.print_exc()
    print(f'RESULT BAD part {os.environ["PART"]} did not finish, repeat it: {str(e)[:300]}')
    quit_all()
    sys.exit(1)
quit_all()
END_OF_SAME
cd $U/t && python3 same.py 2>&1
