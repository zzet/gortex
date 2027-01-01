#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/go-saved-link-three-pr-replay"
mkdir -p "$LINK_RUN/bin"
base=f61be71d052554861484ff128a841c49ec5aea80
go_pin_workspace=7953a2086404e56d630c1665330e1b186d865428
go_pin_hierarchy=f6ac151a821c61f9d6da5f8b9441151d9df3a567
git fetch -q origin +refs/pull/3712/head:refs/remotes/pr/3712 +refs/pull/3709/head:refs/remotes/pr/3709
test "$(git rev-parse refs/remotes/pr/3712)" = "$go_pin_workspace"
test "$(git rev-parse refs/remotes/pr/3709)" = "$go_pin_hierarchy"
compose_go() {
  local status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$go_pin_workspace" || status=$?
  test "$status" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/extractor_version.go
  git checkout --ours -- internal/indexer/extractor_version.go
  git add internal/indexer/extractor_version.go
  git apply --index --unidiff-zero <<'PATCHWORKSPACE'
diff --git a/internal/indexer/extractor_version.go b/internal/indexer/extractor_version.go
index fa2896ee1..57369d219 100644
--- a/internal/indexer/extractor_version.go
+++ b/internal/indexer/extractor_version.go
@@ -53 +53 @@ var extractorVersions = map[string]int{
-	"go":         25, // re-derive go-types output: an argument of a call that only the type check links goes where the call goes (was: embedded structs retain the imported package of the embedded type (was: only the first name of `x, err := NewFoo()` takes the constructed type, and a parameter or receiver hides any import of its name (was: contract shapes: a bare `{}` names no response type instead of panicking (was: SQL calls keep quoted table names whole and read the query's escapes (was: a value passed twice in one call records every position it is passed at (was: field reads that share a line keep the typed one, and composite literals and type assertions of a qualified type keep its import path (was: executes_process links of calls the go-types check confirmed, and Go files, functions and methods record their package clause so foo and foo_test stay separate (was: a bare name is no reference to a method of the same name; calls on a variable keep the constructor its type is guessed from; parameter types retain package, imported qualifier and receiver generic evidence; method signatures preserve the receiver as written, without an extra pair of parentheses; a method whose receiver type is parenthesized (`func (t *(T)) M()`) gets the same ID and receiver as the plain form; one-line Go types (`type Status string`) no longer carry the next struct's fields as their contract shape, and a type in a grouped `type ( ... )` block spans only its own spec; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; re-derive go-types output: constants of an iota block map to their enum-member nodes, so their uses are linked; a method's named receiver and named results get their own nodes; a function-local var x is no package variable; grouped package-level var ( ... ) blocks emit a variable node per name; re-derive go-types output: one call/reference edge per use line, nested modules of the main build loaded; implements confirmed only for verified pairs, owner-qualified external field nodes, no external nodes for in-repo replace targets))))))))
+	"go":         26, // look up workspace imports again that a save left outside the indexed repositories (was: re-derive go-types output: an argument of a call that only the type check links goes where the call goes (was: embedded structs retain the imported package of the embedded type (was: only the first name of `x, err := NewFoo()` takes the constructed type, and a parameter or receiver hides any import of its name (was: contract shapes: a bare `{}` names no response type instead of panicking (was: SQL calls keep quoted table names whole and read the query's escapes (was: a value passed twice in one call records every position it is passed at (was: field reads that share a line keep the typed one, and composite literals and type assertions of a qualified type keep its import path (was: executes_process links of calls the go-types check confirmed, and Go files, functions and methods record their package clause so foo and foo_test stay separate (was: a bare name is no reference to a method of the same name; calls on a variable keep the constructor its type is guessed from; parameter types retain package, imported qualifier and receiver generic evidence; method signatures preserve the receiver as written, without an extra pair of parentheses; a method whose receiver type is parenthesized (`func (t *(T)) M()`) gets the same ID and receiver as the plain form; one-line Go types (`type Status string`) no longer carry the next struct's fields as their contract shape, and a type in a grouped `type ( ... )` block spans only its own spec; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; re-derive go-types output: constants of an iota block map to their enum-member nodes, so their uses are linked; a method's named receiver and named results get their own nodes; a function-local var x is no package variable; grouped package-level var ( ... ) blocks emit a variable node per name; re-derive go-types output: one call/reference edge per use line, nested modules of the main build loaded; implements confirmed only for verified pairs, owner-qualified external field nodes, no external nodes for in-repo replace targets)))))))))
PATCHWORKSPACE
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge Go workspace import recovery and advance the Go extractor'
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$go_pin_hierarchy" || status=$?
  test "$status" = 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/extractor_version.go
  git checkout --ours -- internal/indexer/extractor_version.go
  git add internal/indexer/extractor_version.go
  git apply --index --unidiff-zero <<'PATCHHIERARCHY'
diff --git a/internal/indexer/extractor_version.go b/internal/indexer/extractor_version.go
index 57369d219..82f9dbe5d 100644
--- a/internal/indexer/extractor_version.go
+++ b/internal/indexer/extractor_version.go
@@ -53 +53 @@ var extractorVersions = map[string]int{
-	"go":         26, // look up workspace imports again that a save left outside the indexed repositories (was: re-derive go-types output: an argument of a call that only the type check links goes where the call goes (was: embedded structs retain the imported package of the embedded type (was: only the first name of `x, err := NewFoo()` takes the constructed type, and a parameter or receiver hides any import of its name (was: contract shapes: a bare `{}` names no response type instead of panicking (was: SQL calls keep quoted table names whole and read the query's escapes (was: a value passed twice in one call records every position it is passed at (was: field reads that share a line keep the typed one, and composite literals and type assertions of a qualified type keep its import path (was: executes_process links of calls the go-types check confirmed, and Go files, functions and methods record their package clause so foo and foo_test stay separate (was: a bare name is no reference to a method of the same name; calls on a variable keep the constructor its type is guessed from; parameter types retain package, imported qualifier and receiver generic evidence; method signatures preserve the receiver as written, without an extra pair of parentheses; a method whose receiver type is parenthesized (`func (t *(T)) M()`) gets the same ID and receiver as the plain form; one-line Go types (`type Status string`) no longer carry the next struct's fields as their contract shape, and a type in a grouped `type ( ... )` block spans only its own spec; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; re-derive go-types output: constants of an iota block map to their enum-member nodes, so their uses are linked; a method's named receiver and named results get their own nodes; a function-local var x is no package variable; grouped package-level var ( ... ) blocks emit a variable node per name; re-derive go-types output: one call/reference edge per use line, nested modules of the main build loaded; implements confirmed only for verified pairs, owner-qualified external field nodes, no external nodes for in-repo replace targets)))))))))
+	"go":         26, // identify bare Go hierarchy parents and look up workspace imports again that a save left outside the indexed repositories (was: re-derive go-types output: an argument of a call that only the type check links goes where the call goes (was: embedded structs retain the imported package of the embedded type (was: only the first name of `x, err := NewFoo()` takes the constructed type, and a parameter or receiver hides any import of its name (was: contract shapes: a bare `{}` names no response type instead of panicking (was: SQL calls keep quoted table names whole and read the query's escapes (was: a value passed twice in one call records every position it is passed at (was: field reads that share a line keep the typed one, and composite literals and type assertions of a qualified type keep its import path (was: executes_process links of calls the go-types check confirmed, and Go files, functions and methods record their package clause so foo and foo_test stay separate (was: a bare name is no reference to a method of the same name; calls on a variable keep the constructor its type is guessed from; parameter types retain package, imported qualifier and receiver generic evidence; method signatures preserve the receiver as written, without an extra pair of parentheses; a method whose receiver type is parenthesized (`func (t *(T)) M()`) gets the same ID and receiver as the plain form; one-line Go types (`type Status string`) no longer carry the next struct's fields as their contract shape, and a type in a grouped `type ( ... )` block spans only its own spec; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; re-derive go-types output: constants of an iota block map to their enum-member nodes, so their uses are linked; a method's named receiver and named results get their own nodes; a function-local var x is no package variable; grouped package-level var ( ... ) blocks emit a variable node per name; re-derive go-types output: one call/reference edge per use line, nested modules of the main build loaded; implements confirmed only for verified pairs, owner-qualified external field nodes, no external nodes for in-repo replace targets)))))))))
@@ -160 +160 @@ var extractorRestateVersions = map[string]int{
-	"go":     25, // re-derive argument links from current Go type checking (was: re-derive Go calls with package-clause evidence so foo and foo_test stay separate (was: drop stored calls and argument links of older resolver rules; links an earlier upgrade left without their go-types mark are checked again))
+	"go":     26, // re-derive Go hierarchy and workspace dependency links (was: re-derive argument links from current Go type checking (was: re-derive Go calls with package-clause evidence so foo and foo_test stay separate (was: drop stored calls and argument links of older resolver rules; links an earlier upgrade left without their go-types mark are checked again)))
PATCHHIERARCHY
  test "$(git write-tree)" = 944100364fcac4460f31eeed93259f90a8e4ee2b
  git apply --index --unidiff-zero <<'PATCHRESOLVER'
diff --git c/internal/resolver/version.go i/internal/resolver/version.go
index 8016ed20b..baa3245df 100644
--- c/internal/resolver/version.go
+++ i/internal/resolver/version.go
@@ -202 +202,2 @@ import (
-const ResolutionSemanticsVersion = 58
+// Restore Go workspace imports and bare hierarchy parents after saves.
+const ResolutionSemanticsVersion = 59
diff --git c/internal/resolver/version_test.go i/internal/resolver/version_test.go
index c633be134..dd9ad5776 100644
--- c/internal/resolver/version_test.go
+++ i/internal/resolver/version_test.go
@@ -26 +26 @@ import (
-const resolverVersionGolden = "resolver-58:adcf08fba8367f11cf2778bb2af3e1dc"
+const resolverVersionGolden = "resolver-59:1f341ebffca9931e0ce4eeb4c118f22b"
PATCHRESOLVER
  git diff --cached --check
  test "$(git write-tree)" = 73ef161863b623bcc11753506661fdfa9db2f6c0
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
}
for arm in base trial; do git worktree add -q --detach "$LINK_RUN/$arm" "$base"; done
(cd "$LINK_RUN/trial" && compose_go)
local_pin=c67b6bcb66ea4831820070fc2bed950b70fdcd25
git fetch -q origin +refs/pull/3133/head:refs/remotes/pr/3133
test "$(git rev-parse refs/remotes/pr/3133)" = "$local_pin"
cat > "$LINK_RUN/extra.sh" <<'SHLOCAL'
#!/bin/bash
set -euo pipefail
pin=c67b6bcb66ea4831820070fc2bed950b70fdcd25
base_tree=73ef161863b623bcc11753506661fdfa9db2f6c0
test "$(git rev-parse HEAD^{tree})" = "$base_tree"
status=0
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$pin" || status=$?
test "$status" = 1
test "$(git diff --name-only --diff-filter=U)" = internal/indexer/extractor_version.go
test "$(git rev-parse :2:internal/indexer/extractor_version.go)" = 82f9dbe5d754dd26bd118335c6a3cc8711b71e65
git checkout --ours -- internal/indexer/extractor_version.go
python3 -I - <<'PYVERSION'
from pathlib import Path
p=Path('internal/indexer/extractor_version.go')
s=p.read_text()
pairs = (
 ("identify bare Go hierarchy parents and look up workspace imports again that a save left outside the indexed repositories",
  "respect local callees, identify bare Go hierarchy parents and refresh workspace imports left outside the indexed repositories"),
 ("re-derive Go hierarchy and workspace dependency links",
  "re-derive Go local calls, hierarchy links and workspace dependencies"),
)
for old,new in pairs:
    assert s.count(old)==1,old
    s=s.replace(old,new,1)
p.write_text(s)
p=Path('internal/resolver/version.go')
s=p.read_text()
old='// Restore Go workspace imports and bare hierarchy parents after saves.'
assert s.count(old)==1
p.write_text(s.replace(old,'// Restore Go local calls, workspace imports and bare hierarchy parents after saves.',1))
PYVERSION
gofmt -w internal/indexer/extractor_version.go internal/resolver/version.go
git add internal/indexer/extractor_version.go internal/resolver/version.go
git diff --cached --check
git write-tree
SHLOCAL
(
  cd "$LINK_RUN/trial"
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Verify normalized Go storage replay'
  bash "$LINK_RUN/extra.sh"
  test "$(git write-tree)" = bb3007b6bb44031672ea8d82433096711569b1cd
  go test -trimpath -run '^TestResolverVersionIsPinned$' -count=1 ./internal/resolver
)
for side in base trial; do
  (cd "$LINK_RUN/$side" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$side" ./cmd/gortex/)
done
case "$PART" in
  1|4)
    if [ "$PART" = 1 ]; then export PART=2; else export PART=3; fi
case "$PART" in 1) release=15;; 2) release=16;; 3) release=current;; *) exit 2;; esac
if [ "$release" = current ]; then
  export LINK_RELEASE="$LINK_RUN/bin/base"
else
for verified_release in "$release"; do
  release=$verified_release
  download="$LINK_RUN/release$release"
  asset=gortex_linux_amd64.tar.gz
  mkdir -p "$download"
  prefix="https://github.com/zzet/gortex/releases/download/v0.64.$release"
  curl -fsSL --retry 2 "$prefix/$asset" -o "$download/$asset"
  curl -fsSL --retry 2 "$prefix/checksums.txt" -o "$download/checksums.txt"
  (cd "$download" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
  binary=$(find "$download" -type f -name gortex -print)
  test -x "$binary"
  export LINK_RELEASE="$binary"
done
fi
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
cat > "$LINK_RUN/compare.py" <<'PYCMP'
import collections, json, os, pathlib, pickle, re, selectors, shutil, sqlite3, subprocess, sys, time, urllib.request
sys.path.insert(0, str(pathlib.Path(__file__).parent)); a = sys.argv[1:]
import portable_links as L
X = pathlib.Path(os.environ['LINK_RUN']); name, ext, port = a[0], tuple(a[2].split(',')), int(a[3]); progs = [p.split('=',1) for p in a[4:]]
OLD = os.environ['LINK_RELEASE']; src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '.git').exists()
root = X / f'run-{name}'; assert not root.exists(); root.mkdir(); t0 = time.time()
say = lambda *x: print(time.strftime('%H:%M:%S'), name, *x, flush=True)
d = L.Daemon(root, OLD, port, [('one', src)])
def q(s):
    c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
    try: return c.execute(s).fetchall()
    finally: c.close()
def busy():  # processor seconds of the daemon so far
    t = subprocess.run(['ps', '-o', 'cputime=', '-p', str(d.p.pid)], capture_output=True, text=True).stdout.strip()
    return sum(float(x) * 60 ** i for i, x in enumerate(reversed(t.split(':')))) if t else 0
def rest():
    t, good, last = time.time(), 0, busy()
    while good < 8:  # 12 s without owed work, with an index and with less than 0.15 s processor time per step
        assert time.time() - t < 900 and d.p.poll() is None, 'work still owed or daemon gone'
        time.sleep(1.5); now = busy()
        try: owed = [r[0] for r in q('SELECT passes FROM repo_work_outstanding')]; n = q('SELECT count(*) FROM edges WHERE view_gen=0')[0][0]
        except sqlite3.Error: owed, n = ['?'], 0
        good = good + 1 if not owed and n and now - last < 0.15 else 0; last = now
    return set(q("SELECT f.text, t.text, e.kind, e.line, coalesce(e.origin,'') FROM edges e JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0"))
def start(binary):
    d.binary = binary; d.log = open(d.root / 'stdout.txt', 'a')
    d.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(d.store), '--http-addr', f'127.0.0.1:{port}'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: d.store.exists() and urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'no answer')
    return rest()
