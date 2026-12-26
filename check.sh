#!/bin/bash
# Links of Rust projects with v0.64.14, a base commit and the tested commit, each checked with what rust-analyzer says about the same line; then 30 files are saved one by one.
# Rules, written down before the data, for each project:
#   1 the tested commit has at least 90 % of the right function links of v0.64.14
#   2 no right link of the base is missing, unless the source shows that it is wrong
#   4 no new kind of wrong link in more than five rows
#   saves: a save without a change of meaning loses no link that the base keeps
#   6: four new indexes of the same files with one program differ in no more links with the tested commit than with the base
#   5: after these saves, the tested commit has at least as many right links as the base after the same saves, in every project
# If the tested commit is the base itself, the run only shows how much chance there is, and the numbers of the base.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/download"
new=$(git rev-parse HEAD^); echo "tested: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
base=231141839a7393490538a06ead05c0a4db338a1c; echo "base: $base"
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
case "${PART:?}" in
  1) places=("tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9" "hyperium/hyper c8161f4358fd8f09949785c93d57fca852491bdf") ;;
  2) places=("clap-rs/clap 54fac10c7b2287eed9eff478105f86dc69aaf0a4" "serde-rs/serde 8efca92505350244fc238dedb719d9d28b00bb21") ;;
  3) places=("ratatui/ratatui e665c36cb14752a61cd777fbd06dbef8474f2add" "BurntSushi/ripgrep 496a9db8afade4e21334133af92fabff15f7cf4e" "tokio-rs/axum 6627d33b94464b7393b243dc6ed6d928e4a2e4e7") ;;
  4) places=("actix/actix-web f5e1c513b5c1ed561c930dc2066a9a9a6ec9a61f" "diesel-rs/diesel 7418251144f204db416ca29eb76fcd0bdf121d6f" "SeaQL/sea-orm 84f933dc2e5fd191f0553b19d4f341d295783799") ;;
  *) exit 2 ;;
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
cat > "$work/judge.py" <<'PY'
"""The links of one Rust project with several versions, each checked with what the compiler's own analysis says about the same line.
judge.py <folder of links.py> <project folder> <work folder> <title> <name=binary>...      the first is v0.64.14, the second the base, the last the tested one

A link is right if the name on its line leads to the same definition in the analysis of rust-analyzer, wrong if it leads to another one,
and not judged if the analysis has nothing there (code that is off in this build, or made by a macro).
After the first index, some files are saved one by one with a comment line at the end. The links must then be those of the first index.
"""
import bisect, collections, json, os, pathlib, re, sqlite3, subprocess, sys, time
sys.path.insert(0, sys.argv[1])
import links as base

P, C = pathlib.Path, collections.Counter
say = lambda *a: print(*a, flush=True)
files, work, title = P(sys.argv[2]).resolve(), P(sys.argv[3]).resolve(), sys.argv[4]
versions = [a.split('=', 1) for a in sys.argv[5:]]
OLD, BASE, NEW = versions[0][0], versions[1][0], versions[-1][0]
KINDS = ('calls', 'references', 'instantiates', 'reads', 'writes', 'accesses_field')
SAVED, SHOW = int(os.environ.get('SAVED', '30')), int(os.environ.get('SHOW', '60'))
source = {}


uses = {}


def lines(f):
    if f not in source:
        p = files / f
        source[f] = p.read_text(errors='replace').split('\n') if p.is_file() else []
    return source[f]


def line(f, n):
    x = lines(f)
    return x[n - 1].strip()[:140] if 0 < n <= len(x) else ''


def in_use(f, n):
    """Is this line part of a use statement?"""
    if f not in uses:
        uses[f], open_ = set(), False
        for i, x in enumerate(lines(f), 1):
            open_ = open_ or bool(re.match(r'\s*(pub(\([^)]*\))?\s+)?use\s', x))
            if open_:
                uses[f].add(i)
                open_ = ';' not in x
    return n in uses[f]


# ---- what the compiler's analysis says ----

