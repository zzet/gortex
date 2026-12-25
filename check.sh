#!/bin/bash
# Where does the time of find_usages and get_callers go in a linked worktree while files are saved?
# Both parts are the release branch with the last repairs, each alone on its machine, with a log line per question that has the time of each step,
# and a look at what the daemon waits for when a step takes longer than 60 ms. Five rounds of eight saves, two readers without a pause.
set -uo pipefail
MINUTES=${MINUTES:-52}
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

step "build this version with the time log"
git fetch -q --no-tags origin "refs/tags/v0.64.14:refs/tags/v0.64.14" 2> /dev/null
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
case $PART in
  1|2) set -- R 37e643b2519314b3cd9db94d8200b003d1c0ae3d 0.64.15;;
esac
export VERSION=$1; mkdir -p $U/bin/$1
cat > $U/t/trace.go <<'END_OF_TRACE'
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Only for a measurement: writes how long each part of a relation read takes.

type readTraceKey struct{}

type readTraceMark struct {
	Name string  `json:"p"`
	File string  `json:"f,omitempty"`
	At   float64 `json:"at"`
	Sum  float64 `json:"ms"`
	Max  float64 `json:"max"`
	N    int     `json:"n"`
	Note string  `json:"note,omitempty"`
}

type readTrace struct {
	mu    sync.Mutex
	id    int64
	start time.Time
	marks []*readTraceMark
	dumped atomic.Bool
}

var (
	readTraceMu    sync.Mutex
	readTraceFile  *os.File
	readTraceNext  atomic.Int64
	readTraceDumps atomic.Int32
)

func init() {
	if path := os.Getenv("GORTEX_READ_TRACE"); path != "" {
		readTraceFile, _ = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	}
}