def clear(): [p.unlink() for p in d.root.glob('store.sqlite*')]
watch = {
    ("repo/balancer/pickfirst/pickfirst_ext_test.go", line):
        ("Sprintf", "repo/attributes/attributes.go::Attributes.WithValue#param:value")
    for line in (768, 791, 815, 846, 869, 895)
}
watch.update({
    ("repo/balancer/rls/balancer.go", line):
        ("target", "repo/internal/balancergroup/balancergroup.go::BalancerGroup.Remove#param:id")
    for line in (397, 425, 709)
})

def physical(state):
    rows = q("""SELECT path.text, e.line, f.text, t.text, coalesce(e.origin,'')
                  FROM edges e
                  JOIN edge_paths path ON path.key=e.file_key
                  JOIN symbol_ids f ON f.key=e.from_key
                  JOIN symbol_ids t ON t.key=e.to_key
                 WHERE e.view_gen=0 AND e.kind='arg_of'
                   AND path.text IN ('repo/balancer/pickfirst/pickfirst_ext_test.go',
                                     'repo/balancer/rls/balancer.go')""")
    seen = collections.defaultdict(set)
    for file, line, source, target, origin in rows:
        key = file, line
        if key in watch and source.endswith(watch[key][0]):
            seen[key].add((source, target, origin))
    matched = 0
    for (file, line), (_, target) in sorted(watch.items()):
        group = seen[file, line]
        actual = {row[1] for row in group}
        if state.endswith("-away") and "/balancergroup/" in target:
            valid = not any("/balancergroup/balancergroup.go::" in value for value in actual)
        else:
            valid = target in actual
        matched += valid
        say("ARGUMENT LOCATION", state, file, line, "correct" if valid else "missing",
            sorted(group), "wanted", target)
    say("ARGUMENT TOTAL", state, matched, len(watch))
    return matched

