#!/bin/bash
# The base that linked worktrees share is a copy of the main index, or it is read again from the commit. Only the copy has the links that the
# type analysis found. This compares both: the commit "let the first base wait for pending contract inputs" (change), its parent, v0.64.14 (old)
# and the commit below this branch's own one (new).
# part 1: a small project, two rounds   part 2: two real projects, for Java with the compiler's word on every link
# part 3: v0.64.14 with language servers for TypeScript and Python, three rounds   part 4: v0.64.14 after a commit in the main checkout and after a restart
set -uo pipefail
old=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 parent=fd48f8ebb69d24e6a87224dc62e393e9aa7466b7 change=a8db17cdc1b3e11771b4d00c9f2ffdd6e5b7f670 new=$(git rev-parse HEAD^)
for c in $old $parent $change; do git cat-file -e "$c" 2> /dev/null || git fetch -q origin "$c" || { echo "RESULT BAD: no commit $c"; exit 1; }; done
W=/mnt/types
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2> /dev/null | tail -1 || echo 0)" ] && W=/types
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
export GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE) GOCACHE=$(go env GOCACHE)
case $PART in 1 | 2) order="old parent change" ;; *) order="old" ;; esac
for v in $order; do
  git worktree add -q --detach $W/src-$v "${!v}" && (cd $W/src-$v && go build -trimpath -o $W/gortex-$v ./cmd/gortex) || { echo "RESULT BAD: $v does not build"; exit 1; }
done
cat > $W/Truth.java <<'END'
import com.sun.source.tree.*;
import com.sun.source.util.*;
import java.io.*;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.util.*;
import java.util.stream.*;
import javax.lang.model.element.*;
import javax.lang.model.type.TypeKind;
import javax.tools.*;

/** Writes where every call in the Java sources of a folder goes, as the Java compiler sees it. */
public class Truth {
  static Path root;
  static Trees trees;
  static SourcePositions positions;
  static final Map<Element, String> places = new HashMap<>();
  static int errors, calls;

  static String place(Element e) {
    String known = places.get(e);
    if (known != null) return known;
    String at = "ext";
    TreePath p = trees.getPath(e);
    if (p != null) {
      CompilationUnitTree unit = p.getCompilationUnit();
      long start = positions.getStartPosition(unit, p.getLeaf());
      at = start < 0 ? "?" : file(unit) + ":" + unit.getLineMap().getLineNumber(start);
    } else {
      // Something that the compiler adds to a class of the project, such as values() of an enum, has no place of its own.
      for (Element c = e.getEnclosingElement(); c != null; c = c.getEnclosingElement()) {
        if (trees.getPath(c) != null) { at = "?"; break; }
      }
    }
    places.put(e, at);
    return at;
  }

  static String file(CompilationUnitTree unit) {
    return root.relativize(Paths.get(unit.getSourceFile().toUri())).toString();
  }

  static boolean unclear(Element e) {
    return e == null || e.asType() == null || e.asType().getKind() == TypeKind.ERROR;
  }

  static void write(PrintWriter out, CompilationUnitTree unit, Tree call, Tree named, String name, Set<String> to) {
    LineMap lines = unit.getLineMap();
    long first = positions.getStartPosition(unit, call), last = positions.getEndPosition(unit, named);
    if (first < 0 || last < 0) return;
    calls++;
    out.println("{\"f\":\"" + file(unit) + "\",\"l\":" + lines.getLineNumber(first) + ",\"n\":" + lines.getLineNumber(last) + ",\"m\":\"" + name
        + "\",\"d\":[" + to.stream().map(x -> "\"" + x + "\"").collect(Collectors.joining(",")) + "]}");
  }

