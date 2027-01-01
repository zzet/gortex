#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
root="$RUNNER_TEMP/strict-probe"
mkdir -p "$root"
base=a3932c91ef162af746d79add4e4d28024e7fd89f
pins=(33c8d86e094da10a10caf5549927601aa623f5d8 c6e4339b622093aa9167c73c4ac68dddd454cbfd 316e6835ae485b826ecffceec63e48b14b2a9928)
git worktree add -q --detach "$root/pr" "$base"
for idx in 0 1 2; do
  n=$((3717+idx)); pin=${pins[$idx]}
  git fetch -q origin "+refs/pull/$n/head:refs/remotes/pr/$n"
  test "$(git rev-parse refs/remotes/pr/$n)" = "$pin"
  git -C "$root/pr" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
done
git -C "$root/pr" diff --check "$base" HEAD
(cd "$root/pr" && go build -trimpath -buildvcs=false -o "$root/gortex-pr" ./cmd/gortex/)
git -c core.autocrlf=false clone -q --depth 1 --branch v1.82.0 https://github.com/grpc/grpc-go "$root/grpc"
test "$(git -C "$root/grpc" rev-parse HEAD)" = bd239854f0ab7f1ee63457d47f7c1d2675e1f736
(cd "$root/grpc"
 printf 'package grpc\n\nfunc communityGateTarget() {}\n' >community_relation_target.go
 printf 'package grpc\n\nfunc communityGateCaller0000() { communityGateTarget() }\n' >community_relation_caller.go
 git add community_relation_target.go community_relation_caller.go
 git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Add strict relation test fixture'
)

