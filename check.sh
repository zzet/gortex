#!/bin/bash
# What does "find usages" cost when it also counts open reads and writes? The released v0.64.14 (V), the commit before the change (P) and the change (R). The same machine, the same project, alternating order.
# A quiet daemon, one reader, 200 calls for each of 13 symbols and of the four fields whose names have the most open reads and writes. Limits: a symbol 1.10 times or 2 ms more, a field 20 ms more. Parts 1 and 2 differ in the order.
set -uo pipefail
git config --global user.name check; git config --global user.email check@example.com
declare -A S=([V]=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 [P]=$(git rev-parse HEAD^^) [R]=$(git rev-parse HEAD^))
C=f6deccb4e3b6630b4b4c0eed709c719aa783c6c0
mkdir -p /tmp/bin /tmp/w; T=$SECONDS
for v in V P R; do
  git worktree add -q --detach /tmp/src-$v ${S[$v]} || { echo "RESULT BAD: no source $v"; exit 1; }
  (cd /tmp/src-$v && go build -o /tmp/bin/$v ./cmd/gortex) || { echo "RESULT BAD: build $v"; exit 1; }
  echo "built $v ${S[$v]} after $((SECONDS - T)) s"
  mkdir -p /tmp/w/$v; git clone -q --no-checkout . /tmp/w/$v/gortex && git -C /tmp/w/$v/gortex checkout -q --detach $C || { echo "RESULT BAD: clone $v"; exit 1; }
done
export REAL_MOD=$(go env GOMODCACHE) REAL_CACHE=$(go env GOCACHE)
(cd /tmp/w/V/gortex && go mod download) || echo "modules: not all downloaded"
nproc; free -m | sed -n 2p
cat > /tmp/run.py <<'PY'
import json,os,re,socket,subprocess,sys,time,random,sqlite3,math,multiprocessing,urllib.request
PART=int(os.environ.get('PART') or 1); T0=time.time()
def say(*a): print(f'{time.time()-T0:6.0f}',*a,flush=True)
def pct(x,q): x=sorted(x); return x[min(len(x)-1,max(0,math.ceil(q*len(x))-1))] if x else float('nan')
PORT={'V':6071,'P':6072,'R':6073}
FILE='gortex/internal/graph/stub.go'; REST=FILE+'::StubRest'
class Daemon:
    def __init__(self,v):
        self.v=v; self.root='/tmp/w/'+v; self.repo=self.root+'/gortex'; self.dir='/tmp/s'+v; self.sock=self.dir+'/d.sock'; self.p=None; self.n=0
        os.makedirs(self.dir,exist_ok=True)
        for d in ('home','cache','config','data','runtime','tmp'): os.makedirs(self.root+'/'+d,mode=0o700,exist_ok=True)
        open(self.root+'/config.yaml','w').write('{}\n')
        r=self.root
        self.env=dict({k:x for k,x in os.environ.items() if not k.startswith(('GORTEX_','XDG_'))},HOME=r+'/home',XDG_CONFIG_HOME=r+'/config',XDG_CACHE_HOME=r+'/cache',XDG_DATA_HOME=r+'/data',XDG_RUNTIME_DIR=r+'/runtime',TMPDIR=r+'/tmp',
            GOMODCACHE=os.environ['REAL_MOD'],GOCACHE=os.environ['REAL_CACHE'],GORTEX_DAEMON_SOCKET=self.sock,GORTEX_DAEMON_PIDFILE=r+'/daemon.pid',GORTEX_DAEMON_LOGFILE=r+'/daemon.log',GORTEX_DAEMON_PPROF_ADDR='127.0.0.1:%d'%PORT[v],GORTEX_TOOLS='facade-v1',GORTEX_TOOLS_MODE='hide')
    def start(self):
        self.n+=1; out=open(f'{self.root}/out{self.n}.log','w')
        self.p=subprocess.Popen(['/tmp/bin/'+self.v,'--config',self.root+'/config.yaml','daemon','start','--backend-path',self.root+'/store.db','--tools','facade-v1','--tools-mode','hide'],cwd=self.root,env=self.env,stdout=out,stderr=out)
        for _ in range(600):
            if self.up(): return
            time.sleep(0.2)
        say('no answer from',self.v); sys.exit('RESULT BAD: daemon '+self.v)
    def up(self):
        try:
            with socket.socket(socket.AF_UNIX) as s:
                s.settimeout(5); s.connect(self.sock); s.sendall(json.dumps({'version':1,'mode':'mcp','cwd':self.repo,'client':'check','tools':'facade-v1','tools_mode':'hide'}).encode()+b'\n'); return bool(s.recv(100))
        except OSError: return False
    def ready(self,limit=300):
        # the project is there and find usages names links, or the run ends here
        t=time.time(); line=b''
        while time.time()-t<limit:
            try: c=Client(self); line=c.tool('relations',usages(REST))[1]; c.close()
            except OSError as e: line=str(e).encode()
            if not wrong(line) and links(line): say(f'{self.v}: StubRest has {links(line)} links, answer after {time.time()-t:.0f} s'); return
            time.sleep(3)
        stop(f'{self.v} does not know StubRest: '+line[:400].decode())
    def cpu(self):
        f=open(f'/proc/{self.p.pid}/stat').read().rsplit(') ',1)[1].split(); return (int(f[11])+int(f[12]))/os.sysconf('SC_CLK_TCK')
    def rss(self): return int(re.search(r'VmRSS:\s+(\d+)',open(f'/proc/{self.p.pid}/status').read())[1])//1024
    def rest(self,quiet=4,limit=1200):
        t=time.time(); a=self.cpu(); last=a; k=0
        while time.time()-t<limit and k<quiet:
            time.sleep(5); now=self.cpu(); k=k+1 if now-last<0.4 else 0; last=now
        say(f'{self.v}: at rest after {time.time()-t-5*quiet:.0f} s, {last-a:.0f} s of processor time, {self.rss()} MB'+('' if k>=quiet else ' NOT AT REST'))
    def stop(self):
        self.p.terminate()
        try: self.p.wait(90)
        except subprocess.TimeoutExpired: self.p.kill(); self.p.wait()
