#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/grpc-package-initializer"
export FIELD_GO_TYPES=1
mkdir -p "$LINK_RUN/bin"
base=9b34505bd31df60cee09075f279316e9e8cafcda
pin=f07103a9d60767d49f7d839cf868d2a32312fcb2
git fetch -q origin +refs/pull/3728/head:refs/remotes/pr/3728
test "$(git rev-parse refs/remotes/pr/3728)" = "$pin"
git worktree add -q --detach "$LINK_RUN/trial" "$base"
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = f5f61072f6b250e52af457f2600d52be60d190e4
python3 -I - <<'PYTRACE'
import json
import os
from pathlib import Path

root = Path(os.environ["LINK_RUN"])
source = root / "trial" / "internal" / "indexer" / "incremental_watcher_batch.go"
text = source.read_text()
catchup = "\t\t\tif extra := reboundGoFiles(appendUniqueSorted(appendUniqueSorted(nil, caught.rebound...), caught.restored...)); len(extra) > 0 {"
catchup_log = '''
            if strings.Contains(strings.Join(files, " "), "gortex_package_") ||
                strings.Contains(strings.Join(caught.restored, " "), "gortex_package_") {
                fmt.Printf("RESTORE_TRACE catchup restored=%v rebound=%v\\n", caught.restored, caught.rebound)
            }
'''.lstrip("\n")
assert text.count(catchup) == 1
text = text.replace(catchup, catchup_log + catchup)
semantic = "\t\t\tuseRefreshFiles := restoredSemanticFiles"
semantic_log = '''
            if strings.Contains(strings.Join(files, " "), "gortex_package_") ||
                strings.Contains(strings.Join(reboundSemanticFiles, " "), "gortex_package_") {
                fmt.Printf("RESTORE_TRACE semantic watch=%v restored=%v rebound=%v\\n",
                    idx.semanticMgr != nil && idx.semanticMgr.EnrichesOnWatch(), restoredSemanticFiles, reboundSemanticFiles)
            }
'''.lstrip("\n")
assert text.count(semantic) == 1
text = text.replace(semantic, semantic_log + semantic)
overlay = root / "watcher_restore_trace.go"
overlay.write_text(text)
(root / "route-overlay.json").write_text(json.dumps({"Replace": {str(source): str(overlay)}}))
PYTRACE
(cd "$LINK_RUN/trial" && go build -overlay "$LINK_RUN/route-overlay.json" -trimpath -buildvcs=false -o "$LINK_RUN/bin/trial" ./cmd/gortex/)
case "$PART" in
  1) export RELEASE=16;;
  2) export RELEASE=16;;
  *) exit 2;;
