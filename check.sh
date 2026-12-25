#!/bin/bash
# What does the change to the lookup of Go fields do to a new index? A field use that names its receiver type stays open if no such type is
# declared in the file's folder or in one it imports, instead of going to a field of that name in the package or to a type of the same name
# in a package that the file doesn't import. It stays as before if a New<Type> function makes the name a guess, or if one of the file's imports
# can't be assigned to a folder for certain.
# What decides: how many right links are lost, and how many of those because the parser knows only one type per variable name for a whole file.
# Four public Go projects, one per part: zap, this repository, prometheus, hugo. Each is indexed several times in turns with
#   before  = the commit without the change,   after = with it,   earlier = the first form of the change, which still
#   takes a field of a type of that name in any folder,
# without a go command in the daemon's path, so that only the resolver answers; if there is time, one pair with it, as most users have it.
# The resolver's time comes from direct index runs of a small program, 7 pairs in alternating order after one pair that doesn't count.
# All links are compared (from, to, kind, file, line, confidence). For every lost, gained or changed link to a field or method the Go type
# checker says whether it was right. 20 lost ones per verdict are printed with their source line.
# Limits, fixed on 25 December 2026, 04:20 CET, before any data: no lost link that was right among 20 random ones, and the resolver at most
#   1.05 times as long (median of at least 5 pairs), and fewer than 16384 open uses for one name. All right lost ones are counted, not only those among the 20.
# The first run of this check ran out of memory on this repository (the type check of all its packages at once). So the type check now takes
# 12 packages at a time, and this run has only this repository. Nothing else differs.
# "RESULT BAD" means that the check itself failed.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
fail() { echo "RESULT BAD $1"; exit 1; }
echo "with the change: $(git rev-parse HEAD^), without: $(git rev-parse HEAD^^)"
[ "$(git rev-parse HEAD^^)" = 4ee3c736aa1e25e9bbaed577cec6dcddeed6e6b1 ] || fail "the change is not one commit on 4ee3c736a"
F=internal/resolver/resolver.go
grep -q 'func (r \*Resolver) markGoImport' $F || fail "the change is not in there"
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN UP_END=$(($(date +%s) + 135 * 60)); UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin/before $U/bin/after $U/bin/earlier $U/src
build() { go build -trimpath -ldflags "-s -w -X main.version=0.64.15" -o $U/bin/$1/gortex ./cmd/gortex/ 2>&1 | grep -E '^[^ ]+\.go:|^#.*gortex/'; [ -s $U/bin/$1/gortex ] || fail "the build of $1 failed"; }
mkdir -p bench/zz-cold-index && cat > bench/zz-cold-index/main.go <<'END_OF_GO'
// Command zz-cold-index is the cold-index step of bench/perf/runner.go
// with the indexer's resolve-pass record kept. Arguments: <corpus> <store-dir>
// <zap-log>. Prints one line: COLDINDEX {json}.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

const resolveMsg = "indexer: resolve pass"

// keepCore drops every entry below Warn except the resolve-pass record, so
// the other Info logs of an index cost nothing.
type keepCore struct{ zapcore.Core }

func (c keepCore) With(fields []zapcore.Field) zapcore.Core { return keepCore{c.Core.With(fields)} }

