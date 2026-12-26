#!/bin/bash
# The merge with and without its last commit, and the release branch ("main" is the merge without it): which links does the commit change? Each version indexes the same project in its own empty home folder, with a real daemon.
# Everything twice, because single links vary from run to run.
# Then 20 files go, lose their declarations and come back, in several ways; every file ends as it was, so the links should be those of the start.
set -uo pipefail
PLAN=(newtonsoft npgsql); PROJECTS=${PLAN[$((${PART:-1} - 1))]}
MAIN=c16059e724c10484b87ef90dd1367dbc9a0f5e94; RELEASE=79cb9625cc7d3d3229c9b965b8348dada9cf6c83
fail() { echo "RESULT BAD $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors"
U=/mnt/up; [ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)"); mkdir -p $U/src
MERGE=$(git rev-parse 'HEAD^')
for x in merge=$MERGE main=$MAIN release=$RELEASE; do
  v=${x%%=*}; c=${x#*=}; step "build $v: $(git log -1 --format='%H %s' $c | cut -c1-120)"; mkdir -p $U/bin/$v
  git worktree add -q --detach $U/build $c && (cd $U/build && go build -trimpath -ldflags "-s -w -X main.version=0.64.15 -X main.commit=${c:0:9}" -o $U/bin/$v/gortex ./cmd/gortex/) 2>$U/build.txt || { tail -5 $U/build.txt; fail "the build of $v failed"; }
  git worktree remove --force $U/build
done
address() {   # <project>: repository and commit
  case $1 in
    npgsql) echo npgsql/npgsql dee1c6f383138ddf0e43d7674b5b4343df09a86c ;;
    zap) echo uber-go/zap 5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f ;;
    caddy) echo caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca ;;
    prometheus) echo prometheus/prometheus 09044a3c117f4690a75518ae0ef591a9c7181939 ;;
    collector) echo open-telemetry/opentelemetry-collector 4dccf43b584079dac758d402948213a91d34bb04 ;;
    vue) echo vuejs/core cb2be66e95121a26a3ed27eda0810cd397b95ac5 ;;
    sqlalchemy) echo sqlalchemy/sqlalchemy ee6b3f96209770b7f491e0d87604255829d666c9 ;;
    commons-lang) echo apache/commons-lang 9f8fbc028f3d2b85c851fd1f194331cbe2eb0bd2 ;;
    newtonsoft) echo JamesNK/Newtonsoft.Json 52fa3aef1f2cadcd3a3f874251eddc98d3efbbaa ;;
    redis) echo redis/redis 048c952b2e2625af56ed152431a18556804a322d ;;
    fmt) echo fmtlib/fmt 208219daff58f2a7438f6931cc2ddc358acf33ef ;;
    tokio) echo tokio-rs/tokio dd77de25ced8055364479293555b3f9d306463b9 ;;
    composer) echo composer/composer d188823570c1b64623d06a411133076d1ddf38d1 ;;
    rubocop) echo rubocop/rubocop cf640b13c8f29faf22ae0ee6f01abac38805f0f5 ;;
    *) return 1 ;;
  esac
}

for p in $PROJECTS; do
  read -r r c < <(address $p); git init -q -b main $U/src/$p && git -C $U/src/$p fetch -q --depth 1 https://github.com/$r $c && git -C $U/src/$p checkout -q -B main FETCH_HEAD || fail "no clone of $p"
  if [ -f $U/src/$p/go.mod ]; then (cd $U/src/$p && GOMODCACHE=$U/gomod GOTOOLCHAIN=local GOPATH=$U/gopath go mod download) || echo "note: not all modules"; fi
done
cat > $U/three.py <<'END'
import base64, collections, gzip, json, os, pathlib, random, re, shutil, sqlite3, subprocess, sys, time, traceback
P, Counter = pathlib.Path, collections.Counter
W = P(os.environ['UPW'])
SRC, BIN = W / 'src', W / 'bin'
SEED = 20261226
SYSPATH = '/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin'
BAD = []


def say(*a):
    print(time.strftime('%T'), *a, flush=True)


def check(ok, what):
    say('RESULT', 'ok ' if ok else 'BAD', what)
    if not ok:
        BAD.append(what)
    return ok


