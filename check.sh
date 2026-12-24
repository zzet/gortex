#!/bin/bash
# Are the contracts of a small Go project with a header in C++ answered as current in the main checkout and in a linked worktree, in v0.64.14 and in the version below this branch's own commit?
# Part 1  shopbox    a: v0.64.14, first index, then the worktree; b: that store, main checkout clean, new version; c: that store, one uncommitted line in the main checkout, new version;
#                    f: after c an empty store
#         shopplain  a and c without the C++ header
#         shoptwo    an empty store while the worktree is there already, with a clean main checkout and with one uncommitted line, both versions
# Part 2  shopbox, shopplain  first index, restart, upgrade, second full index, header saved, linked worktree with a changed header, both versions
# Part 3  shopbox, shopplain  the daemon is stopped, a route is added in the linked worktree without a commit, then a start: v0.64.14 -> new version, v0.64.14 -> v0.64.14, new -> new.
#                    The contracts are asked for in the worktree at once and then every 2 s for 90 s: when is the new route in the answer, and how many answers before that claimed to be current?
# Limit of part 3: a step back only if the new version needs longer than v0.64.14 after its own restart until the route is in the answer, or if it never gets there within 90 s. Three times each, the median decides.
#                  Old answers that claim to be current are counted, and are no step back if v0.64.14 gives them too.
# Limits of parts 1 and 2, set before there was any data: in the new version every step is current within 30 s, also the ones that fail in v0.64.14, and a minute after the last question of a step the daemon uses
# less than 0.1 processors. One line VERDICT for each.
set -uo pipefail
CASES=contracts
export SMALL= UP_END=$(($(date +%s) + $([ "${PART:-1}" = 3 ] && echo 47 || echo 23) * 60))
fail() { echo "RESULT BAD $1"; exit 1; }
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
git grep -q 'could not be renewed' "$NEW" -- internal || bad "the commit under test does not renew old contract records"
echo "the store of the commit under test has version $UP_SCHEMA"
mkdir -p $U/bin/new
FLAGS="-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$NEW") -X main.date=$(date -u +%FT%TZ)"
if ! CGO_ENABLED=1 go build -tags netgo,osusergo,static_link -ldflags "$FLAGS -extldflags \"-static\"" -o $U/bin/new/gortex ./cmd/gortex/ 2>$U/build.txt; then
  tail -5 $U/build.txt; echo "NOTE: the static build failed, a dynamic one is tested instead"
  CGO_ENABLED=1 go build -ldflags "$FLAGS" -o $U/bin/new/gortex ./cmd/gortex/ || fail "the build failed"
fi

step "download the old versions"
for v in v0.64.14; do
  mkdir -p $U/dl/$v $U/bin/$v
  for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$v/$f "https://github.com/zzet/gortex/releases/download/$v/$f" || fail "no download of $v"; done
  (cd $U/dl/$v && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum of $v"
  tar -xzf $U/dl/$v/gortex_linux_amd64.tar.gz -C $U/dl/$v
  cp "$(find $U/dl/$v -type f -name gortex | head -1)" $U/bin/$v/gortex || fail "no program in the file of $v"
done
for v in v0.64.14 new; do echo "$v: $(HOME=$U/t $U/bin/$v/gortex version 2>&1 | head -1) $(stat -c %s $U/bin/$v/gortex) bytes"; done

step "make the projects"
for p in shopbox shoptwo shopplain other; do
  mkdir -p $U/src/$p/server $U/src/$p/client $U/src/$p/native && cd $U/src/$p || fail "no project"
  printf 'module example.com/shop\n\ngo 1.21\n' > go.mod
  cat > server/server.go <<'END_GO'
package server

import (
	"encoding/json"
	"net/http"
)

// Order is one order of the shop.
type Order struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

func listOrders(w http.ResponseWriter, r *http.Request) {
	_ = json.NewEncoder(w).Encode([]Order{{ID: 1, Title: "a box"}})
}

// Routes adds the routes of the shop.
func Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/orders", listOrders)
}
END_GO
  cat > client/client.go <<'END_GO'
package client

import (
	"encoding/json"
	"net/http"
)

