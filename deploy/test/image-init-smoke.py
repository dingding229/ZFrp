#!/usr/bin/env python3
"""Exercise the container entrypoint and real frp traffic without external ports."""
import http.cookiejar
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import time
import urllib.request

src, prefix, owner, port, image, work = sys.argv[1:]
root = Path(work)
hub = 'dingding229/zfrp:1.0.0'
previous = 'dingding229/zfrp:1.0.1'
network = prefix + '-image-net'
panel = prefix + '-panel-1'
legacy_data = prefix + '-legacy-data'
legacy_agent = prefix + '-legacy-agent'
base = f'http://127.0.0.1:{port}/api/v1'
password = secrets.token_hex(16)
client = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
os.umask(0o077)


def run(*args, timeout=60, **kwargs):
    return subprocess.run(args, text=True, capture_output=True, check=True, timeout=timeout, **kwargs).stdout.strip()


def docker(*args, **kwargs):
    return run('docker', *args, **kwargs)


def write(name, spec):
    path = root/name
    path.write_text(json.dumps(spec))  # JSON is a valid Compose source.
    return path


def compose(*files, project=prefix):
    return ['docker', 'compose', '--env-file', '/dev/null', '-p', project,
            *[word for file in files for word in ('-f', str(file))]]


def api(method, path, data=None, status=200):
    request = urllib.request.Request(base+path, method=method,
                                     headers={'Content-Type': 'application/json'},
                                     data=json.dumps(data).encode() if data is not None else None)
    with client.open(request, timeout=6) as response:
        assert response.status == status, (method, path, response.status)
        content = response.read()
        return json.loads(content) if content else None


def wait(label, predicate, seconds=100):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        try:
            if value := predicate():
                return value
        except (OSError, subprocess.SubprocessError):
            pass
        time.sleep(1)
    raise RuntimeError(label + ' timed out')


def healthy(name):
    wait(name+' healthy', lambda: docker('inspect', '-f', '{{.State.Health.Status}}', name) == 'healthy')


def privileges(name, label):
    status = docker('exec', name, 'cat', '/proc/1/status')
    values = {key: re.search(r'^'+key+r':\s*(.*?)\s*$', status, re.M)[1]
              for key in ('Uid', 'CapEff', 'CapPrm', 'CapBnd', 'CapAmb', 'NoNewPrivs')}
    assert values['Uid'].split() == ['10001']*4, (label, values)
    assert all(int(values[key], 16) == 0 for key in ('CapEff', 'CapPrm', 'CapBnd', 'CapAmb')), (label, values)
    assert values['NoNewPrivs'] == '1'
    print(label + ': ' + ' '.join(f'{key}={value}' for key, value in values.items()), flush=True)


def init_account():
    output = docker('logs', panel)
    token = re.search(r'请使用此一次性初始化码创建管理员：\s*(\S+)', output)[1]
    api('POST', '/auth/setup', {'setup_token': token, 'username': 'image-smoke', 'password': password}, 201)


def login():
    api('POST', '/auth/login', {'username': 'image-smoke', 'password': password})


def assert_dir(path):
    st = path.stat()
    assert (st.st_uid, st.st_gid, st.st_mode & 0o7777) == (10001, 10001, 0o700), path.name


def bring(cmd, expected=panel):
    run(*cmd, 'up', '-d', '--pull', 'never', timeout=90)
    healthy(expected)


def persistence(cmd, label):
    privileges(panel, label)
    run(*cmd, 'restart', 'panel')
    healthy(panel)
    login()
    run(*cmd, 'down')
    bring(cmd)
    login()
    print('PASS: ' + label + ' restart and down/up preserved login', flush=True)


