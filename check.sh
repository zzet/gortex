#!/bin/bash
# Which rows does the question "what does a change of this symbol affect" have in only one of two versions, and why? Each version indexes
# the same project in its own empty home folder and is asked about 1,500 symbols, twice with a new store each time, which shows what differs by itself.
# For each row that one side doesn't list, the links behind it are read from that side's store, and all these rows are sorted by the kind of links they need.
# Then the program before the repair and the one with it answer the same questions from one store, in turns: rows and times are compared.
# At last the same questions about several symbols are answered by the live walk and from the published lists.
set -uo pipefail
PLAN=("eslint commons-lang" "swift-nio" "caddy")
BASE=
PROJECTS=${PROJECTS:-${PLAN[$((${PART:-1} - 1))]}}
fail() { echo "RESULT BAD $1"; exit 1; }
export UP_END=$(($(date +%s) + 110 * 60))   # the machine stops at 120 minutes; until here the project has to be done
step() { echo "== $(date '+%T') $*"; }
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors"
U=/mnt/up   # short, because the path of a socket must fit into 108 characters
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_GOBIN; UP_GOBIN=$(dirname "$(command -v go)")
export UP_OLD=v0.64.14; [ -z "$BASE" ] || UP_OLD=base
mkdir -p $U/bin/new $U/bin/$UP_OLD $U/src $U/dl

export UP_COMMIT; NEW=$(git rev-parse 'HEAD^'); UP_COMMIT=$NEW; echo "commit under test: $NEW $(git log -1 --format=%s "$NEW" | cut -c1-90)"
step "build the new version"
go build ${BASE:+-trimpath} -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$NEW")" -o $U/bin/new/gortex ./cmd/gortex/ 2>$U/build.txt || { tail -5 $U/build.txt; fail "the build failed"; }
BEFORE=b4f7f96e3444a23d35b4d7255b944dfc4207737b; [ "$(git rev-parse "$NEW~2")" = $BEFORE ] || fail "the change is not two commits on $BEFORE"
step "build the version before the repair"; git log --oneline $BEFORE.."$NEW" | cut -c1-120
mkdir -p $U/bin/before; git worktree add -q --detach $U/before-src $BEFORE && (cd $U/before-src && go build -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short $BEFORE)" -o $U/bin/before/gortex ./cmd/gortex/) 2>$U/build.txt || { tail -5 $U/build.txt; fail "the build of the version before failed"; }
git worktree remove --force $U/before-src
if [ -n "$BASE" ]; then
  git cat-file -e "$BASE^{commit}" 2>/dev/null || git fetch -q origin "$BASE" || fail "the base is not on GitHub"
  echo "compared with: $(git log -1 --format='%H %s' "$BASE^{commit}" 2>&1 | cut -c1-130)"
  if git merge-base --is-ancestor "$BASE" "$NEW"; then git log --oneline "$BASE..$NEW" | cut -c1-120 | sed -n '1,40p'; else echo "note: it is not an ancestor of the commit under test"; fi
  git worktree add -q --detach $U/base-src "$BASE" && (cd $U/base-src && go build -trimpath -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$BASE")" -o $U/bin/base/gortex ./cmd/gortex/) 2>$U/build.txt || { tail -5 $U/build.txt; fail "the build of the base failed"; }
  git worktree remove --force $U/base-src
else
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || fail "no download of v0.64.14"; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum"
tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl && cp "$(find $U/dl -type f -name gortex | head -1)" $U/bin/v0.64.14/gortex || fail "no program in the file"
fi
echo "language servers in the search path: $(PATH=$UP_GOBIN:/usr/local/bin:/usr/bin:/bin; for s in gopls clangd tsserver typescript-language-server pyright pyright-langserver pylsp rust-analyzer jdtls solargraph ruby-lsp intelephense csharp-ls OmniSharp; do command -v $s; done | tr '\n' ' ')"

address() {   # <project>: repository and commit
  case $1 in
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
    eslint) echo eslint/eslint a317552d1ecd184c5ec85c3feccf66235ac58cc9 ;;
    coroutines) echo Kotlin/kotlinx.coroutines c4b492a719ab8e944c183cb7f00d8ba494fc2715 ;;
    bloc) echo felangel/bloc 57a02264a155b6146deffbce7c0f19a4d8b2bbb5 ;;
    cats) echo typelevel/cats f5b36d257b2e863b144a755ac11332ba394bc1d2 ;;
    swift-nio) echo apple/swift-nio cb3283c667031003bd44254e15b725467ae444ac ;;
    *) return 1 ;;
  esac
}

cat > $U/ask.py <<'END'
import base64, collections, difflib, gzip, hashlib, itertools, json, os, pathlib, queue, random, re, shutil, signal, sqlite3, subprocess, sys, threading, time, traceback
P, Counter = pathlib.Path, collections.Counter
W = P(os.environ.get('UPW', '.'))
SRC, BIN = W / 'src', W / 'bin'
SEED, OLD, NEW = 20261224, os.environ.get('UP_OLD', 'v0.64.14'), 'new'
PAIR = OLD != 'v0.64.14'   # two of our own versions: every difference counts
AGAIN = OLD + ', second store'   # the control: what differs between two stores of the same version is no change
MODEL = 'new, with the ranking model'   # v0.64.14 downloads that model by itself, the new version only with this setting (#2465)
LITTLE = 'new, little memory for names'   # only for two of our own versions: names of links that do not fit into memory are looked up in the store
FOLDER, BINARY = {AGAIN: 'two', MODEL: 'mod', LITTLE: 'lit'}, {AGAIN: OLD, MODEL: NEW, LITTLE: NEW}
MEMORY = 'GORTEX_SQLITE_EDGE_TEXTS_MB'
SYSPATH = '/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin'
ONLY = {'redis': 'src/'}   # where the symbols of a project are drawn from
BAD = []
MINUTES = {'redis': 40, 'fmt': 35, 'composer': 30, 'vue': 30, 'sqlalchemy': 55, 'newtonsoft': 32, 'commons-lang': 40, 'tokio': 24, 'rubocop': 24, 'caddy': 48}   # what a pair needed on 24 December, a little more
RESTLESS = set()   # projects that did not come to rest after the branch switch


def say(*a):
    print(*(x.replace('v0.64.14', OLD) if isinstance(x, str) else x for x in a), flush=True)


def check(ok, what):
    say('RESULT', 'ok ' if ok else 'BAD', what)
    if not ok:
        BAD.append(what)
    return ok


# ---------------------------------------------------------------- one version in its own home folder

class Home:
    def __init__(self, version, repo):
        self.v, self.repo, self.d = version, repo, W / f'{FOLDER.get(version, version[:3])}-{repo}'
        shutil.rmtree(self.d, ignore_errors=True)
        self.home, self.path = self.d / 'h', self.d / repo
        for p in (self.home / 'bin', self.d / 'tmp'):
            p.mkdir(parents=True)
        shutil.copy2(BIN / BINARY.get(version, version) / 'gortex', self.home / 'bin' / 'gortex')
        subprocess.run(['cp', '-a', str(SRC / repo), str(self.path)], check=True)
        self.env = {'HOME': str(self.home), 'USER': 'user', 'LOGNAME': 'user', 'LANG': 'C.UTF-8', 'SHELL': '/bin/bash', 'TERM': 'dumb', 'TMPDIR': str(self.d / 'tmp'),
                    'PATH': ':'.join([str(self.home / 'bin'), os.environ.get('UP_GOBIN', ''), SYSPATH]), 'GOMODCACHE': str(W / 'gomod'), 'GOCACHE': str(W / f'gocache-{FOLDER.get(version, version[:3])}'), 'GOPATH': str(W / 'gopath'), 'GOTOOLCHAIN': 'local'}
        self.pid = None
        if version == LITTLE:   # 1 MiB holds about 20,000 names; the small projects get none
            self.env[MEMORY] = '0' if repo in ('fmt', 'composer', 'zap') else '1'
        if version == MODEL:   # the daemon's own configuration file, as docs/configuration.md names it
            (self.home / '.gortex').mkdir()
            (self.home / '.gortex/.gortex.yaml').write_text('search:\n  rerank_embedder: true\n')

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

    def rows(self):
        """every symbol and every link of the main index: (names of the columns, rows); left out is what says nothing about the code"""
        c, out, one = self.store(), {}, lambda v: sys.intern(v) if isinstance(v, str) else v
        for t, table in (('nodes', 'nodes'), ('edges', self.links)):
            cols = sorted((r[1] for r in c.execute(f'PRAGMA table_xinfo({table})') if r[1] not in NOT_CODE[t]), key=lambda x: (x == 'meta', x))
            out[t] = cols, [tuple(map(one, r)) for r in c.execute(f'SELECT {", ".join(cols)} FROM {table} WHERE 1 = 1{self.main[t]}')]
        c.close()
        return out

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


NOT_CODE = {'nodes': {'view_gen', 'updated_at', 'clone_sig'}, 'edges': {'id', 'view_gen', 'from_key', 'to_key', 'file_key', 'is_unresolved'}}


class Mcp:
    """a small MCP client over `gortex mcp` with the default tools; an unknown client gets its answers as JSON"""

    def __init__(self, home, cwd=None):
        self.h, self.n, self.q, self.shapes, self.unplaced = home, 0, queue.Queue(), {}, set()
        self.p = subprocess.Popen(['bash', '-c', 'gortex mcp; exit $?'], cwd=cwd or home.path, env=home.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=open(home.d / 'tmp/mcp.err', 'w'), text=True, bufsize=1)
        threading.Thread(target=lambda: [self.q.put(l) for l in self.p.stdout], daemon=True).start()
        self.ask('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'same-questions', 'version': '1.0'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})
        self.tools = sorted(t['name'] for t in (self.ask('tools/list', {}).get('result') or {}).get('tools', []))

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '\n')
        self.p.stdin.flush()

    def ask(self, method, params, timeout=180):
        self.n += 1
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = json.loads(self.q.get(timeout=1))
            except (queue.Empty, ValueError):
                if self.p.poll() is not None:
                    break
                continue
            if m.get('id') == self.n:
                return m
        return {'error': {'message': 'no answer in time', 'exit': self.p.poll()}}

    def tool(self, name, args):
        """(why it was refused or None, the answer)"""
        m = self.ask('tools/call', {'name': name, 'arguments': args})
        self.said = ''   # what a refusal says, uncut
        if 'error' in m:
            self.said = f"error {m['error'].get('code')}: {m['error'].get('message')}"
            return 'error: ' + str(m['error'].get('message'))[:160], None
        r = m.get('result') or {}
        text = [c.get('text', '') for c in r.get('content') or [] if c.get('type') == 'text']
        for t in text:
            try:
                o = json.loads(t)
            except ValueError:
                continue
            if isinstance(o, (dict, list)):
                if r.get('isError') or isinstance(o, dict) and o.get('error_code'):
                    self.said = f"{o.get('error_code') or 'no code'}: {o.get('message') or json.dumps(o)}" if isinstance(o, dict) else str(o)
                    return f"refused: {o.get('error_code') if isinstance(o, dict) else ''} {re.sub(r'[0-9]+', 'N', str(o.get('message') if isinstance(o, dict) else o))[:120]}", None
                return None, o
        self.said = ' '.join(text)
        if r.get('isError'):
            return 'refused: ' + ' '.join(text)[:160], None
        return (None, r['structuredContent']) if r.get('structuredContent') is not None else ('no JSON: ' + ' '.join(text)[:160], None)

    def shape(self, domain, op):
        """{field: the container it belongs to}, as this version's own schema says"""
        if (domain, op) not in self.shapes:
            why, o = self.tool('capabilities', {'domain': domain, 'operation': op, 'detail': 'schema'})
            found = []

            def walk(o):
                if isinstance(o, dict):
                    if isinstance(o.get('input_schema'), dict):
                        found.append(o)
                    for v in o.values():
                        walk(v)
                elif isinstance(o, list):
                    for v in o:
                        walk(v)
            walk(o)
            props = (found[0]['input_schema'].get('properties') or {}) if found else {}
            self.shapes[domain, op] = {f: c for c in ('output', 'options', 'arguments', 'source', 'context') for f in (props.get(c) or {}).get('properties') or {}}
            say(f'  {self.h.v} {domain}.{op}:', f'takes {sorted(props)}; shape {json.dumps(found[0].get("request_shape"))[:200]}' if found else f'no schema: {why or str(o)[:200]}')
        return self.shapes[domain, op]

    def question(self, domain, op, target=None, query=None, **fields):
        fields = {'max_bytes': 0, **fields}
        a = {'kind' if domain == 'analyze' else 'operation': op}
        if target:
            a['target'] = target
        if query:
            a['query'] = query
        for f, v in fields.items():
            if f not in self.shape(domain, op):
                self.unplaced.add(f'{domain}.{op}: {f}')
            a.setdefault(self.shape(domain, op).get(f, 'output'), {})[f] = v
        return self.tool(domain, a)


# ---------------------------------------------------------------- what an answer says, as sets

