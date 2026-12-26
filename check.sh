#!/bin/bash
# What does pull request #2959 change for a linked worktree that commits again and again? main with #3021 and #3024 against the same with #2959
# merged in as well, in turns on the same machine. Below, "main" is the first and "pull request" the second. While one version is measured, the other one is stopped.
# Parts 1 and 2: this repository; parts 3 and 4: gitea. Odd parts begin with main, even parts with the pull request, and the order changes with every step.
# The steps are real states of the project's own history, picked by a fixed rule and printed:
#   commits 1 to 3: a worktree 210 or more paths away from the main folder gets three commits of about 30 files each
#   questions: get_callers, find_usages, search_symbols and get_file_summary in this worktree after the third commit, 600 of each in two turns
#   small commits: another worktree, five files away from the main folder, gets three commits of one file
#   switch: the first worktree goes to a commit 210 or more paths away on the other side of the main folder, and back
# After every step the links of the worktree are kept. At the end they are compared with a new index of the same files.
# A step ends when nothing has happened for 40 seconds, so that the removal of old layers is through.
# Limits, set before there was any data (pull request divided by main, both orders together):
#   questions: p50 and p95 at most 1.10, or less than 5 ms more
#   commits 1 to 3: none slower than on main (at most 1.10), amount written at most 1.10
#   small commits and switch: at most 1.10, or less than 1 s more
#   links: none that is right on main is missing or wrong with the pull request
# In between or shaky: one repeat with more turns, then all turns together count.
set -uo pipefail
export PART=${PART:-1} DRY=1 BEGAN; BEGAN=$(date +%s)
PR=3100bc67604447744dfebef227ac4960b39a8b7b
P3021=44cd5d93a9484c6222fb47b56eb1a2f526a53ad4 P3024=7f3d8f5fc4be5612c1eb661dfe2756769edd0e4b
BASE=18aab0cdcd9d8412ba97df206ef92fe9f5562e10 HISTORY=37fe65a1b9b4ac8bed8810176431e6d906cdb966
if [ "$DRY" = 1 ]; then NAME=caddy; elif [ "$PART" -le 2 ]; then NAME=gortex; else NAME=gitea; fi
export NAME
W=/mnt/w
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/w
sudo mkdir -p $W/tmp && sudo chown -R "$(id -u)" $W || exit 1
export W TMPDIR=$W/tmp
echo "project: $NAME; processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs), $(nproc) of them; memory: $(free -m | awk 'NR==2{print $2}') MiB"
df -h $W | tail -1
echo "writing 2 GiB with a sync at the end: $(dd if=/dev/zero of=$W/dd bs=1M count=2048 conv=fsync 2>&1 | tail -1)"; rm -f $W/dd
command -v zstd > /dev/null || { echo "RESULT BAD no zstd"; exit 1; }
here=$PWD
git fetch -q origin main "$P3021" "$P3024" "$PR" || { echo "RESULT BAD the pull requests can't be fetched"; exit 1; }
for c in $BASE $P3021 $P3024 $PR $HISTORY; do git cat-file -e "$c^{commit}" || { echo "RESULT BAD $c is not there"; exit 1; }; done
cat > $W/versions.py <<'PY'
import re, sys
file, new = sys.argv[1:]
s = open(file).read()


def both(m):   # the comments of both sides stay, the number comes afterwards
    sides = [[t for t in m[i].split('\n') if t] for i in (1, 2)]
    comments = [t for side in sides for t in side if t.startswith('//')]
    assert all(t.startswith(('//', 'const ResolutionSemanticsVersion')) for side in sides for t in side)
    return ''.join(t + '\n' for t in comments) + ('const ResolutionSemanticsVersion = 0\n' if any(not t.startswith('//') for side in sides for t in side) else '')


