#!/usr/bin/env python3
"""Isolated real-image soak. Run on test host only; no credentials in output."""
import argparse, http.cookiejar, json, math, os, re, secrets, socket, sqlite3, subprocess, threading, time, urllib.error, urllib.request
from pathlib import Path

IMAGE = 'dingding229/zfrp@sha256:9682c795d0a1e9d554419a0180d1a48d3d90b34f3ea319eb0f5ffb05427a845b'
RUN = os.environ.get('ZFRP_SOAK_RUN', '')
if not re.fullmatch(r'[0-9a-f]{32}', RUN): raise SystemExit('missing or invalid unique run token')
PREFIX = 'zfrp-t3-s102-' + RUN
OWNER = RUN
HERE = Path(__file__).resolve().parent
stop = threading.Event()
lock = threading.Lock()
state = {'probes': 0, 'probe_errors': [], 'operations': [], 'health_errors': [], 'samples': [], 'lock_checks': [], 'api_errors': [], 'health_events': [], 'evidence_errors': [], 'resource_receipts': []}
containers, volumes = {}, set()
network_id = None
WORK = None
event_process = None
probe_started = threading.Event()
probe_finished = threading.Event()
health_ready = threading.Event()
health_finished = threading.Event()
health_ending = threading.Event()
handoff_active = threading.Event()
expected_offline = set()


def command(*args, timeout=45, check=True):
    result = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    if not check and result.returncode: return ''
    if check and result.returncode:
        raise RuntimeError(f'{args[0]} action failed: status {result.returncode}; {result.stderr[-800:]}')
    return result.stdout.strip()


def docker(*args, **kw): return command('docker', *args, **kw)


