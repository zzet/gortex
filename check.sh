#!/usr/bin/env bash
# The shared base of the linked worktrees is made in one of two ways: copied from the main folder's graph, or parsed anew from a commit.
# Does a worktree get the same links in both cases? This repository, with one of its dependencies as a second one.
# Part 1: v0.64.14. Part 2: the version under test. Each version is compared with itself:
#   copied  the main folder is at the second commit and clean, a worktree of that commit is opened
#   anew    the main folder is at the first commit with an uncommitted line, a worktree of the first commit is opened, then both go on to the second commit
#   (v0.64.14 can keep a worktree over the main folder's own graph instead of a copy of it; the links are the same, so that counts as copied)
# The links of the main folder at the second commit are a second thing to compare with; a copied base holds the same.
# The Go links that differ are judged by the type check of the compiler.
# Rule, written down before the run: the version under test is worse if it has more additional wrong links, or more missing right links,
# than v0.64.14, by more than 10 % and more than 20 links.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
project=137d7a34c55fbf0129f9d00a1cfa6cd587e1294d
merged=$(git rev-parse HEAD^)
for c in $release $project; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "no commit $c"; exit 1; }; done
work=${RUNNER_TEMP:-/tmp}/base
if [ "$(df -B1 --output=avail /mnt | tail -1)" -gt "$(df -B1 --output=avail "${RUNNER_TEMP:-/tmp}" | tail -1)" ]; then sudo mkdir -p /mnt/base && sudo chown "$(id -u)" /mnt/base && work=/mnt/base/w; fi
case ${PART:-1} in 1) name=v0.64.14 commit=$release;; *) name=new commit=$merged;; esac
git log -1 --format="part ${PART:-1}: $name is %h %s" "$commit"
mkdir -p "$work/repos"
go mod download
git clone -q --no-hardlinks . "$work/repos/project" && git -C "$work/repos/project" checkout -q -B work $project || exit 1
d=$(go list -m -f '{{.Dir}}' github.com/spf13/cobra) && cp -r "$d" "$work/repos/cobra" && chmod -R u+w "$work/repos/cobra" || exit 1
(cd "$work/repos/cobra" && git init -q && git add -A && git -c user.name=t -c user.email=t@example.invalid commit -q -m cobra) || exit 1
git worktree add -q --detach "$work/src" "$commit" || exit 1
cat > "$work/src/internal/indexer/zz_dump_test.go" <<'GO'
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
mkdir -p "$work/src/cmd/zztruth"
cat > "$work/src/cmd/zztruth/main.go" <<'GO'
// What the Go compiler's own type check says about single links: is the name on that line the definition that the link leads to?
// usage: truth <folder> <questions> ; a question is: file, line, name, file of the target, separated by tabs.
package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

type use struct {
	line      int
	target    string
	ownerFace bool
}

