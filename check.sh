#!/bin/bash
# A function calls a function of another package of its project (errs.Error) and a method of the same name on a value (err.Error()). After an everyday save, does the second call still have
# no link to the first one's function? v0.64.14, the version before the fix and the commit side by side, in two made-up projects: in "with" two types have a method Error of their own, in "without" none has.
# After a new index, after each of twelve saves and after index_repository all links at these calls are printed; the Go type checker judges every link.
# Rule of the release coordinator, 25 December 2026, about 10:38 CET, before the data: a blocker only if an everyday save (body, new function, renamed function) reliably makes a wrong row
# with a certain mark that then stays.
set -uo pipefail
PLAN=("with without")
BASE=
PROJECTS=${PROJECTS:-${PLAN[$((${PART:-1} - 1))]}}
fail() { echo "RESULT BAD $1"; exit 1; }
export UP_END=$(($(date +%s) + 80 * 60))   # the machine stops at 90 minutes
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
step "build the version before the fix"
mkdir -p $U/bin/base && git worktree add -q --detach $U/base-src "$NEW^" && (cd $U/base-src && echo "before the fix: $(git log -1 --format='%H %s')" && go build -ldflags "-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short HEAD)" -o $U/bin/base/gortex ./cmd/gortex/) || fail "the build before the fix failed"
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


NAMED = {'extends', 'member_of', 'implements', 'composes', 'overrides', 'accesses_field', 'aliases', 'captures', 'value_flow', 'arg_of', 'returns_to'}


def by_default(kind, sure, seen):
    """how certain a link without a mark of its own counts in the answers of both versions (DefaultOriginFor in internal/graph/edge.go, the same text in both)"""
    if seen:
        return 'lsp_dispatch' if kind in ('implements', 'overrides') else 'lsp_resolved'
    return 'ast_resolved' if kind in NAMED or sure >= .9 else 'ast_inferred' if sure >= .5 else 'text_matched'


class Causes:
    """all symbols and links of a store"""

    def __init__(self, home):
        c, self.r, one = home.store(), Reader(home.repo, home.path), sys.intern
        self.at, self.into = collections.defaultdict(list), collections.defaultdict(list)
        self.nodes, self.by_name, self.named = {}, collections.defaultdict(list), {}
        paths = {}
        for f, t, k, file, line, o, sure, seen in c.execute(f'SELECT from_id, to_id, kind, file_path, line, origin, confidence, semantic_source FROM {home.links} WHERE 1 = 1{home.main["edges"]}'):
            file = paths.setdefault(file, one(self.r.path(file)))
            e = (one(f), one(t), one(k), one(o or by_default(k, sure, seen)), file, line)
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


class OutOfTime(BaseException):   # not an Exception, so that no "except Exception" on the way keeps it
    pass


def out_of_time(*_):
    raise OutOfTime


# ---------------------------------------------------------------- the same symbols again after a switch and after saves

import pickle
GO = {'caddy': ('v2.10.2', '0d98caea58f794f88e709b1bef2880996a471bca'), 'zap': ('v1.27.0', '5b81b37b81b8e2ed447a6f57991e372ee4fa5c8f'),
      'prometheus': (None, '09044a3c117f4690a75518ae0ef591a9c7181939')}   # None: only the new index, no switch and no saves
USES = {'calls', 'references', 'instantiates', 'implements', 'extends', 'composes', 'reads', 'writes', 'accesses_field', 'typed_as', 'returns', 'spawns', 'throws', 'overrides'}
SYMBOL = {'function', 'method', 'type', 'interface', 'field', 'constant', 'variable', 'enum_member'}
UNSURE = {'text_matched', 'speculative'}
RIGHT, NEAR, WRONG, UNCLEAR, UNKNOWN, OTHER = 'right', 'right, a few lines away', 'WRONG', 'open for the compiler too', 'not known to the compiler', 'no use of a name'
NO_NAME, OF_TYPES = {'implements', 'overrides'}, {'typed_as', 'returns', 'extends', 'composes', 'instantiates'}
MODE = os.environ.get('UP_MODE', 'switches')   # saves: only the saves, with questions after each; switches: also both switches, and after the saves only the store is read
FULL, FEW = 7000 if 'prometheus' not in sys.argv else 30000, 500   # how many symbols are asked in a whole round, and after a save
NAME = {OLD: 'v0.64.14', NEW: 'new version'}
last = lambda n: (n or '').rsplit('.', 1)[-1]


class Facts:
    """what the compiler knows about one state of the files"""

    def __init__(self, o, root=None):
        self.texts = {f: (P(root) / f).read_text().split('\n') for f in o['files']} if root else {}
        self.files, self.open, self.problems = set(o['files']), set(o['open'] or ()), o['problems'] or []   # an empty list can come as null
        self.decls = {(d['f'], d['l'], d['n']): d for d in o['decls']}
        self.at, self.users, self.lines = collections.defaultdict(set), collections.defaultdict(list), collections.defaultdict(set)
        for f, l, c, df, dl, n, k in sorted(o['uses']):
            self.at[f, l].add((df, dl, n))
            self.users[df, dl, n].append((f, l, c))
            self.lines[(df, dl, n), f].add(l)
        self.named = collections.defaultdict(list)
        for k in self.decls:
            self.named[k[0], k[2]].append(k)

    def key(self, name, file, line):
        """the declaration that a symbol of a store stands for"""
        n = last(name)
        if (file, line, n) in self.decls:
            return file, line, n
        near = [k for k in self.named.get((file, n), ()) if abs(k[1] - (line or 0)) <= 3]
        return near[0] if len(near) == 1 else None

    def judge(self, key, file, line, kind=''):
        if file not in self.files:
            return UNKNOWN
        if kind in NO_NAME:
            return OTHER
        if kind in OF_TYPES and self.decls.get(key, {'k': 'type'})['k'] != 'type':   # no function, method, field, variable or constant is a type
            return WRONG
        if key in self.at.get((file, line), ()):
            return RIGHT
        if (file, line) == key[:2]:
            return RIGHT
        here = (self.texts.get(file) or [])[line - 1:line]
        if any(-3 <= l - line <= 6 for l in self.lines.get((key, file), ())) and not (here and re.search(rf'\b{re.escape(key[2])}\b', here[0])):   # with the name in this line the compiler has said what it means here
            return NEAR
        return UNCLEAR if f'{file}:{line}:{key[2]}' in self.open else WRONG


def ask_compiler(root, out, env):
    t = time.time()
    r = subprocess.run([str(W / 'bin/facts'), str(root), str(out)], capture_output=True, text=True, cwd=root, timeout=900 if P(root).name != 'prometheus' else 2700, env={**os.environ, **{k: env[k] for k in ('GOMODCACHE', 'GOPATH', 'GOTOOLCHAIN')}, 'GOCACHE': str(W / 'gocache-facts')})
    if r.returncode:
        sys.exit(f'RESULT BAD the compiler has no answer: {(r.stdout + r.stderr)[-600:]}')
    f = Facts(json.loads(P(out).read_text()), root)
    say(f'  COMPILER {r.stdout.strip()} in {time.time() - t:.0f} s; first problems {f.problems[:2]}')
    return f


# ---- the saves: every one is worked out once, from the compiler's view of the files as they are, and then done in the same way for both versions

def rows(text):
    return text.split('\n')


def rename(texts, places, new):
    """{file: new text}: another name at these places"""
    out = {}
    for f, l, c in sorted(places, reverse=True):
        x = rows(out.get(f) or texts(f))
        b = x[l - 1].encode()
        m = re.match(rb'\w+', b[c - 1:])
        x[l - 1] = (b[:c - 1] + new.encode() + b[c - 1 + len(m[0]):]).decode()
        out[f] = '\n'.join(x)
    return out


def without(text, d):
    x = rows(text)
    end = d['to'] + (d['to'] < len(x) and not x[d['to']].strip())
    return '\n'.join(x[:d['from'] - 1] + x[end:])


def cut(text, d):
    return '\n'.join(rows(text)[d['from'] - 1:d['to']])


