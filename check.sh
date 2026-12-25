#!/bin/bash
# find usages also counts the reads and writes that are not linked yet: what does that cost, and what does it change?
# A = main before the change, N = with the change, V = the released v0.64.14. The same machine, alternating order, a quiet daemon.
# Part 1: time per question on this repository. Part 2: the answers of A and N on the same store. Part 3: the answers of A, N and V on a TypeScript project.
set -uo pipefail
git config --global user.name check; git config --global user.email check@example.com
declare -A S=([V]=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 [A]=b4f7f96e3444a23d35b4d7255b944dfc4207737b [N]=abe83f656be3029a23b2deda5e95ca04fc99bedd)
C=f6deccb4e3b6630b4b4c0eed709c719aa783c6c0; HONO=10314ab3bf8d90105a520dda1090aebeafc322e8
mkdir -p /tmp/bin /tmp/w; T=$SECONDS
VS="A N"; [ "$PART" != 3 ] || VS="A N V"
for v in $VS; do
  git worktree add -q --detach /tmp/src-$v ${S[$v]} || { echo "RESULT BAD: no source $v"; exit 1; }
  (cd /tmp/src-$v && go build -o /tmp/bin/$v ./cmd/gortex) || { echo "RESULT BAD: build $v"; exit 1; }
  echo "built $v ${S[$v]} after $((SECONDS - T)) s"
done
case $PART in
3) git init -q /tmp/hono && git -C /tmp/hono fetch -q --depth 1 https://github.com/honojs/hono $HONO && git -C /tmp/hono checkout -q --detach FETCH_HEAD || { echo "RESULT BAD: no project"; exit 1; }
   for p in A V; do mkdir -p /tmp/w/$p; cp -r /tmp/hono /tmp/w/$p/hono; done;;
*) for p in A N; do mkdir -p /tmp/w/$p; git clone -q --no-checkout . /tmp/w/$p/gortex && git -C /tmp/w/$p/gortex checkout -q --detach $C || { echo "RESULT BAD: clone"; exit 1; }; done
   (cd /tmp/w/A/gortex && go mod download) || echo "modules: not all downloaded";;
esac
export REAL_MOD=$(go env GOMODCACHE) REAL_CACHE=$(go env GOCACHE)
nproc; free -m | sed -n 2p
cat > /tmp/run.py <<'PY'
import json,os,re,socket,subprocess,sys,time,random,sqlite3,math,collections,multiprocessing,urllib.request
PART=int(os.environ.get('PART') or 1); T0=time.time()
def say(*a): print(f'{time.time()-T0:6.0f}',*a,flush=True)
def pct(x,q): x=sorted(x); return x[min(len(x)-1,max(0,math.ceil(q*len(x))-1))] if x else float('nan')
class Daemon:
    def __init__(self,v,place=None,name='gortex',port=6071):
        self.v=v; self.port=port; self.root='/tmp/w/'+(place or v); self.repo=self.root+'/'+name; self.dir='/tmp/s'+(place or v)+v; self.sock=self.dir+'/d.sock'; self.p=None; self.n=0
        os.makedirs(self.dir,exist_ok=True)
        for d in ('home','cache','config','data','runtime','tmp'): os.makedirs(self.root+'/'+d,mode=0o700,exist_ok=True)
        open(self.root+'/config.yaml','w').write('{}\n')
        r=self.root
        self.env=dict({k:x for k,x in os.environ.items() if not k.startswith(('GORTEX_','XDG_'))},HOME=r+'/home',XDG_CONFIG_HOME=r+'/config',XDG_CACHE_HOME=r+'/cache',XDG_DATA_HOME=r+'/data',XDG_RUNTIME_DIR=r+'/runtime',TMPDIR=r+'/tmp',
            GOMODCACHE=os.environ['REAL_MOD'],GOCACHE=os.environ['REAL_CACHE'],GORTEX_DAEMON_SOCKET=self.sock,GORTEX_DAEMON_PIDFILE=r+'/daemon.pid',GORTEX_DAEMON_LOGFILE=r+'/daemon.log',GORTEX_DAEMON_PPROF_ADDR='127.0.0.1:%d'%port,GORTEX_TOOLS='facade-v1',GORTEX_TOOLS_MODE='hide')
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
def wrong(line): return b'"isError":true' in line or line.startswith(b'{"error"') or b'"error":{"code"' in line[:200]
def text(line):
    r=json.loads(line); r=r.get('result') or r; return r,''.join(c.get('text','') for c in r.get('content') or [])
