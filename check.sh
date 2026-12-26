#!/bin/bash
# Files are saved with one empty line more, nothing else changes. Which calls are lost, what stands at these places now, and is it the same in older versions?
# Versions: v0.64.14, c24e58779, aa4ddb0e7 and the commit under test, each compared with its own new index. The 20 files are the ones of the check plain-saves-1.
#   end: one line more at the end, each file on its own; top: after the first empty line outside a comment; together: all files at once. A case that stands there twice is run twice.
# It only describes, it has no limit of its own. The lines "==", "TARGET", "ONLY" and "KIND" have the counts, the lines below them the rows: file, line, target before => target after in each version; RESULT complete ends each case.
# Parts: 5, about 60 minutes each
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl" "$work/files" "$work/weak"; export ROWS=$work
new=$(git rev-parse HEAD^); echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
git grep -q "func .*FollowedBy(" "$new" -- internal/resolver/ || { echo "RESULT BAD the choice that joined saves keep is not in the commit under test"; exit 1; }
case "${PART:?}" in
  1) cases="end:commons-lang"; projects="java=apache/commons-lang@9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2" ;;
  2) cases="top:kotlinpoet"; projects="kotlin=square/kotlinpoet@c5bf640d1db3611cc65cdb59199e4db9e312438c" ;;
  3) cases="end:Newtonsoft.Json"; projects="csharp=JamesNK/Newtonsoft.Json@52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa" ;;
  4) cases="together:kotlinx.coroutines together:kotlinx.coroutines"; projects="kotlin=Kotlin/kotlinx.coroutines@c4b492a719ab8e944c183cb7f00d8ba494fc2715" ;;
  5) cases="together:caddy together:caddy top:caddy"; projects="go=caddyserver/caddy@0d98caea58f794f88e709b1bef2880996a471bca" ;;
  *) echo "RESULT BAD no such part"; exit 2 ;;
