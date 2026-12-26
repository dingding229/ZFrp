"""Provision real image agents, then reuse the existing traffic assertions."""
import os
import socket
import time
from agents import login, nodes
from auth import expect
import tunnels

c = login()
n = nodes(c)
server = expect(c, 'POST', '/frps', 201, {
    'node_id': n['frps1']['id'], 'name': 'e2e-frps',
    'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000,
    'vhost_http_port': 18080, 'frp_version': '0.72.1',
    'allow_ports': [{'start': 12001, 'end': 12004}],
})
frpc = expect(c, 'POST', '/frpc', 201, {
    'node_id': n['frpc1']['id'], 'frps_id': server['id'], 'frp_version': '0.72.1',
})
for item in (server, frpc):
    deadline = time.monotonic() + 240
    while True:
        result = expect(c, 'GET', '/instances/' + item['id'], 200)
        if result['state'] == 'running' and result['sync']['status'] == 'synced':
            break
        if time.monotonic() >= deadline:
            raise AssertionError(f'instance did not converge: {item["id"]}, state={result["state"]}, sync={result["sync"]["status"]}')
        time.sleep(2)
os.environ.update(E2E_FRPC_ID=frpc['id'], E2E_FRPS_HOST='frps1',
                  E2E_TARGET_IP=socket.gethostbyname('target'), E2E_HTTP_PORT='18080',
                  E2E_USERNAME='admin', E2E_PASSWORD='Initial-password-34!')
tunnels.main()
