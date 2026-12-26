#!/bin/bash
# Forty files of a large project go away and come back: which calls does the store have afterwards, with v0.64.14 and with the current state?
# The files are those with the most calls to methods that their classes inherit. Each version is compared with its own new index of the same files.
# Rule, fixed before the data: after the files are back, no more proven calls are missing than with v0.64.14; up to 5 % more count as equal.
# Parts: 1 winforms, files deleted and put back; 2 winforms, branch switch and back; 3 and 4 the same with the Spring Framework.
set -uo pipefail
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
work=${RUNNER_TEMP:-/tmp}/away
mkdir -p "$work/run" "$work/download" "$work/tmp"
new=$(git rev-parse HEAD^); echo "tested: $new"
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors"; df -h "$work" | tail -1; free -m | sed -n 2p
case "${PART:-1}" in
  1 | 2) project=winforms repo=dotnet/winforms commit=1cd9c111ae51ed2bb51b6b594dc89d928d808495 ;;
  *) project=spring repo=spring-projects/spring-framework commit=5024bb72279188f1d0dcfe19e8abdd4bdb9887c8 ;;
esac
way=delete; [ $((${PART:-1} % 2)) = 0 ] && way=switch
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
cat > "$work/turns.py" <<'PY'
"""Times of single saves in a large project with v0.64.14 and with the current state, on the same machine.

A class gets its own copy of a method that it inherited until now, and loses it again with the next save. Both versions
have their own copy of the project and take turns after every method; the other one is idle meanwhile. A save is over
when its links stay the same, not when the method is there. Then all methods are added at once, and the links are
compared with those of a new index of the same files.

turns.py run <files> <folder> <project> <first version> <version=binary>...
"""
import atexit, collections, os, pathlib, shutil, statistics, sys, time, traceback
sys.path.insert(0, str(pathlib.Path(__file__).parent))
import languages
say, P = languages.say, pathlib.Path
W = 'src/System.Windows.Forms/System/Windows/Forms/'
# class, method, file of the class, files of its parents, the nearest first
CASES = {
    'small': [('Child', 'Ping', 'Child.cs', ['Base.cs'])],
    'winforms': [
        ('ListControl', 'WndProc', W + 'Controls/ListControl/ListControl.cs', [W + 'Control.cs']),
        ('ContainerControl', 'Contains', W + 'Layout/Containers/ContainerControl.cs', [W + 'Control.cs']),
        ('FlowLayoutPanel', 'PerformLayout', W + 'Panels/FlowLayoutPanel.cs', [W + 'Control.cs']),
        ('ScrollBarFirstPageButtonAccessibleObject', 'Invoke', W + 'Scrolling/ScrollBar.ScrollBarFirstPageButtonAccessibleObject.cs',
         [W + 'Scrolling/ScrollBar.ScrollBarChildAccessibleObject.cs', W + 'Accessibility/AccessibleObject.cs']),
    ],
}
SMALL = {
    'Base.cs': 'class Base\n{\n    public void Ping()\n    {\n    }\n}\n',
    'Child.cs': 'class Child : Base\n{\n    public void Other()\n    {\n        Ping();\n    }\n}\n',
    'User.cs': 'class User\n{\n    void Go(Child child)\n    {\n        child.Ping();\n    }\n}\n',
}
known = lambda *ids: not any('unresolved::' in i for i in ids)


