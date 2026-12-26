#!/bin/bash
# How long single saves of chosen files take, and a folder that goes away and comes back, with a base commit, the tested commit and v0.64.14, in all orders.
# A fresh store for every value with many files; a value ends when the daemon has reported the change as done, and counts only with a complete result.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m
mkdir -p "$work/download"
failed=()
new=$(git rev-parse HEAD^); echo "tested: $new"
sed -n 's/^model name[^:]*: /processor: /p' /proc/cpuinfo | head -1; free -m | sed -n 2p; df -h "$work" | tail -1
base=79cb9625cc7d3d3229c9b965b8348dada9cf6c83
old=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2; echo "base: $base"
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
cat > "$work/links.py" <<'PY'
"""Compares the links in a store after several changed files with a new index of the same files.

links.py prepare <folder>                         extracts the files of both commits of each pair
links.py run <folder> <name> <binary> <port>      indexes them and changes them in three ways, keeps all links
links.py report <folder> <name> <name>            compares two versions, each with its own new index

The three ways: "checkout" switches the branch with git, "first" writes the named files alone and then
switches, "single" writes one file at a time in a fixed order. Each goes to the second commit and back.
"""
import base64, collections, gzip, io, json, os, pathlib, pickle, re, shutil, signal, sqlite3, subprocess, sys, tarfile, time, urllib.request

P = pathlib.Path
C = collections.Counter
PATHS = ['internal/resolver', 'internal/reach', 'go.mod', 'go.sum']
LARGE = ('10f4c8f4f64fcdf6b72290d8281cb5a351c772de', 'a702d005ba99a51fcf404e3f1d6393925a0f2b5c', [])  # with internal/indexer, about 160 Go files
PAIRS = {
    'six': ('d1f3b6675702248d8fb77a1659fbd429d31a76fb', '6a9e2e8b3cb7dba5cad8921f3b7c0e46ae6aec41', ['internal/resolver/resolver.go']),
    'many': ('10f4c8f4f64fcdf6b72290d8281cb5a351c772de', 'fd0c86c4efa294eba85dc69a34d0266152eb02c7', ['internal/reach/topology_repo_test.go', 'internal/resolver/version.go']),
}
WAYS = ['checkout', 'first', 'single']
if os.environ.get('PAIR') == 'large':
    PAIRS, PATHS = {'large': LARGE}, PATHS + ['internal/indexer']
PAIRS = {k: v for k, v in PAIRS.items() if k in os.environ.get('PAIR', k).split(',')}
WAYS = [w for w in WAYS if w in os.environ.get('WAY', w).split(',')]
say = lambda *a: print(*a, flush=True)


def prepare(folder):
    for pair, (one, two, _) in PAIRS.items():
        for name, rev in (('one', one), ('two', two)):
            data = subprocess.run(['git', 'archive', rev, *PATHS], capture_output=True, check=True).stdout
            tarfile.open(fileobj=io.BytesIO(data)).extractall(folder / pair / name, filter='data')


def changed(folder, pair):
    """Changed files in a fixed order: the named ones, then by name, go.mod and go.sum last."""
    one, two, first = folder / pair / 'one', folder / pair / 'two', PAIRS[pair][2]
    files = {str(p.relative_to(t)) for t in (one, two) for p in t.rglob('*') if p.is_file()}
    read = lambda p: p.read_bytes() if p.exists() else None
    diff = {f for f in files if read(one / f) != read(two / f)}
    return first + sorted(f for f in diff if f not in first and not f.startswith('go.')) + sorted(f for f in diff if f.startswith('go.'))


def cpu(pid):
    """CPU seconds of a process and whether it has running children."""
    if os.path.isdir('/proc/self'):
        ticks, kids = 0, False
        for d in os.listdir('/proc'):
            if d.isdigit():
                try:
                    s = open(f'/proc/{d}/stat').read().rsplit(')', 1)[1].split()
                except OSError:
                    continue
                if int(d) == pid:
                    ticks = int(s[11]) + int(s[12])
                elif int(s[1]) == pid and s[0] != 'Z':
                    kids = True
        return ticks / os.sysconf('SC_CLK_TCK'), kids
    t = subprocess.run(['ps', '-o', 'time=', '-p', str(pid)], capture_output=True, text=True).stdout.strip().split(':')
    kids = subprocess.run(['pgrep', '-P', str(pid)], capture_output=True).returncode == 0
    return (sum(float(x) * 60 ** n for n, x in enumerate(reversed(t))) if t != [''] else 0), kids


