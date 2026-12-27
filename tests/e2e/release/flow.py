"""Real devices and traffic, run only on the isolated test host."""
import base64
import hashlib
import hmac
import http.client
import secrets
import struct
import http.cookiejar
import json
import os
from pathlib import Path
import socket
import subprocess
import time
import urllib.error
import urllib.request

root = Path(os.environ['T3_DIR'])
source = root / 'source' / 'deploy'
owner = 't3-release-acceptance'
network = 'zfrp-t3-doc_default'
image = 'zfrp-t3-doc:local'
port = (root/'port').read_text().strip()
base = 'http://127.0.0.1:' + port + '/api/v1'
jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))

def cmd(*args, capture=True, timeout=120):
    p = subprocess.run(args, cwd=source, text=True, capture_output=capture, timeout=timeout)
    if p.returncode:
        raise RuntimeError(f"{args[0:3]} failed ({p.returncode}): {(p.stderr or '')[-1000:]}")
    return p.stdout.strip() if capture else ''

def api(method, path, value=None, expected=200):
    data = json.dumps(value).encode() if value is not None else None
    req = urllib.request.Request(base+path, data=data, method=method, headers={'Content-Type': 'application/json'})
    try:
        with opener.open(req, timeout=10) as resp:
            body = resp.read()
            status = resp.status
    except urllib.error.HTTPError as exc:
        status = exc.code
        body = exc.read()
    if status != expected:
        raise AssertionError(f'{method} {path}: HTTP {status} expected {expected}; body={body[:500]!r}')
    return json.loads(body) if body else None

def wait(label, predicate, seconds=240):
    end = time.monotonic()+seconds
    last = None
    while time.monotonic() < end:
        try:
            value = predicate()
            if value:
                print('PASS:', label, flush=True)
                return value
        except (OSError, ValueError, AssertionError, urllib.error.URLError, http.client.HTTPException) as exc:
            last = exc
        time.sleep(2)
    raise RuntimeError(f'{label} timed out: {last}')

def login():
    api('POST', '/auth/login', {'username':'release-admin','password':(root/'password').read_text()}, 200)

def nodes():
    return {n['name']:n for n in api('GET','/nodes?page=1&page_size=100')['items']}

def agent_data(role):
    assert role in ('frps', 'frpc')
    return root/('agent-'+role)/'data'