func (c keepCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if e.Message != resolveMsg && e.Level < zapcore.WarnLevel {
		return ce
	}
	return c.Core.Check(e, ce)
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func main() {
	if len(os.Args) != 4 {
		die("usage: zz-cold-index <corpus> <store-dir> <zap-log>")
	}
	corpus, storeDir, logPath := os.Args[1], os.Args[2], os.Args[3]
	lf, err := os.Create(logPath)
	if err != nil {
		die("log: %v", err)
	}
	enc := zap.NewProductionEncoderConfig()
	enc.EncodeDuration = zapcore.NanosDurationEncoder
	logger := zap.New(keepCore{zapcore.NewCore(zapcore.NewJSONEncoder(enc), zapcore.AddSync(lf), zapcore.InfoLevel)})

	g, err := store_sqlite.Open(filepath.Join(storeDir, "bench.sqlite"))
	if err != nil {
		die("open store: %v", err)
	}
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Config{}
	idx := indexer.New(g, reg, cfg.Index, logger)

	t0 := time.Now()
	res, err := idx.Index(corpus)
	total := time.Since(t0)
	_ = logger.Sync()
	_ = lf.Close()
	if err != nil {
		die("index: %v", err)
	}
	if res == nil {
		die("index: nil result")
	}
	out, err := json.Marshal(map[string]int64{
		"total_ns": total.Nanoseconds(),
		"files":    int64(res.FileCount),
		"nodes":    int64(res.NodeCount),
		"edges":    int64(res.EdgeCount),
	})
	if err != nil {
		die("json: %v", err)
	}
	fmt.Printf("COLDINDEX %s\n", out)
}
END_OF_GO
timer() { go build -trimpath -o $U/bin/time-$1 ./bench/zz-cold-index/ || fail "the build of the timing program for $1 failed"; }
build after; timer after; cp $F $U/t/after.go
git show HEAD^^:$F > $F && build before && timer before
git show 21bfa28aa64d8ccbbfcae442e6f5ae6359ad5704:$F > $F && ! grep -q markGoImport $F || fail "the third version can't be made"
build earlier; git checkout -q -- $F; rm -r bench/zz-cold-index
cmp -s $U/bin/time-before $U/bin/time-after && fail 'the two timing programs are the same'
for v in before after earlier; do echo "$v: $(sha256sum < $U/bin/$v/gortex | cut -c1-16) $(HOME=$U/t $U/bin/$v/gortex version | head -1)"; done
[ "$(sha256sum $U/bin/*/gortex | cut -c1-64 | sort -u | wc -l)" = 3 ] || fail "two programs are the same"

ln -s "$(go env GOMODCACHE)" $U/gomod && ln -s "$(go env GOCACHE)" $U/gocache || fail "no module folder"
get() { # name, address, commit
  git init -q -b main $U/src/$1 && git -C $U/src/$1 fetch -q --depth 1 "https://github.com/$2" "$3" && git -C $U/src/$1 checkout -q -B main FETCH_HEAD || fail "no $1"
  [ "$(git -C $U/src/$1 rev-parse HEAD)" = "$3" ] || fail "another commit of $1"
}
case $((${PART:-1} + 1)) in
1) P=zap; get zap uber-go/zap fcf8ee58669e358bbd6460bef5c2ee7a53c0803a ;;
2) P=gortex; git branch -q measured HEAD^^ && git clone -q --depth 1 -b measured "file://$PWD" $U/src/gortex || fail "no gortex" ;;
3) P=prometheus; get prometheus prometheus/prometheus 1f56e8492c31a558ccea833027db4bd7f8b6d0e9 ;;
4) P=hugo; get hugo gohugoio/hugo dacef0df92a9a20072b4eaa42003e1a63ace8f41 ;;
esac
cat > $U/t/lib.py <<'END_OF_LIB'
"""Shared parts of the upgrade test: a home folder per case, a daemon that is measured, comparison of two stores.

READY means all of this in every look for HOLD seconds:
  status     `gortex daemon status` says ready and enrichment_complete, nothing is loading, rebuilding or still owed
  repos      `gortex repos --json` lists no outstanding work
  worktrees  every linked worktree has a ready view (each one is asked a question, because a view is built when it is used)
  cpu        the daemon uses less than a quarter of one processor
Not getting ready in time makes the case red, as do missing files, 0 links, a refused question or no answer (see red())."""
import base64, collections, gzip, hashlib, json, os, pathlib, queue, re, shutil, sqlite3, subprocess, sys, threading, time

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


