#!/bin/bash
# A save and at once find_usages and get_callers with require_fresh on the main checkout, and an 8-agent memory case: the change against its merge base in alternating order.
# harness
export PART=${PART:-1}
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
step "grpc-go at a pinned commit, with a function to change"
git clone -q --depth 1 --branch v1.82.0 https://github.com/grpc/grpc-go $U/src/grpc
[ "$(git -C $U/src/grpc rev-parse HEAD)" = bd239854f0ab7f1ee63457d47f7c1d2675e1f736 ] || { echo "RESULT BAD grpc-go is not at the pinned commit"; exit 1; }
printf '\nfunc uptargetx() int {\n\treturn 1000\n}\n\nfunc upcaller1000() int {\n\treturn uptargetx()\n}\n' >> $U/src/grpc/clientconn.go
printf 'workspace: demo\n' > $U/src/grpc/.gortex.yaml
(cd $U/src/grpc && git checkout -q -B main && $G add -A -f && $G commit -qm "a function to change")
step "one index by the base, then five pairs"
cat > $U/t/main.py <<'END_OF_PY'
import math, os, re, sys, time
sys.path.insert(0, os.environ['U'] + '/t')
from lib import *

PAIRS, AGENTS = 5, 8
CASES = (('1 agent', 1, 30), ('8 agents', 8, 10), ('main checkout, 1 agent', 1, 30))
BAD = []


def p95(v):
    v = sorted(v)
    return v[max(0, math.ceil(.95 * len(v)) - 1)] if v else 0


def line(n):
    return f'func upcaller{n}() int {{\n\treturn uptargetx()\n}}'


class Agent:
    def __init__(self, b, root, k):   # k None: the main checkout
        self.root, self.m, self.n = root, Mcp(b, 'gate-test', root, GORTEX_TOOLS='core'), 1000
        probe = 'uptargetx' if k is None else f'upmarker{k}x'
        sign = ('clientconn.go::' if k is None else 'upmarker.go::') + probe
        text = wait_for(self.m, 'search_symbols', {'query': probe, 'limit': 5}, sign, 900)
        self.symbol = re.search(r'([\w./-]*)' + re.escape(sign), text)[1] + 'clientconn.go::uptargetx'

    def save(self, label):
        """one rename of the caller, then find_usages of the target with require_fresh until an answer names the new caller"""
        n = self.n
        t = time.time()
        err, text = self.m.tool('edit_file', {'path': str(self.root / 'clientconn.go'), 'old_string': line(n), 'new_string': line(n + 1)}, 300)
        out = {'ack': time.time() - t, 'back': None, 'refused': 0, 'stale': 0}
        if err:
            BAD.append(f'{label}: edit failed: {text[:200]}')
            return out
        self.n = n + 1
        while time.time() - t < 120:
            err, text = self.m.tool('find_usages', {'id': self.symbol, 'require_fresh': True}, 120)
            if not err and re.search(rf'\bupcaller{n + 1}\b', text):
                out['back'] = time.time() - t
                return out
            if err:
                out['refused'] += 1
                out.setdefault('why', text[:160])
            else:
                out['stale'] += 1
                out.setdefault('old', text[:160])
            time.sleep(.02)
        BAD.append(f'{label}: no answer named the new caller in 120 s: {out.get("why") or out.get("old")}')
        return out


def status_mib(d, key):
    return mib(int(re.search(rf'^{key}:\s+(\d+)', P(f'/proc/{d.pid}/status').read_text(), re.M)[1]) * 1024)


