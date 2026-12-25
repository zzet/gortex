#!/bin/bash
# PHP: one class file is moved, deleted, or a branch switch moves it and brings it back. Do the tools still list the callers of unchanged classes, and what
# brings them back? v0.64.14 and the tested commit, a small project and composer.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m
mkdir -p "$work/download"
new=$(git rev-parse HEAD^); echo "tested: $new"
sed -n 's/^model name[^:]*: /processor: /p' /proc/cpuinfo | head -1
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
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0')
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
        self.wait(lambda: urllib.request.urlopen(f'http://127.0.0.1:{port}/v1/health', timeout=5).status == 200, 'the daemon did not answer')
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
cat > "$work/passes.py" <<'PY'
"""What the log says about the passes that derive links after a save."""
import json
NAMES = ['declarations', 'imports', 'runtime', 'artifacts', 'tests', 'contracts']


def passes(d, since):
    """What the log says about the derived passes since then."""
    out, seen = [], set()
    for name in ('stdout.txt', 'daemon.log'):
        if (d.root / name).exists():
            for line in open(d.root / name, errors='replace'):
                if '"incremental derived passes complete"' in line and line not in seen:
                    seen.add(line)
                    j = json.loads(line)
                    if j.get('ts', since) >= since:
                        flags = [n for i, n in enumerate(NAMES) if j.get('flags', 0) >> i & 1]
                        synth = {x.get('name', x.get('Name')): x.get('edges', x.get('Edges')) for x in j.get('framework_per_synth') or []}
                        out.append(f"files {j.get('files')}, asks for {'+'.join(flags) or 'nothing'}; implements {j.get('implements')}, overrides {j.get('overrides')}, republished {j.get('hierarchy_republished')}, tests {j.get('test_edges')}, "
                                   f"capabilities {j.get('capability_edges')}, frameworks {({k: v for k, v in synth.items() if v})}, macro pass {'macro-expansion' in synth}, contracts {j.get('contract_edges')}, excerpt {j.get('framework_scope_rows')} rows {j.get('framework_scope_bytes')} bytes")
    return out
PY
cat > "$work/deleted.py" <<'PY'
"""One file goes away and an unsaved file that imports it is read again. Which of its links are missing then, compared with a new index of the same files?"""
import collections, concurrent.futures, json, os, pathlib, shutil, subprocess, sys, time, urllib.request
import languages
from links import say
from passes import passes
P, C = pathlib.Path, collections.Counter

T = {}
T['cpp'] = dict(gone='src/gone.h', keep=['src/keep.cc', 'test/keep_test.cc'], other='src/other.h', macro='src/log.h', note='// again\n', files={
 'src/gone.h': 'int gone_size(int x) { return x; }\n',
 'src/other.h': 'int other_size(int x) { return x + 1; }\n',
 'src/log.h': '#include "base.h"\nint read_all(int f, int n) { return f + n; }\nint note_line(int f) { return f; }\n#define EXPECT_READ(f, n) check_same(n, read_all(f, n))\n#define NOTE(f) note_line(f)\n',
 'src/base.h': 'class Base {\n public:\n  virtual int run() { return 0; }\n  int width = 0;\n};\n',
 'src/keep.cc': '#include "log.h"\n#include "gone.h"\n#include <cstdlib>\n\nclass Keep : public Base {\n public:\n  int run() override {\n    width = gone_size(2);\n    return width;\n  }\n};\n\nint twice(int x) { return x * 2; }\nint use(int (*cb)(int)) { return cb(1); }\n\nint start(int f) {\n  int x = gone_size(f);\n  EXPECT_READ(f, x);\n  NOTE(f);\n  const char* h = std::getenv("KEEP_HOME");\n  system("ls -l");\n  Keep k;\n  k.width = 3;\n  return use(twice) + k.run() + (h ? 1 : 0);\n}\n',
 'test/keep_test.cc': '#include "../src/log.h"\n#include "../src/gone.h"\n\nTEST(Keep, Reads) {\n  int x = gone_size(1);\n  EXPECT_READ(1, x);\n  NOTE(x);\n}\n'})
BIG = ''.join(f'int step{i}(int f) {{\n  int x = other_size(f);\n  EXPECT_READ(f, x);\n  NOTE(x);\n  return x + step{i - 1 if i else 0}(x);\n}}\n\n' for i in range(1500))
T['cpp-large'] = {**T['cpp'], 'files': {**T['cpp']['files'], 'src/keep.cc': T['cpp']['files']['src/keep.cc'].replace('#include "gone.h"\n', '#include "gone.h"\n#include "other.h"\n') + '\n' + BIG}}
T['c'] = dict(gone='src/gone.h', keep=['src/keep.c'], other='src/other.h', macro='src/log.h', note='// again\n', files={
 'src/gone.h': 'static int gone_size(int x) { return x; }\n',
 'src/other.h': 'static int other_size(int x) { return x + 1; }\n',
 'src/log.h': 'static int read_all(int f, int n) { return f + n; }\n#define EXPECT_READ(f, n) check_same(n, read_all(f, n))\n',
 'src/keep.c': '#include "log.h"\n#include "gone.h"\n#include <stdlib.h>\n\nstruct ops { int (*go)(int); };\nstatic int twice(int x) { return x * 2; }\nstatic struct ops table = { .go = twice };\n\nint start(int f) {\n  int x = gone_size(f);\n  EXPECT_READ(f, x);\n  const char* h = getenv("KEEP_HOME");\n  system("ls -l");\n  return table.go(x) + (h ? 1 : 0);\n}\n'})
T['python'] = dict(gone='app/gone.py', keep=['app/keep.py', 'tests/test_keep.py'], other='app/other.py', note='# again\n', files={
 'app/__init__.py': '', 'tests/__init__.py': '',
 'app/gone.py': 'def gone_size(x):\n    return x\n',
 'app/other.py': 'def other_size(x):\n    return x + 1\n',
 'app/base.py': 'class Base:\n    def run(self):\n        return 0\n\n    def area(self):\n        return self.width\n\n    def __init__(self):\n        self.width = 0\n',
 'app/keep.py': 'import os\nimport subprocess\n\nfrom flask import Flask\n\nfrom app.base import Base\nfrom app.gone import gone_size\n\napp = Flask(__name__)\n\n\n@app.route("/keep/one", methods=["GET"])\ndef one():\n    return str(gone_size(1))\n\n\nclass Keep(Base):\n    def run(self):\n        self.width = gone_size(2)\n        return os.environ["KEEP_HOME"]\n\n    def start(self):\n        subprocess.run(["ls", "-l"])\n        base = Base()\n        base.width = 3\n        return base.area()\n\n\ndef twice(x):\n    return x * 2\n\n\ndef use(cb):\n    return cb(1)\n\n\ndef register():\n    return use(twice)\n',
 'app/client.py': 'import requests\n\n\ndef ask():\n    return requests.get("http://localhost/keep/one")\n',
 'tests/test_keep.py': 'from app.gone import gone_size\nfrom app.keep import Keep, register\n\n\ndef test_run():\n    assert Keep().run() == gone_size(1)\n    assert register() == 2\n'})
TS = {
 'src/gone.ts': 'export function goneSize(x: number): number {\n  return x\n}\n',
 'src/other.ts': 'export function otherSize(x: number): number {\n  return x + 1\n}\n',
 'src/base.ts': 'export interface Shape {\n  area(): number\n}\n\nexport class Base {\n  width = 0\n  run(): number {\n    return 0\n  }\n}\n',
 'src/keep.ts': "import express from 'express'\nimport { EventEmitter } from 'events'\nimport { execSync } from 'child_process'\nimport { Base, Shape } from './base'\nimport { goneSize } from './gone'\n\nconst app = express()\nconst bus = new EventEmitter()\n\nfunction one(req: any, res: any) {\n  res.send(goneSize(1))\n}\n\napp.get('/keep/one', one)\n\nexport class Keep extends Base implements Shape {\n  run(): number {\n    this.width = goneSize(2)\n    return Number(process.env.KEEP_HOME)\n  }\n  area(): number {\n    const base = new Base()\n    base.width = 3\n    return base.run()\n  }\n}\n\nfunction onSaved(x: number) {\n  return x * 2\n}\n\nexport function start() {\n  execSync('ls -l')\n  bus.on('saved', onSaved)\n  bus.emit('saved', 1)\n  return [1, 2].map(onSaved)\n}\n",
 'src/client.ts': "export async function ask() {\n  return fetch('/keep/one')\n}\n",
 'src/keep.test.ts': "import { goneSize } from './gone'\nimport { Keep, start } from './keep'\n\ntest('runs', () => {\n  expect(new Keep().run()).toBe(goneSize(1))\n  start()\n})\n"}
T['typescript'] = dict(gone='src/gone.ts', keep=['src/keep.ts', 'src/keep.test.ts'], other='src/other.ts', note='// again\n', files=TS)
T['javascript'] = dict(gone='src/gone.js', keep=['src/keep.js', 'src/keep.test.js'], other='src/other.js', note='// again\n', files={
 'src/gone.js': 'export function goneSize(x) {\n  return x\n}\n',
 'src/other.js': 'export function otherSize(x) {\n  return x + 1\n}\n',
 'src/base.js': 'export class Base {\n  width = 0\n  run() {\n    return 0\n  }\n}\n',
 'src/keep.js': "import express from 'express'\nimport { EventEmitter } from 'events'\nimport { execSync } from 'child_process'\nimport { Base } from './base'\nimport { goneSize } from './gone'\n\nconst app = express()\nconst bus = new EventEmitter()\n\nfunction one(req, res) {\n  res.send(goneSize(1))\n}\n\napp.get('/keep/one', one)\n\nexport class Keep extends Base {\n  run() {\n    this.width = goneSize(2)\n    return Number(process.env.KEEP_HOME)\n  }\n  area() {\n    const base = new Base()\n    base.width = 3\n    return base.run()\n  }\n}\n\nfunction onSaved(x) {\n  return x * 2\n}\n\nexport function start() {\n  execSync('ls -l')\n  bus.on('saved', onSaved)\n  bus.emit('saved', 1)\n  return [1, 2].map(onSaved)\n}\n",
 'src/client.js': "export async function ask() {\n  return fetch('/keep/one')\n}\n",
 'src/keep.test.js': "import { goneSize } from './gone'\nimport { Keep, start } from './keep'\n\ntest('runs', () => {\n  expect(new Keep().run()).toBe(goneSize(1))\n  start()\n})\n"})
J = 'src/main/java/x/'
T['java'] = dict(gone=J + 'Gone.java', keep=[J + 'Keep.java', 'src/test/java/x/KeepTest.java'], other=J + 'Other.java', note='// again\n', files={
 J + 'Gone.java': 'package x;\n\npublic class Gone {\n    public static int goneSize(int x) {\n        return x;\n    }\n}\n',
 J + 'Other.java': 'package x;\n\npublic class Other {\n    public static int otherSize(int x) {\n        return x + 1;\n    }\n}\n',
 J + 'Base.java': 'package x;\n\npublic class Base {\n    public int width;\n\n    public int run() {\n        return 0;\n    }\n}\n',
 J + 'Shape.java': 'package x;\n\npublic interface Shape {\n    int area();\n}\n',
 J + 'Keep.java': 'package x;\n\nimport org.springframework.web.bind.annotation.GetMapping;\nimport org.springframework.web.bind.annotation.RestController;\n\n@RestController\npublic class Keep extends Base implements Shape {\n    @GetMapping("/keep/one")\n    public String one() {\n        return "" + Gone.goneSize(1);\n    }\n\n    @Override\n    public int run() {\n        this.width = Gone.goneSize(2);\n        return System.getenv("KEEP_HOME").length();\n    }\n\n    @Override\n    public int area() {\n        Base base = new Base();\n        base.width = 3;\n        try {\n            Runtime.getRuntime().exec("ls -l");\n        } catch (java.io.IOException e) {\n            return 0;\n        }\n        return base.run();\n    }\n}\n',
 'src/test/java/x/KeepTest.java': 'package x;\n\nimport org.junit.Test;\n\npublic class KeepTest {\n    @Test\n    public void runs() {\n        Keep keep = new Keep();\n        assert keep.run() == Gone.goneSize(1);\n    }\n}\n'})
T['csharp'] = dict(gone='Src/Gone.cs', keep=['Src/Keep.cs', 'Tests/KeepTests.cs'], other='Src/Other.cs', note='// again\n', files={
 'Src/Gone.cs': 'namespace X\n{\n    public static class Gone\n    {\n        public static int GoneSize(int x) { return x; }\n    }\n}\n',
 'Src/Other.cs': 'namespace X\n{\n    public static class Other\n    {\n        public static int OtherSize(int x) { return x + 1; }\n    }\n}\n',
 'Src/Base.cs': 'namespace X\n{\n    public class Base\n    {\n        public int Width;\n        public virtual int Run() { return 0; }\n    }\n\n    public interface IShape\n    {\n        int Area();\n    }\n}\n',
 'Src/Keep.cs': 'using System;\nusing System.Diagnostics;\nusing Microsoft.AspNetCore.Mvc;\n\nnamespace X\n{\n    [ApiController]\n    [Route("keep")]\n    public class KeepController : Base, IShape\n    {\n        [HttpGet("one")]\n        public string One() { return Gone.GoneSize(1).ToString(); }\n\n        public override int Run()\n        {\n            Width = Gone.GoneSize(2);\n            return Environment.GetEnvironmentVariable("KEEP_HOME").Length;\n        }\n\n        public int Area()\n        {\n            var b = new Base();\n            b.Width = 3;\n            Process.Start("ls", "-l");\n            return b.Run();\n        }\n    }\n}\n',
 'Tests/KeepTests.cs': 'using NUnit.Framework;\n\nnamespace X.Tests\n{\n    [TestFixture]\n    public class KeepTests\n    {\n        [Test]\n        public void Runs()\n        {\n            var keep = new KeepController();\n            Assert.AreEqual(Gone.GoneSize(1), keep.Run());\n        }\n    }\n}\n'})
T['go'] = dict(gone='gone/gone.go', keep=['keep/keep.go', 'keep/keep_test.go'], other='other/other.go', note='// again\n', files={
 'go.mod': 'module example.test/x\n\ngo 1.22\n',
 'gone/gone.go': 'package gone\n\nfunc Size(x int) int { return x }\n',
 'other/other.go': 'package other\n\nfunc Size(x int) int { return x + 1 }\n',
 'base/base.go': 'package base\n\ntype Shape interface{ Area() int }\n\ntype Base struct{ Width int }\n\nfunc (b *Base) Run() int { return b.Width }\n',
 'keep/keep.go': 'package keep\n\nimport (\n\t"net/http"\n\t"os"\n\t"os/exec"\n\n\t"example.test/x/base"\n\t"example.test/x/gone"\n)\n\ntype Keep struct{ base.Base }\n\nfunc (k *Keep) Area() int {\n\tk.Width = gone.Size(2)\n\treturn len(os.Getenv("KEEP_HOME"))\n}\n\nfunc one(w http.ResponseWriter, r *http.Request) { _ = gone.Size(1) }\n\nfunc twice(x int) int { return x * 2 }\n\nfunc use(cb func(int) int) int { return cb(1) }\n\nfunc Start() base.Shape {\n\thttp.HandleFunc("/keep/one", one)\n\t_ = exec.Command("ls", "-l").Run()\n\tb := &base.Base{}\n\tb.Width = use(twice)\n\tb.Run()\n\treturn &Keep{}\n}\n',
 'keep/keep_test.go': 'package keep\n\nimport (\n\t"testing"\n\n\t"example.test/x/gone"\n)\n\nfunc TestArea(t *testing.T) {\n\tif Start().Area() != gone.Size(0) {\n\t\tt.Fatal()\n\t}\n}\n'})
K = 'src/main/kotlin/x/'
T['kotlin'] = dict(gone=K + 'Gone.kt', keep=[K + 'Keep.kt', 'src/test/kotlin/x/KeepTest.kt'], other=K + 'Other.kt', note='// again\n', files={
 K + 'Gone.kt': 'package x\n\nfun goneSize(x: Int): Int = x\n',
 K + 'Other.kt': 'package x\n\nfun otherSize(x: Int): Int = x + 1\n',
 K + 'Base.kt': 'package x\n\ninterface Shape {\n    fun area(): Int\n}\n\nopen class Base {\n    var width = 0\n    open fun run(): Int = 0\n}\n',
 K + 'Keep.kt': 'package x\n\nimport org.springframework.web.bind.annotation.GetMapping\nimport org.springframework.web.bind.annotation.RestController\n\n@RestController\nclass Keep : Base(), Shape {\n    @GetMapping("/keep/one")\n    fun one(): String = goneSize(1).toString()\n\n    override fun run(): Int {\n        width = goneSize(2)\n        return System.getenv("KEEP_HOME").length\n    }\n\n    override fun area(): Int {\n        val base = Base()\n        base.width = 3\n        Runtime.getRuntime().exec("ls -l")\n        return base.run()\n    }\n}\n\nfun twice(x: Int): Int = x * 2\n\nfun start(): List<Int> = listOf(1).map(::twice)\n',
 'src/test/kotlin/x/KeepTest.kt': 'package x\n\nimport org.junit.Test\n\nclass KeepTest {\n    @Test\n    fun runs() {\n        val keep = Keep()\n        assert(keep.run() == goneSize(1))\n    }\n}\n'})
T['php'] = dict(gone='src/Gone.php', keep=['src/Keep.php', 'routes/web.php', 'tests/KeepTest.php'], other='src/Other.php', note='// again\n', files={
 'src/Gone.php': '<?php\nnamespace X;\n\nclass Gone\n{\n    public static function goneSize(int $x): int\n    {\n        return $x;\n    }\n}\n',
 'src/Other.php': '<?php\nnamespace X;\n\nclass Other\n{\n    public static function otherSize(int $x): int\n    {\n        return $x + 1;\n    }\n}\n',
 'src/Base.php': '<?php\nnamespace X;\n\nclass Base\n{\n    public int $width = 0;\n\n    public function run(): int\n    {\n        return 0;\n    }\n}\n',
 'src/Shape.php': '<?php\nnamespace X;\n\ninterface Shape\n{\n    public function area(): int;\n}\n',
 'src/Keep.php': "<?php\nnamespace X;\n\nuse X\\Base;\nuse X\\Gone;\nuse X\\Shape;\n\nclass Keep extends Base implements Shape\n{\n    public function one(): string\n    {\n        return (string) Gone::goneSize(1);\n    }\n\n    public function run(): int\n    {\n        $this->width = Gone::goneSize(2);\n        return strlen(getenv('KEEP_HOME'));\n    }\n\n    public function area(): int\n    {\n        $base = new Base();\n        $base->width = 3;\n        exec('ls -l');\n        return $base->run();\n    }\n}\n",
 'routes/web.php': "<?php\nuse Illuminate\\Support\\Facades\\Route;\nuse X\\Gone;\nuse X\\Keep;\n\nRoute::get('/keep/one', [Keep::class, 'one']);\n$size = Gone::goneSize(3);\n",
 'tests/KeepTest.php': "<?php\nnamespace X\\Tests;\n\nuse PHPUnit\\Framework\\TestCase;\nuse X\\Gone;\nuse X\\Keep;\n\nclass KeepTest extends TestCase\n{\n    public function testRuns(): void\n    {\n        $keep = new Keep();\n        $this->assertSame(Gone::goneSize(1), $keep->run());\n    }\n}\n"})
T['ruby'] = dict(gone='lib/gone.rb', keep=['lib/keep.rb', 'spec/keep_spec.rb'], other='lib/other.rb', note='# again\n', files={
 'lib/gone.rb': 'module Gone\n  def self.gone_size(x)\n    x\n  end\nend\n',
 'lib/other.rb': 'module Other\n  def self.other_size(x)\n    x + 1\n  end\nend\n',
 'lib/base.rb': 'class Base\n  attr_accessor :width\n\n  def run\n    0\n  end\nend\n',
 'lib/keep.rb': "require 'sinatra'\nrequire_relative 'base'\nrequire_relative 'gone'\n\nclass Keep < Base\n  def run\n    self.width = Gone.gone_size(2)\n    ENV['KEEP_HOME'].size\n  end\n\n  def area\n    base = Base.new\n    base.width = 3\n    system('ls -l')\n    base.run\n  end\nend\n\nget '/keep/one' do\n  Gone.gone_size(1).to_s\nend\n",
 'spec/keep_spec.rb': "require_relative '../lib/gone'\nrequire_relative '../lib/keep'\n\nRSpec.describe Keep do\n  it 'runs' do\n    keep = Keep.new\n    expect(keep.run).to eq(Gone.gone_size(1))\n  end\nend\n"})
