#!/bin/bash
# Kotlin, ordinary saves and branch switches in kotlinx.coroutines and kotlinpoet, with v0.64.14, c24e58779, the commit under test and the commit before #3002.
# 1. After a save of Job.kt or Time.kt c24e58779 links calls in files that nobody saved, which a new index leaves open. The commit under test doesn't. Who has these calls before the save, and who after it?
#    Two ways: an empty line at the end of the file, and the two saves of the everyday run (a function gets another name and its old one back). Lines RESULT LINKED AFTER A SAVE.
#    Written down before the data: if all versions have them open before the save, nobody loses anything by saving. If v0.64.14 has some before the save and the commit under test doesn't, that is a loss in the first index.
# 2. Two calls of delay (coroutines) and 18 of FileSpec.get (kotlinpoet) were lost after other files had been deleted and had come back. Does an ordinary save or a branch switch lose them too? Lines RESULT ORDINARY:
#    one empty line in each of four files, one after the other; branches where one of the four files is away; a branch where all four have one line more. "LOST" means yes.
# One part, about 60 minutes.
set -uo pipefail
START=$(date +%s); export START
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl"
new=$(git rev-parse HEAD^); base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c; before=96262545ae49fd72c3ed257e66fc8844fe6abb58; echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
[ "${PART:?}" = 1 ] || { echo "RESULT BAD no such part"; exit 2; }
git merge-base --is-ancestor "$base" "$before" && git merge-base --is-ancestor "$before" "$new" || { echo "RESULT BAD the commits don't follow each other"; exit 1; }
git grep -q 'func carrySharedAnnotation(' "$new" -- internal/indexer/ && ! git grep -q 'func carrySharedAnnotation(' "$before" -- internal/indexer/ || { echo "RESULT BAD #3002 isn't between the two commits"; exit 1; }
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$work/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }; done
(cd "$work/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
mkdir -p "$work/old" && tar -xzf "$work/dl/gortex_linux_amd64.tar.gz" -C "$work/old" && cp "$(find "$work/old" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || { echo "RESULT BAD no program"; exit 1; }
versions="v0.64.14=$work/gortex-v0.64.14"
for x in "c24e58779=$base" "before-3002=$before" "tested=$new"; do
  c=${x##*=}; git worktree prune; git worktree add -q --detach "$work/src-$c" "$c" && (cd "$work/src-$c" && go build -trimpath -o "$work/gortex-$c" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
  rm -rf "$work/src-$c"; versions="$versions,${x%%=*}=$work/gortex-$c"
done
cat > "$work/names.py" <<'PY'


"""Two much used files get another name. Does find_usages still list the callers of their methods?"""
import collections, concurrent.futures, functools, json, os, pathlib, random, re, shutil, sqlite3, subprocess, sys, threading, time, traceback, urllib.request
P, C = pathlib.Path, collections.Counter
QUIET, OLD, NEW = int(os.environ.get('QUIET', '12')), 'v0.64.14', 'tested'
ENDINGS = {'rust': ('.rs',), 'dart': ('.dart',), 'go': ('.go',), 'java': ('.java',), 'scala': ('.scala',), 'php': ('.php',), 'csharp': ('.cs',), 'kotlin': ('.kt',), 'swift': ('.swift',),
           'cpp': ('.h', '.hpp'), 'ruby': ('.rb',), 'python': ('.py',), 'typescript': ('.ts', '.tsx')}
SKIP = re.compile(r'(^|/)(test|tests|__tests__|spec|testing|testdata|examples?|samples?|docs?|vendor|third[-_]?party|bench(marks?)?|perf|fixtures?|node_modules|deps|gtest|scripts?|tools?|private)/'
                  r'|[Tt]ests?/|\.(test|spec|stories)\.|[_.-]test\.|Tests?\.|(^|/)test_|\.d\.ts$|(^|/)(__init__\.py|index\.tsx?|mod\.rs|lib\.rs|main\.rs)$')
USES = {'calls', 'references', 'reads', 'writes', 'instantiates', 'typed_as', 'extends', 'implements', 'accesses_field', 'returns', 'overrides', 'composes'}
ALSO = {'dart': ('packages/flutter_bloc/lib/src/bloc_provider.dart', 'pkgs/shelf/lib/src/response.dart', 'packages/provider/lib/src/change_notifier_provider.dart',
                 'packages/provider/lib/src/listenable_provider.dart'), 'scala': ('kernel-laws/shared/src/main/scala/cats/kernel/laws/EqLaws.scala',)}   # moved as well, calls on the type count too
KNOWN = ('python', 'typescript', 'kotlin', 'dart')
STATES = ('switched', 'switched back', 'saved, new file first', 'saved, old file first')
LOCK = threading.Lock()


def say(*a):
    with LOCK:
        print(*a, flush=True)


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


plain = lambda x: x.removeprefix('repo/')
is_open = lambda b: 'unresolved::' in b


@functools.lru_cache(200000)
def last(b):
    """the bare name at the end of an ID or of an open target"""
    return re.sub(r'(<.*|#.*|\(.*)$', '', re.split(r'[.:/]', b)[-1])


class Daemon:
    """one daemon with its own home folder and a copy of the project under repo/"""

    def __init__(self, root, binary, port, tree):
        root.mkdir(parents=True)
        self.root, self.binary, self.store, self.repo, self.repos = root, binary, root / 'store.sqlite', root / 'repo', ['repo']
        home = root / 'home'
        for d in (home, root / 'tmp'):
            d.mkdir()
        go = shutil.which('go')
        self.env = {'PATH': (os.path.dirname(go) + ':' if go else '') + '/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin', 'LANG': 'C.UTF-8', 'USER': 'user', 'SHELL': '/bin/bash', 'TMPDIR': str(root / 'tmp'),
                    'GORTEX_DAEMON_SOCKET': str(root / 'd.sock'), 'GORTEX_DAEMON_PIDFILE': str(root / 'd.pid'), 'GORTEX_DAEMON_LOGFILE': str(root / 'daemon.log'), 'GORTEX_POTION_DOWNLOAD': '0',
                    **{k: str(home) for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')}, **GO}
        shutil.copytree(tree, self.repo)
        self.git('init', '-q', '-b', 'stay', '.')
        self.git('add', '-A', '-f', '.')
        self.git('commit', '-q', '-m', 'start')
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'], cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        RUNNING.append(self.p)
        self.wait(lambda: urllib.request.urlopen(f'http://127.0.0.1:{port}/v1/health', timeout=5).status == 200, 'the daemon did not answer')
        self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '20m', str(self.repo)], cwd=self.repo, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=self.log).returncode == 0, 'the project is not tracked')
        self.settle()

    def git(self, *a, cwd=None):
        subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'core.autocrlf=false', '-c', 'gc.auto=0', '-c', 'maintenance.auto=false', *a], cwd=cwd or self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

    def wait(self, ready, failed, limit=300):
        end = time.time() + limit
        while time.time() < end and self.p.poll() is None:
            try:
                if ready():
                    return
            except OSError:
                pass
            time.sleep(1)
        raise RuntimeError(failed + ': ' + (self.root / 'stdout.txt').read_text(errors='replace')[-500:])

    def used(self):
        """processor seconds of the daemon and of what it has started"""
        found = {}
        if os.path.isdir('/proc/self'):
            for d in os.listdir('/proc'):
                if d.isdigit():
                    try:
                        s = open(f'/proc/{d}/stat').read().rsplit(')', 1)[1].split()
                    except OSError:
                        continue
                    found[int(d)] = int(s[1]), sum(map(int, s[11:15])) / os.sysconf('SC_CLK_TCK')
        else:
            for line in subprocess.run(['ps', '-axo', 'pid=,ppid=,time='], capture_output=True, text=True).stdout.splitlines():
                pid, parent, t = line.split()
                found[int(pid)] = int(parent), sum(float(x) * 60 ** n for n, x in enumerate(reversed(re.split('[:-]', t))))
        total, todo = 0, [self.p.pid]
        while todo:
            p = todo.pop()
            total += found.get(p, (0, 0))[1]
            todo += [c for c, (parent, _) in found.items() if parent == p]
        return total

    def pending(self):
        r = subprocess.run([self.binary, 'daemon', 'status', '--format', 'json'], cwd=self.root / self.repos[0], env=self.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120)
        try:
            s = json.loads(r.stdout)
        except ValueError:
            return ['no answer']
        found = [k for k in ('ready', 'enrichment_complete') if not s.get(k)]

        def walk(o):
            for k, v in o.items() if isinstance(o, dict) else enumerate(o) if isinstance(o, list) else ():
                if v and k in ('relations_pending', 'loading', 'rebuild_phase', 'restamp_state', 'work_outstanding'):
                    found.append(f'{k}={json.dumps(v)[:80]}')
                walk(v)
        walk(s)
        return found

    def settle(self, limit=900):
        """until the daemon was quiet for a while and names no open work"""
        start = quiet = time.time()
        used, why = self.used(), ['never quiet']
        while time.time() - start < limit:
            time.sleep(1)
            now = self.used()
            if now - used > .2:
                quiet = time.time()
            used = now
            if self.p.poll() is not None:
                raise RuntimeError('the daemon stopped')
            if time.time() - quiet >= QUIET:
                why = self.pending()
                if not why:
                    return quiet - start
                if time.time() - quiet > QUIET + 60:
                    say('   quiet, but it says:', why)
                    return quiet - start
                time.sleep(2)
                used = self.used()
        raise RuntimeError(f'not at rest after {limit} s: {why}')
    def save(self, files):
        for f, data in files.items():
            target = self.repo / f
            if data is None:
                target.unlink()
                continue
            target.parent.mkdir(parents=True, exist_ok=True)
            (self.root / 'tmp/next').write_bytes(data)
            os.replace(self.root / 'tmp/next', target)
        return self.settle()

    def read(self, names=None, files=(), places=()):
        """{(caller, target, kind, file, line): (origin, marks as stored)}; with names only the links of these names or into these files"""
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        text = lambda table, key: f'(SELECT text FROM {table} WHERE key = {key})'
        keys = 'from_key' in {c[1] for c in d.execute('PRAGMA table_info(edges)')}
        q = f"SELECT {text('symbol_ids', 'from_key')}, {text('symbol_ids', 'to_key')}, kind, {text('edge_paths', 'file_key')}, line, origin, meta, confidence" if keys else 'SELECT from_id, to_id, kind, file_path, line, origin, meta, confidence'
        out, one = {}, {}
        for a, b, k, f, l, o, m, sure in d.execute(q + ' FROM edges WHERE view_gen = 0'):
            if k in USES and (names is None or last(b) in names or b.split('::')[0] in files or (f, l) in places):
                out[one.setdefault(a, a), one.setdefault(b, b), k, one.setdefault(f, f) or '', l or 0] = (o or ('guess' if (sure or 0) < .5 else 'none, sure' if sure >= .9 else 'none, likely'), m if names is not None else None)
        d.close()
        return out

    def nodes(self):
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        out = {i: (k, n, f) for i, k, n, f in d.execute('SELECT id, kind, name, file_path FROM nodes WHERE view_gen = 0')}
        d.close()
        return out

    def ask(self, ids, every=False):
        """find_usages for each method: (its call rows, total, hint for calls by name only, left out as uncertain, error)"""
        out = []
        for i in ids:
            r = subprocess.run([self.binary, 'call', 'find_usages', '--json', json.dumps({'id': i, 'limit': 0, 'max_bytes': 0}), '--index', str(self.repo), '--format', 'json', '--quiet'], cwd=self.repo, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=300)
            try:
                a = json.loads(r.stdout)
                rows = {(e['from'], e.get('file_path') or '', e.get('line') or 0, *([e.get('kind')] if every else [])) for e in a.get('edges') or [] if every or e.get('kind', 'calls') == 'calls'}
                out.append((rows, a.get('total_edges'), a.get('name_only_candidates'), a.get('heuristic_suppressed'), 'CUT SHORT' if a.get('truncated') or any(k.startswith('_dropped') for k in a) else '' if rows else ' '.join(r.stdout.split())[:160]))
            except (ValueError, KeyError, TypeError, AttributeError):
                out.append((set(), None, None, None, ' '.join((r.stdout + r.stderr).split())[:160]))
        return out

    def limit(self, since):
        """(refusals, waiting calls that were looked at, waiting calls that were dropped) in the log since then"""
        refused, waiting, dropped, seen, longest = [], 0, 0, set(), 0
        for name in ('stdout.txt', 'daemon.log'):
            if (self.root / name).exists():
                for line in open(self.root / name, errors='replace'):
                    if line in seen or 'incoming' not in line:
                        continue
                    seen.add(line)
                    try:
                        j = json.loads(line)
                    except ValueError:
                        continue
                    if not isinstance(j.get('ts'), (int, float)) or j['ts'] < since:
                        continue
                    if 'incoming stub admission refused' in str(j.get('msg')):
                        refused.append(f"{j.get('leg')}: {j.get('stub_keys')} names, {j.get('inspected')} rows, limit {j.get('limit')}")
                    if 'incoming_pending' in j and isinstance(j.get('total'), (int, float)):
                        longest = max(longest, j['total'])
                    waiting, dropped = max(waiting, j.get('incoming_pending') or 0), max(dropped, j.get('incoming_admission_dropped') or 0)
        return refused, waiting, dropped, longest

    def stop(self):
        try:
            subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
        except subprocess.TimeoutExpired:
            say('   the daemon did not stop within two minutes')
        try:
            self.p.wait(60)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.log.close()
        shutil.rmtree(self.root, ignore_errors=True)


