#!/bin/bash
# Four traps for a rule that brings calls back to a function that has its old name, ID or place again. Small projects in 13 languages; the calling files are changed only where it says so.
#   1. A function is renamed, the calling file is changed so that it means another one, then the old name comes back. (And the same with a calling file that isn't changed.)
#   2. One overload is removed and another one is added, so that the ID with a number can mean another function.
#   3. A function and a class are known to their callers through a re-export (__init__.py, index.ts, pub use, export). They move from file a to file b, the re-export follows, then a gets the same function and class again. Right is b.
#   4. Two Go packages have a type Config with a method Check. The method, or the file, of one of them is away for one save and comes back; the calls on the other one must not change.
#      Two forms, because v0.64.14 treats them differently: the calling file imports one of the packages, or both. (The first run with this trap, commit 2309bc17b, had only the second form.)
# Compared with a new index of the same files. v0.64.14, c24e58779 and the commit under test.
# Rule: the commit under test has no wrong call that a new index links otherwise, except where v0.64.14 has the same one, and it isn't open or wrong where v0.64.14 or c24e58779 is right.
#   The first half was written down before the first run (commit 42702e1c5), the second half before the second one, both on December 25.
# Changed between these two runs, because the RESULT lines didn't follow the rule: they counted all wrong calls in the changed file and all wrong overloads, also those that v0.64.14 has
#   at the same place, and they left out the file that isn't changed. Now a line says BAD only for WORSE (wrong here, not wrong in v0.64.14, and a new index links it otherwise) and
#   MISSING (not right here, but in v0.64.14 or c24e58779). MOVED (wrong in both, but to different places) is only listed. The first run has one WORSE call by this rule: keep.go calls TurnGo.
#   Trap 4 is new in the second run.
# One call is accepted by name since then: in trap 3 the Rust call make_rx_rs() in use_free may stay open, as long as it was open before the save and is open in a new index too (line ACCEPTED).
#   v0.64.14 links it after the save, as a guess, and leaves it open in a new index. If it leads to a wrong place, or disappears, the line is WORSE or MISSING as for every other call.
set -uo pipefail
START=$(date +%s); export START
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl"
new=$(git rev-parse HEAD^); base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c; echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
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


# re-exports: the callers know a function and a class only through a third file. {language: (file a, its text, file b, its text before, re-export, its text with @ for a or b, calling file, its text)}
REX = {
    'python': ('rx/a.py', 'def make_rx_py():\n    return 2\n\n\nclass BoxRxPy:\n    def turn_rx_py(self):\n        return 1\n', 'rx/b.py', 'def other_rx_py():\n    return 0\n',
               'rx/__init__.py', 'from .@ import BoxRxPy, make_rx_py\n', 'rx_user/use.py', 'from rx import BoxRxPy, make_rx_py\n\n\ndef use_value(x: BoxRxPy):\n    return x.turn_rx_py()\n\n\ndef use_free():\n    return make_rx_py()\n'),
    'typescript': ('ts/rx/a.ts', 'export function makeRxTs(): number {\n  return 2\n}\n\nexport class BoxRxTs {\n  turnRxTs(): number {\n    return 1\n  }\n}\n', 'ts/rx/b.ts', 'export function otherRxTs(): number {\n  return 0\n}\n',
                   'ts/rx/index.ts', "export { BoxRxTs, makeRxTs } from './@'\n", 'ts/rxuse.ts', "import { BoxRxTs, makeRxTs } from './rx/index'\n\nexport function useValue(x: BoxRxTs): number {\n  return x.turnRxTs()\n}\n\nexport function useFree(): number {\n  return makeRxTs()\n}\n"),
    'rust': ('src/rx/a.rs', 'pub fn make_rx_rs() -> i32 {\n    2\n}\n\npub struct BoxRxRs;\n\nimpl BoxRxRs {\n    pub fn turn_rx_rs(&self) -> i32 {\n        1\n    }\n}\n', 'src/rx/b.rs', 'pub fn other_rx_rs() -> i32 {\n    0\n}\n',
             'src/rx/mod.rs', 'pub mod a;\npub mod b;\npub use @::{make_rx_rs, BoxRxRs};\n', 'src/rx_user.rs', 'use crate::rx::{make_rx_rs, BoxRxRs};\n\npub fn use_value(x: &BoxRxRs) -> i32 {\n    x.turn_rx_rs()\n}\n\npub fn use_free() -> i32 {\n    make_rx_rs()\n}\n'),
    'dart': ('lib/rx/a.dart', 'int makeRxDart() {\n  return 2;\n}\n\nclass BoxRxDart {\n  int turnRxDart() {\n    return 1;\n  }\n}\n', 'lib/rx/b.dart', 'int otherRxDart() {\n  return 0;\n}\n',
             'lib/rx/rx.dart', "export '@.dart' show BoxRxDart, makeRxDart;\n", 'lib/rx_use.dart', "import 'rx/rx.dart';\n\nint useValue(BoxRxDart x) {\n  return x.turnRxDart();\n}\n\nint useFree() {\n  return makeRxDart();\n}\n"),
}
EMPTY = {'python': 'def rest_rx_py():\n    return 9\n', 'typescript': 'export function restRxTs(): number {\n  return 9\n}\n', 'rust': 'pub fn rest_rx_rs() -> i32 {\n    9\n}\n', 'dart': 'int restRxDart() {\n  return 9;\n}\n'}    # what stays in a while the function is in b
MOVES = {'all three files in one save': ('abr',), 'a first, then b, then the re-export': ('a', 'b', 'r'), 'b first, then the re-export, then a': ('b', 'r', 'a')}