class Daemon:
    def __init__(self, root, binary, port, trees):
        self.root, self.binary, self.port, self.store, self.repo = root, binary, port, root / 'store.sqlite', root / os.environ.get('FOLDER', 'repo')
        for d in ('home', 'tmp', self.repo.name):
            (root / d).mkdir(parents=True)
        home, drop = str(root / 'home'), ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        self.env.update({k: home for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0', GORTEX_DAEMON_HTTP_TOKEN='trial-only')
        self.git('init', '-q', '-b', 'start', '.')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '.git':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('checkout', '-q', '-B', branch)
            self.git('add', '-A', '-f', '.')
            self.git('commit', '-qm', branch)
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'],
                                  cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'the daemon did not answer')
        self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '30m', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, 'the repository could not be tracked')
        self.settle(15)

    def fail(self, why):
        self.log.flush()
        say(why, '\n'.join((self.root / 'stdout.txt').read_text(errors='replace').split('\n')[-25:]))
        self.p.poll() is None and self.p.kill()
        sys.exit(1)

    def wait(self, ready, failed, limit=600):
        start = time.time()
        while time.time() - start < limit and self.p.poll() is None:
            try:
                if ready():
                    return
            except OSError:
                pass
            time.sleep(1)
        self.fail(failed)

    def git(self, *a):
        own = ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'core.autocrlf=false', '-c', 'gc.auto=0', '-c', 'maintenance.auto=false']
        subprocess.run(['git', *own, *a], cwd=self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

    def settle(self, seconds, limit=1800):
        """Waits until the daemon has no child process and uses less than a fifth of one CPU for that long."""
        time.sleep(4)
        start = began = time.time()
        used, _ = cpu(self.p.pid)
        while time.time() - began < seconds:
            time.sleep(1)
            now, kids = cpu(self.p.pid)
            if now - used > .2 or kids:
                began = time.time()
            used = now
            if self.p.poll() is not None or time.time() - start > limit:
                self.fail('the daemon stopped or never went idle')

    def put(self, tree, name):
        """Writes one file of a tree in one step, or removes it."""
        source, target = tree / name, self.repo / name
        if source.exists():
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, self.root / 'tmp' / 'next')
            os.replace(self.root / 'tmp' / 'next', target)
        elif target.exists():
            target.unlink()

    def links(self):
        """{(source, target, kind, file, line): the step that made it}"""
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True)
        pool = {}
        one = lambda x: pool.setdefault(x, x)
        rows = d.execute("SELECT from_id, to_id, kind, file_path, line, coalesce(nullif(semantic_source, ''), nullif(origin, ''), '') FROM edges WHERE view_gen = 0")
        found = {(one(a), one(b), one(k), one(f), l): one(m) for a, b, k, f, l, m in rows}
        d.close()
        return found

    def stop(self):
        if self.p.poll() is None:
            subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                self.p.wait(300)
            except subprocess.TimeoutExpired:
                self.p.kill()
        self.log.close()

    def steps(self, since):
        out = []
        for line in open(self.root / 'stdout.txt', errors='replace'):
            if '"dataflow: params materialized"' in line:
                j = json.loads(line)
                if j.get('ts', 0) >= since:
                    out.append(j)
        return out

    def taken(self, since):
        """The files the daemon took one by one, and the groups it took together, in this order."""
        out = []
        for line in open(self.root / 'stdout.txt', errors='replace'):
            try:
                j = json.loads(line)
            except ValueError:
                continue
            if j.get('ts', 0) < since:
                continue
            if j.get('msg') == 'graph patch complete':
                out.append(str(j.get('file', '')).split('/repo/')[-1].rsplit('/', 1)[-1])
            elif j.get('msg') == 'git-watcher: reconciled ref change':
                out.append(f"[branch switch, {j.get('paths')} files]")
        return out


def run(folder, name, binary, port):
    out = folder / 'links' / name
    out.mkdir(parents=True)

    def keep(label, d, since=None):
        with open(out / f'{label}.pickle', 'wb') as f:
            pickle.dump((d.links(), d.taken(since) if since else []), f, protocol=4)
        say(time.strftime('%H:%M:%S'), name, label)

    for pair in PAIRS:
        tree = {n: folder / pair / n for n in ('one', 'two')}
        files, first = changed(folder, pair), PAIRS[pair][2]
        for n, other in (('one', 'two'), ('two', 'one')) if os.environ.get('NEW') != '0' else ():
            d = Daemon(folder / name / f'{pair}-new-{n}', binary, port, [(n, tree[n]), (other, tree[other])])
            keep(f'{pair}-new-{n}', d)
            d.stop()
            shutil.rmtree(d.root)
        for way in WAYS:
            d = Daemon(folder / name / f'{pair}-{way}', binary, port, [('one', tree['one']), ('two', tree['two'])])
            keep(f'{pair}-{way}-before', d)
            for n in ('two', 'one'):
                since = time.time()
                for f in first if way == 'first' else files if way == 'single' else []:
                    d.put(tree[n], f)
                    d.settle(6)
                if way != 'single':
                    d.git('checkout', '-q', '-f', n)
                d.settle(15)
                keep(f'{pair}-{way}-{n}', d, since)
                steps = d.steps(since)
                say(name, pair, way, 'to', n, 'argument steps:', len(steps), 'files each, most first:', sorted((s['files'] for s in steps), reverse=True)[:12])
                for s in sorted(steps, key=lambda s: -s['files'])[:2]:
                    say('     ', json.dumps({k: v for k, v in s.items() if v and k not in ('level', 'msg', 'caller', 'logger')})[:900])
                d.log.flush()
                for line in open(d.root / 'stdout.txt', errors='replace'):
                    if line.startswith('TRACE ') and float(line.split(' ', 2)[1]) >= since:
                        say(name, pair, way, 'to', n, '|', line.rstrip()[:3000])
            d.stop()
            shutil.rmtree(d.root)


open_name = lambda x: 'unresolved::' in x
own = lambda x: x.startswith('repo/') and '::' in x and not open_name(x)
plain = lambda x: x[6:] if x.startswith('repo::') else x
short = lambda x: x.split('::', 1)[-1] if x.startswith('repo/') else x


def arguments(links, new, files):
    """Argument links whose argument is declared in another file: how many are as in the new index."""
    t, x = C(), C()
    now, then = collections.defaultdict(set), collections.defaultdict(set)
    for into, rows in ((now, links), (then, new)):
        for a, b, k, f, l in rows:
            if k == 'arg_of' and f in files and own(a) and a.split('::', 1)[0] != f:
                into[a, f, l].add(b)
    for key, wanted in then.items():
        for b in wanted:
            if open_name(b) or 'builtin::' in b or 'stdlib::' in b:
                continue
            h = now.get(key, set())
            t['right' if b in h else 'function instead of its parameter' if b.split('#param:')[0] in h else 'unresolved' if any(map(open_name, h - wanted)) else 'missing'] += 1
            if b in h and any(map(open_name, h - wanted)):
                x['right, with an unresolved copy next to it'] += 1
    x['extra'] = sum(len(h - then.get(key, set())) for key, h in now.items())
    return t, x