func main() {
	root, _ := filepath.EvalSymlinks(os.Args[1])
	in, err := os.Open(os.Args[2])
	if err != nil {
		panic(err)
	}
	var questions [][]string
	wanted, dirs := map[string]bool{}, map[string]bool{}
	for s := bufio.NewScanner(in); s.Scan(); {
		q := strings.Split(s.Text(), "\t")
		questions = append(questions, q)
		wanted[q[0]], dirs["./"+filepath.ToSlash(filepath.Dir(q[0]))] = true, true
	}
	var patterns []string
	for d := range dirs {
		patterns = append(patterns, d)
	}
	uses := map[string][]use{} // by file and name
	fset := token.NewFileSet()
	cfg := &packages.Config{Dir: root, Fset: fset, Tests: true, Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports | packages.NeedDeps |
		packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedModule}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		panic(err)
	}
	broken, files := 0, map[string]bool{}
	rel := func(p token.Pos) (string, int) {
		at := fset.Position(p)
		name, err := filepath.Rel(root, at.Filename)
		if err != nil || strings.HasPrefix(name, "..") {
			name = at.Filename
		}
		return filepath.ToSlash(name), at.Line
	}
	for _, p := range pkgs {
		broken += len(p.Errors)
		note := func(id *ast.Ident, o types.Object) {
			if o == nil {
				return
			}
			file, line := rel(id.Pos())
			files[file] = true
			if !wanted[file] {
				return
			}
			target := "a builtin or a package"
			if o.Pos().IsValid() {
				target, _ = rel(o.Pos())
			}
			face := false
			if f, ok := o.(*types.Func); ok {
				if s, ok := f.Type().(*types.Signature); ok && s.Recv() != nil {
					face = types.IsInterface(s.Recv().Type())
				}
			}
			if v, ok := o.(*types.Var); ok && v.IsField() {
				target += " (a field)"
			}
			uses[file+"\t"+id.Name] = append(uses[file+"\t"+id.Name], use{line, target, face})
		}
		if p.TypesInfo == nil {
			continue
		}
		for id, o := range p.TypesInfo.Uses {
			note(id, o)
		}
		for id, o := range p.TypesInfo.Defs {
			note(id, o)
		}
	}
	fmt.Fprintf(os.Stderr, "%d packages, %d errors in them, %d files\n", len(pkgs), broken, len(files))
	for _, q := range questions {
		line, _ := strconv.Atoi(q[1])
		verdict := "no such name there"
		if !files[q[0]] {
			verdict = "file not checked"
		}
		near := false
		for _, u := range uses[q[0]+"\t"+q[2]] {
			same := u.target == q[3] || u.target == q[3]+" (a field)"
			switch {
			case u.line == line && same:
				verdict = "right"
			case u.line == line && verdict != "right" && u.ownerFace:
				verdict = "through an interface"
			case u.line == line && verdict != "right" && verdict != "through an interface":
				verdict = "wrong: " + u.target
			case same && u.line > line-3 && u.line < line+25:
				near = true
			}
		}
		if verdict == "no such name there" && near {
			verdict = "right" // the link names the line on which the statement begins
		}
		fmt.Printf("%s\t%s\n", strings.Join(q, "\t"), verdict)
	}
}
GO
cat > "$work/run.py" <<'PY'
import collections, json, os, pathlib, queue, socket, subprocess, sys, threading, time

P, WINDOWS = pathlib.Path, os.name == 'nt'
QUIET = 15
MINI = bool(os.environ.get("MINI"))


def say(*a, **kw):
    print(*a, flush=True, **kw)


class Session:
    """One agent: its own `gortex mcp` process, started in its worktree."""

    def __init__(self, daemon, cwd, name):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.errors = open(daemon.root / f'{name}.err', 'a')
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=self.errors, text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        _, m = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'load-check', 'version': '1'}}, 180)
        if 'result' not in m:
            sys.exit(f'{name}: no session: {m}')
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
        self.n += 1
        start = time.perf_counter()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, limit - (time.perf_counter() - start)))
            except queue.Empty:
                return time.perf_counter() - start, {'error': {'code': 0, 'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return time.perf_counter() - start, m

    def tool(self, name, **arguments):
        """(seconds, outcome, body): outcome is ok, given up, busy or error."""
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        seconds, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
        if 'error' in m:
            e = m['error']
            return seconds, 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e
        r = m['result']
        text = '\n'.join(c.get('text', '') for c in r.get('content', []))
        if r.get('isError'):
            return seconds, 'given up' if 'was abandoned' in text else 'error', text[:600]
        try:
            return seconds, 'ok', json.loads(text)
        except ValueError:
            return seconds, 'ok', text

    def changes(self):
        return self.tool('change', operation='detect', source={'scope': 'all'}, output={'format': 'json', 'max_bytes': 0})

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary, **extra):
        self.root, self.binary = root, binary
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'), **extra)
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[core]\n\tautocrlf = false\n\tlongpaths = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.log = root / 'stdout.txt'
        self.out = open(self.log, 'a')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite')], cwd=root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        start = time.time()
        while self.status() is None:
            if time.time() - start > 2400 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(1)

    def fail(self, why):
        say(why, '\n'.join(self.log.read_text(errors='replace').split('\n')[-25:]))
        sys.exit(1)

    def control(self, kind):
        if WINDOWS:
            return None
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 'd.sock'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'load-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def status(self):
        if not WINDOWS:
            return self.control('status')
        r = subprocess.run([self.binary, 'daemon', 'status', '--format', 'json'], cwd=self.root, env=self.env, capture_output=True, text=True, encoding='utf-8')
        try:
            return json.loads(r.stdout)
        except ValueError:
            return None

    def busy(self):
        """(processor seconds used so far, whether a child process runs)"""
        pid = self.p.pid
        if WINDOWS:
            ask = f"(Get-Process -Id {pid}).CPU; @(Get-CimInstance Win32_Process -Filter 'ParentProcessId={pid}').Count"
            r = subprocess.run(['powershell', '-NoProfile', '-Command', ask], capture_output=True, text=True).stdout.split()
            return (float(r[0].replace(',', '.')), int(r[1]) > 0) if len(r) == 2 else (0, True)
        ticks, children = 0, False
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid:
                ticks = int(f[11]) + int(f[12])
            children = children or (int(f[1]) == pid and f[0] != 'Z')
        return ticks / os.sysconf('SC_CLK_TCK'), children

    def ready(self, limit=5400, quiet=QUIET):
        """Waits until everything is indexed and the daemon has rested for a while."""
        start = rested = time.time()
        used, _ = self.busy()
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(3)
            before, (used, children) = used, self.busy()
            probe = {'ready': True, 'enriched': True} if WINDOWS else self.control('probe') or {}
            if used - before > .6 or children or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > quiet:
                return
        self.fail('not ready in time')

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(300)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.out.close()


def git(daemon, cwd, *a):
    return subprocess.run(['git', *a], cwd=cwd, env=daemon.env, check=True, capture_output=True, text=True, encoding='utf-8').stdout


import base64, collections, lzma, re, shutil, sqlite3

work, repos, BINARY, NAME, DUMP, TRUTH = P(sys.argv[1]).resolve(), P(sys.argv[2]).resolve(), *sys.argv[3:7]
MINI = bool(os.environ.get('MINI'))
root = work / 'root'
PROJECT, TREE, STORE = root / 'repos' / 'project', root / 'repos' / 'tree', root / 'store.sqlite'
FULL = dict(GORTEX_TOOLS='full', GORTEX_TOOLS_MODE='defer')
began = time.time()


def note(*a):
    say(f'  [{(time.time() - began) / 60:.0f} min] {NAME}:', *a)


def ask_store(sql, *a):
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=60)
    try:
        return c.execute(sql, a).fetchall()
    finally:
        c.close()