func readTraceMS(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func beginReadTrace(ctx context.Context, tool string) (context.Context, func()) {
	if readTraceFile == nil || tool != "find_usages" && tool != "get_callers" || ctx.Value(readTraceKey{}) != nil {
		return ctx, func() {}
	}
	t := &readTrace{id: readTraceNext.Add(1), start: time.Now()}
	return context.WithValue(ctx, readTraceKey{}, t), func() {
		took := time.Since(t.start)
		t.mu.Lock()
		line, err := json.Marshal(map[string]any{"id": t.id, "tool": tool, "start": float64(t.start.UnixMicro()) / 1e6, "ms": readTraceMS(took), "marks": t.marks})
		t.mu.Unlock()
		if err == nil {
			readTraceMu.Lock()
			_, _ = readTraceFile.Write(append(line, '\n'))
			readTraceMu.Unlock()
		}
	}
}

func readPhase(ctx context.Context, name, file string) func(note string) {
	t, _ := ctx.Value(readTraceKey{}).(*readTrace)
	if t == nil {
		return func(string) {}
	}
	started := time.Now()
	timer := time.AfterFunc(60*time.Millisecond, func() { dumpReadStacks(t, name, file) })
	return func(note string) {
		timer.Stop()
		took := readTraceMS(time.Since(started))
		t.mu.Lock()
		defer t.mu.Unlock()
		for _, mark := range t.marks {
			if mark.Name == name && mark.File == file {
				mark.Sum += took
				mark.Max = max(mark.Max, took)
				mark.N++
				if note != "" {
					mark.Note = note
				}
				return
			}
		}
		t.marks = append(t.marks, &readTraceMark{Name: name, File: file, At: readTraceMS(started.Sub(t.start)), Sum: took, Max: took, N: 1, Note: note})
	}
}

func readNote(values ...any) string {
	out := fmt.Sprintln(values...)
	return strings.TrimSpace(out[:min(len(out), 160)])
}

func dumpReadStacks(t *readTrace, name, file string) {
	if t.dumped.Swap(true) || readTraceDumps.Add(1) > 50 {
		return
	}
	buf := make([]byte, 6<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var out strings.Builder
	fmt.Fprintf(&out, "STACK question %d part %s %s\n", t.id, name, file)
	for _, block := range strings.Split(string(buf), "\n\n") {
		reader := strings.Contains(block, "bindPendingRelationReads") || strings.Contains(block, "handleFindUsages") || strings.Contains(block, "handleGetCallers")
		if !reader && !strings.Contains(block, "store_sqlite.") && !strings.Contains(block, "internal/indexer.") || strings.Contains(block, "dumpReadStacks") {
			continue
		}
		lines := strings.Split(block, "\n")
		fmt.Fprintf(&out, " %s %s\n", map[bool]string{true: "READER", false: "other"}[reader], lines[0])
		limit := 9
		if reader {
			limit = 26
		}
		for i := 1; i+1 < len(lines) && limit > 0; i += 2 {
			call, _, _ := strings.Cut(lines[i][strings.LastIndex(lines[i], "/")+1:], "(0x")
			at := lines[i+1][strings.LastIndex(lines[i+1], "/")+1:]
			at, _, _ = strings.Cut(at, " +")
			fmt.Fprintf(&out, "   %s %s\n", call, at)
			limit--
		}
	}
	readTraceMu.Lock()
	_, _ = readTraceFile.WriteString(out.String())
	readTraceMu.Unlock()
}

var readTraceSeen sync.Map

// readEntryAge is the time in ms since a question met this entry first.
func readEntryAge(entry *projectionEntry) int64 {
	first, _ := readTraceSeen.LoadOrStore(entry, time.Now())
	return time.Since(first.(time.Time)).Milliseconds()
}
END_OF_TRACE
cat > $U/t/hooks.py <<'END_OF_HOOKS'
import pathlib, re, sys
d = pathlib.Path(sys.argv[1]) / 'internal/mcp'


def swap(name, pairs):
    f = d / name
    t = f.read_text()
    for old, new, times in pairs:
        n = t.count(old)
        if n != times:
            sys.exit(f'{name}: {n} instead of {times} x {old.strip()[:90]}')
        t = t.replace(old, new)
    f.write_text(t)


swap('projected_source_retry.go', [('\t\tlegacy, known := s.legacyToolName(&req)\n', '\t\tlegacy, known := s.legacyToolName(&req)\n\t\tctx, endTrace := beginReadTrace(ctx, legacy)\n\t\tdefer endTrace()\n', 1)])
swap('projected_relation_reads.go', [('\treturn s.ensureProjected(ctx, paths)\n', '\tdoneBind := readPhase(ctx, "bind", "")\n\tbound, bindErr := s.ensureProjected(ctx, paths)\n\tdoneBind(readNote("files", len(paths), "routed", view.routed(), "deferred", len(requestDeferredProjectionFiles(bound)), "err", bindErr))\n\treturn bound, bindErr\n', 1)])
swap('projected_reads.go', [
    ('\t\tentry, err := s.projectCurrentTrackedFile(buildCtx, ctx, abs, graphPath, rel)\n',
     '\t\tdoneProject := readPhase(ctx, "project", graphPath)\n\t\tentry, err := s.projectCurrentTrackedFile(buildCtx, ctx, abs, graphPath, rel)\n\t\tdoneProject(readNote("entry", entry != nil, "err", err, "window", buildCtx.Err()))\n', 1),
    ('\t\t\tif s.retireSelectedProjection(buildCtx, ctx, entry) {\n',
     '\t\t\tdoneRetire := readPhase(ctx, "retire", graphPath)\n\t\t\tretiredNow := s.retireSelectedProjection(buildCtx, ctx, entry)\n\t\t\tdoneRetire(readNote("retired", retiredNow, "window", buildCtx.Err(), "commit", entry.commitSeq != 0, "suspect", entry.suspect.Load(), "age", readEntryAge(entry)))\n\t\t\tif retiredNow {\n', 1),
    ('\t\t\t\tcarried, carryErr = projectedFileVisibility(buildCtx, s.requestSelectedBaseReader(ctx), entry)\n',
     '\t\t\t\tdoneCarry := readPhase(ctx, "carry", graphPath)\n\t\t\t\tcarried, carryErr = projectedFileVisibility(buildCtx, s.requestSelectedBaseReader(ctx), entry)\n\t\t\t\tdoneCarry(readNote("err", carryErr))\n', 1),
    ('\traw, _, err := files.ReadRegularFile(buildCtx, filepath.ToSlash(readPath), 1<<20)\n',
     '\tdoneFile := readPhase(buildCtx, "project.file", graphPath)\n\traw, _, err := files.ReadRegularFile(buildCtx, filepath.ToSlash(readPath), 1<<20)\n\tdoneFile("")\n', 1),
    ('\tprojection, err := idx.ProjectSource(buildCtx, s.overlayOwnerAbsPath(requestCtx, abs), raw)\n',
     '\tdoneParse := readPhase(buildCtx, "project.parse", graphPath)\n\tprojection, err := idx.ProjectSource(buildCtx, s.overlayOwnerAbsPath(requestCtx, abs), raw)\n\tdoneParse(readNote("err", err))\n', 1),
    ('\t\theld, err := s.selectedViewHoldsProjection(buildCtx, requestCtx, entry)\n',
     '\t\tdoneHeld := readPhase(buildCtx, "project.held", graphPath)\n\t\theld, err := s.selectedViewHoldsProjection(buildCtx, requestCtx, entry)\n\t\tdoneHeld(readNote("held", held, "err", err))\n', 1),
    ('\tfiles, err := graph.ContractFileNodesContext(ctx, base, entry.repoPrefix, []string{entry.graphPath})\n',
     '\tdoneNodes := readPhase(ctx, "carry.nodes", entry.graphPath)\n\tfiles, err := graph.ContractFileNodesContext(ctx, base, entry.repoPrefix, []string{entry.graphPath})\n\tdoneNodes(readNote("rows", len(files[entry.graphPath]), "unresolved", len(unresolved)))\n', 1),
    ('\toutgoing, truncated, err := graph.GetOutEdgesByNodeIDsWithMetadataContext(ctx, base, ids, graph.ContractProjectionRowLimit)\n',
     '\tdoneOut := readPhase(ctx, "carry.links", entry.graphPath)\n\toutgoing, truncated, err := graph.GetOutEdgesByNodeIDsWithMetadataContext(ctx, base, ids, graph.ContractProjectionRowLimit)\n\tdoneOut(readNote("nodes", len(outgoing)))\n', 1),
    ('\ttargets, err := graph.ContractSourceNodesContext(ctx, base, targetIDs)\n',
     '\tdoneTargets := readPhase(ctx, "carry.targets", entry.graphPath)\n\ttargets, err := graph.ContractSourceNodesContext(ctx, base, targetIDs)\n\tdoneTargets(readNote("ids", len(targetIDs), "rows", len(targets)))\n', 1),
])
swap('selected_projection_retirement.go', [
    ('func (p *selectedProjectionStore) validateLayers() error {\n', 'func (p *selectedProjectionStore) validateLayers() error {\n\tdefer readPhase(p.ctx, "retire.layers", p.entry.graphPath)(readNote("layers", len(p.sources)))\n', 1),
    ('\t\tif _, err := checked.LayerConstantValueProjectionContext(p.ctx, nil, nil); err != nil {\n',
     '\t\tdoneLayer := readPhase(p.ctx, "retire.layer", p.entry.graphPath)\n\t\t_, err = checked.LayerConstantValueProjectionContext(p.ctx, nil, nil)\n\t\tdoneLayer("")\n\t\tif err != nil {\n', 1),
    ('\tproof, err := p.checked.ReadConstantValueProjectionContext(p.ctx, nil, []graph.ConstantFileKey{key})\n',
     '\tdoneProof := readPhase(p.ctx, "retire.proof", p.entry.graphPath)\n\tproof, err := p.checked.ReadConstantValueProjectionContext(p.ctx, nil, []graph.ConstantFileKey{key})\n\tdoneProof(readNote("same", proof.Files[key].ContentHash == p.entry.hash, "err", err))\n', 1),
    ('\trows, err := graph.ContractFileNodesContext(p.ctx, p.reader, p.entry.repoPrefix, []string{path})\n',
     '\tdoneNodes := readPhase(p.ctx, "retire.nodes", p.entry.graphPath)\n\trows, err := graph.ContractFileNodesContext(p.ctx, p.reader, p.entry.repoPrefix, []string{path})\n\tdoneNodes("")\n', 1),
])
f = d / 'tools_core.go'
t = f.read_text()
t, n1 = re.subn(r'^(\t+)(s\.confirmSymbolRefsOnDemand\(ctx, .*\))$', r'\1doneConfirm := readPhase(ctx, "confirm", "")\n\1\2\n\1doneConfirm("")', t, flags=re.M)
t, n2 = re.subn(r'^(\t+)(sg := eng\.(?:FindUsagesScoped|GetCallers)\(id, opts\))$', r'\1doneQuery := readPhase(ctx, "query", "")\n\1\2\n\1doneQuery("")', t, flags=re.M)
t, n3 = re.subn(r'^(\t+)(cands = eng\.FindNameOnlyCandidates.*)$', r'\1doneNames := readPhase(ctx, "names", "")\n\1\2\n\1doneNames("")', t, flags=re.M)
f.write_text(t)
print(f'tools_core.go: {n1} confirm, {n2} query, {n3} names')
(d / 'read_trace.go').write_text(pathlib.Path(sys.argv[2]).read_text())
END_OF_HOOKS
git worktree add -q --detach $U/w/$1 "$2" || fail "no checkout of $1"
python3 $U/t/hooks.py $U/w/$1 $U/t/trace.go || fail "the hooks do not fit"
(cd $U/w/$1 && go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$3 -X main.commit=${2:0:9}" -o $U/bin/$1/gortex ./cmd/gortex/) 2> $U/build.txt || { tail -30 $U/build.txt; fail "the build of $1 failed"; }
echo "$1: $(HOME=$U/t $U/bin/$1/gortex version 2>&1 | head -1), built from $2"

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
if true; then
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

cat > $U/t/questions.py <<'END_OF_QUESTIONS'
"""What is said at the top of the script."""
import random, statistics, traceback
from lib import *

V, REPO = os.environ['VERSION'], 'zap'
TRACE = str(W / 'trace.jsonl')
ROUNDS, QUESTIONS = 5, 250
GAPS = (1.0, .3, 1.5, .3, 1.0, .6, 1.5, 1.5)
ASK, SAVES = 'upcheck0x', [('options.go', 'func upcheck0x() int { return %d }'), ('logger.go', 'func (log *Logger) upcheckLevel() int { return %d }')]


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
    d = Daemon(b, name, GORTEX_READ_TRACE=TRACE)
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


ERRORS = Counter()


def no_answer(bad, text):
    r = refused(bad, text)
    if r:
        code = re.search(r'"?error_code"?[:=]\s*"?([a-z_]+)', text)
        ERRORS[(code[1] if code else "no code") + " | " + re.sub(r"\s+", " ", re.sub(r"[0-9a-f]{12,}|\d+", "N", text))[:260]] += 1
    return r


def refused(bad, text):
    if bad:
        return True
    try:
        o = json.JSONDecoder().raw_decode(text, text.index('{'))[0]
        return 'error_code' in o or 'edges' not in o
    except (ValueError, TypeError):
        return True


def arguments(tool, symbol):
    return {'id': symbol, 'max_bytes': 0, 'format': 'json', **({'depth': 1, 'limit': 5000} if tool == 'get_callers' else {'limit': 0})}


def choose(b):
    """[(tool, symbol)]: the project's own symbols that have users, in an order that does not depend on the version"""
    sql = "SELECT to_id, count(*), sum(kind = 'calls') FROM edges WHERE view_gen = 0 AND kind IN ('calls', 'references', 'reads', 'writes', 'instantiates', 'typed_as') GROUP BY to_id"
    try:
        rows = one(b.store, sql)
    except sqlite3.Error:
        rows = one(b.store, sql.replace('SELECT to_id,', 'SELECT (SELECT text FROM symbol_ids WHERE key = to_key),').replace('GROUP BY to_id', 'GROUP BY to_key'))
    some = sorted(((hashlib.sha256(t.encode()).hexdigest(), t, calls) for t, n, calls in rows if t and t.startswith(REPO + '/') and '::' in t and 'unresolved::' not in t and '#' not in t))
    jobs = [('find_usages', t) for _, t, calls in some[:QUESTIONS * 3 // 5]] + [('get_callers', t) for _, t, calls in some if calls][:QUESTIONS * 2 // 5]
    random.Random(5).shuffle(jobs)
    return jobs


def busy(b, m, root, jobs, i, number, log):
    lock, broken = threading.Lock(), []
    now = {'save': -1, 'n': 0, 'at': time.time(), 'end': False}
    readers = [Mcp(b, 'questions-test', root, GORTEX_TOOLS='full') for _ in range(2)]

    def work(r):
        try:
            while True:
                with lock:
                    if now['end']:
                        return
                    save, n, saved = now['save'], now['n'], now['at']
                    now['n'] += 1
                tool, symbol = jobs[((i * len(GAPS) + save + 1) * 37 + n) % len(jobs)]
                at = time.time()
                bad, text = r.tool(tool, arguments(tool, symbol))
                with lock:
                    log.append((tool, at, at - saved, (time.time() - at) * 1000, no_answer(bad, text), 'pending' in text, len(text)))
        except Exception as e:
            broken.append(f'{type(e).__name__}: {e}')
    threads = [threading.Thread(target=work, args=(r,), daemon=True) for r in readers]
    for t in threads:
        t.start()
    time.sleep(.5)
    saves = []
    for k, gap in enumerate(GAPS):
        file, form = SAVES[k % 2]
        begin = time.time()
        change(m, root, file, form % number[k % 2], form % (number[k % 2] + 1))
        number[k % 2] += 1
        with lock:
            now.update(save=k, n=0, at=time.time())
        saves.append((begin, now['at']))
        time.sleep(gap)
    with lock:
        now['end'] = True
    for t in threads:
        t.join(200)
    for r in readers:
        r.close()
    if broken:
        raise Fail(f'a reader stopped: {broken}')
    return saves


def middle(x, p=.5):
    x = sorted(x)
    return round(x[min(len(x) - 1, int(len(x) * p))], 1) if x else None


def table(title, rows):
    """rows: trace lines; the steps with the middle and the nine-of-ten time over the questions that have them"""
    print(f'\n{title}: {len(rows)} questions, middle {middle([r["ms"] for r in rows])} ms, nine of ten within {middle([r["ms"] for r in rows], .9)} ms')
    steps = collections.OrderedDict()
    for r in rows:
        for x in r.get('marks') or ():
            steps.setdefault((x['p'], x.get('f', '').rsplit('/', 1)[-1]), []).append(x)
    for (p, f), xs in steps.items():
        notes = Counter(re.sub(r'age \d+|0x[0-9a-f]+', 'age N', x.get('note', ''))[:110] for x in xs).most_common(3)
        print(f'   {p:15} {f:12} in {len(xs):5}: at {middle([x["at"] for x in xs]):7} sum {middle([x["ms"] for x in xs]):7} / {middle([x["ms"] for x in xs], .9):7} ms, longest one {middle([x["max"] for x in xs]):7} / {middle([x["max"] for x in xs], .9):7}, times {middle([x["n"] for x in xs])}; {notes}')


def plans(b):
    print('\nThe reads of the open calls of a file, how the store does them and how long it takes here:')
    c = ro(b.store)
    gen = [g for g, in c.execute("SELECT DISTINCT view_gen FROM nodes WHERE file_path LIKE '%logger.go' ORDER BY 1")]
    new = c.execute("SELECT count(*) FROM pragma_table_info('edges') WHERE name = 'from_key'").fetchone()[0]
    for g in gen:
        for file in ('zap/logger.go', 'zap/options.go'):
            ids = [i for i, in c.execute('SELECT id FROM nodes INDEXED BY nodes_by_file WHERE file_path = ? AND view_gen = ?', (file, g))]
            marks = ','.join('?' * len(ids)) or "''"
            link = (f'SELECT edges.* FROM symbol_ids AS wanted CROSS JOIN edges INDEXED BY edges_by_from_line_kind WHERE wanted.text IN ({marks}) AND from_key = wanted.key AND view_gen = ? LIMIT 100001' if new else
                    f'SELECT * FROM edges WHERE from_id IN ({marks}) AND view_gen = ? LIMIT 100001')
            for name, sql, args in (('file nodes', 'SELECT * FROM nodes INDEXED BY nodes_by_file WHERE file_path IN (?) AND view_gen = ? LIMIT 100001', (file, g)), ('links', link, (*ids, g))):
                t = time.time()
                n = len(c.execute(sql, args).fetchall())
                took = (time.time() - t) * 1000
                plan = ' | '.join(r[3] for r in c.execute('EXPLAIN QUERY PLAN ' + sql, args))
                print(f'   layer {g} {file} {name}: {n} rows in {took:.2f} ms: {plan[:200]}')
    c.close()


def probe(b, m, root, tag):
    """how long until find_usages knows a use that was just saved, and what it says before"""
    reader = Mcp(b, 'questions-test', root, GORTEX_TOOLS='full')
    line = 'func upcheckUse(log *Logger) int { return log.upcheckLevel() + upcheck0x() }'
    old = line
    for k in range(4):
        new = line + f'\n\nfunc upcheckMore{k}() int {{ return upcheck0x() }}' if k % 2 == 0 else line
        want = k % 2 == 0
        name = f'upcheckMore{k if want else k - 1}'
        change(m, root, 'global.go', old, new)
        old, saved, n, first = new, time.time(), 0, None
        while time.time() - saved < 30:
            at = time.time()
            bad, text = reader.tool('find_usages', arguments('find_usages', 'zap/options.go::upcheck0x'))
            n += 1
            if n == 1:
                first = (time.time() - at, bad, text)
            if not bad and (name in text) == want:
                break
            time.sleep(.02)
        print(f'PROBE {tag} {k + 1}: the use that was {"added" if want else "removed"} is right after {time.time() - saved:.2f} s, answer {n}; the first answer took {first[0] * 1000:.0f} ms')
        if k < 2:
            print('   the first answer without its links:', re.sub(r'"(edges|nodes)":\[.*?\](?=,"|\})', r'"\1":[..]', first[2])[:1500])
        time.sleep(3)
    reader.close()


def main():
    b, d = start(V, V)
    root = b.repos / f'{REPO}-tree'
    b.git(b.path(REPO), 'worktree', 'add', '-q', str(root), 'work')
    m, t, why = Mcp(b, 'questions-test', root, GORTEX_TOOLS='core'), time.time(), 'not asked'
    while why:
        bad, text = m.tool('search_symbols', {'query': ASK, 'limit': 5}, 90)
        why = based(b, root) if not bad else text[:200]
        if why.startswith('active, ') and time.time() - t > 300:
            say(f'taken as it is after five minutes: {why}')
            break
        if time.time() - t > 900:
            raise Fail(f'the worktree is not ready after 900 s: {why}')
        time.sleep(5)
    rest(d)
    say(f'the worktree is ready after {time.time() - t:.0f} s')
    plans(b)
    jobs, number, log, saves = choose(b), [0, 0], [], []
    for i in range(ROUNDS):
        saves += busy(b, m, root, jobs, i, number, log)
        at = time.time()
        rest(d)
        say(f'round {i + 1}: {len(log)} questions so far; at rest after {time.time() - at:.0f} s')
    probe(b, m, root, V)
    rest(d)
    m.close()
    d.stop()
    lines, stacks = [], []
    for l in P(TRACE).read_text(errors='replace').splitlines():
        if l.startswith('{'):
            lines.append(json.loads(l))
        elif l.startswith('STACK'):
            stacks.append([l])
        elif stacks:
            stacks[-1].append(l)
    say(f'{len(lines)} lines in the time log, {len(stacks)} looks at long steps')
    for tool in ('find_usages', 'get_callers'):
        for low, high in ((0, .5), (.5, 1), (1, 3)):
            x = [r for r in log if r[0] == tool and low <= r[2] < high and r[1] > saves[0][0]]
            print(f'RESULT {V} {tool}, asked {low} to {high} s after a save: {len(x)} questions, middle {middle([r[3] for r in x])} ms, nine of ten within {middle([r[3] for r in x], .9)} ms, {sum(r[4] for r in x)} without an answer, {sum(r[5] for r in x)} with "pending"')
    def since(r):
        past = [e for a, e in saves if e <= r['start']]
        return r['start'] - past[-1] if past else 1e9
    for tool in ('find_usages', 'get_callers'):
        mine = [r for r in lines if r['tool'] == tool and since(r) < 4]
        table(f'STEPS {V} {tool}, up to 0.5 s after a save', [r for r in mine if since(r) < .5])
        table(f'STEPS {V} {tool}, 0.5 to 4 s after a save', [r for r in mine if since(r) >= .5])
        pend = Counter(re.sub(r' .*', '', x.get('note', '').replace('files ', '')) for r in mine for x in (r.get('marks') or ()) if x['p'] == 'bind')
        ages = [int(re.search(r'age (\d+)', x['note'])[1]) for r in mine for x in (r.get('marks') or ()) if x['p'] == 'retire' and 'age' in x.get('note', '')]
        print(f'   pending files per question that bound some: {dict(pend)}; {len(mine)} questions in all; age of an entry: middle {middle(ages)} ms, nine of ten {middle(ages, .9)} ms')
    print('\nThe first 14 questions after the third save, whole:')
    for r in [r for r in lines if r['start'] > saves[2][1]][:14]:
        print(f'   {r["start"] - saves[2][1]:.3f} s {r["tool"]} {r["ms"]} ms: ' + ' '.join(f'{x["p"]}[{x.get("f", "").rsplit("/", 1)[-1]}]@{x["at"]}={x["ms"]}x{x["n"]}({x.get("note", "")})' for x in r.get('marks') or ()))
    print('\nHow the readers were waiting in the long steps:')
    kinds = Counter()
    for s in stacks:
        for l in s:
            if l.startswith(' READER'):
                kinds[s[0].split(' part ')[1] + ' ' + re.sub(r'goroutine \d+', 'goroutine', l.strip())] += 1
    for k, n in kinds.most_common(30):
        print(f'   {n:3} x {k}')
    for s in stacks[:3] + stacks[20:22] + stacks[40:41]:
        print('\n'.join(s[:120]))
    for k, n in ERRORS.most_common(8):
        print(f'RESULT error {n} x {k}')
    print(f'RESULT {V}: measured, {ROUNDS} rounds')
    return True


def give_up():
    time.sleep(max(1, left()))
    print(f'RESULT {V}: BAD, the time is over', flush=True)
    quit_all()
    os._exit(1)


threading.Thread(target=give_up, daemon=True).start()
good = False
try:
    good = main()
except Exception as e:
    print(''.join(traceback.format_exception(e))[-2500:], flush=True)
    print(f'RESULT {V}: BAD, {type(e).__name__}: {str(e)[:600]}', flush=True)
quit_all()
sys.exit(0 if good else 1)
END_OF_QUESTIONS
step "measure"
cd $U/t && python3 -u questions.py
