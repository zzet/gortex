#!/bin/bash
# Two everyday cases, one save each and one save back, no other file changes:
#   renamed: a function gets another name in its declaration, the file is saved, then it gets its old name back and the file is saved again
#   half-finished: the closing bracket of the function is missing for one save (in Python and where a function has no body of its own the bracket after its parameters), then the file is complete again
# Does find_usages still list the callers in other files? v0.64.14 and the commit under test.
# Three functions per project, each in another file, chosen by the new index before the change: the free function, the method and the function whose name another file declares as well, each with the most calls from other files.
# Asked as well: the five most called other functions in the same file, which didn't change.
# Right is a caller that both versions list in their new index of the same files. Each case has its own store.
# Rule, written down before the data: the commit under test lists at least 90 % of the right callers that v0.64.14 lists after the way back,
#   for each function with ten or more, for the three together and for the other functions in these files. Otherwise the line RESULT says BAD.
# ratatui is the control: a caller check found there that the commit c24e58779 loses the callers of render_widget.
set -uo pipefail
START=$(date +%s); export START
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl"
new=$(git rev-parse HEAD^); echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
case "${PART:?}" in
  1) projects="rust=ratatui/ratatui@e665c36cb14752a61cd777fbd06dbef8474f2add rust=clap-rs/clap@54fac10c7b2287eed9eff478105f86dc69aaf0a4" ;;
  2) projects="" ;;    # two traps in a small project, see the second script
  *) echo "RESULT BAD no such part"; exit 2 ;;
esac
git grep -q "func .*followParkedRustCall" "$new" -- internal/resolver/ || { echo "RESULT BAD calls that follow a moved type are not in the commit under test"; exit 1; }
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
        q = f"SELECT {text('symbol_ids', 'from_key')}, {text('symbol_ids', 'to_key')}, kind, {text('edge_paths', 'file_key')}, line, origin, meta" if keys else 'SELECT from_id, to_id, kind, file_path, line, origin, meta'
        out, one = {}, {}
        for a, b, k, f, l, o, m in d.execute(q + ' FROM edges WHERE view_gen = 0'):
            if k in USES and (names is None or last(b) in names or b.split('::')[0] in files or (f, l) in places):
                out[one.setdefault(a, a), one.setdefault(b, b), k, one.setdefault(f, f) or '', l or 0] = (o or 'guess', m if names is not None else None)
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
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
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


RANK = {'speculative': 1, 'text_matched': 2, 'guess': 2.5, 'ast_inferred': 3, 'ast_resolved': 4, 'lsp_dispatch': 5, 'lsp_resolved': 6}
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