def report(folder, a, b):
    load = lambda name, label: pickle.load(open(folder / 'links' / name / f'{label}.pickle', 'rb'))
    compiler = lambda rows, by: sum(by[r].startswith('go-types') for r in rows)
    dump = {}
    for pair in PAIRS:
        files = {'repo/' + f for f in changed(folder, pair)}
        new = {(v, n): load(v, f'{pair}-new-{n}')[0] for v in (a, b) for n in ('one', 'two')}
        for v in (a, b):
            for n in ('one', 'two'):
                say(f'{pair}: new index of {n} with {v}: {len(new[v, n])} links')
        for way in WAYS:
            for v in (a, b):
                before = load(v, f'{pair}-{way}-before')[0]
                say(f'{pair} {way} {v} before the change: {len(new[v, "one"].keys() - before.keys())} missing, {len(before.keys() - new[v, "one"].keys())} extra')
            for n in ('two', 'one'):
                say(f'\n===== {pair}, {way}, to {n}')
                now = {}
                for v in (a, b):
                    now[v], taken = load(v, f'{pair}-{way}-{n}')
                    fresh = new[v, n]
                    miss, extra = fresh.keys() - now[v].keys(), now[v].keys() - fresh.keys()
                    t, x = arguments(now[v], fresh, files)
                    say(f'{v}: files taken: {taken}')
                    say(f'{v}: argument links from other files: {t["right"]} of {sum(t.values())} right; {dict(sorted(t.items()))}; {dict(sorted(x.items()))}')
                    say(f'{v}: all links: {len(miss)} missing ({compiler(miss, fresh)} made by the Go type check), {len(extra)} extra; in the changed files {sum(r[3] in files for r in miss)} and {sum(r[3] in files for r in extra)}')
                    fields = sorted(r for r in miss if r[2] == 'accesses_field')
                    say(f'{v}: missing accesses_field links: {len(fields)}', *[f'\n      {r[3].rsplit("/", 1)[-1]}:{r[4]} {short(r[0])} -> {short(r[1])}' for r in fields[:25]])
                    at = collections.defaultdict(set)
                    for r in fresh:
                        if r[2] in ('calls', 'arg_of', 'returns_to'):
                            at[r[0], r[2], r[3], r[4]].add(r[1])
                    guess = [r for r in extra if own(r[1]) and any(map(open_name, at.get((r[0], r[2], r[3], r[4]), ())))]
                    say(f'{v}: links to an own symbol where a new index leaves the name open: {dict(C(r[2] for r in guess))}')
                for v, w in ((a, b), (b, a)):
                    lost = [r for r in now[v].keys() & new[v, n].keys() & new[w, n].keys() if r not in now[w]]
                    dump[f'{pair} {way} {n} right with {v}, not with {w}'] = kept = []
                    at, line = collections.defaultdict(list), collections.defaultdict(list)
                    for r in now[w].keys() - new[w, n].keys():
                        at[r[0], r[2], r[3], r[4]].append(r[1])
                        line[r[2], r[3], r[4], r[1]].append(r[0])
                    kinds, shown = C(), []
                    places = {(r[3], r[4]) for r in lost}
                    near = collections.defaultdict(list)
                    for r in now[w]:
                        if (r[3], r[4]) in places:
                            near[r[3], r[4]].append(r[:3])
                    for r in sorted(lost, key=lambda r: (r[3] not in files, r[2], r[3], r[4])):
                        there = at.get((r[0], r[2], r[3], r[4]), [])
                        others = line.get((r[2], r[3], r[4], r[1]), [])
                        kept.append([*r, new[v, n][r], now[v][r], there[:3], others[:3], [x for x in near[r[3], r[4]] if x[2] == r[2] or {x[2], r[2]} == {'reads', 'references'}][:20]])
                        what = ('same target, other id' if any(plain(x) == plain(r[1]) for x in there) else 'external target instead' if any(x.startswith(('ext::', 'stdlib::', 'dep::', 'builtin::', 'repo::')) for x in there)
                                else 'own symbol instead' if any(map(own, there)) else 'left open instead' if there else 'other source' if others else 'missing')
                        kinds['changed files' if r[3] in files else 'other files', r[2], what] += 1
                        shown.append(f'      {what}: {r[2]} {r[3].rsplit("/", 1)[-1]}:{r[4]} {short(r[0])} -> {short(r[1])}' + (f' | now {short((there or others)[0])}' if there or others else ''))
                    say(f'right with {v}, not with {w}: {len(lost)}', *[f'\n   {c} {k}' for k, c in kinds.most_common()])
                    if v == a:
                        say('\n'.join(x for x in shown if 'same target' not in x and 'external target' not in x)[:9000])
    say('\n===== rows, for a closer look (base64 of gzip of JSON)')
    data = base64.b64encode(gzip.compress(json.dumps(dump, separators=(',', ':')).encode(), 9)).decode()
    for i in range(0, len(data), 3000):
        say('ROWS ' + data[i:i + 3000])


if __name__ == '__main__':
    folder = P(sys.argv[2]).resolve()
    if sys.argv[1] == 'prepare':
        prepare(folder)
    elif sys.argv[1] == 'run':
        run(folder, sys.argv[3], str(P(sys.argv[4]).resolve()), int(sys.argv[5]))
    else:
        report(folder, sys.argv[3], sys.argv[4])
PY
cat > "$work/languages.py" <<'PY'
"""What a save does to the links of a project, in any language.

languages.py run <language> <files> <folder> <port> <version> <binary>
languages.py compare <language> <files> <folder> <older version> <newer version>

run makes a new index and keeps its links. They are the reference, because each change is taken back before the next
look. In the first round each chosen file is saved with a comment line at its top, and then as it was. In the second
round it gets a new function at its end as well.
"""
import atexit, collections, json, os, pathlib, pickle, random, re, shutil, sqlite3, subprocess, sys, time, traceback
sys.path.insert(0, str(pathlib.Path(__file__).parent))
import links as base
say, C, P = base.say, collections.Counter, pathlib.Path
NUMBER = int(os.environ.get('FILES', '20'))
ROUNDS = ('a comment line', 'a new function')
MARK = 'saved_by_the_check'
# file names, comment sign, a new declaration
LANGUAGES = {
    'typescript': (('.ts', '.tsx'), '//', f'function {MARK}_%d() {{}}\n'),
    'python': (('.py',), '#', f'\n\ndef {MARK}_%d():\n    pass\n'),
    'java': (('.java',), '//', f'class {MARK}_%d {{\n}}\n'),
    'csharp': (('.cs',), '//', f'class {MARK}_%d\n{{\n}}\n'),
    'c': (('.c', '.h'), '//', f'static int {MARK}_%d(void) {{ return 0; }}\n'),
    'cpp': (('.cc', '.cpp', '.h', '.hpp'), '//', f'static int {MARK}_%d() {{ return 0; }}\n'),
    'rust': (('.rs',), '//', f'fn {MARK}_%d() {{}}\n'),
    'php': (('.php',), '//', f'function {MARK}_%d() {{}}\n'),
    'ruby': (('.rb',), '#', f'def {MARK}_%d\nend\n'),
    'kotlin': (('.kt',), '//', f'fun {MARK}_%d() {{}}\n'),
}