def preserve(label):
    folder = root / label
    folder.mkdir()
    for path in d.root.glob("store.sqlite*"):
        shutil.copy2(path, folder / path.name)
    return folder

def restore(folder):
    clear()
    for path in folder.iterdir():
        shutil.copy2(path, d.root / path.name)

def timer_arguments(label):
    anchors = {
        "repo/internal/backoff/backoff.go": "timer.Reset(backoff(attempt))",
        "repo/internal/xds/clients/internal/backoff/backoff.go": "timer.Reset(backoff(attempt))",
        "repo/internal/transport/http2_client.go": "timer.Reset(sleepDuration)",
    }
    sites = set()
    for file, expression in anchors.items():
        lines = (src/file.removeprefix("repo/")).read_text().splitlines()
        locations = [i for i,line in enumerate(lines,1) if line.strip() == expression]
        assert len(locations) == 1, (file,expression,locations)
        sites.add((file,locations[0]))
    rows = q("""SELECT path.text,e.line,f.text,t.text,e.kind,coalesce(e.origin,'')
                  FROM edges e JOIN edge_paths path ON path.key=e.file_key
                  JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key
                 WHERE e.view_gen=0 AND e.kind IN ('arg_of','calls') AND t.text LIKE '%Timer.Reset%'""")
    physical = collections.defaultdict(list)
    for file, line, source, target, kind, origin in rows:
        if (file,line) in sites:
            physical[file,line].append((source,target,kind,origin))
    ok = 0
    for file,line in sorted(sites):
        source = (src / file.removeprefix("repo/")).read_text().splitlines()[line-1]
        assert ".Reset(" in source, (file,line,source)
        linked = physical[file,line]
        standard = any(kind == "arg_of" and target.startswith("ext::go:time::Timer.Reset") for _,target,kind,_ in linked)
        false = any(kind == "arg_of" and "profiling/proto/service.pb.go::Timer.Reset" in target for _,target,kind,_ in linked)
        ok += standard and not false
        say("TIMER ARGUMENT",label,file,line,source.strip(),standard,not false,sorted(linked))
    return ok