class Daemon(languages.Daemon):
    def open(self):
        self.d = self.db()
        new = 'edge_paths' in {r[0] for r in self.d.execute("SELECT name FROM main.sqlite_master WHERE type = 'table'")}
        self.into = ("SELECT (SELECT text FROM symbol_ids WHERE key = from_key), ?1, (SELECT text FROM edge_paths WHERE key = file_key), line FROM main.edges"
                     " WHERE view_gen = 0 AND kind = 'calls' AND to_key = (SELECT key FROM symbol_ids WHERE text = ?1)" if new else
                     "SELECT from_id, to_id, file_path, line FROM edges WHERE view_gen = 0 AND kind = 'calls' AND to_id = ?1")

    def nodes(self, file, name, kind):
        return self.d.execute('SELECT id, start_line, end_line FROM nodes WHERE view_gen = 0 AND file_path = ? AND name = ? AND kind = ? ORDER BY start_line',
                              ('repo/' + file, name, kind)).fetchall()

    def state(self, case):
        """The links of the file, the methods of the name in it, and the calls that reach them or the inherited one."""
        own = frozenset(i for i, *_ in self.nodes(case['file'], case['method'], 'method'))
        rows = frozenset(self.d.execute(f"SELECT from_id, to_id, kind, line FROM edges WHERE view_gen = 0 AND {self.by_file}", ('repo/' + case['file'],)))
        calls = frozenset(r for i in own | {case['target']} for r in self.d.execute(self.into, (i,)))
        return own, rows, calls

    def calls(self):
        """All linked calls of the project."""
        return {r for r in self.d.execute("SELECT from_id, to_id, coalesce(file_path, ''), line FROM edges WHERE view_gen = 0 AND kind = 'calls'") if known(r[0], r[1])}

    def write(self, file, data):
        target = self.repo / file
        (self.root / 'tmp' / 'next').write_bytes(data)
        shutil.copymode(target, self.root / 'tmp' / 'next')
        os.replace(self.root / 'tmp' / 'next', target)

    def timed(self, case, data, idle):
        """Seconds until the methods of the file changed, until the links changed for the last time, and until it was quiet; processor seconds of both."""
        now, used, rest = self.state(case), self.used(), idle.used() if idle else 0
        first, began, spent = now, used, used
        self.write(case['file'], data)
        start = since = time.time()
        method = links = None
        while time.time() - start < 600:
            time.sleep(.2)
            have, spent, at = self.state(case), self.used(), time.time()
            if method is None and have[0] != first[0]:
                method = at - start
            if have != now:
                links = at - start
            if have != now or spent - used > .1:
                since = at
            now, used = have, spent
            if self.p.poll() is not None:
                self.fail('the daemon stopped')
            if at - since > (5 if links else 20):
                why = self.pending()
                if not why or time.time() - since > 60:
                    if why:
                        say('   quiet, but it says:', why[:300])
                    break
                used = self.used()
        return method, links, since - start, spent - began, (idle.used() - rest) if idle else 0, now


def prepare(d, project):
    d.open()
    cases = []
    for name, method, file, parents in CASES[project]:
        text = (d.repo / file).read_bytes().splitlines(keepends=True)
        (_, _, end), = d.nodes(file, name, 'type')
        found = next(((p, d.nodes(p, method, 'method')[0]) for p in parents if d.nodes(p, method, 'method')), None)
        assert found, f'no inherited method {method}'
        assert text[end - 1].strip() == b'}', f'{file}:{end} is not the end of {name}'
        parent, (target, a, b) = found
        body = b''.join((d.repo / parent).read_bytes().splitlines(keepends=True)[a - 1:b])
        case = dict(name=f'{name}.{method}', file=file, method=method, target=target, before=b''.join(text),
                    after=b''.join(text[:end - 1]) + body + text[end - 1] + b''.join(text[end:]))
        case['start'] = d.state(case)
        cases.append(case)
    return cases


def difference(have, want):
    have, want = ({r for r in x if known(r[0], r[1])} for x in (have, want))
    return f'{len(want - have)} missing, {len(have - want)} too many'