# The same measurement with an earlier candidate: links missing, links too many, missing only there and not with v0.64.14.
EARLIER = {
    ('cpp', ROUNDS[0]): (330, 951, 0), ('cpp', ROUNDS[1]): (330, 951, 0), ('typescript', ROUNDS[0]): (134, 294, 1), ('typescript', ROUNDS[1]): (128, 297, 1),
    ('java', ROUNDS[0]): (10626, 7219, 17), ('java', ROUNDS[1]): (10626, 7220, 17), ('php', ROUNDS[0]): (1098, 309, 32), ('php', ROUNDS[1]): (1138, 367, 32),
    ('python', ROUNDS[0]): (43357, 51397, 1), ('python', ROUNDS[1]): (43357, 51430, 1), ('csharp', ROUNDS[0]): (5590, 809, 11), ('csharp', ROUNDS[1]): (5590, 809, 11),
    ('ruby', ROUNDS[0]): (485, 1583, 0), ('ruby', ROUNDS[1]): (996, 1583, 0), ('rust', ROUNDS[0]): (4897, 1561, 0), ('rust', ROUNDS[1]): (4868, 1563, 0),
    ('kotlin', ROUNDS[0]): (4105, 2333, 0), ('kotlin', ROUNDS[1]): (4689, 3326, 0), ('c', ROUNDS[0]): (866, 115, 0), ('c', ROUNDS[1]): (255, 127, 0),
}


def changed(language, data, number, function):
    """The file with a comment line at its top, and with a new function at its end."""
    _, sign, declaration = LANGUAGES[language]
    mark = b'\xef\xbb\xbf' if data.startswith(b'\xef\xbb\xbf') else b''
    body, newline = data[len(mark):], b'\r\n' if b'\r\n' in data[:9999] else b'\n'
    first = body[:body.find(b'\n') + 1] if body.startswith((b'#!', b'<?php')) else b''
    out = mark + first + f'{sign} Saved by the check, number {number}.'.encode() + newline + body[len(first):]
    if function and not body.rstrip().endswith(b'?>'):
        out += (b'' if out.endswith(b'\n') else newline) + (declaration % number).encode().replace(b'\n', newline)
    return out


class Daemon(base.Daemon):
    def used(self):
        """Processor seconds of the daemon and of the programs that it has started."""
        found = {}
        for d in os.listdir('/proc'):
            if d.isdigit():
                try:
                    s = open(f'/proc/{d}/stat').read().rsplit(')', 1)[1].split()
                except OSError:
                    continue
                found[int(d)] = int(s[1]), sum(map(int, s[11:15]))
        total, todo = 0, [self.p.pid]
        while todo:
            p = todo.pop()
            if p in found:
                total += found[p][1]
                todo += [c for c, (parent, _) in found.items() if parent == p]
        return total / os.sysconf('SC_CLK_TCK')

    def pending(self):
        """What the daemon says is not finished yet, or an empty text."""
        r = subprocess.run([self.binary, 'daemon', 'status', '--format', 'json'], cwd=self.repo, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120)
        try:
            s = json.loads(r.stdout)
        except ValueError:
            return 'no answer: ' + re.sub(r'\s+', ' ', r.stdout + r.stderr)[:200]
        found = [f'{k}=false' for k in ('ready', 'enrichment_complete') if not s.get(k)]
        if (s.get('enrichment') or {}).get('running'):
            found.append('the check is running')

        def walk(o, path):
            for k, v in o.items() if isinstance(o, dict) else enumerate(o) if isinstance(o, list) else ():
                if v and k in ('relations_pending', 'loading', 'rebuild_phase', 'restamp_state', 'work_outstanding'):
                    found.append(f'{path}{k}={json.dumps(v)[:120]}')
                walk(v, f'{path}{k}.')
        walk(s, '')
        return '; '.join(found)

    def settle(self, seconds, limit=1500):
        """Waits until the daemon is quiet for that long and says that nothing is pending."""
        time.sleep(3)
        start = quiet = time.time()
        used, why = self.used(), 'never quiet'
        while time.time() - start < limit:
            time.sleep(1)
            now = self.used()
            if abs(now - used) > .2:
                quiet = time.time()
            used = now
            if self.p.poll() is not None:
                self.fail('the daemon stopped')
            if time.time() - quiet >= seconds:
                why = self.pending()
                if not why or time.time() - quiet > seconds + 60:
                    break
                time.sleep(4)
                used = self.used()
        if why:
            say('   quiet, but it says:', why[:400])

    def db(self):
        """The store, read only. When the texts of the links are in tables of their own, the links get them back under the old names."""
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=30)
        self.by_file = 'file_path = ?'
        if 'from_key' in {c[1] for c in d.execute('PRAGMA main.table_info(edges)')}:
            self.by_file = 'file_key = (SELECT key FROM edge_paths WHERE text = ?)'
            d.execute('CREATE TEMP VIEW edges AS SELECT view_gen, kind, line, origin, file_key, (SELECT text FROM symbol_ids WHERE key = from_key) AS from_id,'
                      ' (SELECT text FROM symbol_ids WHERE key = to_key) AS to_id, (SELECT text FROM edge_paths WHERE key = file_key) AS file_path FROM main.edges')
        return d

    def links(self):
        """{(source, target, kind, file, line): origin}"""
        d, pool = self.db(), {}
        one = lambda x: pool.setdefault(x, x)
        found = {(one(a), one(b), one(k), one(f), l): one(o) for a, b, k, f, l, o in d.execute(
            "SELECT from_id, to_id, kind, coalesce(file_path, ''), coalesce(line, 0), coalesce(origin, '') FROM edges WHERE view_gen = 0")}
        d.close()
        return found

    def rows(self, file):
        d = self.db()
        found = set(d.execute(f"SELECT from_id, to_id, kind, line, origin FROM edges WHERE view_gen = 0 AND {self.by_file}", ('repo/' + file,)))
        d.close()
        return found

    def places(self):
        d = self.db()
        found = {i: (f, l) for i, f, l in d.execute("SELECT id, file_path, start_line FROM nodes WHERE view_gen = 0")}
        d.close()
        return found

    def choose(self, language):
        """The files that most other files link into."""
        endings, users, d = LANGUAGES[language][0], collections.defaultdict(set), self.db()
        for to, file in d.execute("SELECT DISTINCT to_id, file_path FROM edges WHERE view_gen = 0 AND file_path != ''"):
            target = to.split('::', 1)[0]
            if target != file and target.startswith('repo/') and target.endswith(endings) and not target.endswith('.d.ts') and not re.search(r'/(deps|vendor|node_modules|gtest)/', target):
                users[target].add(file)
        d.close()
        return [f.removeprefix('repo/') for f, _ in sorted(users.items(), key=lambda x: (-len(x[1]), x[0]))[:NUMBER]]

    def save(self, file, data):
        """Writes the file in one step and waits until its links stay the same. Says whether they changed."""
        before, start, seen, target = self.rows(file), time.time(), False, self.repo / file
        (self.root / 'tmp' / 'next').write_bytes(data)
        shutil.copymode(target, self.root / 'tmp' / 'next')
        os.replace(self.root / 'tmp' / 'next', target)
        now, since, used = before, time.time(), self.used()
        while time.time() - since < (4 if seen else 12) and time.time() - start < 180:
            time.sleep(.25)
            have, spent = self.rows(file), self.used()
            if have != now or abs(spent - used) > .1:
                since = time.time()
            seen, now, used = seen or have != before, have, spent
        if self.p.poll() is not None:
            self.fail('the daemon stopped')
        return seen


