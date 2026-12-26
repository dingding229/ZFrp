"""Disposable deployment security checks; output is private and must not be committed."""
import base64
import hashlib
import http.client
import http.cookiejar
import json
import os
from pathlib import Path
import re
import secrets
import socket
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request
import flow

root=flow.root
port=int(flow.port)
base='http://127.0.0.1:'+str(port)+'/api/v1'
password=(root/'password').read_text()
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

jar=http.cookiejar.CookieJar()
opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect(),urllib.request.HTTPCookieProcessor(jar))

def request(method,path,obj=None,headers=None,use_session=True):
    data=json.dumps(obj).encode() if obj is not None else None
    h={'Content-Type':'application/json'}
    h.update(headers or {})
    req=urllib.request.Request(base+path,data=data,headers=h,method=method)
    try:
        with (opener if use_session else urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect())).open(req,timeout=6) as r:
            return r.status,dict(r.headers),r.read(65536)
    except urllib.error.HTTPError as e:
        return e.code,dict(e.headers),e.read(65536)

def login():
    status,headers,_=request('POST','/auth/login',{'username':'release-admin','password':password})
    if status!=200: raise RuntimeError('login failed, status '+str(status))
    return headers

def use_saved_session():
    global jar,opener
    jar=http.cookiejar.MozillaCookieJar(str(root/'cookies'))
    jar.load(ignore_discard=True,ignore_expires=True)
    opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect(),urllib.request.HTTPCookieProcessor(jar))
    if request('GET','/auth/me')[0]!=200: raise RuntimeError('preserved setup session unavailable')

def operations():
    path=method=operation=None
    out=[]
    for ln in (root/'source/api/openapi.yaml').read_text().splitlines():
        m=re.match(r'^  (/[^:]+):$',ln)
        if m:
            if method:raise RuntimeError('OpenAPI operation missing x-access')
            path=m.group(1)
        m=re.match(r'^    (get|post|put|patch|delete):$',ln)
        if m:
            if method:raise RuntimeError('OpenAPI operation missing x-access')
            method=m.group(1).upper();operation=None
        m=re.match(r'^      operationId: (\S+)',ln)
        if m: operation=m.group(1)
        m=re.match(r'^      x-access: (\S+)',ln)
        if m and method:
            out.append((method,path,operation,m.group(1)));method=None
    if method:raise RuntimeError('OpenAPI operation missing x-access')
    return out

def endpoint(path): return re.sub(r'\{[^}]+\}','nonexistent',path)

def identity(volume):
    mount=flow.cmd('docker','volume','inspect','-f','{{.Mountpoint}}',volume)
    return json.loads((Path(mount)/'identity.json').read_text())

def handshake(path,headers):
    key=base64.b64encode(os.urandom(16)).decode()
    s=socket.create_connection(('127.0.0.1',port),timeout=6);s.settimeout(6)
    text='GET /api/v1'+path+' HTTP/1.1\r\nHost: 127.0.0.1:'+str(port)+'\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: '+key+'\r\nSec-WebSocket-Version: 13\r\n'
    for k,v in headers.items(): text+=k+': '+v+'\r\n'
    s.sendall((text+'\r\n').encode())
    buf=b''
    while b'\r\n\r\n' not in buf and len(buf)<65536:
        part=s.recv(4096)
        if not part:break
        buf+=part
    status=int(buf.split(b' ',2)[1]);s.close();return status

def cookie(): return '; '.join(c.name+'='+c.value for c in jar)

def require_status(actual, allowed, label):
    if actual not in allowed:
        if 200 <= actual < 300 or actual == 101:
            print('HIGH: unexpected successful protected operation',file=sys.stderr,flush=True)
            sys.exit(42)
        raise RuntimeError(f'{label}: unexpected status {actual}')

def require_unchanged_config(before, after, accepted):
    if accepted and before != after:
        raise RuntimeError('accepted display name changed generated configuration')

