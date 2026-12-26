#!/bin/bash
# Into how many passes does the daemon divide one branch switch, and how many links of calls are missing afterwards? gson 2.8.6 -> 2.11.0, in turn
# with each version, each time with a new store, and the same switch without a change of .gitignore. "missing" counts the calls that a new index of
# 2.11.0 with v0.64.14 links with its best proof and that do not have this target after the switch.
set -uo pipefail
versions="v0.64.14 79cb9625cc7d3d3229c9b965b8348dada9cf6c83 $(git rev-parse HEAD^)"
git fetch -q --no-tags origin "refs/tags/v0.64.14:refs/tags/v0.64.14" 2> /dev/null
W=/mnt/passes
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && W=/passes
sudo mkdir -p $W && sudo chown "$(id -u)" $W || exit 1
for v in $versions; do
  git worktree add -q --detach "$W/src-$v" "$v" && (cd "$W/src-$v" && go build -o "$W/gortex-${v:0:9}" ./cmd/gortex) || { echo "RESULT BAD build of $v"; exit 1; }
  echo "RESULT built ${v:0:9}: $(git log -1 --format='%h %cs %s' "$v" | cut -c1-90)"
done
g=$W/gson; git init -q $g
(cd $g && git fetch -q --no-tags --depth 1 https://github.com/google/gson refs/tags/gson-parent-2.8.6:refs/tags/a refs/tags/gson-parent-2.11.0:refs/tags/b) || { echo "RESULT BAD fetch"; exit 1; }
for x in a b; do mkdir $W/tree-$x; git -C $g archive $x | tar -x -C $W/tree-$x; done
cp -R $W/tree-b $W/tree-c; cp $W/tree-a/.gitignore $W/tree-c/.gitignore
cat > $W/passes.py <<'PY'
import atexit, json, os, pathlib, shutil, sqlite3, subprocess, sys, time
P = pathlib.Path
folder, rounds, first, trees, binaries = P(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]), [P(x) for x in sys.argv[4].split(',')], [P(x) for x in sys.argv[5].split(',')]

def cpu(pid):
    """Seconds that the daemon and its children have used."""
    rows = {}
    for l in subprocess.run(['ps', '-eo', 'pid=,ppid=,cputimes='], capture_output=True, text=True).stdout.split('\n'):
        if l.strip():
            a, b, t = l.split()
            rows[int(a)] = int(b), int(t)
    total, todo = 0, [pid]
    while todo:
        p = todo.pop()
        total += rows.get(p, (0, 0))[1]
        todo += [c for c, (parent, _) in rows.items() if parent == p]
    return total

class Daemon:
    def __init__(self, root, binary, start='a'):
        self.root, self.binary, self.repo, self.store = root, binary, root / 'repo', root / 'store.sqlite'
        for x in ('home', 'tmp', 'repo'):
            (root / x).mkdir(parents=True)
        home = str(root / 'home')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_'))}
        self.env.update({k: home for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0')
        self.git('init', '-q', '-b', 'start', '.')
        for branch, tree in (('c', trees[2]), ('b', trees[1]), ('a', trees[0])):
            for x in self.repo.iterdir():
                if x.name != '.git':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('checkout', '-q', '-B', branch)
            self.git('add', '-A', '-f', '.')
            self.git('commit', '-qm', branch)
        self.git('checkout', '-q', start)
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store)], cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        atexit.register(lambda: self.p.poll() is None and self.p.kill())
        for _ in range(120):
            time.sleep(1)
            if subprocess.run([binary, 'track', '--loading-wait', '30m', str(self.repo)], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0:
                break
        else:
            print('RESULT BAD the repository could not be tracked', (root / 'stdout.txt').read_text()[-1500:])
            sys.exit(1)
        self.rest(15)

    def git(self, *a):
        subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'gc.auto=0', '-c', 'maintenance.auto=false', *a], cwd=self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

    def rest(self, seconds):
        time.sleep(4)
        used, quiet = cpu(self.p.pid), time.time()
        while time.time() - quiet < seconds:
            time.sleep(1)
            now = cpu(self.p.pid)
            if now > used:
                quiet = time.time()
            used = now
            if self.p.poll() is not None:
                print('RESULT BAD the daemon stopped')
                sys.exit(1)

    def calls(self):
        d = sqlite3.connect(f'file:{self.store}?mode=ro', uri=True, timeout=60)
        cols = {r[1] for r in d.execute('pragma table_info(edges)')}
        q = ("SELECT s.text, t.text, p.text, e.line, e.origin FROM edges e JOIN symbol_ids s ON s.key = e.from_key JOIN symbol_ids t ON t.key = e.to_key LEFT JOIN edge_paths p ON p.key = e.file_key"
             " WHERE e.view_gen = 0 AND e.kind = 'calls'" if 'to_key' in cols else "SELECT from_id, to_id, file_path, line, origin FROM edges WHERE view_gen = 0 AND kind = 'calls'")
        found = {(a, b, f, l): o for a, b, f, l, o in d.execute(q)}
        d.close()
        return found

    def stop(self):
        self.p.terminate()
        try:
            self.p.wait(60)
        except subprocess.TimeoutExpired:
            self.p.kill()
            self.p.wait()
        self.log.close()
        for x in ('repo', 'home', 'tmp'):
            shutil.rmtree(self.root / x, ignore_errors=True)
        for x in self.root.glob('store*'):
            x.unlink()

    def switch(self, to):
        log = self.root / 'stdout.txt'
        at, begun = os.path.getsize(log), time.time()
        self.git('checkout', '-q', to)
        took = time.time() - begun
        self.rest(8)
        passes, full, chunk, drains = [], None, None, []
        with open(log, errors='replace') as f:
            f.seek(at)
            for l in f:
                try:
                    e = json.loads(l)
                except ValueError:
                    continue
                m = e.get('msg', '')
                if e.get('phase') == 'resolve_outgoing' and 'incremental phase starting' in m:
                    passes.append(e.get('input_files'))
                if 'event signal lost' in m and full is None:
                    full = e['ts'] - begun
                if 'storm drain starting' in m:
                    drains.append(e.get('paths'))
                if chunk is None and e.get('phase') in ('chunk_parse', 'chunk_prior_graph'):
                    chunk = e['ts'] - begun
        show = lambda x: '-' if x is None else f'{x:.2f}'
        now = self.calls()
        return f'missing {sum(x not in now for x in truth)}, passes {len(passes)} {passes}, change notices {drains} | git took {took:.2f} s, full read ordered at {show(full)}, first files read at {show(chunk)}, load {os.getloadavg()[0]:.0f}'

d = Daemon(folder / 'new-index', binaries[0], 'b')
truth = [x for x, o in d.calls().items() if o == 'ast_resolved' and x[1].startswith('repo/')]
d.stop()
print('RESULT links of calls to compare', len(truth), flush=True)
for n in range(rounds):
    k = (n + first) % len(binaries)
    for to in 'bc':
        ds = [Daemon(folder / f'{n}-{to}-{b.name}', b) for b in binaries[k:] + binaries[:k]]
        for d in ds:
            print(f'RESULT round {n + 1} {d.binary.name.removeprefix("gortex-")} {dict(b="with .gitignore changed", c="with .gitignore the same")[to]}: {d.switch(to)}', flush=True)
        for d in ds:
            d.stop()
PY
b=""; for v in $versions; do b="$b,$W/gortex-${v:0:9}"; done
python3 $W/passes.py $W/run ${ROUNDS:-4} $PART $W/tree-a,$W/tree-b,$W/tree-c ${b#,} || echo "RESULT BAD part $PART"
echo "RESULT part $PART is done"