class Home:
    def __init__(self, version, repo):
        self.v, self.repo, self.d = version, repo, W / f'{version.replace(chr(32), chr(45))}-{repo}'
        shutil.rmtree(self.d, ignore_errors=True)
        self.home, self.path = self.d / 'h', self.d / repo
        for p in (self.home / 'bin', self.d / 'tmp'):
            p.mkdir(parents=True)
        shutil.copy2(BIN / version.split()[0] / 'gortex', self.home / 'bin' / 'gortex')
        subprocess.run(['cp', '-a', str(SRC / repo), str(self.path)], check=True)
        self.env = {'HOME': str(self.home), 'USER': 'user', 'LOGNAME': 'user', 'LANG': 'C.UTF-8', 'SHELL': '/bin/bash', 'TERM': 'dumb', 'TMPDIR': str(self.d / 'tmp'),
                    'PATH': ':'.join([str(self.home / 'bin'), os.environ.get('UP_GOBIN', ''), SYSPATH]), 'GOMODCACHE': str(W / 'gomod'), 'GOCACHE': str(W / ('gocache-' + version.split()[0])), 'GOPATH': str(W / 'gopath'), 'GOTOOLCHAIN': 'local'}
        self.pid = None

    def model(self):
        """the files of the ranking model that this home has now"""
        return sorted(f'{p.name} {p.stat().st_size}' for p in (self.home / '.gortex/models').rglob('*') if p.is_file())

    def run(self, *a, timeout=300):
        with open(self.d / 'tmp/out', 'w+') as o, open(self.d / 'tmp/err', 'w+') as e:   # files, because a daemon could keep a pipe open
            try:
                rc = subprocess.run(['gortex', *a], cwd=self.path, env=self.env, executable=str(self.home / 'bin/gortex'), stdin=subprocess.DEVNULL, stdout=o, stderr=e, timeout=timeout).returncode
            except subprocess.TimeoutExpired:
                rc = -9
            o.seek(0), e.seek(0)
            return rc, o.read(), e.read()

    def up(self, track=True):
        begin = time.time()
        rc, out, err = self.run('daemon', 'start', '--detach', timeout=900)
        if rc:
            sys.exit(f'RESULT BAD {self.v}: the daemon did not start: {(out + err)[-400:]}')
        for p in P('/proc').iterdir():
            if p.name.isdigit():
                try:
                    if (p / 'cmdline').read_bytes().split(b'\0')[1:3] == [b'daemon', b'start'] and f'HOME={self.home}'.encode() in (p / 'environ').read_bytes().split(b'\0'):
                        self.pid = int(p.name)
                except OSError:
                    pass
        if not track:
            return round(time.time() - begin, 1)
        t = time.time()
        while True:
            rc, out, err = self.run('track', str(self.path), timeout=1800)
            if not rc:
                break
            if time.time() - t > 180:
                sys.exit(f'RESULT BAD {self.v}: {self.repo} is not tracked: {(out + err)[-400:]}')
            time.sleep(1)
        return round(time.time() - t, 1)

    def cpu(self):
        try:
            return sum(map(int, P(f'/proc/{self.pid}/stat').read_text().rsplit(')', 1)[1].split()[11:15])) / os.sysconf('SC_CLK_TCK')
        except (OSError, IndexError):
            return 0

    def settle(self, limit=1500, hold=15, commit='', tree=None):
        """wait until status and repos name no open work and the daemon has been calm for a while
        commit: until the main index is from this commit as well; tree: until this folder is served from a layer of its own commit"""
        begin, calm, used, wall, row, open_work, views = time.time(), None, self.cpu(), time.time(), {}, [], None
        while time.time() - begin < limit:
            time.sleep(2.5)
            open_work = []

            def walk(o, path):
                if isinstance(o, dict):
                    for k, v in o.items():
                        if v and k in ('relations_pending', 'loading', 'rebuild_phase', 'restamp_state', 'work_outstanding'):
                            open_work.append(f'{path}.{k}={json.dumps(v)[:90]}')
                        walk(v, f'{path}.{k}')
                elif isinstance(o, list):
                    for v in o:
                        walk(v, path)
            try:
                s = json.loads(self.run('daemon', 'status', '--format', 'json')[1])
                repos = json.loads(self.run('repos', '--json')[1])
                walk(s, 'status'), walk(repos, 'repos')
                if commit and commit not in [r.get('indexed_commit') for r in repos]:
                    open_work.append('the main index is from another commit')
                open_work += [k for k in ('ready', 'enrichment_complete') if not s.get(k)]
                row = next((r for r in s.get('tracked_repos') or [] if P(r['path']).name == self.repo), {})
                if not row.get('files'):
                    open_work.append('no files yet')
                if commit or tree:
                    before, views = views, self.views()
                    if before != views:
                        open_work.append('the layers still change')
                    if tree and not any(r[:3] == (str(tree[0]), 'active', tree[1]) for r in views[0]):
                        open_work.append(f'the worktree is not served from its commit: {[r[1:] for r in views[0] if r[0] == str(tree[0])]}')
            except ValueError as x:
                open_work.append(str(x))
            now, t = self.cpu(), time.time()
            if (now - used) / (t - wall) > .25:
                open_work.append(f'processor {(now - used) / (t - wall):.0%}')
            used, wall = now, t
            calm = None if open_work else calm or time.time()
            if calm and time.time() - calm > hold:
                return round(calm - begin, 1), row
        check(False, f'{self.v} {self.repo}: not ready after {limit} s: {open_work[:4]}')
        return None, row

    def stop(self):
        self.run('daemon', 'stop')
        for _ in range(240):
            if not P(f'/proc/{self.pid}').exists():
                break
            time.sleep(.5)
        time.sleep(3)

    def store(self):
        c = sqlite3.connect(f'file:{self.home}/.gortex/store/store.sqlite?mode=ro', uri=True, timeout=120)
        for n, key in (('gortex_path_exact', str), ('gortex_path_folded', str.lower)):
            c.create_collation(n, lambda a, b, key=key: (key(a) > key(b)) - (key(a) < key(b)))
        self.main = {t: ' AND view_gen = 0' if 'view_gen' in [r[1] for r in c.execute(f'PRAGMA table_xinfo({t})')] else '' for t in ('nodes', 'edges')}
        self.links = 'edges_text' if c.execute("SELECT 1 FROM sqlite_master WHERE name = 'edges_text'").fetchone() else 'edges'   # with the texts in tables of their own
        return c

    def views(self):
        """what every folder is served from, the published base, and all layers"""
        c = self.store()
        try:
            return (sorted(c.execute("SELECT c.root_path, r.state, coalesce(g.tree_oid, ''), coalesce(r.commit_generation_id, 0), coalesce(r.dirty_generation_id, 0), coalesce(g.base_generation_id, 0)"
                                     " FROM checkout_routes r JOIN checkouts c ON c.checkout_id = r.checkout_id LEFT JOIN view_generations g ON g.generation_id = r.commit_generation_id")),
                    sorted(c.execute('SELECT graph_id, coalesce(active_generation_id, 0) FROM dedicated_graphs')), sorted(c.execute('SELECT generation_id, generation_kind, state FROM view_generations')))
        finally:
            c.close()

    def names(self):
        """how many names the links of this store have, if it keeps them apart"""
        c = self.store()
        n = c.execute('SELECT count(*), sum(length(text)) FROM symbol_ids').fetchone() if self.links == 'edges_text' else None
        c.close()
        return n

    def layers(self):
        c = self.store()
        n = c.execute('SELECT count(*) FROM nodes WHERE view_gen <> 0').fetchone()[0] if self.main['nodes'] else 0
        c.close()
        return n