s = re.sub(r'<<<<<<< [^\n]*\n(.*?)=======\n(.*?)>>>>>>> [^\n]*\n', both, s, flags=re.S)
s, n = re.subn(r'^const ResolutionSemanticsVersion = \d+$', f'const ResolutionSemanticsVersion = {new}', s, flags=re.M)
assert n == 1
open(file, 'w').write(s)
PY
merged() { # <parent> <pull request's commit> <number> <version> <its fingerprint> <the content that must come out>
  local tree a b; tree=$(git merge-tree --write-tree --name-only "$1" "$2" | head -1)
  git show "$tree:internal/resolver/version.go" > $W/v.go && python3 $W/versions.py $W/v.go "$4" || return 1
  git show "$1:internal/resolver/version_test.go" | sed -E "s/^(const resolverVersionGolden = )\"[^\"]+\"/\1\"$5\"/" > $W/vt.go
  a=$(git hash-object -w $W/v.go) b=$(git hash-object -w $W/vt.go)
  export GIT_INDEX_FILE=$W/index; git read-tree "$tree"; git update-index --cacheinfo "100644,$a,internal/resolver/version.go" --cacheinfo "100644,$b,internal/resolver/version_test.go"
  tree=$(git write-tree); unset GIT_INDEX_FILE; rm -f $W/index
  [ "$tree" = "$6" ] || { echo "RESULT BAD the merge of #$3 has the content $tree, not $6" >&2; return 1; }
  git -c user.name=t -c user.email=t@example.invalid commit-tree "$tree" -p "$1" -p "$2" -m "main with #$3"
}
LINKS=$(merged $BASE $P3021 3021 33 resolver-33:9ae75c87de8e2eda1d9aa0733fae4ce1 0f5e8417991707b321760e1562add6ab0c641807) || exit 1
FIELDS=$(merged "$LINKS" $P3024 3024 34 resolver-34:daa043bdeba524c85bd6dcc91fffaf99 abb69cbb9958c7c01162545840c8b5acd2b9f992) || exit 1
base=$FIELDS
for v in main pull; do
  git worktree add -q --detach $W/src-$v "$base" && cd $W/src-$v || exit 1
  [ $v = main ] || git -c user.name=t -c user.email=t@example.invalid merge -q --no-edit "$PR" || { echo "RESULT BAD the merge has conflicts"; exit 1; }
  [ $v = main ] || [ "$(git rev-parse 'HEAD^{tree}')" = cdeac70501c0f9c8cfb6bb7aa48737fc32109950 ] || { echo "RESULT BAD the merge has another content"; exit 1; }
  # Both versions also say how many files a commit's build has read. Nothing else is changed.
  perl -0pi -e 's/(\n\tif report\.ClosureTruncated \{\n\t\tfields := append\()/\n\tc.logger.Info("check: commit layer built", zap.Int64("generation", generationID), zap.Int("changed", report.ChangedFiles), zap.Int("added", report.AddedFiles), zap.Int("deleted", report.DeletedFiles), zap.Int("closure", report.ClosureFiles), zap.Bool("truncated", report.ClosureTruncated), zap.Float64("seconds", time.Since(started).Seconds()))$1/' internal/indexer/checkout_coordinator.go
  [ "$(git diff --numstat | awk '{print $1, $2}')" = "1 0" ] || { echo "RESULT BAD the extra line is not in $v"; git diff --stat; exit 1; }
  cat > internal/indexer/zz_dump_test.go <<'GO'
package indexer

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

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
GO
  echo "$v: $(git log -1 --format='%h %s')"
  [ $v = main ] || git diff --stat "$base" HEAD | tail -15
  go build -o $W/gortex-$v ./cmd/gortex && go test -c -o $W/links-$v ./internal/indexer || { echo "RESULT BAD build of $v"; exit 1; }
  cd "$here" && git worktree remove --force $W/src-$v
done
case $NAME in
  gortex) git clone -q --no-tags --no-hardlinks "$here" $W/seed && git -C $W/seed checkout -q --detach $HISTORY; TIP=$HISTORY;;
  gitea) git clone -q --no-tags --single-branch --branch v1.25.0 https://github.com/go-gitea/gitea $W/seed; TIP=HEAD;;
  caddy) git clone -q --no-tags --single-branch --branch v2.9.1 https://github.com/caddyserver/caddy $W/seed; TIP=HEAD;;
esac
export TIP; git -C $W/seed rev-parse -q --verify "$TIP^{commit}" || { echo "RESULT BAD no project"; exit 1; }
cp -al "$(go env GOCACHE)" $W/gocache 2> /dev/null || { rm -rf $W/gocache; cp -a "$(go env GOCACHE)" $W/gocache; }; go clean -cache; du -sh $W/gocache $W/seed | xargs; echo "ready to start after $((($(date +%s) - BEGAN) / 60)) minutes"
cat > $W/check.py <<'PY'
import base64, collections, concurrent.futures, hashlib, json, lzma, os, pathlib, queue, re, shutil, signal, socket, sqlite3, statistics, subprocess, sys, threading, time

