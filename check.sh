#!/bin/bash
# Calls whose receiver is unknown (Python, click 8.1.7): are they counted, and which form of the question lists them?
# In v0.64.14, after an upgrade of its store, and in a new index of the commit below this branch's own one.
# Rule, fixed before the data: in both new states the calls are counted and not listed; with min_tier "text_matched", limit 1000 and max_bytes 0
# every counted call is listed, at most 200. The other forms and v0.64.14 are only printed. The last line, RESULT GREEN or RESULT RED, decides.
set -uo pipefail
PLAN=("6")   # the cases of each part
CASES=${CASES:-${PLAN[$((${PART:-1} - 1))]}}
MINUTES=${MINUTES:-152}
export SMALL=
export UP_END=$(($(date +%s) + MINUTES * 60))
fail() { for c in $CASES; do echo "RESULT case $c: FAIL, $1"; done; exit 1; }
step() { echo "== $(date '+%T') $*"; }

step "the machine"
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1)"; nproc; grep -m1 'model name' /proc/cpuinfo; free -m | sed -n 1,2p; df -h / /mnt 2>/dev/null; uname -r; go version; python3 -c 'import sqlite3, sys; print("python", sys.version.split()[0], "sqlite", sqlite3.sqlite_version)'
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin $U/src $U/dl

step "build the new version like a release"
NEW=$(git rev-parse 'HEAD^'); echo "commit under test: $NEW"
bad() { echo "RESULT BAD: $1"; exit 1; }
has() { git show "$NEW:$1" 2>/dev/null | grep -qF -- "$2" || bad "the commit under test does not have $3"; }
UP_SCHEMA=$(git show "$NEW:internal/graph/store_sqlite/schema_version.go" 2>/dev/null | sed -n 's/^const edgeTextsOnceSchemaVersion = \([0-9]*\)$/\1/p'); export UP_SCHEMA
[ -n "$UP_SCHEMA" ] || bad "the commit under test does not have the compact layout of the links (#2802)"
[ "$UP_SCHEMA" = 54 ] || bad "the compact layout has schema version $UP_SCHEMA, the upgrade guide says 54"
git show "$NEW:internal/graph/store_sqlite/schema_version.go" | grep -q '^const currentSchemaVersion = edgeTextsOnceSchemaVersion$' || bad "the store ends at another version than the one of the compact layout, the upgrade guide says 54"
has cmd/gortex/checkouts_cmd.go 'track --as-worktree --wait' "the commands that work in the warning about the primary checkout"
git grep -q 'could not be renewed' "$NEW" -- internal || bad "the commit under test does not renew old contract records"
echo "the store of the commit under test has version $UP_SCHEMA"
mkdir -p $U/bin/new
FLAGS="-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$NEW") -X main.date=$(date -u +%FT%TZ)"
if ! CGO_ENABLED=1 go build -tags netgo,osusergo,static_link -ldflags "$FLAGS -extldflags \"-static\"" -o $U/bin/new/gortex ./cmd/gortex/ 2>$U/build.txt; then
  tail -5 $U/build.txt; echo "NOTE: the static build failed, a dynamic one is tested instead"
  CGO_ENABLED=1 go build -ldflags "$FLAGS" -o $U/bin/new/gortex ./cmd/gortex/ || fail "the build failed"
fi

step "download the old versions"
for v in v0.64.11 v0.64.13 v0.64.14; do
  mkdir -p $U/dl/$v $U/bin/$v
  for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$v/$f "https://github.com/zzet/gortex/releases/download/$v/$f" || fail "no download of $v"; done
  (cd $U/dl/$v && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum of $v"
  tar -xzf $U/dl/$v/gortex_linux_amd64.tar.gz -C $U/dl/$v
  cp "$(find $U/dl/$v -type f -name gortex | head -1)" $U/bin/$v/gortex || fail "no program in the file of $v"
done
for v in v0.64.11 v0.64.13 v0.64.14 new; do echo "$v: $(HOME=$U/t $U/bin/$v/gortex version 2>&1 | head -1) $(stat -c %s $U/bin/$v/gortex) bytes"; done

step "clone the repositories"
clone() { # name, address, default branch, commit
  git clone -q "https://github.com/$2" "$U/src/$1" && git -C "$U/src/$1" checkout -q -B "$3" "$4" && echo "$1 $(git -C "$U/src/$1" rev-parse --short HEAD) $(git -C "$U/src/$1" ls-files | wc -l) files" || fail "no clone of $1"
}
clone zap uber-go/zap master 5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f
clone hono honojs/hono main 4eb101dd03e66e20dfda86e6e5ebce8045d61d05
clone fastapi fastapi/fastapi master bb8c2a64981d3e806575a445115f29eddf014c77
clone template fastapi/full-stack-fastapi-template master 7e5ca88dc26278289bddc0e50432c6c8e01d699e
clone click pallets/click main 874ca2bc1c30d93a4ac6e36a15ed685eafe89097

[ -n "$SMALL" ] || case " $CASES " in *" 7 "*|*" 8 "*|*" 9 "*|*" 12 "*)
  git init -q $U/src/vscode && git -C $U/src/vscode fetch -q --depth 1 https://github.com/microsoft/vscode refs/tags/1.96.0:refs/tags/1.96.0 && git -C $U/src/vscode checkout -q -b main 1.96.0 || fail "no clone of vscode"
  echo "vscode $(git -C $U/src/vscode rev-parse --short HEAD) $(git -C $U/src/vscode ls-files | wc -l) files";;
esac

step "fill the Go caches"
export GOMODCACHE=$U/gomod GOCACHE=$U/gocache GOPATH=$U/gopath GOTOOLCHAIN=local
(cd $U/src/zap && git ls-files '*go.mod' | while read -r m; do (cd "$(dirname "$m")" && go mod download && go build ./... && go vet ./...) >$U/fill.txt 2>&1 || echo "$m: $(tail -1 $U/fill.txt | cut -c1-160)"; done)
unset GOMODCACHE GOCACHE GOPATH GOTOOLCHAIN
git -C $U/src/zap status --short | head
echo "language servers in the search path: $(PATH=$UP_GOBIN:/usr/local/bin:/usr/bin:/bin; for s in gopls clangd tsserver typescript-language-server pyright pyright-langserver pylsp rust-analyzer jdtls solargraph ruby-lsp intelephense; do command -v $s; done | tr '\n' ' ')"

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
WANT = {'zap': 'SugaredLogger', 'hono': 'Hono', 'fastapi': 'FastAPI', 'template': 'UserBase', 'click': 'Group'}
FRESH = 'cd ~/.gortex/store && rm -f store.sqlite store.sqlite-wal store.sqlite-shm'


def want(*repos):
    return {r: WANT[r] for r in repos}


def tree(b, name, commit):
    """a linked worktree of zap with a change of its own, committed or not"""
    z, t = b.path('zap'), b.path(name)
    b.git(z, 'worktree', 'add', '-q', '-b', name, str(t))
    with open(t / 'options.go', 'a') as f:
        f.write(f'\nfunc upcheck{name[-1].upper()}() *Logger {{ return New(nil) }}\n')
    if commit:
        b.git(t, 'commit', '-qam', 'a change of its own')
    return t, z, 'SugaredLogger'


def fill(b, version, repos, trees=()):
    """an old (or the new) version, empty at first: track the repositories one after the other and wait"""
    b.install(version)
    d = Daemon(b, version, trees=trees)
    if d.r.rc:
        raise Fail(f'{version} did not start: {short(d.r)}')
    b.must = list(repos)
    for r in repos:
        q = b.sh(f'gortex track {b.path(r)}', timeout=900)
        say(f'track {r}: {q.s} s,', short(q, 200))
        if q.rc:
            raise Fail(f'{version} did not accept {r}: {short(q)}')
    say(version, 'filled:', json.dumps(d.settle(version)))
    return d


def measured(b, tag, wanted, trees=(), args='', patience=900, **extra):
    """start the installed version on the present store and measure until everything is ready"""
    had = b.files()
    d = Daemon(b, tag, args, trees=trees, **extra)
    if d.r.rc:
        d.quit = True
        raise Fail(f'{tag}: the daemon did not start: {short(d.r, 600)}')
    got, said = d.first_answers(wanted, max(600, patience))
    for r in wanted.keys() - got.keys():
        red(f'{tag}: no right answer about {r}')
    s = d.settle(tag, limit=patience)
    t = d.timeline()
    d.m = {'files_before_MiB': had, 'first_right_answer_s': got, 'ready_s': s.get('ready_at', s), 'ready_parts_s': s.get('parts'), **t}
    if 'schema_done_at' in t:
        d.m['peak_log_schema_MiB'] = d.wal_until(t['schema_done_at'] + 1)
    show(f'TIMES {tag}:', d.m)
    for text, at in list(said.items())[:6]:
        say(f'   first asked at {at} s:', text)
    return d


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


def questions(b, stores, symbols, trees):
    """ask both stores the same; {store: answers}"""
    out = {}
    for name in stores:
        b.use(name)
        d = Daemon(b, f'{name}, asked', trees=trees)
        say(name, 'ready for questions:', json.dumps(d.settle(name, limit=400, hold=8)))
        out[name] = {}
        for repo, some in symbols.items():
            places = {repo: b.path(repo)}
            if repo == 'zap':
                places.update({t.name: t for t, *_ in trees})
            out[name].update(ask(d, some, places))
        d.stop()
    return out


def case1():
    """v0.64.14 to the new version: three repositories, two linked worktrees, one of them with a change that is not committed"""
    repos = ['zap', 'hono', 'fastapi']
    b = Box('c1', repos)
    trees = [tree(b, 'zap-a', True), tree(b, 'zap-b', False)]
    end(fill(b, OLD, repos, trees))
    old_links = go_links(b.store)
    b.keep('old')

    b.install(NEW)
    up = end(measured(b, 'upgrade', want(*repos), trees))
    copy = b.store.parent / 'store.sqlite.v50.backup'
    saved = version(copy) if copy.exists() else None
    b.keep('upgraded')

    # links between files that change together: does the upgrade keep them, and does the command bring them back?
    co = {'before': of_kind(b.snap('old'), 'co_change'), 'upgraded': of_kind(b.store, 'co_change')}
    for i in range(2):
        d = Daemon(b, 'co-change links' + (', one more start' if i else ''))
        d.settle(d.tag, limit=400, hold=8)
        for r in () if i else repos:
            q = b.sh(f'gortex enrich cochange {b.path(r)}', timeout=600)
            say(f'$ gortex enrich cochange {r}: {q.s} s', short(q, 200))
            if q.rc:
                red(f'gortex enrich cochange {r} is refused: {short(q, 160)}')
        d.settle(d.tag, limit=400, hold=8)
        d.stop()
        co['after one more start' if i else 'after gortex enrich cochange'] = of_kind(b.store, 'co_change')

    b.use('old')
    b.install(NEW)
    say('fresh index as in the guide:', short(b.sh(FRESH)))
    fresh = end(measured(b, 'fresh index', want(*repos), trees))
    b.keep('fresh')
    co['fresh index'] = of_kind(b.store, 'co_change')
    show('CO_CHANGE case 1:', co)
    if co['upgraded'] < .9 * co['before']:
        red(f'links between files that change together are lost: {co}')

    shutil.rmtree(b.home)
    b.home.mkdir()
    end(fill(b, NEW, repos, trees))
    b.keep('tracked')

    kinds(b, 'case 1', 'old', 'upgraded', 'fresh', 'tracked')
    side_by_side(b, 'case 1', 'upgraded', 'fresh')
    d1 = compare('upgraded/fresh', b.snap('upgraded'), b.snap('fresh'))
    d2 = compare('tracked/fresh', b.snap('tracked'), b.snap('fresh'), a='tracked')
    symbols = {r: pick(b.snap('fresh'), r) for r in repos}
    symbols['zap'] += [('zap/sugar.go::SugaredLogger.Warn', 'Warn'), ('zap/zapcore/encoder.go::ISO8601TimeEncoder', 'ISO8601TimeEncoder')]
    symbols['zap'] += [(r[0], 'New') for r in one(b.snap('fresh'), "SELECT id FROM nodes WHERE view_gen = 0 AND id LIKE '%errors%New' AND id NOT LIKE 'zap/%' ORDER BY 1 LIMIT 2")]
    say('asked about:', json.dumps({k: [s[0] for s in v] for k, v in symbols.items()}))
    a = questions(b, ('upgraded', 'fresh'), symbols, trees)
    q = compare_answers('upgraded/fresh', a['upgraded'], a['fresh'])

    must = {f'schema is {SCHEMA}': version(b.snap('upgraded')) == SCHEMA, 'the upgraded store got ready': isinstance(up['ready_s'], float), 'the fresh index got ready': isinstance(fresh['ready_s'], float),
            'the backup is a version 50 store': saved == 50}
    c1 = {'before': old_links, 'upgraded': go_links(b.snap('upgraded')), 'fresh': go_links(b.snap('fresh'))}
    last = max(up['first_right_answer_s'].values() or [999])
    must.update({'links only in the upgraded store: at most 2,640': d1['more'] <= 2640, 'links only in the new index: at most 1,315': d1['less'] <= 1315, 'different answers: at most 18': q['different'] <= 18,
                 'links of the compiler check: at least 99 % of those of the new index': c1['upgraded'] >= .99 * c1['fresh'],
                 'the upgrade is ready in at most 1.75 times the time of the new index': isinstance(up['ready_s'], float) and isinstance(fresh['ready_s'], float) and up['ready_s'] <= 1.75 * fresh['ready_s'],
                 'the first right answers of the upgrade come before 1.0 times the time the new index needs to be ready': isinstance(fresh['ready_s'], float) and last <= fresh['ready_s']})
    for k, v in must.items():
        print(f'LIMIT case 1 | {k}: {"ok" if v else "OVER"}', flush=True)
    bad = [k for k, v in must.items() if not v]
    show('NUMBERS case 1 upgrade:', {'text': brief(up)})
    show('NUMBERS case 1 fresh index:', {'text': brief(fresh)})
    n = {'before': old_links, 'upgraded': go_links(b.snap('upgraded')), 'fresh': go_links(b.snap('fresh'))}
    some(n, *n)
    state = 'FAIL, not true: ' + ', '.join(bad) if bad else 'OK' if not (d1['more'] or d1['less'] or q['different']) else 'WORKS, WITH DIFFERENCES'
    return (f"{state} | links only in the upgraded store {d1['more']}, only in the fresh index {d1['less']} | answers: {q} | added with track instead: only there {d2['more']}, only in the fresh index {d2['less']} | "
            f"Go links from the compiler check: {n} | links between files that change together: {co}")


def case2():
    """v0.64.13, v0.64.14, new version: do the Go links from the compiler check come back?"""
    b = Box('c2', ['zap'])
    trees = [tree(b, 'zap-a', True)]
    n = {}
    end(fill(b, 'v0.64.13', ['zap'], trees))
    n['v0.64.13'] = go_links(b.store)
    b.keep('first')
    b.install(OLD)
    end(measured(b, 'v0.64.14 after v0.64.13', want('zap'), trees))
    n['v0.64.14'] = go_links(b.store)
    b.keep('old')
    b.install(NEW)
    up = end(measured(b, 'new after v0.64.13 and v0.64.14', want('zap'), trees))
    n['new'] = go_links(b.store)
    b.keep('upgraded')
    b.use('old')
    b.install(NEW)
    b.sh(FRESH)
    fresh = end(measured(b, 'fresh index', want('zap'), trees))
    n['fresh'] = go_links(b.store)
    b.keep('fresh')
    k = kinds(b, 'case 2', 'first', 'old', 'upgraded', 'fresh')
    up_args, new_args = k.get(('upgraded', 'zap'), {}), k.get(('fresh', 'zap'), {})
    side_by_side(b, 'case 2', 'upgraded', 'fresh')
    d = compare('upgraded/fresh', b.snap('upgraded'), b.snap('fresh'), examples=3)
    a = questions(b, ('upgraded', 'fresh'), {'zap': pick(b.snap('fresh'), 'zap') + [('zap/sugar.go::SugaredLogger.Warn', 'Warn')]}, trees)
    q = compare_answers('upgraded/fresh', a['upgraded'], a['fresh'])
    show('NUMBERS case 2 upgrade:', {'text': brief(up)})
    show('NUMBERS case 2 fresh index:', {'text': brief(fresh)})
    some(n, *n)
    ok = n['fresh'] and n['new'] >= .99 * n['fresh']
    args_ok = bool(new_args) and new_args['to a parameter'] > 1000 and up_args['to a parameter'] >= .98 * new_args['to a parameter'] and up_args['from itself'] <= 1.02 * new_args['from itself']
    why = ', '.join(w for w, good in (('the links of the compiler check did not come back', ok), ('arguments or results are linked to the wrong place', args_ok)) if not good)
    return f"{'FAIL, ' + why if why else 'OK'} | links from the compiler check: {n} | arguments and results, upgraded {up_args}, new index {new_args} | only in the upgraded store {d['more']}, only in the fresh index {d['less']} | answers: {q}"