T['rust'] = dict(gone='src/gone.rs', keep=['src/keep.rs'], other='src/other.rs', note='// again\n', files={
 'Cargo.toml': '[package]\nname = "x"\nversion = "0.1.0"\nedition = "2021"\n',
 'src/lib.rs': 'pub mod base;\npub mod gone;\npub mod keep;\npub mod other;\n',
 'src/gone.rs': 'pub fn gone_size(x: i32) -> i32 {\n    x\n}\n',
 'src/other.rs': 'pub fn other_size(x: i32) -> i32 {\n    x + 1\n}\n',
 'src/base.rs': 'pub trait Shape {\n    fn area(&self) -> i32;\n}\n\npub struct Base {\n    pub width: i32,\n}\n\nimpl Base {\n    pub fn run(&self) -> i32 {\n        self.width\n    }\n}\n',
 'src/keep.rs': 'use crate::base::{Base, Shape};\nuse crate::gone::gone_size;\nuse std::process::Command;\n\npub struct Keep {\n    pub base: Base,\n}\n\nimpl Shape for Keep {\n    fn area(&self) -> i32 {\n        std::env::var("KEEP_HOME").unwrap().len() as i32 + gone_size(2)\n    }\n}\n\nfn twice(x: i32) -> i32 {\n    x * 2\n}\n\npub fn start() -> i32 {\n    let mut base = Base { width: 0 };\n    base.width = 3;\n    Command::new("ls").arg("-l").spawn().unwrap();\n    let all: Vec<i32> = vec![1, 2].into_iter().map(twice).collect();\n    base.run() + all[0]\n}\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn runs() {\n        assert_eq!(start(), gone_size(1));\n    }\n}\n'})


def plain(x):
    return x.split('/', 1)[1] if x and x.startswith('repo/') else x or ''


def tree(root, files):
    for name, text in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_text(text)
    return root


def fresh(root, binary, port, files):
    d = languages.Daemon(root, binary, port, [('one', tree(root.with_name(root.name + '-files'), files))])
    links = d.links()
    d.stop()
    return links


