#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/cpp-fmt-link-adjudication"
mkdir -p "$LINK_RUN/bin"
base=9d91a7adf35118872ff21bcab53ddddbec48410f
pin=0e27560dca4876baee71d9ca5315b528ce9c51f5
git fetch -q origin +refs/pull/3640/head:refs/remotes/pr/3640
test "$(git rev-parse refs/remotes/pr/3640)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = ce2e2ab171f1b8b2b4ce406b75a65a52d94bbec4

for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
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
                        GORTEX_DAEMON_LOGFILE=str(root / '"'"'daemon.log'"'"'), GORTEX_POTION_DOWNLOAD='"'"'0'"'"', GORTEX_GO_TYPES='"'"'1'"'"', GORTEX_DAEMON_HTTP_TOKEN='"'"'trial-only'"'"')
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
        self.track_start = time.monotonic()
        self.wait(lambda: subprocess.run([binary, '"'"'track'"'"', '"'"'--loading-wait'"'"', '"'"'30m'"'"', str(self.repo)], cwd=self.repo, env=self.env,
                                         stdout=subprocess.DEVNULL, stderr=self.log).returncode == 0, '"'"'the repository could not be tracked'"'"')
        self.track_seconds = time.monotonic() - self.track_start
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
export FIELD_GO_TYPES=0
fixture fmt fmtlib/fmt 5869e31e9c7b5e5ada6f10c2b3e94a165ad7a951
cat > "$LINK_RUN/compare.py" <<'PYWORKLOAD'
from collections import Counter, defaultdict
from contextlib import closing
import json
import os
from pathlib import Path
import sqlite3

from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
fixture = root / "fmt"
def links(arm):
    d = Daemon(root / ("state-" + arm), str(root / "bin" / arm), 29622, [("start", fixture)])
    try:
        with closing(sqlite3.connect(d.store.as_uri() + "?mode=ro", uri=True, timeout=30)) as db:
            return set(db.execute("""
                 SELECT f.text,t.text,e.kind,e.line,coalesce(e.origin,'')
                   FROM edges e JOIN symbol_ids f ON f.key=e.from_key
                   JOIN symbol_ids t ON t.key=e.to_key
                  WHERE e.view_gen=0 AND e.kind IN ('calls','imports','references','reads','writes','tests')
            """))
    finally:
        d.stop()

def path_symbol(ident):
    return ident.removeprefix("repo/").split("::", 1)

def source(ident, line):
    path = (fixture / path_symbol(ident)[0]).resolve()
    if not path.is_relative_to(fixture) or not path.is_file() or line <= 0:
        return ""
    lines = path.read_text(errors="replace").splitlines()
    return lines[line - 1].strip() if line <= len(lines) else ""

base = links("base")
trial = links("trial")
targets = {"include/fmt/color.h": {629}, "include/fmt/format-inl.h": {1219,1572}, "include/fmt/format.h": {4306}}
color_test = "test/color-test.cc"
color_lines = (fixture / color_test).read_text().splitlines()
targets[color_test] = {line for line,text in enumerate(color_lines,1) if "has_emphasis(" in text}
assert targets[color_test], "pinned fmt does not contain the expected test receivers"
for filename, wished in targets.items():
    for number in sorted(wished):
        def targets_at(rows):
            return sorted((target,origin) for caller,target,kind,line,origin in rows
                          if kind == "calls" and line == number and path_symbol(caller)[0] == filename)
        passage=(fixture/filename).read_text().splitlines()[number-1]
        print("CPP WITNESS",filename,number,passage.strip(),json.dumps(
            {"base":targets_at(base),"trial":targets_at(trial)}),flush=True)
for arm,rows in (("base",base),("trial",trial)):
    print("CPP WRONG SIZE",arm,sum(kind=="calls" and target.endswith("::integer_sequence.size")
                                   for _,target,kind,_,_ in rows),flush=True)
basekeys, trialkeys = {x[:4] for x in base}, {x[:4] for x in trial}
resolved = {"ast_resolved", "lsp_resolved", "lsp_dispatch"}
old, new = (
    {x for x in base if x[4] in resolved and x[:4] not in trialkeys},
    {x for x in trial if x[4] in resolved and x[:4] not in basekeys},
)
print("DELTA", json.dumps({"lost": Counter(x[2] for x in old), "added": Counter(x[2] for x in new)}), flush=True)
for label, omitted, keep in (("loss", old, trial), ("gain", new, base)):
    replacement = defaultdict(list)
    for caller, target, kind, line, origin in sorted(keep):
        replacement[caller, kind, line].append((target, origin))
    chosen = set()
    for caller, target, kind, line, origin in sorted(omitted, key=lambda x: (x[2], x[0], x[1], x[3])):
        key = (kind, path_symbol(caller)[0], path_symbol(target)[0], path_symbol(caller)[-1])
        if key in chosen:
            continue
        chosen.add(key)
        print("LINK SAMPLE", label, json.dumps({"from": caller, "to": target, "kind": kind, "line": line,
              "edge_origin": origin, "source": source(caller, line),
              "other_arm": replacement[caller, kind, line]}), flush=True)
        if len(chosen) == 40:
            break
print("RESULT real fmt cold comparison", flush=True)
PYWORKLOAD
python3 -E -s "$LINK_RUN/compare.py"
