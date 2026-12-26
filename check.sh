#!/bin/bash
# New indexes of 22 well-known projects in 13 languages with two programs: does every link have the same target and the same other columns?
# Programs: c24e58779 and the commit under test. The first one indexes each project four times, the second one twice, in new stores, on the same machine with the same number of graph shards.
# A place is caller, kind of link, file and line. Compared are the target, origin, tier, confidence and every other column of the links there, with all marks.
# A place where the indexes of one program already differ is chance: it is counted and doesn't decide. Four times, because a choice between two targets is often the same twice.
# Rule, written down before the data: outside Rust no place has changed. In Rust only calls of functions that come from an import and calls in macros have changed; everything else is printed.
# RESULT <project>: the counts; CHANGED: groups with examples, source line, old and new link; RESULT complete ends a part. RESULT BAD: something didn't run.
# Parts: 6, up to 120 minutes each
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl"; export ROWS=$work GORTEX_GRAPH_SHARDS=16
new=$(git rev-parse HEAD^); base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c
echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"; echo "compared with: $base $(git log -1 --format=%s "$base" | cut -c1-90)"; echo "processors: $(nproc), shards: $GORTEX_GRAPH_SHARDS"
git merge-base --is-ancestor "$base" "$new" || { echo "RESULT BAD c24e58779 isn't in this commit"; exit 1; }
for g in 'func csharpReceiver(' 'func .*linkFormerTarget' 'func addUsesOfNew('; do git grep -q "$g" "$new" -- internal/resolver/ internal/indexer/ || { echo "RESULT BAD not in the commit under test: $g"; exit 1; }; done
case "${PART:?}" in
  1) projects="java=apache/commons-lang@9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2 kotlin=square/kotlinpoet@c5bf640d1db3611cc65cdb59199e4db9e312438c cpp=google/leveldb@99b3c03b3284f5886f9ef9a4ef703d57373e61be rust=ratatui/ratatui@e665c36cb14752a61cd777fbd06dbef8474f2add" ;;
  2) projects="swift=apple/swift-nio@cb3283c667031003bd44254e15b725467ae444ac java=jhy/jsoup@19e8539fbfae80432fc4d8e9b562a39f786f547e go=uber-go/zap@5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f ruby=rubocop/rubocop@cf640b13c8f29faf22ae0ee6f01abac38805f0f5" ;;
  3) projects="kotlin=Kotlin/kotlinx.coroutines@c4b492a719ab8e944c183cb7f00d8ba494fc2715 rust=clap-rs/clap@54fac10c7b2287eed9eff478105f86dc69aaf0a4 dart=rrousselGit/provider@9843b26fbcf4802c9e7c84e6ed4efd17e6067528 php=composer/composer@d188823570c1b64623d06a411133076d1ddf38d1" ;;
  4) projects="csharp=JamesNK/Newtonsoft.Json@52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa typescript=honojs/hono@73ff6c0e82d66468e28ed439481220f56ab03882 python=pallets/click@874ca2bc1c30d93a4ac6e36a15ed685eafe89097 dart=felangel/bloc@57a02264a155b6146deffbce7c0f19a4d8b2bbb5" ;;
  5) projects="python=sqlalchemy/sqlalchemy@ee6b3f96209770b7f491e0d87604255829d666c9 typescript=vuejs/core@cb2be66e95121a26a3ed27eda0810cd397b95ac5 dart=dart-lang/shelf@ec6c15dcad7bedbde00d6c356bded07608834bd6" ;;
  6) projects="go=caddyserver/caddy@0d98caea58f794f88e709b1bef2880996a471bca scala=typelevel/cats@f5b36d257b2e863b144a755ac11332ba394bc1d2 scala=scalameta/scalafmt@ef214ea9f257e7db8575f48f7a817912e5d57f5c" ;;
  *) echo "RESULT BAD no such part"; exit 2 ;;
esac
cat > "$work/plain.py" <<'PY'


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


def left_out(sure):
    """the links that find_usages leaves out as uncertain, because it has a certain one of the same target; without an origin and a confidence they stay in the list"""
    certain = {q[1] for q, o in sure.items() if RANK.get(o, 0) >= 3 or o == 'guess' and q[2] in ('extends', 'implements', 'composes', 'overrides')}
    return {q for q, o in sure.items() if o == 'text_matched' and q[1] in certain}