def run(files, folder, project, order, binaries):
    files, folder = P(files).resolve(), P(folder).resolve() / project
    folder.mkdir(parents=True)
    if project == 'small':
        files.mkdir(parents=True)
        for name, text in SMALL.items():
            (files / name).write_text(text)
    d, cases, whole, number = {}, {}, {}, 7701
    for v in order:
        start = time.time()
        d[v] = Daemon(folder / v, binaries[v], number, [('one', files)])
        atexit.register(lambda x=d[v]: x.p.poll() is None and x.p.kill())
        cases[v], whole[v], number = prepare(d[v], project), d[v].calls(), number + 1
        say(f'RESULT {project} {v}: new index after {time.time() - start:.0f} s, {len(whole[v])} linked calls')
        for c in cases[v]:
            say(f'  CASE {v} {c["name"]}: {len(c["start"][2])} calls reach {c["target"]}')
    T, until = {}, float(os.environ.get('UNTIL', '1e12'))
    for round_ in range(4 if project != 'small' else 2):
        for i in range(len(CASES[project])):
            if time.time() > until:
                say('NOT MEASURED, no time left: round', round_, 'method', i)
                continue
            for v in order:
                idle = next((x for w, x in d.items() if w != v), None)
                c = cases[v][i]
                for step in ('after', 'before'):
                    method, links, quiet, cpu, other, now = d[v].timed(c, c[step], idle)
                    right = 'the calls reach ' + str(collections.Counter(r[1].split('::')[-1] for r in now[2]).most_common(3)) if step == 'after' else \
                        f'its links against the first index: {difference(now[1], c["start"][1])}; calls of the method: {difference(now[2], c["start"][2])}'
                    ok = method is not None and links is not None and (len(now[0]) > len(c['start'][0])) == (step == 'after')
                    say(f'TIME {project} {v} round {round_} {c["name"]} {"add" if step == "after" else "remove"}: '
                        + (f'method {method:.1f} s, links {links:.1f} s, quiet {quiet:.1f} s, processor {cpu:.1f} s (other version {other:.1f} s)' if ok else f'NOT DONE {method} {links}') + f' | {right}')
                    if ok and round_:
                        T[i, step, round_, v] = method, links, quiet, cpu
    old, new = 'v0.64.14', 'current'
    for n, what in enumerate(('until the method is there', 'until the links stay the same', 'until it is quiet', 'processor time')):
        every = []
        for i, c in enumerate(CASES[project]):
            for step in ('after', 'before'):
                pairs = [(T[i, step, r, old][n], T[i, step, r, new][n]) for r in range(1, 4) if (i, step, r, old) in T and (i, step, r, new) in T]
                every += [b / a for a, b in pairs]
                if pairs:
                    say(f'RESULT {project} {what}, {c[0]}.{c[1]} {"add" if step == "after" else "remove"}: {old} {statistics.median(a for a, _ in pairs):.2f} s, {new} {statistics.median(b for _, b in pairs):.2f} s, median ratio {statistics.median(b / a for a, b in pairs):.3f}, pairs {len(pairs)}')
        if every:
            say(f'RESULT {project} {what}, all pairs of this machine: median ratio {statistics.median(every):.3f}, from {min(every):.3f} to {max(every):.3f}, pairs {len(every)}')
    changed = folder / 'changed'
    shutil.copytree(files, changed)
    for c in cases[order[0]]:
        (changed / c['file']).write_bytes(c['after'])
    added = {}
    for v in order:
        say(f'RESULT {project} {v}: after all rounds, against the first index: {difference(d[v].calls(), whole[v])}')
        for c in cases[v]:
            d[v].timed(c, c['after'], None)
        d[v].settle(15)
        added[v] = d[v].calls(), [d[v].state(c)[2] for c in cases[v]]
        d[v].d.close(); d[v].stop(); shutil.rmtree(d[v].root)
    for v in order:
        fresh = Daemon(folder / f'{v}-fresh', binaries[v], number, [('one', changed)])
        atexit.register(lambda x=fresh: x.p.poll() is None and x.p.kill())
        fresh.open(); number += 1
        say(f'RESULT {project} {v}: all methods added, against a new index of the same files: {difference(added[v][0], fresh.calls())}')
        for c, have in zip(cases[v], added[v][1]):
            want = fresh.state(c)[2]
            reach = lambda rows: dict(collections.Counter(r[1].split('::')[-1] for r in rows))
            say(f'RESULT {project} {v}: calls of {c["name"]}: {difference(have, want)}; saved {reach(have)}, new index {reach(want)}')
        fresh.d.close(); fresh.stop(); shutil.rmtree(fresh.root)


