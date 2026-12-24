#!/bin/bash
# Which files does a save report for the read of the repositories' coupling, how long does that read take in the running program, and by which plan?
# Part 1: two small repositories. Part 2: this repository beside them.
set -uo pipefail
MINUTES=${MINUTES:-75}
export UP_END=$(($(date +%s) + MINUTES * 60))
fail() { echo "RESULT: FAIL, $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"

step "the machine, part ${PART:-1}"
free -m | sed -n 1,2p; df -h / /mnt 2>/dev/null; go version; python3 -c 'import sqlite3, sys; print("python", sys.version.split()[0], "sqlite", sqlite3.sqlite_version)'
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
mkdir -p $U/t $U/bin/new $U/src

# Lets the program write down what its coupling reads do: which files a mutation reports, how long each read takes, by which plan.
watch_patch() {
  for d in reach graph/store_sqlite indexer; do
    { echo "package ${d##*/}"; cat <<'END_OF_GO'

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

var watchMu sync.Mutex

// watchLine appends one line to the file that COUPLING_WATCH names.
func watchLine(format string, args ...any) {
	path := os.Getenv("COUPLING_WATCH")
	if path == "" {
		return
	}
	watchMu.Lock()
	defer watchMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(fmt.Sprintf("%.3f ", float64(time.Now().UnixMilli())/1000) + strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", " ") + "\n")
}

// watchFirst is the number of files and the first ones.
func watchFirst(files []string) string {
	return fmt.Sprintf("%d %v", len(files), files[:min(len(files), 12)])
}

// watchCallers names the functions that led here.
func watchCallers() string {
	pc := make([]uintptr, 16)
	frames := runtime.CallersFrames(pc[:runtime.Callers(3, pc)])
	var names []string
	for len(names) < 5 {
		f, more := frames.Next()
		if name := f.Function[strings.LastIndex(f.Function, "/")+1:]; !strings.HasPrefix(name, "reach.") {
			names = append(names, name)
		}
		if !more {
			break
		}
	}
	return strings.Join(names, " < ")
}

var _ = []any{watchLine, watchFirst, watchCallers}
END_OF_GO
    } > internal/$d/zz_watch.go
  done
  cat > internal/graph/store_sqlite/zz_watch_parts.go <<'END_OF_GO'
package store_sqlite

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

var watchParting atomic.Bool

// RepoCouplingPairsForFiles is the read, and afterwards what its parts cost.
func (s *Store) RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error) {
	pairs, err := s.repoCouplingPairsForFilesPlain(ctx, files)
	if _, bad := os.Stat(os.Getenv("COUPLING_WATCH") + ".parts"); bad == nil && watchParting.CompareAndSwap(false, true) {
		go func() {
			defer watchParting.Store(false)
			s.watchParts(files)
		}()
	}
	return pairs, err
}

func (s *Store) watchParts(files []string) {
	scope, ok := projectionJSON(files)
	if !ok {
		return
	}
	ask := func(title, query string) {
		var args []any
		for at, c := range query {
			if c == '?' {
				if strings.HasSuffix(query[:at], "json_each(") {
					args = append(args, scope)
				} else {
					args = append(args, s.viewGen)
				}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		started := time.Now()
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			watchLine("part %s: error %v", title, err)
			return
		}
		defer rows.Close()
		columns, _ := rows.Columns()
		n, first := 0, []string{}
		for rows.Next() {
			values := make([]string, len(columns))
			into := make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				break
			}
			if n++; n <= 80 {
				if len(columns) == 4 && columns[3] == "detail" {
					values = values[3:]
				}
				first = append(first, strings.Join(values, ", "))
			}
		}
		watchLine("part %s: %d rows, %d ms, error %v: %s", title, n, time.Since(started).Milliseconds(), rows.Err(), strings.Join(first, " | "))
	}
	whole := repoCouplingPairsForFilesSQL
	ask("plan", "EXPLAIN QUERY PLAN "+whole)
	ask("links by file", "SELECT count(*) FROM edges e WHERE e.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))")
	ask("links out", "SELECT count(*) FROM nodes n CROSS JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))")
	ask("links in", "SELECT count(*) FROM nodes n CROSS JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))")
	if head, _, found := strings.Cut(whole, "\nSELECT from_repo, to_repo FROM joined j"); found {
		ask("joined", head+"\nSELECT count(*), coalesce(sum(from_repo = ''), 0), count(DISTINCT CASE WHEN from_repo = '' THEN from_id END), count(DISTINCT CASE WHEN to_repo = '' THEN to_id END) FROM joined")
		if first, last, found := strings.Cut(whole[len(head):], "\nUNION\n"); found {
			ask("first result", head+first)
			ask("last result", head+"\n"+last)
		}
	}
	ask("whole again", whole)
	ask("statistics", "SELECT coalesce(idx, tbl), stat FROM sqlite_stat1 WHERE tbl IN ('edges', 'nodes')")
	watchLine("parts end")
}
END_OF_GO
  put() {   # put <file> <what is replaced> <what replaces it>
    F=$1 A=$2 Z=$3 perl -0777 -pi -e 'BEGIN { $a = $ENV{A}; $z = $ENV{Z} } $n = s/\Q$a\E/$z/; END { exit($n ? 0 : 1) }' "$1" || fail "nothing to watch in $1: $2"
  }
  local T=$'\t' N=$'\n'
  put internal/graph/store_sqlite/reach_coupling.go 'func (s *Store) RepoCouplingPairsForFiles(' 'func (s *Store) repoCouplingPairsForFilesPlain('
  put internal/reach/reach.go "${T}return beginTopologyWrite(g, prefix)$N}" "${T}watchLine(\"begin %s by %s\", prefix, watchCallers())$N${T}finish := beginTopologyWrite(g, prefix)$N${T}watchLine(\"admitted %s\", prefix)$N${T}return func(changed bool, frontier []string) {$N${T}${T}watchLine(\"finish %s changed=%v nil=%v files: %s by %s\", prefix, changed, frontier == nil, watchFirst(frontier), watchCallers())$N${T}${T}finish(changed, frontier)$N${T}}$N}"
  put internal/reach/reach.go "${T}return func(changed bool) { finish(changed, nil) }, nil" "${T}return func(changed bool) {$N${T}${T}watchLine(\"finish of the whole graph changed=%v by %s\", changed, watchCallers())$N${T}${T}finish(changed, nil)$N${T}}, nil"
  put internal/reach/reach.go "func (c *repoCoupling) forget(g graph.Store) {$N" "func (c *repoCoupling) forget(g graph.Store) {$N${T}watchLine(\"forget ready=%v reading=%v\", c.ready, c.seeding)$N"
  put internal/reach/reach.go "func (c *repoCoupling) miss() {$N" "func (c *repoCoupling) miss() {$N${T}watchLine(\"miss after %d failures\", c.failures)$N"
  put internal/reach/reach.go "${T}pairs, err := source.RepoCouplingPairs(ctx)$N" "${T}watchLine(\"store read begins\")$N${T}pairs, err := source.RepoCouplingPairs(ctx)$N${T}watchLine(\"store read took %d ms, error %v, pairs %v\", time.Since(started).Milliseconds(), err, pairs)$N"
  put internal/reach/reach.go "${T}${T}pairs, err := source.RepoCouplingPairsForFiles(ctx, batch)$N" "${T}${T}pairs, err := source.RepoCouplingPairsForFiles(ctx, batch)$N${T}${T}watchLine(\"frontier read took %d ms, error %v, files: %s, pairs %v\", time.Since(started).Milliseconds(), err, watchFirst(batch), pairs)$N"
  put internal/indexer/incremental_watcher_batch.go "${T}${T}${T}${T}nameStats := mi.runMasterResolveNamesForRepo(repoPrefix, vanished)$N" "${T}${T}${T}${T}nameStats := mi.runMasterResolveNamesForRepo(repoPrefix, vanished)$N${T}${T}${T}${T}if nameStats != nil {$N${T}${T}${T}${T}${T}watchLine(\"names %v: resolved %d, rebound %d, refused %v, dropped %d\", vanished, nameStats.Resolved, len(nameStats.ReboundFiles), nameStats.WriteRefused, len(nameStats.DroppedFiles))$N${T}${T}${T}${T}}$N"
}

step "build the version under test, with lines about its coupling reads"
NEW=$(git rev-parse 'HEAD^'); echo "commit under test: $NEW"
watch_patch
git diff --stat | tail -4
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
go build -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$NEW")" -o $U/bin/new/gortex ./cmd/gortex/ || fail "the build failed"

step "the repositories"
G="git -c user.name=t -c user.email=t@example.invalid -c gc.auto=0"
mkdir $U/src/gortex && git archive --format=tar "$NEW" | tar -x -C $U/src/gortex || fail "no copy of this repository"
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

def ro(path):
    return sqlite3.connect(f'{P(path).resolve().as_uri()}?mode=ro', uri=True, timeout=20)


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
    p = e[3] or e[0]
    return p.split('/', 1)[0] if '/' in p and '::' not in p.split('/', 1)[0] else '(outside)'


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


def ask(d, symbols, places):
    """{(place, tool, symbol): rows or the refusal}"""
    got = {}
    for place, where in places.items():
        for sid, name in symbols:
            for tool, args in (('get_callers', {'id': sid, 'depth': 1, 'limit': 500}), ('find_usages', {'id': sid, 'limit': 500}), ('search_symbols', {'query': name, 'limit': 20})):
                r = d.b.call(tool, args, where)
                try:
                    if r.rc:
                        raise ValueError
                    got[place, tool, sid] = rows_of(r.out)
                except ValueError:
                    got[place, tool, sid] = short(r, 200)
    return got


def compare_answers(title, x, y, a='upgraded', b='fresh', limit=30):
    same = diff = origin = refused = 0
    for k in sorted(x.keys() | y.keys()):
        p, q = x.get(k), y.get(k)
        if isinstance(p, str) or isinstance(q, str):
            refused += 1
            if p != q or refused <= 3:
                print(f'      refused {k}: {a}: {p if isinstance(p, str) else len(p or ())} | {b}: {q if isinstance(q, str) else len(q or ())}')
            continue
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
    s = {'asked': len(x.keys() | y.keys()), 'same': same, 'other_origin_only': origin, 'different': diff, 'refused': refused}
    show(f'ANSWERS {title}:', s)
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

cat > $U/t/watch.py <<'END_OF_WATCH'
"""Saves of one file, some with a changed body and some with a renamed function, and what the program writes down about its coupling reads."""
import traceback
from lib import *

PART = int(os.environ.get('PART', '1'))
REPOS = ['zap', 'cobra'] if PART == 1 else ['gortex', 'zap', 'cobra']
FILES = {'zap': 'options.go', 'cobra': 'command.go', 'gortex': 'internal/indexer/watcher.go'}


def status(b):
    r = b.sh('gortex daemon status --format json', timeout=60)
    try:
        return json.loads(r.out)
    except ValueError:
        return {}


class Watched:
    def __init__(self):
        self.b = b = Box('a', REPOS)
        b.go = False
        (b.home / '.gortex').mkdir()
        (b.home / '.gortex/config.yaml').write_text('repos:\n' + ''.join(f'  - path: {b.path(r)}\n    name: {r}\n    workspace: {"other" if r == "cobra" else "demo"}\n' for r in REPOS))
        b.install('new')
        self.file, self.seen, self.n, self.v = b.d / 'watch.txt', 0, 0, 0
        self.up()

    def up(self):
        self.d = Daemon(self.b, 'new', limit=1200, COUPLING_WATCH=self.file)
        if self.d.r.rc:
            raise Fail('no start: ' + short(self.d.r, 600))
        t = time.time()
        while time.time() - t < 2700:
            s = status(self.b)
            if s.get('ready') and s.get('enrichment_complete') and self.rest(20, 5):
                break
        else:
            raise Fail('not ready in time')
        for r in REPOS:
            q = self.b.sh(f'gortex track {self.b.path(r)}', timeout=1200)
            say(f'track {r}: {q.s} s', short(q, 160))
        self.rest(300, 15)
        say('at rest', self.d.at(), 's after the start; files of the store:', self.b.files())
        self.show('the start', 30)

    def rest(self, limit, hold):
        """waits until less than 0.15 seconds of processor time are used in every second"""
        start, used, okay = time.time(), self.d.cpu(), 0
        while time.time() - start < limit:
            time.sleep(1)
            now = self.d.cpu()
            okay = okay + 1 if now - used < .15 else 0
            used = now
            if okay >= hold:
                return True
        return False

    def lines(self):
        all_of = self.file.read_text(errors='replace').splitlines() if self.file.exists() else []
        new, self.seen = all_of[self.seen:], len(all_of)
        return new

    def show(self, title, most=60, width=900):
        new = self.lines()
        print(f'---- {title}: {len(new)} lines', flush=True)
        t = None
        for l in new[-most:]:
            at, rest = l.split(' ', 1)
            t = t or float(at)
            print(f'  {float(at) - t:8.3f}  {rest[:width if rest.startswith("part ") else 420]}')
        return new

    def save(self, repo, kind, parts):
        flag = P(str(self.file) + '.parts')
        if parts:
            flag.touch()
        else:
            flag.unlink(missing_ok=True)
        f = self.b.path(repo) / FILES[repo]
        old = re.search(r'func upcheck\d+x\(\) int \{ return \d+ \}', f.read_text())[0]
        if kind == 'rename':
            self.n += 1
        else:
            self.v += 1
        new = f'func upcheck{self.n}x() int {{ return {self.v} }}'
        used, t = self.d.cpu(), time.time()
        bad, text = self.m[repo].tool('edit_file', {'path': str(f), 'old_string': old, 'new_string': new}, 180)
        ack = time.time() - t
        self.rest(240, 6)
        if parts:
            t = time.time()
            while 'parts end' not in self.file.read_text(errors='replace')[-4000:] and time.time() - t < 900:
                time.sleep(1)
        new = self.show(f'{repo}, {kind}: answered after {ack:.3f} s{", " + text[:200] if bad else ""}, processor {self.d.cpu() - used:.2f} s until it is at rest' + (', with the parts' if parts else ''))
        reads = [l for l in new if ' frontier read took ' in l]
        print(f'RESULT {repo}, {kind}: {len(reads)} frontier reads of ' + ', '.join(re.search(r'files: (\d+)', l)[1] + ' files in ' + re.search(r'took (\d+) ms', l)[1] + ' ms' + ('' if 'error <nil>' in l else ' WITH AN ERROR') for l in reads)
              + f'; {sum(" store read begins" in l for l in new)} reads of the whole store begun, {sum(" store read took " in l and "error <nil>" in l for l in new)} finished; {sum(" forget " in l for l in new)} times forgotten, {sum(" miss " in l for l in new)} times missed', flush=True)

    def saves(self, title):
        print(f'======== {title}', flush=True)
        self.m = {r: Mcp(self.b, 'watch', self.b.path(r), GORTEX_TOOLS='core') for r in REPOS}
        for repo in [r for r in ('gortex', 'zap') if r in REPOS]:
            for kind in ('body', 'body', 'body', 'rename', 'rename', 'rename', 'body', 'body'):
                self.save(repo, kind, False)
            for kind in ('body', 'rename'):
                self.save(repo, kind, True)
        for m in self.m.values():
            m.close()


w = None
good = True
try:
    w = Watched()
    w.saves('right after the first index')
    w.d.stop()
    w.up()
    w.saves('after a new start')
    say('state at the end:', json.dumps(status(w.b).get('reach_topology')))
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT: FAIL, no end: {type(e).__name__}: {str(e)[:600]}', flush=True)
    good = False
if w:
    w.d.stop()
quit_all()
sys.exit(0 if good else 1)
END_OF_WATCH

step "measure"
python3 $U/t/watch.py 2>&1 | tee $U/out.txt; rc=$?
echo; echo "================ summary"; echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; grep -E '^(RESULT|====)' $U/out.txt
step "end, code $rc"
exit $rc
