"""Exercise HTTPS proxies and actual agent/browser WebSocket paths."""
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import ssl
import socket
import urllib.request
import time
import flow

root=flow.root
owner=flow.owner
cmd=flow.cmd
net='zfrp-t3-proxy-net'
proxy_name='zfrp-t3-proxy'


def prepare():
    inspect=json.loads(cmd('docker','network','inspect',*cmd('docker','network','ls','-q').split()))
    used=[]
    for item in inspect:
        for cfg in item.get('IPAM',{}).get('Config') or []:
            try: used.append(ipaddress.ip_network(cfg['Subnet']))
            except (KeyError,ValueError): pass
    for n in range(0,255):
        subnet=ipaddress.ip_network(f'10.224.{n}.0/24')
        if not any(subnet.overlaps(u) for u in used if u.version==4): break
    else: raise RuntimeError('No non-overlapping test subnet')
    (root/'proxy-subnet').write_text(str(subnet))
    cmd('docker','network','create','--label',f'zfrp.t3.owner={owner}','--subnet',str(subnet),net)
    cert=root/'proxy-cert'; cert.mkdir(mode=0o700)
    cmd('openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','2','-keyout',str(cert/'key.pem'),'-out',str(cert/'fullchain.pem'),'-subj','/CN=panel.t3.invalid','-addext','subjectAltName=DNS:panel.t3.invalid',timeout=30)
    # TLS container runs without root privileges where feasible; only this test directory is readable.
    cert.chmod(0o755); (cert/'key.pem').chmod(0o644)
    env=flow.source/'.env'
    lines=[line for line in env.read_text().splitlines() if not line.startswith(('ZFRP_PUBLIC_URL=','ZFRP_TRUSTED_PROXIES='))]
    lines += ['ZFRP_PUBLIC_URL=https://panel.t3.invalid',f'ZFRP_TRUSTED_PROXIES={subnet.network_address+2}/32']
    env.write_text('\n'.join(lines)+'\n')
    compose=['docker','compose','-p','zfrp-t3-doc','-f',str(flow.source/'compose.yaml'),'-f',str(root/'limits.yaml')]
    if (root/'restore.yaml').exists():compose+=['-f',str(root/'restore.yaml')]
    cmd(*compose,'up','-d','--no-build',timeout=90)
    cmd('docker','network','connect','--ip',str(subnet.network_address+10),'--alias','panel',net,'zfrp-t3-doc-panel-1')
    cmd('docker','network','connect','--ip',str(subnet.network_address+4),net,'zfrp-t3-script')
    # Install the explicitly trusted test CA into the script-installed device only.
    cmd('docker','cp',str(cert/'fullchain.pem'),'zfrp-t3-script:/tmp/t3-ca.pem')
    cmd('docker','exec','zfrp-t3-script','sh','-c',"cat /tmp/t3-ca.pem >> /etc/ssl/certs/ca-certificates.crt; sed -i 's|^ZFRP_PANEL_URL=.*|ZFRP_PANEL_URL=https://panel.t3.invalid|' /etc/zfrp-agent/agent.env")
    print('PASS: private proxy network and trusted test CA configured',flush=True)


def require_nginx_limit_log(stdout, stderr):
    lines=(stdout+'\n'+stderr).splitlines()
    if not any('limiting requests' in line and 'zfrp_agent_bootstrap' in line for line in lines):
        raise RuntimeError('nginx rate limit log evidence absent')