if __name__ == '__main__':
    try:
        _, files, folder, project, first, *rest = sys.argv[1:]
        binaries = {k: str(P(v).resolve()) for k, v in (x.split('=', 1) for x in rest)}
        run(files, folder, project, [first] + [v for v in binaries if v != first], binaries)
    except Exception:
        traceback.print_exc()
        sys.exit(1)
PY
cat > "$work/away.py" <<'PY'
"""Forty files go away and come back: which calls does the store have afterwards?

Each version has its own copy of the project and its own new index, which is the reference. "delete" removes the files
one after the other and puts them back; "switch" does the same with a branch switch and back. The links are read
afterwards, five minutes later, after a restart and after a new index_repository call.

away.py run <files> <folder> <project> <delete|switch> <list of files> <version=binary>...
"""
import atexit, collections, os, pathlib, shutil, statistics, subprocess, sys, time, traceback, urllib.request
sys.path.insert(0, str(pathlib.Path(__file__).parent))
import turns
say, P, C = turns.say, pathlib.Path, collections.Counter
OLD, NEW = 'v0.64.14', 'current'
proven = lambda o: o == 'ast_resolved' or o.startswith('lsp')
inside = lambda i, names: i.split('::', 1)[0] in names


class Daemon(turns.Daemon):
    def calls(self):
        """All linked calls: {(source, target, file, line): origin}, without those that are only possible targets."""
        found = {}
        for a, b, f, l, o in self.d.execute("SELECT from_id, to_id, coalesce(file_path, ''), line, coalesce(origin, '') FROM edges WHERE view_gen = 0 AND kind = 'calls'"):
            if turns.known(a, b) and o != 'speculative':
                r = sys.intern(a), sys.intern(b), sys.intern(f), l
                if r not in found or proven(o):
                    found[r] = sys.intern(o)
        return found

    def restart(self, port):
        self.d.close()
        self.stop()
        self.log = open(self.root / 'stdout.txt', 'a')
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'],
                                  cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'no answer after the restart')
        self.settle(30, 2400)
        self.open()


def table(what, version, have, want, both=None):
    """One line: what a new index has and the store lacks, and the other way round."""
    gone, extra = [r for r in want if r not in have], [r for r in have if r not in want]
    kinds = lambda rows, by: dict(C(by[r] or 'none' for r in rows).most_common())
    p = sum(proven(want[r]) for r in gone)
    line = (f'missing proven {p} of {sum(map(proven, want.values()))}, guessed {len(gone) - p} of {sum(not proven(o) for o in want.values())}; '
            f'too many proven {sum(proven(have[r]) for r in extra)}, guessed {sum(not proven(have[r]) for r in extra)}; '
            f'only a guess now {sum(proven(o) and r in have and not proven(have[r]) for r, o in want.items())}')
    if both is not None:
        line += f'; missing proven of those that both new indexes have {sum(r in both and proven(want[r]) for r in gone)}'
    say(f'RESULT {what} {version}: {line}')
    say(f'   kinds missing {kinds(gone, want)}, too many {kinds(extra, have)}')
    return p