  public static void main(String[] a) throws Exception {
    root = Paths.get(a[0]).toRealPath();
    JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
    StandardJavaFileManager files = compiler.getStandardFileManager(null, null, StandardCharsets.UTF_8);
    List<File> sources;
    try (Stream<Path> s = Files.walk(root)) {
      sources = s.filter(p -> p.toString().endsWith(".java") && !p.endsWith("module-info.java") && !p.toString().matches(".*/java[0-9]+/.*")).map(Path::toFile).sorted().collect(Collectors.toList());
    }
    DiagnosticListener<JavaFileObject> note = d -> { if (d.getKind() == Diagnostic.Kind.ERROR) errors++; };
    JavacTask task = (JavacTask) compiler.getTask(new PrintWriter(Writer.nullWriter()), files, note,
        List.of("-proc:none", "-nowarn", "-XDshould-stop.ifError=ATTR", "-XDshould-stop.ifNoError=ATTR", "-Xmaxerrs", "100000", "-classpath", a[2].isEmpty() ? root.toString() : a[2]), null, files.getJavaFileObjectsFromFiles(sources));
    Iterable<? extends CompilationUnitTree> units = task.parse();
    task.analyze();
    trees = Trees.instance(task);
    positions = trees.getSourcePositions();
    try (PrintWriter out = new PrintWriter(Files.newBufferedWriter(Paths.get(a[1])))) {
      for (CompilationUnitTree unit : units) {
        new TreePathScanner<Void, Void>() {
          @Override public Void visitMethodInvocation(MethodInvocationTree n, Void v) {
            ExpressionTree s = n.getMethodSelect();
            Element e = trees.getElement(new TreePath(getCurrentPath(), s));
            String name = s instanceof MemberSelectTree ? ((MemberSelectTree) s).getIdentifier().toString() : s.toString();
            Set<String> to = new TreeSet<>();
            if (unclear(e)) {
              to.add("?");
            } else {
              to.add(place(e));
              if (e.getKind() == ElementKind.CONSTRUCTOR) {  // this(...) or super(...)
                name = e.getEnclosingElement().getSimpleName().toString();
                to.add(place(e.getEnclosingElement()));
              }
            }
            write(out, unit, n, s, name, to);
            return super.visitMethodInvocation(n, v);
          }

          @Override public Void visitNewClass(NewClassTree n, Void v) {
            Tree id = n.getIdentifier();
            while (id instanceof ParameterizedTypeTree || id instanceof AnnotatedTypeTree) {
              id = id instanceof ParameterizedTypeTree ? ((ParameterizedTypeTree) id).getType() : ((AnnotatedTypeTree) id).getUnderlyingType();
            }
            Element type = trees.getElement(new TreePath(getCurrentPath(), id)), made = trees.getElement(getCurrentPath());
            String name = id instanceof MemberSelectTree ? ((MemberSelectTree) id).getIdentifier().toString() : id.toString();
            Set<String> to = new TreeSet<>();
            to.add(unclear(type) ? "?" : place(type));
            if (!unclear(type) && !unclear(made) && type.equals(made.getEnclosingElement())) to.add(place(made));
            write(out, unit, n, id, name, to);
            return super.visitNewClass(n, v);
          }
        }.scan(unit, null);
      }
    }
    System.out.println(sources.size() + " Java files, " + calls + " calls, " + errors + " errors of the compiler");
  }
}
END
if [ "$PART" = 2 ]; then
  git clone -q --depth 1 --branch jsoup-1.18.1 https://github.com/jhy/jsoup $W/jsoup || { echo "RESULT BAD: no jsoup"; exit 1; }
  (cd $W/jsoup && timeout 300 mvn -q -B dependency:build-classpath -DincludeScope=test -Dmdep.outputFile=$W/classpath) 2>&1 | tail -3
  java -Xss256m $W/Truth.java $W/jsoup $W/facts "$(cat $W/classpath 2> /dev/null)" || { echo "RESULT BAD: the compiler said nothing"; exit 1; }
  git -C $W/jsoup status --porcelain | head -3
fi
npm i -g --silent --prefix $W/servers typescript@5 typescript-language-server@4 pyright > /dev/null 2>&1
[ -x $W/servers/bin/typescript-language-server ] && [ -x $W/servers/bin/pyright-langserver ] || { echo "RESULT BAD: no language servers"; exit 1; }
export PART W
cat > $W/types.py <<'PY'
import json, os, pathlib, queue, re, socket, sqlite3, subprocess, sys, threading, time

P, QUIET = pathlib.Path, 12
WAYS = ('Field', 'Result', 'Items', 'Global')


def say(*a):
    print(*a, flush=True)


def git(folder, *a):
    return subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *a], cwd=folder, check=True, capture_output=True, text=True).stdout