def slim_panel(name, mount, tag=image, listen=8080, legacy=False, user=None):
    service = {'image': tag, 'container_name': panel, 'restart': 'unless-stopped',
               'ports': [f'127.0.0.1:{port}:{listen}'], 'volumes': [mount+':/data'],
               'environment': {'ZFRP_LISTEN': f':{listen}'}, 'cpus': 0.5, 'mem_limit': '768m',
               'labels': {'zfrp.owner': owner}, 'networks': {'default': {'aliases': ['panel']}}}
    if user is not None:
        service['user'] = f'{user}:{user}'
        service['healthcheck'] = {'test': ['CMD', 'wget', '-qO', '/dev/null', f'http://127.0.0.1:{listen}/readyz'], 'interval': '2s'}
    spec = {'services': {'panel': service}, 'networks': {'default': {'external': True, 'name': network}}}
    if legacy:
        spec['volumes'] = {mount: {'external': True}}
        service.update({'cap_drop': ['ALL'], 'read_only': True, 'security_opt': ['no-new-privileges:true'],
                        'healthcheck': {'test': ['CMD', 'wget', '-qO', '/dev/null', f'http://127.0.0.1:{listen}/readyz'], 'interval': '2s'}})
    return compose(write(name, spec))


def make_dir(path, owner_id, mode):
    path.mkdir()
    os.chown(path, owner_id, owner_id)
    path.chmod(mode)


def assert_user(path, container, user):
    st = path.stat()
    assert (st.st_uid, st.st_gid, st.st_mode & 0o7777) == (user, user, 0o700)
    status = docker('exec', container, 'cat', '/proc/1/status')
    for key in ('Uid', 'Gid'):
        assert re.search(r'^'+key+r':\s*(.*?)\s*$', status, re.M)[1].split() == [str(user)]*4


def custom_panels():
    for user in (0, 1000):
        directory = root/f'panel-user-{user}'
        make_dir(directory, user, 0o700)
        config = f'panel-user-{user}.yaml'
        cmd = slim_panel(config, './'+directory.name, tag=hub, user=user)
        bring(cmd)
        init_account()
        run(*cmd, 'down')
        cmd = slim_panel(config, './'+directory.name, user=user)
        bring(cmd)
        login()
        assert_user(directory, panel, user)
        run(*cmd, 'down')
        print(f'PASS: panel retained data and explicit user {user}:{user}', flush=True)


def custom_agents():
    for user in (0, 1000):
        directory = root/'legacy-data'
        make_dir(directory, user, 0o700)
        node_name = f'agent-user-{user}'
        cmd, name = agent('legacy', enroll(node_name), legacy=True, user=user)
        bring(cmd, name)
        before = wait(node_name+' online on 1.0.0', lambda: online(node_name))['id']
        assert_user(directory, name, user)
        identity = (directory/'identity.json').read_bytes()
        path = root/'legacy.yaml'
        path.write_text(path.read_text().replace('"'+hub+'"', '"'+image+'"'))
        bring(cmd, name)
        assert wait(node_name+' still online after image upgrade', lambda: online(node_name))['id'] == before
        assert (directory/'identity.json').read_bytes() == identity
        assert_user(directory, name, user)
        run(*cmd, 'down')
        directory.rename(root/f'legacy-user-{user}-data')
        print(f'PASS: agent retained identity and explicit user {user}:{user}', flush=True)


def reject_wrong_owner(role, mount):
    directory = root/('blocked-'+role)
    directory.mkdir(mode=0o755)
    directory.chmod(0o755)  # make contents enumerable despite the harness umask
    marker = directory/'.keep'
    marker.write_bytes(b'keep this byte for byte\n')
    before = directory.stat()
    proc = subprocess.run(['docker','run','--rm','--network','none','--cpus','0.25','--memory','128m',
                           '--name', prefix+'-blocked-'+role, '--label', 'zfrp.owner='+owner,
                           '-v', str(directory)+':'+mount, image, role], text=True, capture_output=True, timeout=30)
    assert proc.returncode != 0 and '目录非空且属主不是 10001:10001' in proc.stderr, proc.stderr
    after = directory.stat()
    assert (before.st_uid, before.st_gid, before.st_mode) == (after.st_uid, after.st_gid, after.st_mode)
    assert marker.read_bytes() == b'keep this byte for byte\n' and list(directory.iterdir()) == [marker]
    print('PASS: wrong-owner nonempty '+role+' directory unchanged', flush=True)


def enroll(role):
    return api('POST', '/enrollments', {'node_name': role, 'role': role if role in ('frps', 'frpc') else 'frpc',
                                        'allow_insecure': True}, 201)


