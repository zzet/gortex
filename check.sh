#!/bin/bash
# How much memory does a new index of the source of VS Code need? Three programs take turns on one clean Linux machine:
# v0.64.14 (the published file), main before the last community changes, and the commit below this branch's own one.
#   rounds 1 and 2   all three answer the same questions during the index (a session and the command line, three questions each, again and again).
#                    These two rounds decide: last / v0.64.14, on three machines, median of the six ratios at most 1.15.
#                    The check of a large upgrade is stricter: there only the new version gets the questions, v0.64.14 is only asked for its status
#   rounds 3 to 6    all three alike, without questions; for information
#   at the end       the commit under test once until all of its work is done: does anything later need more?
# CHANGED from the first plan, before there was a value: an index is measured until 15 seconds after the log says that the memory of the index is released, not until all of its work is done.
#   Reason: in the three earlier runs (51676345514, 51956686113, 51981606207), the value in that line of the log (after 174 to 249 seconds) was the highest one of the
#   whole index (21 to 26 minutes), within 0.3 MiB, for v0.64.14 and for the new version. So the shorter index measures the same and gives six rounds on each machine.
#   The whole index at the end is the guard: if it needs more after that line than before it, the shorter ones do not count.
# The memory limit is the daemon's own one. GODEBUG=gctrace=1 only makes the Go runtime write one line for each collection.
# Every index prints one line that starts with VALUE. The last line, RESULT GREEN or RESULT RED, says whether every value was measured, not whether it is good.
set -uo pipefail
MINUTES=${MINUTES:-168}
export SMALL=${SMALL:-$(case "${GITHUB_REF_NAME:-}" in *rehearsal*) echo 1;; esac)}; [ -n "$SMALL" ] && MINUTES=60
export UP_END=$(($(date +%s) + MINUTES * 60)) PART=${PART:-1}
unset GOMEMLIMIT GOGC GODEBUG
fail() { echo "RESULT RED: $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }

step "the machine"
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1)"; nproc; free -m | sed -n 1,2p; df -h / /mnt 2>/dev/null; uname -r; go version
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN UP_SCHEMA=54; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin/old $U/bin/mid $U/bin/last $U/src $U/dl

build() { # folder, commit, name
  local f="-s -w -X main.version=0.64.15 -X main.commit=${2:0:9} -X main.date=$(date -u +%FT%TZ)"
  (cd "$1" && CGO_ENABLED=1 go build -tags netgo,osusergo,static_link -ldflags "$f -extldflags \"-static\"" -o $U/bin/$3/gortex ./cmd/gortex/) 2>$U/build.txt || { tail -5 $U/build.txt; fail "the build of $3 failed"; }
}
LAST=$(git rev-parse 'HEAD^'); MID=f89a494e6bb938930ce237cfca2a8990709924e1
git merge-base --is-ancestor $MID "$LAST" || fail "$MID is not below the commit under test"
step "build the commit under test like a release: $LAST"
build . "$LAST" last
step "build main before the last community changes: $MID"
git worktree add -q --detach $U/mid $MID && build $U/mid $MID mid && git worktree remove --force $U/mid

step "download v0.64.14"
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || fail "no download of v0.64.14"; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum of v0.64.14"
tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl && cp "$(find $U/dl -type f -name gortex | head -1)" $U/bin/old/gortex || fail "no program in the file of v0.64.14"
for v in old mid last; do echo "PROGRAM $v: $(HOME=$U/t $U/bin/$v/gortex version 2>&1 | head -1) $(stat -c %s $U/bin/$v/gortex) bytes"; done

step "clone the project"
if [ -n "$SMALL" ]; then
  git clone -q https://github.com/honojs/hono $U/src/hono && git -C $U/src/hono checkout -q -B main 4eb101dd03e66e20dfda86e6e5ebce8045d61d05 || fail "no clone"
else
  git init -q $U/src/vscode && git -C $U/src/vscode fetch -q --depth 1 https://github.com/microsoft/vscode refs/tags/1.96.0:refs/tags/1.96.0 && git -C $U/src/vscode checkout -q -b main 1.96.0 || fail "no clone"