# ---------------------------------------------------------------- three versions: the merge and its two sides

ROUNDS = [('merge', 'main', 'release'), ('release', 'main', 'merge')]   # each version twice, because single links vary from run to run
GUESSES = {'text_matched', 'ast_inferred', 'speculative', 'inferred', 'heuristic', '-'}   # everything else is proven
CHOSEN_ANEW = {'similar_to', 'semantically_related', 'co_change', 'co_changed_with'}   # a new index chooses these anew


def links(home):
    """(source, target, kind, file, line) -> origin"""
    c = home.store()
    out = {tuple(r[:5]): r[5] or '-' for r in c.execute(f'SELECT from_id, to_id, kind, file_path, line, origin FROM {home.links} WHERE 1 = 1{home.main["edges"]}') if r[2] not in CHOSEN_ANEW}
    c.close()
    return out


def real(to):
    """the target is a symbol or file of the project"""
    return '::' in to and not re.match(r'^(unresolved|external|stdlib|dep|module|builtin|ext|annotation|string|cfg|env|doc)::', to)


def code(repo, file, line):
    try:
        return (SRC / repo / file.split('/', 1)[1]).read_text(errors='replace').split('\n')[line - 1].strip()[:140]
    except (OSError, IndexError):
        return '?'


def show(repo, title, keys, origin, have, n=120, each=5):
    """keys: the links in question; origin: link -> origin; have: the links that the other version has at the same place. All proven ones up to n, `each` of every group of guesses"""
    groups = collections.defaultdict(list)
    for k in sorted(keys, key=repr):
        groups[k[2], origin[k]].append(k)
    proven = sum(len(x) for (_, o), x in groups.items() if o not in GUESSES)
    say(f'{title}: {len(keys)}, proven {proven} | ' + ', '.join(f'{kind}/{o} {len(x)}' for (kind, o), x in sorted(groups.items(), key=lambda g: -len(g[1]))))
    at = collections.defaultdict(list)
    for (a, b, k, f, l), o in have.items():
        at[a, k, l].append(f'{b} ({o})')
    for (kind, o), x in sorted(groups.items(), key=lambda g: (g[0][1] in GUESSES, -len(g[1]))):
        some = x[:n] if o not in GUESSES else random.Random(f'{SEED} {kind} {o}').sample(x, min(each, len(x)))
        for a, b, k, f, l in some:
            say(f'    {o} {k} {a}:{l} -> {b}; instead: {"; ".join(at[a, k, l][:3]) or "no link"} | {code(repo, f, l)}')