P = pathlib.Path
W, PART, NAME, DRY, TIP, BEGAN = P(os.environ['W']), int(os.environ['PART']), os.environ['NAME'], os.environ['DRY'] == '1', os.environ['TIP'], float(os.environ['BEGAN'])
QUIET, MIB, END = 40, 2**20, BEGAN + (80 if DRY else 165) * 60
FAR, STEP = (210, 700), (22, 40)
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
            return m, a, b, c, d, far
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
                    row, now = self.rows.get(i), (time.time(), state, self.written())
                    if row is None:   # complete from the start: other threads read these rows
                        self.rows[i] = {'kind': kind, 'base': base or 0, 'tree': tree, 'files': files, 'states': [now]}
                        continue
                    row['files'] = files
                    if row['states'][-1][1] != state:
                        row['states'].append(now)
            except sqlite3.Error:
                pass

    def building(self):
        return any(not r['states'] or r['states'][-1][1] == 'building' for r in list(self.rows.values()) if r['kind'] != 'contract_analysis')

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
    """Only one of the two works at a time."""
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
    read = [b['changed'] + b['added'] + b['closure'] for b in built]
    edges = [d.ask('SELECT count(*) FROM edges WHERE view_gen = ?', i)[0][0] for i in new]
    row = {'served': round(served, 2), 'rest': round(end - begun, 1), 'written': wrote, 'processor': round(cpu, 1), 'read': read, 'links': edges, 'size': d.size(), 'files': d.files(),
           'cut': [b['truncated'] for b in built], 'chain': [x[:3] + x[4:] for x in chain]}
    results[name][d.key].append(row)
    say(f'\nRESULT [{minutes():.0f} min] {d.label} | {title} | served after {served:.1f} s | {"rests" if rested else "NO REST"} after {end - begun:.0f} s | {cpu:.0f} s of processor time | {wrote / MIB:.0f} MiB written | '
        f'files read {read}{" CUT SHORT" if any(row["cut"]) else ""} | links stored {edges} | store {row["size"] / MIB:.0f} MiB, its files {row["files"] / MIB:.0f} MiB')
    say(f'  git took {moved:.1f} s; served from ' + ' over '.join(f'{g} ({kind}, {state}, {files} files)' for g, kind, state, _, files in chain) + f'; route {state}')
    for i, r in sorted(d.rows.items()):
        if i > before:
            say(f"  {i}: {r['kind']} over {r['base']}, {r.get('files')} files, " + ' '.join(f'{s} at {t - begun:.1f} s' for t, s, _ in r['states']))
    for t in d.lines('closer committed layer|not used as a build base|closure truncated|declined committed parent|build paused|build yielded', begun)[:10]:
        say('  LOG', t[t.find('{'):].strip()[:420])
    data(f'step {d.key} {name}', row)
    layers = [x[0] for x in chain]
    same = next((n for n in kept[d.key] if kept[d.key][n] == layers), None)
    if same:
        say(f'  the same layers as after {same}, so its links are the same')
    elif keep:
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


def small(d, n):
    if not n:
        d.git(d.repo, 'worktree', 'add', '-q', '-b', 'near', str(d.near), at['M'])
        d.session(d.near)
        d.rest(900, 15)
    d.agent = d.agents[1]

    def change():
        for k, f in enumerate(near_files if not n else near_files[n - 1:n]):
            with open(d.near / f, 'a') as out:
                out.write(f'\nfunc addedForThisCheck{n}x{k}(value int) int {{\n\treturn value + {n + k}\n}}\n')
        d.git(d.near, 'commit', '-q', '-a', '-m', f'add functions, {n}')
    step(d, f'small{n}', f'small commit {n}, one file' if n else 'the near worktree gets its five files', d.near, change, keep=n == 1, quiet=QUIET if n else 15)
    if n == 1 and d.key == 'main':
        at['near'] = d.git(d.near, 'rev-parse', 'HEAD').strip()