def choose(facts, repo):
    """which functions, methods and types are changed: always the same ones, each in a file of its own"""
    taken, out, rnd = set(), {}, lambda *a: random.Random(' '.join((str(SEED), repo, *a)))
    folder = lambda f: f.rsplit('/', 1)[0] if '/' in f else ''
    twice, methods, fields_ = Counter((folder(d['f']), d['n']) for d in facts.decls.values() if d['k'] == 'func'), Counter(d['n'] for d in facts.decls.values() if d['k'] == 'method' and not d['i']), Counter()
    for d in facts.decls.values():
        if d['k'] == 'field':
            fields_[folder(d['f']), d['n']] += 1

    def users(k):
        return {f for f, _, _ in facts.users.get(k, ()) if f != k[0]}

    def pool(ok, *seed):
        some = sorted(k for k, d in facts.decls.items() if not k[0].endswith('_test.go') and k[0] not in taken and not d['g'] and ok(k, d))
        rnd(*seed).shuffle(some)
        return some
    funcs = lambda far: pool(lambda k, d: d['k'] == 'func' and len(k[2]) > 4 and k[2] not in ('init', 'main') and twice[folder(k[0]), k[2]] == 1 and 2 <= len(facts.users.get(k, ())) <= 60 and users(k)
                             and any(folder(f) != folder(k[0]) for f in users(k)) == far, 'function', str(far))
    for i in range(1, 7):
        some = funcs(i % 2 == 1) or funcs(i % 2 == 0)
        if not some:
            raise SystemExit('RESULT BAD not enough functions to change')
        out[f'function {i}'] = some[0]
        taken.add(some[0][0])
    for name in ('method 1', 'method 2'):   # other types have a method of the same name
        some = pool(lambda k, d: d['k'] == 'method' and not d['i'] and methods[k[2]] >= 2 and 2 <= len(facts.users.get(k, ())) <= 60 and users(k), name) or \
            pool(lambda k, d: d['k'] == 'method' and not d['i'] and len(facts.users.get(k, ())) >= 2 and users(k), name)
        out[name] = some[0]
        taken.add(some[0][0])
    of = collections.defaultdict(list)
    for k, d in facts.decls.items():
        if d['k'] == 'field':
            of[k[0], d['o']].append(k)

    def worth(k):   # fields that other types of the folder have too, and that other files use
        mine = [x for x in of[k[0], k[2]] if users(x)]
        return sum(fields_[folder(k[0]), x[2]] > 1 for x in mine), sum(len(facts.users[x]) for x in mine)
    types_ = sorted(pool(lambda k, d: d['k'] == 'type' and d['s'] and users(k) and len(of[k[0], k[2]]) >= 2, 'type'), key=lambda k: (min(worth(k)[0], 3), min(worth(k)[1], 40)), reverse=True)
    out['type'] = types_[0]
    taken.add(types_[0][0])
    much = Counter()
    for k, u in facts.users.items():
        if not k[0].endswith('_test.go') and k[0] not in taken:
            much[k[0]] += len({f for f, _, _ in u if f != k[0]})
    out['comment'] = min(much, key=lambda f: (-much[f], f)), 0, ''
    return out


# name of the step, what is changed, how: with the edit tool of the session, or written to the disk as an editor does
STEPS = [('function 1 renamed', 'function 1', 'rename', 'tool'), ('the callers of function 1 follow', 'function 1', 'follow', 'disk'),
         ('function 2 removed', 'function 2', 'remove', 'tool'), ('function 2 put back', 'function 2', 'back', 'disk'),
         ('function 3 renamed', 'function 3', 'rename', 'disk'), ('the callers of function 3 follow', 'function 3', 'follow', 'disk'),
         ('function 4 removed', 'function 4', 'remove', 'disk'), ('function 4 put back', 'function 4', 'back', 'disk'),
         ('function 5 renamed, its callers stay', 'function 5', 'rename', 'tool'), ('function 6 removed for good', 'function 6', 'remove', 'tool'),
         ('a comment on top of the most used file', 'comment', 'comment', 'tool'), ('a new function that calls another one', 'function 1', 'add', 'tool'),
         ('the type is taken out of its file', 'type', 'remove', 'tool'), ('the type is in a file of its own', 'type', 'move', 'disk'),
         ('method 1 renamed', 'method 1', 'rename', 'tool'), ('the users of method 1 follow', 'method 1', 'follow', 'disk'),
         ('method 2 removed', 'method 2', 'remove', 'tool'), ('method 2 put back', 'method 2', 'back', 'disk')]


def work_out(step, chosen, facts, root, kept):
    """{file: new text}, from the files as they are now"""
    _, about, how, _ = step
    key, texts = chosen[about], lambda f: (root / f).read_text()
    f, name = key[0], key[2]
    if how == 'comment':
        x = rows(texts(f))
        i = next(i for i, t in enumerate(x) if t.startswith('package '))
        return {f: '\n'.join(x[:i + 1] + ['', '// a saved comment'] + x[i + 1:])}
    if how == 'add':
        return {f: texts(f).rstrip('\n') + '\n\n// savedOne is new.\nfunc savedOne() int { return 1 }\n\nfunc savedTwo() int { return savedOne() + 1 }\n'}
    if how == 'back':
        return {f: kept[about]['text']}
    if how == 'follow':
        return rename(texts, kept[about]['users'], name + 'Again')
    if how == 'move':
        d, x = kept[about]['decl'], kept[about]['text']
        body, clause = cut(x, d), re.search(r'^package \w+', x, re.M)[0]
        used = [(i.split(' ', 1)) for i in d['u']]
        return {f'{f.rsplit("/", 1)[0] + "/" if "/" in f else ""}moved_{name.lower()}.go': clause + '\n\n' + ''.join(f'import {n} "{p}"\n' if p.rsplit('/', 1)[-1] != n else f'import "{p}"\n' for n, p in used) + ('\n' if used else '') + body + '\n'}
    now = next(k for k in facts.named[f, name] if facts.decls[k]['k'] == ('type' if about == 'type' else about.split()[0].replace('function', 'func')) and facts.decls[k]['o'] == chosen['owner', about])
    d = facts.decls[now]
    kept[about] = {'text': texts(f), 'decl': d, 'users': list(facts.users.get(now, ()))}
    if how == 'rename':
        kept[about]['users'] = [u for u in kept[about]['users'] if u[:2] != now[:2]]
        return rename(texts, [(f, d['l'], d['c'])], name + 'Again')
    return {f: without(texts(f), d)}


def piece(old, new):
    """the smallest whole lines that tell the change, once in the file, and what takes their place"""
    a, b = rows(old), rows(new)
    i = next((i for i, (x, y) in enumerate(zip(a, b)) if x != y), min(len(a), len(b)))
    j = next((j for j, (x, y) in enumerate(zip(a[::-1], b[::-1])) if x != y or min(len(a), len(b)) - j <= i), 0)
    i -= i > 0
    while True:
        x, y = '\n'.join(a[i:len(a) - j]), '\n'.join(b[i:len(b) - j])
        if x.strip() and old.count(x) == 1 and old.replace(x, y, 1) == new:
            return x, y
        if not i and not j:
            return old, new
        i, j = max(0, i - 1), max(0, j - 1)


def do(m, root, change, before, how):
    for f, new in change.items():
        path = root / f
        if (path.read_text() if path.exists() else None) != before[f]:
            sys.exit(f'RESULT BAD {f} is not as it was for the other version')
        if how == 'tool':
            x, y = piece(before[f], new)
            for i in range(60):
                why, o = m.tool('edit', {'operation': 'file', 'target': {'file': str(path)}, 'match': x, 'replacement': y})
                if path.read_text() == new:
                    break
                time.sleep(2)
            if why or i:
                say(f'  the edit tool: {i} tries before it, {why} {m.said[:200]}')
            if path.read_text() != new:
                sys.exit(f'RESULT BAD the edit tool did not change {f} as asked')
        else:
            path.write_text(new)


# ---- what the two versions say

def settled(some, of):
    """hardly any of a large change is open, and nothing of a small one"""
    return len(some) * 50 <= len(of) if len(of) >= 50 else not some


def arrived(h, before, now):
    """waits until the store knows the declarations of these files; says what is missing after two minutes: (all, of the new ones, those that should be gone, are both fine)"""
    want = {k for k, d in now.decls.items() if d['k'] in ('func', 'method', 'type') and not d['i']}   # a method that only an interface names is no symbol of the store
    gone = {k for k, d in (before.decls if before else {}).items() if d['k'] in ('func', 'method', 'type') and not d['i']} - want
    fresh = want - set(before.decls) if before else set()
    begin, r = time.time(), Reader(h.repo, h.path)
    while True:
        c = h.store()
        have = {(r.path(f), l, last(n)) for n, f, l in c.execute(f"SELECT name, file_path, start_line FROM nodes WHERE kind IN ('function', 'method', 'type', 'interface'){h.main['nodes']}")}
        c.close()
        missing, stale = want - have, {k for k in gone & have if k[0] in now.files}
        good = settled(missing & fresh, fresh) and settled(stale, gone)
        if good or before is None or time.time() - begin > 120:
            return missing, missing & fresh, stale, good
        time.sleep(3)
        h.settle(120, 10)


def surer(v, w):
    """of two links from one place to the same declaration: the one that isn't hidden, then the right one"""
    rank = lambda x: (x[2] not in UNSURE, x[0] in (RIGHT, NEAR))
    return rank(v) > rank(w)