def up(kind):
    subnet=ipaddress.ip_network((root/'proxy-subnet').read_text())
    cert=root/'proxy-cert'
    if kind=='nginx':
        config=root/'nginx.conf'
        config.write_text('''events { worker_connections 1024; }
http {
  map $http_upgrade $zfrp_connection { default upgrade; '' close; }
  limit_req_zone $binary_remote_addr zone=zfrp_agent_bootstrap:10m rate=10r/s;
  server {
    listen 443 ssl; server_name panel.t3.invalid;
    ssl_certificate /cert/fullchain.pem; ssl_certificate_key /cert/key.pem;
    client_max_body_size 1g; proxy_http_version 1.1;
    proxy_set_header Host $http_host; proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme; proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $zfrp_connection; proxy_read_timeout 120s; proxy_request_buffering off;
    location = /api/v1/backups/restore { proxy_read_timeout 15m; proxy_pass http://panel:8080; }
    location ~ ^/api/v1/agent/(download/|enroll$) { limit_req zone=zfrp_agent_bootstrap burst=120 nodelay; limit_req_status 429; proxy_pass http://panel:8080; }
    location / { proxy_pass http://panel:8080; }
  }
}
''')
        args=['-v',str(config)+':/etc/nginx/nginx.conf:ro','nginx:alpine']
    else:
        config=root/'Caddyfile'
        config.write_text('panel.t3.invalid {\n  tls /cert/fullchain.pem /cert/key.pem\n  reverse_proxy panel:8080\n}\n')
        args=['-v',str(config)+':/etc/caddy/Caddyfile:ro','caddy:2-alpine']
    cmd('docker','run','-d','--name',proxy_name,'--label',f'zfrp.t3.owner={owner}','--network',net,'--network-alias','panel.t3.invalid','--ip',str(subnet.network_address+2),'--cpus','0.08','--memory','64m','--memory-swap','64m','-p','127.0.0.1::443','-v',str(cert)+':/cert:ro',*args,timeout=120)
    published=cmd('docker','port',proxy_name,'443/tcp').rsplit(':',1)[-1]
    flow.base='https://panel.t3.invalid:'+published+'/api/v1'
    original_getaddrinfo=socket.getaddrinfo
    def local_resolve(host, *args, **kwargs):
        return original_getaddrinfo('127.0.0.1' if host=='panel.t3.invalid' else host, *args, **kwargs)
    socket.getaddrinfo=local_resolve
    flow.opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),urllib.request.HTTPSHandler(context=ssl._create_unverified_context()),urllib.request.HTTPCookieProcessor(flow.jar))
    flow.wait(kind+' proxy HTTPS ready',lambda: (flow.login() or True),60)
    cmd('docker','stop','-t','10','zfrp-t3-script')
    flow.wait(kind+' script device disconnected',lambda: not flow.nodes().get('script-frpc',{}).get('online'),120)
    cmd('docker','start','zfrp-t3-script')
    flow.wait(kind+' real device WebSocket connected',lambda: flow.nodes().get('script-frpc',{}).get('online'),180)
    # Free device budgets before starting an actual Chromium process.
    names=['zfrp-t3-frps-agent-1','zfrp-t3-frpc-agent-1','zfrp-t3-script','zfrp-t3-target']
    cmd('docker','stop','-t','10',*names,timeout=90)
    args=['docker','run','--rm','--name','zfrp-t3-browser','--label',f'zfrp.t3.owner={owner}','--network',net,'--ip',str(subnet.network_address+3),'--cpus','0.20','--memory','384m','--memory-swap','384m','--shm-size','64m','-e',f'T3_EXPECT_IP={subnet.network_address+3}','-e',f'T3_PROXY={kind}','-v',str(root/'suite')+':/suite:ro','-v',str(root/'password')+':/release/password:ro','mcr.microsoft.com/playwright:v1.53.2-noble','sh','-ec','cd /tmp; npm install --no-save --no-audit --no-fund @playwright/test@1.53.2 >/dev/null; NODE_PATH=/tmp/node_modules node /suite/browser.cjs']
    try:
        # Browser tests and package installation are bounded and serialized with heavy work.
        with open(str(root.parent/'.build.lock'),'a') as a, open('/run/lock/zfrp-test/build.lock','a') as b:
            import fcntl
            fcntl.flock(a,fcntl.LOCK_EX); fcntl.flock(b,fcntl.LOCK_EX)
            cmd(*args,timeout=600,capture=False)
    finally:
        cmd('docker','start',*names,timeout=90)
    if kind=='nginx':
        logs=subprocess.run(['docker','logs',proxy_name],capture_output=True,text=True,timeout=30)
        if logs.returncode:raise RuntimeError('unable to read nginx logs')
        require_nginx_limit_log(logs.stdout,logs.stderr)
        print('PASS: nginx limit log confirmed',flush=True)
    print('PASS:',kind,'reverse proxy',flush=True)


def down():
    if cmd('docker','inspect','-f','{{index .Config.Labels "zfrp.t3.owner"}}',proxy_name)!=owner:
        raise RuntimeError('proxy ownership mismatch')
    cmd('docker','rm','-f',proxy_name,timeout=45)

if __name__=='__main__':
    import sys
    if sys.argv[1]=='prepare': prepare()
    elif sys.argv[1] in ('nginx','caddy'): up(sys.argv[1])
    elif sys.argv[1]=='down': down()
    else: raise SystemExit('unknown proxy stage')