class Session:
    """One agent: its own `gortex mcp` process, started in its checkout."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        # Without GORTEX_TOOLS a session only has the short tool names (search, relations, ...).
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env={**daemon.env, 'GORTEX_TOOLS': 'full'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'types', 'version': '1'}}, 300)
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        listed = self.rpc('tools/list', {}, 300)
        names = {t['name'] for t in (listed.get('result') or {}).get('tools', [])}
        if not {'search_symbols', 'get_callers', 'get_test_targets'} <= names:
            say('RESULT BAD: the session does not have the tools that this check asks:', sorted(names)[:60] or json.dumps(listed)[:600])
            os._exit(1)

    def read(self):
        for text in self.p.stdout:
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if 'id' in m and 'method' not in m:
                self.replies.put(m)

    def send(self, m):
        self.p.stdin.write(json.dumps(m) + '\n')
        self.p.stdin.flush()

    def rpc(self, method, params, limit):
        self.n += 1
        start = time.time()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, limit - (time.time() - start)))
            except queue.Empty:
                return {'error': {'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return m

    def tool(self, name, **arguments):
        for _ in range(20):
            m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
            if 'result' in m and not m['result'].get('isError'):
                return '\n'.join(c.get('text', '') for c in m['result'].get('content') or [])
            if (m.get('error') or {}).get('code') in (-32700, -32600, -32601, -32602):
                say(f'RESULT BAD: the daemon does not know the call {name}:', json.dumps(m['error'])[:600])
                os._exit(1)
            time.sleep(1)
        return 'ERROR ' + json.dumps(m.get('error') or m['result'].get('content'))[:300]

    def finds(self, name):
        return re.search(rf'::{name}\b', self.tool('search_symbols', query=name, limit=5, format='json')) is not None

    def callers(self, target):
        """The functions with a link to the target, and the whole answer."""
        text, found = self.tool('get_callers', id=target, depth=1, limit=50, format='json'), {}
        try:
            todo = [json.loads(text)]
        except ValueError:
            return found, text
        while todo:
            x = todo.pop()
            if isinstance(x, dict):
                if x.get('to') == target and x.get('from'):
                    found[re.split('[.:]', x['from'])[-1]] = x.get('origin') or x.get('confidence_label') or '?'
                todo += x.values()
            elif isinstance(x, list):
                todo += x
        return found, text

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary):
        self.root, self.binary = root, binary
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for x in ('home', 'tmp'):
            (root / x).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0')
        self.out = open(root / 'out.txt', 'a')

    def start(self, **more):
        self.p = subprocess.Popen([self.binary, 'daemon', 'start', '--backend-path', str(self.root / 'store.sqlite')], cwd=self.root, env={**self.env, **more},
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT, start_new_session=True)
        begin = time.time()
        while self.control('status') is None:
            if time.time() - begin > 300 or self.p.poll() is not None:
                say('RESULT BAD: the daemon did not answer\n' + (self.root / 'out.txt').read_text(errors='replace')[-3000:])
                os._exit(1)
            time.sleep(.5)
        return self

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'types'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def busy(self):
        pid, ticks = self.p.pid, 0
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid or int(f[3]) == pid:  # the daemon and what it has started
                ticks += int(f[11]) + int(f[12])
        return ticks / os.sysconf('SC_CLK_TCK')

    def rest(self, limit=420):
        """Waits until nothing has been done for a while."""
        begin = rested = time.time()
        used = self.busy()
        while time.time() - begin < limit:
            time.sleep(1)
            before, used = used, self.busy()
            probe = self.control('probe') or {}
            if used - before > .15 or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > QUIET:
                return
        say(f'  (not at rest after {limit} s)')

    def track(self, folder):
        r = subprocess.run([self.binary, 'track', '--loading-wait', '10m', str(folder)], cwd=folder, env=self.env, stdout=subprocess.DEVNULL, stderr=self.out)
        if r.returncode:
            say('RESULT BAD: could not be tracked')
            os._exit(1)
        self.rest()

    def starts(self):
        """The ids of the methods called start, by class."""
        db = sqlite3.connect(f'file:{self.root}/store.sqlite?mode=ro', uri=True, timeout=60)
        ids = {re.split('::', i)[-1].split('.')[0]: i for i, in db.execute("SELECT id FROM nodes WHERE view_gen = 0 AND name IN ('start', 'Start') AND kind IN ('method', 'function')")}
        db.close()
        return ids

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(120)
        except subprocess.TimeoutExpired:
            os.killpg(self.p.pid, 9)
            self.p.wait()


# Every language has two classes with a method start, a file with the types (changed in the test: {T} is the class, {m} its file)
# and a file with the calls (never changed). The classes are called <prefix>Worker and <prefix>Other.
TYPED = {
    'Go': ('Go', 'jobs/service.go', 'jobs/run.go'), 'TypeScript': ('Ts', 'web/service.ts', 'web/run.ts'), 'Java': ('Java', 'java/app/JavaService.java', 'java/app/JavaRun.java'),
    'Python': ('Py', 'py/service.py', 'py/run.py'), 'Rust': ('Rs', 'rust/src/service.rs', 'rust/src/run.rs'), 'C#': ('Cs', 'cs/CsService.cs', 'cs/CsRun.cs'),
    'PHP': ('Php', 'php/service.php', 'php/run.php'), 'Kotlin': ('Kt', 'kt/KtService.kt', 'kt/KtRun.kt'), 'Ruby': ('Rb', 'rb/service.rb', 'rb/run.rb')}
SAME = {
    'go.mod': 'module example.invalid/app\n\ngo 1.21\n',
    'package.json': '{"name": "app", "private": true}\n',
    'tsconfig.json': '{"compilerOptions": {"strict": true, "target": "ES2022", "module": "ES2022", "moduleResolution": "node"}, "include": ["web"]}\n',
    'jobs/worker.go': 'package jobs\n\ntype GoWorker struct{}\n\nfunc (w *GoWorker) Start() {}\n',
    'jobs/other.go': 'package jobs\n\ntype GoOther struct{}\n\nfunc (o *GoOther) Start() {}\n',
    'jobs/run.go': '''package jobs

func goField(s *GoService) {
	s.Job.Start()
}

func goResult(s *GoService) {
	s.Next().Start()
}

func goItems(s *GoService) {
	for _, j := range s.Jobs {
		j.Start()
	}
}

func goGlobal() {
	GoCurrent.Start()
}
''',
    'web/worker.ts': 'export class TsWorker {\n  start(): void {}\n}\n',
    'web/other.ts': 'export class TsOther {\n  start(): void {}\n}\n',
    'web/run.ts': '''import { TsService, tsCurrent } from './service';

export function tsField(s: TsService): void {
  s.job.start();
}

export function tsResult(s: TsService): void {
  s.next().start();
}

export function tsItems(s: TsService): void {
  for (const j of s.jobs) {
    j.start();
  }
}

export function tsGlobal(): void {
  tsCurrent.start();
}
''',
    'java/app/JavaWorker.java': 'package app;\n\npublic class JavaWorker {\n    public void start() {}\n}\n',
    'java/app/JavaOther.java': 'package app;\n\npublic class JavaOther {\n    public void start() {}\n}\n',
    'java/app/JavaRun.java': '''package app;

public class JavaRun {
    void javaField(JavaService s) {
        s.job.start();
    }

    void javaResult(JavaService s) {
        s.next().start();
    }

    void javaItems(JavaService s) {
        for (var j : s.jobs) {
            j.start();
        }
    }

    void javaGlobal() {
        JavaService.current.start();
    }
}
''',
    'py/__init__.py': '',
    'py/worker.py': 'class PyWorker:\n    def start(self) -> None:\n        pass\n',
    'py/other.py': 'class PyOther:\n    def start(self) -> None:\n        pass\n',
    'py/run.py': '''from py.service import PyService, py_current


def pyField(s: PyService) -> None:
    s.job.start()


def pyResult(s: PyService) -> None:
    s.next().start()


def pyItems(s: PyService) -> None:
    for j in s.jobs:
        j.start()


def pyGlobal() -> None:
    py_current.start()
''',
    'rust/Cargo.toml': '[package]\nname = "app"\nversion = "0.1.0"\nedition = "2021"\n',
    'rust/src/lib.rs': 'pub mod other;\npub mod run;\npub mod service;\npub mod worker;\n',
    'rust/src/worker.rs': '#[derive(Default)]\npub struct RsWorker;\n\nimpl RsWorker {\n    pub fn start(&self) {}\n}\n',
    'rust/src/other.rs': '#[derive(Default)]\npub struct RsOther;\n\nimpl RsOther {\n    pub fn start(&self) {}\n}\n',
    'rust/src/run.rs': '''use crate::service::RsService;

pub fn rsField(s: &RsService) {
    s.job.start();
}

pub fn rsResult(s: &RsService) {
    s.next().start();
}

pub fn rsItems(s: &RsService) {
    for j in &s.jobs {
        j.start();
    }
}
''',
    'cs/CsWorker.cs': 'namespace App;\n\npublic class CsWorker\n{\n    public void start() { }\n}\n',
    'cs/CsOther.cs': 'namespace App;\n\npublic class CsOther\n{\n    public void start() { }\n}\n',
    'cs/CsRun.cs': '''namespace App;

public class CsRun
{
    void csField(CsService s)
    {
        s.Job.start();
    }

    void csResult(CsService s)
    {
        s.Next().start();
    }

    void csItems(CsService s)
    {
        foreach (var j in s.Jobs)
        {
            j.start();
        }
    }

    void csGlobal()
    {
        CsService.Current.start();
    }
}
''',
    'php/worker.php': '<?php\n\nclass PhpWorker\n{\n    public function start(): void\n    {\n    }\n}\n',
    'php/other.php': '<?php\n\nclass PhpOther\n{\n    public function start(): void\n    {\n    }\n}\n',
    'php/run.php': '''<?php

function phpField(PhpService $s): void
{
    $s->job->start();
}

function phpResult(PhpService $s): void
{
    $s->next()->start();
}
''',
    'kt/KtWorker.kt': 'package app\n\nclass KtWorker {\n    fun start() {}\n}\n',
    'kt/KtOther.kt': 'package app\n\nclass KtOther {\n    fun start() {}\n}\n',
    'kt/KtRun.kt': '''package app

fun ktField(s: KtService) {
    s.job.start()
}

fun ktResult(s: KtService) {
    s.next().start()
}

fun ktItems(s: KtService) {
    for (j in s.jobs) {
        j.start()
    }
}

fun ktGlobal() {
    ktCurrent.start()
}
''',
    'rb/worker.rb': 'class RbWorker\n  def start\n  end\nend\n',
    'rb/other.rb': 'class RbOther\n  def start\n  end\nend\n',
    'rb/run.rb': '''require_relative 'service'

class RbRun
  def rbResult
    RbService.new.next_job.start
  end
end
''',
}
CHANGED = {
    'jobs/service.go': '''package jobs

type GoService struct {
	Job  *{T}
	Jobs []*{T}
}

func (s *GoService) Next() *{T} { return s.Job }

var GoCurrent = &{T}{}
''',
    'web/service.ts': '''import { {T} } from './{m}';

export class TsService {
  job: {T} = new {T}();
  jobs: {T}[] = [];

  next(): {T} {
    return this.job;
  }
}

export const tsCurrent: {T} = new {T}();
''',
    'java/app/JavaService.java': '''package app;

import java.util.ArrayList;
import java.util.List;

public class JavaService {
    public static {T} current = new {T}();
    public {T} job = new {T}();
    public List<{T}> jobs = new ArrayList<>();

    public {T} next() {
        return job;
    }
}
''',
    'py/service.py': '''from py.{m} import {T}


class PyService:
    job: {T}
    jobs: list[{T}]

    def __init__(self) -> None:
        self.job = {T}()
        self.jobs = []

    def next(self) -> {T}:
        return self.job


py_current: {T} = {T}()
''',
    'rust/src/service.rs': '''use crate::{m}::{T};

#[derive(Default)]
pub struct RsService {
    pub job: {T},
    pub jobs: Vec<{T}>,
}

impl RsService {
    pub fn next(&self) -> &{T} {
        &self.job
    }
}
''',
    'cs/CsService.cs': '''using System.Collections.Generic;

namespace App;

public class CsService
{
    public static {T} Current = new {T}();
    public {T} Job = new {T}();
    public List<{T}> Jobs = new List<{T}>();

    public {T} Next()
    {
        return Job;
    }
}
''',
    'php/service.php': '''<?php

class PhpService
{
    public {T} $job;

    public function next(): {T}
    {
        return $this->job;
    }
}
''',
    'kt/KtService.kt': '''package app

class KtService {
    val job: {T} = {T}()
    val jobs: List<{T}> = listOf()

    fun next(): {T} {
        return job
    }
}

val ktCurrent: {T} = {T}()
''',
    'rb/service.rb': '''require_relative '{m}'

class RbService
  def next_job
    {T}.new
  end
end
''',
}


def write(folder, files):
    for name, text in files.items():
        (folder / name).parent.mkdir(parents=True, exist_ok=True)
        (folder / name).write_text(text)


def types(kind, mark=''):
    """The changed files with Worker or Other as the type everywhere; mark is a new function that shows when a save has arrived."""
    out = {}
    for prefix, path, _ in TYPED.values():
        out[path] = CHANGED[path].replace('{T}', prefix + kind).replace('{m}', kind.lower())
    if mark:
        out['jobs/service.go'] += f'\nfunc {mark}() {{}}\n'
    return out


def project(folder, files):
    folder.mkdir(parents=True)
    write(folder, files)
    git(folder, 'init', '-q', '-b', 'main')
    git(folder, 'add', '-A')
    git(folder, 'commit', '-q', '-m', 'first')
    return folder


def table(title, session, ids):
    """W and O: the call has a link to the method of Worker or Other. Small letters: only named elsewhere in the answer."""
    rows, how = {}, []
    for lang, (prefix, _, _) in TYPED.items():
        rows[lang] = {}
        for letter in 'WO':
            target = ids.get(prefix + {'W': 'Worker', 'O': 'Other'}[letter])
            if not target:
                rows[lang] = {w: '?' for w in WAYS}
                break
            found, text = session.callers(target)
            for way in WAYS:
                name = prefix.lower() + way
                if name in found:
                    rows[lang][way] = rows[lang].get(way, '') + letter
                    how.append(f'{name}->{letter} {found[name]}')
                elif re.search(rf'\b{name}\b', text):
                    rows[lang][way] = rows[lang].get(way, '') + letter.lower()
    say(f'  {title}')
    for lang, row in rows.items():
        say(f'    {lang:11}' + ''.join(f'{way}: {row.get(way, "-"):5}' for way in WAYS))
    say('      ' + '; '.join(sorted(how)))
    return rows


def wait_for(session, daemon, mark):
    begin = time.time()
    while not session.finds(mark):
        if time.time() - begin > 240:
            say(f'  (after 240 s {mark} is still not found)')
            break
        time.sleep(1)
    daemon.rest()


def all_languages(name, binary, root):
    say(f'\n######## {name}: ' + subprocess.run([binary, 'version'], capture_output=True, text=True).stdout.strip().split('\n')[0])
    results = {}
    d = Daemon(root / 'a', binary).start()
    app = project(root / 'a' / 'app', {**SAME, **types('Worker')})
    d.track(app)
    ids = d.starts()
    main = Session(d, app)
    results['new index, before'] = table('1. new index, the type is Worker', main, ids)

    wt = root / 'a' / 'wt'
    git(app, 'worktree', 'add', '-q', '-b', 'saved', str(wt))
    s = Session(d, wt)
    s.finds('goField')
    d.rest()
    table('2. a new worktree, nothing changed yet', s, ids)
    write(wt, types('Other', 'markOne'))
    wait_for(s, d, 'markOne')
    results['worktree, saved'] = table('3. in the worktree, the types saved as Other', s, ids)
    say('  the whole answer for the callers of the old method in the worktree: ' + s.callers(ids['GoWorker'])[1][:1800])
    say('  and for the new method: ' + s.callers(ids['GoOther'])[1][:1800])
    say('  the same in TypeScript, old method: ' + s.callers(ids['TsWorker'])[1][:1200])
    say('  and the new one: ' + s.callers(ids['TsOther'])[1][:1200])
    git(wt, 'commit', '-q', '-am', 'types')
    time.sleep(5)
    d.rest()
    results['worktree, saved and committed'] = table('4. the same, committed', s, ids)
    write(wt, {run: SAME[run] + ('# x\n' if run.endswith(('.py', '.rb')) else '// x\n') for _, _, run in TYPED.values()})
    time.sleep(5)
    d.rest()
    results['worktree, calling files saved too'] = table('5. a comment added to the files with the calls', s, ids)

    git(app, 'branch', 'committed')
    other = root / 'a' / 'other'
    git(app, 'worktree', 'add', '-q', str(other), 'committed')
    write(other, types('Other', 'markTwo'))
    git(other, 'commit', '-q', '-am', 'types')
    git(app, 'worktree', 'remove', '--force', str(other))
    time.sleep(3)
    d.rest()
    third = root / 'a' / 'third'
    git(app, 'worktree', 'add', '-q', str(third), 'committed')
    t = Session(d, third)
    wait_for(t, d, 'markTwo')
    results['worktree of a branch with the commit'] = table('6. a new worktree of a branch that has the change as a commit', t, ids)

    write(app, types('Other', 'markThree'))
    wait_for(main, d, 'markThree')
    results['main checkout, saved'] = table('7. in the main checkout, the types saved as Other', main, ids)
    for x in (main, s, t):
        x.close()
    d.stop()
    d.start()
    d.rest()
    main = Session(d, app)
    results['main checkout, after a restart'] = table('8. the same after a restart of the daemon', main, ids)
    main.close()
    d.stop()
    d.start(GORTEX_WARMUP_FORCE_ENRICH='1')
    d.rest()
    main = Session(d, app)
    results['main checkout, restart with all checks'] = table('9. after a restart with GORTEX_WARMUP_FORCE_ENRICH=1', main, ids)
    write(app, {run: SAME[run] + ('# x\n' if run.endswith(('.py', '.rb')) else '// x\n') for _, _, run in TYPED.values()})
    time.sleep(5)
    d.rest()
    results['main checkout, calling files saved too'] = table('10. a comment added to the files with the calls', main, ids)
    main.close()
    d.stop()

    f = Daemon(root / 'b', binary).start()
    fresh = project(root / 'b' / 'app', {**SAME, **types('Other')})
    f.track(fresh)
    n = Session(f, fresh)
    want = table('11. new index, the type is Other', n, f.starts())
    n.close()
    f.stop()
    log = '\n'.join(p.read_text(errors='replace') for p in (root / 'a').glob('*.log')) + (root / 'a' / 'out.txt').read_text(errors='replace')
    say('  checkers named in the log: ' + ', '.join(sorted(set(re.findall(r'"provider":"([^"]+)"', log)))))

    before = results.pop('new index, before')
    cells = [(lang, way) for lang in TYPED for way in WAYS if before[lang].get(way) == 'W' and want[lang].get(way) == 'O']
    say(f'  --- {name}: calls that a new index links to the right method, before and after: ' + ', '.join(f'{a} {b}' for a, b in cells))
    for step, rows in results.items():
        say(f'  --- {name}: {step}: ' + '; '.join(f'{lang} ' + ','.join(f'{way}={rows[lang].get(way, "-")}' for a, way in cells if a == lang) for lang in dict.fromkeys(a for a, _ in cells)))


# Three cases for Go, each one a commit on its own branch. The first folder is the state of main.
CASES = {
    'own method': {'jobs/own.go': 'package jobs\n\nfunc (w *Embeds) Start() {}\n'},
    'replace line': {'go.mod': 'module example.invalid/app\n\ngo 1.21\n\nrequire example.invalid/lib v0.0.0\n\nreplace example.invalid/lib => ./libtwo\n'},
    'test link': {'jobs/list.go': 'package jobs\n\ntype List struct {\n\tItems []*Plain\n\tName  string\n}\n\nfunc NewList(names ...string) *List { return &List{Items: []*Plain{{}}} }\n'},
}
GO = {
    'go.mod': 'module example.invalid/app\n\ngo 1.21\n\nrequire example.invalid/lib v0.0.0\n\nreplace example.invalid/lib => ./libone\n',
    'libone/go.mod': 'module example.invalid/lib\n\ngo 1.21\n',
    'libone/lib.go': 'package lib\n\ntype Client struct{}\n\nfunc (c *Client) Start() {}\n',
    'libtwo/go.mod': 'module example.invalid/lib\n\ngo 1.21\n',
    'libtwo/lib.go': 'package lib\n\ntype Client struct{}\n\nfunc (c *Client) Start() {}\n',
    'client/client.go': 'package client\n\nimport "example.invalid/lib"\n\nfunc New() *lib.Client { return &lib.Client{} }\n',
    'cmd/use.go': 'package cmd\n\nimport "example.invalid/app/client"\n\nfunc useClient() {\n\tclient.New().Start()\n}\n',
    'jobs/base.go': 'package jobs\n\ntype Base struct{}\n\nfunc (b *Base) Start() {}\n',
    'jobs/embeds.go': 'package jobs\n\ntype Embeds struct{ Base }\n',
    'jobs/run.go': 'package jobs\n\nfunc runEmbeds(w *Embeds) {\n\tw.Start()\n}\n',
    'jobs/plain.go': 'package jobs\n\ntype Plain struct{}\n\nfunc (p *Plain) Start() {}\n',
    'jobs/list.go': 'package jobs\n\ntype List struct {\n\tItems []*Plain\n}\n\nfunc NewList() *List { return &List{Items: []*Plain{{}}} }\n',
    'jobs/list_test.go': 'package jobs\n\nimport "testing"\n\nfunc TestList(t *testing.T) {\n\tfor _, p := range NewList().Items {\n\t\tp.Start()\n\t}\n}\n',
}


def links(session, ids):
    out = []
    for i in ids:
        text, seen = session.tool('get_callers', id=i, depth=1, limit=50, format='json'), set()
        try:
            todo = [json.loads(text)]
        except ValueError:
            todo = []
        while todo:
            x = todo.pop()
            if isinstance(x, dict):
                if x.get('to') == i and x.get('from'):
                    seen.add(f"{x['from'].split('/', 1)[-1]} -{x.get('kind')}-> {x.get('origin') or ''}")
                todo += x.values()
            elif isinstance(x, list):
                todo += x
        tests = session.tool('get_test_targets', ids=i, format='json')
        out.append(f'      {i.split("/", 1)[-1]}: ' + ('; '.join(sorted(seen)) or 'no link') + (' | covered by TestList' if 'TestList' in tests else ''))
    return '\n'.join(out)


def go_cases(name, binary, root):
    say(f'\n######## {name}: ' + subprocess.run([binary, 'version'], capture_output=True, text=True).stdout.strip().split('\n')[0])
    d = Daemon(root / 'a', binary).start()
    app = project(root / 'a' / 'app', GO)
    for case, files in CASES.items():
        git(app, 'checkout', '-q', '-b', case.replace(' ', '-'), 'main')
        write(app, files)
        git(app, 'add', '-A')
        git(app, 'commit', '-q', '-m', case)
        r = subprocess.run(['go', 'vet', './...'], cwd=app, capture_output=True, text=True)
        say(f'  {case}: go vet ' + ('ok' if r.returncode == 0 else r.stderr[-400:]))
    git(app, 'checkout', '-q', 'main')
    d.track(app)
    db = sqlite3.connect(f'file:{d.root}/store.sqlite?mode=ro', uri=True, timeout=60)
    ids = sorted(i for i, in db.execute("SELECT id FROM nodes WHERE view_gen = 0 AND name = 'Start' AND kind IN ('method', 'function')"))
    db.close()
    s = Session(d, app)
    say('  main\n' + links(s, ids))
    s.close()
    for case in CASES:
        branch = case.replace(' ', '-')
        wt = root / 'a' / branch
        git(app, 'worktree', 'add', '-q', str(wt), branch)
        s = Session(d, wt)
        s.finds('runEmbeds')
        time.sleep(5)
        d.rest()
        more = [f'{ids[0].split("/", 1)[0]}/jobs/own.go::Embeds.Start'] if case == 'own method' else []
        say(f'  worktree of the branch "{case}"\n' + links(s, ids + more))
        s.close()
        f = Daemon(root / branch, binary).start()
        fresh = project(root / branch / 'app', {**GO, **CASES[case]})
        f.track(fresh)
        n = Session(f, fresh)
        say(f'  new index of the same files\n' + links(n, ids + more))
        n.close()
        f.stop()
    saves = root / 'a' / 'saves'
    git(app, 'worktree', 'add', '-q', '-b', 'saves', str(saves), 'main')
    for place, folder in (('a worktree', saves), ('the main checkout', app)):
        s = Session(d, folder)
        s.finds('runEmbeds')
        d.rest()
        for case, files in CASES.items():
            write(folder, files)
            time.sleep(5)
            d.rest()
            more = [f'{ids[0].split("/", 1)[0]}/jobs/own.go::Embeds.Start'] if case == 'own method' else []
            say(f'  "{case}" saved in {place}, not committed\n' + links(s, ids + more))
            git(folder, 'checkout', '-q', '--', '.')
            git(folder, 'clean', '-fdq')
            time.sleep(5)
            d.rest()
        s.close()
    d.stop()


KOTLIN = ('Kotlin', 'PHP', 'Go')


def layers(d, title):
    """Which layer holds the two Kotlin files, and the link of the call in each."""
    db = sqlite3.connect(f'file:{d.root}/store.sqlite?mode=ro', uri=True, timeout=60)
    columns = {c[1] for c in db.execute('PRAGMA table_info(edges)')}
    held = {}
    for gen, name in db.execute("SELECT view_gen, name FROM nodes WHERE name IN ('ktResult', 'next') AND file_path LIKE '%.kt'"):
        held.setdefault(gen, []).append('KtRun.kt' if name == 'ktResult' else 'KtService.kt')
    if 'from_id' in columns:
        query = "SELECT view_gen, to_id, origin FROM edges WHERE from_id LIKE '%::ktResult' AND kind = 'calls'"
    else:
        query = ("SELECT view_gen, (SELECT text FROM symbol_ids WHERE key = to_key), origin FROM edges"
                 " WHERE from_key IN (SELECT key FROM symbol_ids WHERE text LIKE '%::ktResult') AND kind = 'calls'")
    links = {}
    for gen, to, origin in db.execute(query):
        links.setdefault(gen, []).append(f'{re.split("/", to)[-1]} [{origin}]')
    db.close()
    for gen in sorted(set(held) | set(links)):
        say(f'      LAYER {title} | {gen}: ' + ', '.join(sorted(held.get(gen, []))) + ' | ktResult calls ' + '; '.join(sorted(links.get(gen, ['nothing']))))


def log(d):
    """How the base was made, in the daemon's own words."""
    n = 0
    for name in ('daemon.log', 'out.txt'):
        text = (d.root / name).read_text(errors='replace') if (d.root / name).exists() else ''
        for line in [x for x in text.splitlines() if 'base source plan' in x or 'base copy' in x][:8]:
            n += 1
            say(f'      LOG {name}: ' + line[:400])
    if not n:
        say('RESULT BAD: no log line about the base; files: ' + ', '.join(f'{x.name} {x.stat().st_size}' for x in d.root.iterdir() if x.is_file()))