def layers():
    who = ask_store("SELECT checkout_id, head_commit FROM checkouts WHERE root_path LIKE '%/repos/tree'")
    if not who:
        return None, '', [], ''
    route = ask_store('SELECT commit_generation_id, dirty_generation_id, state FROM checkout_routes WHERE checkout_id = ?', who[0][0])
    chain, g = [], (route[0][1] or route[0][0]) if route else None
    while g and len(chain) < 12:
        kind, state, commit, below = ask_store('SELECT generation_kind, state, provenance_commit_oid, base_generation_id FROM view_generations WHERE generation_id = ?', g)[0]
        chain.append((g, kind, state, (commit or '')[:9]))
        g = below
    return who[0][0], who[0][1], chain, route[0][2] if route else ''


def generations():
    return ask_store('SELECT generation_id, generation_kind, state, base_generation_id FROM view_generations ORDER BY 1')


def talk():
    """What the daemon said about the shared base."""
    found = []
    for f in (root / 'stdout.txt', root / 'daemon.log'):
        for t in f.read_text(errors='replace').split('\n') if f.exists() else []:
            if re.search('committed base|committed-base|base source plan|base advance', t):
                found.append(t[t.find('{'):][:420])
    return list(dict.fromkeys(found))


def wait_for_base(d, s, limit):
    """The daemon makes the shared base some time after the worktree was opened. A file that is written now and then keeps the worktree in use."""
    start, last, lines, paper = time.time(), 0, 0, TREE / 'zz_note.md'
    while time.time() - start < limit and d.p.poll() is None:
        if any(g[1:3] == ('dedicated', 'ready') for g in generations()):
            break
        if time.time() - last > 75 and not any(g[1:3] == ('dedicated', 'building') for g in generations()):
            last, lines = time.time(), lines + 1
            paper.write_text('# A note\n\n' + 'One more line.\n' * lines)
            s.tool('search_symbols', query='StubRest', limit=5)
        time.sleep(5)
    paper.unlink(missing_ok=True)
    time.sleep(3)
    d.ready(quiet=12)
    if any(g[1:3] == ('dedicated', 'ready') for g in generations()):
        note(f'the shared base was there after {time.time() - start:.0f} s, with {lines} writes in the worktree')
        return True
    note(f'no shared base after {limit} s; {generations()}')
    for t in talk()[-12:]:
        say('  log:', t)
    return False


