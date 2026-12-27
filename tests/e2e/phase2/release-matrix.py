#!/usr/bin/env python3
"""Isolated release matrix: real historical panels/agents, no published ports."""
import hashlib, http.cookiejar, http.server, json, os, shutil, signal, socket, socketserver, sqlite3, subprocess, sys, threading, time, urllib.error, urllib.request
from pathlib import Path

ROOT = Path('/work')
LATEST = '/latest/zfrp'
BASE = 'http://127.0.0.1:18080/api/v1'
PASSWORD = 'release-matrix-test-password-47!'
SETUP = 'release-matrix-setup-token-47'
children = []
IMPORT_DONE = False

class DataLoss(Exception): pass

class Echo(socketserver.BaseRequestHandler):
    def handle(self):
        data = self.request.recv(65536)
        if data: self.request.sendall(b'tcp:' + data)
class TCP(socketserver.ThreadingTCPServer):
    allow_reuse_address=True
    daemon_threads=True
class HTTP(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        b=b'http:release-matrix'; self.send_response(200); self.send_header('Content-Length',str(len(b))); self.end_headers(); self.wfile.write(b)
    def log_message(self,*args): pass

def request(client,method,path,data=None):
    body=None if data is None else json.dumps(data).encode()
    req=urllib.request.Request(BASE+path,data=body,method=method,headers={'Content-Type':'application/json'})
    try: r=client.open(req,timeout=8)
    except urllib.error.HTTPError as e: r=e
    with r:
        b=r.read()
        return r.status, json.loads(b) if b else None

def expect(c,method,path,status,data=None):
    got, body=request(c,method,path,data)
    if got != status: raise AssertionError(f'{method} {path}: expected {status}, got {got}, error_code={(body or {}).get("error",{}).get("code","unknown")}')
    return body

def until(label,fn,seconds=180):
    end=time.monotonic()+seconds; last=None
    while time.monotonic()<end:
        try:
            v=fn()
            if v: return v
        except (OSError,KeyError,ValueError,AssertionError) as e: last=type(e).__name__
        time.sleep(.5)
    raise AssertionError(f'{label} timed out; last={last}')

def start(bin,role,directory,extra=None):
    directory.mkdir(parents=True,exist_ok=True)
    web=directory/'web'; web.mkdir(exist_ok=True); (web/'index.html').write_text('<!doctype html><title>fixture</title>')
    env={k:v for k,v in os.environ.items() if not k.startswith('ZFRP_')}
    env.update({'ZFRP_DATA_DIR':str(directory),'ZFRP_LISTEN':'127.0.0.1:18080','ZFRP_PUBLIC_URL':'http://127.0.0.1:18080','ZFRP_SETUP_TOKEN':SETUP,'ZFRP_WEB_DIR':str(web)})
    if extra: env.update(extra)
    log=open(directory / (role+'.test.log'),'ab',buffering=0)
    proc=subprocess.Popen([str(bin),role],env=env,stdout=log,stderr=log,start_new_session=True)
    children.append((proc,log))
    return proc

def stop(proc):
    if proc.poll() is None:
        os.killpg(proc.pid,signal.SIGTERM)
        try: proc.wait(timeout=20)
        except subprocess.TimeoutExpired: os.killpg(proc.pid,signal.SIGKILL); proc.wait(timeout=10)

def make_client(): return urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
def ready():
    try: return request(make_client(),'GET','/auth/setup')[0]==200
    except OSError: return False

def online(c,id):
    status,body=request(c,'GET','/nodes/'+id)
    return status==200 and body.get('online') is True

def synced(c,id):
    status,body=request(c,'GET','/instances/'+id)
    return status==200 and body.get('state')=='running' and body.get('sync',{}).get('status')=='synced'

def tcp(port):
    try:
        with socket.create_connection(('127.0.0.1',port),timeout=2) as sock:
            sock.sendall(b'matrix'); return sock.recv(100)==b'tcp:matrix'
    except OSError: return False

def sql_snapshot(path):
    with sqlite3.connect(f'file:{path}?mode=ro',uri=True) as db:
        out={}
        for table, cols in [('nodes','id,name,role,remark'),('node_credentials','id,node_id,secret_hash,status'),('instances','id,node_id,kind,name,desired_state,desired_version'),('frps_servers','id,public_host,bind_port,auth_token_enc,options'),('frpc_clients','id,node_id,frps_id,transport_protocol,options'),('tunnels','id,frpc_id,frps_id,name,type,enabled,local_ip,local_port,remote_port,options,remark')]:
            out[table]=db.execute(f'SELECT {cols} FROM {table} ORDER BY id').fetchall()
        out['audit']=db.execute('SELECT id,actor,action,target_type,target_id,result,created_at FROM audit_logs ORDER BY id').fetchall()
        out['rules']=db.execute('SELECT id,name,type,enabled,params,for_seconds,cooldown_seconds,notify_recovery FROM alert_rules ORDER BY id').fetchall()
        out['schedule']=db.execute('SELECT enabled,time_of_day,interval_days,keep_count,passphrase_enc FROM backup_schedule').fetchall()
        return out

def assert_preserved(before,after,where):
    for key in ('nodes','node_credentials','instances','frps_servers','frpc_clients','tunnels'):
        if before[key] != after[key]:
            print(f'DATA_LOSS {where} {key}',flush=True)
            raise DataLoss(f'{where} failed to preserve {key}')
    for key in ('rules','schedule'):
        if before[key] and before[key] != after[key]:
            print(f'DATA_LOSS {where} {key}',flush=True); raise DataLoss(f'{where} failed to preserve {key}')
    if not set(before['audit']).issubset(set(after['audit'])):
        print(f'DATA_LOSS {where} audit',flush=True); raise DataLoss('audit records lost or changed')

def imported_http():
    try:
        req=urllib.request.Request('http://127.0.0.1:18081/',headers={'Host':'matrix.test'})
        with urllib.request.urlopen(req,timeout=3) as r: return r.status==200 and r.read()==b'http:release-matrix'
    except OSError: return False

def import_flow(c,ns):
    global IMPORT_DONE
    print('CASE official TOML import',flush=True)
    token='matrix-import-token-0123456789'
    server_toml=f'''bindAddr = "127.0.0.1"
bindPort = 17001
vhostHTTPPort = 18081
auth.method = "token"
auth.token = "{token}"
'''
    req={'kind':'frps','format':'toml','content':server_toml,'node_id':ns['matrix-frps']['id'],'public_host':'127.0.0.1','name':'imported-frps'}
    preview=expect(c,'POST','/config-import/preview',200,req)
    if not preview.get('can_confirm'): raise AssertionError('frps import preview cannot confirm: '+str(preview.get('issues')))
    server=expect(c,'POST','/config-import/confirm',201,req)
    if server['desired_state']!='stopped': raise AssertionError('imported frps not stopped')
    expect(c,'POST','/instances/'+server['instance_id']+'/control',202,{'action':'start'})
    until('imported frps started',lambda:synced(c,server['instance_id']),240)
    client_toml=f'''serverAddr = "127.0.0.1"
serverPort = 17001
auth.method = "token"
auth.token = "{token}"
webServer.addr = "127.0.0.1"
[[proxies]]
name = "imported-tcp"
type = "tcp"
localIP = "127.0.0.1"
localPort = 19001
remotePort = 12010
[[proxies]]
name = "imported-http"
type = "http"
localIP = "127.0.0.1"
localPort = 19003
customDomains = ["matrix.test"]
[[proxies]]
name = "imported-private"
type = "stcp"
localIP = "127.0.0.1"
localPort = 19001
secretKey = "matrix-private-key-012345"
[[visitors]]
name = "imported-visitor"
type = "stcp"
serverName = "imported-private"
bindAddr = "127.0.0.1"
bindPort = 19002
secretKey = "matrix-private-key-012345"
'''
    selections=[{'index':n} for n in range(4)]
    req={'kind':'frpc','format':'toml','content':client_toml,'node_id':ns['matrix-frpc']['id'],'frps_id':server['instance_id'],'name':'imported-frpc','tunnels':selections}
    preview=expect(c,'POST','/config-import/preview',200,req)
    if not any(i.get('severity')=='unsupported' and i.get('message') and str(i.get('field','')).startswith('webServer') for i in preview.get('issues',[])): raise AssertionError('missing clear unsupported setting warning')
    if not preview.get('can_confirm'): raise AssertionError('frpc import preview cannot confirm: '+str(preview.get('issues')))
    entries=preview.get('tunnels',[])
    if len(entries)!=4 or not all(x.get('importable') for x in entries): raise AssertionError('TCP/HTTP/STCP/visitor preview incomplete')
    if [(x['kind'], x['target_type'] if x['kind']=='visitor' else x['fields']['type']) for x in entries] != [('proxy','tcp'),('proxy','http'),('proxy','stcp'),('visitor','stcp')]: raise AssertionError('preview entry type mismatch')
    created=expect(c,'POST','/config-import/confirm',201,req)
    if created['desired_state']!='stopped' or len(created['tunnel_ids'])!=3 or len(created['visitor_ids'])!=1: raise AssertionError('import output mismatch')
    got=[expect(c,'GET','/tunnels/'+id,200) for id in created['tunnel_ids']]
    if {(x['name'],x['type']) for x in got} != {('imported-tcp','tcp'),('imported-http','http'),('imported-private','stcp')}: raise AssertionError('created tunnels mismatch')
    visitor=expect(c,'GET','/visitors/'+created['visitor_ids'][0],200)
    if visitor.get('name')!='imported-visitor' or visitor.get('tunnel_id') not in created['tunnel_ids']: raise AssertionError('visitor target mismatch')
    expect(c,'POST','/instances/'+created['instance_id']+'/control',202,{'action':'start'})
    until('imported frpc started',lambda:synced(c,created['instance_id']),240)
    until('imported TCP traffic',lambda:tcp(12010),180)
    until('imported HTTP traffic',imported_http,180)
    until('imported STCP visitor traffic',lambda:tcp(19002),180)
    IMPORT_DONE = True
    print('PASS TOML import: preview, explicit unsupported warning, default stop, imported TCP/HTTP/STCP visitor and actual traffic',flush=True)


def migrate(ref):
    print(f'CASE migration {ref}',flush=True)
    case=ROOT/('case-'+ref); data=case/'panel'; sd=case/'agent-frps'; cd=case/'agent-frpc'
    old=ROOT/'out'/ref
    server=start(old,'server',data)
    until('old ready',ready,90)
    c=make_client()
    expect(c,'POST','/auth/setup',201,{'setup_token':SETUP,'username':'admin','password':PASSWORD})
    codes=[]
    for name,role in [('matrix-frps','frps'),('matrix-frpc','frpc')]:
        codes.append(expect(c,'POST','/enrollments',201,{'node_name':name,'role':role,'expires_in_minutes':10,'allow_insecure':True})['code'])
    agents=[]
    for directory,code in zip((sd,cd),codes):
        agents.append(start(old,'agent',directory,{'ZFRP_AGENT_DIR':str(directory),'ZFRP_PANEL_URL':'http://127.0.0.1:18080','ZFRP_ALLOW_INSECURE':'true','ZFRP_ENROLL_CODE':code}))
    def enrolled():
        status,b=request(c,'GET','/nodes?page=1&page_size=100')
        if status!=200: return None
        nodes={n['name']:n for n in b['items']}
        return nodes if all(x in nodes and nodes[x]['online'] for x in ('matrix-frps','matrix-frpc')) else None
    ns=until('old agents online',enrolled,180)
    frps=expect(c,'POST','/frps',201,{'node_id':ns['matrix-frps']['id'],'name':'matrix-server','public_host':'127.0.0.1','bind_addr':'127.0.0.1','bind_port':17000,'frp_version':'0.72.1'})
    frpc=expect(c,'POST','/frpc',201,{'node_id':ns['matrix-frpc']['id'],'frps_id':frps['id'],'name':'matrix-client','frp_version':'0.72.1'})
    for inst in (frps['id'],frpc['id']): until('old deployed',lambda: synced(c,inst),300)
    tunnel=expect(c,'POST','/tunnels',201,{'frpc_id':frpc['id'],'name':'matrix-tcp','type':'tcp','local_ip':'127.0.0.1','local_port':19001,'remote_port':12009})
    until('old traffic',lambda:tcp(12009),240)
    # Stage-one endpoints are 501 on those historical builds: report rather than invent data.
    if ref == 'b34185b':
        rule=expect(c,'POST','/alert-rules',201,{'name':'migration-alert','type':'node_offline','channel_ids':[],'params':{}})
        expect(c,'PUT','/backup-schedule',200,{'enabled':False,'time_of_day':'03:17','interval_days':3,'keep_count':7})
        print('PASS historical alert rule and backup schedule created by old panel',flush=True)
    for path in ('/alert-rules','/backup-schedule'):
        status,_=request(c,'GET',path)
        print(f'HISTORICAL_FEATURE {ref} {path} status={status}',flush=True)
    before=sql_snapshot(data/'zfrp.db')
    assert len(before['nodes'])>=2 and len(before['instances'])>=2 and len(before['tunnels'])>=1
    assert len(before['audit'])>0, 'old program did not produce representative audit records'
    stop(server)
    newer=start(LATEST,'server',data)
    until('new ready',ready,150)
    c=make_client(); expect(c,'POST','/auth/login',200,{'username':'admin','password':PASSWORD})
    after=sql_snapshot(data/'zfrp.db'); assert_preserved(before,after,'migration '+ref)
    backups=expect(c,'GET','/backups?page=1&page_size=100',200)['items']
    migration=[b for b in backups if b.get('trigger')=='pre_migration' and b.get('status')=='succeeded']
    if not migration: raise AssertionError('missing successful pre-migration backup')
    for n in ns.values(): until('agent reconnected',lambda n=n:online(c,n['id']),180)
    until('post migration traffic',lambda:tcp(12009),180)
    if ref == 'b34185b': import_flow(c,ns)
    for p in agents: stop(p)
    stop(newer)
    backup_files=list((data/'backups').glob('*.zfrpbak'))
    if not backup_files: raise AssertionError('no archive on disk')
    backup_id=migration[0]['id']; archive=data/'backups'/(backup_id+'.zfrpbak')
    if not archive.is_file(): raise AssertionError('registered archive is absent')
    restored=case/'restored'; shutil.copytree(data,restored)
    restored_archive=restored/'backups'/archive.name
    env=dict(os.environ,ZFRP_DATA_DIR=str(restored))
    result=subprocess.run([LATEST,'restore-offline',str(restored_archive)],env=env,input=b'\n',stdout=subprocess.PIPE,stderr=subprocess.STDOUT,timeout=120)
    if result.returncode: raise AssertionError(f'offline automatic backup restore failed code={result.returncode}')
    with sqlite3.connect(restored/'zfrp.db') as db:
        if db.execute('PRAGMA integrity_check').fetchone()[0] != 'ok': raise DataLoss('restored backup failed integrity check')
    assert_preserved(before,sql_snapshot(restored/'zfrp.db'),'backup '+ref)
    # Snapshot logical contents after checkpoint; reject old start without changing them.
    with sqlite3.connect(data/'zfrp.db') as db:
        db.execute('PRAGMA wal_checkpoint(TRUNCATE)')
        prior='\n'.join(db.iterdump())
    old_again=start(old,'server',data)
    try: old_again.wait(timeout=35)
    except subprocess.TimeoutExpired:
        stop(old_again); raise AssertionError('old binary did not refuse new database')
    if old_again.returncode==0: raise AssertionError('old binary unexpectedly accepted new database')
    oldlog=(data/'server.test.log').read_text(errors='replace')
    if not any(x in oldlog for x in ('未知迁移','新版本','unknown migration')): raise AssertionError('old binary did not clearly explain schema refusal')
    with sqlite3.connect(data/'zfrp.db') as db:
        assert db.execute('PRAGMA integrity_check').fetchone()[0]=='ok'
        after_dump='\n'.join(db.iterdump())
    if hashlib.sha256(prior.encode()).digest()!=hashlib.sha256(after_dump.encode()).digest():
        print('DATA_LOSS old binary modified database',ref,flush=True)
        raise DataLoss('old binary modified newer database')
    print(f'PASS migration {ref}: data, pre-migration archive restore, reconnect/traffic, old-version refusal and unchanged logical database',flush=True)

def independent_import():
    case=ROOT/'case-import'; data=case/'panel'
    start(LATEST,'server',data)
    until('latest import panel ready',ready,90)
    c=make_client()
    expect(c,'POST','/auth/setup',201,{'setup_token':SETUP,'username':'admin','password':PASSWORD})
    for name,role in [('matrix-frps','frps'),('matrix-frpc','frpc')]:
        code=expect(c,'POST','/enrollments',201,{'node_name':name,'role':role,'expires_in_minutes':10,'allow_insecure':True})['code']
        directory=case/('agent-'+role)
        start(LATEST,'agent',directory,{'ZFRP_AGENT_DIR':str(directory),'ZFRP_PANEL_URL':'http://127.0.0.1:18080','ZFRP_ALLOW_INSECURE':'true','ZFRP_ENROLL_CODE':code})
    def enrolled():
        status,b=request(c,'GET','/nodes?page=1&page_size=100')
        if status!=200: return None
        nodes={n['name']:n for n in b['items']}
        return nodes if all(x in nodes and nodes[x]['online'] for x in ('matrix-frps','matrix-frpc')) else None
    import_flow(c,until('import agents online',enrolled,180))

if __name__=='__main__':
    tcp_server=TCP(('127.0.0.1',19001),Echo)
    threading.Thread(target=tcp_server.serve_forever,daemon=True).start()
    http_server=http.server.ThreadingHTTPServer(('127.0.0.1',19003),HTTP)
    threading.Thread(target=http_server.serve_forever,daemon=True).start()
    failures=[]
    try:
        for ref in ('5677ae4','d3f1553','b34185b'):
            mark=len(children)
            try:
                migrate(ref)
            except DataLoss:
                raise
            except Exception as exc:
                failures.append(f'{ref}: {type(exc).__name__}: {exc}')
                print('CASE_FAIL',failures[-1],flush=True)
            finally:
                for proc,log in reversed(children[mark:]):
                    stop(proc); log.close()
                del children[mark:]
        if not IMPORT_DONE:
            mark=len(children)
            try: independent_import()
            except Exception as exc:
                failures.append(f'import: {type(exc).__name__}: {exc}')
                print('CASE_FAIL',failures[-1],flush=True)
            finally:
                for proc,log in reversed(children[mark:]):
                    stop(proc); log.close()
                del children[mark:]
        if failures: raise AssertionError('; '.join(failures))
    finally:
        failed=sys.exc_info()[0] is not None
        for proc,log in reversed(children):
            stop(proc); log.close()
        if failed:
            for path in ROOT.glob('case-*/*/*.test.log'):
                print('PROCESS_LOG',path.parent.name,path.name,flush=True)
                print('\n'.join(path.read_text(errors='replace').splitlines()[-15:]),flush=True)
        tcp_server.shutdown(); http_server.shutdown()