// Orders asks the shop for its orders.
func Orders(base string) ([]map[string]any, error) {
	resp, err := http.Get("http://localhost:8080/api/orders")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []map[string]any
	return out, json.NewDecoder(resp.Body).Decode(&out)
}
END_GO
  printf '#include <stdio.h>\n\nint area(int a, int b) {\n    return a * b;\n}\n' > native/area.c
  printf '#ifndef AREA_H\n#define AREA_H\nint area(int a, int b);\n#endif\n' > native/area.h
  [ $p = shopplain ] || [ $p = other ] || cat > native/box.h <<'END_CPP'
#ifndef BOX_H
#define BOX_H

namespace shop {

class Box {
public:
    virtual ~Box() {}
    virtual int area() const { return width * height; }

private:
    int width = 1;
    int height = 1;
};

}  // namespace shop

#endif
END_CPP
  git init -q -b main . && git add -A && git -c user.name=t -c user.email=t@example.invalid commit -qm "a shop" || fail "no commit"
done
cd "$GITHUB_WORKSPACE" 2>/dev/null || cd "$OLDPWD" || true
export GOMODCACHE=$U/gomod GOCACHE=$U/gocache GOPATH=$U/gopath GOTOOLCHAIN=local
(cd $U/src/shopbox && go build ./... && go vet ./...) || fail "the project does not build"
unset GOMODCACHE GOCACHE GOPATH GOTOOLCHAIN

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

cat > $U/t/contracts.py <<'END'
"""usage: contracts.py <project>   every step in v0.64.14 and in the new version"""
import shutil, traceback
from lib import *
ROUTE, OLD, NEW = '/api/orders', 'v0.64.14', 'new'
STEPS = {}   # (step, version): seconds or None
OPEN = re.compile(r'"fresh":\s*false|"state":\s*"(building|pending|stale|incomplete)|contract_analysis_pending|required_capability_incomplete')


def field(text, name):
    m = re.search(r'"%s":\s*(\{(?:[^{}]|\{[^{}]*\})*\})' % name, text)
    return m[1][:420] if m else None


def receipts(b):
    """language and policy of each file's contract record, per generation"""
    out = []
    for gen, checkout, f, accepted, blob in one(b.store, "SELECT view_gen, checkout_id, file_path, accepted, receipt FROM generation_contract_boundary_receipt WHERE file_path LIKE '%.h' OR file_path LIKE '%server.go' ORDER BY 3, 1"):
        text = blob if isinstance(blob, str) else bytes(blob).decode(errors='replace')
        got = {}
        for part in [text] + [base64.b64decode(x + '=' * (-len(x) % 4)).decode(errors='replace') for x in re.findall(r'"([A-Za-z0-9+/]{80,}=*)"', text)[:3]]:
            for k in ('language', 'policy'):
                m = re.search(r'"%s":\s*"((?:[^"\\]|\\.)*)"' % k, part)
                if m and k not in got:
                    got[k] = m[1][:150]
        out.append(f'gen {gen}{" checkout" if checkout else ""} {f} accepted={accepted} ' + (json.dumps(got) if got else 'unread: ' + repr(text[:120])))
    return out


def ask(d, step, where, limit, show=True):
    """ask until the answer is current: contains the route and says nothing about being unfinished"""
    b, t, n, why = d.b, time.time(), 0, Counter()
    while True:
        n += 1
        r = b.call('contracts', {}, where, timeout=60)
        text = re.sub(r'\s+', ' ', r.out + ' ' + r.err)
        good = r.rc == 0 and ROUTE in text and not OPEN.search(text)
        s = round(time.time() - t, 1)
        if good or s > limit or not d.alive() or left() < 40:
            break
        why['refused' if r.rc else 'no route' if ROUTE not in text else 'not current'] += 1
        time.sleep(1.5)
    STEPS[step, b.v] = s if good else None
    say(f'RESULT {b.must[0]} | {step} | {b.v}: ' + (f'current after {s} s' if good else f'NOT CURRENT within {s} s') + f', {n} questions, before that {dict(why)}')
    total = (re.search(r'"total":\s*(\d+)', text) or [0, '?'])[1]
    say(f'   answer: rc={r.rc}, route named {text.count(ROUTE)} times, total {total}, contract_analysis {field(text, "contract_analysis")}, freshness {field(text, "freshness")}')
    if not good:
        say('   in full:', text[:900])
        d.log('contract|receipt|baseline', 10, 420)
    if show:
        for l in receipts(b):
            say('   record', l)
    return good


