#!/bin/bash
# A class is cut out of its file and the file is saved, then the class is back and the file is saved again. Nothing else changes. Which links to the class and its members come back?
# v0.64.14, c24e58779 and the commit under test, 14 projects in Python, TypeScript, JavaScript, Dart, Kotlin, Java, C# and PHP.
# Three classes per project, each in another file, by the number of right links from other files. In Python one that has a namesake in another file and one with callers in other folders,
#   in TypeScript and JavaScript one that is imported by the name of a package of the project. One or two of the three come back exactly as before, the others with one empty line above them.
# Right is a link that the new indexes of all three versions have, for the files as they are after the save. 'Before' are the right links that the daemon had before the class went.
# Rule, written down before the data: a class 'comes back on its own' in a language if in every project of that language at least 95 % of its right calls and uses are back
#   in the commit under test and no class loses more than 10 % of its own. The imports of the class don't count for that, they are shown with their own number.
# Against v0.64.14 (lines STEP): right links in the whole project that v0.64.14 has after the return and the commit under test lacks, and new wrong ones that v0.64.14 doesn't have.
#   Links that a new index leaves open are counted for themselves. BACK shows every class, RESULT every project.
set -uo pipefail
START=$(date +%s); export START
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl"
new=$(git rev-parse HEAD^); base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c; echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
for g in 'func .*linkFormerTarget' 'func .*FollowedBy(' 'func .*idKinds) keeps(' 'func csharpReceiver(' 'func carrySharedAnnotation('; do git grep -q "$g" "$new" -- internal/resolver/ internal/indexer/ || { echo "RESULT BAD not in the commit under test: $g"; exit 1; }; done
case "${PART:?}" in
  1) projects="python=sqlalchemy/sqlalchemy@ee6b3f96209770b7f491e0d87604255829d666c9 kotlin=square/kotlinpoet@c5bf640d1db3611cc65cdb59199e4db9e312438c java=jhy/jsoup@19e8539fbfae80432fc4d8e9b562a39f786f547e php=composer/composer@d188823570c1b64623d06a411133076d1ddf38d1" ;;
  2) projects="typescript=vuejs/core@cb2be66e95121a26a3ed27eda0810cd397b95ac5 typescript=honojs/hono@73ff6c0e82d66468e28ed439481220f56ab03882 dart=felangel/bloc@57a02264a155b6146deffbce7c0f19a4d8b2bbb5 kotlin=Kotlin/kotlinx.coroutines@c4b492a719ab8e944c183cb7f00d8ba494fc2715" ;;
  3) projects="python=pallets/click@874ca2bc1c30d93a4ac6e36a15ed685eafe89097 dart=rrousselGit/provider@9843b26fbcf4802c9e7c84e6ed4efd17e6067528 javascript=brianc/node-postgres@2a5850fb0db18f5e40a642bbb4a4743de412ab54 javascript=eslint/rewrite@b88f57245738e18bedb25ed2063d0c6630ef2b0e java=apache/commons-lang@9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2 csharp=JamesNK/Newtonsoft.Json@52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa" ;;
  *) echo "RESULT BAD no such part"; exit 2 ;;
esac
cat > "$work/classes.py" <<'PY'
"""A class goes for one save and its file stays, then the class is back. Which links come back?"""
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


USES |= {'imports'}
ENDINGS['javascript'] = ('.js', '.mjs', '.cjs', '.jsx')
KEYWORD = {'kotlin': r'(?:class|object|interface)', 'typescript': r'(?:class)', 'javascript': r'(?:class)', 'python': r'class', 'dart': r'(?:class|mixin)', 'java': r'(?:class|interface|enum|record)', 'csharp': r'(?:class|interface|struct|record)', 'php': r'(?:class|interface|trait)'}
SAMPLE = lambda rows, n: random.Random(7).sample(sorted(rows, key=str), min(n, len(rows)))
by = lambda rows, n=12: ', '.join(f'{k} {m}' for k, m in C(rows).most_common(n)) or 'none'


def lower(x, file, first):
    """an ID or a link after one empty line was added above line first of the file"""
    if isinstance(x, str):
        return re.sub(r'(_L|@)(\d+)(?!\d)', lambda m: m[1] + str(int(m[2]) + (int(m[2]) >= first)), x) if x.split('::')[0] == file else x
    a, b, k, f, l = x
    return lower(a, file, first), lower(b, file, first), k, f, l + (f == file and l >= first)