def of_store(c, facts):
    """{(declaration, file, line): (verdict, kind of the link, how it was found, from, to)}, the surest link of a place"""
    out, keys = {}, {}
    for (file, line), some in c.at.items():
        if file not in facts.files:
            continue
        for f, t, k, o, _, _ in some:
            if k not in USES or t not in c.nodes or c.nodes[t][0] not in SYMBOL:
                continue
            if t not in keys:
                keys[t] = facts.key(*c.nodes[t][1:])
            if keys[t] is None:
                continue
            z = keys[t], file, line
            v = facts.judge(*z, k), k, o, f, t
            if z not in out or surer(v, out[z]):
                out[z] = v
    return out


def of_answers(m, r, ids, facts, nodes):
    """the same from the answers: {(question, declaration, file, line): ...}; and what was refused"""
    out, refused, waited = {}, {}, 0
    for key, i in ids:
        for q in ('usages', 'callers') if facts.decls.get(key, {}).get('k') in ('func', 'method') else ('usages',):
            for n in range(12):
                why, o = m.question('relations', q, {'symbol': i}, **({'limit': 0} if q == 'usages' else {'limit': 20000, 'depth': 1}))
                if why or not says_unfinished(o):
                    break
                waited += 1
                time.sleep(1)
            if why or cut_marks(o):
                refused[q, key] = why or f'cut: {cut_marks(o)}'
                continue
            for (f, t, file, line, k), org in r.links(o).items():
                if file in facts.files:
                    z, v = (q, key, file, line), (facts.judge(key, file, line, k), k, org, f, t)
                    if z not in out or surer(v, out[z]):
                        out[z] = v
    return out, refused, waited


def tell(x):
    return f'{sum(v[0] in (RIGHT, NEAR) for v in x.values())} right, {sum(v[0] == WRONG for v in x.values())} wrong, {sum(v[0] in (UNCLEAR, UNKNOWN) for v in x.values())} open, {sum(v[0] == OTHER for v in x.values())} not judged'


SEEN, FOUND, FIRST_INDEX = {}, {}, {}


HAD, OPEN, MOVED = 'v0.64.14 has the right target there', 'v0.64.14 leaves it open or names nothing there', 'wrong, moved: v0.64.14 has another wrong target there'


def places(before, now):
    """what the store of v0.64.14 has at a place (file, line, name) where the new version names a wrong symbol: function of a row"""
    right, wrong = set(), Counter()
    for (key, file, line), v in before.items():
        if v[0] in (RIGHT, NEAR):
            right.add((file, line, key[2]))
        elif v[0] == WRONG and v[2] not in UNSURE and (key, file, line) not in now:   # a hidden one was no answer
            wrong[file, line, key[2]] += 1
    said = {}

    def tell_place(z):
        at, row = (z[-2], z[-1], z[-3][2]), z[-3:]
        if row not in said:   # as many as v0.64.14 had there; one more is a new one
            said[row] = HAD if at in right else MOVED if wrong[at] > 0 else OPEN
            wrong[at] -= said[row] == MOVED
        return said[row]
    return tell_place


def against(repo, title, what, x, y, facts, old, new, texts, place):
    """what the new version lost and what it has too much, at the same moment; x and y: {row: (verdict, ...)}"""
    near = collections.defaultdict(set)
    for z in y:
        near[z[:-1]].add(z[-1])
    lost = {z: v for z, v in x.items() if z not in y and v[0] in (RIGHT, NEAR) and not any(abs(l - z[-1]) <= 6 and z[:-1] + (l,) not in x for l in near.get(z[:-1], ()))}
    more = {z: v for z, v in y.items() if z not in x and v[0] == WRONG}
    sort = {z: place(z) for z in sorted(more, key=str)}
    back = [z for z in more if sort[z] != MOVED]
    good = sum(z not in x and v[0] in (RIGHT, NEAR) for z, v in y.items())
    less = sum(z not in y and v[0] == WRONG for z, v in x.items())
    unsure = {z for z, v in lost.items() if v[2] in UNSURE}
    line = lambda z: (texts(z[-2])[z[-1] - 1:z[-1]] or [''])[0].strip()
    mark = lambda z: (what, *(k if isinstance(k, str) else k[::2] for k in z[:-1]), line(z))
    if title == 'new index':   # what each version said before any change
        FIRST_INDEX[repo, what] = {mark(z) for z in x}, {mark(z) for z in y}
    was_there = lambda z: {(True, True): 'both had this row in the new index', (True, False): 'v0.64.14 had this row in its new index, the new version did not', (False, True): 'only the new version had this row in its new index', (False, False): 'neither had this row in the new index'}[tuple(mark(z) in q for q in FIRST_INDEX.get((repo, what), ((), ())))]
    fresh = {k: [z for z in some if mark(z) not in SEEN.get((repo, k), ())] for k, some in (('lost', lost), ('more', more))}
    for k, some in (('lost', lost), ('more', more)):
        for z in some:
            SEEN.setdefault((repo, k), {}).setdefault(mark(z), title)
    kinds = lambda some: dict(Counter(facts.decls[next(k for k in z if isinstance(k, tuple))]['k'] for z in some if next(k for k in z if isinstance(k, tuple)) in facts.decls).most_common())
    say(f'{what} {repo} | {title}: v0.64.14 {len(x)} rows: {tell(x)} | new version {len(y)} rows: {tell(y)}')
    say(f'RULE {repo} | {title} | {what}: right rows only in v0.64.14 {len(lost)} (uncertain ones {len(unsure)}, first seen here {len(fresh["lost"])}, {kinds(lost)}), wrong rows only in the new version {len(more)} '
        f'(first seen here {len(fresh["more"])}, {kinds(more)}), of these: {HAD} {sum(q == HAD for q in sort.values())}, {OPEN} {sum(q == OPEN for q in sort.values())}, {MOVED} {len(more) - len(back)}; the wrong ones that count, by the new index: {dict(Counter(was_there(z) for z in back))}; the right ones: {dict(Counter(was_there(z) for z in lost if z not in unsure))}: {"PASS" if not lost and not back else "READ"} | the other way round: right ones only in the new version {good}, wrong ones only in v0.64.14 {less}')
    here = lambda st, z: sorted({f'{e[2]} {e[1].split("/", 1)[-1]} {e[3]}' for e in st.at.get(z[-2:], ()) if plain(e[1]) == next(k for k in z if isinstance(k, tuple))[2]})[:6]
    good_now, groups = {(z[-2], z[-1], z[-3][2]) for z, v in y.items() if v[0] == RIGHT}, collections.defaultdict(list)
    for z in fresh['lost']:
        v = x[z]
        cause, note = new.why((v[3], v[4], z[-2], z[-1], v[1]))
        groups['LOST', f'{cause} | {was_there(z)}', v[2]].append((z, v, note))
    for z in fresh['more']:
        v = y[z]
        cause, note = old.why((v[3], v[4], z[-2], z[-1], v[1]))
        also = (z[-2], z[-1], z[-3][2]) in good_now
        groups['WRONG', f'{sort[z]}{", and the right one is listed now as well" if also else ""} | {cause} | {was_there(z)}', v[2]].append((z, v, note))
    for (k, cause, o), some in sorted(groups.items(), key=lambda g: (g[0][0], -len(g[1]))):
        say(f'  {k} {repo} | {title} | {what} | {"in the new store: " if k == "LOST" else "in the store of v0.64.14: "}{cause} | {"v0.64.14" if k == "LOST" else "new"} found it by {o} | {len(some)} | {dict(Counter(v[1] for _, v, _ in some))}')
        for z, v, note in random.Random(f'{SEED} {title} {cause}').sample(sorted(some, key=lambda s: str(s[0])), min(30, len(some))):
            d = next(k for k in z if isinstance(k, tuple))
            say(f'     {z[-2]}:{z[-1]}: {line(z)[:140]}   -> {v[4].split("/", 1)[-1]} ({v[1]}, {v[0]}), declared {d[0]}:{d[1]}; {"now" if k == "LOST" else "v0.64.14"}: {str(note)[:200]}; all of that name here, v0.64.14: {here(old, z)}; new: {here(new, z)}')
    for who, a, b, st in (('only in v0.64.14', x, y, new), ('only in the new version', y, x, old)):
        some = [z for z, v in a.items() if v[0] == OTHER and z not in b]
        first = [z for z in some if mark(z) not in SEEN.setdefault((repo, who), {})]
        for z in some:
            SEEN[repo, who].setdefault(mark(z), title)
        if first:
            say(f'  NOT JUDGED {repo} | {title} | {what} | links that say which type fits an interface, {who}: {len(some)}, first seen here {len(first)}')
            for z in random.Random(f'{SEED} {title}').sample(sorted(first, key=str), min(12, len(first))):
                v = a[z]
                say(f'     {z[-2]}:{z[-1]}: {line(z)[:120]}   -> {v[4].split("/", 1)[-1]} ({v[1]}); in the other store: {str(st.why((v[3], v[4], z[-2], z[-1], v[1])))[:200]}')
    FOUND.setdefault(repo, []).append((title, what, [(z, x[z]) for z in lost], [(z, y[z], sort[z]) for z in more], mark and [title == SEEN[repo, 'lost'][mark(z)] for z in lost], [title == SEEN[repo, 'more'][mark(z)] for z in more]))
    return len(lost) - len(unsure), len(back)