USED = {}


def name_of(b):
    return b.must[0]


def both(d, step, tree, limit=90):
    """ask in the main checkout and in the worktree by turns, until both answers are current"""
    b, t = d.b, time.time()
    todo, last = {'main checkout': b.path(b.must[0]), 'linked worktree': tree}, {}
    done = {}
    while todo and time.time() - t < limit and d.alive() and left() > 40:
        for where, path in list(todo.items()):
            r = b.call('contracts', {}, path, timeout=60)
            text = re.sub(r'\s+', ' ', r.out + ' ' + r.err)
            last[where] = r, text
            if r.rc == 0 and ROUTE in text and not OPEN.search(text):
                done[where] = round(time.time() - t, 1)
                del todo[where]
        time.sleep(1.5)
    for where in ('main checkout', 'linked worktree'):
        r, text = last.get(where, (None, 'not asked'))
        STEPS[step, where] = done.get(where)
        say(f'RESULT {b.must[0]} | {step} | {b.v} | {where}: ' + (f'yes, after {done[where]} s' if where in done else f'NO, not within {time.time() - t:.0f} s'))
        say(f'   answer: rc={r.rc if r else None}, contract_analysis {field(text, "contract_analysis")}, freshness {field(text, "freshness")}')
        if where not in done:
            say('   in full:', text[:800])
    if todo:
        d.log('contract|receipt', 8, 420)
    for l in receipts(b):
        if '.h ' in l:
            say('   record', l)
    if b.v == NEW or name_of(b) == 'shoptwo':
        time.sleep(50)
        a, t0 = d.cpu(), time.time()
        time.sleep(10)
        used = (d.cpu() - a) / (time.time() - t0)
        USED[step] = used
        say(f'   {used:.2f} processors in use a minute after the last question')
        if b.v == NEW:
            for where in ('main checkout', 'linked worktree'):
                s = done.get(where)
                print(f'VERDICT {"PASS" if s is not None and s <= 30 else "FAIL"} | {name_of(b)} | {step} | {where}: ' + ('not current' if s is None else f'current after {s} s'), flush=True)
            print(f'VERDICT {"PASS" if used < .1 else "FAIL"} | {name_of(b)} | {step} | at rest: {used:.2f} processors', flush=True)
    return not todo


def begin(b, step, hold=8):
    d = Daemon(b, step, args='--log-level debug')
    if d.r.rc:
        raise Fail(f'{step} did not start: {short(d.r)}')
    say(f'START {b.must[0]} | {step} | {b.v} at rest:', json.dumps(d.settle(step, limit=75, hold=hold)))
    return d


def plans(d, step):
    """where the start took the common base from"""
    hit = d.log('claimed dedicated base source plan', 6, 420)
    say(f'PLAN {d.b.must[0]} | {step} | {d.b.v}: ' + (', '.join(f"{j.get('route')} ({j.get('reason')})" for _, _, j in hit) or 'no such line in the log'))


def line(b, name):
    with open(b.path(name) / 'server/server.go', 'a') as f:
        f.write('\n// one more line\n')


def first(name, config=False):
    """a) an index of v0.64.14; the worktree comes when the contracts of the main checkout are current"""
    b = Box(name[4:], [name] + (['other'] if config else []))
    b.must, repo, tree = [name], b.path(name), b.path(f'{name}-tree')
    b.install(OLD)
    if config:
        (b.home / '.gortex').mkdir(exist_ok=True)
        (b.home / '.gortex/config.yaml').write_text(f'repos:\n  - path: {repo}\n    name: {name}\n    workspace: demo\n')
    d = Daemon(b, OLD, args='--log-level debug')
    if d.r.rc:
        raise Fail(f'{OLD} did not start: {short(d.r)}')
    if not config:
        q = b.sh(f'gortex track {repo}', timeout=300)
        say(f'track: {q.s} s,', short(q, 200))
    d.settle(OLD, limit=120, hold=8)
    if not ask(d, 'a) first index, before the worktree', repo, 90, show=False):
        raise Fail('the contracts of the main checkout are not current in v0.64.14: nothing can be compared')
    b.git(repo, 'worktree', 'add', '-q', '--detach', str(tree), 'HEAD')
    good = both(d, 'a) first index, with the worktree', tree)
    plans(d, 'a) first index')
    d.stop()
    b.keep('a')
    if not good:
        say(f'NOTE {name}: the worktree is stuck in v0.64.14 already, before any upgrade')
    return b, repo, tree