RANK = {'speculative': 1, 'text_matched': 2, 'guess': 2.5, 'none, likely': 3, 'ast_inferred': 3, 'none, sure': 4, 'ast_resolved': 4, 'lsp_dispatch': 5, 'lsp_resolved': 6}
linked = lambda q: not is_open(q[1]) and '::' in q[1]
FILES, SHOW = int(os.environ.get('FILES', '20')), int(os.environ.get('SHOW', '6'))
BLOCKS = {'python': ('"""', "'''"), 'ruby': ('=begin',), 'ends': {'"""': '"""', "'''": "'''", '=begin': '=end', '/*': '*/', '{-': '-}', '(*': '*)', '<!--': '-->'}}


def blank_line(text, language):
    """number of the first empty line of the file that isn't inside a comment or a text over several lines; the line after it gets one more. 0: there is none, and the new line comes first"""
    inside = None
    for n, line in enumerate(text.split('\n')[:400], 1):
        if inside:
            if inside in line:
                inside = None
            continue
        t = line.strip()
        if not t and n > 1:
            return n if text.count('\n') >= n else 0
        for begin in BLOCKS.get(language, ('/*',)):
            if t.startswith(begin) and BLOCKS['ends'][begin] not in t[len(begin):]:
                inside = BLOCKS['ends'][begin]
                break
    return 0