def switch(d):
    d.agent = d.agents[0]
    step(d, 'switch', f'switch to a commit {apart["M S"]} paths from the main folder, {apart["D S"]} from here', d.tree, lambda: d.git(d.tree, 'checkout', '-q', '--detach', at['S']))
    step(d, 'back', 'switch back', d.tree, lambda: d.git(d.tree, 'checkout', '-q', 'work'))


# ---- the questions ------------------------------------------------------------------------------------------------------

TOOLS = ('get_callers', 'find_usages', 'search_symbols', 'get_file_summary')
asked = collections.defaultdict(list)   # version, tool: (milliseconds, bytes, refused)
answers = {}   # version, tool, number: the text


def questions(d):
    """600 questions for each tool, always the same ones: half of them about files that the worktree's branch has changed."""
    now = set(d.git(d.tree, 'ls-tree', '-r', '--name-only', 'HEAD').splitlines())
    touched = set(d.git(d.tree, 'diff', '--name-only', at['M'], 'HEAD').splitlines()) & now
    order = lambda x: hashlib.sha256(x.encode()).hexdigest()
    called = {r[0] for r in d.ask("SELECT (SELECT text FROM symbol_ids WHERE key = to_key) FROM (SELECT DISTINCT to_key FROM edges WHERE view_gen = 0 AND kind = 'calls')") if r[0]}
    rows = d.ask("SELECT id, name, file_path, kind FROM nodes WHERE view_gen = 0 AND kind IN ('function', 'method', 'type', 'interface')")
    rows = [(i, name, f.removeprefix('project/'), kind) for i, name, f, kind in rows if f.removeprefix('project/') in now]

    def mix(values, inside):
        values = sorted(set(values), key=order)
        a, b = [v for v in values if inside(v)], [v for v in values if not inside(v)]
        a = a[:310]
        both = [x for pair in zip(a, b) for x in pair] + b[len(a):]
        return both[:620]
    file_of = {i: f for i, _, f, _ in rows}
    names = {}
    for i, name, f, _ in rows:
        names.setdefault(name, f)
    symbols = mix([i for i, _, _, kind in rows if i in called and kind in ('function', 'method')], lambda i: file_of[i] in touched)
    used = mix([i for i, _, _, kind in rows if i in called or kind in ('type', 'interface')], lambda i: file_of[i] in touched)
    words = mix(names, lambda n: names[n] in touched)
    files = mix(file_of.values(), lambda f: f in touched)
    return {'get_callers': [{'id': i, 'depth': 1, 'limit': 100, 'format': 'json'} for i in symbols], 'find_usages': [{'id': i, 'limit': 100, 'format': 'json'} for i in used],
            'search_symbols': [{'query': w, 'limit': 20, 'format': 'json'} for w in words], 'get_file_summary': [{'path': f, 'format': 'json'} for f in files]}


def ask_all(d, turn):
    use(d)
    d.agent = d.agents[0]
    a = d.agents[0]
    with a.lock:
        for tool in TOOLS:   # not counted: they only load what every first question loads
            for q in wanted[tool][600:620]:
                a.tool(tool, q)
        half = {t: list(enumerate(wanted[t][:600]))[turn::2] for t in TOOLS}
        for k in range(max(map(len, half.values()))):
            for tool in TOOLS:
                if k < len(half[tool]):
                    number, question = half[tool][k]
                    start = time.perf_counter()
                    refused, text = a.tool(tool, question)
                    asked[d.key, tool].append((round((time.perf_counter() - start) * 1000, 2), len(text), refused))
                    answers[d.key, tool, number] = text
                    if refused and sum(r[2] for r in asked[d.key, tool]) <= 2:
                        say(f'  {d.label}, {tool} {question}: {text[:300]}')


def named(text):
    return set(re.findall(r'"(?:id|from|to)":\s*"([^"]+)"', text))


