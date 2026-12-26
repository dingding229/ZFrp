"""Cross-panel restore with real agent identities, instance control and traffic."""
import json
import os
import socket
import time
import urllib.request
from pathlib import Path
from agents import login, nodes
from auth import BASE, client, expect, request

work = Path('/work')
phrase = 'T2-portable-restore-passphrase'

def wait(label, predicate, seconds=180):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        try:
            result = predicate()
            if result:
                return result
        except (OSError, KeyError):
            pass
        time.sleep(2)
    raise AssertionError(label + ' timed out')

def traffic():
    try:
        with socket.create_connection(('frps1', 12009), timeout=3) as sock:
            sock.sendall(b'portable-backup-probe')
            return sock.recv(100) == b'tcp:portable-backup-probe'
    except OSError:
        return False

def seed():
    c = login()
    ns = wait('all agents online', lambda: (v if (v := nodes(c)) and len(v) == 5 and all(x['online'] for x in v.values()) else None))
    server = expect(c, 'POST', '/frps', 201, {'node_id': ns['frps1']['id'], 'name': 'portable-server', 'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000, 'frp_version': '0.72.1'})
    fc = expect(c, 'POST', '/frpc', 201, {'node_id': ns['frpc1']['id'], 'frps_id': server['id'], 'name': 'portable-client', 'frp_version': '0.72.1'})
    for i in (server['id'], fc['id']):
        wait('instance synced', lambda: (v if (v := expect(c, 'GET', '/instances/' + i, 200))['state'] == 'running' and v['sync']['status'] == 'synced' else None), 240)
    t = expect(c, 'POST', '/tunnels', 201, {'frpc_id': fc['id'], 'name': 'portable-tcp', 'type': 'tcp', 'local_ip': socket.gethostbyname('target'), 'local_port': 9001, 'remote_port': 12009})
    wait('traffic before backup', traffic)
    backup = expect(c, 'POST', '/backups', 202, {'passphrase': phrase})
    wait('backup completed', lambda: next((b for b in expect(c, 'GET', '/backups?page=1&page_size=100', 200)['items'] if b['id'] == backup['id'] and b['status'] == 'succeeded'), None))
    with c.open(urllib.request.Request(BASE + '/backups/' + backup['id'] + '/download'), timeout=20) as r:
        assert r.status == 200
        (work / 'portable.zfrpbak').write_bytes(r.read())
    (work / 'portable.json').write_text(json.dumps({'nodes': [n['id'] for n in ns.values()], 'server': server['id'], 'client': fc['id'], 'tunnel': t['id'], 'frpc_node': ns['frpc1']['id']}))
    print('PASS: old panel backup captured from managed agents and live TCP tunnel', flush=True)

def restore():
    c = client()
    wait('new panel ready', lambda: request(c, 'GET', '/auth/setup')[0] == 200)
    expect(c, 'POST', '/auth/setup', 201, {'setup_token': os.environ['E2E_SETUP_TOKEN'], 'username': 'temporary', 'password': 'Temporary-restore-password-42!'})
    boundary = 't2Boundary42'
    raw = (work / 'portable.zfrpbak').read_bytes()
    fields = [('admin_password', b'Temporary-restore-password-42!'), ('passphrase', phrase.encode())]
    body = bytearray()
    for k, val in fields:
        body.extend(f'--{boundary}\r\nContent-Disposition: form-data; name="{k}"\r\n\r\n'.encode() + val + b'\r\n')
    body.extend(f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="portable.zfrpbak"\r\nContent-Type: application/octet-stream\r\n\r\n'.encode() + raw + b'\r\n')
    body.extend(f'--{boundary}--\r\n'.encode())
    req = urllib.request.Request(BASE + '/backups/restore', data=body, method='POST', headers={'Content-Type': f'multipart/form-data; boundary={boundary}'})
    with c.open(req, timeout=30) as r:
        assert r.status == 202
    def old_login():
        cc = client()
        if request(cc, 'POST', '/auth/login', {'username': 'admin', 'password': 'Initial-password-34!'})[0] == 200:
            return cc
    c = wait('restored panel login', old_login, 180)
    meta = json.loads((work / 'portable.json').read_text())
    mode = sys.argv[2]
    started = time.monotonic()
    signal = 'reconnect' if mode == 'isolated' else 'parallel-check'
    (work / (signal + '.request')).write_text('ready')
    wait(signal + ' fixture acknowledgement', lambda: (work / (signal + '.ack')).exists(), 90)
    seen = set()
    def online():
        found = expect(c, 'GET', '/nodes?page=1&page_size=100', 200)['items']
        for node in found:
            if node['id'] in meta['nodes'] and node['online'] and node['id'] not in seen:
                seen.add(node['id'])
                kind = 'frpc' if node['id'] == meta['frpc_node'] else 'other-agent'
                print(f'ONLINE {kind} {time.monotonic()-started:.1f}s', flush=True)
        return len([n for n in found if n['id'] in meta['nodes'] and n['online']]) == 5
    wait('existing identities reconnect to new panel', online, 180 if mode == 'isolated' else 1100)
    print(f'PASS: all five agents online after {time.monotonic()-started:.1f}s ({mode})', flush=True)
    wait('traffic after restore', traffic, 180)
    if mode == 'wait':
        restart_started = time.monotonic()
        (work / 'restart-agent.request').write_text('ready')
        wait('restart acknowledgement', lambda: (work / 'restart-agent.ack').exists(), 90)
        def restarted_online():
            return any(n['id'] == meta['frpc_node'] and n['online'] for n in expect(c, 'GET', '/nodes?page=1&page_size=100', 200)['items'])
        wait('restarted agent online', restarted_online, 90)
        print(f'PASS: restarted device online after {time.monotonic()-restart_started:.1f}s', flush=True)
    expect(c, 'POST', '/instances/' + meta['client'] + '/control', 202, {'action': 'restart'})
    wait('restored agent responds to command', lambda: (v if (v := expect(c, 'GET', '/instances/' + meta['client'], 200))['state'] == 'running' and v['sync']['status'] == 'synced' else None), 180)
    wait('traffic after management command', traffic, 180)
    print('PASS: new panel restored, existing agents reconnected, restart command and TCP traffic succeeded', flush=True)

if __name__ == '__main__':
    import sys
    {'seed': seed, 'restore': restore}[sys.argv[1]]()