class Back(Project):
    def packages(self):
        """names of the packages in this project"""
        out = set()
        for p in self.files.rglob('package.json'):
            try:
                out.add(json.loads(p.read_text(errors='replace')).get('name') or '')
            except (ValueError, AttributeError, OSError):
                pass
        return {x for x in out if isinstance(x, str) and x}

    def by_package(self, user, name):
        """does this file import the class by the name of a package of this project, not by a relative path"""
        self.text(user, 1)
        text = '\n'.join(self.lines.get(plain(user), []))
        for what, source in re.findall(r'''import\s+(?:type\s+)?([^'";]+?)\s+from\s*['"]([^'"\n]+)['"]''', text) + re.findall(r'''(?:const|let|var)\s+([^=;]+?)\s*=\s*require\(\s*['"]([^'"\n]+)['"]\s*\)''', text):
            if (source in self.names_ or any(source.startswith(x + '/') for x in self.names_)) and re.search(r'(?<![\w$])' + re.escape(name) + r'(?![\w$])', what):
                return True
        return False

    def cut(self, cid, span):
        """(first line, last line) of the class with its comments and annotations, or None if its first lines don't declare it"""
        name, file = cid.split('::')[-1], cid.split('::')[0]
        self.text(file, 1)
        lines, (a, b) = self.lines.get(plain(file), []), span
        if not 0 < a <= b <= len(lines):
            return None
        for n in range(a, min(a + 12, b + 1)):
            if re.search(KEYWORD[self.language] + r'\s+' + re.escape(name) + r'(?![\w$])', lines[n - 1]) and not lines[n - 1].strip().startswith(('*', '//', '/*', '#')):
                break
        else:
            return None
        if self.language != 'python' and lines[b - 1].count('}') == 0 and lines[n - 1].strip()[-1:] == '{':
            return None
        while a > 1:
            above = lines[a - 2].strip()
            if above.endswith('*/') and self.language != 'python':
                top = next((m for m in range(a - 1, 0, -1) if '/*' in lines[m - 1]), 0)
                if not top or not lines[top - 1].strip().startswith('/*'):
                    break
                a = top
            elif above.startswith(('@', '#') if self.language == 'python' else ('@', '//', '[') if self.language == 'csharp' else ('@', '//')):
                a -= 1
            else:
                break
        return a, b

    def pick(self, spans, truth):
        """three classes, each in another file, by the number of right links from other files; the special ones of a language first"""
        nodes, users, self.names_ = self.known[NEW], collections.defaultdict(set), self.packages()
        classes = {i for i, (k, n, f) in nodes.items() if k in ('type', 'interface') and f and re.fullmatch(re.escape(f) + r'::[A-Za-z_$][\w$]*', i) and i in spans}
        for q in truth:
            file, _, rest = q[1].partition('::')
            c = file + '::' + rest.split('.')[0]
            if c in classes and q[3] != file:
                users[c].add(q)
        declared = collections.defaultdict(set)
        for i, (k, n, f) in nodes.items():
            if k in ('type', 'interface') and f and '::' in i and 'unresolved' not in i:
                declared[n].add(f)
        able = []
        for c in sorted(users, key=lambda c: (-len(users[c]), c)):
            file = nodes[c][2]
            if not file.endswith(ENDINGS[self.language]) or SKIP.search(re.sub(r'[^/]+$', 'x', plain(file)) + '/x') or re.search(r'(^|/)test_[^/]*$|[_.-](test|spec)\.|Tests?\.', plain(file)):
                continue
            place = self.cut(c, spans[c])
            if place:
                away = {q for q in users[c] if os.path.dirname(q[3]) != os.path.dirname(file)}
                pack = {f for f in {q[3] for q in users[c]} if self.by_package(f, nodes[c][1])} if self.language in ('typescript', 'javascript') and len(able) < 60 else set()
                able.append((c, place, len(users[c]), len(away), len(pack), len(declared[nodes[c][1]]) - 1))
        self.chosen = []

        def take(what, ok):
            for many in (10, 1):
                for x in able:
                    if x[2] >= many and ok(x) and nodes[x[0]][2] not in {nodes[y[0]][2] for y, _, _ in self.chosen}:
                        self.chosen.append((x, what, None))
                        return True
            say(f'  {self.name}: no more class that {what}')
            return False
        if self.language == 'python':
            take('has a namesake in another file', lambda x: x[5] > 0)
            if not any(x[3] >= 5 for x, _, _ in self.chosen):
                take('has callers in other folders', lambda x: x[3] >= 5)
        if self.language in ('typescript', 'javascript'):
            take('is imported by package name', lambda x: x[4] > 0)
        while len(self.chosen) < 3 and take('has the most links', lambda x: True):
            pass
        self.chosen = [(c, place, what, ('exact', 'one empty line above')[(n + self.number) % 2]) for n, ((c, place, *_), what, _) in enumerate(self.chosen)]
        self.chosen.sort(key=lambda x: x[3] != 'exact')     # the lines move last, so most truths stay the same
        numbers = {x[0]: x for x in able}
        for c, (a, b), what, form in self.chosen:
            _, _, n, away, pack, same = numbers[c]
            say(f'CLASS {self.language} | {self.name} | {plain(c)} | {what} | lines {a}-{b} | comes back: {form} | {n} right links from other files, {away} of them from other folders, imported by package name in {pack} files | {same} other files declare a class of that name')

    def run(self, ports):
        ds, truth, gaps = {}, {}, {}

        def full(d):
            r = d.read()
            return {q: o for q, (o, _) in r.items() if linked(q)}, {(q[0], q[2], q[3], q[4], called(q[1])) for q in r if is_open(q[1])}

        def begin(key):
            v, what = key
            d = ds[key] = Daemon(self.root / f'{v}-{what}', self.versions[v], next(ports), self.files)
            if what == 'new':
                truth[v, 0], gaps[v, 0] = full(d)
                if v == NEW:
                    self.known[NEW] = d.nodes()
                    c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
                    self.spans = {i: (a, b) for i, a, b in c.execute("SELECT id, start_line, end_line FROM nodes WHERE view_gen = 0 AND kind IN ('type', 'interface')") if a and b}
                    c.close()
                d.stop()
                say(f'  {self.name} {v}: new index with {len(truth[v, 0])} links after {(time.time() - BEGIN) / 60:.1f} min')
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(begin, [(v, what) for what in ('new', 'work') for v in self.versions]))
        self.pick(self.spans, set.intersection(*(set(truth[v, 0]) for v in self.versions)))
        have, there, notes = {}, {}, collections.defaultdict(list)

        def work(v):
            d = ds[v, 'work']
            have[v, 0] = full(d)[0]
            for n, (c, (a, b), _, form) in enumerate(self.chosen, 1):
                file = c.split('::')[0]
                lines = (self.files / plain(file)).read_bytes().split(b'\n')
                without, back = b'\n'.join(lines[:a - 1] + lines[b:]), b'\n'.join(lines if form == 'exact' else lines[:a - 1] + [b''] + lines[a - 1:])
                since = time.time()
                took = d.save({plain(file): without})
                nodes = d.nodes()
                there[v, n] = c in nodes, sum(i.startswith(c + '.') for i in nodes), any(f == file for _, _, f in nodes.values())
                took2 = d.save({plain(file): back})
                refused, looked, dropped, longest = d.limit(since)
                notes[v, n].append(f'{v}: at rest after {took:.1f} s and {took2:.1f} s, refused {"; ".join(refused) or "no"}')
                have[v, n] = full(d)[0]
                if form == 'exact':
                    truth[v, n], gaps[v, n] = truth[v, n - 1], gaps[v, n - 1]
                else:
                    fresh = Daemon(self.root / f'{v}-new-{n}', self.versions[v], next(ports), d.repo)
                    truth[v, n], gaps[v, n] = full(fresh)
                    fresh.stop()
            d.stop()
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(work, self.versions))
        self.judge(truth, gaps, have, there, notes)

    def judge(self, truth, gaps, have, there, notes):
        others, total, worst, step, wrong_all = [v for v in self.versions if v != NEW], C(), [], collections.defaultdict(set), C()
        right = lambda n: set.intersection(*(set(truth[v, n]) for v in self.versions))
        for v in others:
            step['missing', v] = right(0) - have[NEW, 0].keys()     # chance: the first index of the tested version lacks them already
            say(f'   {self.name}: right links that the first index lacks: ' + ', '.join(f'{w} {len(right(0) - have[w, 0].keys())}' for w in self.versions)) if v == others[0] else None
        for n, (c, (a, b), what, form) in enumerate(self.chosen, 1):
            file, name = c.split('::')[0], c.split('::')[-1]
            down = (lambda x: x) if form == 'exact' else (lambda x: lower(x, file, a))
            old_right, new_right = right(n - 1), right(n)
            head = f'{self.language} | {self.name} | {name} | {form}'
            its = lambda q: q[1] == c or q[1].startswith(c + '.')
            use = lambda q: its(q) and q[2] != 'imports'
            if form != 'exact':
                want = {down(q) for q in old_right}
                say(f'   the new index of the file with the empty line: {len(want - new_right)} right links of before are missing in it, {len(new_right - want)} are new: ' + by(q[2] for q in want ^ new_right))
            gone = {v: there[v, n] for v in self.versions}
            if any(x[0] for x in gone.values()):
                say(f'RESULT BAD the class did not go: {head} | {gone}')
            line, lost, after = [], {}, {}
            for v in self.versions:
                before = {down(q): o for q, o in have[v, n - 1].items() if q in old_right and down(q) in new_right}
                now = have[v, n]
                after[v] = now
                lost[v] = before.keys() - now.keys()
                x, y = {q for q in before if use(q)}, {q for q in before if use(q) and q in now}
                far = lambda rows: sum(q[3] != file for q in rows)
                imp = [sum(its(q) and q[2] == 'imports' for q in rows) for rows in (before, before.keys() & now.keys())]
                total[v, 'before'] += len(x)
                total[v, 'after'] += len(y)
                total[v, 'imports before'], total[v, 'imports after'] = total[v, 'imports before'] + imp[0], total[v, 'imports after'] + imp[1]
                if v == NEW and len(y) < .9 * len(x):
                    worst.append(f'{name} {len(x)} -> {len(y)}')
                kinds = sorted({q[2] for q in x})
                hidden = (y & left_out({q: o for q, o in now.items() if its(q)})) - left_out({down(q): o for q, o in have[v, n - 1].items() if its(q)})
                rest = {q for q in lost[v] if not its(q)}
                extra = now.keys() - truth[v, n].keys() - {down(q) for q in have[v, n - 1].keys() - truth[v, n - 1].keys()}
                at = collections.defaultdict(set)
                for q in truth[v, n]:
                    at[q[0], q[2], q[3], q[4]].add(called(q[1]))
                opened = {q for q in extra if (q[0], q[2], q[3], q[4], called(q[1])) in gaps[v, n]}
                step['extra', v] = extra - opened
                say(f'BACK {head} | {v} | right links to the class and its members {len(x)} -> {len(y)}' + (f' ({100 * len(y) / len(x):.1f} %)' if x else '') + f' | from other files {far(x)} -> {far(y)} | by kind ' + ', '.join(f'{k} {sum(q[2] == k for q in x)} -> {sum(q[2] == k for q in y)}' for k in kinds)
                    + f' | imports of the class {imp[0]} -> {imp[1]} | origins before: {by(before[q] for q in x)}; after: {by(now[q] for q in y)} | listed by find_usages before and left out now {len(hidden)}'
                    + f' | other right links missing in the project {len(rest)}: {by(q[2] for q in rest)} | wrong and new {len(extra - opened)}: {by(q[2] for q in extra - opened)} | linked, but open in a new index {len(opened)}: {by(q[2] for q in opened)}')
                wrong_all[v] += len(extra - opened)
            say(f'   between the saves: ' + ', '.join(f'{v}: class {"still there" if g[0] else "gone"}, {g[1]} members left, file {"there" if g[2] else "gone"}' for v, g in gone.items()))
            say('   ' + ' / '.join(x for v in self.versions for x in notes[v, n]))
            place = {(q[0], q[2], q[3], q[4], called(q[1])): q for q in after[NEW]}

            def row(q, o=''):
                l = q[4] - 1 if form != 'exact' and q[3] == file and q[4] > a else q[4]
                key = q[0], q[2], q[3], q[4], called(q[1])
                now = f'leads to {plain(place[key][1])} [{after[NEW][place[key]]}]' if key in place else 'open or no row'
                return f'{q[2]} {plain(q[3])}:{q[4]} -> {plain(q[1])} | {self.near(q[3], l, called(q[1]))[:110]} | {o} | now {now}'
            mine = {q for q in lost[NEW]}
            for q in SAMPLE([q for q in mine if its(q) and q[2] != 'imports'], 3) + SAMPLE([q for q in mine if its(q) and q[2] == 'imports'], 1) + SAMPLE([q for q in mine if not its(q)], 3):
                say('   STILL MISSING ' + row(q, 'v0.64.14 ' + (f'has it [{after[OLD][q]}]' if q in after[OLD] else 'misses it too')))
            for v in others:
                known = {down(q) for q in step['missing', v]}
                miss = {q for q in new_right & after[v].keys() if q not in after[NEW]}
                for q in SAMPLE(miss - known, 3):
                    say(f'   ONLY {v} ' + row(q, after[v][q]))
                step['missing', v] = known | miss
                step['new missing', v] |= miss - known
                say(f'STEP {head} | right in {v} and missing in {NEW}, whole project: {len(miss - known)}: {by(q[2] for q in miss - known)} | to the class {sum(map(its, miss - known))}: {by(called(q[1]) for q in miss - known)}')
            bad = step['extra', NEW] - after[OLD].keys()
            olds = {(q[0], q[2], q[3], q[4], called(q[1])) for q in after[OLD].keys() - truth[OLD, n].keys()}
            other = {q for q in bad if (q[0], q[2], q[3], q[4], called(q[1])) in olds}
            bad -= other
            known = {q for q in bad if 'c24e58779' in after and q in after['c24e58779']}
            say(f'STEP {head} | wrong and new in {NEW}, not in {OLD}: {len(bad)}: {by(q[2] for q in bad)} | {len(known)} of them the same in c24e58779 | {len(other)} more where {OLD} gives another wrong target')
            for q in SAMPLE(bad - known, 3) + SAMPLE(known, 1):
                say(f'   WRONG {"(the same in c24e58779) " if q in known else ""}' + row(q, after[NEW][q]))
        share = lambda v: 100 * total[v, 'after'] / total[v, 'before'] if total[v, 'before'] else 0
        ok = total[NEW, 'before'] and share(NEW) >= 95 and not worst
        say(f'RESULT {self.language} | {self.name} | {len(self.chosen)} classes | right calls and uses back: ' + ', '.join(f'{v} {total[v, "after"]} of {total[v, "before"]} ({share(v):.1f} %)' for v in self.versions) + ' | imports of the class: ' + ', '.join(f'{v} {total[v, "imports after"]} of {total[v, "imports before"]}' for v in self.versions)
            + ' | wrong and new: ' + ', '.join(f'{v} {wrong_all[v]}' for v in self.versions) + ' | right elsewhere, missing here: ' + ', '.join(f'{v} {len(step["new missing", v])}' for v in others) + ' | ' + ('ok, comes back on its own' if ok else 'BAD the text stays: ' + ('; '.join(worst) or 'below 95 %')))