esac
cat > "$work/files.txt" <<'TXT'
FILES rust | clap | clap_builder/src/builder/command.rs 5157 (top: after line 2), clap_builder/src/builder/arg.rs 4600 (top: after line 11), clap_builder/src/parser/error.rs 936 (top: after line 2), clap_builder/src/parser/matches/arg_matches.rs 622 (top: after line 7), clap_builder/src/builder/value_parser.rs 607 (top: after line 3), clap_derive/src/utils/ty.rs 289 (top: after line 2), clap_lex/src/lib.rs 234 (top: after line 112), clap_builder/src/builder/styled_str.rs 190 (top: after line 3), clap_complete/src/engine/custom.rs 150 (top: after line 5), clap_builder/src/builder/arg_group.rs 130 (top: after line 4), clap_builder/src/builder/possible_value.rs 126 (top: after line 7), clap_builder/src/mkeymap.rs 110 (top: after line 3), clap_builder/src/error/mod.rs 105 (top: after line 2), clap_builder/src/parser/arg_matcher.rs 87 (top: after line 5), clap_builder/src/output/usage.rs 75 (top: after line 5), clap_derive/src/item.rs 71 (top: after line 14), clap_complete/src/engine/candidate.rs 64 (top: after line 3), clap_builder/src/util/flat_set.rs 63 (top: after line 2), clap_builder/src/builder/resettable.rs 61 (top: after line 3), clap_builder/src/builder/styling.rs 57 (top: after line 2)
FILES rust | ratatui | ratatui-core/src/layout/rect.rs 1071 (top: after line 5), ratatui-core/src/buffer/buffer.rs 932 (top: after line 5), ratatui-core/src/style.rs 648 (top: after line 70), ratatui-widgets/src/block.rs 318 (top: after line 7), ratatui-core/src/terminal/frame.rs 315 (top: after line 4), ratatui-core/src/text/span.rs 305 (top: after line 4), ratatui-core/src/style/color.rs 277 (top: after line 2), ratatui-core/src/layout/layout.rs 242 (top: after line 7), ratatui-widgets/src/paragraph.rs 231 (top: after line 8), ratatui-widgets/src/list.rs 220 (top: after line 3), ratatui-core/src/backend/test.rs 213 (top: after line 3), ratatui-core/src/buffer/cell.rs 193 (top: after line 2), ratatui-widgets/src/table/row.rs 169 (top: after line 2), ratatui-widgets/src/chart.rs 135 (top: after line 5), ratatui-core/src/text/line.rs 128 (top: after line 8), ratatui-core/src/terminal/backend.rs 127 (top: after line 4), ratatui-widgets/src/table.rs 113 (top: after line 3), ratatui-core/src/terminal/init.rs 107 (top: after line 6), ratatui-widgets/src/barchart/bar.rs 93 (top: after line 2), ratatui-widgets/src/list/item.rs 85 (top: after line 3)
FILES java | commons-lang | src/main/java/org/apache/commons/lang3/StringUtils.java 2928 (top: after line 18), src/main/java/org/apache/commons/lang3/SystemUtils.java 1844 (top: after line 18), src/main/java/org/apache/commons/lang3/text/StrBuilder.java 1415 (top: after line 18), src/main/java/org/apache/commons/lang3/math/Fraction.java 793 (top: after line 18), src/main/java/org/apache/commons/lang3/Range.java 686 (top: after line 18), src/main/java/org/apache/commons/lang3/ClassUtils.java 666 (top: after line 18), src/main/java/org/apache/commons/lang3/Conversion.java 618 (top: after line 17), src/main/java/org/apache/commons/lang3/ArrayUtils.java 584 (top: after line 18), src/main/java/org/apache/commons/lang3/builder/ToStringBuilder.java 472 (top: after line 18), src/main/java/org/apache/commons/lang3/util/FluentBitSet.java 414 (top: after line 18), src/main/java/org/apache/commons/lang3/text/StrTokenizer.java 398 (top: after line 18), src/test/java/org/apache/commons/lang3/time/FastDateFormat_ZRoundTripTest.java 398 (top: after line 18), src/main/java/org/apache/commons/lang3/reflect/TypeUtils.java 395 (top: after line 18), src/main/java/org/apache/commons/lang3/time/StopWatch.java 374 (top: after line 17), src/main/java/org/apache/commons/lang3/BitField.java 368 (top: after line 17), src/main/java/org/apache/commons/lang3/ObjectUtils.java 343 (top: after line 18), src/main/java/org/apache/commons/lang3/reflect/FieldUtils.java 335 (top: after line 18), src/main/java/org/apache/commons/lang3/math/NumberUtils.java 327 (top: after line 18), src/main/java/org/apache/commons/lang3/mutable/MutableByte.java 319 (top: after line 18), src/main/java/org/apache/commons/lang3/builder/ToStringStyle.java 301 (top: after line 17)
FILES kotlin | kotlinpoet | kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/CodeBlock.kt 320 (top: after line 17), kotlinpoet/src/commonTest/kotlin/com/squareup/kotlinpoet/ValueTypeSpecTest.kt 299 (top: after line 17), kotlinpoet/src/commonTest/kotlin/com/squareup/kotlinpoet/AnnotationSpecTest.kt 213 (top: after line 17), kotlinpoet/src/commonTest/kotlin/com/squareup/kotlinpoet/TypesEclipseTest.kt 183 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/FunSpec.kt 180 (top: after line 17), kotlinpoet/src/commonTest/kotlin/com/squareup/kotlinpoet/AssertThrows.kt 109 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/TypeSpec.kt 97 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/PropertySpec.kt 87 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/FileSpec.kt 85 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/CodeWriter.kt 84 (top: after line 17), interop/kotlin-metadata/src/test/kotlin/com/squareup/kotlinpoet/metadata/specs/MultiClassInspectorTest.kt 68 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/ClassName.kt 65 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/LineWrapper.kt 65 (top: after line 17), kotlinpoet/src/commonTest/kotlin/com/squareup/kotlinpoet/KotlinPoetTest.kt 63 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/AnnotationSpec.kt 62 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/Util.kt 48 (top: after line 17), interop/kotlin-metadata/src/main/kotlin/com/squareup/kotlinpoet/metadata/classinspectors/ClassInspectorUtil.kt 47 (top: after line 17), interop/javapoet/src/main/kotlin/com/squareup/kotlinpoet/javapoet/K2jInterop.kt 43 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/Annotatable.kt 33 (top: after line 17), kotlinpoet/src/commonMain/kotlin/com/squareup/kotlinpoet/NameAllocator.kt 31 (top: after line 17)
FILES csharp | Newtonsoft.Json | Src/Newtonsoft.Json.Tests/TestFixtureBase.cs 4292 (top: after line 25), Src/Newtonsoft.Json/JsonTextReader.cs 890 (top: after line 25), Src/Newtonsoft.Json/JsonTextReader.Async.cs 731 (top: after line 25), Src/Newtonsoft.Json.Tests/Serialization/JsonSerializerTest.cs 518 (top: after line 25), Src/Newtonsoft.Json/Utilities/LinqBridge.cs 411 (top: after line 3), Src/Newtonsoft.Json/JsonReader.Async.cs 376 (top: after line 25), Src/Newtonsoft.Json/JsonReader.cs 352 (top: after line 25), Src/Newtonsoft.Json.Tests/Serialization/DateTimeZoneHandlingTests.cs 349 (top: after line 25), Src/Newtonsoft.Json.Tests/Serialization/ExtensionDataTests.cs 285 (top: after line 25), Src/Newtonsoft.Json/Utilities/TypeExtensions.cs 267 (top: after line 25), Src/Newtonsoft.Json/Bson/BsonReader.cs 224 (top: after line 25), Src/Newtonsoft.Json/Utilities/StringUtils.cs 203 (top: after line 25), Src/Newtonsoft.Json/JsonValidatingReader.cs 198 (top: after line 25), Src/Newtonsoft.Json/Utilities/ValidationUtils.cs 179 (top: after line 25), Src/Newtonsoft.Json.Tests/TestObjects/Ratio.cs 177 (top: after line 25), Src/Newtonsoft.Json.Tests/Serialization/PreserveReferencesHandlingTests.cs 160 (top: after line 25), Src/Newtonsoft.Json/Utilities/ReflectionUtils.cs 157 (top: after line 25), Src/Newtonsoft.Json/JsonWriter.cs 152 (top: after line 25), Src/Newtonsoft.Json/Linq/JObject.cs 152 (top: after line 25), Src/Newtonsoft.Json.Tests/Documentation/Samples/Json/CustomJsonWriter.cs 145 (top: after line 25)
FILES kotlin | kotlinx.coroutines | kotlinx-coroutines-core/benchmarks/jvm/kotlin/kotlinx/coroutines/channels/SimpleChannel.kt 476 (top: after line 2), kotlinx-coroutines-core/common/src/channels/Channel.common.kt 312 (top: after line 3), test-utils/common/src/TestBase.common.kt 198 (top: after line 3), kotlinx-coroutines-core/jvm/src/time/Time.kt 180 (top: after line 2), benchmarks/src/jmh/kotlin/benchmarks/flow/TakeBenchmark.kt 160 (top: after line 2), test-utils/concurrent/src/CountDownLatch.kt 159 (top: after line 2), test-utils/jvm/src/TestBase.kt 151 (top: after line 2), kotlinx-coroutines-core/jvm/test/knit/TestUtil.kt 146 (top: after line 2), kotlinx-coroutines-core/common/src/Job.kt 141 (top: after line 4), kotlinx-coroutines-core/common/test/channels/TestChannelKind.kt 132 (top: after line 2), kotlinx-coroutines-core/common/src/sync/Mutex.kt 110 (top: after line 2), kotlinx-coroutines-core/common/src/Deferred.kt 107 (top: after line 2), kotlinx-coroutines-core/common/src/flow/SharedFlow.kt 106 (top: after line 2), reactive/kotlinx-coroutines-rx2/src/RxObservable.kt 104 (top: after line 2), kotlinx-coroutines-core/common/src/sync/Semaphore.kt 101 (top: after line 2), kotlinx-coroutines-core/benchmarks/jvm/kotlin/kotlinx/coroutines/channels/ChannelProducerConsumerBenchmark.kt 85 (top: after line 2), kotlinx-coroutines-core/common/src/selects/Select.kt 84 (top: after line 2), reactive/kotlinx-coroutines-rx2/test/Check.kt 77 (top: after line 2), reactive/kotlinx-coroutines-rx3/test/Check.kt 77 (top: after line 2), kotlinx-coroutines-core/common/src/flow/operators/Merge.kt 65 (top: after line 4)
FILES go | caddy | caddyconfig/caddyfile/dispenser.go 2737 (top: after line 14), replacer.go 428 (top: after line 14), caddytest/caddytest.go 331 (top: after line 2), context.go 248 (top: after line 14), caddy.go 245 (top: after line 14), modules/caddytls/storage_clean_test.go 245 (top: after line 14), modules/caddyhttp/logging.go 236 (top: after line 14), modules/caddyhttp/errors.go 199 (top: after line 14), modules.go 192 (top: after line 14), modules/caddyhttp/reverseproxy/hosts.go 190 (top: after line 14), modules/caddyhttp/caddyhttp.go 154 (top: after line 14), listeners.go 148 (top: after line 14), modules/caddyhttp/server.go 143 (top: after line 14), caddyconfig/httpcaddyfile/directives.go 142 (top: after line 14), logging.go 119 (top: after line 14), caddyconfig/configadapters.go 111 (top: after line 14), modules/caddyhttp/reverseproxy/selectionpolicies.go 103 (top: after line 14), cmd/main.go 100 (top: after line 14), modules/caddyhttp/idletimeout.go 94 (top: after line 14), cmd/main_test.go 92 (top: after line 2)
TXT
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
cat > "$work/rows.py" <<'PY'
"""usage: rows-top.py <project> [end|top]. One more line at the top (or the end) of 20 files, one after the other: right rows that find_usages no longer lists with us and still lists with v0.64.14; what stands at these places, and after which save"""
import atexit, collections, importlib.util, os, re, pathlib, shutil, sys, time, concurrent.futures
D = os.environ['ROWS']
spec = importlib.util.spec_from_file_location('plain', D + '/plain.py'); m = importlib.util.module_from_spec(spec); spec.loader.exec_module(m)
m.RUNNING, m.GO, m.BEGIN, m.QUIET, m.P = [], {k: os.environ[k] for k in ('GOCACHE', 'GOMODCACHE', 'GOPATH') if k in os.environ}, time.time(), int(os.environ.get('QUIET', '8')), pathlib.Path
A = D + '/'
versions = {}
for x in sys.argv[3:]: k, _, v = x.partition('='); versions[k] = v
R = pathlib.Path(A + f'r{os.getpid()}'); R.mkdir()
atexit.register(lambda: ([x.poll() is None and x.kill() for x in m.RUNNING], shutil.rmtree(R, ignore_errors=True)))
ports = iter(range(36710 + os.getpid() % 90 * 30, 36740 + os.getpid() % 90 * 30))
NAME, CASE = sys.argv[1], sys.argv[2]
line = next(x for x in open(D + '/files.txt') if x.split(' | ')[1] == NAME)
LANG = line.split()[1]; SRC = pathlib.Path(D + '/files/' + NAME)
STEPS = [(f, int(n)) for f, n in re.findall(r'(\S+) \d+ \(top: after line (\d+)\)', line)]
assert 5 <= len(STEPS) <= 20 and all((SRC / f).is_file() for f, _ in STEPS), STEPS
p = m.Plain.__new__(m.Plain); p.files, p.language, p.name, p.lines = SRC, LANG, NAME, {}
see = lambda r: {q for q in r if m.linked(q)} - m.left_out({q: o for q, o in r.items() if m.linked(q)})


