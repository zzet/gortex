#!/bin/bash
# In a linked worktree: does the new version lack a right link, or a right place in an answer, that the old version has there, or does it give a wrong one
# that the old version does not? "new" is the commit below this branch's own one. Both are built here, in the same way, and each runs twice, each time with
# a home of its own. Part 1 is a Go project, part 2 a Python project, part 3 a TypeScript project.
# The worktree is on another commit than the main checkout. States: the worktree is new; after every save; after a commit in the worktree.
# At rest after each of them, the links (source, target, kind, file, line) of the worktree, read with the version's own reader from a copy of the store,
# are compared with those of a new index of the same files by the same version. In the first state, after the last save and after the commit, find_usages
# and get_callers are asked for up to 300 symbols, half of them from files that differ from the main checkout, in the worktree and in the new index.
# Rule, fixed before the run, for every state: no right link or place that the old version has and the new one does not, and no wrong one that only the new
# version has.
#   right: a new index of both versions has it too, or it is in the list of expected links in this script.
#   wrong: only the new version has it in the worktree, and no new index has it.
#   noise: it is there in only one of the two runs of the old version.
# What a new index of the new version itself does differently is listed on its own (NEW INDEX): it does not come from a worktree.
set -uo pipefail
OLD=e48381facc228be0ab255d34eb882c8a4778cf33   # a tag or a full commit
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

step "build both commits"
NEW=$(git rev-parse 'HEAD^')
git fetch -q --no-tags origin "refs/tags/v0.64.14:refs/tags/v0.64.14" 2> /dev/null
OLDC=$(git rev-parse --verify "$OLD^{commit}") || fail "no commit $OLD"
echo "commits under test: old = $OLD ($OLDC), new = $NEW"
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
for x in "old $OLDC" "new $NEW"; do
  set -- $x; mkdir -p $U/bin/$1
  git worktree add -q --detach $U/w/$1 "$2" || fail "no checkout of $1"
  mkdir -p $U/w/$1/cmd/linkdump
  cat > $U/w/$1/cmd/linkdump/main.go <<'END_OF_GO'
// linkdump prints the links of a store as JSON lines: of its main checkout, or of the linked worktree at the given path.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func links(store *store_sqlite.Store, root string) ([]*graph.Edge, error) {
	ctx, catalog, id := context.Background(), store.Catalog(), ""
	families, err := catalog.ListRepositoryFamilies(ctx)
	if err != nil {
		return nil, err
	}
	for _, family := range families {
		checkouts, err := catalog.ListCheckouts(ctx, family.FamilyID)
		if err != nil {
			return nil, err
		}
		for _, checkout := range checkouts {
			if checkout.RootPath == root {
				id = checkout.CheckoutID
			}
		}
	}
	if id == "" {
		return nil, fmt.Errorf("no checkout at %s", root)
	}
	views := &graphview.Materializer{Store: store, Catalog: catalog, Leases: graphview.NewLeaseManager()}
	view, err := views.MaterializeCheckout(ctx, id)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	fmt.Fprintln(os.Stderr, "layers", len(view.Generations()))
	return view.Reader.AllEdges(), nil
}