fi
for p in $U/src/*; do echo "$(basename "$p") $(git -C "$p" rev-parse --short HEAD) $(git -C "$p" ls-files | wc -l) files"; done

cat > $U/t/lib.py <<'END_OF_LIB'
"""Shared parts of the upgrade test: a home folder per case, a daemon that is measured, comparison of two stores.

READY means all of this in every look for HOLD seconds:
  status     `gortex daemon status` says ready and enrichment_complete, nothing is loading, rebuilding or still owed
  repos      `gortex repos --json` lists no outstanding work
  worktrees  every linked worktree has a ready view (each one is asked a question, because a view is built when it is used)
  cpu        the daemon uses less than a quarter of one processor
Not getting ready in time makes the case red, as do missing files, 0 links, a refused question or no answer (see red())."""
import base64, collections, gzip, hashlib, json, os, pathlib, queue, re, shutil, signal, sqlite3, subprocess, sys, threading, time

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


ENDED = [0]   # when the test last ended a daemon, or let a command do that


def quit_all():
    """stop every program of this test that still runs"""
    ENDED[0] = time.time()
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
        if re.search(r'daemon (stop|restart)|systemctl|launchctl|gortex (upgrade|install|uninstall)|kill ', cmd):
            ENDED[0] = time.time()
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


def disk_written(folder):
    """bytes that the disk of a folder has written so far"""
    dev = os.stat(folder).st_dev
    for line in open('/proc/diskstats'):
        f = line.split()
        if (int(f[0]), int(f[1])) == (os.major(dev), os.minor(dev)):
            return int(f[9]) * 512
    raise OSError(f'the disk of {folder} is not in /proc/diskstats')


def disk_now(b):
    try:
        os.sync()
        time.sleep(1)
        return disk_written(b.store.parent if b.store.parent.exists() else b.d)
    except (OSError, ValueError, IndexError) as e:
        print('NO COUNT of the disk:', e, flush=True)


class Daemon:
    def __init__(self, box, tag, args='', limit=900, trees=(), before='', slow=None, **extra):
        self.b, self.tag, self.trees = box, tag, list(trees)
        box.runs += 1
        if box.cache.exists():
            for f in box.cache.glob('daemon*.log*'):   # every start gets its own log
                shutil.move(str(f), str(box.d / 'logs' / f'{box.runs - 1:02d}-{f.name}'))
        self.pid, self.quit, self.peak, self.series, self.status, self.why, self.ready, self.m = None, False, Counter(), [], {}, {}, {}, {}
        self.mem = []   # (seconds, memory now, highest so far, own part)
        self.over = False   # the test has ended it, or knows that it had to end
        self.disk0 = disk_now(box)
        self.slow, self.brake = slow, None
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
                if self.pid is None and (n % 2 == 0 or self.slow):
                    self.pid = self.find()
                if self.pid and self.slow and not self.brake:
                    self.brake = Slow(self.pid, self.slow)
                if self.pid:
                    s = dict(re.findall(r'^(VmHWM|VmRSS|RssAnon):\s+(\d+)', P(f'/proc/{self.pid}/status').read_text(), re.M))
                    now['rss_top'], now['anon'] = int(s.get('VmHWM', 0)) * 1024, int(s.get('RssAnon', 0)) * 1024
                    self.mem.append((self.at(), int(s.get('VmRSS', 0)) * 1024, now['rss_top'], now['anon']))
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
            time.sleep(.02 if self.slow and not self.pid else .1)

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
                was, self.pid = self.pid, self.pid if self.pid and P(f'/proc/{self.pid}').exists() else self.find()
                if not self.pid:
                    self.pid = was
                    self.lost(f'while the test waited for "{name}"')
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
            elif m == 'daemon: schema migration starting' and j.get('version') == SCHEMA:
                t['schema_started_at'] = s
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

    def disk_until(self, t):
        return mib(max([x[3] for x in self.series if x[0] <= t] or [0]))

    def wal_until(self, t):
        return mib(max([w for a, w, *_ in self.series if a <= t] or [0]))

    def log(self, pattern, n=12, width=330):
        hit = [(s, m, j) for s, m, j in self.events() if re.search(pattern, m + ' ' + json.dumps(j), re.I)]
        for s, m, j in hit[:n]:
            say(f'   log {s:8.2f}', m, json.dumps({k: v for k, v in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'stacktrace')})[:width])
        return hit

    def lost(self, when):
        """the process is gone and nothing here has ended it: show the end of its logs, and the case is red"""
        if self.over or not self.pid or self.alive() or ENDED[0] > self.t0:
            return False
        self.over = True
        print(f'GONE {self.tag}: the daemon (process {self.pid}) has ended by itself, seen {self.at()} s after its start, {when}', flush=True)
        for f in sorted(self.b.cache.glob('daemon*.log*')):
            print(f'--- the last lines of {f.name}\n' + '\n'.join(l[:900] for l in f.read_text(errors='replace').splitlines()[-30:]) + '\n---', flush=True)
        red(f'{self.tag}: the daemon has ended by itself')
        return True

    def stop(self, kill=False):
        self.lost('when the test wanted to end it')
        if kill and self.alive():
            try:
                os.kill(self.pid, 9)
            except ProcessLookupError:
                pass
        t = time.time()
        r = self.b.sh('gortex daemon stop', timeout=300) if not kill else R(0, '', '', 0)
        if not kill:
            print(f'STOP {self.tag}: {short(r, 170)}', flush=True)
        self.over = True
        while self.alive() and time.time() - t < 320:
            time.sleep(.1)
        if self.alive():
            say(self.tag, 'did not stop in time, stopped by force:', short(r))
            os.kill(self.pid, 9)
            time.sleep(1)
        self.quit = True
        self.th.join(5)
        if self.brake:
            self.brake.end()
        self.took_stop = round(time.time() - t, 1)
        return r

    def sizes(self):
        now = disk_now(self.b)
        return {'written_MiB': None if now is None or self.disk0 is None else mib(now - self.disk0), 'peak_log_MiB': mib(self.peak['wal']), 'peak_disk_MiB': mib(self.peak['disk']), 'peak_memory_MiB': mib(self.peak['rss_top']),
                'peak_own_memory_MiB': mib(self.peak['anon']), 'peak_helpers_MiB': mib(self.peak['helpers']), 'files_after_MiB': self.b.files()}


# ---- reading a store -------------------------------------------------------------------------------------------------

SCHEMA = int(os.environ.get('UP_SCHEMA') or 0)   # the version of the store that the new version writes
PHASES = ('drop', 'nodes', 'edges', 'index', 'done')


def texts(c):
    """the table of links with its texts: since version 54 they are stored once, and a view shows them. The view is missing while a store is rewritten, then an own one does the same."""
    if c.execute("SELECT count(*) FROM sqlite_master WHERE type = 'view' AND name = 'edges_text'").fetchone()[0]:
        return 'edges_text'
    cols = columns(c, 'edges')
    if 'from_key' not in cols:
        return 'edges'
    text = {'from_key': '(SELECT text FROM symbol_ids WHERE key = from_key) AS from_id', 'to_key': '(SELECT text FROM symbol_ids WHERE key = to_key) AS to_id',
            'file_key': '(SELECT text FROM edge_paths WHERE key = file_key) AS file_path'}
    c.execute(f"CREATE TEMP VIEW IF NOT EXISTS own_edges_text AS SELECT {', '.join(text.get(k, k) for k in cols)} FROM edges")
    return 'own_edges_text'


def record(path):
    """where the rewrite of a store stands; None if none is under way"""
    c = ro(path)
    try:
        if not c.execute("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'graph_conversion'").fetchone()[0]:
            return None
        r = c.execute('SELECT phase, rows_done, rows_total, from_version FROM graph_conversion').fetchone()
        n = c.execute("SELECT count(*) FROM sqlite_master WHERE type = 'index' AND tbl_name IN ('nodes', 'edges')").fetchone()[0]
        return {'phase': r[0], 'rows_done': r[1], 'rows_total': r[2], 'from': r[3], 'indexes': n} if r else None
    finally:
        c.close()


def far(r):
    """how far a rewrite is, to compare two moments: the phase, the rows, and the indexes (they go in the first phase and come back in the last one)"""
    return (PHASES.index(r['phase']), r['rows_done'], -r['indexes'] if r['phase'] == 'drop' else r['indexes']) if r else (-1, 0, 0)


def sound(path):
    """does SQLite find the whole file in order?"""
    try:
        return one(path, 'PRAGMA quick_check(3)')[0][0]
    except sqlite3.Error as e:
        return f'unreadable: {e}'


def space_needed(path):
    """what the new version asks for before it rewrites this store: 64 MiB, a fifth of the used pages twice for the small steps, and a fifth for the rewrite"""
    ps, pages, unused = [one(path, f'PRAGMA {p}')[0][0] for p in ('page_size', 'page_count', 'freelist_count')]
    live = pages - unused
    written = (live * 20 + 99) // 100
    return 32 + written * (ps + 24) + max(0, written - unused) * ps + live * 20 // 100 * ps + (64 << 20)


def data_in(path):
    ps, pages, unused = [one(path, f'PRAGMA {p}')[0][0] for p in ('page_size', 'page_count', 'freelist_count')]
    return (pages - unused) * ps


def same_rows(old, new, examples=6):
    """Every symbol and link of a store of version 50 must be in the rewritten one, value for value and with the same number.
    Only generations that the old version had already given up may be missing."""
    a, z, out, notes = ro(old), ro(new), {'compared': 0, 'missing': 0, 'added': 0, 'changed': 0}, []
    try:
        state = {s: dict(c.execute('SELECT generation_id, state FROM view_generations')) for s, c in (('old', a), ('new', z))}
        for table in ('nodes', 'edges'):
            there = texts(z) if table == 'edges' else table
            has, now = columns(a, table), columns(z, there)
            cols = [c for c in has if c in now and c != 'is_unresolved']   # is_unresolved follows from the target, and its rule changed for names in Ruby
            notes.append(f'{table}: {len(cols)} columns compared' + (f', not in the new layout: {[c for c in has if c not in now]}' if set(has) - set(now) else ''))
            gens = lambda c: dict(c.execute(f'SELECT view_gen, count(*) FROM {table} GROUP BY 1'))
            x, y = gens(a), gens(z)
            for g in sorted(set(x) - set(y)):
                given_up = g > 0 and state['new'].get(g) in (None, 'retiring')
                notes.append(f'{table}: generation {g} with {x[g]} rows is not in the new store; {state["old"].get(g)} before, {state["new"].get(g)} now' + ('' if given_up else ': THIS ONE WAS IN USE'))
                if not given_up:
                    out['missing'] += x[g]
            if set(y) - set(x):
                notes.append(f'{table}: new generations {sorted(set(y) - set(x))[:5]}')
            at, q = cols.index('id'), ', '.join(cols)
            for g in sorted(set(x) & set(y)):
                p, r = a.execute(f'SELECT {q} FROM {table} WHERE view_gen = ? ORDER BY id', (g,)), z.execute(f'SELECT {q} FROM {there} WHERE view_gen = ? ORDER BY id', (g,))
                m, n = next(p, None), next(r, None)
                while m or n:
                    if m == n:
                        out['compared'] += 1
                        m, n = next(p, None), next(r, None)
                        continue
                    if n is None or m is not None and m[at] < n[at]:
                        kind, row, m = 'missing', m, next(p, None)
                    elif m is None or n[at] < m[at]:
                        kind, row, n = 'added', n, next(r, None)
                    else:
                        kind, row = 'changed', [(c, u, v) for c, u, v in zip(cols, m, n) if u != v]
                        m, n = next(p, None), next(r, None)
                    out[kind] += 1
                    if out[kind] <= examples:
                        notes.append(f'{kind} in {table}, generation {g}: {str(row)[:260]}')
    finally:
        a.close()
        z.close()
    return out, notes


class Slow(threading.Thread):
    """lets a program run only a part of the time, so that the rewrite of a small store takes long enough to be interrupted"""

    def __init__(self, pid, share):
        super().__init__(daemon=True)
        self.pid, self.share, self.quit = pid, share, False
        self.start()

    def run(self):
        try:
            while not self.quit:
                os.kill(self.pid, signal.SIGSTOP)
                time.sleep(.05 * (1 - self.share))
                os.kill(self.pid, signal.SIGCONT)
                time.sleep(.05 * self.share)
        except OSError:
            pass

    def end(self):
        self.quit = True
        self.join(2)
        try:
            os.kill(self.pid, signal.SIGCONT)
        except OSError:
            pass


class OwnDisk:
    """puts the folder of the store on a small disk of its own, which can be filled"""

    def __init__(self, b, room):
        self.s, self.img, aside = b.store.parent, b.d / 'disk.img', b.d / 'aside'
        self.filling = False
        used = sum(f.stat().st_size for f in self.s.iterdir() if f.is_file())
        self.s.rename(aside)
        self.s.mkdir()
        try:
            for c in (['truncate', '-s', str(int((used + room) * 1.02) + (32 << 20)), str(self.img)], ['mkfs.ext4', '-q', '-F', '-m', '0', '-N', '4096', '-O', '^has_journal', str(self.img)],
                      ['sudo', 'mount', '-o', 'loop', str(self.img), str(self.s)], ['sudo', 'chown', str(os.getuid()), str(self.s)], ['cp', '-a', f'{aside}/.', str(self.s)]):
                subprocess.run(c, check=True)
        except Exception:
            self.close()
            raise
        finally:
            shutil.rmtree(aside, ignore_errors=True)

    def free(self):
        s = os.statvfs(self.s)
        return s.f_bavail * s.f_frsize

    def full(self):
        """keep it completely full while another program writes: what that program gives back is taken at once"""
        subprocess.run(['fallocate', '-l', str(max(4096, self.free() - (8 << 20))), str(self.s / 'filler')])
        self.filling = True

        def fill():
            with open(self.s / 'filler', 'ab', buffering=0) as f:
                while self.filling:
                    for n in (1 << 20, 1 << 16, 1 << 12):
                        try:
                            while self.filling:
                                f.write(bytes(n))
                        except OSError:
                            pass
                    time.sleep(.001)
        self.th = threading.Thread(target=fill, daemon=True)
        self.th.start()
        time.sleep(.2)
        return mib(self.free())

    def clear(self):
        if self.filling:
            self.filling = False
            self.th.join(10)
        (self.s / 'filler').unlink(missing_ok=True)

    def close(self):
        self.filling = False
        if subprocess.run(['sudo', 'umount', str(self.s)]).returncode:
            subprocess.run(['sudo', 'umount', '-l', str(self.s)])
        self.img.unlink(missing_ok=True)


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
        for p, n in c.execute(f"SELECT substr(from_id, 1, max(0, instr(from_id, '/') - 1)), count(*) FROM {texts(c)} WHERE {main} GROUP BY 1"):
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
        return {(i(f), i(t), i(k), i(p), l): i(m) for f, t, k, p, l, m in c.execute(f'SELECT from_id, to_id, kind, file_path, line, {made} FROM {texts(c)} WHERE {main}')}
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
    out = {}
    for name in snaps:
        x = edges(b.snap(name))
        for r in sorted({repo_of(e) for e in x} & set(NAMES)):
            mine = [e for e in x if repo_of(e) == r]
            k = Counter(e[2] for e in mine)
            arg, ret = [e for e in mine if e[2] == 'arg_of'], [e for e in mine if e[2] == 'returns_to']
            print(f'KINDS {title} {name} {r}:', ', '.join(f'{q} {k[q]}' for q in ('similar_to', 'semantically_related', 'co_change', 'value_flow', 'calls', 'references')),
                  f'| arg_of {len(arg)}, to a parameter {sum("#param:" in e[1] for e in arg)} | returns_to {len(ret)}, from the receiving function itself {sum(e[0] == e[1].split("#")[0] for e in ret)}', flush=True)
            out[name, r] = {'to a parameter': sum("#param:" in e[1] for e in arg), 'from itself': sum(e[0] == e[1].split("#")[0] for e in ret)}
    return out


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
    c = ro(path)
    t = texts(c)
    c.close()
    if t not in ('edges', 'edges_text'):
        raise Fail('this store has no view for its links')
    rows = one(path, f"SELECT e.to_id, n.name, count(*) c FROM {t} e JOIN nodes n ON n.id = e.to_id AND n.view_gen = 0 WHERE e.view_gen = 0 AND e.kind IN ('calls', 'references') "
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

cat > $U/t/cases.py <<'END_OF_CASES'
"""Cases 1 to 5 of the upgrade test. Every case prints its numbers and one line that starts with RESULT."""
import traceback
from lib import *

OLD, NEW = 'v0.64.14', 'new'
WANT = {'zap': 'SugaredLogger', 'hono': 'Hono', 'fastapi': 'FastAPI', 'template': 'UserBase'}
SEEN = []   # the daemons that were started
FRESH = 'cd ~/.gortex/store && rm -f store.sqlite store.sqlite-wal store.sqlite-shm'


def end(d):
    d.stop()
    s = d.sizes()
    show(f'SIZES {d.tag}:', {**s, 'stop_s': d.took_stop, 'schema': version(d.b.store) if d.b.store.exists() else None})
    d.m = {**d.m, **s}
    return d.m


def main_file(m):
    return m['files_after_MiB'].get('store.sqlite', 0)


def brief(m):
    return (f"backup {m.get('backup_took', 'none')} s, schema steps {m.get('schema_steps')}, first answers {m['first_right_answer_s']} s, ready {m['ready_s']} s, "
            f"Go check {[[x[0], round(x[2] - x[1], 1)] for x in m.get('go_check', []) if len(x) > 2]} s, log peak {m['peak_log_MiB']} MiB (schema {m.get('peak_log_schema_MiB', '-')}), "
            f"memory peak {m['peak_memory_MiB']} MiB (own {m['peak_own_memory_MiB']}, helpers {m['peak_helpers_MiB']}), disk peak {m['peak_disk_MiB']} MiB, "
            f"store {m['files_before_MiB'].get('store.sqlite', 0)} -> {main_file(m)} MiB, files after {m['files_after_MiB']}")


SMALL = bool(os.environ.get('SMALL'))   # a rehearsal of the large case with a small project: shows that every step runs, the numbers do not count
BIG, CLASS, CLASS_FILE, SOURCES, NUMBERS = (('hono', 'HonoRequest', 'src/request.ts', r'src/[\w/.-]+\.tsx?', 'src/utils/mime.ts') if SMALL else
                                            ('vscode', 'CodeEditorWidget', 'src/**/codeEditorWidget.ts', r'src/vs/[\w/.-]+\.ts', 'src/vs/base/common/numbers.ts'))