def main(name):
    b, repo, tree = first(name)
    if name == 'shoptwo':   # an empty store, the worktree is there already
        for uncommitted in (False, True):
            if uncommitted:
                line(b, name)
            for v in (OLD, NEW):
                b.use('a')
                b.install(v)
                shutil.rmtree(b.home / '.gortex/store')
                step = f'g) empty store, worktree there already, {"one uncommitted line" if uncommitted else "main checkout clean"}, {v}'
                d = begin(b, step)
                both(d, step, tree, 60)
                plans(d, step)
                d.stop()
        return
    if name == 'shopbox':
        b.install(NEW)
        d = begin(b, 'b) upgrade, main checkout clean')
        both(d, 'b) upgrade, main checkout clean', tree)
        plans(d, 'b) upgrade, main checkout clean')
        d.stop()
        b.use('a')
    b.install(NEW)
    line(b, name)
    step = ('c)' if name == 'shopbox' else 'e)') + ' upgrade, one uncommitted line in the main checkout'
    d = begin(b, step)
    good = both(d, step, tree, 120)
    plans(d, step)
    d.stop()
    if name != 'shopbox':
        return
    shutil.rmtree(b.home / '.gortex/store')
    d = begin(b, 'f) after c) an empty store')
    both(d, 'f) after c) an empty store', tree, 75)
    plans(d, 'f) after c) an empty store')
    d.stop()


if __name__ == '__main__':
    name = sys.argv[1]
    try:
        main(name)
    except BaseException:
        traceback.print_exc()
        print('RESULT BAD', name, 'stopped by an error', flush=True)
    for (s, where), v in STEPS.items():
        print(f'TABLE {name} | {s} | {where} | ' + ('NOT CURRENT' if v is None else f'current after {v} s'))
END
cat > $U/t/contracts1.py <<'END'
"""usage: contracts.py <project>   every step in v0.64.14 and in the new version"""
import traceback
from lib import *
ROUTE, OLD, NEW = '/api/orders', 'v0.64.14', 'new'
STEPS = {}   # (step, version): seconds or None
OPEN = re.compile(r'"fresh":\s*false|"state":\s*"(building|pending|stale|incomplete)|contract_analysis_pending|required_capability_incomplete')


def field(text, name):
    m = re.search(r'"%s":\s*(\{(?:[^{}]|\{[^{}]*\})*\})' % name, text)
    return m[1][:420] if m else None


def receipts(b):
    """language and policy of each file's contract record, per generation"""
    out = []
    for gen, checkout, f, accepted, blob in one(b.store, "SELECT view_gen, checkout_id, file_path, accepted, receipt FROM generation_contract_boundary_receipt WHERE file_path LIKE '%.h' OR file_path LIKE '%server.go' ORDER BY 3, 1"):
        text = blob if isinstance(blob, str) else bytes(blob).decode(errors='replace')
        got = {}
        for part in [text] + [base64.b64decode(x + '=' * (-len(x) % 4)).decode(errors='replace') for x in re.findall(r'"([A-Za-z0-9+/]{80,}=*)"', text)[:3]]:
            for k in ('language', 'policy'):
                m = re.search(r'"%s":\s*"((?:[^"\\]|\\.)*)"' % k, part)
                if m and k not in got:
                    got[k] = m[1][:150]
        out.append(f'gen {gen}{" checkout" if checkout else ""} {f} accepted={accepted} ' + (json.dumps(got) if got else 'unread: ' + repr(text[:120])))
    return out