def create_agents():
    # The long-lived containers total 0.62 CPU and 832 MiB including target.
    limits = root/'limits.yaml'
    limits.write_text(limits.read_text().replace('cpus: 0.5', 'cpus: 0.24').replace('mem_limit: 512m','mem_limit: 256m'))
    cmd('docker','update','--cpus','0.24','--memory','256m','--memory-swap','256m','zfrp-t3-doc-panel-1')
    login()
    for role in ('frps','frpc'):
        directory = root/('agent-'+role)
        override = directory/'override.yaml'
        if not override.exists():
            code = api('POST','/enrollments',{'node_name':'compose-'+role,'role':role,'allow_insecure':True},201)['code']
            directory.mkdir(mode=0o700, exist_ok=True)

        ports = "\n    ports: !override\n      - '127.0.0.1::12001'\n      - '127.0.0.1::12080'" if role == 'frps' else ''
        if not override.exists():
            override.touch(mode=0o600)
            override.write_text(f'''services:
  agent:
    image: {image}
    environment:
      ZFRP_PANEL_URL: "http://panel:8080"
      ZFRP_ALLOW_INSECURE: "true"
      ZFRP_ENROLL_CODE: {json.dumps(code)}
    network_mode: !reset null
    networks:
      default:
        aliases: [t3-{role}]
    volumes: !override ["{agent_data(role)}:/var/lib/zfrp-agent"]
    cpus: 0.12
    mem_limit: 192m
    labels:
      zfrp.t3.owner: {owner}{ports}
  agent-init:
    image: {image}
    volumes: !override ["{agent_data(role)}:/data"]
    cpus: 0.15
    mem_limit: 96m
    labels:
      zfrp.t3.owner: {owner}
networks:
  default:
    external: true
    name: {network}
''')
        args = ['docker','compose','-p','zfrp-t3-'+role,'--env-file','/dev/null','-f',str(source/'docker-compose.agent.yml'),'-f',str(override)]
        cmd(*args,'up','-d','--pull','never')
        wait('compose '+role+' online',lambda: nodes().get('compose-'+role,{}).get('online'))
        override.write_text('\n'.join(line for line in override.read_text().splitlines() if not line.lstrip().startswith('ZFRP_ENROLL_CODE:'))+'\n')
        cmd(*args,'up','-d','--pull','never','--force-recreate')
        wait('compose '+role+' reconnected without enrollment code',lambda: nodes().get('compose-'+role,{}).get('online'))
    code = api('POST','/enrollments',{'node_name':'script-frpc','role':'frpc','allow_insecure':True},201)['code']
    private = root/'script-private'; private.mkdir(mode=0o700)
    (private/'code').write_text(code); (private/'code').chmod(0o600)
    cmd('docker','volume','create','--label',f'zfrp.t3.owner={owner}','zfrp-t3-script-data')
    shell = '''set -eu
if [ ! -x /usr/local/bin/zfrp ]; then
  apk add --no-cache curl >/dev/null
  curl -fsS http://panel:8080/api/v1/agent/install.sh -o /tmp/install.sh
  sh /tmp/install.sh --panel http://panel:8080 --allow-insecure --enroll --code-file /release/code
fi
set -a; . /etc/zfrp-agent/agent.env; set +a
exec /usr/local/bin/zfrp agent
'''
    cmd('docker','run','-d','--name','zfrp-t3-script','--label',f'zfrp.t3.owner={owner}', '--network',network,'--cpus','0.10','--memory','128m','--memory-swap','128m','-v',str(private)+':/release:ro','-v','zfrp-t3-script-data:/var/lib/zfrp-agent','alpine:3.24','sh','-ec',shell)
    wait('script installed device online',lambda: nodes().get('script-frpc',{}).get('online'))
    # Remove one-time code from the installed agent configuration after use.
    cmd('docker','exec','zfrp-t3-script','sed','-i','/ZFRP_ENROLL_CODE=/d','/etc/zfrp-agent/agent.env')
    (private/'code').unlink()
    cmd('docker','run','-d','--name','zfrp-t3-target','--label',f'zfrp.t3.owner={owner}','--network',network,'--cpus','0.04','--memory','64m','--memory-swap','64m','-v',str(root/'suite'/'target.py')+':/target.py:ro','python:3.13-alpine','python','-u','/target.py')


def ports():
    result = {}
    for internal in (12001,12080):
        val = cmd('docker','port','zfrp-t3-frps-agent-1',str(internal)+'/tcp')
        result[internal] = int(val.rsplit(':',1)[-1])
    return result

def tcp(p):
    with socket.create_connection(('127.0.0.1', p), timeout=2) as s:
        s.sendall(b't3-ping'); return s.recv(64) == b'tcp:t3-ping'

def web(p):
    c = http.client.HTTPConnection('127.0.0.1',p,timeout=2)
    try:
        c.request('GET','/',headers={'Host':'t3.invalid'})
        r=c.getresponse(); return r.status==200 and r.read()==b't3-http-ok'
    finally: c.close()

def closed(probe, p):
    try: return not probe(p)
    except (OSError, http.client.HTTPException): return True