def run(language, files, folder, port, version, binary):
    start = time.time()
    folder.mkdir(parents=True, exist_ok=True)
    d = Daemon(folder / f'{language}-{version}', binary, port, [('one', files)])
    atexit.register(lambda: d.p.poll() is None and d.p.kill())   # it must not keep the port when something goes wrong here
    listed = folder / f'{language}.files'
    if not listed.exists():
        listed.write_text('\n'.join(d.choose(language)))
        say('files to save:', *listed.read_text().split('\n'))
    out, number = {'before': d.links(), 'places': d.places()}, 0
    say(f'{language} {version}: new index after {time.time() - start:.0f} s, {len(out["before"])} rows')
    for title in ROUNDS:
        silent = []
        for f in listed.read_text().split('\n'):
            number, data = number + 1, (files / f).read_bytes()
            for content in (changed(language, data, number, title == ROUNDS[1]), data):
                if not d.save(f, content):
                    silent.append(f)
        d.settle(25)
        out[title] = d.links()
        say(f'{language} {version}: {time.time() - start:.0f} s, saved with {title} and taken back' + (f'; no change seen: {silent}' if silent else ''))
    d.stop()
    with open(folder / f'{language}-{version}.pickle', 'wb') as f:
        pickle.dump(out, f, protocol=4)
    shutil.rmtree(d.root)


def compare(language, files, folder, older, newer):
    data = {}
    for v in (older, newer):
        with open(folder / f'{language}-{v}.pickle', 'rb') as f:
            data[v] = pickle.load(f)
    saved = {'repo/' + f for f in (folder / f'{language}.files').read_text().split('\n')}
    known = lambda r: 'unresolved::' not in r[0] and 'unresolved::' not in r[1]
    plain = lambda x: x.removeprefix('repo/')

    def text(file, line):
        try:
            return (files / plain(file)).read_text(errors='replace').split('\n')[line - 1].strip()[:150] if line else ''
        except (OSError, IndexError):
            return '?'

    def show(r, v, title):
        a, b, k, f, l = r
        file, line = data[v]['places'].get(b, ('', 0))
        other = older if v == newer else newer
        there = [when for when in ('before', title) if r in data[other][when]]
        now = [plain(x[1]) for x in data[v][title] if x[0] == a and x[2] == k and x[3] == f and x[4] == l and x not in data[v]['before']]
        say(f'   {k} {plain(f)}:{l}  {text(f, l)}\n        {plain(a)} -> {plain(b)}  [{plain(file)}:{line}  {text(file, line)}]\n'
            f'        {data[v]["before"].get(r) or data[v][title].get(r) or "no origin"}; new at this place: {now[:3]}; {other}: {there or "never there"}')

    for title in ROUNDS:
        lost, extra = {}, {}
        say(f'\n===== {language}, {title}')
        say(f'  {"":10} {"links":>9} {"missing":>8} {"saved files":>12} {"others":>7} {"too many":>9} {"saved files":>12} {"others":>7} {"only by name now":>17} {"open rows missing":>18} {"too many":>9}')
        for v in (older, newer):
            before, after = data[v]['before'], data[v][title]
            gone, new = before.keys() - after.keys(), after.keys() - before.keys()
            lost[v], extra[v] = {r for r in gone if known(r)}, {r for r in new if known(r)}
            inside = lambda rows: sum(r[3] in saved for r in rows)
            weaker = sum(o != 'text_matched' and after.get(r) == 'text_matched' for r, o in before.items() if known(r))
            say(f'  {v:10} {sum(map(known, before)):9} {len(lost[v]):8} {inside(lost[v]):12} {len(lost[v]) - inside(lost[v]):7} {len(extra[v]):9} {inside(extra[v]):12} {len(extra[v]) - inside(extra[v]):7} {weaker:17} {len(gone) - len(lost[v]):18} {len(new) - len(extra[v]):9}')
        for v in (older, newer):
            say(f'  {v} missing:', dict(C(r[2] for r in lost[v]).most_common(12)), '| too many:', dict(C(r[2] for r in extra[v]).most_common(12)))
        over, limit = len(lost[newer]) - len(lost[older]), max(10, len(lost[older]) / 10)
        line = f'{language:11} {title:15} missing {older} {len(lost[older])}, {newer} {len(lost[newer])}: ' + (f'OVER THE LIMIT by the rule ({over} more, limit {limit:.0f}), read the sample' if over > limit else 'within the limit')
        say('  RULE', line)
        a, b, c = EARLIER.get((language, title), ('?',) * 3)
        gone_here = len(lost[newer] - lost[older])
        say(f'RESULT {language}, {title}: ' + ('READ THE SAMPLE, over the limit' if over > limit else 'PASS')
            + f' | links missing after the saves: {older} {len(lost[older])}, tested {len(lost[newer])} (earlier candidate {a}), limit {len(lost[older]) + limit:.0f}'
            f' | links too many: {len(extra[older])}, {len(extra[newer])} (earlier candidate {b}) | missing only with the tested commit: {gone_here} (earlier candidate {c})')
        with open(folder / 'summary.txt', 'a') as f:
            f.write(f'{line}; too many {len(extra[older])}, {len(extra[newer])}\n')
        for what, rows, source in (('missing only with ' + newer, lost, older), ('too many only with ' + newer, extra, older)):
            only = sorted(rows[newer] - rows[source], key=lambda r: tuple(map(str, r)))
            say(f'  {what}: {len(only)}', dict(C(r[2] for r in only).most_common(8)), 'in saved files:', sum(r[3] in saved for r in only))
            for i in random.Random(20261224).sample(range(len(only)), min(10, len(only))):
                show(only[i], newer, title)