ended = lambda b: b + (b'\n' if b.endswith(b'\n') else b'\n\n')


def one(v):
    d = m.Daemon(R / f'd{list(versions).index(v)}', versions[v], next(ports), SRC)
    first = p.rows(d); states, at = [], {}
    if CASE == 'together':
        d.save({f: ended((SRC / f).read_bytes()) for f, _ in STEPS}); states.append(p.rows(d))
    for f, n in STEPS if CASE != 'together' else []:
        text = (SRC / f).read_bytes().split(b'\n')
        if CASE == 'end': d.save({f: ended((SRC / f).read_bytes())})
        else: d.save({f: b'\n'.join(text[:n] + [b''] + text[n:])}); at['repo/' + f] = n
        states.append(p.shift(p.rows(d), at))
    # what find_usages itself lists for the targets that lose rows by my count
    lost = see(first) - see(states[-1]); by = collections.Counter(q[1] for q in lost); told = {}
    for t in [t for t, _ in by.most_common(60)]:
        rows = d.ask([t], True)[0]; told[t] = rows
    d.stop()
    return first, states, told


import pickle
KEEP = D + f'/weak/rows-{CASE}-{NAME}.pickle'
if os.environ.get('AGAIN'):
    out = pickle.load(open(KEEP, 'rb'))