def flow():
    login()
    ns=nodes()
    server=api('POST','/frps',{'node_id':ns['compose-frps']['id'],'name':'t3-server','public_host':'t3-frps','bind_addr':'0.0.0.0','bind_port':17000,'vhost_http_port':12080,'frp_version':'0.72.1'},201)
    client=api('POST','/frpc',{'node_id':ns['compose-frpc']['id'],'frps_id':server['id'],'name':'t3-client','frp_version':'0.72.1'},201)
    for item in (server, client):
        wait('instance running and synced',lambda item=item: (v if (v:=api('GET','/instances/'+item['id']))['state']=='running' and v['sync']['status']=='synced' else None), 300)
    ip=cmd('docker','inspect','-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}','zfrp-t3-target')
    tunnels=[]
    for fields in ({'name':'t3-tcp','type':'tcp','local_ip':ip,'local_port':9001,'remote_port':12001}, {'name':'t3-http','type':'http','local_ip':ip,'local_port':9003,'custom_domains':['t3.invalid']}):
        tunnels.append(api('POST','/tunnels',{'frpc_id':client['id'],**fields},201)['id'])
    p=ports()
    wait('external TCP and HTTP traffic',lambda: tcp(p[12001]) and web(p[12080]))
    for action in ('disable','enable'):
        result=api('POST','/tunnels/batch',{'action':action,'ids':tunnels})
        assert sorted(result['succeeded'])==sorted(tunnels) and not result['failed'], result
        wait('traffic '+action,lambda: (closed(tcp,p[12001]) and closed(web,p[12080])) if action=='disable' else (tcp(p[12001]) and web(p[12080])))
    (root/'flow.json').write_text(json.dumps({'nodes':[ns['compose-frps']['id'],ns['compose-frpc']['id'],ns['script-frpc']['id']],'ports':p,'tunnels':tunnels}))
    with socket.create_connection(('127.0.0.1',p[12001]),timeout=5) as stream:
        stream.settimeout(10)
        stream.sendall(b'before-restart'); assert stream.recv(64) == b'tcp:before-restart'
        cmd('docker','restart','-t','10','zfrp-t3-doc-panel-1',timeout=60)
        stream.sendall(b'after-restart'); assert stream.recv(64) == b'tcp:after-restart'
        print('PASS: established tunnel stream survived panel restart',flush=True)
    wait('devices reconnected after panel restart',lambda: all(nodes().get(name,{}).get('online') for name in ('compose-frps','compose-frpc','script-frpc')),180)
    wait('traffic after panel restart',lambda: tcp(p[12001]) and web(p[12080]))


