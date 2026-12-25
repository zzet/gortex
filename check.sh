#!/bin/bash
# Rust: types move to new files, the old files keep a `pub use`, the calling files do not change. Which right links are missing afterwards, by kind of link and by
# form of the call, and what does find_usages list? Part 1: three types with one branch switch. Part 2: one type by ordinary saves. With v0.64.14, a base commit and the tested commit.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m
mkdir -p "$work/download"
failed=()
new=$(git rev-parse HEAD^); echo "tested: $new"
sed -n 's/^model name[^:]*: /processor: /p' /proc/cpuinfo | head -1; free -m | sed -n 2p; df -h "$work" | tail -1
base=85e60290d5f1f037658b09d5a66ab7f14fa072eb; echo "base: $base"
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
languages=(rust); export WORKERS=3 LIMIT=150
case "${PART:?}" in 9) place="tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9" ;; 1|2) place="clap-rs/clap 54fac10c7b2287eed9eff478105f86dc69aaf0a4" ;; *) exit 2 ;; esac
case "$PART" in
  1|2) export SITES=1 ONLY_CHOOSE=2 ;;
esac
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
cat > "$work/moves.py" <<'PY'
"""What saves that rename, remove and move things do to the links of a project.

moves.py all <language> <files> <folder> <older binary> <newer binary>   everything for one project
moves.py choose|fresh|saves|compare ...                                  its steps, each in a process of its own

The older version indexes the project; from its links the places are chosen. Every state of the files that occurs gets a
new index with both versions. Then each version gets the saves one after the other, waits 15 quiet seconds after each
one, and its links are compared with its own new index of the same files, and with the other version at that moment.
"""
import atexit, base64, collections, concurrent.futures, difflib, functools, gzip, json, os, pathlib, pickle, queue, re, shutil, sqlite3, subprocess, sys, threading, time, traceback
sys.path.insert(0, str(pathlib.Path(__file__).parent))
import languages
say, C, P = languages.say, collections.Counter, pathlib.Path
K = int(os.environ.get('SITES', '6'))
OLD, NEW = os.environ.get('OLD', 'base'), 'candidate'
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
        sites[case].append(dict(id=node.id, name=node.name, file=plain(node.file), detail=detail, users=len(users), targets=targets, edits=edits, user=next((plain(f) for f, _ in users.most_common() if f != node.file), None), files=[plain(f) for f, _ in users.most_common() if f != node.file]))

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
    used = {plain(b.split('::')[0]) for a, b, k, f, l in links if '::' in b and b.split('::')[0] != f}
    late = [f for f, _ in C(f for s in sites['remove'] for f in s['files']).most_common() if f.endswith(ENDINGS[language]) and f not in used and f not in states.get('remove', {})][:12]
    say(f'{language}: {len(late)} files call a removed function and nothing uses them:', late)
    if late:
        states['late-start'] = {**states['remove'], **{f: b'// Nothing here yet.\n' for f in late}}
        cases['remove-late'] = [('calling files saved', {f: (files / f).read_bytes() for f in late}, 'remove'), ('called functions saved', back('remove'), 'S0')]
    for case in ('move', 'shared', 'base'):
        if not sites[case]:
            continue
        old, new = join(case, 0), join(case, 1)
        none = {k: None for k in new}
        states.update({f'{case}-gone': old, f'{case}-twice': new, f'{case}-done': {**old, **new}})
        cases[f'{case}-old-first'] = [('old file saved', old, f'{case}-gone'), ('new file saved', new, f'{case}-done'), ('old file back', back(case), f'{case}-twice'), ('new file deleted', none, 'S0')]
        cases[f'{case}-new-first'] = [('new file saved', new, f'{case}-twice'), ('old file saved', old, f'{case}-done'), ('new file deleted', none, f'{case}-gone'), ('old file back', back(case), 'S0')]
        if case == 'shared':
            states['shared-away'] = {s['file']: None for s in sites[case]}
            cases['shared-away'] = [('files deleted', states['shared-away'], 'shared-away'), ('files put back', back(case), 'S0')]
            for n in (1, 2, 3):
                cases[f'shared-round{n}'] = [(f'three types moved by a branch switch, round {n}', {**old, **new}, 'shared-done'), (f'switched back, round {n}', {**back(case), **none}, 'S0')]
            one = sites[case][0]['file']
            two, data = os.path.join(os.path.dirname(one), 'moved_' + os.path.basename(one)), (files / one).read_bytes()
            if not (files / two).exists():
                states['shared-file'] = {one: None, two: data}
                for n, first in (('A', 'new file first'), ('B', 'deletion first')):
                    cases[f'shared-switch{n}'] = [(f'one file moved by a branch switch, {first}', states['shared-file'], 'shared-file'), (f'switched back, {first}', {one: data, two: None}, 'S0')]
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
            (tree / f).write_bytes(data) if data is not None else (tree / f).unlink()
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
    d = languages.Daemon(folder / f's-{case}-{version}', binary, port, [('one', folder / ('t-late-start' if case == 'remove-late' else 't-S0'))])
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