def judge(d, name):
    """The links of calls in the main index and in the worktrees' base. With facts of the compiler: how many are right, by the origin of the link."""
    db = sqlite3.connect(f'file:{d.root}/store.sqlite?mode=ro', uri=True, timeout=60)
    text = 'from_id' not in {c[1] for c in db.execute('PRAGMA table_info(edges)')}
    known = dict(db.execute('SELECT key, text FROM symbol_ids')) if text else {}
    sizes = dict(db.execute('SELECT view_gen, count(*) FROM nodes GROUP BY 1'))
    facts = {}
    if os.path.exists(os.environ['W'] + '/facts') and 'jsoup' in name:
        for line in open(os.environ['W'] + '/facts'):
            r = json.loads(line)
            facts.setdefault((r['f'], r['l'], r['n'], r['m']), set()).update(r['d'])
    for gen in [0] + [g for g in sorted(sizes) if g and sizes[g] > sizes[0] / 2][:1]:
        at = {i: (f, a or 0, b or 0) for i, f, a, b in db.execute('SELECT id, file_path, start_line, end_line FROM nodes WHERE view_gen = ?', (gen,))}
        prefix = 'app/' if any(f.startswith('app/') for f, _, _ in at.values()) else ''
        by, count = {}, {}
        for a, b, line, origin in db.execute(f"SELECT {'from_key, to_key' if text else 'from_id, to_id'}, line, ifnull(origin, '') FROM edges WHERE view_gen = ? AND kind IN ('calls', 'instantiates')", (gen,)):
            a, b = (known.get(a, ''), known.get(b, '')) if text else (a, b)
            origin = 'open' if b.startswith('unresolved') else 'outside' if b not in at else origin or 'no mark'
            count[origin] = count.get(origin, 0) + 1
            if b in at:
                by.setdefault((a.split('::')[0], line, re.sub(r'_L[0-9]+$', '', re.split('[.:]', b)[-1])), set()).add((b, origin))
        say(f'COUNT {name} | {"main index" if not gen else "base of the worktrees"} (layer {gen}) | ' + ' '.join(f'{k}={v}' for k, v in sorted(count.items())))
        if facts:
            right, wrong, unclear, calls = {}, {}, 0, 0
            for (f, l, n, m), to in facts.items():
                have = by.get((prefix + f, l, m), set()) | by.get((prefix + f, n, m), set())
                places = [(prefix + x.rsplit(':', 1)[0], int(x.rsplit(':', 1)[1])) for x in to if x not in ('ext', '?')]
                calls += bool(places)
                best = None
                for b, origin in sorted(have):
                    if any(at[b][0] == g and at[b][1] <= k <= at[b][2] for g, k in places):
                        best = origin
                    elif '?' in to:
                        unclear += 1
                    else:
                        wrong[origin] = wrong.get(origin, 0) + 1
                if best:
                    right[best] = right.get(best, 0) + 1
            say(f'JUDGE {name} | {"main index" if not gen else "base of the worktrees"} | calls inside the project {calls} | right {sum(right.values())} {right} | wrong {sum(wrong.values())} {wrong} | not judged {unclear}')
    db.close()


