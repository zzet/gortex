#!/bin/bash
# After a branch switch in a Python project: which calls and tests links are missing or too many, compared with a new index of the same commit?
# v0.64.14 (its release) and the commit below this one, each against its own new index. Part 1: SQLAlchemy, 8 commits back. Part 2: Django 5.2,
# back to the first commit (in steps of 10) from which at least 300 Python files differ.
# Fixed before the data:
#   A link is (from, to, kind, file, line). For the same from, to, kind and file: "other line" pairs a line only in the switched store with one
#   only in the new index; "too many" is what is left over in the switched store, "missing" what is left over in the new index.
#   Confidence 0.0 (or none) and other confidences are counted separately.
#   WORSE: for calls or tests, in one of the two confidence groups, the new version has more missing or more too many than v0.64.14, by more than
#          10 % and by at least 50.
#   LOOK (reported, doesn't decide): the same limits for "other line", and for the other kinds.
#   BAD (repeat): a version didn't apply the switch, didn't become quiet, or has no calls or no tests links.
# The whole path runs on a small made-up project first; the check stops there if anything in it is wrong.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
R=$PWD; U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || exit 1
export UPW=$U UP_GOBIN UP_END=$(($(date +%s) + 100 * 60)); UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin/new $U/bin/v0.64.14 $U/src $U/dl
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no release"; exit 1; }; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD the release has another checksum"; exit 1; }
tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl && cp "$(find $U/dl -type f -name gortex | head -1)" $U/bin/v0.64.14/gortex || { echo "RESULT BAD no release"; exit 1; }
echo "commit under test: $(git rev-parse HEAD^)"
git worktree add -q --detach $U/tree-new HEAD^ || { echo "RESULT BAD no source"; exit 1; }
(cd $U/tree-new && go build -trimpath -ldflags "-s -w -X main.version=0.64.15" -o $U/bin/new/gortex ./cmd/gortex/) || { echo "RESULT BAD the build failed"; exit 1; }
for v in v0.64.14 new; do HOME=$U/t $U/bin/$v/gortex version | head -1; done
# the made-up project: the newer commit has other names, other lines, one more file and more functions than the older one
python3 - $U/src/toy <<'END_OF_TOY'
import pathlib, subprocess, sys
root = pathlib.Path(sys.argv[1])
(root / 'lib').mkdir(parents=True)
(root / 'tests').mkdir()
def git(*a):
    subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=root, check=True)
def write(newer):
    for i in range(14 if newer else 12):
        third = 'renamed' if newer and i % 2 else 'third'
        top = '# one more line\n' * (3 if newer and i % 3 == 0 else 0)
        body = top + f'def first_{i}(x):\n    return x + {i}\n\n\ndef second_{i}(x):\n    return first_{i}(x) * 2\n\n\ndef {third}_{i}(x):\n    return second_{i}(first_{i}(x))\n\n\n'
        body += f'class Box{i}:\n    def __init__(self, value):\n        self.value = value\n\n    def grow(self):\n        return {third}_{i}(self.value)\n\n    def shrink(self):\n        return self.grow() - 1\n'
        (root / f'lib/part_{i}.py').write_text(body)
        test = f'from lib.part_{i} import Box{i}, first_{i}, second_{i}, {third}_{i}\n\n\n'
        for name in ('first', 'second', third):
            test += f'def test_{name}_{i}():\n    assert {name}_{i}(1) is not None\n    assert {name}_{i}(2) is not None\n\n\n'
        test += f'class TestBox{i}:\n    def test_grow(self):\n        assert Box{i}(1).grow() is not None\n        assert first_{i}(3) is not None\n'
        (root / f'tests/test_part_{i}.py').write_text(test)
for d in ('lib', 'tests'):
    (root / d / '__init__.py').write_text('')
git('init', '-q', '-b', 'main')
for newer in (False, True):
    write(newer)
    git('add', '-A')
    git('commit', '-q', '-m', 'newer' if newer else 'older')