def call(d, tool, short=True, **args):
    r = subprocess.run([d.binary, 'call', tool, '--json', json.dumps(args), '--index', str(d.repo), *(['--format', 'json', '--quiet'] if short else [])],
                       cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
    return ' '.join((r.stdout + ('' if short else ' ' + r.stderr)).split()) or f'exit {r.returncode}: ' + ' '.join(r.stderr.split())[:300]


def watch(d, moves, events, stop):
    """Reads the store all the time and writes down when a type is gone from its old file and when it is in its new one."""
    db, state, begin = sqlite3.connect(f'file:{d.store}?mode=ro', uri=True, timeout=30), {}, time.time()
    while not stop.is_set():
        try:
            for old, new, name in moves:
                for word, f in (('old file', old), ('new file', new)):
                    there = db.execute('SELECT count(*) FROM nodes WHERE view_gen = 0 AND id = ?', (f'repo/{f}::{name}',)).fetchone()[0] > 0
                    if state.setdefault((name, word), there) != there:
                        state[name, word] = there
                        events.append(f'+{time.time() - begin:.1f} s {word} of {name} ' + ('read, type there' if there else 'read, type gone'))
        except sqlite3.OperationalError as e:
            events.append(str(e)[:60])
        time.sleep(0.05)
    db.close()


def rounds(folder, version, binary, port):
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    d = languages.Daemon(folder / f's-new-{version}', binary, port, [('one', folder / 't-shared-done')])
    for s in plan['sites']['shared']:
        a = json.loads(call(d, 'find_usages', id=f"repo/{next(iter(s['edits'][1]))}::{s['name']}.new"))
        say(f"ROUND 0 | {version} | new index of the switched files | find_usages {s['name']}::new: {a.get('total_edges')} (name_only {a.get('name_only_candidates')})")
    d.stop()
    shutil.rmtree(d.root)
    d = languages.Daemon(folder / f's-rounds-{version}', binary, port, [('one', folder / 't-S0')])
    start = look(d)
    d.git('checkout', '-q', '-b', 'stay')
    side = folder / f'side-{version}'
    subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
    for name, data in plan['cases']['shared-round1'][0][1].items():
        (side / name).parent.mkdir(parents=True, exist_ok=True)
        (side / name).write_bytes(data)
    for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'move')):
        subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
    d.git('fetch', '-q', str(side), 'next:next')
    d.settle(10)
    moves = [(s['file'], next(iter(s['edits'][1])), s['name']) for s in plan['sites']['shared']]
    for n in range(1, 4):
        for i, branch in enumerate(('next', 'stay')):
            events, stop = [], threading.Event()
            t = threading.Thread(target=watch, args=(d, moves, events, stop))
            t.start()
            time.sleep(1)
            at = time.time()
            d.git('checkout', '-q', branch)
            d.settle(15)
            stop.set()
            t.join()
            keep(folder / f'saves-shared-round{n}-{i}-{version}.pickle', *look(d))
            listed = {}
            for old, new, name in moves:
                a = json.loads(call(d, 'find_usages', id=f'repo/{old if i else new}::{name}.new'))
                listed[f'{name}::new'] = (a.get('total_edges'), a.get('name_only_candidates'))
            say(f'ROUND {n} | {version} | {("switched", "switched back")[i]} | order: {"; ".join(events)} | passes {[x.split(",")[0] for x in passes(d, at)]} | find_usages (name_only): {listed}')
        call(d, 'index_repository', path=str(d.repo))
        d.settle(15)
        same = {r[:4] for r in look(d)[0] if known(r)} ^ {r[:4] for r in start[0] if known(r)}
        say(f'ROUND {n} | {version} | index_repository: {len(same)} links differ from the first index')
    d.stop()
    shutil.rmtree(d.root)
    shutil.rmtree(side)


def first_pass(d, since):
    """What the first pass since then handled: a deletion, a new or changed file, or both."""
    found, seen = [], set()
    for name in ('stdout.txt', 'daemon.log'):
        if (d.root / name).exists():
            for line in open(d.root / name, errors='replace'):
                if line in seen or 'scoped_discovery' not in line or 'complete' not in line:
                    continue
                seen.add(line)
                j = json.loads(line)
                gone, new = j.get('deleted_files') or 0, j.get('changed_files') or 0
                if j.get('ts', 0) >= since and (gone or new):
                    found.append((j['ts'], 'both' if gone and new else 'B' if gone else 'A'))
    return ''.join(x for _, x in sorted(found)) or 'nothing'