class Daemon:
    def __init__(self, box, tag, args='', limit=900, trees=(), before='', **extra):
        self.b, self.tag, self.trees = box, tag, list(trees)
        box.runs += 1
        if box.cache.exists():
            for f in box.cache.glob('daemon*.log*'):   # every start gets its own log
                shutil.move(str(f), str(box.d / 'logs' / f'{box.runs - 1:02d}-{f.name}'))
        self.pid, self.quit, self.peak, self.series, self.status, self.why, self.ready, self.m = None, False, Counter(), [], {}, {}, {}, {}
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
        for p, n in c.execute(f"SELECT substr(from_id, 1, max(0, instr(from_id, '/') - 1)), count(*) FROM edges WHERE {main} GROUP BY 1"):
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
        return {(i(f), i(t), i(k), i(p), l): i(m) for f, t, k, p, l, m in c.execute(f'SELECT from_id, to_id, kind, file_path, line, {made} FROM edges WHERE {main}')}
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
    for name in snaps:
        x = edges(b.snap(name))
        for r in sorted({repo_of(e) for e in x} & set(NAMES)):
            mine = [e for e in x if repo_of(e) == r]
            k = Counter(e[2] for e in mine)
            arg, ret = [e for e in mine if e[2] == 'arg_of'], [e for e in mine if e[2] == 'returns_to']
            print(f'KINDS {title} {name} {r}:', ', '.join(f'{q} {k[q]}' for q in ('similar_to', 'semantically_related', 'co_change', 'value_flow', 'calls', 'references')),
                  f'| arg_of {len(arg)}, to a parameter {sum("#param:" in e[1] for e in arg)} | returns_to {len(ret)}, from the receiving function itself {sum(e[0] == e[1].split("#")[0] for e in ret)}', flush=True)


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
    rows = one(path, "SELECT e.to_id, n.name, count(*) c FROM edges e JOIN nodes n ON n.id = e.to_id AND n.view_gen = 0 WHERE e.view_gen = 0 AND e.kind IN ('calls', 'references') "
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
mkdir -p $U/truth
cat > $U/truth/main.go <<'END_OF_TRUTH'
// Command truth prints what every selected field and method of a project is, according to the Go type checker.
package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	root, err := filepath.EvalSymlinks(os.Args[1])
	if err != nil {
		panic(err)
	}
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Dir: root, Tests: true}, os.Args[2:]...)
	if err != nil {
		panic(err)
	}
	inside := func(file string) string {
		if rel, err := filepath.Rel(root, file); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
		return "-"
	}
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	bad, files := 0, map[string]bool{}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			if bad++; bad <= 5 {
				fmt.Fprintln(os.Stderr, "package with errors:", p.ID, p.Errors[0])
			}
		}
		for _, f := range p.Syntax {
			file := inside(p.Fset.Position(f.Package).Filename)
			if file == "-" {
				continue
			}
			files[file] = true
			imports, dots := map[string]bool{}, map[string]bool{}
			for _, i := range f.Imports {
				path, _ := strconv.Unquote(i.Path.Value)
				if i.Name != nil && i.Name.Name == "." {
					dots[path] = true
				} else {
					imports[path] = true
				}
			}
			emit := func(from ast.Node, name *ast.Ident, of types.Type, embedded bool) {
				obj := p.TypesInfo.Uses[name]
				if obj == nil {
					return
				}
				kind := "other"
				if v, ok := obj.(*types.Var); ok && v.IsField() {
					kind = "field"
				} else if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
					kind = "method"
				}
				where := "type without a name"
				if of != nil {
					if ptr, ok := types.Unalias(of).(*types.Pointer); ok {
						of = ptr.Elem()
					}
					if named, ok := types.Unalias(of).(*types.Named); ok && named.Obj().Pkg() != nil {
						switch path := named.Obj().Pkg().Path(); {
						case path == p.PkgPath || strings.TrimSuffix(p.PkgPath, "_test") == path && !strings.HasSuffix(f.Name.Name, "_test"):
							where = "own package"
						case dots[path]:
							where = "dot import"
						case imports[path]:
							where = "imported package"
						default:
							where = "package that isn't imported"
						}
					}
				}
				if embedded {
					where += ", embedded"
				}
				if strings.HasSuffix(f.Name.Name, "_test") {
					where += ", external test"
				}
				at := p.Fset.Position(obj.Pos())
				fmt.Fprintf(out, "%s\t%d\t%d\t%s\t%s\t%s\t%d\t%s\n", file, p.Fset.Position(from.Pos()).Line, p.Fset.Position(name.Pos()).Line, name.Name, kind, inside(at.Filename), at.Line, where)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if s := p.TypesInfo.Selections[n]; s != nil {
						emit(n, n.Sel, s.Recv(), len(s.Index()) > 1)
					}
				case *ast.CompositeLit:
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							if key, ok := kv.Key.(*ast.Ident); ok {
								if v, ok := p.TypesInfo.Uses[key].(*types.Var); ok && v.IsField() {
									emit(key, key, p.TypesInfo.TypeOf(n), false)
								}
							}
						}
					}
				}
				return true
			})
		}
	}
	fmt.Fprintf(os.Stderr, "type check of %s: %d packages, %d with errors, %d files\n", filepath.Base(root), len(pkgs), bad, len(files))
}
END_OF_TRUTH
printf 'module truth\n\ngo 1.26\n\nrequire golang.org/x/tools v0.54.0\n' > $U/truth/go.mod
gofmt -l $U/truth; (cd $U/truth && go mod tidy 2>&1 | tail -2 && go build -o $U/bin/truth .) || fail "the type check program can't be built"
cat > $U/t/newindex.py <<'END_OF_INDEX'
"""usage: newindex.py <project>...   New indexes without and with the change, in turns: which links differ, what the Go type checker says about them,
and how long the resolver takes. The indexes are made without a go command, so that only the resolver answers; the last pair is made with it."""
import random, statistics, traceback
from lib import *