class Client:
    def __init__(self,d):
        self.s=socket.socket(socket.AF_UNIX); self.s.settimeout(120); self.s.connect(d.sock); self.f=self.s.makefile('rb',1<<20); self.n=0
        self.put({'version':1,'mode':'mcp','cwd':d.repo,'client':'check','tools':'facade-v1','tools_mode':'hide'}); a=json.loads(self.f.readline() or b'{}')
        if not a.get('ok'): raise OSError('handshake: '+str(a))
        self.ask('initialize',{'protocolVersion':'2024-11-05','capabilities':{},'clientInfo':{'name':'check','version':'1'}}); self.put({'jsonrpc':'2.0','method':'notifications/initialized'})
    def put(self,x): self.s.sendall(json.dumps(x).encode()+b'\n')
    def ask(self,method,params):
        self.n+=1; b=json.dumps({'jsonrpc':'2.0','id':self.n,'method':method,'params':params}).encode()+b'\n'; t=time.perf_counter(); self.s.sendall(b)
        while True:
            line=self.f.readline()
            if not line: raise OSError('closed')
            if b'"method":"notifications/' in line[:160]: continue
            return (time.perf_counter()-t)*1000,line
    def tool(self,name,args): return self.ask('tools/call',{'name':name,'arguments':args})
    def close(self): self.f.close(); self.s.close()
def stop(why):
    say('RESULT BAD:',why); os._exit(1)
def links(line):
    m=re.search(rb'total_edges\\*":\s*(\d+)',line); return int(m[1]) if m else None
def wrong(line): return b'"isError":true' in line or line.startswith(b'{"error"') or b'"error":{"code"' in line[:200]
def text(line):
    r=json.loads(line); r=r.get('result') or r; return r,''.join(c.get('text','') for c in r.get('content') or [])
JSON={'format':'json','max_bytes':0}
def usages(i,out=JSON): return dict({'operation':'usages','target':{'symbol':i}},**({'output':out} if out else {}))
def pick(d):
    want=[1,2,4,8,15,30,60,120,250,500,1000,2500]; got=[]
    try:
        db=sqlite3.connect('file:%s/store.db?mode=ro'%d.root,uri=True)
        kind=dict(db.execute("SELECT id,kind FROM nodes WHERE view_gen=0 AND kind IN ('function','method','type','interface') AND file_path LIKE '%internal/%' AND file_path NOT LIKE '%_test.go'"))
        rows=sorted((n,i) for i,n in db.execute("SELECT to_id,count(*) FROM edges WHERE view_gen=0 AND kind IN ('calls','references') GROUP BY to_id") if i in kind); db.close()
        for w in want:
            c=[r for r in rows if r[1] not in [g[1] for g in got]]
            if c: n,i=min(c,key=lambda r:(abs(r[0]-w),r[1])); got.append((n,i))
    except sqlite3.Error as e: say('symbols by the store: ',e)
    if len(got)<10: stop(f'only {len(got)} symbols found in the store')
    say('links in the store:',got)
    return [REST]+[i for n,i in got if i!=REST]+['gortex/internal/graph/store_sqlite/store.go::Store.Close']