else:
    with concurrent.futures.ThreadPoolExecutor(3) as pool:
        out = dict(zip(versions, pool.map(one, versions)))
    pickle.dump(out, open(KEEP, 'wb'))
changed = lambda f, n: {q for q in f.keys() | n.keys() if f.get(q) != n.get(q)}
site = lambda q: (q[0], q[2], q[3], q[4], m.last(q[1]))
def at_places(rows):
    d = collections.defaultdict(list)
    for r, o in rows.items(): d[site(r)].append((m.plain(r[1]), o))
    return d
table = {v: (at_places(x[0]), at_places(x[1][-1])) for v, x in out.items()}
short = lambda l: ' + '.join(f'{t} [{o}]' for t, o in sorted(l, key=str)[:4]) + (f' and {len(l) - 4} more' if len(l) > 4 else '') or 'no row'
OLD = 'v0.64.14'; kept = see(out[OLD][1][-1])
for v in [x for x in versions if x != OLD]:
    first, states, told = out[v]; now = states[-1]
    gone = {q for q in (see(first) & see(out[OLD][0])) - see(now) if q in kept}
    hidden = {q for q in gone if q in now}
    print(f'== {v}: {len(gone)} rows of {len({q[1] for q in gone})} targets that v0.64.14 still lists, {len(hidden)} of them still linked and only left out')
    right = see(first) & see(out[OLD][0]); all_gone = right - see(now)
    print(f'   right rows lost in all: {len(all_gone)}, {OLD} {len(right - kept)}')
    for t, n in collections.Counter(q[1] for q in gone).most_common(14):
        print(f'   TARGET {m.plain(t)}: {n} lost that {OLD} lists | right and visible before {sum(q[1] == t for q in right)}, of those now {sum(q[1] == t for q in right - all_gone)}, {OLD} now {sum(q[1] == t for q in right & kept)}')
    if v != 'c24e58779':
        a = {q for q in (see(out['c24e58779'][0]) & see(out[OLD][0])) - see(out['c24e58779'][1][-1]) if q in kept}
        print(f'   compared with c24e58779: {len(gone & a)} the same, {len(gone - a)} only here, {len(a - gone)} only in c24e58779')
    for q in sorted(gone, key=lambda q: (q[1], q[3], q[4]))[:80]:
        k = next(i for i, s in enumerate(states) if q not in see(s)); place = lambda s: sorted((m.plain(r[1]), o) for r, o in s.items() if (r[0], r[2], r[3], r[4]) == (q[0], q[2], q[3], q[4]) and m.last(r[1]) == m.last(q[1]))
        rows = told.get(q[1]); row = (q[0], q[3], q[4] + (CASE == 'top' and any('repo/' + f == q[3] and q[4] > n for f, n in STEPS)), q[2])
        listed = 'not asked' if rows is None else 'LISTED' if row in rows[0] else 'not listed'
        over = sorted((r[2], o, m.plain(r[3]), r[4]) for r, o in now.items() if r[1] == q[1] and (m.RANK.get(o, 0) >= 3 or o == 'guess' and r[2] in ('extends', 'implements', 'composes', 'overrides')))[:2] if q in now else ''
        code = p.near(q[3], q[4], m.last(q[1]))[:80] if hasattr(p, 'near') else ''
        print(f'   {q[2]} {m.plain(q[3])}:{q[4]} -> {m.plain(q[1])} | {code} | lost after save {k + 1} of {STEPS[k][0].split("/")[-1]} | find_usages: {listed} {rows and (len(rows[0]), rows[3], rows[4])} | left out because of {over}')
        [print(f'      {x}: {short(table[x][0].get(site(q), []))} => {short(table[x][1].get(site(q), []))}') for x in versions]
