#!/bin/bash
# Rust: saves that rename, move, delete or bring back something, in two projects, with v0.64.14, a base commit and the tested commit.
# Cases: a function that other files call is renamed or removed and comes back; calling files are saved before the function they call exists; a function gets
# another result type; a type moves to another file, old file first or new file first, and back; a file with used types is deleted and put back; a branch switch
# there and back, twice; a base type moves. After every save 15 quiet seconds.
# Rule, fixed before the data: the tested commit is compared with the base commit, both with a new index of the same files. No right link of the base may be
# missing with the tested commit, and it may have no wrong link that the base does not have. A run of the base against itself shows how much chance there is.
# Second rule: for the ten functions of the changed types that other files call most, find_usages of the tested commit lists at least as many right callers as
# v0.64.14 in each of four ways: the new file saved first, the old file saved first, all files saved at once, a branch switch.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m
mkdir -p "$work/download"
failed=()
new=$(git rev-parse HEAD^); echo "tested: $new"
sed -n 's/^model name[^:]*: /processor: /p' /proc/cpuinfo | head -1; free -m | sed -n 2p; df -h "$work" | tail -1
base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c; echo "base: $base"
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
languages=(rust); export WORKERS=3 LIMIT=150
PART=$((${PART:?} + 3))   # the other half of the parts
case "${PART:?}" in 4) place="clap-rs/clap 54fac10c7b2287eed9eff478105f86dc69aaf0a4" ;; 5) place="tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9" ;; 1|2|3|6) place="ratatui/ratatui e665c36cb14752a61cd777fbd06dbef8474f2add" ;; *) exit 2 ;; esac
case "$PART" in
  1) export CASES=result,rename,remove,remove-late,move-old-first,move-new-first ;;
  2) export CASES=shared-old-first,shared-new-first,shared-user-between,shared-away ;;
  3) export CASES=shared-switchAA,shared-switchAB,shared-switchBA,shared-switchBB,base-old-first,base-new-first ;;
  4|5|6) export CASES=shared-both,three-branch,renamed,twin-renamed,twin-new-first,twin-branch ;;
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


def crate(file):
    """The folder of the crate that a Rust file belongs to."""
    parts = plain(file).split('/')
    for word in ('src', 'tests', 'examples', 'benches'):
        if word in parts:
            return '/'.join(parts[:parts.index(word)])
    return '/'.join(parts[:-1])


def renamed_type(p, t):
    """The old file with a new name for the type, everywhere in this file."""
    return {plain(t.file): raw([re.sub(rf'(?<![\w$]){re.escape(t.name)}(?![\w$])', t.name + 'Renamed', l) for l in p.lines(t.file)])}


TEN = ['Command.try_get_matches_from', 'Arg.long', 'Arg.action', 'Arg.short', 'Arg.help', 'Arg.num_args', 'Command.about', 'Command.arg', 'Command.new', 'Arg.new']


def measured(p, sites, places):
    """[(name, [the function in every place it can have])]: the ten functions of the changed types that other files call most, or the ten fixed ones for clap."""
    found = []
    for s in sites:
        inside = s['id'].split('::', 1)[1]
        for m in p.members.get(s['id'], ()):
            if m.kind in FUNCS:
                calls = sum(r[2] == 'calls' and r[3] != 'repo/' + s['file'] for r in p.calls_to.get(m.id, ()))
                tail = m.id[len(s['id']):]
                if calls:
                    found.append((calls, s['name'] + tail, list(dict.fromkeys([m.id] + [x + tail for x in places(s, inside)]))))
    found.sort(key=lambda x: (-x[0], x[1]))
    fixed = [x for name in TEN for x in found if x[1] == name]
    return [(name, ids) for _, name, ids in (fixed if len(fixed) == len(TEN) else found[:10])]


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
            one = sites[case][0]['file']
            two, data = os.path.join(os.path.dirname(one), 'moved_' + os.path.basename(one)), (files / one).read_bytes()
            if not (files / two).exists():
                states['shared-file'] = {one: None, two: data}
                word = {'A': 'new file first', 'B': 'deletion first'}
                for x in 'AB':
                    for y in 'AB':
                        cases[f'shared-switch{x}{y}'] = [(f'one file moved by a branch switch, {word[x]}', states['shared-file'], 'shared-file'), (f'switched back, {word[y]}', {one: data, two: None}, 'S0')]
            again = {}
            for s in sites[case]:
                if s['user'] and s['user'] not in old and s['user'].endswith(ENDINGS[language]):
                    lines = read(files / s['user'])
                    again[s['user']] = raw(lines + [('#' if language in HASH else '//') + ' Saved again.', ''])
            cases['shared-user-between'] = [('old file saved', old, 'shared-gone'), ('using file saved', again, 'shared-gone'), ('new file saved', new, 'shared-done')]
    # three types that move together, all files at once or with a branch switch; types that get a new name; types whose crate has a second type of the same name
    sites['three'], sites['renamed'] = sites['shared'][:3], [dict(s, edits=[renamed_type(p, p.nodes[s['id']])]) for s in sites['shared']]
    if sites['shared']:
        old, new = join('shared', 0), join('shared', 1)
        cases['shared-both'] = [('all files saved at once', {**new, **old}, 'shared-done'), ('all files back at once', {**back('shared'), **{k: None for k in new}}, 'S0')]
        old, new = join('three', 0), join('three', 1)
        states['three-done'] = {**old, **new}
        cases['three-branch'] = [('three types moved by a branch switch', {**old, **new}, 'three-done'), ('switched back', {**back('three'), **{k: None for k in new}}, 'S0')]
        states['renamed'] = join('renamed', 0)
        cases['renamed'] = [('types got a new name', states['renamed'], 'renamed'), ('old names back', back('renamed'), 'S0')]
    able = []
    for t in p.types:
        others = [u for u in p.type_names[t.name] if u.file != t.file and crate(u.file) == crate(t.file)]
        if not others or not p.good(t) or not re.fullmatch(r'[A-Za-z_]\w*', t.name) or not t.e or t.e - t.s > 900:
            continue
        theirs = {m.name for u in others for m in p.members[u.id] if m.kind in FUNCS}
        uses = sum(r[2] == 'calls' and r[3] != t.file for m in p.members[t.id] if m.kind in FUNCS and m.name in theirs for r in p.calls_to.get(m.id, ()))
        made = p.move(t) if uses else None
        if made:
            able.append((uses, t, others, made))
    able.sort(key=lambda x: (-x[0], x[1].id))
    say(f'{language}: {len(able)} types have a second type of the same name in their crate and members that other files call and the second type has too')
    picked, names, places = [], set(), set()
    for x in able:
        if len(picked) < K and x[1].name not in names and x[1].file not in places:
            picked.append(x)
            names.add(x[1].name)
            places.add(x[1].file)
    for uses, t, others, (old, new) in picked:
        add('twin', t, f'to {next(iter(new))}; {uses} calls of members that the second type has too: {[plain(u.id) for u in others][:4]}', old, new)
        sites['twin'][-1]['twins'] = [x for u in others for x in [u.id] + [m.id for m in p.members[u.id]]]
    if sites['twin']:
        old, new = join('twin', 0), join('twin', 1)
        states['twin-renamed'] = {k: v for s in sites['twin'] for k, v in renamed_type(p, p.nodes[s['id']]).items()}
        states.update({'twin-twice': new, 'twin-done': {**old, **new}})
        cases['twin-renamed'] = [('types got a new name', states['twin-renamed'], 'twin-renamed'), ('old names back', back('twin'), 'S0')]
        cases['twin-new-first'] = [('new file saved', new, 'twin-twice'), ('old file saved', old, 'twin-done')]
        states['twin-away'] = {s['file']: None for s in sites['twin']}
        cases['twin-branch'] = [('files gone with a branch switch', states['twin-away'], 'twin-away'), ('switched back', back('twin'), 'S0')]
    if 'base-new-first' in cases:
        cases['base-new-firstB'] = cases['base-new-firstC'] = cases['base-new-first']
    asks = {g: measured(p, sites[g], lambda s, inside: [f"repo/{next(iter(s['edits'][1]))}::{inside}"]) for g in ('shared', 'move', 'base', 'three', 'twin') if sites[g]}
    asks['renamed'] = asks.get('shared', [])
    if 'shared-file' in states:
        asks['shared'] += [(name, [f"repo/{two}::" + ids[0].split('::', 1)[1]]) for name, ids in measured(p, sites['shared'][:1], lambda s, inside: [])]
    for g in ('rename', 'remove', 'result'):
        asks[g] = [(s['name'], [s['id']]) for s in sites[g]]
    for g, xs in asks.items():
        say(f'TEN {g}: measured with find_usages: {[name for name, _ in xs]}')
    for name, edits in states.items():
        tree = folder / f't-{name}'
        shutil.copytree(files, tree)
        for f, data in edits.items():
            (tree / f).parent.mkdir(parents=True, exist_ok=True)
            (tree / f).write_bytes(data) if data is not None else (tree / f).unlink()
    with open(folder / 'plan.pickle', 'wb') as f:
        pickle.dump(dict(language=language, states={k: sorted(v) for k, v in states.items()}, cases=cases, sites=dict(sites), asks=asks), f)
    keep_all(folder, f'fresh-S0-{OLD}', d, 'S0', (links, nodes))
    d.stop()
    shutil.rmtree(d.root)
    for case in ('rename', 'remove', 'result', 'move', 'shared', 'base', 'twin'):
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