def settle(d, head):
    """Waits until the worktree is served for this commit and the daemon rests."""
    start = time.time()
    while time.time() - start < 1800:
        _, at, chain, state = layers()
        building = ask_store("SELECT count(*) FROM view_generations WHERE state = 'building' AND generation_kind <> 'contract_analysis'")[0][0]
        if at == head and chain and all(x[2] == 'ready' for x in chain) and not building:
            d.ready(quiet=12)
            _, again, now, state = layers()
            if again == head and now == chain and (state == 'active' or time.time() - start > 300):
                return state, chain
        if d.p.poll() is not None:
            break
        time.sleep(3)
    for t in talk()[-12:]:
        say('  log:', t)
    d.fail(f'RESULT BAD  {NAME}: the worktree is not served for the commit: {layers()} {generations()}')


def routes():
    found = []
    for f in (root / 'stdout.txt', root / 'daemon.log'):
        for t in f.read_text(errors='replace').split('\n') if f.exists() else []:
            if '"claimed dedicated base source plan"' in t and t.find('{') >= 0:
                j = json.loads(t[t.find('{'):])
                found.append((j.get('generation'), j.get('route'), j.get('reason')))
    return list(dict.fromkeys(found))


def new_logs():
    for f in (root / 'stdout.txt', root / 'daemon.log'):
        if f.exists():
            f.write_text('')


def links(out, checkout):
    r = subprocess.run([DUMP, '-test.run', '^TestZZDump$', '-test.timeout', '15m'], cwd=root, capture_output=True, text=True,
                       env=os.environ | {'ZZ_STORE': str(STORE), 'ZZ_CHECKOUT': checkout, 'ZZ_OUT': str(out)})
    if r.returncode or not out.exists():
        sys.exit(f'RESULT BAD  {NAME}: its links could not be read: ' + (r.stdout + r.stderr)[-3000:])


def load(out):
    rows, one = {}, sys.intern
    with open(out, encoding='utf-8', errors='replace') as f:
        for t in f:
            kind, a, b, file, line, origin, label = t.rstrip('\n').split('\t')
            rows[(one(kind), one(a.removeprefix('project/')), one(b.removeprefix('project/')), one(file.removeprefix('project/')), int(line))] = (one(origin), one(label))
    if not any(k[1] == 'internal/graph/stub.go::AnswersTop' for k in rows):
        say(f'RESULT BAD  {NAME}: {out.name} has no link of the function that the second commit adds')
    return rows


def variant(how, one, two):
    """how = copied: the main folder is at the second commit and clean when the base is made. how = anew: the main folder has uncommitted changes then, so the base is parsed from the first commit."""
    shutil.rmtree(root, ignore_errors=True)
    subprocess.run(['cp', '-a', '--reflink=auto', str(work / 'kept'), str(root)], check=True)
    new_logs()
    d = Daemon(root, BINARY, **FULL)
    d.ready()
    stub = PROJECT / CHANGED[0]
    if how == 'copied':
        git(d, PROJECT, 'checkout', '-q', 'next')
    else:
        stub.write_text(stub.read_text() + '\n// A line that is not committed.\n')
    time.sleep(5)
    d.ready()
    if how == 'copied':  # the daemon reads the main folder's commit when it starts; before that it can still make the base for the first one
        d.stop()
        for x in root.glob('d.*'):
            x.unlink()
        d = Daemon(root, BINARY, **FULL)
        d.ready()
        note(f'{how}: started again; the main folder is at {ask_store("SELECT head_commit FROM checkouts")}, wanted {two[:9]}')
    first = two if how == 'copied' else one
    git(d, PROJECT, 'worktree', 'add', '-q', '--detach', str(TREE), first)
    s = Session(d, TREE, 'tree')
    s.tool('search_symbols', query='StubRest', limit=5)
    chain = settle(d, first)
    note(f'{how}: worktree opened, {chain}')
    made = wait_for_base(d, s, 600 if how == 'copied' else 2700)
    if not made and how == 'anew':
        d.fail(f'RESULT BAD  {NAME}: no base parsed anew')
    note(f'{how}: {"base made" if made else "no base"}, {generations()}; {routes()}')
    if how == 'anew':
        git(d, PROJECT, 'checkout', '-q', '--', CHANGED[0])
        git(d, PROJECT, 'checkout', '-q', 'next')
        time.sleep(5)
        d.ready()
        way = [two]
    else:
        way = [one, two]  # there and back, so that its layer is made again, now over the base
    for commit in way:
        git(d, TREE, 'checkout', '-q', '--detach', commit)
        s.tool('search_symbols', query='StubRest', limit=5)
        chain = settle(d, commit)
    for _ in range(4):
        if chain[1][-1][1] == 'dedicated' or not made:
            break
        note(f'{how}: not over the shared base yet, {chain}')
        for change in (lambda f: f.write_text('# A note\n'), lambda f: f.unlink()):
            change(TREE / 'zz_note.md')
            s.tool('search_symbols', query='StubRest', limit=5)
            time.sleep(25)
            chain = settle(d, two)
    under = 'the shared base' if chain[1][-1][1] == 'dedicated' else "the main folder's graph"
    if how == 'anew' and under != 'the shared base':
        for t in talk()[-12:]:
            say('  log:', t)
        d.fail(f'RESULT BAD  {NAME}: the worktree does not use the base that was parsed anew: {chain} {generations()}')
    note(f'{how}: worktree at the second commit, over {under}, {chain}; {generations()}; {routes()}')
    s.close()
    d.stop()
    wrong = 'reparse_git_tree' if how == 'copied' else 'copy_generation_zero'
    if any(r[1] == wrong for r in routes()):
        say(f'RESULT BAD  {NAME}: the base was not made as planned ({how}): {routes()}')
    links(work / f'{how}.tsv', layers()[0])
    if how == 'anew':
        links(work / 'folder.tsv', '')
    note(f'{how}: links read')