try:
    rest()
    snapshots=q("SELECT extractor_versions FROM repo_index_state WHERE view_gen=0 AND repo_prefix='repo'")
    assert snapshots and json.loads(snapshots[0][0])["go"]<26,snapshots
    say("STORED GO EXTRACTOR before",json.loads(snapshots[0][0])["go"])
    physical("released")
    timer_arguments("released")
    d.stop()
    seed = preserve("unchanged-released-seed")
    current_ok = False
    for arm, binary in progs:
        clear()
        restore(seed)
        for phase in ("upgrade", "restart"):
            start(binary)
            count = physical(arm+"-"+phase)
            timer = timer_arguments(arm+"-"+phase)
            snapshots=q("SELECT extractor_versions FROM repo_index_state WHERE view_gen=0 AND repo_prefix='repo'")
            target_version=26 if arm == "trial" else 25
            assert snapshots and json.loads(snapshots[0][0])["go"]==target_version,snapshots
            say("ARGUMENT COMPOSED",arm,phase,count,len(watch),"timer",timer,"of",3)
            ok = count == len(watch) and timer == 3
            if arm == "base":
                current_ok = ok if phase == "upgrade" else current_ok and ok
            else:
                assert ok,(arm,phase,count,timer,current_ok)
            d.stop()
finally:
    d.stop()
