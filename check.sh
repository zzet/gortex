#!/bin/bash
# The limit of waiting references that one pass looks at goes from 16,384 to 65,536. What does that cost an ordinary edit, and what does it bring a start after a change?
# Compared: the commit before the one under test and the commit under test, the same edits in both, one after the other, the first one changes from edit to edit.
# Parts 1 to 4: at least 10 edits in the bodies of functions per file, no declaration changes, in the named file and in the file whose names have the most waiting references.
#   The daemon answers an edit when all its links are ready (edit.ack: full). Printed for each file: median and slowest of the reply, of the longest pass and of the processor time.
# Part 5: the project changes while the daemon is off (one body, two files with another name, and back), three times each: time until the last work, right, missing and wrong links into the files against a new index.
# Part 6: two much used files get another name by a branch switch, there and back, and 0.5 to 10 seconds later a small edit in another file: until it's confirmed, until its new link is in the store, how long nobody could write.
# Rule, written down before the data: a median of the reply above 1.05 times, fewer right links or more wrong ones after a start get a line REPORT. That isn't a verdict.
set -uo pipefail
START=$(date +%s); export START
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work"
new=$(git rev-parse HEAD^); echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
case "${PART:?}" in
  1) how=bodies project="rust=clap-rs/clap@54fac10c7b2287eed9eff478105f86dc69aaf0a4" wanted=clap_builder/src/builder/arg.rs ;;
  2) how=bodies project="java=apache/commons-lang@9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2" wanted=src/main/java/org/apache/commons/lang3/ArrayUtils.java ;;
  3) how=bodies project="go=caddyserver/caddy@0d98caea58f794f88e709b1bef2880996a471bca" wanted= ;;
  4) how=bodies project="python=sqlalchemy/sqlalchemy@ee6b3f96209770b7f491e0d87604255829d666c9" wanted=lib/sqlalchemy/orm/query.py ;;
  5) how=starts project="java=apache/commons-lang@9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2" wanted= ;;
  6) how=second project="java=apache/commons-lang@9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2" wanted= ;;
  *) echo "RESULT BAD no such part"; exit 2 ;;
esac
cat > "$work/edits.py" <<'PY'

"""Two much used files get another name. Does find_usages still list the callers of their methods?"""
import collections, concurrent.futures, functools, json, os, pathlib, random, re, shutil, sqlite3, statistics, subprocess, sys, threading, time, traceback, urllib.request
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
        if root in FULL and how != 'second':   # an edit is answered when all its links are ready
            (home / 'gortex').mkdir()
            (home / 'gortex/config.yaml').write_text('edit:\n  ack: full\n')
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
            if not is_open(b) and b in nodes and nodes[b][2] in self.old and f not in self.old and '::' in b:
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
        for v in list(self.versions)[1:]:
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
        say(f'LOST {head} | {v} | right in {OLD}, not in {v}: {len(gone)} | by kind and form: {dict(C((r[2], form(r)) for r in gone).most_common(8))} | now: {dict(C(state_of(r) for r in gone).most_common(5))}')
        if v == NEW:
            for r in random.Random(11).sample(sorted(gone), min(10, len(gone))):
                say(f'   {r[2]}, {form(r)}, {state_of(r)}: {plain(r[3])}:{r[4]} | {self.near(r[3], r[4], last(r[1]))[:120]} | {plain(r[1])} [new index {self.stored[truth, v][r][0]}, {OLD} {self.stored[state, OLD][r][0]}] | now there: {what_is_there(r)[:330]}')


STATEMENT = {'rust': 'let _edit{0} = {0};', 'java': 'int edit{0} = {0};', 'go': '_ = {0}', 'python': 'edit{0} = {0}'}