END_OF_TOY
[ -d $U/src/toy/.git ] || { echo "RESULT BAD no made-up project"; exit 1; }
case $PART in
  1) export NAME=sqlalchemy BACK=8
     git init -q -b main $U/src/$NAME && git -C $U/src/$NAME fetch -q --depth 40 https://github.com/sqlalchemy/sqlalchemy ee6b3f96209770b7f491e0d87604255829d666c9 || { echo "RESULT BAD no project"; exit 1; }
     git -C $U/src/$NAME checkout -q -B main FETCH_HEAD || { echo "RESULT BAD no project"; exit 1; };;
  *) export NAME=django BACK=0
     git init -q -b main $U/src/$NAME && git -C $U/src/$NAME fetch -q --depth 1500 https://github.com/django/django refs/tags/5.2 || { echo "RESULT BAD no project"; exit 1; }
     git -C $U/src/$NAME checkout -q -B main FETCH_HEAD || { echo "RESULT BAD no project"; exit 1; }
     for n in $(seq 10 10 1400); do [ "$(git -C $U/src/$NAME diff --name-only HEAD~$n HEAD -- '*.py' | wc -l)" -ge 300 ] && { BACK=$n; break; }; done
     [ "$BACK" -gt 0 ] || { echo "RESULT BAD no commit with 300 other files"; exit 1; };;
esac
echo "PROJECT $NAME $(git -C $U/src/$NAME rev-parse HEAD), $(git -C $U/src/$NAME ls-files '*.py' | wc -l) Python files; switch $BACK commits back to $(git -C $U/src/$NAME rev-parse HEAD~$BACK), $(git -C $U/src/$NAME diff --name-only HEAD~$BACK HEAD | wc -l) files differ, $(git -C $U/src/$NAME diff --name-only HEAD~$BACK HEAD -- '*.py' | wc -l) of them Python"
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
cat > $U/t/test.py <<'END_OF_TEST'
import pickle, traceback
from lib import *

VERSIONS = ('v0.64.14', 'new')
DECIDE = ('calls', 'tests')
CLASSES = ('0.0', 'other')


def state(path):
    """({(from, to, kind, file, line): (confidence, origin)}, {symbol: (kind, file)}) of the main checkout"""
    c = ro(path)
    try:
        if 'from_key' in columns(c, 'edges'):
            q = """SELECT f.text, t.text, e.kind, p.text, e.line, e.confidence, e.origin FROM edges e LEFT JOIN symbol_ids f ON f.key = e.from_key
                   LEFT JOIN symbol_ids t ON t.key = e.to_key LEFT JOIN edge_paths p ON p.key = e.file_key WHERE e.view_gen = 0"""
        else:
            q = 'SELECT from_id, to_id, kind, file_path, line, confidence, origin FROM edges WHERE view_gen = 0'
        i = lambda x: sys.intern(x or '')
        found = {(i(f), i(t), i(k), i(p), l): (conf or 0, i(o)) for f, t, k, p, l, conf, o in c.execute(q)}
        symbols = {i(n): (i(k), i(f)) for n, k, f in c.execute('SELECT id, kind, file_path FROM nodes WHERE view_gen = 0')}
        return found, symbols
    finally:
        c.close()


def symbols_now(path):
    c = ro(path)
    try:
        return c.execute('SELECT count(*) FROM nodes WHERE view_gen = 0').fetchone()[0]
    finally:
        c.close()


def save(name, data):
    with open(W / f'{name}.pickle', 'wb') as f:
        pickle.dump(data, f)


def load(name):
    with open(W / f'{name}.pickle', 'rb') as f:
        return pickle.load(f)


def start(b, version, tag, repo):
    b.install(version)
    d = Daemon(b, tag)
    if d.r.rc:
        raise Fail(short(d.r))
    say(f'{tag}: track:', short(b.sh(f'gortex track {b.path(repo)}', timeout=1800), 160))
    say(f'{tag}: indexed:', json.dumps(d.settle(tag, limit=1800, hold=20)))
    return d


