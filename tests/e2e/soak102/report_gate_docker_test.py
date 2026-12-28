#!/usr/bin/env python3
"""Real disposable Docker resources exercise the exact report-cleanup gate."""
import importlib.util
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
from unittest import mock

os.environ['ZFRP_SOAK_RUN'] = 'a' * 32
spec = importlib.util.spec_from_file_location('soak', Path(__file__).with_name('soak.py'))
soak = importlib.util.module_from_spec(spec)
spec.loader.exec_module(soak)


def inspect(cid):
    result = subprocess.run(['docker', 'container', 'inspect', cid], capture_output=True, text=True, timeout=15)
    return None if result.returncode else json.loads(result.stdout)[0]


def checked_remove(cid, owner):
    value = inspect(cid)
    if value is None or value['Id'] != cid or value['Config']['Labels'].get('zfrp.owner') != owner:
        raise RuntimeError('container identity or owner mismatch')
    subprocess.run(['docker', 'container', 'rm', cid], check=True, capture_output=True, timeout=15)


def child(mode, directory, cid, owner):
    gate = soak.ReportGate()
    try:
        if mode == 'fail':
            with mock.patch.object(soak.os, 'fsync', side_effect=OSError(28, 'simulated ENOSPC')):
                gate.publish(Path(directory) / 'result.json', {'execution_status': 'passed'})
        else:
            gate.publish(Path(directory) / 'result.json', {'execution_status': 'passed'})
    finally:
        gate.cleanup_if_published(lambda: checked_remove(cid, owner))


def main(work):
    work = Path(work)
    token = (work / '.owner').read_text().strip()
    if len(token) != 32 or any(c not in '0123456789abcdef' for c in token): raise RuntimeError('bad owner marker')
    ids = {}
    for mode in ('fail', 'success'):
        name = 'zfrp-t3-gate-' + token + '-' + mode
        ids[mode] = subprocess.check_output(['docker', 'create', '--name', name, '--label', 'zfrp.owner=' + token,
                                              '--network', 'none', 'node:24-alpine', 'true'], text=True, timeout=30).strip()
        val = inspect(ids[mode]); assert val['Id'] == ids[mode] and val['Config']['Labels']['zfrp.owner'] == token
    (work / 'docker-test-registry.json').write_text(json.dumps(ids))
    for mode, cid in ids.items():
        directory = work / mode; directory.mkdir()
        result = subprocess.run([sys.executable, __file__, 'child', mode, str(directory), cid, token], capture_output=True, text=True, timeout=30)
        if mode == 'fail':
            assert result.returncode != 0 and 'simulated ENOSPC' in result.stderr
            assert not (directory / 'result.json').exists() and len(list(directory.glob('.result.json.*.tmp'))) == 1
            assert inspect(cid) is not None
            print('PASS failed report exits nonzero, real container preserved', flush=True)
        else:
            assert result.returncode == 0, result.stderr
            assert json.loads((directory / 'result.json').read_text())['execution_status'] == 'passed'
            assert inspect(cid) is None
            print('PASS successful report published, real container removed', flush=True)
    checked_remove(ids['fail'], token)
    assert inspect(ids['fail']) is None
    print('PASS negative fixture removed by recorded ID and owner after verification', flush=True)


if __name__ == '__main__':
    if len(sys.argv) == 6 and sys.argv[1] == 'child': child(*sys.argv[2:])
    elif len(sys.argv) == 2: main(sys.argv[1])
    else: raise SystemExit('expected work directory')
