#!/bin/bash
# A save changes only where a parent class is imported from. Do the links to the parent and to its overridden method follow, as in a new index?
# Small cases in TypeScript, Python and Go. Every save is a file written to the disk, once in the main folder and once in a linked worktree.
# Each version is compared with its own new index of the final text.
# Part 1: the commit under test and v0.64.14. Part 2: main before the change.
# Rule, written down before the run: the commit under test is worse than v0.64.14 if a case is WRONG in it and right in v0.64.14.
set -uo pipefail
PART=${PART:-1}
W=$HOME/parent; mkdir -p $W/home
export NEW_COMMIT; NEW_COMMIT=$(git rev-parse HEAD^)
cat > $W/zz_dump_test.go <<'GO'
package indexer

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestZZDump writes all links of a store to a file, one per line: those a checkout is served, or without one those of the main index.
func TestZZDump(t *testing.T) {
	store, err := store_sqlite.Open(os.Getenv("ZZ_STORE"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	edges := store.AtGeneration(0).AllEdges()
	if checkout := os.Getenv("ZZ_CHECKOUT"); checkout != "" {
		m := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()}
		view, err := m.MaterializeCheckout(context.Background(), checkout)
		require.NoError(t, err)
		defer view.Close()
		edges = view.Reader.AllEdges()
	}
	out, err := os.Create(os.Getenv("ZZ_OUT"))
	require.NoError(t, err)
	w := bufio.NewWriter(out)
	for _, e := range edges {
		if e == nil {
			continue
		}
		before, _ := e.Meta["restub_prev_origin"].(string)
		was, _ := e.Meta["restub_prev_to"].(string)
		notes := ""
		if before != "" {
			notes = kindParityMeta(e.Meta)
		}
		row := []string{string(e.Kind), e.From, e.To, e.FilePath, fmt.Sprint(e.Line), string(e.Origin), before, was, notes}
		for i := range row {
			row[i] = strings.NewReplacer("\t", " ", "\n", " ").Replace(row[i])
		}
		_, err = w.WriteString(strings.Join(row, "\t") + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
	require.NoError(t, out.Close())
}
GO
cat > $W/cases.py <<'PY'
"""The small project: every case has names of its own. A step writes one file (None deletes it)."""


def ts_base(n, more=''):
    return f'export class Base{n} {{\n\trun{n}(): number {{\n\t\treturn {n};\n\t}}\n}}\n{more}'


def ts_sub(n, module, more='', body='2'):
    return f"import {{ Base{n} }} from '{module}';\n\nexport class Sub{n} extends Base{n} {{\n\trun{n}(): number {{\n\t\treturn {body};\n\t}}\n}}\n{more}"


def py_base(n):
    return f'class Base{n}:\n    def run{n}(self):\n        return 1\n'


def py_sub(n, module):
    return f'from {module} import Base{n}\n\n\nclass Sub{n}(Base{n}):\n    def run{n}(self):\n        return 2\n'


def go_base(n, package):
    return f'package {package}\n\ntype Base{n} struct{{}}\n\nfunc (Base{n}) Run{n}() int {{ return 1 }}\n'


def go_sub(n, imported, name):
    return f'package go{n}\n\nimport {imported}\n\ntype Sub{n} struct {{\n\t{name}.Base{n}\n}}\n\nfunc (Sub{n}) Run{n}() int {{ return 2 }}\n'


def helper(n, second=''):
    return f'\nexport function helper{n}(value: number{second}): number {{\n\treturn value;\n}}\n'


FILES = {
    'go.mod': 'module example.com/app\n\ngo 1.22\n', 'package.json': '{ "name": "app", "version": "1.0.0" }\n', 'tsconfig.json': '{ "compilerOptions": { "strict": true, "module": "commonjs" }, "include": ["."] }\n',
    'note.ts': "export const note = 'one';\n",
    'ts1/b1.ts': ts_base(1), 'ts1/b2.ts': ts_base(1), 'ts1/sub.ts': ts_sub(1, './b1'),
    'ts2/b1.ts': ts_base(2), 'ts2/b2.ts': ts_base(2), 'ts2/sub.ts': ts_sub(2, './b2'),
    'ts3/a/base.ts': ts_base(3), 'ts3/b/base.ts': ts_base(3), 'ts3/sub.ts': ts_sub(3, './a/base'),
    'ts4/b1.ts': ts_base(4), 'ts4/b2.ts': ts_base(4), 'ts4/sub.ts': ts_sub(4, './b1', helper(4)), 'ts4/use.ts': "import { helper4 } from './sub';\n\nexport function use4(): number {\n\treturn helper4(1);\n}\n",
    'ts5/old.ts': ts_base(5, helper(5)), 'ts5/new.ts': "export const other5 = 'x';\n", 'ts5/sub.ts': ts_sub(5, './old'),
    'ts6/old.ts': ts_base(6), 'ts6/sub.ts': ts_sub(6, './old'),
    'ts7/b1.ts': ts_base(7), 'ts7/b2.ts': ts_base(7), 'ts7/sub.ts': ts_sub(7, './b1'),
    'py8/__init__.py': '', 'py8/b1.py': py_base(8), 'py8/b2.py': py_base(8), 'py8/sub.py': py_sub(8, 'py8.b1'),
    'py9/__init__.py': '', 'py9/b1.py': py_base(9), 'py9/b2.py': py_base(9), 'py9/sub.py': py_sub(9, 'py9.b2'),
    'go10/b1/base.go': go_base(10, 'b1'), 'go10/b2/base.go': go_base(10, 'b2'), 'go10/sub.go': go_sub(10, '"example.com/app/go10/b1"', 'b1'),
    'go11/b1/base.go': go_base(11, 'b1'), 'go11/b2/base.go': go_base(11, 'b2'), 'go11/sub.go': go_sub(11, '"example.com/app/go11/b2"', 'b2'),
    'go12/b1/base.go': go_base(12, 'b1'), 'go12/b2/base.go': go_base(12, 'b2'), 'go12/sub.go': go_sub(12, 'base "example.com/app/go12/b1"', 'base'),
    'ts13/b1.ts': ts_base(13), 'ts13/b2.ts': ts_base(13), 'ts13/sub.ts': ts_sub(13, './b1', helper(13)), 'ts13/use.ts': "import { helper13 } from './sub';\n\nexport function use13(): number {\n\treturn helper13(1);\n}\n",
}
CASES = {
    'ts1': 'TypeScript: the import changes from b1 to b2',
    'ts2': 'TypeScript: the import changes from b2 to b1',
    'ts3': 'TypeScript: the import changes from a/base to b/base',
    'ts4': 'TypeScript: b1 to b2, and a function with a caller gets a parameter in the same save',
    'ts5': 'TypeScript: the class moves to another file in three saves',
    'ts6': 'TypeScript: the file of the class is renamed, the import first',
    'ts7': 'TypeScript: b1 to b2, then another save of the body',
    'py8': 'Python: the import changes from b1 to b2',
    'py9': 'Python: the import changes from b2 to b1',
    'go10': 'Go: the embedded type changes from b1 to b2',
    'go11': 'Go: the embedded type changes from b2 to b1',
    'go12': 'Go: only the import path behind the same name changes',
    'ts13': 'TypeScript, to compare: only a function with a caller gets a parameter',
}
STEPS = [
    ('ts1/sub.ts', ts_sub(1, './b2')),
    ('ts2/sub.ts', ts_sub(2, './b1')),
    ('ts3/sub.ts', ts_sub(3, './b/base')),
    ('ts4/sub.ts', ts_sub(4, './b2', helper(4, ', more = 0'))),
    ('ts5/new.ts', ts_base(5, "export const other5 = 'x';\n")),
    ('ts5/old.ts', helper(5).lstrip('\n')),
    ('ts5/sub.ts', ts_sub(5, './new')),
    ('ts6/sub.ts', ts_sub(6, './new')),
    ('ts6/new.ts', ts_base(6)),
    ('ts6/old.ts', None),
    ('ts7/sub.ts', ts_sub(7, './b2')),
    ('ts7/sub.ts', ts_sub(7, './b2', body='3')),
    ('py8/sub.py', py_sub(8, 'py8.b2')),
    ('py9/sub.py', py_sub(9, 'py9.b1')),
    ('go10/sub.go', go_sub(10, '"example.com/app/go10/b2"', 'b2')),
    ('go11/sub.go', go_sub(11, '"example.com/app/go11/b1"', 'b1')),
    ('go12/sub.go', go_sub(12, 'base "example.com/app/go12/b2"', 'base')),
    ('ts13/sub.ts', ts_sub(13, './b1', helper(13, ', more = 0'))),
]


def final():
    files = dict(FILES)
    for path, text in STEPS:
        if text is None:
            del files[path]
        else:
            files[path] = text
    return files
PY
cat > $W/run.py <<'PY'
import json, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time
from cases import CASES, FILES, STEPS, final
W = pathlib.Path(sys.argv[1])
PROJECT = 'app'
OWN = PROJECT + '/'
SHOWN = ('extends', 'implements', 'composes', 'overrides')


def say(*a, **kw):
    print(*a, flush=True, **kw)


class Daemon:
    def __init__(self, version, name):
        self.version, self.name, self.binary = version, name, str(W / f'gortex-{version}')
        self.root = root = W / f'{version}-{name}'
        self.repo, self.tree, self.store = root / PROJECT, root / 'tree', root / 'store.sqlite'
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_ENRICH_MIN_NODES='1',
                        GORTEX_POTION_DOWNLOAD='0', GOPROXY='off', GOTOOLCHAIN='local', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.out, self.seen, self.session = open(root / 'daemon.txt', 'a'), {}, None

    def fail(self, why):
        say(f'RESULT BAD {self.version} {self.name}: {why}', '\n'.join((self.root / 'daemon.txt').read_text(errors='replace').split('\n')[-40:]))
        os._exit(1)

    def git(self, cwd, *a):
        r = subprocess.run(['git', *a], cwd=cwd, env=self.env, capture_output=True, text=True)
        if r.returncode:
            self.fail('git ' + ' '.join(a)[:80] + ': ' + r.stderr[-300:])

    def write(self, root, path, text):
        f = root / path
        if text is None:
            f.unlink()
            return
        f.parent.mkdir(parents=True, exist_ok=True)
        f.write_text(text)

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
            f = open(f'/proc/{self.p.pid}/stat').read().rsplit(')', 1)[-1].split()
        except OSError:
            return 0
        return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')

    def building(self):
        try:
            db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=30)
            n = db.execute("SELECT count(*) FROM view_generations WHERE state = 'building' AND generation_kind <> 'contract_analysis'").fetchone()[0]
            db.close()
            return n
        except sqlite3.Error:
            return 1

    def rest(self, quiet=6, limit=300):
        start, marks = time.time(), []
        while time.time() - start < limit and self.p.poll() is None:
            probe = self.control('probe') or {}
            calm = probe.get('ready') and probe.get('enriched') and not self.building()
            marks = marks + [(time.time(), self.processor())] if calm else []
            while marks and marks[-1][0] - marks[0][0] >= quiet:
                if marks[-1][1] - marks[0][1] < .5:
                    return
                marks.pop(0)
            time.sleep(.5)
        self.fail('it does not come to rest')

    def begin(self, files):
        for path, text in files.items():
            self.write(self.repo, path, text)
        self.git(self.repo, 'init', '-q', '-b', 'main')
        self.git(self.repo, 'add', '-A')
        self.git(self.repo, 'commit', '-q', '-m', 'one')
        start = time.time()
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        while self.control('status') is None:
            if time.time() - start > 120 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)
        if subprocess.run([self.binary, 'track', '--loading-wait', '10m', str(self.repo)], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=self.out).returncode:
            self.fail('the project could not be tracked')
        self.rest()

    def end(self):
        if self.session:
            self.session.kill()
            self.session.wait(60)
        self.p.terminate()
        self.p.wait(120)

    def talk(self, cwd):
        """One agent in the folder, which asks something now and then, so that the worktree counts as used."""
        env = self.env | {'GORTEX_TOOLS': 'core'}
        self.session = p = subprocess.Popen([self.binary, 'mcp'], cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=open(self.root / 'mcp.err', 'a'), text=True, bufsize=1)
        self.replies, self.asked = queue.Queue(), 0

        def read():
            for line in p.stdout:
                self.replies.put(line)
        threading.Thread(target=read, daemon=True).start()
        self.send('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'check', 'version': '1'}})
        p.stdin.write(json.dumps({'jsonrpc': '2.0', 'method': 'notifications/initialized'}) + '\n')
        self.ask('note')

    def send(self, method, params):
        self.asked += 1
        self.session.stdin.write(json.dumps({'jsonrpc': '2.0', 'id': self.asked, 'method': method, 'params': params}) + '\n')
        self.session.stdin.flush()
        end = time.time() + 120
        while time.time() < end:
            try:
                m = json.loads(self.replies.get(timeout=1))
            except (queue.Empty, ValueError):
                continue
            if m.get('id') == self.asked and 'method' not in m:
                return m
        self.fail(f'no answer to {method}')

    def ask(self, name):
        return json.dumps(self.send('tools/call', {'name': 'search_symbols', 'arguments': {'query': name, 'limit': 5}}))

    def lines(self):
        """What the daemon said about derived rows since the last look."""
        new = []
        for name in ('daemon.txt', 'daemon.log'):
            text = (self.root / name).read_text(errors='replace') if (self.root / name).exists() else ''
            new += text[self.seen.get(name, 0):].split('\n')
            self.seen[name] = len(text)
        found = []
        for line in dict.fromkeys(new):
            at = line.find('{')
            if 'incremental derived passes complete' not in line or at < 0:
                continue
            try:
                j = json.loads(line[at:])
            except ValueError:
                continue
            found.append(f"{j.get('files')} files, flags {j.get('flags')}, inferred {j.get('implements')}+{j.get('overrides')}, put back {j.get('hierarchy_republished', 0)}")
        return found

    def links(self, out, checkout=''):
        r = subprocess.run([str(W / f'links-{self.version}.test'), '-test.run', '^TestZZDump$', '-test.timeout', '5m'], cwd=self.root, capture_output=True, text=True,
                           env=os.environ | {'ZZ_STORE': str(self.store), 'ZZ_CHECKOUT': checkout, 'ZZ_OUT': str(self.root / out)})
        if r.returncode or not (self.root / out).exists():
            self.fail('its links could not be read: ' + r.stdout[-2000:] + r.stderr[-2000:])
        rows = set()
        for line in (self.root / out).read_text().split('\n'):
            c = line.split('\t')
            if len(c) > 5 and c[3].startswith(OWN):
                rows.add((c[0], c[1].removeprefix(OWN), c[2].removeprefix(OWN), c[3].removeprefix(OWN), c[5]))
        return rows

    def checkout(self):
        db = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=60)
        row = db.execute('SELECT checkout_id FROM checkout_routes WHERE dirty_generation_id > 0 ORDER BY dirty_generation_id DESC LIMIT 1').fetchone()
        db.close()
        return row[0] if row else self.fail('the worktree has no layer of a save')


def text_of(rows):
    return '; '.join(sorted(f'{k} {f.split("::")[-1]} -> {t}' for k, f, t, *_ in rows)) or 'nothing'


def judge(version, where, rows, clean):
    for case, title in CASES.items():
        def of(all_rows, kinds):
            return {r[:4] for r in all_rows if r[0] in kinds and r[3].startswith(case + '/')}
        if where == 'the main folder':
            say(f'  new index by {version}, {case}: {text_of(of(clean, SHOWN))}')
        landed = of(rows, ('imports',)) == of(clean, ('imports',))
        many, few = of(rows, SHOWN) - of(clean, SHOWN), of(clean, SHOWN) - of(rows, SHOWN)
        verdict = 'right' if not many and not few else 'WRONG'
        say(f'RESULT {version} | {where} | {case} {title} | {verdict}' + (f' | too many: {text_of(many)}' if many else '') + (f' | missing: {text_of(few)}' if few else '')
            + ('' if landed else f' | the imports differ too: {text_of(of(rows, ("imports",)) ^ of(clean, ("imports",)))}'))


for version in sys.argv[2:]:
    start = time.time()
    fresh = Daemon(version, 'fresh')
    fresh.begin(final())
    fresh.rest(10)
    fresh.end()
    clean = fresh.links('links')
    if not any(r[0] == 'overrides' for r in clean):
        fresh.fail('the new index has no overrides rows at all')
    for where in ('the main folder', 'a linked worktree'):
        d = Daemon(version, 'folder' if where == 'the main folder' else 'worktree')
        d.begin(FILES)
        root = d.repo
        if where == 'a linked worktree':
            d.git(d.repo, 'worktree', 'add', '-q', '-b', 'work', str(d.tree), 'main')
            d.write(d.tree, 'note.ts', "export const note = 'two';\n")
            d.git(d.tree, 'commit', '-q', '-a', '-m', 'two')
            root = d.tree
        d.talk(root)
        d.rest(10)
        d.lines()
        for path, text in STEPS:
            d.write(root, path, text)
            time.sleep(2)
            d.ask('note')
            d.rest()
            say(f'  {version} | {where} | {path}: ' + (' / '.join(d.lines()) or 'no derived step in the log'))
        d.ask('note')
        d.rest(12)
        checkout = d.checkout() if where == 'a linked worktree' else ''
        d.end()
        judge(version, where, d.links('links', checkout), clean)
    say(f'{version} took {time.time() - start:.0f} s')
os._exit(0)
PY
VERSIONS="new v0.64.14"; [ "$PART" = 2 ] && VERSIONS="main-before"
for v in $VERSIONS; do
  case $v in new) c=$NEW_COMMIT;; main-before) c=96f40d0dfdebcbf55f1d92342a4e06420215e1b2;; *) c=$v;; esac
  git worktree add -q --detach $W/src-$v "$c" && (cd $W/src-$v && git log -1 --format="$v: %h %s" && go build -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD build of $v"; exit 1; }
  cp $W/zz_dump_test.go $W/src-$v/internal/indexer/ && (cd $W/src-$v && go test -c -o $W/links-$v.test ./internal/indexer) || { echo "RESULT BAD build of the comparison for $v"; exit 1; }
done
echo "built after $SECONDS s"
timeout 3000 python3 $W/run.py $W $VERSIONS