class Reader:
    def __init__(self, repo, root):
        self.repo, self.root = repo, str(root)

    def path(self, f):
        f = str(f or '')
        f = f[len(self.root) + 1:] if f.startswith(self.root + '/') else f
        return f[len(self.repo) + 1:] if f.startswith(self.repo + '/') else f

    def dicts(self, o):
        if isinstance(o, dict):
            yield o
            for v in o.values():
                yield from self.dicts(v)
        elif isinstance(o, list):
            for v in o:
                yield from self.dicts(v)

    def links(self, o):
        out = {}
        for d in o['edges'] if isinstance(o, dict) and isinstance(o.get('edges'), list) else self.dicts(o):
            f, t = d.get('from') or d.get('from_id'), d.get('to') or d.get('to_id')
            if isinstance(f, str) and isinstance(t, str):
                out[f, t, self.path(d.get('file_path') or d.get('file')), int(d.get('line') or d.get('start_line') or 0), str(d.get('kind') or '')] = str(d.get('origin') or '-')
        return out

    def ids(self, o):
        return [d['id'] for d in self.dicts(o) if isinstance(d.get('id'), str) and ('::' in d['id'] or '/' in d['id'])]

    def impact(self, o):
        return {d['id']: int(level) for level, rows in sorted((o.get('by_depth') or {}).items()) for d in rows or [] if d.get('id')}

    def places(self, o):
        return {(self.path(f), int(l)) for d in self.dicts(o) if (f := d.get('path') or d.get('file_path') or d.get('file')) and (l := d.get('line') or d.get('start_line'))}

    def symbols(self, o):
        return {(str(d.get('name')), str(d.get('kind')), int(d.get('start_line') or d.get('line') or 0)) for d in self.dicts(o) if d.get('name') and d.get('kind')}

    def tests(self, o):
        rows = o.get('test_targets') if isinstance(o, dict) else None
        out = set()
        for r in rows or []:
            if isinstance(r, dict):
                f = self.path(r.get('file') or r.get('file_path') or r.get('path') or r.get('test_file'))
                names = next((v for v in r.values() if isinstance(v, list)), None)
                out |= {(f, str(n.get('name') or n.get('id') if isinstance(n, dict) else n)) for n in names} if names else {(f, str(r.get('name') or r.get('id') or ''))}
            else:
                out.add((self.path(r), ''))
        return out


def cut_marks(o):
    """does the answer say that it is cut"""
    return sorted(k for k, v in o.items() if v and ('trunc' in k or k == 'budget_hit') and not k.startswith('_original')) if isinstance(o, dict) else []


KINDS = {   # question: (tool, operation, fields)
    'search': ('search', 'symbols', {'limit': 10}),
    'usages': ('relations', 'usages', {'limit': 0}),
    'callers': ('relations', 'callers', {'limit': 20000}),
    'callees': ('trace', 'call_chain', {'limit': 20000}),
    'dependents': ('relations', 'dependents', {'limit': 20000}),
    'impact': ('change', 'impact', {'limit': 20000}),
    'source': ('read', 'source', {}),
    'outline': ('read', 'summary', {}),
}
ALL = {'usages, all symbols': 'usages', 'callers, all symbols': 'callers'}   # also asked for every symbol that has a user
LINKS = ('usages', 'callers', 'callees', 'dependents', *ALL)
CENSUS = 4000
CALLERS = ('redis', 'caddy', 'prometheus')   # the check for usages and callers has no Go project, so they are asked here


def asked(repo, kind):
    return PAIR or repo in CALLERS or ALL.get(kind, kind) not in ALL.values()


def as_seen(kind, links):
    """what a user sees of a link: a place for usages, a pair of symbols for the rest"""
    return {(l[2], l[3]) if kind.startswith('usages') else (l[0], l[1]) for l in links}


def follows_only(kind, about, links, now):
    """the links that hang on a symbol which the new answer does not reach any more, or only at its last level: missing because of another link"""
    if kind.startswith('usages'):
        return set()
    here, there = (0, 1) if kind == 'callees' else (1, 0)
    step, level, at = collections.defaultdict(list), {about: 0}, [about]
    for l in now:
        step[l[here]].append(l[there])
    while at:
        at = [level.setdefault(m, level[n] + 1) and m for n in at for m in step.get(n, ()) if m not in level]
    last = {'callers': 2, 'callees': 4, 'dependents': 3}[kind.split(',')[0]]   # how deep the question goes by default
    return {l for l in links if level.get(l[here], last) >= last}


