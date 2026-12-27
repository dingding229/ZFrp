"""O1 enrollment contract; requires O1 and S1 integrated, fresh DB and a running panel.

This is an API-level suite, not a substitute for real agent connectivity tests.
"""
import hashlib
import os
import secrets
import sqlite3
import time
from auth import client, expect, request


def main():
    admin, agent = client(), client()
    setup = {'setup_token': os.environ['E2E_SETUP_TOKEN'], 'username': 'admin',
             'password': 'Initial-password-34!'}
    expect(admin, 'POST', '/auth/setup', 201, setup)

    def create(name):
        return expect(admin, 'POST', '/enrollments', 201,
                      {'node_name': name, 'role': 'frpc', 'expires_in_minutes': 5, 'allow_insecure': True})

    def enroll(code, secret):
        return {'code': code, 'secret_sha256': hashlib.sha256(secret).hexdigest(),
                'hostname': 'e2e-device', 'os': 'linux', 'arch': 'amd64',
                'agent_version': 'e2e'}

    default = expect(admin, 'POST', '/enrollments', 201,
                     {'node_name': 'e2e-secure-default', 'role': 'frpc', 'expires_in_minutes': 5})
    assert default['install_command'].startswith('#') and '\n' not in default['install_command']
    assert 'curl ' not in default['install_command'] and 'wget ' not in default['install_command']
    assert default['code'] not in default['install_command'] and default['code'] in default['compose']
    expect(admin, 'DELETE', '/enrollments/' + default['enrollment']['id'], 204)
    made = create('e2e-registered')
    assert made['code'] not in made['install_command'] and made['code'] in made['compose']
    assert '--allow-insecure' in made['install_command'] and 'curl ' in made['install_command']
    assert ('ZFRP_ENROLL_CODE: "' + made['code'] + '"') in made['compose']
    assert '${' not in made['compose']
    material = enroll(made['code'], secrets.token_bytes(32))
    first = expect(agent, 'POST', '/agent/enroll', 200, material)
    assert expect(agent, 'POST', '/agent/enroll', 200, material) == first
    changed = dict(material, secret_sha256=hashlib.sha256(secrets.token_bytes(32)).hexdigest())
    expect(agent, 'POST', '/agent/enroll', 401, changed)
    revoked = create('e2e-revoked')
    expect(admin, 'DELETE', '/enrollments/' + revoked['enrollment']['id'], 204)
    expect(agent, 'POST', '/agent/enroll', 401, enroll(revoked['code'], secrets.token_bytes(32)))
    pending = create('e2e-expired')
    # Contract minimum TTL is five minutes; do not edit the DB to fake expiration.
    deadline = time.monotonic() + 330
    while time.monotonic() < deadline:
        status, body = request(admin, 'GET', '/enrollments')
        assert status == 200
        matches = [x for x in body['items'] if x['id'] == pending['enrollment']['id']]
        assert len(matches) == 1
        if matches[0]['status'] == 'expired':
            break
        time.sleep(5)
    else:
        raise AssertionError('enrollment did not expire within budget')
    expect(agent, 'POST', '/agent/enroll', 401, enroll(pending['code'], secrets.token_bytes(32)))
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        assert db.execute("SELECT count(*) FROM audit_logs WHERE action='enrollment.create' AND detail LIKE '%allow_insecure%true%'").fetchone()[0] >= 1
        assert db.execute('SELECT count(*) FROM nodes WHERE id=?', (first['node_id'],)).fetchone()[0] == 1
        assert db.execute('SELECT used_node_id FROM enrollments WHERE id=?', (made['enrollment']['id'],)).fetchone()[0] == first['node_id']
        assert db.execute('SELECT count(*) FROM nodes WHERE name IN (?,?)', ('e2e-revoked', 'e2e-expired')).fetchone()[0] == 0
    print('PASS: enrollment idempotency, reuse rejection, revoke, expiry and DB')


if __name__ == '__main__':
    main()