def ask(d, step, where, limit, show=True):
    """ask until the answer is current: contains the route and says nothing about being unfinished"""
    b, t, n, why = d.b, time.time(), 0, Counter()
    while True:
        n += 1
        r = b.call('contracts', {}, where, timeout=60)
        text = re.sub(r'\s+', ' ', r.out + ' ' + r.err)
        good = r.rc == 0 and ROUTE in text and not OPEN.search(text)
        s = round(time.time() - t, 1)
        if good or s > limit or not d.alive() or left() < 40:
            break
        why['refused' if r.rc else 'no route' if ROUTE not in text else 'not current'] += 1
        time.sleep(1.5)
    STEPS[step, b.v] = s if good else None
    say(f'RESULT {b.must[0]} | {step} | {b.v}: ' + (f'current after {s} s' if good else f'NOT CURRENT within {s} s') + f', {n} questions, before that {dict(why)}')
    total = (re.search(r'"total":\s*(\d+)', text) or [0, '?'])[1]
    say(f'   answer: rc={r.rc}, route named {text.count(ROUTE)} times, total {total}, contract_analysis {field(text, "contract_analysis")}, freshness {field(text, "freshness")}')
    if not good:
        say('   in full:', text[:900])
        d.log('contract|receipt|baseline', 10, 420)
    if show:
        for l in receipts(b):
            say('   record', l)
    return good


def rest(d, step):
    """is the daemon at rest one minute after a question?"""
    time.sleep(50)
    a, t = d.cpu(), time.time()
    time.sleep(10)
    used = (d.cpu() - a) / (time.time() - t)
    STEPS[step, d.b.v] = 0 if used < .1 else None
    say(f'RESULT {d.b.must[0]} | {step} | {d.b.v}: ' + ('yes' if used < .1 else 'NO') + f', {used:.2f} processors')


def begin(b, tag):
    d = Daemon(b, tag, args='--log-level debug')
    if d.r.rc:
        raise Fail(f'{tag} did not start: {short(d.r)}')
    say(tag, 'at rest:', json.dumps(d.settle(tag, limit=150, hold=8)))
    return d


def later(d, name):
    """a second full index, a saved header, a linked worktree"""
    b, repo = d.b, d.b.path(name)
    header = 'native/box.h' if name == 'shopbox' else 'native/area.h'
    r = b.call('index_repository', {'path': str(repo)}, repo, timeout=200)
    say(f'{b.v} index_repository: {r.s} s,', short(r, 260))
    d.settle('second full index', limit=90, hold=8)
    ask(d, 'after a second full index', repo, 75)
    with open(repo / header, 'a') as f:
        f.write('// one more line\n')
    time.sleep(6)
    ask(d, 'after a save of the header', repo, 75)
    rest(d, 'at rest a minute after the question in the main checkout')
    t = b.path(f'{name}-tree')
    b.git(repo, 'worktree', 'add', '-q', '--detach', str(t), 'HEAD')
    with open(t / header, 'a') as f:
        f.write('// a line of the worktree\n')
    ask(d, 'in a linked worktree with a changed header', t, 75)
    rest(d, 'at rest a minute after the question in the worktree')
    ask(d, 'in the main checkout, after the worktree', repo, 30, show=False)


def clean(b, name):
    b.git(b.path(name), 'worktree', 'remove', '--force', str(b.path(f'{name}-tree')))
    b.git(b.path(name), 'checkout', '-q', '--', '.')


def main(name):
    b = Box(name[4:], [name])
    b.must, repo = [name], b.path(name)
    b.install(OLD)
    d = Daemon(b, OLD, args='--log-level debug')
    if d.r.rc:
        raise Fail(f'{OLD} did not start: {short(d.r)}')
    q = b.sh(f'gortex track {repo}', timeout=300)
    say(f'track: {q.s} s,', short(q, 200))
    d.settle(OLD, limit=150, hold=8)
    ask(d, 'after the first index', repo, 90)
    d.stop()
    d = begin(b, f'{OLD} started again')
    ask(d, 'after a restart', repo, 90)
    d.stop()
    b.keep('old')
    b.install(NEW)
    d = begin(b, 'the new version on the store of v0.64.14')
    say('schema', version(b.store))
    ask(d, 'after the upgrade', repo, 180)
    STEPS['after the upgrade', OLD] = STEPS['after a restart', OLD]   # what the user had before
    later(d, name)
    d.stop()
    clean(b, name)
    b.use('old')
    b.install(OLD)
    d = begin(b, f'{OLD} on its own store')
    later(d, name)
    d.stop()
    clean(b, name)
    b2 = Box(name[4:] + 'n', [name])   # the new version alone
    b2.must = [name]
    b2.install(NEW)
    d = Daemon(b2, 'new index', args='--log-level debug')
    b2.sh(f'gortex track {b2.path(name)}', timeout=300)
    d.settle('new index', limit=150, hold=8)
    ask(d, 'after the first index', b2.path(name), 90)
    d.stop()
    d = begin(b2, 'new version started again')
    ask(d, 'after a restart', b2.path(name), 90)
    d.stop()


