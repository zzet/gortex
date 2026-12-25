#!/bin/bash
# How long does a first index take before and after pull request 2986 (a Go call binds only to the folder of the imported package)?
# before: its merge base with main. after: its head. Both are built here in the same way.
# Part 1: a Go project with a go.mod (caddy v2.10.2). Part 2: the same without the go.mod, because the change compares folder names only there.
# The limit is in the text of first.py below.
TRIAL=no   # yes: 4 saves of each kind in part 2, to test this script. It decides nothing
set -uo pipefail
export UP_END=$(($(date +%s) + 70 * 60))
fail() { echo "RESULT BAD: $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
[ "$TRIAL" = no ] || PART=2
export ROUNDS=12 SAVES=0 COMMITS=0
[ "$TRIAL" = no ] || export SAVES=4 COMMITS=4

step "the machine, part $PART"
nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 1,2p; go version; python3 --version
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin $U/src $U/w

step "build both commits"
A=e48381facc228be0ab255d34eb882c8a4778cf33 B=e5d1cc60adec851a28c3a35900981bce0694d769
git fetch -q origin "$B" 2>/dev/null || git fetch -q origin refs/pull/2986/head || fail "the pull request cannot be fetched"
git fetch -q origin +refs/heads/main:refs/remotes/origin/main || fail "main cannot be fetched"
[ "$(git merge-base "$B" origin/main)" = "$A" ] || fail "$A is not the merge base of $B with main"
echo "before = $A, after = $B"; git log --format='  %h %s' "$A..$B"; git diff --stat "$A" "$B" | cat
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
for x in "before $A" "after $B"; do
  set -- $x; mkdir -p $U/bin/$1
  git worktree add -q --detach $U/w/$1 "$2" || fail "no checkout of $1"
  (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.64.15 -X main.commit=${2:0:9}" -o $U/bin/$1/gortex ./cmd/gortex/) || fail "the build of $1 failed"
  echo "$1: $(HOME=$U/t $U/bin/$1/gortex version 2>&1 | head -1), built from $2"
done

step "the project"
G="git -c user.name=t -c user.email=t@example.invalid -c gc.auto=0"
P=$U/src/demo
case $PART in
1|2) set -- caddyserver/caddy v2.10.2 551f793700fe1550845c824470b623fd1aa03d36; export PROJECT=go MODULE=github.com/caddyserver/caddy/v2 FILE=modules/caddyhttp/reverseproxy/reverseproxy.go DEP=modules/upcheckdep/dep.go;;
4) set -- "this repository," internal ""; export PROJECT=go MODULE=github.com/zzet/gortex/internal FILE=indexer/watcher.go DEP=graph/upcheckdep/dep.go; [ "$TRIAL" = yes ] || export SAVES=30; export COMMITS=0;;
*) set -- pallets/click 8.1.8 934813e4d421071a1b3db3973c02fe2721359a6e; export PROJECT=python FILE=src/click/core.py DEP=src/click/upcheckdep.py;;
esac
if [ $PART = 4 ]; then
  mkdir -p $U/src/whole $P && git archive "$A" internal | tar -x -C $U/src/whole && cp -a $U/src/whole/internal/. $P/ && find $P -name '*_test.go' -delete && find $P -name go.mod -delete && git -C $P init -q || fail "no copy of the folder"