if __name__ == '__main__':
    mode, language, files, folder, *rest = sys.argv[1:]
    try:
        if mode == 'run':
            run(language, P(files).resolve(), P(folder).resolve(), int(rest[0]), rest[1], str(P(rest[2]).resolve()))
        else:
            compare(language, P(files).resolve(), P(folder).resolve(), *rest)
    except Exception:
        traceback.print_exc()
        sys.exit(1)
PY
cat > "$work/speed.py" <<'PY'
"""Many files at once, by a branch switch there and back or by saving them (a fresh store for every value), or one file per save: the versions in all orders.
A value ends when the daemon has reported the whole change as done, not at the first pause. It counts only if every changed file is in the store as it is on the disk,
and if about as many calls are linked as after a long wait."""
import atexit, collections, itertools, json, os, pathlib, re, statistics as st, subprocess, sys, threading, time
import languages
P = pathlib.Path
tree, folder = P(sys.argv[1]).resolve(), P(sys.argv[2]).resolve()
versions = dict(x.split('=') for x in sys.argv[3].split(','))      # base, tested, old
ROUNDS, MANY = (int(x) for x in sys.argv[4].split(','))
KIND, WINDOW, LONG, ENOUGH = sys.argv[5], 20, 60, .95
say = lambda *a: print(*a, flush=True)
folder.mkdir(parents=True)
names = list(versions)
WORDS = {'incremental derived passes complete': 'pass', 'graph patch complete': 'one', 'watcher: storm drain starting': 'storm', 'watcher: storm drain complete': 'storm done', 'git-watcher: reconciled ref change': 'ref'}
say({'switch': f'LIMITS, written before the first value: there and back together at most 1.25 times the base, the way there not slower than the old version. Slow and normal switches are listed apart. {MANY} files.',
     'saved': f'LIMITS, written before the first value: {MANY} files saved at once at most 1.25 times the base, in time and in memory.',
     'folder': f'LIMITS, written before the first value: a folder deleted and written back, both together at most 1.05 times the base; the old version is only reported.',
     'single': 'LIMITS, written before the first value: one file per save at most 1.05 times the base, also files with many calls of common names; the old version is only reported.'}[KIND])
say(f'A value ends after at least {WINDOW} s, when nothing is pending' + {'switch': ', the ref change is reconciled and every storm is drained', 'saved': ' and every storm is drained', 'folder': ', every storm is drained, the store has the files as they are on the disk and the log has been still for 25 s', 'single': ''}[KIND] + ('. The number of linked calls is only reported: it depends on the order in which the files are taken.' if KIND == 'folder' else f'. It counts only with at least {ENOUGH:.0%} of the linked calls of a reference with {LONG} s of waiting.'))


def events(d, start):
    with open(d.root / 'stdout.txt', errors='replace') as f:
        f.seek(start)
        text = f.read()
    out = []
    for l in text.splitlines():
        if l.startswith('{') and l.endswith('}') and any(w in l for w in WORDS):
            r = json.loads(l)
            if r['msg'] in WORDS:
                out.append((WORDS[r['msg']], r))
    return out


def memory(d):
    out = subprocess.run(['ps', '-o', 'rss=', '-p', str(d.p.pid)], capture_output=True, text=True).stdout.strip()
    return int(out or 0) / 1024


def written(name):
    """The name as the source has it: Java constructors are stored as X.<init>, anonymous classes as X$anon@24."""
    return name.split('.<init>')[0].split('$anon@')[0].split('.')[-1] if '<init>' in name or '$anon@' in name else name


def outdated(d, files):
    """The changed files that the store does not have as they are on the disk."""
    db, bad = d.db(), []
    for f in files:
        rows = db.execute("SELECT name, start_line FROM nodes WHERE view_gen = 0 AND file_path = ? AND kind IN ('function', 'method', 'type') ORDER BY start_line LIMIT 5", ('repo/' + f,)).fetchall()
        if not (d.repo / f).exists():
            rows and bad.append(f)
            continue
        text = (d.repo / f).read_text(errors='replace').split('\n')
        if not rows and db.execute('SELECT 1 FROM nodes WHERE view_gen = 0 AND file_path = ? LIMIT 1', ('repo/' + f,)).fetchone():
            continue                                                  # a file without a function or type, such as a mod.rs
        if not rows or not all(any(re.search(rf'\b{re.escape(written(n))}\b', x) for x in text[s - 1:s + 4]) for n, s in rows):
            bad.append(f)
    db.close()
    return bad


def linked(d):
    files, kinds = collections.Counter(), collections.Counter()
    for (a, b, k, f, l), o in d.links().items():
        if k == 'calls' and f.endswith(('.rs', '.ts')):
            files[f.removeprefix('repo/')] += 1
            kinds['open' if 'unresolved' in b else 'linked'] += 1
    return kinds['linked'], files


def breaks(seen, began, samples):
    """The time between the files and passes, longest first, and the processor time in it: work of another kind or waiting."""
    def at(t):
        a, b = max((x for x in samples if x[0] <= t), default=samples[0]), min((x for x in samples if x[0] > t), default=samples[-1])
        return a[1] + (b[1] - a[1]) * (t - a[0]) / (b[0] - a[0]) if b[0] > a[0] else a[1]
    end, found = began, []
    for a, b in sorted((r['ts'] - r['ms' if k == 'one' else 'duration_ms'] / 1000, r['ts']) for k, r in seen if k in ('one', 'pass')):
        if a - end > .05:
            found.append((a - end, at(a) - at(end)))
        end = max(end, b)
    found.sort(reverse=True)
    return f'between files and passes {len(found)} breaks, {sum(x for x, _ in found):.1f} s, CPU in them {sum(c for _, c in found):.1f} s, longest {[(round(x, 1), round(c, 1)) for x, c in found[:6]]}'