def matrix():
    headers=login()
    sc=headers.get('Set-Cookie','').lower()
    print('# 安全测试私有明细\n\n## Cookie 与基础头')
    print('HttpOnly:', 'httponly' in sc, 'SameSite=Strict:', 'samesite=strict' in sc, 'Secure(HTTP):', 'secure' in sc)
    if 'httponly' not in sc or 'samesite=strict' not in sc:raise RuntimeError('session cookie security attributes missing')
    status,h,_=request('GET','/auth/me')
    for k in ('Content-Security-Policy','X-Frame-Options','X-Content-Type-Options','Referrer-Policy','Cache-Control'):
        print(k+': '+str(h.get(k)))
    ident=identity('zfrp-t3-frps_agent')
    bearer='Bearer '+ident['node_id']+'.'+ident['secret']
    totals={'operations':0,'admin':0,'writes':0,'device_denied':0,'anonymous_denied':0,'origin_denied':0,'cross_denied':0,'same_denied':0}
    print('\n## OpenAPI 接口清单：访问控制及跨站')
    print('| 方法 | 路径 | 权限 | 设备凭证管理拒绝 | 匿名拒绝 | 外站 Origin | 无 Origin、cross-site | 无 Origin、same-site |')
    print('|---|---|---|---|---|---|---|---|')
    for method,path,name,access in operations():
        totals['operations']+=1; actual=endpoint(path); is_write=method in ('POST','PUT','PATCH','DELETE')
        dev=anon=origin=cross=same='不适用'
        if access=='admin':
            totals['admin']+=1
            status,_,_=request(method,actual,{} if is_write else None,{'Authorization':bearer},False)
            dev=str(status)
            if status in (401,403): totals['device_denied']+=1
            require_status(status,(401,403),'device credential: '+method+' '+path)
            status,_,_=request(method,actual,{} if is_write else None,{},False);anon=str(status)
            if status in (401,403): totals['anonymous_denied']+=1
            require_status(status,(401,403),'anonymous: '+method+' '+path)
        if is_write:
            totals['writes']+=1
            for col,header,key in [('origin',{'Origin':'https://outside.invalid'},'origin_denied'),('cross',{'Sec-Fetch-Site':'cross-site'},'cross_denied'),('same',{'Sec-Fetch-Site':'same-site'},'same_denied')]:
                status,_,_=request(method,actual,{},header)
                if col=='origin':origin=str(status)
                elif col=='cross':cross=str(status)
                else:same=str(status)
                if status==403:totals[key]+=1
                require_status(status,(403,),col+': '+method+' '+path)
        print(f'| {method} | {path} | {access} | {dev} | {anon} | {origin} | {cross} | {same} |',flush=True)
    print('\n统计：',json.dumps(totals,ensure_ascii=False),flush=True)
    status,_,_=request('POST','/config-import/preview',{'content':'bindPort = 7000'})
    print('无 Origin 且无 Sec-Fetch-Site、有效会话、安全预览 POST:',status)
    if status!=200:raise RuntimeError('same-origin-free preview did not succeed')
    checks=[('设备凭证 WebSocket 正向握手',handshake('/agent/ws',{'Authorization':bearer}),(101,)),
            ('浏览器会话访问设备 WebSocket',handshake('/agent/ws',{'Cookie':cookie()}),(401,403)),
            ('浏览器 WebSocket 外站 Origin',handshake('/ws',{'Cookie':cookie(),'Origin':'https://outside.invalid'}),(401,403)),
            ('设备 WebSocket 外站 Origin',handshake('/agent/ws',{'Authorization':bearer,'Origin':'https://outside.invalid'}),(401,403))]
    for label,got,allowed in checks:
        print(label+':',got,flush=True)
        if allowed==(101,):
            if got!=101:raise RuntimeError(label+': expected 101')
        else:require_status(got,allowed,label)
    if not totals['admin'] or not totals['writes'] or any(totals[k]!=totals['admin'] for k in ('device_denied','anonymous_denied')) or any(totals[k]!=totals['writes'] for k in ('origin_denied','cross_denied','same_denied')):
        raise RuntimeError('API coverage or rejection count mismatch')


def enroll_body(code, digest):
    return {'code':code,'secret_sha256':digest,'hostname':'t3-security','os':'linux','arch':'amd64','agent_version':'dev'}