def agent(role, enrollment, legacy=False, user=None):
    container = prefix+'-'+role
    name = role+'.yaml'
    env = {'ZFRP_PANEL_URL': 'http://panel:8080', 'ZFRP_ENROLL_CODE': enrollment['code'], 'ZFRP_ALLOW_INSECURE': 'true'}
    state = legacy_agent if legacy and user is None else './'+role+'-data'
    override = {'container_name': container, 'environment': env, 'volumes': [state+':/var/lib/zfrp-agent'],
                'networks': {'default': {'aliases': [role]}}, 'cpus': 0.4, 'mem_limit': '512m', 'labels': {'zfrp.owner': owner}}
    spec = {'services': {'agent': override}, 'networks': {'default': {'external': True, 'name': network}}}
    if legacy:
        override.update({'image': hub, 'command': ['agent'], 'user': '10001:10001', 'cap_drop': ['ALL'],
                         'read_only': True, 'security_opt': ['no-new-privileges:true'],
                         'healthcheck': {'test': ['CMD', 'test', '-s', '/var/lib/zfrp-agent/identity.json'], 'interval': '2s'}})
        if user is None:
            spec['volumes'] = {legacy_agent: {'external': True}}
        else:
            override['user'] = f'{user}:{user}'
    elif role == 'frps':
        override.update({'image': image, 'command': ['agent'], 'restart': 'unless-stopped'})
    else:
        original = root/'generated.yaml'
        original.write_text(enrollment['compose'])
        # Run the actual example with test overlays (no host networking or
        # fixed production container name; inject the local candidate image).
        override['image'] = previous if role == 'frpc' else image
        state_overlay = write(name, spec)
        reset = root/'reset-host-network.yaml'
        reset.write_text('services:\n  agent:\n    network_mode: !reset null\n')
        return compose(original, reset, state_overlay, project=prefix+'-'+role), container
    return compose(write(name, spec), project=prefix+'-'+role), container


def online(role):
    return next((node for node in api('GET', '/nodes')['items'] if node['name'] == role and node['online']), None)


def devices():
    commands = {}
    make_dir(root/'frps-data', 1000, 0o775)
    for role in ('frps', 'frpc', 'legacy'):
        cmd, name = agent(role, enroll(role), legacy=(role == 'legacy'))
        bring(cmd, name)
        before = wait(role+' online', lambda: online(role))['id']
        if role == 'legacy':
            # Keep the old hardening, named state, and node identity; swap just
            # the image. The consumed enrollment remains inert in the template.
            path = root/'legacy.yaml'
            path.write_text(path.read_text().replace('"'+hub+'"', '"'+image+'"'))
            bring(cmd, name)
            assert wait('legacy agent reconnect', lambda: online(role))['id'] == before
        elif role == 'frpc':
            path = root/'frpc.yaml'
            state_dir = root/'frpc-data'
            identity = (state_dir/'identity.json').read_bytes()
            assert not (state_dir/'.agent.lock').exists()
            run(*cmd, 'down')
            path.write_text(path.read_text().replace('"'+previous+'"', '"'+image+'"'))
            bring(cmd, name)
            assert wait('1.0.1 agent reconnect', lambda: online(role))['id'] == before
            assert (state_dir/'identity.json').read_bytes() == identity
            assert (state_dir/'.agent.lock').is_file()
            for operation in ('restart', 'down/up'):
                if operation == 'restart':
                    run(*cmd, 'restart', 'agent')
                    healthy(name)
                else:
                    run(*cmd, 'down')
                    bring(cmd, name)
                assert wait('agent '+operation, lambda: online(role))['id'] == before
                assert (state_dir/'identity.json').read_bytes() == identity
            assert_dir(state_dir)
            print('PASS: 1.0.1 agent upgrade, restart and down/up preserve its identity with flock', flush=True)
        else:
            assert_dir(root/(role+'-data'))
        privileges(name, 'agent '+role)
        commands[role] = cmd

    docker('run', '-d', '--name', prefix+'-target', '--label', 'zfrp.owner='+owner,
           '--network', network, '--network-alias', 'target', '--cpus', '0.1', '--memory', '128m',
           '--user', '10001:10001', '--entrypoint', 'node', 'node:24-alpine', '-e',
           'require("node:http").createServer((_, res) => res.end("image-init-tunnel")).listen(9001,"0.0.0.0")')
    wait('isolated target', lambda: docker('exec', prefix+'-target', 'wget', '-qO-', '-T', '3', 'http://127.0.0.1:9001/') == 'image-init-tunnel')
    server = api('POST', '/frps', {'node_id': online('frps')['id'], 'name': 'image-frps', 'public_host': 'frps',
                                   'bind_addr': '0.0.0.0', 'bind_port': 17000, 'frp_version': '0.72.1'}, 201)
    client_ = api('POST', '/frpc', {'node_id': online('frpc')['id'], 'frps_id': server['id'],
                                     'name': 'image-frpc', 'frp_version': '0.72.1'}, 201)
    for instance in (server, client_):
        def synced():
            current = api('GET', '/instances/'+instance['id'])
            return current['state'] == 'running' and current['sync']['status'] == 'synced'
        wait(instance['name']+' running and synced', synced, 150)
    target = docker('inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', prefix+'-target')
    api('POST', '/tunnels', {'frpc_id': client_['id'], 'name': 'image-tunnel', 'type': 'tcp',
                             'local_ip': target, 'local_port': 9001, 'remote_port': 12001}, 201)
    wait('real frp tunnel', lambda: docker('exec', prefix+'-target', 'wget', '-qO-', '-T', '3', 'http://frps:12001/') == 'image-init-tunnel')
    print('PASS: frps and frpc running under unprivileged agents and TCP tunnel carried HTTP', flush=True)
    for cmd in commands.values():
        run(*cmd, 'down')


