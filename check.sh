#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
if [[ "$RUNNER_OS" == Windows ]]; then
  root=/c/torn-lane-ordinary-3723
  executable=.exe
  python=python
  git config --global core.longpaths true
else
  root="$RUNNER_TEMP/relation-save-check"
  executable=
  python=python3
fi
mkdir "$root"
base=e1f63ca0a838efb87492e85659c3ad9c10ac4234
pin=351c7d1468a07ee26dfbd2f2d61b14c8e01d35c9
git fetch -q origin +refs/pull/3723/head:refs/remotes/pr/3723
test "$(git rev-parse refs/remotes/pr/3723)" = "$pin"
git worktree add -q --detach "$root/base" "$base"
git worktree add -q --detach "$root/pr" "$base"
git -C "$root/pr" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$root/pr" rev-parse HEAD^{tree})" = 58bcbbbb1a6a7196f5ef58ce780fcfac67323f3d
for side in base pr; do
  (cd "$root/$side" && go build -trimpath -buildvcs=false -o "$root/gortex-$side$executable" ./cmd/gortex/)
done
git -c core.autocrlf=false clone -q --depth 1 --branch v1.82.0 https://github.com/grpc/grpc-go "$root/source"
test "$(git -C "$root/source" rev-parse HEAD)" = bd239854f0ab7f1ee63457d47f7c1d2675e1f736
printf 'package grpc\n\nfunc communityGateTarget() {}\n' > "$root/source/community_relation_target.go"
printf 'package grpc\n\nfunc communityGateCaller0000() { communityGateTarget() }\n' > "$root/source/community_relation_caller.go"
printf 'watch:\n  enabled: true\n  paths: ["."]\n  debounce_ms: 150\n' > "$root/source/.gortex.yaml"
git -C "$root/source" add -- .gortex.yaml community_relation_target.go community_relation_caller.go
git -C "$root/source" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Add dedicated relation timing fixture'
printf '%s' 'from datetime import datetime, timedelta, timezone
from pathlib import Path
import json, math, os, queue, shutil, subprocess, sys, threading, time

class Mcp:
    def __init__(self, cwd, exe, scope, errors):
        self.err = open(errors / f'"'"'mcp-{time.monotonic_ns()}.err'"'"', '"'"'wb'"'"')
        self.p = subprocess.Popen([str(exe), '"'"'mcp'"'"', '"'"'--proxy'"'"'], cwd=cwd, env={**scope, '"'"'GORTEX_TOOLS'"'"': '"'"'facade-v1'"'"'}, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.err,
                                  encoding='"'"'utf-8'"'"', errors='"'"'replace'"'"', bufsize=1)
        self.n, self.got = 0, queue.Queue()
        threading.Thread(target=self.read, daemon=True).start()
        self.ask('"'"'initialize'"'"', {'"'"'protocolVersion'"'"': '"'"'2025-06-18'"'"', '"'"'capabilities'"'"': {}, '"'"'clientInfo'"'"': {'"'"'name'"'"': '"'"'gate-test'"'"', '"'"'version'"'"': '"'"'1.0'"'"'}})
        self.send({'"'"'jsonrpc'"'"': '"'"'2.0'"'"', '"'"'method'"'"': '"'"'notifications/initialized'"'"'})

    def read(self):
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if isinstance(m, dict) and '"'"'method'"'"' not in m:
                self.got.put(m)

    def send(self, o):
        self.p.stdin.write(json.dumps(o) + '"'"'\n'"'"')
        self.p.stdin.flush()

    def ask(self, method, params, timeout=90):
        self.n += 1
        self.send({'"'"'jsonrpc'"'"': '"'"'2.0'"'"', '"'"'id'"'"': self.n, '"'"'method'"'"': method, '"'"'params'"'"': params})
        end = time.time() + timeout
        while time.time() < end:
            try:
                m = self.got.get(timeout=1)
            except queue.Empty:
                if self.p.poll() is not None:
                    break
                continue
            if m.get('"'"'id'"'"') == self.n:
                return m
        return {'"'"'error'"'"': {'"'"'message'"'"': '"'"'no answer in time'"'"', '"'"'exit'"'"': self.p.poll()}}

    def tool(self, name, args, timeout=90, require_fresh_receipt=False):
        m = self.ask('"'"'tools/call'"'"', {'"'"'name'"'"': name, '"'"'arguments'"'"': args}, timeout)
        if '"'"'error'"'"' in m:
            return True, json.dumps(m['"'"'error'"'"'])
        r = m.get('"'"'result'"'"', {})
        t = '"'"'\n'"'"'.join(c.get('"'"'text'"'"', '"'"''"'"') for c in r.get('"'"'content'"'"', []) if c.get('"'"'type'"'"') == '"'"'text'"'"')
        if require_fresh_receipt and not r.get('"'"'isError'"'"'):
            parsed = r.get('"'"'structuredContent'"'"', {})
            if t:
                try:
                    parsed = json.loads(t)
                except ValueError:
                    pass
            fresh = r.get('"'"'_meta'"'"', {}).get('"'"'freshness'"'"', {}) or parsed.get('"'"'freshness'"'"', {})
            if fresh.get('"'"'fresh'"'"') is not True:
                return True, '"'"'freshness receipt not current: '"'"' + json.dumps(fresh)
        return bool(r.get('"'"'isError'"'"')), t or json.dumps(r.get('"'"'structuredContent'"'"', r))

    def close(self):
        try:
            self.p.stdin.close()
            self.p.wait(10)
        except Exception:
            self.p.kill()
        self.err.close()



