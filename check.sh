#!/bin/bash
# How many nodes share a name in real projects, and how many links do fields and methods have? A save that adds a field looks up
# no field whose name, type name or New function name is on more than 2,048 nodes of the repository, and reads at most 4,096 links.
# Prints for every project the names of Go fields, methods and types above the limit, and the most common ones below it.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
fail() { echo "RESULT BAD $1"; exit 1; }
grep -q 'maxAddedFieldNodes = 2_048' internal/indexer/member_links.go || fail "the limit is not in there"
U=/mnt/up
[ "$(df --output=avail / | tail -1)" -gt "$(df --output=avail /mnt 2>/dev/null | tail -1 || echo 0)" ] && U=/up
sudo mkdir -p $U && sudo chown "$(id -u)" $U || fail "no work folder"
mkdir -p $U/src $U/bin
CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" go build -trimpath -o $U/bin/gortex ./cmd/gortex/ || fail "it doesn't compile"
git clone -q . $U/src/gortex && git -C $U/src/gortex checkout -q "$(git rev-parse HEAD^)" || fail "no copy of this repository"
git clone -q --depth 1 -b v3.17.0 https://github.com/prometheus/prometheus $U/src/prometheus || fail "no prometheus"
git clone -q --depth 1 -b v0.173.1 https://github.com/gohugoio/hugo $U/src/hugo || fail "no hugo"
git clone -q --depth 1 https://github.com/kubernetes/kubernetes $U/src/kubernetes || echo "no kubernetes"
cat > $U/names.py <<'END'
import json, os, shutil, sqlite3, subprocess, sys, time
U = sys.argv[1]


def rows(path, sql, *a):
    c = sqlite3.connect(f'file:{path}?mode=ro', uri=True, timeout=20)
    for name, key in (('gortex_path_exact', str), ('gortex_path_folded', str.lower)):
        c.create_collation(name, lambda a, b, key=key: (key(a) > key(b)) - (key(a) < key(b)))
    try:
        return c.execute(sql, a).fetchall()
    finally:
        c.close()


def count(project, limit):
    home = f'{U}/home-{project}'
    shutil.rmtree(home, ignore_errors=True)
    os.makedirs(home + '/tmp')
    env = {'HOME': home, 'USER': 'user', 'LANG': 'C.UTF-8', 'TMPDIR': home + '/tmp', 'PATH': f'{U}/bin:' + os.environ['PATH'], 'SHELL': '/bin/bash', 'TERM': 'dumb'}
    run = lambda *c: subprocess.run(['gortex', *c], env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL, text=True, timeout=limit)
    from_ = time.time()
    print(project, 'start:', run('daemon', 'start', '--detach').stdout[-200:].strip().replace('\n', ' | '), flush=True)
    try:
        for _ in range(30):
            r = run('track', f'{U}/src/{project}')
            if not r.returncode:
                break
            time.sleep(5)
        else:
            print(f'RESULT BAD {project} is not indexed:', r.stdout[-400:])
            return False
        store, last, same = home + '/.gortex/store/store.sqlite', None, 0
        while same < 4 and time.time() < from_ + limit:   # the same number of rows four times in 40 s
            time.sleep(10)
            try:
                now = rows(store, 'SELECT view_gen, COUNT(*) FROM nodes GROUP BY view_gen ORDER BY 2 DESC')
            except sqlite3.Error as e:
                now = str(e)
            same, last = same + 1 if now == last and now and not isinstance(now, str) else 0, now
        if same < 4:
            print(f'RESULT BAD {project}: the index was not finished in time:', str(last)[:200])
            return False
        gen = last[0][0]
        files = rows(store, "SELECT COUNT(*) FROM nodes WHERE view_gen = ? AND kind = 'file' AND language = 'go'", gen)[0][0]
        print(f'PROJECT {project}: {last[0][1]} nodes, {files} Go files, indexed in {time.time() - from_:.0f} s; rows by generation: {last[:4]}')
        names = rows(store, """SELECT name, COUNT(*), SUM(kind = 'field' AND language = 'go'), SUM(kind = 'method' AND language = 'go'), SUM(kind = 'param'), SUM(kind = 'local'), SUM(kind IN ('type', 'interface') AND language = 'go')
            FROM nodes WHERE view_gen = ? AND name <> '' GROUP BY name ORDER BY 2 DESC""", gen)
        members = [n for n in names if n[2] or n[3] or n[6]]
        over = [n for n in members if n[1] > 2048]
        say = lambda n: f'{n[0]}: {n[1]} nodes ({n[2]} Go fields, {n[3]} Go methods, {n[6]} Go types, {n[4]} parameters, {n[5]} local variables)'
        fields = [n for n in members if n[2]]
        print(f'RESULT {project}: {len([n for n in over if n[2]])} of {len(fields)} Go field names and {len([n for n in over if n[3]])} of {len([n for n in members if n[3]])} Go method names and {len([n for n in over if n[6]])} of {len([n for n in members if n[6]])} Go type names are on more than 2,048 nodes; '
              f'{sum(n[2] for n in over)} of {sum(n[2] for n in fields)} Go fields have such a name')
        for n in over[:40]:
            print('  ABOVE', say(n))
        for n in [n for n in fields if n[1] <= 2048][:20]:
            print('  below', say(n))
        links = rows(store, """SELECT s.text, COUNT(*) AS n FROM edges e JOIN symbol_ids s ON s.key = e.to_key JOIN nodes t ON t.id = s.text AND t.view_gen = e.view_gen
            WHERE e.view_gen = ? AND t.kind IN ('field', 'method') AND t.language = 'go' GROUP BY e.to_key ORDER BY n DESC LIMIT 12""", gen)
        print(f'RESULT {project}: {len([n for n in links if n[1] > 4096])} Go fields or methods have more than 4,096 links (12 looked at)')
        for t, n in links:
            print(f'  {n} links: {t}')
        return True
    except Exception as e:
        print(f'RESULT BAD {project}: {str(e)[:400]}')
        return False
    finally:
        run('daemon', 'stop')
        sys.stdout.flush()


ok = [count(p, 1500 if p == 'kubernetes' else 900) for p in ('gortex', 'prometheus', 'hugo', 'kubernetes') if os.path.isdir(f'{U}/src/{p}')]
sys.exit(0 if all(ok) else 1)
END
python3 $U/names.py $U