# rows that only a version of ours has wrong, place by place, with the targets before and after in every version
olds = {site(q) for q in changed(out[OLD][0], out[OLD][1][-1])}
found = collections.defaultdict(lambda: collections.defaultdict(set))
for v in [x for x in versions if x != OLD]:
    first, now = out[v][0], out[v][1][-1]; a, b = p.places(first), p.places(now)
    only = {q: p.kind(q, first, now, a, b) for q in changed(first, now) if site(q) not in olds}
    for q, k in only.items(): found[k, q[2]][site(q)].add(v)
    print(f'ONLY {v}: {len(only)} rows, {len({site(q) for q in only})} places: ' + ', '.join(f'{k} {t} {n}' for (k, t), n in collections.Counter((k, q[2]) for q, k in only.items()).most_common(12)))
for (k, t), places in sorted(found.items()):
    limit = int(os.environ.get('PLACES', '8' if k == 'another origin' else '170'))
    print(f'KIND {k} | {t}: {len(places)} places, the same in all of ours: {sum(len(w) == len(versions) - 1 for w in places.values())}, printed {min(limit, len(places))}')
    for s in sorted(places, key=lambda s: (s[2], s[3]))[:limit]:
        print(f'  PLACE {m.plain(s[2])}:{s[3]} {s[0].split("::")[-1]} | {p.near(s[2], s[3], s[4]).strip()[:90]} | only in {", ".join(v for v in versions if v in places[s])}')
        for v in versions: print(f'     {v}: {short(table[v][0].get(s, []))} => {short(table[v][1].get(s, []))}')
