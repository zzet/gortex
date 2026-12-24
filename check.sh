#!/bin/bash
# A worktree's layer stores the files its branch changes. Over a base that was copied from the main index it also stored most of the files
# it only read: a type checker had bound calls in the base that a layer build leaves open, so the files never looked the same.
# Part 1: the tests of the change, the same tests with parts of the change taken out, vet, lint and the package's tests.
# Part 2: what a worktree stores and answers (search, callers, usages, file content) before and after the change, over a copied base and
#         over a base read again from Git: after the first layer, a second commit and a save. The answers are measured against a whole
#         index of the same files. A generated project, and one release of three real projects against a later one.
# Part 3: what the second build of a new worktree costs (1,500 generated files, 600 changed): before, after, and in v0.64.14.
# The limits, set before the first run:
# 1. Files stored over a copied base: the same as over a base read again, plus files that use a declaration the branch removed or whose
#    signature it changed. Those are listed by name, each with the declaration. (part 2)
# 2. Answers over a copied base: nothing the whole index says is lost against before the change. (part 2)
# 3. After a second commit and after a save the same as in 1 and 2. (part 2)
# 4. Time and amount written of the second build: not above before the change, and at most 1.10 times v0.64.14 over a base read again. (part 3)
# 5. Every new test fails without the change. (part 1)
set -uo pipefail
PART=${PART:-1}; here=$PWD
fix=$(git rev-list -1 HEAD^ -- internal/indexer/builder_generation.go)
before=$(git rev-parse "$fix^")
echo "before: $(git log -1 --format='%h %s' "$before")"; echo "after:  $(git log -1 --format='%h %s' "$fix")"

if [ "$PART" = 1 ]; then
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
W=$RUNNER_TEMP/w; mkdir -p "$W/tmp"; export TMPDIR=$W/tmp
git worktree add -q --detach "$W/src" "$fix" && cd "$W/src" || exit 1
git diff --stat "$before" "$fix"
CODE=internal/indexer/builder_generation.go
T='^(TestLayerStoresOnlyTheChangeWhateverItsBaseWasMadeFrom|TestOpenCallBoundBelowServesItsFileFromBelow)$'
build() { go test -c -o "$W/$1" "${@:2}" ./internal/indexer 2> "$W/build.txt" || { echo "RESULT BAD build $1"; head -40 "$W/build.txt"; return 1; }; }
run() { # words, program, how often
  (cd internal/indexer && "$W/$2" -test.v -test.count="$3" -test.timeout 20m -test.run "$T" > "$W/$2.txt" 2>&1); local rc=$?
  echo "RESULT $1 | exit $rc | tests: $(grep -c '^--- PASS' "$W/$2.txt") passed, $(grep -c '^--- FAIL' "$W/$2.txt") failed | parts: $(grep -c '^    --- PASS' "$W/$2.txt") passed, $(grep -c '^    --- FAIL' "$W/$2.txt") failed"
  grep -E '^ *--- FAIL|_test\.go:[0-9]+:|panic:|DATA RACE|timed out' "$W/$2.txt" | head -40
  [ $rc = 0 ] || grep -vE '^(=== |\{|    --- PASS|--- PASS)' "$W/$2.txt" | head -160
}
without() { # words, name, perl expression
  perl -0pi -e "$3" $CODE
  if git diff --quiet -- $CODE; then echo "RESULT BAD nothing was taken out: $1"; else git diff -U0 -- $CODE | grep '^[-+][^-+]'; build "$2" && run "$1 (has to fail)" "$2" 1; fi
  git checkout -q -- $CODE
}
build new "${RACE[@]}" && run "with the change, race detector" new 10
without "without the change" none 's/leftover = p\.withoutCallsBoundBelow\(remaining, baseAtPath, matched, changed\)/leftover = remaining/'
without "a build does not know what was reshaped" unknown 's/carried\.reshaped = plan\.reshaped/_ = plan.reshaped/'
without "no exception for a reshaped declaration" exception 's/if len\(p\.reshaped\) > 0 \{/if false {/'
without "any link counts, whoever wrote it" any 's/(if !matched\[i\]) && builderSemanticEdgeBelow\(edge, changed, p\.survivors\) (\{\n\t\t\tsite :=)/$1 $2/'
without "test links do not follow their call" tests 's/if matched\[i\] \|\| edge\.Kind != graph\.EdgeTests \{/if true {/'
without "the mark of an inferred call counts as a difference" strategy 's/ \|\| key == "resolution_strategy"//'
if git -C "$here" grep -q TestFirstTextSearchFindsACommitMadeWhileParked HEAD^ -- internal/mcp; then
  git worktree add -q --detach "$W/search" "$(git -C "$here" rev-parse HEAD^)"
  (cd "$W/search" && go test -v -count=5 -timeout 20m -run '^(TestFirstTextSearchFindsACommitMadeWhileParked)$' ./internal/mcp/ > "$W/search.txt" 2>&1)
  echo "RESULT another question, a text search as the first request after a commit in a parked worktree | $(grep -c '^--- PASS' "$W/search.txt") passed, $(grep -c '^--- FAIL' "$W/search.txt") failed"
  grep -vE '^(=== |\{)' "$W/search.txt" | head -80
fi
go vet ./internal/indexer/ && echo "RESULT ok   go vet" || echo "RESULT BAD go vet"
GOBIN=$W go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 || echo "RESULT BAD no lint program"
GOMEMLIMIT=9GiB "$W/golangci-lint" run --timeout=20m --new-from-rev "$before" ./internal/indexer/ && echo "RESULT ok   lint" || echo "RESULT BAD lint"
for half in indexer:1/2 indexer:2/2; do
  TEST_RACE=false go run ./scripts/ci-test --partition $half > "$W/suite.txt" 2>&1; rc=$?
  echo "RESULT $([ $rc = 0 ] && echo 'ok  ' || echo 'BAD ') tests $half, exit $rc, failed before a rerun: $(grep -cE '^ *--- FAIL' "$W/suite.txt")"
  grep -E -B40 -A5 '^ *--- FAIL' "$W/suite.txt" | head -300
  tail -3 "$W/suite.txt"
done
exit 0
fi