JSON={'format':'json','max_bytes':0}
def q(op,i,out=JSON,**o): return dict({'operation':op,'target':{'symbol':i}},**({'output':out} if out else {}),**({'options':o} if o else {}))
def body(o):
    if isinstance(o,dict):
        if 'edges' in o and 'nodes' in o: return o
        for x in o.values():
            b=body(x)
            if b: return b
    return None
def answer(c,op,i,**o):
    r,t=text(c.tool('relations',q(op,i,**o))[1])
    try: return body(json.loads(t)) or {'said':t[:200]}
    except ValueError: return {'said':t[:200]}
def track(d):
    d.start(); t=time.time()
    while True:
        r=subprocess.run(['/tmp/bin/'+d.v,'--config',d.root+'/config.yaml','track',d.repo],env=d.env,capture_output=True,text=True)
        if r.returncode!=75 or time.time()-t>180: break
        time.sleep(2)
    say(f'{d.v}: track exit {r.returncode}, {time.time()-t:.0f} s',(r.stdout+r.stderr)[-200:].replace('\n',' / '))
    if r.returncode: stop('track '+d.v)
    d.rest(6)
OLD=('calls','references'); BOTH=OLD+('reads','writes'); WITH=bool(int(os.environ.get('WITH') or 1))
class Store:
    # what the store itself says, read without the program under test
    def __init__(self,d):
        self.db=sqlite3.connect('file:%s/store.db?mode=ro'%d.root,uri=True)
        self.new=bool(self.db.execute("SELECT 1 FROM sqlite_master WHERE name='symbol_ids'").fetchone())
        say(d.v,'links by generation',self.db.execute('SELECT view_gen,count(*) FROM edges GROUP BY 1').fetchall()[:6])
    def into(self,ids):
        m=','.join('?'*len(ids))
        if self.new: sql=f"SELECT f.text,p.text,e.line,e.kind,t.text FROM edges e JOIN symbol_ids t ON t.key=e.to_key JOIN symbol_ids f ON f.key=e.from_key JOIN edge_paths p ON p.key=e.file_key WHERE e.view_gen=0 AND t.text IN ({m})"
        else: sql=f"SELECT from_id,file_path,line,kind,to_id FROM edges WHERE view_gen=0 AND to_id IN ({m})"
        return self.db.execute(sql,ids).fetchall()
    def open_names(self):
        # names of open reads and writes with their number
        if self.new: sql="SELECT t.text,count(*) FROM edges e JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0 AND e.kind IN ('reads','writes') AND instr(t.text,'unresolved::')>0 GROUP BY 1"
        else: sql="SELECT to_id,count(*) FROM edges WHERE view_gen=0 AND kind IN ('reads','writes') AND instr(to_id,'unresolved::')>0 GROUP BY 1"
        n=collections.Counter()
        for t,k in self.db.execute(sql):
            x=t.split('unresolved::',1)[1]; x=x[2:] if x.startswith('*.') else x
            if '::' not in x and '.' not in x: n[x]+=k
        return n
    def nodes(self): return self.db.execute("SELECT id,kind,name,file_path FROM nodes WHERE view_gen=0").fetchall()
    def four(self,i,name):
        r=i.split('/',1)[0]; return ['unresolved::'+name,'unresolved::*.'+name,r+'::unresolved::'+name,r+'::unresolved::*.'+name]
MINE=['graph/stub.go::StubRest','agents/agents.go::RoutingBlockWriter','agents/aider/adapter.go::Adapter.DocsURL','agents/agents.go::Mode','agents/aider/adapter.go::Adapter','agents/generated.go::OwnedFile','clones/lsh.go::Pair','daemon/proto.go::StatusResponse','graph/store_sqlite/catalog_types.go::ViewGeneration','mcp/overlay_view.go::Server.readerFor','graph/store_sqlite/store.go::Store.Close','resolver/lsp_spool.go::deferredLSPSpool.append','mcp/query_log.go::queryLogger.append']
MINE=['gortex/internal/'+x for x in MINE]
def fields(st,n,kinds=('field',)):
    # one field per name, for the names with the most open reads and writes
    by=collections.defaultdict(list)
    for i,k,name,f in st.nodes():
        if k in kinds and '_test.' not in (f or '') and '.test.' not in (f or ''): by[name].append(i)
    got=[(c,min(by[x])) for x,c in st.open_names().most_common() if x in by][:n]
    say('fields with the most open reads and writes of their name:',got); return [i for c,i in got]