def contracts(d, repo, limit):
    """ask for contracts until the answer is complete: (seconds or None, number of tries, last answer)"""
    t, n, last = time.time(), 0, ''
    while time.time() - t < min(limit, max(20, left() - 60)):
        n += 1
        r = d.b.call('contracts', {}, d.b.path(repo), timeout=90)
        last = re.sub(r'\s+', ' ', r.out + ' ' + r.err)
        if r.rc == 0 and not re.search(r'"fresh":\s*false|"state":\s*"(building|pending|stale|incomplete)|contract_analysis_pending|required_capability_incomplete', last):
            return round(time.time() - t, 1), n, last
        time.sleep(.7)
    return None, n, last


def told(last):
    m = re.search(r'"contract_analysis":\s*\{[^{}]*\}', last)
    return (m[0] if m else last[:260]) + ' total=' + str((re.search(r'"total":\s*(\d+)', last) or [0, '?'])[1])


class Watch(threading.Thread):
    """when does each repository have no old records any more?"""

    def __init__(self, b, t0):
        super().__init__(daemon=True)
        self.b, self.t0, self.done, self.first, self.quit = b, t0, {}, None, False
        self.start()

    def run(self):
        while not self.quit:
            try:
                r = {k: v.get('v2', 0) for k, v in records(self.b.store).items()}
                self.first = self.first or dict(r)
                for k, n in r.items():
                    if not n and self.first.get(k):
                        self.done.setdefault(k, round(time.time() - self.t0, 1))
            except Exception:
                pass
            time.sleep(.25)


class Saver(threading.Thread):
    """renames a small function again and again: how long does the save take, and when can it be found?"""

    def __init__(self, b, repo, file, name):
        super().__init__(daemon=True)
        self.b, self.repo, self.f, self.name, self.i, self.rows, self.quit = b, b.path(repo), b.path(repo) / file, name, 0, [], False
        self.m = Mcp(b, 'upgrade-test', self.repo).prove(f'::{name}0x', 'search', {'operation': 'symbols', 'query': f'{name}0x', 'options': {'limit': 5}})
        self.start()

    def tool(self, name, args):
        bad, text = self.m.tool(name, args, 120)
        return bad, text

    def run(self):
        while not self.quit:
            a, z = f'{self.name}{self.i}x', f'{self.name}{self.i + 1}x'
            t = time.time()
            bad, text = self.tool('edit', {'operation': 'file', 'target': {'file': str(self.f)}, 'match': a, 'replacement': z})
            ack = time.time() - t
            if bad:
                self.rows.append((t, ack, None, text[:200]))
                if len([r for r in self.rows if r[3]]) > 5:
                    return
                time.sleep(1)
                continue
            self.i += 1
            seen = None
            while time.time() - t < 90 and not self.quit:
                bad, text = self.tool('search', {'operation': 'symbols', 'query': z, 'options': {'limit': 5}})
                if not bad and f'::{z}' in text:
                    seen = time.time() - t
                    break
                time.sleep(.05)
            self.rows.append((t, ack, seen, ''))
            time.sleep(.2)

    def stats(self, a, z):
        r = [x for x in self.rows if a <= x[0] < z]
        f = lambda v: 'none' if not v else f'n={len(v)} median {sorted(v)[len(v) // 2]:.2f} max {max(v):.2f}'
        return f"answered [{f([x[1] for x in r if not x[3]])}] found [{f([x[2] for x in r if x[2]])}] not found in time {sum(1 for x in r if not x[2] and not x[3])} refused {[x[3] for x in r if x[3]][:2]}"


MARK = {'zap': ('options.go', '\nfunc upcheck0x() int { return 0 }\n'), 'hono': ('src/hono.ts', '\nexport function upcheck0x() { return 0 }\n'),
        'fastapi': ('fastapi/applications.py', '\n\ndef upcheck0x():\n    return 0\n'), 'template': ('backend/app/crud.py', '\n\ndef upcheck0x():\n    return 0\n')}


def case3():
    """v0.64.11, v0.64.14, new version: are old contract records renewed, how long does it take, and how long do saves wait?"""
    repos = ['zap', 'hono', 'fastapi', 'template']
    b = Box('c3', repos)
    for r, (f, text) in MARK.items():
        with open(b.path(r) / f, 'a') as h:
            h.write(text)
        b.git(b.path(r), 'commit', '-qam', 'a function to rename')
    (b.home / '.gortex').mkdir()
    (b.home / '.gortex/config.yaml').write_text('repos:\n' + ''.join(f'  - path: {b.path(r)}\n    name: {r}\n    workspace: demo\n' for r in repos))
    b.must = repos
    b.install('v0.64.11')
    d = Daemon(b, 'v0.64.11')
    if d.r.rc:
        raise Fail('v0.64.11 did not start: ' + short(d.r))
    say('v0.64.11 filled:', json.dumps(d.settle('v0.64.11')))
    s, n, last = contracts(d, 'zap', 120)
    say(f'v0.64.11 contracts: complete after {s} s, {n} tries:', told(last))
    end(d)
    say('records of v0.64.11:', json.dumps(records(b.store)))

    b.install(OLD)
    d = measured(b, 'v0.64.14 after v0.64.11', want(*repos))
    s, n, last = contracts(d, 'zap', 60)
    stuck = s is None
    say(f'v0.64.14 contracts: complete after {s} s, {n} tries:', told(last))
    fault = d.log('contract projection owner source missing', 2)
    end(d)
    old = records(b.store)
    say('records after v0.64.14:', json.dumps(old))
    b.keep('old')
    had = sum(v.get('v2', 0) for v in old.values())
    if not had:
        raise Fail('no old records are left before the last step, so nothing is tested')

    b.install(NEW)
    up = measured(b, 'new after v0.64.11 and v0.64.14', want(*repos))
    say('records after the upgrade, before anyone asks for contracts:', json.dumps(records(b.store)))
    up = end(up)
    b.keep('new')

    # the renewal on its own
    d = Daemon(b, 'renewal alone')
    d.settle('renewal alone', limit=400, hold=10)
    start = records(b.store)
    t0 = time.time()
    w = Watch(b, t0)
    s, n, last = contracts(d, 'zap', 150)   # they never got complete in the first run, in no version
    time.sleep(1)
    w.quit = True
    alone = {'old_records_before': {k: v.get('v2', 0) for k, v in start.items()}, 'complete_after_s': s, 'tries': n, 'records_renewed_after_s': w.done}
    show('RENEWAL alone:', alone)
    say('answer:', told(last))
    d.log('waits for new boundary receipts|baseline|could not be renewed|capture failed', 12)
    say('records after the renewal:', json.dumps(records(b.store)))
    end(d)
    after = records(b.store)
    say('files that still have an old record:', one(b.store, "SELECT repo_prefix, file_path, accepted FROM generation_contract_boundary_receipt WHERE view_gen = 0 AND version LIKE '%v2' LIMIT 20"))
    b.keep('renewed')

    # the same with saves going on
    b.use('new')
    d = Daemon(b, 'renewal with saves')
    d.settle('renewal with saves', limit=400, hold=10)
    savers = {r: Saver(b, r, MARK[r][0], 'upcheck') for r in ('fastapi', 'zap')}
    t1 = time.time()
    time.sleep(25)
    t2 = time.time()
    w = Watch(b, t2)
    s2, n2, last2 = contracts(d, 'zap', 150)
    t3 = time.time()
    time.sleep(20)
    w.quit = True
    show('RENEWAL with saves:', {'complete_after_s': s2, 'tries': n2, 'records_renewed_after_s': w.done})
    for r, x in savers.items():
        x.quit = True
        print(f'SAVES {r} before: {x.stats(t1, t2)}')
        print(f'SAVES {r} during: {x.stats(t2, t3)}')
        print(f'SAVES {r} after:  {x.stats(t3, time.time())}')
    saves = {r: x.stats(t2, t3) for r, x in savers.items()}
    for r, x in savers.items():
        during = [y for y in x.rows if t2 <= y[0] < t3]
        slow_ = [round(y[1], 2) for y in during if y[1] > 2]
        lost_ = [y[3] for y in during if y[3]]
        print(f'LIMIT case 3 | {r}: {len(during)} saves during the renewal, {len(lost_)} refused, {len(slow_)} longer than 2 s: {"ok" if during and not slow_ and not lost_ else "OVER"}', flush=True)
        if slow_ or lost_:
            red(f'{r}: saves during the renewal: refused {lost_[:2]}, longer than 2 s {slow_[:5]}')
    for r, x in savers.items():
        if not [1 for y in x.rows if not y[3]]:
            red(f'{r}: no save was accepted: {[y[3] for y in x.rows][:1]}')
    for x in savers.values():
        x.join(5)
        x.m.close()
    end(d)
    say('records after the renewal with saves:', json.dumps(records(b.store)))

    # a fresh index has the same contracts?
    b.use('new')
    for r in repos:
        b.git(b.path(r), 'checkout', '-q', '-f', 'HEAD')
    b.sh(FRESH)
    d = measured(b, 'fresh index', want(*repos))
    s3, _, last3 = contracts(d, 'zap', 150)
    say(f'fresh index, contracts: complete after {s3} s:', told(last3))
    end(d)
    b.keep('fresh')
    diff = compare('renewed/fresh', b.snap('renewed'), b.snap('fresh'), a='renewed')

    # what the guide says for people who stay on v0.64.14
    b.use('old')
    b.install(OLD)
    d = Daemon(b, 'workaround on v0.64.14')
    d.settle('workaround', limit=400, hold=8)
    for r in repos:
        q = b.sh(f'gortex call index_repository --index {b.path(r)} \\\n  --arg path={b.path(r)}', timeout=300, cwd=b.home)
        say(f'workaround {r}: {q.s} s', short(q, 240))
        if q.rc:
            q = b.sh(f'gortex call index_repository --arg path={b.path(r)}', timeout=300, cwd=b.path(r))
            say(f'   the same from inside the repository: {q.s} s', short(q, 240))
            red(f'the command that the guide gives for v0.64.14 failed for {r}')
    say('workaround, settled:', json.dumps(d.settle('workaround', limit=600, hold=8)))
    s4, _, last4 = contracts(d, 'zap', 90)
    say(f'workaround, contracts: complete after {s4} s:', told(last4), 'records', json.dumps(records(b.store)))
    end(d)

    left_over = sum(v.get('v2', 0) for v in after.values())
    show('NUMBERS case 3 upgrade:', {'text': brief(up)})
    if s is not None and s > 60:
        red(f'the renewal of the old contract records took {s} s, the limit is 60')
    if s is None:
        red('the question about contracts is refused' + (', also in a fresh index and in v0.64.14' if s3 is None and stuck else ', but not in a fresh index' if s3 is not None else ''))
    ok = left_over <= .01 * had
    return (f"{'OK' if ok else 'FAIL, the old records were not renewed'} | v0.64.14 was stuck: {stuck}, with the known log line: {bool(fault)} | old records before {had}, after {left_over} | contracts complete after {s} s alone, "
            f"{s2} s with saves | saves during the renewal: {saves} | total now {told(last).rsplit('total=', 1)[1]}, fresh {told(last3).rsplit('total=', 1)[1]} | links only renewed {diff['more']}, only fresh {diff['less']} | "
            f"workaround on v0.64.14 works: {s4 is not None} ({s4} s)")


def case4():
    """no go command at the first start of the new version, go is there later"""
    b = Box('c4', ['zap'])
    end(fill(b, OLD, ['zap']))
    n = {'v0.64.14': go_links(b.store)}
    b.keep('old')
    b.install(NEW)
    b.go = False
    say('go at the first start:', short(b.sh('command -v go || echo "no go command"')))
    d = measured(b, 'first start, no go command', want('zap'))
    d.log('go command|toolchain|go-types|provider (un|not )available|enrichment (starting|complete)', 12)
    say('status:', short(b.sh('gortex daemon status | head -40'), 1800))
    say('an answer meanwhile:', re.sub(r'\s+', ' ', b.call('get_callers', {'id': 'zap/sugar.go::SugaredLogger.Warn', 'depth': 1}, b.path('zap')).out)[:900])
    end(d)
    n['first start, no go'] = go_links(b.store)
    say('markers:', one(b.store, 'SELECT repo_prefix, provider, substr(indexed_sha, 1, 9), coverage FROM enrichment_state WHERE view_gen = 0'))
    b.go = True
    say('go at the second start:', short(b.sh('command -v go')))
    for i, before in ((2, ''), (3, ''), (4, 'GORTEX_WARMUP_FORCE_ENRICH=1 ')):
        if i == 4 and n['start 3, go is there'] >= .99 * n['v0.64.14']:
            break
        d = Daemon(b, f'start {i}', before=before)
        say(f'start {i}:', json.dumps(d.settle(f'start {i}')))
        d.log('enrichment (starting|complete)|full check|go-types: package load', 8)
        end(d)
        n[f'start {i}, go is there' + (', forced' if before else '')] = go_links(b.store)
    some(n, 'v0.64.14', 'start 2, go is there')
    ok = n['start 2, go is there'] >= .99 * n['v0.64.14']
    return f"{'OK, the links come back by themselves' if ok else 'FAIL, the links stay missing after a normal start'} | links from the compiler check: {n}"


def case5():
    """the full check by hand, exactly as in the guide"""
    b = Box('c5', ['zap'])
    z = b.path('zap')
    branch = b.git(z, 'symbolic-ref', '--short', 'HEAD')
    end(fill(b, NEW, ['zap']))
    n = {'full': go_links(b.store)}
    b.keep('full')
    d = Daemon(b, 'a save')
    d.settle('a save', limit=300, hold=6)
    for f in ('logger.go', 'zapcore/json_encoder.go'):
        pkg = re.search(r'^package \w+$', (z / f).read_text(), re.M)[0]
        r = b.call('edit_file', {'path': str(z / f), 'old_string': pkg + '\n', 'new_string': pkg + '\n\n// a saved comment\n'}, z)
        say('save', f, r.s, 's', short(r, 160) if r.rc else 'ok')
    d.settle('after the save', limit=300, hold=6)
    d.stop()
    n['after two saves'] = go_links(b.store)
    d = Daemon(b, 'normal start')
    d.settle('normal start', limit=300)
    d.stop()
    n['after a normal start'] = go_links(b.store)

    def forced(name):
        d = Daemon(b, 'stand-in')   # the guide's two lines need a running daemon
        r = b.sh('gortex daemon stop')
        say('$ gortex daemon stop:', short(r, 200))
        d.stop()
        d = Daemon(b, name, before='GORTEX_WARMUP_FORCE_ENRICH=1 ')
        say('$ GORTEX_WARMUP_FORCE_ENRICH=1 gortex daemon start --detach:', short(d.r, 300))
        s = d.settle(name)
        say(name, json.dumps(s))
        d.log('enrichment (starting|complete)|go-types: package load', 6)
        d.stop()
        n[name] = go_links(b.store)
        return s
    s1 = forced('after the forced start')
    d = Daemon(b, 'later start')
    d.settle('later start', limit=300, hold=8)
    d.stop()
    n['after a later normal start'] = go_links(b.store)

    b.git(z, 'checkout', '-q', '-f', 'HEAD')
    b.use('full')
    d = Daemon(b, 'branch switch')
    d.settle('branch switch', limit=300, hold=6)
    b.git(z, 'checkout', '-q', '--detach', 'v1.27.0')
    time.sleep(3)
    say('on v1.27.0:', json.dumps(d.settle('on v1.27.0', limit=300, hold=8)))
    b.git(z, 'checkout', '-q', branch)
    time.sleep(3)
    say('back again:', json.dumps(d.settle('back again', limit=300, hold=8)))
    d.stop()
    n['after a branch switch and back'] = go_links(b.store)
    d = Daemon(b, 'normal start')
    d.settle('normal start', limit=300)
    d.stop()
    n['then a normal start'] = go_links(b.store)
    s2 = forced('then the forced start')
    some(n, *n)
    # A link that a save or a start carries over loses its maker, and the next check leaves it alone. So these numbers say nothing about lost links: case 13 does.
    return f"STEPS DONE, lost links are judged in case 13 | links that still name the compiler check as their maker: {n} | forced start ready after {s1.get('ready_at')} and {s2.get('ready_at')} s"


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


def big(b, tag, patience, **extra):
    """start the installed version on the present store and ask three questions again and again, until each has its first right answer"""
    repo, had = b.path(BIG), b.files()
    file = str(next(repo.glob(CLASS_FILE)).relative_to(repo))
    ask3 = {'search_symbols': ({'query': CLASS, 'limit': 10}, lambda t: f'::{CLASS}' in t), 'find_usages': ({'id': f'{BIG}/{file}::{CLASS}', 'limit': 500}, lambda t: len(set(re.findall(SOURCES, t))) > 1),
            'read_file': ({'path': file}, lambda t: f'class {CLASS}' in t and not BREAK)}
    size = lambda t: len(set(re.findall(SOURCES, t)))
    d = Daemon(b, tag, **extra)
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
    while len(got) < 6 and d.at() < patience and d.alive() and not (done and d.at() - done > 60):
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