ROOT = Path(sys.argv[1])
WIN = os.name == '"'"'nt'"'"'
EXT = '"'"'.exe'"'"' if WIN else '"'"''"'"'
SOURCE_PIN = '"'"'bd239854f0ab7f1ee63457d47f7c1d2675e1f736'"'"'
TARGET = '"'"'grpc/community_relation_target.go::communityGateTarget'"'"'
CALLER = '"'"'community_relation_caller.go'"'"'


def run(args, cwd, scope, timeout):
    p = subprocess.run(args, cwd=cwd, env=scope, text=True, capture_output=True, timeout=timeout, errors='"'"'replace'"'"')
    if p.returncode:
        raise RuntimeError(f'"'"'{args[1:3]} at {cwd.name}: {p.stdout[-800:]} {p.stderr[-800:]}'"'"')
    return p.stdout.strip()


def row(client, strict=False):
    options = {}
    if strict:
        deadline = (datetime.now(timezone.utc) + timedelta(seconds=8)).isoformat()
        options = dict(require_exact=True, require_fresh=True, freshness_scope='"'"'relations'"'"', wait_deadline=deadline)
    reply = client.ask('"'"'tools/call'"'"', {'"'"'name'"'"':'"'"'change'"'"','"'"'arguments'"'"':dict(operation='"'"'impact'"'"',target={'"'"'symbol'"'"':TARGET},options=options,output={'"'"'format'"'"':'"'"'json'"'"'})}, timeout=15)
    result = reply.get('"'"'result'"'"', {})
    if '"'"'error'"'"' in reply or result.get('"'"'isError'"'"'):
        return None, reply
    message = '"'"''"'"'.join(c.get('"'"'text'"'"', '"'"''"'"') for c in result.get('"'"'content'"'"', []))
    data = result.get('"'"'structuredContent'"'"') or json.loads(message)
    if strict:
        meta = result.get('"'"'_meta'"'"', {}).get('"'"'freshness'"'"', {})
        body = data.get('"'"'freshness'"'"', {})
        for receipt in (meta, body):
            assert all(receipt.get(k) == v for k,v in dict(exact=True,fresh=True,freshness_scope='"'"'relations'"'"').items()), receipt
    return data, reply


def valid(data, n):
    content = json.dumps(data)
    return data is not None and data.get('"'"'total_affected'"'"') == 1 and f'"'"'{CALLER}::communityGateCaller{n:04d}'"'"' in content


def await_caller(client, n, seconds=45):
    deadline = time.monotonic() + seconds
    data = None
    while time.monotonic() < deadline:
        data, _ = row(client)
        if valid(data, n):
            return
        time.sleep(0.005)
    raise AssertionError(f'"'"'caller {n} missing: {str(data)[:800]}'"'"')


def line(n):
    return f'"'"'func communityGateCaller{n:04d}() {{ communityGateTarget() }}'"'"'