def profile(d,ids,secs=20):
    c=Client(d); got=[]
    def grab(z):
        try: z.put(urllib.request.urlopen('http://127.0.0.1:%d/debug/pprof/profile?seconds=%d'%(d.port,secs),timeout=secs+60).read())
        except OSError as e: print('no profile:',e,flush=True); z.put(b'')
    z=multiprocessing.Queue(); p=multiprocessing.Process(target=grab,args=(z,)); p.start(); time.sleep(0.5); t=time.time(); n=0
    while time.time()-t<secs-1: got.append(c.tool('relations',q('usages',ids[n%len(ids)]))[0]); n+=1
    data=z.get(); p.join(); c.close(); f=f'/tmp/{d.v}.prof'; open(f,'wb').write(data); say(f'== profile {d.v}, frequent fields: {n} calls, median {pct(got,.5):.2f} ms')
    for l in subprocess.run(['go','tool','pprof','-top','-cum','-nodecount=45','-focus=handleFindUsages','/tmp/bin/'+d.v,f],capture_output=True,text=True).stdout.splitlines()[3:]: print('     ',d.v,l[:170])
def times():
    ds=[Daemon('A',port=6071),Daemon('N',port=6072)]
    for d in ds: track(d)
    st=Store(ds[0]); often=fields(st,4); ids=MINE+often; cl={d.v:Client(d) for d in ds}
    if len(often)<4: stop('fewer than four frequent fields')
    order=ds if PART==1 else ds[::-1]
    for form,op,o,calls in (('default','usages',{},20),('text_matched','usages',{'min_tier':'text_matched'},20),('callers','callers',{},20)):
        t={(d.v,i):[] for d in ds for i in ids}; size={}
        for d in ds:
            for i in ids:
                r=[cl[d.v].tool('relations',q(op,i,**o))[1] for _ in range(4)][-1]
                if wrong(r): stop(f'{d.v} {i}: '+r[:300].decode())
                b=body(json.loads(text(r)[1])) or {}; size[d.v,i]=(b.get('total_edges'),b.get('name_only_candidates',0),len(r))
        for r in range(10):
            for i in ids:
                for d in (order if r%2==0 else order[::-1]):
                    for _ in range(calls): t[d.v,i].append(cl[d.v].tool('relations',q(op,i,**o))[0])
        say(f'== {form}, quiet, one reader, {10*calls} calls each: median (p95) in ms, (links, open ones, bytes)'); bad=[]
        for i in ids:
            a,n=pct(t['A',i],.5),pct(t['N',i],.5); lim=20 if i in often else 2; ok=n<=a*1.10 or n-a<=lim
            if not ok: bad.append(i)
            print(f"      {i[7:]:72} A {a:7.2f} ({pct(t['A',i],.95):7.2f}) {size['A',i]}  N {n:7.2f} ({pct(t['N',i],.95):7.2f}) {size['N',i]}  N/A {n/a:.2f} {n-a:+.2f} ms{'' if ok else '  TOO SLOW'}{'  frequent' if i in often else ''}")
        for what,x in (('13 symbols',MINE),('4 frequent fields',often)):
            print(f"RESULT {form}, {what}: N/A {math.exp(sum(math.log(pct(t['N',i],.5)/pct(t['A',i],.5)) for i in x)/len(x)):.3f}, largest difference {max(pct(t['N',i],.5)-pct(t['A',i],.5) for i in x):+.2f} ms, too slow: {[b for b in bad if b in x]}",flush=True)
    for c in cl.values(): c.close()
    for d in ds: profile(d,often)
    for d in ds: d.stop()
def site(e): return (e.get('from'),e.get('file_path'),e.get('line'),e.get('kind'))
def rest(b): return {k:x for k,x in b.items() if k!='name_only_candidates'}
def ask(d,ids):
    c=Client(d); out={}
    for i in ids:
        out[i]={'callers':answer(c,'callers',i),'callers all':answer(c,'callers',i,min_tier='text_matched',limit=0),'usages':answer(c,'usages',i),'usages all':answer(c,'usages',i,min_tier='text_matched',limit=0,include_speculative=True),
          'usages without tests':answer(c,'usages',i,exclude_tests=True),'as text':text(c.tool('relations',q('usages',i,None))[1])[1]}
    c.close(); return out