CHANGED = ['internal/graph/stub.go', 'internal/graph/store_sqlite/answers_new.go', 'internal/graph/store_sqlite/call_ancestors.go']


def second_commit():
    """The same changes as in the comparison of all answers: lines that move, a new file, a file that goes."""
    def git_(*a):
        return subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=repos / 'project', check=True, capture_output=True, text=True).stdout.strip()
    one = git_('rev-parse', 'HEAD')
    git_('checkout', '-q', '-b', 'next')
    f = repos / 'project' / CHANGED[0]
    head, tail = re.split(r'(?<=\n\))\n\n|(?<=\nimport "strings")\n\n', f.read_text(), maxsplit=1)
    f.write_text(f'{head}\n\nfunc AnswersTop(id string) string {{ return StubRest(id) }}\n\n{tail}')
    (repos / 'project' / CHANGED[1]).write_text('package store_sqlite\n\n// AnswersReader reads.\ntype AnswersReader struct{ s *Store }\n\nfunc (r *AnswersReader) Read(files []string) (string, bool) { return projectionJSON(files) }\n\nfunc NewAnswersReader(s *Store) *AnswersReader { return &AnswersReader{s: s} }\n')
    (repos / 'project' / CHANGED[2]).unlink(missing_ok=True)
    git_('add', '-A')
    git_('commit', '-q', '-m', 'change')
    two = git_('rev-parse', 'HEAD')
    git_('checkout', '-q', '-')
    return one, two


def space(target):
    m = re.match(r'(unresolved|external|stdlib|dep|ext|module|builtin)::', target)
    if m:
        return m[1]
    return 'built in' if target.startswith('project::') or '::builtin::' in target else 'the project' if re.match(r'[^:]+\.[A-Za-z0-9_]+(::|$)', target) else 'other'


def judged(rows):
    """The compiler's verdict for the Go links that lead to a definition in the project."""
    ask = {}
    for k in rows:
        kind, a, b, file, line = k
        name = b.split('::')[-1].split('.')[-1]
        if file.endswith('.go') and '::' in b and space(b) == 'the project' and re.fullmatch(r'\w+', name) and '#' not in b and line > 0 and kind not in ('defines', 'member_of', 'implements', 'overrides', 'extends', 'composes', 'param_of'):
            ask[k] = '\t'.join((file, str(line), name, b.split('::')[0]))
    verdicts = {}
    if ask:
        f = work / 'questions.tsv'
        f.write_text('\n'.join(sorted(set(ask.values()))) + '\n')
        r = subprocess.run([TRUTH, str(TREE), str(f)], cwd=TREE, capture_output=True, text=True, timeout=1500)
        say('  the type check:', r.stderr.strip()[-600:])
        if r.returncode:
            say('RESULT BAD  the type check failed')
        for t in r.stdout.split('\n'):
            q, _, v = t.rpartition('\t')
            verdicts[q] = v
    return {k: verdicts.get(q, 'no answer') for k, q in ask.items()}


