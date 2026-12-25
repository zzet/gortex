#!/bin/bash
# A project that v0.64.14 has kept up to date over saves and a branch switch: are there calls linked to an unrelated declaration that only shares the name,
# and what happens to them when a later version opens the same store? One language per part: TypeScript, Python, Java, Scala.
# "new" is the commit below this branch's own one, "old" is the released v0.64.14.
# 1. The old version indexes the project. Twenty files are saved one after the other, then the branch is changed there and back. The store is copied.
# 2. The new version makes a new index of the same files. This is the yardstick. The old version does that too, for information.
# 3. The copy is opened with the old version again, and another copy with the new version. Both are given the time to finish.
# 4. In the store that the new version has opened, the project is indexed again with index_repository.
# A wrong link here: a call, reference, read or write that is linked to a declaration of the project, while the new index leaves the same name on the same line
# of the same source open: nothing in the files says that it is this declaration. Some of the links are printed with their line, to be read. Links that the new index has to another declaration are counted on their own, as information.
# find_usages is asked for each target of a wrong link in the normal way, and it is counted how many of the wrong links it lists.
# Rule, fixed before the run, for each project: the new version is WORSE if its store has more wrong links than the store that the old version has opened again,
# or if find_usages lists more of them. Otherwise it is THE SAME OR BETTER.
# Each language begins with a small project. If fewer than five wrong links are in the project's own files, a larger one follows.
# A small folder with calls that have to stay open is added to each project, as a control. It is counted on its own.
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

cat > $U/t/guesses.py <<'END_OF_GUESSES'
"""What is said at the top of the script."""
import traceback
from lib import *

# language, ending, [(folder, repository, first tag, its commit, second tag, its commit)]
LANGUAGE, EXT, PROJECTS = {
    '1': ('TypeScript', '.ts', [('tsyringe', 'microsoft/tsyringe', 'v4.7.0', '986e915515e49febe4f725dfa64e291915f8d0d3', 'v4.8.0', '2cd2e00a5fd25308bcf911ca250ded3fe9083af5'),
                                ('hono', 'honojs/hono', 'v3.11.0', '8028437b0f7b6fff3371d542d72fa9f6b2900109', 'v3.12.0', '3f8d1ea5116dcf81e054f4d6a9b7a4e6ef833cd9')]),
    '2': ('Python', '.py', [('click', 'pallets/click', '8.1.3', '9c6f4c8e1bb8670ce827c98559f57f6ee5935cd0', '8.1.7', '874ca2bc1c30d93a4ac6e36a15ed685eafe89097'),
                            ('jinja', 'pallets/jinja', '3.1.2', 'b08cd4bc64bb980df86ed2876978ae5735572280', '3.1.4', 'dd4a8b5466d8790540c181590b14db4d4d889d57')]),
    '3': ('Java', '.java', [('json-java', 'stleary/JSON-java', '20230618', 'a963115ac2527dee688f54f7c1150d6f25b887c1', '20240303', 'f9b5587c87aaf02e4a5ed1991d48d6c05993624a'),
                            ('gson', 'google/gson', 'gson-parent-2.10', 'dd92e49b279f335006433148e673fdfb2c387074', 'gson-parent-2.10.1', '2ce6a6106c22bf0cce2e39f68b0da2f117d6e66b')]),
    '4': ('Scala', '.scala', [('os-lib', 'com-lihaoyi/os-lib', '0.9.1', '3a4396dbe3f165b8b16cb2345488379bbfae800a', '0.9.3', '3e3af419ae0650114d657c47461cba9ca8635c51'),
                              ('upickle', 'com-lihaoyi/upickle', '3.1.0', 'ab4fbac4043be92475b97c7311e5302b881e1622', '3.1.4', '51d943598ce85464db3f15439cef57fb50d4dd8f')]),
}[os.environ['PART']]
CONTROL, CALLERS, SAVES, ENOUGH = 'upcheck', 10, 20, 5
# the control: calls on a value from a module that is not there, and two types that declare the name
CALLER, DECLARED, ADDED = {
    'TypeScript': ("import { make } from 'missing';\nexport function use%d() {\n  const x = make();\n  x.upcheckPut();\n}\n",
                   'export class UpcheckA { upcheckPut() {} }\nexport class UpcheckB { upcheckPut() {} }\n', '\nexport function upcheckSaved%d(): number {\n  return 1;\n}\n'),
    'Python': ('from missing import make\n\n\ndef use%d():\n    x = make()\n    x.upcheck_put()\n',
               'class UpcheckA:\n    def upcheck_put(self):\n        pass\n\n\nclass UpcheckB:\n    def upcheck_put(self):\n        pass\n', '\n\ndef upcheckSaved%d():\n    return 1\n'),
    'Java': ('import missing.Maker;\n\nclass Use%d {\n    void use() {\n        var x = Maker.make();\n        x.upcheckPut();\n    }\n}\n',
             'class UpcheckA { void upcheckPut() {} }\n\nclass UpcheckB { void upcheckPut() {} }\n', '\nclass upcheckSaved%d {\n}\n'),
    'Scala': ('import missing.Maker\n\nobject Use%d {\n  def use(): Unit = {\n    val x = Maker.make()\n    x.upcheckPut()\n  }\n}\n',
              'class UpcheckA { def upcheckPut(): Unit = {} }\n\nclass UpcheckB { def upcheckPut(): Unit = {} }\n', '\nobject upcheckSaved%d {\n}\n'),
}[LANGUAGE]
KINDS = ('calls', 'references', 'reads', 'writes')
REPO, VERDICTS = '', []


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