def compare_answers():
    """Do both versions name the same symbols? Questions with another answer are asked a second time."""
    other = {}
    for tool in TOOLS:
        numbers = [n for n in range(len(wanted[tool][:600])) if named(answers['main', tool, n]) != named(answers['pull', tool, n])]
        other[tool] = numbers
        say(f'RESULT [{minutes():.0f} min] answers | {tool} | {len(numbers)} of {len(wanted[tool][:600])} name other symbols')
        for n in numbers[:4]:
            a, b = answers['main', tool, n], answers['pull', tool, n]
            x, y = named(a), named(b)
            say(f'    {json.dumps(wanted[tool][n])[:150]}: {len(x)} symbols on main, {len(y)} with the pull request; only on main {sorted(x - y)[:4]}, only with the pull request {sorted(y - x)[:4]}')
            say(f'      main {len(a)} bytes: {a[:160]!r} ... {a[-260:]!r}'[:700])
            say(f'      pull request {len(b)} bytes: {b[:160]!r} ... {b[-260:]!r}'[:700])
    first = collections.Counter()
    for (key, tool, n), text in answers.items():
        if tool == 'search_symbols':
            try:
                found = [r.get('name') for r in next((v for v in json.loads(text).values() if isinstance(v, list) and v and isinstance(v[0], dict) and 'name' in v[0]), [])]
            except (ValueError, AttributeError):
                found = []
            name = wanted[tool][n]['query']
            first[key, 'first' if found[:1] == [name] else 'later' if name in found else 'not there'] += 1
            first[key, 'hits'] += len(found)
    say('RESULT search_symbols, where the symbol with exactly this name is: ' + '; '.join(f'{d.label}: ' + ', '.join(f'{w} {first[d.key, w]}' for w in ('first', 'later', 'not there', 'hits')) for d in (MAIN, PULL)))
    again = {}
    for d in (MAIN, PULL):
        use(d)
        with d.agents[0].lock:
            for tool in TOOLS:
                for n in other[tool][:30]:
                    again[d.key, tool, n] = d.agents[0].tool(tool, wanted[tool][n])[1]
    for tool in TOOLS:
        numbers = other[tool][:30]
        if numbers:
            say(f'  asked again, {tool}: {sum(named(again["main", tool, n]) != named(again["pull", tool, n]) for n in numbers)} of {len(numbers)} still name other symbols; '
                + '; '.join(f'{d.label} says something else than before in {sum(named(again[d.key, tool, n]) != named(answers[d.key, tool, n]) for n in numbers)}' for d in (MAIN, PULL)))
    data('other answers', {tool: [[wanted[tool][n], sorted(named(answers['main', tool, n]) - named(answers['pull', tool, n]))[:40], sorted(named(answers['pull', tool, n]) - named(answers['main', tool, n]))[:40]] for n in other[tool][:60]] for tool in TOOLS})


def at_share(values, share):
    values = sorted(values)
    return values[min(len(values) - 1, int(share * len(values)))]


def show_questions():
    for tool in TOOLS:
        out = []
        for d in (MAIN, PULL):
            r = asked[d.key, tool]
            out.append((at_share([x[0] for x in r], .5), at_share([x[0] for x in r], .95), len(r), sum(x[2] for x in r), statistics.median(x[1] for x in r)))
        (a50, a95, an, ar, ab), (b50, b95, bn, br, bb) = out
        say(f'RESULT [{minutes():.0f} min] questions | {tool} | p50 {a50:.1f} ms on main, {b50:.1f} ms with the pull request: {b50 / a50:.3f} | p95 {a95:.1f} ms, {b95:.1f} ms: {b95 / a95:.3f} | '
            f'{an} and {bn} questions, {ar} and {br} refused, {ab:.0f} and {bb:.0f} bytes in the middle')
    data('questions', {f'{k[0]} {k[1]}': v for k, v in asked.items()})


# ---- the links ----------------------------------------------------------------------------------------------------------

def dump(binary, store, checkout, out):
    env = os.environ | {'ZZ_STORE': str(store), 'ZZ_CHECKOUT': checkout, 'ZZ_OUT': str(out) + '.raw'}
    run(W / f'links-{binary}', '-test.run', '^TestZZDump$', '-test.timeout', '20m', cwd=W, env=env)
    run('bash', '-c', 'set -e; sort -u -S 1500M --parallel=4 "$0.raw" > "$0.full"; cut -f1-5 "$0.raw" | sort -u -S 1500M --parallel=4 > "$0"; rm "$0.raw"', out, env=SORT)
    return int(run('bash', '-c', 'wc -l < "$0"', out))


def lines_of(command, *files):
    p = subprocess.Popen(['bash', '-c', command, *map(str, files)], env=SORT, stdout=subprocess.PIPE, text=True, errors='replace')
    out = [t.rstrip('\n').split('\t') for t in p.stdout]
    p.wait()
    return out