def phase(d, agents, saves, label):
    rest(d)
    try:
        P(f'/proc/{d.pid}/clear_refs').write_text('5')   # the peak starts again here
    except OSError as e:
        say('the memory peak cannot be reset:', e)
    w0, c0, out = disk_bytes(d), d.cpu(), []

    def work(a):
        for _ in range(saves):
            out.append(a.save(label))
            time.sleep(.5)
    threads = [threading.Thread(target=work, args=(a,)) for a in agents]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    rest(d)
    total = len(agents) * saves
    acks, backs = [s['ack'] for s in out], [s['back'] for s in out if s['back'] is not None]
    why = next((s['why'] for s in out if 'why' in s), '')
    old = next((s['old'] for s in out if 'old' in s), '')
    return {'saves': len(backs), 'of': total, 'ack_p95': round(p95(acks), 4), 'back_p95': round(p95(backs), 4), 'ack_median': round(statistics.median(acks), 4),
            'back_median': round(statistics.median(backs), 4) if backs else 0, 'written_mib': round((disk_bytes(d) - w0) / 2**20, 2), 'peak_mib': status_mib(d, 'VmHWM'),
            'processor_s_per_save': round((d.cpu() - c0) / total, 3), 'refused_reads': sum(s['refused'] for s in out), **({'first_refusal': why} if why else {}),
            'stale_answers': sum(s['stale'] for s in out), **({'first_stale': old} if old else {}),
            'after_ack_median': round(statistics.median([s['back'] - s['ack'] for s in out if s['back'] is not None] or [0]), 4)}



DROP = {'edges', 'nodes', 'results', 'symbols', 'callers', 'usages'}


def call(a, tool, **args):
    """the whole result of one call, and how long the caller waited for it"""
    t = time.time()
    m = a.m.ask('tools/call', {'name': tool, 'arguments': {'id': a.symbol, **args}}, 120)
    took = time.time() - t
    r = m.get('result') or {}
    text = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')
    try:
        body = json.loads(text)
    except ValueError:
        body = None
    return {'ms': round(took * 1000, 2), 'error': bool(r.get('isError')) or 'error' in m, 'text': text or json.dumps(m.get('error', r)), 'body': body, 'meta': r.get('_meta')}


def find(o, key):
    if isinstance(o, dict):
        if key in o:
            yield o[key]
        for v in o.values():
            yield from find(v, key)
    elif isinstance(o, list):
        for v in o:
            yield from find(v, key)


def waited(c):
    """the wait the server itself reports, in ms; None if the answer names none"""
    for o in (c['meta'], c['body']):
        for v in find(o, 'waited_ms'):
            return v
    m = re.search(r'waited (\d+) ?ms', c['text']) or re.search(r'waited_ms\W+(\d+)', c['text'])
    return int(m[1]) if m else None