FIELD = ('reads', 'writes', 'references')


class Index:
    """links {(from, to, kind, file, line): confidence}, hints {link: receiver type that the parser found}, nodes {id: (kind, file, line)}"""

    def __init__(self, path):
        i = lambda x: sys.intern(x or '')
        self.links, self.hints = {}, {}
        c = ro(path)
        try:
            for f, t, k, p, l, conf, m in c.execute("""SELECT f.text, t.text, e.kind, p.text, e.line, e.confidence, CASE WHEN e.kind IN ('reads', 'writes', 'references') THEN e.meta END
                    FROM edges e LEFT JOIN symbol_ids f ON f.key = e.from_key LEFT JOIN symbol_ids t ON t.key = e.to_key LEFT JOIN edge_paths p ON p.key = e.file_key WHERE e.view_gen = 0"""):
                e = (i(f), i(t), i(k), i(p), l)
                self.links[e] = conf or 0
                at = m.find(b'\x0dreceiver_type') if m else -1
                if at >= 0:
                    self.hints[e] = i(m[at + 16:at + 16 + m[at + 15]].decode(errors='replace'))
            self.nodes = {i(n): (i(k), i(p), l) for n, k, p, l in c.execute('SELECT id, kind, file_path, start_line FROM nodes WHERE view_gen = 0')}
        finally:
            c.close()


def timed(version, project, turn):
    """the seconds of the resolver and of the whole index in a direct run, without a go command, and the number of links"""
    home = W / f'time-{version}-{project}-{turn}'
    shutil.rmtree(home, ignore_errors=True)
    (home / 'store').mkdir(parents=True)
    env = {'PATH': '/usr/bin:/bin', 'LANG': 'C.UTF-8', 'HOME': str(home), 'TMPDIR': str(home)}
    r = subprocess.run([str(W / f'bin/time-{version}'), str(SRC / project), str(home / 'store'), str(home / 'log')], env=env, cwd=home, capture_output=True, text=True, timeout=2400)
    passes = [json.loads(l)['elapsed'] for l in open(home / 'log') if 'indexer: resolve pass' in l] if (home / 'log').exists() else []
    shutil.rmtree(home, ignore_errors=True)
    if r.returncode or len(passes) != 1 or not r.stdout.startswith('COLDINDEX '):
        raise Fail(f'time of {version} {project}: exit {r.returncode}, {len(passes)} passes of the resolver, {(r.stderr or r.stdout)[-300:]}')
    row = json.loads(r.stdout.split(' ', 1)[1])
    return passes[0] / 1e9, row['total_ns'] / 1e9, row['edges']


def times(project):
    pairs, began = [], time.time()
    for turn in range(8):
        if turn > 5 and left() < 3 * (time.time() - began) / turn:
            break
        order = ('before', 'after') if turn % 2 else ('after', 'before')
        got = {v: timed(v, project, turn) for v in order}
        note = '' if turn else ' (does not count)'
        print(f'TIME {project} {turn}{note}: ' + ', '.join(f'{v}: resolver {got[v][0]:.2f} s of {got[v][1]:.1f} s, {got[v][2]} links' for v in order), flush=True)
        if turn:
            pairs.append(got)
    for i, what in enumerate(('resolver', 'whole index')):
        a, b = (sorted(p[v][i] for p in pairs) for v in ('before', 'after'))
        m, n = statistics.median(a), statistics.median(b)
        both = statistics.median(p['after'][i] / p['before'][i] for p in pairs)
        verdict = '' if i else ' ok' if n / m <= 1.05 else ' OVER THE LIMIT of 1.05'
        print(f'RESULT {project}: {what}, median of {len(pairs)} pairs: {m:.2f} s without, {n:.2f} s with the change, ratio {n / m:.3f}{verdict}; without {a[0]:.2f} to {a[-1]:.2f}, with {b[0]:.2f} to {b[-1]:.2f}, median of the ratios {both:.3f}', flush=True)