def ask_all(m, r, plan, again=False, raw=None):
    """{(question, about what): (why refused, set, marks, rows with their origin)} and the time of each question"""
    out, ms = {}, collections.defaultdict(list)

    def put(kind, about, domain, op, read, target=None, query=None, **fields):
        t = time.time()
        why, o = m.question(domain, op, target, query, **fields)
        ms[kind].append((time.time() - t) * 1000)
        if kind == 'outline' and not again and isinstance(o, dict) and o.get('nodes'):   # the first answer, before any repeat
            FIRST.append((target['file'], not o.get('total_edges'), says_unfinished(o)))
        if raw is not None:
            for _ in range(4):   # an unfinished answer is asked for again, as a client would do
                if not unfinished(o) or WAITED['again'] >= 120:
                    break
                WAITED['again'] += 1
                WAITED['silent'] += not says_unfinished(o)
                time.sleep(0.3)
                why, o = m.question(domain, op, target, query, **fields)
            WAITED['left'] += unfinished(o)
            text = ID.sub('<id>', json.dumps([why, o], sort_keys=True).replace(str(m.h.d), '<home>')).encode()
            raw[kind, about] = hashlib.sha256(text).digest(), gzip.compress(text, 1)
        if why and not again:
            REFUSED.append((kind, about, why, m.said))
        if kind not in SHOWN[m.h.v] and not why:
            SHOWN[m.h.v].add(kind)
            say(f'  {m.h.v} {kind}: fields {sorted(o) if isinstance(o, dict) else type(o).__name__}; begins {json.dumps(o)[:330]}')
        got = None if why else read(o)
        out[kind, about] = (why, got if got is None or isinstance(got, (set, str, list)) else set(got), [] if why or kind == 'search' else cut_marks(o), got if isinstance(got, dict) else {},
                            {} if why or not isinstance(o, dict) else {k: o[k] for k in ('heuristic_suppressed', 'text_matched_suppressed', 'name_only_candidates', 'caveat', 'total_edges', 'total_affected', 'risk') if o.get(k)})

    for s in plan['symbols'][::5] if again else plan['symbols']:
        for kind, (domain, op, fields) in KINDS.items():
            if not asked(m.h.repo, kind):
                continue
            if kind == 'search':
                put(kind, s['id'], domain, op, lambda o: r.ids(o)[:10], query=s['name'], **fields)
                if not again and len(out) % 5 == 0:   # the same question at once again
                    why, o = m.question(domain, op, query=s['name'], **fields)
                    TWICE[m.h.v] += [set(r.ids(o)[:10]) != set(out[kind, s['id']][1] or ())]
            elif kind == 'source':
                put(kind, s['id'], domain, op, lambda o: next((d['source'] for d in r.dicts(o) if isinstance(d.get('source'), str)), ''), target={'symbol': s['id']}, **fields)
            elif kind == 'outline':
                put(kind, s['id'], domain, op, r.symbols, target={'file': f"{m.h.repo}/{s['file']}" if s['file'].startswith(m.h.repo + '/') else s['file']}, **fields)   # tokio/src would be read as src of tokio
            else:
                put(kind, s['id'], domain, op, r.links if kind in LINKS else r.impact, target={'symbol': s['id']}, **fields)
    if not again or raw is not None:   # in the second mode a few of these are asked twice too, to see which fields always change
        for s in plan['census'] if m.h.repo in CALLERS and not again else ():
            for kind, same in ALL.items():
                if same == 'usages' or s['kind'] != 'type':
                    domain, op, fields = KINDS[same]
                    put(kind, s['id'], domain, op, r.links, target={'symbol': s['id']}, **fields)
        for i in plan['tests'][:5] if again else plan['tests']:
            put('test targets', i, 'change', 'tests', r.tests, target={'symbol': i})
        for q in plan['texts'][::6] if again else plan['texts']:
            put('text', q, 'search', 'text', r.places, query=q, limit=1000)
        put('dead code', 'project', 'analyze', 'dead_code', lambda o: {d['id'] for d in o.get('dead_code') or []}, limit=1_000_000)
        put('overview', 'project', 'explore', 'outline', lambda o: json.dumps(o, sort_keys=True))
    return out, {k: round(sorted(v)[len(v) // 2], 1) for k, v in ms.items()}


SHOWN, TWICE = collections.defaultdict(set), collections.defaultdict(list)
WAITED = Counter()   # answers of one session that were unfinished
REFUSED = []   # the refused questions of one session: kind, about what, the reason in short, the whole text


def refusals(repo, store):
    """why questions were refused: the first line, counted for each kind of question, with one example; returns all of them"""
    groups, some = collections.defaultdict(list), [[k, about, ' '.join((said or why).strip().split('\n')[0].split())] for k, about, why, said in REFUSED]
    REFUSED.clear()
    for kind, about, why in some:   # names, paths and numbers are left out, so that the same reason is counted once
        groups[kind, re.sub(r'[0-9a-f]{12,}|[0-9]+', 'N', re.sub(r"""[^\s"'`(=]*(?:/|::)[^\s"'`),]*""", '<name>', why.replace(about, '<name>')))[:300]].append((about, why))
    for (kind, why), x in sorted(groups.items(), key=lambda z: (-len(z[1]), z[0])):
        say(f'REFUSED {repo} {store} | {kind}: {len(x)} times | {why} | for example {x[0][0]}: {x[0][1][:400]}')
    return some
FIRST = []   # the outlines of one session: file, without a link, says so


def no_links(repo, store):
    """how many outlines of this store came without a single link at the first try"""
    bare = [x for x in FIRST if x[1]]
    say(f'OUTLINES {repo} {store}: {len(FIRST)} with symbols, {len(bare)} of them without a link, {sum(x[2] for x in bare)} of those say so; files {dict(Counter(x[0] for x in bare).most_common(8))}')
    FIRST.clear()
ID = re.compile(r'\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b')
# which view an answer comes from, and the checksum of the whole answer: they always differ between two stores
IDENTITY = {'etag', 'requested_view', 'actual_view', 'checkout_id', 'checkout_incarnation', 'view_fingerprint', 'commit_generation_id', 'dirty_generation_id', 'route_epoch'}


def says_unfinished(o):
    """does the answer say that something is still missing"""
    f = o.get('freshness') if isinstance(o, dict) else None
    return isinstance(f, dict) and f.get('graph_freshness') == 'pending'


def unfinished(o):
    """the same, and an outline with symbols and without a single link: then the time for reading the links ran out"""
    return says_unfinished(o) or isinstance(o, dict) and 'etag' in o and bool(o.get('nodes')) and o.get('total_edges') == 0


# ---------------------------------------------------------------- what is asked

TEST = re.compile(r'(^|/)(tests?|specs?|testing|__tests__|testdata|benchmarks?)(/|$)|_test\.|\.spec\.|\.test\.|Tests?\.\w+$|/test_[^/]*$|(^|/)src/test/', re.I)
USE = "('calls', 'references', 'instantiates', 'implements', 'extends', 'composes')"


def draw(home, files):
    """the symbols, tests and text searches; everything from the list of v0.64.14 and the source"""
    repo, c = home.repo, home.store()
    r = Reader(repo, home.path)
    users = dict(c.execute(f'SELECT to_id, count(DISTINCT from_id) FROM {home.links} WHERE kind IN {USE}{home.main["edges"]} GROUP BY 1'))
    rows = []
    for i, kind, name, f, l in c.execute(f"SELECT id, kind, name, file_path, start_line FROM nodes WHERE kind IN ('function', 'method', 'type', 'interface'){home.main['nodes']}"):
        f = r.path(f)
        if f in files and l and i.startswith(repo + '/') and re.fullmatch(r'[A-Za-z_$~][\w$]*[?!=]?', name or '') and f.startswith(ONLY.get(repo, '')):
            rows.append({'id': i, 'kind': 'type' if kind == 'interface' else kind, 'name': name, 'file': f, 'line': l, 'users': users.get(i, 0)})
    c.close()
    rows.sort(key=lambda s: s['id'])
    out, pools = [], {}
    for half, some in (('many', [s for s in rows if s['users'] >= 3]), ('rest', [s for s in rows if s['users'] < 3])):
        part = collections.defaultdict(list)
        for s in some:
            part[s['kind']].append(s)
        for k in part:
            random.Random(f'{SEED} {repo} {half} {k}').shuffle(part[k])
        chosen = []
        while len(chosen) < 75 and any(part.values()):   # in equal parts, as far as the language has them
            for k in sorted(part):
                if part[k] and len(chosen) < 75:
                    chosen.append(part[k].pop())
        pools[half] = chosen
        out += [{**s, 'half': half} for s in chosen]
    tests = [s['id'] for s in pools['many'] if not TEST.search(s['file'])][:20]

    rnd, lines, comments = random.Random(f'{SEED} {repo} text'), [], []
    code = {f for s in rows for f in (s['file'],)}
    for f in sorted(code):
        for t in files[f]:
            t = t.strip()
            if re.match(r'(//+|#+|\*+|--)\s+\w', t):
                comments += re.findall(r'\b[A-Za-z]{4,} [a-z]{4,}\b', t)
            elif 18 <= len(t) <= 90 and t.isascii() and re.search(r'\w{4}', t):
                lines.append(t)
    names = sorted({s['name'] for s in rows if len(s['name']) >= 6})
    texts, many = [], lambda q: sum(q in t for f in files for t in files[f])
    for pool, n in ((names, 10), (sorted(set(lines)), 10), (sorted(set(comments)), 10)):
        got = 0
        for q in rnd.sample(pool, min(len(pool), 400)):
            if got < n and q not in texts and 1 <= many(q) <= 700:
                texts.append(q)
                got += 1
    say(f'SAMPLE {repo}: {len(rows)} functions, methods and types; drawn', dict(Counter((s['half'], s['kind']) for s in out)), f'; {len(tests)} for tests, {len(texts)} text searches')
    census = [s for s in rows if s['users']]
    random.Random(f'{SEED} {repo} census').shuffle(census)
    say(f'CENSUS {repo}: {len(census)} of {len(rows)} symbols have a user in v0.64.14, asked are {min(CENSUS, len(census)) if repo in CALLERS else 0}')
    return {'symbols': out, 'tests': tests, 'texts': texts, 'census': census[:CENSUS]}


# ---------------------------------------------------------------- why a link is missing

BOUND, FLOW = ('param', 'local'), ('value_flow', 'arg_of', 'returns_to', 'param_of')
STILL = 'in the store and not hidden, but not in the answer'

plain = lambda i: re.sub(r'(_L\d+|#\w+)+$', '', re.split(r'::|\.', i)[-1]) if '::' in i else i.rsplit('/', 1)[-1]


class Causes:
    """all symbols and links of a store"""

    def __init__(self, home):
        c, self.r, one = home.store(), Reader(home.repo, home.path), sys.intern
        self.at, self.into = collections.defaultdict(list), collections.defaultdict(list)
        self.nodes, self.by_name, self.named = {}, collections.defaultdict(list), {}
        paths = {}
        for f, t, k, file, line, o in c.execute(f'SELECT from_id, to_id, kind, file_path, line, origin FROM {home.links} WHERE 1 = 1{home.main["edges"]}'):
            file = paths.setdefault(file, one(self.r.path(file)))
            e = (one(f), one(t), one(k), one(o or '-'), file, line)
            self.at[file, line].append(e)
            self.into[e[1]].append(e)
        for i, k, n, f, l in c.execute(f'SELECT id, kind, name, file_path, start_line FROM nodes WHERE 1 = 1{home.main["nodes"]}'):
            f = self.r.path(f)
            self.nodes[i] = (k, n, f, l)
            if k in ('function', 'method') and f and l:
                self.by_name[n].append((f, l, i))
                self.named.setdefault((f, n), i)
        c.close()

    def back(self, seed, depth, strict):
        """{symbol: the link that leads from it towards the seed}; strict = not through parameters, variables and data flow"""
        way, level = {seed: None}, [seed]
        for _ in range(depth):
            after = []
            for t in level:
                for e in self.into.get(t, ()):
                    if e[0] in way or e[2] in ('defines', 'member_of') or strict and e[2] in FLOW:
                        continue
                    way[e[0]] = e
                    if not strict or self.nodes.get(e[0], '?')[0] not in BOUND:
                        after.append(e[0])
            level = after
        return way

    def broken(self, old, seed, i, depth):
        """why does a symbol no longer count as something that depends on the seed: (cause, note, the chain in the old store)"""
        if old.nodes.get(i, '?')[0] in BOUND:
            return 'is itself a parameter or a variable', [], []
        for strict in (True, False):
            key = seed, depth, strict
            if key not in old.ways:
                old.ways[key] = old.back(*key)
            way, chain, at = old.ways[key], [], i
            while way.get(at):
                chain.append(way[at])
                at = way[at][1]
            if chain:
                break
        if not chain:
            return 'no chain found', [], []
        if not strict:   # a function whose own parameter or variable has the asked type does depend on it
            if len(chain) == 2 and chain[1][2] == 'typed_as' and chain[0][1].split('#')[0] == i:
                return 'only through its own parameter or variable of this type', [], chain
            return 'only through a parameter, a variable or data flow', [], chain
        for e in reversed(chain):
            cause, note = self.why((e[0], e[1], e[4], e[5], e[2]))
            if cause != STILL:
                return 'link gone: ' + cause, note, chain
        return 'every link is still there', [], chain

    ways = {}

    def spread(self, t, file):
        """where the candidates of a name are, seen from the caller's file"""
        some = {x[0] for x in self.by_name.get(plain(t), ())}
        n, folder = len(self.by_name.get(plain(t), ())), file.rsplit('/', 1)[0] if '/' in file else ''
        near = {x for x in some if (x.rsplit('/', 1)[0] if '/' in x else '') == folder and x != file}
        own = sum(x[0] == file for x in self.by_name.get(plain(t), ()))
        return 'only one candidate' if n <= 1 else 'own file' if own > 1 else 'one other file of the folder' if len(near) == 1 and not own else 'several files of the folder' if near else 'elsewhere'

    def why(self, link):
        f, t, file, line, kind = link
        here = self.at.get((file, line), ())
        same = [e for e in here if e[0] == f and e[1] == t]
        if same:
            org = sorted({e[3] for e in same})
            return f'hidden as a name match, {self.spread(t, file)}' if set(org) <= {'text_matched', 'speculative'} else STILL, org
        if t in self.nodes and f in self.nodes and (e := next((e for e in here if e[1] == t), None)):
            return 'starts at another symbol', [e[0]]
        if (e := next((e for e in here if e[0] == f and e[1] in self.nodes and plain(e[1]) == plain(t) and e[1] != t), None)):
            return 'leads to another declaration', [e[1], e[3]]
        if (e := next((e for e in here if 'unresolved' in e[1] and plain(e[1]) == plain(t)), None)):
            return 'left open', [e[1]]
        if (e := next((e for e in here if plain(e[1]) == plain(t) and e[1] not in self.nodes), None)):
            return 'leads out of the project', [e[1]]
        if t not in self.nodes or f not in self.nodes:
            return 'a symbol has another ID or is gone', [i for i in (f, t) if i not in self.nodes]
        return 'no link to that name at this place', [f'{e[2]} {e[1]}' for e in here[:3]]


def show_link(files, link, note, new, old):
    f, t, file, line, kind = link
    x = files.get(file) or []
    say(f'   {kind} {file}:{line}  {f.split("/", 1)[-1]}  ->  {t.split("/", 1)[-1]}   (v0.64.14: {old}; now: {note})')
    for i in range(max(1, line - 1), min(len(x), line + 1) + 1):
        say(f'       {">" if i == line else " "} {i}: {x[i - 1].strip()[:150]}')
    for i in [t, *[n for n in note if n in new.nodes and n != f][:1]]:
        if i in new.nodes and (d := files.get(new.nodes[i][2])) and new.nodes[i][3] and new.nodes[i][3] <= len(d):
            say(f'         {"asked" if i == t else "now  "} {new.nodes[i][2]}:{new.nodes[i][3]}: {d[new.nodes[i][3] - 1].strip()[:150]}')
    others = [c for c in new.by_name.get(plain(t), ()) if c[2] != t]
    if others:
        say(f'         {len(others)} more with this name, for example ' + ', '.join(f'{c[0]}:{c[1]}' for c in others[:3]))


# ---------------------------------------------------------------- two of our own versions: every difference counts

RESTART, STEADY, UPGRADE = OLD + ', started again', OLD + ', started a second time', 'store of ' + OLD + ', opened by the new version'
MAIN, TREE, SWITCH = 'main checkout', 'linked worktree', 'after a branch switch'
NOTHING = '(not there)'


def differences(x, y, p=''):
    """where two answers differ: (field without positions, what the first has, what the second has)"""
    if isinstance(x, dict) and isinstance(y, dict):
        for k in sorted(x.keys() | y.keys()):
            if k in x and k in y:
                yield from differences(x[k], y[k], f'{p}.{k}')
            else:
                yield f'{p}.{k}', x.get(k, NOTHING), y.get(k, NOTHING)
    elif isinstance(x, list) and isinstance(y, list):
        a, b = ([json.dumps(z, sort_keys=True) for z in q] for q in (x, y))
        gone, new = list((Counter(a) - Counter(b)).elements()), list((Counter(b) - Counter(a)).elements())
        same = collections.defaultdict(lambda: ([], []))   # rows about the same symbol or link
        for side, q in enumerate((gone, new)):
            for c in q:
                z = json.loads(c)
                same[tuple(str(z.get(f)) for f in ('id', 'from', 'to', 'kind', 'name')) if isinstance(z, dict) else c][side].append(z)
        if any(len(u) != len(w) for u, w in same.values()):
            yield f'{p}[rows]', gone, new
        elif gone:
            for u, w in same.values():
                for c, d in zip(u, w):
                    yield from differences(c, d, f'{p}[]')
        elif a != b:
            yield f'{p}[order]', *next((json.loads(c), json.loads(d)) for c, d in zip(a, b) if c != d)
    elif x != y or type(x) is not type(y):
        yield p, x, y


def fields(a, b, k):
    """the differences of one question"""
    if k not in a or k not in b:
        return [('(asked only once)', k in a, k in b)]
    return [] if a[k][0] == b[k][0] else [d for d in differences(*(json.loads(gzip.decompress(z[k][1])) for z in (a, b))) if d[0].rsplit('.', 1)[-1] not in IDENTITY]


def compare(repo, what, a, b, moving, known=None):
    """every question, word by word. moving: fields that change when the same session asks again; known: how the base differs from itself.
    A field that also differs between two runs of the base, in more than 5 % of the answers to that kind of question, proves nothing: it is named and left out"""
    n, groups, out = Counter(), collections.defaultdict(list), []
    usual = {k: {d[0] for d in fields(*known, k)} for k in a} if known else {}
    asked_of, often = Counter(k[0] for k in a), Counter((k[0], p) for k, z in usual.items() for p in z)
    shaky = {x: c for x, c in often.items() if 20 * c > asked_of[x[0]] > 1 and x not in moving}
    if shaky:
        say(f'UNSTABLE {repo} | {what}: left out, because two runs of the base differ there too: ' + ', '.join(f'{kind} {p} ({c} of {asked_of[kind]})' for (kind, p), c in sorted(shaky.items())))
    said = lambda z: json.loads(gzip.decompress(z[1]))[1]
    is_cut = lambda z: bool(cut_marks(said(z)))
    # the form without links also lists symbols that the full form leaves out, for example the annotations of a Java file
    names = lambda o, file: sorted(i for i in {str(x.get('id')) for x in o.get('nodes') or []} if i == file or i.startswith(file + '::'))
    for k in a:
        n['asked'] += 1
        found = fields(a, b, k)
        n['not the same'] += bool(found)
        found = [d for d in found if (k[0], d[0]) not in moving]
        n['not the same, without times and the like'] += bool(found)
        own = [d for d in found if d[0] not in usual.get(k, ()) and (k[0], d[0]) not in shaky]
        if own and k[0] == 'outline' and (unfinished(said(a[k])) or unfinished(said(b[k]))):   # links are missing on one side; the symbols still have to be the same
            n['outlines without links'] += 1
            n['only first'] += unfinished(said(a[k])) and not unfinished(said(b[k]))
            n['only second'] += unfinished(said(b[k])) and not unfinished(said(a[k]))
            first, second = (names(said(z), k[1].split('::')[0]) for z in (a[k], b[k]))
            own = [('[].nodes[id]', [i for i in first if i not in second], [i for i in second if i not in first])] if first != second else []
        if own and what.startswith('a new index') and is_cut(a[k]) and is_cut(b[k]):   # which rows a cut answer has depends on the order in the store
            n['cut in both'] += 1
            continue
        n['left to explain'] += bool(own)
        for p, x, y in own:
            groups[k[0], p].append((k[1], x, y))
            out.append((*k, p, json.dumps(x), json.dumps(y)))
    say(f'PAIR {repo} | {what}: ' + ', '.join(f'{q} {n[q]}' for q in ('asked', 'not the same', 'not the same, without times and the like', *(q for q in ('cut in both', 'outlines without links', 'only first', 'only second') if n[q]), 'left to explain')))
    for at, ((kind, p), some) in enumerate(sorted(groups.items(), key=lambda g: -len(g[1]))):
        if at == 40:
            say(f'  FIELD {repo} | {what} | {len(groups) - at} more fields: ' + ', '.join(f'{kind} {p} {len(some)}' for (kind, p), some in sorted(groups.items(), key=lambda g: -len(g[1]))[at:])[:3000])
            break
        say(f'  FIELD {repo} | {what} | {kind} {p}: {len(some)} times, in {len({s[0] for s in some})} answers')
        for about, x, y in random.Random(f'{SEED} {repo} {kind} {p}').sample(some, min(5, len(some))):
            say(f'      {about}: first {json.dumps(x)[:260]} | second {json.dumps(y)[:260]}')
    return n['left to explain'], out


def seen(v):
    return v if v is None or isinstance(v, (str, int, float)) else repr(v)


def stores(repo, what, a, b, keep=None):
    """every symbol and every link of two stores, with all columns; the last column (meta) is also counted apart. keep: gets every row that differs"""
    bad = 0
    for t, name in (('nodes', 'symbols'), ('edges', 'links')):
        (one, x), (two, y) = a[t], b[t]
        if one != two:   # a column that only one of them has cannot be compared
            both = [c for c in one if c in two]
            say(f'  STORE {repo} | {what} | {name}: columns of one side only: {sorted(set(one) ^ set(two))}')
            x, y = ([tuple(r[cols.index(c)] for c in both) for r in rows] for cols, rows in ((one, x), (two, y)))
        else:
            both = one
        n, sides = {}, {}
        for part in ('without meta', 'all'):
            cut = (lambda r: r[:-1]) if part == 'without meta' and both[-1] == 'meta' else (lambda r: r)
            p, q = Counter(map(cut, x)), Counter(map(cut, y))
            sides[part] = p - q, q - p
            n[part] = [sum(s.values()) for s in sides[part]]
        bad += sum(n['all'])
        say(f'STORE {repo} | {what} | {name}: {len(x)} and {len(y)}; only in the first {n["without meta"][0]}, only in the second {n["without meta"][1]}; with the column meta {n["all"][0]} and {n["all"][1]}')
        if keep is not None:
            if max(n['all']) > 20_000:   # then something else is wrong, and the log could not hold it
                say(f'  STORE {repo} | {what} | {name}: too many rows differ, only the first 20,000 of each side are kept')
            keep[f'{what} | {name}'] = {'columns': list(both), **{side: [list(map(seen, r)) for r in itertools.islice(rows.elements(), 20_000)] for side, rows in zip(('first', 'second'), sides['all'])}}
            if name == 'links' and {'from_id', 'to_id', 'kind', 'line'} <= set(both):   # the same place with another target
                at = collections.defaultdict(lambda: ([], []))
                for i, side in enumerate(sides['without meta']):
                    for r in side.elements():
                        r = dict(zip(both, r))
                        at[str(r['from_id']), r['line'] or 0, str(r['kind'])][i].append(str(r['to_id']))
                if len(at) > 5_000:
                    say(f'  LINK {repo} | {what} | {len(at)} places differ, the first 5,000 follow')
                for (f, line, kind), (p, q) in sorted(at.items())[:5_000]:
                    say(f'  LINK {repo} | {what} | {f}:{line} {kind}: first {", ".join(sorted(p)) or "no link"} | second {", ".join(sorted(q)) or "no link"}')
        part = 'without meta' if sum(n['without meta']) else 'all'
        for s, side in zip(sides[part], ('first', 'second')):
            for r in sorted(s, key=repr)[:4]:
                say(f'      only in the {side}: ' + json.dumps({c: v if isinstance(v, (str, int, float)) else repr(v) for c, v in zip(both, r) if v not in (None, '', 0)})[:420])
    return bad


def pair(repo, files):
    raw, rows, outlines, plan, home, data, src = {}, {}, {}, None, None, {'repo': repo, 'pair': {}}, SRC / repo
    SHOWN.clear(), TWICE.clear()
    git = lambda *a, cwd=src: subprocess.run(['git', *a], cwd=cwd, capture_output=True, text=True, check=True).stdout.strip()
    far, near = git('rev-parse', 'HEAD~15'), git('rev-parse', 'HEAD~8')
    for name, c in ((TREE, far), (SWITCH, near)):
        say(f'COMMIT {repo} | {name}: {c[:12]},{git("diff", "--shortstat", "HEAD", c) or " no difference"}')

    def ask(v, stage, path, again=False):
        """one session in this folder asks everything; outside the main checkout every second question is enough"""
        some = plan if stage == MAIN else {k: q[::2] if k != 'census' else [] for k, q in plan.items()}
        m, r, t = Mcp(home, path), Reader(repo, path), time.time()
        for _ in range(120):   # a real answer first; in a worktree, that starts the work on its view
            why, o = m.question('search', 'symbols', query=some['symbols'][0]['name'], limit=10)
            if o and r.ids(o):
                break
            time.sleep(2)
        first = time.time() - t
        if stage == TREE:   # the question started the work on the worktree
            ready, _ = home.settle(900, 45, tree=(path, git('rev-parse', far + '^{tree}')))
            routes, base, layers = home.views()
            say(f'  {repo} {v}, {stage}: first answer after {first:.0f} s, ready {ready} s later; served from {[r[1:] for r in routes if r[0] == str(path)]}, published base {base}, layers {[l[1:] for l in layers]}')
        t, raw[v, stage] = time.time(), {}
        WAITED.clear()
        out, ms = ask_all(m, r, some, raw=raw[v, stage])
        outlines[v, stage] = {k: z[1] for k, z in out.items() if k[0] == 'outline'}
        no_links(repo, f'{v}, {stage}')
        if any(WAITED.values()):
            say(f'WAITED {repo} {v}, {stage}: {WAITED["again"]} questions asked again because the answer was unfinished ({WAITED["silent"]} did not say so); {WAITED["left"]} answers stayed unfinished')
        say(f'ASKED {repo} {v}, {stage}: {len(raw[v, stage])} questions in {time.time() - t:.0f} s; median ms {ms}; refused {sum(json.loads(gzip.decompress(z[1]))[0] is not None for z in raw[v, stage].values())}')
        data.setdefault('refused', {})[f'{v}, {stage}'] = refusals(repo, f'{v}, {stage}')
        if again:
            raw['again'] = {}
            ask_all(m, r, some, again=True, raw=raw['again'])
        m.p.stdin.close()

    fresh = {NEW: 'a new index', AGAIN: 'control: two new indexes of the base'}
    if MEMORY.encode() in (BIN / NEW / 'gortex').read_bytes():
        fresh[LITTLE] = 'a new index, little memory for names'
    for v in (OLD, RESTART, STEADY, UPGRADE, *fresh):
        kept = v in (RESTART, STEADY, UPGRADE)
        if kept:   # the same store, twice more with the same version and then with the new one
            home.v = v
            if v == UPGRADE:
                (home.home / 'bin' / 'gortex').unlink()
                shutil.copy2(BIN / NEW / 'gortex', home.home / 'bin' / 'gortex')
        else:
            if home:
                shutil.rmtree(home.d, ignore_errors=True)
            home = Home(v, repo)
        started = home.up(track=not kept)
        ready, row = home.settle()
        say(f'LISTED {repo} {v}:', {k: row.get(k) for k in ('files', 'nodes', 'edges')}, f'{"started" if kept else "tracked"} in {started} s, ready {ready} s later')
        check(bool(row.get('files')), f'{repo} {v}: the project is listed with its files')
        plan, tree = plan or draw(home, files), home.d / 'wt' / repo
        ask(v, MAIN, home.path, again=v == OLD)
        if kept:
            ask(v, TREE, tree)
        else:
            rows[v, MAIN] = home.rows()
            git('worktree', 'add', '-q', '--detach', str(tree), far, cwd=home.path)
            ask(v, TREE, tree)
            git('checkout', '-q', '--detach', near, cwd=home.path)
            # the slowest project that came to rest needed 100 s; one that did not come to rest once is not waited for so long again
            ready, row = home.settle(120 if repo in RESTLESS else 300, 45, commit=near)
            if ready is None:
                RESTLESS.add(repo)
            say(f'LISTED {repo} {v}, {SWITCH}:', {k: row.get(k) for k in ('files', 'nodes', 'edges')}, f'ready after {ready} s')
            ask(v, SWITCH, home.path)
        home.stop()
        rows[v, SWITCH] = home.rows()
        if not kept:
            before, after = (Counter(rows[v, s]['nodes'][1]) for s in (MAIN, SWITCH))
            other = sum(z != outlines[v, MAIN][k] for k, z in outlines[v, TREE].items())
            say(f'STAGES {repo} {v}: the switch took away {sum((before - after).values())} and added {sum((after - before).values())} symbols; in the worktree, {other} of {len(outlines[v, TREE])} outlines of files are not those of the main checkout; its layers hold {home.layers()} symbols')
        if v == STEADY:
            data['store, start'] = stores(repo, 'control: the base started a second time', rows.pop((RESTART, SWITCH)), rows[STEADY, SWITCH], data.setdefault('rows', {}))
        elif v == UPGRADE:
            data['store, existing'] = stores(repo, 'an existing store', rows.pop((STEADY, SWITCH)), rows.pop((UPGRADE, SWITCH)), data.setdefault('rows', {}))
        elif v in fresh:
            say(f'NAMES {repo} {v}: names of links and their length: {home.names()}; {MEMORY}={home.env.get(MEMORY, "not set")}')
            for s in (MAIN, SWITCH):
                data['store', v, s] = stores(repo, f'{fresh[v]}, {s}', rows[OLD, s], rows.pop((v, s)), data.setdefault('rows', {}))
    shutil.rmtree(home.d, ignore_errors=True)

    moving = {(k[0], d[0]) for k in raw['again'] for d in fields(raw[OLD, MAIN], raw['again'], k)}
    say(f'MOVING {repo}: fields that change when the same session asks again: {sorted(moving) or "none"}')
    compare(repo, 'for information: the base before and after a start', raw[OLD, SWITCH], raw[RESTART, MAIN], moving)
    compare(repo, 'for information: the base before and after a start, linked worktree', raw[OLD, TREE], raw[RESTART, TREE], moving)
    for s in (MAIN, TREE, SWITCH):
        compare(repo, f'{fresh[AGAIN]}, {s}', raw[OLD, s], raw[AGAIN, s], moving)
        for v in [v for v in fresh if v != AGAIN]:
            n, data['pair'][f'{fresh[v]}, {s}'] = compare(repo, f'{fresh[v]}, {s}', raw[OLD, s], raw[v, s], moving, (raw[OLD, s], raw[AGAIN, s]))
            check(not n, f'{repo}, {fresh[v]}, {s}: {len(raw[OLD, s])} questions, {n} answers differ')
        if s != SWITCH:
            compare(repo, f'control: the base started a second time, {s}', raw[RESTART, s], raw[STEADY, s], moving)
            n, data['pair'][f'an existing store, {s}'] = compare(repo, f'an existing store, {s}', raw[STEADY, s], raw[UPGRADE, s], moving, (raw[RESTART, s], raw[STEADY, s]))
            check(not n, f'{repo}, an existing store, {s}: {len(raw[STEADY, s])} questions, {n} answers differ')
    check(data['store, existing'] <= data['store, start'], f'{repo}, an existing store: {data["store, existing"]} symbols and links differ; between two starts of the base {data["store, start"]}')
    for s in (MAIN, SWITCH):
        usual = data.pop(('store', AGAIN, s))
        for v in [v for v in fresh if v != AGAIN]:
            new = data.pop(('store', v, s))
            check(new <= usual, f'{repo}, {fresh[v]}, {s}: {new} symbols and links differ; between two indexes of the base {usual}')
    check(len(plan['symbols']) == 150, f'{repo}: 150 symbols ({len(plan["symbols"])})')
    z = base64.b64encode(gzip.compress(json.dumps(data).encode(), 9)).decode()
    say(f'\nDATA {repo} {len(z)}')
    check(len(z) <= 12_000_000, f'{repo}: the data fits into the log ({len(z)} characters)')
    for i in range(0, len(z) if len(z) <= 12_000_000 else 0, 4000):
        print('DATA+', z[i:i + 4000])
    sys.stdout.flush()


# ---------------------------------------------------------------- one project

def project(repo):
    files = {}
    for f in subprocess.run(['git', 'ls-files'], cwd=SRC / repo, capture_output=True, text=True).stdout.splitlines():
        try:
            if (SRC / repo / f).is_file() and (SRC / repo / f).stat().st_size < 3_000_000:
                files[f] = (SRC / repo / f).read_text().split('\n')
        except (UnicodeDecodeError, OSError):
            pass
    say(f'\n######## {repo}: {len(files)} text files')
    if PAIR:
        return pair(repo, files)
    homes, answers, noise, times, plan, reasons = {}, {}, {}, {}, None, {}
    for z in (*SHOWN.values(), *TWICE.values()):
        z.clear()
    for v in (OLD, NEW, AGAIN, MODEL):
        h = homes[v] = Home(v, repo)
        tracked = h.up()
        ready, row = h.settle()
        say(f'LISTED {repo} {v}:', {k: row.get(k) for k in ('files', 'nodes', 'edges')}, f'tracked in {tracked} s, ready {ready} s later')
        plan = plan or draw(h, files)
        m = Mcp(h)
        for _ in range(60):   # a real answer first, then the questions
            why, o = m.question('search', 'symbols', query=plan['symbols'][0]['name'], limit=10)
            if o and Reader(repo, h.path).ids(o):
                break
            time.sleep(2)
        check(len(m.tools) in range(18, 26), f'{repo} {v}: the session has the short tools ({len(m.tools)})')
        t = time.time()
        answers[v], times[v] = ask_all(m, Reader(repo, h.path), plan)
        reasons[v] = refusals(repo, v)
        no_links(repo, v)
        noise[v] = ask_all(m, Reader(repo, h.path), plan, again=True)[0] if v in (OLD, NEW) else {}
        say(f'MODEL {repo} {v}: files of the ranking model in its home: {h.model() or "none"}')
        say(f'ASKED {repo} {v}: {len(answers[v])} questions in {time.time() - t:.0f} s; fields that this version does not take: {sorted(m.unplaced) or "none"}')
        m.p.stdin.close()
        h.stop()

    a, b = answers[OLD], answers[NEW]
    data = {'repo': repo, 'symbols': plan['symbols'], 'missing': {}, 'extra': {}, 'refused': [], 'causes': [], 'reasons': reasons}
    say(f'\n==== {repo}: the answers. Missing = v0.64.14 has it, the new version does not')
    total = Counter()
    for kind in [*KINDS, *ALL, 'test targets', 'text', 'dead code']:
        keys = [k for k in a if k[0] == kind]
        if not keys:
            continue
        row, lost_rows = Counter(), []
        for k in keys:
            (why, x, marks, *_), (why2, y, marks2, *_) = a[k], b[k]
            row['asked'] += 1
            if why or why2:
                row['refused by both' if why and why2 else 'refused only by v0.64.14' if why else 'REFUSED ONLY BY THE NEW VERSION'] += 1
                data['refused'].append((k, why, why2))
                continue
            row['cut, old'] += bool(marks)
            row['cut, new'] += bool(marks2)
            row['more counted than listed, old'] += (a[k][4].get('total_edges') or 0) > len(a[k][3]) > 0
            row['more counted than listed, new'] += (b[k][4].get('total_edges') or 0) > len(b[k][3]) > 0
            row['says that matches are left out, old'] += bool(a[k][4].get('heuristic_suppressed') or a[k][4].get('text_matched_suppressed'))
            row['says that matches are left out, new'] += bool(b[k][4].get('heuristic_suppressed') or b[k][4].get('text_matched_suppressed'))
            if kind == 'source':
                row['different text'] += x != y
                if x != y:
                    data['missing'].setdefault(kind, []).append((k[1], list(difflib.unified_diff(x.split('\n'), y.split('\n'), lineterm='', n=0))[2:8]))
                continue
            x, y = (as_seen(kind, x), as_seen(kind, y)) if kind in LINKS else (set(x), set(y))
            if kind == 'impact':   # parameters and variables are a group of their own
                x, y = ({i for i in z if not re.search(r'#(param|local):', i)} for z in (x, y))
                row['parameters and variables, old'] += len(a[k][3]) - len(x)
                row['parameters and variables, new'] += len(b[k][3]) - len(y)
            if marks and marks2:
                continue
            if marks2:
                x = x & y   # a cut new answer cannot show that a row is missing
            if marks:
                y = y & x   # and a cut old one not that a row is new
            if x - y:
                lost_rows.append((len(x - y), len(x), len(y), k[1]))
            row['rows, old'] += len(x)
            row['rows, new'] += len(y)
            row['missing'] += len(x - y)
            row['extra'] += len(y - x)
            row['answers with missing rows'] += bool(x - y)
            row['empty now, not before'] += bool(x) and not y
            if x - y and kind not in ALL:
                data['missing'].setdefault(kind, []).append((k[1], sorted(x - y)[:3000]))
            if y - x and kind not in ALL:
                data['extra'].setdefault(kind, []).append((k[1], sorted(y - x)[:3000]))
        share = f"{100 * row['missing'] / row['rows, old']:.2f} %" if row['rows, old'] else '-'
        say(f'ANSWERS {repo} | {kind}: ' + ', '.join(f'{n} {c}' for n, c in row.items() if c or n in ('missing', 'extra')) + f' | missing {share} | median {times[OLD].get(kind)} and {times[NEW].get(kind)} ms')
        if lost_rows:
            data.setdefault('lost', {})[kind] = sorted(lost_rows, reverse=True)[:3000]
        if lost_rows and kind in (*LINKS, 'impact', 'test targets'):
            part = Counter('all' if m == o else 'more than half' if 2 * m > o else '10 to 50 %' if 10 * m > o else 'up to 10 %' for m, o, _, _ in lost_rows)
            say(f'SHORTER {repo} | {kind}: {len(lost_rows)} of {row["asked"]} answers ({100 * len(lost_rows) / row["asked"]:.1f} %) miss rows, {sum(n < o for _, o, n, _ in lost_rows)} are shorter than before; of their rows are missing:', dict(part.most_common()),
                '| the most: ' + '; '.join(f'{i.split("/", 1)[-1]} {o} -> {n}' for m, o, n, i in sorted(lost_rows, reverse=True)[:6]))
        n = Counter()
        for v in (OLD, NEW):
            for k, z in noise[v].items():
                if k[0] == kind and (set(answers[v][k][1] or ()) != set(z[1] or ()) if kind != 'source' else answers[v][k][1] != z[1]):
                    n[v] += 1
        if n:
            say(f'  NOISE {repo} | {kind}: asked twice, a different answer: {dict(n)} of {len([k for k in noise[OLD] if k[0] == kind])}')
        total.update({'asked': row['asked'], 'cut': row['cut, old'] + row['cut, new'] if kind != 'impact' else 0, 'refused by both': row['refused by both']})
    groups = collections.defaultdict(list)
    for (k, why, why2) in data['refused']:
        if bool(why) != bool(why2):
            groups[k[0], why, why2].append(k[1])
    for (kind, why, why2), x in sorted(groups.items(), key=lambda z: -len(z[1])):
        say(f'  REFUSED BY ONE {repo} | {kind}: {len(x)} times | v0.64.14: {why}; new: {why2} | for example {x[0]}')
    for k, v in (data['missing'].get('source') or [])[:6]:
        say(f'  SOURCE {k}: {v}')

    # the control: the same version against itself, with a store of its own
    for kind in [*KINDS, *ALL, 'test targets', 'text', 'dead code']:
        n = {AGAIN: Counter(), NEW: Counter()}
        for k in [k for k in a if k[0] == kind]:
            for v in n:
                x, y = a[k], answers[v][k]
                if x[0] or y[0]:
                    n[v]['refused by one'] += bool(x[0]) != bool(y[0])
                    continue
                x, y = (as_seen(kind, x[3]), as_seen(kind, y[3])) if kind in LINKS else ({x[1]}, {y[1]}) if kind == 'source' else (set(x[1]), set(y[1]))
                n[v].update({'missing': len(x - y), 'extra': len(y - x), 'other answers': int(x != y)})
        if any(sum(c.values()) for c in n.values()):
            say(f'TWIN {repo} | {kind}: a second store of v0.64.14 ' + ', '.join(f'{k} {n[AGAIN][k]}' for k in ('missing', 'extra', 'other answers')) + ' | the new version ' + ', '.join(f'{k} {n[NEW][k]}' for k in ('missing', 'extra', 'other answers'))
                + (f' | refused by one: {n[AGAIN]["refused by one"]} and {n[NEW]["refused by one"]}' if n[AGAIN]['refused by one'] or n[NEW]['refused by one'] else ''))
    lists = {v: [set(answers[v]['search', s['id']][1] or ()) for s in plan['symbols']] for v in answers}
    n = [(x != y, x != z, y == z) for x, y, z in zip(lists[OLD], lists[NEW], lists[AGAIN])]
    say(f'TWIN {repo} | search lists: only the new version differs {sum(p and not q for p, q, _ in n)}, only the second store differs {sum(q and not p for p, q, _ in n)}, both differ {sum(p and q for p, q, _ in n)} (alike in {sum(p and q and r for p, q, r in n)})')
    data['lists'] = [[s['name'], s['id'], *[list(answers[v]['search', s['id']][1] or ()) for v in (OLD, NEW, AGAIN, MODEL)]] for s, (p, q, _) in zip(plan['symbols'], n) if p or q]
    short = lambda i: i.split('/', 1)[-1]
    for name, i, x, y, z, _ in random.Random(f'{SEED} {repo} lists').sample([l for l in data['lists'] if set(l[2]) != set(l[3]) and set(l[2]) == set(l[4])], min(10, sum(p and not q for p, q, _ in n))):
        say(f'  TWINROW {name!r} (asked for {short(i)}): gone ' + ', '.join(f'{x.index(j) + 1}. {short(j)}' for j in x if j not in y) + ' | new ' + ', '.join(f'{y.index(j) + 1}. {short(j)}' for j in y if j not in x))
    n = {v: (sum(x != y for x, y in zip(lists[OLD], lists[v])), sum((answers[OLD]['search', s['id']][1] or []) != (answers[v]['search', s['id']][1] or []) for s in plan['symbols'])) for v in (NEW, MODEL, AGAIN)}
    say(f'MODEL {repo} | search lists with other rows than v0.64.14, and with other rows or another order: ' + ', '.join(f'{v}: {a} and {b}' for v, (a, b) in n.items()))
    found = {v: sum(s['id'] in l for s, l in zip(plan['symbols'], lists[v])) for v in lists}
    say(f'TWIN {repo} | the asked symbol is in the first ten: {found}')

    # search: does the asked symbol, or an exact name, get lost?
    lost, worse = [], []
    for s in plan['symbols']:
        (w, x, *_), (w2, y, *_) = a['search', s['id']], b['search', s['id']]
        if w or w2:
            continue
        exact = lambda ids: [i for i in ids if plain(i) == s['name']]
        if s['id'] in x and s['id'] not in y:
            lost.append((s['id'], len(exact(x)), len(exact(y))))
        if [i for i in exact(x) if i not in y] and len(exact(y)) < len(y):
            worse.append((s['id'], [i for i in exact(x) if i not in y][:2], [i for i in y if plain(i) != s['name']][:2]))
    say(f"SEARCH {repo}: the asked symbol is in the first ten of v0.64.14: {sum(s['id'] in (a['search', s['id']][1] or ()) for s in plan['symbols'])}, of the new version: {sum(s['id'] in (b['search', s['id']][1] or ()) for s in plan['symbols'])}; "
        f'only in v0.64.14: {len(lost)}; an exact name lost although other names are listed: {len(worse)}')
    say(f"  the same question at once again gives other rows: v0.64.14 {sum(TWICE[OLD])} of {len(TWICE[OLD])}, new {sum(TWICE[NEW])} of {len(TWICE[NEW])}")
    changed = [s for s in plan['symbols'] if set(a['search', s['id']][1] or ()) != set(b['search', s['id']][1] or ())]
    same_names = [s for s in changed if sorted(map(plain, a['search', s['id']][1] or ())) == sorted(map(plain, b['search', s['id']][1] or ()))]
    say(f'  other rows in {len(changed)} of {len(plan["symbols"])} lists, in {len(same_names)} of them the names are the same')
    for s in changed[:6]:
        for v, z in ((OLD, a), (NEW, b)):
            say(f'  LIST {s["name"]!r} {v}: ' + ', '.join(f'{"" if i in (b if z is a else a)["search", s["id"]][1] else "*"}{i.split("/", 1)[-1]}' for i in z['search', s['id']][1] or ()))
    for x in lost[:5]:
        say('  LOST', x)
    for x in worse[:8]:
        say('  WORSE', x)

    # the files are the reference for the text search
    for q in plan['texts']:
        (w, x, mk, *_), (w2, y, mk2, *_) = a['text', q], b['text', q]
        if not (w or w2) and x != y:
            ref = {(f, i) for f in files for i, t in enumerate(files[f], 1) if q in t}
            say(f'  TEXT {q!r}: in the files {len(ref)}, v0.64.14 {len(x)} ({len(x - ref)} wrong), new {len(y)} ({len(y - ref)} wrong); missing now {sorted(x - y)[:3]}, extra now {sorted(y - x)[:3]}')

    # the links
    missing, seen, follows = {}, {}, set()
    for (kind, about), (w, x, mk, org, _) in a.items():
        if kind in LINKS and not w and not b[kind, about][0]:
            seen.update(org)
            if not b[kind, about][2]:
                now = b[kind, about][3]
                gone = as_seen(kind, org) - as_seen(kind, now)
                if gone:
                    lost = {l for l in org if next(iter(as_seen(kind, [l]))) in gone}
                    later = follows_only(kind, about, lost, now)
                    follows |= later
                    for l in lost - later:
                        missing.setdefault(l, []).append(kind)
    say(f'  {len(follows - set(missing))} more links are missing only because the link before them is missing')
    new, old = Causes(homes[NEW]), Causes(homes[OLD])
    old.ways = {}
    say(f'\n==== {repo}: {len(missing)} of {len(seen)} different links are missing ({100 * len(missing) / max(1, len(seen)):.2f} %), by cause')
    groups = collections.defaultdict(list)
    for l in sorted(missing):
        cause, note = new.why(l)
        origin = next((e[3] for e in old.at.get((l[2], l[3]), ()) if e[0] == l[0] and e[1] == l[1] and e[2] == l[4]), seen[l])
        groups[cause].append((l, note, origin))
        data['causes'].append((*l, cause, note, origin, sorted(set(missing[l]))))
    for cause, some in sorted(groups.items(), key=lambda g: -len(g[1])):
        say(f'CAUSE {repo} | {cause}: {len(some)} links ({100 * len(some) / max(1, len(seen)):.2f} %) to {len({x[0][1] for x in some})} symbols | kinds {dict(Counter(x[0][4] for x in some).most_common(6))} | in v0.64.14 {dict(Counter(x[2] for x in some))} | missing in {dict(Counter(q for x in some for q in set(missing[x[0]])))}')
        for l, note, origin in random.Random(f'{SEED} {repo} {cause}').sample(some, min(10, len(some))):
            show_link(files, l, note, new, origin)

    # impact and test targets: the first link that is gone on the way from the row to the asked symbol
    for kind, depth in (('impact', 3), ('test targets', 4)):
        groups2 = collections.defaultdict(list)
        for asked_id, rows in data['missing'].get(kind, []):
            for i in rows:
                i = i if kind == 'impact' else old.named.get(tuple(i)) or f'{i[0]}::{i[1]}'
                cause, note, chain = new.broken(old, asked_id, i, depth)
                groups2[cause].append((asked_id, i, note, chain))
        n = sum(len(some) for some in groups2.values())
        for cause, some in sorted(groups2.items(), key=lambda g: -len(g[1])):
            say(f'CAUSE {repo} | {kind} | {cause}: {len(some)} of {n} missing rows, in {len({x[0] for x in some})} answers | kinds {dict(Counter(old.nodes.get(x[1], ("?",))[0] for x in some).most_common(5))}')
            for asked_id, i, note, chain in random.Random(f'{SEED} {repo} {kind} {cause}').sample(some, min(10, len(some))):
                say(f'   {asked_id.split("/", 1)[-1]}  no longer has  {i.split("/", 1)[-1]}   {note or ""}')
                for e in chain:
                    say(f'       {e[0].split("/", 1)[-1]} -{e[2]} ({e[3]})-> {e[1].split("/", 1)[-1]}   {e[4]}:{e[5]}: {((files.get(e[4]) or []) + [""] * (e[5] or 1))[(e[5] or 1) - 1].strip()[:120]}')
        data['causes, ' + kind] = {c: [(x[0], x[1], x[2]) for x in some][:2000] for c, some in groups2.items()}

    # unused symbols, in both directions
    for title, x, y, users in (('no longer called unused', a, b, new), ('NEWLY CALLED UNUSED', b, a, old)):
        only = sorted((x['dead code', 'project'][1] or set()) - (y['dead code', 'project'][1] or set()))
        say(f'\nUNUSED {repo} | {title}: {len(only)}')
        for i in random.Random(f'{SEED} {repo} {title}').sample(only, min(12, len(only))):
            k, n, f, l = users.nodes.get(i) or (old if users is new else new).nodes.get(i) or ('?', plain(i), '?', 0)
            uses = [(g, j) for g in files for j, t in enumerate(files[g], 1) if (g, j) != (f, l) and re.search(rf'(?<!\w){re.escape(n)}(?!\w)', t)]
            say(f'   {k} {i.split("/", 1)[-1]} at line {l}: {(files.get(f) or [""] * (l + 1))[l - 1].strip()[:110]}')
            say(f'        the name is in {len(uses)} other lines, for example ' + '; '.join(f'{g}:{j}: {files[g][j - 1].strip()[:90]}' for g, j in uses[:2]))
        data.setdefault('unused', {})[title] = only[:4000]

    (w, x, *_), (w2, y, *_) = a['overview', 'project'], b['overview', 'project']
    if not (w or w2):
        flat = lambda o, p='': {k2: v2 for k, v in (o.items() if isinstance(o, dict) else enumerate(o)) for k2, v2 in flat(v, f'{p}.{k}').items()} if isinstance(o, (dict, list)) else {p: o}
        x, y = flat(json.loads(x)), flat(json.loads(y))
        x, y = ({k: v for k, v in z.items() if str(homes[OLD].d) not in str(v) and str(homes[NEW].d) not in str(v)} for z in (x, y))
        diff = [k for k in sorted(x.keys() | y.keys()) if x.get(k) != y.get(k)]
        say(f'\nOVERVIEW {repo}: {len(x)} and {len(y)} values, {len(diff)} differ: ' + '; '.join(f'{k}: {str(x.get(k))[:50]} / {str(y.get(k))[:50]}' for k in diff[:25]))

    check(len(plan['symbols']) == 150, f'{repo}: 150 symbols ({len(plan["symbols"])})')
    check(total['cut'] * 100 <= total['asked'], f'{repo}: at most 1 % of the answers are cut ({total["cut"]} of {2 * total["asked"]})')
    check(total['refused by both'] * 20 <= total['asked'], f'{repo}: hardly a question is refused by both ({total["refused by both"]} of {total["asked"]})')
    check(len(seen) > 500, f'{repo}: enough links to compare ({len(seen)})')
    if repo == 'redis':   # the control: known hidden callers in one version, and a fix for them in the later ones
        n = sum(len(x) for c, x in groups.items() if c.startswith('hidden'))
        early = os.environ.get('UP_COMMIT', '').startswith('a5953c4cca0a')
        check(n > 20 if early else n <= 20, f'control: the callers that are hidden in C are {"found" if early else "listed again"} ({n} hidden links are missing)')
    z = base64.b64encode(gzip.compress(json.dumps(data).encode(), 9)).decode()
    say(f'\nDATA {repo} {len(z)}')
    check(len(z) <= 12_000_000, f'{repo}: the data fits into the log ({len(z)} characters)')
    for i in range(0, len(z) if len(z) <= 12_000_000 else 0, 4000):
        print('DATA+', z[i:i + 4000])
    sys.stdout.flush()


KNOWN = {   # rows that the comparison of the answers found: asked symbol, row
    'eslint': [('lib/config/flat-config-array.js::FlatConfigArray', 'lib/rule-tester/rule-tester.js::testInvalidTemplate'), ('lib/config/flat-config-array.js::FlatConfigArray.normalizeSync', 'lib/rule-tester/rule-tester.js::testInvalidTemplate'),
               ('lib/config/config-loader.js::ConfigLoader.findConfigFileForPath', 'lib/cli.js::cli.execute@204'), ('lib/types/index.d.ts::LintMessage', 'tests/lib/types/types.test.mts::jsonFormatter')],
    'swift-nio': [('Sources/NIOHTTP1/HTTPTypes.swift::HTTPPart', 'Sources/NIOWebSocketServer/Server.swift::Server.main'), ('Sources/NIOPosix/SelectorGeneric.swift::SelectorRegistrationID', 'Sources/NIOPosix/SelectorGeneric.swift::Selector.register')],
}
STRUCTURE = ('imports', 'contains', 'defines', 'implements', 'extends', 'member_of', 'provides', 'consumes', 'matches', 'bridges', 'param_of', 'captures', 'reads_env', 'accesses_field', 'generated_by', 'depends_on_module',
             'package_workspace_member', 'owns', 'authored', 'aliases', 'composes', 'overrides', 'licensed_as', 'handles_route', 'produces_topic', 'consumes_topic', 'models_table', 'renders_child', 'value_flow', 'arg_of', 'returns_to',
             'configures', 'mounts', 'exposes', 'depends_on', 'uses_env', 'cross_repo_implements', 'cross_repo_extends')   # always counted as extracted


def bare(kind, conf, label):
    """a link that is only a match of the name: such a link does not list a row at level 2 or 3"""
    return not conf and kind not in STRUCTURE and (kind != 'typed_as' or (label or 'INFERRED') == 'INFERRED')


TWIN = NEW + ', second store'
FOLDER[TWIN], BINARY[TWIN] = 'nw2', NEW
HANDED = {*FLOW, 'captures'}   # links that hand on a value; the new version does not count them as users


def only_impact(repo):
    """what does "impact" list in v0.64.14 and in the new version, for many symbols, and what kind of links do the rows that differ have?"""
    say(f'\n######## {repo}')
    got, into, kinds, plan, homes, turned = {}, {}, {}, None, {}, {}
    start = lambda seed: set(seed) if isinstance(seed, tuple) else {seed}   # a question about several symbols is a tuple of them
    for v in (OLD, NEW, TWIN, AGAIN):
        h = homes[v] = Home(v, repo)
        h.up()
        h.settle()
        c, r = h.store(), Reader(repo, h.path)
        into[v] = collections.defaultdict(list)
        for f, t, k, conf, lab, o, line, file in c.execute(f'SELECT from_id, to_id, kind, confidence, confidence_label, origin, line, file_path FROM {h.links} WHERE kind NOT IN (\'defines\', \'member_of\'){h.main["edges"]}'):
            into[v][sys.intern(t)].append((sys.intern(f), sys.intern(k), conf or 0, sys.intern(lab or ''), sys.intern(o or '-'), line or 0, sys.intern(r.path(file))))
        kinds[v] = dict(c.execute(f'SELECT id, kind FROM nodes WHERE 1 = 1{h.main["nodes"]}'))
        if plan is None:
            rows = sorted(i for i, k in kinds[v].items() if k in ('function', 'method', 'type', 'interface') and i.startswith(repo + '/') and into[v].get(i))
            random.Random(f'{SEED} {repo} impact').shuffle(rows)
            plan = [f'{repo}/{a}' for a, _ in KNOWN.get(repo, ())] + rows[:1500]
            files = collections.defaultdict(list)
            for i in sorted(rows):
                files[i.split('::')[0]].append(i)
            some = [tuple(z) for f, z in sorted(files.items()) if 2 <= len(z) <= 20]
            random.Random(f'{SEED} {repo} several').shuffle(some)
            some = some[:200]
            (W / f'several-{repo}.txt').write_text('\n'.join('\t'.join(z) for z in some))
            say(f'SAMPLE {repo}: {len(some)} questions about several symbols, the functions of one file, {sum(map(len, some))} symbols')
            say(f'SAMPLE {repo}: {len(rows)} functions, methods and types have a user; asked are {len(plan)}')
        c.close()
        m = Mcp(h)
        for _ in range(60):
            why, o = m.question('search', 'symbols', query=plan[0].split('::')[-1].split('.')[-1], limit=10)
            if o and r.ids(o):
                break
            time.sleep(2)
        got[v], refused, cut = {}, 0, 0
        t = time.time()
        rows_of = lambda o: ({k: d for k, d in r.impact(o).items() if not re.search(r'#(param|local):', k)}, bool(cut_marks(o)))
        for i in dict.fromkeys(plan):
            why, o = m.question('change', 'impact', target={'symbol': i}, limit=20000)
            if o is None:
                refused += 1
            else:
                cut += bool(cut_marks(o))
                got[v][i] = rows_of(o)
        say(f'[{(time.time() - START) / 60:.0f} min] ASKED {repo} {v}: {len(got[v])} answers, {refused} refused, {cut} cut, {sum(len(x[0]) for x in got[v].values())} rows, by level {sorted(Counter(d for x in got[v].values() for d in x[0].values()).items())}, in {time.time() - t:.0f} s')
        turned[v], why = {}, None
        for z in some:
            for keep, ids in ((got[v], z), (turned[v], z[::-1])):
                no, o = m.question('change', 'impact', target={'symbols': list(ids)}, limit=20000)
                if o is not None:
                    keep[z] = rows_of(o)
                why = why or no
        both = [z for z in some if z in got[v] and z in turned[v] and not got[v][z][1] and not turned[v][z][1]]
        say(f'SEVERAL {repo} {v}: {sum(z in got[v] for z in some)} answers of {len(some)}, {len(both)} of them uncut in both orders of the symbols, rows {sum(len(got[v][z][0]) for z in both)}, answers that depend on the order {sum(got[v][z] != turned[v][z] for z in both)}; first refusal: {why}')
        if v in (NEW, TWIN):
            check(both and all(got[v][z] == turned[v][z] for z in both), f'{repo} {v}: the order of the symbols does not change an answer ({len(both)} questions)')
        m.p.terminate()
        h.stop()

    short, known = lambda i: i.split('/', 1)[-1] if isinstance(i, str) else f'{len(i)} symbols of {i[0].split("/", 1)[-1].split("::")[0]}', {}

    def levels(v, seed):
        if (v, seed) not in known:
            out, seen, now = [start(seed)], start(seed), start(seed)
            for _ in range(3):
                now = {e[0] for t in now for e in into[v].get(t, ()) if e[0] not in seen and kinds[v].get(e[0]) not in BOUND}
                seen |= now
                out.append(now)
            known[v, seed] = out
        return known[v, seed]

    def story(v, seed, row):
        """the links from the row into the level before it, in the order of the names, as the new version walks"""
        z = levels(v, seed)
        d = next((n for n, some in enumerate(z) if row in some), None)
        return (None, []) if d is None else (d, sorted((t, e) for t in z[d - 1] for e in into[v].get(t, ()) if e[0] == row))

    def way(v, seed, row):
        """from the row to the asked symbol by the best links"""
        out = []
        while row not in start(seed):
            d, links = story(v, seed, row)
            if not links:
                break
            t, e = min(links, key=lambda x: (bare(x[1][1], x[1][2], x[1][3]), -x[1][2], x[0]))
            out.append((t, e))
            row = t
        return out

    def line(e):
        try:
            return (SRC / repo / e[6]).read_text(errors='replace').split('\n')[e[5] - 1].strip()[:120] if e[5] else ''
        except (OSError, IndexError):
            return ''

    def cause(side, i, k):
        """why the side that does not list the row leaves it out, from the links in its own store"""
        d, links = story(side, i, k)
        bad = [bare(e[1], e[2], e[3]) for _, e in links]
        if d is None:
            return 'no way of links in three levels', links
        if d == 1:
            return 'has a direct link: ' + '+'.join(sorted({e[1] for _, e in links})), links
        return ('only name matches' if all(bad) else 'a name match first, a proven link after it' if bad[0] else 'a proven link first, a name match after it' if any(bad) else 'only proven links'), links

    pairs = {v: {(e[0], t) for t in into[v] for e in into[v][t] if e[1] not in HANDED} for v in into}

    def reach(v, seed, fits, bound=False):
        """three levels over the links that fit"""
        out, seen, now = [start(seed)], start(seed), start(seed)
        for _ in range(3):
            now = {e[0] for t in now for e in into[v].get(t, ()) if e[0] not in seen and (bound or kinds[v].get(e[0]) not in BOUND) and fits(t, e)}
            seen |= now
            out.append(now)
        return out, seen

    def chain(v, z, row, fits):
        out, d = [], next(n for n, some in enumerate(z) if row in some)
        while d:
            t, e = min(((t, e) for t in z[d - 1] for e in into[v].get(t, ()) if e[0] == row and fits(t, e)), key=lambda x: (bare(x[1][1], x[1][2], x[1][3]), -x[1][2], x[0], x[1]))
            out.append((t, e))
            row, d = t, d - 1
        return out

    ways = {}

    def group(v, other, seed, row):
        """by which links does version v get to this row? The first of these that is enough names the group"""
        if (v, other, seed) not in ways:
            tests = (('A every link of the way is in both versions', lambda t, e: e[1] not in HANDED and (e[0], t) in pairs[other], False), ('B a link of the way is not in the other version', lambda t, e: e[1] not in HANDED, False),
                     ('C only over links that hand on a value', lambda t, e: True, False), ('D only over a parameter or a local variable', lambda t, e: True, True))
            ways[v, other, seed] = [(name, fits, *reach(v, seed, fits, bound)) for name, fits, bound in tests]
        for name, fits, z, seen in ways[v, other, seed]:
            if row in seen:
                c = chain(v, z, row, fits)
                if name[0] == 'B':
                    name += ': ' + next(f'{e[1]} ({e[4]}, {e[2]})' for t, e in c if (e[0], t) not in pairs[other])
                if name[0] == 'C':
                    name += ': ' + '+'.join(sorted({e[1] for t, e in c if e[1] in HANDED}))
                return name, c
        return 'E no way of links found', []

    def report(what, questions):
        asked = [i for i in dict.fromkeys(questions) if all(i in got[v] and not got[v][i][1] for v in got)]
        listed = {v: {(i, k): d for i in asked for k, d in got[v][i][0].items()} for v in got}
        say(f'\nROWS {repo}, {what}: {len(asked)} questions with an uncut answer in all four stores; rows ' + ', '.join(f'{v}: {len(listed[v])}' for v in got))
        for a, b in ((OLD, AGAIN), (NEW, TWIN), (OLD, NEW), (OLD, TWIN), (AGAIN, NEW), (AGAIN, TWIN)):
            x, y = listed[a], listed[b]
            say(f'ROWS {repo}, {what} | "{a}" against "{b}": only in the first {sorted(Counter(x[z] for z in x.keys() - y.keys()).items())}, only in the second {sorted(Counter(y[z] for z in y.keys() - x.keys()).items())} (level, rows); at another level {sum(x[z] != y[z] for z in x.keys() & y.keys())}')
        sides = {'ONLY v0.64.14': ((OLD, AGAIN), (NEW, TWIN)), 'ONLY the new version': ((NEW, TWIN), (OLD, AGAIN))}
        for title, ((a, a2), (b, b2)) in sides.items():
            sure = sorted((listed[a].keys() & listed[a2].keys()) - listed[b].keys() - listed[b2].keys())
            some = sorted((listed[a].keys() | listed[a2].keys()) - listed[b].keys() - listed[b2].keys())
            say(f'\nONLY {repo}, {what} | {title}: in both of its stores and in none of the other {len(sure)}, by level {sorted(Counter(listed[a][z] for z in sure).items())}; in at least one of its stores {len(some)}')
            why = collections.defaultdict(list)
            for i, k in sure:
                why[listed[a][i, k], cause(b, i, k)[0], kinds[a].get(k, '?')].append((i, k))
            for (level, text, kind), z in sorted(why.items(), key=lambda x: (x[0][0], -len(x[1]))):
                say(f'  WHY {repo}, {what} | {title} | level {level} | {kind} | in the store of the side that does not list it: {text}: {len(z)}')
            groups = collections.defaultdict(list)
            for i, k in sure:
                name, c = group(a, b, i, k)
                groups[name].append((listed[a][i, k], i, k, c))
            for name, z in sorted(groups.items()):
                say(f'\n  GROUP {repo}, {what} | {title} | {name}: {len(z)}, by level {sorted(Counter(x[0] for x in z).items())}')
            for name, z in sorted(groups.items()):
                z.sort(key=lambda x: x[:3])
                few = z if name[0] in 'ABE' and len(z) <= 150 else random.Random(f'{SEED} {repo} {title} {name}').sample(z, min(len(z), 15 if name[0] in 'CD' else 60))
                for n, (level, i, k, c) in enumerate(few, 1):
                    say(f'    ROW {name[0]}{n} of {len(z)}, level {level} | {short(i)} <- {short(k)} | {name[2:]}')
                    for t, e in c:
                        say(f'        {short(e[0])[-70:]} -{e[1]} ({e[4]}, {e[2]}){"" if (e[0], t) in pairs[b] else " NOT IN THE OTHER VERSION"}-> {short(t)[-70:]} | {e[6]}:{e[5]}: {line(e)}')
            for level, limit in ((1, 80), (2, 60), (3, 60)):
                z = [x for x in sure if listed[a][x] == level]
                for n, (i, k) in enumerate(z if len(z) <= limit else random.Random(f'{SEED} {repo} {title} {level}').sample(z, limit), 1):
                    text, links = cause(b, i, k)
                    say(f'    {title}, {what} {level}.{n} | {short(i)} <- {short(k)} | {text}')
                    for t, e in way(a, i, k):
                        say(f'        {short(e[0])[-70:]} -{e[1]} ({e[4]}, {e[2]})-> {short(t)[-70:]} | {e[6]}:{e[5]}: {line(e)}')
                    for t, e in links[:3]:
                        say(f'          in the other store: -{e[1]} ({e[4]}, {e[2]}){" NAME ONLY" if bare(e[1], e[2], e[3]) else ""}-> {short(t)[-70:]} | {e[6]}:{e[5]}: {line(e)}')

    report('one symbol', plan)
    report('several symbols', some)
    for asked_id, row in KNOWN.get(repo, ()):
        asked_id, row = f'{repo}/{asked_id}', f'{repo}/{row}'
        say(f'\nKNOWN {short(asked_id)} <- {short(row)}: listed at level', {v: got[v].get(asked_id, ({}, 0))[0].get(row, '-') for v in got})
        for v in (OLD, NEW):
            d, links = story(v, asked_id, row)
            for t, e in links[:12]:
                say(f'    {v}: level {d}: -{e[1]} ({e[4]}, {e[2]}, {e[3] or "-"})-> {short(t)} line {e[5]}', 'NAME MATCH' if bare(e[1], e[2], e[3]) else '')

    # the program before the repair and with it on one and the same store, in turns: the same rows and more, and how long does a question take?
    h, said, times = homes[TWIN], {}, collections.defaultdict(lambda: collections.defaultdict(list))
    size = lambda: (lambda c: (c.execute('SELECT count(*), max(rowid) FROM edges').fetchone(), c.close())[0])(h.store())
    full = size()
    say(f'\nTURNS {repo}: the store has {full[0]} links')
    for n, b in enumerate(('before', NEW, NEW, 'before') * 2, 1):
        shutil.copy2(BIN / b / 'gortex', h.home / 'bin' / 'gortex.next')
        os.replace(h.home / 'bin' / 'gortex.next', h.home / 'bin' / 'gortex')
        took = h.up(track=False), h.settle()[0]
        m, r = Mcp(h), Reader(repo, h.path)
        for _ in range(60):
            why, o = m.question('search', 'symbols', query=plan[0].split('::')[-1].split('.')[-1], limit=10)
            if o and r.ids(o):
                break
            time.sleep(2)
        other = 0
        for turn in ('first', 'again'):
            for i in [*dict.fromkeys(plan), *some]:
                t = time.perf_counter()
                why, o = m.question('change', 'impact', target={'symbols': list(i)} if isinstance(i, tuple) else {'symbol': i}, limit=20000)
                times[turn, b][i].append((time.perf_counter() - t) * 1000)
                x = None if o is None else (r.impact(o), bool(cut_marks(o)))
                other += said.setdefault((b, i), x) != x
        m.p.terminate()
        h.stop()
        now = size()
        say(f'[{(time.time() - START) / 60:.0f} min] TURN {n} {repo} {b}: started in {took[0]} s, calm after {took[1]} s, {other} answers unlike the first ones of this program, links {now[0]}{"" if now == full else " CHANGED"}')
    for what, questions in (('one symbol', list(dict.fromkeys(plan))), ('several symbols', some)):
        both = [i for i in questions if all(said[b, i] and not said[b, i][1] for b in ('before', NEW))]
        old, new = ({(i, k): d for i in both for k, d in said[b, i][0].items()} for b in ('before', NEW))
        lost, more, moved = sorted(old.keys() - new.keys()), sorted(new.keys() - old.keys()), [z for z in old.keys() & new.keys() if old[z] != new[z]]
        say(f'REPAIR {repo}, {what}: {len(both)} symbols with an uncut answer from both, rows before {len(old)}, with the repair {len(new)}')
        check(both and old, f'{repo}, {what}: there are answers to compare')
        check(not [z for z in lost if old[z] == 1], f'{repo}, {what}: no row of level 1 is lost against the program before the repair')
        check(not lost, f'{repo}, {what}: no row at all is lost against the program before the repair: {len(lost)}')
        check(not moved, f'{repo}, {what}: no row is at another level: {len(moved)}')
        say(f'REPAIR {repo}, {what}: rows that come back {len(more)}, by level {sorted(Counter(new[z] for z in more).items())}')
        for title, z, x in (('LOST', lost, old), ('BACK', more, new)):
            for n, (i, k) in enumerate(z if len(z) <= 120 else random.Random(f'{SEED} {repo} {title}').sample(z, 60), 1):
                say(f'    {title}, {what} {n} of {len(z)}, level {x[i, k]} | {short(i)} <- {short(k)} | {cause(TWIN, i, k)[0]}')
                for t, e in way(TWIN, i, k):
                    say(f'        {short(e[0])[-70:]} -{e[1]} ({e[4]}, {e[2]})-> {short(t)[-70:]} | {e[6]}:{e[5]}: {line(e)}')
    mid = lambda x: sorted(x)[len(x) // 2]
    for what, questions in (('one symbol', set(plan)), ('several symbols', set(some))):
        for turn, words in (('first', 'the first time after a start'), ('again', 'the second time')):
            x, y = ({i: mid(z) for i, z in times[turn, b].items() if i in questions} for b in ('before', NEW))
            show = lambda z: f'mean {sum(z.values()) / len(z):.2f} ms, median {mid(z.values()):.2f}, 95 of 100 below {sorted(z.values())[int(len(z) * .95)]:.2f}, slowest {max(z.values()):.1f}'
            rounds = {b: ' '.join(f'{sum(times[turn, b][i][n] for i in x) / len(x):.2f}' for n in range(4)) for b in ('before', NEW)}
            say(f'TIME {repo}, {what}, asked {words}: before {show(x)}; with the repair {show(y)}; mean of each round {rounds}')
            p, q, pm, qm = sum(x.values()) / len(x), sum(y.values()) / len(y), mid(x.values()), mid(y.values())
            check(q <= max(1.05 * p, p + 2) and qm <= max(1.05 * pm, pm + 2), f'{repo}, {what}: a question takes at most 1.05 times as long or 2 ms more, {words}: mean {p:.2f} -> {q:.2f} ms, factor {q / p:.3f}; median {pm:.2f} -> {qm:.2f}')
    for f in (h.home / '.gortex/store').glob('store.sqlite*'):   # for the comparison of the two ways to read
        shutil.copy2(f, W / f'keep-{repo}{f.name[len("store.sqlite"):]}')


START = time.time()


def self_test():
    """the comparison itself, on made-up answers"""
    r = Reader('p', '/x/p')
    o = {'edges': [{'from': 'p/a.c::f', 'to': 'p/b.c::g', 'file_path': 'p/a.c', 'line': 3, 'kind': 'calls', 'origin': 'text_matched'}, {'from': 'p/a.c::h', 'to': 'p/b.c::g', 'file_path': '/x/p/a.c', 'line': 9, 'kind': 'calls'}], 'truncated': False}
    l = r.links(o)
    check(l == {('p/a.c::f', 'p/b.c::g', 'a.c', 3, 'calls'): 'text_matched', ('p/a.c::h', 'p/b.c::g', 'a.c', 9, 'calls'): '-'} and not cut_marks(o) and cut_marks({'_truncated_by_limit': True, 'rows': []}), 'self-test: links and cuts are read')
    x = ('p/a.c::f', 'p/b.c::g', 'a.c', 3, 'calls'), ('p/a.c::e', 'p/a.c::f', 'a.c', 7, 'calls')
    check(as_seen('usages, all symbols', x) == {('a.c', 3), ('a.c', 7)} and as_seen('callers', x[:1]) == {('p/a.c::f', 'p/b.c::g')} and follows_only('callers', 'p/b.c::g', x, ()) == {x[1]}
          and not follows_only('callers', 'p/b.c::g', x, x[:1]) and follows_only('callees', 'p/a.c::e', x, ()) == {x[0]} and not follows_only('usages', 'p/b.c::g', x, ()), 'self-test: levels are told apart')
    check([plain(i) for i in ('p/a.go::Server.Close', 'p/b.h::get_L2608', 'unresolved::run', 'p/a.py::C.m#param:x')] == ['Close', 'get', 'run', 'm#param:x'], 'self-test: names are read')
    x = {'total': 3, 'took': 1, 'rows': [{'id': 'a'}, {'id': 'b'}, {'id': 'c'}]}
    check([d[0] for d in differences(x, {'total': 2, 'took': 1, 'rows': [{'id': 'a'}, {'id': 'c'}]})] == ['.rows[rows]', '.total'] and [d[0] for d in differences(x, {**x, 'rows': x['rows'][::-1]})] == ['.rows[order]']
          and [d[0] for d in differences(x, {**x, 'rows': [{'id': 'a'}, {'id': 'x'}, {'id': 'c'}], 'note': 1})] == ['.note', '.rows[rows]']
          and [d[0] for d in differences(x, {**x, 'rows': [{'id': 'c', 'n': 1}, {'id': 'a'}, {'id': 'b'}]})] == ['.rows[].n'] and not list(differences(x, dict(reversed(x.items())))), 'self-test: differences are named')
    z = lambda o: (hashlib.sha256(json.dumps([None, o]).encode()).digest(), gzip.compress(json.dumps([None, o]).encode()))
    q, same, other = ('callers', 'p/a.c::f'), {**x, 'took': 9}, {**x, 'took': 5, 'total': 4}
    check(compare('p', 'self-test, only a time', {q: z(x)}, {q: z(same)}, {('callers', '[].took')})[0] == 0 and compare('p', 'self-test, one row less', {q: z(x)}, {q: z(other)}, {('callers', '[].took')})[0] == 1
          and compare('p', 'self-test, as in the control', {q: z(x)}, {q: z(other)}, {('callers', '[].took')}, ({q: z(x)}, {q: z(other)}))[0] == 0 and True, 'self-test: a time is no difference, a number is one')
    bare, full = {'etag': 1, 'total_edges': 0, 'nodes': [{'id': 'p/a.c::f'}, {'id': 'p/note::x'}]}, {'etag': 2, 'total_edges': 1, 'nodes': [{'id': 'p/a.c::f'}]}
    q, less = ('outline', 'p/a.c::f'), {**full, 'nodes': [{'id': 'p/a.c::g'}]}
    check([compare('p', 'self-test, an outline without links', {q: z(bare)}, {q: z(x)}, set())[0] for x in (full, less)] == [0, 1], 'self-test: an outline without links is compared by the symbols of its file')
    s = lambda cols, *nodes: {'nodes': (cols, list(nodes)), 'edges': (['from_id', 'meta'], [('x', None)])}
    check(stores('p', 'self-test', s(['id', 'meta'], ('a', '1'), ('b', '1')), s(['id', 'meta'], ('a', '2'))) == 3 and stores('p', 'self-test', s(['id', 'meta'], ('a', '1')), s(['id', 'meta'], ('a', '1'))) == 0
          and stores('p', 'self-test', s(['id', 'more', 'meta'], ('a', 7, '1')), s(['id', 'meta'], ('a', '1'))) == 0, 'self-test: stores are compared')
    s, kept = lambda *to: {'nodes': (['id', 'meta'], []), 'edges': (['from_id', 'kind', 'line', 'to_id', 'meta'], [('p/a.c::f', 'calls', i, t, None) for i, t in enumerate(to)])}, {}
    check(stores('p', 'self-test', s('p/a.c::g', 'p/b.c::h'), s('p/a.c::g', 'p/c.c::h'), kept) == 2 and [r[3] for v in ('first', 'second') for r in kept['self-test | links'][v]] == ['p/b.c::h', 'p/c.c::h'], 'self-test: every differing row is kept')
    REFUSED[:] = [('source', 'p/a.c::f', 'refused: x', 'gone: no file p/a.c for p/a.c::f\nmore'), ('source', 'p/b.c::g', 'refused: x', 'gone: no file p/b.c for p/b.c::g'), ('outline', 'p/a.c::f', 'no answer', '')]
    check([z[2] for z in refusals('p', 'self-test')] == ['gone: no file p/a.c for p/a.c::f', 'gone: no file p/b.c for p/b.c::g', 'no answer'] and not REFUSED, 'self-test: reasons are kept')
    check(r.tests({'test_targets': [{'file': 'p/a_test.go', 'tests': ['TestA', 'TestB']}]}) == {('a_test.go', 'TestA'), ('a_test.go', 'TestB')}, 'self-test: tests are read')


class OutOfTime(BaseException):   # not an Exception, so that no "except Exception" on the way keeps it
    pass


def out_of_time(*_):
    raise OutOfTime


def share(repo, after, left):
    """seconds for this project: all that is left, without what the ones after it need; at least 5 minutes"""
    return max(300, left - 60 * sum(MINUTES.get(r, 30) for r in after) / (1 if PAIR else 4))


if __name__ == '__main__':
    self_test()
    part = 1 if PAIR else 4
    check(share('redis', ['fmt', 'composer'], 9900) == 9900 - 60 * 65 / part and share('x', ['caddy'], 10) == 300, 'self-test: the time of a project')
    signal.signal(signal.SIGALRM, out_of_time)
    for i, repo in enumerate(sys.argv[1:], 2):
        allowed = share(repo, sys.argv[i:], int(os.environ.get('UP_END') or time.time() + 10 ** 6) - time.time())
        say(f'TIME {repo}: at most {allowed / 60:.0f} minutes, so that the projects after it get theirs')
        try:
            signal.alarm(int(allowed))
            only_impact(repo)
        except OutOfTime:
            check(False, f'{repo}: stopped after {allowed / 60:.0f} minutes, no verdict for this project; the next ones follow')
            subprocess.run(['pkill', '-f', 'gortex daemon'])
        except (Exception, SystemExit):
            traceback.print_exc()
            check(False, f'{repo}: stopped by an error')
            subprocess.run(['pkill', '-f', 'gortex daemon'])
        finally:
            signal.alarm(0)
        for v in (OLD, NEW, AGAIN, TWIN, MODEL, LITTLE):
            shutil.rmtree(W / f'{FOLDER.get(v, v[:3])}-{repo}', ignore_errors=True)
    say('\nRESULT', f'BAD {len(BAD)} checks failed' if BAD else 'all good', '(every difference is in a PAIR, FIELD or STORE line)' if PAIR else '(the findings are in ANSWERS, SEARCH, CAUSE and UNUSED, not in this line)')
    sys.exit(bool(BAD))
END

for p in $PROJECTS; do
  a=$(address $p) || fail "no address for $p"
  git init -q -b main $U/src/$p && git -C $U/src/$p fetch -q --depth $([ -n "$BASE" ] && echo 40 || echo 1) "https://github.com/${a% *}" "${a#* }" && git -C $U/src/$p checkout -q -B main FETCH_HEAD && [ "$(git -C $U/src/$p rev-parse HEAD)" = "${a#* }" ] || fail "no clone of $p"
  echo "$p: ${a% *} at ${a#* }, $(git -C $U/src/$p ls-files | wc -l) files"
  [ -f $U/src/$p/go.mod ] && (cd $U/src/$p && GOMODCACHE=$U/gomod GOPATH=$U/gopath go mod download 2>&1 | tail -2)
done
step "the questions"
python3 -I $U/ask.py $PROJECTS; bad=$?

step "the live walk and the published lists, for several symbols"
cat > internal/analysis/zz_several_symbols_test.go <<'END'
package analysis

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
)

func TestCompareSeveralSymbols(t *testing.T) {
	s, err := store_sqlite.Open(os.Getenv("COMPARE_STORE"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	text, err := os.ReadFile(os.Getenv("COMPARE_SYMBOLS"))
	if err != nil {
		t.Fatal(err)
	}
	read := func(r graph.Reader, ids []string) (map[string]int, map[string]bool, *ImpactResult) {
		got, rows, names := AnalyzeImpact(r, ids, nil, nil), map[string]int{}, map[string]bool{}
		for depth, entries := range got.ByDepth {
			for _, e := range entries {
				rows[e.ID], names[e.ID] = depth, e.EdgeConfidence == 0 && e.ConfidenceLabel == "INFERRED"
			}
		}
		return rows, names, got
	}
	var questions, cut, rows, unlike, onlyLive, onlyLists, otherLevel, otherKind int
	var tLive, tLists time.Duration
	modes := map[string]int{}
	for _, l := range strings.Split(strings.TrimSpace(string(text)), "\n") {
		ids := strings.Split(l, "\t")
		for range 2 {
			begin := time.Now()
			lists, listNames, a := read(s, ids)
			tLists += time.Since(begin)
			begin = time.Now()
			live, liveNames, b := read(liveImpactReader{s}, ids)
			tLive += time.Since(begin)
			slices.Reverse(ids)
			questions++
			modes[a.ReachMode+" against "+b.ReachMode]++
			if a.Truncated || b.Truncated || a.Pending || b.Pending {
				cut++
				continue
			}
			rows += len(live)
			differ := false
			for id, depth := range live {
				d, ok := lists[id]
				switch {
				case !ok:
					onlyLive++
					differ = true
					if onlyLive <= 10 {
						fmt.Printf("  only in the live walk: level %d %s, asked for %d symbols of %s\n", depth, id, len(ids), ids[0])
					}
				case d != depth:
					otherLevel++
					differ = true
				case listNames[id] != liveNames[id]:
					otherKind++
				}
			}
			for id, depth := range lists {
				if _, ok := live[id]; !ok {
					onlyLists++
					differ = true
					if onlyLists <= 10 {
						fmt.Printf("  only in the published lists: level %d %s, asked for %d symbols of %s\n", depth, id, len(ids), ids[0])
					}
				}
			}
			if differ {
				unlike++
			}
		}
	}
	fmt.Printf("WAYS %d questions (%v), %d cut, %d rows; answers that differ %d; rows only in the live walk %d, only in the published lists %d, at another level %d, a name match in only one of them %d; time %v live, %v from the lists\n",
		questions, modes, cut, rows, unlike, onlyLive, onlyLists, otherLevel, otherKind, tLive.Round(time.Millisecond), tLists.Round(time.Millisecond))
	if questions-cut < 20 || rows == 0 {
		t.Fatal("too little was compared")
	}
	if unlike != 0 || otherKind != 0 {
		t.Fatal("the two ways to read differ")
	}
}
END
sources="internal/analysis/impact.go internal/reach/impact_walk.go"
for p in $PROJECTS; do
  [ -f $U/keep-$p ] && [ -s $U/several-$p.txt ] || { echo "RESULT BAD $p: no store was kept"; bad=1; continue; }
  for c in "$NEW~2" "$NEW~1" "$NEW"; do
    git checkout -q "$c" -- $sources
    echo "with $(git log -1 --format='%h %s' "$c")"
    if COMPARE_STORE=$U/keep-$p COMPARE_SYMBOLS=$U/several-$p.txt go test -count=1 -timeout=20m -v -run '^TestCompareSeveralSymbols$' ./internal/analysis/ >$U/ways.txt 2>&1; then w="the same answers"; else w="answers that differ, or none"; fi
    grep -E '^WAYS|only in|_test.go|FAIL|^ok|panic|error' $U/ways.txt | cut -c1-330 | head -30
    if [ "$c" != "$NEW" ]; then echo "NOTE $p: the live walk and the published lists give $w; shown for comparison"
    elif [ "$w" = "the same answers" ]; then echo "RESULT ok   $p: the live walk and the published lists give $w"
    else echo "RESULT BAD  $p: the live walk and the published lists give $w"; bad=1; fi
  done
done
exit $bad
