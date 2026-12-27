"""Seed a real phase-one database, then verify the new panel migrated it."""
import os
import sys
import time
from auth import client, expect, request

c = client()
for _ in range(90):
    try:
        if request(c, 'GET', '/auth/setup')[0] == 200:
            break
    except OSError:
        pass
    time.sleep(1)
else:
    raise AssertionError('panel readiness timed out')
password = 'T2-migration-password-47!'
if sys.argv[1] == 'seed':
    expect(c, 'POST', '/auth/setup', 201, {'setup_token': os.environ['E2E_SETUP_TOKEN'], 'username': 'migration', 'password': password})
    expect(c, 'PATCH', '/settings', 200, {'timezone': 'Asia/Tokyo'})
    print('PASS: d3f1553 initialized and settings persisted', flush=True)
else:
    expect(c, 'POST', '/auth/login', 200, {'username': 'migration', 'password': password})
    assert expect(c, 'GET', '/settings', 200)['timezone'] == 'Asia/Tokyo'
    result = expect(c, 'GET', '/backups?page=1&page_size=100', 200)
    backups = [b for b in result['items'] if b['trigger'] == 'pre_migration' and b['status'] == 'succeeded']
    assert backups, 'missing successful automatic pre-migration backup'
    assert expect(c, 'GET', '/system/info', 200)['schema_version'] > 0
    print('PASS: d3f1553 data migrated to latest and automatic backup registered', flush=True)
