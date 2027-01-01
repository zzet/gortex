#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/shared-receivers-broader-r6"
mkdir -p "$LINK_RUN/bin"
base=6078d189758823ad2288b4295e0da2d58380628e
pin=3ea08659a8afe49cb62fad93a65d95d2bfb4cc43
git fetch -q origin +refs/pull/3591/head:refs/remotes/pr/3591
test "$(git rev-parse refs/remotes/pr/3591)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = e769319327817e442f6dd2ebd7850c580db69fe4
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
for release in 15 16; do
  download="$LINK_RUN/release$release"
  asset=gortex_linux_amd64.tar.gz
  mkdir -p "$download"
  prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
  curl -fsSL --retry 2 "$prefix/$asset" -o "$download/$asset"
  curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$download/checksums.txt"
  (cd "$download" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
  binary=$(find "$download" -type f -name gortex -print)
  test -x "$binary"
  printf -v "LINK_RELEASE$release" '%s' "$binary"
  export "LINK_RELEASE$release"
done
fixture() {
  local project=$1 repo=$2 pin=$3
  local dest="$LINK_RUN/$project"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$repo/tar.gz/$pin" -o "$dest/source.tgz"
  gzip -dc "$dest/source.tgz" > "$dest/source.tar"
  test "$(git get-tar-commit-id < "$dest/source.tar")" = "$pin"
  tar -xf "$dest/source.tar" -C "$dest" --strip-components=1 --exclude='source.tar' --exclude='source.tgz'
  rm "$dest/source.tgz" "$dest/source.tar"
}
printf '%s' 'import os, shutil, subprocess, sys, time, urllib.request

def say(*args):
    print(*args, flush=True)

def cpu(pid):
    """CPU seconds of a process and whether it has running children."""
    if os.path.isdir('"'"'/proc/self'"'"'):
        ticks, kids = 0, False
        for d in os.listdir('"'"'/proc'"'"'):
            if d.isdigit():
                try:
                    s = open(f'"'"'/proc/{d}/stat'"'"').read().rsplit('"'"')'"'"', 1)[1].split()
                except OSError:
                    continue
                if int(d) == pid:
                    ticks = int(s[11]) + int(s[12])
                elif int(s[1]) == pid and s[0] != '"'"'Z'"'"':
                    kids = True
        return ticks / os.sysconf('"'"'SC_CLK_TCK'"'"'), kids
    t = subprocess.run(['"'"'ps'"'"', '"'"'-o'"'"', '"'"'time='"'"', '"'"'-p'"'"', str(pid)], capture_output=True, text=True).stdout.strip().split('"'"':'"'"')
    kids = subprocess.run(['"'"'pgrep'"'"', '"'"'-P'"'"', str(pid)], capture_output=True).returncode == 0
    return (sum(float(x) * 60 ** n for n, x in enumerate(reversed(t))) if t != ['"'"''"'"'] else 0), kids


class Daemon:
    def __init__(self, root, binary, port, trees):
        self.root, self.binary, self.port, self.store, self.repo = root, binary, port, root / '"'"'store.sqlite'"'"', root / os.environ.get('"'"'FOLDER'"'"', '"'"'repo'"'"')
        for d in ('"'"'home'"'"', '"'"'tmp'"'"', self.repo.name):
            (root / d).mkdir(parents=True)
        config_root, drop = str(root / '"'"'home'"'"'), ('"'"'GORTEX_'"'"', '"'"'GIT_'"'"', '"'"'XDG_'"'"', '"'"'GITHUB_'"'"', '"'"'RUNNER_'"'"', '"'"'ACTIONS_'"'"')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('"'"'GOCACHE'"'"', '"'"'GOMODCACHE'"'"', '"'"'GOPATH'"'"'):
            self.env[name] = subprocess.run(['"'"'go'"'"', '"'"'env'"'"', name], capture_output=True, text=True, check=True).stdout.strip()
        self.env.update({k: config_root for k in ('"'"'XDG_CONFIG_HOME'"'"', '"'"'XDG_CACHE_HOME'"'"', '"'"'XDG_DATA_HOME'"'"', '"'"'XDG_RUNTIME_DIR'"'"')})
        self.env.update(TMPDIR=str(root / '"'"'tmp'"'"'), GORTEX_DAEMON_SOCKET=str(root / '"'"'d.sock'"'"'), GORTEX_DAEMON_PIDFILE=str(root / '"'"'d.pid'"'"'),
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
        self.git('"'"'init'"'"', '"'"'-q'"'"', '"'"'-b'"'"', '"'"'start'"'"', '"'"'.'"'"')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '"'"'.git'"'"':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('"'"'checkout'"'"', '"'"'-q'"'"', '"'"'-B'"'"', branch)
            self.git('"'"'add'"'"', '"'"'-A'"'"', '"'"'-f'"'"', '"'"'.'"'"')
            self.git('"'"'commit'"'"', '"'"'-qm'"'"', branch)
        self.log = open(root / '"'"'stdout.txt'"'"', '"'"'w'"'"')
        self.p = subprocess.Popen([binary, '"'"'daemon'"'"', '"'"'start'"'"', '"'"'--backend-path'"'"', str(self.store), '"'"'--http-addr'"'"', f'"'"'127.0.0.1:{port}'"'"'],
                                  cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'"'"'http://127.0.0.1:{port}/v1/health'"'"', headers={'"'"'Authorization'"'"': '"'"'Bearer trial-only'"'"'}), timeout=5).status == 200, '"'"'the daemon did not answer'"'"')
        self.wait(lambda: subprocess.run([binary, '"'"'track'"'"', '"'"'--loading-wait'"'"', '"'"'30m'"'"', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, '"'"'the repository could not be tracked'"'"')
        self.settle(15)

    def fail(self, why):
        self.log.flush()
        say(why, '"'"'\n'"'"'.join((self.root / '"'"'stdout.txt'"'"').read_text(errors='"'"'replace'"'"').split('"'"'\n'"'"')[-25:]))
        self.p.poll() is None and self.p.kill()
        sys.exit(1)

    def wait(self, ready, failed, limit=600):
        start = time.time()
        while time.time() - start < limit and self.p.poll() is None:
            try:
                if ready():
                    return
            except OSError:
                pass
            time.sleep(1)
        self.fail(failed)

    def git(self, *a):
        own = ['"'"'-c'"'"', '"'"'user.name=t'"'"', '"'"'-c'"'"', '"'"'user.email=t@example.invalid'"'"', '"'"'-c'"'"', '"'"'core.autocrlf=false'"'"', '"'"'-c'"'"', '"'"'gc.auto=0'"'"', '"'"'-c'"'"', '"'"'maintenance.auto=false'"'"']
        subprocess.run(['"'"'git'"'"', *own, *a], cwd=self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

    def settle(self, seconds, limit=1800):
        """Waits until the daemon has no child process and uses less than a fifth of one CPU for that long."""
        time.sleep(4)
        start = began = time.time()
        used, _ = cpu(self.p.pid)
        while time.time() - began < seconds:
            time.sleep(1)
            now, kids = cpu(self.p.pid)
            if now - used > .2 or kids:
                began = time.time()
            used = now
            if self.p.poll() is not None or time.time() - start > limit:
                self.fail('"'"'the daemon stopped or never went idle'"'"')

    def put(self, tree, name):
        """Writes one file of a tree in one step, or removes it."""
        source, target = tree / name, self.repo / name
        if source.exists():
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, self.root / '"'"'tmp'"'"' / '"'"'next'"'"')
            os.replace(self.root / '"'"'tmp'"'"' / '"'"'next'"'"', target)
        elif target.exists():
            target.unlink()

    def stop(self):
        if self.p.poll() is None:
            subprocess.run([self.binary, '"'"'daemon'"'"', '"'"'stop'"'"'], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                self.p.wait(300)
            except subprocess.TimeoutExpired:
                self.p.kill()
        self.log.close()

' >"$LINK_RUN/portable_links.py"
printf '%s' 'import collections, json, os, pathlib, pickle, re, selectors, shutil, sqlite3, subprocess, sys, time, urllib.request
sys.path.insert(0, str(pathlib.Path(__file__).parent)); a = sys.argv[1:]
import portable_links as L
X = pathlib.Path(os.environ['"'"'LINK_RUN'"'"']); name, ext, port = a[0], tuple(a[2].split('"'"','"'"')), int(a[3]); progs = [p.split('"'"'='"'"',1) for p in a[4:]]
OLD = os.environ['"'"'LINK_RELEASE15'"'"']; src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '"'"'.git'"'"').exists()
root = X / f'"'"'run-{name}'"'"'; assert not root.exists(); root.mkdir(); t0 = time.time()
say = lambda *x: print(time.strftime('"'"'%H:%M:%S'"'"'), name, *x, flush=True)
d = L.Daemon(root, OLD, port, [('"'"'one'"'"', src)])
def q(s):
    c = sqlite3.connect(f'"'"'{d.store.resolve().as_uri()}?mode=ro'"'"', uri=True, timeout=60)
    try: return c.execute(s).fetchall()
    finally: c.close()
def busy():  # processor seconds of the daemon so far
    t = subprocess.run(['"'"'ps'"'"', '"'"'-o'"'"', '"'"'cputime='"'"', '"'"'-p'"'"', str(d.p.pid)], capture_output=True, text=True).stdout.strip()
    return sum(float(x) * 60 ** i for i, x in enumerate(reversed(t.split('"'"':'"'"')))) if t else 0
def rest():
    t, good, last = time.time(), 0, busy()
    while good < 8:  # 12 s without owed work, with an index and with less than 0.15 s processor time per step
        assert time.time() - t < 900 and d.p.poll() is None, '"'"'work still owed or daemon gone'"'"'
        time.sleep(1.5); now = busy()
        try: owed = [r[0] for r in q('"'"'SELECT passes FROM repo_work_outstanding'"'"')]; n = q('"'"'SELECT count(*) FROM edges WHERE view_gen=0'"'"')[0][0]
        except sqlite3.Error: owed, n = ['"'"'?'"'"'], 0
        good = good + 1 if not owed and n and now - last < 0.15 else 0; last = now
    return set(q("SELECT f.text, t.text, e.kind, e.line, coalesce(e.origin,'"'"''"'"') FROM edges e JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0"))
def start(binary):
    d.binary = binary; d.log = open(d.root / '"'"'stdout.txt'"'"', '"'"'a'"'"')
    d.p = subprocess.Popen([binary, '"'"'daemon'"'"', '"'"'start'"'"', '"'"'--backend-path'"'"', str(d.store), '"'"'--http-addr'"'"', f'"'"'127.0.0.1:{port}'"'"'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: d.store.exists() and urllib.request.urlopen(urllib.request.Request(f'"'"'http://127.0.0.1:{port}/v1/health'"'"', headers={'"'"'Authorization'"'"': '"'"'Bearer trial-only'"'"'}), timeout=5).status == 200, '"'"'no answer'"'"')
    return rest()
def clear(): [p.unlink() for p in d.root.glob('"'"'store.sqlite*'"'"')]
mine = lambda s: {r for r in s if r[0].split('"'"'::'"'"')[0].lower().endswith(ext)}
sort = lambda t: '"'"'open'"'"' if '"'"'unresolved::'"'"' in t else '"'"'outside'"'"' if t.startswith(('"'"'external::'"'"', '"'"'ext::'"'"', '"'"'builtin::'"'"', '"'"'module::'"'"')) else '"'"'project'"'"'
count = lambda s: dict(sorted(collections.Counter(f'"'"'{r[2]}/{sort(r[1])}'"'"' for r in s).items()))
def differ(one, two, n=4):
    x, y = ({r[:4] for r in mine(out[k])} for k in (one, two)); say(f'"'"'{one} {len(x)} against {two} {len(y)}: missing'"'"', count(y - x), '"'"'extra'"'"', count(x - y))
    for what, s in (('"'"'missing'"'"', y - x), ('"'"'extra'"'"', x - y)):
        for r in sorted(r for r in s if r[2] in ('"'"'imports'"'"', '"'"'calls'"'"', '"'"'references'"'"'))[:n]: print('"'"'      '"'"', what, *r, flush=True)
out = {}
RANK = {'"'"'lsp_resolved'"'"': 6, '"'"'lsp_dispatch'"'"': 5, '"'"'ast_resolved'"'"': 4, '"'"'ast_inferred'"'"': 3, '"'"'text_matched'"'"': 2, '"'"'speculative'"'"': 1}
def lines(s):  # (from, kind, line) -> {target: rank}
    m = collections.defaultdict(dict)
    for f, t, k, l, o in mine(s):
        if sort(t) != '"'"'open'"'"' and k in ('"'"'calls'"'"', '"'"'tests'"'"', '"'"'arg_of'"'"'): m[f, k, l][t] = max(RANK.get(o, 0), m[f, k, l].get(t, 0))
    return m
def perline(what, base, pr, n=12):  # base, pr: names in out; fewer links or fewer confirmed links on a line = regression
    b, p = lines(out[base]), lines(out[pr]); lost, weaker, swapped, gained = [], [], [], []
    for key in b.keys() | p.keys():
        x, y = b.get(key, {}), p.get(key, {}); miss = [t for t in x if t not in y]
        if len(y) < len(x): lost.append((key, miss))
        elif sum(v >= 5 for v in y.values()) < sum(v >= 5 for v in x.values()): weaker.append((key, [(t, x[t], y.get(t)) for t in x if x[t] >= 5 and y.get(t, 0) < 5]))
        elif miss: swapped.append((key, miss, [t for t in y if t not in x]))
        if len(y) > len(x): gained.append((key, [t for t in y if t not in x]))
    say(f'"'"'PERLINE {what}: {base} -> {pr}: lines {len(b)} -> {len(p)}, fewer links {len(lost)}, fewer confirmed {len(weaker)}, swapped {len(swapped)}, more links {len(gained)}'"'"')
    for w, s in (('"'"'fewer'"'"', lost), ('"'"'weaker'"'"', weaker), ('"'"'swapped'"'"', swapped)):
        for r in sorted(s, key=str)[:n]: print('"'"'      '"'"', w, *r, flush=True)
    return {'"'"'lost'"'"': lost, '"'"'weaker'"'"': weaker, '"'"'swapped'"'"': swapped, '"'"'gained'"'"': gained}
def save_logger(binary, f, old, new):
    with (d.root / '"'"'mcp.log'"'"').open('"'"'a'"'"') as errors, subprocess.Popen(
        [binary, '"'"'mcp'"'"', '"'"'--proxy'"'"', '"'"'--tools'"'"', '"'"'full'"'"'], cwd=d.repo, env=d.env,
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=errors, text=True, bufsize=1,
    ) as client:
        seq = 0
        def request(method, params):
            nonlocal seq
            seq += 1
            notify = method.startswith('"'"'notifications/'"'"')
            message = dict(jsonrpc='"'"'2.0'"'"', method=method, params=params)
            if not notify:
                message['"'"'id'"'"'] = seq
            client.stdin.write(json.dumps(message)+'"'"'\n'"'"')
            client.stdin.flush()
            if notify:
                return None
            with selectors.DefaultSelector() as selector:
                selector.register(client.stdout, selectors.EVENT_READ)
                deadline = time.monotonic() + 180
                while time.monotonic() < deadline and selector.select(max(0, deadline-time.monotonic())):
                    line = client.stdout.readline()
                    if not line:
                        break
                    row = json.loads(line)
                    if row.get('"'"'id'"'"') == seq:
                        if '"'"'error'"'"' in row or row.get('"'"'result'"'"', {}).get('"'"'isError'"'"'):
                            raise RuntimeError(row)
                        return row.get('"'"'result'"'"')
            raise TimeoutError(method)
        request('"'"'initialize'"'"', {'"'"'protocolVersion'"'"':'"'"'2025-11-25'"'"','"'"'capabilities'"'"':{},'"'"'clientInfo'"'"':{'"'"'name'"'"':'"'"'link-verification'"'"','"'"'version'"'"':'"'"'1.0'"'"'}})
        request('"'"'notifications/initialized'"'"', {})
        start_time = time.monotonic()
        request('"'"'tools/call'"'"', {'"'"'name'"'"':'"'"'edit_file'"'"', '"'"'arguments'"'"': {'"'"'path'"'"':str(f), '"'"'old_string'"'"':old, '"'"'new_string'"'"':new}})
        ack = time.monotonic() - start_time
        assert new in f.read_text(encoding='"'"'utf-8'"'"'), f
        rows = rest()
        client.stdin.close()
        client.wait(timeout=15)
        return ack, rows


def witnesses(state, rows):
    if name == '"'"'luarocks'"'"':
        hit = [r for r in rows if r[2] == '"'"'calls'"'"' and r[0].startswith('"'"'repo/src/luarocks/fs/linux.lua::'"'"') and r[3] == 9]
        say('"'"'WITNESS'"'"', state, sorted(hit))
    if name == '"'"'twisted'"'"':
        logger = {r for r in rows if r[2] == '"'"'calls'"'"' and '"'"'/logger/_logger.py::Logger'"'"' in r[1]}
        confirmed = sum(r[4] in ('"'"'ast_resolved'"'"','"'"'lsp_resolved'"'"','"'"'lsp_dispatch'"'"') for r in logger)
        say('"'"'LOGGER'"'"', state, '"'"'calls'"'"', len(logger), '"'"'confirmed'"'"', confirmed)


twice = re.compile(rb'"'"'[.>](\w+)\([^\n]*[.>]\1\('"'"')
try:
    out['"'"'old'"'"'] = rest(); d.stop()
    keep = root / '"'"'kept'"'"'; keep.mkdir()
    for store in d.root.glob('"'"'store.sqlite*'"'"'):
        shutil.copy2(store, keep / store.name)
    clear(); start(os.environ['"'"'LINK_RELEASE16'"'"']); d.stop()
    keep16 = root / '"'"'kept16'"'"'; keep16.mkdir()
    for store in d.root.glob('"'"'store.sqlite*'"'"'):
        shutil.copy2(store, keep16 / store.name)
    files = sorted(p for p in (root / '"'"'repo'"'"').rglob('"'"'*'"'"') if p.is_file() and p.name.lower().endswith(ext))
    double = sorted(files, key=lambda p: (-len(twice.findall(p.read_bytes())), str(p)))[:30]; say('"'"'files'"'"', len(files), '"'"'lines with one name twice in the 30 saved files'"'"', sum(len(twice.findall(p.read_bytes())) for p in double))
    import os
    if os.environ.get('"'"'DELETE'"'"'): target = '"'"'repo/'"'"' + os.environ['"'"'DELETE'"'"']
    else: target = [t for t, _ in collections.Counter(r[1].split('"'"'::'"'"')[0] for r in mine(out['"'"'old'"'"']) if r[2] == '"'"'calls'"'"' and sort(r[1]) == '"'"'project'"'"').most_common() if t.lower().endswith(ext)] or [str(files[0].relative_to(root / '"'"'repo'"'"'))]; target = target[0] if '"'"'/'"'"' in target[0] and target[0].startswith('"'"'repo/'"'"') else '"'"'repo/'"'"' + target[0]
    say('"'"'file to delete'"'"', target)
    f = root / '"'"'repo'"'"' / target.split('"'"'/'"'"', 1)[1]; assert f.is_file(), f; text = f.read_bytes(); end = b'"'"'\n# seen\n'"'"' if ext[0] == '"'"'.py'"'"' else b'"'"'\n-- seen\n'"'"' if ext[0] in ('"'"'.lua'"'"', '"'"'.luau'"'"') else b'"'"'\n// seen\n'"'"'
    for label, binary in progs:
        clear(); [shutil.copy2(p, d.root / p.name) for p in keep.iterdir()]; out['"'"'up-'"'"' + label] = start(binary); d.stop()
        clear(); [shutil.copy2(p, d.root / p.name) for p in keep16.iterdir()]; out['"'"'up16-'"'"' + label] = start(binary); d.stop()
        clear(); t = time.time(); out['"'"'new-'"'"' + label] = start(binary); say(label, f'"'"'new index and rest {time.time() - t:.0f} s'"'"')
        if name == '"'"'twisted'"'"':
            logger_path = d.repo / '"'"'src/twisted/logger/__init__.py'"'"'
            logger_full = '"'"'from ._logger import Logger, _loggerFor'"'"'
            logger_removed = '"'"'from ._logger import _loggerFor  # re-export comparison'"'"'
            ack, removed = save_logger(binary, logger_path, logger_full, logger_removed)
            say('"'"'TIMING'"'"', label, '"'"'remove Logger'"'"', round(ack * 1000, 3), '"'"'ms'"'"')
            out['"'"'logger-removed-'"'"' + label] = removed
            ack, restored = save_logger(binary, logger_path, logger_removed, logger_full)
            say('"'"'TIMING'"'"', label, '"'"'restore Logger'"'"', round(ack * 1000, 3), '"'"'ms'"'"')
            out['"'"'logger-restored-'"'"' + label] = restored
            d.stop(); clear()
            logger_text = logger_path.read_text(encoding='"'"'utf-8'"'"')
            assert logger_text.count(logger_full) == 1
            logger_path.write_text(logger_text.replace(logger_full, logger_removed), encoding='"'"'utf-8'"'"')
            out['"'"'logger-fresh-removed-'"'"' + label] = start(binary)
            d.stop(); clear()
            logger_path.write_text(logger_text, encoding='"'"'utf-8'"'"')
            start(binary)
        texts = {p: p.read_bytes() for p in double}
        for p, x in texts.items(): p.write_bytes(x + end)
        time.sleep(4); out['"'"'saved-'"'"' + label] = rest()
        for p, x in texts.items(): p.write_bytes(x)
        time.sleep(4); rest()
        f.unlink(); time.sleep(4); out['"'"'away-'"'"' + label] = rest(); f.write_bytes(text); time.sleep(4); out['"'"'back-'"'"' + label] = rest(); d.stop()
        out['"'"'restart-'"'"' + label] = start(binary); d.stop()
finally:
    d.stop()
pickle.dump(out, open(X / f'"'"'{name}-10.pkl'"'"', '"'"'wb'"'"')); one, two = progs[0][0], progs[1][0]; res = {}
for step in ('"'"'new'"'"', '"'"'up'"'"', '"'"'up16'"'"', '"'"'saved'"'"', '"'"'away'"'"', '"'"'back'"'"', '"'"'restart'"'"'): res[step] = perline(step, f'"'"'{step}-{one}'"'"', f'"'"'{step}-{two}'"'"')
for step in ('"'"'up'"'"', '"'"'up16'"'"', '"'"'saved'"'"', '"'"'away'"'"', '"'"'back'"'"', '"'"'restart'"'"'):
    for label in (one, two): differ(f'"'"'{step}-{label}'"'"', f'"'"'new-{label}'"'"', 3)
kinds = lambda k: collections.Counter(r[2] for r in {x[:4] for x in out[k]}); x, y = kinds(f'"'"'new-{one}'"'"'), kinds(f'"'"'new-{two}'"'"')
say('"'"'kinds that differ in the new index'"'"', {k: (x[k], y[k]) for k in sorted(x.keys() | y.keys()) if x[k] != y[k]})
for state, rows in out.items():
    witnesses(state, rows)
if name == '"'"'twisted'"'"':
    for label, _ in progs:
        for actual, expected in (('"'"'logger-removed-'"'"', '"'"'logger-fresh-removed-'"'"'), ('"'"'logger-restored-'"'"', '"'"'new-'"'"')):
            differ(actual + label, expected + label, 30)
pickle.dump(res, open(X / f'"'"'{name}-10-lines.pkl'"'"', '"'"'wb'"'"')); say(f'"'"'RESULT done after {time.time() - t0:.0f} s'"'"'); shutil.rmtree(root)
' >"$LINK_RUN/compare.py"
case "$PART" in
  1) project=grpc; repo=grpc/grpc-go; pin=bd239854f0ab7f1ee63457d47f7c1d2675e1f736; ext=.go
     export DELETE=clientconn.go ;;
  2) project=caddy; repo=caddyserver/caddy; pin=0d98caea58f794f88e709b1bef2880996a471bca; ext=.go ;;
  3) project=gson; repo=google/gson; pin=828a97be0f8d58108b140b77df8dc76b657f4a87; ext=.java
     export DELETE=gson/src/main/java/com/google/gson/Gson.java ;;
  4) project=flask; repo=pallets/flask; pin=c12a5d874c5a014495eb2db8a73f40037bc813ac; ext=.py
     export DELETE=src/flask/app.py ;;
  5) project=kotlinpoet; repo=square/kotlinpoet; pin=ab96a8d361a77649368f872c5758548eb8be5d34; ext=.kt ;;
  6) project=composer; repo=composer/composer; pin=d188823570c1b64623d06a411133076d1ddf38d1; ext=.php ;;
  *) exit 2 ;;