def switches(folder, version, binary, port):
    """One file moves with a branch switch and comes back, in rounds; keeps the first round of every order."""
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    begin = time.time()
    d = languages.Daemon(folder / f's-switch-{version}', binary, port, [('one', folder / 't-S0')])
    start = look(d)
    d.git('checkout', '-q', '-b', 'stay')
    side = folder / f'side-{version}'
    subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
    for name, data in plan['cases']['shared-switchA'][0][1].items():
        (side / name).write_bytes(data) if data is not None else (side / name).unlink()
    for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'move')):
        subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
    d.git('fetch', '-q', str(side), 'next:next')
    d.settle(10)
    have = C()
    for n in range(int(os.environ.get('ROUNDS', '12'))):
        for i, branch in enumerate(('next', 'stay')):
            at = time.time()
            d.git('checkout', '-q', branch)
            d.settle(15)
            order, now = first_pass(d, at), look(d)
            links = sum(known(r) for r in now[0])
            have[i, order[0]] += 1
            say(f'   round {n + 1} | {version} | {("there", "back")[i]} | order {order} | {links} links')
            if have[i, order[0]] == 1 and order[0] in 'AB':
                keep(folder / f'saves-shared-switch{order[0]}-{i}-{version}.pickle', *now)
        call(d, 'index_repository', path=str(d.repo))
        d.settle(15)
        same = {r[:4] for r in look(d)[0] if known(r)} ^ {r[:4] for r in start[0] if known(r)}
        if same:
            say(f'   round {n + 1} | {version} | {len(same)} links differ between the first index and index_repository')
        if n >= 3 and all(have[i, o] for i in (0, 1) for o in 'AB') or time.time() - begin > 80 * 60:
            break
    say(f'SWITCHES {version}: rounds per order, there A (new file first) {have[0, "A"]}, B (deletion first) {have[0, "B"]}; back A {have[1, "A"]}, B {have[1, "B"]}')
    d.stop()
    shutil.rmtree(d.root)
    shutil.rmtree(side)


