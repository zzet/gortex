#!/bin/bash
# A short repeat of two parts of the upgrade guide on a clean Linux machine, for the commit below this branch's own one:
# "HTTP requests need a token", and what a start says when the disk has too little room for the upgrade.
# v0.64.14 answers without a token; the new version answers 401, creates ~/.gortex/http-token with mode 0600, accepts its content,
# names the path in "gortex daemon status" and keeps /healthz open. Also: restart, a refused file, an own token, the installed service.
# Every check prints OK or BAD. The last line, RESULT GREEN or RESULT RED, decides.
set -uo pipefail
bad() { echo "RESULT RED: $1"; exit 1; }
export W=${UPW:-/mnt/repeat} PORT=${PORT:-7411} BIN=${BIN:-} GUIDE=${GUIDE:-}
if [ -z "$BIN" ]; then
  echo "PROCESSOR $(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1), $(nproc) processors, $(uname -r)"; go version
  sudo mkdir -p "$W" && sudo chown "$(id -u)" "$W" || bad "no work folder"
  BIN=$W/bin GUIDE=$W/guide.md; mkdir -p "$BIN/old" "$BIN/new" "$W/dl"
  NEW=$(git rev-parse 'HEAD^'); echo "commit under test: $NEW"
  git show "$NEW:cmd/gortex/http_helpers.go" | grep -q 'func loadOrCreateHTTPToken' || bad "the commit under test does not create a token file"
  git show "$NEW:docs/upgrade-v0.64.15.md" >"$GUIDE" || bad "no upgrade guide in the commit under test"
  FLAGS="-s -w -X main.version=0.64.15 -X main.commit=$(git rev-parse --short "$NEW") -X main.date=$(date -u +%FT%TZ)"
  CGO_ENABLED=1 go build -ldflags "$FLAGS" -o "$BIN/new/gortex" ./cmd/gortex/ 2>"$W/build.txt" || { tail -5 "$W/build.txt"; bad "the build failed"; }
  for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$W/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || bad "no download of v0.64.14"; done
  (cd "$W/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || bad "wrong checksum of v0.64.14"
  tar -xzf "$W/dl/gortex_linux_amd64.tar.gz" -C "$W/dl" && cp "$(find "$W/dl" -type f -name gortex | head -1)" "$BIN/old/gortex" || bad "no program in the file of v0.64.14"
  git clone -q https://github.com/pallets/click "$W/click" && git -C "$W/click" checkout -q 874ca2bc1c30d93a4ac6e36a15ed685eafe89097 || bad "no clone of click"
  echo "click $(git -C "$W/click" ls-files | wc -l) files"
fi
cat >"$W/check.py" <<'PY'
import json, os, pathlib, re, shutil, stat, subprocess, sys, time
W, BIN, PORT = pathlib.Path(os.environ['W']), pathlib.Path(os.environ['BIN']), os.environ['PORT']
URL, REPO = f'http://127.0.0.1:{PORT}', W / 'click'
HOME = W / 'home'
FILE = HOME / '.gortex/http-token'
SYS = '/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin'
good, wrong, secrets = [], [], set()


def hide(t):
    for s in secrets:
        t = t.replace(s, '<token>')
    return t


def check(name, ok, seen=''):
    (good if ok else wrong).append(name)
    print(('OK   ' if ok else 'BAD  ') + name, flush=True)
    if not ok:
        print('     seen: ' + hide(str(seen))[-900:].replace('\n', '\n     '), flush=True)


def sh(line, version='new', timeout=180, home=HOME, **more):
    env = {'HOME': str(home), 'USER': 'user', 'LANG': 'C.UTF-8', 'TERM': 'dumb', 'GORTEX_TELEMETRY': '0', 'PATH': f'{BIN / version}:{SYS}', **more}
    out = W / 'out.txt'   # a file, not a pipe: the daemon that a command leaves behind must not keep this waiting
    with open(out, 'wb') as f:
        try:
            rc = subprocess.run(['bash', '-c', line], cwd=REPO, env=env, stdin=subprocess.DEVNULL, stdout=f, stderr=f, timeout=timeout).returncode
        except subprocess.TimeoutExpired:
            rc = -9
    return rc, out.read_text(errors='replace')


def ask(path, token=None, body=None, url=URL, host=None):
    """the status and the text of one request"""
    line = ['curl', '-s', '-m', '20', '-w', '\n%{http_code}', url + path]
    if host:
        line += ['-H', f'Host: {host}:{PORT}']
    if token is not None:
        line += ['-H', f'Authorization: Bearer {token}']
    if body is not None:
        line += ['-H', 'Content-Type: application/json', '-H', 'Accept: application/json, text/event-stream', '--data-binary', json.dumps(body)]
    text, _, code = subprocess.run(line, capture_output=True, text=True).stdout.rpartition('\n')
    return int(code or 0), text


HELLO = {'jsonrpc': '2.0', 'id': 1, 'method': 'initialize', 'params': {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'check', 'version': '1'}}}