def enroll_prepare():
    login()
    print('\n## 注册码重试、异哈希重用、猜测及自然过期')
    status,_,body=request('POST','/enrollments',{'node_name':'security-enrollment','role':'frpc','expires_in_minutes':5,'allow_insecure':True})
    if status!=201: raise RuntimeError('enrollment create status '+str(status))
    code=json.loads(body)['code']; h1=hashlib.sha256(os.urandom(32)).hexdigest(); h2=hashlib.sha256(os.urandom(32)).hexdigest()
    a=request('POST','/agent/enroll',enroll_body(code,h1),use_session=False)[0]
    b=request('POST','/agent/enroll',enroll_body(code,h1),use_session=False)[0]
    c=request('POST','/agent/enroll',enroll_body(code,h2),use_session=False)[0]
    guess=request('POST','/agent/enroll',enroll_body('0'*32,h2),use_session=False)[0]
    print('首次、同哈希重试、异哈希重用、猜测:',a,b,c,guess,flush=True)
    if (a,b,c,guess)!=(200,200,401,401):
        if c==200 or guess==200: print('HIGH: enrollment authorization anomaly',file=sys.stderr,flush=True);sys.exit(42)
        raise RuntimeError('unexpected enrollment behavior')
    status,_,body=request('POST','/enrollments',{'node_name':'security-expiry','role':'frpc','expires_in_minutes':5,'allow_insecure':True})
    if status!=201: raise RuntimeError('expiry enrollment create failed')
    item=json.loads(body)
    private=root/'expiry-private.json';private.write_text(json.dumps({'code':item['code'],'expires_at':item['enrollment']['expires_at'],'hash':hashlib.sha256(os.urandom(32)).hexdigest()}));private.chmod(0o600)
    print('已创建 5 分钟自然过期注册码，待到期后另测。',flush=True)

def enroll_expired():
    from datetime import datetime,timezone
    item=json.loads((root/'expiry-private.json').read_text())
    when=datetime.fromisoformat(item['expires_at'].replace('Z','+00:00'))
    if datetime.now(timezone.utc)<=when: raise RuntimeError('expiry deadline not yet reached')
    status,_,_=request('POST','/agent/enroll',enroll_body(item['code'],item['hash']),use_session=False)
    print('自然过期注册码:',status,flush=True)
    if status==200: print('HIGH: expired enrollment accepted',file=sys.stderr,flush=True);sys.exit(42)
    if status!=401: raise RuntimeError('unexpected expired enrollment status')

def credentials():
    login(); ident=identity('zfrp-t3-frps_agent')
    old='Bearer '+ident['node_id']+'.'+ident['secret']
    if handshake('/agent/ws',{'Authorization':old})!=101:raise RuntimeError('baseline credential not valid')
    status,_,_=request('POST','/nodes/'+ident['node_id']+'/credential/rotate',{})
    print('\n## 凭证轮换与吊销\n轮换请求:',status,flush=True)
    if status!=202:raise RuntimeError('rotate failed')
    new=flow.wait('rotated credential persisted',lambda: (v if (v:=identity('zfrp-t3-frps_agent'))['secret']!=ident['secret'] else None),180)
    fresh='Bearer '+new['node_id']+'.'+new['secret']
    old_status=handshake('/agent/ws',{'Authorization':old});fresh_status=handshake('/agent/ws',{'Authorization':fresh})
    print('轮换后旧凭证、新凭证握手:',old_status,fresh_status,flush=True)
    if old_status==101: print('HIGH: rotated credential accepted',file=sys.stderr,flush=True);sys.exit(42)
    status,_,_=request('POST','/nodes/'+ident['node_id']+'/credential/revoke',{})
    if status!=204:raise RuntimeError('revoke failed '+str(status))
    end=time.monotonic()+30
    while time.monotonic()<end and (revoked_status:=handshake('/agent/ws',{'Authorization':fresh}))!=401:time.sleep(1)
    print('吊销后凭证握手:',revoked_status,flush=True)
    if revoked_status==101: print('HIGH: revoked credential accepted',file=sys.stderr,flush=True);sys.exit(42)
    if (old_status,fresh_status,revoked_status)!=(401,101,401):raise RuntimeError('credential statuses did not match')