def compare(folder, case):
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)

    def kept(name):
        with open(folder / f'{name}.pickle', 'rb') as f:
            return pickle.load(f)
    sites = plan['sites'][case.split('-')[0]]
    start = kept('fresh-S0-v0.64.14')[0]
    dump, known_already, known_better = [], set(), set()
    for i, (title, files, state) in enumerate(plan['cases'][case]):
        head = f'{plan["language"]} | {case} | {title}'
        now, new, at = {}, {}, {}
        absent = [v for v in (OLD, NEW) if not (folder / f'saves-{case}-{i}-{v}.pickle').exists()]
        if absent:
            say(f'RULE {head}: NOT COMPARED, this order did not occur with {absent}')
            continue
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
            if True:
                say(f'    place {j} {s["name"]}: ' + '; '.join(f'{v} {score[v][j]}' for v in (OLD, NEW)))
        for v in (OLD, NEW):
            say(f'    marks of the links into place 0 with {v}: {dict(C(now[v][r] or "guess" for r in now[v] if known(r) and (r[0], r[2], r[3], r[4]) in places and 0 in places[r[0], r[2], r[3], r[4]] and r[1] in sites[0]["targets"]))}')
        lost_right, new_wrong = {r for r in lost if r in F[OLD] or r in F[NEW]}, {r for r in more if r not in F[OLD] and r not in F[NEW]}
        say(f'RULE {head}: right links of the base missing with the candidate {len(lost_right)} {dict(C(r[2] for r in lost_right).most_common())}; wrong links only with the candidate {len(new_wrong)} {dict(C(r[2] for r in new_wrong).most_common())}; '
            f'right only with the candidate {len({r for r in more if r in F[NEW]})}, wrong only with the base {len({r for r in lost if r not in F[OLD] and r not in F[NEW]})}; the new indexes: only base {len(F[OLD].keys() - F[NEW].keys())}, only candidate {len(F[NEW].keys() - F[OLD].keys())}')
        def source(r):
            try:
                return (folder / f't-{state}' / plain(r[3])).read_text(errors='replace').splitlines()[r[4] - 1].strip()[:150]
            except (OSError, IndexError, TypeError):
                return '?'
        for word, rows, own in (('MISSING right call', lost_right, N[OLD]), ('NEW wrong call', new_wrong, N[NEW])):
            calls = sorted(r for r in rows if r[2] == 'calls')
            for r in calls[:40]:
                say(f'CALL {word} | {case} | {title} | {plain(own[r][3])}:{own[r][4]} | {plain(r[0]).split("::")[-1]} -> {plain(r[1])} | {source(own[r])}')
            if len(calls) > 40:
                say(f'CALL {word} | {case} | {title} | {len(calls) - 40} more')
        if OLD != 'v0.64.14' and (folder / f'saves-{case}-{i}-v0.64.14.pickle').exists():
            other = four(kept(f'saves-{case}-{i}-v0.64.14')[0])
            gap = {r for r in other if r in F[NEW] and r not in N[OLD]}
            again = gap & N[NEW].keys()
            say(f'GAIN {head}: {len(gap)} right links that v0.64.14 has and the base does not {dict(C(r[2] for r in gap).most_common())}; {len(again)} of them are back with the tested commit {dict(C(r[2] for r in again).most_common())}')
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
    binary, me = {OLD: older, NEW: newer, 'v0.64.14': os.environ['CHOOSER']}, [sys.executable, '-u', __file__]
    ports, lock, bad = queue.Queue(), threading.Lock(), []
    workers = int(os.environ.get('WORKERS', '4'))
    for i in range(workers):
        ports.put(7701 + i)
    r = subprocess.run([*me, 'choose', language, str(files), str(folder), os.environ['CHOOSER'], '7700'], env={**os.environ, 'OLD': 'v0.64.14'})
    if r.returncode or os.environ.get('ONLY_CHOOSE') == '2':
        return ['choose'] if r.returncode else []
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    todo, needs = [], {}
    run_of = lambda case: 'shared-switch' if case.startswith('shared-switch') else 'shared-rounds' if case.startswith('shared-round') else case
    wanted = [c for c in plan['cases'] if c in os.environ.get('CASES', c).split(',')]
    if os.environ.get('ONLY_CHOOSE'):
        todo, wanted = [('fresh', s, OLD) for s in plan['states'] if s.endswith('-done')], []
    order = sorted(wanted, key=lambda c: ('shared-old-first', 'shared-user-between', 'move-old-first', 'base-old-first').index(c) if c in ('shared-old-first', 'shared-user-between', 'move-old-first', 'base-old-first') else 9)
    for case in order:
        states = {s for _, _, s in plan['cases'][case]}
        needs[case] = {('fresh', s, v) for s in states for v in (OLD, NEW, 'v0.64.14') if (s, v) != ('S0', 'v0.64.14')} | {('saves', run_of(case), v) for v in (OLD, NEW, 'v0.64.14')}
        todo += [x for x in [('saves', run_of(case), OLD), ('saves', run_of(case), NEW)] + [('fresh', s, v) for s in sorted(states) for v in (OLD, NEW)] if x not in todo]
        todo += [x for x in [('saves', run_of(case), 'v0.64.14')] if x not in todo] + [('fresh', s, 'v0.64.14') for s in sorted(states) if s != 'S0' and ('fresh', s, 'v0.64.14') not in todo]
    done = set()
    bad += [f'no places for {c}' for c in os.environ['CASES'].split(',') if c not in plan['cases']]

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
            say(f'-- {(time.time() - begin) / 60:.1f} min', *task, '' if fine else 'FAILED', text[-9000:] if text else '')
            if not fine:
                bad.append(' '.join(task))
                continue
            done.add(task)
            for case in [c for c in needs if needs[c] <= done]:
                del needs[case]
                if subprocess.run([*me, 'compare', str(folder), case]).returncode:
                    bad.append(f'compare {case}')
                r = subprocess.run([*me, 'compare', str(folder), case], env={**os.environ, 'OLD': 'v0.64.14'}, capture_output=True, text=True, errors='replace')
                if r.returncode:
                    bad.append(f'compare {case} with v0.64.14: {r.stderr[-300:]}')
                for l in r.stdout.splitlines():
                    if l.startswith('RULE') or 'uses of the' in l:
                        say('AGAINST v0.64.14 ' + l.strip().replace('right links of the base', 'right links of v0.64.14').replace('with the base', 'with v0.64.14').replace('only base', 'only v0.64.14'))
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
            if rest[1] == 'shared-rounds':
                rounds(P(rest[0]), rest[2], rest[3], int(rest[4]))
            elif rest[1] == 'shared-switch':
                switches(P(rest[0]), rest[2], rest[3], int(rest[4]))
            else:
                saves(P(rest[0]), rest[1], rest[2], rest[3], int(rest[4]))
        else:
            compare(P(rest[0]), rest[1])
    except Exception:
        traceback.print_exc()
        sys.exit(1)
PY
cat > "$work/testslinks.py" <<'PY'
"""Every `tests` link that only the candidate has after a save: does it follow from a call of the same function to the same target, and does a new index have that call too?"""
import os, pathlib, pickle, sys
F = pathlib.Path(sys.argv[1])
CALLS, T = ('calls', 'spawns'), ('tests',)
say = lambda *x: print(*x, flush=True)


def kept(name):
    with open(F / f'{name}.pickle', 'rb') as f:
        return {r: o for r, o in pickle.load(f)[0].items() if 'unresolved' not in r[1]}


four = lambda rows, kinds: {r[:4] for r in rows if r[2] in kinds}
pairs = lambda rows, kinds: {r[:2] for r in rows if r[2] in kinds}
with open(F / 'plan.pickle', 'rb') as f:
    plan = pickle.load(f)