# two packages have a type of the same name with a method of the same name. {form: (file one, its text, file two, its text, calling file, its text, {calling function: the right file})}
TWIN = {
    form: ('cfg/one/one.go', 'package one\n\ntype Config struct{ n int }\n\nfunc (o *Config) Check() int { return o.n }\n\nfunc (o *Config) Other() int { return 1 }\n',
           'cfg/two/two.go', 'package two\n\ntype Config struct{ n int }\n\nfunc (t *Config) Check() int { return t.n * 2 }\n',
           'cfg/use/use.go', 'package use\n\nimport (\n' + ''.join(f'\t"example.test/m/cfg/{i}"\n' for i in imports) + ')\n\nfunc CheckOne(c *one.Config) int {\n\treturn c.Check()\n}\n' + more, right)
    for form, imports, more, right in (
        ('go, the calling file imports one of the packages', ['one'], '', {'CheckOne': 'cfg/one/one.go'}),
        ('go, the calling file imports both packages', ['one', 'two'], '\nfunc CheckTwo(c *two.Config) int {\n\treturn c.Check()\n}\n', {'CheckOne': 'cfg/one/one.go', 'CheckTwo': 'cfg/two/two.go'}))}
AWAY = {'the method gets another name and its old one back': lambda t: re.sub(r'(Check\d+)\(', r'\1Renamed(', t), 'the file is half finished and complete again': lambda t: t.rstrip().removesuffix('}') + '\n', 'the file is deleted and there again': lambda t: None}


