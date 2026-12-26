"""PR #35 five-agent initialized/uninitialized recovery and revocation probe."""
import json
import os
import socket
import sys
import time
import urllib.request
from pathlib import Path
from agents import login
from auth import BASE, client, expect, request
from restore_probe import wait, traffic

work = Path('/work')
phrase = 'T2-portable-restore-passphrase'

def unavailable():
    c = client()
    status, _ = request(c, 'GET', '/agent/ws', headers={'Authorization': 'Bearer no-device.invalid'})
    assert status == 503, f'expected uninitialized 503, got {status}'
    print('PASS: uninitialized panel returns 503 to agent handshake', flush=True)

def initialized_restore():
    c = client()
    wait('new panel ready', lambda: request(c, 'GET', '/auth/setup')[0] == 200)
    expect(c, 'POST', '/auth/setup', 201, {'setup_token': os.environ['E2E_SETUP_TOKEN'], 'username': 'temporary', 'password': 'Temporary-restore-password-42!'})
    status, _ = request(c, 'GET', '/agent/ws', headers={'Authorization': 'Bearer no-device.invalid'})
    assert status == 401, f'expected initialized invalid credential 401, got {status}'
    print('PASS: initialized panel rejects invalid credential with 401', flush=True)
    (work / 'invalid-observed.request').write_text('ready')
    wait('agent observed 401', lambda: (work / 'invalid-observed.ack').exists(), 120)
    boundary = 't2Boundary42'
    raw = (work / 'portable.zfrpbak').read_bytes()
    body = bytearray()
    for k, value in [('admin_password', b'Temporary-restore-password-42!'), ('passphrase', phrase.encode())]:
        body.extend(f'--{boundary}\r\nContent-Disposition: form-data; name="{k}"\r\n\r\n'.encode() + value + b'\r\n')
    body.extend(f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="portable.zfrpbak"\r\nContent-Type: application/octet-stream\r\n\r\n'.encode() + raw + b'\r\n')
    body.extend(f'--{boundary}--\r\n'.encode())
    req = urllib.request.Request(BASE + '/backups/restore', data=body, method='POST', headers={'Content-Type': f'multipart/form-data; boundary={boundary}'})
    with c.open(req, timeout=30) as r:
        assert r.status == 202
    verify()

def verify():
    started = time.monotonic()
    def old_login():
        c = client()
        if request(c, 'POST', '/auth/login', {'username': 'admin', 'password': 'Initial-password-34!'})[0] == 200:
            return c
    c = wait('restored panel login', old_login, 180)
    meta = json.loads((work / 'portable.json').read_text())
    seen = set()
    def online():
        found = expect(c, 'GET', '/nodes?page=1&page_size=100', 200)['items']
        for n in found:
            if n['id'] in meta['nodes'] and n['online'] and n['id'] not in seen:
                seen.add(n['id'])
                print(f'ONLINE {n["name"]} {time.monotonic()-started:.1f}s', flush=True)
        return sum(n['id'] in meta['nodes'] and n['online'] for n in found) == 5
    wait('five restored agents online', online, 180)
    wait('traffic after restoration', traffic, 180)
    expect(c, 'POST', '/instances/' + meta['client'] + '/control', 202, {'action': 'restart'})
    wait('instance running after control', lambda: (v if (v := expect(c, 'GET', '/instances/' + meta['client'], 200))['state'] == 'running' and v['sync']['status'] == 'synced' else None), 180)
    wait('traffic after control', traffic, 180)
    ident = json.loads(Path('/agent-frpc1/identity.json').read_text())
    expect(c, 'POST', '/nodes/' + ident['node_id'] + '/credential/revoke', 204)
    status, _ = request(client(), 'GET', '/agent/ws', headers={'Authorization': 'Bearer ' + ident['node_id'] + '.' + ident['secret']})
    assert status == 401, f'revoked credential returned {status}'
    wait('revoked device disconnect', lambda: any(n['id'] == ident['node_id'] and not n['online'] for n in expect(c, 'GET', '/nodes?page=1&page_size=100', 200)['items']), 60)
    print(f'PASS: five agents online within {time.monotonic()-started:.1f}s; control and traffic work; revoked credential 401 and disconnected', flush=True)

if __name__ == '__main__':
    {'unavailable': unavailable, 'initialized': initialized_restore, 'verify': verify}[sys.argv[1]]()