def short(x): return json.dumps(x)[:420]
def judge(st,ids,kind,name,X,Y):
    # X: the answers of A, Y: the answers of N, both on the same links
    n=collections.Counter(); found=collections.Counter()
    def note(w,i,*a):
        found[w]+=1
        if found[w]<=3: print('         ',w,'|',kind[i],i,*a,flush=True)
    for i in ids:
        x,y=X[i],Y[i]; n['symbols']+=1
        for w in ('callers','callers all'):
            if x[w]!=y[w]: note(w+' differ',i,'A',short({k:v for k,v in x[w].items() if v!=y[w].get(k)}),'N',short({k:v for k,v in y[w].items() if v!=x[w].get(k)}))
        for w in ('usages','usages without tests'):
            if rest(x[w])!=rest(y[w]): note(w+': more than the count differs',i,'A',short({k:v for k,v in rest(x[w]).items() if v!=y[w].get(k)}),'N',short({k:v for k,v in rest(y[w]).items() if v!=x[w].get(k)}))
        ex,ey=(z['usages all'].get('edges') or [] for z in (x,y))
        bx=[site(e) for e in ex if not e.get('name_only')]; by=[site(e) for e in ey if not e.get('name_only')]
        if bx!=by: note('linked rows differ',i,len(bx),len(by))
        ox=[site(e) for e in ex if e.get('name_only')]; oy=[site(e) for e in ey if e.get('name_only')]
        if len(set(oy))!=len(oy): note('a row twice',i)
        if set(oy)&set(by): note('linked and open at once',i,sorted(map(str,set(oy)&set(by)))[:2])
        cx,cy=(z['usages'].get('name_only_candidates',0) for z in (x,y)); all_y=y['usages all'].get('name_only_candidates',0)
        if all_y!=cy: note('count differs between the two forms',i,cy,all_y)
        if ey and y['usages all'].get('total_edges')!=len(by)+cy: note('total is not links plus open ones',i,y['usages all'].get('total_edges'),len(by),cy)
        if len(oy)!=min(200,cy): note('rows shown are not the count',i,len(oy),cy)
        if cy<=200 and not set(ox)<=set(oy): note('an open row of A is missing',i,sorted(map(str,set(ox)-set(oy)))[:2])
        for v,z,c in (('A',x,cx),('N',y,cy)):
            if c and 'likely_unused' in json.dumps(z['usages'].get('caveat') or {}): n[v+': says likely unused although open uses are counted: '+kind[i]]+=1
        raw=st.into(st.four(i,name[i])); linked={(f,p,l,k) for f,p,l,k,t in st.into([i])}
        # what the store holds: open calls and references as before, then every other place with an open write or read once; for a member only the form with a star
        calls={(f,p,l,k) for f,p,l,k,t in raw if k in OLD}-linked; member=kind[i] in ('field','method'); at={z[:3] for z in linked|calls}
        uses={(f,p,l) for f,p,l,k,t in raw if k not in OLD and k in BOTH and ('::*.' in t or not member)}-at
        for w,e,c in (('A',len(calls),cx),('N',len(calls)+(len(uses) if WITH else 0),cy)):
            if e!=c: note(w+': count is not what the store holds',i,'answer',c,'store',e)
        if len({z[:3] for z in oy if z[3] not in OLD})!=len([z for z in oy if z[3] not in OLD]): note('a place with two rows',i)
        n['bare names counted for: '+kind[i]]+=len({(f,p,l) for f,p,l,k,t in raw if k not in OLD and k in BOTH and '::*.' not in t}&uses)
        o={(f,p,l,k) for f,p,l,k,t in raw if k in BOTH}-linked; at={z[:3] for z in linked}; called={z[:3] for z in o if z[3] in OLD}; new=[z for z in o if z[3] not in OLD]
        n['open: calls and references']+=len(o)-len(new); n['open: reads and writes']+=len(new)
        n['open reads and writes on a line that also has a link of the same symbol']+=sum(z[:3] in at for z in new)
        n['open reads and writes on a line that also has an open call of the same name']+=sum(z[:3] in called for z in new)
        n['places with an open read and an open write of the same name']+=len({z[:3] for z in new if z[3]=='reads'}&{z[:3] for z in new if z[3]=='writes'})
        if kind[i] in ('field','property'): star={(f,p,l,k) for f,p,l,k,t in raw if '::*.' in t}; n['fields: open reads and writes with a star']+=sum(z in star for z in new); n['fields: open reads and writes of a bare name']+=sum(z not in star for z in new)
        if cx!=cy: n['count changed: '+kind[i]]+=1; n['count changed, sum: '+kind[i]]+=cy-cx
        if cy>=100 and cy>=20*max(1,len(by)): n['at least 100 open and 20 times the links: '+kind[i]]+=1
        t=y['usages without tests'].get('name_only_candidates',0)
        if t>cy: note('more without tests than with them',i,t,cy)
        n['open ones in tests']+=cy-t
    for k in sorted(n): print('       ',k,n[k])
    print('RESULT part',PART,'answers,',n['symbols'],'symbols:','clean' if not found else 'LOOK AT '+'; '.join(f'{k} ({n})' for k,n in found.items()),flush=True)
