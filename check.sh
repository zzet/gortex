#!/bin/bash
# A short trial of this script, no verdict about any version.
export ONLY_SMALL=1 PART=2
# A new worktree of a generated project on a slowed-down disk, the same machine for all versions, one after the other:
# v0.64.14 and the new version (the commit below this branch's own one).
# Parts 1 and 2: one worktree, the versions in opposite orders. Part 3: two worktrees that are saved to every three seconds.
# Part 4: one worktree and one save in the main checkout two minutes later. Part 5: as part 1, twice, without the disk limit.
# A right answer: a search in the worktree finds a function that only the branch has and none that only the main checkout has.
# Time A: the first right answer, however long it took. Time B: the first one within 5 seconds.
# Rule for parts 1 to 4, fixed before the run: time A and the base at most 10 % later than with v0.64.14. Time B is only shown.
# Each version is watched for the same time, up to 3,600 s. A base that is not published by then counts as over it, a lower limit: only v0.64.14 over
# it is a pass, only the new version over it a fail, both leave the line open.
# Rule for all parts: at most 10 % more data written than with v0.64.14 until everything is at rest.
# Rule for part 5: time A and the time until everything is at rest at most 10 % later than with v0.64.14, with at most 10 % more
# processor time. The time of the base is only shown.
set -uo pipefail
# The fixes that this check is about must be in the commit under test. ONLY_FIXES=<commit> looks for them and does nothing else.
tested=${ONLY_FIXES:-$(git rev-parse HEAD^)}
need() { git grep -q -F -e "$2" "$tested" -- "$3" || { echo "RESULT BAD ${tested:0:12} does not hold a fix that this check is about: $1"; exit 1; }; }
need "a background build waits for the log before its last writes" "startupWALWaitOf(ctx)" internal/graph/store_sqlite/payload_withdrawal.go
need "the copy of the committed base waits for commit layers" "HeldByCommitLayer" internal/indexer/builder_dedicated_claimed.go
need "that wait may take an hour" "claimedBaseCopyLayerWaitLimit = time.Hour" internal/indexer/builder_dedicated_claimed.go
[ -z "${ONLY_FIXES:-}" ] || { echo "the fixes for a new worktree on a slow disk are in ${tested:0:12}"; exit 0; }
PART=$(echo "1 4" | cut -d" " -f"${PART:-1}"); export PART; echo "this machine: part $PART of the comparison"
export END_AT=$(($(date +%s) + 60 * $([ -n "${ONLY_SMALL:-}" ] && echo 26 || echo 168)))   # ONLY_SMALL=1: a trial of this script with a small project, no verdict
fix=$(git rev-parse HEAD^) before=ce73e1d232f6685a415800b7679ff37d7bfc43fb
W=/mnt/cmp
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/cmp
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
df -h $W | tail -1; nproc; free -m | sed -n 2p
# The daemon runs in a control group of its own, whose writes to this disk are limited for the worktree step.
G=/sys/fs/cgroup/slowdisk
echo '+io +memory' | sudo tee /sys/fs/cgroup/cgroup.subtree_control > /dev/null
sudo mkdir -p $G; grep -q io $G/cgroup.controllers || { echo "RESULT BAD no limit for the disk on this machine"; exit 1; }
disk=$(readlink -f "/sys/dev/block/$(findmnt -no MAJ:MIN -T $W | tr -d "[:space:]")"); [ -e "$disk/partition" ] && disk=$(dirname "$disk")
dev=$(cat "$disk/dev") || { echo "RESULT BAD the disk of $W was not found"; exit 1; }
# Little unwritten data in memory, so that a writer feels the slow disk soon.
[ "$PART" = 5 ] || sudo sysctl -q vm.dirty_bytes=33554432 vm.dirty_background_bytes=16777216
echo "disk $(basename "$disk") ($dev)"
(sudo apt-get install -y -q bpftrace || { sudo apt-get update -q; sudo apt-get install -y -q bpftrace; }) > /dev/null 2>&1; command -v bpftrace || echo "no bpftrace: the writes are not split by file"
speed() { bash -c "echo \$\$ | sudo tee $G/cgroup.procs > /dev/null; dd if=/dev/zero of=$W/speed bs=1M count=$1 conv=fdatasync 2>&1 | tail -1"; rm -f $W/speed; }
echo "speed without a limit: $(speed 1024)"
echo "$dev wbps=8388608" | sudo tee $G/io.max > /dev/null; t=$SECONDS; echo "speed with a limit of 8 MiB/s: $(speed 96)"; t=$((SECONDS-t))
echo "$dev wbps=max" | sudo tee $G/io.max > /dev/null
[ $t -ge 9 ] || { echo "RESULT BAD the limit has no effect: 96 MiB took $t s"; exit 1; }
build() { # name, commit
  git worktree add -q --detach "$W/src" "$2" && (cd "$W/src" && git log -1 --format="$1: %h %s" && go build -o "$W/gortex-$1" ./cmd/gortex) || { echo "RESULT BAD build of $1"; exit 1; }
  git worktree remove --force "$W/src"
}
build fix "$fix"; build old v0.64.14; [ "$PART" = 2 ] && build before "$before"; go clean -cache
cat > $W/compare.py <<'PY'
import json, os, pathlib, queue, re, shutil, socket, sqlite3, statistics, struct, subprocess, sys, threading, time
P, QUIET = pathlib.Path, 20
GROUP, DEV = '/sys/fs/cgroup/slowdisk', sys.argv[3]
FOLDERS, FILES = 12 if os.environ.get('ONLY_SMALL') else 120, 50
def say(*a):
    print(*a, flush=True)
