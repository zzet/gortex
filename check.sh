#!/bin/bash
# The questions of the default tools that no other check asks: implementations, type hierarchy, overrides, structural search, dependencies, files, what an edit
# needs, changes, reviews, all analyses, and edits. v0.64.14 and the version below this branch's own commit index the same project with default settings, each in its
# own empty home folder, and get the same questions in an MCP session with the default tools. Reported is what v0.64.14 lists and the new version does not.
# A second store of v0.64.14 shows what is chance. The stores are only read to find the cause of a difference.
set -uo pipefail
PLAN=("caddy" "vue" "commons-lang" "newtonsoft" "sqlalchemy")   # Go, TypeScript, Java, C#, Python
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
export DRY=
export UP_OLD=v0.64.14; [ -z "$BASE" ] || UP_OLD=base
mkdir -p $U/bin/new $U/bin/$UP_OLD $U/src $U/dl

export UP_COMMIT; NEW=$(git rev-parse 'HEAD^'); UP_COMMIT=$NEW; echo "commit under test: $NEW $(git log -1 --format=%s "$NEW" | cut -c1-90)"
step "build the new version"
go build ${BASE:+-trimpath} -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$NEW")" -o $U/bin/new/gortex ./cmd/gortex/ 2>$U/build.txt || { tail -5 $U/build.txt; fail "the build failed"; }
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
DRY = bool(os.environ.get('DRY'))   # the trial shows more of every answer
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

    def question(self, domain, op, target=None, query=None, top=None, **fields):
        fields = {'max_bytes': 0, **fields}
        a = {'kind' if domain == 'analyze' else 'operation': op}
        if target:
            a['target'] = target
        if query:
            a['query'] = query
        a.update(top or {})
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


# ---------------------------------------------------------------- the questions that no other check asks

# the default set of tools, as both versions name it, and which check asks for it
CORE = {
    'explore': 'here (task)', 'smart_context': 'here (context)', 'get_repo_outline': 'same questions', 'graph_stats': 'here', 'index_health': 'here', 'search_symbols': 'same questions',
    'search_text': 'same questions', 'find_files': 'here', 'find_usages': 'callers', 'find_implementations': 'here', 'get_callers': 'callers', 'get_call_chain': 'same questions',
    'get_dependencies': 'here', 'get_dependents': 'same questions', 'read_file': 'here', 'get_symbol': 'here', 'get_symbol_source': 'same questions', 'get_file_summary': 'same questions',
    'get_editing_context': 'here', 'edit_file': 'here', 'edit_symbol': 'here', 'write_file': 'here', 'batch_edit': 'here', 'rename_symbol': 'here', 'verify_change': 'here',
    'get_diagnostics': 'here', 'check_guards': 'here', 'get_test_targets': 'same questions', 'analyze': 'dead_code in same questions, the other kinds here', 'detect_changes': 'here',
    'diff_context': 'here', 'review': 'here', 'surface_memories': 'here', 'save_note': 'here', 'store_memory': 'here'}
LANGUAGE = {'zap': 'go', 'caddy': 'go', 'vue': 'typescript', 'commons-lang': 'java', 'newtonsoft': 'csharp', 'sqlalchemy': 'python'}
CODE = {'go': '.go', 'typescript': '.ts', 'java': '.java', 'csharp': '.cs', 'python': '.py'}
PATTERNS = {
    'go': ['(function_declaration name: (identifier) @match)', '(method_declaration name: (field_identifier) @match)', '(type_spec name: (type_identifier) @match type: (interface_type))',
           '((call_expression function: (identifier) @f) @match (#eq? @f "append"))', '(go_statement) @match', '(composite_literal type: (qualified_type) @match)'],
    'typescript': ['(function_declaration name: (identifier) @match)', '(interface_declaration name: (type_identifier) @match)', '(class_declaration name: (type_identifier) @match)',
                   '((call_expression function: (identifier) @f) @match (#eq? @f "isRef"))', '(enum_declaration name: (identifier) @match)', '(type_alias_declaration name: (type_identifier) @match)'],
    'java': ['(method_declaration name: (identifier) @match)', '(class_declaration name: (identifier) @match)', '(interface_declaration name: (identifier) @match)',
             '((method_invocation name: (identifier) @f) @match (#eq? @f "requireNonNull"))', '(annotation name: (identifier) @match)', '(catch_clause (catch_formal_parameter) @match)'],
    'csharp': ['(method_declaration name: (identifier) @match)', '(class_declaration name: (identifier) @match)', '(interface_declaration name: (identifier) @match)',
               '((invocation_expression function: (identifier) @f) @match (#eq? @f "nameof"))', '(attribute name: (identifier) @match)', '(property_declaration name: (identifier) @match)'],
    'python': ['(function_definition name: (identifier) @match)', '(class_definition name: (identifier) @match)', '((call function: (identifier) @f) @match (#eq? @f "isinstance"))',
               '(decorator (identifier) @match)', '(except_clause) @match', '(assert_statement) @match'],
}
ANALYSES = ('annotation_users bottlenecks cgo_users channel_ops clusters components concepts config_readers connectivity_health constructors_missing_fields coverage_gaps coverage_summary cross_repo cycles dbt_models def_use '
            'doc_staleness domain drupal_hooks edge_audit env_var_users error_surface event_emitters external_calls field_writers fixes_history goroutine_spawns health_score hotspots hygiene images impact indirect_mutations '
            'k8s_resources kcore kustomize log_events louvain models named orphan_tables ownership pagerank pubsub race_writes ref_facts releases resolution_outcomes review role route_frameworks routes sast scc speculative '
            'sql_call_sites stale_code stale_flags string_emitters suggest_boundaries swiftui_views synthesizers temporal_orphans tests_as_edges todos uikit_classes unclosed_channels unreferenced_tables unsafe_patterns '
            'wasm_users wcc would_create_cycle architecture clones communities contracts coupling extraction health inspections inspection_catalog knowledge_gaps processes surprising_connections untested').split()