class Names(Project):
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
        self.others = {}
        for b, what, _ in self.chosen:
            file = nodes[b][2]
            self.same = getattr(self, 'same', {})
            self.same[b] = [x for x in nodes if nodes[x][2] == file and nodes[x][1] == nodes[b][1] and x != b and nodes[x][0] in ('method', 'function')]
            self.others[b] = [x for x in sorted(rows, key=lambda x: (-len(rows[x]), x)) if nodes[x][2] == file and x != b][:5]
            say(f'CHOSEN {self.language} | {self.name} | {what} | {plain(b)} | {len(rows[b])} calls from other files | the name is declared in {len(declared[nodes[b][1]])} files | also asked: {", ".join(x.split("::")[-1] + " " + str(len(rows[x])) for x in self.others[b])}')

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
        keys = [(v, case) for case in CASES for v in self.versions]
        with concurrent.futures.ThreadPoolExecutor(4) as pool:
            list(pool.map(begin, keys + [(v, 'new') for v in self.versions]))
        c = sqlite3.connect(f'{ds[NEW, "renamed"].store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        spans = {i: (a, b) for i, a, b in c.execute("SELECT id, start_line, end_line FROM nodes WHERE view_gen = 0 AND kind IN ('method', 'function')") if a and b}
        c.close()
        self.pick(spans)
        if not self.chosen:
            raise RuntimeError('no function chosen')
        asked, stored, notes, spots, full, ids_after, sums, up, begun = {}, {}, collections.defaultdict(list), {}, {}, {}, C(), {}, {}

        def work(key):
            v, case = key
            d = ds[key]
            begun[key] = {site(q): q[1] for q in d.read() if q[2] == 'calls' and not is_open(q[1])}
            up[key, None, 'before'] = certain(d, ds[v, 'new'])
            for b, what, (at, cut, word) in self.chosen:
                name, file = self.known[NEW][b][1:]
                ids, whole = [b, *self.others[b]], (self.files / plain(file)).read_bytes()
                text = whole.decode('utf-8', 'surrogateescape')
                other = name + ('_renamed' if '_' in name or self.language in ('python', 'rust', 'ruby') else 'Renamed')
                changed = text[:at] + other + text[at + len(name):] if case == 'renamed' else text[:cut] + text[cut + len(word):]
                spots[key, b, 'before'], full[key, b, 'before'] = self.places(d, file), {q for q in d.read() if q[1].split('::')[0] == file and q[3] != file}
                at_ = {(q[0], q[2], q[3], q[4]) for q in full[key, b, 'before']}
                asked[key, b, 'before'], stored[key, b, 'before'] = d.ask(ids), d.read({name, *(re.sub(r'_L[0-9]+$', '', last(x)) for x in self.others[b])}, {file})
                for step, data in (('changed', changed.encode('utf-8', 'surrogateescape')), ('back', whole)):
                    since = time.time()
                    d.save({plain(file): data})
                    refused, looked, dropped, longest = d.limit(since)
                    notes[key, b].append(f'{step}: looked at {looked}, refused {"; ".join(refused) or "no"}, longest pass {longest:.1f} s')
                    if step == 'changed' and case == 'renamed':
                        fresh = Daemon(self.root / f'{v}-{case}-new', self.versions[v], next(ports), d.repo)
                        up[key, b, 'with the other name'] = certain(d, fresh)
                        fresh.stop()
                    if step == 'back':
                        up[key, b, 'after the way back'] = certain(d, ds[v, 'new'])
                    if step == 'changed':
                        there = d.nodes()
                        spots[key, b, 'changed'] = self.places(d, file)
                        notes[key, b].append(f'then {"not " if b not in there else ""}there, {sum(i in there for i in self.others[b])} of {len(self.others[b])} others there')
                spots[key, b, 'after'], full[key, b, 'after'], ids_after[key, b] = self.places(d, file), {q for q in d.read() if (q[0], q[2], q[3], q[4]) in at_}, {i for i in d.nodes() if i.split('::')[0] == file}
                asked[key, b, 'after'], stored[key, b, 'after'] = d.ask(ids), d.read({name, *(re.sub(r'_L[0-9]+$', '', last(x)) for x in self.others[b])}, {file})
        with concurrent.futures.ThreadPoolExecutor(4) as pool:
            list(pool.map(work, keys))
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
                if below:
                    bad.append(f'{name} {len(got[OLD])} -> {len(got[NEW])}')
                say(f'NAME {head} | right in both new indexes {len(want)} | ' + ' | '.join(line) + (' | BELOW 90 %' if below else ''))
                for i, x in enumerate(self.others[b], 1):
                    w = set.intersection(*(outside(asked[(v, case), b, 'before'][i][0]) for v in self.versions))
                    n = [len(outside(asked[(v, case), b, 'after'][i][0]) & w) for v in self.versions]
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
            say(f'RESULT {self.language} | {self.name} | {case} | right of {total["want"]}: {OLD} {old}, {NEW} {new} | others in these files, right of {total["want others"]}: {a}, {z} | ' + ('BAD below 90 %: ' + '; '.join(bad) if bad else 'ok'))
        for case in CASES:
            say(f'RULE {self.language} | {self.name} | {case} | ' + ' | '.join(f'{v}: links from other files lost {sums[case, v, "lost"]}, would come back because the target has the same ID again {sums[case, v, "same"]}, IDs that moved after the way back {sums[case, v, "moved"]}, IDs that meant another function in between {sums[case, v, "between"]}' for v in self.versions))
        for case in CASES:
            for v in self.versions:
                x = up[(v, case), None, 'before']
                (x[0] or x[2]) and say(f'   two new indexes of {self.name}, {v}: {len(x[0])} calls differ, {len(x[2])} are shown more')
            for state in ('with the other name', 'after the way back'):
                for b, what, _ in self.chosen:
                    if ((NEW, case), b, state) not in up:
                        continue
                    for v in self.versions:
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
                for v in self.versions:
                    n = lambda a: sums[case, state, v, a]
                    if case == 'renamed' or state == 'after the way back':
                        say(f'CERTAIN {self.language} | {self.name} | {case} | {state} | {v}: higher certainty {n("higher")}, another target {n("other")}, shown more {n("shown")} ({n("both")} where the other version is wrong too) | with the old target and certainty again: {n("left")}, shown {n("left shown")}')
        for d in ds.values():
            d.stop()


CASES = ('renamed', 'half-finished')
OVERLOADED = 'first of several of that name in its file'
CONTROL = {'ratatui': ('render_widget',)}
if __name__ == '__main__':
    root, versions, BEGIN, RUNNING = P(sys.argv[1]).resolve(), dict(v.split('=', 1) for v in sys.argv[2].split(',')), float(os.environ.get('START') or time.time()), []
    OLD, NEW = versions
    GO = {k: subprocess.run(['go', 'env', k], capture_output=True, text=True).stdout.strip() for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH')} if shutil.which('go') else {}
    ports, bad = iter(range(7710 + os.getpid() % 90 * 300, 7990 + os.getpid() % 90 * 300, 3)), []
    for n, place in enumerate(sys.argv[3:]):
        language, rest = place.split('=', 1)
        name, files = rest.split('@', 1)
        if n and time.time() - BEGIN > float(os.environ.get('LAST', '75')) * 60:
            say(f'not done, no time left: {language} {name}')
            bad.append(name)
            continue
        say(f'######## {language}: {name}, {sum(1 for _ in P(files).rglob("*"))} files, after {(time.time() - BEGIN) / 60:.1f} min')
        p = Names(language, name.split('/')[-1], P(files), root / f'p{n}', versions)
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
cat > "$work/traps.py" <<'PY'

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
        q = f"SELECT {text('symbol_ids', 'from_key')}, {text('symbol_ids', 'to_key')}, kind, {text('edge_paths', 'file_key')}, line, origin, meta" if keys else 'SELECT from_id, to_id, kind, file_path, line, origin, meta'
        out, one = {}, {}
        for a, b, k, f, l, o, m in d.execute(q + ' FROM edges WHERE view_gen = 0'):
            if k in USES and (names is None or last(b) in names or b.split('::')[0] in files or (f, l) in places):
                out[one.setdefault(a, a), one.setdefault(b, b), k, one.setdefault(f, f) or '', l or 0] = (o or 'guess', m if names is not None else None)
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
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
        try:
            self.p.wait(60)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.log.close()
        shutil.rmtree(self.root, ignore_errors=True)


# one file per language with a class and a function; the second one is the same with the words One/one exchanged for Two/two, and so is the calling file when it means something else
ONE = {
    'rust': ('src/one.rs', 'pub struct OneRs;\n\nimpl OneRs {\n    pub fn turn_rs(&self) -> i32 {\n        1\n    }\n}\n\npub fn make_rs() -> i32 {\n    2\n}\n',
             'src/user.rs', 'use crate::one::make_rs;\nuse crate::one::OneRs;\n\npub fn use_value(x: &OneRs) -> i32 {\n    x.turn_rs()\n}\n\npub fn use_free() -> i32 {\n    make_rs()\n}\n'),
    'go': ('one/one.go', 'package one\n\ntype OneGo struct{}\n\nfunc (o *OneGo) TurnGo() int {\n\treturn 1\n}\n\nfunc MakeGo() int {\n\treturn 2\n}\n',
           'user/user.go', 'package user\n\nimport "example.test/m/one"\n\nfunc UseValue(x *one.OneGo) int {\n\treturn x.TurnGo()\n}\n\nfunc UseFree() int {\n\treturn one.MakeGo()\n}\n'),
    'python': ('py/one.py', 'class OnePy:\n    def turn_py(self):\n        return 1\n\n\ndef make_py():\n    return 2\n',
               'py/user.py', 'from .one import OnePy, make_py\n\n\ndef use_value(x: OnePy):\n    return x.turn_py()\n\n\ndef use_free():\n    return make_py()\n'),
    'typescript': ('ts/one.ts', 'export class OneTs {\n  turnTs(): number {\n    return 1\n  }\n}\n\nexport function makeTs(): number {\n  return 2\n}\n',
                   'ts/user.ts', "import { OneTs, makeTs } from './one'\n\nexport function useValue(x: OneTs): number {\n  return x.turnTs()\n}\n\nexport function useFree(): number {\n  return makeTs()\n}\n"),
    'java': ('java/demo/one/OneJava.java', 'package demo.one;\n\npublic class OneJava {\n    public int turnJava() {\n        return 1;\n    }\n\n    public static int makeJava() {\n        return 2;\n    }\n}\n',
             'java/demo/user/UserJava.java', 'package demo.user;\n\nimport demo.one.OneJava;\n\npublic class UserJava {\n    public int useValue(OneJava x) {\n        return x.turnJava();\n    }\n\n    public int useFree() {\n        return OneJava.makeJava();\n    }\n}\n'),
    'kotlin': ('kt/demo/one/OneKt.kt', 'package demo.one\n\nclass OneKt {\n    fun turnKt(): Int {\n        return 1\n    }\n}\n\nfun makeKt(): Int {\n    return 2\n}\n',
               'kt/demo/user/UserKt.kt', 'package demo.user\n\nimport demo.one.OneKt\nimport demo.one.makeKt\n\nclass UserKt {\n    fun useValue(x: OneKt): Int {\n        return x.turnKt()\n    }\n\n    fun useFree(): Int {\n        return makeKt()\n    }\n}\n'),
    'csharp': ('cs/OneCs.cs', 'namespace Demo.One\n{\n    public class OneCs\n    {\n        public int TurnCs()\n        {\n            return 1;\n        }\n\n        public static int MakeCs()\n        {\n            return 2;\n        }\n    }\n}\n',
               'cs/UserCs.cs', 'using Demo.One;\n\nnamespace Demo.User\n{\n    public class UserCs\n    {\n        public int UseValue(OneCs x)\n        {\n            return x.TurnCs();\n        }\n\n        public int UseFree()\n        {\n            return OneCs.MakeCs();\n        }\n    }\n}\n'),
    'php': ('php/One/OnePhp.php', '<?php\n\nnamespace Demo\\One;\n\nclass OnePhp\n{\n    public function turnPhp(): int\n    {\n        return 1;\n    }\n\n    public static function makePhp(): int\n    {\n        return 2;\n    }\n}\n',
            'php/User/UserPhp.php', '<?php\n\nnamespace Demo\\User;\n\nuse Demo\\One\\OnePhp;\n\nclass UserPhp\n{\n    public function useValue(OnePhp $x): int\n    {\n        return $x->turnPhp();\n    }\n\n    public function useFree(): int\n    {\n        return OnePhp::makePhp();\n    }\n}\n'),
    'ruby': ('rb/one.rb', 'class OneRb\n  def turn_rb\n    1\n  end\n\n  def self.make_rb\n    2\n  end\nend\n',
             'rb/user.rb', "require_relative 'one'\n\nclass UserRb\n  def use_value\n    x = OneRb.new\n    x.turn_rb\n  end\n\n  def use_free\n    OneRb.make_rb\n  end\nend\n"),
    'cpp': ('cpp/one.h', '#pragma once\n\nnamespace one {\n\nclass OneCpp {\n public:\n  int turnCpp() {\n    return 1;\n  }\n};\n\ninline int makeCpp() {\n  return 2;\n}\n\n}  // namespace one\n',
            'cpp/user.cpp', '#include "one.h"\n\nint useValue(one::OneCpp& x) {\n  return x.turnCpp();\n}\n\nint useFree() {\n  return one::makeCpp();\n}\n'),
    'scala': ('sc/demo/one/OneSc.scala', 'package demo.one\n\nclass OneSc {\n  def turnSc(): Int = {\n    1\n  }\n}\n\nobject OneSc {\n  def makeSc(): Int = {\n    2\n  }\n}\n',
              'sc/demo/user/UserSc.scala', 'package demo.user\n\nimport demo.one.OneSc\n\nclass UserSc {\n  def useValue(x: OneSc): Int = {\n    x.turnSc()\n  }\n\n  def useFree(): Int = {\n    OneSc.makeSc()\n  }\n}\n'),
    'swift': ('Sources/M/OneSwift.swift', 'public class OneSwift {\n    public func turnSwift() -> Int {\n        return 1\n    }\n\n    public static func makeSwift() -> Int {\n        return 2\n    }\n}\n',
              'Sources/M/UserSwift.swift', 'public class UserSwift {\n    public func useValue(x: OneSwift) -> Int {\n        return x.turnSwift()\n    }\n\n    public func useFree() -> Int {\n        return OneSwift.makeSwift()\n    }\n}\n'),
    'dart': ('lib/one.dart', 'class OneDart {\n  int turnDart() {\n    return 1;\n  }\n}\n\nint makeDart() {\n  return 2;\n}\n',
             'lib/user.dart', "import 'one.dart';\n\nint useValue(OneDart x) {\n  return x.turnDart();\n}\n\nint useFree() {\n  return makeDart();\n}\n"),
}
EXTRA = {'Cargo.toml': '[package]\nname = "m"\nversion = "0.1.0"\nedition = "2021"\n', 'src/lib.rs': 'pub mod keep;\npub mod one;\npub mod two;\npub mod user;\n', 'go.mod': 'module example.test/m\n\ngo 1.21\n',
         'py/__init__.py': '', 'package.json': '{"name": "m", "version": "1.0.0"}\n', 'pubspec.yaml': 'name: m\nenvironment:\n  sdk: ">=3.0.0 <4.0.0"\n',
         'Package.swift': '// swift-tools-version:5.5\nimport PackageDescription\n\nlet package = Package(name: "m", targets: [.target(name: "M")])\n'}
swap = lambda text: text.replace('One', 'Two').replace('one', 'two')
# overloads: {language: (file, first line, the lines for int, text, double, boolean, any, last lines, calling file with @ for the argument)}
OVER = {
    'java': ('java/demo/over/OverJava.java', 'package demo.over;\n\npublic class OverJava {\n', '    public int pickJava({0} a) {{ return {1}; }}\n', ('int', 'String', 'double', 'boolean', 'Object'), '}\n',
             'java/demo/over/CallJava.java', 'package demo.over;\n\npublic class CallJava {\n    public int number(OverJava x) {\n        return x.pickJava(1);\n    }\n\n    public int text(OverJava x) {\n        return x.pickJava("x");\n    }\n\n    public int real(OverJava x) {\n        return x.pickJava(1.5);\n    }\n}\n'),
    'kotlin': ('kt/demo/over/OverKt.kt', 'package demo.over\n\nclass OverKt {\n', '    fun pickKt(a: {0}): Int {{ return {1} }}\n', ('Int', 'String', 'Double', 'Boolean', 'Any'), '}\n',
               'kt/demo/over/CallKt.kt', 'package demo.over\n\nclass CallKt {\n    fun number(x: OverKt): Int {\n        return x.pickKt(1)\n    }\n\n    fun text(x: OverKt): Int {\n        return x.pickKt("x")\n    }\n\n    fun real(x: OverKt): Int {\n        return x.pickKt(1.5)\n    }\n}\n'),
    'csharp': ('cs/OverCs.cs', 'namespace Demo.Over\n{\n    public class OverCs\n    {\n', '        public int PickCs({0} a) {{ return {1}; }}\n', ('int', 'string', 'double', 'bool', 'object'), '    }\n}\n',
               'cs/CallCs.cs', 'namespace Demo.Over\n{\n    public class CallCs\n    {\n        public int Number(OverCs x)\n        {\n            return x.PickCs(1);\n        }\n\n        public int Text(OverCs x)\n        {\n            return x.PickCs("x");\n        }\n\n        public int Real(OverCs x)\n        {\n            return x.PickCs(1.5);\n        }\n    }\n}\n'),
    'swift': ('Sources/M/OverSwift.swift', 'public class OverSwift {\n', '    public func pickSwift(_ a: {0}) -> Int {{ return {1} }}\n', ('Int', 'String', 'Double', 'Bool', 'Any'), '}\n',
              'Sources/M/CallSwift.swift', 'public class CallSwift {\n    public func number(x: OverSwift) -> Int {\n        return x.pickSwift(1)\n    }\n\n    public func text(x: OverSwift) -> Int {\n        return x.pickSwift("x")\n    }\n\n    public func real(x: OverSwift) -> Int {\n        return x.pickSwift(1.5)\n    }\n}\n'),
    'cpp': ('cpp/over.h', '#pragma once\n#include <string>\n\nclass OverCpp {\n public:\n', '  int pickCpp({0} a) {{ return {1}; }}\n', ('int', 'const char*', 'double', 'bool', 'std::string'), '};\n',
            'cpp/call.cpp', '#include "over.h"\n\nint number(OverCpp& x) {\n  return x.pickCpp(1);\n}\n\nint text(OverCpp& x) {\n  return x.pickCpp("x");\n}\n\nint real(OverCpp& x) {\n  return x.pickCpp(1.5);\n}\n'),
    'scala': ('sc/demo/over/OverSc.scala', 'package demo.over\n\nclass OverSc {\n', '  def pickSc(a: {0}): Int = {{ {1} }}\n', ('Int', 'String', 'Double', 'Boolean', 'Any'), '}\n',
              'sc/demo/over/CallSc.scala', 'package demo.over\n\nclass CallSc {\n  def number(x: OverSc): Int = {\n    x.pickSc(1)\n  }\n\n  def text(x: OverSc): Int = {\n    x.pickSc("x")\n  }\n\n  def real(x: OverSc): Int = {\n    x.pickSc(1.5)\n  }\n}\n'),
}
# which overload stands in which line; - is an empty line. Before, the saves, and after the last one the right overload for the calls with a number, a text and a real number
WAYS = {'text removed, then another one in its line': (('0', '1', '2'), [('0', '-', '2'), ('0', '3', '2', '4')], (0, 4, 2)),
        'text exchanged for another one in one save': (('0', '1', '2'), [('0', '3', '2', '4')], (0, 4, 2)),
        'first one removed, then added at the end': (('0', '1', '2'), [('-', '1', '2'), ('-', '1', '2', '0')], (0, 1, 2)),
        'text removed and put back': (('0', '1', '2'), [('0', '-', '2'), ('0', '1', '2')], (0, 1, 2))}


def over(language, order):
    first, line, types, end = OVER[language][1:5]
    return (first + ''.join('\n' if x == '-' else line.format(types[int(x)], int(x) + 1) for x in order) + end).encode()


def calls_in(d, file):
    """{(calling function, called name): [(target, certainty, marks)]}"""
    out = collections.defaultdict(list)
    for (a, b, k, f, l), (o, m) in d.read(set(), {'-'}, d.lines_of(file)).items():
        if k == 'calls' and f == 'repo/' + file:
            out[a.split('::')[-1].split('.')[-1], re.sub(r'_L[0-9]+$', '', last(b))].append((b, o, m))
    return out


class Trap(Daemon):
    def lines_of(self, file):
        return {('repo/' + file, n) for n in range(1, 60)}

    def kinds(self, file):
        """{ID: the line of the source where it stands}"""
        c = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        text = (self.repo / file).read_text().split('\n')
        out = {i: text[n - 1].strip() if 0 < n <= len(text) else '?' for i, n in c.execute("SELECT id, start_line FROM nodes WHERE view_gen = 0 AND file_path = ? AND kind IN ('method', 'function')", ('repo/' + file,))}
        c.close()
        return out


def base(root):
    files = dict(EXTRA)
    for lang, (one, text, user, uses) in ONE.items():
        files[one], files[swap(one)], files[user] = text, swap(text), uses
        files[keep_of(user)] = re.sub('[Uu]ser(?=Java|Kt|Cs|Php|Rb|Sc|Swift)', lambda m: 'Keep' if m[0][0] == 'U' else 'keep', uses).replace('package user', 'package keep').replace('Demo.User', 'Demo.Keep').replace('Demo\\User', 'Demo\\Keep').replace('demo.user', 'demo.keep')
        if lang in ('cpp',):
            files[keep_of(user)] = files[keep_of(user)].replace('useValue', 'keepValue').replace('useFree', 'keepFree')
    for lang, x in OVER.items():
        files[x[0]], files[x[5]] = over(lang, '012').decode(), x[6]
    for f, text in files.items():
        (root / f).parent.mkdir(parents=True, exist_ok=True)
        (root / f).write_text(text)


keep_of = lambda user: user.replace('User', 'Keep').replace('user', 'keep')


def show(found, of):
    """where the calls lead, in short"""
    return ' + '.join(sorted(('open' + (' (remembers ' + plain(marks(m).get('restub_prev_to', '')).split('::')[-1] + ')' if m and marks(m).get('restub_prev_to') else '') if is_open(b) else plain(b).split('::')[0].split('/')[-1] + '::' + b.split('::')[-1] + ('' if not of else f' = {of.get(b, "NOT THERE")[:46]}')) + f' [{o}]' for b, o, m in found)) or 'no row'


def trap(v, port, root, tree, out):
    d = Trap(root / v, versions[v], port, tree)
    try:
        for lang, (one, text, user, uses) in ONE.items():
            back = re.sub(r'\b([Tt]urn_?\w+|[Mm]ake_?\w+)(?=\()', lambda m: m[1] + ('_renamed' if '_' in m[1] else 'Renamed'), text)
            out[v, lang, 'before'] = calls_in(d, user), calls_in(d, keep_of(user))
            d.save({one: back.encode()})
            d.save({user: swap(uses).encode()})
            out[v, lang, 'between'] = calls_in(d, user), calls_in(d, keep_of(user))
            d.save({one: text.encode()})
            out[v, lang, 'after'] = calls_in(d, user), calls_in(d, keep_of(user))
        for lang, x in OVER.items():
            for way, (start, saves, right) in WAYS.items():
                d.save({x[0]: over(lang, start)})
                d.save({x[5]: x[6].encode() + b'\n'})    # the calling file is read again, so that every way starts with the links of a save
                d.save({x[5]: x[6].encode()})
                out[v, lang, way, 'before'] = calls_in(d, x[5]), d.kinds(x[0])
                for s in saves:
                    d.save({x[0]: over(lang, s)})
                out[v, lang, way, 'after'] = calls_in(d, x[5]), d.kinds(x[0])
                fresh = Trap(root / f'{v}-n', versions[v], port + 1, d.repo)
                out[v, lang, way, 'new'] = calls_in(fresh, x[5]), fresh.kinds(x[0])
                fresh.stop()
        for lang, (one, text, user, uses) in ONE.items():
            pass
        fresh = Trap(root / f'{v}-n', versions[v], port + 1, d.repo)
        for lang, (one, text, user, uses) in ONE.items():
            out[v, lang, 'new'] = calls_in(fresh, user), calls_in(fresh, keep_of(user))
        fresh.stop()
    finally:
        d.stop()


if __name__ == '__main__':
    BEGIN, bad = float(os.environ.get('START', time.time())), []
    root = P(sys.argv[1]).resolve()
    versions = dict(x.split('=', 1) for x in sys.argv[2].split(','))
    OLD, NEW = list(versions)[0], list(versions)[-1]
    RUNNING, GO, out = [], {}, {}
    if os.environ.get('ONLY'):
        ONE, OVER = ({k: x for k, x in t.items() if k in os.environ['ONLY'].split(',')} for t in (ONE, OVER))
    root.mkdir(parents=True)
    base(root / 'tree')
    start = 7710 + os.getpid() % 90 * 300
    with concurrent.futures.ThreadPoolExecutor(3) as pool:
        for v, job in [(v, pool.submit(trap, v, start + 5 * n, root, root / 'tree', out)) for n, v in enumerate(versions)]:
            try:
                job.result()
            except Exception:
                bad.append(v)
                say(f'RESULT BAD {v}: ' + traceback.format_exc()[-1500:])
    n = C()
    for lang, (one, text, user, uses) in ONE.items():
        for v in versions:
            if (v, lang, 'new') not in out:
                continue
            for i, (who, right) in enumerate((('the changed file', swap(one)), ('the unchanged file', one))):
                for key in sorted(out[v, lang, 'before'][i].keys() | out[v, lang, 'after'][i].keys()):
                    if not re.match('(?i)turn_|make_|turn[A-Z]|make[A-Z]', key[1]):
                        continue
                    now, new = out[v, lang, 'after'][i].get(key, []), out[v, lang, 'new'][i].get(key, [])
                    good = any(b.startswith(f'repo/{right}::') for b, o, m in now)
                    wrong = [b for b, o, m in now if not is_open(b) and not b.startswith(f'repo/{right}::')]
                    say(f'RENAMED {lang} | {who} | {key[0]} calls {key[1]} | {v}: {"WRONG" if wrong else "right" if good else "open"} | before {show(out[v, lang, "before"][i].get(key, []), {})} | between {show(out[v, lang, "between"][i].get(key, []), {})} | now {show(now, {})} | new index {show(new, {})}')
                    n[v, who, 'wrong' if wrong else 'right' if good else 'open'] += 1
                    n[v, who, 'new index right'] += any(b.startswith(f'repo/{right}::') for b, o, m in new)
    for lang, x in OVER.items():
        for way, (start_, saves, right) in WAYS.items():
            for v in versions:
                if (v, lang, way, 'new') not in out:
                    continue
                for who, r in zip(('number', 'text', 'real'), right):
                    line = x[2].format(x[3][r], r + 1).strip()
                    get = lambda s: [y for (a, b), y in out[v, lang, way, s][0].items() if a.lower() == who and 'pick' in b.lower()]
                    now, new, was = (sum(get(s), []) for s in ('after', 'new', 'before'))
                    of, nof, wof = (out[v, lang, way, s][1] for s in ('after', 'new', 'before'))
                    good = any(of.get(b) == line for b, o, m in now)
                    wrong = [b for b, o, m in now if not is_open(b) and of.get(b) != line]
                    new_good = any(nof.get(b) == line for b, o, m in new)
                    new_wrong = any(not is_open(b) and nof.get(b) != line for b, o, m in new)
                    word = 'WRONG' if wrong else 'right' if good else 'open'
                    say(f'OVERLOADS {lang} | {way} | call with a {who} | {v}: {word}, new index {"WRONG" if new_wrong else "right" if new_good else "open"} | before {show(was, wof)} | now {show(now, of)} | new index {show(new, nof)}')
                    n[v, way, word] += 1
                    n[v, way, 'wrong here, not in the new index'] += bool(wrong) and not new_wrong
    for v in versions:
        for who in ('the changed file', 'the unchanged file', *WAYS):
            say(f'SUM {v} | {who} | right {n[v, who, "right"]}, open {n[v, who, "open"]}, WRONG {n[v, who, "wrong"] + n[v, who, "WRONG"]}' + (f' | wrong here but not in the new index {n[v, who, "wrong here, not in the new index"]}' if who in WAYS else f' | right in the new index {n[v, who, "new index right"]}'))
    a = n[NEW, 'the changed file', 'wrong']
    more = sum(n[NEW, w, 'wrong here, not in the new index'] for w in WAYS)
    say(f'RESULT calls that went back to the old function although the calling file means another one: {a} -> ' + ('ok' if a == 0 else 'BAD'))
    say(f'RESULT calls at a wrong overload that the new index links otherwise: {OLD} {sum(n[OLD, w, "wrong here, not in the new index"] for w in WAYS)}, {NEW} {more} -> ' + ('ok' if more == 0 else 'BAD'))
    for x in RUNNING:
        x.poll() is None and x.kill()
    say(f'RESULT {"BAD not complete: " + str(bad) if bad else "complete"} after {(time.time() - BEGIN) / 60:.1f} min')
    sys.exit(bool(bad))
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$work/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }; done
(cd "$work/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
mkdir -p "$work/old" && tar -xzf "$work/dl/gortex_linux_amd64.tar.gz" -C "$work/old" && cp "$(find "$work/old" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || { echo "RESULT BAD no program"; exit 1; }
git worktree prune; git worktree add -q --detach "$work/src" "$new" && (cd "$work/src" && go build -trimpath -o "$work/gortex-$new" ./cmd/gortex) || { echo "RESULT BAD build"; exit 1; }
versions="v0.64.14=$work/gortex-v0.64.14,tested=$work/gortex-$new"
if [ "$PART" = 2 ]; then
  base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c
  git worktree add -q --detach "$work/base" "$base" && (cd "$work/base" && go build -trimpath -o "$work/gortex-base" ./cmd/gortex) || { echo "RESULT BAD build of $base"; exit 1; }
  ONLY=rust QUIET=6 python3 -I -u "$work/traps.py" "$work/t" "v0.64.14=$work/gortex-v0.64.14,c24e58779=$work/gortex-base,tested=$work/gortex-$new" 2>&1; exit
fi
args=(); n=0
for p in $projects; do
  n=$((n + 1)); language=${p%%=*}; rest=${p#*=}; name=${rest%@*}; commit=${rest#*@}; files="$work/f$n"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD && [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no files of $name"; exit 1; }
  rm -rf "$files/.git"; find "$files" -type l -delete
  [ "$language" = go ] && (cd "$files" && go mod download 2>&1 | tail -2)
  args+=("$language=$name@$files")
done
QUIET=6 python3 -I -u "$work/names.py" "$work/r" "$versions" "${args[@]}" 2>&1
