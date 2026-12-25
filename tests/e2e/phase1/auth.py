"""Live auth contract tests; runs only against a fresh private Compose project."""
import base64
import hashlib
import hmac
import struct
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


def request(c, method, path, data=None, headers=None):
    body = None if data is None else json.dumps(data).encode()
    extra = {'Content-Type': 'application/json'}
    extra.update(headers or {})
    req = urllib.request.Request(BASE + path, data=body, method=method, headers=extra)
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
    assert result['initialized'] is (os.environ.get('E2E_INVERT') == '1'), 'INVERTED_SETUP_ASSERTION' if os.environ.get('E2E_INVERT') == '1' else 'SETUP_NOT_FRESH'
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
    # TOTP setup and anti-replay. Wait for a fresh time step after enable.
    secret = expect(a, 'POST', '/auth/totp/setup', 200, {'password': NEW_PASSWORD})['secret']
    key = base64.b32decode(secret.upper() + '=' * (-len(secret) % 8))
    def otp():
        digest = hmac.new(key, struct.pack('>Q', int(time.time()) // 30), hashlib.sha1).digest()
        offset = digest[-1] & 15
        return str((struct.unpack('>I', digest[offset:offset+4])[0] & 0x7fffffff) % 1000000).zfill(6)
    used = otp()
    recovery = expect(a, 'POST', '/auth/totp/enable', 200, {'code': used})['codes']
    assert recovery
    expect(b, 'GET', '/auth/me', 401)
    assert expect(b, 'POST', '/auth/login', 401, {'username': 'admin', 'password': NEW_PASSWORD})['error']['code'] == 'totp_required'
    expect(b, 'POST', '/auth/login', 401, {'username': 'admin', 'password': NEW_PASSWORD, 'totp_code': used})
    # Recovery code is valid once, then rejected on replay.
    expect(b, 'POST', '/auth/login', 200, {'username': 'admin', 'password': NEW_PASSWORD, 'totp_code': recovery[0]})
    expect(b, 'POST', '/auth/logout', 204)
    expect(b, 'POST', '/auth/login', 401, {'username': 'admin', 'password': NEW_PASSWORD, 'totp_code': recovery[0]})
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        enabled, encrypted, password_hash = db.execute('SELECT totp_enabled, totp_secret_enc, password_hash FROM admin').fetchone()
        assert enabled == 1 and key not in bytes(encrypted) and NEW_PASSWORD not in password_hash
        assert db.execute('SELECT count(*) FROM admin_recovery_codes WHERE used_at IS NOT NULL').fetchone()[0] == 1
    blocked = False
    for i in range(10):
        status, body = request(anonymous, 'POST', '/auth/login',
                               {'username': 'admin', 'password': 'wrong-password'},
                               {'X-Forwarded-For': f'198.51.100.{i + 1}'})
        if status == 429:
            assert body['error']['code'] == 'rate_limited'
            blocked = True
            break
        assert status == 401, (status, body)
    assert blocked, 'rate limit did not activate'
    status, body = request(anonymous, 'POST', '/auth/login',
                           {'username': 'admin', 'password': NEW_PASSWORD},
                           {'X-Forwarded-For': '203.0.113.33'})
    assert status == 429 and body['error']['code'] == 'rate_limited'
    expect(a, 'GET', '/auth/me', 200)
    with sqlite3.connect('file:/data/zfrp.db?mode=ro', uri=True) as db:
        assert db.execute('SELECT count(*) FROM login_attempts WHERE success=0').fetchone()[0] >= 5
        audit = ''.join(row[0] for row in db.execute('SELECT detail FROM audit_logs'))
        for private in [PASSWORD, NEW_PASSWORD, secret, *recovery]:
            assert private not in audit, 'sensitive authentication material appeared in audit detail'
        for handler in a.handlers:
            if isinstance(handler, urllib.request.HTTPCookieProcessor):
                for cookie in handler.cookiejar:
                    assert cookie.value not in audit, 'session cookie appeared in audit detail'
    print('PASS: setup, login, session invalidation, TOTP, replay, rate limit, DB state')


if __name__ == '__main__':
    main()
