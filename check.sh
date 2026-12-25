#!/bin/bash
# What does find_usages list for the members of a TypeScript project (hono v4.6.0), in the old version and in the new one, which also counts open reads and writes, and how much of it is right?
# "new" is the commit below this branch's own one. Both versions are built here in the same way.
# What is right comes from the TypeScript compiler: for every `a.b` in the project's TypeScript files it says which declaration b belongs to. If that is a
# member of a class, an interface or a type of the project, the place is a right one for that member. Its role is call, write or read.
# Both versions index the files twice, each time with a home of its own. Every member with a right place is asked with find_usages and the default settings.
# Printed: how many right places are listed, for each role; what happened to the others (open and counted as a name-only candidate, open and not counted,
# bound to something else, bound but left out, no link at all); and all numbers for three members of the project's central class.
# This is a count, there is no limit to keep: PASS means that everything was counted.
set -uo pipefail
OLD=v0.64.14   # a tag or a full commit
MINUTES=${MINUTES:-40}
export UP_END=$(($(date +%s) + MINUTES * 60))
fail() { echo "RESULT: FAIL, $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"
go version; python3 -c 'import sqlite3, sys; print("python", sys.version.split()[0], "sqlite", sqlite3.sqlite_version)'
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin $U/src $U/w

step "the project, and what the compiler says about it"
node --version || fail "no node"
git clone -q https://github.com/honojs/hono $U/src/hono 2> /dev/null || fail "no clone"
(cd $U/src/hono && git checkout -q -B work 73ff6c0e82d66468e28ed439481220f56ab03882) || fail "no commit"
git clone -q -b work $U/src/hono $U/typed || fail "no second clone"
(cd $U/typed && timeout 600 npx -y yarn@1.22.22 install --frozen-lockfile --ignore-scripts --ignore-engines --non-interactive > $U/yarn.txt 2>&1) || { tail -5 $U/yarn.txt; fail "no packages for the compiler"; }
cat > $U/t/truth.js <<'END_OF_JS'
// prints one line for every `a.b` whose b is declared in the project: its name, role, file, lines (of the name, of the whole expression) and declarations
const fs = require('fs')
const path = require('path')
const root = fs.realpathSync(process.argv[2])
const ts = require(path.join(root, 'node_modules/typescript'))
const files = fs.readFileSync(process.argv[3], 'utf8').split('\n').filter((f) => /\.(ts|tsx|mts|cts)$/.test(f) && !/\.d\.ts$/.test(f)).map((f) => path.join(root, f))
const config = ts.readConfigFile(path.join(root, 'tsconfig.json'), ts.sys.readFile)
const options = ts.parseJsonConfigFileContent(config.config, ts.sys, root).options
Object.assign(options, { noEmit: true, skipLibCheck: true, composite: false, incremental: false, declaration: false })
const program = ts.createProgram(files, options)
const checker = program.getTypeChecker()
const own = (f) => f.startsWith(root + '/') && !f.includes('/node_modules/')
const lineOf = (source, at) => source.getLineAndCharacterOfPosition(at).line + 1
const ownerOf = (d) => {
  if (ts.isParameter(d)) return d.parent.parent.name ? d.parent.parent.name.text : ''
  for (let p = d.parent; p; p = p.parent) {
    if ((ts.isClassLike(p) || ts.isInterfaceDeclaration(p)) && p.name) return p.name.text
    if (ts.isTypeAliasDeclaration(p)) return p.name.text
    if (ts.isSourceFile(p) || ts.isFunctionLike(p)) return ''
  }
  return ''
}
const roleOf = (node) => {
  let n = node
  while (ts.isParenthesizedExpression(n.parent) || ts.isNonNullExpression(n.parent)) n = n.parent
  const p = n.parent
  if ((ts.isCallExpression(p) || ts.isNewExpression(p)) && p.expression === n) return 'call'
  if (ts.isTaggedTemplateExpression(p) && p.tag === n) return 'call'
  if (ts.isBinaryExpression(p) && p.left === n && p.operatorToken.kind >= ts.SyntaxKind.FirstAssignment && p.operatorToken.kind <= ts.SyntaxKind.LastAssignment) return 'write'
  if (ts.isPrefixUnaryExpression(p) || ts.isPostfixUnaryExpression(p)) {
    if (p.operator === ts.SyntaxKind.PlusPlusToken || p.operator === ts.SyntaxKind.MinusMinusToken) return 'write'
  }
  return 'read'
}
let all = 0, open = 0
for (const source of program.getSourceFiles()) {
  if (!own(source.fileName) || source.isDeclarationFile) continue
  const visit = (node) => {
    if (ts.isPropertyAccessExpression(node)) {
      all++
      let symbol = checker.getSymbolAtLocation(node.name)
      if (symbol && symbol.flags & ts.SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol)
      if (!symbol || !symbol.declarations) open++
      const declared = ((symbol && symbol.declarations) || []).filter((d) => own(d.getSourceFile().fileName))
      if (declared.length) {
        console.log(JSON.stringify({
          name: node.name.text, role: roleOf(node), file: path.relative(root, source.fileName),
          line: lineOf(source, node.name.getStart(source)), start: lineOf(source, node.getStart(source)),
          declared: declared.map((d) => [path.relative(root, d.getSourceFile().fileName), ownerOf(d)]),
        }))
      }
    }
    ts.forEachChild(node, visit)
  }
  visit(source)
}
console.error(`typescript ${ts.version}: ${files.length} files, ${all} places of the form a.b, ${open} without a known declaration`)
END_OF_JS
(cd $U/typed && git ls-files > $U/list.txt && node $U/t/truth.js $U/typed $U/list.txt > $U/truth.jsonl) || fail "the compiler did not answer"
echo "$(wc -l < $U/truth.jsonl) places lead to a declaration in the project"
[ "$(wc -l < $U/truth.jsonl)" -gt 500 ] || fail "too few places, the types were not found"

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
  build() {
    (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$number -X main.commit=${2:0:9}" -o $U/bin/$3/gortex ./cmd/gortex/) || fail "the build of $3 failed"
    cp $U/bin/$1/linkdump $U/bin/$3/linkdump 2> /dev/null
    echo "$3: $(HOME=$U/t $U/bin/$3/gortex version 2>&1 | head -1), built from $2, sha256 $(sha256sum < $U/bin/$3/gortex | cut -c1-16)"
  }
  (cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w" -o $U/bin/$1/linkdump ./cmd/linkdump/) || fail "the build of the reader of $1 failed"
  build $1 $2 $1
done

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

cat > $U/t/reads.py <<'END_OF_READS'
"""What is said at the top of the script."""
import traceback
from concurrent.futures import ThreadPoolExecutor
from lib import *

REPO = 'hono'
VERSIONS, RUNS = ('old', 'new'), (1, 2)
MAIN = [f'{REPO}/src/context.ts::Context.{x}' for x in ('req', 'res', 'json')]
ROLES = ('read', 'write', 'call')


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
plain = lambda t: re.sub(r'@\d+', '', t)
is_test = lambda f: bool(re.search(r'\.test\.|\.spec\.|^runtime_tests/|^benchmarks/', f))
TEXTS = {}


def source(file, line):
    if file not in TEXTS:
        TEXTS[file] = (SRC / REPO / file).read_text(errors='replace').splitlines()
    return TEXTS[file][line - 1].strip()[:120] if 0 < line <= len(TEXTS[file]) else ''


def read_truth():
    """{member: {(file, line of the name): (role, first line of the expression)}}; a line with several places of one member keeps the first role of ROLES"""
    truth = collections.defaultdict(dict)
    for o in map(json.loads, (W / 'truth.jsonl').read_text().splitlines()):
        for file, owner in {tuple(d) for d in o['declared']}:
            target = f"{REPO}/{file}::{owner + '.' if owner else ''}{o['name']}"
            place, role = (o['file'], o['line']), o['role']
            known = truth[target].get(place)
            if not known or ROLES.index(role) < ROLES.index(known[0]):
                truth[target][place] = role, o['start']
    return truth


def fields(text):
    """what the answer says besides its rows"""
    o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
    return {k: v for k, v in o.items() if k not in ('edges', 'nodes', 'id', 'groups') and len(json.dumps(v)) < 300}


def make(version, n):
    """the links of a new index, and what find_usages lists for every member that has a right place"""
    b, d = start(f'{version}-{n}', version)
    try:
        found = links(b, version)[0]
        known = collections.defaultdict(set)
        for a, t, k, f, i in found:
            for x in (a, t):
                if x.startswith(REPO + '/') and not is_open(x):
                    known[plain(x)].add(x)
        m, rows, said = Mcp(b, 'reads-test', b.path(REPO), GORTEX_TOOLS='full'), {}, {}
        for target in sorted(TRUTH):
            for x in sorted(known.get(target, ())):
                bad, text = m.tool('find_usages', {'id': x, 'max_bytes': 0, 'format': 'json', 'limit': 0})
                try:
                    rows.setdefault(target, set()).update((cut(f), i) for f, i in places(text)[0])
                except (ValueError, AttributeError, TypeError):
                    said[x, 'no answer'] = text[:200]
        for target in MAIN:
            for x in sorted(known.get(target, ())):
                for title, more in (('only the name is given', {}), ('uncertain ones too', {'min_tier': 'text_matched', 'limit': 0, 'max_bytes': 0})):
                    bad, text = m.tool('find_usages', {'id': x, 'format': 'json', **more})
                    try:
                        said[x, title] = {(cut(f), i) for f, i in places(text)[0]}, fields(text)
                    except (ValueError, AttributeError, TypeError):
                        said[x, title] = set(), {'no answer': text[:300]}
                bad, text = m.tool('find_usages', {'id': x})
                said[x, 'as text'] = text[:200] + ' ... ' + text[-300:]
        m.close()
        say(f'{version}, run {n}: {len(found)} links, {len(known)} symbols, {len(rows)} of {len(TRUTH)} members answered')
        return found, rows, said, {t for t in TRUTH if t in known}
    finally:
        d.stop()
        shutil.rmtree(b.d, ignore_errors=True)


COUNTED = {"old": {"calls", "references"}, "new": {"calls", "references", "reads", "writes"}}
def fate(target, place, start_line, at, version="old"):
    """what the links say about a right place that is not listed; the new version counts open reads and writes as well"""
    here = at.get(place, []) + (at.get((place[0], start_line), []) if start_line != place[1] else [])
    name = name_of(target)
    if any(plain(t) == target for t, k in here):
        return 'bound, but left out of the answer'
    kinds = {k for t, k in here if is_open(t) and name_of(t) == name}
    if kinds & COUNTED[version]:
        return 'open, counted as a candidate'
    if kinds:
        return 'open, not counted (' + ', '.join(sorted(kinds)) + ')'
    if any(name_of(t) == name for t, k in here):
        return 'bound to something else of that name'
    return 'no link at all'


def right_ones(places_of, rows):
    """the right places that are among the listed ones"""
    return {p for p, (role, first) in places_of.items() if p in rows or (p[0], first) in rows}


def wrong_ones(places_of, rows):
    okay = set(places_of) | {(p[0], first) for p, (role, first) in places_of.items()}
    return rows - okay


def test_helpers():
    where = {('a.ts', 3): ('read', 2), ('a.ts', 9): ('call', 9)}
    assert right_ones(where, {('a.ts', 2), ('b.ts', 9)}) == {('a.ts', 3)}
    assert wrong_ones(where, {('a.ts', 2), ('b.ts', 9)}) == {('b.ts', 9)}
    at = {('a.ts', 3): [('unresolved::*.req', 'reads')], ('a.ts', 9): [('unresolved::*.req', 'references')]}
    assert fate('r/c.ts::C.req', ('a.ts', 3), 3, at) == 'open, not counted (reads)'
    assert fate('r/c.ts::C.req', ('a.ts', 3), 3, at, "new") == 'open, counted as a candidate'
    assert fate('r/c.ts::C.req', ('a.ts', 9), 9, at) == 'open, counted as a candidate'
    assert fate('r/c.ts::C.req', ('a.ts', 5), 5, at) == 'no link at all'
    assert plain('r/c.ts::C.req@14') == 'r/c.ts::C.req'


def main():
    test_helpers()
    TRUTH.update(read_truth())
    print(f'the compiler: {len(TRUTH)} members, {sum(map(len, TRUTH.values()))} right places')
    if len(TRUTH.get(MAIN[0], ())) < 30:
        raise Fail(f'the compiler knows only {len(TRUTH.get(MAIN[0], ()))} places of {MAIN[0]}')
    got = {}
    with ThreadPoolExecutor(4) as pool:
        jobs = {}
        for n in RUNS:
            for version in VERSIONS:
                jobs[version, n] = pool.submit(make, version, n)
                time.sleep(.5)
        for key, job in jobs.items():
            got[key] = job.result()
    both = {t for t in TRUTH if all(t in got[key][3] for key in got)}
    print(f'members that both versions know: {len(both)}, with {sum(len(TRUTH[t]) for t in both)} right places; not known: {len(set(TRUTH) - both)}, with {sum(len(TRUTH[t]) for t in set(TRUTH) - both)} places, '
          f'for example {[cut(t) for t in sorted(set(TRUTH) - both, key=lambda t: -len(TRUTH[t]))[:6]]}')
    AT = {}
    for key, (found, rows, said, known) in got.items():
        AT[key] = at = collections.defaultdict(list)
        for a, t, k, f, i in found:
            at[cut(f), i].append((t, k))

    print('\n===== three members of the central class')
    for x in MAIN:
        where = TRUTH[x]
        print(f'RESULT {cut(x)}: {len(where)} right places by the compiler, {dict(Counter(role for role, first in where.values()))}')
        for (version, n), (found, rows, said, known) in got.items():
            listed = rows.get(x, set())
            right = right_ones(where, listed)
            print(f'RESULT {cut(x)}, {version}, run {n}: {len(listed)} places listed, {len(right)} of them right {dict(Counter(where[p][0] for p in right))}, {len(wrong_ones(where, listed))} not')
            print('   the other right places:', dict(Counter(f'{where[p][0]}: {fate(x, p, where[p][1], AT[version, n], version)}' for p in set(where) - right).most_common()))
            for (one_id, title), what in sorted(said.items()):
                if plain(one_id) != x or n != 1 or title == 'no answer':
                    continue
                if title == 'as text':
                    print(f'   {version}, {cut(one_id)}, {title}: {json.dumps(what)}')
                else:
                    print(f'   {version}, {cut(one_id)}, {title}: {len(what[0])} places, {len(right_ones(where, what[0]))} right; the answer says {json.dumps(what[1])[:700]}')
            if n == 1:
                for p in sorted(wrong_ones(where, listed), key=repr)[:4]:
                    print(f'      not right: {p[0]}:{p[1]} | {source(*p)}')

    print('\n===== all members')
    for (version, n), (found, rows, said, known) in got.items():
        for role in ROLES:
            total, listed, others = 0, 0, Counter()
            for t in both:
                of_role = {p: v for p, v in TRUTH[t].items() if v[0] == role}
                right = right_ones(of_role, rows.get(t, set()))
                total, listed = total + len(of_role), listed + len(right)
                others.update(fate(t, p, of_role[p][1], AT[version, n], version) for p in set(of_role) - right)
            print(f'RESULT {version}, run {n}, role {role}: {listed} of {total} right places are listed; the others: {dict(others.most_common())}')
        wrong = Counter()
        for t in both:
            wrong[t] = len(wrong_ones(TRUTH[t], rows.get(t, set())))
        print(f'RESULT {version}, run {n}: {sum(wrong.values())} places listed that the compiler does not have for the member, most for {[(cut(t), c) for t, c in wrong.most_common(5) if c]}')
        print('   no answer:', len([1 for key in said if key[1] == 'no answer']), [said[key] for key in said if key[1] == 'no answer'][:1])

    for title, first, second in (('listed by the old version and not by the new one', 'old', 'new'), ('listed by the new version and not by the old one', 'new', 'old')):
        print(f'\n===== right places {title} (both runs agree)')
        lost = []
        for t in both:
            have = right_ones(TRUTH[t], got[first, 1][1].get(t, set())) & right_ones(TRUTH[t], got[first, 2][1].get(t, set()))
            lack = right_ones(TRUTH[t], got[second, 1][1].get(t, set())) | right_ones(TRUTH[t], got[second, 2][1].get(t, set()))
            lost += [(t, p, *TRUTH[t][p]) for p in have - lack]
        for role in ROLES:
            some = [x for x in lost if x[2] == role]
            print(f'RESULT right places {title}, role {role}: {len(some)}, {len([x for x in some if not is_test(x[1][0])])} of them outside of tests; '
                  f'there: {dict(Counter(fate(t, p, line, AT[second, 1], second) for t, p, r, line in some).most_common())}')
            print('   members', {cut(t): c for t, c in Counter(x[0] for x in some).most_common(15)})
            for t, p, r, line in sorted(some, key=lambda x: hashlib.sha256(repr(x).encode()).digest())[:10]:
                print(f'      {p[0]}:{p[1]} -> {cut(t)} | {source(*p)} | there: {fate(t, p, line, AT[second, 1], second)}')
        sys.stdout.flush()


TRUTH = {}


def give_up():
    time.sleep(max(1, left()))
    print('RESULT TypeScript: BAD, the time is over', flush=True)
    quit_all()
    os._exit(1)


threading.Thread(target=give_up, daemon=True).start()
good = False
try:
    main()
    good = True
    print('RESULT TypeScript: PASS, everything counted', flush=True)
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT TypeScript: BAD, {type(e).__name__}: {str(e)[:600]}', flush=True)
quit_all()
sys.exit(0 if good else 1)
END_OF_READS

step "new indexes and questions"
python3 $U/t/reads.py 2>&1 | tee $U/out.txt; rc=${PIPESTATUS[0]}
echo; echo "================ summary"; grep -E '^RESULT' $U/out.txt
step "end, code $rc"
exit $rc