def big_text(m):
    f = m['first_right_answer_s']
    return (f"status answers after {m['status_answers_s']} s, first right answers " + ', '.join(f'{k} {v} s' for k, v in f.items()) + f"; all work done {m['ready_s']} s; memory {m['peak_memory_MiB']} MiB, log {m['peak_log_MiB']} MiB, written {m['written_MiB']} MiB by the count of the disk (all programs, with the last emptying of the log at the stop), "
            f"store {m['files_after_MiB'].get('store.sqlite')} MiB; files named at first {m['files_named_first']}, when ready {m['files_named_when_ready']}")


def upgrade_of_big(name, before, after, tag):
    b = big_box(name)
    b.install(before)
    d = Daemon(b, f'{before}, first index')
    say(before, 'filled:', json.dumps(d.settle(d.tag, limit=3000)))
    end(d)
    b.install(after)
    return big_text(big(b, tag, 4500))


def case7():
    """a large TypeScript project, upgrade from v0.64.14: when are the first questions about its code answered, and what is said until then?"""
    return 'OK | upgrade from v0.64.14: ' + upgrade_of_big('c7', OLD, NEW, 'upgrade')


def case8():
    """the same project with a new index"""
    b = big_box('c8')
    b.install(NEW)
    return 'OK | new index: ' + big_text(big(b, 'new index', 3000))


def case9():
    """the same project, upgrade from v0.64.13 to v0.64.14: is it new that questions have to wait?"""
    return 'OK | upgrade from v0.64.13 to v0.64.14: ' + upgrade_of_big('c9', 'v0.64.13', OLD, 'v0.64.14 after v0.64.13')


def case10(versions=((OLD, 'c10a'), (NEW, 'c10b')), strict=False):
    """no upgrade at all: one file gets a new function at its end while the daemon is stopped. Do the links from arguments in the old functions of that file still name the parameters after the next start?
    And: a parameter gets a new name. Does the link from a call in another file, which did not change, name the parameter it has now?"""
    out, callers, file, other = {}, {}, 'zapcore/json_encoder.go', 'zapcore/caller_here.go'
    node = f'zap/{file}::'
    first, after = 'first index', 'start after a new function was added'
    # what is done: a new function, a comment, or 'old>new' for the name of the parameter of takeThis
    steps = [('a new function saved while the daemon runs', 'extraOne'), ('a parameter renamed while the daemon runs', 'label>title'),
             (after, 'extraTwo'), ('one more start', ''), ('a comment saved while the daemon runs', '//'), ('another new function saved while the daemon runs', 'extraThree'),
             ('start after a parameter was renamed', 'title>heading'), ('one more start after that', ''), ('a parameter renamed again while the daemon runs', 'heading>caption')]

    def count(path):
        e = [e for e in edges(path) if e[3] == f'zap/{file}' and '::extra' not in e[0] + e[1]]
        arg, ret = [x for x in e if x[2] == 'arg_of'], [x for x in e if x[2] == 'returns_to']
        return {'arg_of': len(arg), 'to a parameter': sum('#param:' in x[1] for x in arg), 'returns_to': len(ret), 'from the receiving function itself': sum(x[0] == x[1].split('#')[0] for x in ret)}

    def caller(path, now):
        """the links between the call in the other file and takeThis; right is exactly one arg_of, to the parameter with its present name"""
        e = sorted((e[2], e[0].split('::')[-1], e[1].split('::')[-1]) for e in edges(path) if e[3] == f'zap/{other}' and e[2] in ('arg_of', 'returns_to', 'calls'))
        return {'right': [x[2] for x in e if x[0] == 'arg_of'] == [f'takeThis#param:{now}'], 'parameter now': now, 'links': [' '.join(x) for x in e]}

    def add(b, what):
        if '>' in what:
            old, now = what.split('>')
            f = b.path('zap') / file
            s = f.read_text()
            assert s.count(f'takeThis({old} string') == 1
            f.write_text(s.replace(f'takeThis({old} string, n int) string {{ return {old} }}', f'takeThis({now} string, n int) string {{ return {now} }}'))
            return
        with open(b.path('zap') / file, 'a') as f:
            f.write('\n// one more line\n' if what == '//' else f'\nfunc {what}(n int) int {{ return n + 1 }}\n')

    def flow(b, now):
        q = b.call('flow_between', {'source_id': node + 'passOn#param:text', 'sink_id': node + 'takeIt#param:word'}, b.path('zap'))
        o = b.call('flow_between', {'source_id': f'zap/{other}::callIt#param:text', 'sink_id': node + f'takeThis#param:{now}'}, b.path('zap'))
        def said(r):
            try:
                j = json.loads(r.out)
                return f"{j['total']} paths, the first with {len(j['paths'][0].get('edges') or j['paths'][0].get('hops') or j['paths'][0]) if j['paths'] else 0} parts"
            except (ValueError, KeyError, TypeError, AttributeError, IndexError):
                return short(r, 420)
        return {'in the same file': said(q), 'from the other file': said(o)}
    paths = {}
    for v, name in versions:
        b = Box(name, ['zap'])
        with open(b.path('zap') / file, 'a') as f:
            f.write('\nfunc passOn(n int, text string) string { return takeIt(text, n) }\n\nfunc takeIt(word string, n int) string { return word }\n\nfunc takeThis(label string, n int) string { return label }\n')
        (b.path('zap') / other).write_text('package zapcore\n\nfunc callIt(text string) string { return takeThis(text, 1) }\n')
        b.git(b.path('zap'), 'add', '-A')
        b.git(b.path('zap'), 'commit', '-qm', 'four functions')
        now = 'label'
        end(fill(b, v, ['zap']))
        b.keep('before')
        out[v], callers[v] = {first: count(b.store)}, {first: caller(b.store, now)}
        for step, what in steps:
            saved = step.endswith('while the daemon runs')
            if what and not saved:
                add(b, what)
            d = Daemon(b, f'{v}, {step}')
            d.settle(d.tag, limit=400)
            if step == steps[0][0]:
                paths[v, first] = flow(b, now)
                show(f'FLOW {v}, {first}:', paths[v, first])
            if saved:
                add(b, what)
                time.sleep(12)
                d.settle(d.tag, limit=400)
            now = what.split('>')[1] if '>' in what else now
            paths[v, step] = flow(b, now)
            show(f'FLOW {d.tag}:', paths[v, step])
            t = d.timeline()
            show(f'STEPS {d.tag}:', {'reread': t.get('reread'), 'arguments': t.get('arguments')})
            d.m = {}
            end(d)
            out[v][step], callers[v][step] = count(b.store), caller(b.store, now)
            if what.startswith('extra') and not any(f'::{what}' in e[0] + e[1] for e in edges(b.store)):
                red(f'{d.tag}: the new function {what} is not in the store, so this step proves nothing')
            if step == after:
                b.keep('after')
        side_by_side(b, f'case 10 {v}', 'after', 'before', 10)
        for k, n in out[v].items():
            show(f'ARGUMENTS case 10 {v}, {k}:', n)
            show(f'CALLER case 10 {v}, {k}:', callers[v][k])
    if strict:
        # after a start as many right links as after the save before it, and both data paths are found at every point
        wrong, had = [], None
        for v, o in out.items():
            for k, n in o.items():
                if k != first and had and k != steps[0][0] and (n['to a parameter'] < had['to a parameter'] or n['from the receiving function itself'] > had['from the receiving function itself'] or n['arg_of'] != had['arg_of'] or n['returns_to'] != had['returns_to']):
                    wrong.append(f'{k}: {n}, before it {had}')
                if k == steps[0][0]:   # the state after a save, while the daemon runs, is what every later point must keep
                    had = n
                wrong += [f'{k}: no data path {w}' for w, a in paths[v, k].items() if not re.match(r'[1-9]\d* paths', a)]
                if not callers[v][k]['right']:
                    wrong.append(f'{k}: the call in the other file: {callers[v][k]}')
        return ('OK, every start keeps the links' if had and not wrong else 'FAIL, ' + '; '.join(wrong or ['nothing was compared'])) + f' | {out}'
    bad = [f'{v}: {k}' for v, o in out.items() for k, n in o.items() if n != o[first]]
    far = [f'{v}: {k}' for v, o in callers.items() for k, n in o.items() if not n['right']]
    return ('OK' if not bad + far else f'FAIL, links in the changed file differ from the first index: {bad}; the call in the other file does not name the parameter: {far}')


def case11():
    """case 10 with the new version only: red if a start loses one of the links"""
    return case10(((NEW, 'c11'),), True)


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


def case12():
    """a large TypeScript project, everything on one machine: one store made by v0.64.14, then v0.64.14 started again on it, then the new version on a copy of the same store, then a new index of the new version"""
    b, out = big_box('c12'), {}
    with open(b.path(BIG) / NUMBERS, 'a') as f:   # a small function for the saves at the end
        f.write('\nexport function upcheck0x() { return 0; }\n')
    b.git(b.path(BIG), 'commit', '-qam', 'a function to rename')
    b.install(OLD)
    d = Daemon(b, 'v0.64.14, first index')
    s = d.settle(d.tag, limit=3000)
    say('filled:', json.dumps(s))
    d.m = {**d.timeline(), 'ready_s': s.get('ready_at', s)}
    show(f'TIMES {d.tag}:', d.m)
    long_steps(d, d.tag)
    first = end(d)
    b.keep('made by v0.64.14')
    first['store_path'] = b.snap('made by v0.64.14')
    if not BREAK:
        t = time.time()
        wrong, n = TROUBLE(b, 'made by v0.64.14', False, repo=BIG, slow=.03 if SMALL else None)   # slowed down in a rehearsal, because its store is small
        print(f'INTERRUPTED the rewrite of the large store: {n} checks, {len(wrong)} failed {wrong} | took {time.time() - t:.0f} s', flush=True)
        for w in wrong:
            red(w)
        if n < 17:
            red(f'only {n} checks of the interrupted rewrite')
    for tag, version_, limit in (('v0.64.14 started again', OLD, 2400), ('upgrade', NEW, 3600), ('new index', NEW, 3000))[:1 if BREAK else 3]:
        if tag == 'new index':
            shutil.rmtree(b.home / '.gortex/store', ignore_errors=True)
        else:
            b.use('made by v0.64.14')
        b.install(version_)
        out[tag] = big(b, tag, limit)
    text = ' || '.join(f'{k}: {big_text(m)}' for k, m in out.items())
    if not BREAK:
        limits(first, out)
    return 'OK | ' + text


TROUBLE = None   # the interrupted rewrite, it needs the tools of the guide (set in run.py)


def limits(first, out):
    """the rule for the large project, fixed before there were data. The first index of v0.64.14 on the same machine is the measure for times, because machines differ."""
    up, new, before = out['upgrade'], out['new index'], out['upgrade']['files_before_MiB'].get('store.sqlite', 0)
    last = lambda m: max(m['first_right_answer_s'].values()) if len(m['first_right_answer_s']) == 6 else None
    T, R, need = first.get('queryable_at'), first.get('ready_s'), None
    try:
        need = mib(space_needed(b_store_before(first)))
    except (OSError, sqlite3.Error, KeyError, TypeError):
        pass
    log_ = up['files_before_MiB'].get('store.sqlite-wal', 0)
    rows = [('upgrade: last of six first right answers, s', last(up), T, 1.6, 'the time until the first index of v0.64.14 answers'), ('upgrade: all work done, s', up['ready_s'], R, 1.3, 'the first index of v0.64.14'),
            ('upgrade: memory, MiB', up['peak_memory_MiB'], first['peak_memory_MiB'], .65, 'the first index of v0.64.14'), ('upgrade: log, MiB', up['peak_log_MiB'], first['peak_log_MiB'], 1.1, 'the first index of v0.64.14'),
            ('upgrade: disk, MiB', up['peak_disk_MiB'], before, 2.9, 'the store before the upgrade'),
            ('upgrade: disk during the rewrite, MiB', up['peak_disk_schema_MiB'], 2 * before + log_ + need if need else None, 1, 'the store, its copy and the space that the guide names'),
            ('upgrade: store afterwards, MiB', main_file(up), before, 1.25, 'the store before the upgrade'),
            ('new index: last of six first right answers, s', last(new), T, .75, 'the time until the first index of v0.64.14 answers'), ('new index: all work done, s', new['ready_s'], R, 1.25, 'the first index of v0.64.14'),
            ('new index: memory, MiB', new['peak_memory_MiB'], first['peak_memory_MiB'], 1.15, 'the first index of v0.64.14'), ('new index: log, MiB', new['peak_log_MiB'], first['peak_log_MiB'], 1.25, 'the first index of v0.64.14'),
            ('new index: store, MiB', main_file(new), main_file(first), .95, 'the store of v0.64.14')]
    for what, value, measure, times, of in rows:
        good = isinstance(value, (int, float)) and isinstance(measure, (int, float)) and value and measure
        over = not good or value > times * measure
        print(f'LIMIT {what}: {value}, at most {round(times * measure, 1) if good else "?"} ({times} x {measure}, {of}): ' + ('NO NUMBER' if not good else 'not judged in a rehearsal' if SMALL else 'OVER' if over else 'ok'), flush=True)
        if not good:
            red(f'no number for the limit "{what}"')
        elif over and not SMALL:
            red(f'over the limit: {what} {value}, at most {times * measure:.0f}')


def b_store_before(first):
    return first['store_path']


def compiler_gap(title, name, x_path, y_path):
    """links of the Go compiler check in a new index of the same files: are they in the other store, and who made them there?"""
    x, y = edges(x_path), edges(y_path)
    made_there = [e for e, m in y.items() if m == 'go-types']
    away = [e for e in made_there if e not in x]
    other = Counter((e[2], x[e]) for e in made_there if e in x and x[e] != 'go-types')
    extra = [e for e, m in x.items() if m == 'go-types' and e not in y]
    print(f'GAP {title}, {name}: {len(made_there)} compiler links in a new index of the same files | not there: {len(away)} {dict(Counter(e[2] for e in away).most_common(8))} | '
          f'there with another maker: {sum(other.values())}', {f'{k} by {m}': n for (k, m), n in other.most_common(6)}, f'| only here: {len(extra)} {dict(Counter(e[2] for e in extra).most_common(6))}', flush=True)
    if away:
        print('      not there, by the file they stand in:', dict(Counter(e[3] for e in away).most_common(8)))
    for word, some_ in (('not there', away), ('only here', extra)):
        seen = Counter()
        for e in sorted(some_, key=lambda e: (e[2], e[4] % 7, e[0])):
            seen[e[2]] += 1
            if seen[e[2]] <= 3:
                print(f'      {word}: {e[2]} {e[0]} -> {e[1]} @{e[3]}:{e[4]}')
    sys.stdout.flush()
    return {'not there': len(away), 'other maker': sum(other.values()), 'only here': len(extra)}


def case13():
    """case 5 again in detail, with v0.64.14 and with the new version: every step against a new index of the same files"""
    out = {}
    for v in (OLD, NEW):
        b = Box('c13', ['zap'])
        z = b.path('zap')
        branch = b.git(z, 'symbolic-ref', '--short', 'HEAD')
        force = 'GORTEX_WARMUP_FORCE_ENRICH=1 '

        def start(tag, before='', keep=True):
            d = Daemon(b, f'{v}, {tag}', before=before)
            d.settle(d.tag, limit=300, hold=8)
            if not keep:
                return d
            d.stop()
            b.keep(tag)

        def new_index(tag):
            b.sh(FRESH)
            start(tag)
        end(fill(b, v, ['zap']))
        start('started again')
        start('forced, nothing changed', force)
        new_index('new index')

        b.use('started again')
        was = {f: (z / f).stat() for f in ('logger.go', 'zapcore/json_encoder.go')}
        d = start('two saves', keep=False)
        for f in ('logger.go', 'zapcore/json_encoder.go'):
            pkg = re.search(r'^package \w+$', (z / f).read_text(), re.M)[0]
            r = b.call('edit_file', {'path': str(z / f), 'old_string': pkg + '\n', 'new_string': pkg + '\n\n// a saved comment\n'}, z)
            say('save', f, r.s, 's', short(r, 160) if r.rc else 'ok')
            if r.rc:
                red(f'{v}: the save of {f} was refused')
        d.settle(f'{v}, after the saves', limit=300, hold=8)
        d.stop()
        b.keep('two saves')
        start('saves, normal start')
        start('saves, forced start', force)
        start('saves, later normal start')
        new_index('new index with the saves')

        b.git(z, 'checkout', '-q', '-f', 'HEAD')
        for f, st in was.items():   # with the old times too, so that the next start does not find changed files
            os.utime(z / f, ns=(st.st_atime_ns, st.st_mtime_ns))
        b.use('started again')
        d = start('branch switch', keep=False)
        b.git(z, 'checkout', '-q', '--detach', 'v1.27.0')
        time.sleep(3)
        d.settle(f'{v}, on v1.27.0', limit=300, hold=8)
        b.git(z, 'checkout', '-q', branch)
        time.sleep(3)
        d.settle(f'{v}, back again', limit=300, hold=8)
        d.stop()
        b.keep('branch switch')
        start('switch, normal start')
        start('switch, forced start', force)

        steps = {'new index': ('started again', 'forced, nothing changed', 'branch switch', 'switch, normal start', 'switch, forced start'),
                 'new index with the saves': ('two saves', 'saves, normal start', 'saves, forced start', 'saves, later normal start')}
        n = {k: go_links(b.snap(k)) for against, names in steps.items() for k in (against, *names)}
        some(n, *n)
        g = {k: compiler_gap(v, k, b.snap(k), b.snap(against)) for against, names in steps.items() for k in names}
        out[v] = {k: {'compiler links': n[k], **g.get(k, {})} for k in n}
        for k, against in (('saves, forced start', 'new index with the saves'), ('switch, forced start', 'new index')):
            compare(f'{v}, {k}/{against}', b.snap(k), b.snap(against), a='forced', b='new index', examples=2, limit=10)
    print('STEPS links of the compiler check | not there | there with another maker | only here')
    for k in out[NEW]:
        print(f'STEPS {k:28}', *(f'| {v}: ' + ' / '.join(str(out[v][k].get(q, '-')) for q in ('compiler links', 'not there', 'other maker', 'only here')) for v in out))
    sys.stdout.flush()
    worse = [k for k in out[NEW] if out[NEW][k].get('not there', 0) > out[OLD][k].get('not there', 0)]
    lost = {k: out[NEW][k]['not there'] for k in ('saves, forced start', 'switch, forced start')}
    return (f"{'OK' if not any(lost.values()) else 'WORKS, WITH DIFFERENCES'} | after the forced start not there: {lost}, in v0.64.14 { {k: out[OLD][k]['not there'] for k in lost} } | "
            f"steps where the new version misses more than v0.64.14: {worse or 'none'}")