def ids_of(c, facts):
    out = {}
    for i, (k, n, f, l) in c.nodes.items():
        if k in SYMBOL and f in facts.files and (z := facts.key(n, f, l)):
            out.setdefault(z, i)
    return out


def symbols_for(c, facts, before, changed, full):
    """which symbols are asked: those with a user, by the compiler or by v0.64.14; after a save those of the changed files, those of the same name, and those that the changed files use"""
    ids = ids_of(c, facts)
    used = {e[1] for t, some in c.into.items() for e in some if e[2] in USES}
    users = [z for z in ids if facts.users.get(z) or ids[z] in used]
    if full:
        random.Random(f'{SEED} all').shuffle(users)
        return [(z, ids[z]) for z in users[:FULL]], len(users)
    was, now = ({k[2] for k in f.decls if k[0] in changed} for f in (before, facts))
    groups = [z for z in ids if z[2] in was ^ now], [z for z in users if z[0] in changed], [z for z in users if any(u[0] in changed for u in facts.users.get(z, ()))]
    for g in groups:
        random.Random(f'{SEED} few').shuffle(g)
    some = list(dict.fromkeys(z for g in groups for z in g))
    return [(z, ids[z]) for z in some[:FEW]], len(some)


def stages(repo):
    release, start = GO[repo]
    src, plan, facts, note = SRC / repo, [], {}, W / 'notes'
    note.mkdir(exist_ok=True)
    git = lambda *a, cwd: subprocess.run(['git', *a], cwd=cwd, capture_output=True, text=True, check=True).stdout.strip()
    if release:
        say(f'STAGES {repo}: {start[:12]} -> {release} -> back: {git("diff", "--shortstat", start, release, cwd=src)}')
    saves, end = 3, 3 + len(STEPS)
    todo = [0] if not release else [0, *range(saves, end)] if MODE == 'saves' else range(end + 1)
    titles = ['new index', f'after the switch to {release}', 'after the switch back', *(f'save {i}: {s[0]}' for i, s in enumerate(STEPS, 1)), 'at the end']
    worst, begun, chosen = {}, time.time(), None

    def sums(title):
        some = [w for w in ('STORE', 'ANSWERS') if (title, w) in worst]
        return ' | '.join(f'{w.lower()}: {worst[title, w][0]} and {worst[title, w][1]}' for w in some) + (' | PASS' if not any(sum(worst[title, w]) for w in some) else ' | READ')

    def one(v):
        nonlocal chosen, facts
        begin, h = time.time(), Home(v, repo)
        for k, z in (('maintenance.auto', 'false'), ('gc.auto', '0')):
            git('config', k, z, cwd=h.path)
        tracked = h.up()
        ready, row = h.settle(1500, 15)
        say(f'LISTED {repo} {v}:', {k: row.get(k) for k in ('files', 'nodes', 'edges')}, f'tracked in {tracked} s, ready {ready} s later')
        check(bool(row.get('files')), f'{repo} {v}: the project is listed with its files')
        m, r, kept, before_ = Mcp(h), Reader(repo, h.path), {}, None
        for n in todo:
            title, t, how, last_one = titles[n], time.time(), 'nothing', before_
            before_ = n
            changed = set()
            if n in (1, 2):
                git('checkout', '-q', '--detach', release if n == 1 else start, cwd=h.path)
            elif saves <= n < end:
                step = STEPS[n - 3]
                if v == OLD:
                    if n == saves:
                        base = facts[last_one]
                        chosen = choose(base, repo)
                        chosen.update({('owner', k): base.decls[z]['o'] if z in base.decls else '' for k, z in list(chosen.items())})
                        for k, z in chosen.items():
                            if isinstance(k, str):
                                say(f'CHOSEN {repo} {k}: {z[2]} of {z[0]}:{z[1]}, used at {len(base.users.get(z, ()))} places in {len({u[0] for u in base.users.get(z, ())})} files, owner {chosen["owner", k]!r}')
                    change = work_out(step, chosen, facts[last_one], h.path, kept)
                    plan.append((change, {f: (h.path / f).read_text() if (h.path / f).exists() else None for f in change}))
                change, before = plan[n - saves]
                changed = set(change)
                do(m, h.path, change, before, step[3])
                how = f'{len(change)} files, {step[3]}'
            if n < end:
                if v == OLD:
                    facts[n] = ask_compiler(h.path, note / f'facts-{n}.json', h.env)
                time.sleep(4)
                if n:
                    h.settle(600, 30 if n < 3 else 10)
                missing, lacking, stale, good = arrived(h, facts.get(last_one), facts[n])
                if n == 0:
                    say(f'  {repo} {v}: {len(missing)} functions and types of the compiler are not in the new index, for example {sorted(missing)[:4]}')
                    check(len(missing) * 50 <= len(facts[0].decls), f'{repo} {v}: the store has the declarations of the compiler ({len(missing)} missing)')
                else:
                    check(good, f'{repo} {v}, {title}: the store has the files as they are (new ones missing {len(lacking)} {sorted(lacking)[:3]}, old ones left {len(stale)} {sorted(stale)[:3]})')
            else:
                facts[n] = facts[last_one]
            rest = time.time() - t
            full = n < saves or n == end
            c, f = Causes(h), facts[n]
            c.at, c.into = dict(c.at), dict(c.into)
            x = of_store(c, f)
            if v == OLD:
                ids, of = symbols_for(c, f, facts.get(last_one), changed, full) if full or MODE != 'switches' else ([], 0)
            else:
                with open(note / f'{n}.pickle', 'rb') as z:
                    old = pickle.load(z)
                mine = ids_of(c, f)
                ids, of = [(k, mine.get(k, i)) for k, i in old['ids']], old['of']
            t = time.time()
            a, refused, waited = of_answers(m, r, ids, f, c.nodes)
            say(f'ASKED {repo} {v} | {title}: {how}, at rest after {rest:.0f} s; {len(ids)} of {of} symbols in {time.time() - t:.0f} s, {len(refused)} questions without a whole answer, {waited} asked again; {len(c.nodes)} symbols in the store')
            if v == OLD:
                with open(note / f'{n}.pickle', 'wb') as z:
                    pickle.dump({'ids': ids, 'of': of, 'store': x, 'answers': a, 'refused': refused, 'at': c.at, 'nodes': c.nodes, 'by_name': dict(c.by_name)}, z, 5)
                yield
                continue
            was = Causes.__new__(Causes)
            was.at, was.nodes, was.by_name, was.r = old['at'], old['nodes'], old['by_name'], c.r
            read = {}
            texts = lambda file: read.setdefault(file, rows((h.path / file).read_text()) if (h.path / file).is_file() else [])
            every = {(k, file, l) for k, some in f.users.items() for file, l, _ in some}
            say(f'\n==== {repo} | {title}: {len(every)} uses by the compiler, listed in the store of v0.64.14: {sum(z in old["store"] for z in every)}, of the new version: {sum(z in x for z in every)}')
            place = places(old['store'], x)
            worst[title, 'STORE'] = against(repo, title, 'STORE', old['store'], x, f, was, c, texts, place)
            if not ids:
                say(f'RULE SUM {repo} | {title}: {sums(title)}')
                yield
                continue
            both = {z: w for z, w in old['refused'].items() if z in refused}
            for z, w in sorted({**{z: ('v0.64.14', w) for z, w in old['refused'].items() if z not in both}, **{z: ('new version', w) for z, w in refused.items() if z not in both}}.items(), key=str)[:8]:
                say(f'  REFUSED BY ONE {repo} | {title} | {z}: {w}')
            y0, y1 = ({z: w for z, w in q.items() if z[:2] not in old['refused'] and z[:2] not in refused} for q in (old['answers'], a))
            worst[title, 'ANSWERS'] = against(repo, title, 'ANSWERS', y0, y1, f, was, c, texts, place)
            only = [z for z in refused if z not in both]
            say(f'  questions refused or cut: both {len(both)}, only v0.64.14 {len(old["refused"]) - len(both)}, only the new version {len(only)}')
            check(len(refused) * 50 <= len(ids) and len(old['refused']) * 50 <= len(ids), f'{repo}, {title}: nearly every question has a whole answer')
            say(f'RULE SUM {repo} | {title}: {sums(title)}')
            yield
        m.p.stdin.close()
        h.stop()
        say(f'DONE {repo} {v} in {(time.time() - begin) / 60:.0f} minutes')
        shutil.rmtree(h.d, ignore_errors=True)
    both = [one(OLD), one(NEW)]
    for _ in todo:   # v0.64.14 first, then the new version, at the same state of the files
        for x in both:
            next(x)
    for x in both:
        next(x, None)
    say(f'\n######## {repo}: right rows lost (without the uncertain ones), wrong rows more (without those that only moved); {(time.time() - begun) / 60:.0f} minutes')
    for n in todo:
        say(f'RULE SUM {repo} | {titles[n]}: {sums(titles[n])}')
    z = base64.b64encode(gzip.compress(json.dumps(FOUND[repo]).encode(), 9)).decode()
    say(f'\nDATA {repo} {len(z)}')
    for i in range(0, len(z), 4000):
        print('DATA+', z[i:i + 4000])