for case in [c for c in plan['cases'] if c in os.environ.get('CASES', c).split(',')]:
    for i, (title, _, state) in enumerate(plan['cases'][case]):
        if not all((F / f'saves-{case}-{i}-{v}.pickle').exists() for v in ('base', 'candidate', 'v0.64.14')):
            say(f'RULE tests | {case} | {title}: NOT COMPARED, this order did not occur with every version')
            continue
        now = {v: kept(f'saves-{case}-{i}-{v}') for v in ('base', 'candidate', 'v0.64.14')}
        new = {v: kept(f'fresh-{state}-{v}') for v in ('base', 'candidate', 'v0.64.14')}
        extra = four(now['candidate'], T) - four(now['base'], T) - four(new['candidate'], T) - four(new['base'], T)
        here, there = pairs(now['candidate'], CALLS), pairs(new['candidate'], CALLS)
        no_here, no_there = {r for r in extra if r[:2] not in here}, {r for r in extra if r[:2] not in there}
        say(f'RULE tests | {case} | {title}: {len(extra)} tests links only with the candidate; without a call or spawn from the same function to the same target in its own store: {len(no_here)}; without one in the new index of the same files: {len(no_there)}')
        lines = {r[:4]: r[4] for r in now['candidate'] if r[2] == 'tests'}
        for name, rows in (('own store', no_here), ('new index', no_there)):
            for r in sorted(rows)[:150]:
                try:
                    text = (F / f't-{state}' / r[3].replace('repo/', '', 1)).read_text(errors='replace').splitlines()[lines[r] - 1].strip()[:140]
                except (OSError, IndexError, TypeError):
                    text = '?'
                say(f'   no call in the {name}: {r[0]} -> {r[1]} | {r[3]}:{lines[r]} {text}')
        old = pairs(now['v0.64.14'], T)
        say(f'  {case} | {title}: of these {len(extra)}, v0.64.14 has {sum(r[:2] in old for r in extra)} as tests links after the same save')
say('RESULT tests complete')
PY
cat > "$work/breakdown.py" <<'PY'
"""Types that move to new files while the old files keep a `pub use`: which right links are missing afterwards, by kind and by form of the call?"""
import collections, concurrent.futures, json, os, pathlib, pickle, random, re, shutil, subprocess, sys, threading, time, traceback
import languages, moves
P = pathlib.Path
C = collections.Counter
VERSIONS = ('v0.64.14', '85e60290d', 'tested')


def say(*text):
    sys.stdout.write(' '.join(map(str, text)) + '\n')
    sys.stdout.flush()


def marks(b):
    """The marks of a link that are texts or yes/no."""
    if not b or b[0] != 0:
        try:
            return {k: v for k, v in json.loads(b).items() if isinstance(v, (str, bool))} if b else {}
        except ValueError:
            return {'?': 'unreadable'}
    at, out = [2], {}

    def number():
        n = shift = 0
        while True:
            x = b[at[0]]
            at[0] += 1
            n |= (x & 127) << shift
            shift += 7
            if x < 128:
                return n

    def take(n):
        at[0] += n
        return b[at[0] - n:at[0]]

    def value(tag):
        if tag == 1: return None
        if tag in (2, 11): return take(number()).decode('utf-8', 'replace')
        if tag == 3: return bool(take(1)[0])
        if tag in (4, 5, 12): return number()
        if tag == 6: return take(8)
        if tag == 7: return [take(number()).decode('utf-8', 'replace') for _ in range(number())]
        if tag == 8: return body()
        if tag == 9: return [body() for _ in range(number())]
        if tag == 10: return [value(take(1)[0]) for _ in range(number())]
        if tag == 13: return take(8 * number())
        raise ValueError(tag)

    def body():
        found = {}
        for _ in range(number()):
            k = take(number()).decode('utf-8', 'replace')
            found[k] = value(take(1)[0])
        return found
    try:
        return {k: v for k, v in body().items() if isinstance(v, (str, bool))}
    except (IndexError, ValueError):
        return {'?': 'unreadable'}


KEEP = ('rust_path', 'rust_bare_call', 'rust_recv', 'receiver_type', 'rust_recv_expr', 'restub_prev_to', '?')


def read(d):
    """{(source, target, kind, file, line): (origin, marks)}"""
    db = d.db()
    keys = 'from_key' in {c[1] for c in db.execute('PRAGMA main.table_info(edges)')}
    text = lambda table, key: f'(SELECT text FROM {table} WHERE key = {key})'
    rows = db.execute(f"SELECT {text('symbol_ids', 'from_key')}, {text('symbol_ids', 'to_key')}, kind, {text('edge_paths', 'file_key')}, line, origin, meta FROM main.edges WHERE view_gen = 0" if keys
                      else "SELECT from_id, to_id, kind, file_path, line, origin, meta FROM main.edges WHERE view_gen = 0")
    out = {(a, b, k, f or '', l or 0): (o or 'guess', {x: y for x, y in marks(m).items() if x in KEEP}) for a, b, k, f, l, o, m in rows}
    db.close()
    return out