def pick(repo):
    """the same files for every version"""
    git = lambda *a: subprocess.run(['git', *a], cwd=SRC / repo, capture_output=True, text=True, check=True).stdout
    end = {'caddy': '.go', 'zap': '.go', 'tokio': '.rs', 'newtonsoft': '.cs', 'npgsql': '.cs', 'sqlalchemy': '.py', 'vue': '.ts', 'commons-lang': '.java', 'composer': '.php'}[repo]
    size = lambda f: (SRC / repo / f).stat().st_size
    names = [f for f in git('ls-files').splitlines() if f.endswith(end) and not re.search(r'test|example|bench|\.d\.ts|doc/', f, re.I) and 700 < size(f) < 60_000]
    return random.Random(f'{SEED} {repo}').sample(names, min(20, len(names)))


def series(home, files):
    """every file ends as it was at the start"""
    gone, less, joined, off = files[:5], files[5:10], files[10:15], files[15:20]
    text = {f: (home.path / f).read_bytes() for f in files}

    def put(f, x):
        t = home.d / 'tmp/next'
        t.write_bytes(x)
        shutil.copymode(SRC / home.repo / f, t)
        t.replace(home.path / f)

    def step(name, change):
        t = time.time()
        change()
        ready, _ = home.settle(600, 8)
        say(f'  STEP {home.repo} {home.v} | {name}: ready {ready} s later, {len(links(home))} links')

    first = {f: b'\n'.join(l for l in text[f].split(b'\n') if re.match(rb'(package|using|namespace|import|from|use|<\?php)\b', l)) + b'\n' for f in less}   # no declarations are left
    step('5 files go', lambda: [(home.path / f).unlink() for f in gone])
    step('they are back', lambda: [put(f, text[f]) for f in gone])
    step('5 files lose their declarations', lambda: [put(f, first[f]) for f in less])
    step('they have them again', lambda: [put(f, text[f]) for f in less])

    def two():
        for f in joined[:3]:
            (home.path / f).unlink()
        time.sleep(.4)
        for f in joined[3:]:
            (home.path / f).unlink()
        time.sleep(.4)
        for f in joined[:2]:
            put(f, text[f])
    step('saves that follow each other closely', two)
    step('the rest is back', lambda: [put(f, text[f]) for f in joined[2:]])
    step('5 files go again', lambda: [(home.path / f).unlink() for f in off])
    home.stop()
    [put(f, text[f]) for f in off]
    home.up(track=False)
    step('they came back while the daemon was off', lambda: None)
    changed = subprocess.run(['git', 'status', '--porcelain', '-uno'], cwd=home.path, capture_output=True, text=True).stdout
    check(not changed, f'{home.repo} {home.v}: all files are as at the start {changed[:200]}')


