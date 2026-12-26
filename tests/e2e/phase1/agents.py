"""Five real agents: issue codes and assert their management-plane state.

Invoked inside the private Compose network. The writable work directory is
private to this test invocation; enrollment codes are never printed.
"""
import base64
import hashlib
import json
import sqlite3
import os
import sys
import time
from pathlib import Path
from auth import client, expect, request

WORK = Path('/work')
NAMES = ('frps1', 'frps2', 'frpc1', 'frpc2', 'frpc3')
PASSWORD = 'Initial-password-34!'


def login():
    c = client()
    expect(c, 'POST', '/auth/login', 200, {'username': 'admin', 'password': PASSWORD})
    return c


def setup():
    c = client()
    for _ in range(60):
        try:
            status, _ = request(c, 'GET', '/auth/setup')
            if status == 200:
                break
        except OSError:
            pass
        time.sleep(1)
    else:
        raise AssertionError('panel readiness timed out')
    expect(c, 'POST', '/auth/setup', 201, {'setup_token': os.environ['E2E_SETUP_TOKEN'],
                                           'username': 'admin', 'password': PASSWORD})
    values = {}
    for name in NAMES:
        result = expect(c, 'POST', '/enrollments', 201,
                        {'node_name': name, 'role': name[:4],
                         'expires_in_minutes': 5, 'allow_insecure': True})
        code = result['code']
        # Compose env files cannot safely represent arbitrary values without escaping.
        if not code.isalnum():
            raise AssertionError('unexpected enrollment code format')
        values[name] = code
    path = WORK / 'codes.env'
    with path.open('x') as f:
        os.chmod(path, 0o600)
        for name, code in values.items():
            f.write(f'E2E_CODE_{name.upper()}={code}\n')


def nodes(c):
    result = expect(c, 'GET', '/nodes?page=1&page_size=100', 200)
    return {n['name']: n for n in result['items']}


def wait_states(spec):
    c = login()
    end = time.monotonic() + 90
    last = {}
    while time.monotonic() < end:
        last = nodes(c)
        if all(name in last and last[name]['online'] == online and
               last[name]['role'] == name[:4] for name, online in spec.items()):
            print('PASS states:', ', '.join(f'{k}={v}' for k, v in spec.items()), flush=True)
            return
        time.sleep(2)
    raise AssertionError(f'node states did not converge: {[(k, v.get("online")) for k, v in last.items()]}')


def identity():
    with open('/agent-frpc1/identity.json') as f:
        return json.load(f)


def secret_hash(secret):
    return hashlib.sha256(base64.urlsafe_b64decode(secret + '=' * (-len(secret) % 4))).digest()


def rotate(name):
    if name != 'frpc1':
        raise ValueError('only the designated isolated device has a mounted identity')
    c = login()
    node = nodes(c)[name]
    assert node['online'], f'{name} is offline before rotation'
    old = identity()
    assert old['node_id'] == node['id']
    before = secret_hash(old['secret'])
    expect(c, 'POST', f'/nodes/{node["id"]}/credential/rotate', 202)
    end = time.monotonic() + 90
    while time.monotonic() < end:
        current = identity()
        if current.get('node_id') == node['id'] and current.get('secret') != old['secret']:
            after = secret_hash(current['secret'])
            with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
                rows = dict(db.execute('SELECT secret_hash, status FROM node_credentials WHERE node_id=?', (node['id'],)))
            if rows.get(before) == 'revoked' and rows.get(after) == 'active':
                print('PASS: rotated identity is active and old credential is revoked', flush=True)
                return
        time.sleep(2)
    raise AssertionError('rotation did not activate the new credential and revoke the old credential')


if __name__ == '__main__':
    action = sys.argv[1]
    if action == 'setup':
        setup()
    elif action == 'wait':
        wait_states({name: name not in sys.argv[2:] for name in NAMES})
    elif action == 'rotate':
        rotate(sys.argv[2])
    else:
        raise SystemExit('unknown action')