def sample(st,per,extra):
    rows=[r for r in st.nodes() if '_test.' not in (r[3] or '') and '.test.' not in (r[3] or '') and r[2]]; kind={r[0]:r[1] for r in rows}; name={r[0]:r[2] for r in rows}; rnd=random.Random(11); ids=[i for i in extra if i in kind]
    for k in ('function','method','field','variable','constant','type','interface','enum_member','param','local'):
        c=sorted(i for i in kind if kind[i]==k); ids+=rnd.sample(c,min(per,len(c)))
    if st.new:
        bare=collections.Counter()
        for t,c in st.db.execute("SELECT t.text,count(DISTINCT e.from_key||':'||e.file_key||':'||e.line) FROM edges e JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0 AND e.kind IN ('reads','writes') AND instr(t.text,'unresolved::')>0 GROUP BY 1"):
            x=t.split('unresolved::',1)[1]
            if not x.startswith('*.') and '::' not in x: bare[x]+=c
        for k in ('function','variable','constant','type','local','param'):
            w=sorted(((bare[name[i]],i) for i in kind if kind[i]==k),reverse=True); say('bare name with the most open reads,',k,':',w[:4],'| more than 20:',sum(c>20 for c,i in w),'of',len(w)); ids+=[i for c,i in w[:4] if c]
    return list(dict.fromkeys(ids)),kind,name
def same_store(name,extra,per):
    # A builds the index; N then answers on the very same store
    a=Daemon('A',place='A',name=name); track(a); st=Store(a); more=extra(st); ids,kind,nm=sample(st,per,more); say(len(ids),'symbols',dict(collections.Counter(kind[i] for i in ids)))
    X=ask(a,ids); X2=ask(a,ids[:60]); say('A asked twice, different answers:',sum(X[i]!=X2[i] for i in ids[:60])); a.stop()
    b=Daemon('N',place='A',name=name); b.start(); b.rest(); st=Store(b); Y=ask(b,ids); judge(st,ids,kind,nm,X,Y)
    for i in more[:2]+more[-3:]: print('         as text A:',X[i]['as text'][-260:].replace('\n',' / ')); print('         as text N:',Y[i]['as text'][-260:].replace('\n',' / '))
    return b,st
def hono():
    b,st=same_store('hono',lambda s:fields(s,25,('field','method','variable','constant')),45); v=Daemon('V',name='hono',port=6073); track(v); sv=Store(v); have={r[0] for r in st.nodes()}; say('kinds of symbols',dict(collections.Counter(r[1] for r in st.nodes())))
    # what the released version lists as a read or write of a field: does the new version still name it, linked or open?
    cv,cb=Client(v),Client(b); n=collections.Counter(); miss=[]
    text_of="SELECT DISTINCT t.text FROM edges e JOIN symbol_ids t ON t.key=e.to_key WHERE e.view_gen=0 AND e.kind IN ('reads','writes')" if sv.new else "SELECT DISTINCT to_id FROM edges WHERE view_gen=0 AND kind IN ('reads','writes')"
    want=sorted(i for i, in sv.db.execute(text_of) if 'unresolved::' not in i and i in have); say('symbols that V links reads or writes to:',len(want))
    for i in want:
        L={site(e)[:3] for e in answer(cv,'usages',i,min_tier='text_matched',limit=0).get('edges') or [] if not e.get('name_only') and e.get('kind') in ('reads','writes')}
        if not L: continue
        z=answer(cb,'usages',i,min_tier='text_matched',limit=0); E=z.get('edges') or []; links={site(e)[:3] for e in E if not e.get('name_only')}; o={site(e)[:3] for e in E if e.get('name_only')}
        m=L-links-o; past=z.get('name_only_candidates',0)>200
        n['symbols']+=1; n['V lists']+=len(L); n['N links']+=len(L&links); n['N names as open']+=len((L-links)&o); n['N does not name']+=len(m); n['of these with more than 200 open']+=len(m) if past else 0
        if m or i.endswith('Context.res'): miss.append((len(m),i,'V',len(L),'N linked',len(links),'open',z.get('name_only_candidates',0),sorted(map(str,m))[:2]))
    print('RESULT reads and writes that V lists:',dict(n),flush=True)
    for m in sorted(miss,key=str)[::-1][:25]: print('       ',m)
    cv.close(); cb.close(); v.stop(); b.stop()
if PART==1: times()
elif PART==2: same_store('gortex',lambda s:MINE+fields(s,8),70)[0].stop()
else: hono()
print('RESULT part',PART,'is done')
PY
python3 /tmp/run.py || echo "RESULT BAD: the measurement ended early"