def wait(path, want, token=None, seconds=int(os.environ.get('SECONDS_TO_WAIT', 180)), url=URL):
    end, code = time.time() + seconds, None
    while time.time() < end:
        code, _ = ask(path, token, url=url)
        if code == want:
            return True
        time.sleep(.5)
    print(f'     {path} still answers {code} after {seconds} s', flush=True)
    return False


def token_of(path):
    t = path.read_text().strip() if path.is_file() else ''
    if t:
        secrets.add(t)
    return t


def closed(when, token=None):
    codes = {p: ask(p, token, b)[0] for p, b in (('/v1/health', None), ('/v1/tools', None), ('/mcp', HELLO))}
    check(f'{when}: /v1/health, /v1/tools and /mcp answer 401', set(codes.values()) == {401}, codes)


def opened(when, token):
    health, tools, mcp = ask('/v1/health', token), ask('/v1/tools', token), ask('/mcp', token, HELLO)
    check(f'{when}: /v1/health, /v1/tools and /mcp answer 200', (health[0], tools[0], mcp[0]) == (200, 200, 200) and 'serverInfo' in mcp[1], (health, tools[0], mcp))


def healthz(when):
    r = ask('/healthz')
    check(f'{when}: /healthz answers 200 without a token', r[0] == 200, r)