def restart(d):
    d.stop()
    d.log = open(d.root / 'stdout.txt', 'a')
    d.p = subprocess.Popen([d.binary, 'daemon', 'start', '--backend-path', str(d.store), '--http-addr', f'127.0.0.1:{d.port}'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: urllib.request.urlopen(f'http://127.0.0.1:{d.port}/v1/health', timeout=5).status == 200, 'the daemon did not answer again')


def words(rows, origin):
    c = C((k, origin.get((a, b, k, f, l)) or '') for a, b, k, f, l in rows)
    return ', '.join(f'{n} {k}{" [" + o + "]" if o else ""}' for (k, o), n in c.most_common()) or 'none'


def one_way(root, binary, port, name, files, change, later, keeps):
    """Starts with files, makes the change and the later steps; returns the links after each."""
    d = languages.Daemon(root, binary, port, [('one', tree(root.with_name(root.name + '-files'), files))])
    out = [('before', d.links(), [])]
    for step, do in [('gone', change)] + later:
        at = time.time()
        do(d)
        d.settle(15)
        out.append((step, d.links(), passes(d, at)))
    d.stop()
    return out


def ways(lang):
    """name -> (files at the start, the change, files after it)"""
    t = T[lang]
    files, gone, note = t['files'], t['gone'], t['note']
    without = {k: v for k, v in files.items() if k != gone}
    out = {'deleted': (files, lambda d: (d.repo / gone).unlink(), without)}
    if os.environ.get('CONFIRM'):
        keep = t['keep'][0]
        put = lambda name, text: lambda d: (d.repo / name).write_text(text)
        more = lambda f, text: {**f, keep: f[keep] + text}
        own = {**files, keep: files[keep].replace('#include "gone.h"\n', '#include "gone.h"\n#define OWN_ONE(x) twice(x)\n')}
        out = {}
        out['only the file itself saved, a comment'] = files, put(keep, files[keep] + note), more(files, note)
        added = '\nint added(int f) {\n  EXPECT_READ(f, 1);\n  return f;\n}\n'
        out['only the file itself saved, a new function'] = files, put(keep, files[keep] + added), more(files, added)
        out['file that defines a macro itself: deleted'] = own, lambda d: (d.repo / gone).unlink(), {k: v for k, v in own.items() if k != gone}
        out['file that defines a macro itself: a new function'] = own, put(keep, own[keep] + added), more(own, added)
        return out
    if lang != 'cpp':
        return out
    moved = str(P(gone).with_name('kept.h'))
    out['git mv'] = files, lambda d: d.git('mv', gone, moved), {**without, moved: files[gone]}
    deep = {k: v.replace('"gone.h"', '"sub/gone.h"').replace('src/gone.h"', 'src/sub/gone.h"') for k, v in without.items()}
    out['folder removed'] = {**deep, 'src/sub/gone.h': files[gone]}, lambda d: shutil.rmtree(d.repo / 'src/sub'), deep
    out['git checkout'] = files, lambda d: d.git('checkout', '-q', 'two'), without
    twice = {**files, 'src/base.h': files['src/base.h'] + files[gone]}
    out['also in another file'] = twice, lambda d: (d.repo / gone).unlink(), {k: v for k, v in twice.items() if k != gone}
    out['without including file'] = {**files, 'src/keep.cc': files['src/keep.cc'].replace('#include "gone.h"\n', ''), 'test/keep_test.cc': files['test/keep_test.cc'].replace('#include "../src/gone.h"\n', '')}, lambda d: (d.repo / gone).unlink(), None
    start, change, _ = out['without including file']
    out['without including file'] = start, change, {k: v for k, v in start.items() if k != gone}
    return out


def real(folder, pairs, files, names):
    """Saves single files of a real project with a comment more; the links of the saved file, compared with the own new index."""
    folder, files = P(folder), P(files)
    folder.mkdir(parents=True)
    after = folder / 'after'
    shutil.copytree(files, after)
    for name in names:
        with open(after / name, 'a') as f:
            f.write('// again\n')

    def work(n):
        label, binary = pairs[n]
        d = languages.Daemon(folder / f'saves{n}', binary, 7900 + n * 5, [('one', files)])
        start, done = d.links(), []
        for name in names:
            at = time.time()
            shutil.copyfile(after / name, d.repo / name)
            d.settle(15)
            done.append((name, d.links(), passes(d, at)))
        d.stop()
        f = languages.Daemon(folder / f'new{n}', binary, 7901 + n * 5, [('one', after)])
        new = f.links()
        f.stop()
        return label, start, done, new
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        for label, start, done, new in pool.map(work, range(len(pairs))):
            for name, links, log in done:
                mine = lambda x: {k for k in x if k[3] == 'repo/' + name}
                missing, extra = mine(new) - mine(links), mine(links) - mine(new)
                say(f'RESULT real {label} | {name} saved with a comment: {len(mine(start))} links before, {len(mine(links))} after, {len(mine(new))} in the new index; missing {len(missing)}: {words(missing, new)} | too many {len(extra)}: {words(extra, links)}')
                for r in sorted(missing, key=lambda r: (r[2] != 'calls', r))[:12]:
                    say(f'      missing {r[2]} {plain(r[0])} -> {plain(r[1])} line {r[4]} [{new[r]}]')
                for l in log:
                    say('      log: ' + l)


def main(folder, pairs, chosen, workers):
    folder = P(folder)
    folder.mkdir(parents=True)
    jobs, port = [], 7100
    for lang in chosen:
        for way, (files, change, after) in ways(lang).items():
            t = T[lang]
            later, states = [], [('gone', after)]
            if way == 'deleted' or way == 'only the file itself saved, a comment':
                again = dict(after)
                steps = [('daemon started again', None)] if way != 'deleted' else [('other file saved', t['other'])] + ([('file with the macro saved', t['macro'])] if 'macro' in t else []) + [('daemon started again', None)] + [('the file itself saved: ' + k, k) for k in t['keep']]
                for step, name in steps:
                    if name:
                        again = {**again, name: again[name] + t['note']}
                        later.append((step, lambda d, name=name, text=again[name]: (d.repo / name).write_text(text)))
                    else:
                        later.append((step, restart))
                    states.append((step, again))
            for label, binary in pairs:
                jobs.append((lang, way, label, binary, files, change, after, later, states))

    def work(n):
        lang, way, label, binary, files, change, after, later, states = jobs[n]
        root = folder / f'j{n}'
        root.mkdir()
        port = 7100 + n * 20
        if way == 'git checkout':
            # the second branch holds the files without the header
            d = languages.Daemon(root / 'saves', binary, port, [('one', tree(root / 'saves-files', files)), ('two', tree(root / 'two-files', after))])
            result = [('before', d.links(), [])]
            at = time.time()
            change(d)
            d.settle(15)
            result.append(('gone', d.links(), passes(d, at)))
            d.stop()
        else:
            result = one_way(root / 'saves', binary, port, way, files, change, later, T[lang]['keep'])
        new, made = {}, {}
        for i, (step, state) in enumerate([('before', files)] + states):
            key = json.dumps(state, sort_keys=True)
            if key not in made:
                made[key] = fresh(root / f'new{i}', binary, port + 1 + i, state)
            new[step] = made[key]
        return n, result, new
    broken, failed = {}, False
    with concurrent.futures.ThreadPoolExecutor(workers) as pool:
        for f in concurrent.futures.as_completed([pool.submit(work, n) for n in range(len(jobs))]):
            try:
                n, result, new = f.result()
            except BaseException as e:
                say('NOT DONE', repr(e)[:300])
                failed = True
                continue
            lang, way, label = jobs[n][:3]
            keep = {'repo/' + k for k in T[lang]['keep']}
            text = [f'\n===== {lang} | {way} | {label}']
            for step, links, log in result:
                mine = {k for k in links if k[3] in keep}
                right = {k for k in new[step] if k[3] in keep}
                missing, extra = right - mine, mine - right
                broken.setdefault((lang, way, step), {})[label] = missing, extra, len(right), new[step]
                text.append(f'  {step}: {len(right)} links in the new index, missing {len(missing)}: {words(missing, new[step])} | too many {len(extra)}: {words(extra, links)}')
                for r in sorted(missing)[:25 if len(missing) < 100 else 8]:
                    text.append(f'      missing {r[2]} {plain(r[0])} -> {plain(r[1])} line {r[4]} [{new[step][r]}]')
                for r in sorted(extra)[:8]:
                    text.append(f'      too many {r[2]} {plain(r[0])} -> {plain(r[1])} line {r[4]} [{links[r]}]')
                for l in log:
                    text.append('      log: ' + l)
            say('\n'.join(text))
    labels = [p[0] for p in pairs]
    say('\nRESULT TABLE: links missing in the unsaved files, compared with the own new index: ' + ' / '.join(labels))
    for (lang, way, step), per in sorted(broken.items(), key=lambda x: (chosen.index(x[0][0]), x[0][1])):
        say(f'RESULT {lang} | {way} | {step}: ' + ' / '.join(f"{len(per[l][0])} missing, {len(per[l][1])} too many of {per[l][2]}" if l in per else 'not done' for l in labels))
    if len(labels) > 1:
        for (lang, way, step), per in sorted(broken.items(), key=lambda x: (chosen.index(x[0][0]), x[0][1])):
            if labels[0] in per and labels[-1] in per:
                only = per[labels[-1]][0] - per[labels[0]][0]
                back = {r for r in per[labels[0]][0] if r in per[labels[-1]][3]} - per[labels[-1]][0]
                if only or back:
                    say(f'RESULT ONLY {lang} | {way} | {step}: missing only with {labels[-1]}: {words(only, per[labels[-1]][3])}; missing only with {labels[0]}: {words(back, per[labels[-1]][3])}')
    sys.exit(1 if failed else 0)


if __name__ == '__main__' and os.environ.get('REAL'):
    real(sys.argv[1], [a.split('=', 1) for a in sys.argv[2].split(',')], os.environ['REAL'], sys.argv[3].split(','))
elif __name__ == '__main__':
    main(sys.argv[1], [a.split('=', 1) for a in sys.argv[2].split(',')], sys.argv[3].split(','), int(os.environ.get('WORKERS', 4)))
PY
cat > "$work/seen.py" <<'PY'
"""What a user sees after saving a C or C++ file that calls functions through a macro of a header, and whether a new index brings the calls back."""
import json, pathlib, subprocess, sys
import languages
from deleted import T, plain, tree, words, fresh
from links import say
P = pathlib.Path


def ask(d, tool, **args):
    r = subprocess.run([d.binary, 'call', tool, '--json', json.dumps(args), '--index', str(d.repo), '--format', 'json'], cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
    return r.returncode, ' '.join((r.stdout or r.stderr).split())


def shown(d, title, target):
    say(f'  {title}')
    for tool, args in (('find_usages', dict(id=target)), ('get_callers', dict(id=target))):
        code, text = ask(d, tool, **args)
        try:
            answer = json.loads(text)
            calls = sorted({(e['from'].removeprefix('repo/'), e.get('line'), e.get('via', '')) for e in answer.get('edges') or []})
            rest = {k: v for k, v in answer.items() if k not in ('edges', 'nodes')}
            text = f'{len(calls)} calls {calls}, besides: {json.dumps(rest)[:500]}'
        except ValueError:
            text = text[:600]
        say(f'    RESULT {title} | {tool} {plain(target)}: exit {code}, {text}')


for lang, target, keep in (('cpp', 'repo/src/log.h::read_all', 'src/keep.cc'), ('c', 'repo/src/log.h::read_all', 'src/keep.c')):
    for n, pair in enumerate(sys.argv[2].split(',')):
        label, binary = pair.split('=', 1)
        root = P(sys.argv[1]) / f'{lang}-{n}'
        root.mkdir(parents=True)
        files = T[lang]['files']
        d = languages.Daemon(root / 'saves', binary, 7100 + n * 10 + (lang == 'c') * 50, [('one', tree(root / 'saves-files', files))])
        say(f'\n===== {lang} | {label}')

        def compare(title, state, k):
            new, links = fresh(root / f'new{k}', binary, 7101 + k + n * 10 + (lang == 'c') * 50, state), d.links()
            missing, extra = set(new) - set(links), set(links) - set(new)
            say(f'  RESULT {lang} {label} | {title}: missing {len(missing)} of {len(new)}: {words(missing, new)} | too many {len(extra)}: {words(extra, links)}')

        shown(d, 'after the first index', target)
        more = '\nint added%d(int f) {\n  EXPECT_READ(f, 1);\n  return f;\n}\n'
        once = {**files, keep: files[keep] + more % 1}
        (d.repo / keep).write_text(once[keep])
        d.settle(15)
        shown(d, 'after saving the file with one function more', target)
        compare('one function more', once, 0)
        code, text = ask(d, 'index_repository', path=str(d.repo))
        say(f'  index_repository: exit {code}, {text[:300]}')
        d.settle(15)
        shown(d, 'after index_repository', target)
        compare('index_repository', once, 1)
        twice = {**once, keep: once[keep] + more % 2}
        (d.repo / keep).write_text(twice[keep])
        d.settle(15)
        shown(d, 'after saving once more', target)
        compare('saved once more', twice, 2)
        d.git('add', '-A')
        d.git('commit', '-qm', 'two')
        d.settle(15)
        compare('after a commit', twice, 3)
        d.stop()
say('RESULT complete')
PY
cat > "$work/back.py" <<'PY'
"""A declaration disappears and comes back: which files link to it again, and what brings a lost link back?
Small projects (interface, class, function; import through a package, an index file and directly), then vuejs/core with one type."""
import concurrent.futures, itertools, json, os, pathlib, re, shutil, subprocess, sys, threading
import languages
from deleted import plain, tree, words, fresh, restart
from links import say
P = pathlib.Path
KINDS = {
 'interface': ('export interface Options<A, B> {\n  patchProp(a: A, b: B): void\n  insert(a: A): void\n}\n', 'type ', 'Options', {
  'alias.ts': "import type { Options } from '%s'\n\ntype DOMOptions = Options<string, number>\n\nexport const patch: DOMOptions['patchProp'] = (a, b) => {}\n",
  'node.ts': "import { Options } from '%s'\n\nexport const nodeOps: Omit<Options<string, number>, 'patchProp'> = {\n  insert: a => {},\n}\n",
  'use.ts': "import type { Options } from '%s'\n\nexport function run(o: Options<string, number>) {\n  o.insert('a')\n}\n"}),
 'class': ('export class Options {\n  size = 0\n  insert(a: string) {\n    this.size++\n  }\n}\n', '', 'Options', {
  'sub.ts': "import { Options } from '%s'\n\nexport class More extends Options {\n  twice() {\n    this.insert('a')\n  }\n}\n",
  'make.ts': "import { Options } from '%s'\n\nexport function make() {\n  const o = new Options()\n  o.insert('a')\n  return o\n}\n",
  'type.ts': "import type { Options } from '%s'\n\ntype Mine = Options\n\nexport const keep: Mine[] = []\n"}),
 'function': ('export function options(x: number) {\n  return x\n}\n', '', 'options', {
  'call.ts': "import { options } from '%s'\n\nexport function go() {\n  return options(1)\n}\n",
  'pass.ts': "import { options } from '%s'\n\nexport const all = [1, 2].map(options)\n"}),
}
REST = 'export function rest(x: number) {\n  return x + 1\n}\n'
IMPORTS = {'package': '@x/core', 'index': '../../core/src/index', 'direct': '../../core/src/options'}
OLD, NEW = 'packages/core/src/options.ts', 'packages/core/src/moved.ts'
UNDO, CHECKOUT, EXACT, OLD_FIRST, FILE = 'removed and undone', 'removed by git checkout and back', 'moved with a re-export, new file first, and back', 'moved with a re-export, old file first, and back', 'whole file deleted and undone'
WAYS = (UNDO, CHECKOUT, EXACT, OLD_FIRST, FILE)


def small(kind):
    text, word, name, users = KINDS[kind]
    files = {'package.json': '{"private": true, "workspaces": ["packages/*"]}\n', 'packages/core/package.json': '{"name": "@x/core", "main": "src/index.ts"}\n', 'packages/dom/package.json': '{"name": "@x/dom", "dependencies": {"@x/core": "*"}}\n',
             'packages/core/src/index.ts': f"export {word}{{ {name} }} from './options'\nexport {{ rest }} from './options'\n", OLD: REST + '\n' + text}
    for way, source in IMPORTS.items():
        for file, body in users.items():
            files[f'packages/dom/src/{way}_{file}'] = body % source
    return files, OLD, NEW, REST, f"export {word}{{ {name} }} from './moved'\n" + REST, text, 'packages/dom/src/package_' + next(iter(users)), 'packages/core/package.json', name


def real(folder):
    old = 'packages/runtime-core/src/renderer.ts'
    lines = (P(folder) / old).read_text().split('\n')
    start = next(i for i, l in enumerate(lines) if l.startswith('export interface RendererOptions<'))
    end = next(i for i in range(start, len(lines)) if lines[i] == '}') + 1
    first = next(i for i, l in enumerate(lines) if re.match(r'(export|type|const|function|interface|enum) ', l))
    rest = lines[:start] + lines[end:]
    extra = ["export type { RendererOptions } from './moved_renderer_options'", "import type { RendererOptions } from './moved_renderer_options'"]
    say(f'real: lines {start + 1} to {end} of {old}, imports end at {first}')
    return old, 'packages/runtime-core/src/moved_renderer_options.ts', '\n'.join(rest), '\n'.join(rest[:first] + extra + rest[first:]), '\n'.join(lines[:first] + lines[start:end] + ['']), 'packages/runtime-dom/src/patchProp.ts', 'packages/shared/src/general.ts', 'RendererOptions'


def phases(way, old, new, original, without, linked, moved):
    """[(title, {file: text or None})]"""
    if way == UNDO:
        return [('removed', {old: without}), ('undone', {old: original})]
    if way == CHECKOUT:
        return [('removed by git checkout', 'two'), ('git checkout back', 'one')]
    if way == EXACT:
        return [('new file saved', {new: moved}), ('old file saved', {old: linked}), ('new file deleted', {new: None}), ('old file back', {old: original})]
    if way == OLD_FIRST:
        return [('old file saved', {old: linked}), ('new file saved', {new: moved}), ('old file back', {old: original}), ('new file deleted', {new: None})]
    return [('file deleted', {old: None}), ('file back', {old: original})]


def put(d, edits):
    for f, text in edits.items():
        if text is None:
            (d.repo / f).unlink()
        else:
            (d.repo / f).write_text(text)


def usages(d, target):
    r = subprocess.run([d.binary, 'call', 'find_usages', '--json', json.dumps(dict(id=target)), '--index', str(d.repo), '--format', 'json'], cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
    return r.returncode, (r.stdout or r.stderr)


CACHE, LOCK = {}, threading.Lock()


def newest(label, binary, port, key, state):
    with LOCK:
        mine = CACHE.setdefault((label, key), [threading.Lock(), None])
    with mine[0]:
        if mine[1] is None:
            mine[1] = fresh(P(sys.argv[1]) / f'new-{abs(hash((label, key)))}', binary, port, state)
        return mine[1]


def one(job):
    n, (kind, way), (label, binary) = job
    root = P(sys.argv[1]) / f'case{n}'
    root.mkdir(parents=True)
    port = 6000 + n * 4
    files = os.environ.get('REAL')
    if files:
        old, new, without, linked, moved, user, other, name = real(files)
        state, source = None, root / 'files'
        shutil.copytree(files, source)
        original = (source / old).read_text()
        chosen_links = lambda links: {k: o for k, o in links.items() if k[1].endswith('::' + name)}
    else:
        state, old, new, without, linked, moved, user, other, name = small(kind)
        source, original = tree(root / 'files', state), state[old]
        chosen_links = lambda links: links
    branches = [('one', source)]
    if way == CHECKOUT:
        shutil.copytree(source, root / 'files-gone')
        (root / 'files-gone' / old).write_text(without)
        branches.append(('two', root / 'files-gone'))
    d = languages.Daemon(root / 'saves', binary, port, branches)
    title = f'{kind} | {way} | {label}'
    lines = [f'\n===== {title}']
    start = chosen_links(d.links())

    def compare(what, want):
        links = chosen_links(d.links())
        missing, extra = set(want) - set(links), set(links) - set(want)
        lines.append(f'  RESULT {kind} | {way} | {what} | {label}: missing {len(missing)} of {len(want)}: {words(missing, want)} | too many {len(extra)}: {words(extra, links)}')
        for tag, rows, own in (('missing', missing, want), ('too many', extra, links)):
            for r in sorted(rows, key=lambda r: (r[3], r[4], r[2], r[1]))[:16]:
                lines.append(f'      {tag} {r[2]} {plain(r[0])} -> {plain(r[1])} line {r[4]} [{own[r]}]')
        return len(missing)
    todo = phases(way, old, new, original, without, linked, moved)
    for i, (what, edits) in enumerate(todo):
        if isinstance(edits, str):
            d.git('checkout', '-q', edits)
            edits = {old: without if edits == 'two' else original}
        else:
            put(d, edits)
        d.settle(20)
        if state is not None:
            state = {k: v for k, v in {**state, **edits}.items() if v is not None}
            want = newest(label, binary, port + 1, kind + repr(sorted(state.items())), state)
        else:
            want = start
        lost = compare(what, want) if state is not None or i == len(todo) - 1 else 0
    target = 'repo/' + old + '::' + name
    code, text = usages(d, target)
    lines.append(f'  RESULT find_usages of {name} at the end | {title}: exit {code}, names {user}: {user in text}, {len(set(re.findall(r"packages/[A-Za-z0-9_./-]+", text)))} files named')
    if lost:
        body = (d.repo / user).read_text()
        for what, act in (('another file saved', lambda: put(d, {other: (d.repo / other).read_text() + '\n'})),
                          ('the file with the declaration saved once more', lambda: put(d, {old: original + '// again\n'})),
                          ('daemon started again', lambda: restart(d)),
                          ('the importing file saved with a comment', lambda: put(d, {user: body + '// again\n'})),
                          ('the importing file saved with a line more at the top', lambda: put(d, {user: '\n' + body}))):
            act()
            d.settle(20)
            links = chosen_links(d.links())
            back = {(a, b, k, f) for a, b, k, f, l in links}
            still = [r for r in want if r[:4] not in back]
            mine = [r for r in still if r[3] == 'repo/' + user]
            lines.append(f'  RESULT afterwards, {what} | {title}: still missing {len(still)}, in {user} {len(mine)}')
        lines.append(f'  RESULT find_usages of {name} after all that | {title}: names {user}: {user in usages(d, target)[1]}')
    d.stop()
    return '\n'.join(lines)


def main():
    pairs = [a.split('=', 1) for a in sys.argv[2].split(',')]
    kinds = ['vuejs/core'] if os.environ.get('REAL') else list(KINDS)
    ways = [w for w in WAYS if not os.environ.get('REAL') or w != FILE]
    jobs = [(n, case, pair) for n, (case, pair) in enumerate(itertools.product(itertools.product(kinds, ways), pairs))]
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        for text in pool.map(one, jobs):
            say(text)
    say('RESULT complete')


if __name__ == '__main__':
    main()
PY
cat > "$work/shared.py" <<'PY'
"""One node per annotation is shared by all files that use it. Do the links of the other files survive when the file that wrote the node last is saved, deleted or read again?"""
import concurrent.futures, itertools, json, pathlib, re, subprocess, sys
import languages
from deleted import plain, tree, words, fresh
from links import say
P = pathlib.Path


def java(name, tests, use=''):
    return f'package x;\n\nimport org.junit.Test;\n\npublic class {name} {{\n' + '\n'.join(f'    @Test\n    public void t{i}() {{\n        assert {use or 1} == 1;\n    }}\n' for i in range(tests)) + '}\n'


def csharp(name, tests, use=''):
    return f'using NUnit.Framework;\n\nnamespace X\n{{\n    public class {name}\n    {{\n' + '\n'.join(f'        [Test]\n        public void T{i}()\n        {{\n            Assert.AreEqual({use or 1}, 1);\n        }}\n' for i in range(tests)) + '    }\n}\n'


def python(name, tests, use=''):
    return 'import pytest\n' + ('from app.gone import size\n' if use else '') + ''.join(f'\n\n@pytest.fixture\ndef t{i}_{name.lower()}():\n    return {use or 1}\n' for i in range(tests))


def typescript(name, tests, use=''):
    return "import { Input } from './input'\n" + ("import { size } from './gone'\n" if use else '') + f'\nexport class {name} {{\n' + '\n'.join(f'  @Input()\n  t{i}() {{\n    return {use or 1}\n  }}\n' for i in range(tests)) + '}\n'


def javascript(name, tests, use=''):
    return ("import { size } from './gone.js'\n\n" if use else '') + '\n'.join(f'export function t{i}{name}() {{\n  return {use or 1}\n}}\n' for i in range(tests))


SHARED = ('annotated', 'owns', 'licensed_as', 'depends_on_module')
L = {
 'javascript with CODEOWNERS': (javascript, 'src/{}.js', 'size(1)', 'export function size(x) {\n  return x\n}\n', 'gone', {'.github/CODEOWNERS': '* @some-org/some-team\n', 'package.json': '{"name": "some", "version": "1.0.0", "license": "MIT"}\n', 'src/other.js': 'export const other = 1\n'}),
 'java': (java, 'src/main/java/x/{}.java', 'Gone.size(1)', 'package x;\n\npublic class Gone {\n    public static int size(int x) {\n        return x;\n    }\n}\n', 'Gone', {}),
 'csharp': (csharp, 'src/{}.cs', 'Gone.Size(1)', 'namespace X\n{\n    public class Gone\n    {\n        public static int Size(int x)\n        {\n            return x;\n        }\n    }\n}\n', 'Gone', {}),
 'python': (python, 'app/{}.py', 'size(1)', 'def size(x):\n    return x\n', 'gone', {'app/__init__.py': ''}),
 'typescript': (typescript, 'src/{}.ts', 'size(1)', 'export function size(x: number): number {\n  return x\n}\n', 'gone', {'src/input.ts': 'export function Input() {\n  return (target: any, name: string) => {}\n}\n'}),
}
CASES = ('the last writer saved again', 'the last writer deleted', 'a file that the last writer uses deleted', 'a new file with the annotation created and deleted', 'a new file with the annotation created, saved and deleted', 'the last writer renamed', 'the last writer moved to another folder')


def one(job):
    n, (lang, case), (label, binary) = job
    make, place, use, gone_text, gone, more = L[lang]
    path = lambda name: place.format(name)
    root = P(sys.argv[1]) / f'case{n}'
    root.mkdir(parents=True)
    state = {**more, path('First'): make('First', 3), path('Second'): make('Second', 3), path('Writer'): make('Writer', 2, use), path(gone): gone_text}
    d = languages.Daemon(root / 'saves', binary, 6300 + n * 8, [('one', tree(root / 'files', state))])
    title = f'{lang} | {case} | {label}'
    lines, count = [f'\n===== {title}'], [0]

    def step(what, edits, look=True):
        for f, text in edits.items():
            if text is None:
                (d.repo / f).unlink()
                state.pop(f)
            else:
                (d.repo / f).parent.mkdir(parents=True, exist_ok=True)
                (d.repo / f).write_text(text)
                state[f] = text
        d.settle(15)
        if not look:
            return
        count[0] += 1
        new, links = fresh(root / f'new{count[0]}', binary, 6300 + n * 8 + count[0], dict(state)), d.links()
        missing, extra = set(new) - set(links), set(links) - set(new)
        annotated = [r for r in missing if r[2] in SHARED]
        lines.append(f'  RESULT {title} | {what}: shared missing {len(annotated)} of {sum(r[2] in SHARED for r in new)} in {sorted({r[3].split("/")[-1] for r in annotated})}; all missing {len(missing)}: {words(missing, new)} | too many {len(extra)}: {words(extra, links)}')
        for r in sorted(missing, key=lambda r: (r[3], r[4], r[2]))[:8]:
            lines.append(f'      missing {r[2]} {plain(r[0])} -> {plain(r[1])} line {r[4]} [{new[r]}]')
    writer = make('Writer', 3, use)
    step('the writer saved with one test more', {path('Writer'): writer})
    if case == CASES[0]:
        step('saved again with one test more', {path('Writer'): make('Writer', 4, use)})
    elif case == CASES[1]:
        step('deleted', {path('Writer'): None})
    elif case == CASES[2]:
        step('the used file deleted', {path(gone): None})
    elif case == CASES[5]:
        step('renamed', {path('Another'): make('Another', 3, use), path('Writer'): None})
    elif case == CASES[6]:
        step('moved', {path('Writer').replace('src/', 'src/more/', 1).replace('app/', 'app/more/', 1): writer, path('Writer'): None})
    else:
        step('new file', {path('Newest'): make('Newest', 1)}, False)
        if case == CASES[4]:
            step('new file saved', {path('Newest'): make('Newest', 2)}, False)
        step('new file deleted', {path('Newest'): None})
    step('first file saved with a comment', {path('First'): state[path('First')] + ('# again\n' if lang == 'python' else '// again\n')})
    step('first file saved with one test more', {path('First'): make('First', 4)})
    ids = sorted({r[1] for r in fresh(root / 'last', binary, 6300 + n * 8 + 7, dict(state)) if r[2] in SHARED})
    for i in ids[:1]:
        r = subprocess.run([d.binary, 'call', 'find_usages', '--json', json.dumps(dict(id=i)), '--index', str(d.repo), '--format', 'json'], cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
        text = r.stdout or r.stderr
        lines.append(f'  RESULT {title} | find_usages {i}: exit {r.returncode}, names First {"First" in text}, Second {"Second" in text}, Writer {"Writer" in text}: {" ".join(text.split())[:260]}')
    d.stop()
    return '\n'.join(lines)


pairs = [a.split('=', 1) for a in sys.argv[2].split(',')]
chosen = [(case, pair) for case, pair in itertools.product(itertools.product(L, CASES), pairs) if len(pairs) < 3 or case[1] in CASES[5:] or pair is pairs[2] and case[1] != CASES[4]]
jobs = [(n, case, pair) for n, (case, pair) in enumerate(chosen)]
with concurrent.futures.ThreadPoolExecutor(4) as pool:
    for text in pool.map(one, jobs):
        say(text)
say('RESULT complete')
PY
cat > "$work/onephp.py" <<'PY'
"""PHP: one class file is moved (git mv, imports adjusted), deleted, or a branch switch moves it and brings it back.
Do the tools still list the callers of other, unchanged classes in the files that use it? What brings them back?

onephp.py small <root> <versions>            a small project; all answers as they come, each remedy on its own
onephp.py real <root> <versions> <files>     a real project, one class at a time, compared with a new index of the same files"""
import collections, concurrent.futures, json, os, pathlib, random, re, shutil, subprocess, sys, time, traceback
import languages
from deleted import restart, tree
from links import say
P = pathlib.Path
C = collections.Counter


def call(d, tool, short=True, **args):
    r = subprocess.run([d.binary, 'call', tool, '--json', json.dumps(args), '--index', str(d.repo), *(['--format', 'json', '--quiet'] if short else [])],
                       cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
    return ' '.join((r.stdout + ('' if short else ' ' + r.stderr)).split()) or f'exit {r.returncode}: ' + ' '.join(r.stderr.split())[:300]


def namespace(path, root, base):
    return '\\'.join([base, *P(path).relative_to(root).parent.parts])


def move_class(repo, old, new, root, base, git):
    """git mv, the new namespace, and the imports in every file that uses the class. Returns the changed files."""
    name, before, after = P(old).stem, namespace(old, root, base), namespace(new, root, base)
    (repo / new).parent.mkdir(parents=True, exist_ok=True)
    git('mv', old, new)
    after_namespace = lambda text, line: re.sub(r'(?m)^(namespace [^;]+;)', lambda m: m[1] + '\n\n' + line, text, count=1)
    text = (repo / new).read_text()
    text = text.replace(f'namespace {before};', f'namespace {after};', 1)
    for sibling in sorted((repo / old).parent.glob('*.php')):
        s = sibling.stem
        if re.search(r'(?<![\\\w$>:])' + re.escape(s) + r'\b', text) and f'use {before}\\{s};' not in text:
            text = after_namespace(text, f'use {before}\\{s};')
    (repo / new).write_text(text)
    changed = [new]
    full = re.compile(r'(?<!\w)' + re.escape(f'{before}\\{name}') + r'(?![\\\w])')
    for file in sorted(repo.rglob('*.php')):
        rel = file.relative_to(repo).as_posix()
        if rel == new:
            continue
        text = file.read_text(errors='surrogateescape')
        put = full.sub(lambda m: f'{after}\\{name}', text)
        if f'namespace {before};' in text and re.search(r'(?<![\\\w$>:])' + re.escape(name) + r'\b', put) and f'{after}\\{name}' not in put:
            put = after_namespace(put, f'use {after}\\{name};')
        if put != text:
            file.write_text(put, errors='surrogateescape')
            changed.append(rel)
    return changed


# ---------------------------------------------------------------- the small project
N = 4
OUTPUT, LOGGER, FILELOG, NULLLOG, HELPER, MOVED = 'src/Io/Output.php', 'src/Log/Logger.php', 'src/Log/FileLogger.php', 'src/Log/NullLogger.php', 'src/Util/Helper.php', 'src/Text/Helper.php'
runner = lambda i, more='', helper=True: f'''<?php
namespace App\\Run;

use App\\Io\\Output;
use App\\Log\\Logger;
''' + ('use App\\Util\\Helper;\n' if helper else '') + f'''
class Runner{i}
{{
    private Output $io;
    /** @var Logger */
    protected $log;
''' + ('    private Helper $helper;\n' if helper else '') + f'''
    public function __construct(Output $io, Logger $log{", Helper $helper" if helper else ""})
    {{
        $this->io = $io;
        $this->log = $log;
''' + ('        $this->helper = $helper;\n' if helper else '') + f'''    }}
{more}
    public function run(string $text): void
    {{
        $this->io->writeError({"$this->helper->tidy($text)" if helper else "$text"});
        $this->log->note($text);
    }}
}}
'''
MORE = '\n    public function more(): int\n    {\n        return 1;\n    }\n'
SMALL = {
    'composer.json': '{"name": "app/app", "autoload": {"psr-4": {"App\\\\": "src/"}}}\n',
    OUTPUT: '<?php\nnamespace App\\Io;\n\nclass Output\n{\n    public function writeError(string $text): void\n    {\n        echo $text;\n    }\n}\n',
    LOGGER: '<?php\nnamespace App\\Log;\n\ninterface Logger\n{\n    public function note(string $text): void;\n}\n',
    FILELOG: '<?php\nnamespace App\\Log;\n\nclass FileLogger implements Logger\n{\n    public function note(string $text): void\n    {\n        error_log($text);\n    }\n}\n',
    NULLLOG: '<?php\nnamespace App\\Log;\n\nclass NullLogger implements Logger\n{\n    public function note(string $text): void\n    {\n    }\n}\n',
    HELPER: '<?php\nnamespace App\\Util;\n\nclass Helper\n{\n    public function tidy(string $text): string\n    {\n        return trim($text);\n    }\n}\n',
    'src/Run/Quiet.php': '<?php\nnamespace App\\Run;\n\nuse App\\Io\\Output;\nuse App\\Log\\Logger;\n\nclass Quiet\n{\n    public function run(Output $io, Logger $log): void\n    {\n        $io->writeError("x");\n        $log->note("x");\n    }\n}\n',
    **{f'src/Run/Runner{i}.php': runner(i) for i in range(N)},
}
ASKED = [('find_usages', dict(id=f'repo/{OUTPUT}::Output.writeError')), ('get_callers', dict(id=f'repo/{OUTPUT}::Output.writeError')),
         ('get_call_chain', dict(id='repo/src/Run/Runner1.php::Runner1.run')), ('find_usages', dict(id=f'repo/{LOGGER}::Logger.note')),
         ('get_callers', dict(id=f'repo/{LOGGER}::Logger.note')), ('find_usages', dict(id=f'repo/{FILELOG}::FileLogger.note'))]


def small_one(job):
    n, (case, remedy, (label, binary)) = job
    root = P(sys.argv[2]) / f'small{n}'
    root.mkdir(parents=True)
    trees = [('one', tree(root / 'files', SMALL))]
    lines = []
    if case == 'switched':
        plan = root / 'plan'
        shutil.copytree(root / 'files', plan)
        (plan / 'src/Text').mkdir()
        move_class(plan, HELPER, MOVED, 'src', 'App', lambda *a: os.replace(plan / a[1], plan / a[2]))
        trees.append(('two', plan))
    d = languages.Daemon(root / 'saves', binary, 7100 + n * 4, trees)
    full = remedy == 'index_repository'

    def look(step, answers=False):
        seen = C()
        for (a, b, k, f, l), origin in d.links().items():
            if k == 'calls' and '/src/Run/' in a and re.search(r'\b(writeError|note)$', b):
                seen[b.split('.')[-1] if 'unresolved' not in b else b.split('::')[-1].lstrip('*.'), 'open' if 'unresolved' in b else origin or 'guess'] += 1
        listed = []
        for tool, args in ASKED:
            answer = call(d, tool, **args)
            names = [x for x in [f'Runner{i}' for i in range(N)] + ['Quiet'] if f'{x}.run' in answer] if tool != 'get_call_chain' else [x for x in ('writeError', 'note') if f'.{x}' in answer]
            listed.append(f'{tool} {args["id"].split("::")[-1]}: {len(names)}' + (f' ({", ".join(names)})' if len(names) < 5 else ''))
        lines.append(f'RESULT small | {case} | {label} | {step}: ' + '; '.join(listed))
        lines.append('     in the store: ' + ', '.join(f'{v} {k[0]} {k[1]}' for k, v in sorted(seen.items())))
        if answers:
            for tool, args in ASKED:
                lines.append(f'     ANSWER {tool} {args["id"].split("::")[-1]}: ' + call(d, tool, short=False, **args)[:1900])

    look('new index', full and case == 'moved')
    if case == 'moved':
        changed = move_class(d.repo, HELPER, MOVED, 'src', 'App', d.git)
        d.settle(12)
        look(f'the class file moved with git mv, imports adjusted in {len(changed) - 1} files', full)
    elif case == 'deleted':
        (d.repo / HELPER).unlink()
        d.settle(12)
        look('the class file deleted', full)
    else:
        d.git('checkout', '-q', 'two')
        d.settle(12)
        look('on the other branch')
        d.git('checkout', '-q', 'one')
        d.settle(12)
        look('back on the first branch', full)
    if remedy == 'index_repository':
        call(d, 'index_repository', path=str(d.repo))
    elif remedy == 'restart':
        restart(d)
    elif remedy == 'save of Runner1':
        file = d.repo / 'src/Run/Runner1.php'
        file.write_text(file.read_text().replace('\n    public function run(', MORE + '\n    public function run('))
    elif remedy == 'commit':
        d.git('add', '-A')
        d.git('commit', '-q', '--allow-empty', '-m', 'next')
    else:
        for i in range(N):
            (d.repo / f'src/Run/Runner{i}.php').write_text(runner(i, helper=False))
    d.settle(12)
    look(f'then only: {remedy}')
    d.stop()
    return lines


def guarded(do):
    def run(job):
        try:
            return do(job)
        except (Exception, SystemExit):
            return [f'RESULT BAD {job[1][:2]}: ' + traceback.format_exc()[-900:]]
    return run


def small(versions):
    jobs = [(case, remedy, v) for case in ('moved', 'deleted', 'switched') for remedy in ('index_repository', 'restart', 'save of Runner1', 'commit') + (('the callers saved without the class',) if case == 'deleted' else ()) for v in versions]
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        for lines in pool.map(guarded(small_one), enumerate(jobs)):
            for line in lines:
                say(line)


# ---------------------------------------------------------------- the real project
SRC, BASE = 'src/Composer', 'Composer'
REAL = [('moved', f'{SRC}/Cache.php', f'{SRC}/Storage/Cache.php'), ('moved', f'{SRC}/Util/ProcessExecutor.php', f'{SRC}/Process/ProcessExecutor.php'),
        ('moved', f'{SRC}/EventDispatcher/Event.php', f'{SRC}/Event/Event.php'), ('deleted', f'{SRC}/Cache.php', None),
        ('switched', f'{SRC}/Util/ProcessExecutor.php', f'{SRC}/Process/ProcessExecutor.php'), ('moved', f'{SRC}/Util/Loop.php', f'{SRC}/Async/Loop.php')]


def pairs(links):
    return {(a, b): (l, o) for (a, b, k, f, l), o in links.items() if k == 'calls' and 'unresolved' not in b and b.startswith('repo/')}


def real_one(root, versions, files, n, kind, old, new):
    began = time.time()
    root.mkdir(parents=True)
    trees = [('one', files)]
    if kind == 'switched':
        plan = root / 'plan'
        shutil.copytree(files, plan)
        move_class(plan, old, new, SRC, BASE, lambda *a: os.replace(plan / a[1], plan / a[2]))
        trees.append(('two', plan))

    def live(i):
        d = languages.Daemon(root / f'live{i}', versions[i][1], 7300 + n * 20 + i * 4, trees)
        count = 0
        if kind == 'moved':
            count = len(move_class(d.repo, old, new, SRC, BASE, d.git)) - 1
        elif kind == 'deleted':
            (d.repo / old).unlink()
        else:
            d.git('checkout', '-q', 'two')
            d.settle(15)
            d.git('checkout', '-q', 'one')
        d.settle(15)
        return d, count

    def fresh(i):
        d = languages.Daemon(root / f'fresh{i}', versions[i][1], 7308 + n * 20 + i * 4, [('one', after)])
        found = pairs(d.links())
        d.stop()
        return found
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        daemons = list(pool.map(live, (0, 1)))
        after = root / 'after'
        shutil.copytree(daemons[0][0].repo, after, ignore=shutil.ignore_patterns('.git'))
        now = [pairs(d.links()) for d, _ in daemons]
        new_index = list(pool.map(fresh, (0, 1)))
    d_old, d_new = daemons[0][0], daemons[1][0]
    what = f'{kind} {old.split("/")[-1]}'
    moved = tuple(f'repo/{f}::' for f in (old, new) if f)
    line_of = {}

    def text(a, l):
        file = a.split('::')[0].removeprefix('repo/')
        if file not in line_of:
            p = after / file
            line_of[file] = p.read_text(errors='replace').split('\n') if p.is_file() else []
        return line_of[file][l - 1].strip() if 0 < l <= len(line_of[file]) else ''

    def plain(pair, l):
        leaf, line = pair[1].split('.')[-1], text(pair[0], l)
        return f'{leaf}(' in line and f'->{leaf}' not in line and f'::{leaf}' not in line
    say(f'RESULT real | {what} | imports adjusted in {daemons[0][1]} files | calls as pairs of caller and target, compared with the own new index: ' + '; '.join(
        f'{versions[i][0]} new index {len(new_index[i])}, now {len(now[i])}, missing {len(new_index[i].keys() - now[i].keys())}, too many {len(now[i].keys() - new_index[i].keys())}' for i in (0, 1)))
    only = {'v0.64.14': {p: now[0][p] for p in new_index[1].keys() & now[0].keys() - now[1].keys()}, 'tested': {p: now[1][p] for p in new_index[0].keys() & now[1].keys() - now[0].keys()}}
    for who, found in only.items():
        say(f'   as in the new index and only with {who}: {len(found)} calls from {len({a.split("::")[0] for a, _ in found})} files; to the class itself {sum(b.startswith(moved) for _, b in found)}; '
            f'by certainty {dict(C(o or "guess" for _, o in found.values()))}; a plain function call in the source, so wrong: {sum(plain(p, l) for p, (l, _) in found.items())}')
    # what the tools list
    shown = {}
    targets = [b for b, _ in C(b for found in only.values() for _, b in found if not b.startswith(moved)).most_common(120)]
    cut = C()
    for i, d in enumerate((d_old, d_new)):
        for b in targets:
            for tool, args in (('find_usages', dict(id=b, limit=0)), ('get_callers', dict(id=b, limit=2000, depth=1))):
                shown[i, tool, b] = answer = call(d, tool, **args)
                cut[versions[i][0], tool] += '"truncated":true' in answer.replace(' ', '')
    has = lambda i, tool, p: f'"{p[0]}"' in shown[i, tool, p[1]]
    common = [p for p in now[0].keys() & now[1].keys() & new_index[0].keys() & new_index[1].keys() if p[1] in set(targets)]
    for tool in ('find_usages', 'get_callers'):
        say(f'   {tool}, {len(targets)} methods of unchanged classes: control, calls that both have and that are listed: v0.64.14 {sum(has(0, tool, p) for p in common)}, tested {sum(has(1, tool, p) for p in common)} of {len(common)}; cut answers {cut["v0.64.14", tool]}, {cut["tested", tool]}')
        for who, found in only.items():
            asked = [p for p in found if p[1] in set(targets)]
            a, b = [p for p in asked if has(0, tool, p) and not has(1, tool, p)], [p for p in asked if has(1, tool, p) and not has(0, tool, p)]
            say(f'RESULT real | {what} | {tool} | of the {len(asked)} calls that only the store of {who} has: listed only by v0.64.14 {len(a)} (plain function calls, so wrong: {sum(plain(p, found[p][0]) for p in a)}), only by tested {len(b)}, by both {sum(has(0, tool, p) and has(1, tool, p) for p in asked)}, by neither {sum(not has(0, tool, p) and not has(1, tool, p) for p in asked)}')
            for title, some in (('only v0.64.14 lists', a), ('only tested lists', b)):
                for p in random.Random(7).sample(sorted(some), min(12, len(some))) if tool == 'find_usages' else []:
                    say(f'       {title}: {p[0].split("::")[-1]} {p[0].split("::")[0].split("/")[-1]}:{found[p][0]} -> {p[1].split("::")[-1]} [{found[p][1] or "guess"}] | {text(p[0], found[p][0])[:130]}')
    for b in targets[:2]:
        for i, d in enumerate((d_old, d_new)):
            say(f'     ANSWER {versions[i][0]} find_usages {b.split("::")[-1]}: ' + call(d, 'find_usages', short=False, id=b, limit=3)[:1500])
    lost = set(only['v0.64.14'])
    for step, do in (('a restart', lambda d: restart(d)), ('index_repository after that', lambda d: call(d, 'index_repository', path=str(d.repo)))):
        for i, d in enumerate((d_old, d_new)):
            do(d)
            d.settle(15)
            here = pairs(d.links())
            say(f'RESULT real | {what} | {versions[i][0]} after {step}: missing {len(new_index[i].keys() - here.keys())}, too many {len(here.keys() - new_index[i].keys())}' + (f'; of the {len(lost)} calls above {len(lost & here.keys())} are back' if i else ''))
    d_old.stop()
    d_new.stop()
    say(f'   {what}: {time.time() - began:.0f} s')


def real(versions, files):
    for n, (kind, old, new) in enumerate(REAL):
        if not (files / old).is_file():
            say(f'RESULT BAD {old} does not exist')
            continue
        try:
            real_one(P(sys.argv[2]) / f'real{n}', versions, files, n, kind, old, new)
        except (Exception, SystemExit):
            say(f'RESULT BAD {kind} {old}: ' + traceback.format_exc()[-1200:])


if __name__ == '__main__':
    named = [tuple(v.split('=', 1)) for v in sys.argv[3].split(',')]
    small(named) if sys.argv[1] == 'small' else real(named, P(sys.argv[4]))
    say(f'RESULT {sys.argv[1]} complete')
PY
cat > "$work/certain.py" <<'PY'
"""PHP, composer: after one moved class, which calls with a certain link does only v0.64.14 keep? Every row at these places, before the move, after it and in a
new index, and whether the calling file had a link into the moved class file. With the word "order": is the moved file's deletion handled alone or with the saves?"""
import collections, concurrent.futures, os, pathlib, shutil, sys, time, traceback
import languages
from cause import stored
from links import say
from onephp import BASE, SRC, move_class, pairs
P = pathlib.Path
C = collections.Counter
CASES = [(f'{SRC}/Util/Loop.php', f'{SRC}/Async/Loop.php'), (f'{SRC}/EventDispatcher/Event.php', f'{SRC}/Event/Event.php')]


def brief(r):
    return f'{r["kind"]} -> {r["to_id"]} ' + ' '.join(f'{k}={str(v)[:300]!r}' for k, v in sorted(r.items()) if v not in (None, '', 0) and k not in ('kind', 'to_id', 'from_id', 'line', 'file_path'))


def rows(d, file):
    """{(calling symbol, line): rows}"""
    out = collections.defaultdict(list)
    for r in stored(d, 'repo/' + file):
        out[str(r['from_id']), r['line'] or 0].append(brief(r))
    return out


def one(root, versions, files, n, old, new, order):
    root.mkdir(parents=True)
    into = f'repo/{old}::', f'repo/{old}'

    def live(i):
        d = languages.Daemon(root / f'live{i}', versions[i][1], 7400 + n * 20 + i * 4, [('one', files)])
        first = d.links()
        sources = sorted({a.split('::')[0] for (a, b, k, f, l) in first if b.startswith(into)} - {f'repo/{old}'})
        before = {f.removeprefix('repo/'): rows(d, f.removeprefix('repo/')) for f in sorted({a.split('::')[0] for (a, b, k, f, l) in first if k == 'calls'}) if (d.repo / f.removeprefix('repo/')).is_file()}
        changed = []
        if order == 'together':
            changed = move_class(d.repo, old, new, SRC, BASE, d.git)
        else:
            plan = root / f'plan{i}'
            shutil.copytree(files, plan)
            changed = move_class(plan, old, new, SRC, BASE, lambda *a: os.replace(plan / a[1], plan / a[2]))

            def saves():
                for c in changed:
                    (d.repo / c).parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(plan / c, d.repo / c)
            steps = [(d.repo / old).unlink, saves] if order == 'deletion first' else [saves, (d.repo / old).unlink]
            steps[0]()
            d.settle(12)
            steps[1]()
        d.settle(15)
        return d, first, sources, before, changed

    def fresh(i):
        d = languages.Daemon(root / f'fresh{i}', versions[i][1], 7408 + n * 20 + i * 4, [('one', after)])
        return d, d.links()
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        L = list(pool.map(live, (0, 1)))
        after = root / 'after'
        shutil.copytree(L[0][0].repo, after, ignore=shutil.ignore_patterns('.git'))
        F = list(pool.map(fresh, (0, 1)))
    now, new_index = [pairs(x[0].links()) for x in L], [pairs(x[1]) for x in F]
    what = f'moved {old.split("/")[-1]}, {order}'
    say(f'RESULT certain | {what} | missing {len(new_index[0].keys() - now[0].keys())} | {len(new_index[1].keys() - now[1].keys())}, too many {len(now[0].keys() - new_index[0].keys())} | {len(now[1].keys() - new_index[1].keys())} (v0.64.14 | tested)')
    for i in (0, 1):
        gone = {a.split('::')[0] for a, _ in new_index[i].keys() - now[i].keys()}
        had = set(L[i][2])
        saved = {f'repo/{c}' for c in L[i][4]}
        kept = {f for f in had if f.removeprefix('repo/') in L[i][3]} - gone
        say(f'   {versions[i][0]}: files with missing calls {len(gone)}: with a link into the moved file before the move {len(gone & had)}, without {len(gone - had)}; adjusted by the move {len(gone & saved)}, not adjusted {len(gone - saved)}; '
            f'files that had such a link and miss nothing {len(kept)} (adjusted {len(kept & saved)}); all files with such a link {len(had)}')
        by = C(('had a link' if a.split('::')[0] in had else 'no link', 'adjusted' if a.split('::')[0] in saved else 'not adjusted') for a, _ in new_index[i].keys() - now[i].keys())
        say(f'      missing calls by calling file: {dict(by)}; without a link before: {sorted(x.removeprefix("repo/") for x in gone - had)[:12]}')
    keep = {p: now[0][p] for p in new_index[1].keys() & now[0].keys() - now[1].keys()}
    say(f'   only v0.64.14 keeps {len(keep)}: {dict(C(o or "guess" for _, o in keep.values()))}')
    text = {}
    for (a, b), (l, o) in sorted(keep.items()):
        if not o:
            continue
        file = a.split('::')[0].removeprefix('repo/')
        lines = text.setdefault(file, (after / file).read_text(errors='replace').split('\n'))
        say(f'RESULT certain | {what} | {a} line {l} -> {b} [{o}] | {lines[l - 1].strip()[:160]} | the calling file had a link into the moved file: v0.64.14 {"repo/" + file in L[0][2]}, tested {"repo/" + file in L[1][2]}; adjusted by the move: {file in L[0][4]}')
        leaf = b.split('.')[-1]
        for i in (0, 1):
            shift = []
            for (s, ln), found in sorted(L[i][3].get(file, {}).items()):
                if s == a:
                    shift += [f'line {ln}: {x}' for x in found if x.split(' ')[0] in ('calls', 'instantiates', 'references') and (leaf in x.split(' ')[2] or b.split('::')[-1].split('.')[0] in x.split(' ')[2])]
            say(f'     {versions[i][0]} before the move: ' + (' || '.join(shift)[:900] or 'nothing'))
            for title, d in (('after the move', L[i][0]), ('new index', F[i][0])):
                found = [f'{x}' for (s, ln), xs in sorted(rows(d, file).items()) if s == a and ln == l for x in xs if x.split(' ')[0] in ('calls', 'instantiates', 'references')]
                say(f'     {versions[i][0]} {title}: ' + (' || '.join(found)[:1100] or 'nothing'))
    for x in L + F:
        x[0].stop()


if __name__ == '__main__':
    versions = [tuple(v.split('=', 1)) for v in sys.argv[2].split(',')]
    orders = ('deletion first', 'saves first') if sys.argv[4:] == ['order'] else ('together',)
    for n, ((old, new), order) in enumerate([(c, o) for c in CASES for o in orders]):
        try:
            began = time.time()
            one(P(sys.argv[1]) / f'c{n}', versions, P(sys.argv[3]), n, old, new, order)
            say(f'   {time.time() - began:.0f} s')
        except (Exception, SystemExit):
            say(f'RESULT BAD {old} {order}: ' + traceback.format_exc()[-1200:])
    say('RESULT complete')
PY
cat > "$work/rustopen.py" <<'PY'
"""Rust: calls that are open because their function came later. Which save of the calling file brings them back?"""
import collections, concurrent.futures, json, pathlib, sys, time, traceback
import languages, laterdecl
from deleted import tree
from onephp import call
P = pathlib.Path
say = laterdecl.say
OTHERS, _, CALLER_OLD, CALLER_NEW, DECL, DECL_OLD, DECL_NEW, FORMS = laterdecl.CASES['rust']
USERS = ['src/user0.rs', 'src/user1.rs', 'src/user2.rs']
FILES = {**OTHERS, 'src/lib.rs': 'pub mod builder;\n' + ''.join(f'pub mod user{i};\n' for i in range(3))}
MORE = '\npub fn added() -> u8 {\n    2\n}\n'
FIRST = 'pub fn before() -> u8 {'
# what changes, and in which of the calling files
WAYS = {
    'comment at the end': (lambda s: s + '\n// again\n', 1),
    'new function at the end': (lambda s: s + MORE, 1),
    'comment above the callers': (lambda s: s.replace(FIRST, '// again\n' + FIRST), 1),
    'new function above the callers': (lambda s: s.replace(FIRST, MORE.lstrip() + '\n' + FIRST), 1),
    'change inside the calling functions': (lambda s: s.replace(';\n}', ';\n    let _again = 1;\n}'), 1),
    'new function in all calling files at once': (lambda s: s + MORE, 3),
}


def one(root, label, binary, port, cause, way):
    root.mkdir(parents=True)
    late = cause == 'function came later'
    d = languages.Daemon(root / 'saves', binary, port, [('one', tree(root / 'files', {**FILES, **{u: CALLER_OLD if late else CALLER_NEW for u in USERS}, DECL: DECL_OLD if late else DECL_NEW}))])

    def look(step):
        links = d.links()
        out = []
        for i, u in enumerate(USERS):
            here = {form: [o or 'guess' for (x, y, k, f, l), o in links.items() if k == 'calls' and x == f'repo/{u}::{user}' and y == f'repo/{DECL}::{symbol}'] for form, (symbol, user) in FORMS.items()}
            out.append([f for f, o in here.items() if o])
            say(f'  open | {cause} | {way} | {label} | {step} | user{i}: {here}')
        listed = {}
        for form, (symbol, user) in FORMS.items():
            a = json.loads(call(d, 'find_usages', id=f'repo/{DECL}::{symbol}'))
            listed[form] = (len({(e.get('from')) for e in a.get('edges') or []}), a.get('name_only_candidates'))
        say(f'  open | {cause} | {way} | {label} | {step} | callers in find_usages (name_only): {listed}')
        return out

    if late:
        for u in USERS:
            (d.repo / u).write_text(CALLER_NEW)
        time.sleep(15)
        (d.repo / DECL).write_text(DECL_NEW)
    else:
        assert all(len(x) == len(FORMS) for x in look('new index')), 'the calls are not linked at the start'
        (d.repo / DECL).unlink()
        d.settle(8)
        (d.repo / DECL).write_text(DECL_NEW)
    d.settle(10)
    before = look('calls are open')
    change, files = WAYS[way]
    assert change(CALLER_NEW) != CALLER_NEW
    for u in USERS[:files]:
        (d.repo / u).write_text(change(CALLER_NEW))
    d.settle(10)
    after = look('saved')
    call(d, 'index_repository', path=str(d.repo))
    d.settle(8)
    fresh = look('index_repository')
    d.stop()
    return before, after, fresh, files


if __name__ == '__main__':
    root, versions = P(sys.argv[1]), [tuple(v.split('=', 1)) for v in sys.argv[2].split(',')]
    root.mkdir(parents=True)

    def job(n, label, binary, cause, way):
        try:
            before, after, fresh, files = one(root / f'w{n}', label, binary, 7710 + n * 4, cause, way)
        except (Exception, SystemExit):
            return f'RESULT BAD {label} {cause} {way}: ' + traceback.format_exc()[-900:]
        n = lambda state, users: sum(len(state[u]) for u in users)
        saved, rest = range(files), range(files, 3)
        lost = sorted({f for u in saved for f in FORMS if f not in after[u]})
        return (f'RESULT open | {cause} | {way} | {label} | in the saved files, of {len(FORMS) * files} calls: open state {n(before, saved)} linked, after the save {n(after, saved)}, index_repository {n(fresh, saved)}'
                f' | in the other files, of {len(FORMS) * len(rest)}: {n(before, rest)}, {n(after, rest)}, {n(fresh, rest)} | still open in the saved files: {lost}')
    jobs = [(label, binary, cause, way) for cause in ('function came later', 'file deleted and put back') for way in WAYS for label, binary in versions]
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        for line in list(pool.map(lambda x: job(x[0], *x[1]), enumerate(jobs))):
            say(line)
    say('RESULT complete')
PY
cat > "$work/laterdecl.py" <<'PY'
"""A file is saved with calls to something that does not exist yet; 15 seconds later the file that declares it is saved. Are the callers listed then?"""
import collections, concurrent.futures, json, pathlib, sys, time, traceback
import languages
from deleted import tree
from onephp import call
P = pathlib.Path
C = collections.Counter


def say(*text):   # one write, because several versions run at the same time
    sys.stdout.write(' '.join(map(str, text)) + '\n')
    sys.stdout.flush()


# language: other files, calling file before and after, declaring file before and after, and per form of call the ID of what is called and the calling function
CASES = {
    'rust': ({'Cargo.toml': '[package]\nname = "small"\nversion = "0.1.0"\nedition = "2021"\n', 'src/lib.rs': 'pub mod builder;\npub mod caller;\n'},
             'src/caller.rs', 'use crate::builder;\n\npub fn before() -> u8 {\n    1\n}\n',
             'use crate::builder;\nuse crate::builder::{bare_helper, Pool};\n\npub fn before() -> u8 {\n    1\n}\n\npub fn use_path() {\n    builder::helper();\n}\n\npub fn use_type() {\n    Pool::start();\n}\n\npub fn use_bare() {\n    bare_helper();\n}\n\npub fn use_method(p: &Pool) {\n    p.stop();\n}\n',
             'src/builder.rs', 'pub struct Pool;\n\npub fn other() -> u8 {\n    1\n}\n',
             'pub struct Pool;\n\nimpl Pool {\n    pub fn start() -> Pool {\n        Pool\n    }\n\n    pub fn stop(&self) {}\n}\n\npub fn other() -> u8 {\n    1\n}\n\npub fn helper() -> u8 {\n    1\n}\n\npub fn bare_helper() -> u8 {\n    1\n}\n',
             {'path': ('helper', 'use_path'), 'type': ('Pool.start', 'use_type'), 'bare': ('bare_helper', 'use_bare'), 'method': ('Pool.stop', 'use_method')}),
    'go': ({'go.mod': 'module example.com/later\n\ngo 1.22\n', 'main.go': 'package main\n\nfunc main() {}\n', 'near.go': 'package main\n\nfunc near() int { return 1 }\n'},
           'caller.go', 'package main\n\nfunc before() int { return 1 }\n',
           'package main\n\nimport "example.com/later/builder"\n\nfunc before() int { return 1 }\n\nfunc usePath() { builder.Helper() }\n\nfunc useMethod(p *builder.Pool) { p.Stop() }\n\nfunc useValue() {\n\tp := builder.NewPool()\n\tp.Drain()\n}\n',
           'builder/builder.go', 'package builder\n\ntype Pool struct{}\n\nfunc NewPool() *Pool { return &Pool{} }\n',
           'package builder\n\ntype Pool struct{}\n\nfunc NewPool() *Pool { return &Pool{} }\n\nfunc (p *Pool) Stop() {}\n\nfunc (p *Pool) Drain() {}\n\nfunc Helper() int { return 1 }\n',
           {'path': ('Helper', 'usePath'), 'method': ('Pool.Stop', 'useMethod'), 'method on a result': ('Pool.Drain', 'useValue')}),
    'go same package': ({'go.mod': 'module example.com/later\n\ngo 1.22\n', 'main.go': 'package main\n\nfunc main() {}\n'},
                        'caller.go', 'package main\n\nfunc before() int { return 1 }\n', 'package main\n\nfunc before() int { return 1 }\n\nfunc useBare() { bareHelper() }\n\nfunc useMethod(p *Pool) { p.Stop() }\n',
                        'builder.go', 'package main\n\ntype Pool struct{}\n', 'package main\n\ntype Pool struct{}\n\nfunc (p *Pool) Stop() {}\n\nfunc bareHelper() int { return 1 }\n',
                        {'bare': ('bareHelper', 'useBare'), 'method': ('Pool.Stop', 'useMethod')}),
    'python': ({}, 'caller.py', 'import builder\n\n\ndef before():\n    return 1\n',
               'import builder\nfrom builder import Pool, bare_helper\n\n\ndef before():\n    return 1\n\n\ndef use_path():\n    builder.helper()\n\n\ndef use_type():\n    Pool.start()\n\n\ndef use_bare():\n    bare_helper()\n\n\ndef use_method(p: Pool):\n    p.stop()\n',
               'builder.py', 'class Pool:\n    pass\n\n\ndef other():\n    return 1\n',
               'class Pool:\n    @staticmethod\n    def start():\n        return Pool()\n\n    def stop(self):\n        return 1\n\n\ndef other():\n    return 1\n\n\ndef helper():\n    return 1\n\n\ndef bare_helper():\n    return 1\n',
               {'path': ('helper', 'use_path'), 'type': ('Pool.start', 'use_type'), 'bare': ('bare_helper', 'use_bare'), 'method': ('Pool.stop', 'use_method')}),
    'typescript': ({'package.json': '{"name": "small", "version": "1.0.0"}\n', 'tsconfig.json': '{"compilerOptions": {"strict": true, "module": "esnext", "target": "es2020"}, "include": ["src"]}\n'},
                   'src/caller.ts', 'export function before(): number {\n  return 1;\n}\n',
                   'import * as builder from "./builder";\nimport { bareHelper, Pool } from "./builder";\n\nexport function before(): number {\n  return 1;\n}\n\nexport function usePath(): void {\n  builder.helper();\n}\n\nexport function useType(): void {\n  Pool.start();\n}\n\nexport function useBare(): void {\n  bareHelper();\n}\n\nexport function useMethod(p: Pool): void {\n  p.stop();\n}\n',
                   'src/builder.ts', 'export class Pool {}\n\nexport function other(): number {\n  return 1;\n}\n',
                   'export class Pool {\n  static start(): Pool {\n    return new Pool();\n  }\n\n  stop(): void {}\n}\n\nexport function other(): number {\n  return 1;\n}\n\nexport function helper(): number {\n  return 1;\n}\n\nexport function bareHelper(): number {\n  return 1;\n}\n',
                   {'path': ('helper', 'usePath'), 'type': ('Pool.start', 'useType'), 'bare': ('bareHelper', 'useBare'), 'method': ('Pool.stop', 'useMethod')}),
    'java': ({}, 'src/app/run/Caller.java', 'package app.run;\n\npublic class Caller {\n    int before() {\n        return 1;\n    }\n}\n',
             'package app.run;\n\nimport app.io.Builder;\nimport app.io.Pool;\nimport static app.io.Builder.bareHelper;\n\npublic class Caller {\n    int before() {\n        return 1;\n    }\n\n    void useType() {\n        Builder.helper();\n    }\n\n    void useBare() {\n        bareHelper();\n    }\n\n    void useMethod(Builder p) {\n        p.stop();\n    }\n}\n',
             'src/app/io/Builder.java', 'package app.io;\n\npublic class Builder {\n    public int other() {\n        return 1;\n    }\n}\n',
             'package app.io;\n\npublic class Builder {\n    public int other() {\n        return 1;\n    }\n\n    public static int helper() {\n        return 1;\n    }\n\n    public static int bareHelper() {\n        return 1;\n    }\n\n    public void stop() {\n    }\n}\n',
             {'type': ('Builder.helper', 'useType'), 'bare': ('Builder.bareHelper', 'useBare'), 'method': ('Builder.stop', 'useMethod')}),
    'csharp': ({}, 'src/Caller.cs', 'namespace App.Run;\n\npublic class Caller\n{\n    public int Before() { return 1; }\n}\n',
               'using App.Io;\nusing static App.Io.Builder;\n\nnamespace App.Run;\n\npublic class Caller\n{\n    public int Before() { return 1; }\n\n    public void UseType()\n    {\n        Builder.Helper();\n    }\n\n    public void UseBare()\n    {\n        BareHelper();\n    }\n\n    public void UseMethod(Builder p)\n    {\n        p.Stop();\n    }\n}\n',
               'src/Builder.cs', 'namespace App.Io;\n\npublic class Builder\n{\n    public int Other() { return 1; }\n}\n',
               'namespace App.Io;\n\npublic class Builder\n{\n    public int Other() { return 1; }\n\n    public static int Helper() { return 1; }\n\n    public static int BareHelper() { return 1; }\n\n    public void Stop() { }\n}\n',
               {'type': ('Builder.Helper', 'UseType'), 'bare': ('Builder.BareHelper', 'UseBare'), 'method': ('Builder.Stop', 'UseMethod')}),
}


def one(root, label, binary, port, language, order):
    others, caller, caller_old, caller_new, decl, decl_old, decl_new, forms = CASES[language]
    root.mkdir(parents=True)
    d = languages.Daemon(root / 'saves', binary, port, [('one', tree(root / 'files', {**others, caller: caller_old, decl: decl_old}))])

    def look(step):
        links = d.links()
        for form, (symbol, user) in forms.items():
            target = f'repo/{decl}::{symbol}'
            listed = lambda a: sorted({e['from'].split('::')[-1].split('.')[-1] for e in a.get('edges') or [] if e.get('kind') in (None, 'calls')})
            answers = []
            for tool, more in (('find_usages', {}), ('get_callers', {}), ('find_usages', {'min_tier': 'text_matched'})):
                a = json.loads(call(d, tool, id=target, **more))
                answers.append((listed(a), a.get('name_only_candidates'), a.get('heuristic_suppressed'), a.get('error')))
            mark = [o or 'guess' for (x, y, k, f, l), o in links.items() if y == target and k == 'calls' and f == f'repo/{caller}']
            now = sorted({y.replace('repo/', '', 1) for (x, y, k, f, l) in links if k == 'calls' and x.split('::')[-1].split('.')[-1] == user})
            (u, un, us, e1), (c, cn, cs, e2), (w, wn, ws, e3) = answers
            verdict = 'listed' if user in u and user in c else 'only with weak matches' if user in w else 'NOT LISTED'
            say(f'RULE later | {language} | {order} | {label} | {step} | {form}: {verdict} | find_usages {u} name_only {un} suppressed {us}; get_callers {c} name_only {cn} suppressed {cs}; weak matches {w}; store {mark or now}' + (f' ERROR {e1 or e2 or e3}' if e1 or e2 or e3 else ''))
            results[language, order, step, form, label] = verdict
    save = {'caller': lambda: (d.repo / caller).write_text(caller_new), 'declaration': lambda: (d.repo / decl).write_text(decl_new)}
    first, second = ('caller', 'declaration') if order == 'caller first' else ('declaration', 'caller')
    save[first]()
    time.sleep(15)
    save[second]()
    d.settle(10)
    look('after both saves')
    (d.repo / caller).write_text(caller_new + ('\n# again\n' if language == 'python' else '\n// again\n'))
    d.settle(8)
    look('caller saved again')
    call(d, 'index_repository', path=str(d.repo))
    d.settle(8)
    look('index_repository')
    d.stop()


if __name__ == '__main__':
    root, versions = P(sys.argv[1]), [tuple(v.split('=', 1)) for v in sys.argv[2].split(',')]
    root.mkdir(parents=True)
    results = {}

    def job(n, label, binary, language, order):
        try:
            one(root / f'l{n}', label, binary, 7710 + n * 4, language, order)
        except (Exception, SystemExit):
            say(f'RESULT BAD {language} {order} {label}: ' + traceback.format_exc()[-900:])
    jobs = [(label, binary, language, order) for order in [{'1': 'caller first', '2': 'declaration first'}[sys.argv[3]]] for language in CASES for label, binary in versions]
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        list(pool.map(lambda x: job(x[0], *x[1]), enumerate(jobs)))
    names = [v[0] for v in versions]
    for language, order, step, form in dict.fromkeys(k[:4] for k in sorted(results)):
        say(f'RESULT later | {language} | {order} | {step} | {form} | ' + ' | '.join(f'{n}: {results.get((language, order, step, form, n))}' for n in names))
    say('RESULT complete')
PY
cat > "$work/rustsig2.py" <<'PY'
"""Rust: the signature of a function changes in one save. Do the tools still list its callers in the other, unchanged files? What brings them back?"""
import collections, concurrent.futures, json, pathlib, sys, traceback
import languages
from deleted import restart, tree
from onephp import call
P = pathlib.Path


def say(*text):   # one write, because two versions run at the same time
    sys.stdout.write(' '.join(map(str, text)) + '\n')
    sys.stdout.flush()


C = collections.Counter
BUILD = '''use crate::config::Config;

pub struct Builder {
    size: usize,
}

impl Builder {
    pub fn new_current() -> Builder {
        Builder { size: 1 }
    }

    pub fn new() -> Builder {
        Builder { size: 2 }
    }

    pub fn with_size(mut self, size: usize) -> Builder {
        self.size = size;
        self
    }

    pub fn finish(self) -> Config {
        Config { size: self.size }
    }
}

pub fn start_all(size: usize) -> usize {
    size + 1
}
'''
CONFIG = 'pub struct Config {\n    pub size: usize,\n}\n\nimpl Config {\n    pub fn new() -> Config {\n        Config { size: 0 }\n    }\n}\n'
USER = lambda i: (f'use crate::build::{{start_all, Builder}};\n\npub fn user{i}() -> usize {{\n    let b = Builder::new_current();\n    let c = Builder::new().with_size({i}).finish();\n    b.with_size(3).finish().size + c.size + start_all({i})\n}}\n' if i % 2 else
                  f'use crate::build;\n\npub fn user{i}() -> usize {{\n    let b = build::Builder::new_current();\n    let c = crate::build::Builder::new().with_size({i}).finish();\n    b.with_size(3).finish().size + c.size + build::start_all({i})\n}}\n')
FILES = {'Cargo.toml': '[package]\nname = "small"\nversion = "0.1.0"\nedition = "2021"\n', 'src/lib.rs': 'pub mod build;\npub mod config;\n' + ''.join(f'pub mod user{i};\n' for i in range(4)),
         'src/build.rs': BUILD, 'src/config.rs': CONFIG, **{f'src/user{i}.rs': USER(i) for i in range(4)}}
NAMES = {'Builder::new_current': 'Builder.new_current', 'Builder::new': 'Builder.new', 'with_size': 'Builder.with_size', 'start_all': 'start_all'}
EDITS = {
    'only the body': [('Builder { size: 1 }', 'Builder { size: 7 }'), ('Builder { size: 2 }', 'Builder { size: 8 }'), ('self.size = size;', 'self.size = size + 1;'), ('size + 1\n', 'size + 2\n')],
    'another result type': [('new_current() -> Builder', 'new_current() -> Self'), ('new() -> Builder', 'new() -> Self'), ('size: usize) -> Builder', 'size: usize) -> Self'), ('start_all(size: usize) -> usize', 'start_all(size: usize) -> u64')],
    'one more parameter': [('new_current()', 'new_current(name: &str)'), ('new()', 'new(name: &str)'), ('mut self, size: usize', 'mut self, size: usize, name: &str'), ('start_all(size: usize', 'start_all(size: usize, name: &str')],
}


def small(root, label, binary, port, edit, remedies):
    root.mkdir(parents=True)
    d = languages.Daemon(root / 'saves', binary, port, [('one', tree(root / 'files', FILES))])

    def look(step, raw=False):
        parts, bad = [], []
        for title, sym in NAMES.items():
            a = json.loads(call(d, 'find_usages', id=f'repo/src/build.rs::{sym}'))
            c = json.loads(call(d, 'get_callers', id=f'repo/src/build.rs::{sym}'))
            users, callers = {e['from'] for e in a.get('edges') or [] if '/user' in e['from']}, {e['from'] for e in c.get('edges') or [] if '/user' in e['from']}
            tiers = dict(C(e.get('origin') or e.get('tier') or '?' for e in a.get('edges') or [] if e.get('kind') == 'calls'))
            parts.append(f'{title}: usages {len({e["from"] for e in a.get("edges") or [] if "/user" in e["from"]})} {tiers} name_only {a.get("name_only_candidates")}, callers {len({e["from"] for e in c.get("edges") or [] if "/user" in e["from"]})}')
            if len(users) != 4 or len(callers) != 4 or set(tiers) - {'ast_resolved', 'ast_inferred', 'lsp_resolved'}:
                bad.append(f'{title} {len(users)}/{len(callers)} {tiers}')
            if step == 'after the save' and title == 'Builder::new_current':
                say(f'     get_callers {label} {edit}: ' + json.dumps({k: v for k, v in c.items() if k not in ('nodes', 'edges')})[:400])
            if raw and title == 'Builder::new_current':
                say(f'     ANSWER {label} {edit}: ' + json.dumps({k: v for k, v in a.items() if k != 'nodes'})[:900])
        say(f'  small | {edit} | {label} | {step}: ' + '; '.join(parts))
        say(f'RULE small | {edit} | {label} | {step}: ' + ('4 of 4 everywhere, all certain' if not bad else 'NOT fulfilled: ' + '; '.join(bad)))
    look('index')
    f, text = d.repo / 'src/build.rs', BUILD
    for a, b in EDITS[edit]:
        assert text.count(a) == 1, (a, text.count(a))
        text = text.replace(a, b)
    f.write_text(text)
    d.settle(10)
    look('after the save', True)
    for remedy in remedies:
        if remedy == 'undone':
            f.write_text(BUILD)
        elif remedy == 'user1 saved':
            u = d.repo / 'src/user1.rs'
            u.write_text(u.read_text() + '\n// again\n')
        elif remedy == 'restart':
            restart(d)
        elif remedy == 'commit':
            d.git('add', '-A')
            d.git('commit', '-q', '-m', 'next')
        else:
            call(d, 'index_repository', path=str(d.repo))
        d.settle(10)
        look(remedy)
    d.stop()


BUILDER, HANDLE = 'tokio/src/runtime/builder.rs', 'tokio/src/runtime/handle.rs'
# name: file, symbol, the declaration, its result type written differently, one more parameter
SPOTS = {
    'Builder::new_current_thread': (BUILDER, 'Builder.new_current_thread', 'pub fn new_current_thread() -> Builder {', 'pub fn new_current_thread() -> Self {', 'pub fn new_current_thread(name: &str) -> Builder {'),
    'enable_all': (BUILDER, 'Builder.enable_all', 'pub fn enable_all(&mut self) -> &mut Self {', 'pub fn enable_all(&mut self) -> &mut Builder {', 'pub fn enable_all(&mut self, name: &str) -> &mut Self {'),
    'Handle::current': (HANDLE, 'Handle.current', 'pub fn current() -> Self {', 'pub fn current() -> Handle {', 'pub fn current(name: &str) -> Self {'),
}


def real(root, versions, files):
    def live(i):
        label, binary = versions[i]
        d = languages.Daemon(root / f'real{i}', binary, 7900 + i * 4, [('one', files)])
        whole, before = {f: (d.repo / f).read_text() for f in (BUILDER, HANDLE)}, {}

        def look(step):
            links = d.links()
            for name, (file, sym, *_) in SPOTS.items():
                target = f'repo/{file}::{sym}'
                here = {(x, k, f, l): (o or 'guess') for (x, y, k, f, l), o in links.items() if y == target and k in ('calls', 'references') and f not in (f'repo/{BUILDER}', f'repo/{HANDLE}')}
                before.setdefault(name, here)
                was = before[name]
                gone, extra = sorted(was.keys() - here.keys()), sorted(here.keys() - was.keys())
                weaker = sum(was[r] != 'guess' and was[r] != 'text_matched' and here[r] in ('guess', 'text_matched') for r in was.keys() & here.keys())
                u, c = (json.loads(call(d, tool, id=target, limit=1000)) for tool in ('find_usages', 'get_callers'))
                say(f'RULE tokio | {label} | {step} | {name}: {len(was.keys() & here.keys())} of {len(was)} links from other files kept, {weaker} of them only as a guess now, {len(extra)} new ones; marks {dict(C(here.values()))}; '
                    f'find_usages total {u.get("total_edges")} name_only {u.get("name_only_candidates")}, get_callers total {c.get("total_edges")} suppressed {c.get("heuristic_suppressed")}')
                for title, some in (('gone', gone), ('new', extra)):
                    for x, k, f, l in some[:4]:
                        try:
                            text = (d.repo / f.replace('repo/', '', 1)).read_text().splitlines()[l - 1].strip()[:110]
                        except (OSError, IndexError):
                            text = '?'
                        say(f'      {title} {k} {f}:{l} {text}')
        look('index')

        def write(n):
            for f, text in whole.items():
                for file, _, *forms in SPOTS.values():
                    if file == f and n is not None:
                        assert text.count(forms[0]) == 1, (forms[0], text.count(forms[0]))
                        text = text.replace(forms[0], forms[n] if n else forms[0] + '\n        let _unused = 1;')
                (d.repo / f).write_text(text)
            d.settle(15)
        for step, n in (('body changed', 0), ('undone', None), ('one more parameter', 2), ('undone again', None), ('result type changed', 1), ('undone a third time', None)):
            write(n)
            look(step)
        for step, change in (('restart', lambda: restart(d)), ('index_repository', lambda: call(d, 'index_repository', path=str(d.repo)))):
            change()
            d.settle(15)
            look(step)
        d.stop()
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        for x in [pool.submit(live, i) for i in range(len(versions))]:
            try:
                x.result()
            except (Exception, SystemExit):
                say('RESULT BAD tokio: ' + traceback.format_exc()[-900:])


if __name__ == '__main__':
    root, versions, files = P(sys.argv[1]), [tuple(v.split('=', 1)) for v in sys.argv[2].split(',')], P(sys.argv[3])
    root.mkdir(parents=True)
    jobs = [(label, binary, edit, r) for edit in EDITS for r in (['undone', 'index_repository'], ['user1 saved', 'restart', 'commit', 'index_repository']) for label, binary in versions if edit != 'only the body' or r[0] == 'undone']

    def job(n, label, binary, edit, r):
        try:
            small(root / f's{n}', label, binary, 7800 + n * 4, edit, r)
        except (Exception, SystemExit):
            say(f'RESULT BAD {label} {edit}: ' + traceback.format_exc()[-900:])
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        list(pool.map(lambda x: job(x[0], *x[1]), enumerate(jobs)))
    real(root, versions, files)
    say('RESULT complete')
PY
cat > "$work/strings.py" <<'PY'
"""In a C# project some test files keep their calls to StringAssert.AreEqual open after another file was deleted. Which files, and what does the store say about those calls?"""
import collections, concurrent.futures, itertools, json, os, pathlib, sys
import languages
from cause import stored
from deleted import plain
from links import say
P = pathlib.Path
FILES = P(os.environ['REAL'])
NAMES = ('DemoTests.cs', 'JObjectTests.cs', 'JValueTests.cs', 'JavaScriptDateTimeConverterTests.cs', 'JsonConvertTest.cs', 'JsonSerializerCollectionsTests.cs', 'PreserveReferencesHandlingTests.cs', 'SerializationErrorHandlingTests.cs')
GONE = 'Src/Newtonsoft.Json/JsonConverter.cs'


def told(r):
    return json.dumps({k: v for k, v in r.items() if v not in (None, '', 0) and k not in ('from_id', 'to_id', 'file_path', 'line', 'kind')}, default=str)[:420]


def one(job):
    n, case, (label, binary) = job
    root = P(sys.argv[1]) / f'strings{n}'
    root.mkdir(parents=True)
    d = languages.Daemon(root / 'saves', binary, 6300 + n * 4, [('one', FILES)])
    title, lines = f'{case} | {label}', [f'\n===== {case} | {label}']
    linked = lambda: collections.Counter(f for a, b, k, f, l in d.links() if k == 'calls' and b.endswith('::StringAssert.AreEqual'))
    start = linked()
    where = {}
    for a, b, k, f, l in d.links():
        if k == 'calls' and b.endswith('::StringAssert.AreEqual'):
            where.setdefault(f, set()).add((a, l))

    def look(what):
        now = linked()
        lost = {f: (now[f], c) for f, c in start.items() if now[f] < c}
        lines.append(f'  RESULT {title} | {what}: {sum(now.values())} of {sum(start.values())} calls in {len(start)} files linked; fewer in {len(lost)}: ' + ', '.join(f'{plain(f).split("/")[-1]} {a}/{b}' for f, (a, b) in sorted(lost.items()))[:900])
        for f in sorted(lost)[:4]:
            open_calls = [r for r in stored(d, f) if r['kind'] == 'calls' and 'AreEqual' in str(r['to_id']) and 'unresolved' in str(r['to_id']) and any(a == r['from_id'] for a, l in where[f])]
            lines.extend(f'      {plain(r["from_id"])} -> {plain(r["to_id"])} line {r["line"]} {told(r)}' for r in open_calls[:3])
        return lost
    look('first index')
    for f in sorted(f for f in start if f.endswith(NAMES[2]))[:1]:
        lines += [f'      at the start {plain(r["to_id"])} {told(r)}' for r in stored(d, f) if r['kind'] == 'calls' and str(r['to_id']).endswith('StringAssert.AreEqual')][:2]
    keep = (d.repo / GONE).read_bytes()
    mine = sorted(f for f in start if f.endswith(NAMES))

    def step(what, edits):
        for f, text in edits.items():
            (d.repo / f).unlink() if text is None else (d.repo / f).write_bytes(text)
        d.settle(15)
        return look(what)
    more = lambda f: {plain(f): b'// one more\n' + (d.repo / plain(f)).read_bytes()}
    if case == 'saved':
        for f in mine[:8]:
            step(f'{plain(f).split("/")[-1]} saved with one line more at the top', more(f))
    else:
        lost = step('a file they use deleted', {GONE: None})
        step('and back', {GONE: keep})
        for f in sorted(lost)[:2]:
            step(f'{plain(f).split("/")[-1]} saved with one line more at the top', more(f))
    d.stop()
    return '\n'.join(lines)


def run_all():
    pairs = [a.split('=', 1) for a in sys.argv[2].split(',')]
    jobs = [(n, case, pair) for n, (case, pair) in enumerate(itertools.product(('deleted', 'saved'), pairs))]
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        for done in concurrent.futures.as_completed([pool.submit(one, j) for j in jobs]):
            try:
                say(done.result())
            except Exception as e:
                say(f'RESULT BAD {type(e).__name__}: {str(e)[:300]}')
    say('RESULT complete')


if __name__ == '__main__':
    run_all()
PY
cat > "$work/cause.py" <<'PY'
"""A class used through a package name disappears and comes back. What does the store say about its two calls after each step, and what brings them back?
With one more argument (check <binary> <root>) the exit code says whether the calls are linked again: 0 yes, 1 no, 125 not at the start either."""
import concurrent.futures, itertools, json, os, pathlib, re, shutil, sqlite3, subprocess, sys, time
import back, languages
from deleted import plain, tree, words, fresh
from links import say
P = pathlib.Path
FILES, OLD, NEW, WITHOUT, LINKED, MOVED, USER, OTHER, NAME = back.small('class')
MAKE, SUB = 'packages/dom/src/package_make.ts', 'packages/dom/src/package_sub.ts'
WANTED = {(f'repo/{MAKE}::make', f'repo/{OLD}::Options.insert'), (f'repo/{SUB}::More.twice', f'repo/{OLD}::Options.insert')}


def bound(d):
    return sum((a, b) in WANTED and k == 'calls' for a, b, k, f, l in d.links())


def stored(d, file):
    """Every column of the links that a file writes, for the layout with texts and the one with keys."""
    db = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True)
    db.row_factory = sqlite3.Row
    if 'from_key' in {c[1] for c in db.execute('PRAGMA main.table_info(edges)')}:
        spelled = lambda key: f'(SELECT text FROM symbol_ids WHERE key = {key})'
        found = db.execute(f'SELECT e.*, {spelled("e.from_key")} AS from_id, {spelled("e.to_key")} AS to_id, ? AS file_path FROM edges e WHERE view_gen = 0 AND file_key = (SELECT key FROM edge_paths WHERE text = ?)', (file, file))
    else:
        found = db.execute('SELECT * FROM edges WHERE view_gen = 0 AND file_path = ?', (file,))
    found = [{k: (v.decode('utf-8', 'replace') if isinstance(v, bytes) else v) for k, v in dict(r).items() if k not in ('from_key', 'to_key', 'file_key', 'seq', 'id', 'view_gen')} for r in found]
    db.close()
    return sorted(found, key=lambda r: (r['line'] or 0, r['kind'], str(r['to_id'])))


def rows(d, files):
    out = []
    for f in files:
        for r in stored(d, 'repo/' + f):
            if r['kind'] in ('calls', 'imports', 'references', 'extends', 'instantiates'):
                rest = {k: v for k, v in r.items() if v not in (None, '', 0) and k not in ('from_id', 'to_id', 'kind', 'file_path', 'line')}
                out.append(f'{r["kind"]} {plain(r["from_id"])} -> {plain(r["to_id"])} line {r["line"]} {json.dumps(rest, default=str)[:520]}')
    return out


def call(d, tool, limit=900, **args):
    r = subprocess.run([d.binary, 'call', tool, '--json', json.dumps(args), '--index', str(d.repo), '--format', 'json', '--quiet'], cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=limit)
    return ' '.join((r.stdout or r.stderr).split())


def check(binary, root):
    root.mkdir(parents=True)
    d = languages.Daemon(root / 'saves', binary, 6900, [('one', tree(root / 'files', FILES))])
    start = bound(d)
    seen = []
    for text in (WITHOUT, FILES[OLD]):
        (d.repo / OLD).write_text(text)
        d.settle(12)
        seen.append(bound(d))
    d.stop()
    say(f'  {start} at the start, {seen[0]} without the class, {seen[1]} after it came back')
    return 125 if start != 2 else 0 if seen[1] == 2 else 1


def one(job):
    n, case, (label, binary) = job
    root = P(sys.argv[1]) / f'cause{n}'
    root.mkdir(parents=True)
    changed = FILES[OLD].replace('    this.size++\n', '    this.size += 2\n').replace('  size = 0\n', '  size = 0\n  last = ""\n').replace('export class Options {\n', 'export class Options {\n  first() {\n    return this.size\n  }\n')
    trees = [('one', tree(root / 'files', FILES))]
    if case == 'pull':
        trees.append(('two', tree(root / 'files-two', {**FILES, OLD: changed})))
    d = languages.Daemon(root / 'saves', binary, 6300 + n * 8, trees)
    title, lines = f'{case} | {label}', [f'\n===== {case} | {label}', ]

    def look(what, full=True):
        lines.append(f'  RESULT {title} | {what}: {bound(d)} of 2 calls linked')
        if full:
            lines.extend('      ' + r for r in rows(d, (MAKE, SUB)))

    def save(edits, seconds=15):
        for f, text in edits.items():
            (d.repo / f).write_text(text)
        d.settle(seconds)
    look('first index')
    lines.append(f'  RESULT {title} | find_usages at the start: {call(d, "find_usages", id=f"repo/{OLD}::Options.insert")[:1500]}')
    if case == 'pull':
        d.git('checkout', '-q', 'two')
        d.settle(20)
        new, links = fresh(root / 'new', binary, 6300 + n * 8 + 1, {**FILES, OLD: changed}), d.links()
        look('the class changed by git checkout')
        lines.append(f'  RESULT {title} | against a new index: missing {words(set(new) - set(links), new)} | too many {words(set(links) - set(new), links)}')
        lines += [f'      missing {r[2]} {plain(r[0])} -> {plain(r[1])} line {r[4]} [{new[r]}]' for r in sorted(set(new) - set(links))[:12]]
        d.git('checkout', '-q', 'one')
        d.settle(20)
        look('and back', False)
        d.stop()
        return '\n'.join(lines)
    save({OLD: WITHOUT})
    look('the class removed')
    mark = os.path.getsize(root / 'saves' / 'stdout.txt')
    save({OLD: FILES[OLD]})
    look('the class is back')
    with open(root / 'saves' / 'stdout.txt', errors='replace') as log:
        log.seek(mark)
        for text in log:
            try:
                j = json.loads(text)
            except ValueError:
                continue
            if any(w in j.get('msg', '') for w in ('resolve', 'guard', 'incremental', 'affected', 'incoming')):
                lines.append('      log ' + json.dumps({k: v for k, v in j.items() if k not in ('ts', 'level', 'caller') and v not in (0, '', False, None)})[:420])
    lines.append(f'  RESULT {title} | find_usages at the end: {call(d, "find_usages", id=f"repo/{OLD}::Options.insert")[:1500]}')
    if case == 'renamed':
        save({MAKE: FILES[MAKE].replace('make()', 'make2()')})
        have = [(plain(a), plain(b)) for a, b, k, f, l in d.links() if k == 'calls' and f == 'repo/' + MAKE]
        lines.append(f'  RESULT {title} | the calling function renamed: {have}')
        save({SUB: FILES[SUB].replace('twice()', 'thrice()')})
        have = [(plain(a), plain(b)) for a, b, k, f, l in d.links() if k == 'calls' and f == 'repo/' + SUB]
        lines.append(f'  RESULT {title} | the calling method renamed: {have}')
    else:
        lines.append(f'  RESULT {title} | index_repository: {call(d, "index_repository", path=str(d.repo))[:240]}')
        d.settle(15)
        look('after index_repository', False)
        save({MAKE: '\n' + FILES[MAKE], SUB: '\n' + FILES[SUB]})
        look('both files saved with a line more after that', False)
    d.stop()
    return '\n'.join(lines)


def run_all():
    pairs = [a.split('=', 1) for a in sys.argv[2].split(',')]
    jobs = [(n, case, pair) for n, (case, pair) in enumerate(itertools.product(('renamed', 'indexed', 'pull'), pairs))]
    with concurrent.futures.ThreadPoolExecutor(int(os.environ.get("WORKERS", 4))) as pool:
        for done in concurrent.futures.as_completed([pool.submit(one, j) for j in jobs]):
            try:
                say(done.result())
            except Exception as e:
                say(f'RESULT BAD {type(e).__name__}: {str(e)[:300]}')
    say('RESULT complete')


if __name__ == '__main__':
    if sys.argv[1] == 'check':
        sys.exit(check(sys.argv[2], P(sys.argv[3])))
    run_all()
PY
cat > "$work/switch.py" <<'PY'
"""A type is moved to a new file with a re-export and moved back in one step: git checkout, commit and branch switch, git stash. In the main checkout and in a linked worktree,
three rounds each. Which uses does find_usages miss afterwards? Then the order in which only the new file is deleted first, and what brings the lost uses back."""
import concurrent.futures, itertools, json, os, pathlib, shutil, sqlite3, subprocess, sys, threading
import back, languages
from deleted import plain, words, restart
from links import say
P = pathlib.Path
FILES = os.environ['REAL']
OLD, NEW, WITHOUT, LINKED, MOVED, USER, OTHER, NAME = back.real(FILES)
ORIGINAL = (P(FILES) / OLD).read_text()
BESIDE, BARREL = 'packages/runtime-dom/src/nodeOps.ts', 'packages/runtime-core/src/index.ts'


def git(d, folder, *a):
    own = ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'core.autocrlf=false', '-c', 'gc.auto=0', '-c', 'maintenance.auto=false']
    r = subprocess.run(['git', *own, *a], cwd=folder, env=d.env, capture_output=True, text=True)
    if r.returncode:
        say(f'git {" ".join(a)}: {r.stderr[:300]}')
        raise SystemExit(1)


def put_in(folder, edits):
    for f, text in edits.items():
        if text is None:
            (folder / f).unlink()
        else:
            (folder / f).write_text(text)


def call(d, folder, tool, limit=600, **args):
    r = subprocess.run([d.binary, 'call', tool, '--json', json.dumps(args), '--index', str(folder), '--format', 'json', '--quiet'], cwd=folder, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=limit)
    return r.returncode, r.stdout or r.stderr


def uses(d, folder, file):
    """What find_usages names for the type in one file: {(source, kind, file, line)}, and a note when the answer is not a list."""
    code, text = call(d, folder, 'find_usages', id=f'repo/{file}::{NAME}', limit=500)
    try:
        answer = json.loads(text)
        found = {(plain(e['from']), e['kind'], plain(e.get('file_path') or ''), e.get('line') or 0) for e in answer.get('edges') or []}
        return found, '' if found else ' '.join(text.split())[:200]
    except (ValueError, KeyError, TypeError):
        return set(), f'exit {code}: ' + ' '.join(text.split())[:200]


def tree_two(folder):
    shutil.copytree(FILES, folder)
    put_in(folder, {OLD: LINKED, NEW: MOVED})
    return folder


WANT, LOCK = {}, threading.Lock()


def wanted(label, binary, port, root):
    """The uses in a new index of the moved state."""
    with LOCK:
        mine = WANT.setdefault(label, [threading.Lock(), None])
    with mine[0]:
        if mine[1] is None:
            d = languages.Daemon(root / 'new-two', binary, port, [('one', tree_two(root / 'new-two-files'))])
            mine[1] = uses(d, d.repo, NEW)[0], uses(d, d.repo, OLD)[0]
            d.stop()
        return mine[1]


def begin(root, binary, port, where):
    (root / 'files').parent.mkdir(parents=True, exist_ok=True)
    shutil.copytree(FILES, root / 'files')
    d = languages.Daemon(root / 'saves', binary, port, [('one', root / 'files'), ('two', tree_two(root / 'files-two'))])
    folder = d.repo
    if where == 'linked worktree':
        folder = d.root / 'tree'
        git(d, d.repo, 'worktree', 'add', '-q', '--detach', str(folder), 'one')
        uses(d, folder, OLD)
        d.settle(20)
    return d, folder


def told(title, want, have, note):
    missing, extra = want - have, have - want
    lines = [f'  RESULT {title}: missing {len(missing)} of {len(want)}, too many {len(extra)}, files missing {sorted({r[2] for r in missing} - {r[2] for r in have})} {note}']
    lines += [f'      missing {k} {s} line {l}' for s, k, f, l in sorted(missing)[:8]]
    return lines


def switching(job):
    n, (where, way), (label, binary) = job
    root, port = P(sys.argv[1]) / f'switch{n}', 6400 + n * 4
    root.mkdir(parents=True)
    moved_new, moved_old = wanted(label, binary, port + 1, root)
    d, folder = begin(root, binary, port, where)
    title = f'{where} | {way} | {label}'
    start, note = uses(d, folder, OLD)
    lines = [f'\n===== {title}', f'  start: {len(start)} uses {note}']

    def rest():
        d.settle(15)
        uses(d, folder, OLD)
        d.settle(15)
    for i in range(1, 4):
        if way == 'git checkout':
            git(d, folder, 'checkout', '-q', '--detach', 'two')
        else:
            if way == 'commit and branch switch':
                git(d, folder, 'checkout', '-q', '-b', f'work{i}')
            put_in(folder, {NEW: MOVED, OLD: LINKED})
        rest()
        have, note = uses(d, folder, NEW)
        lines += told(f'{title} | round {i}, moved', moved_new, have, note)
        if way == 'git checkout':
            git(d, folder, 'checkout', '-q', '--detach', 'one')
        elif way == 'commit and branch switch':
            git(d, folder, 'add', '-A')
            git(d, folder, 'commit', '-qm', f'move {i}')
            rest()
            have, note = uses(d, folder, NEW)
            lines += told(f'{title} | round {i}, moved and committed', moved_new, have, note)
            git(d, folder, 'checkout', '-q', '--detach', 'one')
        else:
            git(d, folder, 'stash', 'push', '-q', '-u')
        rest()
        have, note = uses(d, folder, OLD)
        lines += told(f'{title} | round {i}, back', start, have, note)
        if way == 'git stash':
            git(d, folder, 'stash', 'drop', '-q')
    d.stop()
    return '\n'.join(lines)


def stored(d, file):
    """Every column of the links that a file writes, for the layout with texts and the one with keys."""
    db = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True)
    db.row_factory = sqlite3.Row
    if 'from_key' in {c[1] for c in db.execute('PRAGMA main.table_info(edges)')}:
        spelled = lambda key: f'(SELECT text FROM symbol_ids WHERE key = {key})'
        found = db.execute(f'SELECT e.*, {spelled("e.from_key")} AS from_id, {spelled("e.to_key")} AS to_id, ? AS file_path FROM edges e WHERE view_gen = 0 AND file_key = (SELECT key FROM edge_paths WHERE text = ?)', (file, file))
    else:
        found = db.execute('SELECT * FROM edges WHERE view_gen = 0 AND file_path = ?', (file,))
    found = [{k: (v.decode('utf-8', 'replace') if isinstance(v, bytes) else v) for k, v in dict(r).items() if k not in ('from_key', 'to_key', 'file_key', 'seq', 'id', 'view_gen')} for r in found]
    db.close()
    return sorted(found, key=lambda r: (r['line'] or 0, r['kind'], str(r['to_id'])))


def rows(d, files):
    """All rows that the main store has recorded in some files, with everything it knows about them."""
    out = set()
    for f in files:
        for r in stored(d, 'repo/' + f):
            if NAME in str(r['to_id']) or r['kind'] in ('re_exports', 'imports'):
                out.add(json.dumps({k: v for k, v in r.items() if v not in (None, '', 0)}, default=str)[:700])
    return 'all', out


def lost(job):
    """The new file is deleted first, the old one restored after that. Then one of three series of steps."""
    n, (where, series), (label, binary) = job
    root, port = P(sys.argv[1]) / f'lost{n}', 6600 + n * 4
    d, folder = begin(root, binary, port, where)
    title = f'{where} | new file deleted first, then the old one back | {series} | {label}'
    start, note = uses(d, folder, OLD)
    lines = [f'\n===== {title}', f'  start: {len(start)} uses {note}']
    before = rows(d, (OLD, BARREL, USER, BESIDE))

    def step(what, act):
        act()
        d.settle(15)
        uses(d, folder, OLD)
        d.settle(15)
        have, note = uses(d, folder, OLD)
        flat = lambda x: {(s, k, f) for s, k, f, l in x}
        missing = flat(start) - flat(have)
        lines.append(f'  RESULT {title} | {what}: missing {len(missing)} of {len(flat(start))} in {sorted({f for s, k, f in missing})} {note}')
    more = lambda f: put_in(folder, {f: '\n' + (folder / f).read_text()})
    for what, edits in back.phases(back.EXACT, OLD, NEW, ORIGINAL, WITHOUT, LINKED, MOVED):
        put_in(folder, edits)
        d.settle(20)
    step('at the end', lambda: None)
    if series == 'commit, then a new index':
        def commit():
            put_in(folder, {OTHER: (folder / OTHER).read_text() + '// again\n'})
            git(d, folder, 'add', '-A')
            git(d, folder, 'commit', '-qm', 'more')
        step('after a commit of another file', commit)
        step('after index_repository', lambda: lines.append('      index_repository: ' + ' '.join(call(d, folder, 'index_repository', 1800, path=str(folder))[1].split())[:240]))
        step('the importing file saved with a line more after that', lambda: more(USER))
    else:
        if where == 'main checkout':
            names, now = rows(d, (OLD, BARREL, USER, BESIDE))
            lines.append(f'      columns {names}')
            lines += [f'      only before: {x[:420]}' for x in sorted(before[1] - now)[:14]] + [f'      only now: {x[:420]}' for x in sorted(now - before[1])[:14]]
        step('another importing file saved with a line more', lambda: more(BESIDE))
        step('the first importing file saved with a line more', lambda: more(USER))
        step('the index file saved with a line more', lambda: more(BARREL))
        step('the first importing file saved with a line more again', lambda: more(USER))
        step('the file with the type saved with a line more', lambda: more(OLD))
        step('the first importing file saved with a line more once more', lambda: more(USER))
    d.stop()
    return '\n'.join(lines)


def run_all():
    pairs = [a.split('=', 1) for a in sys.argv[2].split(',')]
    wheres = ('main checkout', 'linked worktree')
    act, second = (switching, ('git checkout', 'commit and branch switch', 'git stash')) if sys.argv[3] == 'switch' else (lost, ('commit, then a new index', 'other files saved'))
    jobs = [(n, case, pair) for n, (case, pair) in enumerate(itertools.product(itertools.product(wheres, second), pairs))]
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        for done in concurrent.futures.as_completed([pool.submit(act, j) for j in jobs]):
            try:
                say(done.result())
            except Exception as e:
                say(f'RESULT BAD {type(e).__name__}: {str(e)[:300]}')
    say('RESULT complete')


if __name__ == '__main__':
    run_all()
PY
cat > "$work/moves.py" <<'PY'
"""What saves that rename, remove and move things do to the links of a project.

moves.py all <language> <files> <folder> <older binary> <newer binary>   everything for one project
moves.py choose|fresh|saves|compare ...                                  its steps, each in a process of its own

The older version indexes the project; from its links the places are chosen. Every state of the files that occurs gets a
new index with both versions. Then each version gets the saves one after the other, waits 15 quiet seconds after each
one, and its links are compared with its own new index of the same files, and with the other version at that moment.
"""
import atexit, base64, collections, concurrent.futures, difflib, functools, gzip, json, os, pathlib, pickle, queue, re, shutil, subprocess, sys, threading, time, traceback
sys.path.insert(0, str(pathlib.Path(__file__).parent))
import languages
say, C, P = languages.say, collections.Counter, pathlib.Path
K = int(os.environ.get('SITES', '6'))
OLD, NEW = 'v0.64.14', 'current'
ENDINGS = {k: v[0] for k, v in languages.LANGUAGES.items()}
ENDINGS.update(javascript=('.js', '.cjs', '.mjs'), swift=('.swift',), scala=('.scala',), dart=('.dart',))
SKIP = re.compile(r'(^|/)(test|tests|__tests__|spec|testing|testdata|examples?|samples?|docs?|vendor|third[-_]?party|bench(marks?)?|perf|fixtures?|node_modules|deps|gtest|scripts?|tools?|private)/'
                  r'|[Tt]ests?/|\.(test|spec|stories)\.|[_.-]test\.|Tests?\.|(^|/)test_|\.d\.ts$')
USES = {'calls', 'references', 'reads', 'writes', 'instantiates', 'typed_as', 'extends', 'implements', 'accesses_field', 'returns', 'overrides', 'composes'}
HASH = ('python', 'ruby')
Node = collections.namedtuple('Node', 'id kind name file s e')
TYPES, FUNCS = ('type', 'interface'), ('function', 'method')
known = lambda r: 'unresolved::' not in r[0] and 'unresolved::' not in r[1]
plain = lambda x: x.removeprefix('repo/')


@functools.lru_cache(400)
def read_once(path):
    return path.read_bytes().decode('utf-8', 'surrogateescape').split('\n')


def read(path):
    return list(read_once(path))


def raw(lines):
    return '\n'.join(lines).encode('utf-8', 'surrogateescape')


def top(lines, s):
    """The first line, counted from 0, of a declaration together with the comments and marks right above it."""
    i = s - 1
    while i > 0:
        t = lines[i - 1].strip()
        if t.endswith('*/'):
            j = i - 1
            while j > 0 and '/*' not in lines[j]:
                j -= 1
            if not lines[j].strip().startswith('/*'):
                break
            i = j
        elif re.match(r'(//|#(?!\s*(include|if|endif|define|pragma|else|undef|error|!))|@|\[)', t):
            i -= 1
        else:
            break
    return i


def named(lines, n, name, language):
    """Line and column of the name in its declaration."""
    after = r'' if language in ('ruby', 'scala') else r'(?=\s*(<[^()]*>|\[[^()]*\])?\s*[(=:{])'
    pattern = re.compile(r'(?<![\w$])' + re.escape(name) + r'(?![\w$?!])' + after)
    for i in range(n.s - 1, min(n.e, n.s + 11, len(lines))):
        if not re.match(r'\s*(//|\*|/\*|@|\[|#)', lines[i]):
            m = pattern.search(lines[i])
            if m:
                return i, m.start()
    return None


RESULT = {
    'typescript': r'\)\s*:\s*([A-Z]\w*)', 'python': r'->\s*["\']?(?:\w+\[)?([A-Z_]\w*)', 'kotlin': r'\)\s*:\s*([A-Z]\w*)', 'scala': r':\s*([A-Z]\w*)(?:\[[^=]*\])?\s*=',
    'swift': r'->\s*([A-Z]\w*)', 'rust': r"->\s*(?:&\s*(?:'\w+\s+)?(?:mut\s+)?)?(?:Option<|Result<|io::Result<|Arc<|Box<)?([A-Z]\w*)", 'php': r'\)\s*:\s*\??\\?([A-Z]\w*)',
    **{x: r'(?<![\w.:])([A-Za-z_]\w*)(?:<[^()]*>)?\s*[&*?]*\s+[&*]*(?:\w+::)*NAME\s*(?:<[^()]*>)?\(' for x in ('java', 'csharp', 'cpp', 'dart', 'c')},
}


class Project:
    def __init__(self, language, files, nodes, links):
        self.language, self.files, self.text = language, files, {}
        self.nodes = {n.id: n for n in (Node(*x) for x in nodes)}
        self.by_file, self.use = collections.defaultdict(list), collections.defaultdict(C)
        for n in self.nodes.values():
            if n.s and n.e >= n.s:
                self.by_file[n.file].append(n)
        for a, b, k, f, l in links:
            if k in USES and f and '::' in b and 'unresolved::' not in b and b.split('::', 1)[0] != f:
                self.use[b][f] += 1
        self.links = links
        self.members, self.owner = collections.defaultdict(list), {}
        self.types = [n for n in self.nodes.values() if n.kind in TYPES]
        ids = {n.id for n in self.types}
        for n in self.nodes.values():
            if n.kind in ('method', 'field', 'function', 'constant', 'variable', 'enum_member') and '.' in n.id.split('::', 1)[-1]:
                parent = n.id.rsplit('.', 1)[0]
                if parent in ids:
                    self.members[parent].append(n)
                    self.owner[n.id] = parent
        self.type_names = collections.defaultdict(list)
        for n in self.types:
            self.type_names[n.name].append(n)

    def good(self, n):
        return n.file.startswith('repo/') and n.file.endswith(ENDINGS[self.language]) and not SKIP.search(plain(n.file)) and n.s and (self.files / plain(n.file)).is_file()

    def lines(self, file):
        if file not in self.text:
            self.text[file] = read(self.files / plain(file))
        return list(self.text[file])

    def users(self, n):
        """The other files that use a symbol, or a member of it."""
        found = C(self.use.get(n.id, {}))
        for m in self.members.get(n.id, ()):
            found.update(self.use.get(m.id, {}))
        return found

    def functions(self):
        names, out = C(n.name for n in self.nodes.values() if n.kind in FUNCS and self.good(n)), []
        for n in self.nodes.values():
            if n.kind not in FUNCS or not self.good(n) or not re.fullmatch(r'[A-Za-z_]\w*[?!]?', n.name) or len(n.name) < 3 or n.name.startswith('__') or n.name in ('constructor', 'initialize', 'init', 'main', 'apply'):
                continue
            files = len(self.use.get(n.id, ()))
            if files < 2 or n.name == self.owner.get(n.id, '').rsplit('::', 1)[-1].rsplit('.', 1)[-1]:
                continue
            lines = self.lines(n.file)
            if n.e > len(lines) or not named(lines, n, n.name, self.language):
                continue
            out.append((files, names[n.name], n))
        return sorted(out, key=lambda x: (-x[0], x[2].id))

    def rename(self, n):
        lines = self.lines(n.file)
        i, at = named(lines, n, n.name, self.language)
        end = n.name[-1] if n.name[-1] in '?!' else ''
        new = n.name[:len(n.name) - len(end)] + ('_renamed' if '_' in n.name or n.name.islower() else 'Renamed') + end
        lines[i] = lines[i][:at] + new + lines[i][at + len(n.name):]
        return {plain(n.file): raw(lines)}, lines[i].strip()

    def remove(self, n):
        lines = self.lines(n.file)
        first = top(lines, n.s)
        for m in self.by_file[n.file]:
            if m.id != n.id and m.kind in FUNCS + TYPES and m.s <= n.e and m.e >= n.s and not (m.s <= n.s and m.e >= n.e) and not (m.s >= n.s and m.e <= n.e):
                return None, ''
            if m.id != n.id and m.kind in FUNCS + TYPES and (m.s, m.e) != (n.s, n.e) and m.s <= n.s and m.e >= n.e and (m.s == n.s or m.e == n.e):
                return None, ''
        owner = self.owner.get(n.id)
        if owner and len(self.members[owner]) < 2 or first and lines[first - 1].strip().endswith((')', ',', '=')) and self.language == 'python':
            return None, ''
        gone = lines[first:n.e]
        return {plain(n.file): raw(lines[:first] + lines[n.e:])}, f'{len(gone)} lines: {lines[n.s - 1].strip()[:110]}'

    def result(self, n):
        lines = self.lines(n.file)
        i, at = named(lines, n, n.name, self.language)
        window = '\n'.join(lines[i:min(n.e, i + 10)])
        pattern = RESULT.get(self.language)
        if not pattern:
            return None
        before = 'NAME' in pattern
        m = re.search(pattern.replace('NAME', re.escape(n.name)), window if before else re.split(r':\s*\r?\n' if self.language == 'python' else r'[{;]', window[at:], maxsplit=1)[0])
        if not m or m.group(1) not in self.type_names:
            return None
        was, start = m.group(1), m.start(1) + (0 if before else at)
        whole = '\n'.join(lines)
        own = {x.name for t in self.type_names[was] for x in self.members[t.id]}
        others = []
        for name, types in self.type_names.items():
            if name != was and len(name) > 2 and re.search(r'(?<![\w$])' + re.escape(name) + r'(?![\w$])', whole):
                theirs = {x.name for t in types for x in self.members[t.id]}
                if theirs:
                    others.append((-len(own & theirs), name))
        if not own or not others:
            return None
        callers = {a for (a, b, k, f, l) in self.calls_to.get(n.id, ())}
        rest = sum(a in callers for t in self.type_names[was] for x in self.members[t.id] for (a, b, k, f, l) in self.calls_to.get(x.id, ()))
        new = min(others)[1]
        window = window[:start] + new + window[start + len(was):]
        count = min(n.e, i + 10) - i
        done = lines[:i] + window.split('\n') + lines[i + count:]
        return rest, {plain(n.file): raw(done)}, f'{was} -> {new}: {lines[i].strip()[:110]}'

    def move(self, t):
        """The old file without a type and the new file with it, the way a person would do it; None when it cannot be done simply."""
        lang, lines = self.language, self.lines(t.file)
        cr = '\r' if lines[0].endswith('\r') else ''
        around = [n for n in self.by_file[t.file] if n.kind in TYPES + FUNCS + ('module', 'package', 'closure') and n.id != t.id and n.s <= t.s and n.e >= t.e and (n.s, n.e) != (t.s, t.e)]
        if any(n.kind in FUNCS + ('closure',) or n.kind in TYPES and any(m.kind in ('method', 'field') for m in self.members[n.id]) for n in around):
            return None
        inner = max(around, key=lambda n: n.s, default=None)
        same = [n for n in self.by_file[t.file] if n.kind in TYPES and n.name == t.name and n.id != t.id and (n.e < t.s or n.s > t.e) and (not inner or inner.s <= n.s and n.e <= inner.e)]
        blocks = [(top(lines, n.s), n.e) for n in [t] + same]
        if lang == 'rust':
            for i, line in enumerate(lines):
                if re.match(rf"(unsafe )?impl(<.*?>)?\s+([\w:<>, '&]+ for )?{t.name}\b", line):
                    j = i
                    while j < len(lines) and not (lines[j].rstrip() == '}' or j == i and line.rstrip().endswith('}')):
                        j += 1
                    blocks.append((top(lines, i + 1), j + 1))
        blocks = sorted(set(blocks))
        if any(b[0] < a[1] for a, b in zip(blocks, blocks[1:])) or t.e > len(lines):
            return None
        declared = next((l for l in lines[t.s - 1:t.s + 8] if re.search(rf'\b{re.escape(t.name)}\b', l) and not re.match(r'\s*(//|\*|/\*|@|\[|#)', l)), '')
        if not declared or 'export default' in declared or re.match(r'\s*(typedef|using)\b', declared) or lang == 'dart' and any(re.match('part of ', l) for l in lines[:40]):
            return None
        beside = [n for n in self.by_file[t.file] if n.kind in TYPES + FUNCS + ('variable', 'constant', 'macro') and n not in around and (not inner or inner.s <= n.s and n.e <= inner.e)
                  and not any(o.kind in TYPES + FUNCS and o not in around and o.id != n.id and o.s <= n.s and o.e >= n.e and (o.s, o.e) != (n.s, n.e) for o in self.by_file[t.file])]
        first, last = min([top(lines, n.s) for n in beside] + [blocks[0][0]]), max([n.e for n in beside] + [blocks[-1][1]])
        if lang == 'rust':
            first = min([first] + [top(lines, i + 1) for i, l in enumerate(lines) if re.match(r'(pub(\(.*?\))? )?(struct|enum|union|trait|fn|impl|unsafe|static|const|type|macro_rules|async)\b', l)][:1])
        head, tail = lines[:first], []
        if lang == 'rust':
            head = [l for l in head if not re.match(r'(pub(\(.*?\))? )?mod \w+;', l)]
        if inner or lang in ('csharp', 'cpp', 'php', 'ruby'):
            tail = [l for l in lines[last:] if re.match(r'\s*(\}|end\b|#endif|[A-Z_]+_END_[A-Z_]+)', l)]
        path = P(plain(t.file))
        snake = re.sub(r'(?<=[a-z0-9])(?=[A-Z])', '_', t.name).lower()
        stem = 'Moved' + t.name if lang in ('java', 'csharp', 'kotlin', 'php', 'swift', 'scala') else 'moved_' + snake
        folder = path.parent
        if lang == 'rust' and path.stem not in ('mod', 'lib', 'main'):
            folder = path.parent / path.stem
        if lang in ('java', 'csharp', 'kotlin', 'php', 'swift', 'scala') and not (self.files / folder / (t.name + path.suffix)).exists():
            stem = t.name
        target = folder / (stem + path.suffix)
        if (self.files / target).exists():
            return None
        body = [l for a, b in blocks for l in lines[a:b] + [cr]]
        rest, at, gone = [], first, 0
        for i, l in enumerate(lines):
            if not any(a <= i < b for a, b in blocks):
                rest.append(l)
        extra, more = [], []
        used = re.search(rf'(?<![\w$]){re.escape(t.name)}(?![\w$])', '\n'.join(rest))
        common = lang == 'javascript' and re.search(r'\brequire\(|\bmodule\.exports\b', '\n'.join(lines))
        if common:
            extra, more = [f'const {{ {t.name} }} = require("./{stem}");'], [f'module.exports = {{ {t.name} }};']
        elif lang in ('typescript', 'javascript'):
            kind = 'type ' if re.search(rf'\b(interface|type)\s+{re.escape(t.name)}\b', declared) else ''
            extra = [f"export {kind}{{ {t.name} }} from './{stem}'"] + ([f"import {kind}{{ {t.name} }} from './{stem}'"] if used else [])
            if not declared.lstrip().startswith('export'):
                body = [('export ' + l if l == declared else l) for l in body]
        elif lang == 'python':
            extra = [f"from {'.' if (self.files / path.parent / '__init__.py').exists() else ''}{stem} import {t.name}"]
        elif lang == 'ruby':
            extra, at = [f"require_relative '{stem}'"], next((i for i, l in enumerate(rest) if not l.startswith('#')), 0)
        elif lang == 'rust':
            extra, head = [f'mod {stem};', f'pub use {stem}::{t.name};'], head + ['use super::*;', '']
        elif lang in ('cpp', 'c'):
            extra = [f'#include "{target.name}"']
            at = max([i + 1 for i, l in enumerate(rest[:first]) if l.startswith('#include')] or [0])
            head = [re.sub(r'^(#\s*(?:ifndef|define)\s+\w+_H\w*)\s*$', r'\1_MOVED', l) for l in head]
        elif lang == 'dart':
            extra = [f"export '{target.name}';"] + ([f"import '{target.name}';"] if used else [])
            at = max([i + 1 for i, l in enumerate(rest[:first]) if re.match(r"(import|export|library)\b.*;", l)] or [0])
            head = [l for l in head if not re.match(r"part\b", l)]
        rest = rest[:at] + [l + cr for l in extra] + rest[at:]
        return {plain(t.file): raw(rest)}, {str(target): raw(head + body + [l + cr for l in more] + tail + ([''] if tail else []))}


def spread(items, n, taken, file=lambda x: x.file):
    """Places from the whole range, the most used first, each in a file of its own."""
    out, size = [], len(items)
    if not items:
        return out
    order = [int(q * size) for q in (0, .02, .05, .1, .17, .25, .35, .45, .55, .65, .75, .85)] + list(range(size))
    for i in order:
        x = items[i]
        if len(out) < n and file(x) not in taken:
            taken.add(file(x))
            out.append(x)
    return out


def choose(language, files, folder, binary, port):
    d = languages.Daemon(folder / 'choose', binary, port, [('one', files)])
    links, db = d.links(), d.db()
    nodes = db.execute('SELECT id, kind, name, file_path, start_line, end_line FROM nodes WHERE view_gen = 0').fetchall()
    db.close()
    keep(folder / f'fresh-S0-{OLD}.pickle', links, nodes)
    d.stop()
    shutil.rmtree(d.root)
    p = Project(language, files, nodes, links)
    p.calls_to = collections.defaultdict(list)
    for r in links:
        if r[2] in ('calls', 'references', 'reads', 'accesses_field'):
            p.calls_to[r[1]].append(r)
    say(f'{language}: {len(links)} links, symbols:', dict(C(n[1] for n in nodes).most_common(14)))
    states, sites, skipped = {'S0': {}}, collections.defaultdict(list), C()

    def add(case, node, detail, *edits):
        users = p.users(node)
        targets = [node.id] + [m.id for m in p.members.get(node.id, ())]
        sites[case].append(dict(id=node.id, name=node.name, file=plain(node.file), detail=detail, users=len(users), targets=targets, edits=edits, user=next((plain(f) for f, _ in users.most_common() if f != node.file), None)))

    # 1 and 2: functions that other files call; half of them with a name that other declarations have too
    functions = p.functions()
    say(f'{language}: {len(functions)} functions used from at least two other files, {sum(c > 1 for _, c, _ in functions)} of them with a name that is declared more than once')
    seen = set()
    for case, change in (('rename', p.rename), ('remove', p.remove)):
        taken = set()
        for shared in (False, True):
            able = []
            for _, count, n in functions:
                if (count > 1) == shared and n.id not in seen and change(n)[0]:
                    able.append(n)
            for n in spread(able, (K + 1) // 2 if not shared else K // 2, taken):
                seen.add(n.id)
                add(case, n, change(n)[1], change(n)[0])
    # 5: another result type
    able = []
    for _, _, n in functions:
        found = p.result(n)
        if found:
            able.append((found[0], n, found))
    able.sort(key=lambda x: (-x[0], x[1].id))
    say(f'{language}: {len(able)} functions whose result type can be changed, {sum(x[0] > 0 for x in able)} of them with callers that go on with the result')
    first = {}
    for x in able:
        first.setdefault(x[1].file, x)
    able = list(first.values())
    for _, n, found in spread(able[:max(K * 2, len(able) // 3)], K, set(), lambda x: x[1].file):
        add('result', n, f'{found[2]} | {found[0]} links of its callers into the old type', found[1])
    # 4, 6 and 3: types that move
    paths = set()
    movable, subtypes, folders = [], collections.defaultdict(set), collections.defaultdict(lambda: collections.defaultdict(set))
    for t in p.types:
        for m in p.members[t.id]:
            folders[os.path.dirname(t.file)][m.name].add(t.id)
    for a, b, k, f, l in links:
        if k in ('extends', 'implements') and b.split('::', 1)[0] != f:
            subtypes[b].add(f)
    for t in p.types:
        if not p.good(t) or not re.fullmatch(r'[A-Za-z_]\w*', t.name) or not t.e or t.e - t.s > 900:
            continue
        users = p.users(t)
        if len(users) < 2 or not p.members[t.id]:
            continue
        made = p.move(t)
        if not made:
            skipped['not simple to move'] += 1
            continue
        if next(iter(made[1])) in paths:
            skipped['another type goes to the same new file'] += 1
            continue
        paths.add(next(iter(made[1])))
        shared = sum(len([f for f in p.use.get(m.id, ()) if f != t.file]) for m in p.members[t.id] if len(folders[os.path.dirname(t.file)][m.name] - {t.id}) > 0)
        movable.append((t, len(users), shared, len(subtypes[t.id]), made))
    say(f'{language}: {len(movable)} types with members and users in two other files can be moved, {sum(x[2] > 0 for x in movable)} of them with a used member whose name another type of the folder has, {sum(x[3] > 0 for x in movable)} with subtypes in other files; left out:', dict(skipped))
    gone = set()
    for case, by, number in (('shared', 2, K + 2), ('base', 3, K), ('move', 1, K)):
        able = sorted((x for x in movable if x[by] > 0 and x[0].id not in gone), key=lambda x: (-x[by], x[0].id))
        taken = set()
        for t, users, shared, subs, (old, new) in spread(able[:max(number * 3, len(able) // 2)], number, taken, lambda x: x[0].file):
            gone.add(t.id)
            add(case, t, f'to {next(iter(new))}; {len(p.members[t.id])} members, {shared} uses of members with a name of another type, subtypes in {subs} files', old, new)
    cases = {}
    back = lambda case: {s['file']: (files / s['file']).read_bytes() for s in sites[case]}
    join = lambda case, i: {k: v for s in sites[case] for k, v in s['edits'][i].items()}
    for case in ('rename', 'remove', 'result'):
        if sites[case]:
            states[case] = join(case, 0)
            cases[case] = [('changed', states[case], case), ('back', back(case), 'S0')]
    for case in ('move', 'shared', 'base'):
        if not sites[case]:
            continue
        old, new = join(case, 0), join(case, 1)
        none = {k: None for k in new}
        states.update({f'{case}-gone': old, f'{case}-twice': new, f'{case}-done': {**old, **new}})
        cases[f'{case}-old-first'] = [('old file saved', old, f'{case}-gone'), ('new file saved', new, f'{case}-done'), ('old file back', back(case), f'{case}-twice'), ('new file deleted', none, 'S0')]
        cases[f'{case}-new-first'] = [('new file saved', new, f'{case}-twice'), ('old file saved', old, f'{case}-done'), ('new file deleted', none, f'{case}-gone'), ('old file back', back(case), 'S0')]
        if case == 'shared':
            again = {}
            for s in sites[case]:
                if s['user'] and s['user'] not in old and s['user'].endswith(ENDINGS[language]):
                    lines = read(files / s['user'])
                    again[s['user']] = raw(lines + [('#' if language in HASH else '//') + ' Saved again.', ''])
            cases['shared-user-between'] = [('old file saved', old, 'shared-gone'), ('using file saved', again, 'shared-gone'), ('new file saved', new, 'shared-done')]
    for name, edits in states.items():
        tree = folder / f't-{name}'
        shutil.copytree(files, tree)
        for f, data in edits.items():
            (tree / f).parent.mkdir(parents=True, exist_ok=True)
            (tree / f).write_bytes(data)
    with open(folder / 'plan.pickle', 'wb') as f:
        pickle.dump(dict(language=language, states={k: sorted(v) for k, v in states.items()}, cases=cases, sites=dict(sites)), f)
    for case in ('rename', 'remove', 'result', 'move', 'shared', 'base'):
        say(f'\nPLACES {language} {case}: {len(sites[case])}')
        for i, s in enumerate(sites[case]):
            say(f'  {case} {i}: {plain(s["id"])} | used in {s["users"]} other files | {s["detail"]}')
            if os.environ.get('SHOW') and i < 2:
                for edit in s['edits']:
                    for name, data in edit.items():
                        was = read(files / name) if (files / name).exists() else []
                        for l in [x.rstrip()[:130] for x in difflib.unified_diff(was, data.decode('utf-8', 'replace').split('\n'), name, name, n=1, lineterm='')][:70 if was else 45]:
                            say('      ' + l)


def keep(path, links, nodes):
    with open(str(path) + '.part', 'wb') as f:
        pickle.dump((links, {n[0]: (n[3], n[4], n[1]) for n in nodes}), f, protocol=4)
    os.replace(str(path) + '.part', path)


def look(d):
    atexit.register(lambda: d.p.poll() is None and d.p.kill())   # it must not stay when something goes wrong later
    db = d.db()
    nodes = db.execute('SELECT id, kind, name, file_path, start_line, end_line FROM nodes WHERE view_gen = 0').fetchall()
    db.close()
    return d.links(), nodes


def fresh(folder, state, version, binary, port):
    d = languages.Daemon(folder / f'f-{state}-{version}', binary, port, [('one', folder / f't-{state}')])
    keep(folder / f'fresh-{state}-{version}.pickle', *look(d))
    d.stop()
    shutil.rmtree(d.root)


from passes import passes


def saves(folder, case, version, binary, port):
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    start = time.time()
    d = languages.Daemon(folder / f's-{case}-{version}', binary, port, [('one', folder / 't-S0')])
    keep(folder / f'saves-{case}-start-{version}.pickle', *look(d))
    for i, (title, files, _) in enumerate(plan['cases'][case]):
        at = time.time()
        for name, data in files.items():
            target = d.repo / name
            if data is None:
                target.unlink()
            else:
                target.parent.mkdir(parents=True, exist_ok=True)
                (d.root / 'tmp' / 'next').write_bytes(data)
                if target.exists():
                    shutil.copymode(target, d.root / 'tmp' / 'next')
                os.replace(d.root / 'tmp' / 'next', target)
            d.settle(15)
        keep(folder / f'saves-{case}-{i}-{version}.pickle', *look(d))
        say(f'{case} {version}: {time.time() - start:.0f} s, {title} ({len(files)} files)')
        for l in passes(d, at):
            say(f'   passes {case} {i} {version}: {l}')
    d.stop()
    shutil.rmtree(d.root)


def compare(folder, case):
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)

    def kept(name):
        with open(folder / f'{name}.pickle', 'rb') as f:
            return pickle.load(f)
    sites = plan['sites'][case.split('-')[0]]
    start = kept(f'fresh-S0-{OLD}')[0]
    dump, known_already, known_better = [], set(), set()
    for i, (title, files, state) in enumerate(plan['cases'][case]):
        head = f'{plan["language"]} | {case} | {title}'
        now, new, at = {}, {}, {}
        for v in (OLD, NEW):
            now[v], at[v] = kept(f'saves-{case}-{i}-{v}')
            new[v], more = kept(f'fresh-{state}-{v}')
            at[v] = {**more, **at[v]}
        four = lambda rows: {r[:4]: r for r in rows if known(r)}
        N, F = {v: four(now[v]) for v in now}, {v: four(new[v]) for v in new}
        lost, more = N[OLD].keys() - N[NEW].keys(), N[NEW].keys() - N[OLD].keys()
        a, b = {r for r in lost if r in F[NEW]}, {r for r in more if r not in F[NEW]}
        say(f'\n===== {head}, compared with a new index of the same files')
        for v in (OLD, NEW):
            say(f'  {v:9} {len(N[v])} links; missing {len(F[v].keys() - N[v].keys())}, too many {len(N[v].keys() - F[v].keys())}')
        for v in (OLD, NEW):
            gone = F[v].keys() - N[v].keys()
            say(f'    missing with {v}: by kind {dict(C(r[2] for r in gone).most_common(7))}; by file {[(plain(f), n) for f, n in C(r[3] for r in gone).most_common(4)]} of {len({r[3] for r in gone})} files; by target {[(plain(t), n) for t, n in C(r[1] for r in gone).most_common(3)]}')
        better_now = {r for r in more if r in F[NEW] and r not in known_better}
        known_better |= better_now
        say(f'  right only with the tested one for the first time in this case: {len(better_now)}, by kind {dict(C(r[2] for r in better_now).most_common(6))}')
        places = collections.defaultdict(set)
        own = {'repo/' + f for f in {s['file'] for s in sites} | {n for s in sites for n in (s['edits'][1] if len(s['edits']) > 1 else {})}}
        for j, s in enumerate(sites):
            for r in start:
                if r[1] in s['targets'] and r[3] not in own:
                    places[r[0], r[2], r[3], r[4]].add(j)
        score = {}
        for v in (OLD, NEW):
            score[v] = collections.defaultdict(lambda: [0, 0, 0])
            have, want = ({r for r in x if known(r) and (r[0], r[2], r[3], r[4]) in places} for x in (now[v], new[v]))
            for rows, n in ((have & want, 0), (want - have, 1), (have - want, 2)):
                for r in rows:
                    for j in places[r[0], r[2], r[3], r[4]]:
                        score[v][j][n] += 1
                        score[v]['all'][n] += 1
        say(f'  at the {len(places)} uses of the {len(sites)} places, as in the own new index | missing | too many: ' + '; '.join(f'{v} {score[v]["all"][0]} | {score[v]["all"][1]} | {score[v]["all"][2]}' for v in (OLD, NEW)))
        for j, s in enumerate(sites):
            if score[OLD][j] != score[NEW][j]:
                say(f'    place {j} {s["name"]}: ' + '; '.join(f'{v} {score[v][j]}' for v in (OLD, NEW)))
        lines = {v: collections.defaultdict(set) for v in now}
        want = {v: collections.defaultdict(set) for v in now}
        for v in now:
            for r in now[v]:
                lines[v][r[:4]].add(r[4])
            for r in new[v]:
                want[v][r[:4]].add(r[4])
        both = N[OLD].keys() & N[NEW].keys() & F[OLD].keys() & F[NEW].keys()
        stale = [r for r in both if lines[NEW][r] != want[NEW][r] and lines[OLD][r] == want[OLD][r]]
        better = sum(lines[OLD][r] != want[OLD][r] and lines[NEW][r] == want[NEW][r] for r in both)
        weaker = [r for r in both if now[NEW][N[NEW][r]] == 'text_matched' != new[NEW][F[NEW][r]] and now[OLD][N[OLD][r]] != 'text_matched']
        fresh_only = sum(r in F[OLD] for r in lost - a)
        say(f'  only {OLD} has it: {len(lost)} = {len(a)} that our new index has (A) + {fresh_only} that only its new index has + {len(lost) - len(a) - fresh_only} left over there')
        say(f'  only the tested one has it: {len(more)} = {len(b)} that our new index does not have (B) + {len(more) - len(b)} that it has')
        say(f'RESULT {head}: A missing only with the tested one {len(a)}, B too many only with the tested one {len(b)}, only the line is wrong {len(stale)} (the other way round {better}), only by name now {len(weaker)}')
        say('  A by kind:', dict(C(r[2] for r in a).most_common(12)), '| B by kind:', dict(C(r[2] for r in b).most_common(12)))
        index = {v: collections.defaultdict(list) for v in ('on', 'nn', 'of', 'nf')}
        wanted = {(r[0], r[2], r[3]) for r in a | b}
        for name, rows in (('on', now[OLD]), ('nn', now[NEW]), ('of', new[OLD]), ('nf', new[NEW])):
            for r, o in rows.items():
                if (r[0], r[2], r[3]) in wanted:
                    index[name][r[0], r[2], r[3]].append((r[4], plain(r[1]), o))

        def source(file, line):
            try:
                return read(folder / f't-{state}' / plain(file))[line - 1].strip()[:170] if line else ''
            except (OSError, IndexError):
                return '?'
        for group, rows, own_rows in (('A', a, now[OLD]), ('B', b, now[NEW])):
            by = OLD if group == 'A' else NEW
            fives = sorted((r for r in own_rows if r[:4] in rows), key=lambda r: tuple(map(str, r)))
            first = [r for r in fives if (group, r[:4]) not in known_already]
            if fives:
                say(f'  {group}: {len(first)} links for the first time in this case')
            shown = C()
            for r in fives:
                line = r[4]
                near = {name: sorted({(t, o) for l, t, o in index[name][r[0], r[2], r[3]] if l == line}) for name in index}
                place = at[by].get(r[1], ('', 0, ''))
                text = source(r[3], line)
                new_one = (group, r[:4]) not in known_already
                dump.append([case, i, group, *r, own_rows[r], text, place, near, new_one])
                if new_one and shown[r[2]] < 6 and sum(shown.values()) < 30:
                    shown[r[2]] += 1
                    say(f'    {group} {r[2]} {plain(r[3])}:{line}  {text}\n         {plain(r[0])} -> {plain(r[1])} [{own_rows[r]}] declared {plain(place[0])}:{place[1]}  {source(place[0], place[1]) if place[1] else ""}')
                    say('         here: ' + '; '.join(f'{title_} {[f"{t} [{o}]" for t, o in near[name]][:4]}' for name, title_ in (('on', OLD), ('nn', 'tested'), ('of', OLD + ' new index'), ('nf', 'tested new index'))))
            known_already |= {(group, r[:4]) for r in fives}
    if dump:
        data = base64.b64encode(gzip.compress(json.dumps(dump[:6000], separators=(',', ':')).encode('utf-8', 'replace'), 9)).decode()
        for j in range(0, len(data), 3000):
            say(f'ROWS {plan["language"]} {case} ' + data[j:j + 3000])


def everything(language, files, folder, older, newer):
    begin, limit = time.time(), float(os.environ.get('LIMIT', '150')) * 60
    binary, me = {OLD: older, NEW: newer}, [sys.executable, '-u', __file__]
    ports, lock, bad = queue.Queue(), threading.Lock(), []
    workers = int(os.environ.get('WORKERS', '4'))
    for i in range(workers):
        ports.put(7701 + i)
    r = subprocess.run([*me, 'choose', language, str(files), str(folder), older, '7700'])
    if r.returncode or os.environ.get('ONLY_CHOOSE') == '2':
        return ['choose'] if r.returncode else []
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    todo, needs = [('fresh', 'S0', NEW)], {}
    wanted = [c for c in plan['cases'] if c in os.environ.get('CASES', c).split(',')]
    if os.environ.get('ONLY_CHOOSE'):
        todo, wanted = [('fresh', s, OLD) for s in plan['states'] if s.endswith('-done')], []
    order = sorted(wanted, key=lambda c: ('shared-old-first', 'shared-user-between', 'move-old-first', 'base-old-first').index(c) if c in ('shared-old-first', 'shared-user-between', 'move-old-first', 'base-old-first') else 9)
    for case in order:
        states = {s for _, _, s in plan['cases'][case]}
        needs[case] = {('fresh', s, v) for s in states for v in (OLD, NEW)} | {('saves', case, v) for v in (OLD, NEW)}
        todo += [x for x in [('saves', case, OLD), ('saves', case, NEW)] + [('fresh', s, v) for s in sorted(states) for v in (OLD, NEW)] if x not in todo and x != ('fresh', 'S0', OLD)]
    done = {('fresh', 'S0', OLD)}

    def work(task):
        mode, what, version = task
        for attempt in (1, 2):
            if time.time() - begin > limit:
                return task, False, 'no time left'
            port = ports.get()
            try:
                r = subprocess.run([*me, mode, str(folder), what, version, binary[version], str(port)], capture_output=True, text=True, errors='replace')
            finally:
                ports.put(port)
            if r.returncode == 0:
                return task, True, r.stdout.strip()
            shutil.rmtree(folder / f'{mode[0]}-{what}-{version}', ignore_errors=True)
        return task, False, (r.stdout + r.stderr)[-1800:]
    with concurrent.futures.ThreadPoolExecutor(workers) as pool:
        for f in concurrent.futures.as_completed([pool.submit(work, t) for t in todo]):
            task, fine, text = f.result()
            say(f'-- {(time.time() - begin) / 60:.1f} min', *task, '' if fine else 'FAILED', text[-1800:] if text else '')
            if not fine:
                bad.append(' '.join(task))
                continue
            done.add(task)
            for case in [c for c in needs if needs[c] <= done]:
                del needs[case]
                if subprocess.run([*me, 'compare', str(folder), case]).returncode:
                    bad.append(f'compare {case}')
    for name in ('move', 'shared', 'base'):
        for v in (OLD, NEW):
            path = folder / f'fresh-{name}-done-{v}.pickle'
            if path.exists():
                with open(path, 'rb') as f:
                    at = pickle.load(f)[1]
                for j, s in enumerate(plan['sites'].get(name, ())):
                    target = 'repo/' + next(iter(s['edits'][1]))
                    there = [i for i in at if i.startswith(target + '::')]
                    say(f'  MOVED {name} {j} {s["name"]}: in the new index of {v} the new file has the type: {target + "::" + s["id"].split("::", 1)[1] in at}, members {sum(".".join(i.split("::", 1)[1].split(".")[:-1]) == s["id"].split("::", 1)[1] for i in there)} of {len(s["targets"]) - 1}; the old file still has it: {s["id"] in at}')
    return bad


if __name__ == '__main__':
    mode, *rest = sys.argv[1:]
    try:
        if mode == 'all':
            language, files, folder, older, newer = rest
            P(folder).mkdir(parents=True)
            bad = everything(language, P(files).resolve(), P(folder).resolve(), str(P(older).resolve()), str(P(newer).resolve()))
            say(f'RESULT {language} is ' + ('complete' if not bad else 'NOT COMPLETE: ' + '; '.join(bad)))
            sys.exit(bool(bad))
        elif mode == 'choose':
            choose(rest[0], P(rest[1]), P(rest[2]), rest[3], int(rest[4]))
        elif mode == 'fresh':
            fresh(P(rest[0]), rest[1], rest[2], rest[3], int(rest[4]))
        elif mode == 'saves':
            saves(P(rest[0]), rest[1], rest[2], rest[3], int(rest[4]))
        else:
            compare(P(rest[0]), rest[1])
    except Exception:
        traceback.print_exc()
        sys.exit(1)
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do
  curl -fsSL --retry 5 --retry-all-errors -o "$work/download/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || exit 1
done
(cd "$work/download" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || exit 1
tar -xzf "$work/download/gortex_linux_amd64.tar.gz" -C "$work/download" || exit 1
cp "$(find "$work/download" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || exit 1
git worktree add -q --detach "$work/src" "$new" && (cd "$work/src" && go build -o "$work/gortex-current" ./cmd/gortex) || { echo "RESULT BAD build of $new"; exit 1; }
base=85e60290d5f1f037658b09d5a66ab7f14fa072eb; echo "base: $base"
git cat-file -e "$base^{commit}" 2>/dev/null || git fetch -q --depth 1 origin "$base" || exit 1
git worktree add -q --detach "$work/base" "$base" && (cd "$work/base" && go build -o "$work/gortex-base" ./cmd/gortex) || { echo "RESULT BAD build of $base"; exit 1; }
declare -A project=(
  [typescript]="vuejs/core cb2be66e95121a26a3ed27eda0810cd397b95ac5"
  [python]="sqlalchemy/sqlalchemy ee6b3f96209770b7f491e0d87604255829d666c9"
  [java]="apache/commons-lang 9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2"
  [csharp]="JamesNK/Newtonsoft.Json 52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa"
  [c]="redis/redis 048c952b2e2625af56ed152431a18556804a322d"
  [cpp]="fmtlib/fmt 208219daff58f2a7438f6931cc2ddc358acf33ef"
  [rust]="tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9"
  [php]="composer/composer d188823570c1b64623d06a411133076d1ddf38d1"
  [ruby]="rubocop/rubocop cf640b13c8f29faf22ae0ee6f01abac38805f0f5"
  [kotlin]="Kotlin/kotlinx.coroutines c4b492a719ab8e944c183cb7f00d8ba494fc2715"
  [javascript]="eslint/eslint a317552d1ecd184c5ec85c3feccf66235ac58cc9"
  [dart]="felangel/bloc 57a02264a155b6146deffbce7c0f19a4d8b2bbb5"
  [scala]="typelevel/cats f5b36d257b2e863b144a755ac11332ba394bc1d2"
  [swift]="apple/swift-nio cb3283c667031003bd44254e15b725467ae444ac"
)
small() { python3 -u "$work/deleted.py" "$work/small-$1" "v0.64.14=$work/gortex-v0.64.14,tested=$work/gortex-current" "$1" 2>&1; }
real() {
  read -r name commit <<< "${project[cpp]}"
  files="$work/files-cpp"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD || exit 1
  mv "$files/.git" "$work/history-cpp"
  find "$files" -type l -delete
  python3 -u "$work/moves.py" all cpp "$files" "$work/cpp" "$work/gortex-v0.64.14" "$work/gortex-current" 2>&1
}
two="v0.64.14=$work/gortex-v0.64.14,tested=$work/gortex-current"
read -r name commit <<< "${project[rust]}"
files="$work/files-one"
git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD || exit 1
mv "$files/.git" "$work/history-one"
find "$files" -type l -delete
case "${PART:?}" in
  1) python3 -u "$work/rustopen.py" "$work/open" "v0.64.14=$work/gortex-v0.64.14,candidate=$work/gortex-current" 2>&1 ;;
  *) exit 2 ;;
esac
