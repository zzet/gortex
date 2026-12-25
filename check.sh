#!/bin/bash
# Which files does a commit's build read in two versions? gitea, a worktree with one commit layer. Prints the difference, and what leads to two files.
set -uo pipefail
RUN=1 DRY=0
export DRY PART=${PART:-1} BEGAN; BEGAN=$(date +%s)
BASE='c24e587799cc1f4431eec11e47e4d6da2ecfe00c 9c9e5c224a63a3d6104ede376fc38ddbf76a17e2' VERSION=release/v0.64.15
export VERSION
HISTORY=37fe65a1b9b4ac8bed8810176431e6d906cdb966
export NAME KEYS SWITCHES=0
case $RUN$PART in
  1*) NAME=gitea KEYS="main older";;
  2*) NAME=argo-cd KEYS="main links fields" SWITCHES=1;;
esac
if [ $DRY = 1 ]; then case $PART in 1) NAME=caddy KEYS="main links fields" SWITCHES=0;; *) NAME=argo-cd KEYS="main links fields" SWITCHES=1;; esac; fi
W=/mnt/w
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/w
sudo mkdir -p $W/tmp && sudo chown -R "$(id -u)" $W || exit 1
export W TMPDIR=$W/tmp
echo "project: $NAME; versions: $KEYS; processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(nproc) of them; memory: $(free -m | awk 'NR==2{print $2}') MiB"
df -h $W | tail -1
echo "writing 2 GiB with a sync at the end: $(dd if=/dev/zero of=$W/dd bs=1M count=2048 conv=fsync 2>&1 | tail -1)"; rm -f $W/dd
command -v zstd > /dev/null || { echo "RESULT BAD no zstd"; exit 1; }
here=$PWD
for c in $BASE; do git cat-file -e "$c^{commit}" || { echo "RESULT BAD $c is not there"; exit 1; }; done
for v in $KEYS; do
  c=${BASE% *}; [ $v = main ] || c=${BASE#* }
  git worktree add -q --detach $W/src-$v "$c" && cd $W/src-$v || exit 1
  # Every version also says how long a commit's build took and how many files it has read. Nothing else is changed.
  perl -0pi -e 's/(\n\tif report\.ClosureTruncated \{\n\t\tfields := append\()/\n\tc.logger.Info("check: commit layer built", zap.Int64("generation", generationID), zap.Int("changed", report.ChangedFiles), zap.Int("added", report.AddedFiles), zap.Int("deleted", report.DeletedFiles), zap.Int("closure", report.ClosureFiles), zap.Bool("truncated", report.ClosureTruncated), zap.Float64("seconds", time.Since(started).Seconds()))$1/' internal/indexer/checkout_coordinator.go
  [ "$(git diff --numstat | awk '{print $1, $2}')" = "1 0" ] || { echo "RESULT BAD the extra line is not in $v"; git diff --stat; exit 1; }
  cat > internal/indexer/zz_files.go <<'GO'
package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

var zzPaths = []string{"project/services/auth/source/ldap/source_sync.go", "project/services/auth/source/oauth2/source_sync.go"}

func zzWrite(file, text string) {
	f, err := os.OpenFile(filepath.Join(os.Getenv("TMPDIR"), file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString(text)
		_ = f.Close()
	}
}

func zzClosure(id int64, r BuildReport) {
	zzWrite("zz-closure.txt", fmt.Sprintf("== %d\n", id))
	for name, paths := range map[string][]string{"read": r.ClosurePaths, "dependent": r.ClosureDependentPaths, "declared": r.ClosureDeclaredPaths} {
		for _, p := range paths {
			zzWrite("zz-closure.txt", name+" "+p+"\n")
		}
	}
}

func zzAt(step string, dependents, declared map[string]struct{}) {
	for _, p := range zzPaths {
		_, a := dependents[p]
		_, b := declared[p]
		zzWrite("zz-why.txt", fmt.Sprintf("%s: %s dependent %v, declared %v; sets %d and %d\n", step, p, a, b, len(dependents), len(declared)))
	}
}

func zzWhy(ctx context.Context, step string, req BuildRequest, ids []string, in bool) {
	edges := req.Base.GetOutEdgesByNodeIDs(ids)
	if in {
		edges = req.Base.GetInEdgesByNodeIDs(ids)
	}
	shown := map[string]int{}
	for _, rows := range edges {
		for _, e := range rows {
			if e == nil {
				continue
			}
			end := e.To
			if in {
				end = e.From
			}
			for _, p := range zzPaths {
				if graph.IDFile(end) != p || !closureCarriesEdge(e.Kind) {
					continue
				}
				if shown[p]++; shown[p] <= 12 {
					zzWrite("zz-why.txt", strings.Join([]string{step, string(e.Kind), e.From, e.To, e.FilePath, fmt.Sprint(e.Line), string(e.Origin)}, " | ")+"\n")
				}
			}
		}
	}
	zzWrite("zz-why.txt", fmt.Sprintf("%s: %d symbols, links to the two files: %v\n", step, len(ids), shown))
}
GO
  perl -0pi -e 's/(\n\tc\.logger\.Info\("check: commit layer built")/\n\tzzClosure(generationID, report)$1/' internal/indexer/checkout_coordinator.go
  perl -0pi -e 's/(\n\tclock\.lap\("closure_seed_ids"\))/$1\n\tzzAt("introduced", dependents, declared)\n\tzzWhy(ctx, "back from the changed", req, seedNodeIDs.reverse, true)\n\tzzWhy(ctx, "on from the changed", req, seedNodeIDs.all, false)/; s/(\n\tclock\.lap\("closure_dependents"\))/$1\n\tzzAt("dependents", dependents, declared)/; s/(\n\tclock\.lap\("closure_dependencies"\))/$1\n\tzzAt("dependencies", dependents, declared)/; s/(\n\t\tif err := b\.collectDependencies\(ctx, req, admittedDependents, nodeIDs, declared\); err != nil \{)/\n\t\tzzWhy(ctx, "on from the dependents", req, nodeIDs, false)$1/; s/(\n\tclock\.lap\("closure_forward_hop"\))/$1\n\tzzAt("forward", dependents, declared)/' internal/indexer/builder_closure.go
  git diff --numstat
  [ "$(grep -c 'zz[AW]' internal/indexer/builder_closure.go) $(grep -c zzClosure internal/indexer/checkout_coordinator.go)" = "7 1" ] || { echo "RESULT BAD the extra lines are not in $v"; exit 1; }
  cat > internal/indexer/zz_dump_test.go <<'GO'
package indexer

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestZZDump writes the project's links to a file, one per line: as the worktree is served them, or without a worktree those of the main folder.
func TestZZDump(t *testing.T) {
	store, err := store_sqlite.Open(os.Getenv("ZZ_STORE"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	var edges []*graph.Edge
	if checkout := os.Getenv("ZZ_CHECKOUT"); checkout != "" {
		m := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}
		view, err := m.MaterializeCheckout(context.Background(), checkout)
		require.NoError(t, err)
		defer view.Close()
		edges = view.Reader.AllEdges()
	} else {
		edges = store.AtGeneration(0).AllEdges()
	}
	out, err := os.Create(os.Getenv("ZZ_OUT"))
	require.NoError(t, err)
	w := bufio.NewWriterSize(out, 1<<20)
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ")
	for _, e := range edges {
		if e == nil || !strings.HasPrefix(e.FilePath, "project/") {
			continue
		}
		label := e.ConfidenceLabel
		if label == "" {
			label = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
		}
		row := []string{string(e.Kind), e.From, e.To, e.FilePath, fmt.Sprint(e.Line), string(e.Origin), label}
		for i := range row {
			row[i] = clean.Replace(row[i])
		}
		_, err = w.WriteString(strings.Join(row, "\t") + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
	require.NoError(t, out.Close())
}

// TestZZReads says how long it takes to read all links that start at one symbol: the first time, and the median of 40 more.
func TestZZReads(t *testing.T) {
	store, err := store_sqlite.Open(os.Getenv("ZZ_STORE"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	reader := graph.Reader(store.AtGeneration(0))
	if checkout := os.Getenv("ZZ_CHECKOUT"); checkout != "" {
		m := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}
		view, err := m.MaterializeCheckout(context.Background(), checkout)
		require.NoError(t, err)
		defer view.Close()
		reader = view.Reader
	}
	for _, id := range strings.Fields(os.Getenv("ZZ_IDS")) {
		var took []float64
		count := 0
		for range 41 {
			begun := time.Now()
			count = len(reader.GetOutEdges(id))
			took = append(took, float64(time.Since(begun).Microseconds())/1000)
		}
		first := took[0]
		slices.Sort(took[1:])
		fmt.Printf("READ %s %d %.3f %.3f\n", id, count, first, took[21])
	}
}
GO
  echo "$v: $(git log -1 --format='%h %s'), $(grep -hE '^const ResolutionSemanticsVersion' internal/resolver/version.go)"
  go build -o $W/gortex-$v ./cmd/gortex && go test -c -o $W/links-$v ./internal/indexer || { echo "RESULT BAD build of $v"; exit 1; }
  cd "$here" && git worktree remove --force $W/src-$v
done
TIP=HEAD
case $NAME in
  gortex) git clone -q --no-tags --no-hardlinks "$here" $W/seed && git -C $W/seed checkout -q --detach $HISTORY; TIP=$HISTORY;;
  gitea) git clone -q --no-tags --single-branch --branch v1.25.0 https://github.com/go-gitea/gitea $W/seed;;
  argo-cd) git clone -q --no-tags --single-branch --branch v3.6.0 https://github.com/argoproj/argo-cd $W/seed;;
  caddy) git clone -q --no-tags --single-branch --branch v2.9.1 https://github.com/caddyserver/caddy $W/seed;;
esac
export TIP; git -C $W/seed rev-parse -q --verify "$TIP^{commit}" || { echo "RESULT BAD no project"; exit 1; }
cp -al "$(go env GOCACHE)" $W/gocache 2> /dev/null || { rm -rf $W/gocache; cp -a "$(go env GOCACHE)" $W/gocache; }; go clean -cache; du -sh $W/gocache $W/seed | xargs; echo "ready to start after $((($(date +%s) - BEGAN) / 60)) minutes"
cat > $W/check.py <<'PY'
import base64, collections, concurrent.futures, json, lzma, math, os, pathlib, queue, re, shutil, signal, socket, sqlite3, statistics, subprocess, sys, threading, time

P = pathlib.Path
W, PART, NAME, DRY, TIP, BEGAN = P(os.environ['W']), int(os.environ['PART']), os.environ['NAME'], os.environ['DRY'] == '1', os.environ['TIP'], float(os.environ['BEGAN'])
KEYS, SWITCHES = os.environ['KEYS'].split(), os.environ['SWITCHES'] == '1'   # which versions, and whether only switches are measured
LABEL = {'main': os.environ['VERSION'], 'older': 'v0.64.14'}
QUIET, MIB, END = 40, 2**20, BEGAN + 165 * 60
FAR, STEP = (210, 700), (22, 40)
REST = 12 if DRY else 40   # minutes that the links need at the end
# Which states are compared with a new index. The links don't depend on the machine, so the two parts of gitea share them; the stack of two layers is read in both.
STATES = ()
PLAN = [('away', n, 6) for n in range(1, 3 if DRY else 11)] if SWITCHES else [('commit', 1, REST), ('commit', 2, REST), ('commit', 3, REST), ('second', None, REST), ('small', 0, REST), ('small', 1, REST),
        ('switch', None, REST), ('small', 2, REST), ('small', 3, REST)]
PLAN = [('stack', None, REST)]
GOMODCACHE = subprocess.run(['go', 'env', 'GOMODCACHE'], capture_output=True, text=True, check=True).stdout.strip()
SORT = os.environ | {'LC_ALL': 'C'}


def say(*a, **kw):
    print(*a, flush=True, **kw)


def minutes():
    return (time.time() - BEGAN) / 60


def run(*a, cwd=None, env=None, check=True):
    r = subprocess.run([str(x) for x in a], cwd=cwd, env=env, capture_output=True, text=True, errors='replace')
    if check and r.returncode:
        say('RESULT BAD', ' '.join(str(x) for x in a)[:160], (r.stdout + r.stderr)[-2500:])
        os._exit(1)
    return r.stdout


def data(what, value):
    """A list or table for the evaluation, packed."""
    text = base64.b64encode(lzma.compress(json.dumps(value, ensure_ascii=False).encode('utf-8', 'surrogatepass'), preset=6)).decode()
    parts = [text[i:i + 3000] for i in range(0, len(text), 3000)]
    for i, t in enumerate(parts):
        say(f'DATA {what} {i + 1}/{len(parts)} {t}')


# ---- the states of the project ------------------------------------------------------------------------------------------

class History:
    """Picks the main folder's state M, the worktree's start A, three steps B, C and D, and a far state S on the other side."""

    def __init__(self, seed):
        self.seed, self.known = seed, {}
        self.line = run('git', 'rev-list', '--first-parent', '--reverse', '-n', '900', TIP, cwd=seed).split()

    def apart(self, a, b):
        if (a, b) not in self.known:
            self.known[a, b] = len(run('git', 'diff', '--name-only', '--no-renames', self.line[a], self.line[b], cwd=self.seed).splitlines())
        return self.known[a, b]

    def first(self, start, way, low, high):
        """The first state on this way that is at least `low` paths apart, if it is not more than `high`."""
        i = start + way
        while 0 <= i < len(self.line):
            n = self.apart(start, i)
            if n >= low:
                return i if n <= high else None
            i += way
        return None

    def pick(self):
        for m in range(len(self.line) - 5, 0, -1):
            chain = [self.first(m, 1, *FAR)]
            while chain[-1] is not None and len(chain) < 4:
                chain.append(self.first(chain[-1], 1, *STEP))
            far = self.first(m, -1, *FAR) if chain[-1] is not None else None
            if far is None:
                continue
            a, b, c, d = chain
            # The far state gets no closer parent: from D and from A it is further away than half of its way from M.
            if min(self.apart(d, far), self.apart(a, far)) < (self.apart(m, far) + 1) // 2:
                continue
            near = next((i for i in [*range(d - 1, 0, -1), *range(d + 1, len(self.line))] if i not in chain and 8 <= self.apart(d, i) <= 40 and all(self.apart(x, i) for x in chain)), None)
            if near is None:
                continue
            return m, a, b, c, d, far, near
        say(f'RESULT BAD no fitting states among {len(self.line)}')
        os._exit(1)

    def targets(self):
        """For switches: the main folder's state, a start, and states further and further away on both sides in turn."""
        steps = (60, 110) if DRY else (60, 110, 160, 210, 260)
        for m in range(len(self.line) * 3 // 4, 0, -1):
            up, down = ([self.first(m, way, n, n + 90) for n in steps] for way in (1, -1))
            start = self.first(m, 1, 25, 59)
            both = [x for pair in zip(up, down) for x in pair]
            if start is None or None in both or len({start, *both}) != len(both) + 1:
                continue
            return {'M': m, 'A': start} | {f'T{n}': i for n, i in enumerate(both, 1)}
        say(f'RESULT BAD no fitting states among {len(self.line)}')
        os._exit(1)


# ---- a daemon -----------------------------------------------------------------------------------------------------------

class Session:
    """One agent: its own `gortex mcp` process, started in the worktree."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd, self.lock = 0, queue.Queue(), str(cwd), threading.RLock()
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env | {'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'check', 'version': '1'}}, 300)
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        for text in self.p.stdout:
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if 'id' in m and 'method' not in m:
                self.replies.put(m)

    def send(self, m):
        self.p.stdin.write(json.dumps(m) + '\n')
        self.p.stdin.flush()

    def rpc(self, method, params, limit):
        with self.lock:
            self.n += 1
            end = time.time() + limit
            self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
            while True:
                try:
                    m = self.replies.get(timeout=max(.01, end - time.time()))
                except queue.Empty:
                    return {'error': {'message': f'no answer in {limit} s'}}
                if m['id'] == self.n:
                    return m

    def tool(self, name, arguments, wait=90):
        """(refused, text)"""
        m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, wait)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        return bool(r.get('isError')), '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')


class Daemon:
    def __init__(self, key, label, root=None, binary=None):
        self.key, self.label, self.binary = key, label, str(binary or W / f'gortex-{key}')
        self.root = root = root or W / key
        self.repo, self.tree, self.near = root / 'project', root / 'tree', root / 'near'
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GOCACHE=str(root / 'gocache'), GOMODCACHE=GOMODCACHE, GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[advice]\n\tdetachedHead = false\n[protocol "file"]\n\tallow = always\n')
        self.store, self.out = root / 'store.sqlite', open(root / 'daemon.txt', 'a')
        self.rows, self.running, self.agents, self.agent, self.p, self.over = {}, True, [], None, None, False

    def start(self):
        begun = time.time()
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('status') is None:
            if time.time() - begun > 300 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)
        threading.Thread(target=self.watch, daemon=True).start()

    def fail(self, why):
        say(f'RESULT BAD {self.label}: {why}', '\n'.join(t[:600] for t in (self.root / 'daemon.txt').read_text(errors='replace').split('\n')[-40:]))
        os._exit(1)

    def stop(self):
        self.over = True
        self.p.terminate()
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            self.p.kill()

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(120)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def proc(self, file):
        try:
            return open(f'/proc/{self.p.pid}/{file}').read()
        except OSError:
            return ''

    def written(self):
        m = re.search(r'^write_bytes: (\d+)', self.proc('io'), re.M)
        return int(m[1]) if m else 0

    def processor(self):
        f = self.proc('stat').rsplit(')', 1)[-1].split()
        return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK') if f else 0

    def ask(self, sql, *a):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=120)
        try:
            return db.execute(sql, a).fetchall()
        finally:
            db.close()

    def watch(self):
        """Four times a second: which layers and bases the store lists, and when each state began."""
        db = None
        while not self.over:
            time.sleep(.25)
            try:
                db = db or sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=1, check_same_thread=False)
                listed = db.execute('SELECT generation_id, generation_kind, base_generation_id, state, covered_files, tree_oid FROM view_generations').fetchall()
                there = {r[0] for r in listed}
                for i, row in self.rows.items():
                    if i not in there and row['states'][-1][1] != 'gone':
                        row['states'].append((time.time(), 'gone', self.written()))
                for i, kind, base, state, files, tree in listed:
                    row = self.rows.setdefault(i, {'kind': kind, 'base': base or 0, 'tree': tree, 'states': []})
                    row['files'] = files
                    if not row['states'] or row['states'][-1][1] != state:
                        row['states'].append((time.time(), state, self.written()))
            except sqlite3.Error:
                pass

    def building(self):
        return any(r['states'][-1][1] == 'building' for r in list(self.rows.values()) if r['kind'] != 'contract_analysis')

    def rest(self, limit, quiet=QUIET):
        """Waits until the daemon is ready and has done almost nothing for a while. Returns when the rest began, or None."""
        start, marks = time.time(), []
        while time.time() - start < limit and self.p.poll() is None:
            probe = self.control('probe') or {}
            calm = probe.get('ready') and probe.get('enriched') and not self.building()
            marks = marks + [(time.time(), self.processor(), self.written())] if calm else []
            while marks and marks[-1][0] - marks[0][0] >= quiet:
                if marks[-1][1] - marks[0][1] < 3 and marks[-1][2] - marks[0][2] < 4 * MIB:
                    return marks[0][0]
                marks.pop(0)
            time.sleep(1)
        if self.p.poll() is not None:
            self.fail('the daemon ended')
        return None

    def git(self, cwd, *a):
        return run('git', *a, cwd=cwd, env=self.env)

    def lines(self, words, since=0.):
        """The daemon's own lines with one of these words, from this time on."""
        found = {}
        for f in (self.root / 'daemon.txt', self.root / 'daemon.log'):
            for line in open(f, errors='replace') if f.exists() else ():
                if re.search(words, line):
                    m = re.search(r'"ts":([\d.]+)', line)
                    if m and float(m[1]) >= since:
                        found[line[line.find('{'):]] = None
        return list(found)

    def signal(self, s):
        for p in (self.p, *(a.p for a in self.agents)):
            os.kill(p.pid, s)
        self.running = s == signal.SIGCONT

    def session(self, folder):
        a = Session(self, folder)
        self.agents.append(a)
        self.agent = a
        return a

    def size(self):
        pages, free, page = (self.ask(f'PRAGMA {n}')[0][0] for n in ('page_count', 'freelist_count', 'page_size'))
        return (pages - free) * page

    def files(self):
        return sum(f.stat().st_size for f in self.root.glob('store.sqlite*'))

    def route(self, folder):
        """The layers this worktree is served from, the upper one first: (number, kind, state, tree, files)."""
        who = self.ask('SELECT checkout_id FROM checkouts WHERE root_path = ?', str(folder))
        route = self.ask('SELECT commit_generation_id, dirty_generation_id, state FROM checkout_routes WHERE checkout_id = ?', who[0][0]) if who else []
        if not route:
            return '', '', []
        chain, g = [], route[0][1] or route[0][0]
        while g and len(chain) < 12:
            row = self.ask('SELECT generation_kind, state, tree_oid, covered_files, base_generation_id FROM view_generations WHERE generation_id = ?', g)[0]
            chain.append((g, *row[:4]))
            g = row[4]
        return who[0][0], route[0][2], chain


def ask_now_and_then(d):
    """The agent of the worktree in use asks something every ten seconds."""
    while not d.over:
        time.sleep(10)
        a = d.agent
        if a:
            with a.lock:
                if d.running:
                    a.tool('search_symbols', {'query': 'nothingHasThisName', 'limit': 5})


def pause(d):
    for a in d.agents:
        a.lock.acquire()
    d.signal(signal.SIGSTOP)
    for a in d.agents:
        a.lock.release()


def use(d):
    """Only one of them works at a time."""
    for o in daemons:
        if o is not d and o.running:
            pause(o)
    if not d.running:
        d.signal(signal.SIGCONT)
        if d.rest(900, 15) is None:
            say(f'  NOTE {d.label} did not come to rest before the step')


# ---- the steps ----------------------------------------------------------------------------------------------------------

results = collections.defaultdict(lambda: collections.defaultdict(list))   # step, version: one row a turn
copies, kept = {}, collections.defaultdict(dict)


def stored(d, layer):
    """How many rows of each table belong to this layer."""
    out = {}
    for (table,) in d.ask("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name"):
        columns = {r[1] for r in d.ask(f'PRAGMA table_xinfo("{table}")')}
        column = next((c for c in ('view_gen', 'generation_id') if c in columns), None)
        if column and table != 'view_generations':
            n = d.ask(f'SELECT count(*) FROM "{table}" WHERE {column} = ?', layer)[0][0]
            if n:
                out[table] = n
    return out


def step(d, name, title, folder, change, keep=True, quiet=QUIET):
    """Runs a step, waits until the worktree is served for its new commit and until everything rests, then says what it cost."""
    before, used, put, begun = max(d.rows, default=0), d.processor(), d.written(), time.time()
    change()
    moved = time.time() - begun
    target, served = d.git(folder, 'rev-parse', 'HEAD^{tree}').strip(), None
    while served is None:
        _, state, chain = d.route(folder)
        if state == 'active' and any(x[1] == 'commit' and x[2] == 'ready' and x[3] == target for x in chain):
            served = time.time() - begun
        elif time.time() - begun > 2400 or d.p.poll() is not None:
            d.fail(f'{title}: not served: {state} {chain}')
        else:
            time.sleep(.2)
    rested = d.rest(1800, quiet)
    end = rested or time.time()
    wrote, cpu = d.written() - put, d.processor() - used
    _, state, chain = d.route(folder)
    new = [i for i, r in sorted(d.rows.items()) if i > before and r['kind'] == 'commit']
    built = [json.loads(t[t.find('{'):]) for t in d.lines('check: commit layer built', begun)]
    rows = {i: stored(d, i) for i in new}
    mine = [x[0] for x in chain if x[1] == 'commit'][:1]
    seconds = [b['seconds'] for b in built if b['generation'] in mine]
    row = {'served': round(served, 2), 'rest': round(end - begun, 1), 'written': wrote, 'processor': round(cpu, 1), 'read': [b['changed'] + b['added'] + b['closure'] for b in built],
           'build': seconds[0] if len(seconds) == 1 else None, 'builds': len(built), 'rows': rows.get(mine[0]) if mine else None, 'size': d.size(), 'files': d.files(),
           'cut': [b['truncated'] for b in built], 'chain': [x[:3] + x[4:] for x in chain]}
    results[name][d.key].append(row)
    counts = row['rows'] or {}
    say(f'\nSTEP [{minutes():.0f} min] {d.label} | {title} | built in {row["build"] or 0:.2f} s ({len(built)} layers built) | served after {served:.1f} s | {"rests" if rested else "NO REST"} after {end - begun:.0f} s | '
        f'{cpu:.0f} s of processor time | {wrote / MIB:.0f} MiB written | files read {row["read"]}{" CUT SHORT" if any(row["cut"]) else ""} | rows stored {sum(counts.values())}: ' + ', '.join(f'{k} {v}' for k, v in counts.items()))
    say(f'  git took {moved:.1f} s; served from ' + ' over '.join(f'{g} ({kind}, {state}, {files} files)' for g, kind, state, _, files in chain) + f'; route {state}; store {row["size"] / MIB:.0f} MiB')
    for i, r in sorted(d.rows.items()):
        if i > before:
            say(f"  {i}: {r['kind']} over {r['base']}, {r.get('files')} files, " + ' '.join(f'{s} at {t - begun:.1f} s' for t, s, _ in r['states']))
    for t in d.lines('closer committed layer|not used as a build base|closure truncated|declined committed parent|build paused|build yielded|field lookup', begun)[:6]:
        say('  LOG', t[t.find('{'):].strip()[:420])
    free = re.search(r'^MemAvailable: +(\d+)', open('/proc/meminfo').read(), re.M)
    say(f'  memory: {int(free[1]) // 1024} MiB available; ' + ', '.join(f'{o.label} {int((re.search(r"^VmRSS:.*?([0-9]+)", o.proc("status"), re.M) or [0, 0])[1]) // 1024} MiB' for o in daemons + ([d] if d not in daemons else [])))
    data(f'step {d.key} {name}', row)
    layers = [x[0] for x in chain]
    if keep and name in STATES and not any(kept[d.key][n] == layers for n in kept[d.key]):
        kept[d.key][name] = layers
        begun = time.time()
        pause(d)
        for end in ('', '-wal'):
            f = P(str(d.store) + end)
            if f.exists():
                run('zstd', '-q', '-1', '-T4', '-f', f, '-o', W / 'kept' / f'{d.key}-{name}{end}.zst')
        copies[d.key, name] = d.route(folder)[0]
        run('sync')
        d.signal(signal.SIGCONT)
        say(f'  the store was kept in {time.time() - begun:.0f} s; {shutil.disk_usage(W).free / 2**30:.0f} GiB free')


def prepare(d):
    begun = time.time()
    shutil.copytree(W / 'seed', d.repo, symlinks=True)
    shutil.copytree(W / 'gocache', d.root / 'gocache', symlinks=True, copy_function=os.link)
    d.git(d.repo, 'checkout', '-q', '-B', 'main', at['M'])
    d.start()
    if subprocess.run([d.binary, 'track', '--loading-wait', '60m', str(d.repo)], cwd=d.repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('the repository could not be tracked')
    rested = d.rest(3000, 15)
    say(f'\n[{minutes():.0f} min] {d.label}, first index: {(rested or time.time()) - begun:.0f} s, store {d.size() / MIB:.0f} MiB')
    outside = d.ask("SELECT count(*), count(DISTINCT file_path) FROM nodes WHERE view_gen = 0 AND file_path LIKE 'external::%'")[0]
    say(f'  symbols of other modules in the index: {outside[0]} from {outside[1]} packages; the most: ' + ', '.join(f'{f.removeprefix("external::go:")} {n}' for f, n in
        d.ask("SELECT file_path, count(*) FROM nodes WHERE view_gen = 0 AND file_path LIKE 'external::%' GROUP BY 1 ORDER BY 2 DESC LIMIT 6")))
    d.git(d.repo, 'worktree', 'add', '-q', '-b', 'work', str(d.tree), at['start'])
    d.session(d.tree)
    threading.Thread(target=ask_now_and_then, args=(d,), daemon=True).start()
    # The shared base is made some time after the worktree was opened. A file that is written now and then keeps the worktree in use.
    start, last, n, paper = time.time(), time.time(), 0, d.tree / 'zz_note.md'
    while not any(r['kind'] == 'dedicated' and r['states'][-1][1] == 'ready' for r in list(d.rows.values())):
        if time.time() - start > 1800 or d.p.poll() is not None:
            d.fail(f'no shared base: {d.rows}')
        if time.time() - last > 60 and not d.building():
            last, n = time.time(), n + 1
            paper.write_text('# A note\n\n' + 'One more line.\n' * n)
        time.sleep(2)
    paper.unlink(missing_ok=True)
    time.sleep(3)
    d.rest(900, 15)
    say(f'[{minutes():.0f} min] {d.label}: the shared base was there after {time.time() - start:.0f} s, with {n} writes in the worktree; store {d.size() / MIB:.0f} MiB')
    # The first layer stands on the main folder's own index. Only after a move the worktree's layers stand on the shared base.
    step(d, 'first', f'the worktree moves to its start, {apart["M A"]} paths from the main folder', d.tree, lambda: d.git(d.tree, 'merge', '-q', '--ff-only', at['A']), keep=False, quiet=15)
    if len(results['first'][d.key][-1]['chain']) < 2:
        d.fail('the layer does not stand on the shared base')


def commit(d, n):
    a, b = 'ABCD'[n - 1:n + 1]
    step(d, f'commit{n}', f'commit {n} of {apart[f"{a} {b}"]} files, {apart[f"M {b}"]} paths from the main folder', d.tree, lambda: d.git(d.tree, 'merge', '-q', '--ff-only', at[b]))


def second(d):
    """Another worktree close to the first one's layer: its own layer stands on that one, so there are two commit layers."""
    def change():
        d.git(d.repo, 'worktree', 'add', '-q', '-b', 'second', str(d.root / 'second'), at['E'])
        d.agent = d.session(d.root / 'second')
    step(d, 'second', f'a second worktree, {apart["D E"]} paths from the first one', d.root / 'second', change)
    commits = [x for x in results['second'][d.key][-1]['chain'] if x[1] == 'commit']
    say(f'  {"the stack has two commit layers" if len(commits) == 2 else f"NOTE {len(commits)} commit layers, not two"}')


def stack(d):
    step(d, 'commit3', f'one commit of {apart["A D"]} files, {apart["M D"]} paths from the main folder', d.tree, lambda: d.git(d.tree, 'merge', '-q', '--ff-only', at['D']))


def small(d, n):
    if not n:
        d.git(d.repo, 'worktree', 'add', '-q', '-b', 'near', str(d.near), at['M'])
        d.near_agent = d.session(d.near)
        d.rest(900, 15)
    d.agent = d.near_agent

    def change():
        for k, f in enumerate(near_files if not n else near_files[n - 1:n]):
            with open(d.near / f, 'a') as out:
                out.write(f'\nfunc addedForThisCheck{n}x{k}(value int) int {{\n\treturn value + {n + k}\n}}\n')
        d.git(d.near, 'commit', '-q', '-a', '-m', f'add functions, {n}')
    step(d, f'small{n}', f'small commit {n}, one file' if n else 'the near worktree gets its five files', d.near, change, keep=n == 1, quiet=QUIET if n else 15)
    if n == 1 and d.key == 'main':
        at['near1'] = d.git(d.near, 'rev-parse', 'HEAD').strip()


def switch(d):
    d.agent = d.agents[0]
    step(d, 'switch', f'switch to a commit {apart["M S"]} paths from the main folder, {apart["D S"]} from here', d.tree, lambda: d.git(d.tree, 'checkout', '-q', '--detach', at['S']))


def away(d, n):
    d.agent = d.agents[0]
    step(d, f'switch{n}', f'switch {n} to a commit {apart[f"M T{n}"]} paths from the main folder', d.tree, lambda: d.git(d.tree, 'checkout', '-q', '--detach', at[f'T{n}']), keep=False, quiet=15)


# ---- the links ----------------------------------------------------------------------------------------------------------

def test(key, name, store, checkout, **more):
    env = os.environ | {'ZZ_STORE': str(store), 'ZZ_CHECKOUT': checkout} | more
    return run(W / f'links-{key}', '-test.run', f'^{name}$', '-test.v', '-test.timeout', '20m', cwd=W, env=env)


def dump(key, store, checkout, out):
    test(key, 'TestZZDump', store, checkout, ZZ_OUT=f'{out}.raw')
    run('bash', '-c', 'set -e; sort -u -S 1500M --parallel=4 "$0.raw" > "$0.full"; cut -f1-5 "$0.raw" | sort -u -S 1500M --parallel=4 > "$0"; rm "$0.raw"', out, env=SORT)
    return int(run('bash', '-c', 'wc -l < "$0"', out))


def lines_of(command, *files):
    p = subprocess.Popen(['bash', '-c', command, *map(str, files)], env=SORT, stdout=subprocess.PIPE, text=True, errors='replace')
    out = [t.rstrip('\n').split('\t') for t in p.stdout]
    p.wait()
    return out


BUILTIN = re.compile(r'(^|::)(builtin::|type::[a-z0-9]+$)')
OUTSIDE = re.compile(r'(^|::)(stdlib|external|ext|dep|module)::')
FIELD = {'reads', 'writes', 'accesses_field'}


def where_from(r):
    return 'a builtin' if BUILTIN.search(r[1]) else 'another module' if OUTSIDE.search(r[1]) else 'the project'


def summary(rows):
    return f'{len(rows)}' + (' (start at ' + ', '.join(f'{k} {n}' for k, n in collections.Counter(map(where_from, rows)).most_common()) + '; '
                             + ', '.join(f'{k} {n}' for k, n in collections.Counter(r[0] for r in rows).most_common(7)) + ')' if rows else '')


def show(state, what, rows, most=14):
    say(f'    {what}: {summary(rows)}')
    for r in rows[::max(1, len(rows) // most)][:most]:
        say('      ' + ' | '.join(x.removeprefix('project/') for x in r)[:300])


reads = collections.defaultdict(list)   # who, version, id: (links, first, median) of every round
ROUNDS = [KEYS, KEYS, KEYS[::-1], KEYS, KEYS[::-1], KEYS]   # the first round only fills the caches
wide = []    # the builtins that are read


def read_builtins(who, key, store, checkout):
    """How long does it take to read all links that start at a builtin?"""
    for text in test(key, 'TestZZReads', store, checkout, ZZ_IDS=' '.join(wide)).splitlines():
        if text.startswith('READ '):
            _, ident, n, first, middle = text.split()
            reads[who, key, ident].append((int(n), float(first), float(middle)))


def links(state):
    """Writes the links of all versions in one state. The new index comes later."""
    def one(key):
        store = W / f'look-{key}.sqlite'
        for end in ('', '-wal'):
            packed = W / 'kept' / f'{key}-{state}{end}.zst'
            if packed.exists():
                run('zstd', '-q', '-d', '-f', '--rm', packed, '-o', str(store) + end)
        return dump(key, store, copies[key, state], W / 'links' / f'{key}-{state}')
    n = {}
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        n = dict(zip(KEYS, pool.map(one, KEYS)))
    if state == 'second':
        found = collections.Counter(r[0] for r in lines_of('cut -f2 "$0"', W / 'links' / f'{KEYS[-1]}-{state}') if re.search(r'::(len|append)$', r[0]) and BUILTIN.search(r[0]))
        wide.extend(k for k, _ in found.most_common(2))
        for order in ROUNDS:
            for key in order:
                read_builtins('stack', key, W / f'look-{key}.sqlite', copies[key, state])
    for f in W.glob('look-*.sqlite*'):
        f.unlink()
    say(f'  [{minutes():.0f} min] {state}: ' + ', '.join(f'{LABEL[k]} {v} links' for k, v in n.items()) + f'; {shutil.disk_usage(W).free / 2**30:.0f} GiB free')


totals = collections.defaultdict(dict)


def places(state, wrong):
    """Every link at the places where an argument link of one version isn't in the new index."""
    for k in KEYS:
        rows = wrong[k]
        say(f'RESULT {NAME} {state} | {LABEL[k]} | wrong or left over, by kind and target: ' + ', '.join(f'{a} {b.removeprefix("project/")} {n}' for (a, b), n in collections.Counter((r[0], r[2]) for r in rows).most_common(40)))
        data(f'{k} {state} wrong', rows)
    spots = {(r[3], r[4]) for k in KEYS for r in wrong[k] if r[0] == 'arg_of'}
    # also every argument `new(T)` of a call of Sync in the migrations, whether the two agree or not
    sync = collections.Counter()
    for who in ('new', *KEYS):
        for line in open(W / 'links' / f'{who}-{state}.full', errors='replace'):
            r = line.rstrip('\n').split('\t')
            if r[0] == 'arg_of' and r[1].endswith('builtin::go::new') and re.search(r'[.:]Sync(#|$)', r[2]):
                sync[who, r[2], r[5], r[6]] += 1
                spots.add((r[3], r[4]))
    for (who, target, origin, label), n in sync.most_common():
        say(f'RESULT {NAME} {state} | {n} arguments `new` of a call of Sync lead to {target.removeprefix("project/")} in {"the new index" if who == "new" else LABEL[who]} ({origin}, {label})')
    at_spot = collections.defaultdict(dict)
    for who in ('new', *KEYS):
        for line in open(W / 'links' / f'{who}-{state}.full', errors='replace'):
            r = line.rstrip('\n').split('\t')
            if tuple(r[3:5]) in spots:
                at_spot[tuple(r[3:5])].setdefault(who, []).append(r[:3] + r[5:])
    data(f'{state} places', [[*k, v] for k, v in at_spot.items()])
    shapes = collections.Counter()
    for spot, v in at_spot.items():
        for k in KEYS:
            extra = [r for r in v.get(k, []) if r[0] in ('calls', 'references', 'arg_of') and r[:3] not in [x[:3] for x in v.get('new', [])]]
            shapes[k, tuple(sorted({(r[0], 'a builtin' if BUILTIN.search(r[1]) else 'the project', r[2].split('/')[-1], *r[3:]) for r in extra}))] += 1
    for (k, shape), n in shapes.most_common(40):
        say(f'  {n} places in {state} with {LABEL[k]} have these links that the new index does not have: {shape}')
    shown = 0
    for spot, v in sorted(at_spot.items()):
        if shown < 6 and any(r[1].endswith('builtin::go::new') for k in KEYS for r in v.get(k, [])):
            shown += 1
            say(f'  {spot[0]}:{spot[1]}')
            for who in ('new', *KEYS):
                for r in v.get(who, []):
                    say(f'    {who}: ' + ' | '.join(x.removeprefix('project/') for x in r))


def truth(state, d, commit_id):
    """A new index of the same files, and which of the links are right."""
    root = W / f'new-{state}'
    fresh = Daemon('new', f'new index of {state}', root, W / 'gortex-main')
    (root / 'gocache').symlink_to(W / 'gocache')
    commit_id = d.git(d.repo, 'rev-parse', commit_id).strip()
    fresh.repo.mkdir()
    for a in (['init', '-q', '-b', 'main'], ['fetch', '-q', '--depth', '1', f'file://{d.repo}', commit_id], ['checkout', '-q', '-B', 'main', 'FETCH_HEAD']):
        fresh.git(fresh.repo, *a)
    fresh.start()
    begun = time.time()
    if subprocess.run([fresh.binary, 'track', '--loading-wait', '60m', str(fresh.repo)], cwd=fresh.repo, env=fresh.env, stdout=subprocess.DEVNULL, stderr=fresh.out).returncode:
        fresh.fail('the repository could not be tracked')
    fresh.rest(1500, 15)
    fresh.stop()
    t = W / 'links' / f'new-{state}'
    n = dump('main', fresh.store, '', t)
    say(f'\n== [{minutes():.0f} min] {state}, new index: {n} links, made in {time.time() - begun:.0f} s')
    if state == 'second' and wide:
        for order in ROUNDS:
            for key in order:
                read_builtins('new', key, fresh.store, '')
        for ident in wide:
            for key in KEYS:
                stack, new = reads['stack', key, ident][1:], reads['new', key, ident][1:]
                am, bm = (statistics.median(r[2] for r in x) for x in (stack, new))
                say(f'RESULT 3a {NAME} | links out of {ident.rsplit("::", 1)[-1]} | {LABEL[key]} | {am:.3f} ms through two commit layers ({min(r[2] for r in stack):.3f} to {max(r[2] for r in stack):.3f}), '
                    f'{bm:.3f} ms in the new index ({min(r[2] for r in new):.3f} to {max(r[2] for r in new):.3f}): {am / max(bm, 1e-6):.2f} | first read {statistics.median(r[1] for r in stack):.2f} and {statistics.median(r[1] for r in new):.2f} ms | {stack[-1][0]} and {new[-1][0]} links')
    shutil.rmtree(root)
    where = {k: W / 'links' / f'{k}-{state}' for k in KEYS}
    say(f'RESULT [{minutes():.0f} min] {NAME} {state} | the new index has {n} links')
    missing = {k: lines_of('comm -13 "$0" "$1"', where[k], t) for k in KEYS}
    wrong = {k: lines_of('comm -23 "$0" "$1"', where[k], t) for k in KEYS}
    for k in KEYS:
        fields = [r for r in wrong[k] if r[0] in FIELD]
        totals[state][k] = (len(missing[k]), len(wrong[k]), len(fields))
        say(f'RESULT {NAME} {state} | {LABEL[k]} | missing {summary(missing[k])} | wrong or left over {summary(wrong[k])} | wrong field links {len(fields)}')
    places(state, wrong)
    sets = {k: (set(map(tuple, missing[k])), set(map(tuple, wrong[k]))) for k in KEYS}
    for a, b in [('main', k) for k in KEYS if k != 'main'] + ([('links', 'fields')] if {'links', 'fields'} <= set(KEYS) else []):
        lost, found = sorted(sets[b][0] - sets[a][0]), sorted(sets[a][0] - sets[b][0])
        bad, good = sorted(sets[b][1] - sets[a][1]), sorted(sets[a][1] - sets[b][1])
        say(f'RESULT {NAME} {state} | {LABEL[b]} against {LABEL[a]} | LOST {len(lost)}, there again {len(found)}, NEWLY WRONG {len(bad)} (field links {sum(r[0] in FIELD for r in bad)}), no longer wrong {len(good)} (field links {sum(r[0] in FIELD for r in good)})')
        show(state, 'lost: right before, missing now', lost, 40)
        show(state, 'newly wrong', bad, 40)
        show(state, 'there again', found)
        show(state, 'no longer wrong', good)
        for what, x in (('lost', lost), ('bad', bad), ('found', found), ('good', good)):
            if x:
                data(f'{a} {b} {state} {what}', x[:20000])
    for k in KEYS[:1]:
        data(f'{k} {state} missing', missing[k][:40000])
    for k in KEYS:
        show(state, f'still missing with {LABEL[k]}', missing[k])
        data(f'{k} {state} wrong fields', [r for r in wrong[k] if r[0] in FIELD][:20000])


# ---- the cost -----------------------------------------------------------------------------------------------------------

def costs():
    """Each version divided by main: the same steps on the same machine."""
    for k in KEYS:
        if k == 'main':
            continue
        out = collections.defaultdict(list)
        for name in results:
            for m, p in zip(results[name]['main'], results[name][k]):
                pairs = {'build': (m['build'], p['build']), 'served': (m['served'], p['served']), 'rows': (sum((m['rows'] or {}).values()), sum((p['rows'] or {}).values())),
                         'processor': (m['processor'], p['processor']), 'written': (m['written'], p['written'])}
                for what, (x, y) in pairs.items():
                    if x and y and m['builds'] == p['builds'] == 1:
                        out[what].append((name, x, y))
                if not m['builds'] == p['builds'] == 1:
                    say(f'NOTE {name} is not in the comparison: {m["builds"]} layers built on main, {p["builds"]} with {LABEL[k]}')
        data(f'costs {k}', out)
        for what, rows in out.items():
            ratio = math.exp(statistics.mean(math.log(y / x) for _, x, y in rows))
            say(f'RESULT cost {NAME} | {LABEL[k]} divided by main | {what} | {ratio:.3f} in the mean of {len(rows)} steps, sums {sum(r[2] for r in rows) / sum(r[1] for r in rows):.3f} | ' + ', '.join(f'{n} {y / x:.3f}' for n, x, y in rows))


# ---- the run ------------------------------------------------------------------------------------------------------------

for name in ('kept', 'links'):
    (W / name).mkdir()
history = History(W / 'seed')
index = history.targets() if SWITCHES else dict(zip('MABCDSE', history.pick()))
at = {k: history.line[i] for k, i in index.items()} | {'start': history.line[index['A'] - 1]}
apart = {f'{x} {y}': history.apart(index[x], index[y]) for x in index if x in 'MABCD' for y in index if x != y and (x == 'M' or not SWITCHES)}
say(f'[{minutes():.0f} min] states of {NAME}: ' + ', '.join(f'{k} {v[:9]}' for k, v in at.items()))
say('paths apart: ' + ', '.join(f'{k}: {n}' for k, n in apart.items()))
say(f"{len(run('git', 'ls-tree', '-r', '--name-only', at['M'], cwd=W / 'seed').splitlines())} files in the main folder")
for k in index:
    folder = W / 'mod'
    folder.mkdir()
    for f in ('go.mod', 'go.sum'):
        (folder / f).write_text(run('git', 'show', f'{at[k]}:{f}', cwd=W / 'seed'))
    run('go', 'mod', 'download', cwd=folder, check=False)
    shutil.rmtree(folder)
if SWITCHES:   # all versions find the compiled packages of the other modules, so that nobody measures the compiler
    run('git', 'checkout', '-q', '--detach', at['M'], cwd=W / 'seed')
    begun = time.time()
    run('go', 'list', '-export', '-deps', './...', cwd=W / 'seed', env=os.environ | {'GOCACHE': str(W / 'gocache')}, check=False)
    say(f'[{minutes():.0f} min] the packages of the other modules were compiled in {time.time() - begun:.0f} s')
go_files = [f for f in run('git', 'ls-tree', '-r', '--name-only', at['M'], cwd=W / 'seed').splitlines()
            if f.endswith('.go') and not f.endswith('_test.go') and '/testdata/' not in f and re.search(r'^func ', run('git', 'show', f'{at["M"]}:{f}', cwd=W / 'seed') if len(f) % 7 == 3 else '', re.M)]
near_files = go_files[len(go_files) // 10::max(1, len(go_files) // 5)][:5]

ALL = {k: Daemon(k, LABEL[k]) for k in KEYS}
daemons = []
TURNS = {1: [(0,)], 2: [(0, 1), (1, 0)], 3: [(0, 1, 2), (2, 1, 0), (1, 2, 0), (0, 2, 1), (2, 0, 1), (1, 0, 2)]}[len(KEYS)]
ORDER = KEYS if PART % 2 else KEYS[::-1]
for k in ORDER:
    for o in daemons:
        pause(o)
    prepare(ALL[k])
    daemons.append(ALL[k])

for number, (do, n, left) in enumerate(PLAN):   # left: how many minutes have to be left for a step
    if time.time() > END - left * 60:
        say(f'NOTE no time for {do} {n or ""}')
        continue
    order = [ALL[ORDER[i]] for i in TURNS[number % len(TURNS)]]
    say(f'\n== [{minutes():.0f} min] {do} {n if n is not None else ""}, order: ' + ', '.join(d.label for d in order))
    for d in order:
        use(d)
        globals()[do](d) if n is None else globals()[do](d, n)
costs()
for d in daemons:
    if not d.running:
        d.signal(signal.SIGCONT)
    d.stop()
for k in KEYS[1:]:
    shutil.rmtree(ALL[k].root / 'gocache', ignore_errors=True)

if not SWITCHES:
    say(f'\n== [{minutes():.0f} min] the links')
    commits = {'second': at['E'], 'commit3': at['D'], 'small1': at.get('near1'), 'commit1': at['B'], 'switch': at['S'], 'commit2': at['C']}
    states = {s: commits[s] for s in STATES if all((k, s) in copies for k in KEYS)}
    for s in STATES:
        if s not in states:
            say(f'NOTE no copy of {s} from every version')
    ready, took = [], 60. if DRY else 780. if NAME == 'gortex' else 300.
    for state in states:
        if time.time() > END - 60 - took:
            say(f'NOTE no time for the links of {state}')
            continue
        links(state)
        begun = time.time()
        truth(state, ALL['main'], states[state])
        ready.append(state)
        took = max(took if len(ready) > 1 else 0, time.time() - begun + 120)
    for k in KEYS:
        say(f'RESULT all states | {NAME} | {LABEL[k]} | missing {sum(totals[s][k][0] for s in ready)}, wrong or left over {sum(totals[s][k][1] for s in ready)}, wrong field links {sum(totals[s][k][2] for s in ready)} in {", ".join(ready)}')
say(f'RESULT done after {minutes():.0f} minutes')
os._exit(0)
PY
python3 $W/check.py; rc=$?
cat > $W/files.py <<'PY'
import collections, os, pathlib
W, last = pathlib.Path(os.environ['W']), {}
for k in ('main', 'older'):
    print('\n==', k, '\n' + (W / k / 'tmp/zz-why.txt').read_text())
    builds = (W / k / 'tmp/zz-closure.txt').read_text().split('== ')[1:]
    sets = []
    for b in builds:
        s = collections.defaultdict(set)
        for line in b.split('\n')[1:]:
            if line:
                name, path = line.split(' ', 1)
                s[name].add(path)
        sets.append(s)
        print(k, 'build', b.split('\n')[0], {n: len(p) for n, p in s.items()})
    last[k] = sets
for i, (a, b) in enumerate(zip(last['main'], last['older'])):
    for name in ('dependent', 'declared', 'read'):
        for title, d in (('only release/v0.64.15', a[name] - b[name]), ('only v0.64.14', b[name] - a[name])):
            print(f'RESULT build {i + 1} {name}, {title}: {len(d)}: ' + ' '.join(sorted(d)[:60]))
PY
python3 $W/files.py
exit $rc