def test_the_tools():
    """the parts that change files and judge rows, on made-up files"""
    o = {'files': ['a.go', 'b/b.go'], 'open': ['a.go:9:Lost'], 'problems': [],
         'decls': [{'f': 'b/b.go', 'l': 3, 'c': 6, 'n': 'Run', 'k': 'func', 'o': '', 'from': 2, 'to': 5, 'g': False, 'i': False, 's': False, 'u': None}],
         'uses': [['a.go', 4, 4, 'b/b.go', 3, 'Run', 'func'], ['a.go', 4, 10, 'b/b.go', 3, 'Run', 'func']]}
    check(not Facts({**o, 'open': None, 'problems': None}).open, 'self-test: nothing left open')
    f, k = Facts(o), ('b/b.go', 3, 'Run')
    check([f.judge(k, 'a.go', l) for l in (4, 3, 30)] == [RIGHT, NEAR, WRONG] and f.judge(('b/b.go', 3, 'Lost'), 'a.go', 9) == UNCLEAR and f.judge(k, 'c.go', 1) == UNKNOWN and f.key('Run', 'b/b.go', 3) == k == f.key('b.Run', 'b/b.go', 2), 'self-test: rows are judged')
    g = Facts(o)
    g.texts = {'a.go': ['', '', 'return Run', 'b.Run(b.Run(1))', '', '', '']}
    check([g.judge(k, 'a.go', l) for l in (3, 5)] == [WRONG, NEAR] and g.judge(k, 'a.go', 4, 'typed_as') == WRONG and g.judge(k, 'a.go', 4, 'implements') == OTHER, 'self-test: a line that has the name itself, and links of types')
    a, b = 'package a\n\nfunc x() {\n\tb.Run(b.Run(1))\n}\n', 'package b\n\n// Run runs.\nfunc Run(i int) int {\n\treturn i\n}\n\nfunc Other() {}\n'
    check(rename({'a.go': a}.get, f.users[k], 'RunAgain') == {'a.go': a.replace('b.Run', 'b.RunAgain')}, 'self-test: names are changed')
    d = {'from': 3, 'to': 6}
    check(without(b, d) == 'package b\n\nfunc Other() {}\n' and cut(b, d) == '// Run runs.\nfunc Run(i int) int {\n\treturn i\n}', 'self-test: a function is removed')
    v, a_ = lambda q, o='ast_resolved': (q, 'calls', o, 'f', 't'), ('b.go', 1, 'E')
    old, now = {(a_, 'x.go', 1): v(WRONG), (a_, 'x.go', 2): v(RIGHT), (a_, 'x.go', 4): v(WRONG, 'text_matched'), (a_, 'x.go', 5): v(WRONG)}, {(('c.go', 1, 'E'), 'x.go', l): v(WRONG) for l in range(1, 6)}
    place = places(old, {**now, (a_, 'x.go', 5): v(WRONG)})
    check([place((('c.go', 1, 'E'), 'x.go', l)) for l in (1, 2, 3, 4, 5)] == [MOVED, HAD, OPEN, OPEN, OPEN] and place(('usages', ('c.go', 1, 'E'), 'x.go', 1)) == MOVED and place((('d.go', 1, 'E'), 'x.go', 1)) == OPEN, 'self-test: a wrong row that only moved is told apart')
    for x, y in ((b, without(b, d)), (without(b, d), b), (a, a.replace('Run', 'Go')), (a, a + '// end\n'), ('x\nx\nx\n', 'x\nx\ny\nx\n'), (b, b.replace('package b\n', 'package b\n\n// c\n'))):
        p, q = piece(x, y)
        check(x.count(p) == 1 and x.replace(p, q, 1) == y, 'self-test: the piece for the edit tool')


# ---------------------------------------------------------------- everyday saves: which wrong links with a certain mark does a save make, do they stay, and does a new index have them

CERTAIN = {'lsp_resolved', 'lsp_dispatch', 'ast_resolved'}
FRESH = {OLD: OLD + ', new index of the saved files', NEW: 'new, new index of the saved files'}
FOLDER[FRESH[OLD]], BINARY[FRESH[OLD]], FOLDER[FRESH[NEW]], BINARY[FRESH[NEW]] = 'fo', OLD, 'fn', NEW
SIX = {'modules/caddyhttp/reverseproxy/reverseproxy.go': 'strings.Contains(err.Error(), "operation was canceled")', 'modules/caddyhttp/ip_matchers.go': 'm.logger.Error("getting client IP", zap.Error(err))',
       'modules/caddytls/automation_test.go': 'cfg.Issuers', 'modules/caddyhttp/matchers_test.go': 'func BenchmarkHeaderREMatcher', 'modules/caddyhttp/idletimeout.go': 'c.Write(zap.Error(err))', 'cmd/commandfuncs.go': 'ln.Accept()'}
TARGETS = ['modules/caddyhttp/matchers.go', 'modules/caddyhttp/errors.go', 'modules/caddyhttp/vars.go']
WORDS = {'Error', 'Issuers', 'Provision', 'MatchWithError', 'Write', 'Accept'}


def no_again(s):
    return s.replace('Again', '')


def links_at(h, places, words=None):
    """all links of a line that lead to a name of its own, with everything the store keeps about them"""
    c, r, out = h.store(), Reader(h.repo, h.path), collections.defaultdict(list)
    lines = ','.join(sorted({str(l) for _, l in places}))
    for a, b, k, p, l, o, conf, seen, m in c.execute(f"SELECT from_id, to_id, kind, file_path, line, origin, confidence, semantic_source, meta FROM {h.links} WHERE line IN ({lines or 0}){h.main['edges']}") if places else ():
        p = r.path(p)
        if (p, l) in places and k in USES | {'arg_of'} and (words is None or plain(b) in words):
            m = m if isinstance(m, bytes) else str(m or '').encode()
            out[p, l].append(f'{k} -> {b.split("/", 1)[-1] if b.startswith(h.repo + "/") else b} [{o or "unmarked: " + by_default(k, conf, seen)} {conf} {seen or ""}] {re.sub(rb"[^ -~]+", b" ", m).decode()[:240]}')
    c.close()
    return out


def wrong_ones(h, f):
    """{mark: (verdict, kind, origin, from, to, place)} of the wrong rows, and how many are right"""
    c = Causes(h)
    x = of_store(c, f)
    text = lambda z: no_again((f.texts.get(z[1]) or [])[z[2] - 1:z[2]][0].strip() if (f.texts.get(z[1]) or [])[z[2] - 1:z[2]] else '')
    return {(no_again(z[0][0]), no_again(z[0][2]), no_again(z[1]), text(z)): (*v, z) for z, v in x.items() if v[0] == WRONG}, by_place(x, text), sum(v[0] in (RIGHT, NEAR) for v in x.values())


def by_place(x, text):
    """{(name, file, text of the line): what the store has there}"""
    out = collections.defaultdict(list)
    for z, v in x.items():
        out[no_again(z[0][2]), no_again(z[1]), text(z)].append(f'{v[0]}: {v[4].split("/", 1)[-1]} ({v[1]}, {v[2]})')
    return out


def body_line(text, d, i):
    """the same function with one more line at the start of its body, or None"""
    x = rows(text)
    j = next((j for j in range(d['l'] - 1, min(d['to'], len(x))) if x[j].rstrip().endswith('{')), None)
    if d['k'] not in ('func', 'method') or j is None or j + 1 >= d['to']:
        return None
    return '\n'.join(x[:j + 1] + [f'\t_ = {i} // saved'] + x[j + 1:])


def next_change(what, i, facts, root, taken):
    """one everyday change, worked out from the files as they are now"""
    rnd = random.Random(f'{SEED} {what} {i}')
    texts = lambda f: (root / f).read_text()
    much = sorted({k[0] for k, d in facts.decls.items() if d['k'] in ('func', 'method') and not d['g'] and not k[0].endswith('_test.go') and k[0] not in taken})
    rnd.shuffle(much)
    for f in much:
        some = sorted((k, d) for k, d in facts.decls.items() if k[0] == f and d['k'] in ('func', 'method') and not d['i'])
        rnd.shuffle(some)
        for k, d in some:
            if what == 'body':
                new = body_line(texts(f), d, i)
                if new:
                    return f'a line in the body of {k[2]} in {f}', {f: new}, f
            elif what == 'new function':
                x = rows(texts(f))
                return f'a new function above {k[2]} in {f}', {f: '\n'.join(x[:d['from'] - 1] + [f'// savedNew{i} is new.', f'func savedNew{i}() int {{', f'\treturn {i}', '}', ''] + x[d['from'] - 1:])}, f
            elif what == 'renamed function':
                same = sum(q[2] == k[2] and e['k'] in ('func', 'method') for q, e in facts.decls.items())
                if d['k'] != 'func' or k[2] in ('init', 'main') or len(k[2]) < 4 or same != 1 or not 1 <= len(facts.users.get(k, ())) <= 60:
                    continue
                return f'{k[2]} in {f} renamed, with its users', rename(texts, [(f, d['l'], d['c']), *[u for u in facts.users[k] if u[:2] != k[:2]]], k[2] + 'Again'), f
    raise SystemExit('RESULT BAD nothing left to change')