if __name__ == '__main__':
    root, versions, BEGIN, RUNNING = P(sys.argv[1]).resolve(), dict(v.split('=', 1) for v in sys.argv[2].split(',')), float(os.environ.get('START') or time.time()), []
    OLD, NEW = list(versions)[0], list(versions)[-1]
    GO = {k: subprocess.run(['go', 'env', k], capture_output=True, text=True).stdout.strip() for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH')} if shutil.which('go') else {}
    ports, bad = itertools.cycle(range(7710 + os.getpid() % 90 * 300, 7990 + os.getpid() % 90 * 300, 3)), []
    for n, place in enumerate(sys.argv[3:]):
        language, rest = place.split('=', 1)
        name, files = rest.split('@', 1)
        say(f'######## {language}: {name}, {sum(1 for _ in P(files).rglob("*"))} files, after {(time.time() - BEGIN) / 60:.1f} min')
        p = Back(language, name.split('/')[-1], P(files), root / f'p{n}', versions)
        p.number = n
        try:
            p.run(ports)
        except (Exception, SystemExit):
            bad.append(p.name)
            say(f'RESULT BAD {language} {p.name}: ' + traceback.format_exc()[-1200:])
        for x in RUNNING:
            x.poll() is None and x.kill()
        shutil.rmtree(p.root, ignore_errors=True)
        say(f'-- {p.name} took until {(time.time() - BEGIN) / 60:.1f} min')
    say(f'RESULT {"BAD not complete: " + str(bad) if bad else "complete"} after {(time.time() - BEGIN) / 60:.1f} min')
    sys.exit(bool(bad))
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$work/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }; done
(cd "$work/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
mkdir -p "$work/old" && tar -xzf "$work/dl/gortex_linux_amd64.tar.gz" -C "$work/old" && cp "$(find "$work/old" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || { echo "RESULT BAD no program"; exit 1; }
git worktree prune; versions="v0.64.14=$work/gortex-v0.64.14"
for c in "$base" "$new"; do
  n=tested; [ "$c" = "$base" ] && n=c24e58779
  git worktree add -q --detach "$work/src-$n" "$c" && (cd "$work/src-$n" && go build -trimpath -o "$work/gortex-$n" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
  versions="$versions,$n=$work/gortex-$n"
done
args=(); n=0
for p in $projects; do
  n=$((n + 1)); language=${p%%=*}; rest=${p#*=}; name=${rest%@*}; commit=${rest#*@}; files="$work/f$n"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD && [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no files of $name"; exit 1; }
  rm -rf "$files/.git"; find "$files" -type l -delete
  [ "$language" = go ] && (cd "$files" && go mod download 2>&1 | tail -2)
  args+=("$language=$name@$files")
done
LAST=125 QUIET=12 python3 -I -u "$work/classes.py" "$work/r" "$versions" "${args[@]}" 2>&1