esac
fixture "$project" "$repo" "$pin"
python3 -I "$LINK_RUN/compare.py" "$project" "$LINK_RUN/$project" "$ext" 29611 base="$LINK_RUN/bin/base" trial="$LINK_RUN/bin/trial"

python3 - "$LINK_RUN/$project" "$project" <<'PYROWS'
import json, pickle, sys
from pathlib import Path

src, project = Path(sys.argv[1]), sys.argv[2]
# Input was produced by compare.py in this job from read-only daemon observations.
with (src.parent / f"{project}-10-lines.pkl").open("rb") as handle:
    states = pickle.load(handle)
seen = set()
for state, categories in states.items():
    for category, rows in categories.items():
        print("SHARED RECEIVERS DELTA", project, state, category, len(rows), flush=True)
        for item in sorted(rows, key=str)[:30]:
            (caller, kind, lineno), *detail = item
            key = repr((item, category))
            if key in seen:
                continue
            seen.add(key)
            record = {"kind":kind,"caller":caller,"line":lineno,"detail":detail}
            filename = caller.split("::",1)[0].removeprefix("repo/")
            path = (src/filename).resolve()
            if isinstance(lineno, int) and path.is_relative_to(src.resolve()) and path.is_file():
                lines = path.read_text(errors="replace").splitlines()
                if 1 <= lineno <= len(lines):
                    record["source"] = lines[lineno-1].strip()
            print("SHARED RECEIVER ROW",json.dumps(record),flush=True)
PYROWS
