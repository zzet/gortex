#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/twisted-version-attribution"
mkdir -p "$LINK_RUN/bin"
base=a3932c91ef162af746d79add4e4d28024e7fd89f
case "$PART" in
  1) pin=; name=control-resolver57;;
  2) pr=3418; pin=2dd6a449d539b3f8c93c0a90600fd9cc7e79a937; name=python-resolver57; source_tree=bd1d75a06da7ee76a530cddec9e98183f39f7779;;
  3) pr=3628; pin=f89f1211f2405eddf3645d5a4547fe249e5aa7e2; name=introduced-name-resolver57; source_tree=7705fb348d47c095cdefb1f1c0a5c90edac19d5f;;
  *) exit 2;;
esac
export TRIAL_NAME="$name"
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
if [ -n "$pin" ]; then
  git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
  test "$(git rev-parse "refs/remotes/pr/$pr")" = "$pin"
  git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
  test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = "$source_tree"
fi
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
  if [ "$PART" = 3 ]; then
    test "$(git write-tree)" = 2c7cda689abe1f7c65ec640eee9768efe5dbe0fd
  fi
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
release=16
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
cat > "$LINK_RUN/attribution.py" <<'PYAT'
from collections import Counter
import json
import os
from pathlib import Path
import selectors
import shutil
import sqlite3
import subprocess as sp
import sys
import time
import urllib.request

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "twisted"
source = "src/twisted/logger/__init__.py"
full = "from ._logger import Logger, _loggerFor"
removed = "from ._logger import _loggerFor  # re-export comparison"
part = int(os.environ["PART"])
watch = {
    "parser_connection": ("src/twisted/web/test/test_newclient.py::HTTPClientParserTests.test_multiple1XXResponsesAreIgnored", (928,)),
    "mail_buffer": ("src/twisted/mail/scripts/mailmail.py::parseOptions", (90, 163, 166, 170, 172, 174)),
}


def report(tag, data):
    print("OBS " + json.dumps({"part":part, "stage":tag, "data":data}), flush=True)


def sql(daemon, statement, params=()):
    with sqlite3.connect(daemon.store.resolve().as_uri() + '?mode=ro', uri=True, timeout=1) as db:
        return db.execute(statement, params).fetchall()


def witnesses(daemon):
    select = """SELECT t.text, e.kind, e.line, coalesce(e.origin,'')
                FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                 JOIN symbol_ids t ON t.key=e.to_key
                WHERE e.view_gen=0"""
    found = {}
    for name, (caller, lines) in watch.items():
        marks = ','.join('?' for _ in lines)
        found[name] = sql(daemon, select + f" AND f.text=? AND e.line IN ({marks}) ORDER BY e.line,e.kind,t.text",
                          ('repo/' + caller, *lines))
    found["logger_targets"] = sql(
        daemon,
        """SELECT count(*), coalesce(sum(e.origin IN ('ast_resolved','lsp_resolved','lsp_dispatch')), 0)
           FROM edges e JOIN symbol_ids t ON t.key=e.to_key
           WHERE e.view_gen=0 AND e.kind='calls' AND t.text LIKE '%/logger/_logger.py::Logger'""",
    )[0]
    found["logger_by_origin"] = sql(daemon, """SELECT coalesce(e.origin,''),count(*)
            FROM edges e JOIN symbol_ids t ON t.key=e.to_key
            WHERE e.view_gen=0 AND e.kind='calls' AND t.text LIKE '%/logger/_logger.py::Logger'
            GROUP BY e.origin ORDER BY e.origin""")
    found["owed"] = sql(daemon, "SELECT count(*) FROM repo_work_outstanding")[0][0]
    return found


def reopen(daemon,binary):
    daemon.binary=binary
    daemon.log=(daemon.root/"stdout.txt").open("a")
    daemon.p=sp.Popen([binary,"daemon","start","--backend-path",str(daemon.store),"--http-addr",f"127.0.0.1:{daemon.port}"],
        cwd=daemon.root,env=daemon.env,stdin=sp.DEVNULL,stdout=daemon.log,stderr=sp.STDOUT)
    url=urllib.request.Request(f"http://127.0.0.1:{daemon.port}/v1/health",headers={"Authorization":"Bearer trial-only"})
    daemon.wait(lambda:urllib.request.urlopen(url,timeout=5).status==200,"reopened daemon did not answer",limit=120)
    daemon.settle(15)

d = Daemon(root/"seeded-store",os.environ["LINK_RELEASE"],29885,[("snapshot",fixture)])
reference=None
results={}
try:
    d.settle(15)
    report("release-seed",witnesses(d))
    d.stop()
    snapshot=root/"same-release-copy"
    snapshot.mkdir()
    for old in d.root.glob("store.sqlite*"):
        shutil.copy2(old,snapshot/old.name)
    for label,arm in (("baseline-a","base"),("trial","trial"),("baseline-b","base")):
        for old in d.root.glob("store.sqlite*"):
            old.unlink()
        for old in snapshot.iterdir():
            shutil.copy2(old,d.root/old.name)
        binary=str(root/"bin"/arm)
        reopen(d,binary)
        fresh=witnesses(d)
        assert fresh["owed"]==0 and fresh["logger_targets"][1]==16, (label,fresh)
        report(label+"-startup",fresh)
        results[label]=any(row[2]==928 and row[1]=="calls" and "BaseProtocol.makeConnection" in row[0] for row in fresh["parser_connection"])
        d.stop()
        reopen(d,binary)
        report(label+"-plain-restart",witnesses(d))
        d.stop()
finally:
    d.stop()
label=os.environ["TRIAL_NAME"]
print("TWISTED VERSION CONTROL", label, json.dumps(results,sort_keys=True),flush=True)
assert results["baseline-a"] != results["baseline-b"] or results["trial"] == results["baseline-a"], (label,results)
print("RESULT exact same-seed Twisted startup comparison completed",label,flush=True)
PYAT
fixture twisted twisted/twisted 2e59e1fb322bc4b20009443f2252ecc6d7c79f80
python3 -I "$LINK_RUN/attribution.py"