def form(m):
    return ('with a path' if m.get('rust_path') else 'plain' if m.get('rust_bare_call') else 'on self' if m.get('rust_recv') else 'on a typed value (receiver_type)' if m.get('receiver_type')
            else 'on an expression (rust_recv_expr)' if m.get('rust_recv_expr') else 'no mark')


def forms(d):
    """{(source, target, kind, file, line): (form of the call, does the open row know its old target)}"""
    db = d.db()
    keys = 'from_key' in {c[1] for c in db.execute('PRAGMA main.table_info(edges)')}
    text = lambda table, key: f'(SELECT text FROM {table} WHERE key = {key})'
    rows = db.execute(f"SELECT {text('symbol_ids', 'from_key')}, {text('symbol_ids', 'to_key')}, kind, {text('edge_paths', 'file_key')}, line, meta FROM main.edges WHERE view_gen = 0 AND kind = 'calls'" if keys
                      else "SELECT from_id, to_id, kind, file_path, line, meta FROM main.edges WHERE view_gen = 0 AND kind = 'calls'")
    out = {}
    for a, b, k, f, l, m in rows:
        m = marks(m)
        out[a, b, k, f or '', l or 0] = (form(m), bool(m.get('restub_prev_to')))
    db.close()
    return out


def refusals(d):
    """The lines in which the program said that too many open rows wait for a name to take them all."""
    return {l for name in ('stdout.txt', 'daemon.log') if (d.root / name).exists() for l in open(d.root / name, errors='replace') if 'stub admission refused' in l}


def by_limit(lines):
    """How often at which limit, in which part of the pass, and how many rows were looked at most; a program can have two limits."""
    seen = collections.defaultdict(list)
    for l in lines:
        at = {k: (re.search(rf'"{k}": ?"?([^,"}}]+)', l) or [0, '?'])[1] for k in ('limit', 'leg', 'inspected')}
        seen[at['limit']].append((int(at['inspected']) if at['inspected'].isdigit() else 0, at['leg']))
    return '; '.join(f'{len(x)} times at {k} (up to {max(x)[0]} rows, {dict(C(leg for _, leg in x))})' for k, x in sorted(seen.items(), key=lambda y: (len(y[0]), y[0]))) or '0 times'


def refused(d):
    return f'{by_limit(refusals(d))} "stub admission refused"'


def waiting(d):
    """The same since the last step."""
    lines = refusals(d)
    new, d.told = lines - getattr(d, 'told', set()), lines
    return f'refused {by_limit(new)}'


def ask(d, wanted, there):
    """{function: (its callers as find_usages lists them, name_only_candidates, total_edges)} for the functions that exist now"""
    out = {}
    for x in dict.fromkeys(x for _, ids in wanted for x in ids):
        if x in there:
            text = call(d, 'find_usages', id=x, limit=0, max_tokens=0, max_bytes=0)   # 0 lifts the limits, or a long answer is cut
            a = json.loads(text)
            rows = a.get('edges') or []
            if a.get('truncated') or (a.get('total_edges') or len(rows)) > len(rows):
                say(f'{"RESULT BAD answer cut" if a.get("truncated") else "NOTE shorter than its own count, not marked as cut"}: {x}, {len(rows)} of {a.get("total_edges")}; other fields { {k: v for k, v in a.items() if not isinstance(v, (list, dict))} }')
            out[x] = ({(r['from'], r['kind'], r.get('line')) for r in rows}, a.get('name_only_candidates') or 0, a.get('total_edges'))
    return out


def keep_all(folder, name, d, group, seen=None):
    """The links and symbols, and next to them the forms of the calls and the answers for the measured functions."""
    links, nodes = seen or look(d)
    keep(folder / f'{name}.pickle', links, nodes)
    with open(folder / 'plan.pickle', 'rb') as f:
        asks = pickle.load(f)['asks']
    wanted = [x for g, xs in asks.items() if group in (g, 'S0') for x in xs]
    with open(folder / f'more-{name}.pickle', 'wb') as f:
        pickle.dump((forms(d), ask(d, wanted, {n[0] for n in nodes})), f, protocol=4)


def look(d):
    atexit.register(lambda: d.p.poll() is None and d.p.kill())   # it must not stay when something goes wrong later
    db = d.db()
    nodes = db.execute('SELECT id, kind, name, file_path, start_line, end_line FROM nodes WHERE view_gen = 0').fetchall()
    db.close()
    return d.links(), nodes


def fresh(folder, state, version, binary, port):
    d = languages.Daemon(folder / f'f-{state}-{version}', binary, port, [('one', folder / f't-{state}')])
    keep_all(folder, f'fresh-{state}-{version}', d, state.split('-')[0])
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
            if not case.endswith('-both'):
                d.settle(15)
        if case.endswith('-both'):
            d.settle(15)
        keep_all(folder, f'saves-{case}-{i}-{version}', d, case.split('-')[0])
        say(f'{case} {version}: {time.time() - start:.0f} s, {title} ({len(files)} files); {waiting(d)}')
        for l in passes(d, at):
            say(f'   passes {case} {i} {version}: {l}')
    say(f'WAITING {case} {version}: {refused(d)}')
    d.stop()
    shutil.rmtree(d.root)


def call(d, tool, short=True, **args):
    r = subprocess.run([d.binary, 'call', tool, '--json', json.dumps(args), '--index', str(d.repo), *(['--format', 'json', '--quiet'] if short else [])],
                       cwd=d.repo, env=d.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
    return ' '.join((r.stdout + ('' if short else ' ' + r.stderr)).split()) or f'exit {r.returncode}: ' + ' '.join(r.stderr.split())[:300]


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
    for name, data in plan['cases']['shared-switchAA'][0][1].items():
        (side / name).write_bytes(data) if data is not None else (side / name).unlink()
    for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'move')):
        subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
    d.git('fetch', '-q', str(side), 'next:next')
    d.settle(10)
    have = C()
    for n in range(int(os.environ.get('ROUNDS', '12'))):
        seen = []
        for i, branch in enumerate(('next', 'stay')):
            at = time.time()
            d.git('checkout', '-q', branch)
            d.settle(15)
            order, now = first_pass(d, at), look(d)
            links = sum(known(r) for r in now[0])
            keep_all(folder, f'saves-shared-switch-now{i}-{version}', d, 'shared', now)
            for x in ('', 'more-'):
                shutil.copy(folder / f'{x}saves-shared-switch-now{i}-{version}.pickle', folder / f'{x}saves-shared-switchround{n:02d}-{i}-{version}.pickle')
            seen.append((order[0], now))
            say(f'   round {n + 1} | {version} | {("there", "back")[i]} | order {order} | {links} links | {waiting(d)}')
        both = seen[0][0] + seen[1][0]
        have[both] += 1
        if have[both] == 1 and not set(both) - set('AB'):
            for i, (_, now) in enumerate(seen):
                for x in ('', 'more-'):
                    shutil.copy(folder / f'{x}saves-shared-switch-now{i}-{version}.pickle', folder / f'{x}saves-shared-switch{both}-{i}-{version}.pickle')
        call(d, 'index_repository', path=str(d.repo))
        d.settle(15)
        same = {r[:4] for r in look(d)[0] if known(r)} ^ {r[:4] for r in start[0] if known(r)}
        if same:
            say(f'   round {n + 1} | {version} | {len(same)} links differ between the first index and index_repository')
        if all(have[x + y] for x in 'AB' for y in 'AB') or time.time() - begin > 50 * 60:
            break
    say(f'SWITCHES {version}: rounds per order there and back (A new file first, B deletion first): {dict(have)}')
    say(f'WAITING one file switched, {version}: {refused(d)}')
    d.stop()
    shutil.rmtree(d.root)
    shutil.rmtree(side)