say("RESULT source-proven Go arguments and timer bindings through both exact upgrades and restarts")
PYCMP
export FIELD_GO_TYPES=1
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
python3 -I "$LINK_RUN/compare.py" grpc "$LINK_RUN/grpc" .go 29726 base="$LINK_RUN/bin/base" trial="$LINK_RUN/bin/trial"
    ;;
  2)
    export PART=1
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
cat > "$LINK_RUN/compare.py" <<'PYCMP'
import collections, json, os, pathlib, pickle, re, selectors, shutil, sqlite3, subprocess, sys, time, urllib.request
sys.path.insert(0, str(pathlib.Path(__file__).parent)); a = sys.argv[1:]
import portable_links as L
X = pathlib.Path(os.environ['LINK_RUN']); name, ext, port = a[0], tuple(a[2].split(',')), int(a[3]); progs = [p.split('=',1) for p in a[4:]]
OLD = os.environ['LINK_RELEASE15']; src = pathlib.Path(a[1]); assert src.is_dir() and not (src / '.git').exists()
root = X / f'run-{name}'; assert not root.exists(); root.mkdir(); t0 = time.time()
say = lambda *x: print(time.strftime('%H:%M:%S'), name, *x, flush=True)
d = L.Daemon(root, OLD, port, [('one', src)])
def q(s):
    c = sqlite3.connect(f'{d.store.resolve().as_uri()}?mode=ro', uri=True, timeout=60)
    try: return c.execute(s).fetchall()
    finally: c.close()
def busy():  # processor seconds of the daemon so far
    t = subprocess.run(['ps', '-o', 'cputime=', '-p', str(d.p.pid)], capture_output=True, text=True).stdout.strip()
    return sum(float(x) * 60 ** i for i, x in enumerate(reversed(t.split(':')))) if t else 0
def rest():
    t, good, last = time.time(), 0, busy()
    while good < 8:  # 12 s without owed work, with an index and with less than 0.15 s processor time per step
        assert time.time() - t < 900 and d.p.poll() is None, 'work still owed or daemon gone'
        time.sleep(1.5); now = busy()
        try: owed = [r[0] for r in q('SELECT passes FROM repo_work_outstanding')]; n = q('SELECT count(*) FROM edges WHERE view_gen=0')[0][0]
        except sqlite3.Error: owed, n = ['?'], 0
        good = good + 1 if not owed and n and now - last < 0.15 else 0; last = now
    return set(q("SELECT f.text, t.text, e.kind, e.line, coalesce(e.origin,'') FROM edges e JOIN symbol_ids f ON f.key=e.from_key JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0"))
def start(binary):
    d.binary = binary; d.log = open(d.root / 'stdout.txt', 'a')
    d.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(d.store), '--http-addr', f'127.0.0.1:{port}'], cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: d.store.exists() and urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}/v1/health', headers={'Authorization': 'Bearer trial-only'}), timeout=5).status == 200, 'no answer')
    return rest()
def clear(): [p.unlink() for p in d.root.glob('store.sqlite*')]
folder = "repo/internal/xds/clients/grpctransport/"
probe = folder + "gortex_comparison_ext_test.go"
watch = {
    ("composes", probe + "::validationEmbedded"): folder + "grpc_transport_ext_test.go::testCredentials",
    ("overrides", probe + "::validationEmbedded.TransportCredentials"): folder + "grpc_transport_ext_test.go::testCredentials.TransportCredentials",
    ("extends", probe + "::validationBareConfig"): probe + "::Config",
    ("extends", probe + "::validationQualifiedConfig"): folder + "grpc_transport.go::Config",
    ("composes", probe + "::validationQualifiedEmbed"): folder + "grpc_transport.go::Config",
}
history = {}
removed_file = folder + "grpc_transport_ext_test.go"
removed_keys = {key for key, target in watch.items() if target.startswith(removed_file + "::")}