class Edited(Daemon):
    """a daemon that answers an edit when all its links are ready, and that can be stopped and started again"""

    def __init__(self, root, binary, port, tree):
        self.port = port
        FULL.append(root)
        super().__init__(root, binary, port, tree)

    def halt(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
        self.p.wait(120)

    def run(self):
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{self.port}'], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        RUNNING.append(self.p)
        self.wait(lambda: urllib.request.urlopen(f'http://127.0.0.1:{self.port}/v1/health', timeout=5).status == 200, 'the daemon did not answer', 900)

    def put(self, files):
        for f, data in files.items():
            (self.repo / f).unlink(missing_ok=True) if data is None else (self.repo / f).write_bytes(data)

    def edit(self, file, old, new):
        r = subprocess.run([self.binary, 'call', 'edit_file', '--json', json.dumps({'path': 'repo/' + file, 'old_string': old, 'new_string': new}), '--index', str(self.repo), '--format', 'json', '--quiet'],
                           cwd=self.repo, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
        return ' '.join((r.stdout + r.stderr).split())

    def lines(self, since, words):
        """lines of the log since then with these words"""
        out = set()
        for name in ('stdout.txt', 'daemon.log'):
            if (self.root / name).exists():
                for line in open(self.root / name, errors='replace'):
                    if words in line:
                        try:
                            if json.loads(line)['ts'] >= since:
                                out.add(line)
                        except (ValueError, KeyError, TypeError):
                            pass
        return out

    def links(self, target):
        """how many calls lead to it in the store"""
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        n = d.execute("SELECT count(*) FROM edges WHERE to_key = (SELECT key FROM symbol_ids WHERE text = ?) AND kind = 'calls' AND view_gen = 0", (target,)).fetchone()[0]
        d.close()
        return n

    def fact_files(self):
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        try:
            column = next(c[1] for c in d.execute('PRAGMA table_info(ref_facts)') if 'file' in c[1])
            return d.execute(f'SELECT count(DISTINCT {column}) FROM ref_facts').fetchone()[0]
        except (StopIteration, sqlite3.Error) as e:
            return f'unknown ({e})'
        finally:
            d.close()

    def bodies(self, file, language):
        """for each function with a body of a few lines the number of its first line in the body, counted from 0"""
        text = (self.repo / plain(file)).read_text().split('\n')
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
        spans = d.execute("SELECT start_line, end_line FROM nodes WHERE view_gen = 0 AND file_path = ? AND kind IN ('method', 'function')", (file,)).fetchall()
        d.close()
        out = set()
        for a, b in spans:
            if b - a < 3:
                continue
            for n in range(a - 1, b - 1):
                line = text[n].split('//')[0].rstrip()
                if (line.endswith(':') and line.lstrip().startswith(('def', ')', 'async')) if language == 'python' else line.endswith('{')):
                    nxt = text[n + 1].strip()
                    if n + 1 < b - 1 and nxt and not re.match(r'(super|this)\b|"""|[ru]?["\']|[})\]]', nxt) and not (language == 'rust' and 'fn ' not in ' '.join(text[a - 1:n + 1])):
                        out.add(n + 1)
                    break
        return sorted(out)


def begin(p, versions, ports):
    ds = {}
    for v in versions:
        ds[v] = Edited(p.root / v, versions[v], next(ports), p.files)
        p.first[v], p.known[v] = ds[v].read(), ds[v].nodes()
        say(f'  {p.name} {v}: new index with {len(p.first[v])} links after {(time.time() - BEGIN) / 60:.1f} min')
    return ds


def bodies(p, versions, wanted, ports):
    """ordinary edits in the bodies of functions, no declaration changes: the same edits in both versions, one after the other, the order changes"""
    ds = begin(p, versions, ports)
    names, waiting = collections.defaultdict(set), C(last(r[1]) for r in p.first[NEW] if is_open(r[1]))
    for i, (k, n, f) in p.known[NEW].items():
        if f and '::' in i:
            names[f].add(n)
    rows = {f: sum(waiting[n] for n in s) for f, s in names.items() if f.endswith(ENDINGS[p.language]) and not SKIP.search(plain(f))}
    top = sorted(rows, key=lambda f: (-rows[f], f))
    say(f'WAITING {p.name} | files whose names have the most open links: ' + ', '.join(f'{plain(f)} {rows[f]}' for f in top[:5]) + f' | above 16,384: {sum(n > 16384 for n in rows.values())} of {len(rows)} files')
    files = list(dict.fromkeys(['repo/' + f for f in wanted] + top[:2]))[:2]
    took = collections.defaultdict(list)
    for f in files:
        places = ds[NEW].bodies(f, p.language)
        random.Random(5).shuffle(places)
        places = sorted(places[:COUNT], reverse=True)   # from the end to the start, so that the numbers of the lines above stay the same
        say(f'\n== {p.language} | {p.name} | {plain(f)} | {rows.get(f, 0)} open links with its names | {len(places)} edits')
        for n, line in enumerate(places):
            order = list(versions) if n % 2 == 0 else list(versions)[::-1]
            for v in order:
                d = ds[v]
                text = (d.repo / plain(f)).read_text().split('\n')
                new = re.match(r'\s*', text[line])[0] + STATEMENT[p.language].format(n)
                a = max(0, line - 6)
                old = '\n'.join(text[a:line + 1])
                used, since = d.used(), time.time()
                reply = d.edit(plain(f), old, '\n'.join(text[a:line] + [new, text[line]]))
                seconds = time.time() - since
                if (d.repo / plain(f)).read_text() != '\n'.join(text[:line] + [new] + text[line:]):
                    say(f'   edit {n + 1} is not in the file: {reply[:300]}')
                    break
                d.settle()
                refused, looked, dropped, longest = d.limit(since)
                took[f, v].append((seconds, longest, d.used() - used, looked, bool(refused)))
                n < 1 and say(f'   the reply: {reply[:260]}')
                say(f'EDIT {plain(f)} | {n + 1}, {"first" if v == order[0] else "second"} | {v}: reply after {seconds:.2f} s, longest pass {longest:.3f} s, processor {took[f, v][-1][2]:.2f} s | looked at {looked}, dropped {dropped}, refused {"; ".join(refused) or "no"}')
        a, b = (took[f, v] for v in versions)
        if len(a) != len(b) or len(a) < 10:
            say(f'RESULT BAD {p.name} | {plain(f)}: only {len(a)} and {len(b)} edits')
            continue
        middle, line = lambda x, i: statistics.median(t[i] for t in x), []
        for i, what in ((0, 'reply with all links ready'), (1, 'longest pass'), (2, 'processor time')):
            line.append(f'{what}: median {middle(a, i):.3f} -> {middle(b, i):.3f} s = {middle(b, i) / max(middle(a, i), .001):.2f} times, slowest {max(t[i] for t in a):.3f} -> {max(t[i] for t in b):.3f} s')
        pairs = [y[0] / x[0] for x, y in zip(a, b)]
        say(f'BODY {p.language} | {p.name} | {plain(f)} | {len(a)} edits | ' + ' | '.join(line) + f' | edit by edit: median {statistics.median(pairs):.2f} times, {sum(x > 1.05 for x in pairs)} of {len(pairs)} above 1.05 | looked at, median: {middle(a, 3):.0f} -> {middle(b, 3):.0f} | refused in {sum(t[4] for t in a)} -> {sum(t[4] for t in b)} edits')
        say(f'RESULT {p.name} | {plain(f)}: {middle(b, 0) / middle(a, 0):.2f} times in the median -> ' + ('ok' if middle(b, 0) <= 1.05 * middle(a, 0) else 'REPORT, above 1.05'))
    into = lambda rows: {r[:4] for r in rows if r[1].split('::')[0] in files and '::' in r[1] and r[3] not in files}
    for v in versions:
        a, b = into(p.first[v]), into(ds[v].read())
        say(f'LINKS {p.name} | {v} | links from other files into the edited files: {len(a)} before, {len(b)} after, lost {len(a - b)}, new {len(b - a)}')
        ds[v].stop()


def starts(p, versions, ports):
    """the project changes while the daemon is off: the body of a function, two files get another name, and back; three times"""
    ds = begin(p, versions, ports)
    truth = {'moved back': dict(p.first), 'moved': {}}
    p.choose()
    for v in versions:
        d = Daemon(p.root / f'{v}-n', versions[v], next(ports), p.root / 'moved')
        truth['moved'][v] = d.read()
        d.stop()
    moved = {**p.edits[1], **p.edits[0]}
    back = {**{f: None for f in p.edits[0]}, **{f: (p.files / f).read_bytes() for f in p.edits[1]}}
    outside = {*p.old, *p.new.values()}
    into = lambda rows, targets: {r[:4] for r in rows if r[1].split('::')[0] in targets and '::' in r[1] and r[3] not in outside}
    took = collections.defaultdict(list)
    for n in range(3):
        for step in ('the body of a function', 'moved', 'moved back'):
            for v in list(versions) if n % 2 == 0 else list(versions)[::-1]:
                d = ds[v]
                if step == 'the body of a function':
                    f, line = plain(p.old[1]), d.bodies(p.old[1], p.language)[3 + n]
                    text = (d.repo / f).read_text().split('\n')
                    change = {f: '\n'.join(text[:line] + [re.match(r'\s*', text[line])[0] + STATEMENT[p.language].format(n)] + text[line:]).encode()}
                else:
                    change = moved if step == 'moved' else back
                d.halt()
                d.put(change)
                since = time.time()
                d.run()
                answers = time.time() - since
                done = answers + d.settle()
                refused, looked, dropped, longest = d.limit(since)
                whole = d.lines(since, 'running the whole-graph pass')
                want, targets = truth['moved' if step == 'moved' else 'moved back'][v], {*p.new.values()} if step == 'moved' else {*p.old}
                if any('::' in r[1] and r[1].split('::')[0] in p.old for r in want) and step == 'moved':
                    targets |= {*p.old}
                a, b = into(want, targets), into(d.read(), targets)
                took[step, v].append((done, d.used(), len(a & b), len(a - b), len(b - a), bool(whole)))
                say(f'START {p.name} | {step} | {n + 1} | {v}: answers after {answers:.1f} s, last work after {done:.1f} s, processor {d.used():.1f} s | whole graph resolved: {"yes" if whole else "no"} | looked at {looked}, dropped {dropped}, refused {"; ".join(refused) or "no"} | links into the files: right {len(a & b)}, missing {len(a - b)}, wrong {len(b - a)}')
    for step in ('the body of a function', 'moved', 'moved back'):
        a, b = (took[step, v] for v in versions)
        middle = lambda x, i: statistics.median(t[i] for t in x)
        say(f'SUM {p.name} | start after: {step} | last work, median: {middle(a, 0):.1f} -> {middle(b, 0):.1f} s | processor {middle(a, 1):.1f} -> {middle(b, 1):.1f} s | whole graph {sum(t[5] for t in a)} -> {sum(t[5] for t in b)} of 3 | right {[t[2] for t in a]} -> {[t[2] for t in b]}, missing {[t[3] for t in a]} -> {[t[3] for t in b]}, wrong {[t[4] for t in a]} -> {[t[4] for t in b]}')
        say(f'RESULT {p.name} | start after: {step}: ' + ('ok, no fewer right links and no more wrong ones' if middle(b, 2) >= middle(a, 2) and middle(b, 4) <= middle(a, 4) else 'REPORT, fewer right links or more wrong ones'))
    for v in versions:
        ds[v].stop()


def second(p, versions, ports):
    """a large change, and while the daemon works on it an edit of another, small file: when is it confirmed, when is its new link there, how long can nobody write"""
    ds = begin(p, versions, ports)
    p.choose()
    nodes, seen = p.known[NEW], C(n for k, n, f in p.known[NEW].values() if k in ('method', 'function'))
    kinds = ('function',) if p.language in ('rust', 'python') else ('method', 'function')
    spots = []
    for f in sorted({f for k, n, f in nodes.values() if f and f.endswith(ENDINGS[p.language]) and not SKIP.search(plain(f)) and f not in p.old}):
        size = len((p.files / plain(f)).read_text(errors='replace').split('\n'))
        to = [i for i, (k, n, g) in nodes.items() if g == f and k in kinds and seen[n] == 1 and len(n) > 5]
        if 40 <= size <= 400 and to and ds[NEW].bodies(f, p.language):
            spots.append((f, to[0]))
    random.Random(3).shuffle(spots)
    waiting = {}

    def small(v, f, target, n, limit=600):
        """one edit that calls a function of the same file; (seconds until the reply, seconds until the link is in the store)"""
        d, name = ds[v], nodes[target][1]
        text = (d.repo / plain(f)).read_text().split('\n')
        line = d.bodies(f, p.language)[0]
        end = ';' if p.language != 'python' else ''
        new = re.match(r'\s*', text[line])[0] + f'{name}({n}){end}'
        have, since = d.links(target), time.time()
        reply = d.edit(plain(f), '\n'.join(text[max(0, line - 6):line + 1]), '\n'.join(text[max(0, line - 6):line] + [new, text[line]]))
        confirmed = time.time() - since
        if new not in (d.repo / plain(f)).read_text():
            raise RuntimeError('the edit is not in the file: ' + reply[:300])
        while time.time() - since < limit:
            if d.links(target) > have:
                return confirmed, time.time() - since
            time.sleep(.05)
        return confirmed, None

    for f, target in spots[:12]:
        tried = {v: small(v, f, target, 1, 20) for v in versions}
        say(f'  tried {plain(f)}, {target.split("::")[-1]}: ' + ', '.join(f'{v} confirmed {a:.2f} s, link {b and round(b, 2)} s' for v, (a, b) in tried.items()))
        if all(b for a, b in tried.values()):
            break
    else:
        raise RuntimeError('no small file whose new call gets a link')
    for v in versions:
        d = ds[v]
        d.settle()
        side = p.root / f'side-{v}'
        subprocess.run(['git', 'clone', '-q', str(d.repo), str(side)], check=True)
        d.git('checkout', '-q', '-b', 'next', cwd=side)
        for g, data in {**p.edits[1], **p.edits[0]}.items():
            (side / g).unlink() if data is None else (side / g).write_bytes(data)
        d.git('add', '-A', '-f', '.', cwd=side)
        d.git('commit', '-q', '-m', 'move', cwd=side)
        d.git('fetch', '-q', str(side), 'next:next')
        d.settle()
        waiting[v] = []
    for n, after in enumerate((.5, .5, 2, 2, 5, 5, 10, 10)):
        for v in list(versions) if n // 2 % 2 == 0 else list(versions)[::-1]:
            d, branch = ds[v], ('next', 'stay')[n % 2]
            since = time.time()
            with Probe(d.store) as probe:
                d.git('checkout', '-q', branch)
                time.sleep(max(0, after - (time.time() - since)))
                confirmed, linked = small(v, f, target, n + 2)
                last_work = time.time() - since + d.settle()
            refused, looked, dropped, longest = d.limit(since)
            waiting[v].append((confirmed, linked or 600, probe.longest, last_work, looked, bool(refused)))
            say(f'SECOND {p.name} | {"switched" if branch == "next" else "switched back"} | the small edit {after} s after the switch | {v}: confirmed after {confirmed:.2f} s, its link after {"MORE THAN 600" if linked is None else f"{linked:.2f}"} s | nobody could write for at most {probe.longest:.2f} s, {probe.total:.1f} s in all | last work after about {last_work:.0f} s, longest pass {longest:.1f} s | looked at {looked}, dropped {dropped}, refused {"; ".join(refused) or "no"} | files with facts of links {d.fact_files()}')
    a, b = (waiting[v] for v in versions)
    middle = lambda x, i: statistics.median(t[i] for t in x)
    say(f'SUM {p.name} | {len(a)} switches each, median and most: ' + ' | '.join(f'{what} {middle(a, i):.2f} ({max(t[i] for t in a):.2f}) -> {middle(b, i):.2f} ({max(t[i] for t in b):.2f}) s' for i, what in enumerate(('small edit confirmed', 'its link', 'nobody could write', 'last work'))) + f' | refused in {sum(t[5] for t in a)} -> {sum(t[5] for t in b)}')
    say(f'RESULT {p.name} | second edit: measured, no rule')
    for v in versions:
        ds[v].stop()


class Probe:
    """asks every 10 ms for the right to write, and gives it back at once: the longest time in which nobody got it"""

    def __init__(self, store):
        self.store, self.longest, self.total, self.end = store, 0, 0, threading.Event()

    def __enter__(self):
        self.t = threading.Thread(target=self.go)
        self.t.start()
        return self

    def __exit__(self, *_):
        self.end.set()
        self.t.join()

    def go(self):
        c, free = sqlite3.connect(self.store, timeout=0, isolation_level=None), time.time()
        while not self.end.is_set():
            try:
                c.execute('BEGIN IMMEDIATE')
                c.execute('ROLLBACK')
                gap = time.time() - free
                self.longest = max(self.longest, gap)
                self.total += gap if gap > .05 else 0
                time.sleep(.01)
                free = time.time()
            except sqlite3.OperationalError:
                time.sleep(.005)
        c.close()


if __name__ == '__main__':
    BEGIN = float(os.environ.get('START', time.time()))
    root, how, project = P(sys.argv[1]).resolve(), sys.argv[3], sys.argv[4]
    versions = dict(x.split('=', 1) for x in sys.argv[2].split(','))
    OLD, NEW = versions
    COUNT, RUNNING, FULL, bad = int(os.environ.get('COUNT', '14')), [], [], 0
    GO = {k: subprocess.run(['go', 'env', k], capture_output=True, text=True).stdout.strip() for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH')} if shutil.which('go') else {}
    language, rest = project.split('=', 1)
    name, files, *wanted = rest.split('@')
    ports = iter(range(7710 + os.getpid() % 90 * 300, 7990 + os.getpid() % 90 * 300, 3))
    p = Project(language, name.split('/')[-1], P(files), root / 'p', versions)
    try:
        {'bodies': lambda: bodies(p, versions, wanted, ports), 'starts': lambda: starts(p, versions, ports), 'second': lambda: second(p, versions, ports)}[how]()
    except BaseException:
        bad = 1
        say('RESULT BAD: ' + traceback.format_exc()[-1200:])
    for x in RUNNING:
        x.poll() is None and x.kill()
    say(f'RESULT {"BAD not complete" if bad else "complete"} after {(time.time() - BEGIN) / 60:.1f} min')
    sys.exit(bad)
PY
base=$(git rev-parse "$new^")
echo "compared with: $base $(git log -1 --format=%s "$base" | cut -c1-90)"
git show "$new:internal/graph/bounded_incoming_sources_scoped.go" | grep -q 'MaxIncomingAdmissionRows = 4 \* ' || { echo "RESULT BAD the higher limit isn't in this commit"; exit 1; }
for c in "$base" "$new"; do
  rm -rf "$work/src"; git worktree prune; git worktree add -q --detach "$work/src" "$c" && (cd "$work/src" && go build -trimpath -o "$work/gortex-$c" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
done
versions="limit16k=$work/gortex-$base,limit64k=$work/gortex-$new"
language=${project%%=*}; rest=${project#*=}; name=${rest%@*}; commit=${rest#*@}; files="$work/f"
git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD && [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no files of $name"; exit 1; }
rm -rf "$files/.git"; find "$files" -type l -delete
[ "$language" = go ] && (cd "$files" && go mod download 2>&1 | tail -2)
QUIET=5 python3 -I -u "$work/edits.py" "$work/r" "$versions" "$how" "$language=$name@$files${wanted:+@$wanted}" 2>&1