esac
asset=gortex_linux_amd64.tar.gz
folder="$LINK_RUN/release"
mkdir -p "$folder"
url="https://github.com/zzet/gortex/releases/download/v0.64.$RELEASE"
curl -fsSL --retry 2 "$url/$asset" -o "$folder/$asset"
curl -fsSL --retry 2 "$url/checksums.txt" -o "$folder/checksums.txt"
(cd "$folder" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
old=$(find "$folder" -type f -name gortex -print -quit)
test -x "$old"
export LINK_RELEASE="$old"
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
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
cat > "$LINK_RUN/grpc/gortex_package_fixture.go" <<'GO'
package grpc

// The target is declared in a separate file.

var gortexReviewFirst = gortexReviewTarget(); func gortexReviewAfter() {}
func gortexReviewBefore() {}; var gortexReviewSecond = gortexReviewTarget()

var gortexReviewHeld = gortexReviewTarget; func gortexReviewLater() {}
func gortexReviewEarlier() {}; var gortexReviewAlso = gortexReviewTarget
GO
cat > "$LINK_RUN/grpc/gortex_package_target.go" <<'TARGET'
package grpc

func gortexReviewTarget() int { return 7 }
TARGET
cat > "$LINK_RUN/review.py" <<'PY'
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import urllib.request

sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon

root=Path(os.environ["LINK_RUN"])
fixture=root/"grpc"
release=os.environ["RELEASE"]
binary=str(root/"bin"/"trial")
witness="gortex_package_fixture.go"
owner="repo/"+witness
target_path="gortex_package_target.go"
resolved_target="repo/"+target_path+"::gortexReviewTarget"

def snapshot(daemon):
    with sqlite3.connect(daemon.store.resolve().as_uri()+"?mode=ro",uri=True,timeout=60) as database:
        rows=database.execute("""SELECT f.text,t.text,e.kind,e.line,e.origin,e.confidence_label
            FROM edges e JOIN symbol_ids f ON f.key=e.from_key
            JOIN symbol_ids t ON t.key=e.to_key
            JOIN edge_paths p ON p.key=e.file_key
            WHERE e.view_gen=0 AND p.text=? AND t.text LIKE '%gortexReviewTarget'
              ORDER BY e.line,e.kind,f.text,t.text""",(owner,)).fetchall()
    return rows

def reopen(daemon,label):
    daemon.stop()
    daemon.binary=binary
    daemon.log=(daemon.root/(label+".log")).open("w")
    daemon.p=subprocess.Popen([binary,"daemon","start","--backend-path",str(daemon.store),
                               "--http-addr",f"127.0.0.1:{daemon.port}"], cwd=daemon.root, env=daemon.env,
                               stdin=subprocess.DEVNULL, stdout=daemon.log, stderr=subprocess.STDOUT)
    url=urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health",headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda:urllib.request.urlopen(url,timeout=4).status==200,"upgraded daemon did not answer",limit=90)
    daemon.settle(10,limit=900)

ref=Daemon(root/"fresh",binary,29608,[("main",fixture)])
try:
    expected=snapshot(ref)
    print("PACKAGE INITIALIZER",release,"fresh",expected,flush=True)
    required = {("calls",5),("calls",6),("reads",8),("reads",9)}
    assert required <= {(kind,line) for f,t,kind,line,_,_ in expected if f==owner and t==resolved_target}, expected

finally:
    ref.stop()
d=Daemon(root/"upgrade",os.environ["LINK_RELEASE"],29609,[("main",fixture)])
try:
    print("PACKAGE INITIALIZER",release,"released",snapshot(d),flush=True)
    first=(d.repo/witness).stat()
    reopen(d,"first-reopen")
    position=(d.repo/witness).stat()
    assert (first.st_mtime_ns,first.st_size)==(position.st_mtime_ns,position.st_size)
    actual=snapshot(d)
    print("PACKAGE INITIALIZER",release,"upgraded no save",actual,flush=True)
    assert actual==expected,(release,actual,expected)
    target = d.repo / target_path
    source = target.read_bytes()
    caller = d.repo / witness
    caller.write_bytes(caller.read_bytes() + b"\n// unchanged initializer control\n")
    d.settle(10, limit=900)
    assert snapshot(d) == expected, (release, "saved caller", snapshot(d), expected)
    target.unlink()
    d.settle(10, limit=900)
    absent = snapshot(d)
    print("PACKAGE INITIALIZER", release, "deleted target", absent, flush=True)
    assert not any(t == resolved_target for _, t, *_ in absent)
    d.put(fixture, target_path)
    assert target.read_bytes() == source
    d.settle(10, limit=900)
    restored = snapshot(d)
    print("PACKAGE INITIALIZER", release, "restored all edge kinds", restored, flush=True)
    reopen(d,"second-reopen")
    reopened = snapshot(d)
    print("PACKAGE INITIALIZER", release, "second reopen all edge kinds", reopened, flush=True)
    for phase, rows in (("restored", restored), ("reopened", reopened)):
        actual_kinds = {(kind, line) for f, target, kind, line, _, _ in rows if f == owner and target == resolved_target}
        assert required <= actual_kinds, (release, phase, required - actual_kinds, rows)


finally:
    d.stop()
    for path in sorted(d.root.glob("*.log")):
        for line in path.read_text(errors="replace").splitlines():
            if line.startswith("RESTORE_TRACE"):
                print(path.name, line, flush=True)
print("RESULT real gRPC-Go full-kind source comparison captured",release,flush=True)
PY
python3 -I "$LINK_RUN/review.py"
