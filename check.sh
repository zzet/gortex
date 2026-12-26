#!/bin/bash
# Three unrelated repositories one after the other in one store, and the third one alone (issue #3195).
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m
mkdir -p "$work/src"
new=$(git rev-parse HEAD^); echo "tested: $new"
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
cat > "$work/repos.py" <<'PY'
"""How long does a new repository take when the store already holds unrelated ones?

repos.py <work folder> <name> <program> <port> <repository>...   tracks the repositories one after the other in one
daemon and prints, for each, the seconds until `track` returns, until the daemon is idle, and its processor seconds."""
import os, pathlib, shutil, subprocess, sys, time, urllib.request

P = pathlib.Path
work, name, binary, port, repos = P(sys.argv[1]).resolve(), sys.argv[2], sys.argv[3], int(sys.argv[4]), [P(x).resolve() for x in sys.argv[5:]]
IDLE = 15


def cpu(pid):
    t = subprocess.run(['ps', '-o', 'time=', '-p', str(pid)], capture_output=True, text=True).stdout.strip()
    days, _, t = t.rpartition('-')
    return sum(float(x) * 60 ** n for n, x in enumerate(reversed(t.split(':')))) + 86400 * int(days or 0) if t else 0


root = work / name
shutil.rmtree(root, ignore_errors=True)
for d in ('home', 'tmp'):
    (root / d).mkdir(parents=True)
home = str(root / 'home')
env = {k: v for k, v in os.environ.items() if not k.startswith(('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_'))}
for key in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
    env[key] = subprocess.run(['go', 'env', key], capture_output=True, text=True, check=True).stdout.strip()
env.update({k: home for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'),
           GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0')
out = open(root / 'stdout.txt', 'w')
p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite'), '--http-addr', f'127.0.0.1:{port}'],
                     cwd=root, env=env, stdin=subprocess.DEVNULL, stdout=out, stderr=subprocess.STDOUT)
try:
    start = time.time()
    while True:
        try:
            if urllib.request.urlopen(f'http://127.0.0.1:{port}/v1/health', timeout=5).status == 200:
                break
        except OSError:
            pass
        if time.time() - start > 120 or p.poll() is not None:
            sys.exit('RESULT BAD the daemon did not answer')
        time.sleep(.5)
    for n, repo in enumerate(repos, 1):
        began, used = time.time(), cpu(p.pid)
        r = subprocess.run([binary, 'track', '--loading-wait', '40m', str(repo)], cwd=repo, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        if r.returncode:
            sys.exit(f'RESULT BAD {name} {repo.name}: {r.stderr[-400:]}')
        done, last, before = time.time(), time.time(), cpu(p.pid)
        while time.time() - last < IDLE:
            time.sleep(1)
            now = cpu(p.pid)
            if now - before > .2:
                last = time.time()
            before = now
            if time.time() - began > 3000 or p.poll() is not None:
                sys.exit(f'RESULT BAD {name} {repo.name}: the daemon stopped or never went idle')
        size = sum(f.stat().st_size for f in root.glob('store.sqlite*')) / 1e6
        print(f'ROW {name:12} {n} {repo.name:16} tracked {done - began:7.1f} s   idle {last - began:7.1f} s   processor {before - used:7.1f} s   store {size:6.0f} MB', flush=True)
finally:
    p.terminate()
    try:
        p.wait(60)
    except subprocess.TimeoutExpired:
        p.kill()
    shutil.rmtree(root, ignore_errors=True)
PY
build() { # commit name
  git worktree add -q --detach "$work/w-$2" "$1" && (cd "$work/w-$2" && go build -trimpath -o "$work/$2" ./cmd/gortex/) || { echo "RESULT BAD build $2"; exit 2; }
}
git rev-parse -q --verify v0.64.14^{commit} > /dev/null || git fetch -q --depth 1 origin tag v0.64.14
build v0.64.14 old; build "$new" new
fetch() { git clone -q --depth 1 --branch "$2" "https://github.com/$1.git" "$work/src/$3" && git -C "$work/src/$3" log -1 --format="source $3 %H"; }
fetch rubocop/rubocop v1.69.2 first
fetch Kotlin/kotlinx.coroutines 1.10.1 second
fetch typelevel/cats v2.12.0 third
s=$work/src
if [ "${PART:?}" = 1 ]; then order="old new new old"; else order="new old old new"; fi
n=0
for v in $order; do n=$((n+1))
  python3 -I "$work/repos.py" "$work" "$v-$n" "$work/$v" $((19000+n*2)) "$s/first" "$s/second" "$s/third"
  python3 -I "$work/repos.py" "$work" "$v-$n-alone" "$work/$v" $((19001+n*2)) "$s/third"
done
echo "RESULT complete"