def small(name, binary, root, n):
    say(f'\n######## small project, {name}, round {n}')
    d = Daemon(root / 'a', binary).start()
    app = project(root / 'a' / 'app', {**SAME, **types('Worker')})
    d.track(app)
    wt = root / 'a' / 'wt'
    git(app, 'worktree', 'add', '-q', '-b', 'saved', str(wt))
    s = Session(d, wt)
    s.finds('goField')
    d.rest()
    write(wt, types('Worker', 'markOne'))
    wait_for(s, d, 'markOne')
    d.rest()
    layers(d, 'a save that changes no type')
    s.close()
    d.stop()
    log(d)


def real(name, binary, root, url, tag, path):
    say(f'\n######## {tag}, {name}')
    d = Daemon(root / 'a', binary).start()
    app = root / 'a' / 'app'
    subprocess.run(['git', 'clone', '-q', '--depth', '1', '--branch', tag, url, str(app)], check=True, stderr=subprocess.DEVNULL)
    git(app, 'checkout', '-q', '-b', 'work')
    d.track(app)
    wt = root / 'a' / 'wt'
    git(app, 'worktree', 'add', '-q', '-b', 'saved', str(wt))
    s = Session(d, wt)
    s.finds('anything')
    d.rest()
    (wt / path).write_text((wt / path).read_text() + ('# saved\n' if path.endswith('.py') else '// saved\n'))
    time.sleep(10)
    d.rest()
    s.close()
    d.stop()
    judge(d, f'{tag} {name}')
    log(d)