def sample(what, version, have, want):
    at = collections.defaultdict(list)
    for r in have:
        at[r[0], r[2], r[3]].append(r[1])
    gone = sorted(r for r, o in want.items() if proven(o) and r not in have)
    where = C('leads elsewhere' if at.get((r[0], r[2], r[3])) else 'open or gone' for r in gone)
    say(f'   {what} {version}: missing proven calls by what is there now {dict(where)}; most in files {C(r[2] for r in gone).most_common(5)}')
    for r in gone[::max(1, len(gone) // 6)][:6]:
        say(f'      {r[2]}:{r[3]} {r[0].split("::")[-1]} -> {r[1]} | now {[x.split("::")[-1] for x in at.get((r[0], r[2], r[3]), [])][:3]}')


def run(files, folder, project, way, listed, binaries):
    files, folder, small = P(files).resolve(), P(folder).resolve() / f'{project}-{way}', project == 'small'
    folder.mkdir(parents=True)
    if small:
        files.mkdir(parents=True, exist_ok=True)
        for name, text in turns.SMALL.items():
            (files / name).write_text(text)
    names = P(listed).read_text().split()
    assert names and all((files / n).is_file() for n in names), 'the list of files does not fit'
    ids, without = {'repo/' + n for n in names}, folder / 'without'
    shutil.copytree(files, without)
    for n in names:
        (without / n).unlink()
    states, port, until = {}, 7711, float(os.environ.get('UNTIL', '1e12'))
    order = [OLD, NEW] if way == 'delete' else [NEW, OLD]
    for v in order:
        begin, S = time.time(), {}
        d = Daemon(folder / v, binaries[v], port, [('one', files), ('two', without)])
        atexit.register(lambda x=d: x.p.poll() is None and x.p.kill())
        d.open()
        S['first'] = d.calls()
        say(f'RESULT {project} {way} {v}: new index after {time.time() - begin:.0f} s, {len(S["first"])} linked calls, kinds {dict(C(S["first"].values()))}')

        def keep(label, start, seconds=20):
            d.settle(seconds, 2400)
            S[label] = d.calls()
            say(f'  {project} {way} {v}: {label}, quiet after {time.time() - start:.0f} s, {len(S[label])} linked calls')
            if label != 'away':  # printed at once, in case the run is cut off
                table(f'{project} {way}, {label}, so far,', v, S[label], S['first'])

        def move(tree, branch):
            if way == 'switch':
                d.git('checkout', '-q', '-f', branch)
            else:
                for n in names:
                    d.put(tree, n)
            return time.time()

        keep('away', move(without, 'two'))
        there = d.d.execute(f"SELECT count(DISTINCT file_path) FROM nodes WHERE view_gen = 0 AND file_path IN ({','.join('?' * len(ids))})", sorted(ids)).fetchone()[0]
        say(f'  {project} {way} {v}: {there} of the {len(ids)} files are still in the store')
        keep('back', move(files, 'one'))
        there = d.d.execute(f"SELECT count(DISTINCT file_path) FROM nodes WHERE view_gen = 0 AND file_path IN ({','.join('?' * len(ids))})", sorted(ids)).fetchone()[0]
        say(f'  {project} {way} {v}: {there} of the {len(ids)} files are in the store again')
        start = time.time()
        time.sleep(20 if small else 300)
        keep('five minutes later', start)
        if way == 'delete' or small:
            start = time.time()
            d.restart(port)
            keep('after a restart', start)
            if time.time() < until:
                start = time.time()
                r = subprocess.run([d.binary, 'call', 'index_repository', '--index', str(d.repo), '--arg', f'path={d.repo}'], cwd=d.repo, env=d.env,
                                   stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=3000)
                say(f'  {project} {way} {v}: index_repository ended with {r.returncode} after {time.time() - start:.0f} s: {" ".join((r.stdout + r.stderr).split())[:400]}')
                keep('after index_repository', start)
        d.d.close(); d.stop(); shutil.rmtree(d.root)
        if (way == 'switch' or small) and time.time() < until:
            fresh = Daemon(folder / f'{v}-without', binaries[v], port + 1, [('one', without)])
            atexit.register(lambda x=fresh: x.p.poll() is None and x.p.kill())
            fresh.open()
            S['new index without the files'] = fresh.calls()
            fresh.d.close(); fresh.stop(); shutil.rmtree(fresh.root)
        states[v], port = S, port + 2
        say(f'RESULT {project} {way} {v} took {time.time() - begin:.0f} s')
    both = states[OLD]['first'].keys() & states[NEW]['first'].keys()
    for label in ('back', 'five minutes later', 'after a restart', 'after index_repository'):
        lost = {}
        for v in (OLD, NEW):
            if label in states[v]:
                lost[v] = table(f'{project} {way}, {label},', v, states[v][label], states[v]['first'], both)
                if label == 'back':
                    sample(f'{project} {way}, {label},', v, states[v][label], states[v]['first'])
        if len(lost) == 2:
            limit = lost[OLD] * 1.05
            say(f'RULE {project} {way}, {label}: missing proven calls {OLD} {lost[OLD]}, current {lost[NEW]}, limit {limit:.0f}: {"PASS" if lost[NEW] <= limit else "OVER THE LIMIT"}')
    for v in (OLD, NEW):
        stay = {r: o for r, o in states[v]['first'].items() if not any(inside(i, ids) for i in r[:3])}
        table(f'{project} {way}, away, calls between files that stayed, against the first index,', v, {r: o for r, o in states[v]['away'].items() if r in stay}, stay, both)
        if 'new index without the files' in states[v]:
            table(f'{project} {way}, away, against a new index without the files,', v, states[v]['away'], states[v]['new index without the files'])


if __name__ == '__main__':
    try:
        _, files, folder, project, way, listed, *rest = sys.argv[1:]
        run(files, folder, project, way, listed, {k: str(P(b).resolve()) for k, b in (x.split('=', 1) for x in rest)})
    except Exception:
        traceback.print_exc()
        sys.exit(1)
PY
cat > "$work/list_test.go" <<'END'
//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

type realCase struct {
	class  *graph.Node // gets the method
	method *graph.Node // that it inherited until now
	calls  int         // calls that reach method through a receiver of this class
	named  int         // methods of the name in the project
}

func realIndexed(t *testing.T, name, dir string) (*Indexer, graph.Store) {
	store := builderOpenStore(t, name)
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(dir); err != nil {
		t.Fatal(err)
	}
	return idx, store
}

func realCases(g graph.Store) []*realCase {
	types, named := map[string][]*graph.Node{}, map[string]int{}
	byID := map[string]*graph.Node{}
	for _, n := range g.AllNodes() {
		byID[n.ID] = n
		switch n.Kind {
		case graph.KindType:
			types[n.Name] = append(types[n.Name], n)
		case graph.KindMethod:
			named[n.Name]++
		}
	}
	found := map[string]*realCase{}
	for _, e := range g.AllEdges() {
		m := byID[e.To]
		receiver, _ := e.Meta["receiver_type"].(string)
		if e.Kind != graph.EdgeCalls || e.Origin != graph.OriginASTResolved || m == nil || m.Kind != graph.KindMethod || len(types[receiver]) != 1 {
			continue
		}
		owner, _ := m.Meta["receiver"].(string)
		class := types[receiver][0]
		if owner == receiver || class.FilePath == e.FilePath || class.FilePath == m.FilePath || class.EndLine <= class.StartLine {
			continue
		}
		key := class.ID + " " + m.Name
		if found[key] == nil {
			found[key] = &realCase{class: class, method: m, named: named[m.Name]}
		}
		found[key].calls++
	}
	var cases []*realCase
	for _, key := range slices.Sorted(maps.Keys(found)) {
		cases = append(cases, found[key])
	}
	return cases
}

// withMethod returns the class's file with the lines of the inherited method before the class's last line
func withMethod(dir string, c *realCase) (path string, before, after []byte) {
	read := func(n *graph.Node) (string, []string, []byte) {
		path := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(n.FilePath, builderRepoPrefix+"/")))
		data, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		return path, strings.SplitAfter(string(data), "\n"), data
	}
	_, lines, _ := read(c.method)
	path, class, before := read(c.class)
	body := strings.Join(lines[c.method.StartLine-1:c.method.EndLine], "")
	last := c.class.EndLine - 1
	if strings.TrimSpace(class[last]) != "}" {
		return "", nil, nil
	}
	return path, before, []byte(strings.Join(class[:last], "") + body + "\n" + strings.Join(class[last:], ""))
}