def index(version, project, turn, go=False):
    b = Box(f'{version}-{project}-{turn}', [project])
    b.go = go
    began = time.time()
    try:
        b.install(version)
        d = Daemon(b, f'{version} {project} {turn}')
        if d.r.rc:
            raise Fail(short(d.r))
        say(f'{version} {project} {turn}: track:', short(b.sh(f'gortex track {b.path(project)}', timeout=2400), 160))
        s = d.settle(f'{project} {turn}', limit=2400, hold=15)
        say(f'{version} {project} {turn}: indexed:', json.dumps(s), 'go check:', d.timeline().get('go_check'))
        if 'ready_at' not in s:
            raise Fail(f'{version} {project} {turn}: not ready')
        d.stop()
        found = Index(b.store)
    finally:
        quit_all()
    shutil.rmtree(b.d, ignore_errors=True)
    return found, time.time() - began


name_of = lambda target: re.split(r'[.:]', target)[-1]


class Truth:
    def __init__(self, project):
        self.at, self.project = {}, project
        for l in open(W / f'truth-{project}.tsv'):
            file, l1, l2, name, kind, dfile, dline, where = l.rstrip('\n').split('\t')
            for line in {int(l1), int(l2)}:
                self.at.setdefault((sys.intern(file), line, sys.intern(name)), set()).add((kind, sys.intern(dfile), int(dline), sys.intern(where)))
        self.uses = {(f, l, n) for (f, l, n), s in self.at.items() if any(k == 'field' and d != '-' for k, d, _, _ in s)}

    def says(self, ix, e):
        """(right | wrong | not known, where the receiver type is declared) for a link to a field or method of the project, else None"""
        node = ix.nodes.get(e[1])
        if not node or node[0] not in ('field', 'method') or not e[3].endswith('.go'):
            return None
        rel = lambda p: p.split('/', 1)[-1] if p.startswith(self.project + '/') else p
        s = self.at.get((rel(e[3]), e[4], name_of(e[1])))
        if not s:
            return 'not known', '-'
        hit = [w for _, f, l, w in s if (f, l) == (rel(node[1]), node[2])]
        return ('right', hit[0]) if hit else ('wrong', min(s)[3])


def source(project, e):
    """the line of a link, and where the variable before the field comes from"""
    try:
        lines = (SRC / project / e[3].split('/', 1)[1]).read_text(errors='replace').split('\n')
        line = lines[e[4] - 1].strip()
    except (OSError, IndexError):
        return '?'
    var = re.search(r'(\w+)(?:\([^()]*\)|\[[^\]]*\])*\.' + re.escape(name_of(e[1])) + r'\b', line)
    from_ = []
    if var:
        for i in range(e[4] - 2, max(0, e[4] - 90), -1):
            if re.search(rf'\b{re.escape(var[1])}\b', lines[i]) and re.search(r':=|\bfunc\b|\bvar\b|\brange\b', lines[i]):
                from_.append(f'{i + 1}: {lines[i].strip()[:150]}')
                if len(from_) == 2 or lines[i].startswith('func '):
                    break
    return f'`{line[:170]}`' + (f' FROM {" / ".join(from_)}' if from_ else '')


def why(project, e, hint):
    """why the parser's receiver type of a lost link isn't the type that has the field"""
    owner = re.split(r'::', e[1])[-1].split('.')[0]
    if not hint:
        return 'no receiver type in the store'
    if hint == owner:
        return 'the right type, but not in reach'
    try:
        lines = (SRC / project / e[3].split('/', 1)[1]).read_text(errors='replace').split('\n')
    except (OSError, IndexError):
        return 'no source'
    var = re.search(r'(\w+)(?:\([^()]*\)|\[[^\]]*\])*\.' + re.escape(name_of(e[1])) + r'\b', lines[e[4] - 1])
    if not var:
        return 'another type, no variable found'
    gives = re.compile(rf'(\b{var[1]}\b[^=]*:=|\bvar\s+{var[1]}\b|\b{var[1]}\s+[*\[\]\w.]*\b{hint}\b).*\b(New)?{re.escape(hint)}\b|\b{var[1]}\s+[*\[\]\w.]*\b{hint}\b')
    top = max((i for i in range(e[4]) if lines[i].startswith('func ')), default=0)
    if any(gives.search(l) for l in lines[top:e[4]]):
        return 'another type, given in the same function'
    if any(gives.search(l) for l in lines[:top] + lines[e[4]:]):
        return 'the variable has another type elsewhere in the file'
    return 'another type, place not found'