def fields(d):
    db=sqlite3.connect('file:%s/store.db?mode=ro'%d.root,uri=True); ids={}
    for i, in db.execute("SELECT id FROM nodes WHERE view_gen=0 AND kind='field' AND file_path LIKE '%internal/%' AND file_path NOT LIKE '%_test.go' ORDER BY id"): ids.setdefault(i.rsplit('.',1)[-1],i)
    rows=[(n,t.rsplit('*.',1)[-1]) for t,n in db.execute("SELECT to_id,count(*) FROM edges WHERE view_gen=0 AND kind IN ('reads','writes') AND to_id LIKE '%unresolved::*.%' GROUP BY to_id ORDER BY 2 DESC LIMIT 400")]; db.close()
    got=[(n,ids[x]) for n,x in rows if x in ids][:4]; say('fields whose names have the most open reads and writes:',got,'| the most frequent open names of all:',rows[:8])
    if len(got)<4: stop('fewer than four fields')
    return [i for n,i in got]
def sizes(o,depth=2,pre=''):
    out={}
    for k,x in (o.items() if isinstance(o,dict) else []):
        out[pre+k]=len(json.dumps(x))
        if depth>1 and isinstance(x,dict): out.update(sizes(x,depth-1,pre+k+'.'))
    return out
def body(o):
    # the answer itself, whatever wraps it
    if isinstance(o,dict):
        if 'edges' in o and 'nodes' in o: return o
        for x in o.values():
            b=body(x)
            if b: return b
    return None
def compare(ds,ids):
    say('== what the answers hold')
    for i in ids:
        line=[]; seen={}
        for d in ds:
            c=Client(d); r,t=text(c.tool('relations',usages(i))[1]); r2,t2=text(c.tool('relations',usages(i,None))[1]); c.close()
            try: o=json.loads(t)
            except ValueError: o={}
            b=body(o) or {}; E=b.get('edges') or []; N=b.get('nodes') or []
            line.append(f"{d.v}: {len(t)} bytes, default form {len(t2)}, links {b.get('total_edges')} shown {len(E)}, nodes {len(N)}, possible {b.get('name_only_candidates')}, hidden {b.get('text_matched_suppressed')}"+(' ERROR '+t[:160] if r.get('isError') or not b else ''))
            seen[d.v]=(o,b,{(e.get('from'),e.get('kind'),e.get('line')) for e in E},t2)
        say(i); [print('        ',x) for x in line]
        a,z=seen['V'],seen['R']
        if a[2]!=z[2]: print('         only V:',sorted(map(str,a[2]-z[2]))[:4],len(a[2]-z[2]),'| only R:',sorted(map(str,z[2]-a[2]))[:4],len(z[2]-a[2]))
        x,y=sizes(a[0]),sizes(z[0]); dif={k:(x.get(k),y.get(k)) for k in sorted(set(x)|set(y)) if x.get(k)!=y.get(k)}
        print('         bytes by field, V and R, where they differ:',json.dumps(dif)[:900])
        if i==REST:
            for v in 'VR': print('         default form',v,':',seen[v][3][:700].replace('\n',' / '))
            for v in 'VR': print('         one link',v,':',json.dumps((seen[v][1].get('edges') or [None])[0])[:500]); print('         one node',v,':',json.dumps((seen[v][1].get('nodes') or [None])[0])[:500])
def profile(d,ids,what,secs=15):
    c=Client(d); got=[]
    def grab(q):
        try: q.put(urllib.request.urlopen('http://127.0.0.1:%d/debug/pprof/profile?seconds=%d'%(PORT[d.v],secs),timeout=secs+60).read())
        except OSError as e: print('no profile:',e,flush=True); q.put(b'')
    q=multiprocessing.Queue(); p=multiprocessing.Process(target=grab,args=(q,)); p.start(); time.sleep(0.5); a=d.cpu(); t=time.time(); n=0
    while time.time()-t<secs-1: got.append(c.tool('relations',usages(ids[n%len(ids)]))[0]); n+=1
    used=d.cpu()-a; data=q.get(); p.join(); c.close(); f=f'/tmp/{d.v}-{what}.prof'; open(f,'wb').write(data)
    say(f'== profile {what} {d.v}: {n} calls in {secs-1} s, median {pct(got,.5):.2f} ms, processor time per call {used/n*1000:.2f} ms')
    for args in (['-cum','-nodecount=75','-focus=handleFindUsages'],['-nodecount=22']):
        o=subprocess.run(['go','tool','pprof','-top']+args+['/tmp/bin/'+d.v,f],capture_output=True,text=True).stdout.splitlines()
        for l in o[3:]: print('     ',d.v,l[:190])