def form(m):
    return ('with a path' if m.get('rust_path') else 'plain' if m.get('rust_bare_call') else 'on self' if m.get('rust_recv') else 'on a typed value (receiver_type)' if m.get('receiver_type')
            else 'on an expression (rust_recv_expr)' if m.get('rust_recv_expr') else 'no mark')


name = lambda to: re.split(r'[.:/]', to)[-1]
plain = lambda x: x.removeprefix('repo/')


def daemon(folder, what, version, port, tree):
    return languages.Daemon(folder / f'd-{what}-{version}', BINARY[version], port, [('one', tree)])


def ask(d, functions):
    out = {}
    for f in functions:
        a = json.loads(moves.call(d, 'find_usages', id=f))
        out[f] = (a.get('total_edges') or len(a.get('edges') or []), a.get('name_only_candidates'), a.get('heuristic_suppressed'))
    return out


def new_index(folder, state, version, port):
    d = daemon(folder, f'new-{state}', version, port, folder / f't-{state}')
    rows = read(d)
    if version == 'v0.64.14':
        inside = tuple(f'repo/{f}::{n}.' for f, n in TYPES[state])
        used = C(b for a, b, k, f, l in rows if k == 'calls' and b.startswith(inside) and f != b.split('::')[0])
        with open(folder / f'functions-{state}.pickle', 'wb') as f:
            pickle.dump([x for x, _ in used.most_common(14)], f)
    with open(folder / f'new-{state}-{version}.pickle', 'wb') as f:
        pickle.dump((rows, d.port if hasattr(d, 'port') else port), f)
    say(f'-- new index {state} {version}: {len(rows)} links')
    READY[state, version].set()
    READY[state, 'v0.64.14'].wait(1500)
    with open(folder / f'functions-{state}.pickle', 'rb') as f:
        answers = ask(d, pickle.load(f))
    with open(folder / f'asked-new-{state}-{version}.pickle', 'wb') as f:
        pickle.dump(answers, f)
    d.stop()
    shutil.rmtree(d.root)


def move_types(folder, way, state, version, port):
    READY[state, 'v0.64.14'].wait(1500)
    d = daemon(folder, way.replace(' ', '-').replace(',', ''), version, port, folder / 't-S0')
    old, new = EDITS[state]
    put = lambda files: [((d.repo / f).parent.mkdir(parents=True, exist_ok=True), (d.repo / f).write_bytes(data)) for f, data in files.items()]
    at = time.time()
    if way == 'branch switch':
        side = folder / f'side-{version}'
        d.git('checkout', '-q', '-b', 'stay')
        subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
        for f, data in {**old, **new}.items():
            (side / f).parent.mkdir(parents=True, exist_ok=True)
            (side / f).write_bytes(data)
        for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'move')):
            subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
        d.git('fetch', '-q', str(side), 'next:next')
        d.settle(10)
        at = time.time()
        d.git('checkout', '-q', 'next')
    elif way == 'saved, new file first':
        put(new)
        d.settle(15)
        put(old)
    elif way == 'saved, old file first':
        put(old)
        d.settle(15)
        put(new)
    else:
        put({**new, **old})
    d.settle(15)
    rows = read(d)
    with open(folder / f'functions-{state}.pickle', 'rb') as f:
        answers = ask(d, pickle.load(f))
    with open(folder / f'way-{way}-{version}.pickle', 'wb') as f:
        pickle.dump((rows, answers), f)
    say(f'-- {way} {version}: {len(rows)} links, passes {[x.split(",")[0] for x in moves.passes(d, at)]}')
    d.stop()
    shutil.rmtree(d.root)