def everyday(repo, what, number):
    facts, plan, new_rows, homes, last_one = {}, [], {}, {}, {}

    def one(v):
        h = homes[v] = Home(v, repo)
        for k, z in (('maintenance.auto', 'false'), ('gc.auto', '0')):
            subprocess.run(['git', 'config', k, z], cwd=h.path, check=True)
        h.up()
        say(f'LISTED {repo} {v}: ready {h.settle(1500, 15)[0]} s later')
        m = Mcp(h)
        if v == OLD:
            facts[0] = ask_compiler(h.path, W / 'facts-0.json', h.env)
        had, was, right = wrong_ones(h, facts[0])
        last_one[v] = had, was
        first = dict(had)
        say(f'START {v}: {right} right, {len(had)} wrong, of these with a certain mark {sum(q[2] in CERTAIN for q in had.values())}')
        kept = new_rows[v] = {}
        yield
        taken = plan_taken
        for i in range(1, number + 1):
            if v == OLD:
                title, change, about = next_change(what, i, facts[i - 1], h.path, taken)
                taken.add(about)
                plan.append((title, change, {f: (h.path / f).read_text() for f in change}))
            title, change, before = plan[i - 1]
            do(m, h.path, change, before, 'tool' if i % 2 and len(change) == 1 else 'disk')
            if v == OLD:
                facts[i] = ask_compiler(h.path, W / f'facts-{i}.json', h.env)
            time.sleep(4)
            h.settle(600, 8)
            missing, lacking, stale, good = arrived(h, facts[i - 1], facts[i])
            check(good, f'{v}, save {i}: the store has the files as they are (missing {len(lacking)} {sorted(lacking)[:3]}, old ones left {len(stale)} {sorted(stale)[:3]})')
            now, place, right = wrong_ones(h, facts[i])
            last_one[v] = now, place
            more = {q: w for q, w in now.items() if q not in had}
            sure = {q: w for q, w in more.items() if w[2] in CERTAIN}
            back = [q for q in had if q not in now]
            again = [q for q in more if q in first]
            say(f'SAVE {i} {v} | {title}: {len(change)} files; {right} right, {len(now)} wrong; new wrong ones {len(more)}, with a certain mark {len(sure)} (of the type check {sum(w[2].startswith("lsp") for w in sure.values())}), {len(again)} of the new ones stood in the first index; gone {len(back)}')
            at = links_at(h, {w[5][1:] for w in sure.values()})
            for q, w in sorted(sure.items(), key=str)[:12]:
                say(f'   {w[5][1]}:{w[5][2]}: {q[3][:120]}   -> {w[4].split("/", 1)[-1]} ({w[1]}, {w[2]}), {"in a file of this save" if w[5][1] in change else "in another file"}, the target {"in a file of this save" if w[5][0][0] in change else "in another file"}')
                say(f'        in this store before the save: {sorted(was.get(q[1:], ()))[:3] or "nothing of that name"}; v0.64.14 now: {sorted(last_one[OLD][1].get(q[1:], ()))[:3] or "nothing of that name in the project"}')
                for t in at.get(w[5][1:], ()):
                    if plain(t.split(' [')[0]) == w[5][0][2] or w[5][0][2] in t.split(' [')[0]:
                        say(f'        {t}')
                kept.setdefault(q, (i, title, w))
            had, was = now, place
            yield
        m.p.stdin.close()
        fresh = Home(FRESH[v], repo)
        for t, change, before in plan:
            for f in change:
                (fresh.path / f).parent.mkdir(parents=True, exist_ok=True)
                (fresh.path / f).write_text((h.path / f).read_text())
        fresh.up()
        fresh.settle(1500, 15)
        there, _, right = wrong_ones(fresh, facts[number])
        stay = {q: w for q, w in kept.items() if q in had}
        say(f'END {v}: with a certain mark appeared {len(kept)} wrong rows at {len({w[0] for w in kept.values()})} of {number} saves; still there after the last save {len(stay)}, of these in a new index of the same files as well {sum(q in there for q in stay)}; the new index has {right} right, {len(there)} wrong, the saved one {len(had)} wrong; of those still there v0.64.14 has {sum(q in last_one[OLD][0] for q in stay)} as well')
        for q, (i, t, w) in sorted(stay.items(), key=str)[:60]:
            say(f'   STAYS {v} since save {i}: {q[2]}: {q[3][:120]}   -> {w[4].split("/", 1)[-1]} ({w[1]}, {w[2]}); in a new index: {"the same" if q in there else "not there"}')
        fresh.stop()
        h.stop()
        yield
    plan_taken = set()
    both = [one(OLD), one(NEW)]
    for _ in range(number + 2):
        for x in both:
            next(x)
    say(f'RESULT {what} is complete')


def six(repo):
    """the six places after the saves of the large check, after a further save of the same file, of another file, after a restart and after index_repository"""
    facts, plan, chosen = {}, [], {}
    names = ['function 1', 'type', 'method 1', 'method 2']
    steps = [s for s in STEPS if s[1] in names and s[2] != 'add']

    def one(v):
        nonlocal chosen
        h, kept, had = Home(v, repo), {}, {}
        for k, z in (('maintenance.auto', 'false'), ('gc.auto', '0')):
            subprocess.run(['git', 'config', k, z], cwd=h.path, check=True)
        h.up()
        h.settle(1500, 15)
        m = Mcp(h)

        def look(title):
            places = set()
            for f, t in SIX.items():
                x = rows((h.path / f).read_text())
                for l, s in enumerate(x, 1):
                    if no_again(t) in no_again(s):
                        places |= {(f, l)} if not t.startswith('func') else {(f, l + 5), (f, l + 21)}
            places = {p for p in places if p[1] <= len(rows((h.path / p[0]).read_text()))}
            got = links_at(h, places, WORDS)
            for p in sorted(places):
                now = sorted(got.get(p, ['no link']))
                key = p[0], no_again(rows((h.path / p[0]).read_text())[p[1] - 1].strip()), sum(q < p for q in places if q[0] == p[0])
                if had.get(key) != now:
                    say(f'LOOK {v} | {title} | {p[0]}:{p[1]}: {key[1][:110]}')
                    for t in now:
                        say(f'        {t}')
                had[key] = now
            say(f'LOOK {v} | {title} | the other places as before')
        look('new index')
        if v == OLD:
            facts[0] = ask_compiler(h.path, W / 'six-0.json', h.env)
            chosen = choose(facts[0], repo)
            chosen.update({('owner', k): facts[0].decls[z]['o'] if z in facts[0].decls else '' for k, z in list(chosen.items())})
        yield
        n = 0
        for step in steps:
            if v == OLD:
                change = work_out(step, chosen, facts[n], h.path, kept)
                plan.append((step[0], change, {f: (h.path / f).read_text() if (h.path / f).exists() else None for f in change}))
            n += 1
            title, change, before = plan[n - 1]
            do(m, h.path, change, before, step[3])
            if v == OLD:
                facts[n] = ask_compiler(h.path, W / f'six-{n}.json', h.env)
            time.sleep(4)
            h.settle(600, 10)
            look(title)
            yield
        for title, some in (('a comment at the end of the files with the calls', sorted(SIX)), ('a comment at the end of matchers.go, errors.go and vars.go', TARGETS)):
            for f in some:
                p = h.path / f
                p.write_text(p.read_text().rstrip('\n') + '\n\n// saved once more\n')
            time.sleep(4)
            h.settle(600, 10)
            look(title)
        rc, out, err = h.run('call', 'index_repository', '--json', json.dumps({'path': str(h.path)}), '--index', str(h.path), timeout=1200)
        h.settle(1500, 15)
        look(f'index_repository (rc {rc})')
        h.stop()
        yield
    both = [one(OLD), one(NEW)]
    for _ in range(len(steps) + 2):
        for x in both:
            next(x)
    say('RESULT the six places are complete')