def quiet(ds):
    plain=pick(ds[0]); often=fields(ds[0]); ids=plain+[i for i in often if i not in plain]; say('symbols',ids)
    for d in ds: d.start()
    for d in ds: d.rest(); d.ready()
    compare(ds,ids); t={(d.v,i):[] for d in ds for i in ids}; cl={d.v:Client(d) for d in ds}
    for d in ds:
        for i in ids:
            for _ in range(5): cl[d.v].tool('relations',usages(i))
    orders=[ds,ds[::-1]] if PART==1 else [ds[::-1],ds]
    for r in range(10):
        for i in ids:
            for d in orders[r%2]:
                for _ in range(20): t[d.v,i].append(cl[d.v].tool('relations',usages(i))[0])
    say('== quiet, one reader, 200 calls per symbol and version: median (p95) in ms')
    for i in ids:
        m={v:pct(t[v,i],.5) for v in 'VPR'}; print(f"      {i[7:]:70} "+' '.join(f'{v} {m[v]:7.2f} ({pct(t[v,i],.95):6.2f})' for v in 'VPR')+f"  P/V {m['P']/m['V']:.2f} R/P {m['R']/m['P']:.2f} R/V {m['R']/m['V']:.2f}")
    over=[]
    for i in ids:
        p,n=pct(t['P',i],.5),pct(t['R',i],.5); okay=n-p<=20 if i in often else n<=1.10*p or n-p<=2; over+=[] if okay else [i]
        if i in often: print(f"RESULT field {i[7:]}: before {p:.2f} ms, now {n:.2f} ms, {n-p:+.2f} ms (limit +20): {'PASS' if okay else 'FAIL'}")
    print(f"RESULT {len(plain)} symbols: the most {max((pct(t['R',i],.5)/pct(t['P',i],.5),i) for i in plain)}, the most in ms {max((pct(t['R',i],.5)-pct(t['P',i],.5),i) for i in plain)} (limit 1.10 times or +2 ms): {'PASS' if not [i for i in over if i in plain] else 'FAIL '+str([i for i in over if i in plain])}",flush=True)
    g=lambda a,b:math.exp(sum(math.log(pct(t[a,i],.5)/pct(t[b,i],.5)) for i in ids)/len(ids))
    print(f"RESULT quiet, mean of {len(ids)} symbols: P/V {g('P','V'):.3f} R/P {g('R','P'):.3f} R/V {g('R','V'):.3f}; StubRest V {pct(t['V',REST],.5):.2f} P {pct(t['P',REST],.5):.2f} R {pct(t['R',REST],.5):.2f} ms",flush=True)
    for c in cl.values(): c.close()
    # other tools as a yardstick
    for name,args in (('relations',{'operation':'callers','target':{'symbol':REST},'output':JSON}),('read',{'operation':'source','target':{'symbol':REST},'output':JSON})):
        x={d.v:[] for d in ds}
        for r in range(4):
            for d in orders[r%2]:
                c=Client(d); x[d.v]+=[c.tool(name,args)[0] for _ in range(50)][5:]; c.close()
        print(f'      yardstick {name}.{args["operation"]}: '+' '.join(f'{v} {pct(x[v],.5):.2f}' for v in 'VPR'))
    for d in ds: profile(d,[REST],'StubRest')
    for d in ds: profile(d,often,'fields')
MIX=[('search',{'operation':'symbols','query':'StubRest'}),('search',{'operation':'text','query':'StubRest'}),('read',{'operation':'source','target':{'symbol':REST}}),('read',{'operation':'file','target':{'file':FILE}}),
 ('read',{'operation':'editing_context','target':{'file':FILE}}),('read',{'operation':'summary','target':{'file':FILE}}),('relations',{'operation':'callers','target':{'symbol':REST}}),('relations',{'operation':'usages','target':{'symbol':REST}}),
 ('explore',{'operation':'context','task':'StubRest'}),('change',{'operation':'impact','target':{'symbol':REST}})]
def reader(d,k,until,path):
    rnd=random.Random(k); c=Client(d); out=[]
    while time.time()<until:
        name,a=rnd.choice(MIX); t=time.time(); ms,line=c.tool(name,dict(a,output=JSON)); out.append((name+'.'+a['operation'],t,ms,len(line),links(line),wrong(line))); time.sleep(rnd.uniform(0.1,0.36))
    c.close(); json.dump(out,open(path,'w'))