def index(commit_label):
    b = Box('one', ['grpc'])
    b.go = False
    (b.home / '.gortex').mkdir()
    (b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {b.path("grpc")}\n    name: grpc\n    workspace: demo\n')
    b.install('base')
    d = Daemon(b, 'base')
    if d.r.rc:
        raise Fail('the daemon did not start: ' + short(d.r, 600))
    time.sleep(10)
    track(b, 'grpc')
    say('indexed, quiet after', quiet(b, d, 1800, 15), 's')
    link_kinds(b, commit_label)
    return b, d


def worktrees(b, d, count):
    trees = []
    for k in range(count):
        tree = b.repos / f'tree{k}'
        b.git(b.path('grpc'), 'worktree', 'add', '-q', '-b', f'work{k}', str(tree))
        (tree / 'upmarker.go').write_text(f'package grpc\n\nfunc upmarker{k}x() {{}}\n')
        b.git(tree, 'add', 'upmarker.go')
        b.git(tree, 'commit', '-qm', 'a commit of its own')
        trees.append(tree)
    agents = [Agent(b, tree, k) for k, tree in enumerate(trees)]
    quiet(b, d, 1800, 15)
    return agents

READS, SAVES = ('find_usages', 'get_callers'), 60
KEEP.mkdir(parents=True, exist_ok=True)


def save_both(a, label):
    """one rename of the caller, then both reads at once with require_fresh; each is asked again until it names the new caller"""
    n = a.n
    t = time.time()
    err, text = a.m.tool('edit_file', {'path': str(a.root / 'clientconn.go'), 'old_string': line(n), 'new_string': line(n + 1)}, 300)
    ack = time.time() - t
    if err:
        raise Fail(f'{label}: edit failed: {text[:200]}')
    a.n = n + 1
    out = {}

    def read(tool):
        c = call(a, tool, require_fresh=True)
        shows = not c['error'] and bool(re.search(rf'\bupcaller{n + 1}\b', c['text']))
        row = {'waited_ms': waited(c), 'ms': c['ms'], 'first_shows': shows, 'first': None if shows else c['text'][:300]}
        while not shows and time.time() - t < 120:
            time.sleep(.02)
            c = call(a, tool, require_fresh=True)
            shows = not c['error'] and bool(re.search(rf'\bupcaller{n + 1}\b', c['text']))
        row['back'] = time.time() - t if shows else None
        if not shows:
            BAD.append(f'{label}: {tool} never named the new caller after save {n + 1}')
        out[tool] = row
    threads = [threading.Thread(target=read, args=(x,)) for x in READS]
    for x in threads:
        x.start()
    for x in threads:
        x.join()
    with open(KEEP / 'waits.jsonl', 'a') as f:
        for tool, row in out.items():
            f.write(json.dumps({'label': label, 'tool': tool, 'save': n + 1, 'ack': ack, **row}) + '\n')
    return ack, out


def main_case(b, d, label):
    a = Agent(b, b.path('grpc'), None)
    quiet(b, d, 1800, 15)
    save_both(a, label + ', warm-up')
    rest(d)
    try:
        P(f'/proc/{d.pid}/clear_refs').write_text('5')
    except OSError as e:
        say('the memory peak cannot be reset:', e)
    w0, c0, got = disk_bytes(d), d.cpu(), []
    for i in range(SAVES):
        got.append(save_both(a, label))
        time.sleep(.5 + (i * 7 % 25) / 1000)
    rest(d)
    reads = [r for _, out in got for r in out.values()]
    row = {'ack_p95': round(p95([x for x, _ in got]), 4), 'back_p95': round(p95([r['back'] for r in reads if r['back'] is not None]), 4),
           'written_mib': round((disk_bytes(d) - w0) / 2**20, 2), 'peak_mib': status_mib(d, 'VmHWM'), 'processor_s_per_save': round((d.cpu() - c0) / SAVES, 3),
           'waits_reported': sum(r['waited_ms'] is not None for r in reads), 'reads': len(reads), 'unshown': sum(not r['first_shows'] for r in reads),
           'wait_median_ms': {'waited_ms': statistics.median([r['waited_ms'] for r in reads if r['waited_ms'] is not None] or [0]),
                              'ms': statistics.median([r['ms'] for r in reads])}}
    a.m.close()
    return row


def arm(b, v, pair):
    row = {}
    source = b.path('grpc') / 'clientconn.go'
    before, stamp = source.read_bytes(), source.stat()
    for case in ('main', 'eight'):
        b.use('snap')
        b.install(v)
        d = Daemon(b, v)
        if d.r.rc:
            raise Fail(f'{v} did not start: ' + short(d.r, 600))
        quiet(b, d, 1800, 15)
        mark(f'pair{pair}-{v}-{case}')
        if case == 'main':
            row[case] = main_case(b, d, f'pair {pair}, {v}')
            d.stop()
            source.write_bytes(before)
            os.utime(source, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
        else:
            agents = worktrees(b, d, 8)
            for k, a in enumerate(agents):   # once through before anything counts
                a.save(f'pair {pair}, {v}, warm-up')
            row[case] = phase(d, agents, 10, f'pair {pair}, {v}, 8 agents')
            for a in agents:
                a.m.close()
            d.stop()
            for k in range(8):
                b.git(b.path('grpc'), 'worktree', 'remove', '--force', str(b.repos / f'tree{k}'))
                b.git(b.path('grpc'), 'branch', '-qD', f'work{k}')
        print(f'RESULT pair {pair}, {v}, {case} (recorded): {json.dumps(row[case])}', flush=True)
    return row


try:
    b, d = index('the one index by the base')
    d.stop()
    b.keep('snap')
    got = []
    for pair in range(1, 6):
        row = {}
        for v in ('base', 'pr') if pair % 2 == 1 else ('pr', 'base'):
            row[v] = arm(b, v, pair)
        got.append(row)
    verdicts = []

    def both(case, key):
        return ([r[v][case][key] for r in got] for v in ('base', 'pr'))

    def say_line(word, text):
        verdicts.append(word)
        print(f'RESULT {text}: {word}', flush=True)

    all_reported = all(r[v]['main']['waits_reported'] == r[v]['main']['reads'] for r in got for v in r)
    key = 'waited_ms' if all_reported else 'ms'
    a, c = ([r[v]['main']['wait_median_ms'][key] for r in got] for v in ('base', 'pr'))
    lower = [round(x - y, 2) for x, y in zip(a, c)]
    say_line('PASS' if sum(x >= 10 for x in lower) >= 4 else 'FAIL',
             f'main checkout, median wait ({key}): base {a}, pr {c}, base minus pr {lower} ms; at least 10 ms lower in {sum(x >= 10 for x in lower)} of 5 pairs (4 asked)')
    for k, label in (('ack_p95', 'edit answer p95'), ('back_p95', 'read back p95')):
        a, c = both('main', k)
        ratios = [y / x for x, y in zip(a, c)]
        ratio = statistics.median(ratios)
        say_line('PASS' if ratio <= 1.05 else 'FAIL', f'main checkout, {label}: median base {statistics.median(a)} -> pr {statistics.median(c)} s, median of the pair ratios {ratio:.3f} (at most 1.05), '
                 f'higher in {sum(y > x for x, y in zip(a, c))} of 5; base {a}, pr {c}')
    for k, label in (('written_mib', 'bytes written'), ('peak_mib', 'memory peak')):
        a, c = both('main', k)
        up, x, y = sum(q > p for p, q in zip(a, c)), statistics.median(a), statistics.median(c)
        say_line('FAIL' if up >= 3 and y > max(a) else 'PASS', f'main checkout, {label}: median base {x} -> pr {y} MiB, median of the pair ratios {statistics.median(q / p for p, q in zip(a, c)):.3f}, '
                 f'higher in {up} of 5, base {a}, pr {c} (fails only if higher in 3 of 5 and above the highest base)')
    a, c = both('main', 'unshown')
    say_line('FAIL' if sum(c) or BAD else 'PASS', f'main checkout, answers without the edit: base {a}, pr {c}')
    a, c = both('eight', 'peak_mib')
    ratio = statistics.median(y / x for x, y in zip(a, c))
    say_line('PASS' if ratio <= 1.05 else 'FAIL', f'8 agents, memory peak: median base {statistics.median(a)} -> pr {statistics.median(c)} MiB, median of the pair ratios {ratio:.3f} (at most 1.05), '
             f'higher in {sum(y > x for x, y in zip(a, c))} of 5; base {a}, pr {c}')
    for case, k in [('main', 'processor_s_per_save')] + [('eight', k) for k in ('ack_p95', 'back_p95', 'written_mib', 'processor_s_per_save', 'stale_answers', 'refused_reads')]:
        a, c = both(case, k)
        print(f'RESULT {case}, {k} (recorded): median base {statistics.median(a)} -> pr {statistics.median(c)}; base {a}, pr {c}', flush=True)
    for x in BAD[:10]:
        print('RESULT wrong:', x, flush=True)
    print(f'RESULT overall: {"FAIL" if "FAIL" in verdicts else "PASS"}', flush=True)
finally:
    quit_all()
END_OF_PY
export W
python3 $U/t/main.py