def step(d, change, files, window=WINDOW):
    samples = []
    log, cpu, most, stop = os.path.getsize(d.root / 'stdout.txt'), d.used(), [memory(d)], threading.Event()

    def watch():
        while not stop.wait(.1):
            most[0] = max(most[0], memory(d))
            if not samples or time.time() - samples[-1][0] > .5:
                samples.append((time.time(), d.used()))
    threading.Thread(target=watch).start()
    began = last = time.time()
    change()
    seen, why = [], ''
    while True:
        time.sleep(.2)
        now = events(d, log)
        if len(now) != len(seen):
            seen, last = now, time.time()
        count = collections.Counter(k for k, _ in seen)
        done = count['pass'] and count['storm'] == count['storm done'] and (KIND != 'switch' or count['ref'])
        if done and time.time() - last > (5 if KIND != 'folder' else 25) and time.time() - began > window and not d.pending() and (KIND != 'folder' or not outdated(d, files)):
            break
        if time.time() - began > 600:
            why = 'not done after 600 s'
            break
    cpu = d.used() - cpu
    stop.set()
    bad = outdated(d, files)
    if bad:
        why += f' {len(bad)} files are not in the store as they are on the disk: {bad[:3]}'
    passes = [r for k, r in seen if k == 'pass']
    rust = [x for r in passes for x in r['framework_per_synth'] or () if x['name'] == 'rust-scope']
    ones = [r['ms'] for k, r in seen if k == 'one']
    times = [r['ts'] for _, r in seen]
    return dict(why=why, breaks=breaks(seen, began, samples) if samples else '', seconds=passes[-1]['ts'] - began if passes else 400, done=times[-1] - began if seen else 400, cpu=cpu, memory=most[0], rust=sum(x.get('ms', 0) for x in rust), linked=sum(x['edges'] for x in rust), calls=linked(d)[0],
                one_by_one=len(ones), one_ms=sum(ones), joint=[r['files'] for r in passes if r['files'] > 3], small=sum(r['files'] <= 3 for r in passes), derived=sum(r['duration_ms'] for r in passes), storms=count['storm'], refs=count['ref'], pause=max((b - a for a, b in zip([began] + times, times)), default=0))


def shifted(d, files, number):
    """One or two more lines at the top, in turns, so that every line of the file moves with every save."""
    clean = re.compile(rb'^(// Saved by the check, [^\n]*\n)+')
    line = f'// Saved by the check, number {number}.\n'.encode()
    return {f: line * (1 + number % 2) + clean.sub(b'', (d.repo / f).read_bytes()) for f in files}


def save(d, files, number):
    for f, b in shifted(d, files, number).items():
        (d.repo / f).write_bytes(b)


def branches(d, big):
    for a in (('checkout', '-q', '-b', 'stay'), ('add', '-A', '-f', '.'), ('-c', 'user.name=t', '-c', 'user.email=t@example.com', 'commit', '-q', '--allow-empty', '-m', 'stay')):
        d.git(*a)
    side = d.root / 'side'
    subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
    for i, f in enumerate(big):
        (side / f).unlink() if i % 6 == 5 else (side / f).write_bytes(b'// Only on this branch.\n' * 3 + (side / f).read_bytes())
    for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'next')):
        subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
    d.git('fetch', '-q', str(side), 'next:next')


def shown(r, more=''):
    return (f'{r["seconds"]:.2f} s, done {r["done"]:.2f} s, CPU {r["cpu"]:.2f} s, {r["memory"]:.0f} MB, {r["one_by_one"]} files one by one {r["one_ms"]} ms, together {r["joint"]}, passes {len(r["joint"]) + r["small"]} {r["derived"]} ms, '
            f'Rust pass {r["rust"]} ms {r["linked"]} links, storms {r["storms"]}, ref changes {r["refs"]}, longest pause {r["pause"]:.1f} s, {r["breaks"]}, calls linked {r["calls"]}{more}' + (f' DOES NOT COUNT: {r["why"]}' if r['why'] else ''))


number, orders = 0, list(itertools.permutations(names))


def started(name, v):
    global number
    number += 1
    d = languages.Daemon(folder / name, versions[v], 7811 + number % 40, [('one', tree)])
    atexit.register(lambda: d.p.poll() is None and d.stop())
    d.settle(8)
    return d


def compare(group, value, what):
    say(f'{tree.name} | {group} | {what} | ' + ' | '.join(f'{v}: median {st.median(x):.2f}, {min(x):.2f} to {max(x):.2f}, {len(x)} values' for v, x in value.items() if x) + ' | ' + ', '.join(
        f'tested / {v}: {st.median(value["tested"]) / st.median(value[v]):.3f}' for v in names if v != 'tested' and value[v] and value['tested'] and st.median(value[v])))


if KIND == 'single':
    days = {v: started(v, v) for v in names}
    found, common = linked(days[names[0]])[1], collections.Counter()
    for (a, b, k, f, l), o in days[names[0]].links().items():
        if k == 'calls' and f.endswith(('.rs', '.ts')) and re.split(r'[.:/]', b)[-1] in ('new', 'len', 'get', 'insert', 'iter', 'push', 'from', 'default'):
            common[f.removeprefix('repo/')] += 1
    order = [f for f, n in sorted(found.items(), key=lambda x: (x[1], x[0])) if n >= 20]
    chosen = [order[int((i + .5) * len(order) / MANY)] for i in range(MANY)] if order else []
    frequent = [f for f, _ in common.most_common(3)]
    if os.environ.get('CHOSEN'):                                      # chosen by name instead
        chosen, frequent = os.environ['CHOSEN'].split(), []
        assert all((tree / f).is_file() for f in chosen), chosen
    for v in names:                                                   # one save that does not count
        step(days[v], lambda: save(days[v], [chosen[0]], 0), [chosen[0]])
    rows, i = [], 0
    for n in range(ROUNDS):
        for group, files in (('one file', chosen), ('common names', frequent)):
            for f in files:
                i += 1
                row = {}
                for v in orders[i % len(orders)]:
                    row[v] = step(days[v], lambda: save(days[v], [f], i), [f])
                rows.append((group, f, row))
                say(f'   {group} | {f} | ' + ' | '.join(f'{v}: {row[v]["seconds"]:.2f} s, CPU {row[v]["cpu"]:.2f} s, passes {len(row[v]["joint"]) + row[v]["small"]}, longest pause {row[v]["pause"]:.1f} s, calls linked {row[v]["calls"]}' + (f' DOES NOT COUNT: {row[v]["why"]}' if row[v]['why'] else '') for v in names))
    for group in ('one file', 'common names') if frequent else ('one file',):
        good = [row for g, f, row in rows if g == group and not any(r['why'] for r in row.values())]
        for what in ('seconds', 'cpu', 'memory'):
            compare(group, {v: [row[v][what] for row in good] for v in names}, what)
            faster = {v: sum(row[v][what] < row['tested'][what] for row in good) for v in names if v != 'tested'}
            say(f'{tree.name} | {group} | {what} | lower than tested: ' + ', '.join(f'{v} in {n} of {len(good)}' for v, n in faster.items()))
            say(f'{tree.name} | {group} | {what} | median of the pairs: ' + ', '.join(f'tested / {v}: {st.median(row["tested"][what] / row[v][what] for row in good if row[v][what]):.3f}' for v in names if v != 'tested' and good))
    sys.exit()