// Lists forty files with classes that inherit methods, those with the most calls to such methods first.
func TestRealFileList(t *testing.T) {
	dir := os.Getenv("REAL_TIMES_DIR")
	if dir == "" {
		t.Skip()
	}
	_, store := realIndexed(t, "times", dir)
	cases := realCases(store)
	slices.SortStableFunc(cases, func(a, b *realCase) int { return b.named - a.named })
	slices.SortStableFunc(cases, func(a, b *realCase) int { return b.calls - a.calls })
	// 40 files with classes that inherit go away in one step and come back in the next
	var files []string
	texts := map[string][]byte{}
	for _, c := range cases {
		if path, before, _ := withMethod(dir, c); path != "" && texts[path] == nil && len(files) < 40 {
			files, texts[path] = append(files, path), before
		}
	}
	for _, path := range files {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("FILE", filepath.ToSlash(rel))
	}
}
END
for f in gortex_linux_amd64.tar.gz checksums.txt; do
  curl -fsSL --retry 5 --retry-all-errors -o "$work/download/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || exit 1
done
(cd "$work/download" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || exit 1
tar -xzf "$work/download/gortex_linux_amd64.tar.gz" -C "$work/download" || exit 1
cp "$(find "$work/download" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || exit 1
git worktree add -q --detach "$work/src" "$new" && (cd "$work/src" && go build -o "$work/gortex-current" ./cmd/gortex) || { echo "RESULT BAD build of $new"; exit 1; }

both=(v0.64.14="$work/gortex-v0.64.14" current="$work/gortex-current")
# a small project first, to try the whole way
echo Child.cs > "$work/small.txt"
for w in delete switch; do
  python3 "$work/away.py" run "$work/small-$w" "$work/run" small $w "$work/small.txt" "${both[@]}" 2>&1 || { echo "RESULT BAD small $w"; exit 1; }
done
echo "RESULT the small project is through after $SECONDS s"
files="$work/files"
git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$repo" "$commit" && git -C "$files" checkout -q FETCH_HEAD &&
  [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no project"; exit 1; }
rm -rf "$files/.git"; find "$files" -type l -delete
echo "PROJECT $repo $commit, $(find "$files" -type f | wc -l) files"
cp "$work/list_test.go" "$work/src/internal/indexer/file_list_real_test.go"
(cd "$work/src" && go test -trimpath -c -o "$work/list.test" ./internal/indexer/) || { echo "RESULT BAD build of the list"; exit 1; }
(cd "$work/src/internal/indexer" && TMPDIR="$work/tmp" REAL_TIMES_DIR="$files" "$work/list.test" -test.timeout 40m -test.count=1 -test.run TestRealFileList > "$work/list.out" 2>&1) || { tail -30 "$work/list.out"; echo "RESULT BAD list"; exit 1; }
sed -n 's/^FILE //p' "$work/list.out" > "$work/list.txt"; rm -rf "$work/tmp"/* "$work/list.test"
echo "RESULT $(wc -l < "$work/list.txt") files listed after $SECONDS s"; sed 's/^/  file /' "$work/list.txt"
UNTIL=$(($(date +%s) + 135 * 60 - SECONDS)) python3 "$work/away.py" run "$files" "$work/run" $project $way "$work/list.txt" "${both[@]}" 2>&1 || { echo "RESULT BAD $project $way"; exit 1; }
df -h "$work" | tail -1
echo "RESULT part ${PART:-1} is complete after $SECONDS s"