def await_startup(exe, repo, scope):
    until = time.monotonic() + 900
    last, diag, saw_status = {}, '"'"''"'"', False
    while time.monotonic() < until:
        result = subprocess.run([exe, '"'"'daemon'"'"', '"'"'status'"'"', '"'"'--format=json'"'"'], cwd=repo, env=scope,
                                text=True, capture_output=True, timeout=60, errors='"'"'replace'"'"')
        if result.returncode == 0:
            try:
                last = json.loads(result.stdout[result.stdout.index('"'"'{'"'"'):])
            except (ValueError, json.JSONDecodeError):
                diag = result.stdout[:500]
            else:
                saw_status = True
                if last.get('"'"'ready'"'"') is True and last.get('"'"'enrichment_complete'"'"') is True:
                    print('"'"'READY FOR TIMING'"'"', {k:v for k,v in last.items() if k in ('"'"'ready'"'"','"'"'enrichment_complete'"'"') or k.startswith('"'"'watch'"'"')}, flush=True)
                    return
        else:
            fresh = (result.stderr or result.stdout).strip().splitlines()[:3]
            if str(fresh) != diag:
                diag = str(fresh)
                print('"'"'STARTUP STATUS'"'"', result.returncode, diag, flush=True)
            if '"'"'unknown flag'"'"' in diag or '"'"'invalid argument'"'"' in diag:
                raise RuntimeError(diag)
        time.sleep(3)
    raise AssertionError(f'"'"'no qualified startup; status_seen={saw_status} last={str(last)[:1800]} detail={diag}'"'"')


def timing(seq, side):
    dest=ROOT / f'"'"'sample-{seq}-{side}'"'"'
    dest.mkdir()
    repo=dest/'"'"'grpc'"'"'
    shutil.copytree(ROOT / '"'"'source'"'"', repo)
    conf=dest/'"'"'config'"'"'; conf.mkdir()
    config_dir=conf/'"'"'gortex'"'"'
    config_dir.mkdir()
    (config_dir/'"'"'config.yaml'"'"').write_text((repo/'"'"'.gortex.yaml'"'"').read_text())
    exe=ROOT / f'"'"'gortex-{side}{EXT}'"'"'
    scope={k:v for k,v in os.environ.items() if not k.upper().startswith(('"'"'GORTEX_'"'"','"'"'XDG_'"'"','"'"'GITHUB_'"'"','"'"'ACTIONS_'"'"','"'"'RUNNER_'"'"'))}
    scope.update({k:str(conf) for k in ('"'"'XDG_CONFIG_HOME'"'"','"'"'XDG_CACHE_HOME'"'"','"'"'XDG_DATA_HOME'"'"','"'"'XDG_RUNTIME_DIR'"'"','"'"'USERPROFILE'"'"','"'"'APPDATA'"'"','"'"'LOCALAPPDATA'"'"')})
    scope.update(GORTEX_DAEMON_PIDFILE=str(dest/'"'"'d.pid'"'"'),GORTEX_DAEMON_SOCKET=str(dest/'"'"'d.sock'"'"'),GORTEX_DAEMON_LOGFILE=str(dest/'"'"'daemon.log'"'"'),GORTEX_POTION_DOWNLOAD='"'"'0'"'"',PATH=str(ROOT)+os.pathsep+scope['"'"'PATH'"'"'])
    run([exe,'"'"'daemon'"'"','"'"'start'"'"','"'"'--detach'"'"'],repo,scope,120)
    client=None
    try:
        run([exe,'"'"'track'"'"','"'"'--loading-wait'"'"','"'"'15m'"'"',str(repo)],repo,scope,950)
        run([exe,'"'"'daemon'"'"','"'"'stop'"'"'],repo,scope,350)
        run([exe,'"'"'daemon'"'"','"'"'start'"'"','"'"'--detach'"'"'],repo,scope,350)
        await_startup(exe,repo,scope)
        client=Mcp(repo,exe,scope,dest)
        await_caller(client,0,45)
        pre, preflight = row(client,True)
        if side in ('"'"'base'"'"','"'"'pr'"'"'):
            cutoff = time.monotonic() + 120
            tries = 1
            while not valid(pre,0) and time.monotonic() < cutoff:
                diagnostic = str(preflight)
                if not any(code in diagnostic for code in ('"'"'required_capability_incomplete'"'"', '"'"'view_building'"'"')):
                    break
                if tries in (1, 4, 10, 20):
                    print('"'"'IMPACT PREFLIGHT PENDING'"'"',tries,diagnostic[:1300],flush=True)
                time.sleep(3)
                pre, preflight = row(client,True)
                tries += 1
            print('"'"'IMPACT CONTRACT PREFLIGHT'"'"', '"'"'qualified'"'"' if valid(pre,0) else '"'"'refused'"'"', '"'"'attempts'"'"',tries,flush=True)
            if not valid(pre,0):
                for args in (['"'"'daemon'"'"','"'"'status'"'"','"'"'--format'"'"','"'"'json'"'"'],['"'"'repos'"'"','"'"'families'"'"','"'"'--format'"'"','"'"'json'"'"']):
                    try:
                        payload=run([exe,*args],repo,scope,60)
                        print('"'"'REFUSAL DIAGNOSTIC'"'"',args,payload[:6000],flush=True)
                    except (RuntimeError, subprocess.TimeoutExpired) as exc:
                        print('"'"'DIAGNOSTIC ERROR'"'"',args,str(exc)[:700],flush=True)
                logfile=dest/'"'"'daemon.log'"'"'
                if logfile.exists():
                    tail=logfile.read_text(errors='"'"'replace'"'"').splitlines()[-100:]
                    signals=[line for line in tail if any(word in line.lower() for word in ('"'"'watch'"'"','"'"'barrier'"'"','"'"'proving'"'"','"'"'coverage'"'"','"'"'certificate'"'"','"'"'mutation'"'"'))]
                    print('"'"'REFUSAL WATCH SIGNALS'"'"', '"'"'\n'"'"'.join(signals[-15:])[:5000],flush=True)
            assert valid(pre,0), f'"'"'watched dedicated preflight: {str(preflight)[:1600]}'"'"'
        print('"'"'WATCHED DEDICATED'"'"',side,'"'"'strict readiness'"'"',pre is not None,flush=True)
        time.sleep(20)
        ack=[]; back=[]; elapsed=[]; strict=[]; previous_ack=[]; previous_back=[]
        for n in range(1,29):
            start=time.monotonic()
            counter_start=time.perf_counter_ns()
            err, body=client.tool('"'"'edit'"'"',{'"'"'operation'"'"':'"'"'file'"'"','"'"'target'"'"':{'"'"'file'"'"':str(repo/CALLER)},'"'"'match'"'"':line(n-1),'"'"'replacement'"'"':line(n)})
            if err: raise AssertionError(body[:800])
            counter_replied=time.perf_counter_ns()
            replied=time.monotonic()
            if n<=26:
                await_caller(client,n)
                if n>2:
                    counter_visible=time.perf_counter_ns()
                    ack.append((counter_replied-counter_start)/1e6)
                    back.append((counter_visible-counter_replied)/1e6)
                    elapsed.append((counter_visible-counter_start)/1e6)
                    previous_ack.append((replied-start)*1000)
                    previous_back.append((time.monotonic()-replied)*1000)
            else:
                data, receipt=row(client,True)
                if side in ('"'"'base'"'"','"'"'pr'"'"'):
                    assert valid(data,n), f'"'"'strict caller {n} not current: {str(receipt)[:800]}'"'"'
                    strict.append((time.perf_counter_ns()-counter_replied)/1e6)
                elif data is None:
                    print('"'"'baseline strict reply refused'"'"', str(receipt)[:550], flush=True)
                else:
                    assert valid(data,n), str(receipt)[:800]
        print('"'"'SAMPLES'"'"',seq,side,json.dumps(dict(ack=ack,back=back,elapsed=elapsed,strict=strict,previous_ack=previous_ack,previous_back=previous_back)),flush=True)
        return [sorted(a)[math.ceil(.95*len(a))-1] for a in (ack,back,elapsed)]
    finally:
        if client: client.close()
        run([exe,'"'"'daemon'"'"','"'"'stop'"'"'],repo,scope,350)