def run(version, repo, back):
    """the store after the switch, and a new index of the commit it switched to"""
    b = Box(f'{version}-{repo}-switched', [repo])
    try:
        d = start(b, version, f'{version} {repo}', repo)
        first = symbols_now(b.store)
        target = b.git(b.path(repo), 'rev-parse', f'HEAD~{back}')
        b.git(b.path(repo), 'checkout', '-q', '--detach', target)
        for _ in range(60):   # until the switch is in the store
            time.sleep(3)
            if symbols_now(b.store) != first:
                break
        else:
            raise Fail('the switch did not reach the store within 180 s')
        say(f'{version} {repo}: after the switch to {target[:12]}:', json.dumps(d.settle(f'{version} {repo} switched', limit=1800, hold=40)))
        save(f'{version}-{repo}-switched', state(b.store))
        for s, m, j in d.events():
            if m == 'incremental derived passes complete' and j.get('files', 0) > 5:
                show(f'DERIVED {version} {repo} at {s} s', {k: j.get(k) for k in ('files', 'flags', 'fn_value_prior_used', 'tests_ms', 'duration_ms')})
        d.stop()
    finally:
        quit_all()
    shutil.rmtree(b.home, ignore_errors=True)
    b = Box(f'{version}-{repo}-fresh', [repo])
    try:
        b.git(b.path(repo), 'checkout', '-q', '--detach', target)
        d = start(b, version, f'{version} {repo} new index', repo)
        save(f'{version}-{repo}-fresh', state(b.store))
        d.stop()
    finally:
        quit_all()
    shutil.rmtree(b.home, ignore_errors=True)


def group(value):
    return '0.0' if not value[0] else 'other'


def differences(switched, fresh):
    """{what: [(link, the link of the other store or None)]} for what in missing, too many, other line"""
    x, y = switched[0], fresh[0]
    lines = collections.defaultdict(lambda: ([], []))
    for side, some in enumerate((x.keys() - y.keys(), y.keys() - x.keys())):
        for e in some:
            lines[e[:4]][side].append(e)
    out = {'missing': [], 'too many': [], 'other line': []}
    for more, less in lines.values():
        more.sort(key=lambda e: e[4] or 0)
        less.sort(key=lambda e: e[4] or 0)
        n = min(len(more), len(less))
        out['other line'] += list(zip(more, less))
        out['too many'] += [(e, None) for e in more[n:]]
        out['missing'] += [(e, None) for e in less[n:]]
    return out


def form(target, symbols):
    if target in symbols:
        return 'a symbol of the index'
    head = target.split('::', 1)[0]
    return head + '::' + ('*.' if target.startswith(head + '::*.') else '') if '::' in target else 'without a prefix'