def box(name, tree=None):
    """a home of its own that knows the project, or the project with the files of this folder"""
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
    return b


cut = lambda x: x.split('/', 1)[-1] if x.startswith(REPO + '/') else x
name_of = lambda t: re.split(r'::|\.|/|\*', t.split('@')[0])[-1]
is_open = lambda t: 'unresolved::' in t
own = lambda row: not cut(row[3]).startswith(CONTROL + '/')


def compare(found, fresh):
    """(wrong links, links that the new index has to something else, links whose name the new index does not have there)"""
    there = collections.defaultdict(set)
    for a, t, k, f, n in fresh:
        there[a, f, n].add(t)
    wrong, other, nothing = set(), set(), set()
    for row in found:
        a, t, k, f, n = row
        if k not in KINDS or not t.startswith(REPO + '/') or is_open(t) or t in there[a, f, n]:
            continue
        same = [x for x in there[a, f, n] if name_of(x) == name_of(t)]
        (wrong if any(map(is_open, same)) else other if same else nothing).add(row)
    return wrong, other, nothing


def test_compare():
    global REPO
    REPO = 'r'
    fresh = {('r/a::f', 'unresolved::*.put', 'calls', 'r/a', 1), ('r/a::f', 'r/b::C.get', 'calls', 'r/a', 2), ('r/a::f', 'r/b::C.size', 'calls', 'r/a', 3)}
    row = lambda t, n, k='calls': ('r/a::f', t, k, 'r/a', n)
    found = {row('r/b::B.put', 1), row('r/b::B.get', 2), row('r/b::C.size', 3), row('r/b::B.none', 3), row('unresolved::*.none', 4), row('r/b::B.put', 1, 'tests')}
    assert compare(found, fresh) == ({row('r/b::B.put', 1)}, {row('r/b::B.get', 2)}, {row('r/b::B.none', 3)}), compare(found, fresh)


def places(text):
    """the places that an answer lists"""
    o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
    if 'error_code' in o:
        raise ValueError(o['error_code'])
    return {(cut(e.get('file_path') or (e.get('from') or e.get('from_id') or '').split('::')[0]), int(e.get('line') or 0)) for e in o.get('edges') or []}