if __name__ == '__main__':
    name = sys.argv[1]
    try:
        main(name)
    except BaseException:
        traceback.print_exc()
        print('RESULT BAD', name, 'stopped by an error', flush=True)
    for (s, v), x in STEPS.items():
        if v == NEW:
            print(f'VERDICT {"PASS" if x is not None and x <= 30 else "FAIL"} | {name} | {s}: ' + ('no' if x is None else 'yes' if s.startswith('at rest') else f'current after {x} s'), flush=True)
    for s in {s for s, _ in STEPS} - {s for s, v in STEPS if v == NEW}:
        print(f'VERDICT FAIL | {name} | {s}: not reached in the new version', flush=True)
    worse = []
    print(f'TABLE {name} | seconds until the answer is current (0 = at rest), None = not')
    for s in dict.fromkeys(s for s, _ in STEPS):
        old, new = STEPS.get((s, OLD), 'not reached'), STEPS.get((s, NEW), 'not reached')
        print(f'TABLE {name} | {s} | v0.64.14 {old} | new {new}')
        if isinstance(old, (int, float)) and new is None:
            worse.append(s)
    print(f'RESULT {name}: ' + (f'WORSE THAN v0.64.14: {worse}' if worse else 'no step is current in v0.64.14 and not in the new version'), flush=True)
END
cat > $U/t/contracts3.py <<'END'
"""usage: contracts3.py <project>   a route is added in the worktree while the daemon is stopped"""
import math, traceback
from lib import *
ROUTE, LATER, OLD, NEW = '/api/orders', '/api/invoices', 'v0.64.14', 'new'
FOUND = {}   # way: [(seconds until the route is in or None, answers that claimed to be current without it)], one per repeat
REPEATS = 3


def look(b, path):
    """(refused, new route in it, state, fresh, exact)"""
    x = b.call('contracts', {}, path, timeout=60)
    text = re.sub(r'\s+', ' ', x.out + ' ' + x.err)
    state = re.search(r'"contract_analysis": ?\{[^}]*"state": ?"(\w+)"', text)
    fresh = re.search(r'"contract_analysis": ?\{[^}]*"fresh": ?(\w+)', text)
    exact = re.search(r'"exact": ?(\w+)', text)
    return x.rc != 0, LATER in text, *(m[1] if m else None for m in (state, fresh, exact))


def start(b, tag):
    d = Daemon(b, tag, args='--log-level debug')
    if d.r.rc:
        raise Fail(f'{tag} did not start: {short(d.r)}')
    return d


def current(b, path, limit=90):
    t = time.time()
    while time.time() - t < limit:
        refused, _, state, fresh, _ = look(b, path)
        if not refused and state == 'complete' and fresh == 'true':
            return True
        time.sleep(1)
    return False


def prepare(name, v, suffix):
    """an index of one version with the worktree in it, the contracts of both are current, the daemon is stopped"""
    b = Box(f'{name[4:]}g{suffix}', [name])
    b.must, repo, tree = [name], b.path(name), b.path(f'{name}-tree')
    b.install(v)
    d = start(b, f'{v} first index')
    b.sh(f'gortex track {repo}', timeout=300)
    d.settle(f'{v} first index', limit=150, hold=8)
    if not current(b, repo):
        raise Fail(f'the contracts of the main checkout are not current in {v}')
    b.git(repo, 'worktree', 'add', '-q', '--detach', str(tree), 'HEAD')
    if not current(b, tree):
        raise Fail(f'the contracts of the worktree are not current in {v}')
    time.sleep(8)
    d.stop()
    b.keep('before')
    f = tree / 'server/server.go'
    text = f.read_text()
    changed = text.replace('listOrders)\n', f'listOrders)\n\tmux.HandleFunc("GET {LATER}", listOrders)\n')
    if changed == text:
        raise Fail('the route was not added')
    f.write_text(changed)
    return b, tree