def differ(title, project, truth, a, b, show=True):
    """prints the differences; returns the numbers of right, wrong and other links to fields and methods that were lost"""
    A, B = a.links, b.links
    lost, gained = A.keys() - B.keys(), B.keys() - A.keys()
    changed = {k for k in A.keys() & B.keys() if A[k] != B[k]}
    print(f'DIFFERENT {project}, {title}: ' + json.dumps({k: dict(Counter(e[2] for e in s)) for k, s in (('lost', lost), ('gained', gained), ('changed', changed))}), flush=True)
    verdict = {}
    for what, s, ix in (('LOST', lost, a), ('GAINED', gained, b), ('CHANGED', changed, b)):
        said = {e: truth.says(ix, e) for e in s if e[2] in FIELD}
        said = {e: v for e, v in said.items() if v}
        verdict[what] = Counter(v[0] for v in said.values())
        print(f'   {what} links to fields and methods, by the Go type check: {dict(verdict[what])}; right ones by the place of the type: {dict(Counter(w for v, w in said.values() if v == "right"))}')
        if what == 'LOST':
            made = {n.rsplit('::', 1)[-1] for n, (k, _, _) in a.nodes.items() if k == 'function'}
            types = {n.rsplit('::', 1)[-1] for n, (k, _, _) in a.nodes.items() if k in ('type', 'interface')}
            kinds = Counter()
            for e, (v, _) in said.items():
                h = a.hints.get(e, '')
                kinds[v, 'no receiver type in the store' if not h else 'type declared elsewhere' if h in types else 'type not declared, a function New<type> is' if f'New{h}' in made else 'type not declared'] += 1
            print('   LOST by the receiver type that the parser found:', {f'{v}: {k}': n for (v, k), n in sorted(kinds.items())})
            reasons = Counter((v, why(project, e, a.hints.get(e, ''))) for e, (v, _) in said.items())
        if show:
            now = {}
            for f, t, k, p, l in (gained if what == 'LOST' else lost):
                now.setdefault((f, p, l, name_of(t)), []).append(f'{k} {t}')
            for v in ('right', 'wrong', 'not known'):
                mine = sorted(e for e, x in said.items() if x[0] == v)
                for e in random.Random(1).sample(mine, min({'LOST': 20, 'GAINED': 8, 'CHANGED': 4}[what], len(mine))):
                    print(f'   {what} {v}: {e[2]} {e[0]} -> {e[1]} line {e[4]}, hint {ix.hints.get(e, "-")}, {"now" if what == "LOST" else "was"} {now.get((e[0], e[3], e[4], name_of(e[1])), [])[:2]}: {source(project, e)}')
    n, m = verdict['LOST'], verdict['GAINED']
    print(f'RESULT TABLE {project}, {title}: right links lost {n["right"]}, wrong ones removed {n["wrong"]}, not judged {n["not known"]}; right ones gained {m["right"]}, wrong ones gained {m["wrong"]}, not judged {m["not known"]}')
    for v in ('right', 'wrong', 'not known'):
        print(f'   REASONS {project}, {title}, {v} links lost: {({k: n for (x, k), n in reasons.most_common() if x == v})}')
    print(f'RESULT TABLE {project}, {title}: of the right links lost, {reasons["right", "the variable has another type elsewhere in the file"]} because the variable has another type elsewhere in the file')
    sys.stdout.flush()
    return verdict['LOST'], len(lost) + len(gained) + len(changed)