def fields(b):
    """The fields of one protobuf message: (number, value)."""
    i, n = 0, len(b)
    while i < n:
        key = shift = 0
        while True:
            c = b[i]; i += 1
            key |= (c & 127) << shift; shift += 7
            if c < 128:
                break
        kind = key & 7
        if kind == 0:
            v = shift = 0
            while True:
                c = b[i]; i += 1
                v |= (c & 127) << shift; shift += 7
                if c < 128:
                    break
            yield key >> 3, v
        elif kind == 2:
            size = shift = 0
            while True:
                c = b[i]; i += 1
                size |= (c & 127) << shift; shift += 7
                if c < 128:
                    break
            yield key >> 3, b[i:i + size]
            i += size
        else:
            i += 8 if kind == 1 else 4


def numbers(b):
    out, v, shift = [], 0, 0
    for c in b:
        v |= (c & 127) << shift; shift += 7
        if c < 128:
            out.append(v); v = shift = 0
    return out


class Analysis:
    """Where every name in the project leads to."""

    def __init__(self, path):
        self.where = collections.defaultdict(set)      # symbol -> {(file, line, name)}
        self.at = collections.defaultdict(list)        # file -> [(line, name as written, symbol)]
        self.packages, occurrences = set(), 0
        for number, doc in fields(memoryview(path.read_bytes())):
            if number != 2:
                continue
            file, found = '', []
            for n, v in fields(doc):
                if n == 1:
                    file = bytes(v).decode()
                elif n == 2:
                    found.append(v)
            text = lines(file)
            for o in found:
                place, symbol, role = [], '', 0
                for n, v in fields(o):
                    if n == 1:
                        place = numbers(v) if isinstance(v, memoryview) else place + [v]
                    elif n == 2:
                        symbol = bytes(v).decode()
                    elif n == 3:
                        role = v
                if len(place) < 3 or not symbol:
                    continue
                a, start = place[0], place[1]
                end = place[2] if len(place) == 3 else None
                name = text[a].encode()[start:end].decode(errors='replace') if a < len(text) else ''
                name = name.removeprefix('r#')
                if symbol.startswith('local '):
                    symbol = f'local {file} {symbol[6:]}'
                occurrences += 1
                if role & 1:
                    self.where[symbol].add((file, a + 1, name))
                    if not symbol.startswith('local '):
                        self.packages.add(self.package(symbol))
                else:
                    self.at[file].append((a + 1, name, symbol))
        for rows in self.at.values():
            rows.sort()
        say(f'{title}: analysis: {len(self.at)} files, {occurrences} names, {len(self.where)} definitions, packages {sorted(self.packages)[:12]}')

    @staticmethod
    def package(symbol):
        return symbol.split(' ')[2] if symbol.count(' ') > 2 else ''

    def leads_to(self, file, first, last, name):
        """What the first name of that spelling or definition on or after a line leads to: (definitions, some of them unknown), or None."""
        rows, found, there = self.at.get(file, []), None, None
        for i in range(bisect.bisect_left(rows, (first, '', '')), len(rows)):
            at, written, symbol = rows[i]
            if at > last or there and at > there:
                break
            to = self.where.get(symbol, ())
            if written != name and not any(d[2] == name for d in to):
                continue
            there, found = at, found or (set(), [False])
            found[0].update(to)
            if not to and (symbol.startswith('local ') or self.package(symbol) in self.packages):
                found[1][0] = True
        return found and (found[0], found[1][0])


# ---- what the versions say ----