class ReportGate:
    """Only a durably published complete report authorizes cleanup."""
    def __init__(self):
        self.published = False

    def publish(self, output, data):
        temporary = output.with_name('.' + output.name + '.' + RUN + '.tmp')
        with temporary.open('x', encoding='utf-8') as f:
            json.dump(data, f, ensure_ascii=False, indent=2)
            f.flush()
            os.fsync(f.fileno())
        os.replace(temporary, output)
        descriptor = os.open(output.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(descriptor)
        finally:
            os.close(descriptor)
        self.published = True

    def cleanup_if_published(self, callback):
        if self.published:
            callback()


def save_registry():
    if WORK is None: return
    data = {'run': RUN, 'containers': containers, 'volumes': sorted(volumes), 'network': network_id}
    temporary = WORK / 'registry.tmp'
    temporary.write_text(json.dumps(data, ensure_ascii=False, indent=2))
    temporary.replace(WORK / 'registry.json')


def inspect(kind, identity):
    raw = docker(kind, 'inspect', identity, check=False)
    if not raw: raise RuntimeError(f'{kind} missing: {identity}')
    return json.loads(raw)[0]


def verify_volume(name):
    if name not in volumes: raise RuntimeError('unregistered volume')
    v = inspect('volume', name)
    if v['Name'] != name or (v.get('Labels') or {}).get('zfrp.owner') != OWNER:
        raise RuntimeError('volume identity or owner mismatch')
    return v


def create_volume(name):
    if docker('volume', 'inspect', name, check=False): raise RuntimeError('volume name already exists: ' + name)
    actual = docker('volume', 'create', '--label', 'zfrp.owner=' + OWNER, name)
    if actual != name: raise RuntimeError('unexpected volume name')
    volumes.add(name)
    save_registry()
    verify_volume(name)
    state['resource_receipts'].append({'action': 'created', 'kind': 'volume', 'id': name})


def container_id(name):
    cid = containers.get(name)
    if not cid: raise RuntimeError('unregistered container: ' + name)
    v = inspect('container', cid)
    if v['Id'] != cid or (v['Config'].get('Labels') or {}).get('zfrp.owner') != OWNER:
        raise RuntimeError('container identity or owner mismatch')
    return cid


def verify_network():
    if not network_id: raise RuntimeError('unregistered network')
    n = inspect('network', network_id)
    if n['Id'] != network_id or (n.get('Labels') or {}).get('zfrp.owner') != OWNER:
        raise RuntimeError('network identity or owner mismatch')
    return network_id


def remove_container(name):
    cid = container_id(name)
    docker('rm', '-f', cid)
    if docker('container', 'inspect', cid, check=False): raise RuntimeError('container removal unconfirmed')
    state['resource_receipts'].append({'action': 'removed', 'kind': 'container', 'id': cid})
    del containers[name]
    save_registry()


def remove_volume(name):
    verify_volume(name)
    docker('volume', 'rm', name)
    if docker('volume', 'inspect', name, check=False): raise RuntimeError('volume removal unconfirmed')
    state['resource_receipts'].append({'action': 'removed', 'kind': 'volume', 'id': name})
    volumes.remove(name)
    save_registry()


def start(name, image, *args, cmd=()):
    if docker('container', 'inspect', name, check=False): raise RuntimeError('container name already exists: ' + name)
    verify_network()
    for arg in args:
        if isinstance(arg, str) and ':/var/lib/zfrp-agent' in arg: verify_volume(arg.split(':', 1)[0])
        if isinstance(arg, str) and arg.endswith(':/data'): verify_volume(arg.split(':', 1)[0])
    cid = docker('run', '-d', '--name', name, '--label', 'zfrp.owner=' + OWNER, '--network', network_id, *args, image, *cmd)
    if not re.fullmatch(r'[0-9a-f]{64}', cid): raise RuntimeError('invalid new container ID')
    containers[name] = cid
    save_registry()
    container_id(name)
    state['resource_receipts'].append({'action': 'created', 'kind': 'container', 'id': cid})
    info = inspect('container', cid)
    for mount in info.get('Mounts', []):
        if mount.get('Type') == 'volume':
            v = verify_volume(mount['Name'])
            if Path(mount['Source']).resolve() != Path(v['Mountpoint']).resolve():
                raise RuntimeError('container volume mount changed')


def cdocker(action, name, *args, **kw):
    return docker(action, container_id(name), *args, **kw)


def wait(label, predicate, seconds=180):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        value = predicate()
        if value: return value
        time.sleep(1)
    raise RuntimeError('timeout: ' + label)


class Client:
    def __init__(self, port):
        self.base = 'http://127.0.0.1:' + str(port) + '/api/v1'
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
    def api(self, method, path, data=None, expected=200):
        body = None if data is None else json.dumps(data).encode()
        req = urllib.request.Request(self.base + path, data=body, method=method, headers={'Content-Type': 'application/json'})
        try:
            with self.opener.open(req, timeout=12) as r: status, payload = r.status, r.read()
        except urllib.error.HTTPError as e: status, payload = e.code, e.read()
        if status != expected: raise RuntimeError(f'{method} {path.split("?")[0]} returned {status}, expected {expected}')
        return json.loads(payload) if payload else None


def healthy(name): return docker('inspect', '-f', '{{.State.Health.Status}}', container_id(name), check=False) == 'healthy'
def node_online(api, node_id): return api.api('GET', '/nodes/' + node_id)['online']
def sync(api, iid): return api.api('GET', '/instances/' + iid)['sync']
def mirror(path): return cdocker('exec', PREFIX + '-target', 'wget', '-qO-', '-T', '8', 'http://mirror:8080/' + path)
def mirror_counts(): return json.loads(mirror('counts'))


def make_agent(api, name, role, volume=None):
    enrollment = api.api('POST', '/enrollments', {'node_name': name, 'role': role, 'allow_insecure': True}, 201)
    volume = volume or PREFIX + '-' + name + '-data'
    create_volume(volume)
    cname = PREFIX + '-' + name
    start(cname, IMAGE, '--network-alias', name, '--cpus', '0.08', '--memory', '112m', '--memory-swap', '112m',
          '--log-driver', 'json-file', '--log-opt', 'max-size=10m', '--log-opt', 'max-file=2',
          '-e', 'ZFRP_PANEL_URL=http://panel:8080', '-e', 'ZFRP_ALLOW_INSECURE=true', '-e', 'ZFRP_ENROLL_CODE=' + enrollment['code'],
          '-v', volume + ':/var/lib/zfrp-agent', cmd=('agent',))
    def online():
        items = api.api('GET', '/nodes?page_size=100')['items']
        return next((n for n in items if n['name'] == name and n['online']), None)
    node = wait(name + ' registration', online)
    wait(name + ' healthy', lambda: healthy(cname))
    return cname, node['id'], volume


def verify_db(db):
    mount = Path(verify_volume(PREFIX + '-panel-data')['Mountpoint']).resolve()
    if Path(db).resolve() != mount / 'zfrp.db': raise RuntimeError('database volume mount changed')


def query_commands(db, iid):
    verify_db(db)
    with sqlite3.connect('file:' + str(db) + '?mode=ro', uri=True, timeout=5) as conn:
        return conn.execute('SELECT type,status FROM node_commands WHERE instance_id=? ORDER BY rowid', (iid,)).fetchall()


def snapshot(api, panel, panel_dir, stable, node_ids):
    pid = int(docker('inspect', '-f', '{{.State.Pid}}', container_id(panel)))
    status = Path(f'/proc/{pid}/status').read_text()
    rss = int(re.search(r'^VmRSS:\s+(\d+)', status, re.M)[1]) * 1024
    fds = len(list(Path(f'/proc/{pid}/fd').iterdir()))
    errors = []
    for name in stable:
        val = json.loads(docker('inspect', container_id(name)))[0]
        health = val['State'].get('Health', {}).get('Status', 'missing')
        if health != 'healthy' or val['RestartCount'] != 0 or val['State']['OOMKilled']:
            errors.append({'name': name, 'health': health, 'restarts': val['RestartCount'], 'oom': val['State']['OOMKilled']})
    db = panel_dir / 'zfrp.db'
    verify_db(db)
    with lock: before_transitions = set(expected_offline)
    listed = api.api('GET', '/nodes?page_size=100')
    if listed['total'] != len(listed['items']): raise RuntimeError('node sample is incomplete')
    nodes = {entry['id']: {'name': entry['name'], 'online': entry['online']} for entry in listed['items']}
    with lock: transitions = before_transitions | set(expected_offline)
    expected_transition = handoff_active.is_set()
    online = {name: nodes.get(nid, {}).get('online') for name, nid in node_ids.items()}
    unexpected = [entry['name'] for nid, entry in nodes.items() if not entry['online'] and nid not in transitions and not (nid == node_ids['lock'] and expected_transition)]
    if not online['frps'] or not online['frpc'] or (not online['lock'] and not expected_transition) or unexpected:
        errors.append({'offline_nodes': online, 'unexpected': unexpected, 'handoff': expected_transition})
    with lock:
        state['health_errors'].extend(errors)
        state['samples'].append({'at': time.time(), 'rss_bytes': rss, 'fds': fds,
                                 'nodes_online': online, 'all_nodes': nodes, 'expected_offline': sorted(transitions), 'handoff_active': expected_transition, 'monotonic': time.monotonic(), 'db_bytes': db.stat().st_size, 'wal_bytes': (Path(str(db) + '-wal').stat().st_size if Path(str(db) + '-wal').exists() else 0)})


def health_events(target_id):
    global event_process
    try:
        process = subprocess.Popen(['docker', 'events', '--format', '{{json .}}', '--filter', 'type=container',
                                    '--filter', 'label=zfrp.owner=' + OWNER], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        event_process = process
        for line in process.stdout:
            event = json.loads(line)
            action = event.get('Action', '')
            if event.get('Actor', {}).get('ID') == target_id and action.startswith('exec_start'):
                health_ready.set()
            if action.startswith('health_status: unhealthy'):
                with lock: state['health_events'].append({'at': time.time(), 'name': event['Actor']['Attributes'].get('name')})
        if not health_ending.is_set(): raise RuntimeError('docker events exited unexpectedly')
    except Exception as e:
        with lock: state['evidence_errors'].append('health event observer: ' + str(e))
        stop.set()
    finally:
        health_finished.set()


def probes():
    probe_started.set()
    try:
        while not stop.is_set():
            result = subprocess.run(['docker', 'exec', container_id(PREFIX + '-target'), 'node', '/probe.cjs'], capture_output=True, text=True, timeout=12)
            with lock:
                state['probes'] += 1
                if result.returncode: state['probe_errors'].append(result.stderr[-300:])
            if result.returncode: stop.set(); break
            stop.wait(3)
    except Exception as e:
        with lock: state['evidence_errors'].append('probe thread: ' + str(e))
        stop.set()
    finally:
        if not stop.is_set():
            with lock: state['evidence_errors'].append('probe thread exited unexpectedly')
        probe_finished.set()


def churn(api, server_id, db, seq, kind):
    name = 'temp-' + str(seq)
    cname, nid, vol = make_agent(api, name, 'frpc')
    completed = False
    try:
        api.api('PATCH', '/settings', {'frp_download_mirror': 'http://mirror:8080/slow'})
        before = mirror_counts()
        row = api.api('POST', '/frpc', {'node_id': nid, 'frps_id': server_id, 'name': name, 'frp_version': '0.72.1'}, 201)
        iid = row['id']
        wait('download stage', lambda: sync(api, iid).get('stage') == 'downloading')
        wait('slow request', lambda: mirror_counts()['slow'] > before['slow'])
        if kind == 'stop': api.api('POST', '/instances/' + iid + '/control', {'action': 'stop'}, 202)
        api.api('PATCH', '/settings', {'frp_download_mirror': 'http://mirror:8080/good'})
        api.api('POST', '/instances/' + iid + '/redeploy', {}, 202)
        if kind == 'remove': api.api('DELETE', '/frpc/' + iid, expected=202)
        old = mirror_counts()
        with lock: expected_offline.add(nid)
        try:
            cdocker('restart', cname, timeout=70)
            wait('agent reconnect', lambda: node_online(api, nid), 120)
        finally:
            with lock: expected_offline.discard(nid)
        if kind in ('stop', 'remove'):
            wait('old apply replayed across barrier', lambda: mirror_counts()['slow'] > old['slow'], 90)
            before_release = mirror_counts()
            if before_release['good'] != old['good']: raise RuntimeError('new apply bypassed barrier')
            mirror('release')
        else:
            wait('new source requested', lambda: mirror_counts()['good'] > old['good'], 120)
            if mirror_counts()['slow'] != old['slow']: raise RuntimeError('old apply replayed without barrier')
        if kind == 'remove':
            def absent():
                try: api.api('GET', '/instances/' + iid); return False
                except RuntimeError as e:
                    if 'returned 404' in str(e): return True
                    raise
            wait('remove acknowledged', absent, 180)
            def remove_done():
                rows = query_commands(db, iid)
                return rows if any(t == 'instance.remove' and status == 'succeeded' for t, status in rows) else None
            rows = wait('remove command result recorded', remove_done, 30)
            types = [t for t, _ in rows]
            if 'instance.apply' not in types or types.index('instance.apply') > types.index('instance.remove'):
                raise RuntimeError('remove command order incorrect')
        else:
            wait('replacement synced', lambda: sync(api, iid)['status'] == 'synced', 240)
            def settled():
                found = query_commands(db, iid)
                return found if found and all(status not in ('pending', 'sent') for _, status in found) else None
            rows = wait('command terminal states', settled, 30)
            if kind == 'stop':
                row = api.api('GET', '/instances/' + iid)
                if row['desired_state'] != 'stopped' or row['state'] != 'stopped': raise RuntimeError('stop intent lost')
                control = next((i for i, (t, status) in enumerate(rows) if t == 'instance.control' and status == 'succeeded'), None)
                applied = [i for i, (t, status) in enumerate(rows) if t == 'instance.apply' and status == 'succeeded']
                if control is None or len(applied) < 2 or not applied[0] < control < applied[-1]:
                    raise RuntimeError('stop command result or apply-control-apply order incorrect')
            elif len([1 for t, status in rows if t == 'instance.apply' and status == 'succeeded']) < 1 or not any(t == 'instance.apply' and status == 'expired' for t, status in rows):
                raise RuntimeError('replacement command outcomes missing')
            api.api('DELETE', '/frpc/' + iid, expected=202)
            def gone():
                try: api.api('GET', '/instances/' + iid); return False
                except RuntimeError as e:
                    if 'returned 404' in str(e): return True
                    raise
            wait('cleanup removal', gone, 180)
        api.api('DELETE', '/nodes/' + nid, expected=204)
        with lock: state['operations'].append({'kind': kind, 'at': time.time(), 'ok': True, 'commands': rows})
        completed = True
    finally:
        if completed:
            with lock:
                if stop.is_set() or state['evidence_errors'] or probe_finished.is_set() or event_process is None or event_process.poll() is not None:
                    raise RuntimeError('observation lost; retaining churn resources')
                remove_container(cname)
                remove_volume(vol)


def synthetic_upgrade_barrier(api, server_id, db, panel):
    """Defensive-only queue alteration: stopped isolated DB, integrity checked twice."""
    cname, nid, vol = make_agent(api, 'synthetic-upgrade', 'frpc')
    completed = False
    try:
        api.api('PATCH', '/settings', {'frp_download_mirror': 'http://mirror:8080/slow'})
        original = mirror_counts()
        row = api.api('POST', '/frpc', {'node_id': nid, 'frps_id': server_id, 'name': 'synthetic-upgrade', 'frp_version': '0.72.1'}, 201)
        iid = row['id']
        wait('synthetic downloading', lambda: sync(api, iid).get('stage') == 'downloading')
        wait('synthetic original request', lambda: mirror_counts()['slow'] > original['slow'])
        api.api('POST', '/instances/' + iid + '/control', {'action': 'stop'}, 202)
        api.api('PATCH', '/settings', {'frp_download_mirror': 'http://mirror:8080/good'})
        api.api('POST', '/instances/' + iid + '/redeploy', {}, 202)
        docker('stop', '-t', '8', container_id(cname), timeout=30); docker('stop', '-t', '8', container_id(panel), timeout=30)
        verify_db(db)
        if docker('inspect', '-f', '{{.State.Running}}', container_id(panel)) != 'false': raise RuntimeError('panel must be stopped before database changes')
        with sqlite3.connect(db) as conn:
            q = conn.execute("SELECT id FROM node_commands WHERE instance_id=? AND type='instance.control' AND status IN ('pending','sent') ORDER BY rowid DESC LIMIT 1", (iid,)).fetchone()
            if not q: raise RuntimeError('synthetic control command missing')
            control_id = q[0]
            old = conn.execute('SELECT latest_revision,deploy_reason FROM instances WHERE id=?', (iid,)).fetchone()
            conn.execute("UPDATE node_commands SET type='instance.upgrade' WHERE id=?", (control_id,)); conn.commit()
            if conn.execute('PRAGMA integrity_check').fetchone()[0] != 'ok': raise RuntimeError('synthetic database integrity failed')
        old_counts = mirror_counts()
        cdocker('start', panel); wait('synthetic panel restarted', lambda: healthy(panel), 120)
        cdocker('start', cname); wait('synthetic old apply retried', lambda: mirror_counts()['slow'] > old_counts['slow'], 120)
        verify_db(db)
        with sqlite3.connect('file:' + str(db) + '?mode=ro', uri=True) as conn:
            current = conn.execute('SELECT latest_revision,deploy_reason FROM instances WHERE id=?', (iid,)).fetchone()
            revision = conn.execute('SELECT status FROM config_revisions WHERE instance_id=? AND revision=?', (iid, old[0])).fetchone()
            if current != old or not revision or revision[0] not in ('pending', 'applying'):
                raise RuntimeError('upgrade barrier failed to preserve old apply')
        # Restore the valid command type before allowing the artificial payload to execute.
        docker('stop', '-t', '8', container_id(cname), timeout=30); docker('stop', '-t', '8', container_id(panel), timeout=30)
        verify_db(db)
        if docker('inspect', '-f', '{{.State.Running}}', container_id(panel)) != 'false': raise RuntimeError('panel must be stopped before database changes')
        with sqlite3.connect(db) as conn:
            conn.execute("UPDATE node_commands SET type='instance.control' WHERE id=?", (control_id,)); conn.commit()
            if conn.execute('PRAGMA integrity_check').fetchone()[0] != 'ok': raise RuntimeError('restored database integrity failed')
        old_counts = mirror_counts()
        cdocker('start', panel); wait('restored panel healthy', lambda: healthy(panel), 120)
        cdocker('start', cname); wait('valid old apply retried', lambda: mirror_counts()['slow'] > old_counts['slow'], 120)
        mirror('release'); wait('synthetic cleanup synced', lambda: sync(api, iid)['status'] == 'synced', 240)
        api.api('DELETE', '/frpc/' + iid, expected=202)
        def gone():
            try: api.api('GET', '/instances/' + iid); return False
            except RuntimeError as e:
                if 'returned 404' in str(e): return True
                raise
        wait('synthetic cleanup', gone, 180)
        api.api('DELETE', '/nodes/' + nid, expected=204)
        state['synthetic_upgrade_barrier'] = {'passed': True, 'integrity_checks': 2, 'formal_window': False}
        completed = True
    finally:
        if completed:
            remove_container(cname); remove_volume(vol)


def lock_handoff(first, second, node_id, api):
    def has_frpc(name):
        return 'frpc' in docker('top', container_id(name), check=False)
    if docker('inspect', '-f', '{{.State.Running}}', container_id(second)) != 'true':
        cdocker('start', second); time.sleep(3)
    if not has_frpc(first) or has_frpc(second): raise RuntimeError('two-agent initial lock ownership wrong')
    docker('stop', '-t', '8', container_id(first), timeout=30)
    wait('waiting agent acquired lock', lambda: has_frpc(second), 120)
    if has_frpc(first): raise RuntimeError('stopped agent still has frpc')
    pid = int(docker('inspect', '-f', '{{.State.Pid}}', container_id(second)))
    n = len(list(Path(f'/proc/{pid}/fd').iterdir()))
    cdocker('start', first); time.sleep(5)
    if has_frpc(first) or not has_frpc(second): raise RuntimeError('two agents active after restart')
    docker('stop', '-t', '8', container_id(second), timeout=30)
    wait('original agent reacquired lock', lambda: has_frpc(first), 120)
    if has_frpc(second) or not has_frpc(first): raise RuntimeError('lock failed to transfer back')
    if not node_online(api, node_id): raise RuntimeError('lock owner did not reconnect')
    with lock: state['lock_checks'].append({'at': time.time(), 'standby_owner_fd': n})


def growth(samples, key, tolerance):
    cutoff = state['formal_monotonic'] + 3600
    rows = [row for row in samples if row['monotonic'] >= cutoff]
    if len(rows) < 172: return {'valid': False}
    n = len(rows) // 6
    first = sorted(x[key] for x in rows[:n])[n // 2]
    last = sorted(x[key] for x in rows[-n:])[n // 2]
    return {'valid': True, 'first': first, 'last': last, 'delta': last - first, 'pass': last - first <= tolerance}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--work', required=True)
    parser.add_argument('--duration', type=int, default=14400)
    parser.add_argument('--preflight', type=int, default=180)
    args = parser.parse_args()
    work = Path(args.work).resolve()
    if args.duration not in (1200, 14400) or args.preflight < 180: raise RuntimeError('duration must be 20 minutes or four hours; preflight at least three minutes')
    if not work.is_dir() or work.name != PREFIX or (work / '.owner').read_text().strip() != OWNER: raise RuntimeError('invalid task directory')
    global WORK
    WORK = work
    save_registry()
    output = work / 'result.json'
    report_gate = ReportGate()
    panel = PREFIX + '-panel'
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    net = PREFIX + '-net'
    create_volume(PREFIX + '-panel-data')
    if docker('network', 'inspect', net, check=False): raise RuntimeError('network already exists')
    global network_id
    network_id = docker('network', 'create', '--label', 'zfrp.owner=' + OWNER, net)
    save_registry()
    verify_network()
    state['resource_receipts'].append({'action': 'created', 'kind': 'network', 'id': network_id})
    try:
        selftest = PREFIX + '-probe-selftest'
        start(selftest, 'node:24-alpine', '--cpus', '0.08', '--memory', '64m', '--memory-swap', '64m',
              '-v', str(HERE) + ':/tests:ro', cmd=('node', '--test', '--test-reporter=tap', '/tests/probe.test.cjs'))
        code = docker('wait', container_id(selftest), timeout=60)
        output_text = docker('logs', container_id(selftest))
        (work / 'probe-negative.log').write_text(output_text)
        if code != '0' or '# pass 5' not in output_text: raise RuntimeError('probe negative self-tests failed')
        state['probe_negative_selftest'] = {'exit': int(code), 'passed': 5}
        remove_container(selftest)
        start(panel, IMAGE, '--network-alias', 'panel', '--cpus', '0.20', '--memory', '256m', '--memory-swap', '256m',
              '--log-driver', 'json-file', '--log-opt', 'max-size=50m', '--log-opt', 'max-file=3',
              '-p', f'127.0.0.1:{port}:8080', '-v', PREFIX + '-panel-data:/data', cmd=('server',))
        wait('panel healthy', lambda: healthy(panel), 120)
        port = int(docker('port', container_id(panel), '8080/tcp').rsplit(':', 1)[1])
        api = Client(port)
        token = re.search(r'请使用此一次性初始化码创建管理员：\s*(\S+)', docker('logs', container_id(panel)))[1]
        password = secrets.token_hex(16)
        api.api('POST', '/auth/setup', {'setup_token': token, 'username': 'soak-admin', 'password': password}, 201)
        start(PREFIX + '-target', 'node:24-alpine', '--network-alias', 'target', '--cpus', '0.04', '--memory', '64m', '--memory-swap', '64m',
              '-v', str(HERE / 'target.cjs') + ':/target.cjs:ro', '-v', str(HERE / 'probe.cjs') + ':/probe.cjs:ro', cmd=('node', '/target.cjs'))
        start(PREFIX + '-mirror', 'node:24-alpine', '--network-alias', 'mirror', '--cpus', '0.04', '--memory', '64m', '--memory-swap', '64m',
              '-v', str(HERE / 'mirror.cjs') + ':/mirror.cjs:ro', cmd=('node', '/mirror.cjs'))
        frps, sid, _ = make_agent(api, 'frps', 'frps')
        frpc, cid, _ = make_agent(api, 'frpc', 'frpc')
        srv = api.api('POST', '/frps', {'node_id': sid, 'name': 'soak-frps', 'public_host': 'frps', 'bind_addr': '0.0.0.0',
                                       'bind_port': 17000, 'vhost_http_port': 12080, 'frp_version': '0.72.1'}, 201)
        cli = api.api('POST', '/frpc', {'node_id': cid, 'frps_id': srv['id'], 'name': 'soak-frpc', 'frp_version': '0.72.1'}, 201)
        for item in (srv, cli): wait('base revision synced', lambda item=item: sync(api, item['id'])['status'] == 'synced', 240)
        target_ip = docker('inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', container_id(PREFIX + '-target'))
        api.api('POST', '/tunnels', {'frpc_id': cli['id'], 'name': 'soak-tcp', 'type': 'tcp', 'local_ip': target_ip,
                                     'local_port': 9001, 'remote_port': 12001}, 201)
        api.api('POST', '/tunnels', {'frpc_id': cli['id'], 'name': 'soak-http', 'type': 'http', 'local_ip': target_ip,
                                     'local_port': 9003, 'custom_domains': ['soak.test']}, 201)
        wait('both baseline tunnels', lambda: subprocess.run(['docker', 'exec', container_id(PREFIX + '-target'), 'node', '/probe.cjs'], capture_output=True, timeout=12).returncode == 0, 180)
        lock_first, lock_id, lock_volume = make_agent(api, 'lock', 'frpc')
        lock_instance = api.api('POST', '/frpc', {'node_id': lock_id, 'frps_id': srv['id'], 'name': 'soak-lock', 'frp_version': '0.72.1'}, 201)
        wait('lock instance synced', lambda: sync(api, lock_instance['id'])['status'] == 'synced', 240)
        lock_second = PREFIX + '-lock-contender'
        start(lock_second, IMAGE, '--cpus', '0.08', '--memory', '112m', '--memory-swap', '112m',
              '-e', 'ZFRP_PANEL_URL=http://panel:8080', '-e', 'ZFRP_ALLOW_INSECURE=true',
              '-v', lock_volume + ':/var/lib/zfrp-agent', cmd=('agent',))
        time.sleep(5)
        lock_handoff(lock_first, lock_second, lock_id, api)
        panel_dir = Path(verify_volume(PREFIX + '-panel-data')['Mountpoint'])
        db = panel_dir / 'zfrp.db'
        synthetic_upgrade_barrier(api, srv['id'], db, panel)
        print('PASS synthetic upgrade barrier outside formal window', flush=True)
        event_thread = threading.Thread(target=health_events, args=(container_id(PREFIX + '-target'),), daemon=True); event_thread.start()
        for _ in range(10):
            cdocker('exec', PREFIX + '-target', 'true')
            if health_ready.wait(1): break
        if not health_ready.is_set(): raise RuntimeError('health event observer handshake failed')
        worker = threading.Thread(target=probes, daemon=True); worker.start()
        if not probe_started.wait(5): raise RuntimeError('probe worker did not start')
        before = time.monotonic()
        for i, kind in enumerate(('replace', 'stop', 'remove')):
            churn(api, srv['id'], db, i, kind); print('PASS preflight ' + kind, flush=True)
        if stop.wait(max(0, args.preflight - (time.monotonic() - before))): raise RuntimeError('preflight interrupted')
        with lock:
            if state['probe_errors'] or state['probes'] < 10: raise RuntimeError('preflight probes failed or insufficient')
            if [x['kind'] for x in state['operations']] != ['replace', 'stop', 'remove']: raise RuntimeError('preflight operations incomplete')
            state['preflight'] = {'seconds': time.monotonic() - before, 'probes': state['probes'], 'operations': list(state['operations']), 'lock_checks': list(state['lock_checks'])}
            state['probes'] = 0; state['operations'] = []; state['probe_errors'] = []; state['lock_checks'] = []
        # Formal timing begins only after successful preflight. This process holds no build lock.
        begin = time.monotonic(); end = begin + args.duration
        state['formal_start'] = time.time(); state['formal_monotonic'] = begin; print(f'START formal {args.duration} seconds', flush=True)
        node_ids = {'frps': sid, 'frpc': cid, 'lock': lock_id}
        def sampler():
            next_sample = begin
            while not stop.is_set():
                try:
                    snapshot(api, panel, panel_dir, [panel, frps, frpc], node_ids)
                    (work / 'progress.json').write_text(json.dumps({'elapsed': time.monotonic() - begin, 'operations': len(state['operations']), 'samples': len(state['samples'])}))
                except Exception as e:
                    with lock: state['health_errors'].append({'sampler': str(e)})
                    stop.set(); return
                next_sample += 60
                stop.wait(max(0, min(end, next_sample) - time.monotonic()))
                if time.monotonic() >= end: return
        sampler_thread = threading.Thread(target=sampler, daemon=True); sampler_thread.start()
        next_cycle, next_lock, i = begin, begin + 300, 0
        while time.monotonic() < end and not stop.is_set():
            now = time.monotonic()
            if now >= next_lock:
                handoff_active.set()
                try: lock_handoff(lock_first, lock_second, lock_id, api)
                finally: handoff_active.clear()
                next_lock = time.monotonic() + 600
            if now >= next_cycle and end - now > 300:
                churn(api, srv['id'], db, i + 1000, ('replace', 'stop', 'remove')[i % 3]); i += 1
                next_cycle = time.monotonic() + 120
            stop.wait(1)
        if stop.is_set(): raise RuntimeError('sampling interrupted')
        snapshot(api, panel, panel_dir, [panel, frps, frpc], node_ids)
        stop.set(); worker.join(timeout=25); sampler_thread.join(timeout=25)
        health_ending.set()
        if event_process is not None: event_process.terminate()
        event_thread.join(timeout=25)
        if not probe_finished.is_set() or worker.is_alive() or sampler_thread.is_alive() or not health_finished.is_set() or event_thread.is_alive():
            state['evidence_errors'].append('worker or observer did not exit cleanly')
        try:
            event_exit = event_process.wait(timeout=10) if event_process is not None else None
        except subprocess.TimeoutExpired:
            event_exit = None
            state['evidence_errors'].append('health event observer process did not exit')
        if event_exit not in (0, -15, 143): state['evidence_errors'].append('health event observer exit status unexpected')
        state['observer_lifecycle'] = {'probe_started': probe_started.is_set(), 'probe_finished': probe_finished.is_set(), 'health_ready': health_ready.is_set(), 'health_finished': health_finished.is_set(), 'health_exit_status': event_exit, 'health_stop_intentional': health_ending.is_set()}
        state['formal_seconds'] = time.monotonic() - begin
        state['growth'] = {'rss': growth(state['samples'], 'rss_bytes', 8 * 1024 * 1024), 'fds': growth(state['samples'], 'fds', 5)} if args.duration == 14400 else {'status': 'not evaluated in 20-minute run'}
        state['metrics_unavailable'] = ['live_heap_bytes', 'goroutines', 'stage_specific_heap']
        state['evidence_quality'] = 'complete' if not state['evidence_errors'] else 'lost'
        state['panel_log_sqlite_busy'] = sum(1 for line in docker('logs', container_id(panel), timeout=120).lower().splitlines() if 'sqlite_busy' in line or 'database is locked' in line)
        state['unverified'] = ['stage-specific heap reclamation', 'continuous subsecond lock overlap']
        fds = [x['standby_owner_fd'] for x in state['lock_checks']]
        state['lock_fd'] = {'checks': len(fds), 'first': fds[0] if fds else None, 'last': fds[-1] if fds else None, 'pass': len(fds) >= 2 and fds[-1] - fds[0] <= 5}
        state['formal_health_events'] = [x for x in state['health_events'] if x['at'] >= state['formal_start']]
        instances = api.api('GET', '/instances')['items']
        state['applying_at_end'] = sum(1 for x in instances if x['sync']['status'] == 'applying')
        verify_db(db)
        with sqlite3.connect('file:' + str(db) + '?mode=ro', uri=True) as conn:
            state['open_commands_at_end'] = conn.execute("SELECT COUNT(*) FROM node_commands WHERE status IN ('pending','sent')").fetchone()[0]
        min_probes = args.duration // 15
        min_samples = math.ceil((args.duration // 60 + 1) * 0.95)
        counts = {k: sum(1 for x in state['operations'] if x['kind'] == k) for k in ('replace', 'stop', 'remove')}
        state['counts'] = counts
        bad = state['probe_errors'] or state['health_errors'] or state['formal_health_events'] or state['evidence_errors'] or state['panel_log_sqlite_busy'] or state['applying_at_end'] or state['open_commands_at_end'] or state['probes'] < min_probes or len(state['samples']) < min_samples or not all(counts.values()) or not state['lock_fd']['pass']
        if args.duration == 14400: bad = bad or not all(x.get('valid') and x.get('pass') for x in state['growth'].values())
        state['execution_status'] = 'failed' if bad else 'passed'
        state['coverage_status'] = 'partial_expected_metrics_unavailable'
        state['duration_requested'] = args.duration
        report_gate.publish(output, state)
    except Exception as e:
        (work / 'failure.json').write_text(json.dumps({'error': str(e), 'state': state, 'registry': {'containers': containers, 'volumes': sorted(volumes), 'network': network_id}}, ensure_ascii=False, indent=2))
        raise
    finally:
        stop.set()
        if event_process is not None: event_process.terminate()
        # Preserve failed fixtures for diagnosis; do not tear down another task.
        def cleanup():
            receipt = {'run': RUN, 'containers': dict(containers), 'volumes': sorted(volumes), 'network': network_id, 'removed': []}
            try:
                for name in list(containers): container_id(name)
                for name in list(volumes): verify_volume(name)
                verify_network()
                for name in reversed(list(containers)):
                    cid = containers[name]; remove_container(name)
                    if docker('container', 'inspect', cid, check=False): raise RuntimeError('container removal unconfirmed')
                    receipt['removed'].append(cid)
                for name in list(volumes):
                    remove_volume(name)
                    if docker('volume', 'inspect', name, check=False): raise RuntimeError('volume removal unconfirmed')
                    receipt['removed'].append(name)
                nid = verify_network(); docker('network', 'rm', nid)
                if docker('network', 'inspect', nid, check=False): raise RuntimeError('network removal unconfirmed')
                receipt['removed'].append(nid); receipt['status'] = 'complete'
            except Exception as e:
                receipt['status'] = 'failed'; receipt['error'] = str(e)
                (work / 'cleanup.json').write_text(json.dumps(receipt, ensure_ascii=False, indent=2))
                raise
            (work / 'cleanup.json').write_text(json.dumps(receipt, ensure_ascii=False, indent=2))
        if state.get('execution_status') == 'passed':
            report_gate.cleanup_if_published(cleanup)


if __name__ == '__main__':
    try:
        main()
    except Exception as e:
        if WORK is not None and not (WORK / 'failure.json').exists():
            (WORK / 'failure.json').write_text(json.dumps({'error': str(e), 'state': state, 'registry': {'containers': containers, 'volumes': sorted(volumes), 'network': network_id}}, ensure_ascii=False, indent=2))
        raise
