"""One real network client, used by the isolated nginx deployment test."""
import json
import os
import sqlite3
import sys
import time
import urllib.error
import urllib.request

base = os.environ.get('E2E_BASE_URL', 'http://proxy:8080/api/v1')

def post(path, body):
    data = json.dumps(body).encode()
    req = urllib.request.Request(base + path, data=data, method='POST', headers={
        'Content-Type': 'application/json', 'X-Forwarded-For': '203.0.113.22'})
    try:
        response = urllib.request.urlopen(req, timeout=5)
    except urllib.error.HTTPError as exc:
        response = exc
    with response:
        result = response.read()
        return response.status, json.loads(result) if result else None

if sys.argv[1] == 'setup':
    for _ in range(60):
        try:
            result = post('/auth/setup', {'setup_token': os.environ['E2E_SETUP_TOKEN'],
                                          'username': 'admin', 'password': 'Initial-password-34!'})
            if result[0] != 502:
                break
        except (OSError, urllib.error.URLError):
            pass
        time.sleep(1)
    else:
        raise AssertionError('panel not ready')
    assert result[0] == 201, result
elif sys.argv[1] == 'blocked':
    for _ in range(5):
        status, response = post('/auth/login', {'username': 'admin', 'password': 'wrong-password'})
        assert status == 401, (status, response)
    status, response = post('/auth/login', {'username': 'admin', 'password': 'wrong-password'})
    assert status == 429 and response['error']['code'] == 'rate_limited', (status, response)
elif sys.argv[1] == 'unblocked':
    status, response = post('/auth/login', {'username': 'admin', 'password': 'wrong-password'})
    assert status == 401, (status, response)
elif sys.argv[1] == 'direct':
    status, response = post('/auth/login', {'username': 'admin', 'password': 'wrong-password'})
    assert status == 401, (status, response)
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        actual = db.execute("SELECT ip FROM audit_logs WHERE action='auth.login' AND result='failure' ORDER BY created_at DESC LIMIT 1").fetchone()
    assert actual == (sys.argv[2],), (actual, sys.argv[2])
elif sys.argv[1] == 'audit':
    addresses = sys.argv[2:]
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        actual = {row[0] for row in db.execute("SELECT DISTINCT ip FROM audit_logs WHERE action='auth.login' AND result='failure'")}
    assert set(addresses).issubset(actual), (addresses, actual)
    assert '203.0.113.22' not in actual, actual
else:
    raise SystemExit('unknown mode')
