#!/bin/bash
# What does index_repository leave behind? The project is indexed again with it, and the links are compared with those of a new index of the same files.
# With two versions: "new" is the commit below this branch's own one, "old" is the released v0.64.14. Each version is compared with its own new index.
# One language per part: TypeScript, Python, Java, Scala, Go, Rust; one small project each.
# 1. The old version indexes the project. Twenty files are saved one after the other, then the branch is changed there and back. The store is copied.
# 2. Each version makes two new indexes of the same files, each with a home of its own.
# 3. Twice for each version, in the order old, new, new, old: it opens a copy of the store of step 1 and gets the time to finish, then index_repository is called.
# 4. For information: index_repository right after a new index of the same version, without an older store.
# Only links with a known target count; what is still open has no target to compare.
#   missing: a link that both new indexes of this version have, and that is not there after index_repository
#   extra:   a link that is there after index_repository, and that neither of the two new indexes has
#   spread:  the number of links that only one of two new indexes of the same version has, the larger one of both versions
# Rule, fixed before the run, for each project, for missing and extra links on their own: the new version leaves MORE behind if its smaller number of two runs
# is above the larger number of the old version's two runs plus the spread. Otherwise it leaves NOT MORE.
# Ten links of each sort are printed with their line, to be read.
set -uo pipefail
MINUTES=${MINUTES:-85}
export UP_END=$(($(date +%s) + MINUTES * 60)) PART=${PART:-1}
fail() { echo "RESULT: BAD, $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"
go version; python3 -c 'import sqlite3, sys; print("python", sys.version.split()[0], "sqlite", sqlite3.sqlite_version)'
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin $U/src $U/w

step "build both versions"
git fetch -q --no-tags origin "refs/tags/v0.64.14:refs/tags/v0.64.14" 2> /dev/null
NEW=$(git rev-parse 'HEAD^'); OLD=$(git rev-parse --verify 'v0.64.14^{commit}') || fail "no commit v0.64.14"
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
for x in "old $OLD 0.64.14" "new $NEW 0.64.15"; do
  set -- $x; mkdir -p $U/bin/$1
  git worktree add -q --detach $U/w/$1 "$2" || fail "no checkout of $1"
  mkdir -p $U/w/$1/cmd/linkdump
  cat > $U/w/$1/cmd/linkdump/main.go <<'END_OF_GO'
// linkdump prints the links of a store's main checkout as JSON lines.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func run() error {
	store, err := store_sqlite.Open(os.Args[1])
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	out := bufio.NewWriter(os.Stdout)
	encoder := json.NewEncoder(out)
	for _, e := range store.AllEdges() {
		if err := encoder.Encode([]any{e.From, e.To, string(e.Kind), e.FilePath, e.Line, e.Origin, e.Confidence}); err != nil {
			return err
		}
	}
	return out.Flush()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
END_OF_GO
  (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$3 -X main.commit=${2:0:9}" -o $U/bin/$1/gortex ./cmd/gortex/ && go build -trimpath -buildvcs=false -ldflags "-s -w" -o $U/bin/$1/linkdump ./cmd/linkdump/) || fail "the build of $1 failed"
  echo "$1: $(HOME=$U/t $U/bin/$1/gortex version 2>&1 | head -1), built from $2, sha256 $(sha256sum < $U/bin/$1/gortex | cut -c1-16)"
done
[ "$OLD" = 9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 ] || fail "v0.64.14 is another commit"
grep -A5 'extractorRestateVersions = ' $U/w/new/internal/indexer/extractor_version.go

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

cat > $U/t/again.py <<'END_OF_AGAIN'
"""What is said at the top of the script."""
import traceback
from lib import *

# language, ending, the project: folder, repository, first tag, its commit, second tag, its commit; then what each save adds to a file
LANGUAGE, EXT, PROJECT, ADDED = {
    '1': ('TypeScript', '.ts', ('tsyringe', 'microsoft/tsyringe', 'v4.7.0', '986e915515e49febe4f725dfa64e291915f8d0d3', 'v4.8.0', '2cd2e00a5fd25308bcf911ca250ded3fe9083af5'),
          '\nexport function upcheckSaved%d(): number {\n  return 1;\n}\n'),
    '2': ('Python', '.py', ('click', 'pallets/click', '8.1.3', '9c6f4c8e1bb8670ce827c98559f57f6ee5935cd0', '8.1.7', '874ca2bc1c30d93a4ac6e36a15ed685eafe89097'), '\n\ndef upcheckSaved%d():\n    return 1\n'),
    '3': ('Java', '.java', ('json-java', 'stleary/JSON-java', '20230618', 'a963115ac2527dee688f54f7c1150d6f25b887c1', '20240303', 'f9b5587c87aaf02e4a5ed1991d48d6c05993624a'), '\nclass upcheckSaved%d {\n}\n'),
    '4': ('Scala', '.scala', ('os-lib', 'com-lihaoyi/os-lib', '0.9.1', '3a4396dbe3f165b8b16cb2345488379bbfae800a', '0.9.3', '3e3af419ae0650114d657c47461cba9ca8635c51'), '\nobject upcheckSaved%d {\n}\n'),
    '5': ('Go', '.go', ('zap', 'uber-go/zap', 'v1.24.0', 'a55bdc32f526699c3b4cc51a2cc97e944d02fbbf', 'v1.27.0', 'fcf8ee58669e358bbd6460bef5c2ee7a53c0803a'), '\nfunc upcheckSaved%d() int { return 1 }\n'),
    '6': ('Rust', '.rs', ('bytes', 'tokio-rs/bytes', 'v1.4.0', '21ed3328364716fa30a4bf7502c913bbf0a90f45', 'v1.5.0', '74e6e200fd671340d4d4a874f83776def04f6c7b'), '\npub fn upcheckSaved%d() -> i32 {\n    1\n}\n'),
}[os.environ['PART']]
REPO, SAVES, SAMPLE = PROJECT[0], 20, 10
NAMES = {'old': 'v0.64.14', 'new': 'the new version'}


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


def links(b, version):
    """{(source, target, kind, file, line): (origin, confidence)} of a copy of the store, read with the version's own reader"""
    copy, why = b.d / 'tmp/copy.sqlite', ''
    for _ in range(8):
        for f in copy.parent.glob('copy.sqlite*'):
            f.unlink()
        try:
            source, target = ro(b.store), sqlite3.connect(copy)
            source.backup(target)
            target.close()
            source.close()
            r = b.run([str(BIN / version / 'linkdump'), str(copy)], timeout=300)
            why = short(r) if r.rc else ''
        except sqlite3.Error as e:
            why = str(e)
        if not why:
            return {(a, t, k, f, n): (o, c) for a, t, k, f, n, o, c in map(json.loads, r.out.splitlines())}
        time.sleep(5)
    raise Fail(f'the links cannot be read: {why}')


def indexed(b):
    try:
        return one(b.store, 'SELECT count(*) FROM (SELECT 1 FROM edges WHERE view_gen = 0 LIMIT 500)')[0][0] == 500
    except sqlite3.Error:
        return False


def begin(b, version, tag):
    b.install(version)
    d = Daemon(b, tag)
    if d.r.rc:
        raise Fail(f'{tag} did not start: {short(d.r, 600)}')
    rest(d)
    t, said = time.time(), ''
    while not indexed(b):
        if time.time() - t > 600:
            raise Fail(f'{tag}: the project has no index: {said}')
        said = short(b.sh(f'gortex track {b.path(REPO)}', timeout=600))
        time.sleep(2)
    rest(d)
    return d


def box(name, like=None):
    """a home of its own that knows the project, or an exact copy of the project's folder in another home"""
    b = Box(name, [REPO])
    (b.home / '.gortex').mkdir()
    (b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {b.path(REPO)}\n    name: {REPO}\n    workspace: demo\n')
    if like:
        shutil.rmtree(b.path(REPO))
        subprocess.run(['cp', '-a', str(like), str(b.path(REPO))], check=True)
    return b


cut = lambda x: x.split('/', 1)[-1] if x.startswith(REPO + '/') else x
name_of = lambda t: re.split(r'::|\.|/|\*', t.split('@')[0])[-1]
is_open = lambda t: 'unresolved::' in t
bound = lambda found: {row for row in found if not is_open(row[1])}


def compare(after, first, second):
    """(missing, extra) after index_repository, against two new indexes"""
    a, one_, two = bound(after), bound(first), bound(second)
    return (one_ & two) - a, a - (one_ | two)


def judge(old, new, spread):
    """is the smaller number of the new version above the larger one of the old version plus the spread?"""
    return min(new) > max(old) + spread


def test():
    row = lambda t, n, k='calls': ('r/a::f', t, k, 'r/a', n)
    first, second = {row('r/b::B.x', 1), row('r/b::B.y', 2), row('unresolved::*.z', 3)}, {row('r/b::B.x', 1), row('unresolved::*.z', 3)}
    assert compare({row('r/b::B.z', 3), row('r/b::B.y', 2)}, first, second) == ({row('r/b::B.x', 1)}, {row('r/b::B.z', 3)})
    assert compare(first, first, second) == (set(), set())
    assert judge([1, 2], [4, 9], 1) and not judge([1, 2], [3, 9], 1)


def source(file, line):
    f = W / 'files' / REPO / cut(file)
    if f not in TEXTS:
        TEXTS[f] = f.read_text(errors='replace').splitlines() if f.is_file() else []
    return TEXTS[f][line - 1].strip()[:120] if 0 < line <= len(TEXTS[f]) else ''


TEXTS = {}


def clone(folder, repository, tag1, commit1, tag2, commit2):
    at = SRC / folder
    def git(*a):
        r = subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'gc.auto=0', *a], cwd=at if at.exists() else SRC, capture_output=True, text=True)
        if r.returncode:
            raise Fail(f'git {a[0]}: {r.stderr[:300]}')
        return r.stdout.strip()
    git('clone', '-q', f'https://github.com/{repository}', str(at))
    for branch, tag, commit in (('work', tag2, commit2), ('main', tag1, commit1)):
        if git('rev-parse', f'{tag}^{{commit}}') != commit:
            raise Fail(f'{tag} of {repository} is another commit')
        git('checkout', '-q', '-B', branch, tag)
        if LANGUAGE == 'Go':   # the modules that the project needs, so that its types can be checked
            for m in at.rglob('go.mod'):
                r = subprocess.run(['go', 'mod', 'download'], cwd=m.parent, env={**os.environ, 'GOMODCACHE': str(W / 'gomod'), 'GOFLAGS': '-modcacherw'}, capture_output=True, text=True)
                if r.returncode:
                    say(f'no modules for {m.relative_to(at)} on {branch}: {r.stderr[:200]}')
            git('checkout', '-q', '--', '.')
    say(f'{folder}: {len(git("ls-files", f"*{EXT}").split())} files of {LANGUAGE}, {len(git("diff", "--name-only", "main", "work").split())} files differ between the branches')


def work(b, d):
    """twenty saves, a commit, and the other branch and back"""
    root = b.path(REPO)
    files = [f for f in b.git(root, 'ls-files', f'*{EXT}').split('\n') if not f.endswith('.d.ts') and not re.search(r'test|spec|example|docs|bench|(package|module)-info', f, re.I)]
    files = sorted(files, key=lambda f: hashlib.sha256(f.encode()).digest())[:SAVES]
    for i, f in enumerate(files):
        with open(root / f, 'a') as o:
            o.write(ADDED % i)
        time.sleep(2)
    rest(d)
    r = b.call('search_symbols', {'query': f'upcheckSaved{len(files) - 1}'}, root)
    if f'::upcheckSaved{len(files) - 1}' not in r.out:
        raise Fail(f'{d.tag}: the last save is not in the index: {short(r)}')
    b.git(root, 'commit', '-qam', 'twenty saves')
    rest(d)
    for branch in ('work', 'main'):
        b.git(root, 'checkout', '-q', branch)
        time.sleep(3)
        rest(d)
    if b.git(root, 'status', '--porcelain'):
        raise Fail('the project has changes that no step made')
    say(f'{REPO}: {len(files)} files saved, the branch changed there and back')


def again(b, d, version):
    """the links after index_repository"""
    r = b.call('index_repository', {'path': str(b.path(REPO))}, b.path(REPO), timeout=900)
    if r.rc:
        raise Fail(f'{d.tag}: index_repository: {short(r)}')
    rest(d)
    say(f'{d.tag}: index_repository took {r.s:.0f} s')
    return links(b, version)


def place(row):
    return row[0], row[3], row[4], name_of(row[1])


def rows_of(label, rows, marks, there):
    """ten of these links with their line, and what the other side has on that line under this name"""
    for r in sorted(rows, key=lambda r: hashlib.sha256(repr(r).encode()).digest())[:SAMPLE]:
        mark = marks.get(r) or ('', 0)
        print(f'      {label}: {r[2]} {cut(r[3])}:{r[4]} {cut(r[0]).split("::")[-1]} -> {cut(r[1])} [{mark[0] or None}/{mark[1]:g}] | {source(r[3], r[4])} | instead: {sorted(cut(t) for t in there.get(place(r), ()))[:3]}')


def main():
    test()
    print(f'\n===== {LANGUAGE}, {REPO}', flush=True)
    clone(*PROJECT)
    b = box('a')
    d = begin(b, 'old', 'old')
    work(b, d)
    d.stop()
    b.keep('old')
    (W / 'files').mkdir(exist_ok=True)
    shutil.copytree(b.path(REPO), W / 'files' / REPO, symlinks=True, ignore=shutil.ignore_patterns('.git'))
    fresh, own, after = {'old': [], 'new': []}, {}, {'old': [], 'new': []}
    for v, n in (('old', 1), ('new', 1), ('new', 2), ('old', 2)):
        f = box(f'f{v}{n}', b.path(REPO))
        d = begin(f, v, f'new index {n} with {NAMES[v]}')
        fresh[v].append(links(f, v))
        if n == 2:
            own[v] = again(f, d, v)
        d.stop()
        shutil.rmtree(f.d, ignore_errors=True)
    spread = {v: len(bound(fresh[v][0]) ^ bound(fresh[v][1])) for v in fresh}
    for v in fresh:
        print(f'RESULT {LANGUAGE}, {REPO}, {NAMES[v]}: two new indexes have {len(bound(fresh[v][0]))} and {len(bound(fresh[v][1]))} links with a target, {spread[v]} of them in only one', flush=True)
    for v, n in (('old', 1), ('new', 1), ('new', 2), ('old', 2)):
        b.use('old')
        d = begin(b, v, f'{NAMES[v]} on the old store, run {n}')
        after[v].append(again(b, d, v))
        d.stop()
    found, more = {}, []
    for v in fresh:
        other = collections.defaultdict(set)
        for f in fresh[v]:
            for r in f:
                other[place(r)].add(r[1])
        mine = collections.defaultdict(set)
        for r in after[v][0]:
            mine[place(r)].add(r[1])
        for label, state in [(f'run {i + 1}', x) for i, x in enumerate(after[v])] + [('without an older store', own[v])]:
            missing, extra = compare(state, *fresh[v])
            found.setdefault((v, 'missing'), []).append(missing)
            found.setdefault((v, 'extra'), []).append(extra)
            print(f'RESULT {LANGUAGE}, {REPO}, {NAMES[v]}, index_repository, {label}: {len(missing)} missing {dict(Counter(r[2] for r in missing).most_common(6))}, {len(extra)} extra {dict(Counter(r[2] for r in extra).most_common(6))}')
            print(f'      marks: missing {dict(Counter(f"{fresh[v][0][r][0] or None}/{fresh[v][0][r][1]:g}" for r in missing).most_common(5))}, extra {dict(Counter(f"{state[r][0] or None}/{state[r][1]:g}" for r in extra).most_common(5))}'
                  f'; to the project itself: {len([r for r in missing if r[1].startswith(REPO + "/")])} missing, {len([r for r in extra if r[1].startswith(REPO + "/")])} extra')
        rows_of(f'missing, {NAMES[v]}', found[v, 'missing'][0], fresh[v][0], mine)
        rows_of(f'extra, {NAMES[v]}', found[v, 'extra'][0], after[v][0], other)
    for sort in ('missing', 'extra'):
        o, n = ([len(x) for x in found[v, sort][:2]] for v in ('old', 'new'))
        s = max(spread.values())
        worse = judge(o, n, s)
        more.append(worse)
        only = {place(r) for r in found['new', sort][0]} - {place(r) for r in found['old', sort][0]}
        print(f'RESULT {LANGUAGE}, {REPO}, {sort}: {"MORE" if worse else "NOT MORE"}: v0.64.14 {o[0]} and {o[1]}, the new version {n[0]} and {n[1]}, spread {s}; places only with the new version: {len(only)}', flush=True)
    return any(more)


def give_up():
    time.sleep(max(1, left()))
    print(f'RESULT {LANGUAGE}: BAD, the time is over', flush=True)
    quit_all()
    os._exit(1)


threading.Thread(target=give_up, daemon=True).start()
code = 1
try:
    more = main()
    code = int(more)
    print(f'RESULT {LANGUAGE}: {"MORE is left behind than with v0.64.14, see above" if more else "PASS, not more is left behind than with v0.64.14"}', flush=True)
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT {LANGUAGE}: BAD, {type(e).__name__}: {str(e)[:600]}', flush=True)
quit_all()
sys.exit(code)
END_OF_AGAIN

step "the project"
python3 $U/t/again.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary"; grep -E '^RESULT' $U/out.txt
step "end, code $rc"
exit $rc