def three(repo):
    files, start, end, origin = pick(repo), {}, {}, {}
    say(f'\n######## {repo}; saved files: {" ".join(files)}')
    for n, order in enumerate(ROUNDS, 1):
        for v in order:
            if time.time() - BEGIN > (100 if n == 1 else 135) * 60:
                check(False, f'{repo} {v}, round {n}: no time left')
                continue
            home = Home(f'{v} {n}', repo)
            tracked = home.up()
            ready, row = home.settle()
            say(f'LISTED {repo} {home.v}:', {k: row.get(k) for k in ('files', 'nodes', 'edges')}, f'tracked in {tracked} s, ready {ready} s later')
            start[v, n] = links(home)
            series(home, files)
            end[v, n] = links(home)
            for x in (start[v, n], end[v, n]):
                origin.update(x)
            home.stop()
            shutil.rmtree(home.d, ignore_errors=True)
    runs = lambda d, v: [x for (w, _), x in sorted(d.items()) if w == v]
    some, every = (lambda d, v: set().union(*runs(d, v))), (lambda d, v: set.intersection(*map(set, runs(d, v))) if runs(d, v) else set())
    say(f'\n==== {repo}, new index: links {({f"{v} {n}": len(x) for (v, n), x in sorted(start.items())})}')
    say(f'  differ between two runs of the same version: {({v: len(some(start, v) - every(start, v)) for v in ROUNDS[0]})}')
    m, a, r = (some(start, v) for v in ROUNDS[0])
    have = start['merge', 1]
    show(repo, 'NEW INDEX, both sides have it, no run of the merge', (a & r) - m, origin, have)
    show(repo, 'NEW INDEX, only main has it, no run of the merge', a - r - m, origin, have)
    show(repo, 'NEW INDEX, only the release branch has it, no run of the merge', r - a - m, origin, have)
    show(repo, 'NEW INDEX, only the merge has it, in both runs', every(start, 'merge') - a - r, origin, start['main', 1], 40)
    say(f'\n==== {repo}, after the saves: links {({f"{v} {n}": len(x) for (v, n), x in sorted(end.items())})}')
    say('  lost against the own start ' + str({f'{v} {n}': len(start[v, n].keys() - x.keys()) for (v, n), x in sorted(end.items())}) + ', left over ' + str({f'{v} {n}': len(x.keys() - start[v, n].keys()) for (v, n), x in sorted(end.items())}))
    sides = {v: some(end, v) for v in ('main', 'release')}
    gone = (sides['main'] | sides['release']) - every(end, 'merge')
    for v in ('main', 'release'):
        show(repo, f'AFTER THE SAVES, {v} has it, a run of the merge has lost it (a new index of the merge has it)', gone & sides[v] & m, origin, end['merge', 1])
    show(repo, 'AFTER THE SAVES, one of the two sides has it, the merge neither here nor in a new index, and not named above', gone - m - a - r, origin, end['merge', 1])
    show(repo, 'AFTER THE SAVES, every run of both sides has lost it, the merge has it', every(end, 'merge') & a & r - sides['main'] - sides['release'], origin, end['main', 1], 20)
    show(repo, 'AFTER THE SAVES, left over in a run of the merge, not in the two sides', some(end, 'merge') - m - sides['main'] - sides['release'], origin, have, 60)
    show(repo, 'AFTER THE SAVES, lost in a run of the merge, all', m - every(end, 'merge'), origin, end['merge', 1], 60)
    # every link that not all of the stores have, for reading it later
    named = [(f'{s} {v} {n}', d[v, n]) for s, d in (('start', start), ('end', end)) for v, n in sorted(d)]
    rows = [[*k, o, ''.join('1' if k in x else '0' for _, x in named)] for k, o in sorted(origin.items(), key=repr) if not all(k in x for _, x in named)]
    z = base64.b64encode(gzip.compress(json.dumps({'repo': repo, 'files': files, 'stores': [n for n, _ in named], 'rows': rows}).encode(), 9)).decode()
    say(f'\nDATA {repo} {len(z)}, {len(rows)} links')
    if check(len(z) <= 12_000_000, f'{repo}: the data fits into the log ({len(z)} characters)'):
        for i in range(0, len(z), 4000):
            print('DATA+', z[i:i + 4000])
        sys.stdout.flush()


BEGIN = time.time()
for repo in sys.argv[1:]:
    try:
        three(repo)
    except Exception:
        traceback.print_exc()
        check(False, f'{repo}: the check itself failed')
say('RESULT all good' if not BAD else f'RESULT BAD {BAD}')
sys.exit(bool(BAD))
END
python3 -I $U/three.py $PROJECTS