TYPES = ('implements', 'extends', 'composes', 'overrides')
# what names a row of an answer; everything else (times, counts, scores, checksums) is not compared
NAMES = ('id', 'symbol_id', 'symbol', 'from', 'to', 'from_id', 'to_id', 'file', 'file_path', 'path', 'line', 'start_line', 'end_line', 'name', 'kind', 'rule', 'detector', 'old_text', 'new_text', 'label', 'title', 'reason', 'category')
SKIP = {'freshness', 'etag', 'scope', 'repo_root', 'abs_path', 'hint', 'hints', 'note', 'message', 'summary', 'took_ms', 'elapsed_ms', 'cost', 'next_cursor', 'suggestions', 'related_tools', 'savings', 'recent_changes', 'session', 'daemon', 'usage', 'affected_communities', 'affected_processes'}
OUT = collections.defaultdict(dict)   # version: {(kind, about): (why refused, rows, marks, answer)}


def facts(r, o, at=''):
    """every row of an answer, reduced to what it names"""
    if isinstance(o, dict):
        row = tuple((k, r.path(v) if k in ('file', 'file_path', 'path') else re.sub(r'^community-\d+$', 'community-N', v.replace(r.root, '<home>')) if isinstance(v, str) else v) for k, v in sorted(o.items()) if k in NAMES and isinstance(v, (str, int)) and not isinstance(v, bool) and v != '')
        if row and at:
            yield at, *row
        for k, v in o.items():
            if k not in SKIP and isinstance(v, (dict, list)):
                yield from facts(r, v, k)
    elif isinstance(o, list):
        for v in o:
            if isinstance(v, (dict, list)):
                yield from facts(r, v, at)
            elif at not in SKIP:
                yield at, re.sub(r'community-\d+', 'community-N', str(v).replace(r.root, '<home>'))   # the numbers of groups are given anew by every index


def one_more(line, name, lang):
    """the declaration with one more parameter in front; a Go method's receiver stays as it is"""
    at = re.search(rf'(?<!\w){re.escape(name)}(?!\w)[^(]*\(', line) or re.search(r'\(', line)
    added = {'go': 'added int', 'java': 'int added', 'csharp': 'int added', 'typescript': 'added: number', 'python': 'added'}[lang]
    rest = line[at.end():]
    return line[:at.end()] + added + ('' if rest.lstrip().startswith(')') else ', ') + rest


def in_text(repo, o):
    """the files that an answer names, in the order of the answer"""
    out = []
    for f in re.findall(rf'(?<![\w./-])(?:{re.escape(repo)}/)?((?:[\w@+-][\w@.+-]*/)*[\w@+-][\w@.+-]*\.[A-Za-z]{{1,5}})(?![\w/])', o if isinstance(o, str) else json.dumps(o)):
        if f not in out:
            out.append(f)
    return out


def tasks(repo, files):
    """titles of commits with the code files that they changed: what somebody would ask, and the right answer"""
    git, out = lambda *a: subprocess.run(['git', *a], cwd=SRC / repo, capture_output=True, text=True).stdout, []
    for row in git('log', '--no-merges', '--format=%H%x09%s', '-39').splitlines():
        c, title = row.split('\t', 1)
        changed = [f for f in git('diff-tree', '-r', '--no-commit-id', '--name-only', c).splitlines() if f in files and f.endswith(CODE[LANGUAGE[repo]])]
        title = re.sub(r'\s*\(#\d+\)|\[[A-Z]+-\d+\]|\b[0-9a-f]{7,40}\b', '', title).strip()
        if 1 <= len(changed) <= 12 and len(title.split()) >= 3 and len(out) < 20:
            out.append({'task': title, 'files': changed})
    return out