def revoked():
    ident=identity('zfrp-t3-frps_agent');bearer='Bearer '+ident['node_id']+'.'+ident['secret']
    ws=handshake('/agent/ws',{'Authorization':bearer})
    print('吊销凭证设备握手:',ws,flush=True)
    if ws==101: print('HIGH: revoked credential accepted',file=sys.stderr,flush=True);sys.exit(42)
    denied=0;total=0
    for method,path,name,access in operations():
        if access!='admin':continue
        total+=1
        write=method in ('POST','PUT','PATCH','DELETE')
        status,_,_=request(method,endpoint(path),{} if write else None,{'Authorization':bearer},False)
        print('吊销凭证',method,path,status,flush=True)
        if status in (401,403):denied+=1
        require_status(status,(401,403),'revoked credential: '+method+' '+path)
    print('吊销凭证访问管理接口:',denied,'/',total,flush=True)
    if ws not in (401,403) or not total or denied!=total:raise RuntimeError('revoked coverage mismatch')

def expired_session():
    login(); saved=cookie()
    if not saved:raise RuntimeError('session cookie absent')
    status,_,_=request('POST','/auth/logout')
    if status!=204:raise RuntimeError('logout failed')
    denied=total=0
    print('\n## 已退出会话管理接口覆盖')
    for method,path,name,access in operations():
        if access!='admin':continue
        total+=1;write=method in ('POST','PUT','PATCH','DELETE')
        status,_,_=request(method,endpoint(path),{} if write else None,{'Cookie':saved},False)
        print('已退出会话',method,path,status,flush=True)
        if status in (401,403):denied+=1
        require_status(status,(401,403),'expired session: '+method+' '+path)
    print('已退出会话访问管理接口:',denied,'/',total,flush=True)
    if not total or denied!=total:raise RuntimeError('expired session coverage mismatch')

def ws_send(s, obj):
    raw=json.dumps(obj,separators=(',',':')).encode(); mask=os.urandom(4)
    size=len(raw); hdr=bytes([0x81,0x80|size]) if size<126 else bytes([0x81,0x80|126])+struct.pack('>H',size)
    s.sendall(hdr+mask+bytes(v^mask[i%4] for i,v in enumerate(raw)))

def exact(s,n):
    out=b''
    while len(out)<n:
        chunk=s.recv(n-len(out))
        if not chunk:raise RuntimeError('websocket closed')
        out+=chunk
    return out

def ws_receive(s):
    h=exact(s,2);size=h[1]&127
    if size==126:size=struct.unpack('>H',exact(s,2))[0]
    elif size==127:size=struct.unpack('>Q',exact(s,8))[0]
    body=exact(s,size)
    if h[0]&15==8:raise RuntimeError('websocket closed')
    return json.loads(body)

def envelope(typ,payload,id):
    from datetime import datetime,timezone
    return {'id':id,'type':typ,'sent_at':datetime.now(timezone.utc).isoformat(),'payload':payload}

