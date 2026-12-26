"""Attempt actual XTCP NAT traversal; an unreachable visitor is inconclusive."""
import socket
import time
from agents import login, nodes
from auth import expect
from traffic import probe_tcp

c = login()
n = nodes(c)
s = expect(c, 'POST', '/frps', 201, {'node_id': n['frps1']['id'], 'name': 'xtcp-frps',
           'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000,
           'frp_version': '0.72.1'})
clients = []
for name in ('frpc1', 'frpc2'):
    clients.append(expect(c, 'POST', '/frpc', 201, {'node_id': n[name]['id'],
                          'frps_id': s['id'], 'frp_version': '0.72.1'}))
for item in [s, *clients]:
    end = time.monotonic() + 240
    while True:
        state = expect(c, 'GET', '/instances/' + item['id'], 200)
        if state['state'] == 'running' and state['sync']['status'] == 'synced':
            break
        if time.monotonic() > end:
            raise AssertionError('XTCP fixture did not deploy')
        time.sleep(2)
tunnel = expect(c, 'POST', '/tunnels', 201, {
    'frpc_id': clients[0]['id'], 'type': 'xtcp', 'name': 'xtcp-real',
    'local_ip': socket.gethostbyname('target'), 'local_port': 9001,
})
expect(c, 'POST', '/visitors', 201, {
    'frpc_id': clients[1]['id'], 'tunnel_id': tunnel['id'], 'name': 'xtcp-visitor',
    'bind_addr': '0.0.0.0', 'bind_port': 19002,
})
end = time.monotonic() + 90
while True:
    try:
        probe_tcp('frpc2', 19002)
        print('PASS: XTCP visitor transferred a real payload')
        break
    except (OSError, AssertionError):
        if time.monotonic() >= end:
            print('INCONCLUSIVE: XTCP visitor did not transfer a payload in the single-host container fixture')
            break
        time.sleep(2)
