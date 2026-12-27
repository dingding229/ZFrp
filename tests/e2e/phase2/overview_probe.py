"""Compare real overview counters against independently listed resources."""
from agents import login
from auth import expect

c = login()
ov = expect(c, 'GET', '/overview', 200)
info = expect(c, 'GET', '/system/info', 200)
nodes = expect(c, 'GET', '/nodes?page=1&page_size=100', 200)['items']
frps = expect(c, 'GET', '/frps?page=1&page_size=100', 200)['items']
frpc = expect(c, 'GET', '/frpc?page=1&page_size=100', 200)['items']
tunnels = expect(c, 'GET', '/tunnels?page=1&page_size=100', 200)['items']
assert ov['nodes']['total'] == len(nodes) == 5
assert ov['nodes']['online'] == sum(n['online'] for n in nodes) == 5
assert ov['frps']['total'] == len(frps) == 0
assert ov['frpc']['total'] == len(frpc) == 0
assert ov['tunnels']['total'] == len(tunnels) == 0
assert ov['firing_alerts'] == 0
assert info['schema_version'] > 0 and info['frp_baseline_version'] == '0.72.1'
assert 0 < info['agent_protocol']['min'] <= info['agent_protocol']['max']
print('PASS: overview and system info 200; independent initial counters and metadata match', flush=True)
