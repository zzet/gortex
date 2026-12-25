#!/bin/bash
# Which links does a new index have before and after pull request 2986 (a Go call binds only to the folder of the imported package)?
# before: its merge base with main. after: its head. Both are built here in the same way.
# The project is the folder internal of this repository on its own, without tests and without a go.mod, because the change makes a difference there.
# Each link that only one of them has is compared with the source: Go's own parser says which package `package.Name` means in that line.
# A link is right if it leads into that package and to a function, a type or a value of it, not to a method of the same name.
TRIAL=no   # yes: 4 saves of each kind in part 2, to test this script. It decides nothing
set -uo pipefail
export UP_END=$(($(date +%s) + 110 * 60))
fail() { echo "RESULT BAD: $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
[ "$TRIAL" = no ] || PART=2
export PART=4 SAVES=80 COMMITS=50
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

cat > $U/t/measure.py <<'END_OF_MEASURE'
"""What does a save cost before and after a change, and what does a commit in a linked worktree cost?
Three daemons on one machine, each with its own home and its own copy of the project: before, after, and before once more (again).
"again" shows how much two equal builds differ here. It decides nothing.
They take turns save by save, in all six orders. The next one starts when the last one is at rest.
  body      a number in a function changes
  rename    the function gets a new name
  new       a new file with 8 functions
  commit    in a linked worktree: the function gets a new name, and that is committed at once
Times start with the save: answered, found (a search or the source shows the new state), linked (its call into the other package is there).
For a commit also: layer (the worktree is served from a layer of the new commit).
Processor time of a save: all of that daemon, helpers included, from the save to its next save. So late work counts too.
Limits, fixed before the run, for the median and for the value that nine out of ten saves keep: at most 1.05 times before.
Between 1.05 and 1.10 with a range that includes 1.00: undecided, one more run. Everything else above 1.05 is a FAIL.
If the equal build differs from before by more than 5 percent in the same value, that value is undecided too.
A time that never arrived is left out on all sides. If after lacks more than 2 of 80 values more than before (1 of 50 commits), that is a FAIL.
There is no go command for the daemons, so the compiler check doesn't run: it takes far longer than a save and would hide a difference."""
import gzip, itertools, random, traceback, urllib.request
from lib import *

PART, N, COMMITS = os.environ['PART'], int(os.environ['SAVES']), int(os.environ['COMMITS'])
GO = os.environ['PROJECT'] == 'go'
TITLE, FILE, DEP = os.environ['TITLE'], os.environ['FILE'], os.environ['DEP']
MODULE, CADDY = os.environ.get('MODULE', ''), 'caddy' in os.environ.get('MODULE', '')
SIDES = ('before', 'after', 'again')
HEAD = re.compile(r'func upcheck(\d+)x\(' if GO else r'def upcheck(\d+)x\(')
BODY = re.compile(r'n := (\d+) // upcheck' if GO else r'n = (\d+)  # upcheck')
name_line = (lambda i: f'func upcheck{i}x(v string) string {{') if GO else (lambda i: f'def upcheck{i}x(v):')
body_line = (lambda n: f'n := {n} // upcheck') if GO else (lambda n: f'n = {n}  # upcheck')
median = lambda v: at(v, .5)


def at(v, q):
    v = sorted(v)
    x = (len(v) - 1) * q
    i = int(x)
    return v[i] + (v[min(i + 1, len(v) - 1)] - v[i]) * (x - i)


def status(b):
    try:
        return json.loads(b.sh('gortex daemon status --format json', timeout=60).out)
    except ValueError:
        return {}


def quiet(b, d, limit, hold=8):
    start, okay, used, wall, s, busy = time.time(), None, d.cpu(), time.time(), {}, 0
    while time.time() - start < limit:
        time.sleep(2)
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


def new_file(i):
    if GO:
        own = [MODULE, f'{MODULE}/modules/caddyhttp'] if CADDY else [f'{MODULE}/graph']
        fail = 'caddyhttp.Error(http.StatusBadRequest, fmt.Errorf("not a number: %w", err))' if CADDY else 'fmt.Errorf("not a number: %w", err)'
        tell = 'caddy.Log().Named("upcheck").Info(fmt.Sprint(ctx, n))' if CADDY else 'fmt.Println(graph.IsUnresolvedTarget(v), ctx, n)'
        head = f'''package {FILE.rsplit("/", 2)[-2]}

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

''' + ''.join(f'\t"{x}"\n' for x in own + [f'{MODULE}/{DEP.rsplit("/", 1)[0]}']) + ')\n'
        return head + ''.join(f'''
func upcheckNew{i}n{k}(ctx context.Context, w http.ResponseWriter, v string) (string, error) {{
	v = strings.TrimSpace(strings.ToLower(v))
	n, err := strconv.Atoi(v)
	if err != nil {{
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return "", {fail}
	}}
	b, err := json.Marshal(strings.Split(v, ","))
	if err != nil {{
		return "", errors.Join(err, errors.New("no text"))
	}}
	ctx = context.WithValue(ctx, struct{{}}{{}}, time.Now())
	{tell}
	return upcheckdep.Reached(string(b)) + strings.Repeat(" ", {k}), nil
}}
''' for k in range(8))
    return 'import json\nimport os\nimport typing as t\n\nfrom .core import Context\nfrom .upcheckdep import reached\nfrom .utils import echo\n' + ''.join(f'''

def upcheckNew{i}n{k}(ctx: Context, v: str) -> t.Any:
    v = v.strip().lower()
    if not v:
        ctx.fail("nothing")
    echo(json.dumps([v]))
    path = os.path.join(os.getcwd(), v)
    items = sorted(set(path.split("/")))
    items.append(str({k}))
    return reached(" ".join(items))
''' for k in range(8))


class Side:
    def __init__(self, v, files=None, tag=''):
        self.v, self.b = v, Box((tag or v)[:12], ['demo'])
        self.b.go = False
        if files:
            shutil.rmtree(self.b.path('demo'))
            shutil.copytree(files, self.b.path('demo'), symlinks=True, ignore=shutil.ignore_patterns('.git'))
            self.b.git(self.b.path('demo'), 'init', '-q', '-b', 'main')
            self.b.git(self.b.path('demo'), 'add', '-A', '-f')
            self.b.git(self.b.path('demo'), 'commit', '-qm', 'a copy')
        (self.b.home / '.gortex').mkdir()
        (self.b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {self.b.path("demo")}\n    name: demo\n    workspace: demo\n')
        self.b.install('before' if v == 'again' else v)
        self.port = 6061 + SIDES.index(v)
        self.d = Daemon(self.b, tag or v, GORTEX_DAEMON_PPROF_ADDR=f'127.0.0.1:{self.port}')
        if self.d.r.rc:
            self.d.quit = True
            raise Fail(f'{v} did not start: ' + short(self.d.r, 600))
        self.ready = quiet(self.b, self.d, 1800)
        self.used, self.fine = self.d.cpu(), True
        if abs(self.cpu() - self.d.cpu()) > .02 * self.used + .05:   # both must say the same
            self.fine = False
            print(f'NOTE {TITLE}, {v}: processor time only in hundredths of a second', flush=True)
        self.root = self.b.path('demo')
        self.m, self.tree, self.missed = None, None, 0

    def cpu(self):
        """processor time in seconds: the clock of the process, which is finer than the hundredths in /proc, and there the part of the helpers"""
        if self.fine:
            try:
                return time.clock_gettime((~self.d.pid << 3) | 2) + sum(map(int, P(f'/proc/{self.d.pid}/stat').read_text().rsplit(')', 1)[1].split()[13:15])) / os.sysconf('SC_CLK_TCK')
            except OSError:
                pass
        return self.d.cpu()

    def connect(self, root):
        if self.m:
            self.m.close()
        self.m, self.root = Mcp(self.b, 'cost-test', root, GORTEX_TOOLS='core'), root
        self.f = root / FILE
        text = self.f.read_text()
        self.i, self.n = int(HEAD.search(text)[1]), int(BODY.search(text)[1])

    def rest(self, limit=40):
        """until less than a tenth of a processor is used for 1.6 seconds; False if that takes too long"""
        start, used, okay = time.time(), self.d.cpu(), 0
        while time.time() - start < limit:
            time.sleep(.4)
            now = self.d.cpu()
            okay = okay + 1 if now - used <= .04 else 0
            used = now
            if okay >= 4:
                return True
        return False

    def until(self, start, tool, args, sign, limit=30):
        while time.time() - start < limit:
            bad, text = self.m.tool(tool, args, 60)
            if not bad and sign in text:
                return time.time() - start
            time.sleep(.005)

    def layer(self):
        try:
            got = one(self.b.store, 'SELECT r.state, r.commit_generation_id FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id WHERE c.root_path = ?', str(self.tree))
            return got[0] if got else None
        except sqlite3.Error as e:
            return 'error', str(e)

    def save(self, kind, k):
        """{what: seconds} of one save"""
        rel = FILE
        if kind == 'new':
            rel, what = f'{FILE.rsplit("/", 1)[0]}/upcheck_new{k}.{"go" if GO else "py"}', f'upcheckNew{k}n7'
            tool, args = 'write_file', {'path': str(self.root / rel), 'content': new_file(k)}
        elif kind == 'body':
            what = f'upcheck{self.i}x'
            tool, args = 'edit_file', {'path': str(self.f), 'old_string': body_line(self.n), 'new_string': body_line(self.n + 1)}
            self.n += 1
        else:
            what = f'upcheck{self.i + 1}x'
            tool, args = 'edit_file', {'path': str(self.f), 'old_string': name_line(self.i), 'new_string': name_line(self.i + 1)}
            self.i += 1
        node, was, out = f'demo/{rel}::{what}', self.layer() if kind == 'commit' else None, {}
        start = time.time()
        if kind == 'commit':
            self.f.write_text(self.f.read_text().replace(args['old_string'], args['new_string']))
            self.b.git(self.root, 'commit', '-qam', f'commit {k}')
        else:
            bad, text = self.m.tool(tool, args, 120)
            out['answered'] = time.time() - start
            if bad:
                raise Fail(f'{self.v}, {kind} {k} was refused: {text[:300]}')
        if kind == 'body':
            out['found'] = self.until(start, 'get_symbol_source', {'id': node}, body_line(self.n))
        else:
            out['found'] = self.until(start, 'search_symbols', {'query': what, 'limit': 5}, f'::{what}')
        out['linked'] = self.until(start, 'get_call_chain', {'id': node, 'depth': 1}, f'{DEP}::', 5 if self.missed > 2 else 30)
        self.missed = 0 if out['linked'] else self.missed + 1
        if kind == 'commit':
            out['layer'] = None
            while time.time() - start < 30:
                now = self.layer()
                if now and now != was and now[0] == 'active':
                    out['layer'] = time.time() - start
                    break
                time.sleep(.05)
        return out

    def link(self, limit=900):
        """a linked worktree with one commit of its own, served from a layer over a finished base"""
        self.tree, t, name = self.b.repos / 'demo-tree', time.time(), 'upcheck5000x'
        self.b.git(self.b.path('demo'), 'add', '-A')
        self.b.git(self.b.path('demo'), 'commit', '-qm', 'all saves')
        self.b.git(self.b.path('demo'), 'worktree', 'add', '-q', '-b', 'work', str(self.tree))
        f = self.tree / FILE
        f.write_text(HEAD.sub(lambda m: m[0].replace(f'upcheck{m[1]}x', name), f.read_text()))
        self.b.git(self.tree, 'commit', '-qam', 'a commit of its own')
        self.connect(self.tree)
        why = 'nothing asked yet'
        while time.time() - t < limit:
            text = self.m.tool('search_symbols', {'query': name, 'limit': 5}, 90)[1]
            try:
                got = one(self.b.store, 'SELECT r.state, coalesce(g.base_generation_id, 0), coalesce((SELECT max(d.active_generation_id) FROM dedicated_graphs d WHERE d.family_id = c.family_id), 0) '
                          'FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id WHERE c.root_path = ?', str(self.tree))
            except sqlite3.Error as e:
                got = [('error', str(e), 0)]
            why = f'found: {f"::{name}" in text}, route, base below the layer, finished base: {got}'
            if f'::{name}' in text and got and got[0][0] == 'active' and got[0][2] and got[0][1] == got[0][2] and self.rest():
                say(f'{self.v}: the linked worktree is ready after {time.time() - t:.0f} s')
                return
            time.sleep(2)
        raise Fail(f'{self.v}: the linked worktree is not ready after {limit} s: {why}')

    def end(self):
        if self.m:
            self.m.close()
            self.m = None
        self.d.stop()


def judge(kind, rows, final):
    """prints one line for each value; {value: verdict}"""
    out = {}
    rounds = sorted(k for k in rows['before'] if all(k in rows[v] for v in SIDES))
    for what in ('answered', 'found', 'linked', 'layer', 'processor'):
        full = [k for k in rounds if all(rows[v][k].get(what) is not None for v in SIDES)]
        gaps = {v: sum(rows[v][k].get(what) is None for k in rounds) for v in SIDES}
        if not any(what in rows['before'][k] for k in rounds):
            continue
        if len(full) < 2:
            print(f'RESULT BAD {TITLE}, {kind}, {what}: no numbers from {len(rounds)} saves each; missing {gaps}', flush=True)
            out[what] = 'BAD'
            continue
        v = {s: [rows[s][k][what] for k in full] for s in SIDES}
        line, words = [], []
        dice = random.Random(2986)
        for q, title in ((.5, 'median'), (.9, 'nine out of ten')):
            f = at(v['after'], q) / max(1e-9, at(v['before'], q))
            draw = []
            for _ in range(1000):
                p = [dice.randrange(len(full)) for _ in full]
                draw.append(at([v['after'][i] for i in p], q) / max(1e-9, at([v['before'][i] for i in p], q)))
            low, high = at(draw, .025), at(draw, .975)
            equal = at(v['again'], q) / max(1e-9, at(v['before'], q))
            words.append('UNDECIDED' if abs(equal - 1) > .05 else 'PASS' if f <= 1.05 else 'UNDECIDED' if f <= 1.10 and low <= 1 <= high else 'FAIL')
            line.append(f'{title} {f:.3f} ({low:.3f} to {high:.3f}) {words[-1]}, before {at(v["before"], q):.4f} s, after {at(v["after"], q):.4f} s, equal build {equal:.3f}')
        if gaps['after'] - gaps['before'] > len(rounds) // (50 if kind == 'commit' else 40):
            words.append('FAIL')
            line.append('FAIL, after lacks too many values')
        out[what] = 'FAIL' if 'FAIL' in words else 'UNDECIDED' if 'UNDECIDED' in words else 'PASS'
        print(f'{"RESULT" if final else "SO FAR"} {TITLE}, {kind}, {what}, {len(full)} saves each: ' + ' | '.join(line) + (f' | missing {gaps}' if any(gaps.values()) else ''), flush=True)
    return out


def phase(sides, kind, count, until):
    rows, before = {v: {} for v in SIDES}, {}
    for s in sides.values():
        s.rest(60)
    idle = {v: s.d.cpu() for v, s in sides.items()}
    time.sleep(10)
    print(f'IDLE {TITLE}, {kind}: processors in use at rest', {v: round((s.d.cpu() - idle[v]) / 10, 3) for v, s in sides.items()}, flush=True)
    orders, late = list(itertools.permutations(SIDES)), Counter()
    for k in range(1, count + 1):
        if time.time() > until and k > 30:
            print(f'NOTE {TITLE}, {kind}: the time for it is over after {k - 1} saves each', flush=True)
            break
        for v in orders[k % 6]:
            s, used = sides[v], sides[v].cpu()
            if v in before:
                rows[v][k - 1]['processor'] = used - before[v]
            before[v] = used
            rows[v][k] = s.save(kind, k)
            late[v] += not s.rest()
        print(f'SAVE {kind} {k}', ' | '.join(f'{v} ' + ' '.join(f'{a} {b:.3f}' if b is not None else f'{a} -' for a, b in rows[v][k].items()) for v in SIDES), flush=True)
        if k % 20 == 0:
            judge(kind, {v: {x: y for x, y in r.items() if x < k} for v, r in rows.items()}, False)
    time.sleep(25)
    for v, s in sides.items():
        s.rest(60)
        rows[v][max(rows[v])]['processor'] = s.cpu() - before[v]
    if any(late.values()):
        print(f'NOTE {TITLE}, {kind}: not at rest within 40 s, number of saves: {dict(late)}', flush=True)
    for v in SIDES:
        print(f'VALUES {kind} {v} processor', ' '.join(f'{x["processor"]:.3f}' for _, x in sorted(rows[v].items())), flush=True)
    return judge(kind, rows, True)


def share(s, count=30):
    """how much of the work for new files is the changed function, from a processor profile"""
    seconds, got = 100, []

    def record():
        with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(f'http://127.0.0.1:{s.port}/debug/pprof/profile?seconds={seconds}', timeout=seconds + 60) as r:
            got.extend(profile(r.read()))
    t, begun, done = threading.Thread(target=record, daemon=True), time.time(), 0
    t.start()
    time.sleep(1)
    while done < count and time.time() - begun < seconds - 12:
        done += 1
        s.save('new', 900 + done)
        s.rest(10)
    t.join(seconds + 60)
    whole = sum(x for x, _ in got)
    line = {}
    for f in ('goImportFolder', 'resolveExtern', 'resolveEdge', 'ResolveAll', 'commonTrailingSegments'):
        line[f] = round(1000 * sum(x for x, stack in got if any(y.endswith('.' + f) for y in stack)) / done, 2)
    print(f'RESULT {TITLE}, not judged, {s.v}, processor time in {done} new files, ms per file: all {1000 * whole / done:.1f}, of it with everything they call: {line}', flush=True)


def told(title, a, b, na, nb):
    """prints how two sets of links differ"""
    gone, came = {(*k, m) for k, m in a.items()} - {(*k, m) for k, m in b.items()}, {(*k, m) for k, m in b.items()} - {(*k, m) for k, m in a.items()}
    print(f'RESULT {TITLE}, links, {title}: {len(a)} in {na}, {len(b)} in {nb}; only in {na} {len(gone)}, only in {nb} {len(came)}; '
          f'kinds only in {na} {dict(Counter(x[2] for x in gone).most_common(8))}, only in {nb} {dict(Counter(x[2] for x in came).most_common(8))}', flush=True)
    for mark, x in [('-', x) for x in sorted(gone, key=str)[:25]] + [('+', x) for x in sorted(came, key=str)[:25]]:
        print(f'   {mark} {x[2]} {x[3]}:{x[4]} {x[0]} -> {x[1]} [{x[5]}]', flush=True)
    return gone, came


KNOWN = json.loads((W / 't/calls.json').read_text())


def callee(link):
    """the id of the called function: the end of a call, the start of a flow out of a function"""
    return (link[0] if link[2] == 'value_flow' else link[1]).split('#')[0]


def place(ident):
    """(import path, name) of an id, or (None, id) if it leads nowhere"""
    if ident.startswith('demo/') and '::' in ident:
        file, name = ident.removeprefix('demo/').split('::', 1)
        return (MODULE + '/' + file.rpartition('/')[0]).rstrip('/'), name
    x = re.fullmatch(r'(?:demo::)?(?:stdlib|external|dep|module)::(.+)::([^:]+)', ident)
    return (x[1], x[2]) if x else (None, ident)


def right(link):
    """does the link lead to what `package.Name` in this line of the source means?"""
    path, name = place(callee(link))
    short_name = re.split(r'[.:]', name)[-1]
    here = [u for u in KNOWN['uses'].get(str(link[3]).removeprefix('demo/'), []) if u['Name'] == short_name and u['Lines'][0] <= max(u['Lines']) and min(u['Lines']) <= (link[4] or 0) <= max(u['Lines'])]
    exact = [u for u in here if link[4] in u['Lines'][:2]] or here
    asked = {u['From'] for u in exact}
    if not asked or asked == {''}:
        return 'no package call'
    if path is None:
        return 'open'
    return 'right' if path in asked and '.' not in name else 'wrong'


def key(link):
    return (link[2], link[3], link[4], link[1] if link[2] == 'value_flow' else link[0])


def rows(gone, came):
    new = collections.defaultdict(list)
    for x in came:
        new[key(x)].append(x)
    table, groups, listed = Counter(), Counter(), []
    for x in sorted(gone, key=str):
        n = new.get(key(x), [])
        v, w = right(x), '/'.join(sorted({right(y) for y in n})) or 'nothing'
        table[x[2], v, w] += 1
        groups[x[2], callee(x), ' | '.join(sorted({callee(y) for y in n})) or 'nothing', v, w] += 1
        if v == 'right' or v == 'no package call' or w != 'right':
            listed.append((v, w, x, n))
    old = {key(x) for x in gone}
    alone = [x for x in sorted(came, key=str) if key(x) not in old]
    print(f'RESULT {TITLE}: {len(gone)} links only in before, {len(came)} only in after', flush=True)
    for (k, v, w), n in sorted(table.items()):
        print(f'RESULT   {n:5} {k}: before {v}, after in the same place {w}', flush=True)
    print(f'RESULT   {len(alone)} only in after without one in the same place before: {dict(Counter((x[2], right(x)) for x in alone))}', flush=True)
    print(f'RESULT right links that only before has: {sum(n for (k, v, w), n in table.items() if v == "right")}', flush=True)
    for v, w, x, n in listed:
        print(f'   LOOK before {v}, after {w}: {x[2]} {x[3]}:{x[4]} {x[0]} -> {x[1]}; after: {[(y[0], y[1]) for y in n][:3]}', flush=True)
    for x in alone:
        print(f'   ONLY AFTER {right(x)}: {x[2]} {x[3]}:{x[4]} {x[0]} -> {x[1]}', flush=True)
    for (k, a, b, v, w), n in sorted(groups.items(), key=lambda g: -g[1]):
        print(f'   GROUP {n} {k}: {a} ({v}) => {b} ({w})', flush=True)


def main():
    print(f'the source: {len(KNOWN["uses"])} files with X.Name, {len(KNOWN["declared"])} declared names, {KNOWN["bad"]} files not readable', flush=True)
    found, spent = {}, {}
    for v in ('before', 'after'):
        s = Side(v)
        spent[v] = (s.ready, round(s.used, 1))
        say(f'{v}: at rest {s.ready} s after the start, {s.used:.1f} s of processor time')
        s.end()
        found[v] = edges(s.b.store)
    print(f'RESULT {TITLE}, first index, seconds until at rest and processor time: {spent}', flush=True)
    a, b = ({(*k, m) for k, m in found[v].items()} for v in ('before', 'after'))
    gone, came = a - b, b - a
    print(f'RESULT {TITLE}, links: {len(a)} in before, {len(b)} in after', flush=True)
    for mark, side in (('-', gone), ('+', came)):
        for x in sorted(side, key=str):
            print(f'   {mark} ' + json.dumps(x), flush=True)
    rows(gone, came)
    print(f'RESULT done {TITLE}', flush=True)


def give_up():
    time.sleep(max(1, left()))
    print(f'RESULT BAD {TITLE}: the time is over', flush=True)
    quit_all()
    os._exit(1)


if __name__ == '__main__':
    threading.Thread(target=give_up, daemon=True).start()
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

step "the calls in the source"
mkdir -p $U/t/calls && cat > $U/t/calls/main.go <<'END_OF_CALLS'
// calls lists every X.Name in the Go files of a folder, with the import path if X is an imported package, and all names that a package declares.
package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type use struct {
	Lines []int  // of the name, and of the start and the end of the call
	Name  string
	From  string // the import path, or empty if X is a value
}

var version = regexp.MustCompile(`^v\d+$`)

func main() {
	root := os.Args[1]
	uses, declared, bad := map[string][]use{}, map[string]bool{}, 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
			return err
		}
		set := token.NewFileSet()
		f, err := parser.ParseFile(set, p, nil, 0)
		if err != nil {
			bad++
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		folder := filepath.Dir(rel)
		for _, x := range f.Decls {
			switch x := x.(type) {
			case *ast.FuncDecl:
				if x.Recv == nil {
					declared[folder+"::"+x.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, s := range x.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						declared[folder+"::"+s.Name.Name] = true
					case *ast.ValueSpec:
						for _, n := range s.Names {
							declared[folder+"::"+n.Name] = true
						}
					}
				}
			}
		}
		imports := map[string]string{}
		for _, i := range f.Imports {
			path, _ := strconv.Unquote(i.Path.Value)
			part := strings.Split(path, "/")
			name := part[len(part)-1]
			if version.MatchString(name) && len(part) > 1 {
				name = part[len(part)-2]
			}
			if i.Name != nil {
				name = i.Name.Name
			}
			imports[name] = path
		}
		calls := map[*ast.SelectorExpr]*ast.CallExpr{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				fun := ast.Unparen(n.Fun)
				switch g := fun.(type) {
				case *ast.IndexExpr:
					fun = g.X
				case *ast.IndexListExpr:
					fun = g.X
				}
				if s, ok := fun.(*ast.SelectorExpr); ok {
					calls[s] = n
				}
			case *ast.SelectorExpr:
				u := use{Lines: []int{set.Position(n.Sel.Pos()).Line}, Name: n.Sel.Name}
				if c := calls[n]; c != nil {
					u.Lines = append(u.Lines, set.Position(c.Pos()).Line, set.Position(c.End()).Line)
				}
				if x, ok := n.X.(*ast.Ident); ok && x.Obj == nil {
					u.From = imports[x.Name]
				}
				uses[rel] = append(uses[rel], u)
			}
			return true
		})
		return nil
	})
	if err != nil {
		panic(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"uses": uses, "declared": declared, "bad": bad}); err != nil {
		panic(err)
	}
}
END_OF_CALLS
(cd $U/t/calls && GO111MODULE=off go run main.go $P > $U/t/calls.json) || fail "the calls in the source can't be listed"
ls -l $U/t/calls.json

step "measure"
python3 -u $U/t/measure.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary, part $PART"; grep -m1 'model name' /proc/cpuinfo; grep -E '^(RESULT|NOTE|IDLE)' $U/out.txt
grep -q '^RESULT done' $U/out.txt || rc=1
grep -qE '^RESULT BAD' $U/out.txt && rc=1
step "end, code $rc"
exit $rc