else git clone -q --depth 1 --branch "$2" "https://github.com/$1" $P 2>/dev/null && [ "$(git -C $P rev-parse HEAD)" = "$3" ] || fail "no clone of $1 at $3"
fi
export TITLE="$1 $2"
if [ $PROJECT = go ]; then
  mkdir -p $P/${DEP%/*}
  printf 'package upcheckdep\n\n// Reached is called by the functions that the test saves.\nfunc Reached(v string) string { return v }\n' > $P/$DEP
  sed -i -E 's#^\t"(github.com/caddyserver/caddy/v2/modules/caddyhttp/rewrite|github.com/zzet/gortex/internal/graph)"$#&\n\t"'"$MODULE/${DEP%/*}"'"#' $P/$FILE
  grep -q '/upcheckdep"$' $P/$FILE || fail "the import is not in $FILE"
  cat >> $P/$FILE <<'END_OF_GO'

func upcheck0x(v string) string {
	n := 0 // upcheck
	v = strings.TrimSpace(v)
	if v == "" {
		return fmt.Errorf("nothing at %d", n).Error()
	}
	LOG_THE_VALUE
	return upcheckdep.Reached(strings.ToLower(v)) + fmt.Sprint(n)
}
END_OF_GO
  [ $PART = 4 ] && L='fmt.Println(graph.IsUnresolvedTarget(v))' || L='caddy.Log().Named("upcheck").Debug(v)'
  sed -i "s/^\tLOG_THE_VALUE\$/\t$L/" $P/$FILE
  gofmt -w $P/$FILE   # it also sorts the added import
  (cd $P && ! grep -q LOG_THE_VALUE $FILE && [ -z "$(gofmt -l $FILE $DEP)" ] && { [ $PART = 4 ] || go vet ./modules/upcheckdep; }) || fail "the added Go code is wrong"
  [ $PART != 4 ] || TITLE="$TITLE without go.mod, times for information only"
  if [ $PART = 2 ]; then rm $P/go.mod $P/go.sum; TITLE="$TITLE without go.mod"; fi
else
  printf 'def reached(v):\n    return v\n' > $P/$DEP
  cat >> $P/$FILE <<'END_OF_PYTHON'


from .upcheckdep import reached


def upcheck0x(v):
    n = 0  # upcheck
    v = str(v).strip()
    if not v:
        raise ValueError("nothing")
    return reached(v.lower()) + str(n)
END_OF_PYTHON
  python3 -m py_compile $P/$FILE || fail "the added Python code is wrong"
  rm -rf $P/src/click/__pycache__
fi
(cd $P && git checkout -q -B main && $G add -A -f && $G commit -qm "a function to save") || fail "no commit in the project"
echo "$TITLE: $(git -C $P ls-files | wc -l) files, $(git -C $P ls-files | grep -cE '\.(go|py)$') of them Go or Python; saved: $FILE, $(wc -l < $P/$FILE) lines"

cat > $U/t/lib.py <<'END_OF_LIB'
"""Shared parts: a home folder per case, a daemon that is measured, the links of a store.

READY means all of this in every look for HOLD seconds:
  status     `gortex daemon status` says ready and enrichment_complete, nothing is loading, rebuilding or still owed
  repos      `gortex repos --json` lists no outstanding work
  worktrees  every linked worktree has a ready view (each one is asked a question, because a view is built when it is used)
  cpu        the daemon uses less than a quarter of one processor
Not getting ready in time is a result, not an error of the test."""
import collections, gzip, hashlib, json, os, pathlib, queue, re, shutil, sqlite3, subprocess, sys, threading, time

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


def columns(c, table):
    return [r[1] for r in c.execute(f'PRAGMA table_xinfo({table})')]


def shape(c):
    k = columns(c, 'edges')
    made = [f"nullif({x},'')" for x in ('semantic_source', 'origin') if x in k]
    return f"coalesce({','.join(made + [repr('(none)')])})", 'view_gen = 0' if 'view_gen' in k else '1 = 1'


def edges(path):
    c = ro(path)
    try:
        made, main = shape(c)
        i = sys.intern
        return {(i(f), i(t), i(k), i(p), l): i(m) for f, t, k, p, l, m in c.execute(f'SELECT from_id, to_id, kind, file_path, line, {made} FROM edges WHERE {main}')}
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
END_OF_LIB

cat > $U/t/first.py <<'END_OF_MEASURE'
"""How long does a first index take before and after a change?
Each time a new home, a new copy of the project and a new daemon, one after the other: before, after, and before once more (again), in all six orders, twice.
  ready      the daemon says that it is ready and that the late work of the start is done
  at rest    the last moment at which it still used more than a quarter of one processor
  processor  its processor time until then, helpers included
Looked at every tenth of a second. Limit, fixed before the run: the median at most 1.05 times before, in all three values.
Between 1.05 and 1.10 with a range that includes 1.00: undecided. Everything else above 1.05 is a FAIL. "again" shows how much two equal builds differ."""
import itertools, random, traceback
from lib import *

TITLE, ROUNDS = os.environ['TITLE'], int(os.environ['ROUNDS'])
SIDES = ('before', 'after', 'again')
VALUES = ('ready', 'at rest', 'processor')


def middle(v):
    v = sorted(v)
    return (v[(len(v) - 1) // 2] + v[len(v) // 2]) / 2


def one_start(v, n):
    b = Box(f'{v[:3]}{n}', ['demo'])
    b.go = False
    (b.home / '.gortex').mkdir()
    (b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {b.path("demo")}\n    name: demo\n    workspace: demo\n')
    b.install('before' if v == 'again' else v)
    d = Daemon(b, v)
    if d.r.rc:
        d.quit = True
        raise Fail(f'{v} did not start: ' + short(d.r, 600))
    ready, seen, last, total, asked, t0 = None, collections.deque(), 0.0, 0.0, 0.0, time.time()
    while True:
        if time.time() - t0 > 300:
            d.stop(True)
            raise Fail(f'{v}: not at rest after 300 s')
        if not d.alive():
            raise Fail(f'{v}: the daemon is gone')
        now, used = time.time() - d.t0, d.cpu()
        seen.append((now, used))
        while now - seen[0][0] > 1.05:
            seen.popleft()
        if len(seen) > 3 and (used - seen[0][1]) / (now - seen[0][0]) > .25:
            last, total = now, used
        if ready is None and now - asked > .3:
            asked = now
            try:
                s = json.loads(b.sh('gortex daemon status --format json', timeout=60).out)
            except ValueError:
                s = {}
            if s.get('ready') and s.get('enrichment_complete'):
                ready = time.time() - d.t0
        if ready and now - max(last, ready) > 6:
            break
        time.sleep(.1)
    d.stop()
    links = one(b.store, 'SELECT count(*) FROM edges')[0][0]
    shutil.rmtree(b.d, ignore_errors=True)
    return {'ready': ready, 'at rest': last, 'processor': total, 'links': links}


def main():
    got, orders6, luck = [], list(itertools.permutations(SIDES)) * 9, random.Random(2986)
    one_start('before', 99)   # not counted: it fills the file cache
    for n in range(ROUNDS):
        if left() < 200:
            print(f'NOTE {TITLE}: only {n} rounds in the time', flush=True)
            break
        r = {v: one_start(v, n) for v in orders6[n]}
        got.append(r)
        say(n + 1, ' '.join(orders6[n]), {v: [round(r[v][k], 1) for k in VALUES] + [r[v]['links']] for v in SIDES})
    for k in VALUES:
        rows = [[r[v][k] for v in SIDES] for r in got]
        part = lambda x, i: middle([y[i] for y in x]) / middle([y[0] for y in x])
        many = sorted(part([luck.choice(rows) for _ in rows], 1) for _ in range(4000))
        low, high, mid = many[100], many[3899], part(rows, 1)
        word = 'PASS' if mid <= 1.05 else 'UNDECIDED' if mid <= 1.10 and low <= 1 else 'FAIL'
        print(f'RESULT {TITLE}, first index, {k}, {len(rows)} each: {word} after/before {mid:.3f} ({low:.3f} to {high:.3f}), equal build {part(rows, 2):.3f}; '
              f'medians {middle([y[0] for y in rows]):.2f} {middle([y[1] for y in rows]):.2f} {middle([y[2] for y in rows]):.2f} s', flush=True)
    print(f'RESULT {TITLE}, links in the store:', {v: sorted({r[v]['links'] for r in got}) for v in SIDES}, flush=True)
    print(f'RESULT done {TITLE}', flush=True)


if __name__ == '__main__':
    good = True
    try:
        main()
    except Exception as e:
        print(''.join(traceback.format_exception(e))[-3000:], flush=True)
        print(f'RESULT BAD {TITLE}: {type(e).__name__}: {str(e)[:600]}', flush=True)
        good = False
    quit_all()
    sys.exit(0 if good else 1)
END_OF_MEASURE

step "measure"
python3 -u $U/t/first.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary, part $PART"; grep -m1 'model name' /proc/cpuinfo; grep -E '^(RESULT|NOTE|IDLE)' $U/out.txt
grep -q '^RESULT done' $U/out.txt || rc=1
grep -qE '^RESULT BAD' $U/out.txt && rc=1
step "end, code $rc"
exit $rc