def physical(state):
    rows = q("""SELECT path.text, e.line, f.text, t.text, e.kind
                  FROM edges e
                  JOIN edge_paths path ON path.key=e.file_key
                  JOIN symbol_ids f ON f.key=e.from_key
                  JOIN symbol_ids t ON t.key=e.to_key
                 WHERE e.view_gen=0 AND e.kind IN ('composes','extends','overrides','implements')
                   AND path.text LIKE 'repo/%.go'""")
    seen = collections.defaultdict(set)
    for file, line, source, target, kind in rows:
        if (kind, source) in watch:
            seen[kind, source].add(target)
    found = 0
    for (kind, source), target in sorted(watch.items()):
        group = seen[kind, source]
        valid = (not group or all(value.startswith("unresolved::") for value in group)) if state.endswith("-away") and (kind, source) in removed_keys else group == {target}
        say("HIERARCHY LOCATION", state, kind, source, "correct" if valid else "wrong", sorted(group), "wanted", target)
        found += valid
    history[state] = {row for row in rows if row[0] != probe}
    say("HIERARCHY TOTAL", state, found, len(watch), "project", len(history[state]))
    return found

def parent_edges():
    return q(f"SELECT count(*) FROM edges e JOIN edge_paths p ON p.key=e.file_key WHERE e.view_gen=0 AND p.text='{removed_file}'")[0][0]

def preserve(label):
    folder = root / label
    folder.mkdir()
    for path in d.root.glob("store.sqlite*"):
        shutil.copy2(path, folder / path.name)
    return folder

def restore(folder):
    clear()
    for path in folder.iterdir():
        shutil.copy2(path, d.root / path.name)

def stage(binary, label):
    start(binary)
    return physical(label)

try:
    rest()
    physical("released15")
    d.stop()
    keep15 = preserve("keep15")
    clear()
    stage(os.environ["LINK_RELEASE16"], "released16")
    d.stop()
    keep16 = preserve("keep16")
    tally = {}
    files = [d.repo / probe.removeprefix("repo/")]
    texts = {file: file.read_bytes() for file in files}
    for label, binary in progs:
        for released, saved in ((15, keep15), (16, keep16)):
            restore(saved)
            tally[(label, f"up{released}")] = stage(binary, f"{label}-up{released}")
            d.stop()
        clear()
        tally[(label, "fresh")] = stage(binary, f"{label}-fresh")
        for path, content in texts.items():
            path.write_bytes(content + b"\n// comparison save\n")
        time.sleep(4)
        rest()
        tally[(label, "saved")] = physical(f"{label}-saved")
        path = d.repo / removed_file.removeprefix("repo/")
        parked = root / "parked.go"
        assert path.is_file() and parent_edges() > 10
        path.rename(parked)
        try:
            d.wait(lambda: parent_edges() == 0, "removed parent file remains indexed", limit=120)
            rest()
            assert not path.exists()
            tally[(label, "away")] = physical(f"{label}-away")
        finally:
            parked.rename(path)
        d.wait(lambda: parent_edges() > 10, "restored parent file is missing from index", limit=120)
        rest()
        assert path.is_file()
        tally[(label, "back")] = physical(f"{label}-back")
        d.stop()
        tally[(label, "restarted")] = stage(binary, f"{label}-restarted")
        d.stop()
        for path, content in texts.items():
            path.write_bytes(content)
finally:
    d.stop()
required = {key: count for key, count in tally.items() if key[0] == "trial"}
for stage in ("up15","up16","fresh","saved","away","back","restarted"):
    baseline, candidate = [history[f"{arm}-{stage}"] for arm in ("base","trial")]
    lost, gained = baseline-candidate, candidate-baseline
    say("REAL HIERARCHY DIFF", stage, len(lost), len(gained))
    for group, records in (("lost",lost),("gained",gained)):
        for edge in sorted(records)[:32]:
            say("REAL HIERARCHY", stage, group, edge)
assert required and all(count == len(watch) for count in required.values()), required
say("RESULT every physical Go hierarchy target matches on both releases, fresh, saved, physical deletion/restoration, and restart")

PYCMP
test "$PART" = 1
export FIELD_GO_TYPES=1
fixture grpc grpc/grpc-go a25e0fe9530f67e361a17bf95fcdbb62c5af1d9a
pushd "$LINK_RUN/grpc" >/dev/null
folder=internal/xds/clients/grpctransport
grep -q '^package grpctransport$' "$folder/grpc_transport_test.go"
grep -q '^package grpctransport_test$' "$folder/grpc_transport_ext_test.go"
for f in "$folder/grpc_transport_test.go" "$folder/grpc_transport_ext_test.go"; do grep -q '^type testCredentials struct' "$f"; done
cat > "$folder/gortex_comparison_ext_test.go" <<'GOFIXTURE'
package grpctransport_test

