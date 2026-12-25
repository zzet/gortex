#!/bin/bash
# Why does a new index of the same files have a few calls bound by their name alone in one run, and open in another? And how many are there, in the old
# version and in the new one? "new" is the commit below this branch's own one. Both are built here, in the same way.
# The resolver reads the open links in pages. A name is looked up in the folders that the calling file imports, and that list is made once per page. If a
# page ends between the imports of a file and its calls, the calls see where the imports lead; otherwise a relative import is still open and leads nowhere.
# So each version is built three times: as it is, with small pages (1,024 links) and with one page for everything. Nothing else differs.
# For the files of two commits of a Go project (part 1), a Python project (part 2) and a TypeScript project (part 3) every build makes new indexes, each with
# a home of its own: three with the version as it is, one with small pages, two with one page. A link that a run has and both runs with one page do not have
# is a link of a page's end. Printed for each run: how many, in which files, to which targets, how they are marked, and whether find_usages lists them.
# This is a count, there is no limit to keep: PASS means that everything was counted.
set -uo pipefail
OLD=v0.64.14   # a tag or a full commit
MINUTES=${MINUTES:-60}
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

step "build both commits, three times each"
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
  build() {
    (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$number -X main.commit=${2:0:9}" -o $U/bin/$3/gortex ./cmd/gortex/) || fail "the build of $3 failed"
    cp $U/bin/$1/linkdump $U/bin/$3/linkdump 2> /dev/null
    echo "$3: $(HOME=$U/t $U/bin/$3/gortex version 2>&1 | head -1), built from $2, sha256 $(sha256sum < $U/bin/$3/gortex | cut -c1-16)"
  }
  (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w" -o $U/bin/$1/linkdump ./cmd/linkdump/) || fail "the build of the reader of $1 failed"
  build $1 $2 $1
  r=$U/w/$1/internal/resolver/resolver.go
  [ "$(grep -c 'resolvePendingScanPageRows = 16 \* 1024' $r) $(grep -c 'resolvePendingPageBytes    = 16 << 20' $r) $(grep -c 's.legacy.nextPage(resolvePendingPageRows,' $r)" = "1 1 1" ] || fail "the page size is written in another way in $1"
  cp $r $U/t/resolver.go.$1
  for p in "small 1024 16<<20" "one 1<<24 1<<30"; do
    set -- $1 $2 $p; mkdir -p $U/bin/$1-$3
    sed "s/resolvePendingScanPageRows = 16 \* 1024/resolvePendingScanPageRows = $4/; s/resolvePendingPageBytes    = 16 << 20/resolvePendingPageBytes    = $5/; s/s.legacy.nextPage(resolvePendingPageRows,/s.legacy.nextPage(resolvePendingScanPageRows,/" $U/t/resolver.go.$1 > $r
    (cd $U/w/$1 && git diff --stat -- internal/resolver/resolver.go | tail -1)
    build $1 $2 $1-$3
  done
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

cat > $U/t/guess.py <<'END_OF_GUESS'
"""What is said at the top of the script."""
import traceback
from concurrent.futures import ThreadPoolExecutor
from lib import *

PART = os.environ['PART']
REPO, LANGUAGE = {'1': ('zap', 'Go'), '2': ('click', 'Python'), '3': ('hono', 'TypeScript')}[PART]
VERSIONS = ('old', 'new')
RUNS = [('one', 1), ('one', 2), ('as it is', 1), ('as it is', 2), ('as it is', 3), ('small', 1)]
FILES = {'main': 'the older commit', 'work': 'the newer commit'}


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


POOL, ORIGIN = {}, collections.defaultdict(dict)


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


def places(text):
    """the places that an answer lists, how many it leaves out, whether it was cut, and which view it came from"""
    o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
    if 'error_code' in o:
        raise ValueError
    rows, view = o.get('edges') or [], re.search(r'"actual_view":\s*"([a-z_]+)', text)
    return ({(e.get('file_path') or (e.get('from') or e.get('from_id') or '').split('::')[0], int(e.get('line') or 0)) for e in rows},
            int(o.get('heuristic_suppressed') or o.get('text_matched_suppressed') or 0), bool(o.get('truncated')), view[1] if view else 'not said')



cut = lambda x: x.split('/', 1)[-1] if x.startswith(REPO + '/') else x
name_of = lambda t: re.split(r'::|\.|/|\*', t.split('@')[0])[-1]
is_open = lambda t: 'unresolved::' in t
TEXTS = {}


def source(files, file, line):
    f = W / 'files' / files / cut(file)
    if f not in TEXTS:
        TEXTS[f] = f.read_text(errors='replace').splitlines() if f.is_file() else []
    return TEXTS[f][line - 1].strip()[:110] if 0 < line <= len(TEXTS[f]) else ''


def sort_of(row, there):
    """what the runs with one page have instead of this link; there = {(source, file, line): targets}"""
    a, t, k, f, n = row
    others = [x for x in there.get((a, f, n), ()) if name_of(x) == name_of(t)]
    mine = 'open' if is_open(t) else 'bound'
    if not others:
        return f'{mine}, nothing there with one page'
    return f'{mine}, with one page ' + ('open' if any(map(is_open, others)) else 'bound to another target')


def test_sort_of():
    there = {('a', 'f', 1): {'unresolved::*.json', 'r/x.ts::A.text'}}
    assert sort_of(('a', 'r/q.ts::H.json', 'calls', 'f', 1), there) == 'bound, with one page open'
    assert sort_of(('a', 'r/q.ts::H.text', 'calls', 'f', 1), there) == 'bound, with one page bound to another target'
    assert sort_of(('a', 'unresolved::*.nope', 'calls', 'f', 1), there) == 'open, nothing there with one page'


def make(files, version, pages, n):
    """the links of a new index, how the passes began, and the answers of the first run"""
    build = version if pages == 'as it is' else f'{version}-{pages}'
    b, d = start(f'{files}-{build}-{n}', build, None if files == 'main' else W / 'files' / files)
    try:
        found = links(b, build)[0]
        begun = [(j.get('pending'), j.get('first_page')) for _, m, j in d.events() if m == 'resolver: pass start']
        say(f'{files}, {build}, run {n}: {len(found)} links; passes over the open links: {len(begun)}, the largest (links, first page) {max(begun, key=lambda x: x[0] or 0) if begun else "not said"}')
        rows = {}
        if (pages, n) == ('as it is', 1):
            without = SETS[files, version, 'one', 1] | SETS[files, version, 'one', 2]
            most = Counter(t for a, t, k, f, i in found - without if k == 'calls' and t.startswith(REPO + '/') and not is_open(t)).most_common(4)
            m = Mcp(b, 'guess-test', b.path(REPO), GORTEX_TOOLS='full')
            for t, _ in most:
                for tier in ('', 'text_matched'):
                    bad, text = m.tool('find_usages', {'id': t, 'max_bytes': 0, 'format': 'json', 'limit': 0, **({'min_tier': tier} if tier else {})})
                    try:
                        listed, hidden = places(text)[:2]
                        rows[t, tier] = {(cut(f), i) for f, i in listed}, hidden
                    except (ValueError, AttributeError, TypeError):
                        rows[t, tier] = set(), f'no answer: {text[:150]}'
            m.close()
        return found, rows
    finally:
        d.stop()
        shutil.rmtree(b.d, ignore_errors=True)


SETS, ROWS = {}, {}


def report(files, version):
    first, second = (SETS[files, version, 'one', n] for n in (1, 2))
    without, there = first | second, collections.defaultdict(set)
    for a, t, k, f, n in without:
        there[a, f, n].add(t)
    label = f'{LANGUAGE}, {FILES[files]}, {version}'
    print(f'RESULT {label}: two runs with one page: {len(first)} and {len(second)} links, {len(first ^ second)} in only one of them')
    again = [SETS[files, version, 'as it is', n] for n in (1, 2, 3)]
    print(f'RESULT {label}: runs as it is: {len(again[0] ^ again[1])}, {len(again[0] ^ again[2])} and {len(again[1] ^ again[2])} links in only one of two')
    for pages, n in RUNS[2:]:
        found = SETS[files, version, pages, n]
        more, less = found - without, (first & second) - found
        guesses = [r for r in more if r[2] in ('calls', 'references', 'reads', 'writes') and r[1].startswith(REPO + '/') and not is_open(r[1])]
        origin = ORIGIN[version if pages == 'as it is' else f'{version}-{pages}']
        print(f'RESULT {label}, {pages}, run {n}: {len(more)} links that are not there with one page, {len(less)} missing; {len(guesses)} of them bound to a target of the project, '
              f'in {len({r[3] for r in guesses})} files, marks {dict(Counter(origin.get(r) or "none" for r in guesses))}')
        print('   kinds', dict(Counter(r[2] for r in more).most_common()), '| sorts', dict(Counter(sort_of(r, there) for r in more).most_common()))
        print('   files', dict(Counter(cut(r[3]) for r in guesses).most_common(12)))
        print('   targets', dict(Counter(cut(r[1]) for r in guesses).most_common(12)))
        for a, t, k, f, i in sorted(guesses, key=lambda r: hashlib.sha256(repr(r).encode()).digest())[:12 if n == 1 else 0]:
            print(f'      {k} {cut(f)}:{i} -> {cut(t)} [{origin.get((a, t, k, f, i)) or "none"}] | {source(files, f, i)} | with one page: {sorted(cut(x) for x in there.get((a, f, i), ()) if name_of(x) == name_of(t))[:3]}')
        if (pages, n) == ('as it is', 1):
            for (t, tier), (listed, hidden) in ROWS[files, version].items():
                want = {(cut(r[3]), r[4]) for r in guesses if r[1] == t}
                print(f'   ANSWER {label}, find_usages {cut(t)}, {"with uncertain ones" if tier else "as asked normally"}: lists {len(want & listed)} of these {len(want)} places, {len(listed)} in all, left out as uncertain: {hidden}')
    sys.stdout.flush()


def main():
    test_sort_of()
    (W / 'files').mkdir(exist_ok=True)
    for files in FILES:
        subprocess.run(['git', 'clone', '-q', '-b', files, str(SRC / REPO), str(W / 'files' / files)], check=True)
        shutil.rmtree(W / 'files' / files / '.git')
    for files in FILES:
        for part in (RUNS[:2], RUNS[2:]):   # the answers need the runs with one page
            with ThreadPoolExecutor(4) as pool:
                jobs = {}
                for pages, n in part:
                    for version in VERSIONS:
                        jobs[files, version, pages, n] = pool.submit(make, files, version, pages, n)
                        time.sleep(.5)
                for key, job in jobs.items():
                    SETS[key], rows = job.result()
                    if rows or key[2:] == ('as it is', 1):
                        ROWS[key[:2]] = rows
        print(f'\n===== {LANGUAGE}, {FILES[files]}')
        for version in VERSIONS:
            report(files, version)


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
    print(f'RESULT {LANGUAGE}: PASS, everything counted', flush=True)
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT {LANGUAGE}: BAD, {type(e).__name__}: {str(e)[:600]}', flush=True)
quit_all()
sys.exit(0 if good else 1)
END_OF_GUESS

step "new indexes"
python3 $U/t/guess.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary"; grep -E '^(RESULT|   ANSWER)' $U/out.txt
step "end, code $rc"
exit $rc