print('RESULT complete', NAME, CASE, round((time.time() - m.BEGIN) / 60, 1), 'min')
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$work/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }; done
(cd "$work/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
mkdir -p "$work/old" && tar -xzf "$work/dl/gortex_linux_amd64.tar.gz" -C "$work/old" && cp "$(find "$work/old" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || { echo "RESULT BAD no program"; exit 1; }
git worktree prune; args=("v0.64.14=$work/gortex-v0.64.14")
for x in c24e58779=c24e587799cc1f4431eec11e47e4d6da2ecfe00c aa4ddb0e7=aa4ddb0e7f04a582115a2c8f4bf2697472f0679a "tested=$new"; do
  n=${x%%=*}; c=${x#*=}
  git cat-file -e "$c^{commit}" 2>/dev/null || git fetch -q origin "$c" || { echo "RESULT BAD $c is not there"; exit 1; }
  git worktree add -q --detach "$work/src-$n" "$c" && (cd "$work/src-$n" && go build -trimpath -o "$work/gortex-$n" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
  args+=("$n=$work/gortex-$n")
done
for p in $projects; do
  language=${p%%=*}; rest=${p#*=}; name=${rest%@*}; commit=${rest#*@}; files="$work/files/${name#*/}"
  git init -q "$files" && git -C "$files" fetch -q --depth 1 "https://github.com/$name" "$commit" && git -C "$files" checkout -q FETCH_HEAD && [ "$(git -C "$files" rev-parse HEAD)" = "$commit" ] || { echo "RESULT BAD no files of $name"; exit 1; }
  rm -rf "$files/.git"; find "$files" -type l -delete
  [ "$language" = go ] && (cd "$files" && go mod download 2>&1 | tail -2)
done
for f in GOCACHE GOMODCACHE GOPATH; do export "$f=$(go env $f)"; done
bad=0
for c in $cases; do
  echo "######## $c"; QUIET=16 python3 -I -u "$work/rows.py" "${c#*:}" "${c%%:*}" "${args[@]}" 2>&1 || { echo "RESULT BAD $c"; bad=1; }
done
exit $bad