def main():
    HOME.mkdir(parents=True, exist_ok=True)
    print(sh('gortex version', 'old')[1].strip()[:80], '->', sh('gortex version')[1].strip()[:80], flush=True)

    r = sh(f'gortex daemon start --detach --http-addr 127.0.0.1:{PORT}', 'old')
    up = wait('/v1/health', 200)
    check('v0.64.14 answers /v1/health without a token', up, r)
    for _ in range(60):   # right after a start the command can be refused
        r = sh(f'gortex track {REPO}', 'old')
        if r[0] == 0:
            break
        time.sleep(1)
    check('v0.64.14 has no token file', r[0] == 0 and not FILE.exists(), r)
    sh('gortex daemon stop', 'old')
    time.sleep(2)
    little_space()

    r = sh(f'gortex daemon start --detach --http-addr 127.0.0.1:{PORT}')
    check('the new version starts after the upgrade', wait('/healthz', 200), r)
    token = token_of(FILE)
    mode = stat.S_IMODE(FILE.lstat().st_mode) if FILE.exists() else 0
    check('~/.gortex/http-token exists, is a plain file with mode 0600 and has 64 hex digits', mode == 0o600 and not FILE.is_symlink() and bool(re.fullmatch('[0-9a-f]{64}', token)), f'mode {mode:04o}, {len(token)} characters')
    closed('without a token')
    closed('with a wrong token', '0' * 64)
    opened('with the content of the file', token)
    healthz('running')
    for host in ('host.docker.internal', 'gateway.docker.internal'):
        codes = [ask('/v1/health', t, host=host)[0] for t in (None, token)] + [ask('/mcp', t, HELLO, host=host)[0] for t in (None, token)]
        check(f'as {host}: 401 without the token, 200 with it, no other setting', codes == [401, 200, 401, 200], codes)
    r = sh('gortex daemon status')
    check('gortex daemon status shows the path of the file, and not the token', f'(token in {FILE})' in r[1] and token not in r[1], r)
    guide = pathlib.Path(os.environ['GUIDE']).read_text()
    block = re.search(r'^## HTTP requests need a token$.*?```sh\n(.*?)```', guide, re.S | re.M)
    line = block[1].replace(':7411', f':{PORT}') if block else 'false'
    r = sh(line)
    check('the curl command of the guide works as printed', r[0] == 0 and '"status"' in r[1], r)
    r = sh('gortex repos')
    check('the repository is still there', 'click' in r[1], r)

    addr = {'GORTEX_DAEMON_HTTP_ADDR': f'127.0.0.1:{PORT}'}
    r = sh('gortex daemon restart', **addr)
    check('after a restart the same token works', wait('/v1/health', 200, token) and token_of(FILE) == token, r)

    FILE.chmod(0o644)
    r = sh('gortex daemon restart', **addr)
    wait('/healthz', 200)
    closed('the file is readable by others, with its token', token)
    healthz('the file is refused')
    r = sh('gortex daemon status')
    check('gortex daemon status says why the file was refused', '/mcp and /v1 refuse every request' in r[1] and 'accessible to other users' in re.sub(r'\s+', ' ', r[1]), r)
    FILE.unlink()
    r = sh('gortex daemon restart', **addr)
    wait('/healthz', 200)
    new = token_of(FILE)
    check('delete the file and restart: a new token', bool(new) and new != token, r)
    opened('with the new token', new)

    FILE.unlink(missing_ok=True)
    own = 'my-own-token-for-this-check'
    secrets.add(own)
    r = sh('gortex daemon restart', GORTEX_DAEMON_HTTP_TOKEN=own, **addr)
    wait('/healthz', 200)
    opened('with GORTEX_DAEMON_HTTP_TOKEN', own)
    closed('GORTEX_DAEMON_HTTP_TOKEN is set, without a token')
    check('GORTEX_DAEMON_HTTP_TOKEN creates no file', not FILE.exists())
    sh('gortex daemon stop')
    logs = [f for f in (HOME / '.gortex').rglob('*.log*') if f.is_file()]
    check('no token in the log of the daemon', bool(logs) and not any(s in f.read_text(errors='replace') for f in logs for s in secrets), logs)

    # --server only counts for the in-process server: allowed in the configuration and no daemon available
    cfg = HOME / '.gortex/config.yaml'
    kept = cfg.read_text() if cfg.is_file() else None
    cfg.write_text((kept or '') + '\nmcp:\n  allow_embedded: true\n')
    r = sh('gortex mcp --server --index "$PWD"', timeout=120, GORTEX_AUTOSTART='0')
    cfg.write_text(kept) if kept is not None else cfg.unlink()
    check('gortex mcp --server without a token stops and names --auth-token and GORTEX_SERVER_TOKEN', r[0] not in (0, -9) and '--auth-token' in r[1] and 'GORTEX_SERVER_TOKEN' in r[1], r)
    service()


def little_space():
    """the store of v0.64.14 on a small disk without room for the upgrade; afterwards the store is where it was"""
    if not shutil.which('fallocate'):
        print('NOT CHECKED: too little free space, no fallocate here')
        return
    store, aside, img = HOME / '.gortex/store', W / 'aside', W / 'disk.img'
    size = sum(f.stat().st_size for f in store.iterdir() if f.is_file())
    store.rename(aside)
    store.mkdir()
    run = lambda *c: subprocess.run([str(x) for x in c], check=True)
    run('truncate', '-s', 2 * size + (400 << 20), img)
    run('mkfs.ext4', '-q', '-F', '-m', '0', '-O', '^has_journal', img)
    run('sudo', 'mount', '-o', 'loop', img, store)
    try:
        run('sudo', 'chown', os.getuid(), store)
        run('cp', '-a', f'{aside}/.', store)
        free = os.statvfs(store)
        run('fallocate', '-l', free.f_bavail * free.f_frsize - (20 << 20), store / 'filler')
        reason, flat = 'not enough free disk space to upgrade the sqlite store schema', lambda t: re.sub(r'\s+', ' ', t)
        r = sh('gortex daemon start', timeout=60)
        check('too little free space: gortex daemon start stops, names the reason and leaves the store as it is', r[0] not in (0, -9) and reason in flat(r[1]) and 'the store was not modified' in flat(r[1]), r)
        log, said = HOME / '.gortex/cache/daemon.log', []
        for _ in range(10):
            log.unlink(missing_ok=True)   # what is in the log afterwards is from this start
            r = sh('gortex daemon start --detach', timeout=60)
            time.sleep(1)
            if r[0] not in (0, -9) and reason in flat(r[1]):
                said.append('names the reason')
                continue
            st = sh('gortex daemon status', timeout=60)
            told = r[0] == 0 and 'detached' in r[1] and st[0] and 'daemon not reachable' in st[1] and log.exists() and reason in log.read_text(errors='replace')
            said.append('detached; the status says "daemon not reachable", the log names the reason' if told else f'as in no text: {r} {st}')
        print('     ' + '; '.join(f'{said.count(x)} of 10: {x}' for x in sorted(set(said)))[:900], flush=True)
        check('too little free space: gortex daemon start --detach names the reason, or the status and the log do', not any(x.startswith('as in no text') for x in said), said)
    finally:
        sh('gortex daemon stop', timeout=60)
        time.sleep(1)
        if subprocess.run(['sudo', 'umount', str(store)]).returncode:
            run('sudo', 'umount', '-l', store)
        store.rmdir()
        aside.rename(store)
        img.unlink(missing_ok=True)