def report(folder, way, state):
    def stored(n):
        with open(folder / f'{n}.pickle', 'rb') as f:
            return pickle.load(f)
    now, asked, new, asked_new = {}, {}, {}, {}
    for v in VERSIONS:
        now[v], asked[v] = stored(f'way-{way}-{v}')
        new[v], asked_new[v] = stored(f'new-{state}-{v}')[0], stored(f'asked-new-{state}-{v}')
    inside = tuple(f'repo/{f}::{n}' + end for f, n in TYPES[state] for end in ('.', ''))
    of_type = lambda b: any(b == x or b.startswith(x + '.') for x in inside if not x.endswith('.'))
    own = {f'repo/{f}' for part in EDITS[state] for f in part}
    head = f'{state} | {way}'
    R = {v: {r for r in new[v] if of_type(r[1]) and r[3] not in own} for v in VERSIONS}
    say(f'\n===== {head}: links from other files to the moved types and their members')
    for v in VERSIONS:
        extra = {r for r in now[v] if of_type(r[1]) and r[3] not in own} - R[v]
        say(f'RULE {head} | {v}: new index {len(R[v])}, right after the change {len(R[v] & now[v].keys())}, missing {len(R[v] - now[v].keys())}, too many {len(extra)}')
    say(f'RULE {head} | the new indexes of 85e60290d and the tested commit differ in {len(R["85e60290d"] ^ R["tested"])} of these links, v0.64.14 and the tested commit in {len(R["v0.64.14"] ^ R["tested"])}')
    lost = {v: R[v] - now[v].keys() for v in VERSIONS}
    say(f'RULE {head} | missing in 85e60290d and in the tested commit {len(lost["85e60290d"] & lost["tested"])}, only in 85e60290d {len(lost["85e60290d"] - lost["tested"])}, only in the tested commit {len(lost["tested"] - lost["85e60290d"])}')
    lines = {}

    def source(r):
        f = plain(r[3])
        if f not in lines:
            try:
                lines[f] = (folder / f't-{state}' / f).read_text(errors='replace').splitlines()
            except OSError:
                lines[f] = []
        return lines[f][r[4] - 1].strip() if 0 < r[4] <= len(lines[f]) else '?'

    def written(r):
        n, text = re.escape(name(r[1])), source(r)
        if re.search(r'::\s*(<[^()]*>::)?' + n + r'\s*(::<[^()]*>)?\(', text):
            return 'Type::name()'
        m = re.search(r'(.?)\.\s*' + n + r'\s*(::<[^()]*>)?\(', text)
        if m:
            return '.name() on the result of a call' if m[1] in ('', ')', '?') or text.startswith('.' + name(r[1])) else '.name() on a value'
        return 'name()' if re.search(r'\b' + n + r'\s*\(', text) else 'not on this line'
    for v in ('tested', '85e60290d'):
        at = collections.defaultdict(list)
        for r, (o, m) in now[v].items():
            at[r[0], r[2], r[3], r[4]].append((r[1], o, m))

        def state_of(r):
            same = [x for x in at[r[0], r[2], r[3], r[4]] if name(x[0]) == name(r[1])]
            if any('unresolved' in x[0] for x in same):
                return 'open, parked' if any('unresolved' in x[0] and x[2].get('restub_prev_to') for x in same) else 'open'
            return 'leads elsewhere' if same else 'row is missing'
        for title, rows in (('missing, but v0.64.14 has it', {r for r in lost[v] if r in now['v0.64.14']}), ('missing', lost[v])):
            say(f'RULE {head} | {v} | {title}: {len(rows)} | by kind {dict(C(r[2] for r in rows).most_common())}')
            if title != 'missing':
                say(f'   origin in v0.64.14: {dict(C((r[2], now["v0.64.14"][r][0]) for r in rows).most_common(12))}')
            say(f'   what is there instead: {dict(C((r[2], state_of(r)) for r in rows).most_common(12))}')
            calls = [r for r in rows if r[2] == 'calls']
            for t, n in C((form(new[v][r][1]), written(r), state_of(r)) for r in calls).most_common(22):
                say(f'   calls {n:6} | mark: {t[0]} | written: {t[1]} | {t[2]}')
            for t, n in C((form(next((x[2] for x in at[r[0], r[2], r[3], r[4]] if name(x[0]) == name(r[1])), {})), name(next((x[0] for x in at[r[0], r[2], r[3], r[4]] if name(x[0]) == name(r[1])), 'none')) != 'none') for r in calls).most_common(8):
                say(f'   calls {n:6} | mark of the row that is there now: {t[0] if t[1] else "no row"}')
    v = 'tested'
    by = C(r[1] for r in lost[v] if r[2] == 'calls')
    asked_for = [f for f in sorted(asked[v], key=lambda f: -by[f])]
    for f in asked_for:
        out = []
        for x in VERSIONS:
            want, have = {r for r in R[x] if r[1] == f and r[2] == 'calls'}, {r for r in now[x] if r[1] == f and r[2] == 'calls' and r[3] not in own}
            out.append(f'{x}: right {len(want & have)}, missing {len(want - have)}, wrong {len(have - want)}, find_usages {asked[x][f][0]} (name_only {asked[x][f][1]}, suppressed {asked[x][f][2]})')
        say(f'FUNCTION {head} | {plain(f).split("::")[1]} | new index: find_usages {asked_new[v][f][0]} (name_only {asked_new[v][f][1]}) | ' + ' | '.join(out))
    pick = random.Random(7)
    gone = sorted(r for r in lost[v] if r[2] == 'calls' and written(r).startswith('.name()'))
    both = [r for r in gone if r in now['v0.64.14']]
    say(f'RULE {head} | missing method calls in the tested commit {len(gone)}, of them in v0.64.14 {len(both)}')
    for title, rows in (('v0.64.14 has it', both), ('missing in both', [r for r in gone if r not in now['v0.64.14']])):
        for r in pick.sample(rows, min(12, len(rows))):
            there = [f'{x[1]} [{now[v][x][0]}] {now[v][x][1]}' for x in now[v] if x[0] == r[0] and x[2:] == r[2:] and name(x[1]) == name(r[1])][:2] if False else []
            say(f'ROW {title} | {plain(r[3])}:{r[4]} | {source(r)[:110]} | new index: {plain(r[1])} [{new[v][r][0]}, {form(new[v][r][1])}: {str(new[v][r][1])[:120]}] | v0.64.14: {now["v0.64.14"].get(r, ["-"])[0]}')
    index = collections.defaultdict(list)
    for x, (o, m) in now[v].items():
        index[x[0], x[2], x[3], x[4]].append(f'{plain(x[1])} [{o}] {m}')
    for r in pick.sample(both, min(12, len(both))):
        say(f'NOW {plain(r[3])}:{r[4]} | {source(r)[:110]} | the rows of this line in the tested commit: {index[r[0], r[2], r[3], r[4]][:3]}'[:700])