import (
    "google.golang.org/grpc/credentials"
    "google.golang.org/grpc/internal/xds/clients/grpctransport"
)

type Config struct{}
type validationEmbedded struct{ *testCredentials }
func (*validationEmbedded) TransportCredentials() credentials.TransportCredentials { return nil }
type validationBareConfig Config
type validationQualifiedConfig grpctransport.Config
type validationQualifiedEmbed struct{ grpctransport.Config }
GOFIXTURE
gofmt -w "$folder/gortex_comparison_ext_test.go"
popd >/dev/null
python3 -I "$LINK_RUN/compare.py" grpc "$LINK_RUN/grpc" .go 29726 base="$LINK_RUN/bin/base" trial="$LINK_RUN/bin/trial"
    ;;
  3)
    export PART=2
case "$PART" in
  1|2) release=$((14+PART))
       asset=gortex_linux_amd64.tar.gz
       url="https://github.com/zzet/gortex/releases/download/v0.64.$release"
       mkdir -p "$LINK_RUN/assets"
       curl -fsSL --retry 2 "$url/$asset" -o "$LINK_RUN/assets/$asset"
       curl -fsSL --retry 2 "$url/checksums.txt" -o "$LINK_RUN/assets/checksums.txt"
       (cd "$LINK_RUN/assets" && grep -E "[ *]$asset\$" checksums.txt | sha256sum -c - && tar -xzf "$asset")
       binary=$(find "$LINK_RUN/assets" -type f -name gortex -print -quit)
       test -x "$binary"
       cp "$binary" "$LINK_RUN/bin/release"
       ;;
  3) ;;
  *) exit 2 ;;
esac
fixture() {
  local name=$1 repo=$2 pin=$3
  local dest="$LINK_RUN/$name"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$repo/tar.gz/$pin" -o "$dest/source.tar.gz"
  gzip -dc "$dest/source.tar.gz" > "$dest/source.tar"
  test "$(git get-tar-commit-id < "$dest/source.tar")" = "$pin"
  tar -xf "$dest/source.tar" -C "$dest" --strip-components=1 --exclude='source.tar' --exclude='source.tar.gz'
  rm "$dest/source.tar" "$dest/source.tar.gz"
}
fixture caddy caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca
fixture zap uber-go/zap 5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f
grep -q '"go.uber.org/zap"' "$LINK_RUN/caddy/admin.go"
grep -q '^module go.uber.org/zap$' "$LINK_RUN/zap/go.mod"
test ! -e "$LINK_RUN/caddy/.gortex.yaml"
test ! -e "$LINK_RUN/zap/.gortex.yaml"
cat > "$LINK_RUN/portable_links.py" <<'PYLINK'
import json, os, shutil, subprocess, sys, time, urllib.request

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
    def __init__(self, root, binary, port, trees, application):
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
        app = root / 'caddy'
        shutil.copytree(application, app)
        for args in (
                ['init', '-q', '-b', 'main'],
                ['add', '-A', '-f', '.'],
                ['commit', '--quiet', '-m', 'original fixture']):
            subprocess.run(['git', '-c', 'user.name=Validation', '-c', 'user.email=validation@example.invalid', *args],
                           cwd=app, env=self.env, stdout=subprocess.DEVNULL, check=True)
        config = root / 'home' / 'gortex' / 'config.yaml'
        config.parent.mkdir(parents=True, exist_ok=True)
        repos = [{'name': name, 'path': str(path), 'workspace': 'service'}
                 for name, path in (('zap', self.repo), ('caddy', app))]
        config.write_text(json.dumps({'repos': repos}) + '\n')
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
cat > "$LINK_RUN/observe.py" <<'PYOBS'
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import urllib.request

sys.path.insert(0, str(Path(__file__).parent))
from portable_links import Daemon

root = Path(os.environ["LINK_RUN"])
primary = root / "caddy"
lib = root / "zap"
caller = "caddy/admin.go"
logger = "zap/logger.go"
new_func = b"""
func validationCrossRepositoryLogger() {
    validationLog := zap.NewNop()
    _ = validationLog.Sync()
}
"""


def graph(d, sql, *params):
    with sqlite3.connect(f"{d.store.resolve().as_uri()}?mode=ro", uri=True, timeout=30) as db:
        return db.execute(sql, params).fetchall()


def file_nodes(d, filename):
    return graph(d, "SELECT count(*) FROM nodes WHERE view_gen=0 AND file_path=? AND kind='file'", filename)[0][0]