def read(store):
    d = sqlite3.connect(f'{store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
    text = lambda table, key: f'(SELECT text FROM {table} WHERE key = {key})'
    keys = 'from_key' in {c[1] for c in d.execute('PRAGMA table_info(edges)')}
    q = f"SELECT {text('symbol_ids', 'from_key')}, {text('symbol_ids', 'to_key')}, kind, {text('edge_paths', 'file_key')}, line, origin, meta" if keys else 'SELECT from_id, to_id, kind, file_path, line, origin, meta'
    nodes = {i: (k, n, f.split('/', 1)[-1], a or 0, b or 0) for i, k, n, f, a, b in d.execute('SELECT id, kind, name, file_path, start_line, end_line FROM nodes WHERE view_gen = 0') if f}
    rows, every = {}, C()
    for a, to, k, f, l, o, m in d.execute(q + ' FROM edges WHERE view_gen = 0'):
        if not f or not f.endswith('.rs'):
            continue
        every[k, 'open' if 'unresolved::' in to else 'project' if to in nodes else 'outside'] += 1
        if k in KINDS:
            m = m if isinstance(m, bytes) else (m or '').encode()
            how = [x.decode() for x in re.findall(rb'"(?:rust_resolution|resolution|via)":\s*"([\w.:-]+)"', m)]
            rows[a, to, k, f.split('/', 1)[-1], l or 0] = ' '.join([o or 'guess', *sorted(set(how))])
    d.close()
    return rows, nodes, every


def spot(nodes, to):
    """A name for a target that all versions share: file, name, and which one of that name in the file."""
    k, n, f, a, _ = nodes[to]
    return f, n, to.split('::', 1)[-1]


class Version:
    def __init__(self, name, store):
        self.name = name
        self.rows, self.nodes, self.every = read(store)
        self.by = collections.defaultdict(list)
        for i, (k, n, f, a, b) in self.nodes.items():
            if f.endswith('.rs') and k not in ('param', 'local', 'import', 'file', 'closure'):
                self.by[f, n].append((a, b, i))
        self.links = {}                                 # (kind, file, line, target) -> how it was found
        self.open = collections.defaultdict(set)        # (kind, file, line, name) -> targets that are open or outside
        self.verdict = {}
        self.near = collections.defaultdict(list)       # (kind, file, line, name) -> targets

    def declared(self, place):
        """The node that stands for a definition of the analysis."""
        f, at, name = place
        found = [(a, b, i) for a, b, i in self.by.get((f, name), ()) if a <= at <= max(a, b)] or [(a, b, i) for a, b, i in self.by.get((f, name), ()) if abs(a - at) < 4]
        return max(found)[2] if found else None

    def owner(self, i):
        up = i.rsplit('.', 1)[0] if '.' in i.split('::', 1)[-1] else ''
        return self.nodes.get(up, ('',))[0]

    def judge(self, truth):
        for (a, to, k, f, l), how in self.rows.items():
            if to not in self.nodes or not self.nodes[to][2].endswith('.rs'):
                name = re.split(r'::|\.|/', to.split('#')[0])[-1]
                self.open[k, f, l, name].add('open' if 'unresolved::' in to else 'outside')
                continue
            kind, name, tf, start, end = self.nodes[to]
            key = (k, f, l, spot(self.nodes, to))
            self.links[key] = how
            self.near[k, f, l, name].append(key[3])
            last = self.nodes[a][4] if a in self.nodes and self.nodes[a][4] else l + 60
            seen = truth.leads_to(f, l, min(max(last, l), l + 60), name)
            if not seen:
                self.verdict[key] = 'not judged'
                continue
            there = {self.declared(p) for p in seen[0]} - {None}
            if to in there or any(p[0] == tf and p[2] == name and start <= p[1] <= max(start, end) and (kind not in ('type', 'interface') or p[1] - start < 12) for p in seen[0]):
                self.verdict[key] = 'right'
            elif any(p[2] == name and 'interface' in (self.owner(to), self.owner(self.declared(p) or '')) for p in seen[0]):
                self.verdict[key] = 'the same method of the trait'
            elif seen[1]:
                self.verdict[key] = 'not judged'
            else:
                self.verdict[key] = 'wrong'

    def of(self, verdict, kind=None):
        return {k for k, v in self.verdict.items() if v == verdict and (kind is None or k[0] == kind)}

    def now(self, key):
        """What this version has where another one has a link."""
        k, f, l, (tf, name, _) = key
        other = self.near.get((k, f, l, name), [])
        return ('leads to ' + ', '.join(f'{x[0]} {x[2]} [{self.verdict[k, f, l, x]}]' for x in other[:2])) if other else '/'.join(sorted(self.open.get((k, f, l, name), ()))) or 'nothing there'



def show(what, keys, *others):
    keys = sorted(keys)
    step = max(1, len(keys) // SHOW)
    say(f'== {title} | {what}: {len(keys)}' + (f', every {step}. of them' if step > 1 else ''))
    for key in keys[::step]:
        k, f, l, t = key
        say(f'ROW {k} {f}:{l} | {line(f, l)} | {t[0]} {t[2]} | ' + ' | '.join(f'{v.name}: {(v.verdict.get(key, "") + " " + v.links[key]) if key in v.links else v.now(key)}' for v in others))


def saves(d, name):
    """Saves files one by one and compares the links with those of the first index."""
    first = read(d.store)[0]
    calls = C(f for (_, _, k, f, _) in first if k == 'calls')
    order = sorted((f for f in calls if (d.repo / f).is_file()), key=lambda f: (calls[f], f))
    chosen = [order[int((i + .5) * len(order) / SAVED)] for i in range(SAVED)] if len(order) > SAVED else order
    for f in chosen:
        p = d.root / 'tmp' / 'next'
        p.write_bytes((d.repo / f).read_bytes() + b'\n// saved\n')
        os.replace(p, d.repo / f)
        d.settle(1)
    d.settle(15)
    after = read(d.store)[0]
    gone, new = first.keys() - after.keys(), after.keys() - first.keys()
    known = lambda r: 'unresolved::' not in r[1]
    lost, more = sorted(r for r in gone if known(r)), sorted(r for r in new if known(r))
    say(f'SUM {title} | {name} | {len(chosen)} files saved one by one with a comment at the end: links lost {len(lost)} {dict(C(r[2] for r in lost))}, links more {len(more)} {dict(C(r[2] for r in more))}')
    for word, rows in (('lost', lost), ('more', more)):
        for r in rows[::max(1, len(rows) // 25)]:
            say(f'ROW after the saves, {word} | {name} | {r[2]} {r[3]}:{r[4]} | {line(r[3], r[4])} | {r[1]} [{first.get(r) or after.get(r)}]')
    for f, n in sorted(C(r[3] for r in lost).items()):
        stay = C(r[2] for r in first.keys() & after.keys() if r[3] == f and known(r))
        now = C(re.sub(r'[^:]*$', '', r[1].split('unresolved::')[-1])[:40] or 'a bare name' for r in new if r[3] == f and not known(r))
        say(f'FILE {title} | {name} | {f}: {n} links lost, {dict(stay)} stayed; open now instead: {dict(now)}')
    return {r[1:] for r in lost}, {r[1:] for r in more}


got, moved, later = {}, {}, {}
tools = os.environ['PATH']                              # the daemons must not find rust-analyzer: it would link calls itself
os.environ['PATH'] = ':'.join(x for x in tools.split(':') if '.cargo' not in x)
for n, (name, binary) in enumerate(versions):
    began = time.time()
    d = base.Daemon(work / f'{title}-{name}', binary, 7300 + 5 * n, [('start', files)])
    got[name] = Version(name, d.store)
    if name != OLD:
        moved[name] = saves(d, name)
        later[name] = Version(name, d.store)
    d.stop()
    say(f'{time.strftime("%T")} {title} {name}: {len(got[name].rows)} links to judge, {time.time() - began:.0f} s')

import shutil
again = {}
for n, (name, binary) in enumerate(versions):
    if name == OLD:
        continue
    runs = [{r for r in got[name].rows if 'unresolved::' not in r[1]}]
    for i in range(3):
        d = base.Daemon(work / f'{title}-{name}-again{i}', binary, 7400 + 20 * n + 5 * i, [('start', files)])
        runs.append({r for r in read(d.store)[0] if 'unresolved::' not in r[1]})
        d.stop()
        shutil.rmtree(work / f'{title}-{name}-again{i}', ignore_errors=True)
    again[name] = set.union(*runs) - set.intersection(*runs)
    say(f'AGAIN {title} | {name} | four new indexes: links {[len(r) for r in runs]}; not in all four: {len(again[name])} {dict(C(r[2] for r in again[name]))}')
    for r in sorted(again[name])[::max(1, len(again[name]) // 20)]:
        say(f'ROW differs | {name} | {r[2]} {r[3]}:{r[4]} | {line(r[3], r[4])} | {r[1]} | in {[i for i, x in enumerate(runs) if r in x]}')
say(f'RULE 6 {title}: links that differ between new indexes: {BASE} {len(again[BASE])}, {NEW} {len(again[NEW])}: {"ok" if len(again[NEW]) <= len(again[BASE]) else "READ THE ROWS"}')

env = {**os.environ, 'PATH': tools, 'CARGO_TARGET_DIR': str(work / 'target'), 'RUSTUP_TOOLCHAIN': os.environ.get('RUSTUP_TOOLCHAIN', 'stable')}
truth = None
for config in ({'cargo': {'features': 'all'}}, {}):
    began, out = time.time(), work / f'{title}.scip'
    (work / 'analysis.json').write_text(json.dumps(config))
    r = subprocess.run(['rust-analyzer', 'scip', str(files), '--output', str(out), '--config-path', str(work / 'analysis.json')], cwd=files, env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=3000)
    say(f'{title}: rust-analyzer {config} ended with {r.returncode} after {time.time() - began:.0f} s, {out.stat().st_size if out.exists() else 0} bytes; {r.stderr.strip()[-300:]!r}')
    if r.returncode == 0 and out.exists() and out.stat().st_size > 10000:
        truth = Analysis(out)
        if truth.where:
            break
if not truth or not truth.where:
    say(f'RESULT BAD {title}: no analysis')
    sys.exit(1)

for v in got.values():
    v.judge(truth)
    for k in KINDS:
        t = C(x for key, x in v.verdict.items() if key[0] == k)
        if t:
            say(f'COUNT {title} | {v.name} | {k}: ' + ', '.join(f'{w} {t[w]}' for w in ('right', 'the same method of the trait', 'wrong', 'not judged')) + f', open or outside {v.every[k, "open"] + v.every[k, "outside"]}')
for k in sorted({k for v in got.values() for k, _ in v.every}):
    say(f'KIND {title} | {k} | ' + ' | '.join(f'{v.name}: project {v.every[k, "project"]}, open {v.every[k, "open"]}, outside {v.every[k, "outside"]}' for v in got.values()))

old, was, new = got[OLD], got[BASE], got[NEW]
bad = ['rule 6'] if len(again[NEW]) > len(again[BASE]) else []
function = lambda v, key: any(v.nodes[i][0] in ('function', 'method') for _, _, i in v.by.get(key[3][:2], ()))
fine = {x: {k for k in got[x].of('right', 'calls') | got[x].of('the same method of the trait', 'calls') if function(got[x], k)} for x in got}
if OLD != NEW:
    # Clarified on 26 December, after the first data: only the calls that the analysis leads to the same place decide. The calls whose place is the method
    # of the trait, with the method of one type that has the trait in the version, have a row of their own. Before, both were counted together.
    strict = {x: {k for k in fine[x] if got[x].verdict[k] == 'right'} for x in got}
    for word, group in (('right function links', strict), ('links to the same method of the trait', {x: fine[x] - strict[x] for x in got}), ('both together, as counted before', fine)):
        kept, had, all_ = len(group[OLD] & new.links.keys()), len(group[OLD] & was.links.keys()), len(group[OLD])
        share = kept / max(1, all_)
        say(f'RULE 1 {title}: {word}: {OLD} {all_}, {BASE} {len(group[BASE])}, {NEW} {len(group[NEW])}; of those of {OLD}, {NEW} has {kept}, {100 * share:.1f} %, and {BASE} {had}, {100 * had / max(1, all_):.1f} %' + ((': ok' if share >= .9 else ': BAD') if group is strict else ''))
        group is strict and share < .9 and bad.append('rule 1')
right = {x: got[x].of('right') | got[x].of('the same method of the trait') for x in got}
lost = right[BASE] - new.links.keys()
say(f'RULE 2 {title}: right links of {BASE} that {NEW} does not have: {len(lost)} {dict(C(k[0] for k in lost))}: {"ok" if not lost else "READ THE ROWS"}; {NEW} has {len(right[NEW] - was.links.keys())} right ones more {dict(C(k[0] for k in right[NEW] - was.links.keys()))}')
there = {k[1:] for k in new.links}
gone = {k for k in lost if k[1:] not in there}
use = {k for k in gone if in_use(k[1], k[2])}
decl = {k for k in gone - use if any(k[2] == a for a, _, _ in new.by.get(k[3][:2], ()) if k[1] == k[3][0])}
gone = gone - use - decl
say(f'RULE 2 {title}: of these {len(lost)}: the same place leads there with another kind of link {len([k for k in lost if k[1:] in there])}, use lines {len(use)}, the declaration itself {len(decl)}, really gone {len(gone)} {dict(C(k[0] for k in gone))}')
lost and bad.append('rule 2')
maybe = was.of('not judged') - new.links.keys()
say(f'RULE 2 {title}: links of {BASE} that nothing judges and {NEW} does not have: {len(maybe)} {dict(C(k[0] for k in maybe))}; more {len(new.of("not judged") - was.links.keys())}')
def between(key):
    """Does this link go from one crate to another?"""
    roots = []
    for f in (key[1], key[3][0]):
        p = (files / f).parent
        while p != files and not (p / 'Cargo.toml').is_file():
            p = p.parent
        roots.append(p)
    return roots[0] != roots[1]


for word, one, other in (('only with ' + NEW, new, was), ('only with ' + BASE, was, new)):
    t = C((key[0], v) for key, v in one.verdict.items() if key not in other.links and between(key))
    say(f'CRATES {title} | links between crates {word}: ' + (', '.join(f'{k} {v} {n}' for (k, v), n in sorted(t.items())) or 'none'))

wrong = new.of('wrong') - was.links.keys()
forms = {x: C((k[0], got[x].links[k]) for k in got[x].of('wrong')) for x in got}
fresh = {f: n for f, n in C((k[0], new.links[k]) for k in wrong).items()}
unknown = {f: n for f, n in fresh.items() if not forms[BASE][f]}
say(f'RULE 4 {title}: wrong links only with {NEW}: {len(wrong)}, only with {BASE}: {len(was.of("wrong") - new.links.keys())}; by kind and way {fresh}; ways that {BASE} has no wrong link of: {unknown}: {"ok" if all(n <= 5 for n in unknown.values()) else "READ THE ROWS"}')
any(n > 5 for n in unknown.values()) and bad.append('rule 4')
for v in later.values():
    v.judge(truth)
target = lambda v, key: next((v.nodes[i][0] for _, _, i in v.by.get(key[3][:2], ()) if spot(v.nodes, i) == key[3]), 'other')
for word in ('right', 'the same method of the trait', 'wrong'):
    n = {(x, when): len(v.of(word)) for when, group in (('before', got), ('after', later)) for x, v in group.items()}
    say(f'RULE 5 {title}: {word}: {BASE} {n[BASE, "before"]} before the saves, {n[BASE, "after"]} after; {NEW} {n[NEW, "before"]} before, {n[NEW, "after"]} after'
        + ((': ok' if n[NEW, 'after'] >= n[BASE, 'after'] else ': BAD') if word == 'right' else ''))
    word == 'right' and n[NEW, 'after'] < n[BASE, 'after'] and bad.append('rule 5')
for k in KINDS:
    say(f'RULE 5 {title}: right, {k}: ' + '; '.join(f'{x} {len(got[x].of("right", k))} -> {len(later[x].of("right", k))}' for x in (BASE, NEW)))
fell = {x: got[x].of('right') - later[x].links.keys() for x in (BASE, NEW)}
for x, other in ((BASE, NEW), (NEW, BASE)):
    say(f'RULE 5 {title}: right links of {x} that the saves cost: {len(fell[x])}, of which {other} never had {len(fell[x] - got[other].links.keys())}, has after the saves {len(fell[x] & later[other].links.keys())}; '
        f'by kind, target and way {dict(C((k[0], target(got[x], k), got[x].links[k]) for k in fell[x]).most_common(12))}')
behind = later[BASE].of('right') - later[NEW].links.keys()
say(f'RULE 5 {title}: right after the saves with {BASE}, not there with {NEW}: {len(behind)} {dict(C((k[0], target(later[BASE], k)) for k in behind))}; {NEW} had {len(behind & got[NEW].links.keys())} of them before the saves')
show(f'right after the saves with {BASE}, not there with {NEW}, though {NEW} had it before', behind & got[NEW].links.keys(), later[BASE], later[NEW], got[NEW])
a, b = (moved[x][0] for x in (BASE, NEW))
say(f'RULE saves {title}: lost after the saves with {BASE} {len(a)}, with {NEW} {len(b)}, only with {NEW} {len(b - a)} {dict(C(r[1] for r in b - a))}: {"ok" if not b - a else "READ THE ROWS"}')
b - a and bad.append('saves')
show(f'right with {BASE}, nothing leads there with {NEW}', gone, was, new, old)
show(f'not judged, not there with {NEW}', maybe, was, new)
show(f'wrong, between crates, only with {NEW}', {k for k in wrong if between(k)}, new, was)
show(f'wrong, only with {NEW}', wrong, new, was)
show(f'right with {OLD}, not there with {NEW}, calls', fine[OLD] - new.links.keys(), old, new, was)
show(f'right, only with {NEW}', right[NEW] - was.links.keys(), new, was)
say(f'RESULT {title}: ' + ('ok' if not bad else 'READ: ' + ', '.join(bad)))
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do
  curl -fsSL --retry 5 --retry-all-errors -o "$work/download/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }
done
(cd "$work/download" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
tar -xzf "$work/download/gortex_linux_amd64.tar.gz" -C "$work/download" && cp "$(find "$work/download" -type f -name gortex | head -1)" "$work/gortex-old" || { echo "RESULT BAD no program"; exit 1; }
git cat-file -e "$base^{commit}" 2>/dev/null || git fetch -q --depth 1 origin "$base" || { echo "RESULT BAD no base"; exit 1; }
for x in "base $base" "tested $new"; do
  read -r n c <<< "$x"
  git worktree add -q --detach "$work/src-$n" "$c" && (cd "$work/src-$n" && go build -trimpath -o "$work/gortex-$n" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
done
rustup toolchain install stable --profile minimal --component rust-analyzer,rust-src 2>&1 | tail -2
RUSTUP_TOOLCHAIN=stable rust-analyzer --version || { echo "RESULT BAD no rust-analyzer"; exit 1; }
failed=0
for place in "${places[@]}"; do
  read -r name commit <<< "$place"; title=${name#*/}
  files="$work/files-$title"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD || { echo "RESULT BAD $name: files"; failed=1; continue; }
  echo "######## $name at $(git -C "$files" rev-parse HEAD), $(find "$files" -name '*.rs' | wc -l) Rust files"
  mv "$files/.git" "$work/history-$title"; find "$files" -type l -delete
  python3 -u "$work/judge.py" "$work" "$files" "$work/run" "$title" "v0.64.14=$work/gortex-old" "base=$work/gortex-base" "tested=$work/gortex-tested" 2>&1 || { echo "RESULT BAD $name"; failed=1; }
  [ -d "$work/target" ] && rm -r "$work/target"
done
[ $failed = 0 ] && echo "RESULT part $PART is complete"