cat > "$root/probe.py" <<'PY'
from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors):
        self.err = open(errors / f'mcp-{time.monotonic_ns()}.err', 'wb')
        self.p = subprocess.Popen([str(exe), 'mcp', '--proxy'], cwd=cwd, env={**scope, 'GORTEX_TOOLS': 'facade-v1'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
                                  encoding='utf-8', errors='replace', bufsize=1)
        self.n, self.got = 0, queue.Queue()
        threading.Thread(target=self.read, daemon=True).start()
        self.ask('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'gate-test', 'version': '1.0'}})
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if isinstance(m, dict) and 'method' not in m:
                self.got.put(m)

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '\n')
        self.p.stdin.flush()

    def ask(self, method, params, timeout=90):
        self.n += 1
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = self.got.get(timeout=1)
            except queue.Empty:
                if self.p.poll() is not None:
                    break
                continue
            if m.get('id') == self.n:
                return m
        return {'error': {'message': 'no answer in time', 'exit': self.p.poll()}}

    def tool(self, name, args, timeout=90, require_fresh_receipt=False):
        m = self.ask('tools/call', {'name': name, 'arguments': args}, timeout)
        if 'error' in m:
            return True, json.dumps(m['error'])
        r = m.get('result', {})
        t = '\n'.join(c.get('text', '') for c in r.get('content', []) if c.get('type') == 'text')
        if require_fresh_receipt and not r.get('isError'):
            parsed = r.get('structuredContent', {})
            if t:
                try:
                    parsed = json.loads(t)
                except ValueError:
                    pass
            fresh = r.get('_meta', {}).get('freshness', {}) or parsed.get('freshness', {})
            if fresh.get('fresh') is not True:
                return True, 'freshness receipt not current: ' + json.dumps(fresh)
        return bool(r.get('isError')), t or json.dumps(r.get('structuredContent', r))

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.close()



ROOT = Path(sys.argv[1])
WIN = os.name == 'nt'
EXT = '.exe' if WIN else ''
SOURCE_PIN = 'bd239854f0ab7f1ee63457d47f7c1d2675e1f736'
TARGET = 'grpc/community_relation_target.go::communityGateTarget'
CALLER = 'community_relation_caller.go'


def run(args, cwd, scope, timeout):
    p = subprocess.run(args, cwd=cwd, env=scope, text=True, capture_output=True, timeout=timeout, errors='replace')
    if p.returncode:
        raise RuntimeError(f'{args[1:3]} at {cwd.name}: {p.stdout[-800:]} {p.stderr[-800:]}')
    return p.stdout.strip()


def row(client, strict=False, view=None):
    options = {}
    if strict:
        deadline = (datetime.now(timezone.utc) + timedelta(seconds=8)).isoformat()
        options = dict(require_exact=True, require_fresh=True, freshness_scope='relations', wait_deadline=deadline)
    args=dict(operation='impact',target={'symbol':TARGET},options=options,output={'format':'json'})
    if view: args['view']=view
    reply=client.ask('tools/call',{'name':'change','arguments':args},timeout=15)
    result = reply.get('result', {})
    if 'error' in reply or result.get('isError'):
        return None, reply
    message = ''.join(c.get('text', '') for c in result.get('content', []))
    data = result.get('structuredContent') or json.loads(message)
    if strict:
        meta = result.get('_meta', {}).get('freshness', {})
        body = data.get('freshness', {})
        for receipt in (meta, body):
            assert all(receipt.get(k) == v for k,v in dict(exact=True,fresh=True,freshness_scope='relations').items()), receipt
    return data, reply


def valid(data, n):
    content = json.dumps(data)
    return data is not None and data.get('total_affected') == 1 and f'{CALLER}::communityGateCaller{n:04d}' in content


def await_caller(client, n, seconds=15):
    deadline = time.monotonic() + seconds
    data = None
    while time.monotonic() < deadline:
        data, _ = row(client)
        if valid(data, n):
            return
        time.sleep(0.005)
    raise AssertionError(f'caller {n} missing: {str(data)[:800]}')


def line(n):
    return f'func communityGateCaller{n:04d}() {{ communityGateTarget() }}'




repo=ROOT/'grpc'
conf=ROOT/'config'
profile=conf/'gortex'
profile.mkdir(parents=True)
watch='watch:\n  enabled: true\n  paths: ["."]\n  debounce_ms: 150\n'
(profile/'config.yaml').write_text(watch)
(repo/'.gortex.yaml').write_text(watch)
exe=ROOT/f'gortex-pr{EXT}'
scope={k:v for k,v in os.environ.items() if not k.upper().startswith(('GORTEX_','XDG_','GITHUB_','ACTIONS_','RUNNER_'))}
scope.update({k:str(conf) for k in ('XDG_CONFIG_HOME','XDG_CACHE_HOME','XDG_DATA_HOME','XDG_RUNTIME_DIR','USERPROFILE','APPDATA','LOCALAPPDATA')})
scope.update(GORTEX_DAEMON_PIDFILE=str(ROOT/'d.pid'),GORTEX_DAEMON_SOCKET=str(ROOT/'d.sock'),GORTEX_DAEMON_LOGFILE=str(ROOT/'daemon.log'),GORTEX_POTION_DOWNLOAD='0')

def cli(*args,timeout=60):
    return run([exe,*args],repo,scope,timeout)

def walk(obj):
    if isinstance(obj,dict):
        yield obj
        for v in obj.values(): yield from walk(v)
    elif isinstance(obj,list):
        for v in obj: yield from walk(v)

def data(text): return json.loads(text[text.index('{'):])

# The warm daemon is a disposable local process on the hosted runner.
def rpc(client, name, args):
    reply = client.ask('tools/call', {'name': name, 'arguments': args}, timeout=30)
    assert 'error' not in reply, reply
    return reply['result']


def payload(r):
    assert not r.get('isError'), r
    if r.get('structuredContent'):
        return r['structuredContent']
    return json.loads(''.join(i.get('text','') for i in r.get('content', [])))


def command(*args):
    return subprocess.run([exe, *args], cwd=repo, env=scope, text=True, capture_output=True, timeout=90)


def deadline():
    return (datetime.now(timezone.utc) + timedelta(seconds=20)).isoformat()


def scope_args():
    return dict(require_fresh=True, freshness_scope='relations', wait_deadline=deadline())


cli('daemon', 'start', '--detach', timeout=120)
client = None
try:
    cli('track', '--loading-wait', '5m', str(repo), timeout=360)
    cli('daemon', 'stop', timeout=180)
    cli('daemon', 'start', '--detach', timeout=120)
    client = Mcp(repo, exe, scope, ROOT)
    await_caller(client, 0, 60)

    for detail in ('schema', 'full_schema'):
        for op in ('impact', 'verify', 'guards'):
            schema = payload(rpc(client, 'capabilities', {'domain': 'change', 'operation': op, 'detail': detail}))
            options = schema['input_schema']['properties']['options']
            assert options['additionalProperties'] is False, options
            assert set((*scope_args(), 'require_exact')) <= options['properties'].keys(), options
    guide = command('guide', 'views')
    assert guide.returncode == 0 and 'relations.callers' in guide.stdout and 'strict_relation_fallback_reason' in guide.stdout, guide
    error = rpc(client, 'change', {'operation':'impact','target':{'symbol':'grpc/community_relation_target.go::DefinitelyMissing'},'options':{**scope_args(),'require_exact':True},'output':{'format':'json'}})
    text = json.dumps(error)
    assert 'change.impact' in text and 'freshness' in text, text
    initial, _ = row(client, True)
    assert valid(initial, 0), initial
    print('RESULT strict capability schemas, guide, public miss and actual guarded Go caller on watched CWD', flush=True)

    # Add a new declaration by the tool's normal disk-edit path, then read two
    # source ranges using one prefixed and one relative locator. A scoped answer
    # must either report its real pending state or contain both declarations.
    raw_edit = rpc(client, 'edit', {'operation':'file','target':{'file':str(repo/CALLER)}, 'match':line(0), 'replacement':line(1)})
    assert not raw_edit.get('isError'), raw_edit
    ranges = [{'file': 'grpc/community_relation_target.go', 'start_line': 3, 'end_line': 3}, {'file': CALLER, 'start_line': 3, 'end_line': 3}]
    contract = rpc(client,'change', {'operation':'contract','source':{'source':'ranges','ranges':ranges}, **scope_args(),'output':{'format':'json'}})
    answer = payload(contract)
    names = {r['name'] for r in answer.get('changed_symbols', [])}
    assert names == {'communityGateTarget', 'communityGateCaller0001'}, answer
    receipt = contract.get('_meta', {}).get('freshness', {})
    assert receipt.get('fresh') is True, (answer, receipt)
    verified = payload(rpc(client, 'change', {'operation':'verify','target':{'symbol':'community_relation_target.go::communityGateTarget'},**scope_args(),'output':{'format':'json'}}))
    assert verified.get('graph_freshness','fresh') == 'fresh' and (verified.get('freshness') or {}).get('fresh') is True, verified
    print('RESULT mixed absolute graph and checkout-relative ranges prove both current declarations, and relative verify is fresh', flush=True)

    cli_positive = command('call', 'change', '--require-fresh', '--arg', 'operation=impact', '--arg', 'target='+json.dumps({'symbol':TARGET}), '--arg', 'options='+json.dumps({**scope_args(),'require_exact':True}), '--arg', 'output={"format":"json"}')
    assert cli_positive.returncode == 0 and 'communityGateCaller0001' in cli_positive.stdout, cli_positive
    cli_bad = command('call', 'change', '--require-fresh', '--arg', 'operation=impact', '--arg', 'target='+json.dumps({'symbol':TARGET}), '--arg', 'options='+json.dumps({'require_exact':True,'wait_deadline':'bad-value'}))
    assert cli_bad.returncode not in (0,4) and 'wait_deadline' in cli_bad.stderr, cli_bad
    raw_status = data(cli('daemon', 'status', '--format', 'json'))
    assert raw_status.get('ready') is True, raw_status
    print('RESULT real ModeMCP command returns success with fresh result and an ordinary error for an invalid deadline', flush=True)
finally:
    if client:
        client.close()
    cli('daemon', 'stop', timeout=180)

PY
python3 -I "$root/probe.py" "$root"