def way(name, b, tree, first, then):
    title = f'{first} -> {then}'
    b.use('before')
    b.install(then)
    d = start(b, title)
    t, n, claimed, seconds, rows = time.time(), 0, 0, None, []
    while time.time() - t < 90 and d.alive():
        asked = time.time() - t
        refused, there, state, fresh, exact = look(b, tree)
        at = time.time() - t
        n += 1
        rows.append(f'{asked:.1f}-{at:.1f}s ' + ('refused' if refused else f'route {"in" if there else "MISSING"} state={state} fresh={fresh} exact={exact}'))
        if there and not refused:
            seconds = round(at, 1)
            break
        claimed += not refused and fresh == 'true' and state == 'complete'
        time.sleep(max(0, 2 - (time.time() - t - asked)))
    FOUND.setdefault(title, []).append((seconds, claimed))
    for x in rows:
        say(f'   ANSWER {name} | {title} |', x)
    say(f'RESULT {name} | {title} | the new route is in the answer ' + (f'after {seconds} s' if seconds is not None else 'NEVER within 90 s') + f', {n} answers, {claimed} of them claimed to be current without it')
    d.log('worktree.*(wake|asleep|catch)|capture stale again|contract analysis job$', 12, 300)
    d.stop()


if __name__ == '__main__':
    name = sys.argv[1]
    try:
        b, tree = prepare(name, OLD, 'o')
        for n in range(REPEATS):   # the order changes, so that neither version always comes first
            for then in (NEW, OLD) if n % 2 == 0 else (OLD, NEW):
                way(name, b, tree, OLD, then)
        b, tree = prepare(name, NEW, 'n')
        for n in range(REPEATS):
            way(name, b, tree, NEW, NEW)

        def middle(title):
            return sorted(math.inf if s is None else s for s, _ in FOUND[title])[REPEATS // 2]

        def all_of(title):
            return ', '.join('never' if s is None else f'{s} s' for s, _ in FOUND[title]) + f' (answers that claimed to be current without the route: {", ".join(str(c) for _, c in FOUND[title])})'
        old = middle(f'{OLD} -> {OLD}')
        for title in (f'{OLD} -> {NEW}', f'{NEW} -> {NEW}'):
            s = middle(title)
            good = s < math.inf and s <= old
            print(f'VERDICT {"PASS" if good else "FAIL"} | {name} | g) {title}: {all_of(title)} | v0.64.14 after its restart: {all_of(f"{OLD} -> {OLD}")} | the median decides, one question every 2 s', flush=True)
    except BaseException:
        traceback.print_exc()
        print('RESULT BAD', name, 'stopped by an error', flush=True)
END
step "the questions"
if [ "${PART:-1}" = 1 ]; then ALL="shopbox shoptwo shopplain"; F=contracts; elif [ "${PART:-1}" = 2 ]; then ALL="shopbox shopplain"; F=contracts1; else ALL="shopbox shopplain"; F=contracts3; fi
if [ "${PART:-1}" = 3 ]; then   # one project after the other, and every line at once
  for p in $ALL; do python3 -u $U/t/$F.py $p 2>&1 | tee $U/$p.txt; done
else
  for p in $ALL; do python3 $U/t/$F.py $p > $U/$p.txt 2>&1 & done; wait
  for p in $ALL; do echo; echo "######## $p"; cut -c1-1300 $U/$p.txt; done
fi
step "end"
for p in $ALL; do grep -E "^(TABLE|VERDICT)|(START|PLAN|RESULT) " $U/$p.txt | cut -c1-420; done
for p in $ALL; do ! grep -q "RESULT BAD" $U/$p.txt || exit 1; done