def first_seen(d, moves, out, stop):
    """Reads the store all the time and writes down which files were read first: a type is gone from its old file, or in its new one."""
    db, state = sqlite3.connect(f'file:{d.store}?mode=ro', uri=True, timeout=30), {}
    while not stop.is_set():
        try:
            for old, new, name in moves:
                for word, f in (('old', old), ('new', new)):
                    there = db.execute('SELECT count(*) FROM nodes WHERE view_gen = 0 AND id = ?', (f'repo/{f}::{name}',)).fetchone()[0] > 0
                    if state.setdefault((name, word), there) != there:
                        state[name, word] = there
                        out.append((time.time(), f'{name} {word}'))
        except sqlite3.OperationalError:
            pass
        time.sleep(0.05)
    db.close()


def branches(folder, group, version, binary, port):
    """Several types move, or their files go away, with one branch switch and come back, in rounds; keeps every round and which file was read first."""
    with open(folder / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    begin = time.time()
    d = languages.Daemon(folder / f's-{group}-branch-{version}', binary, port, [('one', folder / 't-S0')])
    d.git('checkout', '-q', '-b', 'stay')
    side = folder / f'side-{group}-{version}'
    subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
    for name, data in plan['cases'][f'{group}-branch'][0][1].items():
        (side / name).parent.mkdir(parents=True, exist_ok=True)
        (side / name).write_bytes(data) if data is not None else (side / name).unlink()
    for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'move')):
        subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
    d.git('fetch', '-q', str(side), 'next:next')
    d.settle(10)
    moves, labels = [(s['file'], next(iter(s['edits'][1])), s['name']) for s in plan['sites'][group]], []
    for n in range(1, 1 + int(os.environ.get('BRANCH_ROUNDS', '6' if group == 'three' else '3'))):
        label = ''
        for i, branch in enumerate(('next', 'stay')):
            events, stop = [], threading.Event()
            t = threading.Thread(target=first_seen, args=(d, moves, events, stop))
            t.start()
            time.sleep(1)
            at = time.time()
            d.git('checkout', '-q', branch)
            d.settle(15)
            stop.set()
            t.join()
            label += ('/' if i else '') + '+'.join(sorted(x for when, x in events if when - events[0][0] < 0.3)) if events else '/nothing'
            labels.append((n, i, label))
            keep_all(folder, f'saves-{group}-round{n}-{i}-{version}', d, group)
            say(f'   {group}-branch, round {n} | {version} | {("there", "back")[i]} | read first: {label.split("/")[-1]} | passes {[x.split(",")[0] for x in passes(d, at)]} | {waiting(d)}')
        call(d, 'index_repository', path=str(d.repo))
        d.settle(15)
        if time.time() - begin > 35 * 60:
            break
    say(f'WAITING {group}-branch {version}: {refused(d)}')
    with open(folder / f'labels-{group}-{version}.json', 'w') as f:
        json.dump(labels, f)
    d.stop()
    shutil.rmtree(d.root)
    shutil.rmtree(side)


def align(folder, group):
    """For these branch switches: rounds in which both programs read the same files first are compared; v0.64.14 gets such a round too when it has one."""
    order = {}
    for v in (OLD, NEW, 'v0.64.14'):
        with open(folder / f'labels-{group}-{v}.json') as f:
            order[v] = [tuple(x) for x in json.load(f)]
    for i, word in enumerate(('there', 'back')):
        have = {v: {} for v in order}
        for v, rows in order.items():
            for n, at, label in rows:
                if at == i:
                    have[v].setdefault(label, n)
        both = sorted(set(have[OLD]) & set(have[NEW]), key=lambda x: (x not in have['v0.64.14'], x))
        say(f'SWITCHES {group}-branch {word}: read first ' + '; '.join(f'{v} {dict(C(l for _, at, l in order[v] if at == i))}' for v in order) + f'; compared: {both[:1] or "no common order"}')
        if both:
            for v in order:
                n = have[v].get(both[0], order[v][0][0])
                for x in ('', 'more-'):
                    shutil.copy(folder / f'{x}saves-{group}-round{n}-{i}-{v}.pickle', folder / f'{x}saves-{group}-branch-{i}-{v}.pickle')


def compare(folder, case):
    if case.endswith('-branch') and OLD != 'v0.64.14':
        align(folder, case.split('-')[0])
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
        excused = set()
        if any(w in x[0] for x in plan['cases'][case][:i + 1] for w in ('deleted', 'branch', 'switched')):
            for r in lost_right:
                if r[2] == 'calls' and plain(r[3]) == 'ratatui-widgets/src/reflow.rs' and re.search(r'::(LineTruncator|WordWrapper)<[^>]*>\.new$', r[1]) and not any(x[0] == r[0] and x[4] == N[OLD][r][4] and x[2] == 'calls' and x[1].endswith('.new') for x in N[NEW].values()):
                    excused.add(r)
            lost_right -= excused
        # Cell::new goes to the other crate's Cell while the type is gone, as in a new index, and stays there when the type appears in the new file: known limit
        elsewhere = {r for r in new_wrong if state.endswith(('-gone', '-done')) and r[2] == 'calls' and plain(r[1]) == "ratatui-widgets/src/table/cell.rs::Cell<'a>.new"}
        new_wrong -= elsewhere
        if elsewhere:
            say(f'EXCEPTION {head}: {len(elsewhere)} calls of Cell::new stay with the Cell of another crate, which a new index takes while the type is gone')
        for r in sorted(excused):
            say(f'EXCEPTION {head}: open after a deletion, second call of the name on its line (#3029): {plain(r[3])} {plain(r[0]).split("::")[-1]} -> {plain(r[1])}')
        say(f'RULE {head}: right links of the base missing with the candidate {len(lost_right)} {dict(C(r[2] for r in lost_right).most_common())}; wrong links only with the candidate {len(new_wrong)} {dict(C(r[2] for r in new_wrong).most_common())}; '
            f'right only with the candidate {len({r for r in more if r in F[NEW]})} {dict(C(r[2] for r in more if r in F[NEW]).most_common())}, wrong only with the base {len({r for r in lost if r not in F[OLD] and r not in F[NEW]})} {dict(C(r[2] for r in lost if r not in F[OLD] and r not in F[NEW]).most_common())}; the new indexes: only base {len(F[OLD].keys() - F[NEW].keys())}, only candidate {len(F[NEW].keys() - F[OLD].keys())}')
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
    run_of = lambda case: 'shared-switch' if case.startswith('shared-switch') else case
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
    [say(f'RULE NOT COMPARED: no places for {c} in this project') for c in os.environ['CASES'].split(',') if c not in plan['cases']]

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
            if rest[1] == 'shared-switch':
                switches(P(rest[0]), rest[2], rest[3], int(rest[4]))
            elif rest[1].endswith('-branch'):
                branches(P(rest[0]), rest[1].split('-')[0], rest[2], rest[3], int(rest[4]))
            else:
                saves(P(rest[0]), rest[1], rest[2], rest[3], int(rest[4]))
        else:
            compare(P(rest[0]), rest[1])
    except Exception:
        traceback.print_exc()
        sys.exit(1)