def clock_preflight():
    low, high = (time.get_clock_info(n) for n in ("monotonic","perf_counter"))
    ticks = [time.perf_counter_ns() for _ in range(20000)]
    positive = [b-a for a,b in zip(ticks,ticks[1:]) if b>a]
    print("CLOCKS",sys.version,low,high,"observed minimum ns",min(positive,default=None),flush=True)
    assert high.resolution <= .0001 and positive and min(positive) <= 100000, "clock below required resolution"


clock_preflight()
part=int(os.environ["PART"])
sides={1:("pr","base"),2:("base","pr"),3:("base","base")}[part]
results=[timing(i,side) for i,side in enumerate(sides)]
if part==3:
    low=[min(x,y) for x,y in zip(*results)]
    high=[max(x,y) for x,y in zip(*results)]
    passed=all(new <= max(old*1.10,old+10) for old,new in zip(low,high))
    print("CONTROL",sides,"ACK/readback-after-ACK/end-to-end p95",results,"PASS",passed,flush=True)
else:
    main,pr=dict(zip(sides,results))["base"],dict(zip(sides,results))["pr"]
    passed=all(new <= max(old*1.10,old+10) for old,new in zip(main,pr))
    print("PAIR",sides,"ACK/readback-after-ACK/end-to-end p95 main",main,"PR",pr,"PASS",passed,flush=True)
assert passed, "ordinary save threshold exceeded"

' >"$root/impact-timing.py"
if [[ "$RUNNER_OS" == Windows ]]; then
  root=$(cygpath -m "$root")
fi
"$python" -I "$root/impact-timing.py" "$root"