class Plain(Project):
    """files are saved with one empty line more: what changes, although nothing has changed?"""

    def shift(self, rows, at):
        """the rows as they were called before each file got one more line after line at[file]"""
        def back(i):
            file = i.split('::')[0]
            if file not in at or '::' not in i:
                return i
            head, sep, tail = i.partition('#param:')
            return re.sub(r'(_L|(?<=[\w)}\]>])@)(\d+)(?=$|[^\w])', lambda m: m[1] + str(int(m[2]) - (int(m[2]) > at[file])), head) + sep + tail
        back = functools.lru_cache(None)(back)
        return {(back(a), back(b), k, f, l - (f in at and l > at[f])): o for (a, b, k, f, l), o in rows.items()}

    def rows(self, d):
        return {q: o for q, (o, _) in d.read().items()}

    def kind(self, q, before, after, had, has):
        """what happened to a row that is gone or new, seen from its place"""
        place = (q[0], q[2], q[3], q[4], last(q[1]))
        x, y = had.get(place, set()), has.get(place, set())
        a, b = {t for t in x if linked((0, t))}, {t for t in y if linked((0, t))}
        if q in before and q in after:
            return 'another origin'
        if q in before:
            return 'linked -> open' if linked(q) and not b else 'linked -> another target' if linked(q) else 'open -> linked' if b else 'open -> no row' if not y else 'open -> open under another name'
        return 'open -> linked' if linked(q) and not a and x else 'linked -> another target' if linked(q) and a else 'no row -> linked' if linked(q) else 'linked -> open' if a else 'no row -> open'

    def places(self, rows):
        out = collections.defaultdict(set)
        for q in rows:
            out[q[0], q[2], q[3], q[4], last(q[1])].add(q[1])
        return out

    def differ(self, a, b):
        """{row: (origin in a, origin in b)} where they differ"""
        return {q: (a.get(q), b.get(q)) for q in a.keys() | b.keys() if a.get(q) != b.get(q)}

    def choose(self, rows, nodes):
        """the files with the most calls from other files; a rule from before the data"""
        n = C()
        for (a, b, k, f, l) in rows:
            if k == 'calls' and linked((a, b)) and b.split('::')[0] != f and b in nodes:
                n[b.split('::')[0]] += 1
        good = [(-c, f) for f, c in n.items() if f.endswith(ENDINGS[self.language] + (('.cc', '.cpp', '.c') if self.language == 'cpp' else ())) and (self.files / plain(f)).is_file()]
        return [(plain(f), -c) for c, f in sorted(good)[:FILES]]

    def fewer(self, first, now):
        """the targets that lose the most uses in find_usages, by the rule for uncertain ones"""
        see = lambda r: {q for q in r if linked(q)} - left_out({q: o for q, o in r.items() if linked(q)})
        return [t for t, n in C(q[1] for q in see(first) - see(now)).most_common(6) if n > 1]

    def one(self, v, port, port2, port3):
        """two passes of a version, each in a new store: the line at the end, then the line at the top"""
        out = {}
        d = Daemon(self.root / f'{v}-end', self.versions[v], port, self.files)
        first = self.rows(d)
        if v == NEW:
            self.chosen = self.choose(first, d.nodes())
            self.have.set()
        self.have.wait(3000)
        if self.bad:
            return
        texts = {f: (self.files / f).read_bytes() for f, _ in self.chosen}
        steps, now = [], first
        for f, _ in self.chosen:
            took = d.save({f: texts[f] + (b'\n' if texts[f].endswith(b'\n') else b'\n\n')})
            was, now = now, self.rows(d)
            steps.append((f, took, self.differ(was, now)))
        out['end'] = (first, now, steps, first)
        ended = self.fewer(first, now)
        after = d.ask(ended, True)
        # all of them get their old text back in one go
        took = d.save(texts)
        was, now = now, self.rows(d)
        out['back'] = (first, now, [('all at once', took, self.differ(was, now))], first)
        back = self.fewer(first, now)
        after_back = d.ask(back, True)
        d.stop()
        # all of them are saved at once, as a formatter or an agent does it
        g = Daemon(self.root / f'{v}-together', self.versions[v], port3, self.files)
        begin = self.rows(g)
        took = g.save({f: b + (b'\n' if b.endswith(b'\n') else b'\n\n') for f, b in texts.items()})
        now = self.rows(g)
        out['together'] = (begin, now, [('all at once', took, self.differ(begin, now))], begin)
        joined = self.fewer(begin, now)
        after_joined = g.ask(joined, True)
        g.stop()
        e = Daemon(self.root / f'{v}-top', self.versions[v], port2, self.files)
        again = self.rows(e)
        out['noise'] = self.differ(first, again).keys() | self.differ(begin, again).keys()
        self.asked[v, 'end'] = list(zip(ended, e.ask(ended, True), after))
        self.asked[v, 'together'] = list(zip(joined, e.ask(joined, True), after_joined))
        self.asked[v, 'back'] = list(zip(back, e.ask(back, True), after_back))
        at, tops, steps, now = {}, {}, [], again
        for f, _ in self.chosen:
            text = texts[f].decode('utf-8', 'surrogateescape')
            n = blank_line(text, self.language)
            lines = text.split('\n')
            if not n and lines[0].startswith(('#!', '<?php')):
                n = 1
            tops[f] = '\n'.join(lines[:n] + [''] + lines[n:]).encode('utf-8', 'surrogateescape')
            at[f'repo/{f}'] = n
            took = e.save({f: tops[f]})
            was, now = now, self.shift(self.rows(e), at)
            steps.append((f, took, self.differ(was, now)))
        self.at = at
        tree = self.root / f'{v}-tree'
        shutil.copytree(self.files, tree)
        for f, b in tops.items():
            (tree / f).write_bytes(b)
        n = Daemon(self.root / f'{v}-new', self.versions[v], port3, tree)
        out['top'] = (again, now, steps, self.shift(self.rows(n), at))
        mine = [i for i in self.fewer(again, now)]
        self.asked[v, 'top'] = list(zip(mine, n.ask(mine, True), e.ask(mine, True)))
        e.stop()
        n.stop()
        self.out[v] = out

    def run(self, ports):
        self.out, self.asked = {}, {}

        def job(v):
            try:
                self.one(v, next(ports), next(ports), next(ports))
            except (Exception, SystemExit):
                self.bad.append(v)
                self.have.set()
                say(f'RESULT BAD {self.language} {self.name} {v}: ' + traceback.format_exc()[-1200:])
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            list(pool.map(job, self.versions))
        if self.bad:
            return
        head = f'{self.language} | {self.name}'
        say(f'FILES {head} | ' + ', '.join(f'{f} {c}' + (f' (top: after line {self.at["repo/" + f]})') for f, c in self.chosen))
        for case in ('end', 'back', 'together', 'top'):
            lost, wrong = {}, {}
            for v in self.versions:
                first, now, steps, new = self.out[v][case]
                noise = self.out[v]['noise']
                # after the last save against a new index of the same files
                diff = {q: x for q, x in self.differ(new, now).items() if q not in noise}
                a, b = self.places(new), self.places(now)
                kinds = {q: self.kind(q, new, now, a, b) for q in diff}
                wrong[v] = {q: (kinds[q], *diff[q]) for q in diff}
                say(f'STORE {head} | {case} | {v} | after {len(steps)} saves, compared with a new index: {sum(y is None for _, y in diff.values())} rows less, {sum(x is None for x, _ in diff.values())} more, {sum(None not in x for x in diff.values())} with another origin | '
                    + (', '.join(f'{k} {n}' for k, n in C(kinds.values()).most_common()) or 'the same') + f' | two new indexes differ in {len(noise)} rows | seconds until rest: ' + ' '.join(str(round(s[1])) for s in steps))
                passing = sum(len({q for q in s[2] if q not in diff and q not in noise}) for s in steps)
                say(f'   {v}: {passing} changes in single saves that a later save took back')
                # what find_usages shows: right rows that were visible before and aren't any more
                see = lambda r: {q for q in r if linked(q)} - left_out({q: o for q, o in r.items() if linked(q)})
                lost[v] = (see(first) & see(new)) - see(now), see(now), see(first) & see(new)
            kept = lost[OLD][1]
            for v in [x for x in self.versions if x != OLD]:
                gone, both = lost[v][0], lost[v][2] & lost[OLD][2]
                mine = {q for q in gone & both if q in kept}
                by = C(q[1] for q in mine)
                over = {t: n for t, n in by.items() if n > 1}
                say(f'RESULT SHOWN {head} | {case} | {v} | right uses that find_usages listed before and no longer does: {len(gone)} of {len({q[1] for q in gone})} targets ({OLD} {len(lost[OLD][0])}), of those {OLD} still lists {len(mine)} | targets that lose more than one: '
                    + (', '.join(f'{plain(t)} {n}' for t, n in C(over).most_common(12)) or 'none') + (' | BAD' if over else ' | ok'))
                site = lambda q: (q[0], q[2], q[3], q[4], last(q[1]))
                same = {q for q in wrong[v] if q in wrong[OLD]}
                olds = {site(q) for q in wrong[OLD]}
                near = {q for q in wrong[v] if q not in same and site(q) in olds}
                only = {q: x for q, x in wrong[v].items() if q not in same and q not in near}
                say(f'RESULT STORE {head} | {case} | {v} | rows that differ from a new index: {len(wrong[v])}, of those {len(same)} the same in {OLD}, {len(near)} at a place where {OLD} differs too, {len(only)} only here: '
                    + (', '.join(f'{k} {n}' for k, n in C((x[0], q[2]) for q, x in only.items()).most_common(12)).replace("'", '') or 'none') + (' | BAD' if only else ' | ok'))
                by_save = {}
                for f, _, step in self.out[v][case][2]:
                    for q in step:
                        by_save[q] = f
                groups = collections.defaultdict(list)
                for q, x in only.items():
                    groups[x[0], q[2]].append(q)
                for (k, use), qs in sorted(groups.items()):
                    for q in random.Random(7).sample(sorted(qs), min(SHOW, len(qs))):
                        say(f'   ONLY {v} | {case} | {k} | {use} {plain(q[3])}:{q[4]} {q[0].split("::")[-1]} -> {plain(q[1])} | new index {only[q][1]}, after the save {only[q][2]} | saved file: {plain(by_save.get(q, "?"))} | {self.near(q[3], q[4], last(q[1]))[:110]}')
            for v in self.versions:
                for t, x, y in self.asked[v, case]:
                    say(f'   ASKED {case} | {v} | {plain(t)} | find_usages lists {len(x[0])} in a new index, {len(y[0])} after the saves, leaves out {y[3]}')