class Project:
    def __init__(self, language, name, files, root, versions):
        self.language, self.name, self.files, self.root, self.versions = language, name, files, root, versions
        self.first, self.known, self.have, self.asked, self.stored, self.limits, self.bad = {}, {}, threading.Event(), {}, {}, {}, []
        self.asked_more, self.took = {}, {}
        self.lines, self.imports = {}, {}
        root.mkdir(parents=True)

    def text(self, file, line):
        f = plain(file)
        if f not in self.lines:
            try:
                self.lines[f] = (self.files / f).read_text(errors='replace').split('\n')
            except OSError:
                self.lines[f] = []
        return self.lines[f][line - 1].strip() if 0 < line <= len(self.lines[f]) else ''

    def near(self, file, line, name):
        """the line of a call; in a chain over several lines the one with the name"""
        for n in range(line, line + 40):
            text = self.text(file, n)
            if re.search(r'(?<![\w$])' + re.escape(name) + r'(?![\w$])', text):
                return text
        return self.text(file, line)

    def on_value(self, name, owner, text, file=''):
        """is it written as value.name, not as Type.name"""
        m = re.search(r'([\w$]*)[)\]}>"\'?!]*\s*(?:\?\.|!!\.|&\.|->|\.)\s*' + re.escape(name) + r'(?![\w$])', text)
        return bool(m) and m[1] != owner and not (self.language == 'python' and m[1] in self.modules(file))

    def modules(self, file):
        """names of modules that a Python file imports: click.echo is no call on a value"""
        if file not in self.imports:
            self.text(file, 1)
            self.imports[file] = {x.split('.')[0] for l in self.lines.get(plain(file), []) for x in re.findall(r'^\s*import\s+(?:[\w.]+\s+as\s+)?([\w.]+)', l)}
        return self.imports[file]

    def moved(self, f):
        """(new path, what stays in the old file or None)"""
        path, lang = P(f), self.language
        new = path.with_name(('Moved' if lang in ('java', 'scala', 'php', 'csharp', 'kotlin', 'swift') else 'moved_') + path.name)
        text = (self.files / f).read_text(errors='replace')
        stem = new.name.removesuffix(path.suffix)
        if lang == 'rust':
            left = f'#[path = "{new.name}"]\nmod {stem};\npub use {stem}::*;\n'
        elif lang == 'dart':
            left = f"export '{new.name}';\n"
        elif lang == 'python':
            left = f"from .{stem} import " + ', '.join(dict.fromkeys(re.findall(r'^(?:class|def|async def)\s+(\w+)', text, re.M))) + '\n'
        elif lang == 'typescript':
            left = f"export * from './{stem}'\n" + (f"export {{ default }} from './{stem}'\n" if 'export default' in text else '')
        elif lang == 'ruby':
            left = f"# frozen_string_literal: true\n\nrequire_relative '{stem}'\n"
        elif lang == 'cpp':
            left = f'#include "{new.name}"\n'
        else:
            left = None
        return str(new), left and left.encode()

    def choose(self):
        """the two files, the ten methods and the changes; the same for both versions"""
        nodes, waiting = self.known[NEW], C(last(b) for (a, b, k, f, l) in self.first[NEW] if is_open(b) and k == 'calls')
        both = self.first[OLD].keys() & self.first[NEW].keys()
        count, per_file, declared = collections.defaultdict(C), C(), collections.defaultdict(set)
        for i, (kind, name, file) in nodes.items():
            if kind in ('method', 'function') and file:
                declared[file].add(name)
        also = [f'repo/{f}' for f in ALSO.get(self.language, ()) if (self.files / f).exists()]
        for a, b, k, f, l in both:
            if k != 'calls' or is_open(b) or b not in nodes:
                continue
            kind, name, file = nodes[b]
            if kind != 'method' or not file or file == f or not file.endswith(ENDINGS[self.language]) or SKIP.search(plain(file)):
                continue
            if self.on_value(name, b.split('::')[-1].split('.')[-2] if '.' in b.split('::')[-1] else '', self.near(f, l, name), f):
                count[b][f] += 1
                per_file[file] += 1
            elif file in also:
                count[b][f] += 1
        simple = lambda f: not (self.language == 'dart' and re.search(r'^part ', (self.files / plain(f)).read_text(errors='replace'), re.M))
        able = [f for f, _ in per_file.most_common(60) if simple(f)]
        able += [f for f in also if f not in able and len(able) < 2]
        if len(able) < 2:
            raise RuntimeError('not two files with method calls on values')
        rows = lambda f: sum(waiting[n] for n in declared[f])
        first = able[0]
        second = max((f for f in able[1:] if per_file[f] >= max(20, per_file[first] * .03)), key=rows, default=able[1])
        self.old = list(dict.fromkeys([first, second, *also]))
        for f in able[:6]:
            say(f'  {f}: {per_file[f]} method calls on values from other files, {rows(f)} open calls with the names that it declares')
        self.new, left, news = {}, {}, {}
        for f in self.old:
            new, stays = self.moved(plain(f))
            self.new[f] = 'repo/' + new
            left[plain(f)], news[new] = stays, (self.files / plain(f)).read_bytes()
        self.edits = news, left
        inside = {f: [m for m, _ in sorted(((m, sum(n for x, n in c.items() if x not in self.old)) for m, c in count.items() if nodes[m][2] == f), key=lambda x: (-x[1], x[0]))] for f in self.old}
        calls = lambda m: sum(n for x, n in count[m].items() if x not in self.old)
        picked = sorted((m for f in self.old for m in inside[f]), key=lambda m: (-calls(m), m))[:10]
        for m in inside[second][:3]:
            if m not in picked:
                picked = picked[:9 - sum(nodes[x][2] == second for x in picked[7:])] + [m]
        self.methods = list(dict.fromkeys(picked))[:10]
        uses, plain_calls = C(), C()
        for a, b, k, f, l in both:
            if not is_open(b) and b in nodes and nodes[b][2] in self.old and f not in self.old and '::' in b and b.split('::')[0] in self.old:
                if k == 'calls' and nodes[b][0] in ('method', 'function') and b not in self.methods:
                    plain_calls[b] += 1
                elif k != 'calls' and nodes[b][0] not in ('method', 'function', 'field', 'variable', 'constant', 'param', 'enum_member'):
                    uses[b] += 1
        main = [next((m for m, _ in uses.most_common() if nodes[m][2] == f), None) for f in self.old]   # the most used type of each file, then the rest
        self.more = list(dict.fromkeys([m for m in main if m] + [m for m, _ in uses.most_common(3)]))[:4] + [m for m, _ in plain_calls.most_common(5)]
        say('ALSO ASKED ' + ', '.join(f'{m.split("::")[-1]} ({nodes[m][0]}, {(uses + plain_calls)[m]})' for m in self.more))
        self.names = set().union(*(declared[f] for f in self.old)) | {n for k, n, f in nodes.values() if f in self.old}
        common = C({n: waiting[n] for f in self.old for n in declared[f]}).most_common(5)
        say(f'FILES {self.language} | {self.name} | ' + ', '.join(f'{plain(f)} ({per_file[f]} calls on values, {rows(f)} open calls of its names)' for f in self.old) + f' | open calls of all names together {sum(waiting[n] for n in set().union(*(declared[f] for f in self.old)))}, most: {common} | old file ' + ('goes away' if None in left.values() else 'hands the names on'))
        say('METHODS ' + ', '.join(f'{m.split("::")[-1]} ({calls(m)})' for m in self.methods))
        tree = self.root / 'moved'
        shutil.copytree(self.files, tree)
        for f, data in {**left, **news}.items():
            (tree / f).unlink(missing_ok=True) if data is None else (tree / f).write_bytes(data)
        self.places = {(r[3], r[4]) for rows_ in self.first.values() for r in rows_ if r[1].split('::')[0] in self.old}
        self.first = {}

    def ids(self, moved, more=False):
        return [self.new[m.split('::')[0]] + m[len(m.split('::')[0]):] if moved else m for m in (self.more if more else self.methods)]

    def note(self, d, v, state, moved, since=None, took=()):
        self.stored[state, v] = d.read(self.names, {*self.old, *self.new.values()}, self.places)
        self.asked[state, v] = d.ask(self.ids(moved))
        self.asked_more[state, v] = d.ask(self.ids(moved, True), True)
        if since:
            refused, waiting, dropped, longest = d.limit(since)
            self.limits[state, v] = refused
            self.took[state, v] = took, longest
            say(f'LIMIT {self.language} | {self.name} | {v} | {state}: refused {"YES " + "; ".join(refused) if refused else "no"} | waiting calls looked at in one go: {waiting}, dropped: {dropped} | from the change to the last work: {", ".join(f"{t:.0f}" for t in took)} s | longest pass {longest:.1f} s')

    def switch(self, v, port):
        d = Daemon(self.root / f'{v}-w', self.versions[v], port, self.files)
        self.first[v], self.known[v] = d.read(), d.nodes()
        say(f'  {self.name} {v}: new index with {len(self.first[v])} links after {(time.time() - BEGIN) / 60:.1f} min')
        with self.turn:
            self.ready += 1
            if self.ready == len(self.versions):
                try:
                    self.choose()
                except Exception:
                    self.bad.append('choose')
                    say('RESULT BAD choose: ' + traceback.format_exc()[-900:])
                self.have.set()
        self.have.wait(1500)
        if self.bad:
            return d.stop()
        self.note(d, v, 'at the start', False)
        side = self.root / f'side-{v}'
        subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
        d.git('checkout', '-q', '-b', 'next', cwd=side)
        for f, data in {**self.edits[1], **self.edits[0]}.items():
            (side / f).unlink() if data is None else (side / f).write_bytes(data)
        d.git('add', '-A', '-f', '.', cwd=side)
        d.git('commit', '-q', '-m', 'move', cwd=side)
        d.git('fetch', '-q', str(side), 'next:next')
        d.settle()
        for branch, state in (('next', 'switched'), ('stay', 'switched back')):
            since = time.time()
            d.git('checkout', '-q', branch)
            took = d.settle()
            self.note(d, v, state, branch == 'next', since, [took])
        d.stop()

    def saves(self, v, state, port):
        d = Daemon(self.root / f'{v}-{state[7:10]}', self.versions[v], port, self.files)
        self.have.wait(1500)
        if not self.bad:
            since = time.time()
            took = [d.save(part) for part in (self.edits if 'new file first' in state else self.edits[::-1])]
            self.note(d, v, state, True, since, took)
        d.stop()

    def fresh(self, v, port):
        self.have.wait(1500)
        if not self.bad:
            d = Daemon(self.root / f'{v}-n', self.versions[v], port, self.root / 'moved')
            self.note(d, v, 'new index of the moved files', True)
            d.stop()

    def measure(self, ports):
        self.turn, self.ready = threading.Lock(), 0
        jobs = [(self.switch, v) for v in self.versions] + [(self.fresh, v) for v in self.versions] + [(self.saves, v, s) for s in STATES[2:] for v in self.versions]

        def job(j):
            try:
                j[0](*j[1:], next(ports))
            except (Exception, SystemExit):
                self.bad.append(str(j[1:]))
                self.have.set()
                say(f'RESULT BAD {self.language} {self.name} {j[0].__name__} {j[1:]}: ' + traceback.format_exc()[-900:])
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(job, jobs))
        if not self.bad:
            self.report()

    def rounds(self, ports, count):
        """the branch switch there and back several times, each time in a new store; the three versions at the same time, another one starts first in each round"""
        self.turn, self.ready, order = threading.Lock(), 0, list(self.versions)

        def one(v, n, port):
            d = Daemon(self.root / f'{v}-{n}', self.versions[v], port, self.files)
            if n == 1:
                self.first[v], self.known[v] = d.read(), d.nodes()
                say(f'  {self.name} {v}: new index with {len(self.first[v])} links after {(time.time() - BEGIN) / 60:.1f} min')
                with self.turn:
                    self.ready += 1
                    if self.ready == len(self.versions):
                        try:
                            self.choose()
                        except Exception:
                            self.bad.append('choose')
                            say('RESULT BAD choose: ' + traceback.format_exc()[-900:])
                        self.have.set()
                self.have.wait(1500)
                if self.bad:
                    return d.stop()
                self.note(d, v, 'at the start', False)
            side = self.root / f'side-{v}-{n}'
            subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
            d.git('checkout', '-q', '-b', 'next', cwd=side)
            for f, data in {**self.edits[1], **self.edits[0]}.items():
                (side / f).unlink() if data is None else (side / f).write_bytes(data)
            d.git('add', '-A', '-f', '.', cwd=side)
            d.git('commit', '-q', '-m', 'move', cwd=side)
            d.git('fetch', '-q', str(side), 'next:next')
            d.settle()
            for branch, state in (('next', 'switched'), ('stay', 'switched back')):
                since = time.time()
                d.git('checkout', '-q', branch)
                self.note(d, v, f'{state} #{n}', branch == 'next', since, [d.settle()])
            d.stop()
            shutil.rmtree(side, ignore_errors=True)

        def job(j):
            try:
                j[0](*j[1:], next(ports))
            except (Exception, SystemExit):
                self.bad.append(str(j[1:]))
                self.have.set()
                say(f'RESULT BAD {self.language} {self.name} {j[0].__name__} {j[1:]}: ' + traceback.format_exc()[-900:])
        jobs = [(one, v, 1) for v in order] + [(self.fresh, v) for v in order]
        for n in range(2, count + 1):
            jobs += [(one, v, n) for v in order[(n - 1) % 3:] + order[:(n - 1) % 3]]
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(job, jobs))
        if self.bad:
            return
        moved = {*self.old, *self.new.values()}
        outside = lambda rows: {r for r in rows if r[1] not in moved}
        into = lambda rows: {r for r in rows if r[1].split('::')[0] in moved and r[3] not in moved and '::' in r[1]}
        middle, ours = lambda x: sorted(x)[len(x) // 2], list(self.versions)[1:]
        for state in ('switched', 'switched back'):
            truth, head = 'at the start' if state == 'switched back' else 'new index of the moved files', f'{self.language} | {self.name} | {state}'
            right = {}
            say(f'\n== {head}')
            for v in self.versions:
                rows = []
                for n in range(1, count + 1):
                    s, got = f'{state} #{n}', []
                    for asked in (self.asked, self.asked_more):
                        own = [set.intersection(*(outside(asked[truth, w][i][0]) for w in self.versions)) for i in range(len(asked[truth, v]))]
                        got.append(sum(len(outside(a[0]) & own[i]) for i, a in enumerate(asked[s, v])))
                    now, want = into(self.stored[s, v]), into(self.stored[truth, v])
                    other = {r for r in self.stored[s, v] if not is_open(r[1]) and '::' in r[1] and r[1].split('::')[0] not in moved and r[3] not in moved} - self.stored[truth, v].keys()
                    rows.append((*got, len(now & want), len(now - want), len(other), bool(self.limits[s, v]), self.took[s, v][0][0], self.took[s, v][1]))
                for i, what in enumerate(('ten methods', 'types and calls on the type', 'all kinds of links')):
                    right[what, v] = [r[i] for r in rows]
                say(f'ROUNDS {head} | {v} | ' + ' | '.join(f'{what} {[r[i] for r in rows]} median {middle([r[i] for r in rows])}' for i, what in enumerate(('right: ten methods', 'types and calls on the type', 'all kinds in the store', 'wrong into the files', 'lead to another declaration'))) + f' | refused in {sum(r[5] for r in rows)} of {count} | last work after {[round(r[6]) for r in rows]} s, longest pass {[round(r[7], 1) for r in rows]} s')
            for what in ('ten methods', 'types and calls on the type', 'all kinds of links'):
                old, base, new = (right[what, v] for v in self.versions)
                back = lambda x: (middle(x) < .9 * middle(old), sum(a < .9 * b for a, b in zip(x, old)))
                b, n = back(base), back(new)
                say(f'DECIDE {head} | {what} | median {middle(old)}, {middle(base)}, {middle(new)}; worst {min(old)}, {min(base)}, {min(new)} | {ours[0]}: step back against {OLD} in the median {"YES" if b[0] else "no"}, in {b[1]} of {count} rounds | {ours[1]}: {"YES" if n[0] else "no"}, in {n[1]}'
                    + f' | {ours[1]} below {OLD} in the median: {"YES" if middle(new) < middle(old) else "no"} | removes a step back: {"YES" if (b[0] or b[1] > 1) and not (n[0] or n[1] > 1) else "no"} | worse than {ours[0]} by more than its spread of {max(base) - min(base)}: {"YES" if middle(base) - middle(new) > max(base) - min(base) else "no"}')
        say(f'RESULT {self.language} | {self.name} | rounds: measured, see DECIDE')

    def report(self):
        """right: listed in every version's new index of the same files; wrong: not in the version's own new index"""
        moved = {*self.old, *self.new.values()}
        outside = lambda rows: {r for r in rows if r[1] not in moved}
        ours, steps = list(self.versions)[1:], collections.defaultdict(list)
        for state in STATES:
            truth = 'at the start' if state == 'switched back' else 'new index of the moved files'
            head, sums = f'{self.language} | {self.name} | {state}', {}
            say(f'\n== {head}')
            for group, asked, ids in (('METHOD', self.asked, self.ids(state != 'switched back')), ('OTHER', self.asked_more, self.ids(state != 'switched back', True))):
                total, gone, more = C(), [], []
                for n, m in enumerate(ids):
                    own = {v: outside(asked[truth, v][n][0]) for v in self.versions}
                    now = {v: outside(asked[state, v][n][0]) for v in self.versions}
                    right, line = set.intersection(*own.values()), []
                    for v in self.versions:
                        a = asked[state, v][n]
                        good, wrong = len(now[v] & right), len(now[v] - own[v])
                        line.append(f'{v}: right {good}, wrong {wrong} (hint by name {a[2]}, left out {a[3]}{", CUT SHORT" if a[4] == "CUT SHORT" else ""}{", EMPTY " + a[4][:60] if not now[v] and right else ""})')
                        total[v] += good
                        total['wrong ' + v] += wrong
                    total['right'] += len(right)
                    gone += [(m, *x) for x in sorted((now[OLD] & right) - now[NEW])]
                    more += [(m, *x) for x in sorted((now[NEW] - own[NEW]) - now[ours[0]])]
                    mark = ''
                    if group == 'OTHER' and len(now[OLD] & right) >= 10:
                        for v in ours:
                            if len(now[v] & right) < .9 * len(now[OLD] & right):
                                mark += f' BELOW 90 %: {v}'
                                steps[v].append(f'{state}: {m.split("::")[-1]}')
                    say(f'{group} {head} | {m.split("::")[-1]} | in all new indexes {len(right)} | ' + ' | '.join(line) + mark)
                parts = []
                for v in ours:
                    share = total[v] / total[OLD] if total[OLD] else 1
                    if group == 'METHOD' and share < .9:
                        steps[v].append(f'{state}: ten methods')
                    parts.append(f'{v} {total[v]} = {share:.0%} {"STEP BACK" if share < .9 else "ok"}')
                say(f'RULE {head} | {"ten methods called on values" if group == "METHOD" else "types and calls on the type"}: right {total["right"]}, {OLD} lists {total[OLD]} | ' + ' | '.join(parts) + ' | wrong ' + ', '.join(f'{v} {total["wrong " + v]}' for v in self.versions) + (' | known limit #3036' if state == 'switched back' and self.language in KNOWN else ''))
                if len(ours) > 1:
                    a, b = ours[0], ours[-1]
                    worse = [f'right callers {total[a]} -> {total[b]}'] * (total[b] < total[a]) + [f'wrong callers {total["wrong " + a]} -> {total["wrong " + b]}'] * (total['wrong ' + b] > total['wrong ' + a])
                    say(f'CHANGE {head} | {group} | {a} -> {b}: right {total[a]} -> {total[b]}, wrong {total["wrong " + a]} -> {total["wrong " + b]} | ' + ('WORSE: ' + ', '.join(worse) if worse else 'not worse'))
                    if worse:
                        steps['worse than ' + a].append(f'{state}: {group} ' + ', '.join(worse))
                for m, a, f, l, *k in random.Random(7).sample(gone, min(10, len(gone))):
                    say(f'   only {OLD} lists it: {plain(f)}:{l} | {self.text(f, l)[:120]} | {m.split("::")[-1]} {" ".join(k)}')
                for m, a, f, l, *k in random.Random(7).sample(more, min(5, len(more))) if len(ours) > 1 else []:
                    say(f'   wrong, only in {NEW}: {plain(f)}:{l} | {self.text(f, l)[:120]} | {m.split("::")[-1]} {" ".join(k)}')
            self.links(head, state, truth, moved)
        for v in self.versions:
            say(f'TIME {self.language} | {self.name} | {v} | ' + ' | '.join(f'{s}: {"+".join(f"{t:.0f}" for t in self.took[s, v][0])} s, longest pass {self.took[s, v][1]:.1f} s' for s in STATES))
        for v in [*ours, *(k for k in steps if k.startswith('worse'))]:
            say(f'RESULT {self.language} | {self.name} | {v}: ' + (f'BAD {steps[v]}' if steps[v] else 'ok, at least 90 % everywhere'))

    def links(self, head, state, truth, moved):
        """the second table: all links from other files into the moved files, as they are in the store"""
        targets = set(self.old) if state == 'switched back' else moved
        into = lambda rows: {r for r in rows if r[1].split('::')[0] in targets and r[3] not in moved and '::' in r[1]}
        want = {v: into(self.stored[truth, v]) for v in self.versions}
        now = {v: into(self.stored[state, v]) for v in self.versions}
        for only_calls in (True, False):
            pick = lambda rows: {r for r in rows if not only_calls or r[2] == 'calls'}
            say(f'STORE {head} | {"calls" if only_calls else "all kinds of links"} into the moved files | ' + ' | '.join(f'{v}: right {len(pick(now[v]) & want[v])}, missing {len(pick(want[v]) - now[v])}, wrong {len(pick(now[v]) - want[v])}' for v in self.versions))
        # links with the names of the moved files that lead to another declaration than in the version's own new index, outside of the moved files
        other = {v: {r for r in self.stored[state, v] if not is_open(r[1]) and '::' in r[1] and r[1].split('::')[0] not in moved and r[3] not in moved} - self.stored[truth, v].keys() for v in self.versions}
        say(f'OTHER TARGET {head} | links that lead to another declaration of the name and not so in the new index | ' + ' | '.join(f'{v}: {len(other[v])}' for v in self.versions))
        for v in self.versions:
            self.lost(head, state, truth, v, want, now)

    def lost(self, head, state, truth, v, want, now):
        gone = [r for r in want[v] - now[v] if r in now[OLD]]
        at = collections.defaultdict(list)
        for r, x in self.stored[state, v].items():
            at[r[3], r[4]].append((r, x))

        def form(r):
            text, name, owner = self.near(r[3], r[4], last(r[1])), last(r[1]), (r[1].split('::')[-1].split('.') + [''])[0]
            if r[2] == 'instantiates' or r[2] == 'calls' and re.search(r'\bnew\s+(\w+[.\\])*' + re.escape(owner) + r'\b', text):
                return 'constructor'
            if r[2] not in ('calls', 'reads', 'writes', 'accesses_field'):
                return 'type use'
            if re.search(r'(?<![\w$])' + re.escape(owner) + r'(<[^()]*>|\[[^()]*\])?\s*(\.|::)\s*' + re.escape(name) + r'(?![\w$])', text):
                return 'on the type'
            return 'on a value' if self.on_value(name, owner, text, r[3]) or re.match(r'[?&]?\.\s*' + re.escape(name), text) else 'plain'

        def state_of(r):
            here = at[r[3], r[4]]
            for q, (o, m) in here:
                if q[0] == r[0] and q[2] == r[2] and is_open(q[1]) and last(q[1]) == last(r[1]):
                    x = marks(m)
                    return 'open, ' + (', '.join(k for k in ('restub_prev_to', 'guard_reverted') if x.get(k)) or 'without a mark')
            same = [q for q, x in here if q[0] == r[0] and q[2] == r[2] and last(q[1]) == last(r[1])]
            return 'leads elsewhere' if same else 'row is missing'

        def what_is_there(r):
            return '; '.join(sorted(f'{q[2]} -> {plain(q[1])} [{x[0]}] {marks(x[1])}' for q, x in at[r[3], r[4]] if q[2] == r[2] and last(q[1]) == last(r[1]))[:2]) or 'nothing'

        away = [r for r in want[v] - now[v]]
        say(f'MISSING {head} | {v} | in its own new index, not now: {len(away)} | now: {dict(C(state_of(r) for r in away).most_common(5))}')
        there = C()
        for r in away:
            if state_of(r) == 'leads elsewhere':
                there.update(f'{r[1].split("::")[-1]} -> {plain(q[1])} [{x[0]}]' for q, x in at[r[3], r[4]] if q[0] == r[0] and q[2] == r[2] and last(q[1]) == last(r[1]))
        there and say(f'ELSEWHERE {head} | {v} | ' + ' | '.join(f'{n} {k}' for k, n in there.most_common(6)))
        if v == OLD:
            return
        say(f'LOST {head} | {v} | right in {OLD}, not in {v}: {len(gone)} | by kind and form: {dict(C((r[2], form(r)) for r in gone).most_common(8))} | now: {dict(C(state_of(r) for r in gone).most_common(5))}')
        if v:
            for r in random.Random(11).sample(sorted(gone), min(10, len(gone))):
                say(f'   {r[2]}, {form(r)}, {state_of(r)}: {plain(r[3])}:{r[4]} | {self.near(r[3], r[4], last(r[1]))[:120]} | {plain(r[1])} [new index {self.stored[truth, v][r][0]}, {OLD} {self.stored[state, OLD][r][0]}] | now there: {what_is_there(r)[:330]}')
import itertools


def close_of(text, at):
    """the closing bracket that belongs to the first ( from there on, on the way to the end of the head"""
    start = text.find('(', at)
    if start < 0 or start - at > 200:
        return None
    depth = 0
    for n in range(start, min(len(text), start + 4000)):
        depth += {'(': 1, ')': -1}.get(text[n], 0)
        if depth == 0:
            return n


# Known limits that were accepted before: right links that are missing after the way back, at most so many of a name. More of them, or another name, is new.
ACCEPTED = {('composer', 'renamed'): 'count 5, writeError 3, getReplaces 2, getNames 2, getTargetDir 2, getProvides 2, getUniqueName 2, getAliasOf 2, getIncludePaths 1, getAutoload 1, getDevAutoload 1, getStability 1, getPrettyName 1, getKeywords 1, isAbandoned 1, getReplacementPackage 1',
            ('clap', 'half-finished'): 'subcommands 15', ('clap', 'renamed'): 'as_str 1',
            ('sqlalchemy', 'half-finished'): 'append_column 6, append_constraint 4, self_group 2, _from_argument 1',
            ('Newtonsoft.Json', 'renamed'): 'IJsonLineInfo 2, CustomCreationConverter 1, IJEnumerable 1, ITestInterface 1',
            ('Newtonsoft.Json', 'half-finished'): 'IJsonLineInfo 2, CustomCreationConverter 1, IJEnumerable 1, ITestInterface 1, Person 1, IExample 1',
            ('kotlinpoet', 'half-finished'): 'of 6', ('core', 'renamed'): 'h 4', ('zap', 'renamed'): 'Free 1', ('zap', 'half-finished'): 'Free 1', ('jsoup', 'half-finished'): 'valueOf 1'}
ACCEPTED['composer', 'half-finished'] = ACCEPTED['composer', 'renamed']
ACCEPTED = {k: {x.split()[0]: int(x.split()[1]) for x in v.split(', ')} for k, v in ACCEPTED.items()}
SHORTER = {}    # (project, case) -> names whose callers may be left out as uncertain; click's command was one, until links got their old origin back
RANK = {'speculative': 1, 'text_matched': 2, 'guess': 2.5, 'none, likely': 3, 'ast_inferred': 3, 'none, sure': 4, 'ast_resolved': 4, 'lsp_dispatch': 5, 'lsp_resolved': 6}
called = lambda target: re.sub(r'_L[0-9]+$', '', last(target))
site = lambda q: (q[0], q[3], q[4], called(q[1]))


def certain(d, fresh):
    """compared with a new index of the same files: the calls that are linked with a higher certainty or to another declaration, and what find_usages shows more because of that"""
    now, new, base = d.read(), fresh.read(), collections.defaultdict(dict)
    for q, (o, _) in new.items():
        if q[2] == 'calls':
            base[site(q)]['open' if is_open(q[1]) else q[1]] = o
    rows, change = {}, C()
    for q, (o, _) in now.items():
        if q[2] != 'calls' or is_open(q[1]) or '::' not in q[1]:
            continue
        s = base.get(site(q), {})
        if q[1] in s and RANK.get(o, 0) > RANK.get(s[q[1]], 0):
            rows[q], what = 'higher', (f'the same target, {s[q[1]]}', o)
        elif q[1] not in s:
            rows[q], what = 'other target', ('another target' if any(x != 'open' for x in s) else 'open' if s else 'no row', o)
        else:
            continue
        change[what] += 1
    ids = [x for x, _ in C(q[1] for q in rows).most_common(60)]
    shown = {}
    for i, a, b in zip(ids, d.ask(ids), fresh.ask(ids)):
        for x in a[0] - b[0]:
            shown[x[0], x[1], x[2], called(i)] = i
    return rows, change, shown, len({q[1] for q in rows}) - len(ids)


def left_out(sure):
    """the links that find_usages leaves out as uncertain, because it has a certain one of the same target; without an origin and a confidence they stay in the list"""
    certain = {q[1] for q, o in sure.items() if RANK.get(o, 0) >= 3 or o == 'guess' and q[2] in ('extends', 'implements', 'composes', 'overrides')}
    return {q for q, o in sure.items() if o == 'text_matched' and q[1] in certain}


def linked(q):
    return not is_open(q[1]) and '::' in q[1]


class Names(Project):
    def compare(self, case, truth, diff, there_now):
        """link by link after every way back, all kinds of use in all files: right links that NEW lacks and another version has, and wrong ones that OLD doesn't have"""
        others = [v for v in self.versions if v != NEW]
        missing, wrong, moved, seen, at = collections.defaultdict(dict), {}, {}, set(), lambda q: (q[0], q[2], q[3], q[4], called(q[1]))
        start = diff[(NEW, case), None]
        for b in [x for x, _, _ in self.chosen]:
            lost, extra = (x - y for x, y in zip(diff[(NEW, case), b], start))    # what two new indexes don't have in common isn't the work of a save
            for v in others:
                for q in lost & truth[v] - diff[(v, case), b][0]:
                    missing[v].setdefault(q, b)
            olds = collections.defaultdict(set)
            for q in diff[(OLD, case), b][1]:
                olds[at(q)].add(q[1])
            for q in extra - diff[(OLD, case), b][1] - truth[OLD]:
                (moved if olds.get(at(q)) else wrong).setdefault(q, b)
        base = [v for v in others if v != OLD]
        same = {q for q in wrong for v in base for b, _, _ in self.chosen if q in diff[(v, case), b][1]}
        rows = {q: b for v in others for q, b in missing[v].items()}
        many, limit = C(called(q[1]).split('.')[-1] for q in rows), ACCEPTED.get((self.name, case), {})
        known = {q for q in rows if many[called(q[1]).split('.')[-1]] <= limit.get(called(q[1]).split('.')[-1], 0)}
        old = {q for q in rows.keys() - known if base and not any(q in missing[v] for v in base)}
        for q, b in sorted(rows.items(), key=lambda x: (x[0] in known, not any(x[0] in missing[v] for v in base), str(x)))[:int(os.environ.get('MISSING', '80'))]:   # those that c24e58779 has come first
            found = there_now.get(((NEW, case), b), {})
            now = '; '.join(f'{plain(r[1])} [{o}{", " + ", ".join(k + "=" + str(z)[:60] for k, z in marks(m).items() if k in ("restub_prev_to", "guard_reverted", "restub_reason", "call_shape")) if m else ""}]' for r, (o, m) in found.items() if (r[0], r[2], r[3], r[4]) == (q[0], q[2], q[3], q[4]) and called(r[1]) == called(q[1])) or 'no row of that name'
            say(f'   MISSING{", ACCEPTED," if q in known else ""} {case} after {called(b)} | {q[2]} {plain(q[3])}:{q[4]} -> {plain(q[1])} | right in {", ".join(v for v in others if q in missing[v])} | {self.near(q[3], q[4], called(q[1]))[:100]} | now {now[:300]}')
        for what, x in (('WRONG', wrong), ('MOVED', moved)):
            for q, b in sorted(x.items(), key=lambda x: (x[0] in same, str(x)))[:int(os.environ.get('MISSING', '80'))]:
                say(f'   {what} {case} after {called(b)} | {q[2]} {plain(q[3])}:{q[4]} -> {plain(q[1])}{" | the same in " + ", ".join(base) if q in same else ""} | {self.near(q[3], q[4], called(q[1]))[:100]}')
        names = lambda x: dict(C(called(q[1]) for q in x).most_common(40))
        for b in [x for x, _, _ in self.chosen]:    # what the other versions link after the save and no new index of NEW does: where NEW leaves it open, as in its new index
            file, new_at, have = self.known[NEW][b][2], collections.defaultdict(set), diff[(NEW, case), b][1]
            for q in truth[NEW]:
                new_at[q[0], q[2], q[3], q[4]].add(q[1])
            for v in others:
                more = {q for q in diff[(v, case), b][1] - diff[(v, case), None][1] - have if q[1] not in new_at[q[0], q[2], q[3], q[4]]}
                same_name = {q: any(called(t) == called(q[1]) for t in new_at[q[0], q[2], q[3], q[4]]) for q in more}
                for where, ok in (('files that nobody saved', lambda q: q[3] != file), ('the saved file', lambda q: q[3] == file)):
                    left, right = [q for q in more if ok(q) and not same_name[q]], sum(ok(q) and same_name[q] for q in more)
                    if left or right:
                        say(f'ONLY AFTER A SAVE {self.language} | {self.name} | {case} | after {called(b)} | {where} | linked in {v}, not in {NEW}: {len(left)} that a new index leaves open, {right} that a new index links to another declaration | kinds {dict(C(q[2] for q in left).most_common(6))} | names {dict(C(called(q[1]) for q in left).most_common(8))}')
                    for q in random.Random(7).sample(sorted(left, key=str), min(4 if v != OLD else 1, len(left))):
                        say(f'   LEFT OPEN {case} after {called(b)} | {q[2]} {plain(q[3])}:{q[4]} -> {plain(q[1])} | {v} | {self.near(q[3], q[4], called(q[1]))[:100]}')
        for b in [x for x, _, _ in self.chosen]:    # no function may lose nearly all of its callers, anywhere in the project
            kept = {v: C(q[1] for q in truth[v] - diff[(v, case), b][0] if q[2] == 'calls') for v in self.versions}
            for v in others:
                few = sorted((t for t, n in kept[v].items() if n >= 5 and kept[NEW][t] < .9 * n and t in {q[1] for q in truth[NEW]}), key=lambda t: kept[NEW][t] / kept[v][t])
                for t in few[:12]:
                    say(f'   FEWER CALLERS {case} after {called(b)} | {plain(t)} | {v} {kept[v][t]}, {NEW} {kept[NEW][t]}' + (' NEARLY ALL LOST' if kept[NEW][t] <= .2 * kept[v][t] else ''))
                say(f'RESULT TARGETS {self.language} | {self.name} | {case} | after {called(b)} | functions with five or more right calls in {v}: {sum(n >= 5 for n in kept[v].values())}, below 90 % of them in {NEW}: {len(few)}, nearly all lost: {sum(kept[NEW][t] <= .2 * kept[v][t] for t in few)}')
        kinds = lambda x: dict(C(q[2] for q in x).most_common())
        say(f'RESULT WRONG {self.language} | {self.name} | {case} | wrong where {OLD} is right or open, by kind {kinds(wrong)}, not in c24e58779 {kinds(set(wrong) - same)}, most for one kind {max(kinds(set(wrong) - same).values(), default=0)} (limit 7)')
        for b, _, _ in self.chosen:     # what stands now where a right link is missing
            found, states = collections.defaultdict(list), C()
            for r, (o, m) in there_now.get(((NEW, case), b), {}).items():
                found[r[0], r[2], r[3], r[4], called(r[1])].append((r[1], m))
            for q in diff[(NEW, case), b][0]:
                x = found.get((q[0], q[2], q[3], q[4], called(q[1])), [])
                states[q[2], 'no row' if not x else ('open, taken back by the guard' if any(m and marks(m).get('guard_reverted') for t, m in x if is_open(t)) else 'open') if any(is_open(t) for t, _ in x) else 'external' if all('external::' in t for t, _ in x) else 'another declaration'] += 1
            if states:
                say(f'NOW {self.language} | {self.name} | {case} | after {called(b)} | {NEW}: {sum(states.values())} right links missing in the whole project | ' + '; '.join(f'{k}, {s}: {n}' for (k, s), n in states.most_common(12)))
        say(f'LINKS {self.language} | {self.name} | {case} | right in a new index: ' + ', '.join(f'{v} {len(truth[v])}' for v in self.versions) + ' | after the last way back missing, wrong: ' + ', '.join(f'{v} {len(diff[(v, case), self.chosen[-1][0]][0])}, {len(diff[(v, case), self.chosen[-1][0]][1])}' for v in self.versions) + f' | two new indexes of {NEW}: {len(start[0])}, {len(start[1])}')
        say(f'RESULT LINKS {self.language} | {self.name} | {case} | ' + ', '.join(f'right in {v} and missing: {len(missing[v])} {names(missing[v])}' for v in others) + f' | wrong where {OLD} is right or open: {len(wrong)} {names(wrong)}, {len(same)} of them the same in {", ".join(base) or "-"} | wrong in both, but elsewhere: {len(moved)} | ' + f'{len(known)} of the missing ones accepted before, {len(old)} missing and {len(same)} wrong ones the same in {", ".join(base) or "-"} | ' + ('BAD' if rows.keys() - known - old or wrong.keys() - same else 'BAD, but no worse than ' + ', '.join(base) if rows.keys() - known or wrong else 'ok'))

    def places(self, d, file):
        """{(line, kind, name): ID} of the functions in the file"""
        c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        out = {(a, k, n): i for i, k, n, a in c.execute("SELECT id, kind, name, start_line FROM nodes WHERE view_gen = 0 AND file_path = ? AND kind IN ('method', 'function')", (file,))}
        c.close()
        return out

    def pick(self, spans):
        """three functions with many callers from other files, each in another file: the most called free function, the most called method, the most called one whose name another file declares as well"""
        nodes = self.known[NEW]
        both = self.first[OLD].keys() & self.first[NEW].keys()
        rows, declared = collections.defaultdict(set), collections.defaultdict(C)
        for i, (kind, name, file) in nodes.items():
            if kind in ('method', 'function') and file:
                declared[name][file] += 1
        for a, b, k, f, l in both:
            if k == 'calls' and b in nodes and nodes[b][0] in ('method', 'function') and nodes[b][2] and f != nodes[b][2]:
                rows[b].add((a, f, l))
        able = []
        for b in sorted(rows, key=lambda b: (-len(rows[b]), b)):
            kind, name, file = nodes[b]
            owner = b.split('::')[-1].split('.')[-2] if '.' in b.split('::')[-1] else ''
            if not file.endswith(ENDINGS[self.language]) or SKIP.search(plain(file)) or not re.fullmatch(r'[A-Za-z_]\w*', name) or name in (owner, 'init', 'constructor', 'initialize', 'new', 'main') or name.startswith('__') or b not in spans:
                continue
            place = self.head(b, spans)
            if place:
                able.append((b, kind, len(declared[name]), place, declared[name][file]))
        self.chosen, taken = [], set()

        def take(what, ok):
            for b, kind, n, place, same in able:
                if (same > 1) == (what == OVERLOADED) and ok(b, kind, n) and nodes[b][2] not in taken and nodes[b][1] not in {nodes[x][1] for x, _, _ in self.chosen}:
                    taken.add(nodes[b][2])
                    self.chosen.append((b, what, place))
                    return
            say(f'  {self.name}: no {what}')
        take('free function', lambda b, kind, n: kind == 'function')
        take('method', lambda b, kind, n: kind == 'method')
        take('name that another file declares too', lambda b, kind, n: n > 1)
        for x in CONTROL.get(self.name, ()):
            for b, kind, n, place, same in able:
                if nodes[b][1] == x and b not in {c for c, _, _ in self.chosen}:
                    self.chosen.append((b, 'known case', place))
                    break
        while len(self.chosen) < 3 and len(able) > len(self.chosen):
            before = len(self.chosen)
            take('next most called', lambda b, kind, n: True)
            if len(self.chosen) == before:
                break
        take(OVERLOADED, lambda b, kind, n: b.endswith(nodes[b][1]))
        if self.language == 'typescript':
            self.once(able, rows, declared, taken)
        self.others = {}
        for b, what, _ in self.chosen:
            file = nodes[b][2]
            self.same = getattr(self, 'same', {})
            self.same[b] = [x for x in nodes if nodes[x][2] == file and nodes[x][1] == nodes[b][1] and x != b and nodes[x][0] in ('method', 'function')]
            self.others[b] = [x for x in sorted(rows, key=lambda x: (-len(rows[x]), x)) if nodes[x][2] == file and x != b][:5]
            say(f'CHOSEN {self.language} | {self.name} | {what} | {plain(b)} | {len(rows[b])} calls from other files | the name is declared in {len(declared[nodes[b][1]])} files | also asked: {", ".join(x.split("::")[-1] + " " + str(len(rows[x])) for x in self.others[b])}')

    def once(self, able, rows, declared, taken):
        """Rule, written down before the data: of all files that aren't tests, the one with the most right callers of methods whose name only one function or method of the whole project has.
        Right are the calls from other files that both new indexes link the same way. In that file its most called such method is the one that gets the other name."""
        nodes, sums = self.known[NEW], C()
        single = lambda b: nodes[b][0] == 'method' and sum(declared[nodes[b][1]].values()) == 1
        for b in rows:
            if single(b) and nodes[b][2].endswith(ENDINGS[self.language]) and not SKIP.search(plain(nodes[b][2])):
                sums[nodes[b][2]] += len(rows[b])
        for file, n in sorted(sums.items(), key=lambda x: (-x[1], x[0]))[:5]:
            users = {f for b in rows if single(b) and nodes[b][2] == file for _, f, _ in rows[b]}
            near = {f for f in users if self.imports_near(f, file)}
            say(f'ONCE {self.name} | {plain(file)} | {n} right callers of methods whose name is declared once: ' + ', '.join(f'{nodes[b][1]} {len(rows[b])}' for b in sorted(rows, key=lambda b: (-len(rows[b]), b)) if single(b) and nodes[b][2] == file)[:300] + f' | they are in {len(users)} files, {len(near)} of them import this file by a relative path' + (' | is one of the files above' if file in taken else ''))
        for file, _ in sorted(sums.items(), key=lambda x: (-x[1], x[0]))[:1]:
            for b, kind, n, place, same in able:
                if single(b) and nodes[b][2] == file and b not in {x for x, _, _ in self.chosen}:
                    self.chosen.append((b, 'name declared once', place))
                    return
        say(f'  {self.name}: no method whose name is declared once')

    def imports_near(self, user, file):
        text = (self.files / plain(user)).read_bytes().decode('utf-8', 'surrogateescape')
        for x in re.findall(r'''(?:from|import|require\()\s*["'](\.[^"'\n]*)["']''', text):
            y = os.path.normpath(os.path.join(os.path.dirname(plain(user)), x))
            if plain(file) in {y + z for z in ('', '.ts', '.tsx', '/index.ts', '/index.tsx')} | {re.sub(r'\.jsx?$', z, y) for z in ('.ts', '.tsx')}:
                return True
        return False

    def imports_in(self, d):
        """the imports in the store: {(from, file, line, to)}"""
        c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        text = lambda table, key: f'(SELECT text FROM {table} WHERE key = {key})'
        keys = 'from_key' in {x[1] for x in c.execute('PRAGMA table_info(edges)')}
        out = {(a, f, l, b) for a, f, l, b in c.execute((f"SELECT {text('symbol_ids', 'from_key')}, {text('edge_paths', 'file_key')}, line, {text('symbol_ids', 'to_key')}" if keys else 'SELECT from_id, file_path, line, to_id') + " FROM edges WHERE view_gen = 0 AND kind = 'imports'")}
        c.close()
        return out

    def head(self, b, spans):
        """(offset of the name in its declaration, offset of the bracket that the half-finished file lacks, that bracket)"""
        name, file = self.known[NEW][b][1:]
        text = (self.files / plain(file)).read_bytes().decode('utf-8', 'surrogateescape')
        lines, (first, last_) = text.split('\n'), spans[b]
        at = sum(len(x) + 1 for x in lines[:first - 1])
        for n in range(first - 1, min(last_, first + 60, len(lines))):
            m = re.search(r'(?<![\w$])' + re.escape(name) + r'(?=\s*([(<\[:={]|$))', lines[n])
            if m and not lines[n].strip().startswith(('//', '*', '/*', '#', '"""')):
                at += m.start()
                break
            at += len(lines[n]) + 1
        else:
            return None
        end, word = sum(len(x) + 1 for x in lines[:last_]) - 1, 'end' if self.language == 'ruby' else '}'
        begin = end - len(lines[last_ - 1])
        cut = text.rfind(word, begin, end) if self.language != 'python' and last_ > n + 1 else -1
        if cut < 0:
            word, cut = ')', close_of(text, at)
            if cut is None:
                return None
        return at, cut, word

    def run(self, ports):
        ds = {}

        def begin(key):
            v, case = key
            d = ds[key] = Daemon(self.root / f'{v}-{case}', self.versions[v], next(ports), self.files)
            if case == 'renamed':
                self.first[v], self.known[v] = d.read(), d.nodes()
                say(f'  {self.name} {v}: new index with {len(self.first[v])} links after {(time.time() - BEGIN) / 60:.1f} min')
        pair = OLD, NEW
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(begin, [(v, case) for case in ('renamed', 'new') for v in self.versions]))
        truth = {v: {q for q in ds[v, 'new'].read() if linked(q)} for v in self.versions}
        c = sqlite3.connect(f'{ds[NEW, "renamed"].store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        spans = {i: (a, b) for i, a, b in c.execute("SELECT id, start_line, end_line FROM nodes WHERE view_gen = 0 AND kind IN ('method', 'function')") if a and b}
        c.close()
        self.pick(spans)
        if not self.chosen:
            raise RuntimeError('no function chosen')
        asked, stored, notes, spots, full, ids_after, sums, up, begun = {}, {}, collections.defaultdict(list), {}, {}, {}, C(), {}, {}

        diff, there_now, sure, weak, hidden, hides, out_now = {}, {}, {}, {}, {}, {}, {}
        brought = {v: self.imports_in(ds[v, 'new']) for v in self.versions}
        new_out = {v: left_out({q: o for q, (o, _) in ds[v, 'new'].read().items() if linked(q)}) for v in self.versions}

        def work(key):
            v, case = key
            if case != 'renamed':
                begin(key)
            d = ds[key]
            if v in pair:
                begun[key] = {site(q): q[1] for q in d.read() if q[2] == 'calls' and not is_open(q[1])}
                up[key, None, 'before'] = certain(d, ds[v, 'new'])
            sure[key] = {q: o for q, (o, _) in d.read().items() if linked(q)}
            now = sure[key].keys()
            diff[key, None] = truth[v] - now, now - truth[v]
            for b, what, (at, cut, word) in self.chosen:
                name, file = self.known[NEW][b][1:]
                ids, whole = [b, *self.others[b]], (self.files / plain(file)).read_bytes()
                text = whole.decode('utf-8', 'surrogateescape')
                other = name + ('_renamed' if '_' in name or self.language in ('python', 'rust', 'ruby') else 'Renamed')
                changed = text[:at] + other + text[at + len(name):] if case == 'renamed' else text[:cut] + text[cut + len(word):] if case == 'half-finished' else None
                spots[key, b, 'before'], full[key, b, 'before'] = self.places(d, file), {q for q in d.read() if q[1].split('::')[0] == file and q[3] != file}
                at_ = {(q[0], q[2], q[3], q[4]) for q in full[key, b, 'before']}
                asked[key, b, 'before'], stored[key, b, 'before'] = d.ask(ids), d.read({name, *(re.sub(r'_L[0-9]+$', '', last(x)) for x in self.others[b])}, {file})
                for step, data in (('changed', changed and changed.encode('utf-8', 'surrogateescape')), ('back', whole)):
                    since = time.time()
                    took = d.save({plain(file): data})
                    refused, looked, dropped, longest = d.limit(since)
                    notes[key, b].append(f'{step}: looked at {looked}, refused {"; ".join(refused) or "no"}, longest pass {longest:.1f} s, at rest after {took:.1f} s')
                    if step == 'changed' and case == 'renamed' and v in pair:
                        fresh = Daemon(self.root / f'{v}-{case}-new', self.versions[v], next(ports), d.repo)
                        up[key, b, 'with the other name'] = certain(d, fresh)
                        fresh.stop()
                    if step == 'back':
                        there_are = self.imports_in(d)
                        miss = brought[v] - there_are
                        to = {x[:3]: x[3] for x in there_are - brought[v]}
                        notes[key, b].append(f'IMPORTS {self.name} | {case} | after {name} came back | {v}: {len(brought[v])} in a new index, {len(miss)} of them missing, ' + str(dict(C('leads to external::' if to.get(x[:3], '').startswith('external::') or '::external::' in to.get(x[:3], '') else 'open' if is_open(to.get(x[:3], '')) else 'elsewhere' if x[:3] in to else 'no row' for x in miss))) + (f', for example {min(plain(x[1]) + ":" + str(x[2]) + " " + x[3] + " -> " + to.get(x[:3], "-") for x in miss)}' if miss else ''))
                        now = d.read()
                        have = {q for q in now if linked(q)}
                        low = {q: now[q][0] for q in have & truth[v] if q in sure[key] and now[q][0] != sure[key][q]}
                        weak[key, b] = low
                        hidden[key, b, step] = left_out({q: now[q][0] for q in have}) & truth[v] - left_out(sure[key])
                        names_, out_now[key, b] = {q[1] for q in hidden[key, b, step]}, left_out({q: now[q][0] for q in have})
                        hides[key, b] = [(q, now[q][0], sure[key].get(q), q in truth[v]) for q in have if q[1] in names_ and (RANK.get(now[q][0], 0) >= 3 or now[q][0] == 'guess' and q[2] in ('extends', 'implements', 'composes', 'overrides'))]
                        diff[key, b] = truth[v] - have, have - truth[v]
                        there_now[key, b] = d.read(set(), {'-'}, {(q[3], q[4]) for q in truth[v] - have}) if v == NEW else {}
                        if v in pair:
                            up[key, b, 'after the way back'] = certain(d, ds[v, 'new'])
                    if step == 'changed':
                        hidden[key, b, step] = left_out({q: o for q, (o, _) in d.read().items() if linked(q)}) & truth[v] - left_out(sure[key])
                        there = d.nodes()
                        spots[key, b, 'changed'] = self.places(d, file)
                        notes[key, b].append(f'then {"not " if b not in there else ""}there, {sum(i in there for i in self.others[b])} of {len(self.others[b])} others there')
                spots[key, b, 'after'], full[key, b, 'after'], ids_after[key, b] = self.places(d, file), {q for q in d.read() if (q[0], q[2], q[3], q[4]) in at_}, {i for i in d.nodes() if i.split('::')[0] == file}
                asked[key, b, 'after'], stored[key, b, 'after'] = d.ask(ids), d.read({name, *(re.sub(r'_L[0-9]+$', '', last(x)) for x in self.others[b])}, {file})
            d.stop()
        for case in CASES:
            with concurrent.futures.ThreadPoolExecutor(3) as pool:
                list(pool.map(work, [(v, case) for v in self.versions]))
            self.compare(case, truth, diff, there_now)
            if os.environ.get('KEEP'):
                import pickle
                P(os.environ['KEEP'] + f'-{self.name}-{case}.pickle').write_bytes(pickle.dumps((truth, {k: v for k, v in diff.items() if k[0][1] == case}, [b for b, _, _ in self.chosen], full)))
        for case in CASES:
            total, bad = C(), []
            for b, what, (at, cut, word) in self.chosen:
                name, file = self.known[NEW][b][1:]
                head = f'{self.language} | {self.name} | {case} | {what} | {b.split("::")[-1]}'
                outside = lambda rows: {r for r in rows if r[1] != file}
                want = set.intersection(*(outside(asked[(v, case), b, 'before'][0][0]) for v in self.versions))
                line, got = [], {}
                for v in self.versions:
                    was, now = (outside(asked[(v, case), b, s][0][0]) for s in ('before', 'after'))
                    more = [set.intersection(*(outside(asked[(w, case), b, 'before'][i][0]) for w in self.versions)) for i in range(1, 1 + len(self.others[b]))]
                    others = sum(len(outside(asked[(v, case), b, 'after'][i][0]) & x) for i, x in enumerate(more, 1))
                    links = lambda s: {(r[0], r[2], r[3], r[4]): r[1] for r in stored[(v, case), b, s] if last(r[1]) == name and r[3] != file}
                    x, y = links('before'), links('after')
                    elsewhere = sum(1 for q, t in y.items() if not is_open(t) and x.get(q) != t)
                    note = asked[(v, case), b, 'after'][0]
                    got[v] = now & want
                    total[v] += len(now & want)
                    total[v, 'others'] += others
                    line.append(f'{v}: right {len(now & want)}, wrong {len(now - was)}, its own list {len(was)} -> {len(now)}, hint by name {note[2]}, left out {note[3]}, lead to another declaration {elsewhere}, others in the file {others} of {sum(map(len, more))}{" " + note[4] if note[4] else ""}')
                if what == OVERLOADED:
                    for v in self.versions:
                        total[v] -= len(got[v])
                    say(f'   the other {len(self.same[b])} of that name in the file: ' + ', '.join(x.split('::')[-1] for x in self.same[b][:6]))
                total['want'] += 0 if what == OVERLOADED else len(want)
                total['want others'] += sum(map(len, more))
                below = len(got[OLD]) >= 10 and len(got[NEW]) < .9 * len(got[OLD])
                if below and name in SHORTER.get((self.name, case), ()):
                    say(f'   ACCEPTED {self.name} | {case} | {name}: below 90 %')
                elif below:
                    bad.append(f'{name} ' + ', '.join(f'{v} {len(got[v])}' for v in self.versions))
                say(f'NAME {head} | right in both new indexes {len(want)} | ' + ' | '.join(line) + (' | BELOW 90 %' if below else ''))
                for i, x in enumerate(self.others[b], 1):
                    w = set.intersection(*(outside(asked[(v, case), b, 'before'][i][0]) for v in self.versions))
                    n = [len(outside(asked[(v, case), b, 'after'][i][0]) & w) for v in pair]
                    if min(n) < len(w):
                        r = asked[(NEW, case), b, 'after'][i]
                        gone = sorted((outside(asked[(OLD, case), b, 'after'][i][0]) & w) - r[0])
                        say(f'   OTHER {x.split("::")[-1]} | right of {len(w)}: {n[0]}, {n[1]} (hint by name {r[2]}, left out {r[3]})' + (' BELOW 90 %' if n[0] >= 10 and n[1] < .9 * n[0] else ''))
                        for a, f, l in random.Random(7).sample(gone, min(int(os.environ.get('ROWS', '2')), len(gone))) if n[1] < .9 * n[0] else ():
                            y = last(x)
                            y = re.sub(r'_L[0-9]+$', '', y)
                            there = '; '.join(f'{plain(r[1])} [{o}{", " + ", ".join(k + "=" + str(z)[:60] for k, z in marks(m).items() if k in ("restub_prev_to", "guard_reverted", "restub_reason", "call_shape")) if m else ""}]' for r, (o, m) in stored[(NEW, case), b, 'after'].items() if (r[3], r[4]) == (f, l) and last(r[1]) == y) or 'no row of that name'
                            say(f'      LOST {plain(f)}:{l} | {self.near(f, l, y)[:110]} | now {there[:330]}')
                for v in self.versions:
                    say(f'   {v}: ' + ' / '.join(notes[(v, case), b]))
                for v in self.versions:
                    k = (v, case), b
                    was, now, ids = full[(*k, 'before')], full[(*k, 'after')], ids_after[k]
                    at = collections.defaultdict(list)
                    for q in now:
                        at[q[0], q[2], q[3], q[4]].append(q[1])
                    gone = [q for q in was if q not in now and not is_open(q[1]) and '::' in q[1] and q[1].split('::')[0] == file and q[3] != file]
                    n = C()
                    for q in gone:
                        t = [x for x in at[q[0], q[2], q[3], q[4]] if re.sub(r'_L[0-9]+$', '', last(x)) == re.sub(r'_L[0-9]+$', '', last(q[1]))]
                        n['its target has the same ID again' if q[1] in ids else 'its target is not there under that ID', 'open now' if any(is_open(x) for x in t) else 'leads elsewhere now' if t else 'no row now', 'calls' if q[2] == 'calls' else 'other kinds'] += 1
                    a, c, z = (spots[(*k, x)] for x in ('before', 'changed', 'after'))
                    moved = lambda x: sum(1 for p in a if p in x and x[p] != a[p])
                    other = lambda x: sum(1 for p in x for y in [x[p]] if y in a.values() and a.get(p) != y)
                    say(f'   BACK {v}: links from other files into this file {sum(1 for q in was if q[1].split("::")[0] == file and q[3] != file)}, lost {len(gone)}: ' + ('; '.join(f'{m} {" / ".join(x)}' for x, m in n.most_common()) or 'none'))
                    say(f'   IDS {v}: functions in the file {len(a)}, {len(a) - len(set(p[2] for p in a))} of them share their name | with the change: {moved(c)} have another ID, {other(c)} IDs mean another function, {sum(p not in c for p in a)} not found | after the way back: {moved(z)} have another ID, {other(z)} IDs mean another function, {sum(p not in z for p in a)} not found')
                    sums[case, v, 'lost'] += len(gone)
                    sums[case, v, 'same'] += sum(m for x, m in n.items() if x[0].startswith('its target has'))
                    sums[case, v, 'moved'] += moved(z) + other(z)
                    sums[case, v, 'between'] += other(c)
                lost = sorted(got[OLD] - got[NEW])
                now = collections.defaultdict(list)
                for r, (origin, m) in stored[(NEW, case), b, 'after'].items():
                    now[r[3], r[4]].append((r, origin, m))
                for a, f, l in random.Random(7).sample(lost, min(4, len(lost))):
                    there = '; '.join(f'{plain(r[1])} [{o}{", " + ", ".join(k + "=" + str(x)[:60] for k, x in marks(m).items() if k in ("restub_prev_to", "guard_reverted", "restub_reason", "call_shape")) if m else ""}]' for r, o, m in now[f, l] if last(r[1]) == name) or 'no row of that name'
                    say(f'   LOST {plain(f)}:{l} | {self.near(f, l, name)[:110]} | now {there[:330]}')
            old, new = total[OLD], total[NEW]
            if old >= 10 and new < .9 * old:
                bad.append(f'the three {old} -> {new}')
            a, z = total[OLD, 'others'], total[NEW, 'others']
            if a >= 10 and z < .9 * a:
                bad.append(f'others in these files {a} -> {z}')
            say(f'RESULT {self.language} | {self.name} | {case} | right of {total["want"]}: ' + ', '.join(f'{v} {total[v]}' for v in self.versions) + f' | others in these files, right of {total["want others"]}: ' + ', '.join(f'{v} {total[v, "others"]}' for v in self.versions) + ' | ' + ('BAD below 90 %: ' + '; '.join(bad) if bad else 'ok'))
        for case in CASES:
            say(f'RULE {self.language} | {self.name} | {case} | ' + ' | '.join(f'{v}: links from other files lost {sums[case, v, "lost"]}, would come back because the target has the same ID again {sums[case, v, "same"]}, IDs that moved after the way back {sums[case, v, "moved"]}, IDs that meant another function in between {sums[case, v, "between"]}' for v in self.versions))
        for case in CASES:
            for v in self.versions:
                low, start = weak[(v, case), self.chosen[-1][0]], sure[v, case]
                each = lambda x: ', '.join(f'{n} {m}' for n, m in C(called(q[1]) for q in x).most_common(12)) or '-'
                weaker = sum(RANK.get(o, 0) < RANK.get(start[q], 0) for q, o in low.items())
                say(f'ORIGIN {self.language} | {self.name} | {case} | {v}: right links to the same target {len(truth[v] - diff[(v, case), self.chosen[-1][0]][0])}, with another origin than before the save {len(low)} ({weaker} weaker, {len(low) - weaker} not) | ' + '; '.join(f'{a} -> {o}: {m}' for (a, o), m in C((start[q], o) for q, o in low.items()).most_common(8)) + f' | {each(low)}')
            bad, line = False, []
            for v in self.versions:
                for step in ('changed', 'back'):
                    if (v, step) == (OLD, step):
                        continue    # v0.64.14 hides them by the same rule, so what it leaves out too doesn't count
                    all_ = set().union(*(hidden[(v, case), b, step] for b, _, _ in self.chosen))
                    new = {q for q in all_ if step == 'changed' or any(q in hidden[(v, case), b, step] and q in truth[OLD] and q not in diff[(OLD, case), b][0] and q not in out_now[(OLD, case), b] for b, _, _ in self.chosen)}
                    line.append(f'{v}, {"file changed" if step == "changed" else "after the way back"}: {len(new)} of {len({q[1] for q in new})} targets, {sum(q[2] == "calls" for q in new)} of them calls ({each(new)})' + (f', v0.64.14 lacks {len(all_ - new)} more' if all_ - new else ''))
                    bad = bad or v == NEW and bool(new)
            say(f'RESULT LEFT OUT {self.language} | {self.name} | {case} | right uses that find_usages listed before the save and leaves out now: ' + ' | '.join(line) + ' | ' + ('BAD' if bad else 'ok'))
            for v in self.versions:
                if v == OLD:
                    continue
                groups = collections.defaultdict(dict)
                for b, _, _ in self.chosen:
                    who = collections.defaultdict(list)
                    for x in hides[(v, case), b]:
                        who[x[0][1]].append(x)
                    for q in hidden[(v, case), b, 'back']:
                        if q in truth[OLD] and q not in diff[(OLD, case), b][0] and q not in out_now[(OLD, case), b]:
                            was = sure[v, case].get(q)
                            groups['A' if was != 'text_matched' else 'C' if any(x[3] for x in who[q[1]]) else 'B'][q] = who[q[1]]
                say(f'RESULT GROUPS {self.language} | {self.name} | {case} | {v} | A its own link was more certain before {len(groups["A"])}, B was a match by name before and only wrong links hide it {len(groups["B"])}, C was a match by name before and a right link hides it {len(groups["C"])}, a new index leaves out {sum(q in new_out[v] for q in groups["C"])} of C')
                for g in 'ABC':
                    for t, n in C(q[1] for q in groups[g]).most_common(8):
                        one = next(q for q in sorted(groups[g]) if q[1] == t)
                        say(f'   HIDES {self.language} | {self.name} | {case} | {v} | {g} | {plain(t)} | left out {n}, for example {plain(one[3])}:{one[4]} before {sure[v, case].get(one)}; certain now {len(groups[g][one])}: ' + '; '.join(f'{q[2]} {plain(q[3])}:{q[4]} [{o}, before {was or "no such link"}, {"right" if ok else "not in a new index"}] {self.near(q[3], q[4], called(q[1]))[:70]}' for q, o, was, ok in sorted(groups[g][one], key=lambda x: (RANK.get(x[2], 0) >= 3, x[0]))[:3]))
        for case in CASES:
            for v in pair:
                x = up[(v, case), None, 'before']
                (x[0] or x[2]) and say(f'   two new indexes of {self.name}, {v}: {len(x[0])} calls differ, {len(x[2])} are shown more')
            for state in ('with the other name', 'after the way back'):
                for b, what, _ in self.chosen:
                    if ((NEW, case), b, state) not in up:
                        continue
                    for v in pair:
                        rows, change, shown, left = up[(v, case), b, state]
                        same = lambda s, t: state == 'after the way back' and begun[v, case].get(s) == t
                        cover, still = sum(same(site(q), q[1]) for q in rows), {s for s, t in shown.items() if not same(s, t)}
                        other = up[(NEW if v == OLD else OLD, case), b, state][2]
                        higher = sum(x == 'higher' for x in rows.values())
                        say(f'   HIGHER {self.language} | {self.name} | {case} | {state} | {called(b)} | {v}: {higher} calls with a higher certainty than in a new index, {len(rows) - higher} with another target | find_usages shows {len(shown)} more, {len(shown.keys() & other.keys())} of them at places where the other version shows a wrong one too | with the old target and its old certainty again: {len(rows) - cover} calls, {len(still)} shown | ' + '; '.join(f'{a} -> {o}: {m}' for (a, o), m in change.most_common(5)) + (f' | {left} targets not asked' if left else ''))
                        for a, m in zip(('higher', 'other', 'shown', 'both', 'left', 'left shown'), (higher, len(rows) - higher, len(shown), len(shown.keys() & other.keys()), len(rows) - cover, len(still))):
                            sums[case, state, v, a] += m
                        if v == NEW:
                            only = sorted(shown.keys() - other.keys(), key=str)
                            for s in random.Random(7).sample(only, min(2, len(only))):
                                say(f'      SHOWN {plain(s[1])}:{s[2]} | {self.near(s[1], s[2], s[3])[:110]} | as a caller of {plain(shown[s])}')
                for v in pair:
                    n = lambda a: sums[case, state, v, a]
                    if case == 'renamed' or state == 'after the way back':
                        say(f'CERTAIN {self.language} | {self.name} | {case} | {state} | {v}: higher certainty {n("higher")}, another target {n("other")}, shown more {n("shown")} ({n("both")} where the other version is wrong too) | with the old target and certainty again: {n("left")}, shown {n("left shown")}')
        for v in self.versions:
            ds[v, 'new'].stop()


CASES = tuple(os.environ.get('CASES', 'renamed,half-finished,gone').split(','))
OVERLOADED = 'first of several of that name in its file'
CONTROL = {'ratatui': ('render_widget',)}
GO, RUNNING, BEGIN = {}, [], 0          # set by saves.py
PY
cat > "$work/saves.py" <<'PY'
"""Ordinary saves and branch switches in two Kotlin projects: which calls have a link before and after, in each version?"""
import collections, concurrent.futures, itertools, os, pathlib, random, shutil, subprocess, sys, time, traceback
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import names as m
P, C, say, plain = pathlib.Path, collections.Counter, m.say, m.plain
K, X = 'kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/', 'kotlinx-coroutines-core/'
JOB, TIME, BASE_TEST, RX = X + 'common/src/Job.kt', X + 'jvm/src/time/Time.kt', 'test-utils/common/src/TestBase.common.kt', 'reactive/kotlinx-coroutines-rx2/src/RxObservable.kt'
FILES = {'coroutines': [TIME, BASE_TEST, JOB, RX], 'kotlinpoet': [K + 'Util.kt', K + 'CodeBlock.kt', K + 'AnnotationSpec.kt', K + 'Annotatable.kt']}
WATCH = {'coroutines': ('calls of delay in SharingStarted.kt', lambda q: q[2] == 'calls' and q[1].endswith('/time/Time.kt::delay') and q[3].endswith('/SharingStarted.kt')),
         'kotlinpoet': ('calls of FileSpec.get', lambda q: q[2] == 'calls' and q[1].endswith('/FileSpec.kt::FileSpec.get'))}
RENAME = {JOB: ('public suspend fun join()', 'public suspend fun joinRenamed()'), TIME: ('public suspend fun delay(duration', 'public suspend fun delayRenamed(duration'),
          BASE_TEST: ('fun ErrorCatching.error(', 'fun ErrorCatching.errorRenamed(')}
have = lambda d: {q for q in d.read() if m.linked(q)}


def text_of(tree, q):
    file = tree / plain(q[3])
    lines = file.read_text(errors='replace').split('\n') if file.is_file() else []
    return lines[q[4] - 1].strip()[:100] if 0 < q[4] <= len(lines) else ''


def begin(project, label, v):
    return m.Daemon(ROOT / f'{project}-{label}-{v}'.replace(' ', '_'), VERSIONS[v], next(PORTS), TREES[project])


def saves(label, v):
    """a new index of the coroutines project, then saves; {step: links}"""
    tree, plan = TREES['coroutines'], []
    whole = {f: (tree / f).read_bytes() for f in RENAME}
    renamed = {f: whole[f].replace(a.encode(), b.encode(), 1) for f, (a, b) in RENAME.items()}
    assert all(whole[f] != renamed[f] for f in RENAME)
    for f in {'Job.kt': [JOB], 'Time.kt': [TIME], 'as in the everyday run': [TIME, BASE_TEST, JOB]}[label]:
        n = f.split('/')[-1]
        if label != 'as in the everyday run':
            plan += [(f'{n} saved with an empty line at the end', f, whole[f] + b'\n'), (f'{n} saved without it again', f, whole[f])]
        plan += [(f'{n}: function renamed', f, renamed[f]), (f'{n}: its old name is back', f, whole[f])]
    d = begin('coroutines', label, v)
    out = {'before the first save': have(d)}
    for step, f, data in plan:
        d.save({f: data})
        out[step] = have(d)
    d.stop()
    return out


def table(label, got):
    tree = TREES['coroutines']
    saved = {'repo/' + f for f in RENAME}
    start = {v: got[v]['before the first save'] for v in got}
    say(f'\n== coroutines, {label} | links in the new index: ' + ', '.join(f'{v} {len(start[v])}' for v in got) + ' | not the same as in v0.64.14: ' + ', '.join(f'{v} {len(start[v] ^ start[OLD])}' for v in got if v != OLD))
    for step in list(got[OLD])[1:]:
        outside = lambda rows: {q for q in rows if q[3] not in saved and q[2] == 'calls'}
        new = {v: outside(got[v][step] - start[v]) for v in got}
        say(f'SAVE {label} | {step} | calls in other files that have a link now and had none before the first save: ' + ', '.join(f'{v} {len(new[v])}' for v in got) + ' | gone since then: ' + ', '.join(f'{v} {len(outside(start[v] - got[v][step]))}' for v in got))
        for other in ('c24e58779', OLD):
            rows = new[other] - got['tested'][step]
            if not rows:
                say(f'RESULT LINKED AFTER A SAVE {label} | {step} | in {other}, not in tested: 0')
                continue
            say(f'RESULT LINKED AFTER A SAVE {label} | {step} | in {other}, not in tested: {len(rows)} calls | of these, before the first save: ' + ', '.join(f'{v} {len(rows & start[v])}' for v in got) + ' | after this save: ' + ', '.join(f'{v} {len(rows & got[v][step])}' for v in got)
                + f' | names {dict(C(m.called(q[1]) for q in rows).most_common(10))}')
            if step.endswith('is back') or step.endswith('at the end'):
                for q in random.Random(5).sample(sorted(rows, key=str), min(12 if other != OLD else 20, len(rows))):
                    say(f'   {other} | {plain(q[3])}:{q[4]} -> {plain(q[1])} | {text_of(tree, q)}')


def ordinary(project, kind, v):
    """saves with an empty line, or branch switches there and back; {step: links}"""
    files, tree = FILES[project], TREES[project]
    d = begin(project, kind, v)
    out = {'before': have(d)}
    if kind == 'line':
        for f in files:
            whole, n = (tree / f).read_bytes(), f.split('/')[-1]
            for step, data in ((f'{n} saved with an empty line at the end', whole + b'\n'), (f'{n} saved without it again', whole)):
                d.save({f: data})
                out[step] = have(d)
    else:
        side = ROOT / f'side-{project}-{kind}-{v}'
        subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
        branches = [(f'without{i}', [(f, None)]) for i, f in enumerate(files)] if kind == 'without' else [('lines', [(f, (tree / f).read_bytes() + b'\n') for f in files])]
        for name, edits in branches:
            d.git('checkout', '-q', '-b', name, 'origin/stay', cwd=side)
            for f, data in edits:
                (side / f).unlink() if data is None else (side / f).write_bytes(data)
            d.git('add', '-A', '-f', '.', cwd=side)
            d.git('commit', '-q', '-m', name, cwd=side)
            d.git('fetch', '-q', str(side), f'{name}:{name}')
        d.settle()
        for name, edits in branches:
            what = edits[0][0].split('/')[-1] + ' is away' if kind == 'without' else 'all four files have an empty line more'
            for step, branch in ((f'switched to a branch where {what}', name), (f'back from the branch where {what}', 'stay')):
                d.git('checkout', '-q', branch)
                d.settle()
                out[step] = have(d)
        shutil.rmtree(side, ignore_errors=True)
    d.stop()
    return out


def judge(project, kind, got):
    tree, (what, ok), bad = TREES[project], WATCH[project], 0
    for step in got[OLD]:
        truth = set.intersection(*(got[v]['before'] for v in got))
        now = {v: got[v][step] & truth for v in got}
        lost = {v: now[v] - now['tested'] for v in got if v != 'tested'}
        if step.startswith('switched') and 'is away' in step:       # the file isn't there, only the way back counts
            say(f'ORDINARY {project} | {kind} | {step} | {what}: ' + ', '.join(f'{v} {sum(map(ok, got[v][step]))}' for v in got))
            continue
        bad += any(map(ok, set().union(*lost.values())))
        say(f'ORDINARY {project} | {kind} | {step} | {what}: ' + ', '.join(f'{v} {sum(map(ok, got[v][step]))}' for v in got) + ' | right links missing: ' + ', '.join(f'{v} {len(truth - got[v][step])}' for v in got)
            + ' | not in tested: ' + ', '.join(f'right in {v} {len(x)} {dict(C(m.called(q[1]) for q in x).most_common(6))}' for v, x in lost.items()))
        for v, x in lost.items():
            for q in sorted(x, key=lambda q: (not ok(q), str(q)))[:6]:
                say(f'   MISSING, right in {v} | {q[2]} {plain(q[3])}:{q[4]} -> {plain(q[1])} | {text_of(tree, q)}')
    say(f'RESULT ORDINARY {project} | {kind} | {what}: ' + (f'LOST in tested in {bad} steps where another version has them' if bad else 'never lost against another version'))


def main():
    bad, results = [], {}

    def work(run):
        f, a = run
        try:
            results[a] = f(*a)
            say(f'-- {a} done after {(time.time() - m.BEGIN) / 60:.1f} min')
        except (Exception, SystemExit):
            bad.append(str(a))
            say(f'RESULT BAD {a}: ' + traceback.format_exc()[-900:])

    def all_of(runs):
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(work, runs))
    labels, kinds, three = ('Job.kt', 'as in the everyday run', 'Time.kt'), ('line', 'without', 'lines'), [v for v in VERSIONS if v != 'before-3002']
    all_of([(saves, (label, v)) for label in labels for v in VERSIONS])            # each table is printed as soon as its runs are done
    for label in labels:
        got = {v: results[label, v] for v in VERSIONS if (label, v) in results}
        len(got) == len(VERSIONS) and table(label, got)
    for project in FILES:
        all_of([(ordinary, (project, kind, v)) for kind in kinds for v in three])
        for kind in kinds:
            got = {v: results[project, kind, v] for v in three if (project, kind, v) in results}
            say(f'\n== {project}, {kind}')
            len(got) == len(three) and judge(project, kind, got)
    say(f'RESULT {"BAD not complete: " + str(bad) if bad else "complete"} after {(time.time() - m.BEGIN) / 60:.1f} min')
    return bool(bad)