def listed(b, rows):
    """which of these links a normal find_usages lists, and how many targets had no answer"""
    by, got, silent = collections.defaultdict(set), set(), Counter()
    for row in rows:
        by[row[1]].add(row)
    m = Mcp(b, 'guess-test', b.path(REPO), GORTEX_TOOLS='full')
    for t in sorted(by):
        bad, text = m.tool('find_usages', {'id': t, 'max_bytes': 0, 'format': 'json', 'limit': 0})
        try:
            seen = places(text)
            got |= {r for r in by[t] if (cut(r[3]), r[4]) in seen}
        except (ValueError, AttributeError, TypeError) as e:
            silent[str(e)[:60]] += 1
    m.close()
    return got, dict(silent)


TEXTS = {}


def source(file, line):
    f = W / 'files' / REPO / cut(file)
    if f not in TEXTS:
        TEXTS[f] = f.read_text(errors='replace').splitlines() if f.is_file() else []
    return TEXTS[f][line - 1].strip()[:110] if 0 < line <= len(TEXTS[f]) else ''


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
        (at / CONTROL).mkdir()
        (at / CONTROL / f'declared{EXT}').write_text(DECLARED)
        for i in range(CALLERS):
            (at / CONTROL / f'caller{i}{EXT}').write_text(CALLER % i)
        git('add', '-A')
        git('commit', '-qm', 'the control')
    say(f'{folder}: {len(git("ls-files", f"*{EXT}").split())} files of {LANGUAGE}, {len(git("diff", "--name-only", "main", "work").split())} files differ between the branches')


def work(b, d):
    """twenty saves, a commit, and the other branch and back"""
    root = b.path(REPO)
    files = [f for f in b.git(root, 'ls-files', f'*{EXT}').split('\n') if not f.endswith('.d.ts') and not f.startswith(CONTROL + '/') and not re.search(r'test|spec|example|docs|bench|(package|module)-info', f, re.I)]
    files = sorted(files, key=lambda f: hashlib.sha256(f.encode()).digest())[:SAVES - 1] + [f'{CONTROL}/declared{EXT}']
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
    say(f'{REPO}: {len(files)} files saved, the branch changed there and back')


def show_state(label, found, fresh, b=None):
    wrong, other, nothing = compare(found, fresh)
    out = {}
    for who, mine in (('project', own), ('control', lambda r: not own(r))):
        rows = {r for r in wrong if mine(r)}
        out[who] = rows
        out[who, 'listed'], silent = listed(b, rows) if b else (set(), {})
        print(f'RESULT {LANGUAGE}, {REPO}, {label}, {who}: {len(rows)} wrong links to {len({r[1] for r in rows})} declarations'
              + (f', find_usages lists {len(out[who, "listed"])} of them' + (f', no answer: {silent}' if silent else '') if b else '')
              + f'; marks {dict(Counter(f"{found[r][0] or None}/{found[r][1]:g}" for r in rows).most_common(5))}; for information: {len([r for r in other if mine(r)])} links go somewhere else in the new index, '
              f'{len([r for r in nothing if mine(r)])} have no counterpart there', flush=True)
    for name, rows in (('wrong', out['project']), ('somewhere else', {r for r in other if own(r)})):
        for r in sorted(rows, key=lambda r: hashlib.sha256(repr(r).encode()).digest())[:8]:
            print(f'      {name}: {r[2]} {cut(r[3])}:{r[4]} -> {cut(r[1])} | {source(r[3], r[4])} | listed: {r in out["project", "listed"]}')
    return out