def main():
    docker('network', 'create', '--label', 'zfrp.owner='+owner, network)
    for name in (legacy_data, legacy_agent):
        docker('volume', 'create', '--label', 'zfrp.owner='+owner, name)
    reject_wrong_owner('server', '/data')
    reject_wrong_owner('agent', '/var/lib/zfrp-agent')

    fresh = slim_panel('fresh.yaml', './fresh', listen=18081)
    bring(fresh)
    init_account()
    assert_dir(root/'fresh')
    persistence(fresh, 'slim fresh with custom listen')
    run(*fresh, 'down')

    normal_user = root/'ordinary-user-data'
    make_dir(normal_user, 1000, 0o775)
    user_panel = slim_panel('ordinary-user.yaml', './'+normal_user.name)
    bring(user_panel)
    assert_dir(normal_user)
    privileges(panel, 'slim accepting an empty directory owned by UID 1000')
    run(*user_panel, 'down')
    custom_panels()

    old_file = root/'docker-compose.yml'
    old_file.write_bytes((Path(src)/'deploy/test/fixtures/panel-legacy-bind.yml').read_bytes())
    override = root/'long-override.yaml'
    long = compose(old_file, override)
    def set_long(tag):
        override.write_text(f'''services:
  panel:
    image: {tag}
    container_name: {panel}
    ports: !override ["127.0.0.1:{port}:8080"]
    cpus: 0.5
    mem_limit: 768m
    labels:
      zfrp.owner: {owner}
  panel-init:
    image: {tag}
    container_name: {prefix}-panel-init-1
    cpus: 0.2
    mem_limit: 128m
    labels:
      zfrp.owner: {owner}
networks:
  default:
    external: true
    name: {network}
''')
    set_long(hub)
    bring(long)
    init_account()
    run(*long, 'down')
    set_long(image)
    bring(long)
    login()
    persistence(long, 'old long template with image swapped')
    run(*long, 'down')
    takeover = slim_panel('takeover.yaml', './data')
    bring(takeover)
    login()
    assert_dir(root/'data')
    persistence(takeover, 'slim taking over 1.0.0 bind state')
    run(*takeover, 'down')

    named_old = slim_panel('named-old.yaml', legacy_data, hub, legacy=True)
    bring(named_old)
    init_account()
    run(*named_old, 'down')
    named = slim_panel('named.yaml', legacy_data, legacy=True)
    bring(named)
    login()
    persistence(named, 'old named volume and hardening kept')
    devices()
    custom_agents()
    run(*named, 'down')
    print('PASS: image compatibility matrix', flush=True)


if __name__ == '__main__':
    try:
        main()
    except subprocess.CalledProcessError as exc:
        print(exc.stderr, file=sys.stderr)
        raise