def readers(d,secs,meanwhile=None):
    u=time.time()+secs; ps=[multiprocessing.Process(target=reader,args=(d,k,u,f'/tmp/r{k}.json')) for k in range(7)]
    for p in ps: p.start()
    x=meanwhile(u) if meanwhile else None
    for p in ps: p.join()
    return [r for k in range(7) for r in json.load(open(f'/tmp/r{k}.json'))],x
A='func IsBuiltinStub(id string) bool { return StubKind(id) == StubKindBuiltin }\n'
def saves(d):
    def go(until):
        c=Client(d); out=[]; n=0
        while time.time()<until-6:
            new=A+'\nfunc GortexEditProbe%04d(id string) string { return StubRest(id) }\n'%n; t=time.time()
            ms,line=c.tool('edit',{'operation':'file','match':A,'replacement':new,'target':{'file':FILE},'options':{'mutation_id':'check-%s-%d-%04d'%(d.v,PART,n)}})
            if n<1 or wrong(line): say('save',n,line[:300])
            if n<1 and wrong(line): stop('the first save')
            out.append((t,ms)); n+=1; time.sleep(max(0,t+4-time.time()))
        c.close(); return out
    return go
def cells(ds):
    allq={}; alls={}
    for d in ds:
        d.start(); d.rest(); d.ready(); readers(d,15); q,_=readers(d,50); s,w=readers(d,130,saves(d)); allq[d.v],alls[d.v]=q,s; bad=sum(r[5] for r in q+s)
        say(f'== {d.v}: {len(q)} answers without saves, {len(s)} with {len(w)} saves (save median {pct([x[1] for x in w],.5):.0f} ms), errors {bad}, {d.rss()} MB')
        for what,x in (('without saves',q),('with saves',s)):
            print('      '+what+': '+' | '.join(f"{op} {pct([r[2] for r in x if r[0]==op],.5):.1f} ({pct([r[2] for r in x if r[0]==op],.95):.1f})" for op in sorted({r[0] for r in x})))
        us=[r for r in s if r[0]=='relations.usages']; at=[x[0]+x[1]/1000 for x in w]
        since=[(r[1]-max([a for a in at if a<=r[1]] or [0]),r) for r in us]
        for lo,hi in ((0,0.5),(0.5,1.5),(1.5,2.5),(2.5,9)):
            y=[r for x,r in since if lo<=x<hi]
            print(f"      usages {lo}-{hi} s after a save: {len(y)} answers, median {pct([r[2] for r in y],.5):.1f} ms, p95 {pct([r[2] for r in y],.95):.1f}")
        print('      usages, links in the answer: first',[r[4] for r in us[:3]],'median',pct([r[4] or 0 for r in us],.5),'last',[r[4] for r in sorted(us,key=lambda r:r[1])[-3:]],'bytes median',pct([r[3] for r in us],.5))
        time.sleep(8); d.stop(); subprocess.run(['git','-C',d.repo,'checkout','-q','--','internal/graph/stub.go'])
    for what,x in (('without saves',allq),('with saves',alls)):
        for op in ('relations.usages','relations.callers','read.source'):
            m={v:pct([r[2] for r in x[v] if r[0]==op],.5) for v in x}; print(f"RESULT {what} {op}: "+' '.join(f'{v} {m[v]:.1f}' for v in 'VPR')+f"  P/V {m['P']/m['V']:.2f} R/P {m['R']/m['P']:.2f} R/V {m['R']/m['V']:.2f}",flush=True)
D={v:Daemon(v) for v in 'VPR'}
for d in D.values():
    d.start(); t=time.time()
    while True:
        r=subprocess.run(['/tmp/bin/'+d.v,'--config',d.root+'/config.yaml','track',d.repo],env=d.env,capture_output=True,text=True)
        if r.returncode!=75 or time.time()-t>180: break
        time.sleep(2)
    say(f'{d.v}: track exit {r.returncode}, {time.time()-t:.0f} s',(r.stdout+r.stderr)[-300:].replace('\n',' / '))
    if r.returncode: stop('track '+d.v)
    d.rest(6); d.ready(); d.stop()
quiet(list(D.values()))
for d in D.values():
    if d.p.poll() is None: d.stop()
print('RESULT part',PART,'is done')
PY
python3 /tmp/run.py || echo "RESULT BAD: the measurement ended early"
