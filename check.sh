#!/bin/bash
# Which questions to find_usages and get_callers get no answer in a linked worktree from the release branch (R) or main (M), but one from v0.64.14 (V), while nothing is saved?
# The questions are the 250 of the test with saves: symbols from the index of the main checkout, which is on an older tag of the project than the worktree.
# For each question without an answer twice in one of the versions: the whole answer of every version in the worktree and in the main checkout, whether the files
# of the two have the symbol, and whether the places that are named in the worktree exist there.
# Rule, fixed before the run: a symbol that the worktree does not have may be without an answer; one that it has may not.
set -uo pipefail
MINUTES=${MINUTES:-120}
export UP_END=$(($(date +%s) + MINUTES * 60)) PART=${PART:-1}
fail() { echo "RESULT: FAIL, $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"
go version; python3 -c 'import sqlite3, sys; print("python", sys.version.split()[0], "sqlite", sqlite3.sqlite_version)'
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin $U/src $U/w

step "build the three commits"
git fetch -q --no-tags origin "refs/tags/v0.64.14:refs/tags/v0.64.14" 2> /dev/null
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
for x in "M e48381facc228be0ab255d34eb882c8a4778cf33 0.64.15" "R b4f7f96e3444a23d35b4d7255b944dfc4207737b 0.64.15" "V 9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 0.64.14"; do
  set -- $x; mkdir -p $U/bin/$1
  git worktree add -q --detach $U/w/$1 "$2" || fail "no checkout of $1"
  (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$3 -X main.commit=${2:0:9}" -o $U/bin/$1/gortex ./cmd/gortex/) 2> $U/build.txt || { tail -20 $U/build.txt; fail "the build of $1 failed"; }
  echo "$1: $(HOME=$U/t $U/bin/$1/gortex version 2>&1 | head -1), built from $2, sha256 $(sha256sum < $U/bin/$1/gortex | cut -c1-16)"
done

step "the project"
G="git -c user.name=t -c user.email=t@example.invalid -c gc.auto=0"
# <folder> <repository> <tag of the main checkout> <its commit> <tag of the worktree> <its commit>
clone() {
  git clone -q "https://github.com/$2" $U/src/$1 2> /dev/null || fail "no clone of $1"
  cd $U/src/$1
  [ "$(git rev-parse "$3^{commit}")" = "$4" ] && [ "$(git rev-parse "$5^{commit}")" = "$6" ] || fail "$3 or $5 of $1 is another commit"
  for x in "main $3" "work $5"; do
    set -- $x
    git checkout -q -B $1 "$2" && add && $G add -A && $G commit -qm "functions to change" || fail "no commit on $1"
  done
  git checkout -q main
}
if [ "$PART" = 1 ]; then
  add() {
    printf '\nfunc upcheck0x() int { return 0 }\n' >> options.go
    printf '\nfunc (log *Logger) upcheckLevel() int { return 0 }\n' >> logger.go
    cat >> global.go <<'END'

func upcheckUse(log *Logger) int { return log.upcheckLevel() + upcheck0x() }

func upcheckOpen() int {
	box := upcheckBox{value: 1}
	box.grow(2)
	return box.size() + box.value
}
END
    cat > upcheck_box.go <<'END'
package zap

type upcheckBox struct{ value int }

func (b upcheckBox) size() int { return b.value }

func (b upcheckBox) grow(by int) upcheckBox { return upcheckBox{value: b.size() + by} }
END
    printf 'package zap\n\nfunc upcheckLid() int { return 1 }\n' > upcheck_lid.go
  }
  clone zap uber-go/zap v1.24.0 a55bdc32f526699c3b4cc51a2cc97e944d02fbbf v1.27.0 fcf8ee58669e358bbd6460bef5c2ee7a53c0803a
  for b in work main; do
    git checkout -q $b
    GOMODCACHE=$U/gomod GOFLAGS=-modcacherw go mod download || fail "no modules"
    GOMODCACHE=$U/gomod GOCACHE=$U/gocache go vet . || fail "the changed project does not compile on $b"
  done
elif [ "$PART" = 2 ]; then
  add() {
    printf '\n\ndef upcheck1x():\n    return 0\n' >> src/click/core.py
    cat > src/click/upcheck_base.py <<'END'
class Base:
    def shared(self):
        return 1

    @classmethod
    def build(cls):
        return cls()
END
    printf 'def other():\n    return 1\n' > src/click/upcheck_moved.py
    for x in a b; do cat > src/click/upcheck_$x.py <<'END'
from .upcheck_base import Base


class Node(Base):
    @classmethod
    def make(cls, value):
        return cls.clean(value)

    @classmethod
    def clean(cls, value):
        return value

    def run(self):
        return self.step() + self.shared()

    def step(self):
        return 0
END
    done
    cat > src/click/upcheck_box.py <<'END'
class Carton:
    def __init__(self, value):
        self.value = value

    def size(self):
        return self.value

    def grow(self, by):
        return Carton(self.size() + by)
END
    printf 'def lid():\n    return 1\n' > src/click/upcheck_lid.py
    cat > src/click/upcheck_use.py <<'END'
from .upcheck_a import Node as First
from .upcheck_b import Node as Second
from .upcheck_box import Carton


def use():
    return First().run() + Second().run()


def use_box():
    box = Carton(1)
    box.grow(2)
    return box.size()
END
  }
  clone click pallets/click 8.1.3 9c6f4c8e1bb8670ce827c98559f57f6ee5935cd0 8.1.7 874ca2bc1c30d93a4ac6e36a15ed685eafe89097
  for b in work main; do
    git checkout -q $b
    PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=src python3 -W ignore -c 'from click.upcheck_use import use, use_box; assert use() == 2 and use_box() == 1' || fail "the changed project does not run on $b"
  done
fi
echo "$(basename "$PWD"): $(git ls-files | wc -l) files, $(git diff --name-only main work | wc -l) of them different in the worktree's commit"
cd - > /dev/null

cat > $U/t/lib.py <<'END_OF_LIB'
"""Shared parts of the upgrade test: a home folder per case, a daemon that is measured, comparison of two stores.

READY means all of this in every look for HOLD seconds:
  status     `gortex daemon status` says ready and enrichment_complete, nothing is loading, rebuilding or still owed
  repos      `gortex repos --json` lists no outstanding work
  worktrees  every linked worktree has a ready view (each one is asked a question, because a view is built when it is used)
  cpu        the daemon uses less than a quarter of one processor
Not getting ready in time is a result, not an error of the test."""
import collections, hashlib, json, os, pathlib, queue, re, shutil, sqlite3, subprocess, sys, threading, time

P = pathlib.Path
Counter = collections.Counter
W = P(os.environ['UPW'])
SRC, BIN = W / 'src', W / 'bin'
END = float(os.environ['UP_END'])
GOBIN = os.environ['UP_GOBIN']
SYSPATH = '/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin'
R = collections.namedtuple('R', 'rc out err s')


class Fail(Exception):
    pass


def say(*a):
    print(time.strftime('%T'), *a, flush=True)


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
        return self.run(['bash', '-c', cmd], **k)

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
        self.older, self.frames, self.copied, self.salts = 0, 0, 0, None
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
                # The head of the log's index, there twice: the frames in the log, which begin again at 0 with other salts, and how many of them are copied into the store.
                h = open(f'{self.b.store}-shm', 'rb').read(100)
                if h[:48] == h[48:96]:
                    if h[32:40] != self.salts:
                        self.older, self.salts = self.older + self.frames, h[32:40]
                    self.frames, self.copied = int.from_bytes(h[16:20], 'little'), int.from_bytes(h[96:100], 'little')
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
            time.sleep(.2)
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

        def walk(o, path, into):
            if isinstance(o, dict):
                for k, v in o.items():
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
# Only tables that say which layers and contract records there are. The links are not read, so their layout does not matter.

def ro(path):
    return sqlite3.connect(f'{P(path).resolve().as_uri()}?mode=ro', uri=True, timeout=20)


def one(path, sql, *a):
    c = ro(path)
    try:
        return c.execute(sql, a).fetchall()
    finally:
        c.close()

class Mcp:
    """A small MCP client over `gortex mcp`"""

    def __init__(self, box, client, cwd, **extra):
        self.err = open(box.d / 'tmp' / f'mcp-{time.monotonic_ns()}.err', 'w+')
        self.p = subprocess.Popen(['bash', '-c', 'gortex mcp; exit $?'], cwd=cwd, env=box.env(**extra), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err, text=True, bufsize=1)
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
        """(is it an error, text)"""
        m = self.ask('tools/call', {'name': name, 'arguments': args}, timeout)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        t = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')
        return bool(r.get('isError')), t or json.dumps(r.get('structuredContent', r))

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.seek(0)
        return self.err.read()
END_OF_LIB

cat > $U/t/questions.py <<'END_OF_QUESTIONS'
"""What is said at the top of the script."""
import random, statistics, traceback
from lib import *

VERSIONS = {'M': 'main', 'R': 'the release branch', 'V': 'v0.64.14'}
REPO, LANGUAGE = {'1': ('zap', 'Go'), '2': ('click', 'Python')}[os.environ['PART']]
SMALL = os.environ.get('SHORT')   # to test this script itself
ROUNDS, QUESTIONS = (2, 40) if SMALL else (20, 250)
GAPS = (1.0, .3) if SMALL else (1.0, .3, 1.5, .3, 1.0, .6, 1.5, 1.5)   # seconds from each save to the next one, and after the last one
PHASES, TOOLS = ('saves', 'at rest'), ('find_usages', 'get_callers')
if REPO == 'zap':
    ASK, SAVES = 'upcheck0x', [('options.go', 'func upcheck0x() int { return %d }'), ('logger.go', 'func (log *Logger) upcheckLevel() int { return %d }')]
else:
    ASK, SAVES = 'upcheck1x', [('src/click/core.py', 'def upcheck1x():\n    return %d\n'), ('src/click/upcheck_a.py', 'def step(self):\n        return %d\n')]
BARRIER, LOCK, JOBS = threading.Barrier(len(VERSIONS)), threading.Lock(), {}
SAID, FOLDERS = {}, {}
COUNT, CASES, TIMES = Counter(), [], {v: {} for v in VERSIONS}


def used(d):
    """processor time of the daemon and of the programs that it has started"""
    total = d.cpu()
    for k in d.children():
        try:
            total += sum(map(int, P(f'/proc/{k}/stat').read_text().rsplit(')', 1)[1].split()[11:13])) / os.sysconf('SC_CLK_TCK')
        except (OSError, IndexError):
            pass
    return total


def rest(d, limit=900, hold=15):
    """waits until the daemon needs less than 0.15 seconds of processor time per second for so long, and nothing is pending"""
    start, last, okay, calm, why = time.time(), used(d), 0, 0, ''
    while time.time() - start < limit:
        time.sleep(1)
        if not d.alive():
            raise Fail(f'{d.tag}: the daemon is gone')
        now = used(d)
        still, last = now - last < .15, now
        okay, calm = okay + 1 if still else 0, calm + 1 if still else 0
        if okay >= hold:
            why = '; '.join(x for v in d.why_not().values() for x in v)
            if why and calm >= 60:
                say(f'{d.tag}: quiet for a minute, but it still says: {why[:300]}')
            if not why or calm >= 60:
                return
            okay = hold - 5
    raise Fail(f'{d.tag}: not at rest after {limit} s: {why[:400] or "it is still working"}')


def indexed(b):
    try:
        return one(b.store, 'SELECT count(*) FROM (SELECT 1 FROM edges WHERE view_gen = 0 LIMIT 1000)')[0][0] == 1000
    except sqlite3.Error:
        return False


def start(name, version, tree=None):
    """a daemon with a home of its own that knows the project, or the project with the files of this folder"""
    b = Box(name, [REPO])
    (b.home / '.gortex').mkdir()
    (b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {b.path(REPO)}\n    name: {REPO}\n    workspace: demo\n')
    if tree:
        for x in b.path(REPO).iterdir():
            if x.name != '.git':
                shutil.rmtree(x) if x.is_dir() and not x.is_symlink() else x.unlink()
        shutil.copytree(tree, b.path(REPO), dirs_exist_ok=True, symlinks=True)
        b.git(b.path(REPO), 'add', '-A')
        if b.git(b.path(REPO), 'status', '--porcelain'):
            b.git(b.path(REPO), 'commit', '-qm', 'the files of this step')
    b.install(version)
    d = Daemon(b, name)
    if d.r.rc:
        raise Fail(f'{name} did not start: {short(d.r, 600)}')
    rest(d, 900)
    t, said = time.time(), ''
    while not indexed(b):
        if time.time() - t > 600:
            raise Fail(f'{name}: the project has no index: {said}')
        said = short(b.sh(f'gortex track {b.path(REPO)}', timeout=600))
        time.sleep(2)
    rest(d, 900)
    return b, d


def based(b, root):
    """empty if this worktree is served from a layer over a finished base"""
    try:
        got = one(b.store, 'SELECT r.state, coalesce(g.base_generation_id, 0), coalesce((SELECT max(d.active_generation_id) FROM dedicated_graphs d WHERE d.family_id = c.family_id), 0) '
                  'FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id WHERE c.root_path = ?', str(root))
    except sqlite3.Error as e:
        return f'no look into the store, {e}'
    if not got:
        return 'no layer yet'
    state, over, base = got[0]
    return '' if base and (state, over) == ('active', base) else f'{state}, layer over {over or "the main checkout"}, finished base {base or "none"}'


def change(m, root, file, old, new):
    bad, text = m.tool('edit_file', {'path': str(root / file), 'old_string': old, 'new_string': new}, 180)
    if bad or new not in (root / file).read_text():
        raise Fail(f'the save of {file} was refused: {text[:400]}')


def choose(b):
    """[(tool, symbol)]: the questions, from the project's own symbols that have users in the index of v0.64.14"""
    rnd = random.Random(20261225)
    used_by = one(b.store, "SELECT to_id, count(*), sum(kind = 'calls') FROM edges WHERE view_gen = 0 AND kind IN ('calls', 'references', 'reads', 'writes', 'instantiates', 'typed_as') GROUP BY to_id")
    some = sorted((t, calls) for t, n, calls in used_by if t.startswith(REPO + '/') and '::' in t and 'unresolved::' not in t and '#' not in t)
    rnd.shuffle(some)
    first = QUESTIONS * 3 // 5
    jobs = [('find_usages', t) for t, calls in some[:first]] + [('get_callers', t) for t, calls in some if calls][:QUESTIONS - first]
    rnd.shuffle(jobs)
    return jobs


def no_answer(bad, text):
    if bad:
        return True
    try:
        o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
        return 'error_code' in o or 'edges' not in o
    except (ValueError, TypeError):
        return True


def arguments(tool, symbol):
    return {'id': symbol, 'max_bytes': 0, 'format': 'json', **({'depth': 1, 'limit': 5000} if tool == 'get_callers' else {'limit': 0})}


def busy(v, b, m, root, jobs, i, number):
    """one round of saves while two readers ask without a pause"""
    lock, broken, begin = threading.Lock(), [], time.time()
    now = {'save': -1, 'n': 0, 'at': begin, 'end': False}
    readers = [Mcp(b, 'questions-test', root, GORTEX_TOOLS='full') for _ in range(2)]

    def work(r):
        asked = 0
        try:
            while True:
                with lock:
                    if now['end']:
                        return
                    save, n, saved = now['save'], now['n'], now['at']
                    now['n'] += 1
                tool, symbol = j = jobs[((i * len(GAPS) + save + 1) * 37 + n) % len(jobs)]
                asked, at = asked + 1, time.time()
                bad, text = r.tool(tool, arguments(tool, symbol))
                took, missing = time.time() - at, no_answer(bad, text)
                again = ('no answer either' if no_answer(*r.tool(tool, arguments(tool, symbol))) else 'answered') if missing else ''
                with LOCK:
                    COUNT[v, 'saves', tool] += 1
                    TIMES[v][i, save, n] = (tool, at - saved, took, not missing)
                    if missing:
                        CASES.append((v, i + 1, 'saves', at - saved, at - begin, asked, took, j, text, again))
        except Exception as e:
            broken.append(f'{type(e).__name__}: {e}')
    threads = [threading.Thread(target=work, args=(r,), daemon=True) for r in readers]
    BARRIER.wait(1200)
    for t in threads:
        t.start()
    time.sleep(.5)
    for k, gap in enumerate(GAPS):
        file, form = SAVES[k % 2]
        change(m, root, file, form % number[k % 2], form % (number[k % 2] + 1))
        number[k % 2] += 1
        with lock:
            now.update(save=k, n=0, at=time.time())
        time.sleep(gap)
    with lock:
        now['end'] = True
    for t in threads:
        t.join(200)
    for r in readers:
        r.close()
    if broken or any(t.is_alive() for t in threads):
        raise Fail(f'a reader stopped: {broken or "no end"}')


def ask(b, cwd, jobs, note=None):
    """asks every question once; note(when, how long, number in this session, question, text, second answer) for each one without an answer"""
    todo, lock, begin, failed = iter(jobs), threading.Lock(), time.time(), []

    def work():
        m, n = Mcp(b, 'questions-test', cwd, GORTEX_TOOLS='full'), 0
        try:
            while True:
                with lock:
                    j = next(todo, None)
                if j is None:
                    return
                tool, i = j
                args = arguments(tool, i)
                n, at = n + 1, time.time()
                bad, text = m.tool(tool, args)
                if no_answer(bad, text):
                    took = time.time() - at
                    again = 'no answer either' if no_answer(*m.tool(tool, args)) else 'answered'
                    failed.append(j)
                    if note:
                        note(at, took, n, j, text, again)
        finally:
            m.close()
    threads = [threading.Thread(target=work, daemon=True) for _ in range(2)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return failed, time.time() - begin


def side(v, wrong):
    try:
        b, d = start(v, v)
        root = b.repos / f'{REPO}-tree'
        b.git(b.path(REPO), 'worktree', 'add', '-q', str(root), 'work')
        m, t, why = Mcp(b, 'questions-test', root, GORTEX_TOOLS='core'), time.time(), 'not asked'
        while why:
            bad, text = m.tool('search_symbols', {'query': ASK, 'limit': 5}, 90)
            why = based(b, root) if not bad else text[:200]
            if why.startswith('active, ') and time.time() - t > 420:
                say(f'{v}: taken as it is after seven minutes: {why}')
                break
            if time.time() - t > 1500:
                raise Fail(f'{v}: the worktree is not ready after 1500 s: {why}')
            time.sleep(5)
        rest(d)
        say(f'{v}: the worktree is ready after {time.time() - t:.0f} s')
        if v == 'V':
            JOBS['all'] = choose(b)
        BARRIER.wait(2400)
        # a question without an answer twice while nothing is going on is no question for this test
        failed = set(ask(b, root, JOBS['all'])[0]) & set(ask(b, root, JOBS['all'])[0])
        with LOCK:
            JOBS.setdefault('out', set()).update(failed)
        say(f'{v}: {len(JOBS["all"])} questions before any save, {len(failed)} of them without an answer twice')
        BARRIER.wait(1200)
        for where, folder in (('worktree', root), ('main checkout', b.path(REPO))):
            r = Mcp(b, 'questions-test', folder, GORTEX_TOOLS='full')
            for tool, symbol in sorted(JOBS['out']):
                bad, text = r.tool(tool, arguments(tool, symbol))
                with LOCK:
                    SAID[v, where, tool, symbol] = (no_answer(bad, text), text)
            r.close()
        FOLDERS.update({'worktree': root, 'main checkout': b.path(REPO)})
        m.close()
        d.stop()
    except Exception as e:
        wrong.append(f'{v}: {type(e).__name__}: {str(e)[:900]}')
        print(''.join(traceback.format_exception(e))[-1800:], flush=True)
        BARRIER.abort()


def code(text):
    found = re.search(r'"error_code":\s*"([^"]+)', text)
    return found[1] if found else 'no error code: ' + re.sub(r'\s+', ' ', text)[:80]


def grep(folder, name, *files):
    r = subprocess.run(['git', 'grep', '-n', '-w', '-F', '-e', name, '--', *files], cwd=folder, capture_output=True, text=True)
    return r.stdout.splitlines()


def places(text):
    """[(file in the repository, line)] of an answer"""
    try:
        o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
    except (ValueError, TypeError):
        return []
    return sorted({((e.get('file_path') or (e.get('from') or '').split('::')[0]).split('/', 1)[-1], int(e.get('line') or 0)) for e in o.get('edges') or []})


def report():
    good, lines = True, []
    for number, (tool, symbol) in enumerate(sorted(JOBS['out']), 1):
        path, name = symbol.split('::', 1)
        file, words = path.split('/', 1)[1], [w for w in re.split(r'[^A-Za-z0-9_]+', name) if w]
        last = words[-1]
        print(f'\n---- {number}: {tool} {symbol}')
        has = {}
        for where, folder in FOLDERS.items():
            here = {w: grep(folder, w, file) if (folder / file).exists() else [] for w in words}
            has[where] = all(here.values())
            print(f'   files of the {where}: {file} {"exists" if (folder / file).exists() else "does not exist"}; in it {({w: len(x) for w, x in here.items()})} lines with each part of the name; {last} in {len(grep(folder, last))} lines of the whole project')
            for x in here[last][:4] or grep(folder, last)[:4]:
                print(f'      {x[:170]}')
        said = {}
        for where in FOLDERS:
            for v in VERSIONS:
                missing, text = SAID[v, where, tool, symbol]
                named = places(text)
                said[v, where] = 'no answer' if missing else f'{len(named)} places'
                print(f'   {v} in the {where}: {said[v, where]}')
                wrong = 0
                for f, n in named:
                    p = FOLDERS[where] / f
                    rows = p.read_text(errors='replace').splitlines() if p.exists() else []
                    row = rows[n - 1] if 0 < n <= len(rows) else None
                    okay = row is not None and re.search(r'\b' + re.escape(last) + r'\b', row) is not None
                    wrong += not okay
                    if not okay or n == named[0][1]:
                        print(f'      {f}:{n}: {"has the name" if okay else "NOT THERE"}: {(row if row is not None else "no such file or line").strip()[:120]}')
                if named:
                    said[v, where] += f', {wrong} of them without the name'
                print(f'      whole: {text[:6000]}')
        lost = [v for v in ('R', 'M') if SAID[v, 'worktree', tool, symbol][0] and has['worktree']]
        good &= not lost
        lines.append(f'RESULT {number}: {tool} {symbol}: the worktree {"HAS" if has["worktree"] else "does not have"} it, the main checkout {"has" if has["main checkout"] else "DOES NOT HAVE"} it; '
                     + '; '.join(f'{where}: ' + ', '.join(f'{v} {said[v, where]}' for v in VERSIONS) for where in FOLDERS) + (f'; STEP BACK in {lost}' if lost else ''))
    print()
    print('\n'.join(lines))
    return good


def main():
    wrong = []
    assert no_answer(False, '{"error_code": "x", "edges": []}') and no_answer(True, '{"edges": []}') and no_answer(False, 'text') and not no_answer(False, '{"edges": []}')
    threads = [threading.Thread(target=side, args=(v, wrong), daemon=True) for v in VERSIONS]
    for t in threads:
        t.start()
        time.sleep(1)
    while any(t.is_alive() for t in threads) and not wrong:
        time.sleep(1)
    if wrong:
        time.sleep(2)
        print(f'RESULT {LANGUAGE}: BAD, not measured:', *wrong, sep='\n   ', flush=True)
        return False
    good = report()
    print(f'RESULT {LANGUAGE}: {"PASS" if good else "FAIL"}, {len(JOBS["out"])} questions looked at', flush=True)
    return good


def give_up():
    time.sleep(max(1, left()))
    print(f'RESULT {LANGUAGE}: BAD, the time is over', flush=True)
    quit_all()
    os._exit(1)


threading.Thread(target=give_up, daemon=True).start()
try:
    good = main()
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT {LANGUAGE}: BAD, {type(e).__name__}: {str(e)[:600]}', flush=True)
    good = False
quit_all()
sys.exit(0 if good else 1)
END_OF_QUESTIONS

step "the questions"
python3 $U/t/questions.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary"; grep -E '^RESULT' $U/out.txt
step "end, code $rc"
exit $rc