def service():
    """the installed service creates the file too; it has its address from the configuration"""
    if not shutil.which('systemctl'):
        print('NOT CHECKED: the installed service, no systemd here')
        return
    uid, real, url = os.getuid(), pathlib.Path(os.environ['HOME']), 'http://127.0.0.1:7412'
    subprocess.run(['sudo', 'loginctl', 'enable-linger', str(uid)], check=False)
    time.sleep(3)
    bus = {'XDG_RUNTIME_DIR': f'/run/user/{uid}', 'DBUS_SESSION_BUS_ADDRESS': f'unix:path=/run/user/{uid}/bus'}
    if 'Failed to connect' in sh('systemctl --user is-system-running', home=real, **bus)[1]:
        print('NOT CHECKED: the installed service, no systemd session here')
        return
    (real / '.gortex/cache').mkdir(parents=True, exist_ok=True)
    # the user manager of systemd has these from /etc/environment; the shell of a person has them as well
    bus.update({k: v for k, v in os.environ.items() if k.startswith('XDG_') and k != 'XDG_RUNTIME_DIR'})
    print('     shell: ' + str({k: v for k, v in bus.items() if k.startswith('XDG_')}))
    print('     systemd: ' + ' | '.join(l for l in sh('systemctl --user show-environment', home=real, **bus)[1].splitlines() if l.startswith(('XDG_', 'HOME='))))
    cfgdir = pathlib.Path(bus.get('XDG_CONFIG_HOME', '')) / 'gortex' if bus.get('XDG_CONFIG_HOME') else real / '.gortex'
    cfgdir.mkdir(parents=True, exist_ok=True)
    (cfgdir / 'config.yaml').write_text('daemon:\n  http_addr: 127.0.0.1:7412\n')
    print(f'     configuration in {cfgdir}')
    r = sh('gortex daemon install-service', home=real, **bus)
    up = wait('/healthz', 200, seconds=60, url=url)
    file = cfgdir / 'http-token'
    token = token_of(file)
    codes = ask('/v1/health', url=url)[0], ask('/v1/health', token, url=url)[0]
    check('the installed service creates the file with mode 0600; 401 without the token, 200 with it', up and bool(token) and stat.S_IMODE(file.lstat().st_mode) == 0o600 and codes == (401, 200), (r, codes))
    print('     config files: ' + str([str(f) for d in (real / '.gortex', real / '.config/gortex') if d.exists() for f in d.rglob('*') if f.is_file() and f.stat().st_size < 5000][:20]))
    print('     status: ' + hide(sh('systemctl --user --no-pager -n 15 status com.zzet.gortex.service; gortex daemon status', home=real, **bus)[1])[-2500:].replace('\n', '\n     '))
    for f in sorted((real / '.gortex/cache').glob('daemon*.log')):
        print(f'     {f.name}: ' + hide(f.read_text(errors='replace'))[:2500].replace('\n', '\n     '))
    sh('gortex daemon uninstall-service', home=real, **bus)


try:
    service()
except Exception as e:
    check('the check ran to its end', False, repr(e))
finally:
    for v in ('new', 'old'):
        sh('gortex daemon stop', v, timeout=60)
print(f'{len(good)} of {len(good) + len(wrong)} checks are good')
print('RESULT GREEN' if good and not wrong else 'RESULT RED: ' + '; '.join(wrong))
sys.exit(bool(wrong) or not good)
PY
python3 -I "$W/check.py"
