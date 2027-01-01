#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export LINK_RUN="$RUNNER_TEMP/fastapi-release-layers"
mkdir -p "$LINK_RUN/bin"
base=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
pin=9d78e6b814e0e5124a35f1aa375c0c1277c70991
git fetch -q origin +refs/pull/2742/head:refs/remotes/pr/2742
test "$(git rev-parse refs/remotes/pr/2742)" = "$pin"
for side in base trial; do git worktree add -q --detach "$LINK_RUN/$side" "$base"; done
git -C "$LINK_RUN/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$LINK_RUN/trial" rev-parse HEAD^{tree})" = 7d2e5664430abc9b80f9d839b245b84df6adc8f2
for arm in base trial; do
  (cd "$LINK_RUN/$arm" && go build -trimpath -buildvcs=false -o "$LINK_RUN/bin/$arm" ./cmd/gortex/)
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
fixture fastapi fastapi/fastapi 628c34e0cae200564d191c95d7edea78c88c4b5e
export ROOT_LAYER_FIXTURE="$LINK_RUN/fastapi-tracked"
mkdir -p "$ROOT_LAYER_FIXTURE"
cp -R "$LINK_RUN/fastapi/fastapi" "$ROOT_LAYER_FIXTURE/fastapi"
cp "$LINK_RUN/fastapi/pyproject.toml" "$ROOT_LAYER_FIXTURE/pyproject.toml"
cat > "$LINK_RUN/seed.py" <<'PYSEED'
import os, shutil, sqlite3, subprocess, sys, urllib.request
from pathlib import Path
sys.path.insert(0,str(Path(__file__).parent))
from portable_links import Daemon
root=Path(os.environ['LINK_RUN'])
port=29914
d=Daemon(root/'seed',os.environ['LINK_RELEASE'],port,[('main',Path(os.environ['ROOT_LAYER_FIXTURE']))])
handle=lambda: sqlite3.connect(d.store.resolve().as_uri()+'?mode=ro',uri=True,timeout=60)

def summary(db):
    deps=db.execute("SELECT count(*) FROM edges WHERE view_gen=0 AND kind='depends_on_module'").fetchone()[0]
    local=db.execute("""SELECT count(DISTINCT target.text) FROM edges e
        JOIN symbol_ids source ON source.key=e.from_key JOIN symbol_ids target ON target.key=e.to_key
        WHERE e.view_gen=0 AND e.kind='imports' AND source.text='repo/fastapi/applications.py'
          AND (target.text LIKE 'repo/fastapi/exception_handlers.py%' OR target.text LIKE 'repo/fastapi/openapi/docs.py%')""").fetchone()[0]
    assert deps > 0,deps
    return deps, local

old=root/'old.sqlite'
try:
    with handle() as db, sqlite3.connect(old) as copy:
        print('RELEASE SEED',os.environ['RELEASE_VERSION'],'module and correct app import rows',summary(db),flush=True)
        db.backup(copy)
finally:
    d.stop()
for arm in ('base','trial'):
    for path in d.root.glob('store.sqlite*'):
        path.unlink()
    shutil.copyfile(old,d.store)
    binary=root/'bin'/arm
    d.binary=binary
    d.log=(d.root/f'{arm}-stdout.log').open('w')
    d.p=subprocess.Popen([binary,'daemon','start','--backend-path',str(d.store),'--http-addr',f'127.0.0.1:{port}'],
        cwd=d.root,env=d.env,stdin=subprocess.DEVNULL,stdout=d.log,stderr=subprocess.STDOUT)
    try:
        request=urllib.request.Request(f'http://127.0.0.1:{port}/v1/health',headers={'Authorization':'Bearer trial-only'})
        d.wait(lambda: urllib.request.urlopen(request,timeout=5).status==200,'upgraded daemon did not answer')
        tracked=subprocess.run([binary,'track','--loading-wait','10m',str(d.repo)],cwd=d.repo,env=d.env,
            stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True,timeout=660)
        print('NORMAL UPGRADE TRACK',arm,tracked.returncode,tracked.stdout[-2500:],flush=True)
        assert tracked.returncode==0,tracked.returncode
        d.settle(12,limit=900)
        with handle() as db,sqlite3.connect(root/f'{arm}-normally-upgraded.sqlite') as copy:
            print('NORMAL UPGRADE ROWS',arm,os.environ['RELEASE_VERSION'],summary(db),flush=True)
            db.backup(copy)
    finally:
        d.stop()
PYSEED
python3 -I "$LINK_RUN/seed.py"
cat > "$LINK_RUN/root_manifest_release_test.go" <<'GO'
//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
    "context"
    "io/fs"
    "maps"
    "os"
    "path/filepath"
    "slices"
    "strings"
    "testing"
    "time"

    "github.com/zzet/gortex/internal/graph"
    "github.com/zzet/gortex/internal/graphview"
)