BREAK = bool(os.environ.get('BREAK'))   # one question that can never be answered right: the run has to turn red


def big_box(name):
    b = Box(name, [BIG])
    b.must = [BIG]
    (b.home / '.gortex').mkdir()
    (b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {b.path(BIG)}\n    name: {BIG}\n')
    return b


def usages(b, file, when, tag):
    """what find_usages answers now, and which of its files really contain the name (whole word, anywhere in the text, so also in comments)"""
    repo, out = b.path(BIG), {}
    r = b.sh(f'git grep -lwI {CLASS}', cwd=repo, timeout=120)
    real = set(r.out.split())
    for key, more in (('as asked', {}), ('with min_tier text_matched', {'min_tier': 'text_matched'})):
        r = b.call('find_usages', {'id': f'{BIG}/{file}::{CLASS}', 'limit': 0, **more}, repo, timeout=120)
        try:
            j = json.loads(r.out)
        except ValueError:
            out[key] = short(r, 300)
            continue
        e = [x for x in j.get('edges') or [] if isinstance(x, dict)]
        kinds = collections.Counter(f"{x.get('kind')}/{x.get('origin') or x.get('tier') or '-'}" for x in e)
        files = {re.sub(rf'^{BIG}/', '', x.get('from', '')).split('::')[0] for x in e}
        wrong, missing = sorted(files - real), sorted(real - files - {file})
        out[key] = {'links': len(e), 'files': len(files), 'files without the name': len(wrong), 'files with the name that are missing': len(missing), 'kinds': dict(kinds.most_common(12)), 'summary': j.get('usage_summary'),
                    **{k: j[k] for k in ('heuristic_suppressed', 'text_matched_suppressed', 'name_only_candidates', 'total_edges', 'truncated', 'caveat', 'warming') if k in j}}
        say(f'USAGES {tag} | {when} | {key}: {len(files)} files, {len(wrong)} of them without the name, {len(missing)} files with the name are missing (of {len(real)} files with the name)')
        print('      ', json.dumps(out[key])[:900])
        print('       without the name:', wrong[:6], '| missing:', missing[:6], flush=True)
    return out


def big(b, tag, patience, enough=None, **extra):
    """start the installed version on the present store and ask three questions again and again, until each has its first right answer"""
    repo, had = b.path(BIG), b.files()
    file = str(next(repo.glob(CLASS_FILE)).relative_to(repo))
    ask3 = {'search_symbols': ({'query': CLASS, 'limit': 10}, lambda t: f'::{CLASS}' in t), 'find_usages': ({'id': f'{BIG}/{file}::{CLASS}', 'limit': 500}, lambda t: len(set(re.findall(SOURCES, t))) > 1),
            'read_file': ({'path': file}, lambda t: f'class {CLASS}' in t and not BREAK)}
    size = lambda t: len(set(re.findall(SOURCES, t)))
    d = Daemon(b, tag, **extra)
    SEEN.append(d)
    if d.r.rc:
        d.quit = True
        raise Fail(f'{tag}: the daemon did not start: {short(d.r, 600)}')
    status_at, refused, during = None, None, []

    def ask_status():
        nonlocal status_at, refused
        if status_at is None:
            st = b.sh('gortex daemon status', timeout=60)
            if st.rc:
                refused = refused or f'{d.at()} s: {short(st, 100)}'
                p = re.search(r'migrating schema v\d+ \(.*?\): (.*?), (\d+)%', re.sub(r'\s+', ' ', st.err + st.out))
                if p:
                    during.append((d.at(), int(p[2]), p[1]))
            else:
                status_at = d.at()
    ask_status()
    m = Mcp(b, 'claude-code', repo)

    short_name = {'search_symbols': ('search', {'operation': 'symbols', 'query': CLASS, 'options': {'limit': 10}}), 'read_file': ('read', {'operation': 'file', 'target': {'file': file}}),
                  'find_usages': ('relations', {'operation': 'usages', 'target': {'symbol': f'{BIG}/{file}::{CLASS}'}, 'options': {'limit': 500}})}

    def session(tool, args):
        bad, t = m.tool(*short_name[tool], 90)
        return not bad, t

    def command(tool, args):
        r = b.call(tool, args, repo, timeout=90)
        return not r.rc, r.out if not r.rc else r.err or r.out
    ways = {'session': session, 'command line': command}
    got, rows, said = {}, {}, collections.OrderedDict()
    done, looked = None, 0
    while len(got) < 6 and not (enough and enough(d)) and d.at() < patience and d.alive() and not (done and d.at() - done > 60):
        ask_status()
        if d.at() - looked > 15:   # all work is done, but a question is still not answered: do not wait for ever
            looked = d.at()
            try:
                j = json.loads(b.sh('gortex daemon status --format json', timeout=60).out)
            except ValueError:
                j = {}
            done = (done or d.at()) if j.get('ready') and j.get('enrichment_complete') else None
        for way, ask_it in ways.items():
            for tool, (args, right) in ask3.items():
                if (way, tool) in got:
                    continue
                asked = d.at()
                fine, t = ask_it(tool, args)
                if fine and '"error_code"' not in t[:600] and right(t):
                    got[way, tool], rows[way, tool] = d.at(), size(t)
                    say(f'FIRST {tag} | {way}: {tool}: right answer after {d.at()} s ({size(t)} files named)')
                    if (way, tool) == ('command line', 'find_usages'):
                        usages(b, file, f'first answer, {d.at():.0f} s', tag)
                    continue
                code = (re.search(r'(repo_loading|repo_rebuilding|repo_not_tracked|repo_unavailable|family_pending)', t) or re.search(r'"error_code":\s*"(\w+)"', t) or ['', 'no error code'])[1]
                phase = (re.search(r'"phase":\s*"(\w+)"', t) or re.search(r'phase[ :=]+(\w+)', t) or ['', '-'])[1]
                k = (way, tool, code, phase)
                x = said.setdefault(k, [asked, asked, 0, re.sub(r'\s+', ' ', t)[:420], ''])
                if way == 'session' and code in ('repo_not_tracked', 'no error code') and x[2] > 40 and ('command line', tool) in got:
                    raise Fail(f'{tool} gets no real answer in the session, but on the command line: {t[:300]}')
                x[1], x[2], x[4] = d.at(), x[2] + 1, (re.search(r'"percent":\s*(\d+)', t) or ['', ''])[1]
        time.sleep(.3 if d.at() < 60 else 2)
    m.close()
    ask_status()
    if enough:
        print(f'ANSWERS {tag}: {len(got)} of 6 first right answers, the last after {max(got.values(), default=0)} s', flush=True)
        return d
    if refused:
        say(f'STATUS {tag}: `gortex daemon status` was refused first ({refused}), first answer after {status_at} s')
    if status_at is None:
        red(f'{tag}: gortex daemon status got no answer: {refused}')
    if tag == 'upgrade':
        print(f'STATUS {tag}: {len(during)} answers with a percentage during the rewrite: ' + ' | '.join(f'{a} s: {t}, {p}%' for a, p, t in during[::max(1, len(during) // 12)][:13]), flush=True)
        if len({p for _, p, _ in during}) < 3 and not SMALL:
            red('gortex daemon status does not show how far the rewrite is')
    for (way, tool, code, phase), (a, z, n, text, percent) in said.items():
        print(f'REFUSED {tag} | {way}: {tool}: {code}, phase {phase}: {a:.0f} to {z:.0f} s, {n} times' + (f', percent at the end {percent}' if percent else ''))
    shown = set()
    for (way, tool, code, phase), x in said.items():
        if (code, phase) not in shown:
            shown.add((code, phase))
            print(f'      text of {code}, phase {phase}: {x[3]}')
    sys.stdout.flush()
    s = d.settle(tag, limit=patience)
    say('ids in the store:', one(b.store, f"SELECT id, kind FROM nodes WHERE view_gen = 0 AND name = '{CLASS}' LIMIT 5"))
    later = {}
    for tool, (args, right) in ask3.items():
        fine, t = command(tool, args)
        later[tool] = size(t) if fine else short(R(1, '', t, 0), 120)
    usages(b, file, 'all work done', tag)
    parts, busy = collections.Counter(), collections.Counter()
    for _, msg, j in d.events():
        if msg == 'indexer: reconcile phase complete':
            parts[j.get('phase')] += float(j.get('elapsed') or 0)
            busy[j.get('phase')] += 1
    say(f'READ AGAIN {tag}:', ', '.join(f'{k} {v:.1f} s in {busy[k]} parts' for k, v in parts.most_common(14)) or 'no such lines in the log')
    t = d.timeline()
    d.m = {'files_before_MiB': had, 'peak_disk_schema_MiB': d.disk_until(t.get('schema_done_at', 0) + 1), 'status_answers_s': status_at, 'first_right_answer_s': {f'{w}: {k}': v for (w, k), v in got.items()}, 'files_named_first': {f'{w}: {k}': v for (w, k), v in rows.items()}, 'files_named_when_ready': later,
           'ready_s': s.get('ready_at', s), 'ready_parts_s': s.get('parts'), **t}
    show(f'TIMES {tag}:', d.m)
    for sec, msg, j in d.events():   # the steps of the start
        if msg.startswith('daemon: ') and not re.search(r'cache|socket|cap$|serving', msg):
            say(f'   log {sec:8.1f}', msg, json.dumps({k: v for k, v in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'stacktrace')})[:220])
    for way in ways:
        for tool in ask3:
            if (way, tool) not in got:
                red(f'{tag}: {way}: {tool} got no right answer in {d.at():.0f} s')
    long_steps(d, tag)
    m = end(d)
    show(f'NUMBERS {tag}:', {'text': brief(m)})
    return m


def long_steps(d, tag, n=12):
    """the longest steps of this start, and the whole log of the daemon, so that a later question needs no new run"""
    mine = [(s, m, j) for s, m, j in d.events() if s >= 0]
    took = sorted(((float(j['elapsed']), s, m, j) for s, m, j in mine if isinstance(j.get('elapsed'), (int, float)) and j['elapsed'] >= .01), key=lambda x: -x[0])
    for e, s, m, j in took[:n]:
        print(f'STEP {tag}: {e:7.1f} s, ends at {s:7.1f} s: {m}', json.dumps({k: v for k, v in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'stacktrace', 'elapsed')})[:200])
    for s, m, j in mine:
        if re.search(r'semantic|enrichment|tstypes', m):
            print(f'CHECK {tag}: {s:7.1f} s: {m}', json.dumps({k: v for k, v in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'stacktrace')})[:300])
    text = '\n'.join(json.dumps([s, m, {k: v for k, v in j.items() if k not in ('ts', 'msg', 'stacktrace')}]) for s, m, j in mine)
    packed = base64.b64encode(gzip.compress(text.encode(), 9)).decode()
    name = re.sub(r'\W+', '-', tag)
    print(f'WHOLE LOG {tag}: {len(mine)} lines, {len(packed)} characters packed')
    if len(packed) < 3_000_000:
        for i in range(0, len(packed), 6000):
            print(f'PACKED {name} {packed[i:i + 6000]}')
    sys.stdout.flush()


END_OF_CASES

cat > $U/t/run.py <<'END_OF_RUN'
import itertools, statistics, traceback
import cases
from lib import *

PART = int(os.environ['PART'])
SMALL = cases.SMALL
NAME = {'old': 'v0.64.14', 'mid': 'f89a494e6', 'last': 'last'}
ALL = list(itertools.permutations(NAME))
back = lambda o: tuple(reversed(o))
def plan(part):
    """all six orders on every machine; the two rounds that decide have an order and its reverse, on three machines all six"""
    first = [ALL[0], ALL[2], ALL[3]][(part - 1) % 3]
    rest = [o for o in ALL if o not in (first, back(first))]
    return [first, back(first)] + [o for a in rest if a < back(a) for o in (a, back(a))]
RELEASED = 'indexer: memory envelope released'
VALUES, ENDS = [], {}   # ENDS: the highest value when the memory was released, and at the end
GC = re.compile(r'^gc (\d+) @([\d.]+)s .*?, (\d+)->(\d+)->(\d+) MB, (\d+) MB goal')


def box():
    shutil.rmtree(W / 'x', ignore_errors=True)
    b = cases.big_box('x')
    with open(b.path(cases.BIG) / cases.NUMBERS, 'a') as f:   # the same change as in the check of a large upgrade
        f.write('\nexport function upcheck0x() { return 0; }\n')
    b.git(b.path(cases.BIG), 'commit', '-qam', 'a function to rename')
    return b


def released(d, more=15):
    """has the index given its memory back, and is that a little while ago? Looks into the log every two seconds at most."""
    if d.at() - getattr(d, 'looked', -9) < 2:
        return False
    d.looked = d.at()
    at = [s for s, m, _ in d.events() if m == RELEASED]
    return bool(at) and d.at() > at[-1] + more


def until_released(d, limit=900):
    """look at the status as the other check does, until the index has given its memory back, and a little longer"""
    end = d.at() + limit
    while d.at() < end:
        if not d.alive():
            d.lost('while the index ran')
            raise Fail('the daemon is gone')
        d.why_not()
        if released(d):
            return
        time.sleep(2.5)
    raise Fail('the log does not say that the memory of the index is released')


def collections_of(d):
    """[(seconds, heap at the start of a collection, at its end, alive, goal)] in MB, from the lines of the Go runtime"""
    out = []
    for f in sorted(d.b.cache.glob('daemon*.log*')):
        for l in f.read_text(errors='replace').splitlines():
            g = GC.match(l)
            if g:
                out.append((float(g[2]), int(g[3]), int(g[4]), int(g[5]), int(g[6])))
    return sorted(out)


STEPS = (('a', 'reading the files'), ('b', 'collection before writing'), ('c', 'writing symbols and links'), ('d', 'after the links are written'), ('e', 'after the index'))


def steps_of(events):
    """when each step of the index began, by the lines of the log"""
    s = {}
    for at, m, j in events:
        k = {'indexer: memory envelope admitted': 'a', 'indexer: drain start (shadow → disk)': 'b', RELEASED: 'e'}.get(m)
        if m == 'indexer: released heap during large shadow drain':
            k = {'before_drain': 'c', 'after_edge_rows': 'd'}.get(j.get('trigger'))
        if k:
            s.setdefault(k, at)
    return s


def step_at(s, t):
    name = 'before the index'
    for k, n in STEPS:
        if k in s and t >= s[k]:
            name = n
    return name


def report(d, who, round_, place, way, until):
    ev, top = d.events(), max(m[2] for m in d.mem)
    at = next(m[0] for m in d.mem if m[2] >= top - 2**20)
    steps = steps_of(ev)
    name = step_at(steps, at)
    rel = next((j.get('process_memory') or {} for s, m, j in ev if m == RELEASED), {})
    gc = collections_of(d)
    by_step = {}
    for t, now, _, _ in d.mem:
        n = step_at(steps, t)
        by_step[n] = max(by_step.get(n, 0), now)
    before = [g for g in gc if g[0] <= at + .5][-3:]
    v = {'part': PART, 'round': round_, 'place': place, 'program': NAME[who], 'way': way, 'until': until, 'peak_MiB': mib(top), 'helpers_MiB': mib(d.peak['helpers']), 'peak_at_s': at, 'peak_in': name,
         'highest_in_each_step_MiB': {k: mib(x) for k, x in by_step.items()}, 'released_at_s': steps.get('e'), 'peak_when_released_MiB': mib(rel.get('peak_rss_bytes', 0)), 'go_total_when_released_MiB': mib(rel.get('go_total_bytes', 0)),
         'collections': len(gc), 'last_collections_before_the_peak_s_start_end_alive_goal_MB': before, 'most_alive_MB': max((g[3] for g in gc), default=None)}
    print('VALUE ' + json.dumps(v), flush=True)
    for s, m, j in ev:
        if 'heap_inuse_before' in j and 'shadow drain' in m:
            print(f'   HEAP {NAME[who]} round {round_}: {s} s {j.get("trigger")}: in use {mib(j["heap_inuse_before"])} -> {mib(j["heap_inuse_after"])}, kept by Go {mib(j["go_retained_before"])} -> {mib(j["go_retained_after"])} MiB')
        if m == 'daemon: standing memory limit applied':
            print(f'   LIMIT {NAME[who]} round {round_}: {j.get("bytes")} bytes, {j.get("source")}')
    print(f'   GC {NAME[who]} round {round_}: ' + ' '.join(f'{a}:{b}>{c}>{e}/{g}' for a, b, c, e, g in gc if a <= (steps.get('e') or 1e9) + 5))
    curve, last = [], -9
    for t, now, _, _ in d.mem:
        if t - last >= (1 if SMALL else 3):
            curve.append(f'{t:.0f}:{now >> 20}')
            last = t
    print(f'   CURVE {NAME[who]} round {round_}: ' + ' '.join(curve[:140]), flush=True)
    ENDS[NAME[who], round_] = (mib(rel.get('peak_rss_bytes', 0)), mib(top))
    ok = steps.get('e') is not None and top > 0 and len(gc) > 0
    if not ok:
        red(f'round {round_}, {NAME[who]}: a part of the numbers is missing: released {steps.get("e")}, {len(gc)} collections, highest {top}')
    VALUES.append(v)


def index(who, round_, place, asked, whole=False):
    say(f'---- round {round_}, place {place}: {NAME[who]}, ' + ('with questions' if asked else 'without questions') + (', until all work is done' if whole else ''))
    b = box()
    b.install(who)
    tag = f'{NAME[who]} round {round_}'
    try:
        if asked:
            m = cases.big(b, tag, 3000 if whole else 900, enough=None if whole else released, GODEBUG='gctrace=1')
            d = cases.SEEN[-1]
            if whole:
                report(d, who, round_, place, 'with questions', f'all work done after {m["ready_s"]} s')
                return
        else:
            d = Daemon(b, tag, GODEBUG='gctrace=1')
            cases.SEEN.append(d)
            if d.r.rc:
                d.quit = True
                raise Fail(f'{tag}: the daemon did not start: {short(d.r, 600)}')
        until_released(d)
        d.stop(kill=True)
        report(d, who, round_, place, 'with questions' if asked else 'without questions', 'the index has released its memory')
    finally:
        for d in cases.SEEN:
            d.quit = d.over = True
        quit_all()
        shutil.rmtree(b.d, ignore_errors=True)


threading.Thread(target=lambda: (time.sleep(max(1, left())), print('RED the time is over', flush=True), os._exit(1)), daemon=True).start()
for p in (1, 2, 3):
    print(f'PLAN part {p}:', ' | '.join(' '.join(NAME[w] for w in o) for o in plan(p)))
assert all(sorted(plan(p)) == sorted(ALL) for p in (1, 2, 3)) and sorted(o for p in (1, 2, 3) for o in plan(p)[:2]) == sorted(ALL)
rounds = plan(PART)
if SMALL:
    rounds = rounds[:3]
took = []
for n, order in enumerate(rounds, 1):
    if n > 2 and left() < 3.4 * max(took) + (0 if SMALL else 35 * 60):   # keep the time for the last index
        say(f'round {n} left out, {left() / 60:.0f} minutes are left')
        break
    for place, who in enumerate(order, 1):
        t = time.time()
        try:
            index(who, n, place, asked=n < 3)
        except Exception as e:
            print(''.join(traceback.format_exception(e))[-2500:], flush=True)
            red(f'round {n}, {NAME[who]}: {type(e).__name__}: {str(e)[:300]}')
        took.append(time.time() - t)
if SMALL or left() > 30 * 60:
    try:
        index('last', 7, 1, asked=True, whole=True)
    except Exception as e:
        print(''.join(traceback.format_exception(e))[-2500:], flush=True)
        red(f'the whole index: {type(e).__name__}: {str(e)[:300]}')
else:
    say(f'no time for the whole index, {left() / 60:.0f} minutes are left')
print('\n================ summary')
for v in VALUES:
    print(f"{v['part']} | {v['round']} | {v['place']} | {v['program']:9} | {v['way']:17} | {v['peak_MiB']:7} MiB | helpers {v['helpers_MiB']} | at {v['peak_at_s']} s, {v['peak_in']} | {v['until']}")
def pairs(a, b, rs):
    get = lambda w, r_: next((v['peak_MiB'] for v in VALUES if v['program'] == NAME[w] and v['round'] == r_), None)
    return [round(get(a, r_) / get(b, r_), 3) for r_ in rs if get(a, r_) and get(b, r_)]
for title, rs in (('DECIDES rounds 1 and 2', (1, 2)), ('INFORMATION rounds 3 to 6', (3, 4, 5, 6))):
    for a, b in (('last', 'old'), ('mid', 'old'), ('last', 'mid')):
        x = pairs(a, b, rs)
        print(f'RATIO {title}: {NAME[a]} / {NAME[b]}: {x}' + (f', median {statistics.median(x):.3f}' if x else ''))
want = 6 if not SMALL else 9
n = sum(v['round'] in ((1, 2) if not SMALL else (1, 2, 3)) for v in VALUES)
if n < want:
    red(f'only {n} of {want} values')
for (who, n), (then, end) in ENDS.items():
    if n == 7:
        print(f'GUARD the whole index of {who}: {then} MiB when the memory was released, {end} MiB at the end: ' + ('ok' if then and end <= then + 5 else 'LATER WORK NEEDS MORE, the shorter ones do not count'))
print('RESULT RED: ' + '; '.join(BAD[:8]) if BAD else f'RESULT GREEN: {len(VALUES)} values', flush=True)
os._exit(1 if BAD else 0)
END_OF_RUN

step "measure${SMALL:+, rehearsal with a small project}"
python3 $U/t/run.py 2>&1 | tee $U/out.txt
rc=${PIPESTATUS[0]}
step "end"
grep -q '^RESULT GREEN' $U/out.txt || rc=1
exit $rc