def report(d, arm, phase):
    rows = graph(d, """SELECT e.kind, f.text, t.text FROM edges e
        JOIN edge_paths p ON p.key=e.file_key
        JOIN symbol_ids f ON f.key=e.from_key
        JOIN symbol_ids t ON t.key=e.to_key
        WHERE p.text=? AND e.view_gen=0
        AND (e.kind='imports' OR (e.kind='calls' AND f.text LIKE '%::validationCrossRepositoryLogger'))
        ORDER BY e.kind, f.text, t.text""", caller)
    imports = sorted({target for kind, _, target in rows if kind == "imports" and (
        target.startswith("zap/") or "go.uber.org/zap" in target)})
    calls = sorted({target for kind, _, target in rows if kind == "calls"})
    assert imports, (arm, phase, rows)
    print("CADDY FOREIGN", arm, phase, "imports", imports, "calls", calls, flush=True)
    return imports, calls


def reopen(d, binary):
    d.binary = str(binary)
    d.log = (d.root / "stdout.txt").open("a")
    d.p = subprocess.Popen(
        [d.binary, "daemon", "start", "--backend-path", str(d.store), "--http-addr", f"127.0.0.1:{d.port}"],
        cwd=d.root, env=d.env, stdin=subprocess.DEVNULL, stdout=d.log, stderr=subprocess.STDOUT,
    )
    def healthy():
        request = urllib.request.Request(f"http://127.0.0.1:{d.port}/v1/health", headers={"Authorization": "Bearer trial-only"})
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.status == 200
    d.wait(healthy, "reopened graph did not answer")
    d.settle(12)


def track_app(d):
    app = d.root / "caddy"
    subprocess.run([d.binary, "track", "--loading-wait", "18m", "--wait", "--wait-timeout", "18m", str(app)],
                   cwd=app, env=d.env, check=True, stdout=d.log, stderr=subprocess.STDOUT)
    d.wait(lambda: file_nodes(d, caller) > 0, "Caddy admin file was not indexed")
    d.settle(12)
    selected = graph(d, "SELECT file_path, workspace_id FROM nodes WHERE view_gen=0 AND kind='file' AND file_path IN (?,?) ORDER BY file_path", caller, logger)
    print("OPERATOR WORKSPACE FILES", selected, flush=True)
    assert selected == [(caller, 'service'), (logger, 'service')], selected
    return app


def edit_and_wait(d, path, text):
    temp = d.root / "tmp" / "new-source"
    temp.write_bytes(text)
    os.replace(temp, path)
    d.settle(12)


def linked_to_zap(answer):
    return any(target.startswith("zap/") for target in answer[0])


def grounds(arm, release_binary, port, negative):
    current = root / "bin" / arm
    initial = release_binary or current
    case = root / arm
    d = Daemon(case, str(initial), port, [("main", lib)], primary)
    captures = {}
    try:
        assert file_nodes(d, logger) > 0
        checkout = track_app(d)
        source = checkout / "admin.go"
        original = source.read_bytes()
        captures["initial"] = report(d, arm, "initial")
        edit_and_wait(d, source, original + new_func)
        d.wait(lambda: graph(d, "SELECT count(*) FROM nodes WHERE view_gen=0 AND file_path=? AND name='validationCrossRepositoryLogger'", caller)[0][0] > 0,
               "new Caddy caller was not indexed")
        captures["old-save"] = report(d, arm, "old-save")
        if release_binary is not None:
            d.stop()
            reopen(d, current)
            captures["upgraded"] = report(d, arm, "upgraded")
        edit_and_wait(d, source, original + new_func + b"\n// Unrelated ordinary edit.\n")
        captures["saved"] = report(d, arm, "saved")
        target = d.repo / "logger.go"
        parked = d.root / "parked.go"
        target.rename(parked)
        try:
            d.wait(lambda: file_nodes(d, logger) == 0, "removed zap logger was still in the graph", limit=120)
            d.settle(12)
            captures["away"] = report(d, arm, "away")
        finally:
            parked.rename(target)
        d.wait(lambda: file_nodes(d, logger) > 0, "restored zap logger file was missing", limit=120)
        d.settle(12)
        captures["back"] = report(d, arm, "back")
        d.stop()
        reopen(d, current)
        captures["restarted"] = report(d, arm, "restarted")
        return captures
    finally:
        d.stop()


part = int(os.environ["PART"])
negative = False
release = root / "bin" / "release" if part in (1, 2) else None
observed = {arm: grounds(arm, release, 27620 + shift, negative)
            for shift, arm in enumerate(("base", "trial"), 1)}
if negative:
    assert all(not linked_to_zap(state) and not any(target.startswith("zap/") for target in state[1])
               for states in observed.values() for state in states.values()), observed
else:
    expected_states = ("saved", "back", "restarted")
    if release is not None:
        expected_states = ("upgraded", *expected_states)
    for phase in expected_states:
        got = observed["trial"][phase]
        assert any(target.startswith("zap/") and target.count("/") == 1 for target in got[0]), (phase, got)
        assert any(target.startswith("zap/zapcore/") for target in got[0]), (phase, got)
    assert "zap/logger.go" not in observed["trial"]["away"][0], observed["trial"]["away"]
print("RESULT real cross-repository Caddy and zap lifecycle", part, flush=True)
PYOBS
python3 -I "$LINK_RUN/observe.py"
    ;;
  *) exit 2 ;;
esac