PY
cat > "$work/measure.py" <<'PY'
"""What moves.py kept, seen by form of the call and by what find_usages lists: does the tested commit reach v0.64.14, and does it make wrong links?"""
import collections, json, os, pathlib, pickle, random, re, sys
F = pathlib.Path(sys.argv[1])
C, V = collections.Counter, ('v0.64.14', 'base', 'candidate')
plain = lambda x: x.removeprefix('repo/')
known = lambda r: 'unresolved::' not in r[0] and 'unresolved::' not in r[1]
last = lambda to: re.split(r'[.:/]', to)[-1]
four = lambda rows: {r[:4]: r for r in rows if known(r)}
BINDING = ('new-first', 'old-first', 'both', 'branch', 'switch')   # the four ways: new file first, old file first, all at once, branch switch; there and back


def say(*x):
    print(*x, flush=True)


def kept(name):
    path = F / f'{name}.pickle'
    if not path.exists():
        return None
    with open(path, 'rb') as f:
        return pickle.load(f)


def binds(case, title=''):
    if case in ('rename', 'renamed') and 'back' in title:                 # renamed and taken back
        return True
    if case.endswith('old-first') and 'old file back' in title:           # the new file still exists too: known limit, only reported
        return False
    # with a second type of the same name, an open call is right: it is only reported
    return not case.startswith('twin') and case.split('-', 1)[-1].startswith(BINDING)


def source(state, file, line):
    try:
        return (F / f't-{state}' / plain(file)).read_text(errors='replace').splitlines()[line - 1].strip()[:120]
    except (OSError, IndexError, TypeError):
        return '?'


def by_form(rows, *maps):
    out = C()
    for r in rows:
        if r[2] == 'calls':
            out[next((m[r] for m in maps if r in m), 'unknown')] += 1
    return dict(out.most_common())


def index(links, marked):
    """{(caller, line, name): what the row of this call says}"""
    out = {}
    for r in links:
        if r[2] == 'calls':
            text = f'leads to {plain(r[1])}' if 'unresolved' not in r[1] else 'open, knows its old target' if marked.get(r, ('', False))[1] else 'open'
            key = (r[0], r[4], last(r[1]))
            out[key] = min(out.get(key, text), text)   # a row that leads somewhere comes first
    return out