def show_links(state, what, rows):
    say(f'    {what}: {len(rows)}' + (', by kind: ' + ', '.join(f'{k} {n}' for k, n in collections.Counter(r[0] for r in rows).most_common(8)) if rows else ''))
    for r in rows[::max(1, len(rows) // 12)][:12]:
        say('      ' + ' | '.join(x.removeprefix('project/') for x in r)[:300])
    if rows:
        data(f'links {state} {what.split(",")[0].replace(" ", "-")}', rows[:40000])


def where_stored(state, link):
    """In which layers of both stores the parts of a link are."""
    kind, a, b, file, line = link
    say(f'    stored: {kind} | {a} | {b} | {file} | {line}')
    for key in ('main', 'pull'):
        db = sqlite3.connect(f'file:{W}/look-{key}.sqlite?mode=ro', uri=True, timeout=60)
        chain = [x[0] for x in reversed(db.execute('WITH RECURSIVE down(g) AS (SELECT coalesce(dirty_generation_id, commit_generation_id) FROM checkout_routes WHERE checkout_id = ? UNION ALL '
                                                   'SELECT base_generation_id FROM view_generations JOIN down ON generation_id = g WHERE base_generation_id IS NOT NULL) SELECT g FROM down', (copies[key, state],)).fetchall())]
        source, target = (sorted(r[0] for r in db.execute('SELECT view_gen FROM nodes WHERE id = ?', (x,)) if r[0] in chain) for x in (a, b))
        covered = sorted({r[0] for r in db.execute("SELECT view_gen FROM nodes WHERE file_path = ? AND kind = 'file'", (file,)) if r[0] in chain})
        rows = sorted(r[0] for r in db.execute('SELECT view_gen FROM edges WHERE from_key = (SELECT key FROM symbol_ids WHERE text = ?) AND to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND kind = ? AND line = ?',
                                               (a, b, kind, int(line))) if r[0] in chain)
        db.close()
        say(f'      {key}: layers from the lowest {chain}; the source is in {source}, the target in {target}, the file in {covered}, the link in {rows}')


def links(state):
    """The links of both versions in one state, against each other. Returns whether they differ."""
    folder = W / 'links'

    def one(key):
        store = W / f'look-{key}.sqlite'
        for end in ('', '-wal'):
            packed = W / 'kept' / f'{key}-{state}{end}.zst'
            if packed.exists():
                run('zstd', '-q', '-d', '-f', '--rm', packed, '-o', str(store) + end)
        n = dump(key, store, copies[key, state], folder / f'{key}-{state}')
        return n
    if any((key, state) not in copies for key in ('main', 'pull')):
        say(f'  no copy of {state}')
        return None
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        n = list(pool.map(one, ('main', 'pull')))
    say(f'  [{minutes():.0f} min] {state}: {n[0]} links on main, {n[1]} with the pull request; {shutil.disk_usage(W).free / 2**30:.0f} GiB free')
    a, b = folder / f'main-{state}', folder / f'pull-{state}'
    only_main, only_pr = lines_of('comm -23 "$0" "$1"', a, b), lines_of('comm -13 "$0" "$1"', a, b)
    other = len(lines_of('comm -23 "$0" "$1"', f'{a}.full', f'{b}.full')) - len(only_main)
    say(f'RESULT [{minutes():.0f} min] links after {state}: {len(only_main)} only on main, {len(only_pr)} only with the pull request, {other} in both but with another origin or confidence')
    show_links(state, 'only on main, right or wrong', only_main)
    show_links(state, 'only with the pull request, right or wrong', only_pr)
    for r in only_main[::max(1, len(only_main) // 5)][:5] + only_pr[::max(1, len(only_pr) // 3)][:3]:
        where_stored(state, r)
    for f in W.glob('look-*.sqlite*'):
        f.unlink()
    return bool(only_main or only_pr or other)


def truth(state, d, folder):
    """A new index of the same files, and which of the links are right."""
    root = W / f'new-{state}'
    fresh = Daemon('new', f'new index of {state}', root, W / 'gortex-main')
    if (W / 'gocache').exists():
        (root / 'gocache').symlink_to(W / 'gocache')
    commit_id = d.git(folder, 'rev-parse', wanted_states[state][1]).strip()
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
    say(f'  [{minutes():.0f} min] {state}, new index: {n} links, made in {time.time() - begun:.0f} s')
    shutil.rmtree(root)
    for state in [s for s in wanted_states if wanted_states[s][0] == wanted_states[state][0]]:
        a, b = W / 'links' / f'main-{state}', W / 'links' / f'pull-{state}'
        if not a.exists() or not b.exists():
            continue
        lost = lines_of('comm -12 "$0" "$2" | comm -23 - "$1"', a, b, t)
        wrong = lines_of('comm -13 "$0" "$1" | comm -23 - "$2"', a, b, t)
        better = lines_of('comm -13 "$0" "$1" | comm -12 - "$2"', a, b, t)
        gone = lines_of('comm -23 "$0" "$1" | comm -23 - "$2"', a, b, t)
        origin = lines_of('comm -12 "$0" "$2" | comm -23 - "$1"', f'{a}.full', f'{b}.full', f'{t}.full')
        sums = [int(lines_of(c, x, t)[0][0]) for x in (a, b) for c in ('comm -12 "$0" "$1" | wc -l', 'comm -23 "$0" "$1" | wc -l', 'comm -13 "$0" "$1" | wc -l')]
        say(f'RESULT [{minutes():.0f} min] links after {state} against a new index | main: {sums[0]} right, {sums[1]} wrong or left over, {sums[2]} missing | pull request: {sums[3]} right, {sums[4]}, {sums[5]} | '
            f'LOST {len(lost)}, NEWLY WRONG {len(wrong)}, newly right {len(better)}, no longer wrong {len(gone)}, right on main but with another origin now {len(origin) - len(lost)}')
        show_links(state, 'lost, right on main and missing with the pull request', lost)
        show_links(state, 'newly wrong, only with the pull request and not in the new index', wrong)


# ---- the run ------------------------------------------------------------------------------------------------------------

for name in ('kept', 'links'):
    (W / name).mkdir()
history = History(W / 'seed')
index = dict(zip('MABCDS', history.pick()))
at = {k: history.line[i] for k, i in index.items()} | {'start': history.line[index['A'] - 1]}
apart = {f'{x} {y}': history.apart(index[x], index[y]) for x in 'MABCD' for y in 'ABCDS' if x != y}
say(f'[{minutes():.0f} min] states of {NAME}: ' + ', '.join(f'{k} {v[:9]}' for k, v in at.items()))
say('paths apart: ' + ', '.join(f'{k}: {n}' for k, n in apart.items()))
say(f"{len(run('git', 'ls-tree', '-r', '--name-only', at['M'], cwd=W / 'seed').splitlines())} files in the main folder")
for k in ('M', 'D', 'S'):
    folder = W / 'mod'
    folder.mkdir()
    for f in ('go.mod', 'go.sum'):
        (folder / f).write_text(run('git', 'show', f'{at[k]}:{f}', cwd=W / 'seed'))
    run('go', 'mod', 'download', cwd=folder, check=False)
    shutil.rmtree(folder)
go_files = [f for f in run('git', 'ls-tree', '-r', '--name-only', at['M'], cwd=W / 'seed').splitlines()
            if f.endswith('.go') and not f.endswith('_test.go') and '/testdata/' not in f and re.search(r'^func ', run('git', 'show', f'{at["M"]}:{f}', cwd=W / 'seed') if len(f) % 7 == 3 else '', re.M)]
near_files = go_files[len(go_files) // 10::max(1, len(go_files) // 5)][:5]
say(f'[{minutes():.0f} min] the small commits change {near_files}')

MAIN, PULL = Daemon('main', 'main'), Daemon('pull', 'pull request')
A, B = (MAIN, PULL) if PART % 2 else (PULL, MAIN)
daemons, wanted = [], {}
for d in (A, B):
    for o in daemons:
        pause(o)
    prepare(d)
    daemons.append(d)

# The last number: how many minutes have to be left. More small commits only if there is time for them.
rest_of_it = 6 if DRY else 45 if NAME == 'gortex' else 35
plan = [(commit, 1, A, B, rest_of_it), 'questions', (small, 0, B, A, rest_of_it), (small, 1, A, B, rest_of_it), (switch, None, B, A, rest_of_it)] if DRY else [
    (commit, 1, A, B, rest_of_it), (commit, 2, B, A, rest_of_it), (commit, 3, A, B, rest_of_it), 'questions', (small, 0, B, A, rest_of_it), (small, 1, A, B, rest_of_it),
    (switch, None, B, A, rest_of_it), (small, 2, B, A, 50), (small, 3, A, B, 50)]
for item in plan:
    if item == 'questions':
        use(MAIN)
        wanted = questions(MAIN)
        say(f'\n== [{minutes():.0f} min] questions: ' + ', '.join(f'{len(v)} {k}' for k, v in wanted.items()))
        for d, turn in ((A, 0), (B, 0), (B, 1), (A, 1)):
            ask_all(d, turn)
        show_questions()
        compare_answers()
        continue
    do, n, x, y, left = item
    if time.time() > END - left * 60:
        say(f'NOTE no time for {do.__name__} {n}')
        continue
    say(f'\n== [{minutes():.0f} min] {do.__name__} {n or ""}, first {x.label}, then {y.label}')
    for d in (x, y):
        use(d)
        do(d) if n is None else do(d, n)

say('\nTABLE, the pull request divided by main')
for name in results:
    m, p = results[name]['main'], results[name]['pull']
    if m and p:
        say(f'  {name}: served {p[0]["served"]:.1f} s / {m[0]["served"]:.1f} s = {p[0]["served"] / m[0]["served"]:.3f} | written {p[0]["written"] / MIB:.0f} / {m[0]["written"] / MIB:.0f} MiB = {p[0]["written"] / max(1, m[0]["written"]):.3f} | '
            f'files read {p[0]["read"]} / {m[0]["read"]} | store {p[0]["size"] / MIB:.0f} / {m[0]["size"] / MIB:.0f} MiB')
for d in daemons:
    packed = base64.b64encode(lzma.compress(''.join(d.lines('checkout coordinator|check: |committed base|retire|WAL|truncat', 0)).encode(), preset=6)).decode()
    say(*[f'LOGS {d.key} {packed[i:i + 3000]}' for i in range(0, min(len(packed), 400000), 3000)], sep='\n')
    if not d.running:
        d.signal(signal.SIGCONT)
    d.stop()
for d in (PULL,):
    shutil.rmtree(d.root / 'gocache', ignore_errors=True)

say(f'\n== [{minutes():.0f} min] the links')
wanted_states = {'commit3': ('D', at['D']), 'back': ('D', at['D']), 'commit1': ('B', at['B']), 'commit2': ('C', at['C']), 'small1': ('near', at.get('near', 'near')), 'switch': ('S', at['S'])}
order = ('commit3', 'back', 'commit1', 'small1', 'commit2', 'switch') if PART % 2 else ('commit2', 'switch', 'commit3', 'back', 'small1', 'commit1')
wanted_states = {k: wanted_states[k] for k in order if ('main', k) in copies and ('pull', k) in copies}
if NAME == 'gortex' or DRY and PART % 2:   # a new index takes long here: one content after the other, each with its new index at once
    took, everything = 60. if DRY else 900., wanted_states
    for content in [c for c in ('D', 'B', 'C', 'near', 'S') if any(v[0] == c for v in everything.values())]:
        wanted_states = {k: v for k, v in everything.items() if v[0] == content}
        if time.time() + took > END:
            say(f'NOTE no time for the links of {", ".join(wanted_states)}')
            continue
        begun = time.time()
        for state in wanted_states:
            links(state)
        truth(next(iter(wanted_states)), MAIN, MAIN.repo)
        took = max(took, time.time() - begun + 60)
    wanted_states = {}
done, took, differ = set(), 60. if DRY else 420., {}
for state in wanted_states:
    if time.time() > END - 120:
        say(f'NOTE no time for the links of {state}')
        continue
    differ[state] = links(state)
# States in which the two versions have the same links come last: there a new index can't show a difference between them.
for state, (content, _) in sorted(wanted_states.items(), key=lambda x: not differ.get(x[0])):
    if content in done:
        continue
    if time.time() + took > END:
        say(f'NOTE no time for a new index of {state}')
        continue
    begun = time.time()
    done.add(content)
    truth(state, MAIN, MAIN.repo)
    took = time.time() - begun if took in (60., 420.) else max(took, time.time() - begun)
say(f'finished after {minutes():.0f} minutes')
os._exit(0)
PY
python3 $W/check.py
