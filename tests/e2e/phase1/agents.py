"""Five real agents: issue codes and assert their management-plane state.

Invoked inside the private Compose network. The writable work directory is
private to this test invocation; enrollment codes are never printed.
"""
import json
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


def rotate(name):
    c = login()
    node = nodes(c)[name]
    assert node['online'], f'{name} is offline before rotation'
    expect(c, 'POST', f'/nodes/{node["id"]}/credential/rotate', 202)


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
