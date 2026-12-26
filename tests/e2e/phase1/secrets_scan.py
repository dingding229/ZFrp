"""Scan bounded, explicitly known sensitive values without printing them."""
import json
from pathlib import Path
from agents import login, nodes
from auth import expect, client

c = login()
identity = json.loads(Path('/agent-frpc1/identity.json').read_text())
values = {b'Initial-password-34!', identity['secret'].encode()}
values.update(line.encode() for line in Path('/work/known-secrets').read_text().splitlines())
for line in Path('/work/codes.env').read_text().splitlines():
    values.add(line.partition('=')[2].encode())
for handler in c.handlers:
    jar = getattr(handler, 'cookiejar', None)
    if jar:
        values.update(cookie.value.encode() for cookie in jar)
values.discard(b'')

# Enrollment issuance and identity files intentionally deliver credentials;
# they are not considered read-only API responses or panel logs.
responses = []
server_id = Path('/work/known-frps-id').read_text()
for path in ('/nodes?page=1&page_size=100', '/frps', '/frps/' + server_id, '/frpc', '/tunnels', '/instances', '/instances/' + server_id, '/instances/' + server_id + '/revisions', '/audit-logs'):
    responses.append(json.dumps(expect(c, 'GET', path, 200)).encode())
responses.append(json.dumps(expect(c, 'GET', '/nodes/' + nodes(c)['frpc1']['id'], 200)).encode())
for response in responses:
    assert all(secret not in response for secret in values), 'secret appeared in a read-only API response'
for path in Path('/data').glob('zfrp.db*'):
    if path.is_file():
        data = path.read_bytes()
        assert all(secret not in data for secret in values), f'secret appeared in database file {path.name}'
for path in [Path('/work/container.log'), *Path('/agent-frpc1').glob('instances/*/logs/*'), *Path('/agent-frps1').glob('instances/*/logs/*')]:
    if path.is_file():
        data = path.read_bytes()
        assert all(secret not in data for secret in values), 'secret appeared in a captured process log'
print('PASS: known passwords, enrollment codes, session and credential absent from examined API/DB/log files')