results, big, reference = collections.defaultdict(list), None, {}
WAYS = ('there', 'back') if KIND == 'switch' else ('away', 'back') if KIND == 'folder' else ('first save', 'second save')
gone = {}


def folder_change(d, back):
    for f in big:
        if back:
            (d.repo / f).parent.mkdir(parents=True, exist_ok=True)
            (d.repo / f).write_bytes(gone[f])
        else:
            gone[f] = (d.repo / f).read_bytes()
            (d.repo / f).unlink()


def value(name, v, window):
    global big
    d = started(name, v)
    start, files = linked(d)
    if big is None:                                                   # the same files for all of them
        big = [f for f, _ in sorted(files.items(), key=lambda x: (-x[1], x[0]))[:MANY]] if KIND != 'folder' else sorted(str(p.relative_to(tree)) for p in (tree / os.environ['GONE']).rglob('*.rs'))
        assert big
        say(f'{tree.name}: {len(big)} files' + (f', {MANY // 6} of them gone on the other branch' if KIND == 'switch' else ''))
    if KIND == 'switch':
        branches(d, big)
        d.settle(8)
    row = {}
    for i, way in enumerate(WAYS):
        row[way] = r = step(d, (lambda: d.git('checkout', '-q', ('next', 'stay')[i])) if KIND == 'switch' else (lambda: folder_change(d, i == 1)) if KIND == 'folder' else (lambda: save(d, big, i + 1)), big, window)
        if KIND != 'folder' and way in reference.get(v, {}) and r['calls'] < ENOUGH * reference[v][way]:
            r['why'] += f' only {r["calls"]} of {reference[v][way]} calls are linked'
    row['new'] = start
    d.stop()
    return row


for v in names:
    row = value(f'reference-{v}', v, LONG)
    reference[v] = {w: row[w]['calls'] for w in WAYS}
    say(f'   reference | {v} | new index {row["new"]} calls linked | ' + ' | '.join(f'{w}: {shown(row[w])}' for w in WAYS))
for n in range(ROUNDS):
    for v in orders[(n + ROUNDS * (int(os.environ.get('PART', '1')) - 1)) % len(orders)]:
        row = value(f'{n + 1}-{v}', v, WINDOW)
        row['both'] = {k: row[WAYS[0]][k] + row[WAYS[1]][k] for k in ('seconds', 'cpu', 'why')} | {'memory': max(row[w]['memory'] for w in WAYS)}
        results[v].append(row)
        say(f'   round {n + 1} | {v} | ' + ' | '.join(f'{w}: {shown(row[w])}' for w in WAYS))
good = {v: [r for r in results[v] if not r['both']['why']] for v in names}
say('values that count: ' + ', '.join(f'{v} {len(good[v])} of {len(results[v])}' for v in names))
for way in (*WAYS, 'both'):
    for what in ('seconds', 'cpu', 'memory'):
        compare(way, {v: [r[way][what] for r in good[v]] for v in names}, what)
for way in WAYS:                                                      # slow means more than one and a half times the median of its version
    for v in names:
        x = [r[way]['seconds'] for r in good[v]]
        slow = [y for y in x if y > 1.5 * st.median(x)]
        say(f'{tree.name} | {way} | {v}: {len(slow)} of {len(x)} slow {[round(y, 1) for y in slow]}, the others {st.median([y for y in x if y not in slow] or [0]):.2f} s')
say('ALL ' + json.dumps({v: [{w: [round(r[w][k], 2) for k in ('seconds', 'cpu', 'memory')] for w in (*WAYS, 'both')} for r in rows] for v, rows in good.items()}))
PY
git worktree add -q --detach "$work/src" "$new" && (cd "$work/src" && go build -trimpath -o "$work/gortex-current" ./cmd/gortex) || { echo "RESULT BAD build of $new"; exit 1; }
git cat-file -e "$base^{commit}" 2>/dev/null || git fetch -q --depth 1 origin "$base" || exit 1
git worktree add -q --detach "$work/base" "$base" && (cd "$work/base" && go build -trimpath -o "$work/gortex-base" ./cmd/gortex) || { echo "RESULT BAD build of $base"; exit 1; }
git cat-file -e "$old^{commit}" 2>/dev/null || git fetch -q --depth 1 origin "$old" || exit 1
git worktree add -q --detach "$work/old" "$old" && (cd "$work/old" && go build -trimpath -o "$work/gortex-old" ./cmd/gortex) || { echo "RESULT BAD build of $old"; exit 1; }
case "${PART:?}" in
  1|2|3|4) place="clap-rs/clap 54fac10c7b2287eed9eff478105f86dc69aaf0a4"; what="3,1 folder"; export GONE="clap_builder/src/builder" ;;
  *) exit 2 ;;
esac
read -r name commit <<< "$place"
files="$work/${name#*/}"
git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD || { echo "RESULT BAD files of $name"; exit 1; }
mv "$files/.git" "$work/history"; [ ! -d "$files/assets" ] || mv "$files/assets" "$work/assets"; find "$files" -type l -delete
python3 -u "$work/speed.py" "$files" "$work/speed" "base=$work/gortex-base,tested=$work/gortex-current,old=$work/gortex-old" $what 2>&1 && echo "RESULT part $PART is complete: $name" || { echo "RESULT BAD part $PART"; exit 1; }
