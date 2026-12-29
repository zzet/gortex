#!/bin/bash
# What reads cost with nothing withdrawn, and while an untrack is removing a second repository of the workspace, base and PR turn by turn on one machine.
# harness
TURNS=${TURNS:-4}
export TURNS
FIXED_BASE=d4a948d5cf6b55364d703fa00652a82c70cb8e54
export PART=2   # only the part with the untrack during a running type check
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
step() { echo "== $(date '+%T') $*"; }
step "the machine, part ${PART:-1}"
nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 1,2p; go version
NEW=${FIXED_NEW:-$(git rev-parse 'HEAD^')}; git fetch -q origin +refs/heads/main:refs/remotes/origin/main
BASE=${FIXED_BASE:-$(git merge-base "$NEW" origin/main)}
[ -n "${FIXED_NEW:-}" ] || [ "$BASE" != "$NEW" ] || { echo "RESULT BAD $NEW is already on main"; exit 1; }   # FIXED_NEW: one commit of main is looked at
echo "commits under test: base = $BASE, pr = $NEW"; git log --no-merges --format='  %h %s' "$BASE..$NEW" | head -40
W=$(mktemp -d /tmp/gate.XXXXXX)
git worktree add -q --detach "$W/base" "$BASE"; git worktree add -q --detach "$W/pr" "$NEW"
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin $U/src $U/w
export KEEP=${GITHUB_WORKSPACE:-$PWD}/keep; mkdir -p "$KEEP"   # uploaded as an artifact
export UP_END=$(($(date +%s) + ${MINUTES:-170} * 60))
if declare -F patch_sources >/dev/null; then patch_sources; fi   # a gate may change both sides alike before the build
step "build both commits"
for x in "base $BASE" "pr $NEW"; do
  set -- $x; mkdir -p $U/bin/$1
  (cd $W/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.64.15 -X main.commit=${2:0:9}" -o $U/bin/$1/gortex ./cmd/gortex/)
  echo "$1: built from $2, sha256 $(sha256sum < $U/bin/$1/gortex | cut -c1-16)"
done
export U NEW BASE
G="git -c user.name=t -c user.email=t@example.invalid -c gc.auto=0"
cat > $U/t/lib.py <<'END_OF_LIB'
"""Shared parts of the upgrade test: a home folder per case, a daemon that is measured, comparison of two stores.

READY means all of this in every look for HOLD seconds:
  status     `gortex daemon status` says ready and enrichment_complete, nothing is loading, rebuilding or still owed
  repos      `gortex repos --json` lists no outstanding work
  worktrees  every linked worktree has a ready view (each one is asked a question, because a view is built when it is used)
  cpu        the daemon uses less than a quarter of one processor
Not getting ready in time is a result, not an error of the test."""
import atexit, collections, hashlib, json, os, pathlib, queue, re, shutil, sqlite3, statistics, subprocess, sys, threading, time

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


KEEP = P(os.environ.get('KEEP') or W / 'keep')
PHASE, DAEMONS = ['start'], []


def mark(label):
    """a turn starts: the daemon logs and log sizes from here on are kept under its name"""
    for d in list(DAEMONS):
        d.keep()
    PHASE[0] = re.sub(r'[^\w.-]+', '-', label)
    KEEP.mkdir(parents=True, exist_ok=True)
    with open(KEEP / 'marks.csv', 'a') as f:
        f.write(f'{time.time():.3f},{PHASE[0]}\n')


atexit.register(lambda: [d.keep() for d in list(DAEMONS)])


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
        end = time.time() + 10
        while True:   # a commit is tried again for 10 s while another program holds the index lock
            r = subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'gc.auto=0', *a], cwd=repo, env=self.env(), capture_output=True, text=True)
            if not (r.returncode and a[0] == 'commit' and 'index.lock' in r.stderr and time.time() < end):
                break
            say('git commit: the index is locked, trying again')
            time.sleep(.2)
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
        for d in [d for d in DAEMONS if d.b is box]:   # an earlier daemon of this home: what it logged last, then done with it
            d.keep()
            DAEMONS.remove(d)
        if box.cache.exists():
            for f in box.cache.glob('daemon*.log*'):   # every start gets its own log
                shutil.move(str(f), str(box.d / 'logs' / f'{box.runs - 1:02d}-{f.name}'))
        self.pid, self.quit, self.peak, self.series, self.status, self.why, self.ready, self.m = None, False, Counter(), [], {}, {}, {}, {}
        self.t0 = time.time()
        self.seen, self.keeping, self.sized = {}, threading.Lock(), 0
        DAEMONS.append(self)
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

    def keep(self, size=None):
        """appends what the daemon logs gained since the last look to the files of this turn, and at most one line of sizes a second"""
        with self.keeping:
            try:
                out = KEEP / self.b.d.name
                out.mkdir(parents=True, exist_ok=True)
                if size and time.time() - self.sized >= 1:
                    self.sized = time.time()
                    new = not (out / 'wal.csv').exists()
                    with open(out / 'wal.csv', 'a') as f:
                        f.write(('epoch,turn,wal_bytes,store_bytes\n' if new else '') + f'{self.sized:.3f},{PHASE[0]},{size[0]},{size[1]}\n')
                for f in self.b.cache.glob('daemon*.log*'):
                    if f.name.endswith('.gz'):
                        continue
                    st = f.stat()
                    at = self.seen.get(st.st_ino, 0)
                    at = 0 if st.st_size < at else at
                    if st.st_size > at:
                        with open(f, 'rb') as src:
                            src.seek(at)
                            data = src.read(st.st_size - at)
                        with open(out / f'{PHASE[0]}.{"daemon.stderr" if "stderr" in f.name else "daemon"}.log', 'ab') as dst:
                            dst.write(data)
                        self.seen[st.st_ino] = at + len(data)
            except OSError:
                pass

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
                if time.time() - self.sized >= 1:
                    self.keep((now['wal'], now['store']))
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
        self.keep()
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
        self.n, self.waiting, self.lock = 0, {}, threading.Lock()
        threading.Thread(target=self.read, daemon=True).start()
        self.hello = self.ask('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': client, 'version': '1.0'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        """hands every answer to the call that waits for its id, so that several threads can use one client"""
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if isinstance(m, dict) and 'method' not in m and (q := self.waiting.get(m.get('id'))):
                q.put(m)

    def send(self, o):
        with self.lock:
            self.p.stdin.write(json.dumps(o) + '\n')
            self.p.stdin.flush()

    def wait(self, q, timeout=90):
        end = time.time() + timeout
        while time.time() < end:
            try:
                return q.get(timeout=1)
            except queue.Empty:
                if self.p.poll() is not None:
                    break
        return {'error': {'message': 'no answer in time', 'exit': self.p.poll()}}

    def ask(self, method, params, timeout=90):
        q = queue.Queue()
        with self.lock:
            self.n += 1
            n = self.n
            self.waiting[n] = q
        try:
            self.send({'jsonrpc': '2.0', 'id': n, 'method': method, 'params': params})
            return self.wait(q, timeout)
        finally:
            del self.waiting[n]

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

def status(b):
    r = b.sh('gortex daemon status --format json', timeout=60)
    try:
        return json.loads(r.out)
    except ValueError:
        return {}


def records(path):
    """{repository: {version: number}} of the main copy"""
    out = collections.defaultdict(dict)
    for r, v, n in one(path, 'SELECT repo_prefix, version, count(*) FROM generation_contract_boundary_receipt WHERE view_gen = 0 GROUP BY 1, 2'):
        out[r][v.rsplit('-', 1)[-1]] = n
    return dict(out)


def quiet(b, d, limit, hold=15):
    """seconds until the start work is done and less than a quarter of one processor is used"""
    start, okay, used, wall, s, busy = time.time(), None, d.cpu(), time.time(), {}, 0
    while time.time() - start < limit:
        time.sleep(2.5)
        if not d.alive():
            raise Fail(f'{d.tag}: the daemon is gone')
        s, now, t = status(b), d.cpu(), time.time()
        busy = (now - used) / (t - wall)
        used, wall = now, t
        if s.get('ready') and s.get('enrichment_complete') and busy < .25:
            okay = okay or t
            if t - okay >= hold:
                return round(okay - d.t0, 1)
        else:
            okay = None
    raise Fail(f'{d.tag}: not quiet after {limit} s: ready={s.get("ready")} start work done={s.get("enrichment_complete")} processors in use={busy:.2f}')


def outstanding(b):
    """rows of the store's list of work that is still owed; [] also when a version has no such table"""
    try:
        return one(b.store, 'SELECT repo_prefix, kind, passes FROM repo_work_outstanding')
    except sqlite3.OperationalError as e:
        if 'no such table' in str(e):
            return []
        raise


def settled(b, d, limit, hold=15):
    """quiet() and no work owed: an index timing stops only here. Returns the seconds as quiet() does, of the last quiet stretch"""
    end = time.time() + limit
    while True:
        at = quiet(b, d, max(1, end - time.time()), hold)
        rows = outstanding(b)
        if not rows:
            return at
        if time.time() > end:
            raise Fail(f'{d.tag}: work still owed after {limit} s: {rows[:5]}')
        say(f'{d.tag}: quiet, but work is still owed: {rows[:5]}')
        time.sleep(2.5)


def link_kinds(b, label):
    """the stored links by kind, printed as a result line and added to keep/link-kinds.tsv; every index timing calls it for both sides"""
    rows = dict(one(b.store, 'SELECT kind, count(*) FROM edges WHERE view_gen = 0 GROUP BY kind ORDER BY 2 DESC, 1'))
    print(f'RESULT {label}, links by kind (recorded): {json.dumps(rows)}', flush=True)
    KEEP.mkdir(parents=True, exist_ok=True)
    with open(KEEP / 'link-kinds.tsv', 'a') as f:
        f.write(''.join(f'{label}\t{k}\t{n}\n' for k, n in rows.items()))
    return rows


# ---- saves -----------------------------------------------------------------------------------------------------------
def rest(d, limit=600, hold=10):
    """waits until the daemon uses almost no processor for `hold` seconds"""
    start, calm, used = time.time(), 0, d.cpu()
    while time.time() - start < limit:
        time.sleep(1)
        now = d.cpu()
        calm = calm + 1 if now - used < .15 else 0
        used = now
        if calm >= hold:
            return True
    return False


def disk_bytes(d):
    try:
        return int(re.search(r'^write_bytes: (\d+)', P(f'/proc/{d.pid}/io').read_text(), re.M)[1])
    except (OSError, TypeError):
        return 0


def save_phase(d, m, path, make, seen, start, n, pause):
    """n saves of one line, make(v) is the line; seen(v) asks the tools until they show it. Times in seconds, per save."""
    rest(d)
    c0, w0, acks, backs, bad = d.cpu(), disk_bytes(d), [], [], []
    for v in range(start, start + n):
        t = time.time()
        err, text = m.tool('edit_file', {'path': str(path), 'old_string': make(v), 'new_string': make(v + 1)}, 180)
        ack = time.time() - t
        if err:
            bad.append(text[:300])
            break
        back = None
        while time.time() - t < 60:
            if seen(v + 1):
                back = time.time() - t
                break
            time.sleep(.02)
        acks.append(ack)
        if back is None:
            bad.append(f'save {v} was never read back')
            break
        backs.append(back)
        time.sleep(pause)
    calm = rest(d)
    k = max(1, len(acks))
    return {'saves': len(acks), 'answered_s': round(statistics.median(acks), 4) if acks else 0, 'read_back_s': round(statistics.median(backs), 4) if backs else 0,
            'processor_s_per_save': round((d.cpu() - c0) / k, 4), 'written_mib_per_save': round((disk_bytes(d) - w0) / k / 2**20, 4), 'came_to_rest': calm, 'bad': bad}


def track(b, repo, timeout=2400):
    for _ in range(60):
        r = b.sh(f'gortex track {b.path(repo)}', timeout=timeout)
        if r.rc == 0 or 'retry' not in r.out + r.err:
            break
        time.sleep(2)
    if r.rc:
        raise Fail(f'track {repo} failed: ' + short(r, 600))


def wait_for(m, tool, args, sign, limit=300):
    t, text = time.time(), ''
    while time.time() - t < limit:
        err, text = m.tool(tool, args, 90)
        if not err and sign in text:
            return text
        time.sleep(1)
    raise Fail(f'{tool} never showed {sign}: {text[:300]}')
END_OF_LIB
cat > "$W/judge.py" <<'END_OF_JUDGE'
"""The rule, fixed before the run: the median of the PR turns at most 1.10 times the median of the base turns. Above it: FAIL if every PR turn is above
every base turn, otherwise NOT DECIDED. A wait whose two medians are below 50 ms fails only if it is also at least 10 ms slower; above 1.10 but less is REPORTED."""
import statistics, sys

VERDICTS = []


def judge(name, base, pr, unit, wait=False, room=0.0):
    a, b = statistics.median(base), statistics.median(pr)
    f = b / a if a else (1.0 if not b else float('inf'))
    over = f > 1.10 and b - a > room
    if wait and a < .05 and b < .05 and over and round(b - a, 4) < .010:
        word = 'REPORTED'
    elif not over:
        word = 'PASS'
    else:
        word = 'FAIL' if min(pr) > max(base) else 'NOT DECIDED'
    VERDICTS.append(word)
    print(f'RESULT {name}: {word}, base {a:.6g} -> pr {b:.6g} {unit}, factor {f:.3f}, at most 1.10; turn by turn base {base}, pr {pr}', flush=True)


def wrong(name, text):
    VERDICTS.append('FAIL')
    print(f'RESULT {name}: FAIL, {text}', flush=True)


def end(extra_ok=True):
    word = 'FAIL' if 'FAIL' in VERDICTS else 'NOT DECIDED' if 'NOT DECIDED' in VERDICTS or not VERDICTS else 'PASS'
    print(f'RESULT overall: {word}, {len(VERDICTS)} lines, {VERDICTS.count("PASS")} pass, {VERDICTS.count("REPORTED")} reported', flush=True)
    sys.exit(0 if word == 'PASS' else 1)
END_OF_JUDGE
step "an average repository and a large one, both in one workspace"
R=$U/src/repo; mkdir -p $R; git -C $W/base archive --format=tar "$BASE" | tar -x -C $R
find $R -type f -name '*_test.go' -delete; find $R -type d -name testdata -prune -exec rm -rf {} +
find $R -type f -name '*.go' ! -path "$R/internal/graph/*" ! -path "$R/internal/parser/*" ! -path "$R/internal/resolver/*" -delete
mkdir -p $R/internal/upgate; printf 'package upgate\n\nfunc upmarker0x() int {\n\treturn 1000\n}\n' > $R/internal/upgate/marker.go
B=$U/src/big; mkdir -p $B; git -C $W/base archive --format=tar "$BASE" | tar -x -C $B
grep -rl --include='*.go' --include=go.mod 'github.com/zzet/gortex' $B | xargs sed -i 's|github.com/zzet/gortex|example.invalid/big|g'
if [ -n "${SMALL:-}" ]; then find $B -type f -name '*.go' ! -path "$B/internal/graph/*" -delete; echo "smoke run: a small second repository"; fi
mkdir -p $B/internal/upgate; printf 'package upgate\n\nfunc upbigmarker0x() int {\n\treturn 1000\n}\n' > $B/internal/upgate/bigmarker.go
for d in $R $B; do
  printf 'workspace: gate\nproject: gate\n' > $d/.gortex.yaml   # one workspace; a search from "repo" covers "big" only when it names the workspace
  (cd $d && git init -q -b main && $G add -A -f && $G commit -qm "a copy")
  echo "$(basename $d): $(git -C $d ls-files | wc -l) files, $(git -C $d ls-files '*.go' | wc -l) of them Go"
done
step "the measurement"
cat > $U/t/main.py <<'END_OF_PY'
import json, os, re, shutil, sqlite3, statistics, subprocess, sys, time
sys.path.insert(0, os.environ['U'] + '/t')
from lib import *
exec(open(os.environ['W'] + '/judge.py').read())
REPO, BIG = SRC / 'repo', SRC / 'big'
TURNS = int(os.environ['TURNS'])
TOOLS = ('search_symbols', 'find_usages', 'graph_stats', 'get_file_summary')
NAMES = ['Resolver', 'AddNode', 'AddEdge', 'GetNode', 'ResolveAll', 'Extract', 'Graph', 'Node', 'Edge', 'Store',
         'Parser', 'Language', 'NewGraph', 'RemoveNode', 'GetOutEdges', 'GetInEdges', 'FindNodesByName', 'AllNodes', 'EvictFile', 'Extensions']


def pctl(x, q):
    return sorted(x)[max(0, int(round(q * len(x))) - 1)]


box = {'base': Box('a', []), 'pr': Box('b', [])}
for v, b in box.items():
    b.go = False
    b.path = lambda r: {'repo': REPO, 'big': BIG}[r]
    (b.home / '.gortex').mkdir()
    b.install(v)


def start(v):
    d = Daemon(box[v], v)
    if d.r.rc:
        raise Fail(f'{v} did not start: ' + short(d.r, 600))
    say(f'{v} is quiet after', quiet(box[v], d, 2400, 15), 's')
    return d


def add(v, d, repo):
    for _ in range(60):
        r = box[v].sh(f'gortex track {repo} --loading-wait 120s', timeout=2400, cwd=str(REPO))
        if r.rc == 0 or 'retry' not in r.out + r.err:
            break
        time.sleep(2)
    if r.rc:
        raise Fail(f'track of {repo} failed: ' + short(r, 600))
    say(f'{repo} is indexed, quiet after', quiet(box[v], d, 2400, 15), 's')


def read(m, tool, args, limit=300):
    t = time.time()
    err, text = m.tool(tool, args, limit)
    took = time.time() - t
    if err:
        raise Fail(f'{tool} {args}: {text[:400]}')
    return took, text


MARK = {'query': 'upbigmarker0x', 'limit': 5, 'workspace': 'gate'}
FOUND = 'bigmarker.go::upbigmarker0x'


def rows_of(store, prefix):
    try:
        return one(store, "SELECT count(*) FROM nodes WHERE view_gen = 0 AND repo_prefix = ?", prefix)[0][0]
    except sqlite3.Error:
        return None


# ---- one index, built by base: "one" holds repo, "two" holds big and repo.
# Each starts from an empty store, and in "two" the large repository is indexed first: planner statistics taken while the store is small would otherwise be what is timed.
one_home, two_home, empty_home = W / 'home-one', W / 'home-two', W / 'home-empty'
subprocess.run(['cp', '-a', str(box['base'].home), str(empty_home)], check=True)


# Two repositories share a workspace only by the user's own configuration; the same name in two .gortex.yaml files does not.
def listed(*names):
    (box['base'].home / '.gortex/config.yaml').write_text('repos:\n' + ''.join(
        f'  - path: {box["base"].path(n)}\n    name: {n}\n    workspace: gate\n    project: gate\n' for n in names))


listed('big')
d = start('base')   # the start indexes what is listed: the large repository first
if not rows_of(box['base'].store, 'big'):
    raise Fail(f'no rows of big after the start: {one(box["base"].store, "SELECT repo_prefix, count(*) FROM nodes GROUP BY 1")}')
d.stop()
listed('big', 'repo')
d = start('base')
if not rows_of(box['base'].store, 'repo'):
    raise Fail(f'no rows of repo after the second start: {one(box["base"].store, "SELECT repo_prefix, count(*) FROM nodes GROUP BY 1")}')
m = Mcp(box['base'], 'gate-test', REPO, GORTEX_TOOLS='core')
got = read(m, 'search_symbols', MARK)[1]
if FOUND not in got:
    raise Fail('a search over the workspace from repo does not find the marker of big: ' + got[:600])
m.close()
d.stop()
subprocess.run(['cp', '-a', str(box['base'].home), str(two_home)], check=True)
shutil.rmtree(box['base'].home)
subprocess.run(['cp', '-a', str(empty_home), str(box['base'].home)], check=True)
box['base'].install('base')
d = start('base')
add('base', d, REPO)
m = Mcp(box['base'], 'gate-test', REPO, GORTEX_TOOLS='core')
ids = []
for name in NAMES:
    found = re.findall(r'[\w./-]+\.go::[\w.]+', read(m, 'search_symbols', {'query': name, 'limit': 20})[1])
    pick = [i for i in found if i not in ids and i.split('::')[1].split('.')[-1] == name and 'big/' not in i]
    pick += [i for i in found if i not in ids and 'big/' not in i]
    if pick:
        ids.append(pick[0])
say(f'{len(ids)} symbols to look for usages of:', ids)
if len(ids) < 10:
    raise Fail('too few symbols found')
files = sorted((p for p in (REPO / 'internal').rglob('*.go') if 'upgate' not in p.parts), key=lambda p: -p.stat().st_size)[:20]
form = None
for prefix in ('', 'repo/'):
    err, text = m.tool('get_file_summary', {'path': prefix + str(files[0].relative_to(REPO))}, 120)
    if not err and len(text) > 300:
        form = prefix
        break
    say(f'get_file_summary with "{prefix}": {text[:300]}')
if form is None:
    raise Fail('get_file_summary answers for no spelling of the path')
ARGS = {'search_symbols': [{'query': n, 'limit': 20} for n in NAMES], 'find_usages': [{'id': ids[i % len(ids)]} for i in range(20)],
        'graph_stats': [{} for _ in range(20)], 'get_file_summary': [{'path': form + str(p.relative_to(REPO))} for p in files]}
for tool in TOOLS:
    say(f'{tool}: an answer of {len(read(m, tool, ARGS[tool][0])[1])} characters')
m.close()
d.stop()
subprocess.run(['cp', '-a', str(box['base'].home), str(one_home)], check=True)


for name, home in (('repo alone', one_home), ('both', two_home)):
    s = home / '.gortex/store/store.sqlite'
    say(f'{name}: nodes by repository', one(s, 'SELECT repo_prefix, count(*) FROM nodes WHERE view_gen = 0 GROUP BY 1'), 'store MiB', mib(s.stat().st_size))
    print(f'RESULT index, {name} (recorded): nodes by repository {one(s, "SELECT repo_prefix, count(*) FROM nodes WHERE view_gen = 0 GROUP BY 1")}', flush=True)


def restore(v, home):
    b = box[v]
    shutil.rmtree(b.home)
    subprocess.run(['cp', '-a', str(home), str(b.home)], check=True)
    b.install(v)


def steady(v, d):
    """20 calls of each tool: per tool the median and first wall time and the processor time a call"""
    rest(d, 600, 8)
    m = Mcp(box[v], 'gate-test', REPO, GORTEX_TOOLS='core')
    out = {}
    for tool in TOOLS:
        time.sleep(1)
        cpu = d.cpu()
        walls = [read(m, tool, a)[0] for a in ARGS[tool]]
        time.sleep(.5)
        out[tool] = {'median_s': round(statistics.median(walls), 5), 'first_s': round(walls[0], 5), 'longest_s': round(max(walls), 5), 'processor_ms_a_call': round((d.cpu() - cpu) / len(walls) * 1000, 2)}
    return m, out


def log_lines(v):
    for f in sorted(box[v].cache.glob('daemon*.log*')):
        for line in open(f, errors='replace'):
            try:
                x = json.loads(line)
            except ValueError:
                x = None
            yield x if isinstance(x, dict) else {'msg': line.strip(), 'ts': None}


def of_pass(x):
    """is this line the start or an end of big's Go type check"""
    msg = x.get('msg')
    if msg in ('semantic enrichment starting', 'semantic enrichment complete', 'semantic enrichment failed'):
        return x.get('provider') == 'go-ast-types' and x.get('repo', 'big') == 'big'
    return msg in ('deferred enrichment withdrawn', 'deferred enrichment skipped') and x.get('repo') == 'big'


def round_of_reads(v, m, n, walls, errors, since):
    for tool in TOOLS:
        t = time.time()
        e, text = m.tool(tool, ARGS[tool][n % 20], 300)
        if e:
            errors.append((tool, round(t - since, 2), text[:300]))
        else:
            walls[tool].append(round(time.time() - t, 4))


def numbers(walls):
    return {t: {'calls': len(x), 'median_s': round(statistics.median(x), 4), 'p95_s': round(pctl(x, .95), 4), 'longest_s': round(max(x), 4)} if x else {'calls': 0} for t, x in walls.items()}


def running_pass(v):
    mark(f'p-{v}')
    # a restart from a finished index owes no type check, so each version makes its own first start with both listed, and the untrack meets that pass
    restore(v, empty_home)
    (box[v].home / '.gortex/config.yaml').write_text('repos:\n' + ''.join(
        f'  - path: {box["base"].path(n)}\n    name: {n}\n    workspace: gate\n    project: gate\n' for n in ('big', 'repo')))
    d = Daemon(box[v], v)
    if d.r.rc:
        raise Fail(f'{v} did not start: ' + short(d.r, 600))
    m = Mcp(box[v], 'gate-test', REPO, GORTEX_TOOLS='core')
    t = time.time()
    while not any(x.get('msg') == 'semantic enrichment starting' and of_pass(x) for x in log_lines(v)):
        if time.time() - t > 1800:
            print(f'RESULT running pass, {v} (recorded): the Go type check of big did not start within 1800 s of the first start, nothing to record', flush=True)
            m.close()
            d.stop()
            return
        time.sleep(1)
    say(f'{v}: the Go type check of big started {round(time.time() - t, 1)} s after the daemon was up')
    time.sleep(20)
    ended = [x for x in log_lines(v) if of_pass(x) and x.get('msg') != 'semantic enrichment starting']
    if ended:
        print(f'RESULT running pass, {v} (recorded): the pass had ended before the untrack: {ended[0]}', flush=True)
        m.close()
        d.stop()
        return
    before, errors_before = {t: [] for t in TOOLS}, []
    for n in range(5):
        round_of_reads(v, m, n, before, errors_before, time.time())
    print(f'RESULT running pass, reads before the untrack, {v} (recorded): {numbers(before)}; errors {len(errors_before)} {errors_before[:3]}', flush=True)
    store = box[v].store
    rows_before = rows_of(store, 'big')
    out = open(box[v].d / 'logs' / 'untrack-running.out', 'w+')
    cpu, t0 = d.cpu(), time.time()
    p = subprocess.Popen(['bash', '-c', f'gortex untrack {BIG} --confirm'], cwd=str(REPO), env=box[v].env(), stdout=out, stderr=subprocess.STDOUT)
    walls, errors, ended, exited, gone, rows_at_exit, n, looked = {t: [] for t in TOOLS}, [], None, None, None, None, 0, 0
    while time.time() - t0 < 1800:
        round_of_reads(v, m, n, walls, errors, t0)
        n += 1
        left_rows = rows_of(store, 'big')
        if exited is None and p.poll() is not None:
            exited, rows_at_exit = round(time.time() - t0, 2), left_rows
        if gone is None and left_rows == 0:
            gone = round(time.time() - t0, 2)
        if ended is None and time.time() - looked >= 5:
            looked = time.time()
            for x in log_lines(v):
                if of_pass(x) and x.get('msg') != 'semantic enrichment starting' and (x.get('ts') or 0) >= t0:
                    ended = (round(x['ts'] - t0, 2), x)
                    break
        if ended is not None and exited is not None and (gone is not None or time.time() - t0 > exited + 120):
            break
        time.sleep(1)
    p.poll()
    out.seek(0)
    say(f'{v}: untrack said:', ' '.join(out.read().split())[-300:])
    print(f'RESULT running pass, the pass after the untrack, {v} (recorded): ended {ended[0] if ended else "NOT within 1800"} s after it; line {json.dumps(ended[1])[:600] if ended else None}', flush=True)
    print(f'RESULT running pass, reads after the untrack, {v} (recorded): {numbers(walls)}; errors {len(errors)} {errors[:5]}', flush=True)
    took = quiet(box[v], d, 1500, 15)
    print(f'RESULT running pass, {v} (recorded): command exited after {exited} s, rows of big {rows_before} before, {rows_at_exit} at exit, first seen gone after {gone} s, {rows_of(store, "big")} after the daemon fell quiet ({took} s more); processor time from untrack to quiet {round(d.cpu() - cpu, 1)} s', flush=True)
    after = [x for x in log_lines(v) if (x.get('ts') or 0) >= t0]
    for x in [x for x in after if 'enrichment' in str(x.get('msg'))][:20]:
        print(f'TURN running pass {v} enrichment line at {round(x["ts"] - t0, 2)} s:', json.dumps(x)[:500], flush=True)
    bad = [x for x in after if x.get('level') in ('error', 'fatal', 'panic', 'dpanic')] + [x for x in log_lines(v) if x.get('ts') is None and ('panic:' in x['msg'] or 'fatal error:' in x['msg'])]
    print(f'RESULT running pass, daemon log after the untrack, {v} (recorded): {len(bad)} error, fatal or panic lines {[json.dumps(x)[:300] for x in bad[:6]]}; daemon still running: {d.alive()}', flush=True)
    m.close()
    d.stop()


if os.environ.get('PART', '1') == '2':
    for v in ('base', 'pr'):
        running_pass(v)
    print('RESULT setting (recorded): default settings, type checks on for both sides', flush=True)
    print('RESULT overall: recorded only, nothing judged', flush=True)
    quit_all()
    sys.exit(0)

plain = {v: [] for v in box}
control = {v: [] for v in box}
window = {v: {t: [] for t in TOOLS} for v in box}
rounds = {v: [] for v in box}
errored = {v: [] for v in box}
for i in range(1, TURNS + 1):
    for v in ('base', 'pr') if i % 2 else ('pr', 'base'):
        # (a) nothing withdrawn, the average repository alone
        mark(f'a-turn{i}-{v}')
        restore(v, one_home)
        d = start(v)
        m, got = steady(v, d)
        plain[v].append(got)
        print(f'TURN {i} {v} nothing withdrawn, repo alone', json.dumps(got), flush=True)
        m.close()
        d.stop()
last = 0
for i in range(1, TURNS + 1):
    began = time.time()
    if i > 1 and left() < 1.3 * last:
        say(f'no time for turn {i} of (b)')
        break
    for v in ('base', 'pr') if i % 2 else ('pr', 'base'):
        # (b) both tracked: first nothing withdrawn, then while big is being removed
        mark(f'b-turn{i}-{v}')
        restore(v, two_home)
        d = start(v)
        m, got = steady(v, d)
        control[v].append(got)
        print(f'TURN {i} {v} nothing withdrawn, both tracked', json.dumps(got), flush=True)
        store = box[v].store
        before = rows_of(store, 'big')
        if not before:
            raise Fail(f'no rows of big in the store: {one(store, "SELECT repo_prefix, count(*) FROM nodes GROUP BY 1")}')
        if FOUND not in read(m, 'search_symbols', MARK)[1]:
            raise Fail(f'{v}: a read from repo does not find the marker of big before the untrack')
        mark(f'b-untrack{i}-{v}')
        out = open(box[v].d / 'logs' / f'untrack{i}.out', 'w+')
        t0 = time.time()
        p = subprocess.Popen(['bash', '-c', f'gortex untrack {BIG} --confirm'], cwd=str(REPO), env=box[v].env(), stdout=out, stderr=subprocess.STDOUT)
        n, seen, gone, exited, trail = 0, 0, None, None, []
        while time.time() - t0 < 600:
            e, text = m.tool('search_symbols', MARK, 300)
            found = not e and FOUND in text
            if e:
                errored[v].append(('marker', round(time.time() - t0, 2), text[:300]))
            walls = {}
            for tool in TOOLS:
                t = time.time()
                e, text = m.tool(tool, ARGS[tool][n % 20], 300)
                if e:
                    errored[v].append((tool, round(t - t0, 2), text[:300]))
                else:
                    walls[tool] = time.time() - t
            left_rows = rows_of(store, 'big')
            if exited is None and p.poll() is not None:
                exited = round(time.time() - t0, 2)
            trail.append((round(time.time() - t0, 2), left_rows, found))
            if left_rows == 0:
                gone = round(time.time() - t0, 2)
                if exited is not None:
                    break
                continue   # the rows are gone: these calls are no longer "during the removal"
            n, seen = n + 1, seen + found
            for tool in walls:
                window[v][tool].append(walls[tool])
        p.wait(120)
        out.seek(0)
        say(f'{v}: untrack said:', ' '.join(out.read().split())[-300:])
        rounds[v].append({'rounds': n, 'marker_still_found': seen, 'rows_of_big_before': before, 'command_exited_s': exited, 'rows_gone_s': gone, 'rows_left': rows_of(store, 'big')})
        print(f'TURN {i} {v} removal', json.dumps(rounds[v][-1]), flush=True)
        print(f'TURN {i} {v} removal trail (s, rows of big, marker found)', json.dumps(trail[:200]), flush=True)
        m.close()
        d.stop()
    last = time.time() - began

n = min(len(plain['base']), len(plain['pr']))
if n:
    for tool in TOOLS:
        pick = lambda data, k: ([r[tool][k] for r in data['base'][:n]], [r[tool][k] for r in data['pr'][:n]])
        judge(f'(a) nothing withdrawn, {tool}, wall time of a call', *pick(plain, 'median_s'), 's', wait=True)
        for name, data in (('(a) nothing withdrawn, repo alone', plain), ('(b) control, both tracked, nothing withdrawn', control)):
            for k in ('median_s', 'first_s', 'longest_s', 'processor_ms_a_call'):
                if not data['base'] or not data['pr']:
                    continue
                if name.startswith('(a)') and k == 'median_s':
                    continue
                a, b = pick(data, k)
                print(f'RESULT {name}, {tool}, {k} (recorded): base {statistics.median(a):.6g} -> pr {statistics.median(b):.6g}; turn by turn base {a}, pr {b}', flush=True)
        for v in ('base', 'pr'):
            x = window[v][tool]
            text = f'{len(x)} calls, median {statistics.median(x):.5f} s, p95 {pctl(x, .95):.5f} s, longest {max(x):.5f} s' if x else 'no call'
            print(f'RESULT (b) during the removal, {tool}, {v} (recorded): {text}', flush=True)
    for v in ('base', 'pr'):
        print(f'RESULT (b) removals, {v} (recorded): {rounds[v]}', flush=True)
        print(f'RESULT (b) calls during the removal that answered with an error, {v} (recorded): {len(errored[v])}; first ones {errored[v][:5]}', flush=True)
    if errored['pr'] and not errored['base']:
        wrong('a read during the removal answered with an error only with the change', errored['pr'][0])
    print('RESULT setting (recorded): default settings, type checks on for both sides', flush=True)
else:
    VERDICTS.append('NOT DECIDED')
    print('RESULT the check: NOT DECIDED, no turn ran', flush=True)
quit_all()
end()
END_OF_PY
export W
python3 $U/t/main.py