def more(home, files):
    """what is asked, from the list of v0.64.14 and the source"""
    repo, r, c = home.repo, Reader(home.repo, home.path), home.store()
    lang, rnd = LANGUAGE[repo], lambda what: random.Random(f'{SEED} {repo} {what}')
    some = lambda what, rows, n: sorted(rnd(what).sample(sorted(rows), min(n, len(rows))))
    nodes = {i: (k, n, r.path(f), l, e) for i, k, n, f, l, e in c.execute(f'SELECT id, kind, name, file_path, start_line, end_line FROM nodes WHERE 1 = 1{home.main["nodes"]}') if (i or '').startswith(repo + '/')}
    over, under = collections.defaultdict(set), collections.defaultdict(set)
    for f, t, k in c.execute(f"SELECT from_id, to_id, kind FROM {home.links} WHERE kind IN {TYPES}{home.main['edges']}"):
        if t in nodes:
            over['method' if k == 'overrides' else 'type'].add(t)
        if f in nodes:
            under['method' if k == 'overrides' else 'type'].add(f)
    c.close()
    types = {i for i, n in nodes.items() if n[0] in ('type', 'interface', 'class', 'trait', 'protocol')}
    parents, children = over['type'] & types, under['type'] & types
    base = draw(home, files)
    code = sorted({n[2] for n in nodes.values() if n[2] in files and n[2].endswith(CODE[lang]) and len(files[n[2]]) < 4000})
    whole = [f for f in code if not TEST.search(f)] or code
    plan = {
        'parents': some('parents', parents, 400), 'types': sorted(set(some('children', children, 250)) | set(some('alone', types - parents - children, 50))),
        'methods': sorted(set(some('overridden', over['method'], 250)) | set(some('overriding', under['method'], 250))),
        'symbols': base['symbols'], 'files': some('files', whole, 40), 'tasks': tasks(repo, files),
        'edits': [], 'names': [], 'queries': [],
    }
    callables = [s for s in base['symbols'] if s['kind'] != 'type' and not TEST.search(s['file'])]
    plan['verify'] = [s for s in callables if '(' in files[s['file']][s['line'] - 1]][:40]
    plan['rename'] = [s for s in base['symbols'] if not TEST.search(s['file'])][:60:2] + [s for s in callables if s['users'] >= 3][:15]
    paths = some('queries', files, 24)
    plan['queries'] = [{'query': f.rsplit('/', 1)[-1].rsplit('.', 1)[0]} for f in paths[:16] if len(f.rsplit('/', 1)[-1]) > 4] + [{'query': f.rsplit('/', 1)[-1][:5]} for f in paths[16:20]] + [
        {'glob': '*' + CODE[lang]}, {'glob': '**/*test*' + CODE[lang]}, {'glob': '*.json'}, {'glob': '*.md'}, {'glob': '*.yml'}] + [{'glob': f.rsplit('/', 1)[0] + '/*'} for f in paths[20:] if '/' in f]
    once = lambda f, line: line.strip() and sum(line == x for x in files[f]) == 1 and '\n'.join(files[f]).count(line) == 1
    seen = set()
    for s in callables + base['symbols']:   # a place for an edit: the line of a declaration that its file has only once, one place per file
        line = files[s['file']][s['line'] - 1]
        if s['file'] not in seen and s['name'] in line and s['file'].endswith(CODE[lang]) and once(s['file'], line) and len(plan['edits']) < 8:
            seen.add(s['file'])
            plan['edits'].append({**s, 'text': line})
    far = subprocess.run(['git', 'rev-parse', 'HEAD~15'], cwd=SRC / repo, capture_output=True, text=True).stdout.strip()
    plan['far'] = far
    say(f'ASKING {repo}: ' + ', '.join(f'{k} {len(v)}' for k, v in plan.items() if k != 'far') + f'; types with subtypes {len(parents)}, with a parent {len(children)}, all {len(types)}; overridden methods {len(over["method"])}, overriding {len(under["method"])}; compared with {far[:12]}')
    return plan