def measure(project):
    global REPO
    REPO = project[0]
    print(f'\n===== {LANGUAGE}, {REPO}', flush=True)
    clone(*project)
    b = box(f'{REPO}-a')
    d = begin(b, 'old', 'old')
    first = links(b, 'old')
    work(b, d)
    left_behind = links(b, 'old')
    d.stop()
    b.keep('old')
    files = W / 'files' / REPO
    shutil.copytree(b.path(REPO), files, symlinks=True, ignore=shutil.ignore_patterns('.git'))
    fresh = {}
    for v in ('new', 'old'):
        f = box(f'{REPO}-f{v}', files)
        d = begin(f, v, f'new index with the {v} version')
        fresh[v] = links(f, v)
        d.stop()
        shutil.rmtree(f.d, ignore_errors=True)
    say(f'{REPO}: links: first index {len(first)}, left behind {len(left_behind)}, new index with the old version {len(fresh["old"])}, with the new version {len(fresh["new"])}')
    show_state('the store when the old version stopped', left_behind, fresh['new'])
    show_state('a new index with the old version', fresh['old'], fresh['new'])
    state = {}
    d = begin(b, 'old', 'old again')
    state['old'] = show_state('opened again with the old version', links(b, 'old'), fresh['new'], b)
    d.stop()
    b.use('old')
    t = time.time()
    d = begin(b, 'new', 'new version on the old store')
    say(f'{REPO}: the new version was at rest {time.time() - t:.0f} s after its start on the old store', json.dumps(d.timeline())[:700])
    after = links(b, 'new')
    state['new'] = show_state('opened with the new version', after, fresh['new'], b)
    r = b.call('index_repository', {'path': str(b.path(REPO))}, b.path(REPO), timeout=900)
    say(f'{REPO}: index_repository took {r.s:.0f} s:', short(r, 200))
    rest(d)
    state['again'] = show_state('and after index_repository', links(b, 'new'), fresh['new'], b)
    d.stop()
    for who in ('project', 'control'):
        o, n = state['old'], state['new']
        place = lambda rows: {(r[0], r[3], r[4], name_of(r[1])) for r in rows}
        worse = len(n[who]) > len(o[who]) or len(n[who, 'listed']) > len(o[who, 'listed'])
        VERDICTS.append((worse, f'{LANGUAGE}, {REPO}, {who}: {"WORSE" if worse else "THE SAME OR BETTER"}: wrong links {len(o[who])} with the old version, {len(n[who])} with the new one, {len(state["again"][who])} after '
                         f'index_repository; listed by find_usages {len(o[who, "listed"])}, {len(n[who, "listed"])}, {len(state["again"][who, "listed"])}; only with the new version: {len(place(n[who]) - place(o[who]))}'))
        print('RESULT', VERDICTS[-1][1], flush=True)
    shutil.rmtree(b.d, ignore_errors=True)
    return len({r for r in compare(left_behind, fresh['new'])[0] if own(r)})


def main():
    test_compare()
    (W / 'files').mkdir(exist_ok=True)
    for i, project in enumerate(PROJECTS):
        found = measure(project)
        if found >= ENOUGH:
            return
        print(f'RESULT {LANGUAGE}: only {found} wrong links in the own files of {project[0]}' + (', so a larger project follows' if i + 1 < len(PROJECTS) else ''), flush=True)


def give_up():
    time.sleep(max(1, left()))
    print(f'RESULT {LANGUAGE}: BAD, the time is over', flush=True)
    quit_all()
    os._exit(1)


threading.Thread(target=give_up, daemon=True).start()
good = False
try:
    main()
    good = True
    print(f'RESULT {LANGUAGE}: {"WORSE, see above" if any(w for w, _ in VERDICTS) else "PASS, nowhere worse than the old version"}', flush=True)
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT {LANGUAGE}: BAD, {type(e).__name__}: {str(e)[:600]}', flush=True)
quit_all()
sys.exit(0 if good and not any(w for w, _ in VERDICTS) else 1)
END_OF_GUESSES

step "the projects"
python3 $U/t/guesses.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary"; grep -E '^RESULT' $U/out.txt
step "end, code $rc"
exit $rc