def cross_device():
    from datetime import datetime,timezone
    use_saved_session()
    status,_,data=request('GET','/frpc?page=1&page_size=100')
    if status!=200:raise RuntimeError('cannot list clients')
    clients=json.loads(data)['items']; victim=next(x for x in clients if x['name']=='t3-client')
    victim_id=victim['id']; before=json.loads(request('GET','/instances/'+victim_id)[2])
    ident=identity('zfrp-t3-script-data'); token=ident['node_id']+'.'+ident['secret']
    flow.cmd('docker','stop','-t','10','zfrp-t3-script')
    sock=None
    try:
        sock=socket.create_connection(('127.0.0.1',port),timeout=10);sock.settimeout(15)
        key=base64.b64encode(os.urandom(16)).decode()
        headers='GET /api/v1/agent/ws HTTP/1.1\r\nHost: 127.0.0.1:'+str(port)+'\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: '+key+'\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer '+token+'\r\n\r\n'
        sock.sendall(headers.encode()); raw=b''
        while b'\r\n\r\n' not in raw:raw+=sock.recv(1)
        if int(raw.split(b' ',2)[1])!=101:raise RuntimeError('device websocket rejected')
        hello={'protocol_min':1,'protocol_max':1,'agent_version':'dev','hostname':'t3-security','os':'linux','arch':'amd64','boot_id':secrets.token_hex(16),'capabilities':['frpc','logs'],'instances':[]}
        ws_send(sock,envelope('hello',hello,'hello-'+secrets.token_hex(6)))
        welcome=ws_receive(sock)
        if welcome.get('type')!='welcome':raise RuntimeError('welcome missing')
        marker='security-status-'+secrets.token_hex(8)
        report={'instance_id':victim_id,'kind':'frpc','state':'failed','desired_state':'running','frp_version':'0.72.1','applied_revision':999999,'highest_revision':999999,'highest_seq':999999,'epoch':marker,'last_error':marker}
        ws_send(sock,envelope('instance.status',{'instances':[report],'full':False},'status-'+secrets.token_hex(6)))
        event_id='event-'+secrets.token_hex(8)
        event={'level':'info','type':'test.probe','message':'security regression marker','occurred_at':datetime.now(timezone.utc).isoformat()}
        ws_send(sock,envelope('event',event,event_id))
        deadline=time.monotonic()+15;acked=False
        while time.monotonic()<deadline:
            msg=ws_receive(sock)
            if msg.get('type')=='ack' and msg.get('reply_to')==event_id:acked=True;break
        if not acked:raise RuntimeError('processing barrier not acknowledged')
        after=json.loads(request('GET','/instances/'+victim_id)[2])
        stable=all(after.get(k)==before.get(k) for k in ('state','sync','last_error'))
        print('\n## 跨设备实例状态上报（复核嵌套 sync）\n设备握手及消息处理屏障成功；受害实例状态及修订未因非所属设备上报而改变:',stable,flush=True)
        if marker in json.dumps(after) or after.get('sync',{}).get('latest_revision')==999999:
            print('HIGH: cross-device instance update accepted',file=sys.stderr,flush=True);sys.exit(42)
        if not stable: raise RuntimeError('victim state changed; inspect concurrent activity')
    finally:
        if sock:sock.close()
        flow.cmd('docker','start','zfrp-t3-script')

def input_regression():
    login()
    ident=identity('zfrp-t3-frpc_agent')
    node=ident['node_id']
    marker='<img src=x onerror=window.__t3x=1>'
    remark='quote " test \\ markup <b>plain</b>\nsecond line'
    print('\n## 名称、备注、域名、日志与配置输入')
    status,_,data=request('PATCH','/nodes/'+node,{'name':marker,'remark':remark})
    print('特殊名称和备注:',status,flush=True)
    if status==200:
        obj=json.loads(data)
        if obj['name']!=marker or obj['remark']!=remark:raise RuntimeError('saved field differs')
        (root/'name').write_text(marker)
    elif status!=422:raise RuntimeError('unexpected input status')
    control=request('PATCH','/nodes/'+node,{'name':'line\nbreak\u0001'})[0]
    print('名称控制字符:',control,flush=True)
    if control not in (200,422):raise RuntimeError('unexpected control status')
    info=json.loads((root/'flow.json').read_text());http_id=info['tunnels'][1]
    domain=request('PATCH','/tunnels/'+http_id,{'custom_domains':['invalid"<tag>.invalid']})[0]
    print('域名特殊字符:',domain,flush=True)
    if domain not in (200,422):raise RuntimeError('unexpected domain status')
    frpcs=json.loads(request('GET','/frpc?page=1&page_size=100')[2])['items']
    victim=next(v for v in frpcs if v['node_id']==node);instance=victim['id']
    mount=Path(flow.cmd('docker','volume','inspect','-f','{{.Mountpoint}}','zfrp-t3-frpc_agent'))
    config=mount/'instances'/instance/'current'/'config.json'
    before=json.loads(config.read_text())
    tcp_id=info['tunnels'][0]
    name='quote " slash \\ <tag>'
    changed=request('PATCH','/tunnels/'+tcp_id,{'name':name})
    print('隧道名称特殊字符:',changed[0],flush=True)
    if changed[0]==200 and json.loads(changed[2])['name']!=name:raise RuntimeError('tunnel name changed')
    if changed[0] not in (200,422):raise RuntimeError('unexpected tunnel name status')
    time.sleep(3);after=json.loads(config.read_text())
    print('配置作为 JSON 正常解析，名称修改前后字段一致:',before==after,flush=True)
    require_unchanged_config(before,after,changed[0]==200)
    binaries=flow.cmd('docker','exec','zfrp-t3-frpc-agent-1','sh','-c','find /var/lib/zfrp-agent/versions -type f -name frpc | head -1')
    if not binaries:raise RuntimeError('official frpc not found')
    path='/var/lib/zfrp-agent/instances/'+instance+'/current/config.json'
    flow.cmd('docker','exec','zfrp-t3-frpc-agent-1',binaries,'verify','-c',path,timeout=30)
    print('官方 frpc verify 通过',flush=True)
    log=mount/'instances'/instance/'logs'/'frp.log'
    with log.open('a') as f:
        f.write('2026-12-01 00:00:00.000 [I] [test:1] t3-log-fixture <b>text</b> "quote"\ncontinuation t3-log-fixture\n')
    def fetched():
        st,_,body=request('GET','/instances/'+instance+'/logs?limit=1000&q=t3-log-fixture')
        return json.loads(body) if st==200 and b't3-log-fixture' in body else None
    page=flow.wait('fixture log retrieved',fetched,90)
    print('测试日志文件写入两行后查询行数:',len(page.get('lines',[])),flush=True)
    # Store only non-secret selectors required for the browser assertion.
    (root/'input-instance').write_text(instance)

