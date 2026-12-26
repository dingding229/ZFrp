"""Exercise live frps/frpc control against separately containerized agents."""
import json
import sys
import time
from pathlib import Path
from agents import login, nodes
from auth import expect, request

WORK = Path('/work/lifecycle.json')
c = login()

def wait_for(label, predicate, seconds=120):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(2)
    raise AssertionError(label + ' did not converge')

def info(identifier):
    return expect(c, 'GET', '/instances/' + identifier, 200)

def synced(identifier):
    value = info(identifier)
    return value['state'] == 'running' and value['sync']['status'] == 'synced'

def gone(path):
    status, _ = request(c, 'GET', path)
    return status == 404

action = sys.argv[1]
if action == 'setup':
    available = nodes(c)
    server = expect(c, 'POST', '/frps', 201, {
        'node_id': available['frps1']['id'], 'name': 'lifecycle-frps',
        'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000,
        'frp_version': '0.72.1',
    })
    server_id = server['id']
    conflict = expect(c, 'POST', '/frps', 409, {
        'node_id': available['frps1']['id'], 'name': 'lifecycle-conflict',
        'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000,
    })
    assert conflict['error']['code'] == 'port_conflict'
    client = expect(c, 'POST', '/frpc', 201, {
        'node_id': available['frpc1']['id'], 'frps_id': server_id,
        'name': 'lifecycle-frpc', 'frp_version': '0.72.1',
    })
    client_id = client['id']
    WORK.write_text(json.dumps({'frps': server_id, 'frpc': client_id}))
    WORK.chmod(0o600)
    for instance in (server_id, client_id):
        wait_for('initial deployment', lambda: synced(instance), 240)
    for path, instance in (('/frps/', server_id), ('/frpc/', client_id)):
        old = info(instance)['sync']['applied_revision']
        expect(c, 'PATCH', path + instance, 200, {'options': {'log_level': 'debug'}})
        wait_for('modified deployment', lambda: synced(instance) and info(instance)['sync']['applied_revision'] > old)
        expect(c, 'POST', '/instances/' + instance + '/control', 202, {'action': 'stop'})
        wait_for('stopped process', lambda: info(instance)['state'] == 'stopped')
        expect(c, 'POST', '/instances/' + instance + '/control', 202, {'action': 'start'})
        wait_for('started process', lambda: synced(instance))
    print('PASS: create, conflicting port, modify, stop and start for frps and frpc')
elif action == 'restart':
    identifier = json.loads(WORK.read_text())[sys.argv[2]]
    expect(c, 'POST', '/instances/' + identifier + '/control', 202, {'action': 'restart'})
    print('PASS: restart accepted for ' + sys.argv[2])
elif action == 'offline':
    ids = json.loads(WORK.read_text())
    before = info(ids['frpc'])['sync']['applied_revision']
    expect(c, 'PATCH', '/frpc/' + ids['frpc'], 200, {'options': {'log_level': 'warn'}})
    assert info(ids['frpc'])['sync']['applied_revision'] == before
    ids['before'] = before
    WORK.write_text(json.dumps(ids))
    print('PASS: offline edit saved without prematurely changing applied revision')
elif action == 'server-offline':
    ids = json.loads(WORK.read_text())
    before = info(ids['frps'])['sync']['applied_revision']
    expect(c, 'PATCH', '/frps/' + ids['frps'], 200, {'options': {'log_level': 'warn'}})
    assert info(ids['frps'])['sync']['applied_revision'] == before
    ids['server_before'] = before
    WORK.write_text(json.dumps(ids))
    print('PASS: offline frps edit saved without changing applied revision')
elif action == 'server-finish':
    ids = json.loads(WORK.read_text())
    wait_for('offline frps edit applied after reconnect', lambda: synced(ids['frps']) and info(ids['frps'])['sync']['applied_revision'] > ids['server_before'])
    assert expect(c, 'GET', '/frps/' + ids['frps'], 200)['options']['log_level'] == 'warn'
    print('PASS: offline frps edit converged after reconnect')
elif action == 'finish':
    ids = json.loads(WORK.read_text())
    wait_for('offline edit applied after reconnect', lambda: synced(ids['frpc']) and info(ids['frpc'])['sync']['applied_revision'] > ids['before'])
    assert expect(c, 'GET', '/frpc/' + ids['frpc'], 200)['options']['log_level'] == 'warn'
    expect(c, 'DELETE', '/frpc/' + ids['frpc'], 202)
    wait_for('frpc removed', lambda: gone('/frpc/' + ids['frpc']))
    expect(c, 'DELETE', '/frps/' + ids['frps'], 202)
    wait_for('frps removed', lambda: gone('/frps/' + ids['frps']))
    print('PASS: offline edit converged; frpc and frps removed')
else:
    raise SystemExit('unknown action')