def totp_code(secret):
    key = base64.b32decode(secret + '=' * ((-len(secret)) % 8))
    digest = hmac.new(key, struct.pack('>Q',int(time.time())//30), hashlib.sha1).digest()
    offset = digest[-1] & 15
    return f"{(struct.unpack('>I',digest[offset:offset+4])[0] & 0x7fffffff) % 1000000:06d}"

def backup_and_restore():
    login()
    password=(root/'password').read_text()
    setup=api('POST','/auth/totp/setup',{'password':password})
    recovery=api('POST','/auth/totp/enable',{'code':totp_code(setup['secret'])})['codes']
    assert len(recovery)>=3
    recoveryfile=root/'recovery-private.json'
    recoveryfile.write_text(json.dumps(recovery)); recoveryfile.chmod(0o600)
    api('POST','/auth/logout',expected=204)
    api('POST','/auth/login',{'username':'release-admin','password':password,'totp_code':recovery[0]})
    print('PASS: recovery code login',flush=True)
    phrase=secrets.token_hex(24)
    backup=api('POST','/backups',{'passphrase':phrase},202)
    wait('encrypted backup complete',lambda: next((v for v in api('GET','/backups?page=1&page_size=100')['items'] if v['id']==backup['id'] and v['status']=='succeeded'),None),180)
    inp=root/'restore-input'; inp.mkdir(mode=0o755)
    with opener.open(base+'/backups/'+backup['id']+'/download',timeout=30) as r:
        archive=inp/'backup.zfrpbak'; archive.write_bytes(r.read())
    assert archive.stat().st_size>0
    archive.chmod(0o644)
    phrasefile=root/'backup-passphrase'; phrasefile.write_text(phrase); phrasefile.chmod(0o600)
    print('PASS: downloaded encrypted backup',flush=True)
    override=root/'restore.yaml'
    restored=root/'restored-data'
    assert not restored.exists()
    override.write_text(f'''services:
  panel:
    volumes: !override ["{restored}:/data"]
  panel-init:
    volumes: !override ["{restored}:/data"]
''')
    compose=['docker','compose','--env-file','/dev/null','-p','zfrp-t3-doc','-f',str(source/'docker-compose.yml'),'-f',str(root/'limits.yaml'),'-f',str(override)]
    cmd(*compose,'stop','panel',timeout=90)
    cmd(*compose,'run','--rm','--no-deps','-T','panel-init',timeout=90)
    args=compose+['run','--rm','--no-deps','-T','-v',str(inp)+':/restore:ro','panel','restore-offline','/restore/backup.zfrpbak']
    result=subprocess.run(args,input=phrase+'\n',text=True,cwd=source,capture_output=True,timeout=180)
    if result.returncode: raise RuntimeError(f'offline restore failed: {result.stderr[-1000:]}')
    print('PASS: offline restore into a fresh bind directory',flush=True)
    cmd(*compose,'up','-d','--no-build',timeout=90)
    def restored_login():
        try: return api('POST','/auth/login',{'username':'release-admin','password':password,'totp_code':recovery[1]})
        except (OSError,urllib.error.URLError): return None
    wait('restored administrator login with an unused recovery code',restored_login,120)
    meta=json.loads((root/'flow.json').read_text())
    wait('restored devices reconnect',lambda: all(any(n['id']==i and n['online'] for n in nodes().values()) for i in meta['nodes']),180)
    p={int(k):v for k,v in meta['ports'].items()}
    wait('restored tunnels carry traffic',lambda: tcp(p[12001]) and web(p[12080]))
    api('POST','/auth/totp/disable',{'password':password,'code':recovery[2]},204)
    print('PASS: two-factor disabled after recovery test',flush=True)
    # Normal panel down must keep the replacement bind directory.
    for name in ('zfrp-t3-frps-agent-1','zfrp-t3-frpc-agent-1','zfrp-t3-script','zfrp-t3-target'):
        cmd('docker','network','disconnect',network,name)
    cmd(*compose,'down',timeout=90)
    assert (restored/'zfrp.db').is_file() and (restored/'secret.key').is_file()
    cmd(*compose,'up','-d','--no-build',timeout=90)
    for name, alias in (('zfrp-t3-frps-agent-1','t3-frps'),('zfrp-t3-frpc-agent-1','t3-frpc'),('zfrp-t3-script','t3-script'),('zfrp-t3-target','t3-target')):
        cmd('docker','network','connect','--alias',alias,network,name)
    wait('panel data survived default uninstall',lambda: api('POST','/auth/login',{'username':'release-admin','password':password}) is not None,120)
    wait('devices reconnect after default uninstall',lambda: all(any(n['id']==i and n['online'] for n in nodes().values()) for i in meta['nodes']),180)
    p=ports()  # Docker may reallocate published ports after network reattachment.
    wait('tunnels work after default uninstall',lambda: tcp(p[12001]) and web(p[12080]))


def uninstall_retains_data():
    def identity(volume):
        assert cmd('docker','volume','inspect','-f','{{index .Labels "zfrp.t3.owner"}}',volume)==owner
        mount=cmd('docker','volume','inspect','-f','{{.Mountpoint}}',volume)
        return hashlib.sha256((Path(mount)/'identity.json').read_bytes()).digest()
    for role in ('frps','frpc'):
        credential=agent_data(role)/'identity.json'
        before=hashlib.sha256(credential.read_bytes()).digest()
        directory=root/('agent-'+role)
        args=['docker','compose','-p','zfrp-t3-'+role,'--env-file','/dev/null','-f',str(source/'docker-compose.agent.yml'),'-f',str(directory/'override.yaml')]
        cmd(*args,'down',timeout=90)
        assert hashlib.sha256(credential.read_bytes()).digest()==before
        print('PASS: compose '+role+' uninstall retained credential',flush=True)
    before=identity('zfrp-t3-script-data')
    cmd('docker','exec','zfrp-t3-script','sh','/tmp/install.sh','--uninstall')
    cmd('docker','stop','-t','10','zfrp-t3-script')
    assert identity('zfrp-t3-script-data')==before
    print('PASS: script uninstall retained credential',flush=True)

if __name__=='__main__':
    import sys
    if sys.argv[1]=='agents': create_agents()
    elif sys.argv[1]=='traffic': flow()
    elif sys.argv[1]=='restore': backup_and_restore()
    elif sys.argv[1]=='uninstall': uninstall_retains_data()
    elif sys.argv[1]=='verify':
        login()
        p=ports()
        wait('tunnels work after default uninstall',lambda: tcp(p[12001]) and web(p[12080]))
    else: raise SystemExit('unknown stage')