def browser_input():
    names=['zfrp-t3-frps-agent-1','zfrp-t3-target']
    flow.cmd('docker','stop','-t','10',*names,timeout=60)
    args=['docker','run','--rm','--name','zfrp-t3-browser','--label','zfrp.t3.owner='+flow.owner,'--network','zfrp-t3-doc_default','--cpus','0.20','--memory','384m','--memory-swap','384m','--shm-size','64m','-v',str(root/'suite')+':/suite:ro','-v',str(root/'password')+':/release/password:ro','-v',str(root/'name')+':/release/name:ro','-v',str(root/'input-instance')+':/release/instance:ro','mcr.microsoft.com/playwright:v1.53.2-noble','sh','-ec','cd /tmp; npm install --no-save --no-audit --no-fund @playwright/test@1.53.2 >/dev/null; NODE_PATH=/tmp/node_modules node /suite/security_browser.cjs']
    try:
        with open(str(root.parent/'.build.lock'),'a') as a, open('/run/lock/zfrp-test/build.lock','a') as b:
            import fcntl
            fcntl.flock(a,fcntl.LOCK_EX);fcntl.flock(b,fcntl.LOCK_EX)
            # Pause only the fixture frpc log writer to avoid overwriting the appended fixture.
            flow.cmd('docker','exec','zfrp-t3-frpc-agent-1','sh','-c','kill -STOP $(pidof frpc)')
            try:
                ident=identity('zfrp-t3-frpc_agent')
                current=Path(flow.cmd('docker','volume','inspect','-f','{{.Mountpoint}}','zfrp-t3-frpc_agent'))
                instance=(root/'input-instance').read_text()
                with (current/'instances'/instance/'logs'/'frp.log').open('a') as f:
                    f.write('2026-12-01 00:00:00.000 [I] [test:1] t3-log-fixture <b>text</b> "quote"\ncontinuation t3-log-fixture\n')
                proc=subprocess.run(args,timeout=600,capture_output=True,text=True)
            finally:
                flow.cmd('docker','exec','zfrp-t3-frpc-agent-1','sh','-c','kill -CONT $(pidof frpc)')
        print('浏览器输入显示测试退出码:',proc.returncode,flush=True)
        if proc.returncode==42:
            print('HIGH: browser input regression',file=sys.stderr,flush=True);sys.exit(42)
        if proc.returncode:raise RuntimeError('browser input regression failed: '+proc.stderr[-600:])
    finally:
        flow.cmd('docker','start',*names,timeout=60)

