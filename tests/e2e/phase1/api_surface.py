"""Bounded, non-destructive stage-one API smoke probes, not full coverage."""
from agents import login
from auth import request

c = login()
missing = 't1-nonexistent'
# No known live resources are deleted or mutated. Negative writes use an
# invalid JSON shape or a nonexistent ID; /ws and instance logs belong to a
# later phase and are deliberately excluded.
probes = [
    ('GET', '/auth/setup', None), ('GET', '/auth/me', None),
    ('GET', '/auth/sessions', None), ('GET', '/audit-logs', None),
    ('GET', '/settings', None), ('GET', '/overview', None), ('GET', '/system/info', None),
    ('GET', '/nodes', None), ('GET', '/enrollments', None), ('GET', '/events', None),
    ('GET', '/instances', None), ('GET', '/frps', None), ('GET', '/frpc', None),
    ('GET', '/tunnels', None), ('GET', '/visitors', None),
    ('GET', '/nodes/' + missing, None), ('GET', '/nodes/' + missing + '/orphans', None),
    ('GET', '/instances/' + missing, None), ('GET', '/instances/' + missing + '/revisions', None),
    ('GET', '/frps/' + missing, None), ('GET', '/frpc/' + missing, None),
    ('GET', '/tunnels/' + missing, None), ('GET', '/visitors/' + missing, None),
    ('POST', '/frps', {}), ('POST', '/frpc', {}), ('POST', '/enrollments', {}),
    ('POST', '/tunnels', {}), ('POST', '/tunnels/check', {}),
    ('POST', '/tunnels/batch', {}), ('POST', '/visitors', {}),
    ('POST', '/instances/' + missing + '/control', {}),
    ('POST', '/instances/' + missing + '/redeploy', {}),
    ('POST', '/nodes/' + missing + '/credential/revoke', {}),
    ('POST', '/nodes/' + missing + '/credential/rotate', {}),
    ('POST', '/nodes/' + missing + '/detach', {}),
    ('POST', '/frps/' + missing + '/rotate-token', {}),
    ('PATCH', '/settings', {}), ('PATCH', '/frps/' + missing, {}),
    ('PATCH', '/frpc/' + missing, {}), ('PATCH', '/tunnels/' + missing, {}),
    ('PATCH', '/visitors/' + missing, {}),
    ('DELETE', '/frps/' + missing, None), ('DELETE', '/frpc/' + missing, None),
    ('DELETE', '/tunnels/' + missing, None), ('DELETE', '/visitors/' + missing, None),
    ('DELETE', '/nodes/' + missing, None), ('DELETE', '/enrollments/' + missing, None),
]
# Stage 3 explicitly owns these read endpoints; still probe and report them.
deferred = {('GET', '/overview'), ('GET', '/system/info')}
failures = []
for method, path, data in probes:
    status, _ = request(c, method, path, data)
    if (method, path) in deferred and status == 501:
        print(f'DEFERRED: {method} {path} returned 501; recheck in stage 3', flush=True)
    elif status >= 500:
        failures.append((method, path, status))
        print(f'FAIL: {method} {path} returned {status}', flush=True)
    else:
        print(f'PASS: {method} {path} returned {status}', flush=True)
if failures:
    raise AssertionError(f'{len(failures)} API smoke probes returned 5xx')
print(f'PASS: {len(probes)} probes checked; stage-three 501s reported separately')
