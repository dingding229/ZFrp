"""Generate a unique frps token and wait for the real agent to use it."""
import secrets
import time
from pathlib import Path
from agents import login, nodes
from auth import expect

secret = 'e2e-' + secrets.token_hex(24)
path = Path('/work/known-secrets')
path.write_text(secret + '\n')
path.chmod(0o600)
c = login()
node = nodes(c)['frps1']
server = expect(c, 'POST', '/frps', 201, {
    'node_id': node['id'], 'name': 'secret-scan', 'public_host': 'frps1',
    'bind_addr': '0.0.0.0', 'bind_port': 17000, 'auth_token': secret,
    'frp_version': '0.72.1',
})
assert secret not in str(server), 'frps create response leaked write-only token'
Path('/work/known-frps-id').write_text(server['id'])
deadline = time.monotonic() + 240
while True:
    state = expect(c, 'GET', '/instances/' + server['id'], 200)
    if state['state'] == 'running' and state['sync']['status'] == 'synced':
        break
    if time.monotonic() >= deadline:
        raise AssertionError('frps did not converge during secret-scan setup')
    time.sleep(2)