def functions(case, i, title, state, names, head, tally):
    """names: {version: [the kept names of its rounds]}"""
    truth, only = collections.defaultdict(set), {}
    for v in V:
        more = kept(f'more-fresh-{state}-{v}')
        for x, (rows, name_only, total) in (more[1] if more else {}).items():
            truth[x] |= {r for r in rows if r[1] == 'calls'}
            only[x] = name_only
    now = {v: [kept(f'more-{n}') for n in names[v]] for v in V}
    now = {v: [m for m in ms if m] for v, ms in now.items()}
    if not all(now.values()):
        say(f'RULE ten {head}: NOT COMPARED, nothing kept for {[v for v in V if not now[v]]}')
        return
    label = {x: name for name, ids in plan['asks'][case.split('-')[0]] for x in ids}
    ids = [x for x in label if any(x in m[1] for v in V for m in now[v]) or truth.get(x)]
    total, under = {v: [0] * len(now[v]) for v in V}, []
    for x in ids:
        have = {v: [{r for r in m[1].get(x, ((), None, 0))[0] if r[1] == 'calls'} for m in now[v]] for v in V}
        right = {v: [len(h & truth[x]) for h in have[v]] for v in V}
        for v in V:
            for n, k in enumerate(right[v]):
                total[v][n] += k
        cell = lambda v: f'right {show(right[v])}, missing {show([len(truth[x] - h) for h in have[v]])}, wrong {show([len(h - truth[x]) for h in have[v]])}, name_only {show([m[1].get(x, ((), None, 0))[1] for m in now[v]])}'
        say(f'TEN {head} | {label[x]} in {plain(x.split("::")[0])} | new index {len(truth[x])} | ' + ' | '.join(f'{v}: {cell(v)}' for v in V))
        if min(right['candidate']) < max(right['v0.64.14']):
            under.append((x, right, have))
    if not ids:
        say(f'RULE ten {head}: none of the functions exists in this state')
        return
    word = 'BINDING' if binds(case, title) else 'only reported'
    # new file first, then back: the types are in no file in between. Known limit for these functions while at least 99 % of the right callers of v0.64.14 are listed
    if case.endswith('new-first') and 'old file back' in title and round(min(total['candidate']) / max(1, max(total['v0.64.14'])), 3) >= .99:
        named = ('Rect.is_empty', 'Buffer.set_style', 'Buffer.content', 'Layout.constraints', 'Layout.direction', '.style')
        for u in [u for u in under if label[u[0]].endswith(named)]:
            say(f'EXCEPTION ten {head}: {label[u[0]]}: right callers v0.64.14 {show(u[1]["v0.64.14"])}, tested {show(u[1]["candidate"])}; the type was in no file in between')
            under.remove(u)
    best, worst = max(total['v0.64.14']), min(total['candidate'])
    fine = not under
    tally[word, 'reached' if fine else 'NOT REACHED'].append(f'{case} | {title}')
    say(f'RULE ten {head}: {word}: {"reached" if fine else "NOT REACHED"}; right callers over {len(ids)} functions: new index {sum(len(truth[x]) for x in ids)}, v0.64.14 {show(total["v0.64.14"])}, base {show(total["base"])}, tested {show(total["candidate"])}'
        + (f'; fewer than v0.64.14: {[(label[x], max(r["v0.64.14"]), min(r["candidate"])) for x, r, _ in under]}' if under else ''))
    links = None
    for x, right, have in under[:10]:
        n = right['candidate'].index(min(right['candidate']))
        m = right['v0.64.14'].index(max(right['v0.64.14']))
        rows = sorted((have['v0.64.14'][m] & truth[x]) - have['candidate'][n])
        links = links or {}
        if n not in links:
            links[n] = index(kept(names['candidate'][n])[0], now['candidate'][n][0])
        shown = [(r, links[n].get((r[0], r[2], last(x)), 'no row')) for r in rows]
        say(f'   {label[x]}: {len(rows)} right callers of v0.64.14 missing; the rows in the tested commit: {dict(C("leads elsewhere" if s.startswith("leads") else s for _, s in shown).most_common())}')
        for r, s in shown[:: max(1, len(shown) // 6)][:6]:
            say(f'   ROW {plain(r[0])}:{r[2]} | {source(state, r[0].split("::")[0], r[2])} | {s}')


def show(numbers):
    texts = sorted({str(n) for n in numbers}, key=lambda t: (len(t), t))
    return texts[0] if len(texts) == 1 else f'{texts[0]} to {texts[-1]}'


def crate(file):
    parts = plain(file).split('/')
    return next(('/'.join(parts[:parts.index(w)]) for w in ('src', 'tests', 'examples', 'benches') if w in parts), '/'.join(parts[:-1]))


def fits(state, r, line):
    """Does a call with a path fit the `use` lines of its file? A new index leaves many right calls open, so "not in a new index" alone does not mean wrong."""
    try:
        text = (F / f't-{state}' / plain(r[3])).read_text(errors='replace')
    except OSError:
        return 'no source'
    target, inside = plain(r[1]).split('::', 1)
    lines, inside = text.splitlines(), re.split(r'\.|::', inside)
    call = re.sub(r'::<[^<>]*>', '', lines[line - 1]) if 0 < line <= len(lines) else ''
    m = re.search(r'((?:\w+::)+)' + re.escape(inside[-1]) + r'\b', call)
    if not m:
        return 'not a call with a path'
    path = [x for x in m[1].split('::') if x]
    if target == plain(r[3]) and (path[-1] == 'Self' or path == inside[:-1]):
        return 'fits, same file'
    full = path if len(path) > (len(inside) > 1) else None
    for use in re.findall(r'\buse\s+([^;]+);', text):
        for before, names in re.findall(r'([\w:]*?)(?:::)?\{([^{}]*)\}', use) or [use.rpartition('::')[::2]]:
            for n in (x.strip() for x in names.split(',')):
                if n and (n.split(' as ')[-1].strip().split('::')[-1] == path[0] or n == 'self' and before.split('::')[-1] == path[0]):
                    full = [x for x in before.split('::') if x] + ([] if n == 'self' else n.split(' as ')[0].strip().split('::')) + path[1:]
    if not full:
        return 'no use line'
    modules = full[:-1] if len(inside) > 1 else full
    if not modules:
        return 'no use line'
    parts, named = re.split(r'[/.]', target.replace('-', '_')), [x for x in modules if x not in ('crate', 'self', 'super')]
    if modules[0] in ('std', 'core', 'alloc'):
        return 'DOES NOT FIT the use line'
    if modules[0] in ('crate', 'self', 'super'):
        near = crate(target) == crate(r[3]) and (named or modules[0] == 'crate' or os.path.dirname(target) == os.path.dirname(plain(r[3])))
        return 'fits the use line' if near and (not named or named[-1] in parts) else 'DOES NOT FIT the use line'
    if not any(x.startswith(modules[0]) for x in parts):
        return 'DOES NOT FIT the use line'
    return 'fits the use line' if len(named) == 1 or named[-1] in parts else 'DOES NOT FIT the use line'


def judge(head, state, rows):
    """rows: {(source, target, kind, file): line}: calls that only the tested commit has and no new index; the source decides which of them count."""
    judged = {r: fits(state, r, line) for r, line in rows.items()}
    cleared = [r for r in judged if judged[r].startswith('fits')]
    say(f'RULE by source {head}: {len(judged)} calls only in the tested commit and in no new index: {len(cleared)} are right in the source (left open by a new index) and do not count, {len(judged) - len(cleared)} count until they are read: '
        f'{dict(C(judged.values()).most_common())}')
    for r in sorted(judged, key=lambda x: (judged[x].startswith('fits'), judged[x], x))[:max(40, len(judged) - len(cleared)) if len(judged) - len(cleared) < 80 else 80]:
        word = 'RIGHT IN SOURCE' if judged[r].startswith('fits') else 'COUNTS'
        say(f'   {word} ({judged[r]}) {plain(r[3])}:{rows[r]} | {source(state, r[3], rows[r])} | leads to {plain(r[1])}')


def twin_table(case, title, state, names):
    """For every type with a second one of the same name: where do the calls lead that led into it, in every round? A call that leads to the second type is wrong."""
    truth = collections.defaultdict(set)
    for r in kept(f'fresh-{state}-candidate')[0]:
        if r[2] == 'calls':
            truth[r[0], r[3], r[4], last(r[1])].add(r[1])
    start, at = kept('fresh-S0-v0.64.14')[0], {}
    for v in V:
        at[v] = []
        for n in names[v]:
            rows = collections.defaultdict(set)
            for r in kept(n)[0]:
                if r[2] == 'calls':
                    rows[r[0], r[3], r[4], last(r[1])].add(r[1])
            at[v].append(rows)
    worse = []
    for s in plan['sites']['twin']:
        own, second = set(s['targets']), set(s['twins'])
        keys = {(r[0], r[3], r[4], last(r[1])) for r in start if r[1] in own and r[2] == 'calls' and r[3] != 'repo/' + s['file']}

        def where(rows, k):
            to = rows.get(k, set())
            if not to:
                return 'no row'
            if to & second and not truth[k] & to & second:
                return 'THE SECOND TYPE, not so in a new index'
            if any('unresolved' not in x for x in to):
                return 'as in a new index' if to & {x for x in truth[k] if 'unresolved' not in x} else 'elsewhere, not so in a new index'
            return 'open'
        cells = {v: [C(where(rows, k) for k in keys) for rows in at[v]] for v in V}
        say(f'TWIN {case} | {title} | {s["name"]} in {plain(s["file"])} | {len(keys)} calls from other files | ' + ' | '.join(f'{v}: {[dict(c.most_common()) for c in cells[v]]}' for v in V))
        bad = lambda v, k: any('not so in a new index' in where(rows, k) for rows in at[v])
        worse += [(s, k) for k in keys if bad('candidate', k) and not bad('base', k)]
    say(f'RULE twin {case} | {title}: {len(plan["sites"]["twin"])} types; calls that lead to a wrong place in some round of the tested commit and in no round of the base: {len(worse)} {dict(C(s["name"] for s, _ in worse).most_common())}')
    for s, k in sorted(worse, key=lambda x: (x[0]['name'], x[1][1:3]))[:40]:
        to = sorted({x for rows in at['candidate'] for x in rows.get(k, ())})
        say(f'   TWIN WRONG {s["name"]} | {plain(k[1])}:{k[2]} | {source(state, k[1], k[2])} | leads to {[plain(x) for x in to][:3]}, new index {sorted(plain(x) for x in truth[k])[:2]}')


def forms(case, i, title, state, head):
    now, new = {v: kept(f'saves-{case}-{i}-{v}') for v in V}, {v: kept(f'fresh-{state}-{v}') for v in V}
    if not all(now.values()):
        say(f'RULE forms {head}: NOT COMPARED, nothing kept for {[v for v in V if not now[v]]}')
        return
    more, more_new = {v: kept(f'more-saves-{case}-{i}-{v}')[0] for v in V}, {v: kept(f'more-fresh-{state}-{v}')[0] for v in V}
    N, T = {v: four(now[v][0]) for v in V}, {v: four(new[v][0]) for v in V}
    maps = [{r[:4]: m[0] for r, m in x.items()} for x in (more_new['candidate'], more_new['v0.64.14'], more['candidate'], more['base'], more['v0.64.14'])]
    right = T['base'].keys() | T['candidate'].keys()
    lost, wrong = (N['base'].keys() & right) - N['candidate'].keys(), N['candidate'].keys() - right - N['base'].keys()
    gap = (N['v0.64.14'].keys() & right) - N['base'].keys()
    back = gap & N['candidate'].keys()
    say(f'RULE forms {head}: calls by form | right in the base and missing in the tested commit {by_form(lost, *maps)} | wrong only in the tested commit {by_form(wrong, *maps)} | right in v0.64.14, not in the base {by_form(gap, *maps)} | '
        f'of these back with the tested commit {by_form(back, *maps)}')
    judge(head, state, {r: N['candidate'][r][4] for r in wrong if r[2] == 'calls'})
    # the calls that led into the changed types before, from files that the change does not touch
    sites = plan['sites'][case.split('-')[0]]
    touched = {'repo/' + f for s in sites for e in s['edits'] for f in e} | {'repo/' + s['file'] for s in sites}
    old = {t for s in sites for t in s['targets']}
    start = [r for r in kept('fresh-S0-v0.64.14')[0] if r[1] in old and r[2] == 'calls' and r[3] not in touched and r[3] not in {'repo/' + f for f in plan['cases'][case][i][1]}]
    twins = {t for s in sites for t in s.get('twins', ())}
    fresh_new = collections.defaultdict(set)
    for r in new['candidate'][0]:
        if r[2] == 'calls':
            fresh_new[r[0], r[3], r[4], last(r[1])].add(r[1])
    for v in V:
        at = collections.defaultdict(set)
        for r in now[v][0]:
            if r[2] == 'calls':
                at[r[0], r[3], r[4], last(r[1])].add(r[1])
        seen = C()
        for r in start:
            key = (r[0], r[3], r[4], last(r[1]))
            to = sorted(at[key])
            if not to:
                seen['no row'] += 1
                continue
            for b in to[:1]:
                same = 'as in a new index' if b in fresh_new[key] else 'NOT as in a new index'
                seen['open' + (', open in a new index too' if any('unresolved' in x for x in fresh_new[key]) else ', linked in a new index') if 'unresolved' in b
                     else ('the type of the same name' if b in twins else 'the same place as before' if b == r[1] else 'the type that moved or got a new name' if b.split('::')[0] in touched else 'somewhere else') + ', ' + same] += 1
        say(f'   {head} | {v}: the {len(start)} calls that led into the changed types before: {dict(seen.most_common())}')


def all_rounds(case, title, state, names):
    """The same change several times: what every round of the base has right and the tested commit never or not always; what is wrong in the tested commit and in no round of the base."""
    sites = plan['sites'][case.split('-')[0]]
    goals = {t for s in sites for t in s['targets']} | {'repo/' + next(iter(s['edits'][1])) + '::' + t.split('::', 1)[1] for s in sites for t in s['targets']}
    right = set()
    for v in ('base', 'candidate'):
        right |= four(kept(f'fresh-{state}-{v}')[0]).keys()
    forms_new = {r[:4]: m[0] for r, m in kept(f'more-fresh-{state}-candidate')[0].items()}
    seen, rounds, at_line = {v: C() for v in V}, {}, {}
    for v in V:
        rounds[v], score = len(names[v]), []
        for n in names[v]:
            rows = four(kept(n)[0])
            if v == 'candidate':
                at_line.update({r: x[4] for r, x in rows.items()})
            rows = rows.keys()
            seen[v].update(rows)
            into = {r for r in rows if r[1] in goals and r[2] == 'calls'}
            score.append((len(into & right), len(into - right)))
        say(f'ROUNDS {case} | {title} | {v}: calls into the moved types as in a new index / not as in a new index, per round: {score}')
    if not all(rounds.values()):
        say(f'RULE rounds {case} | {title}: NOT COMPARED, rounds {rounds}')
        return
    always = {r for r, n in seen['base'].items() if n == rounds['base'] and r in right}
    never, not_always = {r for r in always if not seen['candidate'][r]}, {r for r in always if 0 < seen['candidate'][r] < rounds['candidate']}
    wrong = {r for r in seen['candidate'] if r not in right and not seen['base'][r]}
    gap = {r for r, n in seen['v0.64.14'].items() if n == rounds['v0.64.14'] and r in right and not seen['base'][r]}
    back = {r for r in gap if seen['candidate'][r] == rounds['candidate']}
    kinds = lambda rows: dict(C(r[2] for r in rows).most_common())
    say(f'RULE rounds {case} | {title}: {rounds} rounds; right in every round of the base: never in the tested commit {kinds(never)}, not in every round {kinds(not_always)}; wrong in the tested commit and in no round of the base {kinds(wrong)}; '
        f'right in every round of v0.64.14 and in none of the base {kinds(gap)}, of these in every round of the tested commit {kinds(back)}')
    say(f'   by form: never {by_form(never, forms_new)}; not in every round {by_form(not_always, forms_new)}; gap {by_form(gap, forms_new)}, back {by_form(back, forms_new)}')
    for r in sorted(x for x in never if x[2] == 'calls')[:40]:
        say(f'   NEVER {plain(r[3])} | {plain(r[0]).split("::")[-1]} -> {plain(r[1])}')
    judge(f'{case} | {title} over all rounds', state, {r: at_line[r] for r in wrong if r[2] == 'calls'})


def newly():
    """Calls that a new index of the tested commit links and one of the base does not, and the other way round, at the same place.
    Every other rule compares a version with its own new index, so a wrong link that the new index makes too shows up only here."""
    for state in ['S0'] + sorted(p.name[6:-15] for p in F.glob('fresh-*-candidate.pickle')):
        index_ = {v: kept(f'fresh-{state}-{v}') for v in ('base', 'candidate')}
        if all(index_.values()):
            break
    else:
        say('NEW INDEX: NOT COMPARED, no state with both')
        return
    at = {v: collections.defaultdict(set) for v in index_}
    for v, rows in index_.items():
        for r in rows[0]:
            if r[2] == 'calls':
                at[v][r[0], r[3], r[4], last(r[1])].add((r[1], *r[5:6]))
    linked = {v: {k: {x for x in to if 'unresolved' not in x[0]} for k, to in at[v].items()} for v in at}
    for title, one, two in (('linked with the tested commit, open with the base', 'candidate', 'base'), ('linked with the base, open with the tested commit', 'base', 'candidate')):
        rows = sorted((k for k, to in linked[one].items() if to and not linked[two].get(k)), key=str)
        kinds = C(fits(state, (k[0], next(iter(linked[one][k]))[0], 'calls', k[1]), k[2]) for k in rows)
        say(f'NEW INDEX {state} | {title}: {len(rows)} places, by the use lines {dict(kinds.most_common())}' + (', a random 60 of them' if len(rows) > 60 else ''))
        for k in sorted(random.Random(int(os.environ.get('PART', '1'))).sample(rows, 60), key=str) if len(rows) > 60 else rows:
            to = sorted(linked[one][k])
            say(f'   READ {plain(k[1])}:{k[2]} | {source(state, k[1], k[2])} | leads to {" and ".join(plain(x[0]) for x in to)} | {fits(state, (k[0], to[0][0], "calls", k[1]), k[2])}')
    rows = sorted((k for k in linked['candidate'].keys() & linked['base'].keys() if linked['candidate'][k] and linked['base'][k] and {x[0] for x in linked['candidate'][k]} != {x[0] for x in linked['base'][k]}), key=str)
    say(f'NEW INDEX {state} | linked in both to different places: {len(rows)} places' + (', the first 60' if len(rows) > 60 else ''))
    for k in rows[:60]:
        say(f'   READ {plain(k[1])}:{k[2]} | {source(state, k[1], k[2])} | base {sorted(plain(x[0]) for x in linked["base"][k])} | tested {sorted(plain(x[0]) for x in linked["candidate"][k])}')


if __name__ == '__main__':
    with open(F / 'plan.pickle', 'rb') as f:
        plan = pickle.load(f)
    tally, switched = collections.defaultdict(list), False
    newly()
    for case in [c for c in plan['cases'] if c in os.environ.get('CASES', c).split(',')]:
        for i, (title, _, state) in enumerate(plan['cases'][case]):
            head = f'{case} | {title}'
            if case.startswith('shared-switch') and not switched:             # every round of every version, whatever file it read first
                all_rounds('shared-switch', title.split(',')[0], state, {v: sorted(p.name[:-7] for p in F.glob(f'saves-shared-switchround*-{i}-{v}.pickle')) for v in V})
                switched = i == len(plan['cases'][case]) - 1
            forms(case, i, title, state, head)
            names = {v: [f'saves-{case}-{i}-{v}'] for v in V}
            if case.endswith('-branch'):
                names = {v: sorted(p.name[:-7] for p in F.glob(f'saves-{case.split("-")[0]}-round*-{i}-{v}.pickle')) for v in V}
                all_rounds(case, title, state, names)
            again = [case + x for x in ('B', 'C') if case + x in plan['cases'] and case + x in os.environ.get('CASES', case).split(',')]
            if again:
                names = {v: [f'saves-{c}-{i}-{v}' for c in [case] + again if (F / f'saves-{c}-{i}-{v}.pickle').exists()] for v in V}
                all_rounds(case, title, state, names)
            if case.startswith('twin'):
                twin_table(case, title, state, names)
            functions(case, i, title, state, names, head, tally)
    for (word, how), where in sorted(tally.items()):
        say(f'VERDICT ten functions, {word}: {how} in {len(where)} steps: {where}')
    say('RESULT measure complete')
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
cat > "$work/mini.py" <<'PY'
"""A small workspace of three crates. Every call that leads into a type is written down with its right target, by hand and not from an index.
The type moves, gets a new name, or is replaced; some variants have a second type of the same name. Then: does each call lead to the right place, is it open, or wrong?"""
import collections, concurrent.futures, pathlib, pickle, re, shutil, subprocess, sys, time, traceback
import languages, moves
P, C = pathlib.Path, collections.Counter
V = ('v0.64.14', 'base', 'candidate')


def say(*x):
    print(*x, flush=True)


def the_type(head, name='Arg', shown='shown'):
    return (head + f'''/// One argument.
pub struct {name} {{
    name: String,
    hint: String,
}}

impl {name} {{
    pub fn new(name: &str) -> {name} {{
        {name} {{ name: name.to_string(), hint: String::new() }}
    }}

    pub fn long(mut self, hint: &str) -> {name} {{
        self.hint = hint.to_string();
        self
    }}

    pub fn hint_width(&self) -> usize {{
        self.hint.len()
    }}

    pub fn {shown}(&self) -> usize {{
        self.name.len() + self.hint.len()
    }}
}}
''')


USES = '''
pub fn by_path() -> Arg {
    Arg::new("x")
}

pub fn by_chain(first: Arg) -> usize {
    let made = Arg::new("y").long("z");
    let rest = first.long("q");
    made.shown() + rest.hint_width()
}

pub fn by_type(one: &Arg) -> usize {
    one.shown()
}

pub fn without_mark(all: &[Arg]) -> usize {
    all.iter().map(|one| one.shown()).sum()
}

pub fn by_name() -> usize {
    helper()
}

pub fn by_module() -> usize {
    helper::helper()
}

pub struct Holder {
    pub arg: Arg,
}

impl Holder {
    pub fn by_field(&self) -> usize {
        self.arg.shown()
    }
}
'''
HELP, IN_CORE, ARG, MOVED, OTHER, TWIN, EXT = 'core/src/helper.rs', 'core/src/uses.rs', 'core/src/arg.rs', 'core/src/arg/moved_arg.rs', 'core/src/other.rs', 'core/src/widgets.rs', 'ext/src/lib.rs'
CARGO = lambda name, *deps: f'[package]\nname = "{name}"\nversion = "0.1.0"\nedition = "2021"\n\n[dependencies]\n' + ''.join(f'{d} = {{ path = "../{d.split("_")[0]}" }}\n' for d in deps)
START = {
    'Cargo.toml': '[workspace]\nmembers = ["core", "ext", "app"]\nresolver = "2"\n',
    'core/Cargo.toml': CARGO('core_lib', 'ext_lib'), 'ext/Cargo.toml': CARGO('ext_lib'), 'app/Cargo.toml': CARGO('app', 'core_lib'),
    'core/src/lib.rs': 'pub mod arg;\npub mod helper;\npub mod other;\npub mod uses;\npub mod widgets;\n\npub use arg::Arg;\n',
    HELP: 'pub fn helper() -> usize {\n    7\n}\n\npub fn second_helper() -> usize {\n    8\n}\n', ARG: the_type(''), OTHER: 'pub fn nothing_else() -> usize {\n    1\n}\n', TWIN: 'pub fn width() -> usize {\n    80\n}\n', EXT: 'pub fn version() -> usize {\n    1\n}\n',
    IN_CORE: 'use crate::arg::Arg;\nuse crate::helper::{self, helper};\n' + USES, 'app/src/lib.rs': 'use core_lib::helper::{self, helper};\nuse core_lib::Arg;\n' + USES.replace('Holder', 'Keeper'),
}
STAYS = 'mod moved_arg;\npub use moved_arg::Arg;\n'
TWO = {TWIN: START[TWIN] + '\n' + the_type('')}
OTHERS = {TWIN: START[TWIN] + '\n' + the_type('').replace('impl Arg {\n', 'impl Arg {\n    pub fn width(&self) -> usize {\n        self.name.len() + self.hint.len()\n    }\n\n', 1)}   # a second type that is not a copy
FAR = {EXT: START[EXT] + '\n' + the_type('')}
RENAMED = {ARG: the_type('', 'Argument')}
NEW, OLD = {MOVED: the_type('')}, {ARG: STAYS}
BACK = {ARG: START[ARG]}
FEW = {TWIN: START[TWIN] + '\npub struct Arg {\n    size: usize,\n}\n\nimpl Arg {\n    pub fn new(name: &str) -> Arg {\n        Arg { size: name.len() }\n    }\n}\n'}
LINE = {ARG: START[ARG].replace('self.hint = hint.to_string();', 'self.hint = hint.')}                             # a line that is not finished
BRACE = {ARG: START[ARG].replace('self.hint = hint.to_string();', 'if hint.is_empty() {\n        self.hint = hint.to_string();')}   # a block without its end
HEAD = {HELP: START[HELP].replace('helper() -> usize {\n    7\n}', 'helper(', 1)}                                  # only the beginning of a function
CALLER = {IN_CORE: START[IN_CORE].replace('Arg::new("x")', 'Arg::new("x"')}                                       # the calling file is not finished
assert all(x[f] != START[f] for x in (LINE, BRACE, HEAD, CALLER) for f in x)
again = lambda x: {f: START[f] for f in x}
AGAIN = {OTHER: START[OTHER] + '\n// Saved again.\n'}
# name: (files at the start, the saves, where the calls lead at the end or None); "branch": a branch switch moves the type, "away": one takes its file away, the next one brings it back
CHANGES = {
    'moved, new file first': ({}, [NEW, OLD], MOVED),
    'moved, both at once': ({}, [{**NEW, **OLD}], MOVED),
    'moved, branch switch': ({}, 'branch', MOVED),
    'moved, old file first': ({}, [OLD, NEW], MOVED),
    'moved, new file first, another file saved in between': ({}, [NEW, AGAIN, OLD], MOVED),
    'moved, old file first, another file saved in between': ({}, [OLD, AGAIN, NEW], MOVED),
    'moved, new file first, second type of this name in the crate': (TWO, [NEW, OLD], MOVED),
    'moved, both at once, second type of this name in another crate': (FAR, [{**NEW, **OLD}], MOVED),
    'moved to another crate, both at once': ({}, [{**FAR, ARG: 'pub use ext_lib::Arg;\n'}], EXT),
    'type renamed': ({}, [RENAMED], None),
    'type renamed, second type of this name in the crate': (TWO, [RENAMED], None),
    'type renamed, second type of this name in another crate': (FAR, [RENAMED], None),
    'type renamed, later another type of this name in the crate': ({}, [RENAMED, AGAIN, TWO], None),
    'type renamed, later another type of this name in another crate': ({}, [RENAMED, AGAIN, FAR], None),
    'type deleted, both at once with another type of this name': ({}, [{ARG: '// Nothing here.\n', **TWO}], None),
    'moved, both at once, and one method renamed': ({}, [{MOVED: the_type('', shown='displayed'), ARG: STAYS}], MOVED),
    'type renamed and back': ({}, [RENAMED, BACK], ARG),
    'method renamed and back': ({}, [{ARG: the_type('', shown='displayed')}, BACK], ARG),
    'function renamed and back': ({}, [{HELP: START[HELP].replace('helper()', 'helper_two()', 1)}, again([HELP])], ARG),
    'half-finished line in the type, then complete': ({}, [LINE, BACK], ARG),
    'half-finished block in the type, then complete': ({}, [BRACE, BACK], ARG),
    'half-finished function, then complete': ({}, [HEAD, again(HEAD)], ARG),
    'half-finished line in the calling file, then complete': ({}, [CALLER, again(CALLER)], ARG),
    'type renamed, second type of this name in the crate that is no copy': (OTHERS, [RENAMED], None),
    'type renamed and back, second type of this name in the crate that is no copy': (OTHERS, [RENAMED, BACK], ARG),
    'moved, both at once, second type of this name in the crate that is no copy': (OTHERS, [{**NEW, **OLD}], MOVED),
    'type renamed and back, second type of this name in the crate': (TWO, [RENAMED, BACK], ARG),
    'type renamed and back, second type of this name in the crate with only new': (FEW, [RENAMED, BACK], ARG),
    'type renamed and back, second type of this name in another crate': (FAR, [RENAMED, BACK], ARG),
    'gone and back by branch switches': ({}, 'away', ARG),
    'gone and back by branch switches, second type of this name in the crate': (TWO, 'away', ARG),
    'gone and back by branch switches, second type of this name in another crate': (FAR, 'away', ARG),
}


def wanted(text, file, target, method):
    """{(function, line, name): where this call leads, or None}"""
    out, function, owner = {}, '', ''
    for n, line in enumerate(text.split('\n'), 1):
        m = re.match(r'(impl) (\w+)|\s*pub fn (\w+)', line)
        if m:
            owner, function = (m[2], function) if m[1] else (owner if line.startswith(' ') else '', m[3])
        for call in re.findall(r'(?<!fn )\b(helper)\(', line):
            out[f'repo/{file}::' + function, n, call] = f'repo/{HELP}::helper'
        for call in re.findall(r'(?:Arg::|\.)(new|long|shown)\(', line):
            out[f'repo/{file}::' + (owner + '.' if owner else '') + function, n, call] = f'repo/{target}::Arg.{call}' if target and not (method and call == 'shown') else None
    return out


def write(folder, files):
    for f, data in files.items():
        (folder / f).parent.mkdir(parents=True, exist_ok=True)
        (folder / f).write_text(data) if data is not None else (folder / f).unlink()


def calls(d):
    at = collections.defaultdict(list)
    for (a, b, k, f, l), o in d.links().items():
        if k == 'calls':
            at[a, l, re.split(r'[.:/]', b)[-1]].append((b, o))
    return at


def one_change(folder, port, version, binary, number, name, fresh):
    start, saves, target = CHANGES[name]
    tree = folder / f't-{number}-{version}-{fresh}'
    last = {k: v for x in ([{**NEW, **OLD}] if saves == 'branch' else [] if saves == 'away' else saves) for k, v in x.items()}
    write(tree, {**START, **start, **(last if fresh else {})})
    d = languages.Daemon(folder / f'd-{number}-{version}-{fresh}', binary, port, [('one', tree)])
    before = calls(d)
    if not fresh and saves in ('branch', 'away'):
        side = folder / f'side-{number}-{version}'
        d.git('checkout', '-q', '-b', 'stay')
        subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
        write(side, last or {ARG: None})
        for a in (('checkout', '-q', '-b', 'next'), ('add', '-A', '-f', '.'), ('commit', '-q', '-m', 'move')):
            subprocess.run(['git', '-C', str(side), '-c', 'user.name=t', '-c', 'user.email=t@example.com', *a], check=True)
        d.git('fetch', '-q', str(side), 'next:next')
        d.settle(8)
        d.git('checkout', '-q', 'next')
        d.settle(10)
        if saves == 'away':
            d.git('checkout', '-q', 'stay')
            d.settle(10)
    elif not fresh:
        for files in saves:
            write(d.repo, files)
            d.settle(10)
    after = calls(d)
    d.stop()
    shutil.rmtree(d.root)
    want = {k: v for f in ('core/src/uses.rs', 'app/src/lib.rs') for k, v in wanted(START[f], f, target, 'method renamed' in name).items()}
    first = {k: v for f in ('core/src/uses.rs', 'app/src/lib.rs') for k, v in wanted(START[f], f, ARG, False).items()}
    out = {}
    for key, right in want.items():
        rows = after.get(key, [])
        to = [b for b, _ in rows if 'unresolved' not in b]
        state = 'no row' if not rows else 'open' if not to else 'right' if to == [right] else 'WRONG ' + ','.join(sorted(x.removeprefix('repo/') for x in to))
        linked = first[key] in [b for b, _ in before.get(key, [])]
        out[key] = (state, linked)
    return out


if __name__ == '__main__':
    folder = P(sys.argv[1])
    folder.mkdir(parents=True)
    binary = dict(x.split('=', 1) for x in sys.argv[2].split(','))
    names, results, bad = list(CHANGES), {}, []

    def job(x):
        k, (number, v, fresh) = x
        try:
            results[names[number], v, fresh] = one_change(folder, 7830 + k, v, binary[v], number, names[number], fresh)
        except (Exception, SystemExit):
            bad.append(f'{names[number]} {v} {fresh}')
            say(f'RESULT BAD {names[number]} {v} {fresh}: ' + traceback.format_exc()[-900:])
    todo = [(i, v, fresh) for i in range(len(names)) for v in V for fresh in (False, True)]
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        list(pool.map(job, enumerate(todo)))
    worse, verdict = C(), []
    for name in names:
        got = {(v, fresh): results.get((name, v, fresh)) for v in V for fresh in (False, True)}
        if not all(got.values()):
            continue
        cell = lambda r: ', '.join(f'{k} {n}' for k, n in sorted(C(s.split(' ')[0] if s.startswith('WRONG') else s for s, _ in r.values()).items()))
        say(f'MINI {name} | {len(got["candidate", False])} calls, linked before the change {" / ".join(str(sum(l for _, l in got[v, False].values())) for v in V)} | '
            + ' | '.join(f'{v}: {cell(got[v, False])} (new index: {cell(got[v, True])})' for v in V))
        right = {v: sum(s == 'right' for s, _ in got[v, False].values()) for v in V}
        fresh_wrong = sum(s.startswith('WRONG') and s != got['base', False][k][0] for k, (s, _) in got['candidate', False].items())
        lost = sum(s == 'right' != got['candidate', False][k][0] for k, (s, _) in got['base', False].items())
        if name.startswith(('moved', 'half', 'gone')) or ' and back' in name:
            word = 'reported on its own' if name.startswith('gone') or 'another crate, both' in name and 'to another' in name or 'second type' in name else 'BINDING'
            # half-finished files and names taken back: a call that a new index of the tested commit leaves open as well does not count
            excused = sum(s == 'right' and got['candidate', False][k][0] == 'open' == got['candidate', True][k][0] for k, (s, _) in got['v0.64.14', False].items()) if name.startswith('half') or 'renamed and back' in name else 0
            if name == 'moved to another crate, both at once':            # the old file says where the type went: at least 90 % of the calls of v0.64.14, none wrong
                bad_ones = sum(s.startswith('WRONG') for s, _ in got['candidate', False].values())
                verdict.append(f'VERDICT small workspace | BINDING | {name}: {"reached" if right["candidate"] >= .9 * right["v0.64.14"] and not bad_ones else "NOT REACHED"}, right calls v0.64.14 {right["v0.64.14"]}, base {right["base"]}, tested {right["candidate"]} (limit {.9 * right["v0.64.14"]:.0f}), wrong {bad_ones} (limit 0)')
            else:
                verdict.append(f'VERDICT small workspace | {word} | {name}: {"reached" if right["candidate"] + excused >= right["v0.64.14"] else "NOT REACHED"}{f" ({excused} open in a new index too)" if excused else ""}, right calls v0.64.14 {right["v0.64.14"]}, base {right["base"]}, tested {right["candidate"]}')
        verdict.append(f'VERDICT small workspace | per call against the base | {name}: new wrong {fresh_wrong}, right ones lost {lost}{"" if not fresh_wrong and not lost else "  <<<<"}')
        for key in got['candidate', False]:
            a, b, c, f = (got[x][key][0] for x in (('v0.64.14', False), ('base', False), ('candidate', False), ('candidate', True)))
            if len({a, b, c}) > 1 or 'WRONG' in a + b + c:
                say(f'   {key[0].removeprefix("repo/")}:{key[1]} {key[2]}: v0.64.14 {a} | base {b} | tested {c} | its new index {f}')
            if c.startswith('WRONG') and c != b:
                worse['new wrong with the tested commit'] += 1
            if b == 'right' and c != 'right':
                worse['right with the base, not with the tested commit'] += 1
            if a == 'right' and b != 'right':
                worse['right in v0.64.14, not with the base'] += 1
                worse['of these right with the tested commit'] += c == 'right'
    for line in verdict:
        say(line)
    say(f'RULE small workspace: {dict(worse)}')
    say('RESULT small workspace ' + ('complete' if not bad else f'NOT COMPLETE {bad}'))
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
if false; then   # the small workspace runs on a machine of its own
  python3 -u "$work/mini.py" "$work/mini" "v0.64.14=$work/gortex-v0.64.14,base=$work/gortex-base,candidate=$work/gortex-current" 2>&1 || failed+=("small workspace")
fi
for language in "${languages[@]}"; do
  read -r name commit <<< "${project[$language]}"
  files="$work/files-$language"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD &&
    [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { failed+=("$language: files"); continue; }
  mv "$files/.git" "$work/history-$language"
  find "$files" -type l -delete
  echo "######## $language: $name at $commit, $(find "$files" -type f | wc -l) files"
  python3 -u "$work/moves.py" all "$language" "$files" "$work/$language" "$work/gortex-base" "$work/gortex-current" 2>&1 || failed+=("$language")
  python3 -u "$work/testslinks.py" "$work/$language" 2>&1 || failed+=("$language: tests links")
  python3 -u "$work/measure.py" "$work/$language" 2>&1 || failed+=("$language: measure")
done
if [ ${#failed[@]} = 0 ]; then echo "RESULT part $PART is complete: ${languages[*]}"; else echo "RESULT BAD part $PART is not complete: ${failed[*]}"; fi
[ ${#failed[@]} = 0 ]
