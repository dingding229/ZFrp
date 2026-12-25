"""Live auth contract tests; runs only against a fresh private Compose project."""
import http.cookiejar
import json
import os
import sqlite3
import time
import urllib.error
import urllib.request

BASE = 'http://panel:8080/api/v1'
PASSWORD = 'Initial-password-34!'
NEW_PASSWORD = 'Changed-password-84!'


def client():
    return urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))


def request(c, method, path, data=None):
    body = None if data is None else json.dumps(data).encode()
    req = urllib.request.Request(BASE + path, data=body, method=method,
                                 headers={'Content-Type': 'application/json'})
    try:
        response = c.open(req, timeout=5)
    except urllib.error.HTTPError as exc:
        response = exc
    with response:
        raw = response.read()
        return response.status, json.loads(raw) if raw else None


def expect(c, method, path, expected, data=None):
    status, result = request(c, method, path, data)
    if status != expected:
        raise AssertionError(f'{method} {path}: expected {expected}, got {status}: {result}')
    return result


def main():
    a, b, anonymous = client(), client(), client()
    for attempt in range(60):
        try:
            status, result = request(anonymous, 'GET', '/auth/setup')
            if status == 200:
                break
        except (OSError, urllib.error.URLError):
            time.sleep(1)
    else:
        raise AssertionError('panel did not become ready')
    assert result['initialized'] is False
    expect(anonymous, 'GET', '/auth/me', 401)
    payload = {'setup_token': 'wrong-token', 'username': 'admin', 'password': PASSWORD}
    expect(a, 'POST', '/auth/setup', 403, payload)
    payload['setup_token'] = os.environ['E2E_SETUP_TOKEN']
    expect(a, 'POST', '/auth/setup', 201, payload)
    assert expect(a, 'GET', '/auth/me', 200)['username'] == 'admin'
    expect(b, 'POST', '/auth/setup', 409, payload)
    expect(b, 'POST', '/auth/login', 401, {'username': 'admin', 'password': 'wrong-password'})
    expect(b, 'POST', '/auth/login', 200, {'username': 'admin', 'password': PASSWORD})
    expect(a, 'POST', '/auth/password', 204,
           {'current_password': PASSWORD, 'new_password': NEW_PASSWORD})
    expect(b, 'GET', '/auth/me', 401)
    expect(a, 'GET', '/auth/me', 200)
    expect(b, 'POST', '/auth/login', 401, {'username': 'admin', 'password': PASSWORD})
    expect(b, 'POST', '/auth/login', 200, {'username': 'admin', 'password': NEW_PASSWORD})
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        assert db.execute('SELECT username FROM admin').fetchall() == [('admin',)]
        assert db.execute('SELECT count(*) FROM sessions').fetchone()[0] == 2
    print('PASS: setup, login, rejection, session invalidation and DB state')


if __name__ == '__main__':
    main()