func run() error {
	store, err := store_sqlite.Open(os.Args[1])
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	var edges []*graph.Edge
	if len(os.Args) == 2 {
		edges = store.AllEdges()
	} else if edges, err = links(store, os.Args[2]); err != nil {
		return err
	}
	out := bufio.NewWriter(os.Stdout)
	encoder := json.NewEncoder(out)
	for _, e := range edges {
		if err := encoder.Encode([]any{e.From, e.To, string(e.Kind), e.FilePath, e.Line, e.Origin}); err != nil {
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
  number=0.64.15; [ "$OLD $1" = "v0.64.14 old" ] && number=0.64.14
  (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$number -X main.commit=${2:0:9}" -o $U/bin/$1/gortex ./cmd/gortex/ &&
    go build -trimpath -buildvcs=false -ldflags "-s -w" -o $U/bin/$1/linkdump ./cmd/linkdump/) || fail "the build of $1 failed"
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
else
  add() {
    printf '\nexport function upcheck1x(): number {\n  return 0\n}\n' >> src/hono-base.ts
    cat > src/upcheck-box.ts <<'END'
export class UpcheckBox {
  constructor(public value: number) {}

  size(): number {
    return this.value + 0
  }

  grow(by: number): UpcheckBox {
    return new UpcheckBox(this.size() + by)
  }
}
END
    printf 'export function upcheckLid(): number {\n  return 1\n}\n' > src/upcheck-lid.ts
    cat > src/upcheck-use.ts <<'END'
import { UpcheckBox } from './upcheck-box'
import { mergePath } from './utils/url'

export function upcheckUse(): number {
  const box: UpcheckBox = new UpcheckBox(1)
  box.grow(2)
  return box.size() + mergePath('a', 'b').length
}
END
  }
  clone hono honojs/hono v4.5.0 801e1b90273e1b270f5cf1bdd09cb307cd7cdb62 v4.6.0 73ff6c0e82d66468e28ed439481220f56ab03882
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

cat > $U/t/links.py <<'END_OF_LINKS'
"""What is said at the top of the script. WORKTREE lines: how far a version is from its own new index, before and after the saves."""
import random, traceback
from lib import *

O1, O2, N1, N2 = 'old 1', 'old 2', 'new 1', 'new 2'
RUNS = {v: v[:3] for v in (O1, O2, N1, N2)}
PART = os.environ['PART']
REPO, LANGUAGE, S = {'1': ('zap', 'Go', ''), '2': ('click', 'Python', 'src/click/'), '3': ('hono', 'TypeScript', 'src/')}[PART]

if PART == '1':
    OWN = ('options.go', 'func upcheck0x() int { return 0 }', 'func upcheck0x() int { return 0 }\n\nfunc upcheckOwn() int { return upcheck0x() }')
    ASK = 'upcheckOwn'
    USE = 'func upcheckUse(log *Logger) int { return log.upcheckLevel() + upcheck0x() }'
    LEVEL, SUGAR, PLAIN = 'func (log *Logger) upcheckLevel() int { return %d }', 'func (log *Logger) %s() *SugaredLogger {', 'func (s *SugaredLogger) %s() *Logger {'
    BODY = 'func upcheck0x() int { return %d }'
    TYPE = 'type upcheckBox struct{ value int }\n\nfunc (b upcheckBox) size() int { return b.value }\n\nfunc (b upcheckBox) grow(by int) upcheckBox { return upcheckBox{value: b.size() + by} }\n'
    LID = 'func upcheckLid() int { return 1 }\n'
    STEPS = [
        ('body save 1', 'options.go', BODY % 0, BODY % 1),
        ('body save 2', 'logger.go', LEVEL % 0, LEVEL % 1),
        ('body save 3', 'options.go', BODY % 1, BODY % 2),
        ('body save 4', 'logger.go', LEVEL % 1, LEVEL % 2),
        ('rename 1', 'logger.go', SUGAR % 'Sugar', SUGAR % 'SugarTwo'),
        ('rename 1 back', 'logger.go', SUGAR % 'SugarTwo', SUGAR % 'Sugar'),
        ('rename 2', 'sugar.go', PLAIN % 'Desugar', PLAIN % 'DesugarTwo'),
        ('rename 2 back', 'sugar.go', PLAIN % 'DesugarTwo', PLAIN % 'Desugar'),
        ('call of a method that is not there yet', 'global.go', USE, USE + '\n\nfunc upcheckCall(log *Logger) int { return log.upcheckNew() }'),
        ('the new method', 'logger.go', LEVEL % 2, LEVEL % 2 + '\n\nfunc (log *Logger) upcheckNew() int { return 1 }'),
        ('a type has left the old file', 'upcheck_box.go', TYPE, 'func upcheckNothing() int { return 0 }\n'),
        ('the type is in the new file', 'upcheck_lid.go', LID, LID + '\n' + TYPE),
    ]
    # source, kind, target, the numbers of the steps after which the link has to be there (0: before the first save); after all others it must not
    ALL, BOX = set(range(13)), 'upcheckBox'
    OLD_FILE, NEW_FILE, WITH_OLD, WITH_NEW = 'upcheck_box.go', 'upcheck_lid.go', set(range(11)), {12}
    TRUTH = [
        ('global.go::upcheckUse', 'calls', 'logger.go::Logger.upcheckLevel', ALL),
        ('global.go::upcheckUse', 'calls', 'options.go::upcheck0x', ALL),
        ('options.go::upcheckOwn', 'calls', 'options.go::upcheck0x', ALL),
        ('global.go::ReplaceGlobals', 'calls', 'logger.go::Logger.Sugar', ALL - {5}),
        ('global.go::upcheckCall', 'calls', 'logger.go::Logger.upcheckNew', {10, 11, 12}),
        ('global.go::upcheckOpen', 'calls', f'{OLD_FILE}::{BOX}.size', WITH_OLD),
        ('global.go::upcheckOpen', 'calls', f'{NEW_FILE}::{BOX}.size', WITH_NEW),
        ('global.go::upcheckOpen', 'calls', f'{OLD_FILE}::{BOX}.grow', WITH_OLD),
        ('global.go::upcheckOpen', 'calls', f'{NEW_FILE}::{BOX}.grow', WITH_NEW),
    ]
elif PART == '2':
    USE = 'def use():\n    return First().run() + Second().run()\n'
    OWN = (S + 'upcheck_use.py', USE, USE + '\n\ndef use_own():\n    return use()\n')
    ASK = 'use_own'
    BODY, LEVEL = 'def upcheck1x():\n    return %d', 'def step(self):\n        return %d'
    BASE = 'class Base:\n    def shared(self):\n        return 1\n\n    @classmethod\n    def build(cls):\n        return cls()\n'
    FRESH = '\n\n    def fresh(self):\n        return self.shared()'
    TYPE = 'class Carton:\n    def __init__(self, value):\n        self.value = value\n\n    def size(self):\n        return self.value\n\n    def grow(self, by):\n        return Carton(self.size() + by)\n'
    LID = 'def lid():\n    return 1\n'
    STEPS = [
        ('body save 1', S + 'upcheck_a.py', LEVEL % 0, LEVEL % 1),
        ('body save 2', S + 'core.py', BODY % 0, BODY % 1),
        ('body save 3', S + 'upcheck_b.py', LEVEL % 0, LEVEL % 1),
        ('body save 4', S + 'core.py', BODY % 1, BODY % 2),
        ('rename 1', S + 'utils.py', 'def echo(', 'def echo_two('),
        ('rename 1 back', S + 'utils.py', 'def echo_two(', 'def echo('),
        ('rename 2', S + 'upcheck_a.py', 'def step(self):', 'def step_two(self):'),
        ('rename 2 back', S + 'upcheck_a.py', 'def step_two(self):', 'def step(self):'),
        ('call of a method that is not there yet', S + 'upcheck_use.py', USE, USE + '\n\ndef use_new():\n    return First().fresh()\n'),
        ('the new method', S + 'upcheck_a.py', LEVEL % 1, LEVEL % 1 + FRESH),
        ('a type has left the old file', S + 'upcheck_box.py', TYPE, 'def nothing():\n    return 0\n'),
        ('the type is in the new file', S + 'upcheck_lid.py', LID, LID + '\n\n' + TYPE),
        ('it is imported from the new file', S + 'upcheck_use.py', 'from .upcheck_box import Carton', 'from .upcheck_lid import Carton'),
        ('a base class is in two files', S + 'upcheck_moved.py', 'def other():\n    return 1\n', 'def other():\n    return 1\n\n\n' + BASE),
        ('the base class has moved, the old file imports it', S + 'upcheck_base.py', BASE, 'from .upcheck_moved import Base\n\n__all__ = ["Base"]\n'),
        ('the first class imports it from the new file', S + 'upcheck_a.py', 'from .upcheck_base import Base', 'from .upcheck_moved import Base'),
    ]
    ALL = set(range(17))
    A, B, OLD, MOVED, WHERE, BOX = 'upcheck_a.py::Node', 'upcheck_b.py::Node', 'upcheck_base.py::Base', 'upcheck_moved.py::Base', 'upcheck_use.py::', 'Carton'
    OLD_FILE, NEW_FILE, WITH_OLD, WITH_NEW, LATE = 'upcheck_box.py', 'upcheck_lid.py', set(range(11)), {13, 14, 15, 16}, {15, 16}
    TRUTH = [
        (f'{A}.run', 'calls', f'{A}.step', ALL - {7}),
        (f'{A}.run', 'calls', f'{B}.step', set()),
        (f'{B}.run', 'calls', f'{B}.step', ALL),
        (f'{B}.run', 'calls', f'{A}.step', set()),
        (f'{A}.make', 'calls', f'{A}.clean', ALL),
        (f'{A}.make', 'calls', f'{B}.clean', set()),
        (f'{B}.make', 'calls', f'{B}.clean', ALL),
        (f'{B}.make', 'calls', f'{A}.clean', set()),
        (f'{A}.run', 'calls', f'{OLD}.shared', ALL - LATE),
        (f'{B}.run', 'calls', f'{OLD}.shared', ALL - LATE),
        (f'{A}.run', 'calls', f'{MOVED}.shared', LATE),
        (f'{B}.run', 'calls', f'{MOVED}.shared', LATE),
        (f'{A}.fresh', 'calls', f'{OLD}.shared', ALL - LATE - set(range(10))),
        (f'{A}.fresh', 'calls', f'{MOVED}.shared', LATE),
        (A, 'extends', OLD, ALL - LATE),
        (B, 'extends', OLD, ALL - LATE),
        (A, 'extends', MOVED, LATE),
        (B, 'extends', MOVED, LATE),
        (f'{WHERE}use', 'calls', f'{A}.run', ALL),
        (f'{WHERE}use', 'calls', f'{B}.run', ALL),
        (f'{WHERE}use_own', 'calls', f'{WHERE}use', ALL),
        (f'{WHERE}use_new', 'calls', f'{A}.fresh', ALL - set(range(10))),
        (f'{WHERE}use_box', 'calls', f'{OLD_FILE}::{BOX}.size', WITH_OLD),
        (f'{WHERE}use_box', 'calls', f'{NEW_FILE}::{BOX}.size', WITH_NEW),
        ('termui.py::secho', 'calls', 'utils.py::echo', ALL - {5}),
    ]
else:
    OWN = (S + 'upcheck-lid.ts', 'export function upcheckLid(): number {\n  return 1\n}\n', 'export function upcheckLid(): number {\n  return 1\n}\n\nexport function upcheckOwn(): number {\n  return upcheckLid()\n}\n')
    ASK = 'upcheckOwn'
    LID = OWN[2]
    BODY, LEVEL, MERGE = 'export function upcheck1x(): number {\n  return %d\n}', '    return this.value + %d', 'export const %s = (...paths: string[]): string => {'
    END = '  return box.size() + mergePath(\'a\', \'b\').length\n}\n'
    GROW = '  grow(by: number): UpcheckBox {\n    return new UpcheckBox(this.size() + by)\n  }\n'
    SHRINK = '\n  shrink(): UpcheckBox {\n    return this.grow(-1)\n  }\n'
    TYPE = 'export class UpcheckBox {\n  constructor(public value: number) {}\n\n  size(): number {\n    return this.value + 2\n  }\n\n' + GROW + SHRINK + '}\n'
    STEPS = [
        ('body save 1', S + 'upcheck-box.ts', LEVEL % 0, LEVEL % 1),
        ('body save 2', S + 'hono-base.ts', BODY % 0, BODY % 1),
        ('body save 3', S + 'upcheck-box.ts', LEVEL % 1, LEVEL % 2),
        ('body save 4', S + 'hono-base.ts', BODY % 1, BODY % 2),
        ('rename 1', S + 'utils/url.ts', MERGE % 'mergePath', MERGE % 'mergePathTwo'),
        ('rename 1 back', S + 'utils/url.ts', MERGE % 'mergePathTwo', MERGE % 'mergePath'),
        ('rename 2', S + 'upcheck-box.ts', '  size(): number {', '  sizeTwo(): number {'),
        ('rename 2 back', S + 'upcheck-box.ts', '  sizeTwo(): number {', '  size(): number {'),
        ('call of a method that is not there yet', S + 'upcheck-use.ts', END, END + '\nexport function upcheckCall(box: UpcheckBox): UpcheckBox {\n  return box.shrink()\n}\n'),
        ('the new method', S + 'upcheck-box.ts', GROW, GROW + SHRINK),
        ('a type has left the old file', S + 'upcheck-box.ts', TYPE, 'export const upcheckNothing = 0\n'),
        ('the type is in the new file', S + 'upcheck-lid.ts', LID, LID + '\n' + TYPE),
        ('it is imported from the new file', S + 'upcheck-use.ts', "from './upcheck-box'", "from './upcheck-lid'"),
    ]
    ALL, BOX, WHERE = set(range(14)), 'UpcheckBox', 'upcheck-use.ts::'
    OLD_FILE, NEW_FILE, WITH_OLD, WITH_NEW = 'upcheck-box.ts', 'upcheck-lid.ts', set(range(11)), {13}
    TRUTH = [
        (f'{WHERE}upcheckUse', 'calls', f'{OLD_FILE}::{BOX}.size', WITH_OLD - {7}),
        (f'{WHERE}upcheckUse', 'calls', f'{NEW_FILE}::{BOX}.size', WITH_NEW),
        (f'{WHERE}upcheckUse', 'calls', f'{OLD_FILE}::{BOX}.grow', WITH_OLD),
        (f'{WHERE}upcheckUse', 'calls', f'{NEW_FILE}::{BOX}.grow', WITH_NEW),
        (f'{WHERE}upcheckUse', 'calls', 'utils/url.ts::mergePath', ALL - {5}),
        (f'{OLD_FILE}::{BOX}.grow', 'calls', f'{OLD_FILE}::{BOX}.size', WITH_OLD - {7}),
        (f'{NEW_FILE}::{BOX}.grow', 'calls', f'{NEW_FILE}::{BOX}.size', {12, 13}),
        (f'{WHERE}upcheckCall', 'calls', f'{OLD_FILE}::{BOX}.shrink', {10}),
        (f'{WHERE}upcheckCall', 'calls', f'{NEW_FILE}::{BOX}.shrink', {13}),
        ('upcheck-lid.ts::upcheckOwn', 'calls', 'upcheck-lid.ts::upcheckLid', ALL),
    ]
LAST = len(STEPS)
SMALL = os.environ.get('SHORT')   # to test this script itself: only the first save
if SMALL:
    STEPS = STEPS[:1]
NAMES = ['the worktree is new'] + [s[0] for s in STEPS] + ['after a commit in the worktree', '60 seconds of rest later']
SAVED, COMMITTED, RESTED = len(STEPS), len(STEPS) + 1, len(STEPS) + 2
ASKED = (0, SAVED, COMMITTED)
TOOLS, SYMBOLS, SEED = ('find_usages', 'get_callers'), 40 if SMALL else 300, 20261225
USES = set('calls references instantiates returns typed_as implements extends composes imports re_exports reads writes provides consumes reads_config writes_config uses_env configures mounts exposes depends_on'.split())


def full(name):
    return f'{REPO}/{S}{name}'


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


POOL, ORIGIN = {}, {'old': {}, 'new': {}}


def links(b, version, root=''):
    """{(source, target, kind, file, line)} of a copy of the store, read with the version's own reader"""
    copy, why = b.d / 'tmp/copy.sqlite', ''
    for _ in range(8):
        for f in copy.parent.glob('copy.sqlite*'):
            f.unlink()
        try:
            source, target = ro(b.store), sqlite3.connect(copy)
            source.backup(target)
            target.close()
            source.close()
            r = b.run([str(BIN / version / 'linkdump'), str(copy), *([str(root)] if root else [])], timeout=300)
            why = short(r) if r.rc else ''
        except sqlite3.Error as e:
            why = str(e)
        if not why:
            one_of = lambda x: POOL.setdefault(x, x)
            found = {one_of((one_of(a), one_of(t), one_of(k), one_of(f), n)): one_of(o) for a, t, k, f, n, o in map(json.loads, r.out.splitlines())}
            ORIGIN[version].update(found)
            return set(found), r.err.strip()[-200:]
        time.sleep(5)
    raise Fail(f'the links cannot be read: {why}')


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


def digest(root):
    h = hashlib.sha256()
    for f in sorted(p for p in root.rglob('*') if p.is_file() and not {'.git', '.gortex'} & set(p.relative_to(root).parts)):
        h.update(str(f.relative_to(root)).encode() + b'\0' + f.read_bytes() + b'\0')
    return h.hexdigest()[:16]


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


# ---- answers ---------------------------------------------------------------------------------------------------------

BARRIER, LOCK, CHOSEN, CHANGED = threading.Barrier(len(RUNS)), threading.Lock(), {}, set()


def choose(i, trees):
    """[(tool, symbol)]: up to 300 symbols, half of them from files that differ from the main checkout, first some whose uses differ between the versions"""
    with LOCK:
        if i in CHOSEN:
            return CHOSEN[i]
        rnd, into = random.Random(SEED + i), {v: collections.defaultdict(set) for v in (O1, N1)}
        for v in into:
            for a, t, k, f, n in trees[v][i][1]:
                if k in USES and t.startswith(REPO + '/') and '::' in t and 'unresolved::' not in t and '#' not in t:
                    into[v][t].add((k, f, n))
        changed = CHANGED | {f'{REPO}/{s[1]}' for s in STEPS[:i]}
        halves = [[], []]
        for t in sorted(into[O1].keys() | into[N1].keys()):
            halves[t.split('::')[0] not in changed].append(t)
        for h in halves:
            rnd.shuffle(h)
            differ = [t for t in h if into[O1].get(t) != into[N1].get(t)][:SYMBOLS // 6]
            h[:] = differ + [t for t in h if t not in set(differ)]
        half = SYMBOLS // 2
        some = halves[0][:max(half, SYMBOLS - len(halves[1]))] + halves[1][:max(half, SYMBOLS - len(halves[0]))]
        called = lambda t: any(k == 'calls' for v in into for k, *_ in into[v].get(t, ()))
        CHOSEN[i] = [(tool, t) for t in some for tool in (TOOLS if called(t) else TOOLS[:1])]
        say(f'{NAMES[i]}: {len(some)} symbols chosen, {min(len(halves[0]), max(half, SYMBOLS - len(halves[1])))} of them from the {len(changed)} files that differ; {len(halves[0]) + len(halves[1])} have uses')
        return CHOSEN[i]


def places(text):
    """the places that an answer lists, how many it leaves out, whether it was cut, and which view it came from"""
    o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
    if 'error_code' in o:
        raise ValueError
    rows, view = o.get('edges') or [], re.search(r'"actual_view":\s*"([a-z_]+)', text)
    return ({(e.get('file_path') or (e.get('from') or e.get('from_id') or '').split('::')[0], int(e.get('line') or 0)) for e in rows},
            int(o.get('heuristic_suppressed') or o.get('text_matched_suppressed') or 0), bool(o.get('truncated')), view[1] if view else 'not said')


def ask(b, cwd, jobs):
    """{(tool, id): what places() gives, or the text that was no answer}"""
    out, todo, lock = {}, iter(jobs), threading.Lock()

    def work():
        m = Mcp(b, 'links-test', cwd, GORTEX_TOOLS='full')
        try:
            while True:
                with lock:
                    j = next(todo, None)
                if j is None:
                    return
                tool, i = j
                bad, text = m.tool(tool, {'id': i, 'max_bytes': 0, 'format': 'json', **({'depth': 1, 'limit': 5000} if tool == 'get_callers' else {'limit': 0})})
                try:
                    if bad:
                        raise ValueError
                    out[j] = places(text)
                except (ValueError, AttributeError, TypeError):
                    out[j] = text[:200]
        finally:
            m.close()
    threads = [threading.Thread(target=work, daemon=True) for _ in range(2)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return out


# ---- the two halves of a run -----------------------------------------------------------------------------------------

def follow(name, version, trees, rows):
    """the saves in a linked worktree, and after each of them the links and the files"""
    b, d = start(name.replace(' ', ''), version)
    root, out = b.repos / f'{REPO}-tree', trees[name]
    b.git(b.path(REPO), 'worktree', 'add', '-q', str(root), 'work')
    file, old, new = OWN
    text = (root / file).read_text()
    if text.count(old) != 1:
        raise Fail(f'{file}: the text of the first commit is there {text.count(old)} times')
    (root / file).write_text(text.replace(old, new))
    b.git(root, 'commit', '-qam', 'a commit of its own')
    with LOCK:
        CHANGED.update(f'{REPO}/{f}' for f in b.git(root, 'diff', '--name-only', 'main', 'work').splitlines())
    m, t, why = Mcp(b, 'links-test', root, GORTEX_TOOLS='core'), time.time(), 'not asked'
    while why:
        bad, text = m.tool('search_symbols', {'query': ASK, 'limit': 5}, 90)
        why = based(b, root) if not bad else text[:200]
        if why.startswith('active, ') and time.time() - t > 420:
            say(f'{name}: taken as it is after seven minutes: {why}')
            break
        if time.time() - t > 1500:
            raise Fail(f'{name}: the worktree is not ready after 1500 s: {why}')
        time.sleep(5)
    rest(d)
    say(f'{name}: the worktree is ready after {time.time() - t:.0f} s, {len(CHANGED)} files differ from the main checkout; {based(b, root) or "a layer over a finished base"}')

    def look(i):
        found, said = links(b, version, root)
        state = digest(root)
        if not (keep := b.d / 'states' / state).exists():
            shutil.copytree(root, keep, symlinks=True, ignore=shutil.ignore_patterns('.git', '.gortex'))
        out[i] = state, found
        say(f'{name}: {NAMES[i]}: {len(found)} links, {said}')
        if i in ASKED:
            BARRIER.wait(3600)   # the symbols are chosen from the links of two runs
            t = time.time()
            rows[name][i] = ask(b, root, choose(i, trees))
            say(f'{name}: {NAMES[i]}: {len(rows[name][i])} questions answered in {time.time() - t:.0f} s')
            rest(d)
    look(0)
    for i, (label, file, old, new) in enumerate(STEPS, 1):
        change(m, root, file, old, new)
        rest(d)
        look(i)
    b.git(root, 'commit', '-qam', 'the saves')
    rest(d)
    look(COMMITTED)
    time.sleep(60)
    rest(d)
    look(RESTED)
    m.close()
    d.stop()


def new_indexes(name, version, trees, fresh, fresh_rows):
    out = trees[name]
    for i, (state, _) in sorted(out.items()):
        if state not in fresh[name]:
            b, d = start(f'{name.replace(" ", "")}n{len(fresh[name])}', version, W / name.replace(' ', '') / 'states' / state)
            fresh[name][state] = links(b, version)[0]
            jobs = sorted({j for k in ASKED if out[k][0] == state for j in CHOSEN[k]})
            fresh_rows[name][state] = ask(b, b.path(REPO), jobs) if jobs else {}
            say(f'{name}: new index of the files "{NAMES[i]}": {len(fresh[name][state])} links, {len(jobs)} questions')
            d.stop()
            shutil.rmtree(b.d, ignore_errors=True)


# ---- the comparison --------------------------------------------------------------------------------------------------

cut = lambda x: x.split('/', 1)[-1] if x.startswith(REPO + '/') else x
kinds = lambda rows: dict(Counter(r[2] for r in rows).most_common())
TEXTS = {}


def source(state, file, line):
    f = W / O1.replace(' ', '') / 'states' / state / cut(file)
    if f not in TEXTS:
        TEXTS[f] = f.read_text(errors='replace').splitlines() if f.is_file() else []
    return TEXTS[f][line - 1].strip()[:130] if 0 < line <= len(TEXTS[f]) else ''


def expected(i):
    """(links that have to be there, links that must not be there) after this step, as (source, target, kind)"""
    i = min(i, SAVED)
    have = {(full(a), full(t), k) for a, k, t, steps in TRUTH if i in steps}
    return have, {(full(a), full(t), k) for a, k, t, steps in TRUTH} - have


def compare(tree, fresh, have=(), never=()):
    """tree and fresh: {run: set}. ({run of the new version: right ones that are missing}, {run: wrong ones that only it has}, {what a new index of the new version does differently})"""
    truth = lambda rows, wanted: {r for r in rows if wanted and r[:3] in wanted}
    noise, both = tree[O1] ^ tree[O2], tree[O1] & tree[O2]
    right, index = both & fresh[O1] & fresh[O2] | truth(both, have), fresh[N1] | fresh[N2]
    missing, more = {}, {}
    for v in (N1, N2):
        missing[v] = {r for r in right - tree[v] if r in index or r[:3] in have}
        more[v] = (tree[v] - index - fresh[O1] - fresh[O2] | truth(tree[v], never)) - tree[O1] - tree[O2] - noise
    return missing, more, {'lost': right - index - tree[N1], 'new': (fresh[N1] & fresh[N2]) - fresh[O1] - fresh[O2]}


def test_compare():
    """the comparison has to find a missing link, a wrong link, and nothing where nothing is"""
    x, y, z = (('a', 'b', 'calls', 'f', n) for n in (1, 2, 3))
    same = {v: {x, y} for v in RUNS}
    nothing = {N1: set(), N2: set()}
    assert compare(same, same)[:2] == (nothing, nothing)
    assert compare({**same, N2: {x}}, same)[:2] == ({N1: set(), N2: {y}}, nothing)
    assert compare({**same, N1: {x, y, z}}, same)[:2] == (nothing, {N1: {z}, N2: set()})
    assert compare({**same, O1: {x}, N1: {x}}, same)[0] == nothing
    assert compare({**same, N1: {x}}, {**same, N1: {x}, N2: {x}})[:2] == (nothing, nothing)
    assert compare({**same, N1: {x}}, {**same, N1: {x}, N2: {x}}, {y[:3]})[0][N1] == {y}
    assert compare({v: {x} for v in RUNS} | {N1: {x, y}}, same, (), {('a', 'b', 'calls')})[1][N1] == {y}


def test_causes():
    """every way has to run once"""
    print('the test of the list:')
    a = f'{REPO}/a.x::f'
    some = {(a, t, 'calls', 'f', n) for n, t in enumerate(('unresolved::*.g', f'{REPO}/b.x::T.h', 'stdlib::k', f'{REPO}/b.x::l', f'{REPO}/b.x::m', f'{REPO}/b.x::o'))}
    other = [(a, f'{REPO}/b.x::g', 'calls', 'f', 0), (a, f'{REPO}/b.x::T.h', 'references', 'f', 1), ('b', 'stdlib::k', 'calls', 'f', 2), (a, f'{REPO}/b.x::l', 'calls', 'f', 9), (a, 'unresolved::z', 'calls', 'f', 4)]
    causes('test', '', some, other, 'old')


def show(title, state, rows, tree, most=10):
    """up to ten of each kind, with the line of the source and what the other side has at that place"""
    if not rows:
        return
    known = ORIGIN["old" if "MISSING" in title or "does not have" in title else "new"]
    print(f'   {title}: {len(rows)} {kinds(rows)}, marks {dict(Counter(known.get(r, "") or "no mark" for r in rows))}')
    groups, there = collections.defaultdict(list), collections.defaultdict(list)
    for r in rows:
        groups[r[2]].append(r)
    where = {(r[2], r[3], r[4]) for r in rows}
    for r in tree:
        if (r[2], r[3], r[4]) in where:
            there[r[2], r[3], r[4]].append(cut(r[1]))
    rnd = random.Random(SEED)
    for k, g in sorted(groups.items(), key=lambda x: -len(x[1])):
        g.sort(key=lambda r: (r[3], r[4], r[0], r[1]))
        own = [r for r in g if 'pcheck' in r[0]][:most // 2]
        for r in own + rnd.sample([r for r in g if r not in own], min(most - len(own), len(g) - len(own))):
            print(f'      {k} {cut(r[3])}:{r[4]} {cut(r[0])} -> {cut(r[1])} [{known.get(r, "") or "no mark"}] | {source(state, r[3], r[4])} | other side: {there[r[2], r[3], r[4]][:3]}')
    sys.stdout.flush()


def sort_of(t):
    return 'open' if 'unresolved::' in t else 'own' if t.startswith(REPO + '/') else 'outside: ' + t.split('::')[0][:20]


def causes(title, state, some, other, version):
    """why links of one version are not in the other one, by kind and target: how many, and some of each with their line of the source"""
    at, line, place, near = (collections.defaultdict(list) for _ in range(4))
    for a, t, k, f, n in other:
        at[a, k, f, n].append(t)
        line[t, k, f, n].append(a)
        place[a, t, f, n].append(k)
        near[a, t, k, f].append(n)
    last, groups = lambda x: re.split(r'::|[./#]', x)[-1], collections.defaultdict(list)
    for r in some:
        a, t, k, f, n = r
        there = at.get((a, k, f, n), [])
        same = [x for x in there if last(x) == last(t)]
        if place.get((a, t, f, n)):
            why, look = 'the same link has another kind', place[a, t, f, n]
        elif line.get((t, k, f, n)):
            why, look = 'the same link has another source', line[t, k, f, n]
        elif near.get((a, t, k, f)):
            why, look = 'the same link is on another line', near[a, t, k, f]
        elif same:
            why, look = f'the target is {sort_of(same[0])} there, with the same name', same
        elif there:
            why, look = f'the target is {sort_of(there[0])} there, with another name', there
        else:
            why, look = 'no such link there', []
        groups[k, sort_of(t), why].append((r, look))
    print(f'INDEX {LANGUAGE}, {title}: {len(some)}')
    rnd = random.Random(SEED)
    for key, g in sorted(groups.items(), key=lambda x: -len(x[1]))[:40]:
        marks = Counter(ORIGIN[version].get(r, '') or 'no mark' for r, _ in g)
        print(f'INDEX {LANGUAGE}, {title} | {key[0]}, target {key[1]}: {key[2]}: {len(g)}; {dict(marks.most_common(4))}')
        g.sort(key=lambda x: (x[0][3], x[0][4], x[0][0], x[0][1]))
        for r, look in rnd.sample(g, min(6, len(g))):
            print(f'      {cut(r[3])}:{r[4]} {cut(r[0])} -> {cut(r[1])} | {source(state, r[3], r[4])} | there: {[cut(x) if isinstance(x, str) else x for x in look[:3]]}')
    if len(groups) > 40:
        print(f'INDEX {LANGUAGE}, {title}: {len(groups) - 40} more groups with {sum(sorted(map(len, groups.values()))[:-40])} links')
    sys.stdout.flush()


def report_index(state, new):
    """a new index of both versions, side by side"""
    old_only, new_only = (new[O1] & new[O2]) - new[N1] - new[N2], (new[N1] & new[N2]) - new[O1] - new[O2]
    print(f'RESULT {LANGUAGE}, new index of the first state, only a list: {len(new[O1])} links with the old version, {len(new[N1])} with the new one; {len(new[O1] & new[N1])} are the same; only in the old one {len(old_only)} {kinds(old_only)}; only in the new one {len(new_only)} {kinds(new_only)}')
    causes('only in the new index of the old version', state, old_only, new[N1], 'old')
    causes('only in the new index of the new version', state, new_only, new[O1], 'new')


def report_links(i, state, tree, new, seen):
    name = NAMES[i]
    for v in RUNS:
        print(f'WORKTREE {LANGUAGE}, {name} | {v}: {len(tree[v])} links, new index {len(new[v])}; missing {len(new[v] - tree[v])} {kinds(new[v] - tree[v])}, too many {len(tree[v] - new[v])} {kinds(tree[v] - new[v])}')
    far = max(len(tree[v] ^ new[v]) / max(1, len(new[v])) for v in (O1, N1))
    if min(len(new[O1]), len(new[N1])) < 1000 or far > .5:
        print(f'RESULT {LANGUAGE}, {name}, links: BAD, no comparison: {len(new[O1])} and {len(new[N1])} links in a new index, up to {far:.0%} of them different in the worktree')
        return False
    print(f'   between two runs of the old version: {len(tree[O1] ^ tree[O2])} in the worktree, {len(new[O1] ^ new[O2])} in the new index; of the new version: {len(tree[N1] ^ tree[N2])} and {len(new[N1] ^ new[N2])}; '
          f'{len(new[O1] & new[N1])} links are the same in a new index of both versions, {len(new[O1] - new[N1])} only in the old one, {len(new[N1] - new[O1])} only in the new one')
    have, never = expected(i)
    for v in RUNS:
        for where, rows in (('worktree', tree[v]), ('new index', new[v])):
            there = {r[:3] for r in rows}
            tail = lambda x: x.rsplit('/', 1)[-1]
            off = [f'missing {k} {tail(a)} -> {tail(t)}' for a, t, k in sorted(have - there)] + [f'wrong {k} {tail(a)} -> {tail(t)}' for a, t, k in sorted(never & there)]
            print(f'EXPECTED {LANGUAGE}, {name} | {v}, {where}: {len(have) + len(never) - len(off)} of {len(have) + len(never)}', *off, sep='\n      ' if off else '')
    missing, more, other = compare(tree, new, have, never)
    for v, w in ((N1, O1), (N2, O2)):
        if v == N1 or missing[v] != missing[N1] or more[v] != more[N1]:
            show(f'MISSING in {v}, right in the old version', state, missing[v], tree[v])
            show(f'WRONG only in {v}', state, more[v], tree[w])
    for what, title in (('lost', 'NEW INDEX of the new version does not have, right in the old one'), ('new', 'NEW INDEX of the new version has, the old one does not')):
        some = {r for r in other[what] if (what, *r[:4]) not in seen}
        show(title + (' (only those not listed above)' if i else ''), state, some, new[N1 if what == 'lost' else O1], 5)
        seen |= {(what, *r[:4]) for r in other[what]}
    a, z = max(map(len, missing.values())), max(map(len, more.values()))
    print(f'RESULT {LANGUAGE}, {name}, links: right ones that the old version has and the new one does not: {a}, wrong ones that only the new version has: {z}: {"FAIL" if a or z else "PASS"} | in a new index: {len(other["lost"])} right ones of the old version not in the new one, {len(other["new"])} only in the new one', flush=True)
    return not a and not z


def report_rows(i, state, rows, fresh_rows, tree):
    good = True
    for tool in TOOLS:
        jobs = [j for j in CHOSEN[i] if j[0] == tool]
        tree_rows, new_rows, mute, listed, hidden, cut_off, views = {}, {}, Counter(), Counter(), Counter(), Counter(), Counter()
        for v in RUNS:
            for where, answers, into in (('worktree', rows[v][i], tree_rows), ('new index', fresh_rows[v][state], new_rows)):
                into[v] = set()
                for j in jobs:
                    x = answers.get(j, 'not asked')
                    if isinstance(x, str):
                        mute[v, where, re.sub(r'[^ ]*/[^ ]*', '...', x)[:70]] += 1
                        continue
                    into[v] |= {(j[1], '', tool, f, n) for f, n in x[0]}
                    listed[v, where] += len(x[0])
                    hidden[v, where] += x[1]
                    cut_off[v, where] += x[2]
                    if where == 'worktree':
                        views[v, x[3]] += 1
        missing, more, other = compare(tree_rows, new_rows)
        print(f'ANSWERS {LANGUAGE}, {NAMES[i]}, {tool}: {len(jobs)} symbols; places: {dict((" ".join(k), n) for k, n in listed.items())}; left out as uncertain: {dict((" ".join(k), n) for k, n in hidden.items() if n)}; '
              f'cut: {sum(cut_off.values())}; view: {dict((" ".join(k), n) for k, n in views.items())}; no answer: {dict((" ".join(k), n) for k, n in mute.most_common(8))}')
        for title, some in ((f'MISSING in {N1}, right in the old version', missing[N1]), (f'WRONG only in {N1}', more[N1]), (f'MISSING in {N2} only', missing[N2] - missing[N1]), (f'WRONG in {N2} only', more[N2] - more[N1]),
                            ('NEW INDEX of the new version does not list, right in the old one', other['lost']), ('NEW INDEX of the new version lists, the old one does not', other['new'])):
            if some:
                print(f'   {title}: {len(some)} places of {len({r[0] for r in some})} symbols')
                at = collections.defaultdict(set)
                for r in tree[N1]:
                    if r[2] in USES:
                        at[r[3], r[4]].add(f'{r[2]} {cut(r[1])}')
                for r in random.Random(SEED).sample(sorted(some), min(10, len(some))):
                    print(f'      {cut(r[3])}:{r[4]} for {cut(r[0])} | {source(state, r[3], r[4])} | links of the new version there: {sorted(at[r[3], r[4]])[:4]}')
        a, z = max(map(len, missing.values())), max(map(len, more.values()))
        bad = len(jobs) < (10 if SMALL else 100) or any(n > len(jobs) / 4 for n in mute.values()) or any(cut_off.values())
        good = good and not a and not z and not bad
        print(f'RESULT {LANGUAGE}, {NAMES[i]}, {tool} for {len(jobs)} symbols: right places that the old version lists and the new one does not: {a}, wrong ones that only the new version lists: {z}: {"BAD, too few answers" if bad else "FAIL" if a or z else "PASS"} | '
              f'in a new index: {len(other["lost"])} of the old version not listed by the new one, {len(other["new"])} only by the new one', flush=True)
    return good


def report(trees, rows, fresh, fresh_rows):
    good, seen = True, set()
    for i, name in enumerate(NAMES):
        states = {trees[v][i][0] for v in RUNS}
        if len(states) != 1:
            print(f'RESULT {LANGUAGE}, {name}: BAD, the runs do not have the same files')
            return False
        state = states.pop()
        print(f'\n===== {LANGUAGE}, {name}')
        tree = {v: trees[v][i][1] for v in RUNS}
        if i == 0:
            report_index(state, {v: fresh[v][state] for v in RUNS})
        good = report_links(i, state, tree, {v: fresh[v][state] for v in RUNS}, seen) and good
        if i in ASKED:
            good = report_rows(i, state, rows, fresh_rows, tree) and good
    return good


def side(name, version, trees, rows, fresh, fresh_rows, wrong):
    try:
        follow(name, version, trees, rows)
        new_indexes(name, version, trees, fresh, fresh_rows)
    except Exception as e:
        wrong.append(f'{name}: {type(e).__name__}: {str(e)[:900]}')
        print(''.join(traceback.format_exception(e))[-1800:], flush=True)


def main():
    test_compare()
    test_causes()
    trees, rows, fresh, fresh_rows = ({v: {} for v in RUNS} for _ in range(4))
    wrong = []
    threads = [threading.Thread(target=side, args=(v, version, trees, rows, fresh, fresh_rows, wrong), daemon=True) for v, version in RUNS.items()]
    for t in threads:
        t.start()
        time.sleep(1)
    while any(t.is_alive() for t in threads) and not wrong:
        time.sleep(1)
    if wrong:
        time.sleep(2)
        print(f'RESULT {LANGUAGE}: BAD, no comparison:', *wrong, sep='\n   ', flush=True)
        return False
    good = report(trees, rows, fresh, fresh_rows)
    print(f'RESULT {LANGUAGE}: {"PASS" if good else "FAIL"}, all {len(NAMES)} states compared', flush=True)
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
END_OF_LINKS

step "the whole path with one save"
SHORT=1 python3 $U/t/links.py > $U/short.txt 2>&1
grep -q '^RESULT .*all 4 states compared' $U/short.txt || { tail -80 $U/short.txt | cut -c1-900; fail "the short path is not complete"; }
grep -E '^(RESULT|WORKTREE|EXPECTED|ANSWERS)' $U/short.txt | cut -c1-600 | sed "s/^/short path: /"
rm -rf $U/old1 $U/old2 $U/new1 $U/new2

step "all saves"
python3 $U/t/links.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary"; grep -E '^RESULT' $U/out.txt
step "end, code $rc"
exit $rc