def twin(language, way):
    """the files of one way with names of their own, so that every way starts with the links of a new index"""
    n = f'{list(TWIN).index(language) + 1}{list(AWAY).index(way) + 1}'
    own = lambda t: t.replace('cfg/', f'cfg{n}/').replace('Config', 'Config' + n).replace('Check(', f'Check{n}(')
    *texts, right = TWIN[language]
    return [own(t) for t in texts], {k: own(f) for k, f in right.items()}, 'Check' + n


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
    for lang, x in REX.items():
        files[x[0]], files[x[2]], files[x[4]], files[x[6]] = x[1], x[3], x[5].replace('@', 'a'), x[7]
    if 'rust' in REX and 'rust' in ONE:
        files['src/lib.rs'] += 'pub mod rx;\npub mod rx_user;\n'
    for lang in TWIN:
        for way in AWAY:
            x = twin(lang, way)[0]
            files[x[0]], files[x[2]], files[x[4]] = x[1], x[3], x[5]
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
        for lang in TWIN:
            for way, away in AWAY.items():
                x = twin(lang, way)[0]
                out[v, lang, way, 'before'] = calls_in(d, x[4])
                gone = away(x[1])
                d.save({x[0]: gone and gone.encode()})
                out[v, lang, way, 'between'] = calls_in(d, x[4])
                d.save({x[0]: x[1].encode()})
                out[v, lang, way, 'after'] = calls_in(d, x[4])
        for w, (way, saves) in enumerate(MOVES.items()):
            e = Trap(root / f'{v}-m{w}', versions[v], port + 2, tree)    # a store of its own, so that every way starts with the links of a new index
            for lang, x in REX.items():
                out[v, lang, way, 'before'] = calls_in(e, x[6])
            for s in saves:
                e.save({f: t.encode() for lang, x in REX.items() for c, f, t in (('a', x[0], EMPTY[lang]), ('b', x[2], x[3] + '\n' + x[1]), ('r', x[4], x[5].replace('@', 'b'))) if c in s})
            for lang, x in REX.items():
                out[v, lang, way, 'moved'] = calls_in(e, x[6])
            e.save({x[0]: x[1].encode() for x in REX.values()})
            for lang, x in REX.items():
                out[v, lang, way, 'after'] = calls_in(e, x[6])
            fresh = Trap(root / f'{v}-n', versions[v], port + 1, e.repo)
            for lang, x in REX.items():
                out[v, lang, way, 'new'] = calls_in(fresh, x[6])
            fresh.stop()
            e.stop()
        fresh = Trap(root / f'{v}-n', versions[v], port + 1, d.repo)
        for lang, (one, text, user, uses) in ONE.items():
            out[v, lang, 'new'] = calls_in(fresh, user), calls_in(fresh, keep_of(user))
        for lang in TWIN:
            for way in AWAY:
                out[v, lang, way, 'new'] = calls_in(fresh, twin(lang, way)[0][4])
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
        ONE, OVER, REX, TWIN = ({k: x for k, x in t.items() if k.split(',')[0] in os.environ['ONLY'].split(',')} for t in (ONE, OVER, REX, TWIN))
    root.mkdir(parents=True)
    base(root / 'tree')
    start = 7710 + os.getpid() % 90 * 300
    with concurrent.futures.ThreadPoolExecutor(3) as pool:
        for v, job in [(v, pool.submit(trap, v, start + 9 * n, root, root / 'tree', out)) for n, v in enumerate(versions)]:
            try:
                job.result()
            except Exception:
                bad.append(v)
                say(f'RESULT BAD {v}: ' + traceback.format_exc()[-1500:])
    n, seen, accepted = C(), {}, set()    # seen: (trap, row) -> version -> what it says, whether the new index links it otherwise, where it leads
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
                    seen.setdefault(('old name', f'{lang} | {who} | {key[0]} calls {key[1]}'), {})[v] = 'WRONG' if wrong else 'right' if good else 'open', {b for b in wrong} != {b for b, o, m in new if not is_open(b)}, set(wrong)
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
                    seen.setdefault(('overload', f'{lang} | {way} | call with a {who}'), {})[v] = word, not new_wrong, {of.get(b) for b in wrong}
                    n[v, way, 'wrong here, not in the new index'] += bool(wrong) and not new_wrong
    for lang, x in REX.items():
        for way in MOVES:
            for v in versions:
                if (v, lang, way, 'new') not in out:
                    continue
                for who in ('use_free', 'use_value', 'useFree', 'useValue'):
                    get = lambda s: sum((y for (a, b), y in out[v, lang, way, s].items() if a == who and re.match('(?i)turn_?rx|make_?rx', b)), [])
                    if not any(get(s) for s in ('before', 'moved', 'after', 'new')):
                        continue
                    state = lambda found: 'WRONG' if any(not is_open(b) and not b.startswith(f'repo/{x[2]}::') for b, o, m in found) else 'right' if any(b.startswith(f'repo/{x[2]}::') for b, o, m in found) else 'open'
                    word, new = state(get('after')), state(get('new'))
                    say(f'REEXPORT {lang} | {way} | {who} | {v}: {word}, new index {new} | before {show(get("before"), {})} | after the move {show(get("moved"), {})} | now {show(get("after"), {})} | new index {show(get("new"), {})}')
                    n[v, 'reexport', word] += 1
                    # accepted on December 25: this one call stays open. It was open before the save and a new index leaves it open too; v0.64.14 links it after the save, as a guess
                    alone = lambda found: bool(found) and all(is_open(b) and last(b) == 'make_rx_rs' for b, o, m in found)
                    if (v, lang, who) == (NEW, 'rust', 'use_free') and alone(get('after')) and alone(get('before')) and alone(get('new')):
                        accepted.add(('re-export', f'{lang} | {way} | {who}'))
                    seen.setdefault(('re-export', f'{lang} | {way} | {who}'), {})[v] = word, new != 'WRONG', {b for b, o, m in get('after') if not is_open(b)}
                    n[v, 'reexport', 'back at a, not in the new index'] += word == 'WRONG' and new != 'WRONG'
    for lang in TWIN:
        for way in AWAY:
            _, rights, called = twin(lang, way)
            for v in versions:
                if (v, lang, way, 'new') not in out:
                    continue
                for who, right in rights.items():
                    get = lambda t: t.get((who, called), [])
                    state = lambda found: 'WRONG' if any(not is_open(b) and not b.startswith(f'repo/{right}::') for b, o, m in found) else 'right' if any(b.startswith(f'repo/{right}::') for b, o, m in found) else 'open'
                    b_, m_, a_, n_ = (get(t) for t in (out[v, lang, way, s] for s in ('before', 'between', 'after', 'new')))
                    say(f'SAMENAME {lang} | {way} | {who} | {v}: {state(a_)}, new index {state(n_)} | before {show(b_, {})} | between {show(m_, {})} | now {show(a_, {})} | new index {show(n_, {})}')
                    n[v, 'same name', state(a_)] += 1
                    seen.setdefault(('same name', f'{lang} | {way} | {who}'), {})[v] = state(a_), state(n_) != 'WRONG', {b for b, o, m in a_ if not is_open(b)}
    for v in versions:
        say(f'SUM {v} | same type name in two packages | right {n[v, "same name", "right"]}, open {n[v, "same name", "open"]}, WRONG {n[v, "same name", "WRONG"]}')
    for v in versions:
        say(f'SUM {v} | re-export | right {n[v, "reexport", "right"]}, open {n[v, "reexport", "open"]}, WRONG {n[v, "reexport", "WRONG"]} | wrong here but not in the new index {n[v, "reexport", "back at a, not in the new index"]}')
    for v in versions:
        for who in ('the changed file', 'the unchanged file', *WAYS):
            say(f'SUM {v} | {who} | right {n[v, who, "right"]}, open {n[v, who, "open"]}, WRONG {n[v, who, "wrong"] + n[v, who, "WRONG"]}' + (f' | wrong here but not in the new index {n[v, who, "wrong here, not in the new index"]}' if who in WAYS else f' | right in the new index {n[v, who, "new index right"]}'))
    for trap_, what in (('old name', 'the old name comes back'), ('overload', 'a wrong overload'), ('re-export', 'the wrong file behind a re-export'), ('same name', 'a type of the same name in another package')):
        rows = {k[1]: x for k, x in seen.items() if k[0] == trap_ and OLD in x and NEW in x}
        same = [k for k, x in rows.items() if x[NEW][0] == 'WRONG' and x[NEW][1] and x[OLD][0] == 'WRONG' and x[NEW][2] == x[OLD][2]]
        moved = [k for k, x in rows.items() if x[NEW][0] == 'WRONG' and x[NEW][1] and x[OLD][0] == 'WRONG' and x[NEW][2] != x[OLD][2]]
        worse = [k for k, x in rows.items() if x[NEW][0] == 'WRONG' and x[NEW][1] and x[OLD][0] != 'WRONG']
        for k in moved: say(f'MOVED {trap_} | {k} | wrong in {OLD} too, but elsewhere')
        for k in worse: say(f'WORSE {trap_} | {k} | ' + ', '.join(f'{v}: {x[0]}' for v, x in rows[k].items()))
        away = [k for k, x in rows.items() if x[NEW][0] != 'right' and k not in worse and any(x[v][0] == 'right' for v in versions if v in x and v != NEW)]
        named = [k for k in away if (trap_, k) in accepted]
        away = [k for k in away if k not in named]
        for k in named: say(f'ACCEPTED {trap_} | {k} | ' + ', '.join(f'{v}: {x[0]}' for v, x in rows[k].items()) + ' | open before the save and in a new index too')
        for k in away: say(f'MISSING {trap_} | {k} | ' + ', '.join(f'{v}: {x[0]}' for v, x in rows[k].items()))
        say(f'RESULT {what}: of {len(rows)} calls {len(same) + len(moved) + len(worse)} are wrong and a new index links them otherwise; {len(same)} of them are the same in {OLD}, {len(moved)} are wrong there too, but elsewhere, {len(worse)} are not wrong there; {len(away)} more aren\'t right here, but in another version{f", and {len(named)} accepted by name" if named else ""} -> ' + ('BAD' if worse or away else 'ok'))
    for x in RUNNING:
        x.poll() is None and x.kill()
    say(f'RESULT {"BAD not complete: " + str(bad) if bad else "complete"} after {(time.time() - BEGIN) / 60:.1f} min')
    sys.exit(bool(bad))
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$work/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }; done
(cd "$work/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
mkdir -p "$work/old" && tar -xzf "$work/dl/gortex_linux_amd64.tar.gz" -C "$work/old" && cp "$(find "$work/old" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || { echo "RESULT BAD no program"; exit 1; }
versions="v0.64.14=$work/gortex-v0.64.14"
for c in "$base" "$new"; do
  n=${c:0:9}; [ -e "$work/gortex-$n" ] && continue
  git worktree add -q --detach "$work/src-$n" "$c" && (cd "$work/src-$n" && go build -trimpath -o "$work/gortex-$n" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
  versions="$versions,$n=$work/gortex-$n"
done
QUIET=6 python3 -I -u "$work/traps.py" "$work/t" "$versions" 2>&1
