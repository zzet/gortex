#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/introduced-name-versioned-replay"
mkdir -p "$LINK_RUN/bin"
base=a3932c91ef162af746d79add4e4d28024e7fd89f
pin=f89f1211f2405eddf3645d5a4547fe249e5aa7e2
git fetch -q origin +refs/pull/3628/head:refs/remotes/pr/3628
test "$(git rev-parse refs/remotes/pr/3628)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 7705fb348d47c095cdefb1f1c0a5c90edac19d5f
(
  cd "$LINK_RUN/trial"
  python3 -I - <<'PYGEN'
from pathlib import Path
p=Path("internal/resolver/version.go")
text=p.read_text()
old="const ResolutionSemanticsVersion = 56"
assert text.count(old)==1
p.write_text(text.replace(old,"// Introduced-name rebinding bounds the total incident call rows it reads.\nconst ResolutionSemanticsVersion = 57"))
p=Path("internal/resolver/version_test.go")
text=p.read_text()
old="resolver-56:dc6c738bb826dcf09997387e640a1d8f"
assert text.count(old)==1
p.write_text(text.replace(old,"resolver-57:9ba65e336a3e75e0e39b5644f3faef8e"))
PYGEN
  gofmt -w internal/resolver/version.go internal/resolver/version_test.go
  git diff --check
  git add internal/resolver/version.go internal/resolver/version_test.go
  test "$(git write-tree)" = 2c7cda689abe1f7c65ec640eee9768efe5dbe0fd
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
case "$PART" in 1) release=15;; 2) release=16;; *) exit 2;; esac
export RELEASE_VERSION="$release"
export FIELD_GO_TYPES=1
asset=gortex_linux_amd64.tar.gz
folder="$LINK_RUN/release-$release"
mkdir -p "$folder"
url="https://github.com/zzet/gortex/releases/download/v0.64.$release"
curl -fsSL --retry 2 "$url/$asset" -o "$folder/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$folder/checksums.txt"
(cd "$folder" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
LINK_RELEASE=$(find "$folder" -type f -name gortex -print)
test -x "$LINK_RELEASE"
export LINK_RELEASE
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
cat > "$LINK_RUN/portable_links.py" <<'PYLINK'
import os, shutil, subprocess, sys, time, urllib.request

def say(*args):
    print(*args, flush=True)

def cpu(pid):
    """CPU seconds of a process and whether it has running children."""
    if os.path.isdir('/proc/self'):
        ticks, kids = 0, False
        for d in os.listdir('/proc'):
            if d.isdigit():
                try:
                    s = open(f'/proc/{d}/stat').read().rsplit(')', 1)[1].split()
                except OSError:
                    continue
                if int(d) == pid:
                    ticks = int(s[11]) + int(s[12])
                elif int(s[1]) == pid and s[0] != 'Z':
                    kids = True
        return ticks / os.sysconf('SC_CLK_TCK'), kids
    t = subprocess.run(['ps', '-o', 'time=', '-p', str(pid)], capture_output=True, text=True).stdout.strip().split(':')
    kids = subprocess.run(['pgrep', '-P', str(pid)], capture_output=True).returncode == 0
    return (sum(float(x) * 60 ** n for n, x in enumerate(reversed(t))) if t != [''] else 0), kids


class Daemon:
    def __init__(self, root, binary, port, trees):
        self.root, self.binary, self.port, self.store, self.repo = root, binary, port, root / 'store.sqlite', root / os.environ.get('FOLDER', 'repo')
        for d in ('home', 'tmp', self.repo.name):
            (root / d).mkdir(parents=True)
        config_root, drop = str(root / 'home'), ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        self.env.update({k: config_root for k in ('XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env["GORTEX_GO_TYPES"] = os.environ["FIELD_GO_TYPES"]
        self.env.update(TMPDIR=str(root / 'tmp'), GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'),
                        GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'), GORTEX_POTION_DOWNLOAD='0', GORTEX_DAEMON_HTTP_TOKEN='trial-only')
        self.git('init', '-q', '-b', 'start', '.')
        for branch, tree in reversed(trees):  # the first one stays checked out
            for x in self.repo.iterdir():
                if x.name != '.git':
                    shutil.rmtree(x) if x.is_dir() else x.unlink()
            shutil.copytree(tree, self.repo, dirs_exist_ok=True)
            self.git('checkout', '-q', '-B', branch)
            self.git('add', '-A', '-f', '.')
            self.git('commit', '-qm', branch)
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'],
                                  cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'the daemon did not answer')
        self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '30m', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, 'the repository could not be tracked')
        self.settle(15)

    def fail(self, why):
        self.log.flush()
        say(why, '\n'.join((self.root / 'stdout.txt').read_text(errors='replace').split('\n')[-25:]))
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
        own = ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'core.autocrlf=false', '-c', 'gc.auto=0', '-c', 'maintenance.auto=false']
        subprocess.run(['git', *own, *a], cwd=self.repo, env=self.env, check=True, stdout=subprocess.DEVNULL)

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
                self.fail('the daemon stopped or never went idle')

    def put(self, tree, name):
        """Writes one file of a tree in one step, or removes it."""
        source, target = tree / name, self.repo / name
        if source.exists():
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, self.root / 'tmp' / 'next')
            os.replace(self.root / 'tmp' / 'next', target)
        elif target.exists():
            target.unlink()

    def stop(self):
        if self.p.poll() is None:
            subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                self.p.wait(300)
            except subprocess.TimeoutExpired:
                self.p.kill()
        self.log.close()


PYLINK
cat > "$LINK_RUN/compare.py" <<'PYCOMPARE'
import json, os, shutil, sqlite3, subprocess, sys, time
from pathlib import Path
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon

root=Path(os.environ["LINK_RUN"])
fixture=root/"grpc"
relative="internal/grpctest/tlogger.go"
path=f"repo/{relative}"
callee=path+"::logType.String"
const_sites={115}
known_wrong={207,212}
release=os.environ["RELEASE_VERSION"]
port=29864
case=root/"seeded-store"
d=Daemon(case,os.environ["LINK_RELEASE"],port,[("main",fixture)])


def q(sql,*args):
    with sqlite3.connect(d.store.resolve().as_uri()+"?mode=ro",uri=True,timeout=45) as graph:
        return graph.execute(sql,args).fetchall()


def present():
    return q("SELECT count(*) FROM nodes WHERE view_gen=0 AND file_path=?",path)[0][0]>0


def settle():
    d.settle(10)


def start(binary):
    d.binary=binary
    d.log=(case/"restarted.log").open("a")
    d.p=subprocess.Popen([binary,"daemon","start","--backend-path",str(d.store),"--http-addr",f"127.0.0.1:{port}"],cwd=d.root,env=d.env,
                         stdin=subprocess.DEVNULL,stdout=d.log,stderr=subprocess.STDOUT)
    settle()


def copy_snapshot(dir):
    dir.mkdir()
    for p in case.glob("store.sqlite*"):
        shutil.copy2(p,dir/p.name)


def install_snapshot(dir=None):
    for p in case.glob("store.sqlite*"):
        p.unlink()
    if dir is not None:
        for p in dir.iterdir():
            shutil.copy2(p,case/p.name)


results={}
all_calls={}

def capture(side,state):
    rows=set(q("""SELECT p.text,e.line,f.text,t.text FROM edges e
        JOIN symbol_ids t ON t.key=e.to_key JOIN symbol_ids f ON f.key=e.from_key
        JOIN edge_paths p ON p.key=e.file_key WHERE e.kind='calls' AND e.view_gen=0"""))
    witness={row for row in rows if row[-1]==callee}
    seen={row[1] for row in witness if row[0]==path}
    results[side,state]=witness
    all_calls[side,state]=rows
    print("STRING WATCH",release,side,state,"present",present(),"same-file",sorted(seen),"all-target",len(witness),"calls",len(rows),flush=True)
    if side=="trial" and state=="away":
        assert not present() and not witness, (state,witness)
    elif side=="trial":
        assert present() and const_sites<=seen,(state,seen)


try:
    settle()
    capture("original","released")
    d.stop()
    seed=root/"seed"
    copy_snapshot(seed)
    edit=d.repo/relative
    original=edit.read_bytes()
    lines=original.decode().splitlines()
    assert "ltype.String()" in lines[114]
    assert all("re.String()" in lines[line-1] for line in known_wrong)
    for side in ("base","trial"):
        binary=str(root/"bin"/side)
        install_snapshot(seed)
        start(binary)
        capture(side,"upgraded")
        d.stop()
        install_snapshot()
        start(binary)
        capture(side,"fresh")
        edit.write_bytes(original+b"\n// An ordinary save should preserve String call targets.\n")
        settle()
        capture(side,"saved")
        edit.unlink()
        d.wait(lambda:not present(),"logger file remains indexed",limit=100)
        settle()
        capture(side,"away")
        edit.write_bytes(original)
        d.wait(present,"restored logger file is missing",limit=100)
        settle()
        capture(side,"restored")
        d.stop()
        start(binary)
        capture(side,"restarted")
        d.stop()
finally:
    d.stop()
for state in ("upgraded","fresh","saved","away","restored","restarted"):
    left,right=results["base",state],results["trial",state]
    actual_lost,actual_added=left-right,right-left
    print("STRING DIFF",release,state,"lost",json.dumps(sorted(actual_lost)),"added",json.dumps(sorted(actual_added)),flush=True)
    # Correct source-proven local links may be newly present. Every other added
    # caller of this famously overloaded method needs an explanation first.
    assert not any(file!=path or line not in const_sites for file,line,_,_ in actual_added), (state,actual_added)
    for key in ("base","trial"):
        fresh,seen=all_calls[key,"fresh"],all_calls[key,state]
        print("ALL CALL PARITY",release,key,state,len(fresh-seen),len(seen-fresh),flush=True)
    baseline,trial=all_calls["base",state],all_calls["trial",state]
    for direction,rows in (("removed",baseline-trial),("added",trial-baseline)):
        print("ALL CALL DELTA",release,state,direction,len(rows),flush=True)
        for row in sorted(rows)[:50]:
            print("CALL DELTA ROW",release,state,direction,json.dumps(row),flush=True)
print("RESULT exact versioned gRPC logger lifecycle and physical call comparisons complete",release,flush=True)
PYCOMPARE
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
python3 -I "$LINK_RUN/compare.py"