if __name__ == '__main__':
    folder, part = P(sys.argv[1]), sys.argv[2]
    BINARY = dict(x.split('=', 1) for x in sys.argv[3].split(','))
    with open(folder / 'plan.pickle', 'rb') as f:
        sites = pickle.load(f)['sites']['shared']
    join = lambda n, i: {k: v for s in sites[:n] for k, v in s['edits'][i].items()}
    EDITS = {'three types': (join(3, 0), join(3, 1)), 'one type': (join(1, 0), join(1, 1))}
    TYPES = {'three types': [(next(iter(s['edits'][1])), s['name']) for s in sites[:3]], 'one type': [(next(iter(sites[0]['edits'][1])), sites[0]['name'])]}
    state, ways = ('three types', ['branch switch']) if part == '1' else ('one type', ['saved, new file first', 'saved, old file first', 'saved, both at once'])
    tree = folder / f't-{state}'
    shutil.copytree(folder / 't-S0', tree)
    for f, data in {**EDITS[state][0], **EDITS[state][1]}.items():
        (tree / f).parent.mkdir(parents=True, exist_ok=True)
        (tree / f).write_bytes(data)
    READY = collections.defaultdict(threading.Event)
    bad, ports = [], iter(range(7740, 7800))

    def job(work, *a):
        try:
            work(folder, *a)
        except (Exception, SystemExit):
            bad.append(str(a))
            say(f'RESULT BAD {a}: ' + traceback.format_exc()[-1200:])
    jobs = [(new_index, state, v) for v in VERSIONS] + [(move_types, way, state, v) for way in ways for v in VERSIONS]
    with concurrent.futures.ThreadPoolExecutor(3) as pool:
        list(pool.map(lambda x: job(x[0], *x[1][1:], x[2]), [(j[0], j, next(ports)) for j in jobs]))
    for way in ways:
        try:
            report(folder, way, state)
        except Exception:
            bad.append(way)
            say('RESULT BAD report: ' + traceback.format_exc()[-1500:])
    say('RESULT breakdown ' + ('complete' if not bad else f'NOT COMPLETE {bad}'))
    sys.exit(bool(bad))
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do
  curl -fsSL --retry 5 --retry-all-errors -o "$work/download/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || exit 1
done
(cd "$work/download" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || exit 1
tar -xzf "$work/download/gortex_linux_amd64.tar.gz" -C "$work/download" || exit 1
cp "$(find "$work/download" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || exit 1
git worktree add -q --detach "$work/src" "$new" && (cd "$work/src" && go build -trimpath -o "$work/gortex-current" ./cmd/gortex) || { echo "RESULT BAD build of $new"; exit 1; }
git cat-file -e "$base^{commit}" 2>/dev/null || git fetch -q --depth 1 origin "$base" || exit 1
git worktree add -q --detach "$work/base" "$base" && (cd "$work/base" && go build -trimpath -o "$work/gortex-base" ./cmd/gortex) || { echo "RESULT BAD build of $base"; exit 1; }
export CHOOSER="$work/gortex-v0.64.14"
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
project[rust]=$place
for language in "${languages[@]}"; do
  read -r name commit <<< "${project[$language]}"
  files="$work/files-$language"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD &&
    [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { failed+=("$language: files"); continue; }
  mv "$files/.git" "$work/history-$language"
  find "$files" -type l -delete
  echo "######## $language: $name at $commit, $(find "$files" -type f | wc -l) files"
  python3 -u "$work/moves.py" all "$language" "$files" "$work/$language" "$work/gortex-base" "$work/gortex-current" 2>&1 || failed+=("$language")
  python3 -u "$work/breakdown.py" "$work/$language" "$PART" "v0.64.14=$work/gortex-v0.64.14,85e60290d=$work/gortex-base,tested=$work/gortex-current" 2>&1 || failed+=("$language: breakdown")
done
if [ ${#failed[@]} = 0 ]; then echo "RESULT part $PART is complete: ${languages[*]}"; else echo "RESULT BAD part $PART is not complete: ${failed[*]}"; fi
[ ${#failed[@]} = 0 ]