if [ "$PART" = 2 ]; then
W=/mnt/answers
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/answers
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
nproc; free -m | sed -n 2p
git worktree add -q --detach $W/src-before "$before" && git worktree add -q --detach $W/src-after "$fix" || exit 1
# The program after the change also names each file that keeps its open calls, and the declaration that is the reason.
perl -0pi -e 's/(if _, reshaped := p\.reshaped\[edge\.To\]; reshaped \{\n)/$1\t\t\t\tprintln("KEPT-FOR-RESHAPED", edge.FilePath, edge.To)\n/' $W/src-after/internal/indexer/builder_generation.go
git -C $W/src-after diff | grep '^[-+][^-+]' || echo "RESULT BAD the program does not name the files it keeps"
for v in before after; do (cd $W/src-$v && go build -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD build $v"; exit 1; }; done
mkdir $W/real && cd $W/real || exit 1
get() { # name, address, old release, new release
  git clone -q --depth 1 --branch "$3" "$2" "$1" 2>&1 | tail -1
  git -C "$1" fetch -q --depth 1 origin "refs/tags/$4:refs/tags/$4" || echo "RESULT BAD $1 has no $4"
}
get zod https://github.com/colinhacks/zod v3.22.4 v3.23.8
get flask https://github.com/pallets/flask 2.3.3 3.0.3
get zap https://github.com/uber-go/zap v1.26.0 v1.27.0
(cd zap && go mod download; mkdir ../new && git show v1.27.0:go.mod > ../new/go.mod && git show v1.27.0:go.sum > ../new/go.sum && cd ../new && go mod download)
cat > $W/answers.py <<'PY'
import concurrent.futures, json, os, pathlib, queue, re, shutil, socket, sqlite3, subprocess, sys, threading, time
from collections import Counter
P = pathlib.Path
W = P(sys.argv[1])
QUIET, MIB, STARTED = 10, 2**20, time.time()
GO = {k: subprocess.run(['go', 'env', k], capture_output=True, text=True).stdout.strip() for k in ('GOMODCACHE', 'GOCACHE', 'GOROOT')}
printing = threading.Lock()


class Session:
    """One agent: its own `gortex mcp` process, started in the worktree."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd, self.lock = 0, queue.Queue(), str(cwd), threading.Lock()
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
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
            start = time.perf_counter()
            self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
            while True:
                try:
                    m = self.replies.get(timeout=max(.01, limit - (time.perf_counter() - start)))
                except queue.Empty:
                    return {'error': {'message': f'no answer in {limit} s'}}
                if m['id'] == self.n:
                    return m

    def call(self, tool, **arguments):
        m = self.rpc('tools/call', {'name': tool, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
        return '\n'.join(c.get('text', '') for c in m.get('result', {}).get('content', [])) or json.dumps(m)[:400]

    def search(self, name):
        return self.call('search', operation='symbols', query=name, output={'format': 'json'})

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary, say):
        self.root, self.binary, self.say = root, binary, say
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(GO)
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[advice]\n\tdetachedHead = false\n')
        self.store, self.out = root / 'store.sqlite', open(root / 'daemon.txt', 'a')
        start = time.time()
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('status') is None:
            if time.time() - start > 300 or self.p.poll() is not None:
                raise RuntimeError('the daemon did not answer: ' + (root / 'daemon.txt').read_text(errors='replace')[-1500:])
            time.sleep(.2)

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

    def processor(self):
        try:
            f = open(f'/proc/{self.p.pid}/stat').read().rsplit(')', 1)[1].split()
            return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')
        except OSError:
            return 0

    def rest(self, limit, more=lambda: False):
        """Waits until the daemon is ready and has done nothing for a while."""
        start = last = time.time()
        used = self.processor()
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(1)
            before, used = used, self.processor()
            probe = self.control('probe') or {}
            if used - before > .2 or more() or not (probe.get('ready') and probe.get('enriched')):
                last = time.time()
            if time.time() - last > QUIET:
                return last
        if self.p.poll() is not None:
            raise RuntimeError('the daemon ended')
        return None

    def git(self, cwd, *a):
        r = subprocess.run(['git', *a], cwd=cwd, env=self.env, capture_output=True, text=True)
        if r.returncode:
            raise RuntimeError('git ' + ' '.join(a)[:80] + ': ' + r.stderr[-300:])

    def read(self, cwd, *a):
        r = subprocess.run(['git', *a], cwd=cwd, env=self.env, capture_output=True, text=True)
        if r.returncode:
            raise RuntimeError('git ' + ' '.join(a)[:80] + ': ' + r.stderr[-300:])
        return r.stdout

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(300)
        except subprocess.TimeoutExpired:
            self.p.kill()

    def layers(self):
        try:
            db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=5)
            rows = db.execute('SELECT generation_id, generation_kind, coalesce(base_generation_id, 0), state FROM view_generations ORDER BY 1').fetchall()
            db.close()
            return rows
        except sqlite3.Error:
            return []

    def events(self, *starts):
        rows, seen = [], set()
        for f in (self.root / 'daemon.txt', self.root / 'daemon.log'):
            if f.exists():
                for line in open(f, errors='replace'):
                    if line in seen or not line.startswith('{'):
                        continue
                    seen.add(line)
                    try:
                        j = json.loads(line)
                    except ValueError:
                        continue
                    if any(j.get('msg', '').startswith(s) for s in starts):
                        rows.append((j.get('ts', 0), j))
        return [j for _, j in sorted(rows, key=lambda r: r[0])]


FOLDERS, FILES = 6, 50


def source(folder, file, branch, reshaped=False):
    """One module: a class whose methods call other modules, and some functions. The branch changes and adds some."""
    uses = [((folder * 7 + file * 3 + k * 11) % FOLDERS, (file * 5 + k * 17) % FILES) for k in range(5)]
    uses = [u for u in dict.fromkeys(uses) if u != (folder, file)]
    out = [f"import {{ Service{a}x{b}, make{a}x{b} }} from '../part{a}/module{b}';" for a, b in uses]
    me = f'{folder}x{file}'
    out += ['', f'export interface Options{me} {{ name: string; size: number; next?: Options{me}; }}', '', f'export class Service{me} {{', f'  private readonly items: Options{me}[] = [];']
    for k in range(9):
        a, b = uses[k % len(uses)]
        out += [f'  method{k}(input: Options{me}, count = {k}): number {{', f'    const other = new Service{a}x{b}();',
                f'    if (count > {k + (3 if branch else 1)}) {{', f'      return other.method{(k + 1) % 9}(make{a}x{b}(input.name), count - 1) + this.method{(k + 2) % 9}(input, count - 1);', '    }',
                '    this.items.push(input);', f'    return this.items.length + input.size * {k + 2};', '  }']
    out += ['}', '', f'export function make{me}(name: string{", size = 0" if reshaped else ""}): Options{me} {{', '  return { name, size: name.length };', '}']
    name, value = ('onlyOnBranch', 'branch') if branch else ('onlyOnMain', 'main')
    out += ['', f'export function {name}{me}(): number {{', f"  return new Service{me}().method{0 if branch else 1}(make{me}('{value}'));", '}']
    return '\n'.join(out) + '\n'


class Generated:
    name = 'generated TypeScript, 300 files'

    def create(self, d, repo):
        repo.mkdir()
        d.git(repo, 'init', '-q', '-b', 'main')
        for branch in (False, True):
            if branch:
                d.git(repo, 'checkout', '-q', '-b', 'other')
            for a in range(FOLDERS):
                (repo / f'src/part{a}').mkdir(parents=True, exist_ok=True)
                for b in range(FILES):
                    if not branch or b % 5 < 2:
                        (repo / f'src/part{a}/module{b}.ts').write_text(source(a, b, branch))
            if not branch:
                (repo / 'package.json').write_text('{"name": "project", "version": "1.0.0"}\n')
                (repo / 'NOTES.txt').write_text('first\n')
            d.git(repo, 'add', '-A')
            d.git(repo, 'commit', '-q', '-m', 'other' if branch else 'first')
        d.git(repo, 'checkout', '-q', 'main')

    def dirty(self, repo):
        (repo / 'NOTES.txt').write_text('first\nchanged\n')

    def second(self, d, tree):
        # Other files call make0x4, whose parameters change here.
        (tree / 'src/part0/module4.ts').write_text(source(0, 4, True, True))

    def save(self, d, tree):
        (tree / 'src/part1/module4.ts').write_text(source(1, 4, True, True))


class Real:
    """The main checkout is at one release and the branch at a later one. The second commit takes one changed file back to its old text,
    the save another one."""

    def __init__(self, project, before, after, ending, notes):
        self.project, self.before, self.after, self.ending, self.notes = project, before, after, ending, notes
        self.name = f'{project} {before} to {after}'

    def create(self, d, repo):
        shutil.copytree(W / 'real' / self.project, repo, symlinks=True)
        d.git(repo, 'checkout', '-q', '-f', '-B', 'main', self.before + '^{commit}')
        d.git(repo, 'checkout', '-q', '-b', 'other')
        d.git(repo, 'read-tree', '-u', '--reset', self.after + '^{tree}')
        d.git(repo, 'commit', '-q', '-m', 'other')
        d.git(repo, 'checkout', '-q', 'main')
        lines = d.read(repo, 'diff', '--numstat', '--diff-filter=M', 'main', 'other').splitlines()
        rows = [line.split('\t') for line in lines]
        rows = [(int(a) + int(b), f) for a, b, f in rows if f.endswith(self.ending) and a != '-' and not re.search(r'(_test\.go|\.test\.ts)$|(^|/)(tests?|__tests__)/', f)]
        self.targets = [f for _, f in sorted(rows, reverse=True)[:2]]

    def dirty(self, repo):
        with open(repo / self.notes, 'a') as f:
            f.write('\nchanged\n')

    def second(self, d, tree):
        (tree / self.targets[0]).write_text(d.read(tree, 'show', 'main:' + self.targets[0]))

    def save(self, d, tree):
        (tree / self.targets[1]).write_text(d.read(tree, 'show', 'main:' + self.targets[1]))


STATES = ('FIRST LAYER', 'SECOND COMMIT', 'SAVE')
OWN = 'project/'
# What only tells when and from where an answer came, how long it is, or how a result was ranked.
VOLATILE = re.compile(r'etag|generation|fingerprint|took|elapsed|_ms$|timing|fresh|revision|epoch|^view|token|as_of|indexed|mtime|score|rank|bytes|session|checkout|layer|cursor|absolute|abs_path|hint|root$', re.I)


def clean(value):
    if isinstance(value, dict):
        return {k: clean(v) for k, v in value.items() if not VOLATILE.search(k)}
    if isinstance(value, list):
        return [clean(v) for v in value]
    return value


def flat(value, path=''):
    """An answer as separate facts, without the order of its lists."""
    if isinstance(value, dict):
        out = []
        for k, v in sorted(value.items()):
            out += flat(v, f'{path}.{k}')
        return out
    if isinstance(value, list):
        return [(path + '[]', json.dumps(v, sort_keys=True)) for v in value]
    return [(path, json.dumps(value))]


class Questions:
    """The same questions for every state and every daemon, chosen from the whole index of the branch."""

    def __init__(self, store):
        db = sqlite3.connect(f'file:{store}?mode=ro', uri=True, timeout=60)
        own = db.execute("SELECT id, name, file_path FROM nodes WHERE view_gen = 0 AND kind IN ('function', 'method') ORDER BY id").fetchall()
        known = {r[0]: r for r in own}
        called = [r[0] for r in db.execute("SELECT DISTINCT to_id FROM edges WHERE view_gen = 0 AND kind = 'calls' ORDER BY 1") if r[0] in known]
        opened = {re.split(r'::|\.', r[0])[-1] for r in db.execute("SELECT DISTINCT to_id FROM edges WHERE view_gen = 0 AND kind = 'calls' AND to_id LIKE '%unresolved::%'")}
        waiting = [r[0] for r in own if r[1] in opened]
        types = [r[0] for r in db.execute("SELECT id FROM nodes WHERE view_gen = 0 AND kind IN ('type', 'interface') ORDER BY id")]
        db.close()

        def pick(rows, n):
            return rows[::max(1, len(rows) // n)][:n]
        self.symbols = sorted({*pick([r[0] for r in own], 40), *pick(called, 50), *pick(waiting, 40), *pick(types, 25)})
        self.names = pick(sorted({known[i][1] for i in self.symbols if i in known}), 45)
        self.files = pick(sorted({i.split('::')[0] for i in self.symbols}), 25)
        self.why = f'{len(self.symbols)} symbols, {len(self.names)} names, {len(self.files)} files; the whole index has {len(own)} functions, {len(called)} of them called, {len(waiting)} with an open call to their name'

    def ask(self, session):
        out = {}

        def put(key, tool, operation, keep=lambda j: j, **arguments):
            text = session.call(tool, operation=operation, output={'format': 'json', 'max_bytes': 0}, **arguments)
            try:
                out[key] = flat(clean(keep(json.loads(text))))
            except ValueError:
                out[key] = [('text', re.sub(r'\d+(\.\d+)? ?ms', '', text)[:400])]
        for i in self.symbols:
            put(('usages', i), 'relations', 'usages', target={'symbol': i}, options={'limit': 0})
            put(('usages, with unconfirmed ones', i), 'relations', 'usages', target={'symbol': i}, options={'limit': 0, 'min_tier': 'text_matched'})
            put(('callers', i), 'relations', 'callers', target={'symbol': i}, options={'depth': 1, 'limit': 500})
        for name in self.names:
            put(('search', name), 'search', 'symbols', lambda j, name=name: {'found': sorted(r.get('id', '') for r in j['results'] if r.get('name') == name)} if isinstance(j, dict) and 'results' in j else j, query=name, options={'limit': 200})
        for f in self.files:
            put(('file content', f), 'read', 'file', target={'file': f.removeprefix(OWN)})
        return out


def useful(answers):
    """How many answers hold something, so that a check that only compares refusals is seen as one."""
    n, full, errors = Counter(), Counter(), Counter()
    for (kind, _), facts in answers.items():
        n[kind] += 1
        text = ' '.join(t for _, t in facts)
        errors[kind] += 'jsonrpc' in text or any(p == 'text' and ('not found' in t or 'rror' in t) for p, t in facts)
        full[kind] += any(p.endswith('[]') or (kind == 'file content' and len(t) > 40) for p, t in facts)
    return ', '.join(f'{k}: {full[k]} of {n[k]} with content' + (f', {errors[k]} errors' if errors[k] else '') for k in n)


def kinds(one, other):
    """What is different between two answers to the same question, in words, with an example of each."""
    a, b = Counter(one), Counter(other)
    left, right = list((a - b).elements()), list((b - a).elements())
    found = {}

    def row(text):
        try:
            v = json.loads(text)
        except ValueError:
            return None
        return v if isinstance(v, dict) else None
    paired = set()
    for path, text in left:
        v = row(text)
        if v is None:
            found.setdefault(f'{path} differs' if any(p == path for p, _ in right) else f'{path} only in the worktree', f'{text[:160]} | ' + ' '.join(t[:160] for p, t in right if p == path)[:200])
            continue
        key = tuple(str(v.get(k)) for k in ('id', 'from', 'to', 'kind', 'line'))
        for n, (p, t) in enumerate(right):
            w = row(t) if p == path and n not in paired else None
            if w is not None and tuple(str(w.get(k)) for k in ('id', 'from', 'to', 'kind', 'line')) == key:
                paired.add(n)
                columns = sorted(k for k in {*v, *w} if v.get(k) != w.get(k))
                found.setdefault(f"{path} {v.get('kind')}: differs in {', '.join(columns)}", '; '.join(f'{k}: {str(v.get(k))[:80]} | {str(w.get(k))[:80]}' for k in columns))
                break
        else:
            found.setdefault(f"{path} {v.get('kind')} only in the worktree, origin {v.get('origin')}, name only {v.get('name_only')}", text[:330])
    for n, (path, text) in enumerate(right):
        v = row(text)
        if v is not None and n not in paired:
            found.setdefault(f"{path} {v.get('kind')} only in the other, origin {v.get('origin')}, name only {v.get('name_only')}", text[:330])
        elif v is None and not any(p == path for p, _ in left):
            found.setdefault(f'{path} only in the other', text[:160])
    return found


def differences(title, answers, truth, most=6):
    """Prints how many answers are the same, and returns the questions with another answer."""
    other, reasons, examples = set(), Counter(), {}
    for key, value in truth.items():
        found = kinds(answers.get(key, [('text', 'not asked')]), value)
        if found:
            other.add(key)
        for reason, example in found.items():
            reasons[f'{key[0]}: {reason}'] += 1
            examples.setdefault(f'{key[0]}: {reason}', f'{key[1]}: {example}')
    say(f'RESULT {title}: {len(truth) - len(other)} of {len(truth)} answers are the same')
    for reason, n in reasons.most_common(most):
        say(f'      {n} x {reason}\n          e.g. {examples[reason][:700]}')
    if len(reasons) > most:
        say(f'      ... and {len(reasons) - most} more kinds')
    return other


def stored(store, layer):
    db = sqlite3.connect(f'file:{store}?mode=ro', uri=True, timeout=60)
    files = {r[0].removeprefix(OWN) for r in db.execute("SELECT DISTINCT file_path FROM nodes WHERE view_gen = ? AND kind = 'file'", (layer,))}
    nodes = db.execute('SELECT count(*) FROM nodes WHERE view_gen = ?', (layer,)).fetchone()[0]
    edges = db.execute('SELECT count(*) FROM edges WHERE view_gen = ?', (layer,)).fetchone()[0]
    db.close()
    return files, nodes, edges


def say(*a):
    text = ' '.join(map(str, a))
    with printing:
        print(text, flush=True)


def track(d, repo):
    if subprocess.run([d.binary, 'track', '--loading-wait', '30m', str(repo)], cwd=repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        raise RuntimeError('the project could not be tracked')
    d.rest(900)


def whole(project, slot, state, questions=None):
    """The answers of a project whose main checkout holds the files of one state, indexed as a whole."""
    root = W / 'run' / slot
    root.mkdir(parents=True)
    d = Daemon(root, str(W / 'gortex-after'), say)
    try:
        repo = root / 'project'
        project.create(d, repo)
        d.git(repo, 'checkout', '-q', 'other')
        if state > 0:
            project.second(d, repo)
        if state > 1:
            project.save(d, repo)
        if state:
            d.git(repo, 'commit', '-q', '-a', '-m', 'state')
        track(d, repo)
        questions = questions or Questions(d.store)
        s = Session(d, repo)
        answers = questions.ask(s)
        s.close()
        d.stop()
        return questions, answers
    except BaseException:
        d.p.kill()
        raise


class Times(threading.Thread):
    """When each layer was seen first in each state."""

    def __init__(self, d):
        super().__init__(daemon=True)
        self.d, self.seen, self.stop = d, {}, threading.Event()

    def run(self):
        while not self.stop.wait(.1):
            for number, kind, base, state in self.d.layers():
                self.seen.setdefault((number, state), time.time())

    def built(self, number):
        a, b = self.seen.get((number, 'building')), self.seen.get((number, 'ready'))
        return b - a if a and b else 0


def worktree(project, slot, version, kind, questions):
    """What a worktree stores and answers after its first layer, a second commit and a save."""
    label = f'{project.name}, {version}, base {kind}'
    root = W / 'run' / slot
    root.mkdir(parents=True)
    d, out = Daemon(root, str(W / f'gortex-{version}'), say), {}
    try:
        repo, tree = root / 'project', root / 'tree'
        project.create(d, repo)
        track(d, repo)
        if kind == 'read again':
            project.dirty(repo)
            time.sleep(3)
            d.rest(120)
        times = Times(d)
        times.start()
        begun = time.time()
        d.git(repo, 'worktree', 'add', '-q', '-b', 'work', str(tree), 'other')
        s, stop = Session(d, tree), threading.Event()

        def ask():
            while not stop.wait(1):
                s.search('nothingHasThisName')
        threading.Thread(target=ask, daemon=True).start()

        def settle(kinds_wanted, after, limit):
            end = time.time() + limit
            while time.time() < end and d.p.poll() is None:
                rows = [r for r in d.layers() if r[1] in kinds_wanted and r[2] and r[3] == 'ready' and r[0] > after]
                if rows:
                    d.rest(120, lambda: any(r[3] == 'building' for r in d.layers()))
                    return [r for r in d.layers() if r[1] in kinds_wanted and r[2] and r[3] == 'ready' and r[0] > after][-1]
                time.sleep(.5)
            raise RuntimeError(f'no new layer; layers: {d.layers()}')
        last, read = 0, 0
        for state, name in enumerate(STATES):
            if state == 1:
                project.second(d, tree)
                d.git(tree, 'commit', '-q', '-a', '-m', 'second')
            if state == 2:
                project.save(d, tree)
            row = settle(['dirty'] if state == 2 else ['commit'], last, 600)
            if state == 0:
                plans = d.events('claimed dedicated base source plan')
                want = 'copy_generation_zero' if kind == 'copied' else 'reparse_git_tree'
                if not plans or plans[-1].get('route') != want:
                    say(f'RESULT BAD {label}: the base is not {kind}: ' + '; '.join(f"{j.get('route')} ({j.get('reason')})" for j in plans[-2:]))
            changed = set(d.read(tree, 'diff', '--name-only', *(() if state == 2 else ('main',))).split())
            files, nodes, edges = stored(d.store, row[0])
            text = (root / 'daemon.txt').read_text(errors='replace')
            kept = {m.group(1).removeprefix(OWN): m.group(2) for m in re.finditer(r'KEPT-FOR-RESHAPED (\S+) (\S+)', text[read:])}
            read = len(text)
            say(f'RESULT {label}: {name}, {len(changed)} files changed: {len(files)} files stored ({nodes} symbols, {edges} links), {len(files - changed)} of them not changed; built in {times.built(row[0]):.1f} s' + (f', {time.time() - begun:.0f} s after the new worktree everything rests' if state == 0 else ''))
            last = max(r[0] for r in d.layers())
            out[state] = {'answers': questions.ask(s), 'files': files, 'changed': changed, 'kept': kept, 'built': times.built(row[0]), 'rows': nodes + edges}
        stop.set()
        times.stop.set()
        s.close()
        d.stop()
    except Exception as e:
        say(f'RESULT BAD {label}: {type(e).__name__} {str(e)[:1500]}')
        d.p.kill()
    return out


def lost(before, after, truth):
    """Facts of the whole index that the worktree told before the change and does not tell any more."""
    out = []
    for key, facts in truth.items():
        gone = (Counter(before.get(key, [])) & Counter(facts)) - Counter(after.get(key, []))
        out += [(key, path, text) for path, text in gone.elements()]
    return out


def judge(title, good, text):
    say(f"RESULT {'ok  ' if good else 'BAD '} {title}: {text}")


def project_run(slot, make):
    begun, name = time.time(), make().name
    try:
        questions, first = whole(make(), slot + '-whole-0', 0)
        say(f'\n===== {name}: {questions.why}\n    {useful(first)}')
        truth = {0: first, 1: whole(make(), slot + '-whole-1', 1, questions)[1], 2: whole(make(), slot + '-whole-2', 2, questions)[1]}
        differences(f'{name}: CONTROL, the whole index twice', whole(make(), slot + '-whole-again', 0, questions)[1], first)
        got = {(v, k): worktree(make(), f"{slot}-{v}-{'copied' if k == 'copied' else 'again'}", v, k, questions) for k in ('copied', 'read again') for v in ('before', 'after')}
        for state, step in enumerate(STATES):
            title = f'{name}, {step}'
            if not all(state in g for g in got.values()):
                judge(title, False, 'not every worktree got this far')
                continue
            wrong = {key: differences(f'{title}: {key[0]}, base {key[1]}, against the whole index', g[state]['answers'], truth[state]) for key, g in got.items()}
            a, b = got['after', 'copied'][state], got['after', 'read again'][state]
            more = a['files'] - b['files']
            kept = {f: a['kept'][f] for f in sorted(more) if f in a['kept']}
            judge(f'{title}, files stored', more <= set(kept) and not b['files'] - a['files'],
                  f"{len(a['files'])} over a copied base ({len(got['before', 'copied'][state]['files'])} before the change), {len(b['files'])} over a base read again; more only because they use a changed or removed declaration: "
                  + (', '.join(f'{f} ({why})' for f, why in kept.items()) or 'none') + ('; WITHOUT A REASON: ' + ' '.join(sorted(more - set(kept))[:20]) if more - set(kept) else '')
                  + ('; ONLY over the base read again: ' + ' '.join(sorted(b['files'] - a['files'])[:20]) if b['files'] - a['files'] else ''))
            for k in ('copied', 'read again'):
                x, y = got['before', k][state], got['after', k][state]
                gone = lost(x['answers'], y['answers'], truth[state])
                judge(f'{title}, answers over a base {k}', not gone, f"{len(gone)} right facts lost, {len(lost(y['answers'], x['answers'], truth[state]))} won; answers that differ from the whole index: {len(wrong['before', k])} before, {len(wrong['after', k])} after, {len(wrong['after', k] - wrong['before', k])} of them only after")
                for key, path, text in gone[:6]:
                    say(f'      lost: {key[0]} {key[1]} {path} {text[:400]}')
                for key in sorted(wrong['after', k] - wrong['before', k])[:4]:
                    for reason, example in list(kinds(y['answers'].get(key, []), truth[state][key]).items())[:3]:
                        say(f'      only after: {key[0]} {key[1]}: {reason}: {example[:400]}')
                judge(f'{title}, build over a base {k}', y['built'] <= x['built'] * 1.5 + 2, f"{x['built']:.1f} s before, {y['built']:.1f} s after (three projects at once, no quiet machine); {x['rows']} rows before, {y['rows']} after")
            differences(f'{title}: after, a copied base against one that was read again', a['answers'], b['answers'], 4)
    except Exception as e:
        say(f'RESULT BAD {name}: {type(e).__name__} {str(e)[:1500]}')
    say(f'  ({name}: {time.time() - begun:.0f} s)')


with concurrent.futures.ThreadPoolExecutor(3) as pool:
    for job in [pool.submit(project_run, slot, make) for slot, make in (
            ('generated', Generated), ('zod', lambda: Real('zod', 'v3.22.4', 'v3.23.8', '.ts', 'README.md')),
            ('flask', lambda: Real('flask', '2.3.3', '3.0.3', '.py', 'README.md')), ('zap', lambda: Real('zap', 'v1.26.0', 'v1.27.0', '.go', 'README.md')))]:
        job.result()
say(f'\nall done after {time.time() - STARTED:.0f} s')
PY
python3 $W/answers.py "$W"
exit 0
fi

W=/mnt/layer
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/layer
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
df -hT $W | tail -1; nproc; free -m | sed -n 2p; uname -r
export GROUP=/sys/fs/cgroup/traced
sudo mkdir -p $GROUP || exit 1
(sudo apt-get install -y -q bpftrace || { sudo apt-get update -q; sudo apt-get install -y -q bpftrace; }) > /dev/null 2>&1
command -v bpftrace > /dev/null && bpftrace --version || { echo "RESULT BAD no bpftrace"; exit 1; }
cat > $W/trace.bt <<'BT'
kprobe:vfs_write /cgroup == cgroupid("/sys/fs/cgroup/traced")/ {
  $f = (struct file *)arg0;
  @w[comm, str($f->f_path.dentry->d_name.name)] = sum(arg2);
  @n[$f->f_inode->i_ino] = str($f->f_path.dentry->d_name.name);
}
tracepoint:writeback:writeback_dirty_folio /cgroup == cgroupid("/sys/fs/cgroup/traced")/ { @d[args->ino] = count(); }
tracepoint:syscalls:sys_exit_writev, tracepoint:syscalls:sys_exit_pwritev, tracepoint:syscalls:sys_exit_pwritev2,
tracepoint:syscalls:sys_exit_copy_file_range, tracepoint:syscalls:sys_exit_sendfile64, tracepoint:syscalls:sys_exit_splice
/cgroup == cgroupid("/sys/fs/cgroup/traced") && args->ret > 0/ { @o[probe] = sum(args->ret); }
interval:s:5 { print(@w, 25); print(@d, 25); print(@o); print(@n); clear(@w); clear(@d); clear(@o); clear(@n); printf("--\n"); }
BT
# The trace has to see a known amount before anything long starts.
sudo bpftrace -B line $W/trace.bt > $W/probe.txt 2>&1 & t=$!
for _ in $(seq 40); do grep -q Attaching $W/probe.txt && break; sleep .5; done; sleep 2
bash -c "echo \$\$ | sudo tee $GROUP/cgroup.procs > /dev/null; dd if=/dev/zero of=$W/known-file bs=1M count=8 2>/dev/null"
sleep 7; sudo pkill -INT bpftrace; wait $t
grep -q 'known-file\]: 8388608' $W/probe.txt || { echo "RESULT BAD the trace does not see a known write:"; head -60 $W/probe.txt; exit 1; }
grep -q '@d\[[0-9]*\]: 2048' $W/probe.txt && echo "the trace sees a known write of 8 MiB, by name and by page" || { echo "the trace sees a known write of 8 MiB by name, but not 2048 pages:"; grep '@d' $W/probe.txt | head; }
rm -f $W/known-file
build() { # name, commit
  git worktree add -q --detach "$W/src" "$2" && (cd "$W/src" && git log -1 --format="$1: %h %s" && go build -o "$W/gortex-$1" ./cmd/gortex 2> "$W/build.txt") || { echo "RESULT BAD build of $1"; tail -20 "$W/build.txt"; exit 1; }
  git worktree remove --force "$W/src"
}
build before "$before"; build after "$fix"; build old v0.64.14; go clean -cache
cat > $W/layer.py <<'PY'
import json, os, pathlib, queue, re, shutil, socket, sqlite3, struct, subprocess, sys, threading, time, urllib.request
from collections import Counter, defaultdict
P = pathlib.Path
part, W, GROUP = sys.argv[1], P(sys.argv[2]), os.environ['GROUP']
FOLDERS, FILES, QUIET, MIB = (30 if part == '1' else 120), 50, 15, 2**20
RUNS = [('old', 'read again'), ('after', 'copied'), ('before', 'copied'), ('before', 'copied'), ('after', 'copied'), ('old', 'read again')]
NAMES = {'before': 'before the change', 'after': 'after the change', 'old': 'v0.64.14'}
MEASURED = defaultdict(list)
STARTED = time.time()


def say(*a):
    print(*a, flush=True)


class Session:
    """One agent: its own `gortex mcp` process, started in the worktree."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'layer', 'version': '1'}}, 300)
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
                return {'error': {'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return m

    def search(self, name):
        return self.rpc('tools/call', {'name': 'search', 'arguments': {'operation': 'symbols', 'query': name, 'output': {'format': 'json'}}, '_meta': {'cwd': self.cwd}}, 90)

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary, port):
        self.root, self.binary, self.port = root, binary, port
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_DAEMON_PPROF_ADDR=f'127.0.0.1:{port}', GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[advice]\n\tdetachedHead = false\n')
        self.store, self.out = root / 'store.sqlite', open(root / 'daemon.txt', 'a')
        start = time.time()
        self.p = subprocess.Popen(['bash', '-c', f'echo $$ | sudo tee {GROUP}/cgroup.procs > /dev/null; exec "$0" "$@"', binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('status') is None:
            if time.time() - start > 600 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)

    def fail(self, why):
        say(f'RESULT BAD: {why}', '\n'.join((self.root / 'daemon.txt').read_text(errors='replace').split('\n')[-40:]))
        os._exit(1)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(120)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'layer'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def io(self):
        """What the system counts for the daemon and the programs it has waited for: made dirty, and taken back before it reached the disk."""
        try:
            x = dict(line.split(': ') for line in open(f'/proc/{self.p.pid}/io').read().split('\n') if line)
            return int(x['write_bytes']), int(x['cancelled_write_bytes'])
        except (OSError, KeyError):
            return 0, 0

    def processor(self):
        try:
            f = open(f'/proc/{self.p.pid}/stat').read().rsplit(')', 1)[1].split()
            return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')
        except OSError:
            return 0

    def rest(self, limit, more=lambda: False):
        """Waits until the daemon is ready and has done nothing for a while. Returns when the rest began, or None."""
        start = last = time.time()
        used, put = self.processor(), self.io()[0]
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(1)
            before, used, old, put = used, self.processor(), put, self.io()[0]
            probe = self.control('probe') or {}
            if used - before > .2 or put - old > MIB or more() or not (probe.get('ready') and probe.get('enriched')):
                last = time.time()
            if time.time() - last > QUIET:
                return last
        if self.p.poll() is not None:
            self.fail('the daemon ended')
        return None

    def git(self, cwd, *a):
        subprocess.run(['git', *a], cwd=cwd, env=self.env, check=True, capture_output=True)

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(600)
        except subprocess.TimeoutExpired:
            self.p.kill()


def source(folder, file, branch):
    """One module: a class whose methods call other modules, and some functions. The branch changes and adds some."""
    uses = [((folder * 7 + file * 3 + k * 11) % FOLDERS, (file * 5 + k * 17) % FILES) for k in range(5)]
    uses = [u for u in dict.fromkeys(uses) if u != (folder, file)]
    out = [f"import {{ Service{a}x{b}, make{a}x{b} }} from '../part{a}/module{b}';" for a, b in uses]
    me = f'{folder}x{file}'
    out += ['', f'export interface Options{me} {{ name: string; size: number; next?: Options{me}; }}', '', f'export class Service{me} {{', f'  private readonly items: Options{me}[] = [];']
    for k in range(9):
        a, b = uses[k % len(uses)]
        out += [f'  method{k}(input: Options{me}, count = {k}): number {{', f'    const other = new Service{a}x{b}();',
                f'    if (count > {k + (3 if branch else 1)}) {{', f'      return other.method{(k + 1) % 9}(make{a}x{b}(input.name), count - 1) + this.method{(k + 2) % 9}(input, count - 1);', '    }',
                '    this.items.push(input);', f'    return this.items.length + input.size * {k + 2};', '  }']
    out += ['}', '', f'export function make{me}(name: string): Options{me} {{', '  return { name, size: name.length };', '}']
    if not branch:
        out += ['', f'export function onlyOnMain{me}(): number {{', f"  return new Service{me}().method1(make{me}('main'));", '}']
    if branch:
        out += ['', f'export function onlyOnBranch{me}(): number {{', f"  return new Service{me}().method0(make{me}('branch'));", '}']
    return '\n'.join(out) + '\n'


def write(root, branch):
    for a in range(FOLDERS):
        (root / f'src/part{a}').mkdir(parents=True, exist_ok=True)
        for b in range(FILES):
            if not branch or b % 5 < 2:
                (root / f'src/part{a}/module{b}.ts').write_text(source(a, b, branch))


class Layers:
    """Four times a second: which layers and bases the store lists and when each state began."""

    def __init__(self, store):
        self.store, self.rows, self.stop, self.stats = store, {}, threading.Event(), []
        threading.Thread(target=self.watch, daemon=True).start()

    def watch(self):
        db, seen = None, None
        while not self.stop.wait(.25):
            try:
                db = db or sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=1, check_same_thread=False)
                for i, kind, base, state in db.execute('SELECT generation_id, generation_kind, base_generation_id, state FROM view_generations').fetchall():
                    row = self.rows.setdefault(i, {'kind': kind, 'base': base or 0, 'states': []})
                    if not row['states'] or row['states'][-1][1] != state:
                        row['states'].append((time.time(), state))
                stat = sorted(db.execute('SELECT tbl, idx, stat FROM sqlite_stat1').fetchall(), key=str)
                if stat != seen:
                    seen = stat
                    self.stats.append((time.time(), stat))
            except sqlite3.Error:
                pass
        if db:
            db.close()

    def second(self):
        """the newest commit layer over a published base"""
        rows = [r for i, r in sorted(self.rows.items()) if r['kind'] == 'commit' and r['base']]
        return rows[-1] if rows else None

    def building(self):
        return any(r['states'][-1][1] == 'building' for r in list(self.rows.values()) if r['kind'] != 'contract_analysis')

    def times(self, row):
        return row['states'][0][0], next((t for t, s in row['states'] if s != 'building'), None)


class Trace:
    """Rows of five seconds: (time, bytes handed over by (program, file), bytes of pages made dirty by file, other calls)."""

    def __init__(self, root):
        self.root, self.rows, self.names, self.ready = root, [], {}, threading.Event()
        self.p = subprocess.Popen(['sudo', 'bpftrace', '-B', 'line', str(W / 'trace.bt')], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, bufsize=1, errors='replace')
        threading.Thread(target=self.read, daemon=True).start()
        threading.Thread(target=self.look, daemon=True).start()
        self.ready.wait(90) or say('  the trace did not start')

    def look(self):
        """Names of files that are only written through memory, and of files that live for a short time."""
        while self.p.poll() is None:
            for place in (self.root, self.root / 'tmp'):
                try:
                    for e in os.scandir(place):
                        if not e.is_dir(follow_symlinks=False):
                            self.names[e.inode()] = e.name
                except OSError:
                    pass
            time.sleep(.5)

    def read(self):
        w, d, o = Counter(), Counter(), Counter()
        for line in self.p.stdout:
            if m := re.match(r'@w\[(.*?), (.*)\]: (\d+)', line):
                w[m[1], m[2]] += int(m[3])
            elif m := re.match(r'@d\[(\d+)\]: (\d+)', line):
                d[int(m[1])] += int(m[2]) * 4096
            elif m := re.match(r'@n\[(\d+)\]: (.*)', line):
                self.names[int(m[1])] = m[2]
            elif m := re.match(r'@o\[(.*)\]: (\d+)', line):
                o[m[1].split('_exit_')[-1]] += int(m[2])
            elif line.startswith('--'):
                self.rows.append((time.time(), w, d, o))
                self.ready.set()
                w, d, o = Counter(), Counter(), Counter()
            elif 'Attaching' not in line and line.strip() and len(self.rows) < 3:
                say('  trace:', line.strip()[:200])

    def end(self):
        time.sleep(6)
        subprocess.run(['sudo', 'pkill', '-INT', 'bpftrace'])
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            pass

    def sums(self, a, b):
        w, d, o = Counter(), Counter(), Counter()
        for t, x, y, z in list(self.rows):
            if a < t - 2.5 <= b:
                for (who, name), n in x.items():
                    w[('' if who.startswith('gortex') else who + ': ') + short(name)] += n
                for ino, n in y.items():
                    d[short(self.names.get(ino, '(no name)'))] += n
                o += z
        return w, d, o


def short(name):
    return re.sub(r'\d{3,}|[0-9a-f]{12,}', 'N', name)


def top(c, n=7):
    return ', '.join(f'{k} {v / MIB:.0f}' for k, v in c.most_common(n) if v >= MIB / 2) or 'nothing'


def plain(name):
    name = re.sub(r'\[go\.shape.*?\](?=[.)]|$)', '', name)
    return re.sub(r'\.func\d+(\.\d+)*(\.func\d+(\.\d+)*)*', '.func', name.replace('github.com/zzet/gortex/', '').replace('internal/', '').replace('graph/store_sqlite', 'store'))


class Stacks(threading.Thread):
    """Every four seconds: what each goroutine with work in a layer build is doing."""

    def __init__(self, d, layers):
        super().__init__(daemon=True)
        self.d, self.layers, self.rows, self.stop = d, layers, [], threading.Event()

    def run(self):
        while not self.stop.wait(4):
            if not self.layers.building():
                continue
            try:
                with urllib.request.urlopen(f'http://127.0.0.1:{self.d.port}/debug/pprof/goroutine?debug=2', timeout=60) as r:
                    text = r.read().decode(errors='replace')
            except OSError:
                continue
            found = []
            for block in text.split('\n\n'):
                lines = block.split('\n')
                m = re.match(r'goroutine \d+ .*?\[([^\],]*)', lines[0])
                if not m:
                    continue
                own = [plain(x.rsplit('(', 1)[0]) for x in lines[1:] if x.startswith('github.com/zzet/gortex/')]
                found.append((m[1], own))
            self.rows.append((time.time(), found))


BUILD = re.compile(r'SparseGenerationBuilder\)|buildReservedGeneration')


def show_stacks(rows, a, b, step):
    last = None
    k = 0
    while a + k * step < b:
        x, y = a + k * step, min(b, a + (k + 1) * step)
        main, others = Counter(), Counter()
        for t, found in rows:
            if not x <= t < y:
                continue
            for state, own in found:
                if not own:
                    continue
                if any(BUILD.search(f) for f in own):
                    cut = next(i for i, f in enumerate(own) if BUILD.search(f))
                    chain = list(dict.fromkeys(own[:cut + 2]))
                    main[(state if state in ('running', 'runnable', 'syscall', 'IO wait') else 'waits') + ': ' + ' < '.join(chain[:4] + (['..'] if len(chain) > 9 else []) + chain[4:][-5:])] += 1
                elif state in ('running', 'runnable', 'syscall', 'IO wait'):
                    others[' < '.join(list(dict.fromkeys(own))[:4])] += 1
        what = '\n'.join([f'        {n} x {c}'[:520] for c, n in main.most_common(3)] + [f'        beside it {n} x {c}'[:330] for c, n in others.most_common(3)])
        say(f'    STACKS {x - a:.0f} to {y - a:.0f} s' + (' as before' if what == last else '\n' + what))
        last = what
        k += 1


def events(root, a, b):
    rows, seen = [], set()
    for f in (root / 'daemon.txt', root / 'daemon.log'):
        if not f.exists():
            continue
        for line in open(f, errors='replace'):
            if line in seen:
                continue
            seen.add(line)
            if line.startswith('{'):
                try:
                    j = json.loads(line)
                except ValueError:
                    continue
                if isinstance(j.get('ts'), (int, float)) and a <= j['ts'] <= b:
                    rows.append((j['ts'], j.get('msg', ''), ' '.join(f'{k}={str(v)[:120]}' for k, v in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'repo', 'graph', 'checkout'))))
    return sorted(rows)


def plainlog(root):
    """Lines of the store that are not JSON: copies and so on."""
    for f in (root / 'daemon.txt', root / 'daemon.log'):
        if f.exists():
            for line in open(f, errors='replace'):
                if 'store_sqlite: generation' in line:
                    say('    ' + line.strip()[:300])


def counts(store):
    db = sqlite3.connect(f'file:{store}?mode=ro', uri=True, timeout=60)
    for table in ('nodes', 'edges'):
        columns = [r[1] for r in db.execute(f'PRAGMA table_info({table})')]
        key = next((c for c in columns if c in ('view_gen', 'view_generation', 'generation_id')), None)
        if not key:
            say(f'    {table}: no layer column among {columns}')
            continue
        by = defaultdict(Counter)
        for g, kind, n in db.execute(f'SELECT {key}, kind, count(*) FROM {table} GROUP BY 1, 2'):
            by[g][kind] += n
        for g, c in sorted(by.items()):
            say(f'    ROWS {table}, layer {g}: {sum(c.values())}: ' + ', '.join(f'{k} {n}' for k, n in c.most_common(16)))
    db.close()


def one(number, version, kind):
    root = W / 'run'
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir()
    repo = root / 'project'
    repo.mkdir()
    label = f'{NAMES[version]}, base {kind}, {FOLDERS * FILES} files'
    say(f'\n===== {label}')
    d = Daemon(root, str(W / f'gortex-{version}'), 16060 + number)
    d.git(repo, 'init', '-q', '-b', 'main')
    write(repo, False)
    (repo / 'package.json').write_text('{"name": "project", "version": "1.0.0"}\n')
    (repo / 'NOTES.txt').write_text('first\n')
    d.git(repo, 'add', '-A'); d.git(repo, 'commit', '-q', '-m', 'first')
    d.git(repo, 'checkout', '-q', '-b', 'other'); write(repo, True)
    d.git(repo, 'add', '-A'); d.git(repo, 'commit', '-q', '-m', 'other'); d.git(repo, 'checkout', '-q', 'main')
    start = time.time()
    if subprocess.run([d.binary, 'track', '--loading-wait', '60m', str(repo)], cwd=repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('the project could not be tracked')
    rested = d.rest(3000)
    say(f'RESULT {label}: first index ready after {rested - start if rested else -1:.0f} s, store {d.store.stat().st_size >> 20} MiB')
    if kind == 'read again':
        (repo / 'NOTES.txt').write_text('first\nchanged\n')
        time.sleep(3)
        d.rest(300)
    layers, trace = Layers(d.store), Trace(root)
    stacks = Stacks(d, layers)
    stacks.start()
    time.sleep(1)
    since, io0 = time.time(), d.io()
    d.git(repo, 'worktree', 'add', '-q', '-b', 'work', str(root / 'tree'), 'other')
    s = Session(d, root / 'tree')
    marks = {}
    stop = threading.Event()

    def ask():
        while not stop.is_set():
            s.search('onlyOnBranch3x1')
            s.search('onlyOnMain3x1')
            stop.wait(3 if layers.second() else .25)

    def mark():
        while not stop.wait(.5):
            r = layers.second()
            if r and 'a' not in marks:
                marks['a'] = (d.processor(), d.io())
            if r and 'b' not in marks and layers.times(r)[1]:
                marks['b'] = (d.processor(), d.io())
    for f in (ask, mark):
        threading.Thread(target=f, daemon=True).start()
    while time.time() - since < 2400 and not (layers.second() and layers.times(layers.second())[1]) and d.p.poll() is None:
        time.sleep(1)
    end = d.rest(300, layers.building) or time.time()
    stop.set()
    stacks.stop.set()
    trace.end()
    layers.stop.set()
    for i, r in sorted(layers.rows.items()):
        if r['kind'] != 'contract_analysis':
            say(f'    {r["kind"]} layer {i}' + (f' over base {r["base"]}' if r['base'] else '') + ': ' + ', '.join(f'{state} {t - since:.1f}' for t, state in r['states']))
    for t, m, more in events(root, since - 1, end + 5):
        if m.startswith(('claimed dedicated base source plan', 'initial committed base copy', 'daemon: committed base published', 'checkout coordinator: commit layer closure')):
            say(f'    {t - since:7.1f}  {m}  {more[:260]}')
    plainlog(root)
    total = d.io()
    w, dirty, o = trace.sums(since, end + 10)
    say(f'RESULT {label}: from the new worktree to rest {end - since:.0f} s; written {(total[0] - io0[0]) / 2**30:.1f} GiB, of it taken back before it reached the disk {(total[1] - io0[1]) / 2**30:.1f}')
    say(f'    by write calls, MiB: {top(w, 12)}')
    say(f'    by dirty pages, MiB: {top(dirty, 12)}; together {sum(dirty.values()) / MIB:.0f} of {(total[0] - io0[0]) / MIB:.0f}')
    say(f'    other calls, MiB: {top(o)}')
    r = layers.second()
    if not r or not layers.times(r)[1]:
        say(f'RESULT {label}: the second layer was not finished')
    else:
        a, b = layers.times(r)
        (p0, i0), (p1, i1) = marks.get('a', (0, (0, 0))), marks.get('b', (0, (0, 0)))
        say(f'RESULT {label}: SECOND BUILD {b - a:.0f} s ({a - since:.0f} to {b - since:.0f}), processor {p1 - p0:.0f} s, written {(i1[0] - i0[0]) / 2**30:.1f} GiB, taken back {(i1[1] - i0[1]) / 2**30:.1f}')
        MEASURED[version].append((b - a, (i1[0] - i0[0]) / 2**30, p1 - p0))
        w, dirty, o = trace.sums(a, b)
        say(f'    by write calls, MiB: {top(w, 12)}')
        say(f'    by dirty pages, MiB: {top(dirty, 12)}')
        step = 30 if part == '1' else 60
        k = 0
        while a + k * step < b:
            w, dirty, o = trace.sums(a + k * step, min(b, a + (k + 1) * step))
            say(f'    {k * step:4d} to {(k + 1) * step} s: calls {top(w, 5)} | pages {top(dirty, 5)}')
            k += 1
        show_stacks(stacks.rows, a, b, step)
        say('    LOG of the second build')
        seen = Counter()
        for t, m, more in events(root, a - 2, b + 3):
            seen[m] += 1
            if seen[m] <= 5:
                say(f'    {t - a:7.1f}  {m}  {more[:420]}')
        say('    more often than five times: ' + ', '.join(f'{m} {n}' for m, n in seen.most_common(12) if n > 5))
        before = [x for x in layers.stats if x[0] <= a + 1]
        during = [x for x in layers.stats if a + 1 < x[0] <= b]
        for what, x in (('when it began', before[-1] if before else None), ('last change while it ran', during[-1] if during else None)):
            if x:
                say(f'    STATISTICS {what} (written {x[0] - since:.0f} s after the new worktree, {len(during)} changes while it ran)')
                for tbl, idx, stat in x[1]:
                    say(f'      {tbl} | {idx} | {stat}')
    firsts = [r for i, r in sorted(layers.rows.items()) if r['kind'] == 'commit' and not r['base']]
    if firsts and layers.times(firsts[0])[1]:
        a, b = layers.times(firsts[0])
        w, dirty, o = trace.sums(a, b)
        say(f'RESULT {label}: FIRST BUILD {b - a:.0f} s ({a - since:.0f} to {b - since:.0f}); by write calls, MiB: {top(w, 8)}')
    s.close()
    d.stop()
    counts(d.store)


for number, (version, kind) in enumerate(RUNS):
    one(number, version, kind)
    say(f'  ({time.time() - STARTED:.0f} s since the start)')
mean = {v: [sum(r[k] for r in rows) / len(rows) for k in range(3)] for v, rows in MEASURED.items()}
for v, rows in MEASURED.items():
    say(f'RESULT second build, {NAMES[v]}: ' + '; '.join(f'{t:.0f} s, {g:.1f} GiB, processor {p:.0f} s' for t, g, p in rows))
if {*mean} == {'before', 'after', 'old'} and all(len(r) == 2 for r in MEASURED.values()):
    for k, what in enumerate(('time', 'amount written')):
        for v, most in (('before', 1), ('old', 1.1)):
            say(f"RESULT {'ok  ' if mean['after'][k] <= most * mean[v][k] else 'BAD '} {what} after the change: {mean['after'][k] / mean[v][k]:.2f} times {NAMES[v]}, limit {most:.2f}")
else:
    say('RESULT BAD not every second build was measured twice')
PY
python3 -c "compile(open('$W/layer.py').read(), 'layer.py', 'exec')" && python3 $W/layer.py 1 "$W"