if __name__ == '__main__':
    root, versions, BEGIN, RUNNING = P(sys.argv[1]).resolve(), dict(v.split('=', 1) for v in sys.argv[2].split(',')), float(os.environ.get('START') or time.time()), []
    OLD, NEW = list(versions)[0], list(versions)[-1]
    GO = {k: subprocess.run(['go', 'env', k], capture_output=True, text=True).stdout.strip() for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH')} if shutil.which('go') else {}
    ports, bad = itertools.cycle(range(7710 + os.getpid() % 90 * 300, 7990 + os.getpid() % 90 * 300, 3)), []
    for n, place in enumerate(sys.argv[3:]):
        language, rest = place.split('=', 1)
        name, files = rest.split('@', 1)
        if n and time.time() - BEGIN > float(os.environ.get('LAST', '75')) * 60:
            say(f'not done, no time left: {language} {name}')
            bad.append(name)
            continue
        say(f'######## {language}: {name}, {sum(1 for _ in P(files).rglob("*"))} files, after {(time.time() - BEGIN) / 60:.1f} min')
        p = Plain(language, name.split('/')[-1], P(files), root / f'p{n}', versions)
        try:
            p.run(ports)
        except (Exception, SystemExit):
            p.bad.append('run')
            say(f'RESULT BAD {language} {p.name}: ' + traceback.format_exc()[-1200:])
        p.bad and bad.append(p.name)
        for x in RUNNING:
            x.poll() is None and x.kill()
        shutil.rmtree(p.root, ignore_errors=True)
        say(f'-- {p.name} took until {(time.time() - BEGIN) / 60:.1f} min')
    say(f'RESULT {"BAD not complete: " + str(bad) if bad else "complete"} after {(time.time() - BEGIN) / 60:.1f} min')
    sys.exit(bool(bad))
PY
cat > "$work/newidx.py" <<'PY'
"""New indexes of well-known projects with two programs, four times with the old one, twice with the new one. Does every link have the same target, origin and other columns?"""
import atexit, collections, concurrent.futures, importlib.util, json, os, pathlib, re, shutil, sqlite3, sys, time
D = os.environ['ROWS']
spec = importlib.util.spec_from_file_location('plain', D + '/plain.py'); m = importlib.util.module_from_spec(spec); spec.loader.exec_module(m)
C = collections.Counter
LANG = {'.rs': 'rust', '.go': 'go', '.java': 'java', '.kt': 'kotlin', '.kts': 'kotlin', '.scala': 'scala', '.sc': 'scala', '.php': 'php', '.cs': 'csharp', '.swift': 'swift', '.dart': 'dart', '.rb': 'ruby', '.py': 'python', '.pyi': 'python',
        '.ts': 'typescript', '.tsx': 'typescript', '.mts': 'typescript', '.cts': 'typescript', '.js': 'javascript', '.jsx': 'javascript', '.mjs': 'javascript', '.cjs': 'javascript', '.vue': 'vue',
        '.c': 'c/c++', '.h': 'c/c++', '.cc': 'c/c++', '.cpp': 'c/c++', '.hpp': 'c/c++'}


def decode(b):
    """all marks of a link, not only texts and yes/no"""
    if not b: return {}
    if b[0] != 0: return json.loads(b)
    at = [2]

    def number():
        n = shift = 0
        while True:
            x = b[at[0]]; at[0] += 1; n |= (x & 127) << shift; shift += 7
            if x < 128: return n

    def take(n):
        at[0] += n
        return b[at[0] - n:at[0]]

    def value(tag):
        if tag == 1: return None
        if tag in (2, 11): return take(number()).decode('utf-8', 'replace')
        if tag == 3: return bool(take(1)[0])
        if tag in (4, 5, 12): return number()
        if tag == 6: return take(8).hex()
        if tag == 7: return [take(number()).decode('utf-8', 'replace') for _ in range(number())]
        if tag == 8: return body()
        if tag == 9: return [body() for _ in range(number())]
        if tag == 10: return [value(take(1)[0]) for _ in range(number())]
        if tag == 13: return take(8 * number()).hex()
        raise ValueError(tag)

    def body():
        found = {}
        for _ in range(number()):
            k = take(number()).decode('utf-8', 'replace'); found[k] = value(take(1)[0])
        return found
    return body()


def read(d):
    """{(caller, kind, file, line): Counter of (target, every other column)}, the columns' names, the kind of each node"""
    c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
    text = lambda table, key: f"ifnull((SELECT text FROM {table} WHERE key = {key}), '')"
    have = [r[1] for r in c.execute('PRAGMA table_info(edges)')]
    extra = [x for x in have if x not in ('id', 'view_gen', 'from_key', 'to_key', 'kind', 'file_key', 'line')]
    assert {'from_key', 'to_key', 'file_key', 'origin', 'tier', 'confidence', 'meta'} <= set(have), have
    assert extra[-1] == 'meta', extra
    out, same = {}, {}
    q = f"SELECT {text('symbol_ids', 'from_key')}, kind, {text('edge_paths', 'file_key')}, line, {text('symbol_ids', 'to_key')}, {', '.join(extra)} FROM edges WHERE view_gen = 0"
    for a, k, f, n, *v in c.execute(q):
        p = same.setdefault(a, a), k, same.setdefault(f, f), n
        v = tuple(v); v = same.setdefault(v, v)
        out.setdefault(p, []).append(v)
    nodes = {i: (k, n, f) for i, k, n, f in c.execute('SELECT id, kind, name, file_path FROM nodes WHERE view_gen = 0')}
    c.close()
    return {p: tuple(sorted(v, key=repr)) for p, v in out.items()}, extra, nodes, str(d.repo)


def compare(olds, news):
    """places that differ: by chance in the old program, by chance in the new one, and for good; each with (rows of the old indexes, rows of the new ones). The marks are compared after reading them, without the folder of the run"""
    cache = {}

    def clear(rows, root):
        out = []
        for *v, meta in rows:
            if (meta, root) not in cache:
                cache[meta, root] = json.dumps(decode(meta), sort_keys=True, ensure_ascii=False).replace(root, '<repo>')
            out.append((*v, cache[meta, root]))
        return tuple(sorted(out, key=repr))
    old, new, changed = [], [], []
    for p in set().union(*(x[0].keys() for x in olds + news)):
        a, b = ([x[0].get(p, ()) for x in some] for some in (olds, news))
        if len({*a, *b}) == 1: continue
        a, b = ([clear(r, x[3]) for r, x in zip(rows, some)] for rows, some in ((a, olds), (b, news)))
        if len({*a, *b}) == 1: continue
        (old if len({*a}) > 1 else new if len({*b}) > 1 else changed).append((p, (a, b)))
    return [sorted(x, key=repr) for x in (old, new, changed)]


def macros(text):
    """the line numbers inside name!(…), name![…] or name!{…}"""
    inside = set()
    for x in re.finditer(r'\b\w+!\s*(?:\w+\s*)?([(\[{])', text):
        depth, at = 0, x.end() - 1
        while at < len(text):
            c = text[at]
            if c in '([{': depth += 1
            elif c in ')]}':
                depth -= 1
                if not depth: break
            at += 1
        inside.update(range(text.count('\n', 0, x.start()) + 1, text.count('\n', 0, at) + 2))
    return inside


class Source:
    def __init__(self, root): self.root, self.files = pathlib.Path(root), {}

    def get(self, f):
        if f not in self.files:
            q = self.root / m.plain(f)
            t = q.read_text(errors='replace') if q.is_file() else ''
            self.files[f] = t.split('\n'), macros(t) if f.endswith('.rs') else set()
        return self.files[f]

    def line(self, f, n):
        t = self.get(f)[0]
        return t[n - 1].strip()[:150] if 0 < n <= len(t) else '(no source line)'


language = lambda p: LANG.get(os.path.splitext(p[2] or p[0].split('::')[0])[1].lower(), 'other ' + (os.path.splitext(p[2] or p[0].split('::')[0])[1] or 'no file'))


def self_check():
    v = lambda to, origin='ast_resolved', meta=None: (to, 1.0, 'x', origin, 't', meta)
    P = lambda n, f='repo/a.rs': ('repo/a.rs::f', 'calls', f, n)
    base = {P(1): (v('t1'),), P(2): (v('t2'),), P(3): (v('t3'),), P(4): (v('t4', meta=b'{"d":"/one/x"}'),), P(5, 'repo/b.go'): (v('t5'),), P(6): (v('t6'), v('t7'))}
    a1 = (base, [], {}, '/one'); a2 = ({**base, P(2): (v('zz'),), P(4): (v('t4', meta=b'{"d":"/two/x"}'),)}, [], {}, '/two')
    b1 = ({**base, P(3): (v('n3'),), P(5, 'repo/b.go'): (v('t5', 'ast_inferred'),), P(4): (v('t4', meta=b'{"d":"/three/x"}'),), P(6): (v('t6'),)}, [], {}, '/three')
    b2 = ({**b1[0], P(3): (v('n4'),), P(4): (v('t4', meta=b'{"d":"/four/x"}'),)}, [], {}, '/four')
    old, new, changed = compare([a1, a2], [b1, b2])
    assert [p[3] for p, _ in old] == [2] and [p[3] for p, _ in new] == [3] and sorted(p[3] for p, _ in changed) == [5, 6], (old, new, changed)
    assert macros('a\nfoo!(\n b(1),\n c\n);\nd\n') == {2, 3, 4, 5}
    assert decode(b'{"a": 1}') == {'a': 1}


def show(p, both, src, extra, kinds):
    a, b = both[0][0], both[1][0]
    print(f'  {m.plain(p[2])}:{p[3]} {p[1]} from {m.plain(p[0]).split("::")[-1]} | {src.line(p[2], p[3])}')
    names = ['to', *extra]
    for v in a:
        if v not in b: print('      old', m.plain(v[0]), '|', ', '.join(f'{n}={x}' for n, x in zip(names[1:], v[1:]) if x not in (None, '', 0, '{}'))[:260])
    for v in b:
        if v not in a: print('      new', m.plain(v[0]), f'({kinds.get(v[0], ("not a node",))[0]})', '|', ', '.join(f'{n}={x}' for n, x in zip(names[1:], v[1:]) if x not in (None, '', 0, '{}'))[:260])


def project(name, files, versions, ports, R):
    began = time.time()

    def one(x):
        which, number, port = x
        for tries in range(2):
            try:
                d = m.Daemon(R / f'{which}{number}{"-again" * tries}', versions[which], port, files); break
            except RuntimeError as e:
                print('   ', name, which, 'did not start:', str(e)[:200])
                if tries: raise
        out = read(d); d.stop()
        return out
    out = {}
    for pair in ([('old', 1), ('new', 1)], [('new', 2), ('old', 2)], [('old', 3), ('old', 4)]):
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            for x, r in zip(pair, pool.map(one, [(*x, next(ports)) for x in pair])): out[x] = r
    olds, news = ([out[x] for x in sorted(out) if x[0] == w] for w in ('old', 'new')); a1, b1 = olds[0], news[0]
    old, new, changed = compare(olds, news)
    rows = [sum(map(len, x[0].values())) for x in olds + news]
    if min(rows) < 500: raise RuntimeError(f'too few rows: {rows}')
    src, extra, kinds = Source(files), a1[1][:-1] + ['marks'], b1[2]
    by = C(language(p) for p, _ in changed)
    print(f'\n== {name}: rows {rows} (4 old, 2 new), places {len(a1[0])}; differ by chance: old program {len(old)}, new program {len(new)}; changed for good {len(changed)}: {dict(by)} | {time.time() - began:.0f} s')
    print('   rows per language:', dict(count(a1[0])))
    has, no = lambda some: set.intersection(*(set(x[2].items()) for x in some)), lambda some: set().union(*(x[2].items() for x in some))
    for title, d in (('nodes (ID, kind, name, file) only in the old program', {x[0] for x in has(olds) - no(news)}), ('nodes only in the new program', {x[0] for x in has(news) - no(olds)})):
        print(f'   {title}: {len(d)}', *(m.plain(x) for x in sorted(d)[:5]))
    third = [x for x in old if not {*x[1][1]} <= {*x[1][0]}]
    for title, some in (('by chance in the old program', old), ('of these, the new program has a row that no old index has', third), ('by chance in the new program only', new)):
        print(f'   {title}: {len(some)} {dict(C((language(p), p[1]) for p, _ in some))}')
        for p, both in some[:3 if some is old else 10]:
            print(f'     {m.plain(p[2])}:{p[3]} {p[1]} | {src.line(p[2], p[3])[:90]}')
            for who, rows in zip(('old', 'new'), both):
                for r, k in C(rows).items(): print(f'        {who} {k} times:', ' + '.join(m.plain(v[0])[-80:] + ' ' + str(v[extra.index("origin") + 1]) + ' ' + str(v[-1])[:120] for v in r) or 'no row')
    groups = collections.defaultdict(list)
    for p, both in changed:
        a, b = both[0][0], both[1][0]
        targets = sorted(v[0] for v in a) != sorted(v[0] for v in b)
        columns = sorted({n for x, y in zip(sorted(a, key=repr), sorted(b, key=repr)) for n, c, e in zip(extra, x[1:], y[1:]) if c != e})
        what = 'other target' if targets else 'same target, ' + ' '.join(columns)
        l = language(p)
        if l == 'rust':
            is_new = [v[0] for v in b if v not in a]
            what += ', in a macro' if p[3] in src.get(p[2])[1] else ', to a function' if p[1] in ('calls', 'references') and is_new and all(kinds.get(x, ('',))[0] == 'function' for x in is_new) else ', something else'
        groups[l, what, p[1]].append((p, both))
    for (l, what, kind), some in sorted(groups.items(), key=lambda x: (x[0][0] == 'rust', 'something else' not in x[0][1], -len(x[1]))):
        print(f'   CHANGED {l} | {what} | {kind}: {len(some)}')
        step = max(1, len(some) // (12 if l == 'rust' else 10))
        for p, both in some[::step][:12]: show(p, both, src, extra, kinds)
    other = sum(n for l, n in by.items() if l != 'rust'); rest = sum(len(v) for (l, what, _), v in groups.items() if l == 'rust' and 'something else' in what)
    print(f'RESULT {name}: outside Rust {other} places changed, Rust {by.get("rust", 0)}, of these neither in a macro nor a call of a function {rest}; by chance {len(old)} in the old program ({len(third)} with a new row) and {len(new)} in the new one')
    return other


def count(places):
    n = C()
    for p, v in places.items(): n[language(p)] += len(v)
    return n


if __name__ == '__main__':
    self_check(); print('self check passed')
    if len(sys.argv) > 1:
        m.RUNNING, m.BEGIN, m.QUIET, m.P = [], time.time(), int(os.environ.get('QUIET', '12')), pathlib.Path
        m.GO = {k: os.environ[k] for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH', 'GORTEX_GRAPH_SHARDS') if k in os.environ}
        versions = dict(x.split('=', 1) for x in sys.argv[1].split(','))
        R = pathlib.Path(D) / 'r'; ports = iter(range(37110, 37510)); bad = 0
        atexit.register(lambda: [x.poll() is None and x.kill() for x in m.RUNNING])
        for x in sys.argv[2:]:
            name, files = x.split('@')
            try: bad += project(name, files, versions, ports, R / name.split('/')[-1])
            except Exception as e:
                import traceback; traceback.print_exc(); print(f'RESULT BAD {name}: {e!r}'[:300]); bad += 1
            shutil.rmtree(R / name.split('/')[-1], ignore_errors=True)
        print('RESULT complete', round((time.time() - m.BEGIN) / 60, 1), 'min,', 'no place outside Rust changed' if not bad else 'see the lines above')
        sys.exit(bool(bad))
PY
for c in "$base" "$new"; do
  rm -rf "$work/src"; git worktree prune; git worktree add -q --detach "$work/src" "$c" && (cd "$work/src" && go build -trimpath -o "$work/gortex-$c" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
done
args=(); n=0
for p in $projects; do
  n=$((n + 1)); language=${p%%=*}; rest=${p#*=}; name=${rest%@*}; commit=${rest#*@}; files="$work/f$n"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD && [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no files of $name"; exit 1; }
  rm -rf "$files/.git"; find "$files" -type l -delete
  [ "$language" = go ] && (cd "$files" && go mod download 2>&1 | tail -2)
  args+=("$name@$files")
done
for f in GOCACHE GOMODCACHE GOPATH; do export "$f=$(go env $f)"; done
python3 -I -u "$work/newidx.py" "old=$work/gortex-$base,new=$work/gortex-$new" "${args[@]}" 2>&1