FIRST_FIX = 'before the fix'
FOLDER[FIRST_FIX], BINARY[FIRST_FIX], NAME[FIRST_FIX], NAME[NEW] = 'bas', 'base', 'before the fix', 'with the fix'
SAVES = [('a comment at the end of serve.go', 'web/serve.go', lambda t: t + '\n// saved\n', 'disk'),
         ('a line in the body of Serve', 'web/serve.go', lambda t: t.replace('func Serve(err error) error {\n', 'func Serve(err error) error {\n\t_ = 1\n'), 'tool'),
         ('a new function above Count', 'web/serve.go', lambda t: t.replace('// Count is called', '// Zero is new.\nfunc Zero() int {\n\treturn 0\n}\n\n// Count is called'), 'disk'),
         ('Count renamed, with its user', 'web/serve.go web/twice.go', lambda t: t.replace('Count', 'CountAll'), 'disk'),
         ('a line in the body of errs.Error', 'errs/errs.go', lambda t: t.replace('error {\n', 'error {\n\t_ = 1\n'), 'tool'),
         ('a comment at the end of serve.go once more', 'web/serve.go', lambda t: t + '\n// saved again\n', 'tool'),
         ('the package call in Serve removed', 'web/serve.go', lambda t: t.replace('\treturn errs.Error(500, err)\n}\n\n// OneLine', '\treturn nil\n}\n\n// OneLine'), 'tool'),
         ('Other calls the other package', 'web/serve.go', lambda t: t.replace('errs.Error(7', 'more.Error(7'), 'tool'),
         ('only the import line of log changes', 'web/serve.go', lambda t: t.replace('log "example.org/shop/oldlog"', 'log "example.org/shop/newlog"'), 'disk'),
         ('Turn calls the package instead', 'web/serve.go', lambda t: t.replace('return errors.New(err.Error())\n}\n\n// Count', 'return errs.Error(4, err)\n}\n\n// Count').replace('return errors.New(err.Error())\n}\n\n// Zero', 'return errs.Error(4, err)\n}\n\n// Zero'), 'disk'),
         ('the package call in Gone removed, and its import', 'web/gone.go', lambda t: t.replace('import "example.org/shop/errs"\n\n', '').replace('\t_ = errs.Error(9, err)\n', ''), 'disk'),
         ('a last comment', 'web/serve.go web/gone.go', lambda t: t + '\n// saved at last\n', 'disk')]


def shop(repo):
    facts, plan, table = {}, [], {}

    def one(v):
        h = Home(v, repo)
        h.up()
        h.settle(600, 12)
        m = Mcp(h)

        def look(n, title):
            if v == OLD:
                facts[n] = ask_compiler(h.path, W / f'shop-{n}.json', h.env)
            c = Causes(h)
            links = of_store(c, facts[n])
            say(f'AT {repo} | {title} | {v}')
            for f in ('web/serve.go', 'web/gone.go'):
                places = {(f, l) for l, t in enumerate(rows((h.path / f).read_text()), 1) if re.search(r'\.(Error|Get|Send|Info|Validate)\b', t)}
                got = links_at(h, places, {'Error', 'Get', 'Send', 'Info', 'Validate'})
                for p in sorted(places):
                    say(f'   {p[0]}:{p[1]}: {rows((h.path / f).read_text())[p[1] - 1].strip()}')
                    for t in sorted(got.get(p, ['no link'])):
                        say(f'        {t}')
            wrong = sorted(f'{z[1]}:{z[2]} -> {x[4].split("/", 1)[-1]} ({x[1]}, {x[2]})' for z, x in links.items() if x[0] == WRONG)
            sure = [w for w in wrong if w.rsplit(', ', 1)[1].rstrip(')') in CERTAIN]
            lost = sorted(f'{f}:{l} {k[2]}' for (f, l), some in facts[n].at.items() for k in some if k[2] in ('Error', 'Get', 'Send', 'Info', 'Validate') and (k, f, l) not in links and k in facts[n].decls)
            table.setdefault(title, {})[v] = (len(wrong), len(sure), len(lost))
            say(f'   WRONG {len(wrong)}, with a certain mark {len(sure)}: {wrong}; calls of the project without their link: {lost}')
        look(0, 'new index')
        yield
        for n, (title, files, change, how) in enumerate(SAVES, 1):
            if v == OLD:
                before = {f: (h.path / f).read_text() for f in files.split()}
                plan.append(({f: change(t) for f, t in before.items()}, before))
                check(all(plan[-1][0][f] != t for f, t in before.items()), f'save {n} changes its files')
            do(m, h.path, *plan[n - 1], how)
            time.sleep(4)
            h.settle(300, 7)
            look(n, title)
            yield
        rc, out, err = h.run('call', 'index_repository', '--json', json.dumps({'path': str(h.path)}), '--index', str(h.path), timeout=600)
        h.settle(300, 12)
        look(n, f'index_repository (rc {rc})')
        h.stop()
        yield
    both = [one(OLD), one(FIRST_FIX), one(NEW)]
    for _ in range(len(SAVES) + 2):
        for x in both:
            next(x)
    for title, t in table.items():
        say(f'SUM {repo} | {title}: ' + ' | '.join(f'{NAME[v]}: {a} wrong, {b} with a certain mark, {c} calls without their link' for v, (a, b, c) in t.items()))


if __name__ == '__main__':
    signal.signal(signal.SIGALRM, out_of_time)
    signal.alarm(max(60, int(float(os.environ['UP_END']) - time.time())))
    try:
        for p in sys.argv[1:]:
            shop(p)
    except OutOfTime:
        check(False, 'out of time')
    say('RESULT', f'BAD {len(BAD)} checks failed' if BAD else 'the end is reached')
    sys.exit(bool(BAD))
END

step "the program that asks the Go type checker"
mkdir -p facts-of-go && cat > facts-of-go/main.go <<'END'
// Command facts writes what the Go type checker knows about the packages of a folder: every declaration, and for every name in the source which declaration it means.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

type decl struct {
	File      string   `json:"f"`
	Line      int      `json:"l"`
	Col       int      `json:"c"`
	Name      string   `json:"n"`
	Kind      string   `json:"k"`
	Owner     string   `json:"o"`
	From      int      `json:"from"`
	To        int      `json:"to"`
	Grouped   bool     `json:"g"`
	Interface bool     `json:"i"`
	Struct    bool     `json:"s"`
	Imports   []string `json:"u"`
}

type use struct {
	File     string
	Line     int
	Col      int
	DeclFile string
	DeclLine int
	Name     string
	Kind     string
}

