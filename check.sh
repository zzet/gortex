#!/bin/bash
# Which kind of question in a linked worktree of a C++ project starts work of the daemon that never ends? v0.64.14 first (the new version is built meanwhile), then the version
# below this branch's own commit. The kinds of the question check are asked one after the other; the processor time is noted after each. After a kind that starts it, the daemon
# is started again. At the end the questions of the first such kind are asked one by one. Part 2: does it depend on a changed header that is written in C++? One file is changed
# at a time, and one question about the effects of a change is asked: a source file, a header, the header put back; the same in the main checkout, and in a project in plain C.
set -uo pipefail
PLAN=("kinds" "headers")   # the project of each machine
BASE=96f40d0dfdebcbf55f1d92342a4e06420215e1b2
fail() { echo "RESULT BAD $1"; exit 1; }
step() { echo "== $(date '+%T') $*"; }
echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors"
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
export UPW=$U UP_OLD=base UP_GOBIN UP_REPO; UP_GOBIN=$(dirname "$(command -v go)"); UP_REPO=$PWD
mkdir -p $U/bin/new $U/bin/base $U/bin/v0.64.14 $U/dl
export UP_NEW; UP_NEW=$(git rev-parse 'HEAD^'); export UP_BASE=$BASE; echo "commit under test: $(git log -1 --format='%H %s' "$UP_NEW" | cut -c1-130)"
step "build the new version, beside the rest"
(git worktree add -q --detach $U/src-new "$UP_NEW" && cd $U/src-new && nice -n 10 go build -trimpath -ldflags "-s -w -X main.version=0.64.15" -o $U/bin/new/building ./cmd/gortex/ && mv $U/bin/new/building $U/bin/new/gortex) >$U/build.txt 2>&1 || touch $U/bin/new/failed &
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o $U/dl/$f "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || fail "no download of v0.64.14"; done
(cd $U/dl && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || fail "wrong checksum"
tar -xzf $U/dl/gortex_linux_amd64.tar.gz -C $U/dl && cp "$(find $U/dl -type f -name gortex | head -1)" $U/bin/v0.64.14/gortex || fail "no program in the file"
echo "language servers in the search path: $(PATH=$UP_GOBIN:/usr/local/bin:/usr/bin:/bin; for s in gopls clangd tsserver typescript-language-server pyright; do command -v $s; done | tr '\n' ' ')."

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
        rc, out, err = self.run('daemon', 'start', '--detach', '--log-level', 'debug', timeout=900)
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
CALLERS = ('redis',)   # usages and callers have a check of their own; here they are only the control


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
            project(repo)
        except OutOfTime:
            check(False, f'{repo}: stopped after {allowed / 60:.0f} minutes, no verdict for this project; the next ones follow')
            subprocess.run(['pkill', '-f', 'gortex daemon'])
        except (Exception, SystemExit):
            traceback.print_exc()
            check(False, f'{repo}: stopped by an error')
            subprocess.run(['pkill', '-f', 'gortex daemon'])
        finally:
            signal.alarm(0)
        for v in (OLD, NEW, AGAIN, MODEL, LITTLE):
            shutil.rmtree(W / f'{FOLDER.get(v, v[:3])}-{repo}', ignore_errors=True)
    say('\nRESULT', f'BAD {len(BAD)} checks failed' if BAD else 'all good', '(every difference is in a PAIR, FIELD or STORE line)' if PAIR else '(the findings are in ANSWERS, SEARCH, CAUSE and UNUSED, not in this line)')
    sys.exit(bool(BAD))
END
cat > $U/rest.py <<'END'
import sys
sys.path.insert(0, __import__("os").environ["UPW"])
import ask as Q
import collections, json, os, pathlib, re, shutil, signal, subprocess, sys, time, traceback, urllib.request
P, W, HZ, BEGIN = pathlib.Path, pathlib.Path(os.environ['UPW']), os.sysconf('SC_CLK_TCK'), time.time()
ADDR = {'sds': ('antirez/sds', '5347739b1581fcba74fd5cab1fc21d2aef317d71'), 'redis': ('redis/redis', '048c952b2e2625af56ed152431a18556804a322d'), 'fmt': ('fmtlib/fmt', '208219daff58f2a7438f6931cc2ddc358acf33ef')}
BUSY, HOLD, LOOK, FIRST = .25, 45, 300, 75   # at rest: 45 s with less than a quarter of a processor in every 5 s; looked at for 300 s; first profile after 75 s
BAD, TABLE, CHANGED = [], [], []


def say(*a):
    print(*a, flush=True)


def gits(*a, cwd):
    return subprocess.run(['git', *a], cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


def stat(f):
    """own time, time of its programs that have ended, parent, name"""
    t = P(f).read_text()
    x = t.rsplit(')', 1)[1].split()
    return (int(x[11]) + int(x[12])) / HZ, (int(x[13]) + int(x[14])) / HZ, int(x[1]), t[t.index('(') + 1:t.rindex(')')]


class Watched(Q.Home):
    def __init__(self, v, repo, n):
        super().__init__(v, repo)
        self.port = 6100 + n
        self.env['GORTEX_DAEMON_PPROF_ADDR'] = f'127.0.0.1:{self.port}'

    def times(self):
        """processor time: the daemon itself, its programs that have ended, each program that still runs"""
        own, ended, _, _ = stat(f'/proc/{self.pid}/stat')
        kids, live, todo = collections.defaultdict(list), {}, [self.pid]
        for p in P('/proc').iterdir():
            if p.name.isdigit():
                try:
                    s = stat(p / 'stat')
                    kids[s[2]].append((int(p.name), s))
                except (OSError, ValueError, IndexError):
                    pass
        while todo:
            for k, s in kids.get(todo.pop(), ()):
                live[f'{s[3]} {k}'] = s[0] + s[1]
                todo.append(k)
        return own, ended, live

    def threads(self):
        out = {}
        for p in P(f'/proc/{self.pid}/task').iterdir():
            try:
                out[p.name] = stat(p / 'stat')[0]
            except (OSError, ValueError, IndexError):
                pass
        return out

    def log(self, start=0):
        files = sorted(self.home.rglob('daemon*.log'), key=lambda f: f.stat().st_mtime)
        if not files:
            return 0, []
        with open(files[-1], 'rb') as x:
            x.seek(start)
            return x.tell() + files[-1].stat().st_size - start, x.read().decode(errors='replace').splitlines()

    def memory(self):
        t = P(f'/proc/{self.pid}/status').read_text()
        return int(re.search(r'VmRSS:\s+(\d+)', t)[1]) // 1024

    def via(self):
        """how many links two passes of the resolver have made"""
        try:
            c = self.store()
            try:
                return c.execute(f"SELECT count(*), sum(instr(CAST(meta AS BLOB), CAST('fn-pointer-dispatch' AS BLOB)) > 0), sum(instr(CAST(meta AS BLOB), CAST('macro_expansion' AS BLOB)) > 0) FROM {self.links} WHERE 1 = 1{self.main['edges']}").fetchone()
            finally:
                c.close()
        except Exception as e:
            return repr(e)[:120]

    def poll(self):
        """what the question check looks at while it waits"""
        self.run('daemon', 'status', '--format', 'json'), self.run('repos', '--json')
        try:
            self.views()
        except Exception as e:
            return repr(e)[:120]


def profile(h, what, seconds=20):
    """threads, the largest functions with their callers, and what the goroutines do"""
    a = h.threads()
    raw = urllib.request.urlopen(f'http://127.0.0.1:{h.port}/debug/pprof/profile?seconds={seconds}', timeout=seconds + 40).read()
    b = h.threads()
    say(f'THREADS {what} | {len(b)} threads, processor seconds of the busiest in {seconds} s: ' + ' '.join(f'{x:.1f}' for x in sorted((b[k] - a.get(k, 0) for k in b), reverse=True)[:10]))
    f = h.d / 'tmp/cpu'
    f.write_bytes(raw)
    for title, args, n in (('largest functions', ['-top', '-flat', '-nodecount=10'], 18), ('with everything they call', ['-top', '-cum', '-nodecount=60'], 66), ('callers and callees', ['-tree', '-cum', '-nodecount=30'], 130)):
        r = subprocess.run(['go', 'tool', 'pprof', *args, str(f)], capture_output=True, text=True, env={**os.environ, 'HOME': str(W)})
        lines = (r.stdout or r.stderr).splitlines()
        say(f'PROFILE {what} | {title}')
        say('\n'.join('   ' + l[:165] for l in lines[:n]))
        if len(lines) < 5:
            raise RuntimeError('the profile is empty')
    stacks = urllib.request.urlopen(f'http://127.0.0.1:{h.port}/debug/pprof/goroutine?debug=1', timeout=60).read().decode(errors='replace').split('\n\n')
    ours = [(s.split(' @', 1)[0].split()[-1], re.findall(r'gortex/(?:internal|cmd)/([^\s+]+)\+', s)) for s in stacks if s.split(' @', 1)[0].split()]
    ours = [(n, f) for n, f in ours if any(re.match(r'(indexer|resolver|semantic|graph)', x) for x in f)]
    say(f'GOROUTINES {what} | {len(stacks)} different, {len(ours)} of them in the index')
    for n, f in ours[:25]:
        say(f'   {n} x ' + ' < '.join(f[:8])[:400])


def message(l):
    try:
        j = json.loads(l)
        return str(j.get('msg', ''))[:110]
    except ValueError:
        l = re.sub(r'\x1b\[[\d;]*m', '', l)
        l = re.sub(r'^\S*\d\d:\d\d:\d\d\S*\s+', '', l).split('{')[0]
        return re.sub(r'\d+', '#', l).strip()[:110]


def cycle(names):
    """first and last line of one round of what repeats: between the last two lines with the rarest message that came at least three times"""
    many = [m for m, n in collections.Counter(names).items() if n >= 3]
    if not many:
        return None
    m = min(many, key=lambda m: (names.count(m), names.index(m)))
    at = [i for i, x in enumerate(names) if x == m]
    return at[-2], at[-1]


def logs(h, what, start, minutes):
    _, lines = h.log(start)
    names = [message(l) for l in lines]
    say(f'LOG {what} | {len(lines)} lines in {minutes:.1f} minutes, each message with its count per minute:')
    for m, n in collections.Counter(names).most_common(45):
        say(f'   {n / minutes:7.1f}  {m}')
    for f in CHANGED:
        c = collections.Counter(m for m, l in zip(names, lines) if f in l)
        say(f'FILE {what} | {f}: named in {sum(c.values())} lines: {dict(c.most_common(8))}')
    z = cycle(names)
    if z:
        say(f'CYCLE {what} | {z[1] - z[0]} lines from "{names[z[0]]}" to the same message again')
        for l in lines[z[0]:min(z[1] + 1, z[0] + 110)]:
            say('   ' + l.replace(str(h.d), '')[:420])
    else:
        say(f'CYCLE {what} | nothing came three times; the last lines:')
        for l in lines[-40:]:
            say('   ' + l.replace(str(h.d), '')[:420])


def user(h, what):
    """how a busy daemon treats a user: ordinary questions; then nobody asks anything for a while"""
    m = Q.Mcp(h)
    for name in {'redis': ('dictAdd', 'zmalloc', 'createClient'), 'fmt': ('vformat_to', 'format_to', 'write_int')}[h.repo]:
        t = time.time()
        why, o = m.question('search', 'symbols', query=name, limit=10)
        ids = [d.get('id') for d in (o or {}).get('results', [])] if isinstance(o, dict) else []
        a = time.time() - t
        t = time.time()
        why2, o2 = m.question('relations', 'usages', target={'symbol': ids[0]}, limit=0) if ids else ('not asked', None)
        say(f'USER {what} | search {name}: {len(ids)} results in {a * 1000:.0f} ms {why or ""}; usages of {ids[0] if ids else None}: {(o2 or {}).get("total_edges") if isinstance(o2, dict) else None} in {(time.time() - t) * 1000:.0f} ms {why2 or ""}')
    for kind in ('clusters', 'dead_code'):
        t = time.time()
        why, o = m.question('analyze', kind)
        say(f'USER {what} | analyze {kind}: {why or len(json.dumps(o))} in {time.time() - t:.1f} s')
    m.p.stdin.close()
    a, t = h.times(), time.time()
    time.sleep(40)
    b = h.times()
    say(f'ALONE {what} | nobody asks for 40 s: {(b[0] - a[0]) / (time.time() - t):.2f} processors, memory {h.memory()} MiB')


def look(h, what, limit=LOOK, deep=True, poll=True):
    """watch without asking anything; returns seconds until rest, or None"""
    what = f'{h.repo} {h.v}, {what}'
    start, _ = h.log()
    t0, calm, last, was, rows, busiest, done = time.time(), None, h.times(), time.time(), [], collections.Counter(), 0
    begin, ram = last, [h.memory()]
    while time.time() - t0 < limit:
        if deep and done < 3 and not calm and time.time() - t0 > FIRST + 60 * done:
            done += 1
            try:
                profile(h, f'{what}, {done} of 3, {time.time() - t0:.0f} s after the change')
            except Exception as e:
                BAD.append('profile')
                say('RESULT BAD no profile:', repr(e)[:300])
        for _ in range(2):
            time.sleep(2.5)
            if poll:
                h.poll()
        ram.append(h.memory())
        now, t = h.times(), time.time()
        for k in now[2]:
            busiest[k.split()[0]] += max(0, now[2][k] - last[2].get(k, 0))
        used = (now[0] - last[0] + now[1] - last[1] + sum(max(0, now[2][k] - last[2].get(k, 0)) for k in now[2])) / (t - was)
        rows.append(used)
        last, was = now, t
        calm = None if used > BUSY else calm or t
        if calm and t - calm >= HOLD:
            break
    quiet = bool(calm) and was - calm >= HOLD
    rest = max(0, round(calm - t0 - 5)) if quiet else None
    say(f'BUSY {what} | ' + (f'at rest after {rest} s' if quiet else f'NOT at rest after {limit} s') + ' | processors in use, one value for each look: ' + ' '.join(f'{x:.1f}' for x in rows) +
        f' | processor seconds: the daemon itself {last[0] - begin[0]:.0f}, programs that have ended {last[1] - begin[1]:.0f}, still running {dict((k, round(x)) for k, x in busiest.most_common(4))} | memory in MiB, every 30 s: {' '.join(map(str, ram[::6]))}, last {ram[-1]}')
    if deep:
        TABLE.append(f'REST {what}: ' + (f'{rest} s' if quiet else f'no rest within {limit} s'))
        logs(h, what, start, (time.time() - t0) / 60)
        rc, out, _ = h.run('daemon', 'status')
        if not quiet:
            user(h, what)
        say(f'STATUS {what}\n' + '\n'.join('   ' + l[:170] for l in out.splitlines()[:30]))
    return rest


def self_test():
    assert message('{"level":"info","msg":"indexer: a file","path":"x"}') == 'indexer: a file', 'json line'
    assert message('2026-12-24T10:00:00.123Z\tINFO\tindexer: a file\t{"path": "x"}') == 'INFO\tindexer: a file', message('2026-12-24T10:00:00.123Z\tINFO\tindexer: a file\t{"path": "x"}')
    assert cycle(['s', 'a', 'b', 'b', 'a', 'b', 'b', 'a', 'b', 'e']) == (4, 7), 'one round'
    assert cycle(['s', 'a']) is None, 'no round'
    assert stat('/proc/self/stat')[2] == os.getppid(), 'the parent of a process'


def dry_run(h):
    """every step of the evaluation once, on a daemon that has just begun its first index; if one fails, the run ends here instead of after half an hour"""
    CHANGED.append('server.c' if h.repo == 'redis' else 'format.h')
    start = 0
    profile(h, 'DRY RUN', seconds=3)
    if not h.log()[1]:
        raise RuntimeError('no log of the daemon found')
    logs(h, 'DRY RUN', start, 1)
    CHANGED.clear()
    say('RESULT ok  dry run of the evaluation')


WHOLE = ('dead_code', 'clusters', 'suggest_boundaries', 'health_score', 'architecture', 'hotspots', 'bottlenecks', 'connectivity_health', 'surprises', 'impact')   # about the whole project


def whole(h):
    m = Q.Mcp(h)
    for i in range(60):   # a real answer first
        why, o = m.question('search', 'symbols', query='main', limit=10)
        if not why and (o or {}).get('results'):
            break
        time.sleep(1)
    for domain, op in [('analyze', k) for k in WHOLE] + [('explore', 'outline')]:
        t = time.time()
        why, o = m.question(domain, op)
        say(f'ASKED {h.repo} {h.v} | {domain} {op}: {why or str(len(json.dumps(o))) + " characters"} in {time.time() - t:.1f} s')
    m.p.stdin.close()


def everything(h, files, far, tree):
    """all questions of the question check up to the branch switch, in its order"""
    repo, plan = h.repo, Q.draw(h, files)
    for stage, path in ((Q.MAIN, h.path), (Q.TREE, tree)):
        if stage == Q.TREE:
            Q.Home.rows(h)
            gits('worktree', 'add', '-q', '--detach', str(tree), far, cwd=h.path)
        some = plan if stage == Q.MAIN else {k: q[::2] if k != 'census' else [] for k, q in plan.items()}
        m, r, t, raw = Q.Mcp(h, path), Q.Reader(repo, path), time.time(), {}
        for _ in range(120):
            why, o = m.question('search', 'symbols', query=some['symbols'][0]['name'], limit=10)
            if o and r.ids(o):
                break
            time.sleep(2)
        if stage == Q.TREE:
            look(h, 'a new linked worktree', 180, deep=False)
        out, ms = Q.ask_all(m, r, some, raw=raw)
        if stage == Q.MAIN:
            Q.ask_all(m, r, some, again=True, raw={})
        say(f'ASKED {repo} {h.v} | {stage}: {len(raw)} questions in {time.time() - t:.0f} s, by kind: {dict(collections.Counter(k[0] for k in out))}, refused {sum(z[0] is not None for z in out.values())}')
        m.p.stdin.close()


WATCH = 25   # contract work in a worktree begins after 5 s without a question


def busy(h, seconds):
    """processors in use over the last ten seconds of a wait"""
    time.sleep(max(0, seconds - 10))
    a, t = h.times(), time.time()
    time.sleep(10)
    b = h.times()
    return (b[0] - a[0] + b[1] - a[1] + sum(max(0, b[2][k] - a[2].get(k, 0)) for k in b[2])) / (time.time() - t)


def calm(h, limit=90):
    t = time.time()
    while time.time() - t < limit:
        if busy(h, 10) < BUSY:
            return True
    return False


def talk(h, start, what, seconds):
    """what the log says, and what about contracts"""
    _, lines = h.log(start)
    names = collections.Counter(message(l) for l in lines)
    say(f'SAID {what} | {len(lines)} lines in {seconds:.0f} s: {dict(names.most_common(14))}')
    for l in [l for l in lines if re.search('contract', l, re.I)][-6:]:
        say('   ' + l.replace(str(h.d), '')[:500])


def parts(plan):
    """the same questions as in the question check, split by kind"""
    for kind in Q.KINDS:
        yield kind, {**plan, 'tests': [], 'texts': []}
    yield 'test targets', {**plan, 'symbols': [], 'texts': []}
    yield 'text', {**plan, 'symbols': [], 'tests': []}


def ask(h, m, r, kind, plan):
    """only the questions of one kind; returns how many"""
    all_kinds, real = dict(Q.KINDS), m.question
    if kind in all_kinds:
        Q.KINDS.clear()
        Q.KINDS[kind] = all_kinds[kind]
    def question(domain, op, *a, **k):   # these two come at the end of every round of the question check; asked by themselves below
        if (domain, op) in (('analyze', 'dead_code'), ('explore', 'outline')) and not k.get('target') and not any(a):
            return 'not asked now', None
        return real(domain, op, *a, **k)
    m.question = question
    try:
        out, _ = Q.ask_all(m, r, plan)
        return sum(1 for z in out.values() if z[0] != 'not asked now'), sum(z[0] not in (None, 'not asked now') for z in out.values())
    finally:
        m.question = real
        Q.KINDS.clear()
        Q.KINDS.update(all_kinds)


def project(repo):
    slug, sha = ADDR[repo]
    src = W / 'src' / repo
    src.mkdir(parents=True)
    gits('init', '-q', '-b', 'main', cwd=src), gits('fetch', '-q', '--depth', '40', f'https://github.com/{slug}', sha, cwd=src), gits('checkout', '-q', '-B', 'main', 'FETCH_HEAD', cwd=src)
    far, files = gits('rev-parse', 'HEAD~15', cwd=src), {}
    for f in gits('ls-files', cwd=src).splitlines():
        try:
            if (src / f).is_file() and (src / f).stat().st_size < 3_000_000:
                files[f] = (src / f).read_text().split('\n')
        except (UnicodeDecodeError, OSError):
            pass
    for n, v in enumerate(('v0.64.14', 'new'), 1):
        h, end = None, BEGIN + (11 if n == 1 else 21) * 60
        say(f'== {time.strftime("%T")} {repo} {v}')
        try:
            while v == 'new' and not (W / 'bin/new/gortex').exists():
                if (W / 'bin/new/failed').exists() or time.time() - BEGIN > 1500:
                    raise RuntimeError('the build failed: ' + (W / 'build.txt').read_text()[-600:])
                time.sleep(2)
            h = Watched(v, repo, n)
            h.up()
            say(f'STEP {repo} {v} | first index: at rest {calm(h)}')
            plan, tree = Q.draw(h, files), h.d / 'wt' / repo
            gits('worktree', 'add', '-q', '--detach', str(tree), far, cwd=h.path)
            some = {k: q[::2] if k != 'census' else [] for k, q in plan.items()}
            def session(path):
                m = Q.Mcp(h, path)
                for _ in range(90):
                    why, o = m.question('search', 'symbols', query=some['symbols'][0]['name'], limit=10)
                    if o and (o.get('results') or o.get('symbols')):
                        return m, Q.Reader(repo, path)
                    time.sleep(2)
                raise RuntimeError(f'no answer from {path.name}: {why}')
            m, r = session(tree)
            say(f'STEP {repo} {v} | worktree, one search asked: at rest {calm(h)}')
            todo, starts = list(parts(some)) + [('dead code', None), ('overview', None)], []
            for kind, plan_ in todo:
                if time.time() > end - 60:
                    say(f'KIND {repo} {v} | {kind}: not asked, no time left')
                    continue
                start, t0 = h.log()[0], time.time()
                if plan_ is None:
                    why, _ = m.question(*(('analyze', 'dead_code') if kind == 'dead code' else ('explore', 'outline')))
                    asked = 1, int(bool(why))
                else:
                    asked = ask(h, m, r, kind, plan_)
                took = time.time() - t0
                used = busy(h, WATCH)
                again = busy(h, 20) if used >= BUSY else 0
                on = used >= BUSY and again >= BUSY
                say(f'KIND {repo} {v} | {kind}: {asked[0]} questions, {asked[1]} refused, {took:.1f} s; afterwards {used:.2f} processors' + (f', 20 s later {again:.2f}' if used >= BUSY else '') + (' STARTS IT' if on else ''))
                if not on:
                    continue
                starts.append(kind)
                talk(h, start, kind, time.time() - t0)
                if len(starts) == 1:
                    mark, t1 = h.log()[0], time.time()
                    time.sleep(30)
                    talk(h, mark, f'{kind}, 30 s of the busy daemon alone', time.time() - t1)
                m.p.stdin.close()   # a restart ends it; then the other kinds
                Q.Home.stop(h)
                h.up(track=False)
                m, r = session(tree)
                say(f'STEP {repo} {v} | restarted: at rest {calm(h)}')
            say(f'RESULT {repo} {v} | started by: {starts or "none of the kinds"}')
            if starts and time.time() < end - 60:   # one question at a time of the first of these kinds
                kind = starts[0]
                for s in some['symbols'][:20]:
                    if kind not in Q.KINDS or time.time() > end - 40:
                        break
                    asked = ask(h, m, r, kind, {**some, 'symbols': [s], 'tests': [], 'texts': []})
                    used = busy(h, 17)
                    say(f'ONE {repo} {v} | {kind} {s["id"]} ({s["file"]}), refused {asked[1]}: {used:.2f} processors')
                    if used >= BUSY and busy(h, 15) >= BUSY:
                        say(f'RESULT {repo} {v} | the first question that starts it: {kind} of {s["id"]}')
                        break
            m.p.stdin.close()
        except (Exception, SystemExit):
            traceback.print_exc()
            BAD.append(v)
            say(f'RESULT BAD {repo} {v}: stopped by an error')
        finally:
            if h and h.pid:
                Q.Home.stop(h)
            if h:
                shutil.rmtree(h.d, ignore_errors=True)


CXX = ('::', 'namespace ', 'template<', 'template <')   # what makes a header C++ for the parser


def fetch(repo):
    """the source of a project, and its files as lines"""
    slug, sha = ADDR[repo]
    src = W / 'src' / repo
    if not src.exists():
        src.mkdir(parents=True)
        gits('init', '-q', '-b', 'main', cwd=src), gits('fetch', '-q', '--depth', '40', f'https://github.com/{slug}', sha, cwd=src), gits('checkout', '-q', '-B', 'main', 'FETCH_HEAD', cwd=src)
    files = {}
    for f in gits('ls-files', cwd=src).splitlines():
        try:
            if (src / f).is_file() and (src / f).stat().st_size < 3_000_000:
                files[f] = (src / f).read_text().split('\n')
        except (UnicodeDecodeError, OSError):
            pass
    return files


def step(h, m, what, symbol, path, f=None, undo=False, rounds=2):
    """change one file by a comment line, or put it back; ask for the effects of a change of one symbol; look whether the work ends"""
    if undo:
        gits('checkout', '-q', '--', f, cwd=path)
    elif f:
        with open(path / f, 'a') as x:
            x.write('// one more line\n')
    time.sleep(4 if f else 0)
    start, t0 = h.log()[0], time.time()
    for i in range(rounds):
        why, o = m.question('change', 'impact', {'symbol': symbol}, limit=20000)
        c = (o or {}).get('contract_analysis')
        used = busy(h, WATCH)
        say(f'STEP {h.repo} {h.v} | {what}, question {i + 1}: {why or "answered"}; {used:.2f} processors from 15 to 25 s later; contract_analysis {json.dumps(c, sort_keys=True)[:700]}')
    on = used >= BUSY and busy(h, 30) >= BUSY
    say(f'RESULT {h.repo} {h.v} | {what}: ' + ('NEVER ENDS' if on else 'comes to rest'))
    if on:
        talk(h, start, what, time.time() - t0)
    return on


def headers():
    n = 0
    for v in ('v0.64.14', 'new'):
        while v == 'new' and not (W / 'bin/new/gortex').exists():
            if (W / 'bin/new/failed').exists() or time.time() - BEGIN > 1500:
                BAD.append('build')
                return say('RESULT BAD the build failed: ' + (W / 'build.txt').read_text()[-600:])
            time.sleep(2)
        for repo, code, header in (('fmt', 'src/os.cc', 'include/fmt/format.h'), ('sds', 'sds.c', 'sds.h')):
            if repo == 'sds' and v != 'new':
                continue
            h, n = None, n + 1
            say(f'== {time.strftime("%T")} {repo} {v}')
            try:
                files = fetch(repo)
                say(f'HEADERS {repo}: ' + ', '.join(f'{f} {"C++" if any(c in l for l in t for c in CXX) else "C"}' for f, t in files.items() if f.endswith('.h'))[:600])
                h = Watched(v, repo, n)
                h.up()
                say(f'STEP {repo} {v} | first index: at rest {calm(h)}')
                symbol = next(s['id'] for s in Q.draw(h, files)['symbols'] if s['kind'] == 'function')
                tree = h.d / 'wt' / repo
                gits('worktree', 'add', '-q', '--detach', str(tree), 'HEAD', cwd=h.path)
                m = Q.Mcp(h, tree)
                for _ in range(90):
                    why, o = m.question('search', 'symbols', query=symbol.split('::')[-1], limit=10)
                    if o and (o.get('results') or o.get('symbols')):
                        break
                    time.sleep(2)
                step(h, m, 'worktree without a change', symbol, tree)
                step(h, m, f'worktree, {code} changed', symbol, tree, code)
                step(h, m, f'worktree, {header} changed too', symbol, tree, header)
                step(h, m, f'worktree, {header} put back', symbol, tree, header, undo=True)
                m.p.stdin.close()
                m = Q.Mcp(h, h.path)
                step(h, m, f'main checkout, {header} changed', symbol, h.path, header, rounds=3)
                m.p.stdin.close()
            except (Exception, SystemExit):
                traceback.print_exc()
                BAD.append(v)
                say(f'RESULT BAD {repo} {v}: stopped by an error')
            finally:
                if h and h.pid:
                    Q.Home.stop(h)
                if h:
                    shutil.rmtree(h.d, ignore_errors=True)


if __name__ == '__main__':
    self_test()
    project('fmt') if sys.argv[1] == 'kinds' else headers()
    say('\nRESULT', f'BAD {len(BAD)} errors' if BAD else 'complete, the answer is in the lines KIND and STEP')
    sys.exit(bool(BAD))
END
step "the look"
python3 -I $U/rest.py ${PLAN[$((${PART:-1} - 1))]}