if __name__ == '__main__':
    WORK, VERSIONS = P(sys.argv[1]).resolve(), dict(x.split('=', 1) for x in sys.argv[2].split(','))
    ROOT, TREES, OLD = WORK / 'r', {k: P(v).resolve() for k, v in (x.split('=', 1) for x in sys.argv[3:])}, 'v0.64.14'
    m.BEGIN, m.RUNNING = float(os.environ.get('START') or time.time()), []
    m.GO = {k: subprocess.run(['go', 'env', k], capture_output=True, text=True).stdout.strip() for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH')}
    PORTS = itertools.count(17710 + os.getpid() % 90 * 100, 3)
    sys.exit(main())
PY
args=()
for p in kotlinpoet=square/kotlinpoet@c5bf640d1db3611cc65cdb59199e4db9e312438c coroutines=Kotlin/kotlinx.coroutines@c4b492a719ab8e944c183cb7f00d8ba494fc2715; do
  k=${p%%=*}; rest=${p#*=}; name=${rest%@*}; commit=${rest#*@}; files="$work/f-$k"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD && [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no files of $name"; exit 1; }
  rm -rf "$files/.git"; find "$files" -type l -delete
  args+=("$k=$files")
done
QUIET=12 python3 -I -u "$work/saves.py" "$work" "$versions" "${args[@]}" 2>&1