def table(project, title, truth, ix):
    said = Counter()
    linked = set()
    for e in ix.links:
        if e[2] in FIELD:
            v = truth.says(ix, e)
            if v:
                said[e[2], v[0]] += 1
                if v[0] == 'right':
                    linked.add((e[3].split('/', 1)[-1], e[4], name_of(e[1])))
    open_ = Counter(name_of(e[1]) for e in ix.links if e[2] in FIELD and 'unresolved::' in e[1])
    names = {}
    for n, (k, p, _) in ix.nodes.items():
        if p and k in ('field', 'method', 'function', 'type', 'interface', 'variable', 'constant'):
            names.setdefault(p, set()).add(name_of(n))
    most = max(((sum(open_[x] for x in s), p) for p, s in names.items()), default=(0, ''))
    print(f'RESULT {project} {title}: {len(ix.links)} links; to fields and methods: ' + ', '.join(f'{k} {v} {n}' for (k, v), n in sorted(said.items())) +
          f'; {len(truth.uses & linked)} of {len(truth.uses)} uses of the project\'s fields linked rightly; open uses {sum(open_.values())}, most for one name {open_.most_common(6)}, for the names of one file {most} (limit for a save 16384)', flush=True)


failed = False
for project in sys.argv[1:]:
    try:
        truth = Truth(project)
        if len(truth.uses) < 500:
            raise Fail(f'the type check found only {len(truth.uses)} uses of fields')
        first, slowest = {}, 0
        for turn, v in enumerate(('before', 'after', 'earlier'), 1):
            first[v], took = index(v, project, turn)
            slowest = max(slowest, took)
            table(project, v, truth, first[v])
        lost = differ('the change', project, truth, first['before'], first['after'])
        second = differ('the first form of the change', project, truth, first['before'], first['earlier'])
        print(f'RESULT {project}: lost links to fields and methods {dict(lost[0])}, all differences {lost[1]}; with the first form {dict(second[0])}, all differences {second[1]}', flush=True)
        try:
            times(project)
        except Exception as e:
            failed = True
            print(f'RESULT BAD {project}, time: {str(e)[:500]}', flush=True)
        before = first['before'].links
        first.clear()
        if left() > 2 * (2 * slowest + 400):
            again = index('before', project, 4)[0]
            print(f'NOISE {project}, two indexes without the change: {dict(Counter(e[2] for e in before.keys() ^ again.links.keys()))} differ', flush=True)
            del again, before
            pair = [index(v, project, f'go{i}', True)[0] for i, v in enumerate(('before', 'after'))]
            for v, ix in zip(('before', 'after'), pair):
                table(project, f'{v}, with the type check of the daemon', truth, ix)
            differ('without and with the change, with the type check of the daemon', project, truth, *pair, show=False)
        else:
            print(f'NOT DONE {project}: the pair with the type check of the daemon, too little time')
    except Exception as e:
        failed = True
        print(f'RESULT BAD {project}: {str(e)[:500]}', flush=True)
        traceback.print_exc()
print('RESULT VERDICT new indexes:', 'BAD' if failed or BAD else 'MEASURED, read the lost links', '; '.join(BAD)[:400], flush=True)
sys.exit(failed)
END_OF_INDEX
(while sleep 30; do echo "MEMORY $((SECONDS / 60)) min: $(free -m | awk 'NR==2 {print $7 " MiB free of " $2}'), $(ps -eo rss=,comm= --sort=-rss | head -2 | awk '{printf "%s %d MiB  ", $2, $1 / 1024}')"; done) &
MEM=$!; trap "kill $MEM" EXIT
echo "PROJECT $P $(git -C $U/src/$P rev-parse HEAD), $(git -C $U/src/$P ls-files '*.go' | wc -l) Go files of $(git -C $U/src/$P ls-files | wc -l)"
(cd $U/src/$P && go mod download 2>&1 | tail -2; go list ./... | xargs -n 12 $U/bin/truth $U/src/$P > $U/truth-$P.tsv) || fail "the type check of $P failed"
[ -z "$(git -C $U/src/$P status --porcelain)" ] || { git -C $U/src/$P status --porcelain | head -5; git -C $U/src/$P checkout -q -- .; }
echo "ready to start after $((SECONDS / 60)) minutes: $(wc -l < $U/truth-$P.tsv) fields and methods selected, $(cut -f5 $U/truth-$P.tsv | sort | uniq -c | tr -s ' \n' ' ')"
cut -f5,8 $U/truth-$P.tsv | sort | uniq -c | sort -rn | head -20
cd $U/t && python3 newindex.py $P 2>&1