def examples(title, what, kind, rows, mine, other, folder, n=10):
    """what: missing links are in the new index, the others in the switched store; mine is the store that has the link"""
    seen = [r for r in sorted(rows, key=lambda r: r[0][:4] + (r[0][4] or 0,)) if r[0][1] in mine[1]]
    rest = [r for r in sorted(rows, key=lambda r: r[0][:4] + (r[0][4] or 0,)) if r[0][1] not in mine[1]]
    calls = {side: {(e[0], e[1]) for e in s[0] if e[2] == 'calls'} for side, s in (('the same store', mine), ('the other store', other))} if kind == 'tests' else {}
    there = collections.defaultdict(list)
    wanted = {(e[0], e[4]) for e, _ in rows}
    for e, v in other[0].items():
        if e[2] == kind and (e[0], e[4]) in wanted:
            there[e[0], e[4]].append((e[1], v))
    for some, limit in ((seen, n), (rest, n // 2 if seen else n)):
        for e, partner in some[::max(1, len(some) // limit)][:limit]:
            f = e[3].split('/', 1)[-1]
            try:
                line = (folder / f).read_text(errors='replace').split('\n')[int(e[4]) - 1].strip()[:140]
            except (OSError, ValueError, IndexError, TypeError):
                line = '?'
            own = ''.join(f' | its call is in {side}: {"yes" if (e[0], e[1]) in pairs else "no"}' for side, pairs in calls.items())
            print(f'EXAMPLE {title} {kind} {what}: {e[3]}:{e[4]} {e[0].split("::", 1)[-1]} -> {e[1]} {mine[0][e]}'
                  + (f' | other line: {partner[4]}' if partner else '') + own)
            print(f'        source: {line}')
            print(f'        the other store at this place: ' + ('; '.join(f'{t} {v}' for t, v in there[e[0], e[4]][:3]) or 'nothing')
                  + f' | from is there: {e[0] in other[1]}, to is there: {e[1] in other[1]}')
    sys.stdout.flush()


def judge(title, switched, fresh, changed, folder, n=10):
    """prints every kind; returns {(kind, confidence group, what): number}"""
    d = differences(switched, fresh)
    count = Counter()
    for what, rows in d.items():
        src = fresh[0] if what == 'missing' else switched[0]
        for e, _ in rows:
            count[e[2], group(src[e]), what] += 1
    kx, ky = Counter(e[2] for e in switched[0]), Counter(e[2] for e in fresh[0])
    for k in sorted({k for k, _, _ in count}, key=lambda k: -sum(v for (q, _, _), v in count.items() if q == k)):
        print(f'KIND {title} {k}: after the switch {kx[k]}, new index {ky[k]} | '
              + ' | '.join(f'{what} {count[k, "0.0", what]} with 0.0, {count[k, "other", what]} with another confidence' for what in d))
    for k in DECIDE:
        for name, s in (('after the switch', switched), ('new index', fresh)):
            print(f'HAS {title} {name}: {k}: ' + ', '.join(f'{c} {g} {o or "(no origin)"} to {t}' for (g, o, t), c in Counter((group(v), v[1], form(e[1], s[1])) for e, v in s[0].items() if e[2] == k).most_common(9)))
    same = Counter((k[2], *switched[0][k], *fresh[0][k]) for k in switched[0].keys() & fresh[0].keys() if switched[0][k] != fresh[0][k])
    for (k, c1, o1, c2, o2), v in same.most_common(12):
        print(f'      the same link, other proof: {k}: after the switch {c1} {o1}, new index {c2} {o2}: {v}')
    for name, a, z in (('only after the switch', switched, fresh), ('only in the new index', fresh, switched)):
        ids = a[1].keys() - z[1].keys()
        print(f'      symbols {name}: {len(ids)}: ' + ', '.join(f'{k} {v}' for k, v in Counter(a[1][i][0] for i in ids).most_common(8)) + ' | ' + ' ; '.join(sorted(ids)[:3]))
    for k in DECIDE:
        for what, rows in d.items():
            mine, other = (fresh, switched) if what == 'missing' else (switched, fresh)
            rows = [r for r in rows if r[0][2] == k]
            if not rows:
                continue
            calls = [{(e[0], e[1]) for e in s[0] if e[2] == 'calls'} for s in (mine, other)] if k == 'tests' else []
            why = Counter()
            for e, _ in rows:
                to = mine[1].get(e[1], ('', ''))[1]
                why[(form(e[1], mine[1]), 'its file changed' if e[3] in changed else 'its file did not change', '' if not to else 'the target\'s file changed' if to in changed else 'the target\'s file did not change',
                     *(f'the call is in {side}' if (e[0], e[1]) in pairs else f'NO call in {side}' for side, pairs in zip(('the same store', 'the other store'), calls)))] += 1
            for reason, v in why.most_common(8):
                print(f'WHY {title} {k} {what}: {v} of {len(rows)}: ' + ', '.join(r for r in reason if r))
            examples(title, what, k, rows, mine, other, folder, n)
    return count, kx, ky


def worse(old, new):
    return new - old >= 50 and new > old * 1.1


def project(repo, back):
    """True if everything was measured"""
    ok = True
    for version in VERSIONS:
        try:
            run(version, repo, back)
        except Exception as e:
            traceback.print_exc()
            print(f'RESULT BAD {repo} {version}: {str(e)[:300]}', flush=True)
            ok = False
    if BAD:
        print(f'RESULT BAD {repo}:', '; '.join(BAD)[:900], flush=True)
        ok = False
    if not ok:
        return False
    names = subprocess.run(['git', 'diff', '--name-only', f'HEAD~{back}', 'HEAD'], cwd=SRC / repo, capture_output=True, text=True, check=True).stdout.splitlines()
    changed = {f'{repo}/{n}' for n in names} | set(names)
    count = {}
    for version in VERSIONS:
        a, z = load(f'{version}-{repo}-switched'), load(f'{version}-{repo}-fresh')
        count[version], kx, ky = judge(f'{repo} {version}', a, z, changed, W / f'{version}-{repo}-fresh' / 'repos' / repo)
        print(f'RESULT {repo} {version}: links after the switch {len(a[0])}, new index {len(z[0])}; symbols {len(a[1])}, {len(z[1])}')
        for k in DECIDE:
            if not kx[k] or not ky[k]:
                print(f'RESULT BAD {repo} {version} has no {k} links')
                ok = False
        del a, z
    for moment in ('switched', 'fresh'):
        a, z = (load(f'{v}-{repo}-{moment}') for v in VERSIONS)
        d = differences(a, z)
        for k in DECIDE:
            print(f'INFO {repo} {moment}: {k}: ' + ', '.join(f'{text} {sum(e[2] == k for e, _ in d[what])}' for what, text in (('too many', 'only in v0.64.14'), ('missing', 'only in new'), ('other line', 'other line'))))
        if repo != 'toy':
            for what, mine, other in (('too many', a, z), ('missing', z, a)):
                for k in DECIDE:
                    rows = [r for r in d[what] if r[0][2] == k]
                    if rows:
                        examples(f'{repo} {moment} (v0.64.14 against new, only in {"v0.64.14" if mine is a else "new"})', '', k, rows, mine, other, W / f'new-{repo}-fresh' / 'repos' / repo, 4)
        del a, z
    if not ok:
        return False
    bad = []
    for k in DECIDE:
        for g in CLASSES:
            for what in ('missing', 'too many', 'other line'):
                p, q = count['v0.64.14'][k, g, what], count['new'][k, g, what]
                w = worse(p, q)
                if w and what != 'other line':
                    bad.append(f'{k} {what} with {"confidence 0.0" if g == "0.0" else "another confidence"}: {p} -> {q}')
                print(f'RESULT {repo} {k}, confidence {g}, {what}: v0.64.14 {p}, new {q}: {"not worse" if not w else "LOOK" if what == "other line" else "WORSE"}')
    for k in sorted({k for c in count.values() for k, _, _ in c} - set(DECIDE)):
        for what in ('missing', 'too many', 'other line'):
            p, q = (sum(count[v][k, g, what] for g in CLASSES) for v in VERSIONS)
            if worse(p, q):
                print(f'LOOK {repo} {k} {what}: v0.64.14 {p}, new {q}')
    print(f'RESULT {repo}:', 'WORSE ' + '; '.join(bad) if bad else 'OK not worse than v0.64.14', flush=True)
    return True


def self_test():
    """a store with known faults must give these numbers"""
    a = load('new-toy-fresh')
    links, symbols = dict(a[0]), a[1]
    rows = {k: sorted(e for e in links if e[2] == k) for k in DECIDE}
    if min(len(r) for r in rows.values()) < 20:
        raise Fail(f'the made-up project has too few links: { {k: len(r) for k, r in rows.items()} }')
    want = Counter()
    for k, r in rows.items():
        single = [e for e in r if sum(o[:4] == e[:4] for o in r) == 1]
        for e in single[:5]:
            want[k, 'missing'] += 1
            del links[e]
        for e in single[5:8]:
            links[e[0], e[1], k, e[3], e[4] + 900] = links.pop(e)
            want[k, 'other line'] += 1
        for e in single[8:12]:
            links[e[0], e[1] + '_gone', k, e[3], e[4]] = (0.5, 'x')
            want[k, 'too many'] += 1
    got, _, _ = judge('self-test', (links, symbols), a, set(), W / 'new-toy-fresh' / 'repos' / 'toy', 3)
    sums = Counter()
    for (k, _, what), v in got.items():
        sums[k, what] += v
    if sums != want:
        raise Fail(f'expected {dict(want)}, got {dict(sums)}')
    for old, new, answer in ((100, 160, True), (1000, 1090, False), (10, 59, False), (0, 50, True), (500, 551, True), (500, 550, False)):
        if worse(old, new) != answer:
            raise Fail(f'the rule is wrong for {old} and {new}')
    print('SELF-TEST the numbers and the rule are right', flush=True)


def main():
    try:
        if not project('toy', 1):
            raise Fail('the made-up project was not measured')
        self_test()
    except Exception as e:
        traceback.print_exc()
        print(f'RESULT BAD the made-up project: {str(e)[:400]}', flush=True)
        sys.exit(1)
    say('the made-up project is done')
    sys.exit(0 if project(os.environ['NAME'], int(os.environ['BACK'])) else 1)


main()
END_OF_TEST
cd $U/t && python3 test.py 2>&1
