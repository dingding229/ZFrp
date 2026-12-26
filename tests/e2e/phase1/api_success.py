"""Exercise live success paths and print only templated route/status evidence."""
import json
import base64
import hashlib
import hmac
import struct
import socket
import time
import urllib.request
from agents import login, nodes
from auth import client, expect, request, BASE

c = login()

def ok(method, path, status, data=None, template=None):
    value = expect(c, method, path, status, data)
    print(f'SUCCESS {method} {template or path} {status}', flush=True)
    return value

def wait(label, f, seconds=180):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if f(): return
        time.sleep(2)
    raise AssertionError(label + ' timed out')

def synced(i):
    x = expect(c, 'GET', '/instances/' + i, 200)
    return x['state'] == 'running' and x['sync']['status'] == 'synced'

ok('GET', '/auth/setup', 200)
ok('GET', '/auth/me', 200)
ok('GET', '/auth/sessions', 200)
other = client()
expect(other, 'POST', '/auth/login', 200, {'username': 'admin', 'password': 'Initial-password-34!'})
print('SUCCESS POST /auth/login 200', flush=True)
sessions = ok('GET', '/auth/sessions', 200)['items']
id_other = next(s['id'] for s in sessions if not s['current'])
ok('DELETE', '/auth/sessions/' + id_other, 204, template='/auth/sessions/{id}')
ok('DELETE', '/auth/sessions', 204)
ok('GET', '/audit-logs', 200)
ok('GET', '/settings', 200)
ok('PATCH', '/settings', 200, {'timezone': 'UTC'})
ok('GET', '/events', 200)
ns = ok('GET', '/nodes?page=1&page_size=100', 200, template='/nodes')['items']
n = {x['name']: x for x in ns}
node_id = n['frpc1']['id']
ok('GET', '/nodes/' + node_id, 200, template='/nodes/{id}')
ok('PATCH', '/nodes/' + node_id, 200, {'name': 'api-client'}, template='/nodes/{id}')
ok('GET', '/nodes/' + node_id + '/orphans', 200, template='/nodes/{id}/orphans')
ok('GET', '/enrollments', 200)
code = ok('POST', '/enrollments', 201, {'node_name':'api-delete','role':'frpc','expires_in_minutes':5,'allow_insecure':True})
ok('DELETE', '/enrollments/' + code['enrollment']['id'], 204, template='/enrollments/{id}')
for path, templ in [('/agent/install.sh', '/agent/install.sh'), ('/agent/download/linux/amd64', '/agent/download/{os}/{arch}')]:
    with urllib.request.urlopen(BASE + path, timeout=20) as response:
        assert response.status == 200
        assert response.read(1)
    print('SUCCESS GET ' + templ + ' 200', flush=True)
ok('GET', '/frps', 200)
server = ok('POST', '/frps', 201, {'node_id':n['frps1']['id'],'name':'api-frps','public_host':'frps1','bind_addr':'0.0.0.0','bind_port':17000,'frp_version':'0.72.1'})
sid = server['id']
ok('GET', '/frps/' + sid, 200, template='/frps/{id}')
ok('PATCH', '/frps/' + sid, 200, {'name':'api-frps-renamed'}, template='/frps/{id}')
ok('GET', '/frpc', 200)
fc = ok('POST', '/frpc', 201, {'node_id':node_id,'frps_id':sid,'name':'api-frpc','frp_version':'0.72.1'})
fid = fc['id']
for i in (sid, fid): wait('deployment', lambda: synced(i), 240)
ok('GET', '/frpc/' + fid, 200, template='/frpc/{id}')
ok('PATCH', '/frpc/' + fid, 200, {'name':'api-frpc-renamed'}, template='/frpc/{id}')
ok('GET', '/instances', 200)
ok('GET', '/instances/' + fid, 200, template='/instances/{id}')
revisions = ok('GET', '/instances/' + fid + '/revisions', 200, template='/instances/{id}/revisions')['items']
assert revisions
ok('GET', '/instances/' + fid + '/revisions/' + str(revisions[0]['revision']), 200, template='/instances/{id}/revisions/{revision}')
ok('POST', '/instances/' + fid + '/redeploy', 202, template='/instances/{id}/redeploy')
wait('redeploy', lambda: synced(fid), 180)
ok('POST', '/instances/' + fid + '/control', 202, {'action':'restart'}, template='/instances/{id}/control')
ok('GET', '/tunnels', 200)
t = ok('POST', '/tunnels', 201, {'frpc_id':fid,'name':'api-stcp','type':'stcp','local_ip':socket.gethostbyname('target'),'local_port':9001})
tid = t['id']
ok('GET', '/tunnels/' + tid, 200, template='/tunnels/{id}')
ok('PATCH', '/tunnels/' + tid, 200, {'remark':'api evidence'}, template='/tunnels/{id}')
ok('POST', '/tunnels/check', 200, {'frpc_id':fid,'type':'tcp','remote_port':12007})
ok('POST', '/tunnels/batch', 200, {'action':'disable','ids':[tid]})
ok('POST', '/tunnels/batch', 200, {'action':'enable','ids':[tid]})
ok('GET', '/visitors', 200)
v = ok('POST', '/visitors', 201, {'frpc_id':fid,'tunnel_id':tid,'name':'api-visitor','bind_addr':'0.0.0.0','bind_port':19001})
vid = v['id']
ok('GET', '/visitors/' + vid, 200, template='/visitors/{id}')
ok('PATCH', '/visitors/' + vid, 200, {'name':'api-visitor-renamed'}, template='/visitors/{id}')
ok('DELETE', '/visitors/' + vid, 204, template='/visitors/{id}')
ok('DELETE', '/tunnels/' + tid, 204, template='/tunnels/{id}')
wait('client synced', lambda: synced(fid), 180)
ok('POST', '/frps/' + sid + '/rotate-token', 202, {}, template='/frps/{id}/rotate-token')
wait('server token rotated', lambda: synced(sid), 180)
wait('client token rotated', lambda: synced(fid), 180)
ok('DELETE', '/frpc/' + fid, 202, template='/frpc/{id}')
wait('frpc deleted', lambda: request(c, 'GET', '/frpc/' + fid)[0] == 404)
ok('DELETE', '/frps/' + sid, 202, template='/frps/{id}')
wait('frps deleted', lambda: request(c, 'GET', '/frps/' + sid)[0] == 404)
secret = ok('POST', '/auth/totp/setup', 200, {'password':'Initial-password-34!'})['secret']
key = base64.b32decode(secret.upper() + '=' * (-len(secret) % 8))
if time.time() % 30 > 25:
    time.sleep(6)
digest = hmac.new(key, struct.pack('>Q', int(time.time()) // 30), hashlib.sha1).digest()
offset = digest[-1] & 15
code = str((struct.unpack('>I', digest[offset:offset+4])[0] & 0x7fffffff) % 1000000).zfill(6)
recovery = ok('POST', '/auth/totp/enable', 200, {'code':code})['codes']
ok('POST', '/auth/totp/disable', 204, {'password':'Initial-password-34!', 'code':recovery[0]})
new_password = 'Updated-api-password-49!'
ok('POST', '/auth/password', 204, {'current_password':'Initial-password-34!', 'new_password':new_password})
new_session = client()
expect(new_session, 'POST', '/auth/login', 200, {'username':'admin', 'password':new_password})
ok('POST', '/auth/logout', 204)
