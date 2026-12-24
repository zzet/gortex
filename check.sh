#!/bin/bash
# After a save in a linked worktree of a large repository, now and then it takes seconds until the new text is read back. Does that happen more often than in
# v0.64.14 when the machine is busy, and does a longer limit for preparing the saved file help? Three versions on one machine, with half of its processors kept
# busy by other programs while files are saved and read:
#   v0.64.14
#   new         the commit below the one under test
#   new-600ms   the commit under test: a saved file has 600 ms in place of 200 ms to be prepared for reading
# Every version saves a change inside a function every 19 seconds, in two blocks of 400 seconds, one early and one late. Part 1 has the order v0.64.14, new,
# new-600ms, new-600ms, new, v0.64.14; part 2 the other way round. Slow is a save whose new text is read back after more than one second. For every save it prints
# whether the file was prepared in time and why not, and for every slow one what the daemon did.
set -uo pipefail
export WHICH=${PART:-1}; export PART=2   # only the linked worktree; the part of the check says in which order
MINUTES=${MINUTES:-170}
export UP_END=$(($(date +%s) + MINUTES * 60))
fail() { echo "RESULT: FAIL, $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"

step "the machine, part ${PART:-1}"
nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 1,2p; df -h / /mnt 2>/dev/null; uname -r; go version; python3 -c 'import sqlite3, sys; print("python", sys.version.split()[0], "sqlite", sqlite3.sqlite_version)'
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin/new $U/bin/new-600ms $U/bin/v0.64.14 $U/src $U/dl

step "build the two new versions"
LONG=$(git rev-parse 'HEAD^'); NEW=$(git rev-parse 'HEAD^^'); echo "commit under test: $LONG, below it: $NEW"
FILE=internal/indexer/project_source.go
[ "$(git diff --name-only "$NEW" "$LONG" | grep -v _test.go)" = $FILE ] || fail "more than one file differs between the two new versions"
git diff "$NEW" "$LONG" -- $FILE | grep "^[-+]const"
# The change that this check is about: without it, its numbers say nothing about the version.
git grep -q repoCouplingEndsSQL "$NEW" -- internal/graph/store_sqlite/reach_coupling.go || { echo "RESULT BAD the fixed order of the joins in the coupling reads is not in $NEW"; exit 1; }
for x in "BoundFiles internal/indexer/incremental_watcher_batch.go" "repoCouplingReposSQL internal/graph/store_sqlite/reach_coupling.go" "startFrontierReads internal/reach/reach.go"; do
  set -- $x; git grep -q "$1" "$NEW" -- "$2" && echo "what a save reads of the other repositories, $1: in this commit" || echo "what a save reads of the other repositories, $1: NOT in this commit"
done
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
git grep -q "const projectionBuildDeadline = 600 \* time.Millisecond" "$LONG" -- $FILE && git grep -q "const projectionBuildDeadline = 200 \* time.Millisecond" "$NEW" -- $FILE || fail "the limits are not 200 and 600 ms"
build() { git diff --quiet "$2" -- cmd internal go.mod || fail "the files are not those of $2"; go build -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$2")" -o $U/bin/$1/gortex ./cmd/gortex/ || fail "the build of $1 failed"; }
build new-600ms "$LONG"
git checkout -q "$NEW" -- $FILE internal/indexer/project_source_test.go; build new "$NEW"; git checkout -q HEAD -- internal
cmp -s $U/bin/new/gortex $U/bin/new-600ms/gortex && fail "the two new programs are the same"

step "download v0.64.14"
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || fail "no download of v0.64.14"; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum of v0.64.14"
mkdir $U/dl/x && tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl/x && cp "$(find $U/dl/x -type f -name gortex | head -1)" $U/bin/v0.64.14/gortex || fail "no program in the file of v0.64.14"
for v in v0.64.14 new new-600ms; do echo "$v: $(HOME=$U/t $U/bin/$v/gortex version 2>&1 | head -1)"; done

step "the repositories"
G="git -c user.name=t -c user.email=t@example.invalid -c gc.auto=0"
mkdir $U/src/gortex $U/src/gortex/upcheck && git archive --format=tar "$NEW" | tar -x -C $U/src/gortex || fail "no copy of this repository"
cat > $U/src/gortex/upcheck/routes.go <<'END_OF_ROUTES'
package upcheck

import "net/http"

func handle(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

// Routes adds the one route that the test renames.
func Routes(mux *http.ServeMux) { mux.HandleFunc("GET /upcheck0x", handle) }
END_OF_ROUTES
printf '\nfunc upcheck0x() int { return 0 }\n' >> $U/src/gortex/internal/indexer/watcher.go || fail "no file to save in the copy"
(cd $U/src/gortex && git init -q -b main && $G add -A -f && $G commit -qm "a copy") || fail "no commit in the copy"
for r in "zap uber-go/zap v1.27.0 fcf8ee58669e358bbd6460bef5c2ee7a53c0803a options.go" "cobra spf13/cobra v1.8.1 e94f6d0dd9a5e5738dca6bce03c4b1207ffbc0ec command.go"; do
  set -- $r
  git clone -q --depth 1 --branch "$3" "https://github.com/$2" $U/src/$1 2>/dev/null && [ "$(git -C $U/src/$1 rev-parse HEAD)" = "$4" ] || fail "no clone of $1 at $4"
  printf '\nfunc upcheck0x() int { return 0 }\n' >> $U/src/$1/$5
  (cd $U/src/$1 && git checkout -q -B main && $G commit -qam "a function to rename") || fail "no commit in $1"
done
for r in gortex zap cobra; do echo "$r: $(git -C $U/src/$r ls-files | wc -l) files, $(git -C $U/src/$r ls-files '*.go' | grep -vc '_test\.go$') of them Go without tests"; done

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

cat > $U/t/after.py <<'END_OF_AFTER'
"""How much processor time does a save cost, with all the work that follows it, how long does its author wait, and how much is written to the disk for it?
Two versions, turn by turn on one machine, for two kinds of saves:
  body     a function returns something else, all names stay
  rename   a function gets a new name

Both versions have a home of their own with a new index of the same three repositories: gortex (this repository, large), zap and cobra (small).
Only one version is worked with at a time, the other one is at rest. A phase starts when the daemon is at rest, and ends when it is at rest again after
the last save, at most 10 minutes later. At rest: for 15 seconds, less than 0.15 seconds of processor time in every second.
  fast     a save, then 2 seconds of nothing, in zap and cobra at the same time
  normal   one save about every 19 seconds in zap
  large    the same in gortex
Part 1 does this in the main checkout, without any other worktree. Part 2 gives every repository of the phases a linked worktree with one commit of its
own and saves only there. It starts when the worktrees are served from a layer over a finished base and the daemon is at rest. v0.64.14 gets its
worktrees first and has SETTLE seconds for it, a limit that was fixed before the run. If that is not enough for it, only the new version is measured.
COST lines have the values of a phase, TABLE lines the comparison. Waiting time: until the save is answered, and until a search finds the new name or the
new text of the function is read back. Written data: what the system counts as sent to the disk by the daemon, from the first save until it is at rest
again, and how much of it was appended to the log of the store. What is in the log is copied into the store later, so the part that is not copied yet at
the end is given too. Memory: how much the program has allocated, how often it was cleaned up, and how many of these clean-ups the program asked for.
PROFILE lines say what the time went into, per save, during the saves and after them, without the first turn if there are more:
the largest functions with everything they call, what started the work, and what the new version does more of. LOG lines: messages of the daemon per save."""
import gzip, traceback, urllib.request
from lib import *

SMALL = {'zap': 'options.go', 'cobra': 'command.go', 'gortex': 'internal/indexer/watcher.go'}
LINE = re.compile(r'func upcheck(\d+)x\(\) int \{ return (\d+) \}')
WHERE = '' if os.environ.get('PART', '1') == '1' else ', linked worktree'
KINDS = ('body', 'rename')
PACES = (('large', 152, 19.0, ('gortex',)),)
REPOS = ['gortex', 'zap', 'cobra']
FIRST = 5000   # the names of the linked worktrees start here, so that none is mistaken for one of the main checkout
OLD, NEW, LONG = 'v0.64.14', 'new', 'new-600ms'
ORDER = (OLD, NEW, LONG, LONG, NEW, OLD) if os.environ['WHICH'] == '1' else (LONG, NEW, OLD, OLD, NEW, LONG)
ROUNDS, REST, REST_USE, LIMIT, SETTLE = 4, 15, .15, 600, 5000
SHORT = os.environ.get('SHORT')   # to test this script itself: all of it with the smallest repository and few saves, and in part 3 without numbers of the older version
if SHORT:
    REPOS, PACES, ROUNDS = ['cobra'], (('fast', 12, 1.0, ('cobra',)),), 2
PHASES = tuple((f'{pace}, {kind}{WHERE}', kind, *rest) for pace, *rest in PACES for kind in KINDS)
median = lambda v: sorted(v)[(len(v) - 1) // 2] if len(v) % 2 else (sorted(v)[len(v) // 2 - 1] + sorted(v)[len(v) // 2]) / 2 if v else None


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


def contracts(b, seconds=25):
    """(state, answer) of one question for the contracts of every repository"""
    stop = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(time.time() + seconds))
    r = b.call('contracts', {'action': 'list', 'type': 'http', 'all_repos': True, 'limit': 5, 'wait_deadline': stop}, b.path('gortex' if b.path('gortex').exists() else sorted(x.name for x in b.repos.iterdir())[0]), timeout=seconds + 60)
    try:
        j = json.loads(r.out)
        a = j.get('contract_analysis') or {}
        return a.get('state') or ('complete' if r.rc == 0 and 'total' in j else 'unknown'), json.dumps({'contract_analysis': a, 'total': j.get('total')})
    except ValueError:
        return 'refused', short(r, 300)


def until_complete(b, limit):
    t, n, state, last = time.time(), 0, '', ''
    while time.time() - t < limit:
        n += 1
        state, last = contracts(b)
        if state == 'complete':
            return round(time.time() - t, 1), n, last
        time.sleep(1)
    return None, n, last


SIDES = {}


def machine():
    """time that the host took away from this machine, and all time"""
    v = list(map(int, P('/proc/stat').read_text().split('\n', 1)[0].split()[1:9]))
    return v[7], sum(v)


def client(b, root):
    return Mcp(b, 'cost-test', root, GORTEX_TOOLS='core')   # with the single tools, not the compact list


class Saver(threading.Thread):
    """changes a small function again and again through the tools, only while it is told to: what it returns (kind body) or its name (kind rename)"""

    def __init__(self, repo, b, root):
        super().__init__(daemon=True)
        self.f, self.id, self.rows, self.quit, self.pause, self.busy, self.kind = root / SMALL[repo], f'{repo}/{SMALL[repo]}::upcheck', [], False, None, False, ''
        self.calls, self.since, self.notes, self.ready = [], None, {}, {}
        self.i, self.n = map(int, LINE.search(self.f.read_text()).groups())
        self.m = client(b, root)
        self.start()

    def run(self):
        line = lambda i, n: f'func upcheck{i}x() int {{ return {n} }}'
        while not self.quit:
            pause = self.pause
            if pause is None:
                self.busy = False
                time.sleep(.05)
                continue
            self.busy = True
            i, n = (self.i + 1, self.n) if self.kind == 'rename' else (self.i, self.n + 1)
            t = time.time()
            bad, text = self.m.tool('edit_file', {'path': str(self.f), 'old_string': line(self.i, self.n), 'new_string': line(i, n)}, 180)
            ack = time.time() - t
            self.notes[t], self.ready[t] = view_of_the_file(text), prepared(text)
            if bad:
                self.rows.append((t, ack, None, text[:300]))
                time.sleep(1)
                continue
            self.i, self.n = i, n
            tool, args, sign = ('search_symbols', {'query': f'upcheck{i}x', 'limit': 5}, f'::upcheck{i}x') if self.kind == 'rename' else ('get_symbol_source', {'id': f'{self.id}{i}x'}, f'return {n} ')
            seen, reads, self.since = None, [], time.time()
            while time.time() - t < 60 and not self.quit:
                b = time.time()
                there, what, text = meaning(self.m.ask("tools/call", {"name": tool, "arguments": args}, 90), sign, self.kind)
                reads.append((b - t, time.time() - b, what, " ".join(text.split())[:400]))
                if there:
                    seen = time.time() - t
                    break
                time.sleep(.05)
            self.since = None
            self.calls.append((t, ack, seen, self.kind, pause, reads))
            self.rows.append((t, ack, seen, ''))
            until = time.time() + pause
            while time.time() < until and self.pause is not None and not self.quit:
                time.sleep(.05)

    def between(self, a, z):
        r = [x for x in list(self.rows) if a <= x[0] < z]
        acks, seen = sorted(x[1] for x in r if not x[3]), sorted(x[2] for x in r if x[2])
        return {'saves': len(acks), 'answered_median_s': round(median(acks), 3) if acks else None, 'answered_longest_s': round(acks[-1], 2) if acks else None,
                'found_longest_s': round(seen[-1], 2) if seen else None, 'not_found': len(acks) - len(seen), 'refused': [x[3] for x in r if x[3]][:2]}


def known(b, repo):
    try:
        return repo in records(b.store)
    except sqlite3.Error:
        return False


def fields(b):
    """the fields of one protobuf message: (number, value), a value is a number or bytes"""
    i, n = 0, len(b)
    def number():
        nonlocal i
        r = s = 0
        while True:
            c = b[i]
            i += 1
            r |= (c & 127) << s
            if c < 128:
                return r
            s += 7
    while i < n:
        k = number()
        if k & 7 == 0:
            yield k >> 3, number()
        elif k & 7 == 2:
            size = number()
            yield k >> 3, b[i:i + size]
            i += size
        else:
            i += 8 if k & 7 == 1 else 4


def numbers(v):
    """a repeated number, packed or not"""
    if isinstance(v, int):
        return [v]
    out, r, s = [], 0, 0
    for c in v:
        r |= (c & 127) << s
        s += 7
        if c < 128:
            out.append(r)
            r = s = 0
    return out


def profile(raw):
    """[(seconds, [function, outermost last])] of a processor profile"""
    samples, places, names, text = [], {}, {}, []
    for k, v in fields(gzip.decompress(raw) if raw[:2] == b'\x1f\x8b' else raw):
        if k == 2:
            where, value = [], []
            for a, x in fields(v):
                if a == 1:
                    where += numbers(x)
                elif a == 2:
                    value += numbers(x)
            samples.append((value[-1] / 1e9, where))
        elif k == 4:
            f = list(fields(v))
            places[dict(f)[1]] = [dict(fields(x))[1] for a, x in f if a == 4]
        elif k == 5:
            f = dict(fields(v))
            names[f[1]] = f.get(2, 0)
        elif k == 6:
            text.append(v.decode(errors='replace'))
    return [(s, [text[names[f]] for w in where for f in places.get(w, ())]) for s, where in samples]


def plain(name):
    name = re.sub(r'\[go\.shape.*?\](?=[.)]|$)', '', name)
    return re.sub(r'\.func\d+(\.\d+)*(\.func\d+(\.\d+)*)*', '.func', name.replace('github.com/zzet/gortex/', '').replace('internal/', ''))


def sums(samples):
    """seconds by function with everything it calls, seconds by the function that started the work"""
    all_of, starts = Counter(), Counter()
    for s, stack in samples:
        own = [plain(x) for x in stack if x.startswith('github.com/zzet/gortex/') or x.startswith('main.')]
        for x in set(own):
            all_of[x] += s
        starts[own[-1] if own else 'runtime, no code of the program: ' + (plain(stack[-1]) if stack else '?')] += s
        if any('gcBgMarkWorker' in x or 'gcAssist' in x for x in stack):
            all_of['(memory clean-up of the runtime)'] += s
    return all_of, starts


def distinct(counted, n):
    """the largest ones; a function that only passes the same work on is left out"""
    out, last = [], None
    for x, s in counted.most_common():
        if last is None or s < .97 * last:
            out.append((x, s))
            last = s
        if len(out) == n:
            break
    return out


class Record(threading.Thread):
    """one processor profile of the daemon"""

    def __init__(self, port, seconds):
        super().__init__(daemon=True)
        self.url, self.seconds, self.got, self.why = f'http://127.0.0.1:{port}/debug/pprof/profile?seconds={int(seconds)}', seconds, [], ''
        self.start()

    def run(self):
        try:
            with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(self.url, timeout=self.seconds + 90) as r:
                self.got = profile(r.read())
        except Exception as e:
            self.why = f'{type(e).__name__}: {e}'


class Side:
    """one version with its own home, index and programs that save"""

    def __init__(self, v, repos):
        n = (OLD, NEW, LONG).index(v)
        self.v, self.port, self.blocks = v, 6061 + n, []
        self.b = Box('abc'[n], repos)
        self.b.go = False   # no compiler check: it belongs to the start and needs a lot of memory
        (self.b.home / '.gortex').mkdir()
        (self.b.home / '.gortex/config.yaml').write_text('repos:\n' + ''.join(f'  - path: {self.b.path(r)}\n    name: {r}\n    workspace: {"other" if r == "cobra" else "demo"}\n' for r in repos))
        self.b.install(v)
        self.repos, self.turns, self.savers, self.trees, self.linked = repos, {}, {}, {}, None
        self.up()
        for r in repos:
            t = time.time()
            while not known(self.b, r) and time.time() - t < 1200:   # right after a start it is refused at once
                q = self.b.sh(f'gortex track {self.b.path(r)}', timeout=1200)
                if q.rc == 0:
                    say(f'track {r}: {q.s} s', short(q, 200))
                    break
                time.sleep(2)
        took, n, last = until_complete(self.b, 300)
        say(f'{v}: contracts complete after {took} s, {n} questions: {last}')
        say(f'{v} is quiet after', quiet(self.b, self.d, 900, 8), 's')
        self.join()

    def up(self, **more):
        self.d = Daemon(self.b, self.v, GORTEX_DAEMON_PPROF_ADDR=f'127.0.0.1:{self.port}', **more)
        if self.d.r.rc:
            self.d.quit = True
            raise Fail(f'{self.v} did not start: ' + short(self.d.r, 600))
        say(f'{self.v} is quiet after', quiet(self.b, self.d, 2700, 8), 's')

    def join(self):
        self.savers = {r: Saver(r, self.b, self.b.path(r)) for r in self.repos}

    def link(self, repos, limit=1200):
        """each repository gets a linked worktree with one commit of its own; from now on the saves go there"""
        self.leave()
        self.rest(600)
        name, self.linked = f'upcheck{FIRST}x', time.time()
        self.trees = {r: self.b.repos / f'{r}-tree' for r in repos}
        for r, root in self.trees.items():
            t = time.time()
            self.b.git(self.b.path(r), 'worktree', 'add', '-q', '-b', 'work', str(root))
            f = root / SMALL[r]
            f.write_text(re.sub(r'upcheck\d+x', name, f.read_text()))
            self.b.git(root, 'commit', '-qam', 'a commit of its own')
            m, text = client(self.b, root), ''
            while f'::{name}' not in text:
                if time.time() - t > limit:
                    raise Fail(f'{self.v}: no answer from the worktree of {r} after {limit} s: {text[:300]}')
                time.sleep(2)
                text = m.tool('search_symbols', {'query': name, 'limit': 5}, 90)[1]
            say(f'{self.v}: the linked worktree of {r} answers after {time.time() - t:.0f} s')
            m.close()
        self.savers = {r: Saver(r, self.b, root) for r, root in self.trees.items()}

    def missing(self, root):
        """what this worktree still waits for, empty if it is served from a layer over a finished base"""
        try:
            got = one(self.b.store, 'SELECT r.state, coalesce(g.base_generation_id, 0), coalesce((SELECT max(d.active_generation_id) FROM dedicated_graphs d WHERE d.family_id = c.family_id), 0) '
                      'FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id WHERE c.root_path = ?', str(root))
        except sqlite3.Error as e:
            return f'no look into the store, {e}'
        if not got:
            return 'no layer yet'
        state, over, base = got[0]
        return '' if base and (state, over) == ('active', base) else f'{state}, layer over {over or "the main checkout"}, finished base {base or "none"}'

    def settle(self, limit):
        """asks each worktree a question now and then until they are served from a layer over a finished base, then waits until the daemon is at rest; at most this many seconds after they were added"""
        why, looks = '', 0
        while (left_over := limit - (time.time() - self.linked)) > 0:
            why = '; '.join(f'{r}: {x}' for r, root in self.trees.items() if (x := self.missing(root)))
            if looks % 60 == 0 or not why:
                say(f'{self.v}, {time.time() - self.linked:.0f} s after the worktrees were added: {why or "all served from a layer over a finished base"}')
            looks += 1
            if why and looks % 3 == 1:   # a layer only moves to a new base when somebody uses its worktree
                for s in self.savers.values():
                    s.m.tool('search_symbols', {'query': 'upcheck', 'limit': 5}, 90)
            if not why and self.rest(left_over)[0] is not None:
                say(f'{self.v}: ready and at rest {time.time() - self.linked:.0f} s after the worktrees were added')
                return
            time.sleep(5)
        try:
            wrong = one(self.b.store, "SELECT generation_kind, state, substr(error, 1, 160), count(*) FROM view_generations WHERE error <> '' GROUP BY 1, 2, 3")
        except sqlite3.Error as e:
            wrong = e
        raise Fail(f'{self.v} was not ready {limit} s after its worktrees were added: {why or "never at rest"}; builds with an error: {wrong or "none"}')

    def leave(self):
        for s in self.savers.values():
            s.quit = True
            s.join(10)
            try:
                s.m.close()
            except Exception:
                pass
        self.savers = {}

    def helpers(self):
        """processor time of the programs that the daemon started, for example git"""
        try:
            f = P(f'/proc/{self.d.pid}/stat').read_text().rsplit(')', 1)[1].split()
            return sum(map(int, f[13:15])) / os.sysconf('SC_CLK_TCK')
        except (OSError, IndexError):
            return 0

    def written(self):
        """bytes that the daemon has sent to the disk, frames it has appended to the log of the store, and those of them that are not copied into the store yet"""
        try:
            sent = int(re.search(r'^write_bytes: (\d+)', P(f'/proc/{self.d.pid}/io').read_text(), re.M)[1])
        except (OSError, TypeError):
            sent = 0
        return sent, self.d.older + self.d.frames, self.d.frames - self.d.copied

    def rest(self, limit):
        """waits until the daemon is at rest: (when the rest began, its processor time then), or None in place of the time"""
        start, used, okay, begun = time.time(), self.d.cpu(), 0, (time.time(), self.d.cpu(), self.helpers())
        while time.time() - start < limit:
            time.sleep(1)
            now = self.d.cpu()
            if now - used < REST_USE:
                okay += 1
            else:
                okay, begun = 0, (time.time(), now, self.helpers())
            used = now
            if okay >= REST:
                return begun
        return None, used, self.helpers()

    def memory(self):
        """bytes that the program has ever allocated, clean-ups of its memory, those of them that it asked for, bytes in use"""
        with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(f'http://127.0.0.1:{self.port}/debug/pprof/heap?debug=1', timeout=60) as r:
            text = r.read().decode(errors='replace')
        return [int(re.search(rf'^# {k} = (\d+)', text, re.M)[1]) for k in ('TotalAlloc', 'NumGC', 'NumForcedGC', 'HeapAlloc')]

    def phase(self, number, name, kind, seconds, pause, repos, measured=True):
        before, had = self.rest(300), self.memory()
        idle, t = self.d.cpu(), time.time()
        time.sleep(10)
        idle = (self.d.cpu() - idle) / (time.time() - t)
        rivals = [s for v, s in SIDES.items() if v != self.v]
        p = Record(self.port, seconds)
        a, used, kids, wrote, host, idler = time.time(), self.d.cpu(), self.helpers(), self.written(), machine(), sum(s.d.cpu() for s in rivals)
        load = Load()
        for r in repos:
            self.savers[r].kind, self.savers[r].pause = kind, pause
        time.sleep(seconds)
        for r in repos:
            self.savers[r].pause = None
        z, during = time.time(), self.d.cpu() - used
        t = time.time()
        while any(self.savers[r].busy for r in repos) and time.time() - t < 70:
            time.sleep(.1)
        shares = load.end()
        self.blocks.append((number, a, time.time(), shares))
        p.join(60)
        q = Record(self.port, 25)
        then, total, theirs = self.rest(LIMIT)
        now, taken, idler = self.written(), machine(), (sum(s.d.cpu() for s in rivals) - idler) / (time.time() - a)
        q.join(90)
        has = self.memory()
        saves = {r: self.savers[r].between(a, z + 70) for r in repos}
        good = [x for r in repos for x in list(self.savers[r].rows) if a <= x[0] < z + 70 and not x[3]]
        answers, founds = [x[1] for x in good], [x[2] for x in good if x[2]]
        n = sum(x['saves'] for x in saves.values())
        row = {'saves': n, 'processor_s': round(total - used, 2), 'per_save_s': round((total - used) / n, 4) if n else None, 'during_the_saves_s': round(during, 2), 'after_them_s': round(total - used - during, 2),
               'by_helpers_s': round(theirs - kids, 2), 'at_rest_s_after_the_last': round(then - z, 1) if then else None, 'idle_use_before': round(idle, 3), 'was_at_rest_before': before[0] is not None,
               'found_longest_s': max((x['found_longest_s'] or 0 for x in saves.values()), default=None), 'not_found': sum(x['not_found'] for x in saves.values()), 'refused': [y for x in saves.values() for y in x['refused']][:2],
               'answered_median_s': round(median(answers), 4) if answers else None, 'answered_longest_s': round(max(answers), 2) if answers else None, 'found_median_s': round(median(founds), 4) if founds else None,
               'written_mib': round((now[0] - wrote[0]) / 2**20, 2), 'to_the_log_mib': round((now[1] - wrote[1]) * 4120 / 2**20, 2), 'not_copied_yet_mib': round(now[2] * 4096 / 2**20, 2),
               'allocated_mib': round((has[0] - had[0]) / 2**20, 1), 'clean_ups': has[1] - had[1], 'asked_for': has[2] - had[2], 'memory_in_use_mib': round(had[3] / 2**20),
               'taken_by_the_host_percent': round(100 * (taken[0] - host[0]) / max(1, taken[1] - host[1]), 2), 'use_of_the_other_version': round(idler, 3)}
        if p.why or q.why:
            row['no_profile'] = [p.why, q.why]
        print(f'COST {self.v} | turn {number} | {name} |', json.dumps(row), flush=True)
        if measured and n:
            end = then or time.time()
            self.turns.setdefault(name, {})[number] = n, p.got, q.got, Counter(m for s, m, _ in self.d.events() if a <= self.d.t0 + s <= end + 1)
        return {'version': self.v, 'turn': number, 'phase': name, **row, 'answers': answers, 'founds': founds}

    def end(self):
        self.leave()
        self.d.stop()


class Load:
    """half of the processors are kept busy by plain programs of normal priority, like a build beside the editor"""

    def __init__(self):
        self.t = time.time()
        self.all = [subprocess.Popen([sys.executable, '-c', 'import time\ne = time.time() + 1200\nwhile time.time() < e:\n    pass']) for _ in range(max(1, os.cpu_count() // 2))]

    def end(self):
        """stops them; the share of one processor that each of them got"""
        shares = []
        for p in self.all:
            try:
                f = P(f'/proc/{p.pid}/stat').read_text().rsplit(')', 1)[1].split()
                shares.append(round(sum(map(int, f[11:13])) / os.sysconf('SC_CLK_TCK') / (time.time() - self.t), 2))
            except (OSError, IndexError):
                shares.append(0)
            p.kill()
            p.wait()
        return shares


def show_profiles(sides):
    for name, *_ in PHASES:
        kept = {}
        for v, s in sides.items():
            t = s.turns.get(name, {})
            some = [x for k, x in t.items() if k > 1] or list(t.values())
            kept[v] = max(1, sum(x[0] for x in some)), [y for x in some for y in x[1]], [y for x in some for y in x[2]], sum((x[3] for x in some), Counter())
        for part, title in ((1, 'during the saves'), (2, 'after them')):
            got = {v: sums(x[part]) for v, x in kept.items()}
            per = lambda v, which, x: got[v][which][x] / kept[v][0]
            for v, (all_of, starts) in got.items():
                n, whole = kept[v][0], sum(x[0] for x in kept[v][part])
                print(f'PROFILE {name}, {title} | {v} | {whole:.1f} s in {n} saves, {1000 * whole / n:.0f} ms per save', flush=True)
                print('    started by:   ' + '; '.join(f'{1000 * s / n:.0f} ms {x}' for x, s in starts.most_common(10)))
                for x, s in distinct(all_of, 10):
                    print(f'    {1000 * s / n:7.0f} ms  {x}')
            if len(got) == 2:
                for which, what in ((1, 'by what started it'), (0, 'by function')):
                    names = set(got[OLD][which]) | set(got[NEW][which])
                    for x in sorted(names, key=lambda x: per(OLD, which, x) - per(NEW, which, x))[:14 if which else 40]:
                        if per(NEW, which, x) - per(OLD, which, x) > .001:
                            print(f'    more {what}: {1000 * per(OLD, which, x):6.0f} -> {1000 * per(NEW, which, x):6.0f} ms  {x}')
                    for x in sorted(names, key=lambda x: per(NEW, which, x) - per(OLD, which, x))[:8]:
                        if per(OLD, which, x) - per(NEW, which, x) > .002:
                            print(f'    less {what}: {1000 * per(OLD, which, x):6.0f} -> {1000 * per(NEW, which, x):6.0f} ms  {x}')
        if len(kept) == 2:
            a, b = (Counter({m: c / kept[v][0] for m, c in kept[v][3].items()}) for v in (OLD, NEW))
            for m in sorted(set(a) | set(b), key=lambda m: -abs(b[m] - a[m]))[:25]:
                print(f'LOG {name} | per save {a[m]:.2f} -> {b[m]:.2f} | {m[:150]}')


SAYS = ('fallback_reason', 'base_changed', 'stale', 'missing', 'index_frozen', 'worktree_mismatch', 'extractor_stale_langs', 'relations_pending', 'background_state',
        'warming', 'pending_file_count', 'data_state', 'incomplete', 'index_warning', 'stale_files', 'warmup_incomplete', 'graph_freshness')


def says(body, envelope):
    """What an answer says about itself: which view it comes from, whether it is exact and complete, and every warning."""
    places = [x for x in (body, body.get('freshness') if isinstance(body, dict) else None, envelope, envelope.get('freshness')) if isinstance(x, dict)]
    said = {}
    for x in places:
        for k, v in x.items():
            if k in ('exact', 'complete') or k in SAYS and v not in (None, False, '', 0, [], {}):
                said.setdefault(k, v if isinstance(v, (str, bool, int)) else 'yes')
            elif k == 'actual_view':
                said.setdefault('view', str(v).split(':')[0])
            elif k == 'caveat' and isinstance(v, dict):
                said.setdefault('caveat', v.get('class'))
    return ' '.join(f'{k}={v}' for k, v in sorted(said.items())) or 'nothing'


def hinted(note):
    """Does the answer say that it may be wrong? That the name may be mistyped is no such hint."""
    return 'exact=False' in note or 'complete=False' in note or re.search(r'(?:^| )(?!exact|complete|view|caveat)[a-z_]+=', note) is not None


class Stacks(threading.Thread):
    """takes the stacks of the daemon while the answer to a read is outstanding: after 1, 3 and 6 seconds"""

    def __init__(self, side):
        super().__init__(daemon=True)
        self.side, self.got, self.quit = side, [], False
        self.start()

    def run(self):
        last, had = None, set()
        while not self.quit:
            time.sleep(.1)
            for s in list(self.side.savers.values()):
                b = s.since
                if b is None:
                    continue
                if last != b:
                    last, had = b, set()
                for limit in (1, 3, 6):
                    if time.time() - b >= limit and limit not in had:
                        had.add(limit)
                        try:
                            with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(f'http://127.0.0.1:{self.side.port}/debug/pprof/goroutine?debug=2', timeout=30) as r:
                                self.got.append((b, limit, r.read().decode(errors='replace')))
                        except Exception as e:
                            self.got.append((b, limit, f'goroutine 0 [no stacks, {type(e).__name__}: {e}]:'))


class Layers(threading.Thread):
    """notes every change of the layers that the worktree is served from, and of its three newest ones, four times a second"""

    def __init__(self, side):
        super().__init__(daemon=True)
        self.side, self.got, self.quit = side, [], False
        self.start()

    def look(self):
        root = next(iter(self.side.trees.values()), None)
        if root is None:
            return None
        r = one(self.side.b.store, 'SELECT r.checkout_id, r.state, r.commit_generation_id, r.dirty_generation_id FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id WHERE c.root_path = ?', str(root))
        if not r:
            return 'no layer in use'
        some = one(self.side.b.store, 'SELECT generation_id, generation_kind, state FROM view_generations WHERE checkout_id = ? ORDER BY generation_id DESC LIMIT 3', r[0][0])
        return f'in use: commit {r[0][2]}, edits {r[0][3]}, {r[0][1]}; newest: ' + ', '.join(f'{g} {kind} {state}' for g, kind, state in some)

    def run(self):
        last = None
        while not self.quit:
            try:
                now = self.look()
            except sqlite3.Error as e:
                now = f'no look into the store: {e}'
            if now != last:
                self.got.append((time.time(), now))
                last = now
            time.sleep(.25)


def stacks(text, own=16):
    """[(how many, state, functions from the inside out)], those that answer a question first"""
    seen = Counter()
    for block in text.split('\n\n'):
        lines = block.strip().split('\n')
        if not lines[0].startswith('goroutine '):
            continue
        state = re.sub(r'\d+ minutes', 'minutes', lines[0].split('[', 1)[-1].rstrip(']:').replace(', locked to thread', ''))
        names = [l[11:].split(' in goroutine')[0] if l.startswith('created by ') else l.rsplit('(', 1)[0] for l in lines[1:] if l and not l.startswith('\t')]
        mine = [plain(x) for x in names if 'zzet/gortex/' in x or x.startswith('main.')]
        if mine:
            seen[(state, ' < '.join(mine[:own]))] += 1
    first = lambda x: (0 if 'mcp.' in x[0][1] else 1 if 'CheckoutCoordinator' in x[0][1] else 2, -x[1])
    return [(n, state, names) for (state, names), n in sorted(seen.items(), key=first)]


def prepared(text):
    """Was the saved file prepared for reading when the save was answered, and if not, why?"""
    try:
        body = json.loads(text)
    except ValueError:
        return False, 'the answer is not JSON'
    if not isinstance(body, dict):
        return False, 'the answer is no object'
    view = body.get('file_view')
    view = view if isinstance(view, dict) else {'state': view}
    if view.get('state') == 'projected':
        return True, ''
    fresh = body.get('freshness')
    return False, str(view.get('reason') or body.get('file_reason') or (fresh or {}).get('file_reason') or view.get('state') or 'no reason given')


def view_of_the_file(text):
    """What the answer to a save says about the views of the file, and the end of the answer"""
    try:
        body = json.loads(text)
    except ValueError:
        return "not JSON: " + " ".join(text.split())[-400:], text
    some = {k: x for k, x in body.items() if re.search(r"view|readback|reason|pending|state|stale|fresh|visib|ack", k)} if isinstance(body, dict) else body
    return json.dumps(some)[:500], " ".join(text.split())


def meaning(m, sign, kind):
    """What a read answered: the new text, older text, nothing or a refusal, and whether it says that it may be out of date"""
    if 'error' in m:
        return False, 'REFUSED', json.dumps(m['error'])
    r = m.get('result', {})
    text = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text') or json.dumps(r.get('structuredContent', r))
    if r.get('isError'):
        return False, 'REFUSED', text
    if sign in text:
        return True, 'the new text', ''
    try:
        body = json.loads(text)
    except ValueError:
        body = r.get('structuredContent')
    note = says(body if isinstance(body, dict) else {}, r.get('_meta') or {})
    what = ('older text' if re.search(r'return \d+ ', text) else 'something else') if kind == 'body' else 'the new name is not in it'
    return False, f'{what} {"WITH" if hinted(note) else "WITHOUT"} a hint ({note})', text


def report(side, shots, layers):
    v = side.v
    events, told = side.d.events(), Counter()
    notes = {t: x for s in side.savers.values() for t, x in list(s.notes.items())}
    every = sorted((c for s in side.savers.values() for c in list(s.calls)), key=lambda c: c[0])
    for kind, pace in sorted({(c[3], c[4]) for c in every}):
        rows = [c for c in every if (c[3], c[4]) == (kind, pace)]
        found = sorted(c[2] for c in rows if c[2])
        over = lambda n: sum(1 for x in found if x > n)
        print(f'RESULT reads after a save, {kind}, one every {pace:.0f} s, {v}: {len(rows)} saves, middle {median(found) or 0:.3f} s, over 1 s: {over(1)}, over 2 s: {over(2)}, over 5 s: {over(5)}, not found in 60 s: {len(rows) - len(found)}, the longest: '
              f'{[round(x, 2) for x in found[::-1][:14]]}', flush=True)
    for i, (t, ack, seen, kind, pace, reads) in enumerate(every):
        slow, after = seen is None or seen > 1, every[i + 1][0] if i + 1 < len(every) else t + 60
        begin = every[i - 1][0] if i else t - 60
        for x in {what for *_, what, _ in reads if what != 'the new text'}:
            told[x.split(' (')[0]] += 1
        was = [(b, x) for b, x in layers.got if b <= t]
        print(f'{"SLOW" if slow else "SAVE"} {v}, {kind}, save {i + 1}, {t - begin:.1f} s after the one before, {t - side.d.t0:.2f} s after the start: answered after {ack:.3f} s, new text after '
              f'{"60 s not there" if seen is None else f"{seen:.2f} s"}, {len(reads)} reads | layers at the save, unchanged for {t - was[-1][0] if was else 0:.1f} s: {was[-1][1] if was else "unknown"}', flush=True)
        note, whole = notes.get(t, ("no answer kept", ""))
        print(f"    the save was answered with {note}", flush=True)
        if slow:
            print(f"    the whole answer: {whole[:1200]}", flush=True)
        for b, x in layers.got:
            if t < b < min(after, t + 45):
                print(f'    layers {b - t:7.2f} s {x}', flush=True)
        steps = [(side.d.t0 + s - t, m.split(': ', 1)[-1]) for s, m, _ in events if t - 25 <= side.d.t0 + s <= min(after, t + 45) and re.match(r'checkout coordinator: |indexer: working-tree build phases', m)]
        print('    steps  ' + '; '.join(f'{a:.1f} s {m}' for a, m in steps)[:1500], flush=True)
        if not slow:
            continue
        last = None
        for b, took, what, text in reads:
            if (what, text) != last or took > .5:
                print(f'    read at {b:6.2f} s took {took:6.2f} s: {what} {text}', flush=True)
            last = what, text
        z = t + (seen or 60)
        lines = [(s, m, j) for s, m, j in events if t - 3 <= side.d.t0 + s <= z + 1]
        for s, m, j in lines[:80]:
            print(f'    log {side.d.t0 + s - t:7.2f} s {m} ' + json.dumps({k: x for k, x in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'stacktrace')})[:260], flush=True)
        if len(lines) > 80:
            print(f'    and {len(lines) - 80} more messages', flush=True)
        for b, limit, text in shots.got:
            if t <= b <= z:
                print(f'    stacks after {limit} s of reading:', flush=True)
                for n, state, names in stacks(text)[:40]:
                    print(f'      {n} x [{state}] {names}'[:900], flush=True)
    print(f'RESULT answers before the new text was there, {v}, number of saves with each: {dict(told) or "none"}', flush=True)


def verdict(side, title=""):
    """the numbers that decide, for one version on this machine"""
    ready = {t: x for s in side.savers.values() for t, x in list(s.ready.items())}
    rows = sorted((c for s in side.savers.values() for c in list(s.calls) if c[4] == 19.0 and c[3] == 'body'), key=lambda c: c[0])
    slow = lambda c: c[2] is None or c[2] > 1
    late = [c for c in rows if not ready.get(c[0], (False, ''))[0]]
    acks = sorted(c[1] for c in rows)
    print(f'RESULT {title}under load, {side.v}: {len(rows)} saves, slow {sum(map(slow, rows))}, never found {sum(1 for c in rows if c[2] is None)}, answered after {median(acks) or 0:.4f} s in the middle, longest {acks[-1] if acks else 0:.2f} s, '
          f'answers over 0.2 s: {sum(1 for x in acks if x > .2)}, over 0.6 s: {sum(1 for x in acks if x > .6)}', flush=True)
    print(f'RESULT {title}prepared, {side.v}: in time {len(rows) - len(late)}, of them slow {sum(1 for c in rows if slow(c) and c not in late)}; not in time {len(late)}, of them slow {sum(map(slow, late))}; '
          f'reasons {dict(Counter(ready.get(c[0], (False, "unknown"))[1] for c in late)) or "none"}', flush=True)
    for number, a, z, shares in side.blocks:
        own = [c for c in rows if a <= c[0] < z]
        if own:
            print(f'RESULT {title}block {number}, {side.v}: {len(own)} saves, slow {sum(map(slow, own))}, not prepared in time {sum(1 for c in own if c in late)}, longest {max((c[2] or 60) for c in own):.2f} s, the busy programs got {shares} of a processor', flush=True)


def main():
    v, t = LONG, time.time()
    s = SIDES[v] = Side(v, ['cobra'])   # does everything work? With the smallest repository, before the long steps
    s.link(['cobra'], 300)
    shots, layers = Stacks(s), Layers(s)
    try:
        s.settle(400)
    except Fail as e:
        say('the trial goes on:', e)
    for kind in KINDS:
        s.phase(0, f'trial, {kind}{WHERE}', kind, 12, 1.0, ('cobra',), False)
    x = s.savers['cobra']
    if not x.calls or not layers.got or 'in use' not in layers.got[-1][1]:
        raise Fail(f'the trial has no reads or no layers: {len(x.calls)}, {layers.got[-2:]}')
    b = time.time()
    x.since = b   # a read that never ends: are its stacks taken, and does the report show it?
    time.sleep(4)
    x.since = None
    x.calls.append((b, .1, 4.0, 'a test', 1.0, [(.1, 3.9, 'older text', 'a made-up read, to test the report')]))
    if len(shots.got) < 2 or not all(stacks(text) for _, _, text in shots.got):
        raise Fail(f'the trial has no stacks: {[text[:200] for _, _, text in shots.got]}')
    for n, state, names in stacks(shots.got[-1][2])[:5]:
        print(f'  trial, {n} x [{state}] {names}'[:300], flush=True)
    if not any(ok for ok, _ in x.ready.values()) or not s.blocks or min(s.blocks[-1][3]) <= 0:
        raise Fail(f'the trial has no prepared file or no busy programs: {list(x.ready.values())[:5]}, {s.blocks}')
    if prepared('{"file_view": {"state": "unavailable", "reason": "build_deadline"}}') != (False, 'build_deadline'):
        raise Fail('the reason is not found')
    report(s, shots, layers)
    x.calls = [(*c[:4], 19.0, c[5]) for c in x.calls] + [(b, .1, 4.0, "body", 19.0, [])]
    verdict(s, "trial, with one made-up slow save, ")
    shots.quit = layers.quit = True
    s.end()
    print(f'RESULT trial: OK | took {time.time() - t:.0f} s', flush=True)
    quit_all()
    SIDES.clear()
    watch = {}
    try:
        for v in (OLD, NEW, LONG):   # v0.64.14 needs the most time for its worktree, so it comes first
            s = SIDES[v] = Side(v, REPOS)
            s.link(['gortex'])
        for s in SIDES.values():
            s.settle(SETTLE)
        watch = {v: (Stacks(s), Layers(s)) for v, s in SIDES.items()}
        done = 0
        for i, v in enumerate(ORDER, 1):
            if left() < 400 + 500:
                say(f'no time for block {i}, {v}')
                continue
            SIDES[v].phase(i, f'large, body{WHERE}, under load', 'body', 400, 19.0, ('gortex',), False)
            done += 1
        for v, s in SIDES.items():
            report(s, *watch[v])
        for s in SIDES.values():
            verdict(s)
        print(f'RESULT all blocks: {"PASS" if done == len(ORDER) else "FAIL"}, {done} of {len(ORDER)}', flush=True)
    finally:
        for x in watch.values():
            for y in x:
                y.quit = True
        for s in SIDES.values():
            s.end()
    print('RESULT slow reads: done', flush=True)
    return True


def give_up():
    time.sleep(max(1, left()))
    print('RESULT: FAIL, the time is over', flush=True)
    quit_all()
    os._exit(1)


threading.Thread(target=give_up, daemon=True).start()
try:
    good = main()
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT cost of a save: FAIL, no numbers: {type(e).__name__}: {str(e)[:600]}', flush=True)
    good = False
quit_all()
sys.exit(0 if good else 1)
END_OF_AFTER

step "measure"
python3 $U/t/after.py 2>&1 | tee $U/out.txt; rc=$?
echo; echo "================ summary"; grep -E "^(RESULT|SLOW)" $U/out.txt
grep -q "^RESULT slow reads: done" $U/out.txt || rc=1
step "end, code $rc"
exit $rc