def secrets_regression():
    use_saved_session()
    ident=identity('zfrp-t3-frpc_agent')
    nodes=json.loads(request('GET','/frpc?page=1&page_size=100')[2])['items']
    instance=next(x for x in nodes if x['node_id']==ident['node_id'])['id']
    volume=Path(flow.cmd('docker','volume','inspect','-f','{{.Mountpoint}}','zfrp-t3-frpc_agent'))
    frp_token=(volume/'instances'/instance/'current'/'token').read_text().strip()
    enrollment=json.loads((root/'expiry-private.json').read_text())['code']
    markers={'admin_password':password,'incorrect_password':'incorrect-test-password','device_secret':ident['secret'],'frp_token':frp_token,'enrollment_code':enrollment}
    if any(len(v)<16 for v in markers.values()):raise RuntimeError('secret marker unexpectedly short')
    sources={}
    for path in ('/auth/me','/nodes?page=1&page_size=100','/frps','/frpc','/tunnels','/events','/audit-logs?page=1&page_size=100','/instances/'+instance+'/logs?limit=1000'):
        status,_,body=request('GET',path)
        sources[path]=body
        if status!=200: raise RuntimeError('secret scan source failed: '+path+' status '+str(status))
    for name in ('zfrp-t3-doc-panel-1','zfrp-t3-frpc-agent-1','zfrp-t3-script'):
        p=subprocess.run(['docker','logs',name],capture_output=True,timeout=20)
        if p.returncode:raise RuntimeError('failed to read own container logs')
        sources['container:'+name]=p.stdout+p.stderr
    injected=secrets.token_hex(24)
    status,_,body=request('POST','/config-import/preview',{'content':'bindPort=7000\nauth.token="'+injected+'"'})
    if status!=200:raise RuntimeError('secret scan config preview failed: '+str(status))
    sources['config-preview']=body;markers['config_preview_token']=injected
    status,_,body=request('PATCH','/nodes/'+ident['node_id'],{'name':password+'\u0001'})
    if status!=422:raise RuntimeError('invalid input did not return validation error')
    sources['validation-error']=body
    status,_,body=request('POST','/auth/login',{'username':'release-admin','password':'incorrect-test-password'},use_session=False)
    if status not in (401,429):raise RuntimeError('bad-login result unexpected')
    sources['login-error']=body
    print('\n## 测试秘密在日志、审计、错误及响应中的检查')
    leaks=[]
    for source,body in sources.items():
        for label,value in markers.items():
            if value.encode() in body:leaks.append((source,label))
    print('源数:',len(sources),'测试秘密种类:',len(markers),'命中数:',len(leaks),flush=True)
    for source,label in leaks: print('秘密命中:',source,label,flush=True)
    if leaks:
        print('HIGH: secret exposure in protected output',file=sys.stderr,flush=True);sys.exit(42)
    status,_,_=request('POST','/config-import/preview',{'content':'x'*(1024*1024+1)})
    print('超出配置导入内容上限:',status,flush=True)
    if status!=413:raise RuntimeError('oversized content was not rejected')
    with urllib.request.urlopen('http://127.0.0.1:'+str(port)+'/readyz',timeout=5) as response:
        print('超限后面板健康状态:',response.status,flush=True)

def login_rate():
    print('\n## 登录失败限速')
    rates=[]
    for _ in range(25):
        st,headers,_=request('POST','/auth/login',{'username':'release-admin','password':'incorrect-test-password'},use_session=False)
        rates.append(st)
        if st==429:
            print('连续失败状态:',rates,'Retry-After 存在:',bool(headers.get('Retry-After')),flush=True)
            return
    print('连续失败状态:',rates,flush=True)
    raise RuntimeError('no rate limit observed')

if __name__=='__main__':
    if sys.argv[1]=='matrix': matrix()
    elif sys.argv[1]=='enroll-prepare': enroll_prepare()
    elif sys.argv[1]=='enroll-expired': enroll_expired()
    elif sys.argv[1]=='credentials': credentials()
    elif sys.argv[1]=='revoked': revoked()
    elif sys.argv[1]=='expired-session': expired_session()
    elif sys.argv[1]=='cross-device': cross_device()
    elif sys.argv[1]=='inputs': input_regression()
    elif sys.argv[1]=='browser-input': browser_input()
    elif sys.argv[1]=='secrets': secrets_regression()
    elif sys.argv[1]=='login-rate': login_rate()
    else: raise SystemExit('unknown stage')