END_OF_CASES

cat > $U/t/guide.py <<'END_OF_GUIDE'
"""Case 6 of the upgrade test: the commands of the upgrade guide as they are written there, in the same order.
Every check prints a line that starts with GUIDE and says ok, NOT AS WRITTEN or look (nothing to decide by itself)."""
import traceback
from cases import *

CHECKS = []


def check(name, good, text='', width=700, had=True):
    """good: True, False, or None if a person has to decide. had: what the check needs in order to say anything; without it the check is red"""
    t = str(text).strip()
    good = good if good is None else bool(good)
    empty = not had or good is None and not t
    word = 'NOTHING TO LOOK AT' if empty else 'look' if good is None else 'ok' if good else 'NOT AS WRITTEN'
    CHECKS.append((name, 'empty' if empty else good))
    print(f'GUIDE {len(CHECKS):02d} [{word}] {name}' + (f'\n      ' + t[:width].replace('\n', '\n      ') if t else ''), flush=True)
    return good and not empty


def text_of(r, n=700):
    return f'exit code {r.rc}, {r.s} s\n' + (r.out + ('\n[stderr] ' + r.err if r.err.strip() else '')).strip()[:n]


def cmd(b, line, good=None, cwd=None, timeout=180, width=700, **env):
    r = b.sh(line, cwd=cwd, timeout=timeout, **env)
    try:
        fine = None if good is None else bool(good(r))
    except Exception as e:
        fine, r = False, r._replace(err=f'{r.err}\n[the check itself: {e!r}]')
    if good is None:
        say('$ ' + line.replace(str(W), '..')[:170], text_of(r, width))
        return r
    check('$ ' + line.replace(str(W), '..').replace('\n', ' ; ')[:170], fine, text_of(r, width), width + 60)
    return r


def refused_in_background(b, reason, times=10, or_log=False):
    """a start in the background returns when the socket is there: does it still tell why the store was refused?"""
    said = Counter()
    for _ in range(times):
        r = b.sh('gortex daemon start --detach', timeout=100)
        text = re.sub(r'pid \d+', 'pid N', re.sub(r'\s+', ' ', r.out + r.err)).replace(str(W), '..')
        said[f'exit code {r.rc}, ' + ('names the reason' if reason in text else 'names the log file, names the reason' if or_log and 'cache/daemon.log' in text else 'does not name the reason: ' + text[:200])] += 1
        time.sleep(1)
    quit_all()
    check(f'gortex daemon start --detach tells the reason every time ("{reason[:60]}")', all(k.endswith(', names the reason') and 'exit code 0' not in k for k in said), '\n'.join(f'{n} of {times}: {k}' for k, n in said.items()), 1200)
    say('gortex daemon status after a refused start:', short(b.sh('gortex daemon status'), 500))


def callers_of_errors_new(b, where, title):
    """asked with the name that the guide uses, and with the id in the store"""
    ids = [r[0] for r in one(b.store, "SELECT DISTINCT id FROM nodes WHERE id LIKE '%errors%New' AND id NOT LIKE 'zap/%' ORDER BY 1")]
    say(title, 'ids of errors.New in the store:', ids)
    got = {}
    for i in ['errors.New', *ids[:3]]:
        for place in ('zap', where):
            r = b.call('get_callers', {'id': i, 'depth': 1, 'limit': 50}, b.path(place))
            listed = sorted(set(re.findall(r'[\w:/.-]+::New', r.out))) if 'ambiguous' in r.out else []
            n = len({x for x in rows_of(r.out) if x[1].startswith('zap/')})
            got[i, place] = short(r, 160) if r.rc else n or listed or 0
            if i == 'errors.New':
                say(f'   {title}, the answer to {i} in {place}:', re.sub(r'\s+', ' ', r.out + r.err)[:500])
    for k, v in got.items():
        say(f'   {title}, get_callers {k[0]} asked in {k[1]}:', v)
    return got


def start(b, tag, args='', trees=(), limit=400, hold=5, settle=True, **k):
    d = Daemon(b, tag, args, trees=trees, **k)
    if settle and not d.r.rc:
        d.ready = d.settle(tag, limit=limit, hold=hold)
    return d


def foreground(b, line, seconds):
    """run a command that may not come back: (did it come back, its text, the process)"""
    f = open(b.d / 'tmp/foreground', 'w+')
    p = subprocess.Popen(['bash', '-c', line], cwd=b.repos, env=b.env(), stdin=subprocess.DEVNULL, stdout=f, stderr=subprocess.STDOUT)
    try:
        p.wait(seconds)
    except subprocess.TimeoutExpired:
        pass
    f.seek(0)
    return p.poll() is not None, f.read(), p


def sums(b):
    """what is in the store; reading it can leave an empty log file behind, which does not count"""
    return {f.name: sha(f) for f in (b.store, b.store.with_name('store.sqlite-wal')) if f.exists() and f.stat().st_size}


def version_of_copy(b):
    """the version of a store that was cut off, read from a copy so that the store itself is not touched"""
    c = b.d / 'tmp/copy'
    shutil.rmtree(c, ignore_errors=True)
    c.mkdir()
    for f in ('store.sqlite', 'store.sqlite-wal'):
        if (b.store.parent / f).exists():
            shutil.copy2(b.store.parent / f, c / f)
    try:
        db = orders(sqlite3.connect(c / 'store.sqlite'))
        v = db.execute('PRAGMA user_version').fetchone()[0], db.execute('PRAGMA quick_check').fetchone()[0]
        db.close()
        return v
    except sqlite3.Error as e:
        return f'unreadable: {e}', '?'


def free(p):
    s = os.statvfs(p)
    return s.f_bavail * s.f_frsize


def big(b):
    return {str(f.relative_to(b.home)): mib(f.stat().st_size) for f in b.home.rglob('*') if f.is_file() and not f.is_symlink() and f.stat().st_size > 3 << 20 and 'bin/' not in str(f.relative_to(b.home))}



def logs(b):
    """everything that the present start wrote into its log files"""
    return '\n'.join(f.read_text(errors='replace') for f in sorted(b.cache.glob('daemon*.log*'))) if b.cache.exists() else ''


def over(b):
    """has the present start written the line that ends the rewrite?"""
    return bool(re.search(r'schema migration complete[^\n]*"version":\s*%d\b' % SCHEMA, logs(b)))


def rewritten(b, d, limit=1800):
    """wait for that line; the caller stops the daemon in the same moment, before files are read again"""
    while d.alive() and d.at() < limit and not over(b):
        time.sleep(.02)
    return over(b)


def until(b, d, enough, seen, first=None, limit=1800):
    """follow what `gortex daemon status` says about the rewrite until enough(percent, text); False if the rewrite was over before"""
    while d.alive() and d.at() < limit:
        r = b.sh('gortex daemon status', timeout=60)
        text = re.sub(r'\s+', ' ', (r.err + ' ' + r.out).split('Usage:')[0]).strip()
        m = re.search(rf'migrating schema v{SCHEMA} \(.*?\): (.*?), (\d+)%', text)
        if m:
            if not seen and first:
                first()
            seen.append((d.at(), int(m[2]), m[1], text))
            if enough(int(m[2]), m[1]):
                return True
        elif not r.rc:
            return False
        time.sleep(.03)
    return False


def gone(d, limit):
    t = time.time()
    while d.alive() and time.time() - t < limit:
        time.sleep(.1)
    if d.alive():
        return False
    d.quit = d.over = True
    d.th.join(5)
    if d.brake:
        d.brake.end()
    return True


def words(b, d, repo):
    """what a user and an agent see in the middle of the rewrite: the guide quotes these texts"""
    at_first, t = record(b.store), d.at()
    r = b.sh('gortex daemon status', timeout=60)
    print(f'WORDS 1. gortex daemon status, {t} s after the start, the rewrite stands at {at_first}: exit code {r.rc}, answered after {r.s} s\n--- standard output\n{r.out.rstrip()}\n--- standard error\n{r.err.rstrip()}\n---', flush=True)
    t = time.time()
    m = Mcp(b, 'claude-code', b.path(repo))
    print(f'WORDS 2. a new agent session, initialize is answered after {time.time() - t:.2f} s, its instructions: ' + json.dumps((m.hello.get('result') or m.hello).get('instructions', ''), ensure_ascii=False)[:1200], flush=True)
    got = {}
    for name, args in (('search', {'operation': 'symbols', 'query': 'Logger'}), ('workspace', {'operation': 'index'})):
        t = time.time()
        got[name] = json.dumps(m.ask('tools/call', {'name': name, 'arguments': args}, 60), ensure_ascii=False)
        print(f'WORDS 3. {name} {json.dumps(args)}, answered after {time.time() - t:.2f} s:\n{got[name][:1800]}', flush=True)
    m.close()
    lines = [l for l in logs(b).splitlines() if 'schema migration' in l]
    print('WORDS 4. the log:\n' + '\n'.join(lines[-3:]), flush=True)
    said, at_last = re.sub(r'\s+', ' ', r.out + ' ' + r.err), record(b.store)
    good = (r.rc != 0 and f'the store is being upgraded and the daemon answers when it is done: migrating schema v{SCHEMA} (' in said and bool(re.search(r', \d+%', said)), '"retryable": true' in got['search'] and 'opening or migrating' in got['search'],
            'migrating schema' in got['workspace'], any('schema migration progress' in l and '"percent"' in l for l in lines))
    check('in the middle of the rewrite, the status command, the answer to an agent, the state of the index and the log say what is going on', all(good), f'status {good[0]}, answer to an agent {good[1]}, state of the index {good[2]}, log {good[3]}; the rewrite stood at {at_first}, then at {at_last}', 900, had=bool(at_first and at_last))