def rounds(name, binary, root, n, way=''):
    say(f'\n######## {name}, round {n}')
    got = []

    def step(title, session):
        row = table(title, session, ids)
        got.append(f'{title[0]}=' + ' '.join(f'{lang}:' + ''.join({'WO': 'B'}.get(row[lang].get(w, '-'), row[lang].get(w, '-')) for w in WAYS) for lang in KOTLIN))
        layers(d, title[:2])

    d = Daemon(root / 'a', binary).start()
    app = project(root / 'a' / 'app', {**SAME, **types('Worker')})
    d.track(app)
    if way == 'commit':
        write(app, {'jobs/extra.go': 'package jobs\n\nfunc Extra() {}\n'})
        git(app, 'add', '-A')
        git(app, 'commit', '-q', '-m', 'second')
        time.sleep(5)
        d.rest()
    if way == 'restart':
        d.stop()
        d.start()
        d.rest()
    ids = d.starts()
    main = Session(d, app)
    step('1. new index, the type is Worker', main)
    wt = root / 'a' / 'wt'
    git(app, 'worktree', 'add', '-q', '-b', 'saved', str(wt))
    s = Session(d, wt)
    s.finds('goField')
    d.rest()
    write(wt, types('Other', 'markOne'))
    wait_for(s, d, 'markOne')
    step('3. in the worktree, the types saved as Other', s)
    git(wt, 'commit', '-q', '-am', 'types')
    time.sleep(5)
    d.rest()
    step('4. the same, committed', s)
    touched = {run: SAME[run] + ('# x\n' if run.endswith(('.py', '.rb')) else '// x\n') for _, _, run in TYPED.values()}
    write(wt, touched)
    time.sleep(5)
    d.rest()
    step('5. a comment added to the files with the calls', s)
    for number, branch, files, mark in (('6', 'types-only', types('Other', 'markTwo'), 'markTwo'), ('7', 'types-and-calls', {**types('Other', 'markThree'), **touched}, 'markThree')):
        other, third = root / 'a' / f'{branch}-made', root / 'a' / branch
        git(app, 'worktree', 'add', '-q', '-b', branch, str(other))
        write(other, files)
        git(other, 'commit', '-q', '-am', branch)
        git(app, 'worktree', 'remove', '--force', str(other))
        time.sleep(3)
        d.rest()
        git(app, 'worktree', 'add', '-q', str(third), branch)
        t = Session(d, third)
        wait_for(t, d, mark)
        step(f'{number}. a new worktree of a branch with the commit {branch}', t)
        t.close()
    s.close()
    main.close()
    d.stop()
    log(d)
    say(f'ROW {name} {way}, round {n} | ' + ' | '.join(got))


where, part, versions = P(sys.argv[1]), os.environ['PART'], sys.argv[2:]
binary = lambda version: str(where / f'gortex-{version}')
home = os.environ['PATH']
for way in ('', 'servers', 'commit', 'restart'):
    os.environ['PATH'] = home + (':' + str(where / 'servers' / 'bin') if way == 'servers' else '')
    rounds('old', binary('old'), where / f'log-{way or "plain"}', 1, way)
os.environ['PATH'] = home
for version in ('parent', 'change'):
    small(version, binary(version), where / f'{version}-1', 1)
say('RESULT done')
PY
python3 $W/types.py $W $order