func main() {
	root, err := filepath.EvalSymlinks(os.Args[1])
	if err != nil {
		panic(err)
	}
	pkgs, err := packages.Load(&packages.Config{Dir: root, Tests: true, Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
		packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports}, "./...")
	if err != nil {
		panic(err)
	}
	inside := func(file string) (string, bool) {
		rel, err := filepath.Rel(root, file)
		return filepath.ToSlash(rel), file != "" && err == nil && !strings.HasPrefix(rel, "..") && !strings.HasPrefix(rel, "vendor"+string(filepath.Separator))
	}
	decls, uses, files := map[string]decl{}, map[use]bool{}, map[string]bool{}
	known, open := map[string]bool{}, map[string]bool{}
	problems := []string{}
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			problems = append(problems, e.Error())
		}
		info := pkg.TypesInfo
		if info == nil {
			continue
		}
		place := func(pos token.Pos) (string, int, int, bool) {
			p := pkg.Fset.Position(pos)
			rel, ok := inside(p.Filename)
			return rel, p.Line, p.Column, ok
		}
		scoped := func(o types.Object) bool { return o.Pkg() != nil && o.Parent() == o.Pkg().Scope() }
		// kind says what a name means; empty for everything that is no declaration of the project's surface.
		kind := func(o types.Object) (types.Object, string) {
			switch o := o.(type) {
			case *types.Func:
				f := o.Origin()
				if s, ok := f.Type().(*types.Signature); ok && s.Recv() != nil {
					return f, "method"
				}
				return f, "func"
			case *types.Var:
				v := o.Origin()
				if v.IsField() {
					return v, "field"
				}
				if scoped(v) {
					return v, "var"
				}
			case *types.Const:
				if scoped(o) {
					return o, "const"
				}
			case *types.TypeName:
				if scoped(o) {
					return o, "type"
				}
			}
			return nil, ""
		}
		add := func(id *ast.Ident, owner string, from, to token.Pos, d decl) {
			o, k := kind(info.Defs[id])
			if k == "" || id.Name == "_" {
				return
			}
			f, l, c, ok := place(o.Pos())
			if !ok {
				return
			}
			d.File, d.Line, d.Col, d.Name, d.Kind, d.Owner = f, l, c, id.Name, k, owner
			d.From, d.To = pkg.Fset.Position(from).Line, pkg.Fset.Position(to).Line
			decls[fmt.Sprintf("%s:%d:%d", f, l, c)] = d
		}
		for _, file := range pkg.Syntax {
			name, _, _, ok := place(file.Package)
			if !ok {
				continue
			}
			files[name] = true
			for _, d := range file.Decls {
				switch d := d.(type) {
				case *ast.FuncDecl:
					from, owner := d.Pos(), ""
					if d.Doc != nil {
						from = d.Doc.Pos()
					}
					if d.Recv != nil && len(d.Recv.List) == 1 {
						ast.Inspect(d.Recv.List[0].Type, func(n ast.Node) bool {
							if id, ok := n.(*ast.Ident); ok && owner == "" {
								owner = id.Name
							}
							return owner == ""
						})
					}
					add(d.Name, owner, from, d.End(), decl{})
				case *ast.GenDecl:
					for _, s := range d.Specs {
						from, to := s.Pos(), s.End()
						if !d.Lparen.IsValid() {
							from, to = d.Pos(), d.End()
							if d.Doc != nil {
								from = d.Doc.Pos()
							}
						}
						switch s := s.(type) {
						case *ast.ValueSpec:
							for _, id := range s.Names {
								add(id, "", from, to, decl{Grouped: d.Lparen.IsValid()})
							}
						case *ast.TypeSpec:
							imports := map[string]bool{}
							ast.Inspect(s, func(n ast.Node) bool {
								if id, ok := n.(*ast.Ident); ok {
									if p, ok := info.Uses[id].(*types.PkgName); ok {
										imports[p.Name()+" "+p.Imported().Path()] = true
									}
								}
								return true
							})
							list := []string{}
							for i := range imports {
								list = append(list, i)
							}
							sort.Strings(list)
							_, isStruct := s.Type.(*ast.StructType)
							add(s.Name, "", from, to, decl{Grouped: d.Lparen.IsValid(), Struct: isStruct && s.TypeParams == nil, Imports: list})
							ast.Inspect(s.Type, func(n ast.Node) bool {
								var fields *ast.FieldList
								switch n := n.(type) {
								case *ast.StructType:
									fields = n.Fields
								case *ast.InterfaceType:
									fields = n.Methods
								default:
									return true
								}
								_, isInterface := n.(*ast.InterfaceType)
								for _, f := range fields.List {
									for _, id := range f.Names {
										add(id, s.Name.Name, f.Pos(), f.End(), decl{Interface: isInterface})
									}
									if len(f.Names) == 0 && !isInterface {
										t := f.Type
										if x, ok := t.(*ast.StarExpr); ok {
											t = x.X
										}
										if x, ok := t.(*ast.SelectorExpr); ok {
											t = x.Sel
										}
										if id, ok := t.(*ast.Ident); ok {
											add(id, s.Name.Name, f.Pos(), f.End(), decl{})
										}
									}
								}
								return true
							})
						}
					}
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok || id.Name == "_" {
					return true
				}
				f, l, c, _ := place(id.Pos())
				at := fmt.Sprintf("%s:%d:%s", f, l, id.Name)
				o, used := info.Uses[id]
				if _, defined := info.Defs[id]; !used && !defined {
					open[at] = true
					return true
				}
				known[at] = true
				if !used {
					return true
				}
				if o, k := kind(o); k != "" {
					if df, dl, _, ok := place(o.Pos()); ok {
						uses[use{f, l, c, df, dl, o.Name(), k}] = true
					}
				}
				return true
			})
		}
	}
	out := struct {
		Files    []string `json:"files"`
		Decls    []decl   `json:"decls"`
		Uses     [][]any  `json:"uses"`
		Open     []string `json:"open"`
		Problems []string `json:"problems"`
	}{Files: []string{}, Decls: []decl{}, Uses: [][]any{}, Open: []string{}, Problems: problems}
	for f := range files {
		out.Files = append(out.Files, f)
	}
	for _, d := range decls {
		out.Decls = append(out.Decls, d)
	}
	for u := range uses {
		out.Uses = append(out.Uses, []any{u.File, u.Line, u.Col, u.DeclFile, u.DeclLine, u.Name, u.Kind})
	}
	for o := range open {
		if !known[o] {
			out.Open = append(out.Open, o)
		}
	}
	sort.Strings(out.Files)
	sort.Strings(out.Open)
	sort.Slice(out.Decls, func(i, j int) bool {
		a, b := out.Decls[i], out.Decls[j]
		return a.File < b.File || a.File == b.File && (a.Line < b.Line || a.Line == b.Line && a.Col < b.Col)
	})
	f, err := os.Create(os.Args[2])
	if err != nil {
		panic(err)
	}
	if err := json.NewEncoder(f).Encode(out); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
	fmt.Printf("%d Go files, %d declarations, %d uses, %d names left open, %d problems\n", len(out.Files), len(out.Decls), len(out.Uses), len(out.Open), len(problems))
}
END
go vet ./facts-of-go && go build -o $U/bin/facts ./facts-of-go || fail "the program for the type checker does not compile"
rm -rf facts-of-go
for p in $PROJECTS; do   # a made-up project of four packages; in "with" two of its own types have a method Error as well
  d=$U/src/$p; mkdir -p $d/errs $d/store $d/go-mail $d/web $d/more $d/oldlog $d/newlog $d/config
  git init -q -b main $d && git -C $d config maintenance.auto false && git -C $d config gc.auto 0
  printf 'module example.org/shop\n\ngo 1.24\n' > $d/go.mod
  cat > $d/errs/errs.go <<'GO'
// Package errs makes the errors of the shop.
package errs

import "fmt"

// Error is the error for a status code.
func Error(code int, err error) error {
	return fmt.Errorf("%d: %w", code, err)
}
GO
  [ $p = without ] || cat > $d/errs/failure.go <<'GO'
package errs

// Failure is an error of its own.
type Failure struct{ Code int }

func (f Failure) Error() string { return "failure" }
GO
  [ $p = without ] || cat > $d/store/missing.go <<'GO'
package store

// Missing is a second error of the project, as most projects have.
type Missing struct{ Name string }

func (m *Missing) Error() string { return "missing" }
GO
  cat > $d/more/more.go <<'GO'
// Package more makes other errors.
package more

// Error keeps the error.
func Error(code int, err error) error { return err }
GO
  cat > $d/oldlog/log.go <<'GO'
// Package oldlog is replaced by newlog.
package oldlog

// Info says something.
func Info() {}
GO
  cat > $d/newlog/log.go <<'GO'
// Package newlog replaces oldlog.
package newlog

// Info says something.
func Info() {}
GO
  cat > $d/config/config.go <<'GO'
// Package config holds the settings.
package config

// Config is one setting.
type Config struct{ Name string }

// Validate checks it.
func (c *Config) Validate() error { return nil }
GO
  cat > $d/store/store.go <<'GO'
// Package store keeps values.
package store

// Get returns a value.
func Get(key string) string { return key }
GO
  cat > $d/go-mail/mail.go <<'GO'
// Package mail has another name than its folder.
package mail

// Send sends a text.
func Send(text string) int { return len(text) }
GO
  cat > $d/web/serve.go <<'GO'
// Package web answers requests.
package web

import (
	"errors"
	"net/http"
	"strings"

	"example.org/shop/config"
	"example.org/shop/errs"
	"example.org/shop/go-mail"
	"example.org/shop/more"
	log "example.org/shop/oldlog"
	"example.org/shop/store"
)

// Serve has both calls on lines of their own.
func Serve(err error) error {
	if strings.Contains(err.Error(), "canceled") {
		return nil
	}
	return errs.Error(500, err)
}

// OneLine has both calls in one line.
func OneLine(err error) error {
	return errs.Error(500, errors.New(err.Error()))
}

// Header asks a header and the store.
func Header(h http.Header) string {
	name := h.Get("name")
	return store.Get(name)
}

// Mail calls a package that has another name than its folder.
func Mail(text string) int {
	return mail.Send(text)
}

// Value hands the function on.
func Value() { run(errs.Error) }

func run(f func(int, error) error) {}

// Other changes to another package.
func Other(err error) error {
	return errs.Error(7, err)
}

// More has the calls of two packages.
func More(err error) error {
	_ = more.Error(8, err)
	return errs.Error(8, errors.New(err.Error()))
}

// Log keeps its lines when the import changes.
func Log() { log.Info() }

// Valid has a parameter with the name of a package.
func Valid(config *config.Config) error {
	return config.Validate()
}

// Turn changes from the one form to the other.
func Turn(err error) error {
	return errors.New(err.Error())
}

// Count is called by another file.
func Count() int {
	return 1
}
GO
  cat > $d/web/gone.go <<'GO'
package web

import "example.org/shop/errs"

// Gone loses the call of the package, and the import with it.
func Gone(err error) string {
	_ = errs.Error(9, err)
	return err.Error()
}
GO
  printf 'package web\n\n// Twice calls Count.\nfunc Twice() int {\n\treturn 2 * Count()\n}\n' > $d/web/twice.go
  (cd $d && gofmt -l . && go build ./... && go vet ./...) || fail "the made-up project $p does not compile"
  git -C $d add -A && git -C $d -c user.name=check -c user.email=check@example.invalid commit -qm "a shop" || fail "no commit in $p"
done
step "the questions"
python3 -I $U/ask.py $PROJECTS
