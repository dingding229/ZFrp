"""Real traffic/conflict checks; requires an already-provisioned O1/O2/S2 fixture.

FRPC_ID, FRPS_HOST, TARGET_IP and HTTP_PORT must refer to the same isolated
fixture; this script does not mock agents or mutate the database directly.
"""
import os
import sqlite3
from auth import client, expect
from traffic import eventually, probe_tcp, probe_udp, probe_http


def main():
    frpc = os.environ['E2E_FRPC_ID']
    host = os.environ['E2E_FRPS_HOST']
    target = os.environ['E2E_TARGET_IP']
    http_port = int(os.environ['E2E_HTTP_PORT'])
    c = client()
    expect(c, 'POST', '/auth/login', 200, {'username': os.environ['E2E_USERNAME'],
                                           'password': os.environ['E2E_PASSWORD']})
    def create(**fields):
        return expect(c, 'POST', '/tunnels', 201, dict(frpc_id=frpc, **fields))

    tcp = create(name='e2e-tcp', type='tcp', local_ip=target, local_port=9001, remote_port=12001)
    udp = create(name='e2e-udp', type='udp', local_ip=target, local_port=9002, remote_port=12002)
    http = create(name='e2e-http', type='http', local_ip=target, local_port=9003,
                  custom_domains=['t1-e2e.invalid'])
    def real_traffic():
        probe_tcp(host, 12001)
        probe_udp(host, 12002)
        probe_http(host, http_port, 't1-e2e.invalid')
    eventually(real_traffic)
    for original, fields, code in [
        (tcp, {'frpc_id': frpc, 'type': 'tcp', 'remote_port': 12001}, 'port_conflict'),
        (http, {'frpc_id': frpc, 'type': 'http', 'custom_domains': ['t1-e2e.invalid']}, 'domain_conflict'),
    ]:
        result = expect(c, 'POST', '/tunnels/check', 200, fields)
        assert not result['ok'] and code in {item['code'] for item in result['conflicts']}, result
        fields['exclude_tunnel_id'] = original['id']
        result = expect(c, 'POST', '/tunnels/check', 200, fields)
        assert result['ok'], result
    # A successful preflight is not a reservation: saving must independently
    # reject a port/domain already held by another tunnel.
    for fields, code in [
        ({'name': 'e2e-port-conflict', 'type': 'tcp', 'local_ip': target,
          'local_port': 9001, 'remote_port': 12001}, 'port_conflict'),
        ({'name': 'e2e-domain-conflict', 'type': 'http', 'local_ip': target,
          'local_port': 9003, 'custom_domains': ['t1-e2e.invalid']}, 'domain_conflict'),
    ]:
        error = expect(c, 'POST', '/tunnels', 409, dict(frpc_id=frpc, **fields))
        assert error['error']['code'] == code, error
        real_traffic()

    group1 = create(name='e2e-group-1', type='tcp', local_ip=target, local_port=9001,
                    remote_port=12003, lb_group='e2e-group')
    group2 = create(name='e2e-group-2', type='tcp', local_ip=target, local_port=9001,
                    remote_port=12003, lb_group='e2e-group')
    eventually(lambda: probe_tcp(host, 12003))
    error = expect(c, 'PATCH', '/tunnels/' + group1['id'], 409, {'remote_port': 12004})
    assert error['error']['code'] == 'lb_group_mismatch', error
    for item in (group1, group2):
        assert expect(c, 'GET', '/tunnels/' + item['id'], 200)['remote_port'] == 12003
    probe_tcp(host, 12003)
    expect(c, 'PATCH', '/tunnels/' + group1['id'], 200,
           {'remote_port': 12004, 'apply_to_group': True})
    for item in (group1, group2):
        assert expect(c, 'GET', '/tunnels/' + item['id'], 200)['remote_port'] == 12004
    eventually(lambda: probe_tcp(host, 12004))
    real_traffic()
    expect(c, 'PATCH', '/tunnels/' + tcp['id'], 422, {'local_port': 0})
    real_traffic()
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        for item, port in [(tcp, 12001), (udp, 12002)]:
            assert db.execute('SELECT remote_port FROM tunnels WHERE id=?', (item['id'],)).fetchone() == (port,)
        assert db.execute('SELECT local_port FROM tunnels WHERE id=?', (tcp['id'],)).fetchone() == (9001,)
        assert db.execute('SELECT domain FROM tunnel_domains WHERE tunnel_id=?', (http['id'],)).fetchall() == [('t1-e2e.invalid',)]
    print('PASS: real TCP/UDP/HTTP, conflict checks, invalid patch and DB')


if __name__ == '__main__':
    main()