func TestRealFastAPIRootManifestLayer(t *testing.T) {
    root := os.Getenv("ROOT_LAYER_FIXTURE")
    arm := os.Getenv("ROOT_LAYER_ARM")
    if root == "" || (arm != "base" && arm != "trial") {
        t.Fatal("pass the pinned source root and comparison arm")
    }
    tree := make(map[string]string)
    files := []string{"pyproject.toml"}
    for _, file := range files {
        data, err := os.ReadFile(filepath.Join(root,file))
        if err != nil { t.Fatal(err) }
        tree[file] = string(data)
    }
    packageRoot := filepath.Join(root, "fastapi")
    if err := filepath.WalkDir(packageRoot, func(file string, entry fs.DirEntry, err error) error {
        if err != nil { return err }
        if entry.IsDir() || !entry.Type().IsRegular() { return nil }
        switch filepath.Ext(file) {
        case ".py":
        default: return nil
        }
        data, err := os.ReadFile(file)
        if err != nil { return err }
        key, err := filepath.Rel(root,file)
        if err != nil { return err }
        tree[filepath.ToSlash(key)] = string(data)
        return nil
    }); err != nil { t.Fatal(err) }
    const caller = "fastapi/routing.py"
    old := `    "starlette>=0.40.0,<0.47.0",`
    newText := `    "starlette>=0.46.0,<0.47.0",`
    if len(tree) < 35 || !strings.Contains(tree[caller], `from starlette import routing`) || strings.Count(tree["pyproject.toml"],old)!=1 {
        t.Fatal("real FastAPI fixture is incomplete")
    }
    bumped := maps.Clone(tree)
    bumped["pyproject.toml"] = strings.Replace(bumped["pyproject.toml"],old,newText,1)
    without := maps.Clone(tree)
    without["pyproject.toml"] = strings.Replace(without["pyproject.toml"],old,"",1)

    builderIsolateGit(t)
    dir := builderTempDir(t,"real-fastapi")
    builderGit(t,dir,"init","--initial-branch=main")
    commit := func(values map[string]string) string {
        t.Helper()
        builderWriteTree(t, dir, values)
        builderGit(t,dir,"add","-A")
        builderGit(t,dir,"commit","-q","-m","test fixture")
        return builderGit(t,dir,"rev-parse","HEAD^{tree}")
    }
    headTree := commit(tree)
    path := os.Getenv("ROOT_LAYER_RELEASE_STORE")
    seed, err := os.ReadFile(path)
    if err != nil { t.Fatal(err) }
    candidateStore := filepath.Join(builderTempDir(t,"released-fastapi"),"layered.sqlite")
    if err := os.WriteFile(candidateStore, seed, 0600); err != nil { t.Fatal(err) }
    store := builderOpenStoreAt(t,candidateStore)
    defer func(){ _=store.Close() }()
    generations := make(map[string]int64)
    var committed graph.Reader = store.AtGeneration(0)
    starlette := func(rows []string, rangeText string) bool {
        return slices.ContainsFunc(rows,func(row string) bool { return strings.Contains(row,caller) && strings.Contains(row,"depends_on_module") && strings.Contains(row,"starlette@"+rangeText) })
    }
    if !starlette(goModLinks(committed),">=0.40.0,<0.47.0") {
        rows:=goModLinks(committed)
        for _, row:=range rows { if strings.Contains(row,caller) && strings.Contains(row,"starlette") { t.Log(row) } }
        t.Fatal("baseline does not have the real starlette import link")
    }
    difference := func(label string, observed, expected []string) {
        show := func(name string, first, second []string) {
            shown, total:=0,0
            for _, row:=range first {
                if slices.Contains(second,row) { continue }
                total++
                if shown<20 { t.Logf("LAYER DELTA %s %s %s %s",arm,label,name,row); shown++ }
            }
            t.Logf("LAYER DELTA COUNT %s %s %s %d",arm,label,name,total)
        }
        show("only-released-layer",observed,expected)
        show("only-fresh",expected,observed)
    }
    cleanSeed:=builderOpenStore(t,"fastapi-fresh-seed")
    builderIndex(t,cleanSeed,dir)
    difference("release-seed",goModLinks(committed),goModLinks(cleanSeed))
    failures := 0
    check := func(label string, generation int64, report BuildReport, elapsed time.Duration, rangeText string) graph.Reader {
        t.Helper()
        generations[label]=generation
        layer,err:=graphview.NewGenerationLayer(store.AtGeneration(generation))
        if err != nil { t.Fatal(err) }
        view:=graph.NewOverlaidViewWithLayer(committed,layer)
        fresh:=builderOpenStore(t,"fastapi-fresh")
        builderIndex(t,fresh,dir)
        observed,expected:=goModLinks(view),goModLinks(fresh)
        // Match the source witness separately, so a failed clean-index setup is not treated as an old layer regression.
        expectedSource := !starlette(expected,">=0.40.0,<0.47.0") && !starlette(expected,">=0.46.0,<0.47.0")
        observedSource := !starlette(observed,">=0.40.0,<0.47.0") && !starlette(observed,">=0.46.0,<0.47.0")
        if rangeText != "" {
            expectedSource,observedSource=starlette(expected,rangeText),starlette(observed,rangeText)
        }
        if !expectedSource { t.Fatalf("%s clean reference cannot qualify the starlette source witness",label) }
        equal:=slices.Equal(observed,expected)
        t.Logf("LAYER FASTAPI %s %s wall_ms=%.3f dependents=%d qualified_source=%t all_module_links_equal=%t composed_rows=%d fresh_rows=%d",arm,label,elapsed.Seconds()*1000,len(report.ClosureDependentPaths),observedSource,equal,len(observed),len(expected))
        difference(label,observed,expected)
        if !observedSource || !equal { failures++ }
        return view
    }
    advance := func(label string, values map[string]string, rangeText string) {
        t.Helper()
        target:=commit(values)
        identity:=builderDirtyIdentity()
        identity.LayerID="manifest-"+target
        start:=time.Now()
        generation,report,err:=builderNewBuilder(store).BuildCommitLayer(context.Background(),CommitLayerRequest{
            Identity:identity,Base:commitLayerBase{Reader:committed},RepoDir:dir,BaseTreeOID:headTree,TargetTreeOID:target,
            RepoPrefix:builderRepoPrefix,WorkspaceID:builderRepoPrefix,ProjectID:builderRepoPrefix,
        })
        elapsed:=time.Since(start)
        if err!=nil { t.Fatal(err) }
        committed,headTree=check(label,generation,report,elapsed,rangeText),target
    }
    edit:=func(label string, values map[string]string, rangeText string){
        t.Helper()
        builderWriteTree(t,dir,values)
        start:=time.Now()
        generation,report,err:=builderNewBuilder(store).BuildDirtyLayer(context.Background(),DirtyLayerRequest{
            Identity:builderDirtyIdentity(),Base:commitLayerBase{Reader:committed},CheckoutRoot:dir,
            RepoPrefix:builderRepoPrefix,WorkspaceID:builderRepoPrefix,ProjectID:builderRepoPrefix,
        })
        elapsed:=time.Since(start)
        if err!=nil { t.Fatal(err) }
        check(label,generation,report,elapsed,rangeText)
    }
    advance("commit-version",bumped,">=0.46.0,<0.47.0")
    advance("commit-remove",without,"")
    edit("dirty-restore",tree,">=0.40.0,<0.47.0")
    advance("commit-restore",tree,">=0.40.0,<0.47.0")
    edit("dirty-version",bumped,">=0.46.0,<0.47.0")
    if err:=store.Close(); err!=nil { t.Fatal(err) }
    store=builderOpenStoreAt(t,candidateStore)
    var reopened graph.Reader=store.AtGeneration(0)
    for _, label:=range []string{"commit-version","commit-remove","commit-restore","dirty-version"} {
        id:=generations[label]
        if id==0 { t.Fatalf("missing published layer %s",label) }
        layer,err:=graphview.NewGenerationLayer(store.AtGeneration(id))
        if err!=nil { t.Fatal(err) }
        reopened=graph.NewOverlaidViewWithLayer(reopened,layer)
    }
    freshAfterRestart:=builderOpenStore(t,"fresh-after-restart")
    builderIndex(t,freshAfterRestart,dir)
    observed,expected:=goModLinks(reopened),goModLinks(freshAfterRestart)
    if !starlette(expected,">=0.46.0,<0.47.0") { t.Fatal("fresh comparison lacks actual new Starlette dependency") }
    equal:=slices.Equal(observed,expected)
    t.Logf("LAYER RELEASE FASTAPI %s restart: equal=%t observed=%d expected=%d",arm,equal,len(observed),len(expected))
    difference("restart",observed,expected)
    if !equal { failures++ }
    if arm=="trial" && failures!=0 { t.Fatalf("%d trial layer comparisons differed",failures) }
    t.Logf("LAYER FASTAPI %s mismatched lifecycle states=%d",arm,failures)
}
GO
case "$PART" in 1) arms=(base trial);; 2) arms=(trial base);; *) exit 2;; esac
status=0
for arm in "${arms[@]}"; do
  cd "$LINK_RUN/$arm"
  test ! -e internal/indexer/root_manifest_release_test.go
  cp "$LINK_RUN/root_manifest_release_test.go" internal/indexer/root_manifest_release_test.go
  gofmt -w internal/indexer/root_manifest_release_test.go
  test -s "$LINK_RUN/$arm-normally-upgraded.sqlite"
  if ROOT_LAYER_RELEASE_STORE="$LINK_RUN/$arm-normally-upgraded.sqlite" ROOT_LAYER_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealFastAPIRootManifestLayer$' -count=1 -timeout 35m -v; then
    printf 'RESULT FastAPI released sparse layer lifecycle and reopen %s release %s\n' "$arm" "$RELEASE_VERSION"
  else
    status=1
  fi
done
exit "$status"