def trouble(b, source, small, final=None, repo='zap', slow=None):
    """The rewrite of the store is stopped, killed and runs into a full disk, and v0.64.14 is started on the store in between. Afterwards every stored symbol and link has to be there."""
    T, d, mine = 'interrupted rewrite: ', None, len(CHECKS)
    b.use(source)
    b.install(NEW)
    if small:   # the texts for the guide, in a start of its own that is even slower
        d = Daemon(b, 'the texts in the middle', slow=.03)
        try:
            if until(b, d, lambda p, t: p >= 20, []):
                words(b, d, repo)
            else:
                check('in the middle of the rewrite, the texts', False, had=False)
        except Exception as e:
            check('in the middle of the rewrite, the texts', False, f'the check itself: {e!r}')
        d.stop(kill=True)
        quit_all()
        b.use(source)
        b.install(NEW)
    before, copy = b.snap(source), b.store.parent / 'store.sqlite.v50.backup'
    size = sum(f.stat().st_size for f in b.store.parent.iterdir() if f.name in ('store.sqlite', 'store.sqlite-wal'))
    slow = slow or (.1 if small else None)
    say(f'store {mib(size)} MiB, {mib(data_in(b.store))} MiB of it used; space for the upgrade by our own estimate {mib(space_needed(b.store))} MiB')
    disk = OwnDisk(b, size + space_needed(b.store) + (1 << 30))
    now = lambda: record(b.store)
    beyond = lambda s, least: min(94, max(least, (s[-1][1] if s else 0) + (4 if small else 8)))   # further than the last stop, wherever that was
    show_seen = lambda s: f'{len(s)} answers of gortex daemon status with a percentage: ' + ' | '.join(f'{a} s: {t}, {p}%' for a, p, t, _ in s[::max(1, len(s) // 8)][:9])
    try:
        # 1. gortex daemon stop in the middle; meanwhile questions are asked
        d = Daemon(b, 'stopped in the middle', slow=slow)
        seen, asked = [], {}

        def questions_now():
            r = b.call('search_symbols', {'query': 'Logger'}, b.path(repo), timeout=60)
            asked['command line'] = short(r, 500)
            m = Mcp(b, 'claude-code', b.path(repo))
            asked['session'] = m.tool('search', {'operation': 'symbols', 'query': 'Logger'}, 60)[1]
            m.close()
        hit = until(b, d, lambda p, t: p >= (1 if small else 8), seen, questions_now)
        if hit and not small:
            try:
                words(b, d, repo)
            except Exception as e:
                check('in the middle of the rewrite, the texts', False, f'the check itself: {e!r}')
        r = d.stop()
        one_ = now()
        print(f'WHERE {T}after gortex daemon stop: {one_}', flush=True)
        check(T + 'gortex daemon status shows how far the upgrade is', bool(seen), show_seen(seen) + (f'\nin full: {seen[-1][3][:400]}' if seen else ''), 1500)
        check(T + 'questions are refused with the advice to try again', all('repo_loading' in t or 'opening or migrating' in t for t in asked.values()) and '"retryable": true' in asked.get('session', ''), json.dumps(asked), 1200, had=len(asked) == 2)
        check(T + 'gortex daemon stop ends the daemon in the middle of the rewrite', r.rc == 0 and d.took_stop < 120, f'{d.took_stop} s, {short(r, 200)}', had=hit and bool(one_))
        v, ok = version(b.store), sound(b.store)
        check(T + f'the store is intact after the stop and has version {SCHEMA}', ok == 'ok' and v == SCHEMA, f'version {v}, check {ok}, {one_}', had=bool(one_))
        check(T + 'the backup was written before the rewrite', copy.exists() and version(copy) == 50, b.files(), had=bool(one_))

        # 2. v0.64.14 on the half converted store
        b.install(OLD)
        was = sums(b)
        r = b.sh('gortex daemon start', timeout=120)
        text = r.out + r.err + logs(b)
        check(T + f'v0.64.14 refuses the store whose rewrite is not finished (stored v{SCHEMA}, supported v50)', r.rc != 0 and f'stored v{SCHEMA}, supported v50' in text,
              f'exit code {r.rc}: ' + next((l for l in text.splitlines() if 'supported v50' in l), text[-400:])[:600], 900, had=bool(one_))
        for _ in range(2):
            b.sh('gortex daemon start --detach', timeout=100)
        quit_all()
        check(T + 'v0.64.14 leaves it unchanged, after three starts', sums(b) == was and now() == one_, f'{was} {sums(b)}', had=bool(one_))
        b.install(NEW)

        # 3. kill -9 in the middle; the backup is made to look 15 days old
        if copy.exists():
            os.utime(copy, (time.time() - 15 * 86400,) * 2)
        had = copy.stat().st_size if copy.exists() else 0
        goal = beyond(seen, 63 if small else 25)
        d, seen = Daemon(b, 'killed in the middle', slow=slow), []
        hit = until(b, d, lambda p, t: p >= goal, seen)
        d.stop(kill=True)
        two = now()
        print(f'WHERE {T}after kill -9: {two}', flush=True)
        rows = re.search(r'(\d+) of \d+ rows', seen[0][2]) if seen else None
        check(T + 'the next start goes on where the last one stopped', far(two) > far(one_) and (not rows or int(rows[1]) >= one_['rows_done']), f'stopped at {one_}, killed at {two}\n' + show_seen(seen), 1300, had=hit and bool(one_ and two))
        ok = sound(b.store)
        check(T + 'the store is intact after kill -9', ok == 'ok', f'check {ok}', had=bool(two))
        check(T + 'a backup of 15 days stays while the upgrade is not finished', copy.exists() and copy.stat().st_size == had, b.files(), had=bool(two) and had > 0)

        # 4. the disk fills up in the middle
        goal = beyond(seen, 72 if small else 45)
        d, seen = Daemon(b, 'full disk in the middle', slow=slow), []
        hit = until(b, d, lambda p, t: p >= goal, seen)
        say('free now', disk.full(), 'MiB', show_seen(seen))
        ended = gone(d, 300)
        text = re.sub(r'\s+', ' ', logs(b))
        if not ended:
            d.stop(kill=True)
        want_ = (rf'not enough free disk space to upgrade the sqlite store schema: the disk filled while upgrading \S+ from v50 to v{SCHEMA}, \d+ bytes \([\d.]+ MiB\) available; '
                 r'the store is intact and the upgrade continues from where it stopped — free disk space on that volume, then start again')
        full = re.search(want_, text)
        after = b.sh('gortex daemon status', timeout=60)
        told = len(re.findall(r'not enough free disk space to upgrade the sqlite store schema', logs(b)))
        empty = [disk.free()]
        again, t = b.sh('gortex daemon start --detach', timeout=120), time.time()
        while d.find() and time.time() - t < 60:
            time.sleep(.2)
        then, text = b.sh('gortex daemon status', timeout=60), re.sub(r'\s+', ' ', logs(b))
        told = len(re.findall(r'not enough free disk space to upgrade the sqlite store schema', text)) - told
        reason = text[max(0, text.rfind('not enough free disk space')):][:420]
        empty.append(disk.free())
        quit_all()
        disk.clear()
        three = now()
        print(f'WHERE {T}after the full disk: {three}', flush=True)
        check(T + 'when the disk fills up, the daemon stops and the log has the text of the guide', ended and bool(full), f'daemon ended by itself: {ended}\n' + (full[0] if full else text[-900:]), 1500, had=hit and bool(three))
        named = 'not enough free disk space to upgrade the sqlite store schema' in again.out + again.err
        ok = sound(b.store)
        # the third form of the guide: not a byte is free, so the log could not take the reason either
        silent = again.rc == 1 and re.search(r'(?m)^Error: daemon exited during startup \(exit status 1\); check \S+/daemon\.log and \S+/daemon\.stderr\.log$', again.out + '\n' + again.err) and told == 0 and 0 in empty and ok == 'ok'
        check(T + 'a start in the background on the full disk names the reason itself, or it says "detached", the status is "daemon not reachable", and the reason is in the log it names, or, with not a byte free, it says "daemon exited during startup" and the log has no reason',
              (again.rc != 0 and named) or bool(silent) or (again.rc == 0 and 'detached' in again.err + again.out and then.rc != 0 and 'daemon not reachable' in then.out + then.err and told > 0),
              f'the start names the reason itself: {named}, exited without a reason in the log: {bool(silent)}, bytes free before and after it: {empty}, {short(again, 400)}\nthe status before it: {short(after, 200)}\nthe status after it: {short(then, 200)}\n{told} times in the log: {reason}', 1900, had=bool(three))
        check(T + 'the store is intact after the full disk', ok == 'ok' and far(three) >= far(two), f'check {ok}, {three}', had=bool(three))

        # 5. the last part; the daemon is stopped at its end, so that the rows are compared before files are read again
        d = Daemon(b, 'the last part', slow=slow)
        end_ = rewritten(b, d)
        d.stop(kill=True)
        n, notes = same_rows(before, b.store)
        print(f'ROWS {T}{n}', flush=True)
        check(T + 'after a stop, a kill and a full disk, no stored symbol or link is lost or changed', end_ and n['compared'] > 1000 and not n['missing'] + n['added'] + n['changed'], f'{n}\n' + '\n'.join(notes[:24]), 3500, had=bool(one_ and two and three) and end_)

        # 6. an ordinary start
        d = start(b, 'after the rewrite', settle=False)
        t = time.time()
        while time.time() - t < 300 and (b.sh('gortex daemon status').rc or now()):
            time.sleep(1)
        if small:
            d.ready = d.settle('after the rewrite', limit=400, hold=5)
        left_ = now()
        r = b.sh('gortex daemon status')
        check(T + 'the start after that finishes the upgrade', version(b.store) == SCHEMA and left_ is None and not r.rc, f'version {version(b.store)}, {left_}, status exit code {r.rc}, {d.ready}')
        d.stop()
        if final:   # against two upgrades that nobody interrupted: what both have must be there, what none has must not
            x, u = edges(b.store), [edges(b.snap(name)) for name in final if (b.snaps / name).exists()]
            must, may = set.intersection(*map(set, u)) if u else set(), set.union(*map(set, u)) if u else set()
            less, more = sorted(must - x.keys()), sorted(x.keys() - may)
            check(T + 'all work done, the links are the same as after two upgrades without interruption', not less and not more,
                  f'{len(x)} links, {len(must)} are in both of the others, {len(may) - len(must)} only in one of them; missing here {len(less)} {less[:3]}, only here {len(more)} {more[:3]}', 1500, had=len(u) == len(final) and len(must) > 1000)
        if copy.exists():   # expired backups are removed before the store is opened, so the start that ended the upgrade kept it
            d = start(b, 'one more start', settle=False)
            t = time.time()
            while time.time() - t < 60 and copy.exists():
                time.sleep(.5)
            d.stop()
        check(T + 'a backup of 15 days is removed at a start after the upgrade is finished', not copy.exists(), b.files(), had=had > 0)
    finally:
        try:
            if d and not d.over:
                d.stop(kill=True)
            quit_all()
        finally:
            disk.close()
    return [n for n, g in CHECKS[mine:] if g is not True], len(CHECKS) - mine


def interrupted(b, trees):
    """the daemon is killed at twelve moments between its start and the end of the rewrite; each time the next start has to finish the upgrade without a loss"""
    b.use('old')
    b.install(NEW)
    d = Daemon(b, 'how long the rewrite takes')
    rewritten(b, d, 120)
    d.stop(kill=True)
    t = d.timeline()
    a, z = t.get('schema_started_at', 0), t.get('schema_done_at', 0)
    say(f'the rewrite of this store begins {a} s after the start and ends after {z} s')
    seen, bad, rows = Counter(), [], 0
    for at in [a * x for x in (.5, .75, .95)] + [a + (z - a) * (i + .5) / 9 for i in range(9)]:
        b.use('old')
        b.install(NEW)   # the folder that comes back has the old program
        d = Daemon(b, f'killed after {at:.2f} s')
        while d.at() < at:
            time.sleep(.002)
        d.stop(kill=True)
        v, r, ok = version(b.store), record(b.store), sound(b.store)
        seen[f'version {v}, ' + (f'in the phase "{r["phase"]}"' if r else 'rewrite not begun' if v == 50 else 'rewrite finished')] += 1
        if ok != 'ok' or v not in (50, SCHEMA):
            bad.append(f'killed after {at:.2f} s: version {v}, check {ok}')
        d = Daemon(b, 'the next start', slow=.3)
        end_ = rewritten(b, d, 120) or (record(b.store) is None and version(b.store) == SCHEMA)
        d.stop(kill=True)
        n, notes = same_rows(b.snap('old'), b.store)
        rows += n['compared']
        if not end_ or n['missing'] or n['added'] or n['changed']:
            bad.append(f'killed after {at:.2f} s ({r}): finished by the next start: {end_}, {n} ' + ' | '.join(notes[-4:])[:500])
    middle = sum(k for s, k in seen.items() if 'phase' in s)
    check('killed at twelve moments: the store stays intact, and the next start finishes the upgrade without losing a symbol or link', not bad, json.dumps(seen) + f', {rows} rows compared\n' + '\n'.join(bad), 2500, had=middle >= 5 and rows > 12000)


def terminal(b, trees):
    """what does `gortex daemon start --detach` show in a terminal while the store is upgraded?"""
    b.use('old')
    b.install(NEW)
    r = b.sh("script -qec 'gortex daemon start --detach' /dev/null", timeout=300, TERM='xterm-256color')
    said = re.sub(r'\x1b\[[0-9;?]*[A-Za-z]|\r', ' ', r.out + r.err)
    over = record(b.store) is None and version(b.store) == SCHEMA
    b.sh('gortex daemon stop', timeout=300)
    print(f'TERMINAL the start came back after {r.s} s, upgrade finished by then: {over}; progress shown: {"migrating schema" in said}\n      ' + re.sub(r'\s+', ' ', said)[:700], flush=True)
    guide_says = SHOWS_IN_TERMINAL
    check('gortex daemon start --detach in a terminal ' + ('shows how far the upgrade is' if guide_says else 'comes back before the upgrade is finished'), ('migrating schema' in said) == guide_says and (guide_says or not over), f'{r.s} s, exit code {r.rc}', had=r.rc == 0)


SHOWS_IN_TERMINAL = False   # what the guide says


def package_upgrade(b, trees):
    """a package manager replaces the program while v0.64.14 runs, and then the next agent session starts"""
    find_logger = {'name': 'search', 'arguments': {'operation': 'symbols', 'query': 'Logger', 'options': {'limit': 5}}}
    b.use('old')
    b.install(OLD)
    d = start(b, 'v0.64.14, before the program is replaced')
    b.install(NEW)
    was, new, t0 = d.pid, [], time.time()

    def slow_down():   # so that some calls fall into the rewrite of this small store
        while time.time() - t0 < 120 and not new:
            p = d.find()
            if p and p != was:
                new.append(Slow(p, .1))
            time.sleep(.005)
    threading.Thread(target=slow_down, daemon=True).start()
    m = Mcp(b, 'claude-code', b.path('zap'))
    hello, said, right = round(time.time() - t0, 2), {}, None
    while time.time() - t0 < 300 and right is None:
        t = time.time()
        x = m.ask('tools/call', find_logger, 120)
        text = json.dumps(x.get('error') or x.get('result') or x, ensure_ascii=False)
        if 'error' not in x and not (x.get('result') or {}).get('isError') and '::Logger' in text:
            right = round(time.time() - t0, 1)
            break
        k = said.setdefault(re.sub(r'\d+', 'N', text)[:260], [round(t - t0, 1), 0, 0, 0, text])
        k[1], k[2], k[3] = round(time.time() - t0, 1), k[2] + 1, max(k[3], round(time.time() - t, 2))
        time.sleep(.2)
    for a, z, n, longest, text in said.values():
        print(f'AGENT after a package upgrade, {a} to {z} s: {n} calls, the slowest answer took {longest} s: {text[:900]}', flush=True)
    s = b.sh('gortex daemon status')
    print(f'AGENT after a package upgrade: initialize is answered after {hello} s, the first right answer in the same session comes after {right} s; {short(s, 200)}', flush=True)
    check('after a package upgrade, the next agent session replaces the running daemon and starts the upgrade of the store', right is not None and version(b.store) == SCHEMA and '0.64.15' in s.out, f'right answer after {right} s, version {version(b.store)}, daemon before {was}, now {d.find()}')
    check('the calls of this session do not wait, they are refused with the advice to try again', all(k[3] < 5 and re.search(r'retryable[^a-z]{1,5}true|repo_loading', k[4]) for k in said.values()), [(k[2], k[3], k[4][:160]) for k in said.values()], 1500, had=any('migrating' in k[4] for k in said.values()))
    m.close()
    for brake in new:
        brake.end()
    d.quit = True
    d.th.join(5)
    b.sh('gortex daemon stop', timeout=300)
    quit_all()
    # the same, but the user has stopped the daemon before
    b.use('old')
    b.install(OLD)
    d = start(b, 'v0.64.14, stopped before the program is replaced', settle=False)
    d.stop()
    b.install(NEW)
    m = Mcp(b, 'claude-code', b.path('zap'))
    time.sleep(5)
    x = m.ask('tools/call', find_logger, 60)
    m.close()
    s = b.sh('gortex daemon status')
    check('a daemon that was stopped with gortex daemon stop is not started by an agent, and the store stays as it is', s.rc != 0 and version(b.store) == 50 and d.find() is None, json.dumps(x, ensure_ascii=False)[:900] + f'\n{short(s, 300)}, version {version(b.store)}', 1400, had='error' in x)
    quit_all()


# ---- the parts, in the order of the guide ----------------------------------------------------------------------------

def setup(b, trees):
    d = fill(b, OLD, ['zap', 'template'], trees)
    for tool, a in (('save_note', {'body': 'UPCHECK-NOTE about options.go', 'tags': 'upgrade-check', 'pinned': True}), ('store_memory', {'body': 'UPCHECK-MEMORY about options.go', 'title': 'upgrade check', 'kind': 'decision', 'importance': 3, 'tags': 'upgrade-check'})):
        r = b.call(tool, a, b.path('zap'))
        say(tool, short(r, 160))
        if r.rc:
            red(f'{tool} is refused: {short(r, 160)}')
    callers_of_errors_new(b, 'zap-a', 'v0.64.14')
    say('v0.64.14, files larger than 3 MiB:', json.dumps(big(b)))
    d.settle('setup', limit=200, hold=5)
    end(d)
    b.keep('old')


def disk_space(b, trees):
    b.use('old')
    b.install(NEW)
    s = b.store.parent
    copy = sum(f.stat().st_size for f in s.iterdir() if f.name in ('store.sqlite', 'store.sqlite-wal'))
    need, data = space_needed(b.store), data_in(b.store)
    say(f'store with its log {mib(copy)} MiB, {mib(data)} MiB of data; by our own estimate the upgrade needs {mib(need)} MiB = 64 MiB + {100 * (need - (64 << 20)) / data:.0f}% of the data')
    img, aside = b.d / 'disk.img', b.d / 'aside'
    s.rename(aside)
    s.mkdir()
    for c in (['truncate', '-s', str(2 * copy + need + (400 << 20)), str(img)], ['mkfs.ext4', '-q', '-F', '-m', '0', '-O', '^has_journal', str(img)], ['sudo', 'mount', '-o', 'loop', str(img), str(s)], ['sudo', 'chown', str(os.getuid()), str(s)],
              ['cp', '-a', f'{aside}/.', str(s)]):
        subprocess.run(c, check=True)
    shutil.rmtree(aside)
    filler = s / 'filler'

    def leave(n):
        filler.unlink(missing_ok=True)
        subprocess.run(['fallocate', '-l', str(max(4096, free(s) - int(n))), str(filler)], check=True)
        return mib(free(s))
    d = None
    try:
        before = sums(b)
        say('free now', leave(need * .8), 'MiB')
        r = cmd(b, 'gortex daemon start', lambda r: r.rc and 'not enough free disk space to upgrade the sqlite store schema' in r.out + r.err and 'the store was not modified' in r.out + r.err, timeout=60)
        plain = re.sub(r'\s+', ' ', r.out + r.err)
        check('too little space: the text is the one in the guide', bool(re.search(r'not enough free disk space to upgrade the sqlite store schema: upgrading \S+ from v50 to v54 needs \d+ bytes \([\d.]+ MiB\) free, \d+ bytes \([\d.]+ MiB\) available; '
              r'the store was not modified — free disk space on that volume or move the store to a larger one, then start again', plain)), plain, 900)
        asks = re.search(r'needs (\d+) bytes', plain)
        need = int(asks[1]) if asks else need
        check('it asks for about 60% of the data plus 64 MiB, or for less', .3 * data < need - (64 << 20) < .63 * data, f'{mib(need)} MiB for {mib(data)} MiB of data: 64 MiB + {100 * (need - (64 << 20)) / data:.0f}%', had=bool(asks))
        refused_in_background(b, 'not enough free disk space to upgrade the sqlite store schema')
        check('too little space: the store is unchanged and still version 50', sums(b) == before and version(b.store) == 50, f'{before} {sums(b)} version {version(b.store)}')
        say('free now', leave(need + copy / 2), 'MiB, room for the upgrade but not for a copy')
        had_free, looks = free(s), 0
        least = had_free
        d = Daemon(b, 'no room for a copy', '--http-addr 127.0.0.1:7411')
        began = time.time()
        end_wait = time.time() + 120
        while time.time() < end_wait and d.alive() and not over(b):
            least, looks = min(least, free(s)), looks + 1
            time.sleep(.005)
        filler.unlink(missing_ok=True)
        check('the upgrade does not need more room than it asked for', had_free - least <= need, f'{mib(had_free - least)} MiB at most in {looks} looks at the free space, asked for {mib(need)} MiB', had=looks >= 20)
        hit = d.log('upgrading the store schema without a backup', 2)
        check('no room for a copy: the upgrade runs, the log says "upgrading the store schema without a backup" and why', bool(hit) and not list(s.glob('*.backup*')), f'schema {version(b.store)}, files {b.files()}, reason {hit[0][2].get("reason") if hit else None}')
        web = lambda p: b.sh(f'curl -s -m 5 -w " HTTP %{{http_code}}" http://127.0.0.1:7411{p}')
        say(f'/healthz {time.time() - began:.0f} s after the start:', short(web('/healthz'), 400))
        d.settle('no room for a copy', limit=300, hold=5)
        while time.time() - began < 45:
            time.sleep(1)
        r = web('/healthz')
        check('/healthz answers 503 when the disk stays nearly full for 30 seconds', 'HTTP 503' in r.out, f'free {mib(free(s))} MiB\n' + short(r, 600))
        r = web('/v1/health')
        check('/v1/health answers 200 with status degraded and reasons', 'HTTP 200' in r.out and 'degraded' in r.out and '"reasons"' in r.out, short(r, 700))
        r = b.sh('gortex daemon status')
        check('gortex daemon status has a health: line', bool(re.search(r'^\s*health:', r.out, re.M)), '\n'.join(l for l in r.out.splitlines() if 'health' in l.lower()) or r.out[:600])
        big_repo = b.path('fastapi')
        subprocess.run(['cp', '-a', str(SRC / 'fastapi'), str(big_repo)], check=True)
        r = cmd(b, f'gortex track {big_repo}', lambda r: r.rc and NO_SPACE in r.out + r.err and 'remains tracked in config' in r.out + r.err, timeout=400)
        m = b.sh('gortex repos')
        check('the refused repository is listed as not indexed', any('fastapi' in l and 'not indexed' in l for l in m.out.splitlines()), m.out, 700)
    finally:
        if d:
            d.stop()
        if subprocess.run(['sudo', 'umount', str(s)]).returncode:
            subprocess.run(['sudo', 'umount', '-l', str(s)])
        img.unlink(missing_ok=True)
        shutil.rmtree(b.path('fastapi'), ignore_errors=True)


def the_backup(b, trees):
    b.use('old')
    b.install(NEW)
    had = b.files()
    d = Daemon(b, 'first start', trees=trees)
    seen, t = {}, time.time()
    while time.time() - t < 45:   # what a user sees in the status while the start works
        r = b.sh('gortex daemon status')
        for l in r.out.splitlines():
            k = re.sub(r'\d+', 'N', l.strip())
            if re.search(r'warm|check|enrich|load|pending|rebuil|ready|progress|%|health|start|upgrad|version', l, re.I) and k not in seen:
                seen[k] = (round(time.time() - d.t0, 1), l.strip()[:200])
        time.sleep(.4)
    d.settle('first start', limit=400, hold=5)
    lines_ = [l for _, l in seen.values()]
    check('gortex daemon status shows the progress of the start and of the Go check', any('warming up' in l for l in lines_) and any(re.search(r'enriching \d+/\d+|enrichment in progress', l) for l in lines_),
          '\n'.join(f'{a:6} s  {l}' for a, l in sorted(seen.values())[:45]), 5000)
    say('timeline:', json.dumps(d.timeline()))
    got = callers_of_errors_new(b, 'zap-a', 'new version')
    by_id = {k: v for k, v in got.items() if k[0] != 'errors.New'}   # asked with the short name, every version says that no symbol has this ID
    check('get_callers with the ID of a function of another module lists its callers from a linked worktree', all(isinstance(v, int) and v > 0 for (_, w), v in by_id.items() if w == 'zap-a'), got, 900, had=len(by_id) >= 2)
    check('get_callers with that ID lists as many callers from a linked worktree as from the main checkout', all(v == got[i, 'zap'] for (i, w), v in got.items() if w == 'zap-a'), got, had=any(isinstance(v, int) and v > 0 for v in got.values()))
    r = b.sh('gortex daemon status')
    i = r.out.find('stored full copies')
    check('gortex daemon status lists every stored full copy, its size and why it is kept', i >= 0 and 'full copies=' in r.out[i:] and bool(re.search(r'generation [1-9]\d*: \S', r.out[i:])), r.out[i:i + 1500] if i >= 0 else r.out, 1700)
    copy = b.store.parent / 'store.sqlite.v50.backup'
    check('the backup is next to the store', copy.exists() and version(copy) == 50, f'before {had}, now {b.files()}')
    check('the log says "backed up the store before its schema upgrade"', bool(d.log('backed up the store before its schema upgrade', 1)))
    d.stop()
    b.keep('up')

    one_sum, when = sha(copy), copy.stat().st_mtime
    for f in ('store.sqlite', 'store.sqlite-wal', 'store.sqlite-shm'):
        (b.store.parent / f).unlink(missing_ok=True)
    shutil.copy(copy, b.store)
    d = start(b, 'a second upgrade')
    hit = d.log('kept the existing pre-upgrade store backup', 1)
    check('an existing v50 backup is kept and not replaced', bool(hit) and sha(copy) == one_sum and copy.stat().st_mtime == when, f'schema {version(b.store)}, {b.files()}')
    d.stop()
    b.keep('up again')
    x = compare('up/up again', b.snap('up'), b.snap('up again'), a='first', b='second', examples=2, limit=12)
    say('two upgrades of the same store without an interruption: links only in one of them', x['more'], x['less'], 'symbols', x['symbols_more'], x['symbols_less'])
    for days, stays in ((13, True), (15, False)):
        os.utime(copy, (time.time() - days * 86400,) * 2)
        d = start(b, f'backup of {days} days')
        time.sleep(5)
        check(f'a daemon start {"keeps a backup of 13 days" if stays else "removes a backup of 15 days"}', copy.exists() == stays, b.files())
        d.stop()
    b.use('up')
    d = start(b, 'clean up')
    cmd(b, 'gortex store cleanup-backup', lambda r: r.rc == 0 and not copy.exists())
    cmd(b, 'gortex store cleanup-backup', lambda r: r.rc == 0)
    d.stop()
    b.use('up')
    cmd(b, f'gortex store cleanup-backup --backend-path {b.store}', lambda r: r.rc == 0 and not copy.exists())


def going_back(b, trees):
    old = (go_links(b.snap('old')), len(edges(b.snap('old'))))
    b.use('up')
    b.install(OLD)
    before = sums(b)
    r = cmd(b, 'gortex daemon start', lambda r: r.rc and f'v{SCHEMA}' in r.out + r.err and 'v50' in r.out + r.err, timeout=60)
    refused_in_background(b, f'stored v{SCHEMA}, supported v50', or_log=True)   # v0.64.14 names only the log file
    say('log:', (b.cache / 'daemon.log').read_text(errors='replace')[-700:] if (b.cache / 'daemon.log').exists() else 'none')
    check(f'v0.64.14 names both versions as "stored v{SCHEMA}, supported v50"', f'stored v{SCHEMA}, supported v50' in r.out + r.err + logs(b), '')
    check('v0.64.14 leaves the upgraded store unchanged', sums(b) == before, f'{before} {sums(b)}')
    b.install(NEW)
    d = start(b, 'before going back')
    block = ('gortex daemon stop\ncd ~/.gortex/store            # or the directory of your --backend-path\nrm -f store.sqlite store.sqlite-wal store.sqlite-shm\nmv store.sqlite.v50.backup store.sqlite')
    cmd(b, block, lambda r: r.rc == 0 and version(b.store) == 50)
    d.stop()
    b.install(OLD)
    back, text, p = foreground(b, 'gortex daemon start', 25)
    check('gortex daemon start without --detach keeps the terminal', not back, f'came back: {back}\n{text[:300]}')
    b.sh('gortex daemon stop', timeout=120)
    try:
        p.wait(30)
    except subprocess.TimeoutExpired:
        p.kill()
    back, text, p = foreground(b, 'gortex daemon start --detach', 60)
    check('gortex daemon start --detach gives the terminal back', back, text[:300])
    t = time.time()
    while time.time() - t < 60 and b.sh('gortex daemon status').rc:   # for a moment after the start, v0.64.14 refuses the status
        time.sleep(.5)
    say(f'v0.64.14 answers the status {time.time() - t:.0f} s after its start')
    cmd(b, 'gortex daemon status', lambda r: r.rc == 0 and '0.64.14' in r.out, width=500)
    b.sh('gortex daemon stop', timeout=120)
    d = start(b, 'v0.64.14 again', trees=trees)
    say('v0.64.14 again:', json.dumps(d.ready))
    d.stop()
    now, was_, is_ = (go_links(b.store), len(edges(b.store))), edges(b.snap('old')), edges(b.store)
    lost_, more_ = [Counter(k[2] for k in x.keys() - y.keys()) for x, y in ((was_, is_), (is_, was_))]
    check('after going back, v0.64.14 has all links of before', now[0] == old[0] and not lost_, f'links from the compiler check and all links: before {old}, now {now}; lost by kind {dict(lost_)}, added by kind {dict(more_)}', had=old[1] > 1000)
    b.use('up')
    b.install(OLD)
    cmd(b, FRESH, lambda r: r.rc == 0)
    d = start(b, 'v0.64.14, new index')
    say('v0.64.14, new index:', json.dumps(d.ready))
    d.stop()
    check('without a backup, v0.64.14 builds a new index', version(b.store) == 50 and go_links(b.store) > .9 * old[0], f'links from the compiler check {go_links(b.store)}, before {old[0]}')


def uncommitted(b, trees):
    """does a change in the main checkout make the first start more expensive?"""
    z = b.path('zap')
    for name, dirty in (('clean main checkout', False), ('changed main checkout', True)):
        b.use('old')
        b.install(NEW)
        if dirty:
            with open(z / 'field.go', 'a') as f:
                f.write('\n// not committed\n')
            (z / 'extra.go').write_text('package zap\n')
        d = start(b, name, trees=trees)
        say(name, json.dumps(d.ready), json.dumps({k: v for k, v in d.timeline().items() if k in ('queryable_at', 'start_work_done_at')}))
        plans = [(j.get('route'), j.get('reason')) for _, m, j in d.events() if m == 'claimed dedicated base source plan']
        copied = [r == 'copy_generation_zero' for r, _ in plans]
        check(f'{name}: the shared base of the worktrees is {"read again from all files" if dirty else "copied from the index"}', not any(copied) if dirty else all(copied), str(plans), had=bool(plans))
        d.stop()
    b.git(z, 'checkout', '-q', '-f', 'HEAD')
    (z / 'extra.go').unlink()


def default_branch(b, trees):
    b.use('up')
    for name, tree_too, cloned in (('pair', True, True), ('solo', False, True), ('unknown', True, False)):
        r = b.path(name)
        r.mkdir()
        b.git(r, 'init', '-q', '-b', 'main')
        (r / 'go.mod').write_text(f'module example.com/{name}\n\ngo 1.22\n')
        (r / 'a.go').write_text(f'package {name}\n\nfunc Hello() string {{ return "a" }}\n')
        b.git(r, 'add', '-A')
        b.git(r, 'commit', '-qm', 'first')
        if cloned:   # what `git clone` leaves behind
            b.git(r, 'update-ref', 'refs/remotes/origin/main', 'main')
            b.git(r, 'symbolic-ref', 'refs/remotes/origin/HEAD', 'refs/remotes/origin/main')
        b.git(r, 'checkout', '-q', '-b', 'topic')
        if tree_too:
            b.git(r, 'worktree', 'add', '-q', str(b.path(name + '-main')), 'main')
    d = start(b, 'default branch', trees=trees)
    solo, pair, unknown = [cmd(b, f'gortex track {b.path(n)}', lambda r: r.rc == 0) for n in ('solo', 'pair', 'unknown')]
    said = lambda r: 'default branch' in r.out + r.err
    check('gortex track: no warning for a repository with a single checkout', not said(solo), short(solo, 300), had=solo.rc == 0)
    check('gortex track warns that the primary checkout is not on the default branch', 'not the default branch' in pair.out + pair.err, short(pair, 500), had=pair.rc == 0)
    check('no warning if the repository has no origin/HEAD', not said(unknown), short(unknown, 300), had=unknown.rc == 0)
    z = b.path('zap')
    head = z / '.git/refs/remotes/origin/HEAD'
    b.git(z, 'remote', 'set-head', 'origin', '--delete')
    cmd(b, 'git remote set-head origin --auto', lambda r: r.rc == 0 and head.read_text().strip() == 'ref: refs/remotes/origin/master', cwd=z)
    b.call('search_symbols', {'query': 'Hello'}, b.path('pair-main'))
    time.sleep(8)
    def family(name, cwd=None):
        r = b.sh('gortex repos families', cwd=cwd)
        return next((x for x in re.split(r'(?m)^(?=family )', r.out) if f'/{name}/.git' in x), '')
    warning = lambda text: ' '.join(l.strip() for l in text.splitlines() if 'warning' in l)
    pair, solo = family('pair'), family('solo')
    check('gortex repos families warns and names the commands', 'gortex repos set-primary' in warning(pair), pair, 1500, had=bool(pair))
    check('gortex repos families: no warning for a single checkout', not warning(solo), solo, 700, had=bool(solo))
    lines_ = re.findall(r'`(gortex [^`]+)`', warning(pair))
    check('the last command of the warning is gortex repos set-primary', bool(lines_) and lines_[-1].startswith('gortex repos set-primary '), lines_, had=bool(warning(pair)))
    for line in lines_[:-1]:
        cmd(b, line, lambda r: r.rc == 0, timeout=400)
    line = lines_[-1] if lines_ else f'gortex repos set-primary {b.path("pair-main")}'
    cmd(b, line, lambda r: r.rc == 0 and 'preview' in r.out)
    cmd(b, line + ' --confirm', lambda r: r.rc == 0 and 'primary set' in r.out, timeout=300)
    now = family('pair', b.path('pair-main'))
    check('gortex repos families in the folder of the new primary checkout: the warning is gone', not warning(now), now, 1500, had=bool(now))
    primary, main_ = re.search(r'primary: (\S+)\s+(graph-\w+)', now), re.search(r'checkout [^\n]*/pair-main\n[^\n]*?graph=(graph-\w+)', now)
    check('the checkout on the default branch is the primary now', bool(primary and main_) and primary[2] == main_[1], f'{primary and primary[0]} | {main_ and main_[0]}', had=bool(now))
    d.stop()


def fresh_index(b, trees):
    b.use('old')
    b.install(OLD)
    d = start(b, 'before the fresh index', settle=False)
    block = 'gortex daemon stop\ncd ~/.gortex/store            # or the directory of your --backend-path\nrm -f store.sqlite store.sqlite-wal store.sqlite-shm'
    cmd(b, block, lambda r: r.rc == 0 and not b.store.exists())
    d.stop()
    b.install(NEW)
    d = start(b, 'fresh index', trees=trees)
    say('fresh index:', json.dumps(d.ready))
    r = b.sh('gortex repos')
    check('tracked repositories stay', 'zap' in r.out and 'template' in r.out, r.out, 500)
    for tool, word in (('query_notes', 'UPCHECK-NOTE'), ('query_memories', 'UPCHECK-MEMORY')):
        r = b.call(tool, {'tag': 'upgrade-check', 'limit': 20, **({'session_id': 'all'} if 'notes' in tool else {})}, b.path('zap'))
        check(f'{tool[6:]} stay', word in r.out, short(r, 260))
    z = b.path('zap')
    prof = b.d / 'tmp/cover.out'
    b.sh(f'go test -coverprofile={prof} ./buffer ./internal/... > /dev/null 2>&1', cwd=z, timeout=300)
    cmd(b, f'gortex enrich all {z}', lambda r: r.rc == 0, timeout=300)
    if prof.exists():
        cmd(b, f'gortex enrich all {z} --coverage {prof}', lambda r: r.rc == 0, timeout=300)
    d.stop()
    b.keep('fresh')


def settings(b, trees):
    b.use('fresh')
    conf = b.home / '.gortex/config.yaml'
    text = conf.read_text()
    say('settings file has the keys', re.findall(r'^(\w+):', text, re.M))
    conf.write_text(text + '\nllm:\n  provider: uberllm\n')
    d = start(b, 'uberllm without a provider', UBERLLM_API_KEY='dummy')
    hit = d.log('uberllm|martllm', 4, 700)
    check('llm.provider: uberllm gives an error that names martllm and the guide', any('martllm' in json.dumps(j) and 'upgrade' in json.dumps(j) for _, _, j in hit), '')
    r = b.call('ask', {'question': 'what is a sugared logger?'}, b.path('zap'), timeout=60)
    say('ask:', short(r, 400))
    d.stop()
    cmd(b, 'gortex provider add uberllm --preset martllm --api-key-env UBERLLM_API_KEY', lambda r: r.rc == 0)
    cmd(b, 'gortex provider show uberllm', lambda r: r.rc == 0 and 'UBERLLM_API_KEY' in r.out)
    d = start(b, 'uberllm with a provider', UBERLLM_API_KEY='dummy')
    hit = d.log('uberllm|martllm|llm', 6, 500)
    check('after that, llm.provider: uberllm works', not any(j.get('level') in ('warn', 'error') and 'uberllm' in json.dumps(j) for _, _, j in hit), [m for _, m, _ in hit][:4], had=not d.r.rc)
    d.stop()
    conf.write_text(text)
    d = start(b, 'no download')
    r = b.call('search_symbols', {'query': 'how are fields encoded as json', 'assist': 'off'}, b.path('zap'))
    time.sleep(20)
    check('the ranking model is not downloaded by default', not [f for f in big(b) if not f.startswith('.gortex/store') and 'log' not in f], json.dumps(big(b)), had=not r.rc)
    d.stop()
    model = lambda: [f for f in big(b) if not f.startswith('.gortex/store') and 'log' not in f]
    own = b.home / '.gortex/.gortex.yaml'
    was = own.read_text() if own.exists() else ''
    say('~/.gortex/.gortex.yaml before:', was[:300] or 'not there')
    for file, name, more in ((conf, '~/.gortex/config.yaml', False), (own, '~/.gortex/.gortex.yaml', True)):
        file.write_text((text if file == conf else was) + '\nsearch:\n  rerank_embedder: true\n')
        d = start(b, 'download allowed in ' + name)
        r = b.call('search_symbols', {'query': 'how are fields encoded as json', 'assist': 'off'}, b.path('zap'))
        t = time.time()
        while time.time() - t < (90 if more else 25) and not model():
            time.sleep(1)
        d.log('embed|rerank|potion|download', 6)
        check(f'search.rerank_embedder: true in {name} ' + ('downloads the model' if more else 'does not download the model'), bool(model()) == more, json.dumps(big(b)), had=not r.rc)
        d.stop()
        conf.write_text(text)
    own.write_text(was) if was else own.unlink(missing_ok=True)


def tools(b, trees):
    b.use('fresh')
    z = b.path('zap')
    d = start(b, 'tools', trees=trees)
    json_like = lambda t: t.lstrip().startswith('{')
    m = Mcp(b, 'claude-code', z, away=True)
    bad, t = m.tool('read', {'operation': 'file', 'target': {'file': 'zapcore/json_encoder.go'}})
    check('a session stays in the project it was started for, also if the program that starts it runs in another folder', not bad and 'package zapcore' in t, t[:300])
    m.close()
    m = Mcp(b, 'claude-code', z).prove('package zapcore', 'read', {'operation': 'file', 'target': {'file': 'zapcore/json_encoder.go'}})
    for title, name, a in (('read with operation:"file"', 'read', {'operation': 'file', 'target': {'file': 'zapcore/json_encoder.go'}}), ('search with operation:"text"', 'search', {'operation': 'text', 'query': 'func '})):
        bad, t = m.tool(name, a)
        check(f'a coding agent gets plain text from {title}', not bad and not json_like(t), f'{len(t.encode())} bytes: {t[:260]}')
        bad, t = m.tool(name, {**a, 'output': {'format': 'json'}})
        check(f'output: {{format: "json"}} gives JSON, {title}', not bad and json_like(t), f'{len(t.encode())} bytes: {t[:160]}')
    a = {'operation': 'text', 'query': 'e'}
    bad, t = m.tool('search', {**a, 'options': {'limit': 5000}})
    bad2, t2 = m.tool('search', {**a, 'options': {'limit': 5000}, 'output': {'max_bytes': 0}})
    check('long text replies are cut at 40,000 bytes; output: {max_bytes: 0} takes the limit away', len(t.encode()) <= 41000 and len(t2.encode()) > len(t.encode()), f'{len(t.encode())} and {len(t2.encode())} bytes; end of the first: {t[-200:]}\nend of the second: {t2[-120:]}')
    m.send({'jsonrpc': '2.0', 'id': None, 'method': 'ping'})
    x = m.wait(lambda q: 'error' in q and q.get('id') is None, 15)
    check('a request with "id": null gets the error -32600', (x.get('error') or {}).get('code') == -32600, json.dumps(x)[:300])
    m.close()

    m = Mcp(b, 'upgrade-test', z).prove('package zapcore', 'read', {'operation': 'file', 'target': {'file': 'zapcore/json_encoder.go'}})
    bad, t = m.tool('read', {'operation': 'file', 'target': {'file': 'zapcore/json_encoder.go'}})
    check('an unknown client still gets JSON', not bad and json_like(t), t[:160])
    bad, t = m.tool('read', {'operation': 'file', 'target': {'file': 'zapcore/json_encoder.go'}, 'output': {'format': 'text'}})
    check('output: {format: "text"} gives text in any client', not bad and not json_like(t), t[:160])

    def look(title, name, a, good, n=420):
        bad, t = m.tool(name, a)
        t = re.sub(r'\s+', ' ', t)
        check(title, bool(good(bad, t)), t[:n], had=not re.search('repo_not_tracked|repo_loading|no answer in time|tool not found', t[:500]))
    fid = 'zap/zapcore/encoder.go::ISO8601TimeEncoder'
    look('find_usages counts hidden weak matches', 'find_usages', {'id': 'zap/logger.go::Logger.Check'}, lambda bad, t: not bad and ('suppressed' in t or 'name_only' in t))
    look('change with base_ref alone compares with that commit', 'change', {'operation': 'detect', 'options': {'base_ref': 'HEAD~1'}}, lambda bad, t: not bad)
    look('save_scope refuses a name that has a meaning of its own', 'save_scope', {'name': 'staged', 'paths': ['zapcore']}, lambda bad, t: bad or 'invalid' in t or 'reserved' in t)
    look('min_tier:"text_matched" is accepted', 'find_usages', {'id': fid, 'min_tier': 'text_matched'}, lambda bad, t: not bad)
    look('min_tier:"ast_resolved" is accepted', 'get_callers', {'id': fid, 'min_tier': 'ast_resolved'}, lambda bad, t: not bad)
    look('an unknown symbol is reported as symbol_not_found', 'find_usages', {'id': 'zap/logger.go::NoSuchThing'}, lambda bad, t: 'symbol_not_found' in t)
    look('a unique bare name is found', 'find_usages', {'id': 'ISO8601TimeEncoder'}, lambda bad, t: not bad and 'symbol_not_found' not in t and 'zap/' in t)
    look('several candidates are listed', 'get_dependents', {'id': 'Write'}, lambda bad, t: 'candidates' in t)
    look('explain_change_impact lists unknown ids', 'explain_change_impact', {'ids': 'zap/logger.go::NoSuchThing'}, lambda bad, t: 'unresolved_ids' in t)
    look('search refuses a field it does not know', 'search', {'operation': 'text', 'query': 'Sugar', 'file_pattern': '*.go'}, lambda bad, t: 'invalid_argument' in t and 'file_pattern' in t)
    (z / 'untracked_upcheck.go').write_text('package zap\n')
    look('change.detect says how complete it is and includes untracked files', 'change', {'operation': 'detect', 'source': {'scope': 'all'}}, lambda bad, t: all(w in t for w in ('complete', 'counts', 'timings_ms', 'untracked_upcheck')), 700)
    (z / 'untracked_upcheck.go').unlink()
    look('change.impact for a file that does not exist: absent, UNKNOWN, incomplete', 'change', {'operation': 'impact', 'target': {'file': 'not_there.go'}}, lambda bad, t: 'absent' in t and 'UNKNOWN' in t)
    look('batch edits that add parse errors are refused', 'edit', {'operation': 'batch', 'changes': [{'op': 'edit_file', 'path': 'level.go', 'old_string': 'package zap\n', 'new_string': 'package zap\n\nfunc broken( {\n'}]}, lambda bad, t: 'parse' in t and 'broken' not in (z / 'level.go').read_text())
    look('review diff_context compares with base_ref alone', 'review', {'operation': 'diff_context', 'options': {'base_ref': 'HEAD~1'}}, lambda bad, t: not bad)
    look('diff_context: base_ref together with the scope staged is an error', 'review', {'operation': 'diff_context', 'options': {'base_ref': 'HEAD~1'}, 'source': {'scope': 'staged'}}, lambda bad, t: bad or 'invalid' in t)
    look('workspace repos answers', 'workspace', {'operation': 'repos'}, lambda bad, t: not bad and 'zap' in t)
    w, t0 = Mcp(b, 'upgrade-test', b.path('zap-a')), time.time()
    say('a text search in a linked worktree without a folder:', re.sub(r'\s+', ' ', w.tool('search', {'operation': 'text', 'query': 'zzz-nothing-like-this'})[1])[:600])
    while True:   # a search can be refused while the worktree is being indexed
        bad, t = w.tool('search', {'operation': 'text', 'query': 'zzz-nothing-like-this', 'options': {'path': 'zapcore'}})
        if not bad and '"coverage"' in t or time.time() - t0 > 60:
            break
        time.sleep(2)
    check('a text search in one folder of a linked worktree says what it searched', not bad and '"coverage"' in t, f'after {time.time() - t0:.0f} s: ' + re.sub(r'\s+', ' ', t)[:600])
    w.close()
    look('verify_change does not guess', 'verify_change', {'changes': json.dumps([{'symbol_id': 'zap/logger.go::NoSuchThing', 'new_signature': 'func NoSuchThing()'}])}, lambda bad, t: bool(re.search(r'"clean":\s*false', t)) and 'NoSuchThing' in t)
    m.close()

    for what in ('dependents', 'deps', 'usages'):
        cmd(b, f'gortex query {what} zap/logger.go::NoSuchThing', lambda r: r.rc != 0 and 'does not track' not in r.err and 'NoSuchThing' in r.out + r.err, cwd=z, width=300)
        cmd(b, f'gortex query {what} zap/logger.go::Logger.Check', lambda r: r.rc == 0, cwd=z, width=300)
    conf = b.home / '.gortex/config.yaml'
    text = conf.read_text()
    more = re.sub(r'(?m)^repos:\n(\s*)- ', lambda m: f'repos:\n{m[1]}- path: {b.d}/missing\n{m[1]}  name: missing\n{m[1]}- ', text, count=1)   # with the indentation of the file
    if more == text:
        say('NOTE: no entry in the configuration, the next check says nothing')
    conf.write_text(more)
    cmd(b, 'gortex daemon reload', lambda r: r.rc == 0 and 'reload applied but needs attention' in r.err, timeout=120)
    conf.write_text(text)
    cmd(b, 'gortex daemon reload', lambda r: r.rc == 0, timeout=120)
    twin = b.path('zap-twin')
    subprocess.run(['cp', '-a', str(SRC / 'template'), str(twin)], check=True)
    cmd(b, f'gortex track {twin}', lambda r: r.rc == 0, timeout=300)
    cmd(b, f'gortex untrack {twin}', lambda r: r.rc == 0)
    cmd(b, f'gortex untrack {twin}', lambda r: r.rc == 0)
    shutil.rmtree(twin)
    cmd(b, f'gortex repos forget {b.path("template")}/backend', lambda r: r.rc != 0 and 'does not track' not in r.err, cwd=z)
    if cmd(b, f'gortex repos forget {b.path("template")}', lambda r: r.rc == 0).rc:   # asked in a folder that is not tracked
        cmd(b, f'gortex repos forget {b.path("template")}', lambda r: r.rc == 0, cwd=z)
    d.stop()


def agents(b, trees):
    b.use('fresh')
    z = b.path('zap')
    (b.home / '.claude').mkdir(exist_ok=True)
    start(b, 'agents')
    cmd(b, 'gortex install --yes', lambda r: r.rc == 0, width=900, timeout=240)
    cmd(b, 'gortex init --yes --no-skills', lambda r: r.rc == 0, cwd=z, width=900, timeout=300)
    s = {str(f).replace(str(b.d), '..'): len(re.findall('"Stop"', f.read_text(errors='replace'))) for f in [*b.home.glob('.claude/settings*.json'), *z.glob('.claude/settings*.json')]}
    say('settings files with a Stop hook:', s)
    r = cmd(b, 'gortex doctor', lambda r: r.rc in (0, 1) and 'runtime evidence' in r.out, cwd=z, width=4000, timeout=240)
    both = sum(1 for v in s.values() if v) > 1
    check('two Stop hooks: gortex doctor warns', bool(re.search(r'WARN[^\n]*Stop hook', r.out + r.err)), '\n'.join(l for l in (r.out + r.err).splitlines() if re.search('stop', l, re.I)), had=both)
    if both:
        for line, cwd in (('gortex init --yes --no-skills', z), ('gortex install --yes', z)):
            r = b.sh(line, cwd=cwd, timeout=300)
            check(f'two Stop hooks: {line.split(" --")[0]} warns', bool(re.search(r'stop hook|Stop', r.out + r.err)), '\n'.join(l for l in (r.out + r.err).splitlines() if 'Stop' in l or 'stop' in l))
    b.git(z, 'clean', '-fdq')
    b.git(z, 'checkout', '-q', '-f', 'HEAD')
    b.sh('gortex daemon stop')


def service(b, trees):
    """a systemd service that starts v0.64.14 from another place than the new version"""
    uid = os.getuid()
    subprocess.run(['sudo', 'loginctl', 'enable-linger', str(uid)], check=False)
    time.sleep(3)
    real = P(os.environ['HOME'])
    e = {'HOME': real, 'XDG_RUNTIME_DIR': f'/run/user/{uid}', 'DBUS_SESSION_BUS_ADDRESS': f'unix:path=/run/user/{uid}/bus'}
    a, z = W / 'place-a', W / 'place-b'
    for p, v in ((a, OLD), (z, NEW)):
        p.mkdir(exist_ok=True)
        shutil.copy2(BIN / v / 'gortex', p / 'gortex')
    at = lambda p, line, **k: b.sh(line, PATH=f'{p}:{GOBIN}:{SYSPATH}', **e, **k)
    r = at(a, 'systemctl --user is-system-running')
    say('systemd for the user:', short(r))
    if 'Failed to connect' in r.err:
        check('service commands', False, 'no systemd session on this machine', had=False)
        return
    (real / '.gortex/cache').mkdir(parents=True, exist_ok=True)
    r = at(a, 'gortex daemon install-service', timeout=120)
    check('service: v0.64.14 is installed as a service', r.rc == 0, text_of(r))
    for i in range(30):
        s = at(a, 'gortex daemon status')
        if '0.64.14' in s.out:
            break
        time.sleep(1)
    say(f'the service answered after {i} s:', short(s, 200))
    if s.rc:
        say(short(at(a, 'systemctl --user status com.zzet.gortex --no-pager; journalctl --user -u com.zzet.gortex -n 15 --no-pager'), 1800))
        say('started by hand:', short(at(a, 'systemctl --user start com.zzet.gortex; sleep 5; gortex daemon status'), 300))
    say(short(at(a, f'gortex track {b.path("template")}', timeout=200)))
    m = Mcp(b, 'claude-code', b.path('template'), **e, PATH=f'{z}:{GOBIN}:{SYSPATH}')
    time.sleep(5)
    err = m.close()
    status = at(z, 'gortex daemon status')
    check('service: the new client leaves the old service running and names both paths', '0.64.14' in status.out and str(a) in err and str(z) in err, f'[client stderr] {err[:900]}\n[status] {status.out[:300]}')
    unit = real / '.config/systemd/user/com.zzet.gortex.service'
    say('unit:', [l for l in unit.read_text().splitlines() if l.startswith('ExecStart')])
    r = at(z, 'systemctl --user restart com.zzet.gortex')
    time.sleep(4)
    s = at(z, 'gortex daemon status')
    check('service: a plain restart starts the old binary again', '0.64.14' in s.out, s.out[:200])
    unit.write_text(unit.read_text().replace(str(a / 'gortex'), str(z / 'gortex')))
    for line in ('systemctl --user restart com.zzet.gortex', 'gortex daemon restart'):
        r = at(z, line, timeout=120)
        time.sleep(4)
        s = at(z, 'gortex daemon status')
        check(f'service: the file is changed, but {line} without daemon-reload still starts the old binary', '0.64.14' in s.out, f'{short(r)}\n{s.out[:200]}')
    r = at(z, 'systemctl --user daemon-reload')
    r2 = at(z, 'systemctl --user restart com.zzet.gortex', timeout=120)
    time.sleep(8)
    s = at(z, 'gortex daemon status')
    check('service: systemctl --user daemon-reload, then systemctl --user restart com.zzet.gortex starts the new version', r.rc == 0 and r2.rc == 0 and '0.64.15' in s.out, f'{short(r)} | {short(r2)}\n{s.out[:300]}')
    say(short(at(z, 'gortex daemon uninstall-service', timeout=120)))
    # does install-service with the new binary replace a service that runs the old one?
    say('the old service again:', short(at(a, 'gortex daemon install-service', timeout=120)))
    time.sleep(5)
    s = at(a, 'gortex daemon status')
    r = at(z, 'gortex daemon install-service', timeout=120)
    time.sleep(8)
    s2 = at(z, 'gortex daemon status')
    check('service: on Linux, gortex daemon install-service with the new binary replaces the old service', r.rc == 0 and '0.64.15' in s2.out, f'before: {s.out[:120]}\n{short(r, 500)}\nafter: {s2.out[:200]}')
    say(short(at(z, 'gortex daemon uninstall-service', timeout=120)))
    for p, v in ((a, OLD), (z, NEW)):   # for our own list, not a line of the guide: the same without the folder for its log
        shutil.rmtree(real / '.gortex/cache', ignore_errors=True)
        r = at(p, 'gortex daemon install-service', timeout=120)
        time.sleep(10)
        s, u = at(p, 'gortex daemon status'), at(p, 'systemctl --user status com.zzet.gortex --no-pager')
        print(f'SERVICE {v} without ~/.gortex/cache: install-service exit code {r.rc}, status 10 s later exit code {s.rc}, systemd: ' + ' '.join(re.findall(r'status=\S+|Active: \S+ \S+', u.out))[:200] + f', the folder is there now: {(real / ".gortex/cache").exists()}', flush=True)
        at(p, 'gortex daemon uninstall-service', timeout=120)


def chain(b, trees):
    """the interrupted rewrite, on the small store of this case"""
    trouble(b, 'old', True, ('up', 'up again'))


def room_for_a_copy(b, trees):
    """just enough room for the upgrade and a copy: the backup is made, and the log says so"""
    b.use('old')
    b.install(NEW)
    s = b.store.parent
    copy = sum(f.stat().st_size for f in s.iterdir() if f.name in ('store.sqlite', 'store.sqlite-wal'))
    wants = space_needed(b.store) + copy
    o, d = OwnDisk(b, wants + (200 << 20)), None
    try:
        filler = s / 'filler'
        subprocess.run(['fallocate', '-l', str(max(4096, o.free() - wants - (48 << 20))), str(filler)], check=True)
        room = o.free()
        say('free now', mib(room), f'MiB, wanted for the upgrade and a copy {mib(wants)} MiB, of it the copy {mib(copy)}')
        d = Daemon(b, 'room for a copy')
        while d.alive() and d.at() < 180 and not over(b):
            time.sleep(.02)
        filler.unlink(missing_ok=True)
        made, hit = s / 'store.sqlite.v50.backup', d.log('backed up the store before its schema upgrade', 2)
        check('room for the upgrade and a copy: the backup is made, the log says "backed up the store before its schema upgrade"', bool(hit) and made.exists() and version(made) == 50 and not d.log('upgrading the store schema without a backup', 2),
              f'files {b.files()}', had=wants <= room < wants + (64 << 20))
    finally:
        if d:
            d.stop()
        o.close()


def index_again(b, trees):
    """the command that the guide gives for lost links, as it is written there and from a folder that has nothing to do with the project"""
    b.use('fresh')
    b.install(NEW)
    z = b.path('zap')
    p, head = z / 'zapcore', 'package zapcore\n\n'
    box, label = head + 'type upBox struct{ Weight int }\n', head + 'func upLabel(text string) string { return text }\n'
    first = {'up_box.go': box, 'up_label.go': label, 'up_ring.go': head + 'type upRing struct{}\n\nfunc (upRing) Weight() int { return 1 }\n',
             'up_use.go': head + 'func upTake(n int) int { return n }\n\nfunc upUse(b upBox) int { return b.Weight }\n\nfunc upPass(b upBox) int { return upTake(b.Weight) }\n',
             'up_call.go': head + 'func upCall(text string) string {\n\tgot := upLabel(text)\n\treturn got\n}\n'}

    def write_and_wait(files):
        for f, text in files.items():
            (p / f).write_text(text)
        time.sleep(12)
        d.settle(d.tag, limit=400)

    def uses_and_data(at, name):
        """the functions that are listed as uses of the field, and the data links in the calling file"""
        r = b.call('find_usages', {'id': f'zap/zapcore/{at}::upBox.Weight', 'limit': 100}, z)
        uses = [f for f in ('upUse', 'upPass') if f'up_use.go::{f}' in r.out]
        data = sorted((e[2], e[0].split('::')[-1], e[1].split('::')[-1]) for e in edges(b.store) if e[3] == 'zap/zapcore/up_call.go' and e[2] in ('arg_of', 'returns_to'))
        say(f'{name}: uses of the field listed {uses}{" " + short(r, 160) if r.rc else ""}, data links in the calling file {data}, links from the compiler check {go_links(b.store)}')
        return uses, data, go_links(b.store)
    d = start(b, 'index again', trees=trees)
    try:
        write_and_wait(first)
        good = uses_and_data('up_box.go', 'before the changes')
        write_and_wait({'up_box.go': head + 'type upRest struct{}\n', 'up_label.go': label.replace('upLabel', 'upOther')})
        write_and_wait({'up_moved.go': box, 'up_label.go': label})
        lost = uses_and_data('up_moved.go', 'after the type has moved, and a function was renamed and got its old name back')
        d.stop()
        d = start(b, 'index again, after a restart', trees=trees)
        restarted = uses_and_data('up_moved.go', 'after a restart')
        cmd(b, f'gortex call index_repository --index {z} \\\n  --arg path={z}', lambda r: r.rc == 0 and json.loads(r.out)['file_count'] > 100, cwd=b.home, timeout=900)
        d.settle(d.tag, limit=400)
        again = uses_and_data('up_moved.go', 'after the command')
        say(f'LOST before the command: uses {sorted(set(good[0]) - set(restarted[0]))}, data links {[x for x in good[1] if x not in restarted[1]]}; right after the changes: uses {sorted(set(good[0]) - set(lost[0]))}, data links {[x for x in good[1] if x not in lost[1]]}')
        check('after the command, the uses of the field are listed at the type in its new file', again[0] == good[0], f'{again[0]}, before the changes {good[0]}', had=len(good[0]) == 2)
        check('after the command, the data links of the calling file are as before the changes', again[1] == good[1], f'{again[1]}, before the changes {good[1]}', had=len(good[1]) >= 2)
        check('after the command, the links from the compiler check are there', again[2] >= .99 * restarted[2], f'{again[2]}, before the command {restarted[2]}', had=restarted[2] > 1000)
        cmd(b, f'gortex call index_repository --index {b.path("template")} --json \'{{"path":"{b.path("template")}"}}\'', lambda r: r.rc == 0 and json.loads(r.out)['file_count'] > 100, cwd=b.home, timeout=900)
    finally:
        d.stop()
        for f in (*first, 'up_moved.go'):
            (p / f).unlink(missing_ok=True)


def weak_matches(b, trees):
    """calls with an unknown receiver in Python: counted, and listed only on request"""
    b.use('fresh')
    b.install(NEW)
    k = b.path('click')
    subprocess.run(['cp', '-a', str(SRC / 'click'), str(k)], check=True)
    d = start(b, 'weak matches', trees=trees)
    try:
        cmd(b, f'gortex track {k}', lambda r: r.rc == 0, timeout=400)
        d.settle('weak matches', limit=400, hold=5)
        ids = [r[0] for r in one(b.store, "SELECT DISTINCT id FROM nodes WHERE id LIKE 'click/src/click/core.py::Group.command%' AND kind = 'method' ORDER BY 1")]
        say('methods in the store:', ids)
        number = lambda t: int((re.search(r'"name_only_candidates":\s*(\d+)', t) or [0, 0])[1])
        marked = lambda t: len(re.findall(r'"name_only":\s*true', t))
        for tool in ('find_usages', 'get_callers'):
            a = {'id': ids[0] if ids else 'none', 'limit': 2000}
            r, weak = b.call(tool, a, k), b.call(tool, {**a, 'min_tier': 'text_matched'}, k)
            check(f'{tool} counts calls with an unknown receiver in name_only_candidates and does not list them', r.rc == 0 and number(r.out) > 0 and not marked(r.out), f'{number(r.out)} counted, {marked(r.out)} listed\n' + short(r, 300), had=bool(ids))
            check(f'{tool} with min_tier:"text_matched" lists up to 200 of them, marked with name_only', weak.rc == 0 and 0 < marked(weak.out) <= 200 and number(weak.out) >= marked(weak.out), f'{number(weak.out)} counted, {marked(weak.out)} listed\n' + short(weak, 300), had=bool(ids))
            places = re.findall(r'[\w./-]+\.py', weak.out)
            say(f'{tool}: files in the longer answer', dict(Counter(places).most_common(5)))
    finally:
        d.stop()
        shutil.rmtree(k, ignore_errors=True)


def ask(b, name):
    """how many of the counted calls each form of the question lists; returns the numbers of the form with max_bytes 0"""
    k, best = b.path('click'), {}
    ids = [r[0] for r in one(b.store, "SELECT DISTINCT id FROM nodes WHERE id LIKE 'click/src/click/core.py::Group.command%' AND kind = 'method' ORDER BY 1")]
    into = Counter((e[2], (e[3] + '/').split('/')[1]) for e in edges(b.store) if e[1] in ids and e[2] in ('calls', 'references'))
    say(f'STORED {name}: methods {ids}, links to them {sorted(into.items())}')
    forms = (('as it is', {}), ('min_tier', {'min_tier': 'text_matched'}), ('min_tier, max_bytes 0', {'min_tier': 'text_matched', 'max_bytes': 0}),
             ('min_tier, limit 1000', {'min_tier': 'text_matched', 'limit': 1000}), ('min_tier, limit 1000, max_bytes 0', {'min_tier': 'text_matched', 'limit': 1000, 'max_bytes': 0}))
    for tool in ('find_usages', 'get_callers'):
        for form, more in forms:
            r = b.call(tool, {'id': ids[0], **more}, k)
            try:
                a = json.loads(r.out)
            except ValueError:
                say(f'ANSWER {name} | {tool} | {form}: not JSON', short(r, 200))
                continue
            rows = a.get('edges') or []
            weak = [e for e in rows if e.get('name_only')]
            best[tool, form] = a.get('name_only_candidates', 0), len(weak)
            say(f'ANSWER {name} | {tool} | {form}: {len(r.out)} bytes, counted {a.get("name_only_candidates", 0)}, rows {len(rows)}, of them name_only {len(weak)}, tiers {dict(Counter(e.get("tier") or e.get("origin") or "none" for e in rows))},',
                'cut:', {x: a[x] for x in a if x.startswith('_') and x != '_meta_stripped' or x in ('truncated', 'total_edges', 'heuristic_suppressed', 'text_matched_suppressed')})
        r = b.run(['gortex', 'call', tool, '--json', json.dumps({'id': ids[0], 'min_tier': 'text_matched'}), '--format', 'gcx', '--index', str(k), '--quiet'], timeout=120, cwd=k)
        say(f'COMPACT {name} | {tool} | min_tier: {len(r.out)} bytes, head:', ' / '.join(r.out.splitlines()[:4])[:500])
    return best


def case6():
    good = []
    b = Box('c6', ['click'])
    d = fill(b, OLD, ['click'])
    ask(b, 'v0.64.14')
    d.stop()
    b.install(NEW)
    d = start(b, 'after the upgrade', limit=600)
    good.append(('after the upgrade', ask(b, 'after the upgrade')))
    d.stop()
    c = Box('c6', ['click'])
    d = fill(c, NEW, ['click'])
    good.append(('new index', ask(c, 'new index')))
    d.stop()
    for name, best in good:
        for tool in ('find_usages', 'get_callers'):
            check(f'{name}, {tool}: calls with an unknown receiver are counted and not listed', best.get((tool, 'as it is'), (0, 1))[0] > 0 and not best[tool, 'as it is'][1], best.get((tool, 'as it is')))
            n = best.get((tool, 'min_tier, limit 1000, max_bytes 0'), (0, 0))
            check(f'{name}, {tool}: with min_tier, a high limit and max_bytes 0, every counted call is listed, at most 200', 0 < n[1] == min(n[0], 200), n)
    bad = [n for n, g in CHECKS if g is not True]
    return f"{'OK' if not bad and len(CHECKS) == 8 else 'FAIL'} | {len(CHECKS)} checks, not as written: {bad}"
END_OF_GUIDE

cat > $U/t/run.py <<'END_OF_RUN'
"""usage: run.py <case number> ...   prints RESULT for every case, also if it fails or the time is over"""
import signal, traceback
import cases, guide
from lib import *

ALL = {'1': cases.case1, '2': cases.case2, '3': cases.case3, '4': cases.case4, '5': cases.case5, '6': guide.case6, '7': cases.case7, '8': cases.case8, '9': cases.case9, '10': cases.case10, '11': cases.case11, '12': cases.case12, '13': cases.case13}
cases.TROUBLE = guide.trouble
todo = sys.argv[1:]
done = set()


def give_up(why):
    for c in todo:
        if c not in done:
            done.add(c)
            print(f'RESULT case {c}: FAIL, {why}', flush=True)
    os._exit(1)


signal.signal(signal.SIGTERM, lambda *_: give_up('the machine stopped the test'))
signal.signal(signal.SIGINT, lambda *_: give_up('the machine stopped the test'))
threading.Thread(target=lambda: (time.sleep(max(1, left())), give_up('the time is over')), daemon=True).start()
print('PROCESSOR', (re.search(r'model name\s*:\s*(.*)', P('/proc/cpuinfo').read_text()) or ['', 'unknown'])[1], '|', os.cpu_count(), 'processors', flush=True)
for c in todo:
    print(f'\n================ case {c}: {ALL[c].__doc__ or guide.__doc__.splitlines()[0]}', flush=True)
    t = time.time()
    BAD.clear()
    try:
        text = ALL[c]()
    except Exception as e:
        text = f'FAIL, {type(e).__name__}: {str(e)[:500]}'
        print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    if BAD:
        text = ('' if text.startswith('FAIL') else 'FAIL | ') + text + ' | red because: ' + '; '.join(BAD[:8])
    done.add(c)
    print(f'RESULT case {c}: {text} | took {time.time() - t:.0f} s', flush=True)
    quit_all()
    shutil.rmtree(W / f'c{c}', ignore_errors=True)
END_OF_RUN

step "test: case $CASES${SMALL:+, rehearsal with a small project}"
lines() { # what case 12 has to print, one pattern in each line
  local t q w
  echo '^PROCESSOR [A-Za-z]'
  for t in 'v0.64.14, first index' 'v0.64.14 started again' 'upgrade' 'new index'; do echo "^LISTED $t:"; echo "^SIZES $t:"; echo "^WHOLE LOG $t:"; echo "^STEP $t:"; echo "^CHECK $t:"; echo "^TIMES $t:"; done
  for t in 'v0.64.14 started again' 'upgrade' 'new index'; do
    for w in 'session' 'command line'; do for q in search_symbols find_usages read_file; do echo "FIRST $t \| $w: $q: right answer after"; done; done
    echo "USAGES $t \| first answer"; echo "USAGES $t \| all work done"; echo "READ AGAIN $t:"; echo "^NUMBERS $t:"
  done
  echo '^PACKED '; echo '^ROWS interrupted rewrite: '; echo '^INTERRUPTED '; echo '^WORDS 1'; echo '^WORDS 4'; echo '^LIMIT upgrade: disk during the rewrite'; echo '^LIMIT new index: store'
}
verdict() { # file, cases: right only if every case has a result, none failed, and case 12 printed all its lines
  local bad=0 l
  for c in $2; do grep -q "^RESULT case $c:" "$1" || { echo "RESULT case $c: FAIL, the test program ended without a result"; bad=1; }; done
  grep -qE "^RESULT case [0-9]+: FAIL" "$1" && bad=1
  case " $2 " in *" 12 "*) while IFS= read -r l; do grep -qE -- "$l" "$1" || { echo "NOT PRINTED: $l"; bad=1; }; done < <(lines "$1");; esac
  return $bad
}
python3 $U/t/run.py $CASES 2>&1 | tee $U/out.txt
echo; echo "================ summary"; grep -E '^(PROCESSOR|RESULT|NUMBERS|LIMIT|GAP|STEPS|KINDS|LISTED|RED|REFUSED|CO_CHANGE|STEP|WHERE|ROWS|INTERRUPTED|TERMINAL|STATUS|WORDS|AGENT|GONE|STOP|SERVICE)|FIRST |USAGES |NOT AS WRITTEN|NOTHING TO LOOK AT|\[look\]|this part stopped' $U/out.txt
verdict $U/out.txt "$CASES"; rc=$?
if [ -n "$SMALL" ]; then
  step "does a failure turn this run red?"
  BREAK=1 python3 $U/t/run.py 12 > $U/broken.txt 2>&1
  grep -E '^RESULT' $U/broken.txt | cut -c1-600
  if verdict $U/broken.txt 12 > $U/said.txt; then echo "REHEARSAL FAIL: a question without a right answer does not turn the run red"; rc=1
  elif ! grep -q '^RESULT case 12: FAIL.*read_file got no right answer' $U/broken.txt; then echo "REHEARSAL FAIL: red, but not because of the question"; rc=1
  else echo "REHEARSAL OK: a question without a right answer turns the run red"; fi
  grep -v '^LIMIT new index: store' $U/out.txt > $U/cut.txt
  if verdict $U/cut.txt "$CASES" > $U/said.txt; then echo "REHEARSAL FAIL: a missing line does not turn the run red"; rc=1
  else echo "REHEARSAL OK: a missing line turns the run red: $(grep -m1 'NOT PRINTED' $U/said.txt)"; fi
fi
step "end"
[ $rc = 0 ] && echo "RESULT GREEN: case $CASES" || echo "RESULT RED: $(grep -oE "^RESULT case [0-9]+: FAIL" $U/out.txt | grep -oE "[0-9]+" | tr "\n" " " | sed "s/^/case /")failed, or a line is missing"
exit $rc   # the job is red if a case failed or a line is missing