def ask_more(home, v, files, plan, model_only=False):
    repo, r, lang, out, ms = home.repo, Reader(home.repo, home.path), LANGUAGE[home.repo], OUT[v], collections.defaultdict(list)
    full = lambda f: f'{repo}/{f}'
    git = lambda *a: subprocess.run(['git', *a], cwd=home.path, capture_output=True, text=True).stdout
    m = Mcp(home)

    def put(kind, about, domain, op, read=None, target=None, query=None, top=None, pages=1, **fields):
        t, rows, marks, first = time.time(), [], [], None
        for page in range(pages):
            why, o = m.question(domain, op, target, query, top, **fields)
            if why and why.startswith('no JSON'):
                why, o = None, {'text': m.said}
            if why:
                REFUSED.append((kind, about, why, m.said))
                break
            first = first if page else o
            rows += list(read(o) if read else facts(r, o))
            marks += cut_marks(o)
            fields = {**fields, 'cursor': o.get('next_cursor')} if isinstance(o, dict) else fields
            if pages == 1 or not fields.get('cursor'):
                break
        ms[kind].append((time.time() - t) * 1000)
        if len(SHOWN[v, kind]) < (3 if DRY else 1) and not why:
            SHOWN[v, kind].add(about)
            say(f'  {v} {kind} {about}: fields {sorted(first) if isinstance(first, dict) else type(first).__name__}; {len(rows)} rows; begins {json.dumps(first)[:900 if DRY else 300]}')
        out[kind, about] = why, rows if why is None else None, sorted(set(marks)), None
        return why, first

    def explained(kind, about, domain, op, **more_):
        return put(kind, about, domain, op, **more_)

    for _ in range(60):   # a real answer first
        why, o = m.question('search', 'symbols', query=plan['symbols'][0]['name'], limit=10)
        if o and r.ids(o):
            break
        time.sleep(2)

    # tasks in a session of their own, because they can change what a session answers afterwards
    for n, t in enumerate(plan['tasks']):
        for kind, op in (('task', 'task'), ('context', 'context')):
            put(kind, n, 'explore', op, lambda o: in_text(repo, o), top={'task': t['task']}, **({'new_user_task': True} if op == 'task' else {}))
    m.p.stdin.close()
    if model_only:
        return refusals(repo, v)
    m = Mcp(home)
    pairs = lambda o: [(e[0], e[1], e[4]) for e in r.links(o)]
    ids = lambda o: [i for i in r.ids(o)]
    for i in sorted({*plan['parents'], *plan['types']}):
        put('implementations', i, 'relations', 'implementations', ids, {'symbol': i})
        put('hierarchy', i, 'relations', 'hierarchy', pairs, {'symbol': i})
    for i in plan['parents'][::5]:
        put('hierarchy with methods', i, 'relations', 'hierarchy', pairs, {'symbol': i}, include_methods=True)
    for i in plan['methods']:
        put('overrides', i, 'relations', 'overrides', ids, {'symbol': i})
        put('overridden', i, 'relations', 'overrides', ids, {'symbol': i}, direction='parents')
        put('hierarchy of a method', i, 'relations', 'hierarchy', pairs, {'symbol': i})
    for i in [s['id'] for s in plan['symbols']] + [full(f) for f in plan['files']]:
        put('dependencies', i, 'relations', 'dependencies', pairs, {'symbol': i}, limit=20000)
    for n in range(0, len(plan['symbols']), 10):
        put('symbols', n, 'read', 'symbols', lambda o: [(d['id'], d.get('kind'), d.get('start_line'), d.get('end_line'), re.sub(r'^func \(\((.*?)\)\) ', r'func (\1) ', d.get('signature') or '')) for d in r.dicts(o) if isinstance(d.get('id'), str)], {'symbols': [s['id'] for s in plan['symbols'][n:n + 10]]})
    text = lambda o: [str(o.get('content') or o.get('source') or o.get('text') or '')]
    for f in plan['files']:
        put('file', f, 'read', 'file', text, {'file': full(f)})
        put('file, short bodies', f, 'read', 'file', text, {'file': full(f)}, compress_bodies=True)
        put('before an edit', f, 'read', 'editing_context', lambda o: [(k, d.get('id')) for k in ('defines', 'imports', 'called_by', 'calls') for d in o.get(k) or []], {'file': full(f)})
    for q in plan['queries']:
        put('files', json.dumps(q), 'search', 'files', lambda o: [r.path(d['path']) for d in o.get('files') or []], query=q.get('query'), limit=500, **({'glob': q['glob']} if 'glob' in q else {}))
    place = lambda o: [(r.path(d.get('file')), d.get('line'), d.get('end_line'), d.get('column'), d.get('symbol_id')) for d in o.get('matches') or []]
    for q in PATTERNS[lang]:
        put('pattern', q, 'search', 'ast', place, query=q, language=lang, limit=1_000_000)
    m.question('search', 'ast', detector='help')
    rules = [a for a, langs in re.findall(r'^- (\S+) \(.*\[([^\]]*)\]$', m.said, re.M) if lang in langs.replace(' ', '').split(',')]
    plan.setdefault('rules', rules)
    say(f'RULES {repo} {v}: {len(rules)} rules for {lang}; not in the first list: {sorted(set(rules) - set(plan["rules"]))}, gone: {sorted(set(plan["rules"]) - set(rules))}')
    for a in plan['rules']:
        put('rule', a, 'search', 'ast', place, detector=a, limit=1_000_000)
    for s in plan['verify']:
        line = files[s['file']][s['line'] - 1].strip().rstrip('{').strip()
        new = one_more(line, s['name'], lang)
        put('verify a change', s['id'], 'change', 'verify', changes=[{'symbol_id': s['id'], 'new_signature': new}])
    for s in plan['rename']:
        put('rename, only shown', s['id'], 'refactor', 'rename', lambda o: [(r.path(d.get('file') or d.get('path')), d.get('line')) for d in r.dicts(o) if d.get('line') and (d.get('file') or d.get('path'))],
            {'symbol': s['id']}, top={'new_name': s['name'] + 'Renamed', 'dry_run': True})
    for s in plan['symbols'][:5]:
        put('rules of the project', s['id'], 'change', 'guards', target={'symbols': [s['id']]})
    for f in plan['files'][:8]:
        put('diagnostics', f, 'change', 'diagnostics', target={'file': full(f)})
    since = {'base_ref': plan['far'], 'scope': 'compare'}
    put('changes since', 'HEAD~15', 'change', 'detect', limit=100_000, **since)
    put('context of changes', 'HEAD~15', 'review', 'diff_context', pages=80, **since)
    put('review', 'HEAD~15', 'review', 'run', **since)
    for k in ANALYSES:
        put('analysis', k, 'analyze', k, target={'symbol': plan['symbols'][0]['id']} if k in ('def_use', 'impact') else None,
            **({'limit': 100_000} if 'limit' in m.shape('analyze', k) else {}), **({'from_id': plan['symbols'][0]['id'], 'to_id': plan['symbols'][1]['id']} if k == 'would_create_cycle' else {}))
    whole = lambda o: [(k, json.dumps(x)[:200]) for k, x in sorted(o.items()) if k not in SKIP] if isinstance(o, dict) else [json.dumps(o)[:500]]
    put('numbers', 'project', 'workspace', 'graph', whole)
    for _ in range(20):   # the report is made in the background
        why, o = put('health', 'project', 'workspace', 'index', whole)
        if not isinstance(o, dict) or o.get('status') != 'refreshing':
            break
        time.sleep(3)
    s = plan['symbols'][0]
    bodies = lambda o: sorted({d['body'] for d in r.dicts(o) if isinstance(d.get('body'), str)})
    for about, tool, op, read, arguments in (
            ('store', 'remember', 'memory', lambda o: ['stored'], {'body': f"Check: {s['name']} is asked for", 'symbol_ids': s['id'], 'kind': 'gotcha', 'importance': 5}),
            ('note', 'remember', 'note', lambda o: ['stored'], {'body': f"Check: a note about {s['name']}", 'tags': 'decision'}),
            ('surface', 'recall', 'surface', bodies, {'symbol_ids': s['id'], 'task': s['name']}),
            ('notes', 'recall', 'notes', bodies, {})):
        put('memory', about, tool, op, read, top={'arguments': arguments})
    say(f'FIELDS {repo} {v}: fields that this version does not take: {sorted(m.unplaced) or "none"}')
    m.p.stdin.close()

    # the other set of tools: the long names that a client can ask for
    home.env['GORTEX_TOOLS'] = 'core'
    m2 = Mcp(home)
    del home.env['GORTEX_TOOLS']
    TOOLS[v] = {'default': m.tools, 'core': m2.tools}
    for s in plan['symbols'][:60]:
        why, o = m2.tool('get_symbol', {'id': s['id']})
        out['symbol', s['id']] = why, None if why else [(k, o.get(k)) for k in ('id', 'kind', 'name', 'start_line', 'end_line', 'signature') if o.get(k)], [], None
        if why:
            REFUSED.append(('symbol', s['id'], why, m2.said))
    m2.p.stdin.close()

    # edits, always the same ones in the same order; what counts is what the files are like afterwards
    m = Mcp(home)
    mark = '# ' if lang == 'python' else '// '
    note = lambda e, n: re.match(r'\s*', e['text']).group() + f'{mark}checked {n}\n' + e['text']
    e = plan['edits']
    steps = []
    if len(e) >= 6:
        steps += [('edit a file', 'edit', 'file', {'file': full(e[0]['file'])}, {'match': e[0]['text'], 'replacement': note(e[0], 1)}),
                  ('edit a file', 'edit', 'file', {'file': full(e[1]['file'])}, {'match': e[1]['text'], 'replacement': note(e[1], 2)}),
                  ('edit a symbol', 'edit', 'symbol', {'symbol': e[2]['id']}, {'match': e[2]['text'].strip(), 'replacement': note(e[2], 3).strip()}),
                  ('edit a symbol', 'edit', 'symbol', {'symbol': e[3]['id']}, {'match': e[3]['text'].strip(), 'replacement': note(e[3], 4).strip()}),
                  ('write a file', 'edit', 'write', {'file': full('checked-notes.md')}, {'content': '# Checked\n\nA new file.\n'}),
                  ('edit several files', 'edit', 'batch', None, {'changes': [{'op': 'edit_file', 'path': full(x['file']), 'old_string': x['text'], 'new_string': note(x, n)} for n, x in enumerate(e[4:6], 5)]})]
    if 'renamed' not in plan:   # the first version decides which symbol is renamed for real
        counts = {s['id']: len(set(out['rename, only shown', s['id']][1] or ())) for s in plan['rename']}
        plan['renamed'] = next((s for s in plan['rename'] if 3 <= counts[s['id']] <= 25 and s['file'] not in {x['file'] for x in e[:6]}), None)
    if plan['renamed']:
        steps.append(('rename a symbol', 'refactor', 'rename', {'symbol': plan['renamed']['id']}, {'new_name': plan['renamed']['name'] + 'Renamed'}))
    for n, (kind, domain, op, target, top) in enumerate(steps):
        before = git('diff', 'HEAD') + git('status', '--porcelain')
        put(kind, n, domain, op, lambda o: [], target, top=top)
        after = git('diff', 'HEAD') + git('status', '--porcelain')
        out[kind, n] = out[kind, n][0], sorted(set(after.splitlines()) - set(before.splitlines())), [], None
        check(after != before, f'{repo} {v}: "{kind}" changed a file')
    ready, _ = home.settle(300, 10)
    put('changes since', 'edits', 'change', 'detect', limit=100_000, scope='unstaged')
    put('context of changes', 'edits', 'review', 'diff_context', pages=20, scope='unstaged')
    put('review', 'edits', 'review', 'run', scope='unstaged')
    m.p.stdin.close()
    say(f'TIMES {repo} {v}: median ms', {k: round(sorted(x)[len(x) // 2], 1) for k, x in ms.items()}, '| all, s', {k: round(sum(x) / 1000, 1) for k, x in ms.items() if sum(x) > 5000})
    return refusals(repo, v)


TOOLS, SHOWN = {}, collections.defaultdict(set)
RELATED = {'implementations': 'types', 'hierarchy': 'links', 'hierarchy with methods': 'links', 'hierarchy of a method': 'links', 'overrides': 'types', 'overridden': 'types', 'dependencies': 'links', 'verify a change': 'callers'}


def chain(old, kind, about, row):
    """the links of the old store that led to a missing row: for a list of symbols the way from the asked symbol, else the link itself"""
    if RELATED[kind] == 'callers':
        return [e for e in old.into.get(about, ()) if e[0] == dict(x for x in row if isinstance(x, tuple)).get('symbol_id')][:1]
    if RELATED[kind] == 'links':
        return [e for e in old.into.get(row[1], ()) if e[0] == row[0] and e[2] == row[2]][:1]
    down, seen, level = kind != 'overridden', {about: None}, [about]
    for _ in range(8):
        after = []
        for n in level:
            near = [(e[0], e) for e in old.into.get(n, ()) if e[2] in TYPES] if down else [(e[1], e) for e in old.outof.get(n, ()) if e[2] in TYPES]
            for i, e in near:
                if i not in seen:
                    seen[i] = (n, e)
                    after.append(i)
        if row in seen:
            break
        level = after
    out = []
    while seen.get(row):
        row, e = seen[row]
        out.append(e)
    return out[::-1]


def project(repo):
    files = {}
    for f in subprocess.run(['git', 'ls-files'], cwd=SRC / repo, capture_output=True, text=True).stdout.splitlines():
        try:
            if (SRC / repo / f).is_file() and (SRC / repo / f).stat().st_size < 3_000_000:
                files[f] = (SRC / repo / f).read_text().split('\n')
        except (UnicodeDecodeError, OSError):
            pass
    say(f'\n######## {repo}: {len(files)} text files')
    homes, plan, causes = {}, None, {}
    for z in (OUT, SHOWN, TOOLS):
        z.clear()
    for v in (OLD, NEW, AGAIN, MODEL):
        h = homes[v] = Home(v, repo)
        tracked = h.up()
        ready, row = h.settle()
        say(f'LISTED {repo} {v}:', {k: row.get(k) for k in ('files', 'nodes', 'edges')}, f'tracked in {tracked} s, ready {ready} s later')
        plan = plan or more(h, files)
        if v in (OLD, NEW):   # before the edits
            causes[v] = Causes(h)
        t = time.time()
        ask_more(h, v, files, plan, model_only=v == MODEL)
        say(f'ASKED {repo} {v}: {len(OUT[v])} questions in {time.time() - t:.0f} s')
        h.stop()
    old, new = causes[OLD], causes[NEW]
    old.outof = collections.defaultdict(list)
    for x in old.into.values():
        for e in x:
            old.outof[e[0]].append(e)

    say(f'\n==== {repo}: the tools')
    for which in ('default', 'core'):
        x, y = set(TOOLS[OLD][which]), set(TOOLS[NEW][which])
        check(not x - y, f'{repo}: every tool of the {which} set of v0.64.14 is still there ({len(x)} and {len(y)}); gone {sorted(x - y) or "none"}, added {sorted(y - x) or "none"}')
        say(f'TOOLS {repo} | {which}: {" ".join(sorted(y))}')
    listed = set(TOOLS[NEW]['core'])
    for t in sorted(listed | set(CORE)):
        say(f'  TOOL {t}: {"listed" if t in listed else "not listed"}, asked in: {CORE.get(t, "NOWHERE")}')

    say(f'\n==== {repo}: the answers. Missing = v0.64.14 has it, the new version does not')
    a, b, again = OUT[OLD], OUT[NEW], OUT[AGAIN]
    data = {'repo': repo, 'missing': {}, 'extra': {}, 'refused': []}
    kinds = list(dict.fromkeys(k[0] for k in a))
    refused = Counter()
    for kind in kinds:
        n, lost, more_, by = Counter(), [], [], collections.defaultdict(Counter)
        for k in [k for k in a if k[0] == kind]:
            (w, x, mx, _), (w2, y, my, _), (w3, z, _, _) = a[k], b.get(k, ('not asked', None, [], None)), again.get(k, ('not asked', None, [], None))
            n['asked'] += 1
            if w or w2:
                n['refused by both' if w and w2 else 'refused only by v0.64.14' if w else 'REFUSED ONLY BY THE NEW VERSION'] += 1
                if bool(w) != bool(w2):
                    data['refused'].append((k, w, w2))
                    say(f'  REFUSED BY ONE {repo} | {kind} {k[1]} | v0.64.14: {w}; new: {w2}; second store of v0.64.14: {w3}')
                continue
            sx, sy, sz = set(x), set(y), set(z or ())
            n['cut, old'] += bool(mx)
            n['cut, new'] += bool(my)
            n['rows, old'] += len(sx)
            n['rows, new'] += len(sy)
            n['answers with rows, old'] += bool(sx)
            gone, added = sx - sy, sy - sx
            n['missing, but also in the second store of v0.64.14'] += len(gone) - len(gone & sz) if not w3 else 0
            n['other order'] += x != y and sx == sy
            n['empty now, not before'] += bool(sx) and not sy
            if not w3:
                n['control: missing in the second store'] += len(sx - sz)
                n['control: extra in the second store'] += len(sz - sx)
                gone &= sz   # what a second store of v0.64.14 does not have either is chance
                added -= sz
            n['missing'] += len(gone)
            n['extra'] += len(added)
            n['answers with missing rows'] += bool(gone)
            if kind == 'analysis' and (gone or added):
                by[k[1]].update({'old': len(sx), 'new': len(sy), 'missing': len(gone), 'extra': len(added)})
            lost += [(k[1], g) for g in sorted(gone, key=repr)]
            more_ += [(k[1], g) for g in sorted(added, key=repr)]
        share = f"{100 * n['missing'] / n['rows, old']:.2f} %" if n['rows, old'] else '-'
        say(f'ANSWERS {repo} | {kind}: ' + ', '.join(f'{q} {c}' for q, c in n.items() if c or q in ('missing', 'extra')) + f' | missing {share}')
        refused[kind] = n['REFUSED ONLY BY THE NEW VERSION']
        data['missing'][kind], data['extra'][kind] = lost[:4000], more_[:4000]
        if kind in ('task', 'context'):
            found = {v: [[x for x in plan['tasks'][k[1]]['files'] if x in (z[1] or ())] for k, z in OUT[v].items() if k[0] == kind] for v in (OLD, NEW, AGAIN, MODEL)}
            say(f'FOUND {repo} | {kind}: of {len(plan["tasks"])} commits, at least one file that the commit changed is in the answer: ' + ', '.join(f'{v} {sum(map(bool, x))} ({sum(map(len, x))} files)' for v, x in found.items()) + f'; all changed files {sum(len(t["files"]) for t in plan["tasks"])}')
            for i, t in enumerate(plan['tasks']):
                if set(found[OLD][i]) - set(found[MODEL][i]) or set(found[OLD][i]) - set(found[NEW][i]):
                    say(f'  TASK {t["task"]!r}: only v0.64.14 names ' + ', '.join(sorted(set(found[OLD][i]) - set(found[NEW][i]))) + ' | with the ranking model still missing: ' + (', '.join(sorted(set(found[OLD][i]) - set(found[MODEL][i]))) or 'none') + ' | now instead: ' + (', '.join(sorted(set(found[NEW][i]) - set(found[OLD][i]))) or 'none'))
            continue
        for k, c in sorted(by.items(), key=lambda q: -q[1]['missing']):
            say(f'  ANALYSIS {repo} | {k}: rows {c["old"]} and {c["new"]}, missing {c["missing"]}, extra {c["extra"]}')
            for title, rows in (('missing', lost), ('extra', more_)):
                rows = [g for i, g in rows if i == k]
                for g in random.Random(f'{SEED} {repo} {k}').sample(rows, min(3, len(rows))):
                    say(f'      {title}: {str(g)[:260]}')
        if kind == 'analysis':
            continue
        if kind in RELATED:
            groups = collections.defaultdict(list)
            for about, row in lost:
                links, cause, note, at = chain(old, kind, about, row), 'no link from it in the old store, so not a direct caller' if RELATED[kind] == 'callers' else 'no way to it in the old store', [], None
                for e in links:
                    cause, note = new.why((e[0], e[1], e[4], e[5], e[2]))
                    at = e
                    if cause != STILL:
                        break
                groups[cause].append((about, row, note, at))
            for cause, some in sorted(groups.items(), key=lambda g: -len(g[1])):
                different = sorted({x[3] for x in some if x[3]})
                say(f'CAUSE {repo} | {kind} | {cause}: {len(some)} of {len(lost)} missing rows, in {len({x[0] for x in some})} answers, from {len(different)} links | kinds {dict(Counter(e[2] for e in different))} | in v0.64.14 {dict(Counter(e[3] for e in different))}')
                notes = {x[3]: x[2] for x in some if x[3]}
                for e in random.Random(f'{SEED} {repo} {kind} {cause}').sample(different, min(10, len(different))):
                    show_link(files, (e[0], e[1], e[4], e[5], e[2]), notes[e], new, e[3])
                for about, row, _, at in [x for x in some if not x[3]][:10]:
                    say(f'   {about} no longer has {row}')
            continue
        for title, rows in (('MISSING', lost), ('EXTRA', more_)):
            for about, g in random.Random(f'{SEED} {repo} {kind}').sample(rows, min(10 if title == 'MISSING' else 4, len(rows))):
                if kind.startswith('file') and kind != 'files':
                    x, y = (next((q for q in s[kind, about][1]), '') for s in (a, b))
                    say(f'  TEXT {repo} | {kind} {about}: ' + str(list(difflib.unified_diff(x.split('\n'), y.split('\n'), lineterm='', n=0))[2:8])[:700])
                    continue
                say(f'  {title} {repo} | {kind} | {str(about)[:120]}: {str(g)[:300]}')
                at = next(((g[i], g[i + 1]) for i in range(len(g) - 1) if g[i] in files and isinstance(g[i + 1], int)), None) if isinstance(g, tuple) else None
                if at and 0 < at[1] <= len(files[at[0]]):
                    say(f'         {at[0]}:{at[1]}: {files[at[0]][at[1] - 1].strip()[:150]}   links there now: {[f"{e[2]} {e[1]} ({e[3]})" for e in new.at.get(at, ())][:3]}')
    check(not sum(refused.values()), f'{repo}: no question is refused only by the new version ({ {k: c for k, c in refused.items() if c} or 0})')
    z = base64.b64encode(gzip.compress(json.dumps(data).encode(), 9)).decode()
    say(f'\nDATA {repo} {len(z)}')
    check(len(z) <= 12_000_000, f'{repo}: the data fits into the log ({len(z)} characters)')
    for i in range(0, len(z) if len(z) <= 12_000_000 else 0, 4000):
        print('DATA+', z[i:i + 4000])
    sys.stdout.flush()


def self_test():
    """the parts that need no daemon, on made-up answers"""
    r = Reader('p', '/x/p')
    o = {'total': 2, 'rows': [{'id': 'p/a.c::f', 'file': '/x/p/a.c', 'line': 3, 'score': 1.5}, {'id': 'p/b.c::g', 'took_ms': 4}], 'etag': 'x', 'freshness': {'id': 'q'}}
    check(set(facts(r, o)) == {('rows', ('file', 'a.c'), ('id', 'p/a.c::f'), ('line', 3)), ('rows', ('id', 'p/b.c::g'))}, 'self-test: rows are reduced to what they name')
    check(in_text('p', {'text': 'see p/src/a.go::F, then src/b_test.go:12 and v1.2'})[:2] == ['src/a.go', 'src/b_test.go'], 'self-test: files are found in a text')

    class Store:
        into = {'p/a::I': [('p/b::J', 'p/a::I', 'extends', '-', 'b', 1)], 'p/b::J': [('p/c::K', 'p/b::J', 'implements', '-', 'c', 2)]}
        outof = {'p/c::K': [('p/c::K', 'p/b::J', 'overrides', '-', 'c', 2)]}
    check([e[4] for e in chain(Store, 'implementations', 'p/a::I', 'p/c::K')] == ['b', 'c'] and chain(Store, 'hierarchy', 'p/a::I', ('p/c::K', 'p/b::J', 'implements'))[0][5] == 2 and len(chain(Store, 'overridden', 'p/c::K', 'p/b::J')) == 1
          and chain(Store, 'implementations', 'p/a::I', 'p/x') == [] and len(chain(Store, 'verify a change', 'p/a::I', ('violations', ('line', 1), ('symbol_id', 'p/b::J')))) == 1, 'self-test: the way to a row is found')
    check([one_more(*x) for x in (('func (s *S) log(a int) {', 'log', 'go'), ('func F[T any]() {', 'F', 'go'), ('def f(self, x):', 'f', 'python'), ('public int f() {', 'f', 'java'))] == [
        'func (s *S) log(added int, a int) {', 'func F[T any](added int) {', 'def f(added, self, x):', 'public int f(int added) {'], 'self-test: a declaration gets one more parameter')
    check(set(PATTERNS) == set(CODE) == set(LANGUAGE.values()), 'self-test: every language has patterns')


class OutOfTime(BaseException):   # not an Exception, so that no "except Exception" on the way keeps it
    pass


def out_of_time(*_):
    raise OutOfTime


if __name__ == '__main__':
    self_test()
    signal.signal(signal.SIGALRM, out_of_time)
    todo = sys.argv[1:]
    for i, repo in enumerate(todo):
        allowed = max(300, (int(os.environ.get('UP_END') or time.time() + 10 ** 6) - time.time()) / (len(todo) - i))
        say(f'TIME {repo}: at most {allowed / 60:.0f} minutes')
        try:
            signal.alarm(int(allowed))
            project(repo)
        except OutOfTime:
            check(False, f'{repo}: stopped after {allowed / 60:.0f} minutes, no verdict for this project')
            subprocess.run(['pkill', '-f', 'gortex daemon'])
        except (Exception, SystemExit):
            traceback.print_exc()
            check(False, f'{repo}: stopped by an error')
            subprocess.run(['pkill', '-f', 'gortex daemon'])
        finally:
            signal.alarm(0)
        for v in (OLD, NEW, AGAIN, MODEL):
            shutil.rmtree(W / f'{FOLDER.get(v, v[:3])}-{repo}', ignore_errors=True)
    say('\nRESULT', f'BAD {len(BAD)} checks failed' if BAD else 'all good', '(the findings are in ANSWERS, REFUSED, CAUSE, ANALYSIS and FOUND, not in this line)')
    sys.exit(bool(BAD))
END

for p in $PROJECTS; do
  a=$(address $p) || fail "no address for $p"
  git init -q -b main $U/src/$p && git -C $U/src/$p fetch -q --depth 40 "https://github.com/${a% *}" "${a#* }" && git -C $U/src/$p checkout -q -B main FETCH_HEAD && [ "$(git -C $U/src/$p rev-parse HEAD)" = "${a#* }" ] || fail "no clone of $p"
  echo "$p: ${a% *} at ${a#* }, $(git -C $U/src/$p ls-files | wc -l) files"
  [ -f $U/src/$p/go.mod ] && (cd $U/src/$p && GOMODCACHE=$U/gomod GOPATH=$U/gopath go mod download 2>&1 | tail -2)
done
step "the questions"
python3 -I $U/ask.py $PROJECTS
