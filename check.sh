#!/bin/bash
# Does the daemon come to rest after a branch switch in a C or C++ project? v0.64.14 first (the new version is built meanwhile), then the version below this branch's own commit.
# One home per version: a first index, rest, then "git checkout" of a nearby commit. Nothing is asked after that; the script only looks at the processor time of the daemon.
# If the daemon is busy, it takes three profiles and says what repeats in the log. The base follows if there is time. It was first seen in a repository with a linked worktree,
# so if the new version is at rest without one, both versions do the same switch once more with one: otherwise the run would say nothing.
set -uo pipefail
PLAN=("redis" "fmt")   # the project of each machine
BASE=96f40d0dfdebcbf55f1d92342a4e06420215e1b2
fail() { echo "RESULT BAD $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors"
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN UP_REPO; UP_GOBIN=$(dirname "$(command -v go)"); UP_REPO=$PWD
mkdir -p $U/bin/new $U/bin/base $U/bin/v0.64.14 $U/dl
export UP_NEW; UP_NEW=$(git rev-parse 'HEAD^'); export UP_BASE=$BASE; echo "commit under test: $(git log -1 --format='%H %s' "$UP_NEW" | cut -c1-130)"
step "build the new version, beside the rest"
(git worktree add -q --detach $U/src-new "$UP_NEW" && cd $U/src-new && nice -n 10 go build -trimpath -ldflags "-s -w -X main.version=0.64.15" -o $U/bin/new/building ./cmd/gortex/ && mv $U/bin/new/building $U/bin/new/gortex) >$U/build.txt 2>&1 || touch $U/bin/new/failed &
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || fail "no download of v0.64.14"; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum"
tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl && cp "$(find $U/dl -type f -name gortex | head -1)" $U/bin/v0.64.14/gortex || fail "no program in the file"
echo "language servers in the search path: $(PATH=$UP_GOBIN:/usr/local/bin:/usr/bin:/bin; for s in gopls clangd tsserver typescript-language-server pyright; do command -v $s; done | tr '\n' ' ')."

cat > $U/rest.py <<'END'
import collections, json, os, pathlib, re, shutil, signal, subprocess, sys, time, traceback, urllib.request
P, W, HZ, BEGIN = pathlib.Path, pathlib.Path(os.environ['UPW']), os.sysconf('SC_CLK_TCK'), time.time()
ADDR = {'redis': ('redis/redis', '048c952b2e2625af56ed152431a18556804a322d'), 'fmt': ('fmtlib/fmt', '208219daff58f2a7438f6931cc2ddc358acf33ef')}
BUSY, HOLD, LOOK, FIRST = .25, 45, 300, 75   # at rest: 45 s with less than a quarter of a processor in every 5 s; looked at for 300 s; first profile after 75 s
BAD, TABLE, CHANGED = [], [], []


def say(*a):
    print(*a, flush=True)


def git(*a, cwd):
    return subprocess.run(['git', *a], cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


def stat(f):
    """own time, time of its programs that have ended, parent, name"""
    t = P(f).read_text()
    x = t.rsplit(')', 1)[1].split()
    return (int(x[11]) + int(x[12])) / HZ, (int(x[13]) + int(x[14])) / HZ, int(x[1]), t[t.index('(') + 1:t.rindex(')')]


class Home:
    def __init__(self, v, repo, n):
        self.v, self.repo, self.port, self.d = v, repo, 6100 + n, W / f'h{n}'
        self.home, self.path = self.d / 'h', self.d / repo
        (self.home / 'bin').mkdir(parents=True), (self.d / 'tmp').mkdir()
        shutil.copy2(W / 'bin' / v / 'gortex', self.home / 'bin/gortex')
        subprocess.run(['cp', '-a', str(W / 'src' / repo), str(self.path)], check=True)
        self.env = {'HOME': str(self.home), 'USER': 'user', 'LOGNAME': 'user', 'LANG': 'C.UTF-8', 'SHELL': '/bin/bash', 'TERM': 'dumb', 'TMPDIR': str(self.d / 'tmp'),
                    'PATH': f"{self.home}/bin:{os.environ['UP_GOBIN']}:/usr/local/bin:/usr/bin:/bin", 'GORTEX_DAEMON_PPROF_ADDR': f'127.0.0.1:{self.port}'}
        rc, out = self.run('daemon', 'start', '--detach', '--log-level', 'debug', timeout=600)
        self.pid = next((int(p.name) for p in P('/proc').iterdir() if p.name.isdigit() and self.mine(p)), None)
        if rc or not self.pid:
            raise RuntimeError(f'{v}: the daemon did not start: {out[-400:]}')
        for _ in range(180):   # right after the start, v0.64.14 refuses and asks to try again
            rc, out = self.run('track', str(self.path), timeout=900)
            if not rc or 'retry shortly' not in out:
                break
            time.sleep(1)
        if rc:
            raise RuntimeError(f'{v}: not tracked: {out[-400:]}')

    def mine(self, p):
        try:
            return (p / 'cmdline').read_bytes().split(b'\0')[1:3] == [b'daemon', b'start'] and f'HOME={self.home}'.encode() in (p / 'environ').read_bytes().split(b'\0')
        except OSError:
            return False

    def run(self, *a, cwd=None, timeout=120):
        with open(self.d / 'tmp/out', 'w+') as o:
            try:
                rc = subprocess.run(['gortex', *a], cwd=cwd or self.path, env=self.env, executable=str(self.home / 'bin/gortex'), stdin=subprocess.DEVNULL, stdout=o, stderr=subprocess.STDOUT, timeout=timeout).returncode
            except subprocess.TimeoutExpired:
                rc = -9
            o.seek(0)
            return rc, o.read()

    def times(self):
        """processor time: the daemon itself, its programs that have ended, each program that still runs"""
        own, ended, _, _ = stat(f'/proc/{self.pid}/stat')
        kids, live, todo = collections.defaultdict(list), {}, [self.pid]
        for p in P('/proc').iterdir():
            if p.name.isdigit():
                try:
                    s = stat(p / 'stat')
                    kids[s[2]].append((int(p.name), s))
                except (OSError, ValueError, IndexError):
                    pass
        while todo:
            for k, s in kids.get(todo.pop(), ()):
                live[f'{s[3]} {k}'] = s[0] + s[1]
                todo.append(k)
        return own, ended, live

    def threads(self):
        out = {}
        for p in P(f'/proc/{self.pid}/task').iterdir():
            try:
                out[p.name] = stat(p / 'stat')[0]
            except (OSError, ValueError, IndexError):
                pass
        return out

    def log(self, start=0):
        files = sorted(self.home.rglob('daemon*.log'), key=lambda f: f.stat().st_mtime)
        if not files:
            return 0, []
        with open(files[-1], 'rb') as x:
            x.seek(start)
            return x.tell() + files[-1].stat().st_size - start, x.read().decode(errors='replace').splitlines()

    def stop(self):
        self.run('daemon', 'stop')
        for _ in range(60):
            if not P(f'/proc/{self.pid}').exists():
                return
            time.sleep(.5)
        os.kill(self.pid, signal.SIGKILL)


def profile(h, what, seconds=20):
    """threads, the largest functions with their callers, and what the goroutines do"""
    a = h.threads()
    raw = urllib.request.urlopen(f'http://127.0.0.1:{h.port}/debug/pprof/profile?seconds={seconds}', timeout=seconds + 40).read()
    b = h.threads()
    say(f'THREADS {what} | {len(b)} threads, processor seconds of the busiest in {seconds} s: ' + ' '.join(f'{x:.1f}' for x in sorted((b[k] - a.get(k, 0) for k in b), reverse=True)[:10]))
    f = h.d / 'tmp/cpu'
    f.write_bytes(raw)
    for title, args, n in (('largest functions', ['-top', '-flat', '-nodecount=10'], 18), ('with everything they call', ['-top', '-cum', '-nodecount=60'], 66), ('callers and callees', ['-tree', '-cum', '-nodecount=30'], 130)):
        r = subprocess.run(['go', 'tool', 'pprof', *args, str(f)], capture_output=True, text=True, env={**os.environ, 'HOME': str(W)})
        lines = (r.stdout or r.stderr).splitlines()
        say(f'PROFILE {what} | {title}')
        say('\n'.join('   ' + l[:165] for l in lines[:n]))
        if len(lines) < 5:
            raise RuntimeError('the profile is empty')
    stacks = urllib.request.urlopen(f'http://127.0.0.1:{h.port}/debug/pprof/goroutine?debug=1', timeout=60).read().decode(errors='replace').split('\n\n')
    ours = [(s.split(' @', 1)[0].split()[-1], re.findall(r'gortex/(?:internal|cmd)/([^\s+]+)\+', s)) for s in stacks if s.split(' @', 1)[0].split()]
    ours = [(n, f) for n, f in ours if any(re.match(r'(indexer|resolver|semantic|graph)', x) for x in f)]
    say(f'GOROUTINES {what} | {len(stacks)} different, {len(ours)} of them in the index')
    for n, f in ours[:25]:
        say(f'   {n} x ' + ' < '.join(f[:8])[:400])


def message(l):
    try:
        j = json.loads(l)
        return str(j.get('msg', ''))[:110]
    except ValueError:
        l = re.sub(r'\x1b\[[\d;]*m', '', l)
        l = re.sub(r'^\S*\d\d:\d\d:\d\d\S*\s+', '', l).split('{')[0]
        return re.sub(r'\d+', '#', l).strip()[:110]


def cycle(names):
    """first and last line of one round of what repeats: between the last two lines with the rarest message that came at least three times"""
    many = [m for m, n in collections.Counter(names).items() if n >= 3]
    if not many:
        return None
    m = min(many, key=lambda m: (names.count(m), names.index(m)))
    at = [i for i, x in enumerate(names) if x == m]
    return at[-2], at[-1]


def logs(h, what, start, minutes):
    _, lines = h.log(start)
    names = [message(l) for l in lines]
    say(f'LOG {what} | {len(lines)} lines in {minutes:.1f} minutes, each message with its count per minute:')
    for m, n in collections.Counter(names).most_common(45):
        say(f'   {n / minutes:7.1f}  {m}')
    for f in CHANGED:
        c = collections.Counter(m for m, l in zip(names, lines) if f in l)
        say(f'FILE {what} | {f}: named in {sum(c.values())} lines: {dict(c.most_common(8))}')
    z = cycle(names)
    if z:
        say(f'CYCLE {what} | {z[1] - z[0]} lines from "{names[z[0]]}" to the same message again')
        for l in lines[z[0]:min(z[1] + 1, z[0] + 110)]:
            say('   ' + l.replace(str(h.d), '')[:420])
    else:
        say(f'CYCLE {what} | nothing came three times; the last lines:')
        for l in lines[-40:]:
            say('   ' + l.replace(str(h.d), '')[:420])


def look(h, what, limit=LOOK, deep=True):
    """watch without asking anything; returns seconds until rest, or None"""
    what = f'{h.repo} {h.v}, {what}'
    start, _ = h.log()
    t0, calm, last, was, rows, busiest, done = time.time(), None, h.times(), time.time(), [], collections.Counter(), 0
    begin = last
    while time.time() - t0 < limit:
        if deep and done < 3 and not calm and time.time() - t0 > FIRST + 60 * done:
            done += 1
            try:
                profile(h, f'{what}, {done} of 3, {time.time() - t0:.0f} s after the change')
            except Exception as e:
                BAD.append('profile')
                say('RESULT BAD no profile:', repr(e)[:300])
        time.sleep(5)
        now, t = h.times(), time.time()
        for k in now[2]:
            busiest[k.split()[0]] += max(0, now[2][k] - last[2].get(k, 0))
        used = (now[0] - last[0] + now[1] - last[1] + sum(max(0, now[2][k] - last[2].get(k, 0)) for k in now[2])) / (t - was)
        rows.append(used)
        last, was = now, t
        calm = None if used > BUSY else calm or t
        if calm and t - calm >= HOLD:
            break
    quiet = bool(calm) and was - calm >= HOLD
    rest = max(0, round(calm - t0 - 5)) if quiet else None
    say(f'BUSY {what} | ' + (f'at rest after {rest} s' if quiet else f'NOT at rest after {limit} s') + ' | processors in use, one value for each look: ' + ' '.join(f'{x:.1f}' for x in rows) +
        f' | processor seconds: the daemon itself {last[0] - begin[0]:.0f}, programs that have ended {last[1] - begin[1]:.0f}, still running {dict((k, round(x)) for k, x in busiest.most_common(4))}')
    if deep:
        TABLE.append(f'REST {what}: ' + (f'{rest} s' if quiet else f'no rest within {limit} s'))
        logs(h, what, start, (time.time() - t0) / 60) if not quiet else None
        rc, out = h.run('daemon', 'status')
        say(f'STATUS {what}\n' + '\n'.join('   ' + l[:170] for l in out.splitlines()[:30]))
    return rest


def self_test():
    assert message('{"level":"info","msg":"indexer: a file","path":"x"}') == 'indexer: a file', 'json line'
    assert message('2026-12-24T10:00:00.123Z\tINFO\tindexer: a file\t{"path": "x"}') == 'INFO\tindexer: a file', message('2026-12-24T10:00:00.123Z\tINFO\tindexer: a file\t{"path": "x"}')
    assert cycle(['s', 'a', 'b', 'b', 'a', 'b', 'b', 'a', 'b', 'e']) == (4, 7), 'one round'
    assert cycle(['s', 'a']) is None, 'no round'
    assert stat('/proc/self/stat')[2] == os.getppid(), 'the parent of a process'


def dry_run(h):
    """every step of the evaluation once, on a daemon that has just begun its first index; if one fails, the run ends here instead of after half an hour"""
    CHANGED.append('server.c' if h.repo == 'redis' else 'format.h')
    start = 0
    profile(h, 'DRY RUN', seconds=3)
    if len(h.log()[1]) < 5:
        raise RuntimeError('no log of the daemon found')
    logs(h, 'DRY RUN', start, 1)
    CHANGED.clear()
    say('RESULT ok  dry run of the evaluation')


def project(repo):
    slug, sha = ADDR[repo]
    src = W / 'src' / repo
    src.mkdir(parents=True)
    git('init', '-q', '-b', 'main', cwd=src), git('fetch', '-q', '--depth', '40', f'https://github.com/{slug}', sha, cwd=src), git('checkout', '-q', '-B', 'main', 'FETCH_HEAD', cwd=src)
    line = git('rev-list', '--first-parent', 'HEAD', cwd=src).split()
    near, far = line[min(8, len(line) - 2)], line[min(15, len(line) - 1)]
    changed = git('diff', '--name-only', 'HEAD', near, cwd=src).split()
    say(f'PROJECT {repo} at {sha[:12]}; the switch goes to {near[:12]}:', git('diff', '--shortstat', 'HEAD', near, cwd=src), '|', ' '.join(changed)[:900])
    plan, n, rest = [('v0.64.14', False), ('new', False)], 0, {}
    while plan:
        (v, with_tree), h = plan.pop(0), None
        n += 1
        say(f'== {time.strftime("%T")} {repo} {v}' + (', with a linked worktree' if with_tree else ''))
        try:
            if v == 'new':
                while not (W / 'bin/new/gortex').exists():
                    if (W / 'bin/new/failed').exists() or time.time() - BEGIN > 1500:
                        raise RuntimeError('the build failed: ' + (W / 'build.txt').read_text()[-600:])
                    time.sleep(2)
            if v == 'base':
                subprocess.run(f'git cat-file -e {os.environ["UP_BASE"]} 2>/dev/null || git fetch -q origin {os.environ["UP_BASE"]}; git worktree add -q --detach {W}/src-base {os.environ["UP_BASE"]} && cd {W}/src-base && '
                               f'go build -trimpath -ldflags "-s -w -X main.version=0.64.15" -o {W}/bin/base/gortex ./cmd/gortex/', shell=True, check=True, cwd=os.environ['UP_REPO'])
            h = Home(v, repo, n)
            if n == 1:
                dry_run(h)
            look(h, 'first index', 240, deep=False)
            if with_tree:
                tree = h.d / 'wt' / repo
                git('worktree', 'add', '-q', '--detach', str(tree), far, cwd=h.path)
                rc, out = h.run('query', 'symbol', 'main', cwd=tree)
                say(f'   asked in the worktree, code {rc}: {" ".join(out.split())[:200]}')
                look(h, 'a new linked worktree', 180, deep=False)
            CHANGED[:] = changed
            git('checkout', '-q', '--detach', near, cwd=h.path)
            rest[v, with_tree] = look(h, 'branch switch' + (', with a linked worktree' if with_tree else ''))
            if (v, with_tree) == ('new', False):
                plan += [('v0.64.14', True), ('new', True)] if rest[v, False] is not None else [('base', False)] if time.time() - BEGIN < 13 * 60 else []
        except Exception:
            traceback.print_exc()
            BAD.append(v)
            say(f'RESULT BAD {repo} {v}: stopped by an error')
            if n == 1 and not TABLE:
                raise SystemExit(1)
        finally:
            if h:
                h.stop()
                shutil.rmtree(h.d, ignore_errors=True)
            else:
                subprocess.run(['pkill', '-f', 'gortex daemon'])
        say('\n'.join(TABLE))


if __name__ == '__main__':
    self_test()
    project(sys.argv[1])
    say('\nRESULT', f'BAD {len(BAD)} errors' if BAD else 'complete, the answer is in the REST lines')
    sys.exit(bool(BAD))
END
step "the look"
python3 -I $U/rest.py ${PLAN[$((${PART:-1} - 1))]}