def disk(limit):
    subprocess.run(['sudo', 'tee', f'{GROUP}/io.max'], input=f'{DEV} wbps={limit}', text=True, stdout=subprocess.DEVNULL, check=True)
class Session:
    """One agent: its own `gortex mcp` process, started in its checkout."""

    def __init__(self, daemon, cwd):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=open(daemon.root / 'mcp.err', 'a'), text=True, bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'compare', 'version': '1'}}, 300)
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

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
        start = time.perf_counter()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, limit - (time.perf_counter() - start)))
            except queue.Empty:
                return {'error': {'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return m

    def finds(self, name):
        """'yes', 'no' or 'refused', and which data the answer says it comes from."""
        m = self.rpc('tools/call', {'name': 'search', 'arguments': {'operation': 'symbols', 'query': name, 'output': {'format': 'json'}}, '_meta': {'cwd': self.cwd}}, 90)
        if 'result' not in m or m['result'].get('isError'):
            return 'refused', re.sub(r'[0-9]+', 'N', json.dumps(m.get('error') or m['result'].get('content')))[:160]
        note, todo = {}, [m['result']]
        while todo:
            x = todo.pop()
            if isinstance(x, dict):
                if 'requested_view' in x:
                    note = x
                todo += x.values()
            elif isinstance(x, list):
                todo += x
            elif isinstance(x, str) and x[:1] in '{[':
                try:
                    todo.append(json.loads(x))
                except ValueError:
                    pass
        source = 'no note' if not note else f"files ({note['freshness_scope']})" if note.get('freshness_scope') else 'the layer' if note.get('exact') else 'not exact: ' + str(note.get('fallback_reason'))[:80]
        texts = [c.get('text', '') for c in m['result'].get('content') or []]
        return ('yes' if any(re.search('::' + name + r'\b', t) for t in texts) else 'no'), source

    def right(self):
        """Is it the worktree that answers? And what the two answers were."""
        start = time.time()
        a = self.finds('onlyOnBranch3x1')
        half = time.time()
        b = self.finds('onlyOnMain3x1')
        return a[0] == 'yes' and b[0] == 'no', max(half - start, time.time() - half), f'only on the branch: {a[0]} [{a[1]}], only in the main checkout: {b[0]} [{b[1]}]'

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


def disk_written(folder):
    """Bytes that the disk of this folder has written so far, for all programs together. What Linux counts for one process can be several times too high."""
    dev = os.stat(folder).st_dev
    for line in open('/proc/diskstats'):
        f = line.split()
        if (int(f[0]), int(f[1])) == (os.major(dev), os.minor(dev)):
            return int(f[9]) * 512
    raise OSError(f'the disk of {folder} is not in /proc/diskstats')


def disk_now(folder):
    """The same after everything that still waits in memory has been written. Call it before and after a step."""
    os.sync()
    time.sleep(1)
    return disk_written(folder)


class Daemon:
    def __init__(self, root, binary, name):
        self.root, self.binary, self.name = root, binary, name
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        self.env.update({k: str(root / 'home') for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 's'), GORTEX_DAEMON_PIDFILE=str(root / 'p'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'))
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[advice]\n\tdetachedHead = false\n')
        self.store, self.out = root / 'store.sqlite', open(root / f'{name}.txt', 'a')
        self.log, self.rss, self.calls, self.logs, self.amounts = 0, 0, [], [], []
        start = time.time()
        self.p = subprocess.Popen(['bash', '-c', f'echo $$ | sudo tee {GROUP}/cgroup.procs > /dev/null; exec "$0" "$@"', binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        threading.Thread(target=self.watch, daemon=True).start()
        while self.control('status') is None:
            if time.time() - start > 3600 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(.2)
        self.answers = time.time() - start

    def fail(self, why):
        say(f'RESULT BAD {self.name}: {why}', '\n'.join((self.root / f'{self.name}.txt').read_text(errors='replace').split('\n')[-15:]))
        os._exit(1)

    def control(self, kind):
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(120)
        try:
            s.connect(str(self.root / 's'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'compare'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def watch(self):
        """Once a second: committed size of the write-ahead log, memory. Every fifth time: how long `status` takes."""
        i = 0
        while self.p.poll() is None:
            try:
                with open(f'{self.store}-shm', 'rb') as h:
                    head = h.read(20)
                pages, page = struct.unpack('=I', head[16:20])[0], struct.unpack('=H', head[14:16])[0]
                self.logs.append((time.time(), pages * ((page if page != 1 else 65536) + 24)))
                self.log = max(self.log, self.logs[-1][1])
                self.amounts.append((time.time(), self.written(), self.logs[-1][1]))
            except (OSError, struct.error):
                pass
            try:
                self.rss = max(self.rss, int(next(x for x in open(f'/proc/{self.p.pid}/status') if x.startswith('VmRSS')).split()[1]) >> 10)
            except (OSError, StopIteration):
                pass
            i += 1
            if i % 5 == 0:
                threading.Thread(target=self.ask, daemon=True).start()
            time.sleep(1)

    def ask(self):
        start = time.perf_counter()
        answered = self.control('status') is not None
        self.calls.append((time.perf_counter() - start, answered))

    def written(self):
        """by the disk's own count"""
        return disk_written(self.root)

    def counted(self):
        """by the count that Linux keeps for the process"""
        try:
            return int(next(x for x in open(f'/proc/{self.p.pid}/io') if x.startswith('write_bytes')).split()[1])
        except (OSError, StopIteration):
            return 0

    def busy(self):
        pid, ticks, children = self.p.pid, 0, False
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid:
                ticks = int(f[11]) + int(f[12])
            children = children or (int(f[1]) == pid and f[0] != 'Z')
        return ticks / os.sysconf('SC_CLK_TCK'), children

    def begin(self):
        self.log, self.rss, self.calls, self.w0, self.c0, self.t0 = 0, 0, [], disk_now(self.root), self.counted(), time.time()

    def end(self, what, limit=3600):
        """Waits until everything is indexed and the daemon has rested for a while, then prints one line."""
        rested = time.time()
        used, _ = self.busy()
        late = True
        while time.time() - self.t0 < limit and self.p.poll() is None:
            time.sleep(3)
            before, (used, children) = used, self.busy()
            probe = self.control('probe') or {}
            if used - before > .6 or children or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > QUIET:
                late = False
                break
        calls = sorted(s for s, _ in self.calls)
        text = f'ready after {rested - self.t0:.0f} s' if not late else f'NOT READY after {limit} s'
        say(f'RESULT {self.name}, {what}: {text}; log up to {self.log >> 20} MiB; memory up to {self.rss} MiB; written {(disk_now(self.root) - self.w0) / 2**30:.1f} GiB by the disk, {(self.counted() - self.c0) / 2**30:.1f} counted for the process; '
            f'store {self.store.stat().st_size >> 20} MiB; status {len(calls)} calls, median {calls[len(calls) // 2] if calls else 0:.3f} s, longest {calls[-1] if calls else 0:.3f} s, '
            f'{sum(not a for _, a in self.calls)} without answer')
        if self.p.poll() is not None:
            self.fail('the daemon ended')

    def git(self, cwd, *a):
        subprocess.run(['git', *a], cwd=cwd, env=self.env, check=True, capture_output=True)

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(600)
        except subprocess.TimeoutExpired:
            self.p.kill()


def source(folder, file, branch):
    """One module: a class whose methods call other modules, and some functions. The branch changes and adds some."""
    uses = [((folder * 7 + file * 3 + k * 11) % FOLDERS, (file * 5 + k * 17) % FILES) for k in range(5)]
    uses = [u for u in dict.fromkeys(uses) if u != (folder, file)]
    out = [f"import {{ Service{a}x{b}, make{a}x{b} }} from '../part{a}/module{b}';" for a, b in uses]
    me = f'{folder}x{file}'
    out += ['', f'export interface Options{me} {{ name: string; size: number; next?: Options{me}; }}', '', f'export class Service{me} {{', f'  private readonly items: Options{me}[] = [];']
    for k in range(9):
        a, b = uses[k % len(uses)]
        out += [f'  method{k}(input: Options{me}, count = {k}): number {{', f'    const other = new Service{a}x{b}();',
                f'    if (count > {k + (3 if branch else 1)}) {{', f'      return other.method{(k + 1) % 9}(make{a}x{b}(input.name), count - 1) + this.method{(k + 2) % 9}(input, count - 1);', '    }',
                '    this.items.push(input);', f'    return this.items.length + input.size * {k + 2};', '  }']
    out += ['}', '', f'export function make{me}(name: string): Options{me} {{', '  return { name, size: name.length };', '}']
    if not branch:
        out += ['', f'export function onlyOnMain{me}(): number {{', f"  return new Service{me}().method1(make{me}('main'));", '}']
    if branch:
        out += ['', f'export function onlyOnBranch{me}(): number {{', f"  return new Service{me}().method0(make{me}('branch'));", '}']
    return '\n'.join(out) + '\n'
def write(root, branch):
    for a in range(FOLDERS):
        (root / f'src/part{a}').mkdir(parents=True, exist_ok=True)
        for b in range(FILES):
            if not branch or b % 5 < 2:
                (root / f'src/part{a}/module{b}.ts').write_text(source(a, b, branch))
def events(root, since):
    rows, seen = [], set()
    for f in (root / 'daemon.txt', root / 'daemon.log'):
        if not f.exists():
            continue
        for line in open(f, errors='replace'):
            if line in seen or not line.startswith('{'):
                continue
            seen.add(line)
            try:
                j = json.loads(line)
            except ValueError:
                continue
            if isinstance(j.get('ts'), (int, float)) and j['ts'] >= since:
                rows.append(j)
    return sorted(rows, key=lambda j: j['ts'])
class Tail:
    """When a message appeared in the log; reads only what is new since the last look."""
    def __init__(self, root):
        self.at = {root / 'daemon.txt': 0, root / 'daemon.log': 0}
    def find(self, words, since):
        for f, start in self.at.items():
            if not f.exists():
                continue
            with open(f, 'rb') as h:
                h.seek(start)
                new = h.read()
            new = new[:new.rfind(b'\n') + 1]
            self.at[f] = start + len(new)
            for line in new.split(b'\n'):
                if words in line and line.startswith(b'{') and json.loads(line)['ts'] >= since:
                    return json.loads(line)['ts'] - since
        return None
class Layers:
    """Four times a second: which layers and bases the store lists, when each one appeared and in which state it was."""
    def __init__(self, store):
        self.store, self.rows, self.stop = store, {}, threading.Event()
        threading.Thread(target=self.watch, daemon=True).start()
    def watch(self):
        db = None
        while not self.stop.wait(.25):
            try:
                db = db or sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=1, check_same_thread=False)
                listed = db.execute('SELECT generation_id, generation_kind, checkout_id, base_generation_id, state FROM view_generations').fetchall()
                gone = set(self.rows) - {r[0] for r in listed}
                for i, kind, checkout, base, state in listed + [(i, '', '', 0, 'removed') for i in gone]:
                    row = self.rows.setdefault(i, {'kind': kind, 'checkout': checkout or '', 'base': base or 0, 'states': []})
                    if not row['states'] or row['states'][-1][1] != state:
                        row['states'].append((time.time(), state))
            except sqlite3.Error:
                pass
        if db:
            db.close()
    def building(self):
        return any(r['states'][-1][1] == 'building' for r in list(self.rows.values()) if r['kind'] != 'contract_analysis')
    def commits(self, since):
        return [r for i, r in sorted(self.rows.items()) if r['kind'] == 'commit' and r['states'][0][0] >= since - 1]
    def show(self, since):
        for i, r in sorted(self.rows.items()):
            if r['kind'] != 'contract_analysis' and r['states'][-1][0] >= since - 1:
                over = f' over base {r["base"]}' if r['base'] else ' over the main index' if r['kind'] != 'dedicated' else ''
                say(f'          {r["kind"]} layer {i}{over}: ' + ', '.join(f'{state} {t - since:.1f}' for t, state in r['states']))
class Writes:
    """Bytes that the daemon hands to the system by file, from the system's own trace of its write calls: [(time, log, store)]."""
    def __init__(self, pid, store):
        self.rows, self.fds, self.kinds, self.pid, self.store = [], {}, {}, pid, str(store)
        self.p = None
        if not shutil.which('bpftrace'):
            return
        self.p = subprocess.Popen(['sudo', 'bpftrace', '-e', f'tracepoint:syscalls:sys_enter_pwrite64 /pid == {pid}/ {{ @b[args->fd] = sum(args->count); }} interval:s:2 {{ print(@b); printf("--\\n"); }}'],
                                  stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, bufsize=1)
        self.ready = threading.Event()
        threading.Thread(target=self.read, daemon=True).start()
        if not self.ready.wait(60):
            say('  the writes are not split by file: the trace did not start')
    def kind(self, fd):
        if fd not in self.kinds:
            try:
                name = os.readlink(f'/proc/{self.pid}/fd/{fd}')
                self.kinds[fd] = 'log' if name == self.store + '-wal' else 'store' if name == self.store else 'other'
            except OSError:
                return 'other'
        return self.kinds[fd]
    def read(self):
        for line in self.p.stdout:
            m = re.match(r'@b\[(\d+)\]: (\d+)', line)
            if m:
                self.fds[int(m[1])] = int(m[2])
            elif line.startswith('--'):
                sums = {'log': 0, 'store': 0, 'other': 0}
                for fd, n in self.fds.items():
                    sums[self.kind(fd)] += n
                self.rows.append((time.time(), sums['log'], sums['store']))
                self.ready.set()
    def end(self):
        if self.p:
            time.sleep(2.5)
            subprocess.run(['sudo', 'pkill', '-INT', '-P', str(self.p.pid)])
            try:
                self.p.wait(20)
            except subprocess.TimeoutExpired:
                pass
def at(rows, t, i):
    """Value i of the last row until t."""
    got = [r[i] for r in rows if r[0] <= t]
    return got[-1] if got else rows[0][i] if rows else 0
def phases(d, writes, layers, log, since, end):
    """What was written while a layer was built, while the base was made, during both, and in the rest of the time."""
    layer, base, start = [], [], None
    for r in layers.rows.values():
        if r['kind'] in ('commit', 'dirty') and r['states'][0][0] >= since - 1:
            layer.append((r['states'][0][0], next((t for t, s in r['states'] if s != 'building'), end)))
    for j in log:
        m = j.get('msg', '')
        if m == 'claimed dedicated base source plan':
            start = start or (j['ts'], j.get('route'))
            if j.get('route') != start[1]:
                base.append((start[0], j['ts'], start[1]))
                start = (j['ts'], j.get('route'))
        elif start and m.startswith(('initial committed base copy yielded', 'daemon: committed base published')):
            base.append((start[0], j['ts'], start[1]))
            start = None
    if start:
        base.append((start[0], end, start[1]))
    marks = sorted({since, end} | {t for x in layer + base for t in x[:2] if since < t < end})
    sums = {}
    for a, b in zip(marks, marks[1:]):
        middle = (a + b) / 2
        what = ['a layer is built'] * any(x[0] <= middle < x[1] for x in layer)
        what += sorted({'the base is copied' if x[2] == 'copy_generation_zero' else 'the base is read again' for x in base if x[0] <= middle < x[1]})
        row = sums.setdefault(' and '.join(what) or 'neither', [0, 0, 0, 0])
        for i, v in enumerate((b - a, at(d.amounts, b, 1) - at(d.amounts, a, 1), at(writes.rows, b, 1) - at(writes.rows, a, 1), at(writes.rows, b, 2) - at(writes.rows, a, 2))):
            row[i] += v
    g = 2**30
    for what, (s, all_of, to_log, to_store) in sums.items():
        say(f'    WRITTEN while {what}: {s:.0f} s, {all_of / g:.2f} GiB' + (f', of it to the log {to_log / g:.2f}, to the store {to_store / g:.2f}' if writes.rows else ''))
    step = max(60, (end - since) / 25)
    say('    WRITTEN after seconds: ' + ', '.join(f'{k * step:.0f}: {(at(d.amounts, since + k * step, 1) - d.w0) / g:.1f}' for k in range(1, int((end - since) / step) + 1)))
KEEP = ('initial committed base', 'claimed dedicated base source plan', 'checkout coordinator: commit layer', 'indexer: sparse generation closure', 'daemon: committed base published', 'daemon: committed base publication failed')
part, W = sys.argv[1], P(sys.argv[2])
NAMES = {'old': 'v0.64.14', 'before': 'new version without the last change', 'fix': 'new version'}
ORDER = {'1': ['old', 'fix'], '2': ['fix', 'old'], '3': ['old', 'fix'], '4': ['fix', 'old'], '5': ['old', 'fix', 'fix', 'old']}[part]
trees, main_save, slow = 2 if part == '3' else 1, part == '4', part != '5'
say({'1': 'one new worktree', '2': 'one new worktree, opposite order', '3': 'two new worktrees with constant saves',
     '4': 'one new worktree, one save in the main checkout after two minutes', '5': 'one new worktree, no disk limit'}[part])
results, limit, WATCH = {v: [] for v in ORDER}, None, None
END = float(os.environ['END_AT'])
def left():
    return END - time.time()
def processor(pid):
    """Processor time of the daemon and of the programs it has started and waited for, in seconds."""
    try:
        f = open(f'/proc/{pid}/stat').read().rsplit(')', 1)[1].split()
    except OSError:
        return 0
    return sum(map(int, f[11:15])) / os.sysconf('SC_CLK_TCK')
def one(version):
    global limit, WATCH
    began = time.time()
    name, root = NAMES[version], W / 'run'
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir()
    repo = root / 'project'
    repo.mkdir()
    disk('max')
    d = Daemon(root, str(W / f'gortex-{version}'), 'daemon')
    d.git(repo, 'init', '-q', '-b', 'main')
    write(repo, False)
    (repo / 'package.json').write_text('{"name": "project", "version": "1.0.0"}\n')
    d.git(repo, 'add', '-A'); d.git(repo, 'commit', '-q', '-m', 'first')
    d.git(repo, 'checkout', '-q', '-b', 'other'); write(repo, True)
    d.git(repo, 'add', '-A'); d.git(repo, 'commit', '-q', '-m', 'other'); d.git(repo, 'checkout', '-q', 'main')
    d.begin()
    if subprocess.run([d.binary, 'track', '--loading-wait', '60m', str(repo)], cwd=repo, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out).returncode:
        d.fail('the project could not be tracked')
    d.end(f'{name}, first index')
    if WATCH is None:
        # The same time for every round, so that all of them fit: what is left, without the first index of the rounds to come.
        WATCH = min(3600, (left() - (len(ORDER) - 1) * (1.2 * (time.time() - began) + 60)) / len(ORDER) - 90) if slow else 3600
        say(f'  each round is watched for up to {WATCH:.0f} s')
    layers = Layers(d.store)
    time.sleep(2)
    size = d.store.stat().st_size
    if limit is None:
        limit = max(1 << 20, size // 150)
    say(f'  the disk takes {limit / 2**20:.1f} MiB/s from here on; the store has {size >> 20} MiB' if slow else f'  no disk limit; the store has {size >> 20} MiB')
    if slow:
        disk(limit)
    d.begin()
    writes = Writes(d.p.pid, d.store)
    d.begin()
    since, cpu, wrong = d.t0, processor(d.p.pid), 0
    sessions, answered, published, stop = [], [None] * trees, None, threading.Event()
    quick, took, said, slowest = [None] * trees, [0] * trees, [None] * trees, 0
    def look(i, s):
        nonlocal wrong, slowest
        asked = time.time() - since
        right, slower, text = s.right()
        got = time.time() - since
        slowest = max(slowest, slower)
        if text != said[i]:
            say(f'{asked:8.1f}  worktree {i}, the slower answer took {slower:.1f} s: {text}')
            said[i] = text
        wrong += not right and answered[i] is not None
        if right and answered[i] is None:
            answered[i], took[i] = got, slower
        if right and quick[i] is None and slower <= 5:
            quick[i] = got
    for i in range(trees):
        d.git(repo, 'worktree', 'add', '-q', '-b', f'work{i}', str(root / f'tree{i}'), 'other')
    if trees > 1:
        def save():
            n = 0
            while not stop.wait(1.5):
                n += 1
                f = root / f'tree{n % trees}/src/part{n % 7}/module{n % 3}.ts'
                f.write_text(f.read_text() + f'export function saved{n}(): number {{ return {n}; }}\n')
        threading.Thread(target=save, daemon=True).start()
    if main_save:
        def save_main():
            if stop.wait(max(0, since + 120 - time.time())):
                say('  the save in the main checkout came too late: both were finished before')
                return
            f = repo / 'src/part1/module1.ts'
            f.write_text(f.read_text() + 'export function savedInMain(): number { return 1; }\n')
            say(f'{time.time() - since:8.1f}  one file saved in the main checkout')
        threading.Thread(target=save_main, daemon=True).start()
    for i in range(trees):
        sessions.append(Session(d, root / f'tree{i}'))
    tail = Tail(root)
    while time.time() - since < min(2400, WATCH) and d.p.poll() is None:
        for i, s in enumerate(sessions):
            look(i, s)
        published = published or tail.find(b'daemon: committed base published', since)
        if published and all(quick) or left() < 120:
            break
        time.sleep(5 if all(quick) and slow else 1 if slow else .25)
    finished = None
    stop.set()
    # until nothing is left to do: no work, no layer in the making and nothing written for a while
    last, used, asked, put = time.time(), processor(d.p.pid), 0, d.counted()
    while time.time() - last < QUIET and time.time() - since < WATCH and d.p.poll() is None and left() > 60:
        time.sleep(.5)
        before, used = used, processor(d.p.pid)
        old, put = put, d.counted()
        probe = d.control('probe') or {}
        if used - before > .1 or put - old > 1 << 20 or layers.building() or not (probe.get('ready') and probe.get('enriched')):
            last = time.time()
        if time.time() - asked > 3:
            asked = time.time()
            for i, s in enumerate(sessions):
                look(i, s)
    finished = last - since if time.time() - last >= QUIET else None
    cpu = processor(d.p.pid) - cpu
    writes.end()
    stop.set()
    layers.stop.set()
    counted, written = (d.counted() - d.c0) / 2**30, (disk_now(d.root) - d.w0) / 2**30
    log = events(root, since)
    for j in log:
        if j.get('msg', '').startswith(KEEP):
            rest = ' '.join(f'{k}={str(x)[:110]}' for k, x in j.items() if k not in ('ts', 'msg', 'level', 'caller', 'repo', 'graph'))
            size = max((b for t, b in d.logs if j['ts'] - 1.5 <= t <= j['ts'] + 1.5), default=None)
            say(f'{j["ts"] - since:8.1f}  {j["msg"]}  {rest[:420]}' + ('' if size is None else f'  [log {size / 2**20:.0f} MiB]'))
    # also a base that appeared after the first 40 minutes
    published = next((j['ts'] - since for j in log if j.get('msg', '').startswith('daemon: committed base published')), None)
    layers.show(since)
    if finished is None:
        making = [f'{r["kind"]} layer {i}' for i, r in sorted(layers.rows.items()) if r['kind'] != 'contract_analysis' and r['states'][-1][1] == 'building']
        say(f'  STILL TO DO when the time was over, after {time.time() - since:.0f} s: ' + (', '.join(making) or 'no layer in the making') + ('' if published else ', the base is not published'))
    phases(d, writes, layers, log, since, time.time())
    commits = layers.commits(since)
    done = [next((f'{t - since:.0f} s' for t, state in r['states'] if state == 'ready'), 'not finished') for r in commits]
    copies = sum(j.get('msg') == 'claimed dedicated base source plan' and j.get('route') == 'copy_generation_zero' for j in log)
    reads = sum(j.get('msg') == 'claimed dedicated base source plan' and j.get('route') == 'reparse_git_tree' for j in log)
    text = lambda x: 'not yet' if x is None else f'{x:.0f} s'
    say(f'RESULT {name}: A, first right answer after {", ".join(map(text, answered))} (it took {", ".join(f"{x:.1f}" for x in took)} s); B, first right answer within 5 s after {", ".join(map(text, quick))}; base published after {text(published)}; written until everything was at rest {written:.1f} GiB by the own count of the disk ({counted:.1f} counted for the process, can be too high); '
        f'copies started {copies}, read again {reads}, publications failed {sum("committed base publication failed" in j.get("msg", "") for j in log)}; the worktree was built {len(commits)} times, {sum(bool(r["base"]) for r in commits)} of them over the base; '
        f'its layers were finished after {", ".join(done) or "-"}; slowest answer {slowest:.1f} s; '
        + f'everything at rest after {text(finished)}; processor time {cpu:.0f} s; ' + f'answers after the first right one that were refused or not right {wrong}; log up to {d.log >> 20} MiB; memory up to {d.rss} MiB')
    if d.p.poll() is not None:
        d.fail('the daemon ended')
    results[version].append((max(answered) if all(answered) else None, published, written, finished, cpu, max(quick) if all(quick) else None, time.time() - since))
    for s in sessions:
        s.close()
    disk('max')
    d.stop()
for version in ORDER:
    if left() < (600 if slow else max(600, 1.3 * max([r[6] or 0 for x in results.values() for r in x] or [0]))):
        say(f'RESULT {NAMES[version]}: not started, the time is over')
        results[version].append((None,) * 7)
        continue
    one(version)
def middle(version, i):
    got = [r[i] for r in results[version]]
    return None if None in got else statistics.median(got)
def rule(i, what, unit, counts=True):
    old = middle('old', i)
    for version in [v for v in ('fix', 'before') if v in results]:
        new = middle(version, i)
        ran = all(r[6] for v in ('old', version) for r in results[v])
        if ran and None in (old, new):
            over = [n for n, x in (('v0.64.14', old), ('this version', new)) if x is None]
            say(f'RULE {what}, {NAMES[version]}: {" and ".join(over)} not within the time, v0.64.14 {old}, this version {new}: ' + ('only shown' if not counts else 'OPEN' if len(over) == 2 else 'PASS' if old is None else 'FAIL'))
        elif None in (old, new):
            say(f'RULE {what}, {NAMES[version]}: no comparison, v0.64.14 {old}, this version {new}')
        else:
            each = ' (' + ', '.join(f'{r[i]:.1f}' for r in results[version]) + ' against ' + ', '.join(f'{r[i]:.1f}' for r in results['old']) + ')' if len(results['old']) > 1 else ''
            say(f'RULE {what}, {NAMES[version]}: {new:.1f} {unit} against {old:.1f} {unit}, factor {new / max(old, .001):.2f}{each}: ' + ('only shown' if not counts or version == 'before' else 'PASS' if new <= old * 1.1 else 'FAIL'))
rule(0, 'A, first right answer', 's')
rule(5, 'B, first right answer within 5 s', 's', False)
rule(1, 'base published', 's', slow)
rule(2, 'written until everything is at rest', 'GiB')
rule(3, 'everything at rest', 's', not slow)
rule(4, 'processor time', 's', not slow)
PY
python3 $W/compare.py "$PART" "$W" "$dev"; code=$?
[ -z "${ONLY_SMALL:-}" ] || echo "RESULT trial only: the script reached its end with the small project, code $code; no verdict about the version"
exit $code