def short(v):
    return v.split(':')[0]


def data(name, value):
    b = base64.b64encode(lzma.compress(json.dumps(value, ensure_ascii=False).encode('utf-8', 'surrogatepass'), preset=6)).decode()
    parts = [b[i:i + 3000] for i in range(0, len(b), 3000)]
    for i, part in enumerate(parts):
        say(f'DATA {name} {i + 1}/{len(parts)} {part}')


def compare(NAME, ref, got):
    more, less = [k for k in got if k not in ref], [k for k in ref if k not in got]
    other = [k for k in got if k in ref and got[k] != ref[k]]
    say(f'  {NAME}: {len(ref)} links, base parsed anew {len(got)}; only anew {len(more)}, only here {len(less)}, same link with another origin or label {len(other)}')
    v = judged(more + less)
    table = collections.Counter()
    for side, rows, notes in (('only anew', more, got), ('only here', less, ref)):
        for k in rows:
            table[side, k[0], space(k[2]), P(k[3]).suffix, notes[k][0] or '-', notes[k][1] or '-', short(v.get(k, 'not asked'))] += 1
    for k, n in table.most_common(90):
        say(f'  {NAME} | {n:6d} | ' + ' | '.join(k))
    for title, rows in (('only anew', more), ('only here', less)):
        c = collections.Counter(short(v.get(k, 'not asked')) for k in rows if space(k[2]) == 'the project')
        say(f'RESULT {NAME} | {title} | links to definitions of the project: ' + ', '.join(f'{k} {n}' for k, n in c.most_common()))
    names = collections.Counter(k[2] for k in more if v.get(k, '').startswith('wrong'))
    say(f'  {NAME}: wrong targets that only the base parsed anew has: ' + ', '.join(f'{k} {n}' for k, n in names.most_common(25)))
    names = collections.Counter(k[2] for k in less if v.get(k, '').startswith('wrong'))
    say(f'  {NAME}: wrong targets that only this side has: ' + ', '.join(f'{k} {n}' for k, n in names.most_common(25)))
    changed = collections.Counter((ref[k][0] or '-', ref[k][1] or '-', got[k][0] or '-', got[k][1] or '-') for k in other)
    for k, n in changed.most_common(15):
        say(f'  {NAME} | {n:6d} | same link: {k[0]} {k[1]} here, {k[2]} {k[3]} in the one parsed anew')
    data(NAME.replace(' ', '-'), {'more': [[*k, *got[k], v.get(k, '')] for k in more], 'less': [[*k, *ref[k], v.get(k, '')] for k in less]})


def main():
    one, two = second_commit()
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir(parents=True)
    shutil.copytree(repos, root / 'repos', symlinks=True)
    d = Daemon(root, BINARY)
    for r in sorted((root / 'repos').iterdir(), key=lambda r: (r.name == 'project', r.name)):
        if subprocess.run([BINARY, 'track', '--loading-wait', '60m', str(r)], cwd=r, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
            d.fail(f'RESULT BAD  {r.name} could not be tracked')
    d.ready()
    d.stop()
    note(f'indexed, {STORE.stat().st_size >> 20} MiB')
    for x in root.glob('d.*'):
        x.unlink()
    shutil.rmtree(work / 'kept', ignore_errors=True)
    root.rename(work / 'kept')
    variant('copied', one, two)
    variant('anew', one, two)
    got = load(work / 'anew.tsv')
    compare(f'{NAME} worktree over a copied base', load(work / 'copied.tsv'), got)
    compare(f'{NAME} main folder', load(work / 'folder.tsv'), got)
    say(f'RESULT {NAME} done after {(time.time() - began) / 60:.0f} min')


main()
PY
(cd "$work/src" && go build -o "$work/gortex" ./cmd/gortex && go build -o "$work/truth" ./cmd/zztruth && go test -c -o "$work/links.test" ./internal/indexer) || { echo "RESULT BAD  $name does not build"; exit 1; }
df -BG --output=avail "$work" | tail -1; echo "built after $SECONDS s"
timeout 4900 python3 "$work/run.py" "$work/a" "$work/repos" "$work/gortex" "$name" "$work/links.test" "$work/truth" 2>&1
r=$?; echo "end after $SECONDS s, $r"; exit "$r"
